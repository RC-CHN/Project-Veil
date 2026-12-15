package service

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"
	"veil/core"
	"veil/inbound"
)

var errRelayCooldown = errors.New("veil: relay retry suppressed during cooldown")

// Each path has its own pool. Opening a circuit changes admission only;
// established streams keep their original path until they finish.
type relayPath struct {
	client     inbound.Opener
	retryAt    time.Time
	delay      time.Duration
	trial      bool
	generation uint64
	failure    string
}

type failover struct {
	mu                   sync.Mutex
	paths                [2]relayPath
	switches, suppressed uint64
}

type FailoverStatus struct {
	PrimaryError    string         `json:"primary_error,omitempty"`
	BackupError     string         `json:"backup_error,omitempty"`
	BothUnavailable bool           `json:"both_unavailable,omitempty"`
	UsingBackup     bool           `json:"using_backup"`
	Switches        uint64         `json:"switches"`
	Suppressed      uint64         `json:"suppressed"`
	PrimaryRetryMS  int64          `json:"primary_retry_ms,omitempty"`
	BackupRetryMS   int64          `json:"backup_retry_ms,omitempty"`
	BackupPool      core.PoolStats `json:"backup_pool"`
}

func (f *failover) status() *FailoverStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return &FailoverStatus{
		PrimaryError:    f.paths[0].failure,
		BackupError:     f.paths[1].failure,
		BothUnavailable: f.paths[0].failure != "" && f.paths[1].failure != "",
		UsingBackup:     f.paths[0].failure != "" && f.paths[1].failure == "",
		Switches:        f.switches,
		Suppressed:      f.suppressed,
		PrimaryRetryMS:  max(0, time.Until(f.paths[0].retryAt).Milliseconds()),
		BackupRetryMS:   max(0, time.Until(f.paths[1].retryAt).Milliseconds()),
	}
}

// Only one real request tries a recovering path. Concurrent requests can use
// the other pool without waiting for that attempt or triggering more probes.
func (f *failover) choose(skip int) (int, uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.paths {
		p := &f.paths[i]
		if i == skip || p.trial || p.failure != "" && time.Now().Before(p.retryAt) {
			continue
		}
		p.trial = p.failure != ""
		return i, p.generation
	}
	if skip < 0 {
		f.suppressed++
	}
	return -1, 0
}

func (f *failover) finish(i int, generation uint64, failure error, healthy bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := &f.paths[i]
	if p.generation != generation {
		return
	}
	p.trial = false
	if failure == nil {
		if healthy && p.failure != "" {
			p.generation++
			p.failure, p.delay, p.retryAt = "", 0, time.Time{}
			if i == 0 {
				f.switches++
			}
		}
		return
	}
	if i == 0 && p.failure == "" {
		f.switches++
	}
	p.generation++
	p.failure = errorCode(failure)
	now := time.Now()
	if i == 0 {
		p.delay = min(max(2*p.delay, 30*time.Second), 5*time.Minute)
	} else {
		// The backup is only attempted after the primary fails. Bound the
		// outage if either recovers, even after a long primary cooldown.
		p.delay = min(max(2*p.delay, time.Second), 10*time.Second)
		primary := &f.paths[0]
		if sooner := now.Add(10 * time.Second); primary.retryAt.After(sooner) {
			primary.retryAt = sooner
		}
	}
	p.retryAt = now.Add(p.delay)
}

func (f *failover) Open(ctx context.Context, address string) (*core.Stream, error) {
	skip := -1
	lastErr := errRelayCooldown
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		i, generation := f.choose(skip)
		if i < 0 {
			return nil, lastErr
		}
		stream, err := f.paths[i].client.Open(ctx, address)
		if err == nil {
			f.finish(i, generation, nil, true)
			return stream, nil
		}
		var target core.TargetError
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, core.ErrPoolFull) || errors.As(err, &target) {
			f.finish(i, generation, nil, target != 0)
			return nil, err
		}
		beforeOpen := core.BeforeOpen(err)
		if !beforeOpen && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, net.ErrClosed) {
			f.finish(i, generation, nil, false)
			return nil, err
		}
		f.finish(i, generation, err, false)
		// An OPEN may already have reached its destination. Never issue it
		// again on another path; switch only subsequent requests.
		if !beforeOpen || skip >= 0 {
			return nil, err
		}
		skip, lastErr = i, err
	}
}
