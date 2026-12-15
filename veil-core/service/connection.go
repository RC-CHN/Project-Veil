package service

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"
	"veil/core"
	"veil/inbound"
)

// Inlet is a local proxy listener. All inlets share the same route selection and pools.
type Inlet struct {
	Protocol string `json:"protocol"`
	Listen   string `json:"listen"`
}

type proxyListener struct {
	inlet   Inlet
	handler atomic.Pointer[inbound.Handler]
	cancel  context.CancelFunc
	done    chan struct{}
}

type connectionPath struct {
	client *core.Client
	relay  Runtime
}

// Connection owns its listeners and an independent pool for each path.
// The owner serializes SetInlets and Close; snapshots and probes may run concurrently.
type Connection struct {
	connectionPath
	backup    *connectionPath
	routes    *failover
	opener    inbound.Opener
	ctx       context.Context
	cfg       Config
	listeners map[string]*proxyListener
	mu        sync.Mutex
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	inlets    []Inlet
	history   errorHistory
}

func clientSettings(c Config) core.ClientConfig {
	return core.ClientConfig{Server: c.Server, Config: core.Config{
		Secret: c.Secret, TLS: c.TLS, Traffic: c.Traffic, MaxConnections: c.MaxConnections, MaxIdle: c.MaxIdle,
		HandshakeTimeout: sec(c.HandshakeSeconds), DialTimeout: sec(c.DialSeconds), IdleTimeout: sec(c.IdleSeconds), PoolTimeout: sec(c.PoolSeconds),
	}}
}

func OpenConnection(cfg Config, inlets []Inlet, relay *Config) (*Connection, error) {
	return OpenConnectionWithBackup(cfg, inlets, relay, nil)
}

// OpenConnectionWithBackup enables failover only for an explicit second relay.
func OpenConnectionWithBackup(cfg Config, inlets []Inlet, relay, backup *Config) (*Connection, error) {
	if backup != nil && relay == nil {
		return nil, errors.New("backup requires a primary relay")
	}
	if cfg.Role != "client" || cfg.Target != "" {
		return nil, errors.New("connection requires a proxy client")
	}
	if err := cfg.Defaults(); err != nil {
		return nil, err
	}
	c := &Connection{}
	c.history.started = time.Now().UTC()
	if err := c.connectionPath.start(cfg, relay, backup != nil); err != nil {
		return nil, err
	}
	c.opener = c.client
	if backup != nil {
		c.backup = &connectionPath{}
		if err := c.backup.start(cfg, backup, true); err != nil {
			c.client.Close()
			c.relay.Close()
			return nil, fmt.Errorf("backup: %w", err)
		}
		c.routes = &failover{paths: [2]relayPath{{client: c.client}, {client: c.backup.client}}}
		c.opener = c.routes
	}
	c.ctx, c.cancel = context.WithCancel(context.Background())
	c.cfg = cfg
	c.listeners = map[string]*proxyListener{}
	if err := c.SetInlets(inlets); err != nil {
		c.Close()
		return nil, err
	}
	return c, nil
}

func (c *connectionPath) start(cfg Config, relay *Config, redundant bool) error {
	if relay != nil {
		r := *relay
		r.Role = "client"
		r.Listen = "127.0.0.1:0"
		r.Target = cfg.Server
		r.Inbound = ""
		if err := c.relay.Start(r); err != nil {
			return fmt.Errorf("relay: %w", err)
		}
		cfg.Server = c.relay.Snapshot().Listen
	}
	settings := clientSettings(cfg)
	if redundant {
		settings.AcquireTimeout = 3 * time.Second
	}
	client, err := core.NewClient(settings)
	if err != nil {
		c.relay.Close()
		return err
	}
	c.client = client
	return nil
}

