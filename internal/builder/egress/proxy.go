// Package egress is the one way out of a build container: an HTTP CONNECT proxy in the builder that tunnels port 443
// of a short list of names, and a relay that the container runs to reach the proxy's Unix socket (the container has no
// network at all).
//
// The proxy looks up the name itself, checks every address it got against the denied ranges, and then dials the
// address it checked, as an address and not as a name, so a second answer of an author's DNS server changes nothing.
package egress

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// tunnelPort is the one port a build may reach, as the literal text of a request.
	tunnelPort = "443"

	maxRequestBytes = 8 << 10
	maxDialAddrs    = 4
)

// Resolver looks a name up.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// Dialer connects to an address that the proxy has already checked.
type Dialer func(ctx context.Context, addr netip.AddrPort) (net.Conn, error)

// Options configures a proxy. The zero value of a limit takes its default.
type Options struct {
	// Hosts are the names a build may reach, each in its one spelling: lower case, no dot at the end, no port.
	Hosts    []string
	Resolver Resolver
	Dial     Dialer
	// SelfAddrs lists the server's own addresses; an error refuses every dial. Empty means the interfaces of the machine.
	SelfAddrs func() ([]netip.Addr, error)
	Logger    *slog.Logger

	// MaxConns caps connections at once, MaxBytes the bytes in both directions over the proxy's life,
	// MaxTunnelTime the life of one tunnel, IdleTimeout the time a tunnel may be silent, DialTimeout the time to
	// resolve and connect, HeaderTimeout the time to send the CONNECT line.
	MaxConns      int
	MaxBytes      int64
	MaxTunnelTime time.Duration
	IdleTimeout   time.Duration
	DialTimeout   time.Duration
	HeaderTimeout time.Duration
}

// Stats counts what the proxy did. A refusal is counted by its reason, so the builder can say "host not allowed"
// without reading anything an author wrote.
type Stats struct {
	Tunnels        int64
	Bytes          int64
	RefusedHost    int64
	RefusedAddress int64
	RefusedPort    int64
	RefusedMethod  int64
	RefusedLimit   int64
	DialFailed     int64
}

// Refused is the number of requests that were turned away because of where they pointed: a name or an address that
// is not allowed, or a port.
func (s Stats) Refused() int64 {
	return s.RefusedHost + s.RefusedAddress + s.RefusedPort
}

// Proxy is the CONNECT proxy of one job.
type Proxy struct {
	opts  Options
	hosts map[string]bool

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup

	active atomic.Int64
	bytes  atomic.Int64
	stats  struct {
		tunnels, host, address, port, method, limit, dial atomic.Int64
	}
}

// New checks the options and makes a proxy.
func New(opts Options) (*Proxy, error) {
	if len(opts.Hosts) == 0 {
		return nil, errors.New("egress: at least one host is required")
	}

	p := &Proxy{opts: opts, hosts: map[string]bool{}, conns: map[net.Conn]struct{}{}}

	for _, host := range opts.Hosts {
		if !plainHost(host) {
			return nil, fmt.Errorf("egress: %q is not a host name in its one spelling", host)
		}

		p.hosts[host] = true
	}

	if p.opts.Resolver == nil {
		p.opts.Resolver = net.DefaultResolver
	}

	if p.opts.Dial == nil {
		p.opts.Dial = func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "tcp", addr.String())
		}
	}

	if p.opts.SelfAddrs == nil {
		p.opts.SelfAddrs = InterfaceAddrs
	}

	if p.opts.Logger == nil {
		p.opts.Logger = slog.New(slog.DiscardHandler)
	}

	if p.opts.MaxConns <= 0 {
		p.opts.MaxConns = 64
	}

	if p.opts.MaxBytes <= 0 {
		p.opts.MaxBytes = 1 << 30
	}

	if p.opts.MaxTunnelTime <= 0 {
		p.opts.MaxTunnelTime = 10 * time.Minute
	}

	if p.opts.IdleTimeout <= 0 {
		p.opts.IdleTimeout = time.Minute
	}

	if p.opts.DialTimeout <= 0 {
		p.opts.DialTimeout = 10 * time.Second
	}

	if p.opts.HeaderTimeout <= 0 {
		p.opts.HeaderTimeout = 10 * time.Second
	}

	return p, nil
}

