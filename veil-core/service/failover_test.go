package service

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"veil/core"
	"veil/internal/mux"
)

type openFunc func(context.Context, string) (*core.Stream, error)

func (o openFunc) Open(ctx context.Context, addr string) (*core.Stream, error) { return o(ctx, addr) }

func TestFailoverNoReplay(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		switchPath bool
	}{
		{"target refusal", core.TargetRefused, false},
		{"target timeout", core.TargetTimeout, false},
		{"target DNS", core.TargetDNS, false},
		{"pool full", &core.OpError{Op: "acquire tunnel", Err: core.ErrPoolFull}, false},
		{"caller canceled", context.Canceled, false},
		{"reset", mux.ErrReset, false},
		{"aborted after OPEN", &core.OpError{Op: "open target", Err: io.ErrUnexpectedEOF}, true},
		{"lost OPENED", &core.OpError{Op: "open target", Err: mux.ErrOpenTimeout}, true},
		{"replacement timeout", &core.OpError{Op: "acquire replacement tunnel", Err: context.DeadlineExceeded}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := failover{}
			f.paths[0].client = openFunc(func(context.Context, string) (*core.Stream, error) { return nil, tc.err })
			f.paths[1].client = openFunc(func(context.Context, string) (*core.Stream, error) { t.Fatal("request was replayed"); return nil, nil })
			if _, err := f.Open(t.Context(), "example.org:443"); !errors.Is(err, tc.err) || f.status().UsingBackup != tc.switchPath {
				t.Fatalf("err=%v state=%+v", err, f.status())
			}
		})
	}
}

func TestFailoverCoalescesRecovery(t *testing.T) {
	var primary, backup atomic.Int32
	entered, release := make(chan struct{}), make(chan struct{})
	f := failover{}
	f.paths[0].client = openFunc(func(ctx context.Context, _ string) (*core.Stream, error) {
		if primary.Add(1) == 1 {
			return nil, &core.OpError{Op: "acquire tunnel", Err: io.EOF}
		}
		close(entered)
		select {
		case <-release:
			return &core.Stream{}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})
	f.paths[1].client = openFunc(func(context.Context, string) (*core.Stream, error) { backup.Add(1); return &core.Stream{}, nil })
	call := func() {
		if _, err := f.Open(t.Context(), "example.org:443"); err != nil {
			t.Error(err)
		}
	}
	call()
	if s := f.status(); !s.UsingBackup || s.Switches != 1 || s.PrimaryRetryMS < 29000 {
		t.Fatal(s)
	}
	f.paths[0].retryAt = time.Time{}
	var probe, wg sync.WaitGroup
	probe.Go(call)
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("primary not tried")
	}
	for range 256 {
		wg.Go(call)
	}
	wg.Wait()
	close(release)
	probe.Wait()
	// A late failure from the previous generation cannot undo recovery.
	f.finish(0, 0, io.EOF, false)
	if s := f.status(); primary.Load() != 2 || backup.Load() != 257 || s.UsingBackup || s.Switches != 2 {
		t.Fatalf("primary=%d backup=%d state=%+v", primary.Load(), backup.Load(), s)
	}
}

func TestBothRelaysUnavailable(t *testing.T) {
	var attempts atomic.Int32
	fail := openFunc(func(context.Context, string) (*core.Stream, error) {
		attempts.Add(1)
		return nil, &core.OpError{Op: "acquire tunnel", Err: io.EOF}
	})
	f := failover{paths: [2]relayPath{{client: fail}, {client: fail}}}
	c := new(Connection)
	for i := range 1025 {
		_, err := f.Open(t.Context(), "example.org:443")
		if i == 0 && !errors.Is(err, io.EOF) || i > 0 && err != errRelayCooldown {
			t.Fatalf("request %d returned %v", i, err)
		}
		c.failure(err)
	}
	if d := c.history.snapshot(1024, nil); d.Sequence != 1 {
		t.Fatalf("suppressed calls inflated diagnostic count: %d", d.Sequence)
	}
	if s := f.status(); attempts.Load() != 2 || s.Suppressed != 1024 || !s.BothUnavailable || s.PrimaryRetryMS > 10000 || s.BackupRetryMS > 1000 {
		t.Fatalf("attempts=%d state=%+v", attempts.Load(), s)
	}
	f.paths[1].retryAt = time.Time{}
	f.Open(t.Context(), "example.org:443")
	if attempts.Load() != 3 {
		t.Fatal("missing bounded recovery attempt")
	}
}

