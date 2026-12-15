package core

import (
	"context"
	"errors"
	"net"
	"time"
	"veil/internal/mux"
	"veil/internal/transport"
	"veil/internal/wire"
)

// Client owns one bounded connection pool, shared by any number of inbounds.
// Each physical TLS connection carries independently flow-controlled streams.
type Client struct {
	cfg    ClientConfig
	pool   *pool
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	Stats  Stats
}

func NewClient(cfg ClientConfig) (*Client, error) {
	if err := cfg.Config.defaults(); err != nil {
		return nil, err
	}
	if _, _, err := net.SplitHostPort(cfg.Server); err != nil {
		return nil, err
	}
	cfg.DialContext = withDialTimeout(cfg.DialContext, cfg.DialTimeout)
	key, err := transport.DecodeKey(cfg.Secret)
	if err != nil {
		return nil, err
	}
	h, err := transport.Client(cfg.TLS)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	c := &Client{cfg: cfg, pool: newPool(cfg, key, h), ctx: ctx, cancel: cancel, done: make(chan struct{})}
	go c.expire()
	return c, nil
}

func (c *Client) expire() {
	defer close(c.done)
	tick := time.NewTicker(min(c.cfg.PoolTimeout/2, 5*time.Second))
	defer tick.Stop()
	for {
		select {
		case <-c.ctx.Done():
			c.pool.close()
			return
		case <-tick.C:
			c.pool.expire()
		}
	}
}

// Close is idempotent. It aborts pending opens and active streams, closes idle
// connections and joins pool maintenance. Callers join their own Relay/Handle calls.
func (c *Client) Close() error { c.cancel(); <-c.done; return nil }

// SetTrafficProfile affects subsequent physical connections only.
func (c *Client) SetTrafficProfile(p TrafficProfile) error {
	if err := p.Validate(); err != nil {
		return err
	}
	c.pool.traffic.Store(&p)
	return nil
}

// PoolStats is a consistent snapshot; Total includes in-progress dials.
type PoolStats struct {
	Total              int    `json:"total"`
	Idle               int    `json:"idle"`
	Streams            int    `json:"streams"`
	Dialing            bool   `json:"dialing"`
	DialingConnections int    `json:"dialing_connections"`
	Waiting            int    `json:"waiting"`
	Limit              int    `json:"limit"`
	Draining           int    `json:"draining,omitempty"`
	RetryAfterMillis   int64  `json:"retry_after_ms,omitempty"`
	DialAttempts       uint64 `json:"dial_attempts"`
	OpenRetries        uint64 `json:"open_retries"`
}

func (c *Client) PoolStats() PoolStats {
	c.pool.mu.Lock()
	defer c.pool.mu.Unlock()
	p := PoolStats{Total: c.pool.total, Idle: c.pool.idleLocked(), Dialing: c.pool.dialing > 0, DialingConnections: c.pool.dialing, Waiting: c.pool.waiters.Len(), Limit: c.cfg.MaxConnections, DialAttempts: c.pool.dialAttempts, OpenRetries: c.pool.openRetries}
	if c.pool.dialError != nil {
		p.RetryAfterMillis = int64(max(0, (time.Until(c.pool.retryAt)+time.Millisecond-1)/time.Millisecond))
	}
	for s := range c.pool.all {
		p.Streams += s.active
		if s.draining {
			p.Draining++
		}
	}
	return p
}

const acquireTunnel = "acquire tunnel"

// BeforeOpen reports whether Client.Open failed obtaining its initial tunnel.
// No OPEN was sent for this request, including on a replacement session.
func BeforeOpen(err error) bool {
	op, ok := err.(*OpError)
	return ok && op.Op == acquireTunnel
}

// Open waits for remote OPENED. ctx governs the entire stream lifetime, not
// just dialing. The caller must Close the stream even if it never calls Relay.
func (c *Client) Open(ctx context.Context, address string) (*Stream, error) {
	payload, err := wire.EncodeAddress(address)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	stopClient := context.AfterFunc(c.ctx, cancel)
	if c.ctx.Err() != nil {
		cancel()
	}
	channel, err := c.pool.get(ctx)
	if err != nil {
		stopClient()
		cancel()
		return nil, opError(acquireTunnel, err)
	}
	stream, err := channel.mux.Open(ctx, payload)
	// A reused transport can die between pool selection and OPENED. At this
	// point the caller has neither received a stream nor sent application DATA.
	// Replace it once; never retry a fresh/auth-failing lane, an explicit target
	// failure, caller cancellation, or an OPEN timeout on a still-live session.
	if retryableOpen(channel, err) && ctx.Err() == nil {
		c.pool.put(channel)
		c.pool.mu.Lock()
		c.pool.openRetries++
		c.pool.mu.Unlock()
		channel, err = c.pool.get(ctx)
		if err != nil {
			stopClient()
			cancel()
			return nil, opError("acquire replacement tunnel", err)
		}
		stream, err = channel.mux.Open(ctx, payload)
	}
	if err != nil {
		if errors.Is(err, mux.ErrOpenTimeout) && ctx.Err() == nil {
			c.pool.drain(channel)
		}
		c.pool.put(channel)
		stopClient()
		cancel()
		var failure mux.OpenError
		if errors.As(err, &failure) {
			err = wire.OpenFailure(failure)
		}
		return nil, opError("open target", err)
	}
	c.pool.confirm(channel)
	c.Stats.ActiveStreams.Add(1)
	s := &Stream{client: c, channel: stream, session: channel, ctx: ctx, cancel: cancel, stopClient: stopClient}
	s.mu.Lock()
	s.stop = context.AfterFunc(ctx, func() { s.Close() })
	s.mu.Unlock()
	if err = ctx.Err(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

func retryableOpen(s *session, err error) bool {
	if err == nil || !s.established.Load() || s.mux.Err() == nil {
		return false
	}
	// Keep errors.As' escaping destination off the successful open path.
	var target mux.OpenError
	return !errors.As(err, &target) && !errors.Is(err, mux.ErrProtocol) && !errors.Is(err, mux.ErrOpenTimeout)
}