// plainHost is a lower-case DNS name without port, dot at the end, brackets or spaces.
func plainHost(host string) bool {
	if host == "" || len(host) > 253 || host != strings.ToLower(host) || strings.HasSuffix(host, ".") {
		return false
	}

	for _, r := range host {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') && r != '-' && r != '.' {
			return false
		}
	}

	return true
}

// Stats returns the counters.
func (p *Proxy) Stats() Stats {
	return Stats{
		Tunnels:        p.stats.tunnels.Load(),
		Bytes:          p.bytes.Load(),
		RefusedHost:    p.stats.host.Load(),
		RefusedAddress: p.stats.address.Load(),
		RefusedPort:    p.stats.port.Load(),
		RefusedMethod:  p.stats.method.Load(),
		RefusedLimit:   p.stats.limit.Load(),
		DialFailed:     p.stats.dial.Load(),
	}
}

// Serve accepts connections until Close. It returns nil after Close.
func (p *Proxy) Serve(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			p.mu.Lock()

			closed := p.closed

			p.mu.Unlock()

			if closed || errors.Is(err, net.ErrClosed) {
				return nil
			}

			return fmt.Errorf("egress: accept: %w", err)
		}

		if !p.track(conn) {
			_ = conn.Close()

			return nil
		}

		p.wg.Add(1)

		go func() {
			defer p.wg.Done()

			defer p.untrack(conn)

			p.handle(conn)
		}()
	}
}

func (p *Proxy) track(conn net.Conn) bool {
	p.mu.Lock()

	defer p.mu.Unlock()

	if p.closed {
		return false
	}

	p.conns[conn] = struct{}{}

	return true
}

func (p *Proxy) untrack(conn net.Conn) {
	_ = conn.Close()

	p.mu.Lock()

	delete(p.conns, conn)

	p.mu.Unlock()
}

// Close stops accepting, cuts every tunnel and waits for the handlers. The listener is the caller's to close.
func (p *Proxy) Close() {
	p.mu.Lock()

	p.closed = true

	for conn := range p.conns {
		_ = conn.Close()
	}

	p.mu.Unlock()

	p.wg.Wait()
}

func reply(conn net.Conn, status int, reason string) {
	_, _ = fmt.Fprintf(conn, "HTTP/1.1 %d %s\r\nContent-Length: 0\r\nConnection: close\r\nX-Mndw-Egress: %s\r\n\r\n",
		status, http.StatusText(status), reason)
}

// splitTarget reads the target of a CONNECT line: a host, a colon and the literal port 443. Anything else (no port,
// an empty port, another port, brackets, an address with more colons, a user, a path) is refused.
func splitTarget(target string) (string, bool) {
	if strings.ContainsAny(target, "[]@/?#% \t") || strings.Count(target, ":") != 1 {
		return "", false
	}

	host, port, _ := strings.Cut(target, ":")

	return host, port == tunnelPort && host != ""
}

func (p *Proxy) handle(conn net.Conn) {
	if p.active.Add(1) > int64(p.opts.MaxConns) {
		p.active.Add(-1)
		p.stats.limit.Add(1)
		reply(conn, http.StatusTooManyRequests, "connections")

		return
	}

	defer p.active.Add(-1)

	if p.bytes.Load() >= p.opts.MaxBytes {
		p.stats.limit.Add(1)
		reply(conn, http.StatusTooManyRequests, "bytes")

		return
	}

	_ = conn.SetDeadline(time.Now().Add(p.opts.HeaderTimeout))

	reader := bufio.NewReaderSize(io.LimitReader(conn, maxRequestBytes), maxRequestBytes)

	req, err := http.ReadRequest(reader)
	if err != nil {
		reply(conn, http.StatusBadRequest, "request")

		return
	}

	// Data before the answer would be smuggled into the tunnel.
	if req.Method != http.MethodConnect || reader.Buffered() != 0 {
		p.stats.method.Add(1)
		reply(conn, http.StatusMethodNotAllowed, "method")

		return
	}

	host, ok := splitTarget(req.RequestURI)

	if !ok {
		p.stats.port.Add(1)
		reply(conn, http.StatusForbidden, "port")

		return
	}

	if !p.hosts[host] {
		p.stats.host.Add(1)
		reply(conn, http.StatusForbidden, "host")

		return
	}

	upstream, status, reason := p.connect(host)

	if upstream == nil {
		reply(conn, status, reason)

		return
	}

	defer func() { _ = upstream.Close() }()

	_, err = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	if err != nil {
		return
	}

	p.stats.tunnels.Add(1)
	p.tunnel(conn, upstream)
}