func TestConnectionBackupRelay(t *testing.T) {
	st, ct := settings(t, "tls")
	server := Config{Role: "server", Secret: testKey, TLS: st}
	_, exit := start(t, server)
	spare, addr := start(t, server)
	cfg := Config{Role: "client", Server: exit, Secret: testKey, TLS: ct}
	primary, backup := cfg, cfg
	primary.Server = connectionAddress(t)
	backup.Server = addr
	c, err := OpenConnectionWithBackup(cfg, []Inlet{{"mixed", "127.0.0.1:0"}}, &primary, &backup)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dst := target(t, func(n net.Conn) { b, _ := io.ReadAll(n); writeAll(n, b) })
	held, err := socksDial(c.Inlets()[0].Listen, dst)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	s := c.Snapshot()
	if !s.Failover.UsingBackup || s.Failover.BackupPool.Streams != 1 || s.Stats.ActiveStreams != 1 || spare.Stats.Authenticated.Load() != 1 {
		t.Fatalf("backup not carrying request: %+v", s)
	}
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	defer origin.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := c.ProbeHTTP(ctx, origin.URL); err != nil {
		t.Fatal(err)
	}
	if c.Snapshot().Diagnostics.Pool.DialAttempts != 1 {
		t.Fatal("probe ignored cooldown")
	}
	var recovered Runtime
	server.Listen = primary.Server
	if err := recovered.Start(server); err != nil {
		t.Fatal(err)
	}
	defer recovered.Close()
	// Advance the admission clock past both the relay and inner pool backoffs.
	await(t, func() bool {
		s := c.Snapshot()
		return s.Relay.Diagnostics.Pool.RetryAfterMillis == 0 && s.Diagnostics.Pool.RetryAfterMillis == 0
	})
	c.routes.mu.Lock()
	c.routes.paths[0].retryAt = time.Time{}
	c.routes.mu.Unlock()
	fresh, err := connectBenchmark(c.Inlets()[0].Listen, dst)
	if err != nil {
		t.Fatal(err)
	}
	halfEcho(t, fresh)
	if s := c.Snapshot(); s.Failover.UsingBackup || s.Failover.Switches != 2 || recovered.Snapshot().Stats.Authenticated != 1 {
		t.Fatalf("primary did not recover: %+v", s)
	}
	halfEcho(t, held)
	await(t, func() bool { return c.Snapshot().Stats.ActiveStreams == 0 })
	c.Close()
	if s := c.Snapshot(); s.Relay.State != "stopped" || s.BackupRelay.State != "stopped" || s.Failover.BackupPool.Total != 0 || s.Diagnostics.Pool.Total != 0 {
		t.Fatalf("leaked route: %+v", s)
	}
}

func BenchmarkFailedRelayBurst(b *testing.B) {
	var attempts int
	fail := openFunc(func(context.Context, string) (*core.Stream, error) {
		attempts++
		return nil, &core.OpError{Op: "acquire tunnel", Err: io.EOF}
	})
	b.ReportAllocs()
	for b.Loop() {
		c := new(Connection)
		f := failover{paths: [2]relayPath{{client: fail}, {client: fail}}}
		for range 1024 {
			_, err := f.Open(b.Context(), "example.org:443")
			if err == nil {
				b.Fatal("unexpected success")
			}
			c.failure(err)
		}
	}
	b.ReportMetric(float64(attempts)/float64(b.N), "opens/burst")
}

// The primary accepts TCP but never answers TLS. A burst must not pay one
// handshake timeout per caller, and shutdown must cancel the stalled relay.
func TestBackupRelayStalledHandshakeBurst(t *testing.T) {
	st, ct := settings(t, "tls")
	server := Config{Role: "server", Secret: testKey, TLS: st}
	_, exit := start(t, server)
	_, addr := start(t, server)
	var stalled atomic.Int32
	cfg := Config{Role: "client", Server: exit, Secret: testKey, TLS: ct}
	primary, backup := cfg, cfg
	primary.Server = target(t, func(c net.Conn) { stalled.Add(1); io.Copy(io.Discard, c) })
	backup.Server = addr
	c, err := OpenConnectionWithBackup(cfg, []Inlet{{"mixed", "127.0.0.1:0"}}, &primary, &backup)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dst := target(t, func(n net.Conn) { io.Copy(n, n) })
	local := c.Inlets()[0].Listen
	before := time.Now()
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			conn, err := socksDial(local, dst)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			if _, err := conn.Write([]byte("ping")); err != nil {
				t.Error(err)
				return
			}
			var reply [4]byte
			if _, err := io.ReadFull(conn, reply[:]); err != nil || string(reply[:]) != "ping" {
				t.Errorf("echo=%q err=%v", reply, err)
			}
		})
	}
	wg.Wait()
	s := c.Snapshot()
	elapsed := time.Since(before)
	t.Logf("32 concurrent SOCKS requests in %s, primary physical dials=%d, switches=%d", elapsed, stalled.Load(), s.Failover.Switches)
	if elapsed >= 7*time.Second || stalled.Load() != 1 || !s.Failover.UsingBackup || s.Failover.Switches != 1 {
		t.Fatal("unexpected stalled handshake behavior")
	}
}

