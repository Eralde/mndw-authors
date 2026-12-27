package web_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eralde/mndw-authors/internal/web"
	"github.com/eralde/mndw-authors/internal/web/webtest"
)

func clientOf(remote string, forwarded ...string) string {
	r := httptest.NewRequest(http.MethodGet, "/", nil)

	r.RemoteAddr = remote

	for _, line := range forwarded {
		r.Header.Add("X-Forwarded-For", line)
	}

	return web.ClientIP(r)
}

func TestClientIPFollowsTheHeaderOnlyFromTheLocalProxy(t *testing.T) {
	cases := []struct {
		name      string
		remote    string
		forwarded []string
		want      string
	}{
		{"a stranger's header is ignored", "198.51.100.7:4000", []string{"203.0.113.9"}, "198.51.100.7"},
		{"a private peer is not the proxy", "10.0.0.5:4000", []string{"203.0.113.9"}, "10.0.0.5"},
		{"the proxy's entry is the last one", "127.0.0.1:4000", []string{"6.6.6.6, 66.66.66.66, 203.0.113.9"}, "203.0.113.9"},
		{"the last of two header lines", "127.0.0.1:4000", []string{"6.6.6.6", "7.7.7.7, 203.0.113.9"}, "203.0.113.9"},
		{"the loopback of IPv6 is a proxy too", "[::1]:4000", []string{"203.0.113.9"}, "203.0.113.9"},
		{"a port is dropped", "127.0.0.1:4000", []string{"203.0.113.9:51234"}, "203.0.113.9"},
		{"a port on an IPv6 entry", "127.0.0.1:4000", []string{"[2001:db8:1:2:3:4:5:6]:443"}, "2001:db8:1:2::/64"},
		{"a zone is dropped", "127.0.0.1:4000", []string{"fe80::1%eth0"}, "fe80::/64"},
		{"IPv6 counts by its /64", "127.0.0.1:4000", []string{"2001:db8:aaaa:bbbb:1:2:3:4"}, "2001:db8:aaaa:bbbb::/64"},
		{"the same /64, another host", "127.0.0.1:4000", []string{"2001:db8:aaaa:bbbb:ffff::1"}, "2001:db8:aaaa:bbbb::/64"},
		{"IPv4 inside IPv6 is IPv4", "127.0.0.1:4000", []string{"::ffff:203.0.113.9"}, "203.0.113.9"},
		{"IPv4 peer inside IPv6", "[::ffff:198.51.100.7]:4000", nil, "198.51.100.7"},
		{"junk gives the peer", "127.0.0.1:4000", []string{"unknown"}, "127.0.0.1"},
		{"a junk last entry is not skipped", "127.0.0.1:4000", []string{"203.0.113.9, junk"}, "127.0.0.1"},
		{"an empty last entry", "127.0.0.1:4000", []string{"203.0.113.9,"}, "127.0.0.1"},
		{"an empty header", "127.0.0.1:4000", []string{""}, "127.0.0.1"},
		{"no header", "127.0.0.1:4000", nil, "127.0.0.1"},
		{"no readable peer", "@", []string{"203.0.113.9"}, "unknown"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := clientOf(c.remote, c.forwarded...); got != c.want {
				t.Errorf("ClientIP = %q, want %q", got, c.want)
			}
		})
	}
}

func TestClientIPWarnsOnceAboutAProxyWithoutTheHeader(t *testing.T) {
	cases := []struct {
		name string
		opts []webtest.Option
		want int
	}{
		{"service", nil, 1},
		{"development mode, where the header is not expected", []webtest.Option{webtest.WithLocalOnly()}, 0},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			env := webtest.New(t, c.opts...)

			env.Web.HandleFunc("GET /who", func(w http.ResponseWriter, r *http.Request) {
				_, _ = w.Write([]byte(web.ClientIP(r)))
			})

			for range 3 {
				env.Do(t, http.MethodGet, "/who", nil)
			}

			if _, body := env.Do(t, http.MethodGet, "/who", nil, "X-Forwarded-For", "203.0.113.9"); body != "203.0.113.9" {
				t.Errorf("a readable header must give its entry, got %q", body)
			}

			if got := strings.Count(env.Logs.String(), "X-Forwarded-For"); got != c.want {
				t.Errorf("want %d warnings, got %d in:\n%s", c.want, got, env.Logs.String())
			}
		})
	}
}
