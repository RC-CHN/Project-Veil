package core

import (
	"bytes"
	"container/list"
	"context"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"
	"veil/internal/mux"
	"veil/internal/transport"
	"veil/internal/wire"
)

type session struct {
	mux         *mux.Session
	active      int
	at          time.Time
	draining    bool        // No new streams; existing streams retain their lifetime.
	established atomic.Bool // At least one OPENED; not an unauthenticated fresh lane.
}
type pool struct {
	mu                        sync.Mutex
	all                       map[*session]bool
	only                      *session // Last scan found exactly one usable lane. Protected by mu.
	total                     int
	closed                    bool
	dialing                   int
	waiters                   list.List // FIFO admission while a physical dial is pending.
	dialError                 error
	retryAt                   time.Time
	retryDelay                time.Duration
	dialAttempts, openRetries uint64
	cfg                       ClientConfig
	key                       []byte
	handshake                 transport.Handshake
	traffic                   atomic.Pointer[TrafficProfile]
}

func newPool(cfg ClientConfig, key []byte, h transport.Handshake) *pool {
	p := &pool{cfg: cfg, key: key, handshake: h, all: make(map[*session]bool)}
	p.traffic.Store(cfg.Traffic)
	return p
}
func (p *pool) notifyLocked() {
	if first := p.waiters.Front(); first != nil {
		select {
		case first.Value.(chan struct{}) <- struct{}{}:
		default:
		}
	}
}
func (p *pool) idleLocked() int {
	n := 0
	for s := range p.all {
		if s.active == 0 {
			n++
		}
	}
	return n
}
func (p *pool) removeLocked(s *session) bool {
	if !p.all[s] {
		return false
	}
	if p.only == s {
		p.only = nil
	}
	delete(p.all, s)
	p.total--
	p.notifyLocked()
	return true
}
func stopSession(s *session) { s.mux.Close(); s.mux.Wait() }
func (p *pool) acquireTimeout() time.Duration {
	if t := p.cfg.AcquireTimeout; t > 0 && t < p.cfg.HandshakeTimeout {
		return t
	}
	return p.cfg.HandshakeTimeout
}
func (p *pool) get(ctx context.Context) (*session, error) {
	var cancel context.CancelFunc
	var waiter *list.Element
	leaveQueueLocked := func() {
		if waiter != nil {
			p.waiters.Remove(waiter)
			waiter = nil
			p.notifyLocked()
		}
	}
	defer func() {
		if cancel != nil {
			cancel()
		}
		if waiter != nil {
			p.mu.Lock()
			leaveQueueLocked()
			p.mu.Unlock()
		}
	}()
	waitLocked := func() error {
		if waiter == nil {
			if p.waiters.Len() >= min(4096, max(64, p.cfg.MaxConnections*mux.MaxStreams)) {
				p.mu.Unlock()
				return ErrPoolFull
			}
			waiter = p.waiters.PushBack(make(chan struct{}, 1))
			// Wake the FIFO head as demand crosses another lane's capacity.
			// Dial owners count too, so a burst's final few opens need not wait
			// for a previous handshake before starting their own lane.
			if (p.waiters.Len()+p.dialing)%mux.MaxStreams == 1 {
				p.notifyLocked()
			}
		}
		ready := waiter.Value.(chan struct{})
		p.mu.Unlock()
		if cancel == nil {
			// Queueing and any subsequent dial share the original budget.
			ctx, cancel = context.WithTimeout(ctx, p.acquireTimeout())
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ready:
			return nil
		}
	}
	var dialErr error
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return nil, net.ErrClosed
		}
		// New arrivals cannot repeatedly take slots from older queued opens.
		// Wake one waiter at a time instead of broadcasting every completion.
		if first := p.waiters.Front(); first != nil && first != waiter {
			if err := waitLocked(); err != nil {
				return nil, err
			}
			continue
		}
		// Another lane can become available only on put or a successful dial.
		// With no alternative, bulk preference cannot change the choice. Keep
		// the normal scan for optional expansion, expiration and full lanes.
		if s := p.only; s != nil && p.total >= 2 && s.active > 0 && s.active < mux.MaxStreams && !s.draining && !s.mux.Closed() {
			s.active++
			p.mu.Unlock()
			return s, nil
		}
		var candidates int
		var best *session
		var dead []*session
		bestBulk := false
		dialLimit := 1
		for s := range p.all {
			if s.mux.Closed() || s.active == 0 && (s.draining || time.Since(s.at) >= p.cfg.PoolTimeout) {
				p.removeLocked(s)
				dead = append(dead, s)
				continue
			}
			if s.draining {
				continue
			}
			if s.established.Load() {
				dialLimit = 16
			}
			// Full lanes cannot accept this request. Do not contend with all of
			// their DATA pumps under the pool lock as the pool grows.
			if s.active >= mux.MaxStreams {
				continue
			}
			candidates++
			_, bulk, _ := s.mux.Snapshot()
			if best == nil || bestBulk && !bulk || bestBulk == bulk && s.active < best.active {
				best = s
				bestBulk = bulk
			}
		}
		if len(dead) > 0 {
			leaveQueueLocked()
			p.mu.Unlock()
			for _, s := range dead {
				stopSession(s)
			}
			continue
		}
		if best == nil && dialErr != nil {
			p.mu.Unlock()
			return nil, dialErr
		}
		// Mix real concurrency first. A second TCP lane separates sustained bulk
		// transfer or a busier group from new interactive work.
		wantNew := best == nil || (dialErr == nil && p.total < min(2, p.cfg.MaxConnections) && (bestBulk || best.active >= 4))
		if wantNew && p.dialError != nil && time.Now().Before(p.retryAt) {
			if best == nil {
				err := p.dialError
				p.mu.Unlock()
				return nil, err
			}
			wantNew = false
		}
		// A pending dial will supply eight slots, including its owner's. Size
		// expansion from waiting demand instead of opening a lane per caller.
		demand := p.waiters.Len() + p.dialing
		if waiter == nil {
			demand++
		}
		dialLimit = min(dialLimit, (demand+mux.MaxStreams-1)/mux.MaxStreams)
		if wantNew && p.total < p.cfg.MaxConnections && p.dialing < dialLimit {
			p.total++
			p.dialAttempts++
			p.dialing++
			// A slow optional expansion must not hold up live reusable lanes.
			leaveQueueLocked()
			p.mu.Unlock()
			s, err := p.dial(ctx)
			p.mu.Lock()
			p.dialing--
			p.notifyLocked()
			if err != nil {
				p.total--
				if ctx.Err() == nil && !p.closed {
					// One short, shared cooldown prevents a request burst from
					// repeating the same failing TCP/TLS handshake. No timer or
					// background dial is needed: a later request retries.
					p.retryDelay = min(max(2*p.retryDelay, 100*time.Millisecond), time.Second)
					p.retryAt = time.Now().Add(p.retryDelay + rand.N(p.retryDelay))
					p.dialError = err
				}
				p.mu.Unlock()
				if best != nil && ctx.Err() == nil {
					// Expansion is optional. Recheck the live lanes instead of
					// failing work that the original connection can still carry.
					dialErr = err
					continue
				}
				return nil, err
			}
			if p.closed {
				p.total--
				p.mu.Unlock()
				stopSession(s)
				return nil, net.ErrClosed
			}
			p.dialError, p.retryAt, p.retryDelay = nil, time.Time{}, 0
			s.active = 1
			p.all[s] = true
			p.only = nil
			p.mu.Unlock()
			return s, nil
		}
		if wantNew && p.dialing > 0 && best == nil {
			if err := waitLocked(); err != nil {
				return nil, err
			}
			continue
		}
		if best != nil {
			if candidates == 1 {
				p.only = best
			}
			best.active++
			p.mu.Unlock()
			return best, nil
		}
		p.mu.Unlock()
		return nil, ErrPoolFull
	}
}