func TestBackupRelayCanceledRequest(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	f := failover{}
	f.paths[0].client = openFunc(func(context.Context, string) (*core.Stream, error) {
		cancel()
		return nil, &core.OpError{Op: "acquire tunnel", Err: context.DeadlineExceeded}
	})
	f.paths[1].client = openFunc(func(context.Context, string) (*core.Stream, error) {
		t.Fatal("canceled request retried")
		return nil, nil
	})
	if _, err := f.Open(ctx, "test:80"); err == nil || f.status().Switches != 0 {
		t.Fatal("cancellation changed route")
	}
}

// Include both TLS layers, a mixed inlet and a real target. The idle backup
// should not initiate network requests while the primary works.
func BenchmarkRelayShort(b *testing.B) {
	st, ct := settings(b, "tls")
	server := Config{Role: "server", Secret: testKey, TLS: st}
	_, exit := start(b, server)
	_, addr := start(b, server)
	spare, backupAddr := start(b, server)
	cfg := Config{Role: "client", Server: exit, Secret: testKey, TLS: ct}
	primary, backup := cfg, cfg
	primary.Server, backup.Server = addr, backupAddr
	dst := target(b, func(n net.Conn) { io.Copy(n, n) })
	for _, tc := range []struct {
		name   string
		backup *Config
	}{{"single", nil}, {"redundant", &backup}} {
		b.Run(tc.name, func(b *testing.B) {
			c, err := OpenConnectionWithBackup(cfg, []Inlet{{"mixed", "127.0.0.1:0"}}, &primary, tc.backup)
			if err != nil {
				b.Fatal(err)
			}
			defer c.Close()
			local := c.Inlets()[0].Listen
			echo := func() {
				n, err := socksDial(local, dst)
				if err != nil {
					b.Fatal(err)
				}
				defer n.Close()
				if _, err = n.Write([]byte("ping")); err != nil {
					b.Fatal(err)
				}
				if err = n.CloseWrite(); err != nil {
					b.Fatal(err)
				}
				if buf, err := io.ReadAll(n); err != nil || string(buf) != "ping" {
					b.Fatalf("echo=%q err=%v", buf, err)
				}
			}
			echo()
			b.ReportAllocs()
			for b.Loop() {
				echo()
			}
			if spare.Stats.Accepted.Load() != 0 {
				b.Fatal("unnecessary backup dial")
			}
		})
	}
}

func TestBackupAfterEstablishedRelayBlackhole(t *testing.T) {
	st, ct := settings(t, "tls")
	server := Config{Role: "server", Secret: testKey, TLS: st}
	_, exit := start(t, server)
	spare, addr := start(t, server)
	relay, err := core.NewServer(core.ServerConfig{Config: core.Config{Secret: testKey, TLS: st}})
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan *blackholeConn, 4)
	broken, _ := startHandler(t, func(ctx context.Context, n net.Conn) error {
		wire := &blackholeConn{Conn: n}
		accepted <- wire
		return relay.Handle(ctx, wire)
	})
	cfg := Config{Role: "client", Server: exit, Secret: testKey, TLS: ct, HandshakeSeconds: 1, DialSeconds: 1}
	primary, backup := cfg, cfg
	primary.Server, backup.Server = broken, addr
	c, err := OpenConnectionWithBackup(cfg, []Inlet{{"mixed", "127.0.0.1:0"}}, &primary, &backup)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dst := target(t, func(n net.Conn) { p, _ := io.ReadAll(n); writeAll(n, p) })
	local := c.Inlets()[0].Listen
	echo := func() {
		n, err := socksDial(local, dst)
		if err != nil {
			t.Fatal(err)
		}
		halfEchoPayload(t, n, []byte("intact"))
	}
	echo()
	await(t, func() bool { return c.Snapshot().Stats.ActiveStreams == 0 })
	(<-accepted).drop.Store(true)
	if n, err := socksDial(local, dst); err == nil {
		n.Close()
		t.Fatal("stalled OPEN was replayed")
	}
	if spare.Stats.Accepted.Load() != 0 || !c.Snapshot().Failover.UsingBackup {
		t.Fatal("expected a route change only for future requests")
	}
	echo()
	if spare.Stats.Authenticated.Load() != 1 {
		t.Fatal("new request did not reach backup")
	}
}
