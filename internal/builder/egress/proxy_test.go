package egress

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const publicAddr = "8.8.4.4"

type fakeResolver struct {
	mu      sync.Mutex
	answers map[string][]netip.Addr
	lookups []string
}

func (f *fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	f.mu.Lock()

	defer f.mu.Unlock()

	f.lookups = append(f.lookups, host)

	if list, ok := f.answers[host]; ok {
		return list, nil
	}

	return nil, errors.New("no such host")
}

// testProxy starts a proxy whose dialer sends every checked address to one local echo server, and records which
// addresses it was asked to dial.
type testProxy struct {
	proxy    *Proxy
	addr     string
	resolver *fakeResolver
	dialed   *[]netip.AddrPort
	mu       *sync.Mutex
	echo     net.Listener
}

func newTestProxy(t *testing.T, mutate func(*Options)) *testProxy {
	t.Helper()

	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() {
		for {
			c, acceptErr := echo.Accept()

			if acceptErr != nil {
				return
			}

			go func() {
				defer func() { _ = c.Close() }()

				_, _ = io.Copy(c, c)
			}()
		}
	}()

	var (
		mu     sync.Mutex
		dialed []netip.AddrPort
	)

	resolver := &fakeResolver{answers: map[string][]netip.Addr{
		"git.example.org":    {netip.MustParseAddr(publicAddr)},
		"mixed.example.org":  {netip.MustParseAddr(publicAddr), netip.MustParseAddr("10.0.0.5")},
		"local.example.org":  {netip.MustParseAddr("127.0.0.1")},
		"meta.example.org":   {netip.MustParseAddr("169.254.169.254")},
		"mapped.example.org": {netip.MustParseAddr("::ffff:127.0.0.1")},
		"self.example.org":   {netip.MustParseAddr("203.1.2.3")},
		"empty.example.org":  {},
	}}

	opts := Options{
		Hosts: []string{"git.example.org", "mixed.example.org", "local.example.org", "meta.example.org", "mapped.example.org",
			"self.example.org", "empty.example.org", "gone.example.org"},
		Resolver:  resolver,
		SelfAddrs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("203.1.2.3")}, nil },
		Dial: func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
			mu.Lock()

			dialed = append(dialed, addr)

			mu.Unlock()

			return (&net.Dialer{}).DialContext(ctx, "tcp", echo.Addr().String())
		},
		IdleTimeout:   2 * time.Second,
		HeaderTimeout: 500 * time.Millisecond,
		DialTimeout:   time.Second,
	}

	if mutate != nil {
		mutate(&opts)
	}

	proxy, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	go func() { _ = proxy.Serve(ln) }()

	t.Cleanup(func() {
		_ = ln.Close()

		proxy.Close()

		_ = echo.Close()
	})

	return &testProxy{proxy: proxy, addr: ln.Addr().String(), resolver: resolver, dialed: &dialed, mu: &mu, echo: echo}
}

// connect sends a raw request and returns the status line and the open connection.
func (p *testProxy) connect(t *testing.T, raw string) (int, string, net.Conn) {
	t.Helper()

	conn, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = conn.Close() })

	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))

	if _, err = io.WriteString(conn, raw); err != nil {
		t.Fatal(err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to %q: %v", raw, err)
	}

	return resp.StatusCode, resp.Header.Get("X-Mndw-Egress"), conn
}