// SetInlets changes listeners without closing the shared client pool. New binds
// are prepared first; stopping one listener joins only its own handlers.
func (c *Connection) SetInlets(inlets []Inlet) error {
	staged := map[string]net.Listener{}
	handlers := map[string]inbound.Handler{}
	rollback := func() {
		for _, ln := range staged {
			ln.Close()
		}
	}
	for _, entry := range inlets {
		if _, duplicate := handlers[entry.Listen]; duplicate {
			rollback()
			return errors.New("duplicate listener address")
		}
		var h inbound.Handler
		switch entry.Protocol {
		case "socks":
			h = inbound.SOCKS5(c.opener, sec(c.cfg.HandshakeSeconds))
		case "http":
			h = inbound.HTTP(c.opener, sec(c.cfg.HandshakeSeconds))
		case "mixed":
			h = inbound.Mixed(c.opener, sec(c.cfg.HandshakeSeconds))
		default:
			rollback()
			return errors.New("invalid inlet protocol")
		}
		handlers[entry.Listen] = h
		if c.listeners[entry.Listen] == nil {
			ln, err := inbound.Listen(entry.Listen)
			if err != nil {
				rollback()
				return err
			}
			staged[entry.Listen] = ln
		}
	}
	for addr, entry := range c.listeners {
		if _, keep := handlers[addr]; !keep {
			entry.cancel()
			<-entry.done
			delete(c.listeners, addr)
		}
	}
	var actual []Inlet
	for _, entry := range inlets {
		h := handlers[entry.Listen]
		if old := c.listeners[entry.Listen]; old != nil {
			old.handler.Store(&h)
			old.inlet.Protocol = entry.Protocol
			actual = append(actual, old.inlet)
			continue
		}
		ln := staged[entry.Listen]
		ctx, cancel := context.WithCancel(c.ctx)
		listener := &proxyListener{inlet: Inlet{entry.Protocol, ln.Addr().String()}, cancel: cancel, done: make(chan struct{})}
		listener.handler.Store(&h)
		c.listeners[entry.Listen] = listener
		actual = append(actual, listener.inlet)
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			defer close(listener.done)
			err := inbound.Serve(ctx, ln, func(ctx context.Context, n net.Conn) error { return (*listener.handler.Load())(ctx, n) }, inbound.ServeOptions{MaxConnections: c.cfg.MaxInboundConnections, Stats: &c.client.Stats, OnError: c.failure})
			if err != nil {
				c.failure(err)
			}
		}()
	}
	c.mu.Lock()
	c.inlets = actual
	c.mu.Unlock()
	return nil
}

func (c *Connection) failure(err error) {
	// The inlet still counts failed requests. A suppressed retry has no new
	// network error and is already counted by FailoverStatus.Suppressed.
	if err != errRelayCooldown {
		c.history.record(err)
	}
}
func (c *Connection) Close() {
	if c.cancel != nil {
		c.cancel()
	}
	if c.client != nil {
		c.client.Close()
	}
	if c.backup != nil {
		c.backup.client.Close()
	}
	c.wg.Wait()
	c.relay.Close()
	if c.backup != nil {
		c.backup.relay.Close()
	}
}
func (c *Connection) Snapshot() Snapshot {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := Snapshot{State: "running", Role: "client"}
	if c.ctx.Err() != nil {
		s.State = "stopped"
	}
	s.withDiagnostics(&c.history, c.cfg.MaxInboundConnections, c.client)
	if r := c.relay.Snapshot(); r.Role != "" {
		s.Relay = &r
	}
	if len(c.inlets) > 0 {
		s.Listen = c.inlets[0].Listen
	}
	a := &c.client.Stats
	s.Stats = counters(a)
	if c.backup != nil {
		r := c.backup.relay.Snapshot()
		s.BackupRelay = &r
		s.Failover = c.routes.status()
		s.Failover.BackupPool = c.backup.client.PoolStats()
		s.Stats.ActiveStreams += c.backup.client.Stats.ActiveStreams.Load()
		s.Stats.Completed += c.backup.client.Stats.Completed.Load()
	}
	return s
}
func (c *Connection) Inlets() []Inlet {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Inlet(nil), c.inlets...)
}

// ProbeHTTP measures an HTTPS request through this client's actual tunnel pool.
// The temporary proxy is loopback-only and always joined before returning.
func (c *Connection) ProbeHTTP(ctx context.Context, target string) error {
	ln, err := inbound.Listen("127.0.0.1:0")
	if err != nil {
		return err
	}
	proxy, _ := url.Parse("http://" + ln.Addr().String())
	serveCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		inbound.Serve(serveCtx, ln, inbound.HTTP(c.opener, 8*time.Second), inbound.ServeOptions{})
	}()
	defer func() { cancel(); ln.Close(); <-done }()
	transport := &http.Transport{Proxy: http.ProxyURL(proxy), DisableKeepAlives: true, MaxResponseHeaderBytes: 16 << 10}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Cache-Control", "no-cache")
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusNoContent {
		return fmt.Errorf("expected HTTP 204, received %d", response.StatusCode)
	}
	return nil
}