// The first OPENED enables expansion before other pending handshakes finish.
func (p *pool) confirm(s *session) {
	if s.established.CompareAndSwap(false, true) {
		p.mu.Lock()
		p.notifyLocked()
		p.mu.Unlock()
	}
}

func (p *pool) drain(s *session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s.draining = true
	p.notifyLocked()
}

func muxOptions(c net.Conn, cfg Config, server bool) mux.Options {
	// Tolerating a quiet application must not extend a blocked shared writer's
	// lifetime. Keep the existing two-minute ceiling, or an explicit shorter one.
	opts := mux.Options{Server: server, Profile: *cfg.Traffic, IdleTimeout: 2 * cfg.PoolTimeout, WriteTimeout: min(cfg.IdleTimeout, 2*time.Minute)}
	if cfg.TLS.RecordPadding {
		opts.Padding = func(limit, records, budget int) error { return transport.RecordBudget(c, limit, records, budget) }
	}
	return opts
}
func (p *pool) dial(ctx context.Context) (*session, error) {
	cfg := p.cfg.Config
	cfg.Traffic = p.traffic.Load()
	ctx, cancel := context.WithTimeout(ctx, p.acquireTimeout())
	defer cancel()
	raw, err := p.cfg.DialContext(ctx, "tcp", p.cfg.Server)
	if err != nil {
		return nil, opError("tunnel dial", err)
	}
	stop := context.AfterFunc(ctx, func() { raw.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	raw.SetDeadline(deadline)
	c, err := p.handshake(ctx, raw)
	if err != nil {
		raw.Close()
		return nil, opError("TLS handshake", err)
	}
	exporter, err := transport.Export(c)
	if err != nil {
		c.Close()
		return nil, err
	}
	auth, err := wire.AuthPayload(p.key, exporter)
	if err != nil {
		c.Close()
		return nil, err
	}
	if err = ctx.Err(); err != nil {
		c.Close()
		return nil, err
	}
	c.SetDeadline(time.Time{})
	var prefix bytes.Buffer
	if err = wire.Write(&prefix, wire.Auth, auth); err != nil {
		c.Close()
		return nil, err
	}
	opts := muxOptions(c, cfg, false)
	opts.OpenTimeout = p.cfg.DialTimeout + p.cfg.HandshakeTimeout
	opts.Prefix = prefix.Bytes()
	m, err := mux.New(c, opts)
	if err != nil {
		c.Close()
		return nil, err
	}
	return &session{mux: m}, nil
}
func (p *pool) put(s *session) {
	p.mu.Lock()
	if !p.all[s] {
		p.mu.Unlock()
		return
	}
	if p.only != s {
		p.only = nil
	}
	s.active--
	if s.active == 0 {
		s.at = time.Now()
	}
	drop := s.mux.Closed() || p.closed || (s.active == 0 && (s.draining || p.idleLocked() > p.cfg.MaxIdle))
	if drop {
		p.removeLocked(s)
	} else {
		p.notifyLocked()
	}
	p.mu.Unlock()
	if drop {
		stopSession(s)
	}
}
func (p *pool) expire() {
	p.mu.Lock()
	var expired []*session
	for s := range p.all {
		if s.mux.Closed() || s.active == 0 && (s.draining || time.Since(s.at) >= p.cfg.PoolTimeout) {
			p.removeLocked(s)
			expired = append(expired, s)
		}
	}
	p.mu.Unlock()
	for _, s := range expired {
		stopSession(s)
	}
}
func (p *pool) close() {
	p.mu.Lock()
	p.closed = true
	p.notifyLocked()
	var all []*session
	for s := range p.all {
		p.removeLocked(s)
		all = append(all, s)
	}
	p.mu.Unlock()
	for _, s := range all {
		stopSession(s)
	}
}