func connectLine(target string) string {
	return fmt.Sprintf("CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
}

func TestATunnelCarriesBytesToTheCheckedAddress(t *testing.T) {
	p := newTestProxy(t, nil)

	status, _, conn := p.connect(t, connectLine("git.example.org:443"))

	if status != http.StatusOK {
		t.Fatalf("want 200, got %d", status)
	}

	_, _ = io.WriteString(conn, "hello")

	buf := make([]byte, 5)

	if _, err := io.ReadFull(conn, buf); err != nil || string(buf) != "hello" {
		t.Fatalf("the tunnel must carry bytes both ways: %q %v", buf, err)
	}

	p.mu.Lock()

	defer p.mu.Unlock()

	if len(*p.dialed) != 1 || (*p.dialed)[0] != netip.MustParseAddrPort(publicAddr+":443") {
		t.Fatalf("the proxy must dial the address it checked, as an address: %v", *p.dialed)
	}

	if st := p.proxy.Stats(); st.Tunnels != 1 || st.Refused() != 0 {
		t.Fatalf("stats: %+v", st)
	}
}

func TestTheProxyRefusesEverythingButAConnectToAnAllowedHostOnPort443(t *testing.T) {
	p := newTestProxy(t, nil)

	for _, tc := range []struct {
		why    string
		raw    string
		status int
		reason string
	}{
		{"a host that is not in the list", connectLine("evil.example.org:443"), 403, "host"},
		{"a capital letter in the host", connectLine("Git.example.org:443"), 403, "host"},
		{"a dot at the end of the host", connectLine("git.example.org.:443"), 403, "host"},
		{"a loopback literal", connectLine("127.0.0.1:443"), 403, "host"},
		{"a loopback literal in hex", connectLine("0x7f000001:443"), 403, "host"},
		{"a loopback literal as a number", connectLine("2130706433:443"), 403, "host"},
		{"a loopback literal in octal", connectLine("0177.0.0.1:443"), 403, "host"},
		{"a short loopback literal", connectLine("127.1:443"), 403, "host"},
		{"a public IPv4 literal", connectLine(publicAddr + ":443"), 403, "host"},
		{"an IPv6 literal", connectLine("[::1]:443"), 403, "port"},
		{"a mapped IPv6 literal", connectLine("[::ffff:7f00:1]:443"), 403, "port"},
		{"an IPv6 literal without brackets", connectLine("::1:443"), 400, "request"},
		{"no port", connectLine("git.example.org"), 403, "port"},
		{"an empty port", connectLine("git.example.org:"), 403, "port"},
		{"port 80", connectLine("git.example.org:80"), 403, "port"},
		{"port 8443", connectLine("git.example.org:8443"), 403, "port"},
		{"port 22", connectLine("git.example.org:22"), 403, "port"},
		{"port 0443", connectLine("git.example.org:0443"), 403, "port"},
		{"port +443", connectLine("git.example.org:+443"), 400, "request"},
		{"port 443 twice", connectLine("git.example.org:443:443"), 400, "request"},
		{"no host", connectLine(":443"), 403, "port"},
		{"a user before the host", connectLine("user@git.example.org:443"), 403, "port"},
		{"a path", connectLine("git.example.org:443/x"), 403, "port"},
		{"a plain GET", "GET http://git.example.org/ HTTP/1.1\r\nHost: git.example.org\r\n\r\n", 405, "method"},
		{"a GET to the proxy itself", "GET / HTTP/1.1\r\nHost: x\r\n\r\n", 405, "method"},
		{"a POST", "POST http://git.example.org/ HTTP/1.1\r\nHost: git.example.org\r\nContent-Length: 0\r\n\r\n", 405, "method"},
		{"bytes sent before the answer", connectLine("git.example.org:443") + "GET / HTTP/1.1\r\n\r\n", 405, "method"},
		{"not HTTP at all", "\x16\x03\x01\x02\x00\x01\x00\x01\xfc\x03\x03\r\n\r\n", 400, "request"},
	} {
		status, reason, conn := p.connect(t, tc.raw)

		if status != tc.status || reason != tc.reason {
			t.Errorf("%s: want %d %s, got %d %s", tc.why, tc.status, tc.reason, status, reason)
		}

		// A refused connection is closed, so nothing can be sent through it afterwards.
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))

		if _, err := conn.Read(make([]byte, 1)); err == nil {
			t.Errorf("%s: the connection must be closed after a refusal", tc.why)
		}
	}

	p.mu.Lock()

	defer p.mu.Unlock()

	if len(*p.dialed) != 0 {
		t.Fatalf("nothing may be dialed for a refused request: %v", *p.dialed)
	}
}

