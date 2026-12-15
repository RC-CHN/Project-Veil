package inbound

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"strings"
	"time"
	"veil/core"
	"veil/internal/wire"
)

// Return negotiation storage after its last read, including any pipelined data.
// Reset drops the previous connection; the fixed cache bounds retained capacity.
var proxyReaders = make(chan *bufio.Reader, 32)

var connectOK = []byte("HTTP/1.1 200 Connection Established\r\n\r\n")

func takeProxyReader(r io.Reader) *bufio.Reader {
	select {
	case b := <-proxyReaders:
		b.Reset(r)
		return b
	default:
		return bufio.NewReader(r)
	}
}

func putProxyReader(b *bufio.Reader) {
	b.Reset(nil)
	select {
	case proxyReaders <- b:
	default:
	}
}

type readerConn struct {
	net.Conn
	reader io.Reader
}

func (c *readerConn) Read(b []byte) (int, error) { return c.reader.Read(b) }
func (c *readerConn) CloseWrite() error {
	if w, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return w.CloseWrite()
	}
	return errors.New("inbound connection does not support half-close")
}

// HTTP accepts HTTPS CONNECT tunnels and absolute-form HTTP requests. Plain
// HTTP uses one request per local connection; bodies stream with backpressure.
func HTTP(client *core.Client, timeout time.Duration) Handler {
	return httpProxy(client, timeout, false)
}

// Mixed accepts SOCKS5 and HTTP on one listener, sharing the same client pool.
func Mixed(client *core.Client, timeout time.Duration) Handler {
	return httpProxy(client, timeout, true)
}

func httpProxy(client *core.Client, timeout time.Duration, mixed bool) Handler {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	return func(ctx context.Context, local net.Conn) error {
		defer local.Close()
		stop := context.AfterFunc(ctx, func() { local.Close() })
		defer stop()
		local.SetDeadline(time.Now().Add(timeout))
		const maxHeader = 64 << 10
		limited := &io.LimitedReader{R: local, N: maxHeader + 1}
		reader := takeProxyReader(limited)
		if mixed {
			first, err := reader.Peek(1)
			if err != nil {
				putProxyReader(reader)
				return err
			}
			local.SetDeadline(time.Now().Add(timeout))
			if first[0] == 5 {
				limited.N = math.MaxInt64
				return serveSOCKS5(ctx, local, reader, client, timeout)
			}
		}
		req, err := http.ReadRequest(reader)
		if err != nil || maxHeader+1-limited.N-int64(reader.Buffered()) > maxHeader {
			putProxyReader(reader)
			httpFailure(local, http.StatusBadRequest)
			return errors.New("invalid or oversized HTTP proxy header")
		}
		limited.N = math.MaxInt64
		connect := req.Method == http.MethodConnect
		relayConn := local
		// A TCP CONNECT with no read-ahead can relay directly. Request bodies
		// and pipelined tunnel bytes still depend on the negotiation reader.
		_, tcp := local.(*net.TCPConn)
		if connect && tcp && reader.Buffered() == 0 {
			putProxyReader(reader)
		} else {
			defer putProxyReader(reader)
			if connect {
				relayConn = &readerConn{Conn: local, reader: reader}
			}
		}
		address := req.URL.Host
		if connect {
			if req.ContentLength > 0 || len(req.TransferEncoding) != 0 {
				httpFailure(local, http.StatusBadRequest)
				return errors.New("CONNECT must not contain a request body")
			}
		} else {
			if req.URL.Scheme != "http" || req.URL.Hostname() == "" || req.URL.User != nil {
				httpFailure(local, http.StatusBadRequest)
				return errors.New("HTTP proxy requires an absolute http URL or CONNECT")
			}
			if req.URL.Port() == "" {
				address = net.JoinHostPort(req.URL.Hostname(), "80")
			}
		}
		if _, err := wire.EncodeAddress(address); err != nil {
			httpFailure(local, http.StatusBadRequest)
			return err
		}
		stream, err := client.Open(ctx, address)
		// CONNECT, errors and 100 Continue must survive a slow remote OPEN.
		local.SetWriteDeadline(time.Now().Add(timeout))
		if err != nil {
			httpFailure(local, http.StatusBadGateway)
			return err
		}
		defer stream.Close()
		if connect {
			if _, err := local.Write(connectOK); err != nil {
				return err
			}
			local.SetDeadline(time.Time{})
			return stream.Relay(relayConn)
		}
		// The local proxy, rather than the destination, handles Expect. This
		// avoids a deadlock when the client waits for 100 before sending a body.
		if strings.EqualFold(req.Header.Get("Expect"), "100-continue") {
			if _, err := io.WriteString(local, "HTTP/1.1 100 Continue\r\n\r\n"); err != nil {
				return err
			}
			req.Header.Del("Expect")
		}
		for _, value := range req.Header.Values("Connection") {
			for _, name := range strings.Split(value, ",") {
				req.Header.Del(strings.TrimSpace(name))
			}
		}
		for _, name := range []string{"Connection", "Proxy-Connection", "Proxy-Authorization", "Keep-Alive", "Upgrade", "TE"} {
			req.Header.Del(name)
		}
		req.Close = true
		req.Host = req.URL.Host
		req.RequestURI = ""
		local.SetDeadline(time.Time{})
		body, writer := io.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer req.Body.Close()
			writer.CloseWithError(req.Write(writer))
		}()
		defer func() {
			body.Close()
			local.Close()
			<-done
		}()
		return stream.Relay(&readerConn{Conn: local, reader: body})
	}
}

func httpFailure(conn net.Conn, status int) {
	fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nConnection: close\r\nContent-Length: 0\r\n\r\n", status, http.StatusText(status))
}
