// Package core implements Veil TCP streams without listener, UI or host policy.
package core

import (
	"context"
	"errors"
	"net"
	"slices"
	"sync/atomic"
	"time"
	"veil/internal/mux"
	"veil/internal/transport"
)

// TLSConfig selects the existing TLS 1.3 or REALITY transport.
type TLSConfig = transport.Settings
type TrafficProfile = mux.Profile
type TrafficRange = mux.Range

// Defaults retain a recently used lane across quiet browsing periods and let
// established streams stay silent without mistaking silence for peer failure.
const (
	DefaultMaxConnections = 128
	DefaultIdleTimeout    = 30 * time.Minute
	DefaultPoolTimeout    = 5 * time.Minute
)

// DialFunc must honor ctx and return a connection supporting TCP half-close.
// Client hooks can bind/protect sockets; server hooks can apply destination policy.
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)

// The default net.Dialer already enforces its timeout. Only injected dialers
// need an outer deadline; wrapping both would allocate duplicate timers.
func withDialTimeout(dial DialFunc, timeout time.Duration) DialFunc {
	if dial == nil {
		return (&net.Dialer{Timeout: timeout}).DialContext
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		return dial(ctx, network, address)
	}
}

// Config is copied at construction. Zero values select the CLI's defaults.
// MaxConnections/MaxIdle bound the client pool; listener limits are separate.
type Config struct {
	Secret                                                  string
	TLS                                                     TLSConfig
	Traffic                                                 *TrafficProfile
	MaxConnections, MaxIdle                                 int
	HandshakeTimeout, DialTimeout, IdleTimeout, PoolTimeout time.Duration
}

type ClientConfig struct {
	Config
	Server      string
	DialContext DialFunc
	// AcquireTimeout optionally shortens queue and TCP/TLS setup for redundant paths.
	AcquireTimeout time.Duration
}

// FallbackFunc handles an unauthenticated, decrypted ordinary TLS stream.
// c starts with every consumed authentication byte; protocol is negotiated ALPN.
// Negotiated h2 is dispatched immediately, without reading Veil authentication.
// The caller must synchronously honor ctx and enforce its own IO/resource bounds.
// Server.Handle retains connection ownership and closes c when ctx is canceled.
// It is available only in ordinary TLS mode, never for REALITY.
type FallbackFunc func(ctx context.Context, c net.Conn, protocol string) error

// Fallback declares the protocols implemented by Handler. Empty Protocols
// means HTTP/1.1 only. The server copies the declaration at construction.
type Fallback struct {
	Handler   FallbackFunc
	Protocols []string
}

type ServerConfig struct {
	Config
	DialContext DialFunc
	Fallback    *Fallback
}

// Stats contains monotonic counters. Core updates Completed, Authenticated and
// server stream failures; a listener runner counts accepts and connection failures.
// Do not copy Stats after use.
type Stats struct {
	Accepted, Rejected, Completed, Failed, Authenticated atomic.Uint64
	ActiveConnections, ActiveStreams                     atomic.Int64
}

func (c *Config) defaults() error {
	if c.MaxConnections == 0 {
		c.MaxConnections = DefaultMaxConnections
	}
	if c.MaxIdle == 0 {
		c.MaxIdle = min(8, c.MaxConnections)
	}
	if c.HandshakeTimeout == 0 {
		c.HandshakeTimeout = 10 * time.Second
	}
	if c.DialTimeout == 0 {
		c.DialTimeout = 10 * time.Second
	}
	if c.IdleTimeout == 0 {
		c.IdleTimeout = DefaultIdleTimeout
	}
	if c.PoolTimeout == 0 {
		c.PoolTimeout = DefaultPoolTimeout
	}
	if c.MaxConnections < 1 || c.MaxConnections > 4096 || c.MaxIdle < 0 || c.MaxIdle > c.MaxConnections {
		return errors.New("invalid connection or pool limits")
	}
	for _, v := range []time.Duration{c.HandshakeTimeout, c.DialTimeout, c.IdleTimeout, c.PoolTimeout} {
		if v < time.Millisecond || v > 24*time.Hour {
			return errors.New("timeouts must be 1ms..24h")
		}
	}
	c.TLS.Fingerprints = slices.Clone(c.TLS.Fingerprints)
	p := mux.DefaultProfile()
	if c.Traffic != nil {
		p = *c.Traffic
	}
	if err := p.Validate(); err != nil {
		return err
	}
	c.Traffic = &p
	return nil
}