func TestTheProxyRefusesANameThatLeadsToAForbiddenAddress(t *testing.T) {
	p := newTestProxy(t, nil)

	for _, host := range []string{"local.example.org", "meta.example.org", "mapped.example.org", "self.example.org", "mixed.example.org"} {
		status, reason, _ := p.connect(t, connectLine(host+":443"))

		if status != 403 || reason != "address" {
			t.Errorf("%s: want 403 address, got %d %s", host, status, reason)
		}
	}

	for _, host := range []string{"empty.example.org", "gone.example.org"} {
		if status, _, _ := p.connect(t, connectLine(host+":443")); status != 502 {
			t.Errorf("%s: a name that does not resolve is a bad gateway, got %d", host, status)
		}
	}

	p.mu.Lock()

	defer p.mu.Unlock()

	if len(*p.dialed) != 0 {
		t.Fatalf("a forbidden address must never be dialed: %v", *p.dialed)
	}
}

// A proxy that cannot tell which addresses are its own dials nothing.
func TestAnUnknownListOfOwnAddressesRefusesEveryDial(t *testing.T) {
	p := newTestProxy(t, func(o *Options) {
		o.SelfAddrs = func() ([]netip.Addr, error) { return nil, errors.New("no list") }
	})

	status, reason, _ := p.connect(t, connectLine("git.example.org:443"))

	if status != 502 || reason != "self" {
		t.Fatalf("want 502 self, got %d %s", status, reason)
	}

	p.mu.Lock()

	defer p.mu.Unlock()

	if len(*p.dialed) != 0 {
		t.Fatalf("nothing may be dialed: %v", *p.dialed)
	}
}

func TestADialThatFailsIsABadGatewayAndTheNextAddressIsTried(t *testing.T) {
	var calls atomic.Int32

	p := newTestProxy(t, func(o *Options) {
		o.Dial = func(ctx context.Context, addr netip.AddrPort) (net.Conn, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("refused")
			}

			return (&net.Dialer{}).DialContext(ctx, "tcp", p2echo(t))
		}
	})

	p.resolver.answers["git.example.org"] = []netip.Addr{netip.MustParseAddr("8.8.4.4"), netip.MustParseAddr("8.8.8.8")}

	if status, _, _ := p.connect(t, connectLine("git.example.org:443")); status != 200 || calls.Load() != 2 {
		t.Fatalf("the second address must be tried: %d after %d dials", status, calls.Load())
	}
}

func p2echo(t *testing.T) string {
	t.Helper()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, acceptErr := ln.Accept()

			if acceptErr != nil {
				return
			}

			_ = c.Close()
		}
	}()

	return ln.Addr().String()
}