// connect resolves the name, checks every address and dials the first one that answers. An address that is not
// allowed refuses the whole name: a public host has no private address, so a mixed answer is an attack or a mistake.
func (p *Proxy) connect(host string) (net.Conn, int, string) {
	ctx, cancel := context.WithTimeout(context.Background(), p.opts.DialTimeout)

	defer cancel()

	addrs, err := p.opts.Resolver.LookupNetIP(ctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		p.stats.dial.Add(1)

		return nil, http.StatusBadGateway, "resolve"
	}

	self, err := p.opts.SelfAddrs()
	if err != nil {
		p.stats.dial.Add(1)
		p.opts.Logger.Error("egress: the server's own addresses are not known", "err", err)

		return nil, http.StatusBadGateway, "self"
	}

	for _, addr := range addrs {
		if !AddrAllowed(addr, self) {
			p.stats.address.Add(1)
			p.opts.Logger.Warn("egress: a name led to an address a build may not reach", "host", host)

			return nil, http.StatusForbidden, "address"
		}
	}

	for i, addr := range addrs {
		if i == maxDialAddrs {
			break
		}

		upstream, err := p.opts.Dial(ctx, netip.AddrPortFrom(addr.Unmap(), 443))
		if err == nil {
			return upstream, 0, ""
		}
	}

	p.stats.dial.Add(1)

	return nil, http.StatusBadGateway, "dial"
}

// tunnel copies both ways until both sides end, the tunnel is too old, it is idle, or the byte cap is reached. A side
// that ends cleanly closes only the write half of the other, so a response in flight is not cut.
func (p *Proxy) tunnel(client, upstream net.Conn) {
	_ = client.SetDeadline(time.Time{})

	stop := time.AfterFunc(p.opts.MaxTunnelTime, func() {
		_ = client.Close()
		_ = upstream.Close()
	})

	defer stop.Stop()

	done := make(chan struct{}, 2)
	clock := &idleClock{}

	clock.touch()

	for _, pair := range [][2]net.Conn{{upstream, client}, {client, upstream}} {
		go func() {
			if err := p.copyCounting(pair[0], pair[1], clock); err != nil {
				_ = client.Close()
				_ = upstream.Close()
			}

			done <- struct{}{}
		}()
	}

	<-done
	<-done
}

func closeWrite(conn net.Conn) {
	if half, ok := conn.(interface{ CloseWrite() error }); ok {
		_ = half.CloseWrite()

		return
	}

	_ = conn.Close()
}

// idleClock is the one clock of a tunnel: a byte in either direction resets it, so a download in which the client says
// nothing for a long time is not idle.
type idleClock struct {
	last atomic.Int64
}

func (c *idleClock) touch() {
	c.last.Store(time.Now().UnixNano())
}

func (c *idleClock) idleFor() time.Duration {
	return time.Duration(time.Now().UnixNano() - c.last.Load())
}

// copyCounting moves bytes from src to dst. It returns nil when src ended cleanly and an error otherwise.
func (p *Proxy) copyCounting(dst, src net.Conn, clock *idleClock) error {
	buf := make([]byte, 32<<10)

	for {
		_ = src.SetReadDeadline(time.Now().Add(p.opts.IdleTimeout))

		n, err := src.Read(buf)

		if errors.Is(err, os.ErrDeadlineExceeded) && n == 0 && clock.idleFor() < p.opts.IdleTimeout {
			// The other direction moved bytes within the idle time: the tunnel is alive.
			continue
		}

		if n > 0 {
			clock.touch()

			if p.bytes.Add(int64(n)) > p.opts.MaxBytes {
				p.stats.limit.Add(1)

				return errors.New("egress: byte limit")
			}

			_ = dst.SetWriteDeadline(time.Now().Add(p.opts.IdleTimeout))

			if _, werr := dst.Write(buf[:n]); werr != nil {
				return werr
			}
		}

		if errors.Is(err, io.EOF) {
			closeWrite(dst)

			return nil
		}

		if err != nil {
			return err
		}
	}
}