func TestTheProxyKeepsItsLimits(t *testing.T) {
	t.Run("connections", func(t *testing.T) {
		p := newTestProxy(t, func(o *Options) { o.MaxConns = 2 })

		for range 2 {
			if status, _, _ := p.connect(t, connectLine("git.example.org:443")); status != 200 {
				t.Fatalf("within the limit: %d", status)
			}
		}

		if status, reason, _ := p.connect(t, connectLine("git.example.org:443")); status != 429 || reason != "connections" {
			t.Fatalf("over the limit: %d %s", status, reason)
		}
	})

	t.Run("bytes", func(t *testing.T) {
		p := newTestProxy(t, func(o *Options) { o.MaxBytes = 100 })

		status, _, conn := p.connect(t, connectLine("git.example.org:443"))

		if status != 200 {
			t.Fatal(status)
		}

		_, _ = conn.Write(make([]byte, 400))
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))

		got, _ := io.ReadAll(conn)

		if len(got) >= 400 {
			t.Fatalf("the tunnel must be cut at the byte limit, %d bytes came back", len(got))
		}

		if status, reason, _ := p.connect(t, connectLine("git.example.org:443")); status != 429 || reason != "bytes" {
			t.Fatalf("a new tunnel after the limit: %d %s", status, reason)
		}
	})

	t.Run("tunnel time", func(t *testing.T) {
		p := newTestProxy(t, func(o *Options) { o.MaxTunnelTime = 100 * time.Millisecond })

		_, _, conn := p.connect(t, connectLine("git.example.org:443"))

		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))

		if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("an old tunnel must be closed: %v", err)
		}
	})

	t.Run("idle", func(t *testing.T) {
		p := newTestProxy(t, func(o *Options) { o.IdleTimeout = 100 * time.Millisecond })

		_, _, conn := p.connect(t, connectLine("git.example.org:443"))

		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))

		if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("a silent tunnel must be closed: %v", err)
		}
	})

	// A download in which the client says nothing is not idle: the clock of a tunnel is for both directions.
	t.Run("one way traffic is not idle", func(t *testing.T) {
		p := newTestProxy(t, func(o *Options) {
			o.IdleTimeout = 100 * time.Millisecond
			o.Dial = func(context.Context, netip.AddrPort) (net.Conn, error) {
				server, upstream := net.Pipe()

				go func() {
					defer func() { _ = server.Close() }()

					for range 25 {
						// The first chunk must not come with the answer line, which the test reads with a buffer.
						time.Sleep(20 * time.Millisecond)

						if _, err := server.Write([]byte("0123456789")); err != nil {
							return
						}
					}
				}()

				return upstream, nil
			}
		})

		_, _, conn := p.connect(t, connectLine("git.example.org:443"))

		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))

		got, _ := io.ReadAll(conn)

		if len(got) != 250 {
			t.Fatalf("a steady download was cut: %d of 250 bytes came", len(got))
		}
	})

	t.Run("a request line that never ends", func(t *testing.T) {
		p := newTestProxy(t, nil)

		conn, err := net.Dial("tcp", p.addr)
		if err != nil {
			t.Fatal(err)
		}

		defer func() { _ = conn.Close() }()

		_, _ = io.WriteString(conn, "CONNECT git.example.org:443 HTTP/1.1\r\n")
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))

		if _, err = io.ReadAll(conn); errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal("a half-sent request must be answered and closed at the header time")
		}
	})
}

func TestCloseCutsRunningTunnels(t *testing.T) {
	p := newTestProxy(t, nil)

	_, _, conn := p.connect(t, connectLine("git.example.org:443"))

	p.proxy.Close()

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))

	if _, err := conn.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a tunnel must end with the proxy: %v", err)
	}
}

func TestNewRefusesHostsThatAreNotInTheirOneSpelling(t *testing.T) {
	for _, host := range []string{"", "Git.example.org", "git.example.org.", "git.example.org:443", "127.0.0.1:443", "[::1]", "a b.example.org", "git_x.example.org"} {
		if _, err := New(Options{Hosts: []string{host}}); err == nil && host != "" {
			t.Errorf("host %q must be refused", host)
		}
	}

	if _, err := New(Options{}); err == nil {
		t.Error("a proxy needs a host")
	}
}

// fakeDNS is a name server that answers the A query for a name with the next address of its list and an empty
// answer for AAAA, so a test can watch what happens when an author's DNS changes its answer.
type fakeDNS struct {
	conn    net.PacketConn
	mu      sync.Mutex
	answers []netip.Addr
	asked   int
}

func newFakeDNS(t *testing.T, answers ...string) *fakeDNS {
	t.Helper()

	conn, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	d := &fakeDNS{conn: conn}

	for _, a := range answers {
		d.answers = append(d.answers, netip.MustParseAddr(a))
	}

	t.Cleanup(func() { _ = conn.Close() })

	go d.serve()

	return d
}

func (d *fakeDNS) serve() {
	buf := make([]byte, 512)

	for {
		n, from, err := d.conn.ReadFrom(buf)
		if err != nil {
			return
		}

		if n < 12 {
			continue
		}

		// The question starts at byte 12: labels, a zero, then type and class.
		end := 12

		for end < n && buf[end] != 0 {
			end += int(buf[end]) + 1
		}

		end++

		qtype := binary.BigEndian.Uint16(buf[end : end+2])
		question := append([]byte(nil), buf[12:end+4]...)
		reply := append([]byte(nil), buf[0:2]...)

		reply = append(reply, 0x81, 0x80, 0, 1, 0, 0, 0, 0, 0, 0)
		reply = append(reply, question...)

		if qtype == 1 {
			d.mu.Lock()

			addr := d.answers[min(d.asked, len(d.answers)-1)]

			d.asked++

			d.mu.Unlock()

			reply[7] = 1

			reply = append(reply, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4)
			reply = append(reply, addr.AsSlice()...)
		}

		_, _ = d.conn.WriteTo(reply, from)
	}
}

func (d *fakeDNS) resolver() *net.Resolver {
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", d.conn.LocalAddr().String())
	}}
}

func TestADnsServerThatChangesItsAnswerCannotMoveTheDial(t *testing.T) {
	// The first answer is public, every later one is the loopback address. The proxy looks the name up once per
	// request and dials what it checked; the second request sees the loopback answer and is refused.
	dns := newFakeDNS(t, publicAddr, "127.0.0.1")
	p := newTestProxy(t, func(o *Options) {
		o.Resolver = dns.resolver()
		o.Hosts = []string{"rebind.example.org"}
	})

	status, _, conn := p.connect(t, connectLine("rebind.example.org:443"))

	if status != 200 {
		t.Fatalf("the first answer is public: %d", status)
	}

	_ = conn.Close()

	if status, reason, _ := p.connect(t, connectLine("rebind.example.org:443")); status != 403 || reason != "address" {
		t.Fatalf("the second answer is loopback and must be refused: %d %s", status, reason)
	}

	dns.mu.Lock()

	asked := dns.asked

	dns.mu.Unlock()

	p.mu.Lock()

	defer p.mu.Unlock()

	if asked != 2 || len(*p.dialed) != 1 || (*p.dialed)[0].Addr() != netip.MustParseAddr(publicAddr) {
		t.Fatalf("one lookup per request, one dial, to the checked address: %d lookups, dialed %v", asked, *p.dialed)
	}
}

func TestRelayPassesConnectionsToTheSocketAndReturnsTheExitCode(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "egress.sock")

	ln, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = ln.Close() }()

	go func() {
		c, acceptErr := ln.Accept()

		if acceptErr != nil {
			return
		}

		defer func() { _ = c.Close() }()

		_, _ = io.Copy(c, c)
	}()

	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	listen := free.Addr().String()

	_ = free.Close()

	var stderr strings.Builder

	done := make(chan int, 1)

	go func() { done <- Relay(listen, socket, []string{"sh", "-c", "sleep 0.5; exit 7"}, &stderr) }()

	var conn net.Conn

	for range 100 {
		if conn, err = net.Dial("tcp", listen); err == nil {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	if err != nil {
		t.Fatalf("the relay must listen: %v", err)
	}

	_, _ = io.WriteString(conn, "ping")

	buf := make([]byte, 4)

	if _, err = io.ReadFull(conn, buf); err != nil || string(buf) != "ping" {
		t.Fatalf("the relay must pass bytes to the socket and back: %q %v", buf, err)
	}

	_ = conn.Close()

	if code := <-done; code != 7 {
		t.Fatalf("the relay returns the command's exit code: %d (%s)", code, stderr.String())
	}

	if code := Relay("127.0.0.1:0", socket, nil, &stderr); code != 2 {
		t.Fatalf("a relay with no command is a usage error: %d", code)
	}
}
