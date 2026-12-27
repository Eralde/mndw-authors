package web

import (
	"net/http"
	"net/netip"
	"strings"
)

// unknownClient is the client of a request whose peer address cannot be read; all such requests share it.
const unknownClient = "unknown"

// ClientIP names the client of a request for the limits: an IPv4 address, or the /64 prefix of an IPv6 address (one
// household or one machine owns a whole /64, so counting single IPv6 addresses would give an attacker as many clients
// as they like). An IPv4 address inside IPv6 counts as the IPv4 address.
//
// The peer address is used, with one exception: behind the reverse proxy on the same machine the peer is always
// loopback, and then the last entry of X-Forwarded-For (the one the proxy wrote itself) is the client. A header from
// any other peer is ignored, because anybody can send one. A loopback peer without a readable header is a proxy that
// is set up wrongly: every visitor then shares one counter, which is safe but unfair, so the service logs one warning
// (outside development mode, where the missing header is normal).
func ClientIP(r *http.Request) string {
	peer, ok := peerAddr(r.RemoteAddr)

	if !ok {
		return unknownClient
	}

	if !peer.IsLoopback() {
		return clientKey(peer)
	}

	if addr, ok := lastForwarded(r.Header.Values("X-Forwarded-For")); ok {
		return clientKey(addr)
	}

	if st := stateOf(r.Context()); st != nil && st.server != nil {
		st.server.warnProxyHeader()
	}

	return clientKey(peer)
}

func (s *Server) warnProxyHeader() {
	if s.cfg.LocalOnly {
		return
	}

	s.proxyWarning.Do(func() {
		s.cfg.Logger.Warn("a request from the local proxy has no readable X-Forwarded-For header; " +
			"the proxy must set it, or every visitor counts as one client in the request limits")
	})
}

func peerAddr(remote string) (netip.Addr, bool) {
	if ap, err := netip.ParseAddrPort(remote); err == nil {
		return ap.Addr().Unmap(), true
	}

	addr, err := netip.ParseAddr(remote)
	if err != nil {
		return netip.Addr{}, false
	}

	return addr.Unmap(), true
}

// lastForwarded is the last entry of the header; with several header lines it is the last entry of the last line,
// which is the one the nearest proxy added. An entry may carry a port ("192.0.2.1:80", "[2001:db8::1]:80") or a zone
// ("fe80::1%eth0"); the prefix of clientKey has no zone, so the zone never makes a second client.
func lastForwarded(lines []string) (netip.Addr, bool) {
	if len(lines) == 0 {
		return netip.Addr{}, false
	}

	line := lines[len(lines)-1]

	if i := strings.LastIndexByte(line, ','); i >= 0 {
		line = line[i+1:]
	}

	entry := strings.TrimSpace(line)

	if entry == "" {
		return netip.Addr{}, false
	}

	return peerAddr(entry)
}

func clientKey(addr netip.Addr) string {
	if addr.Is4() {
		return addr.String()
	}

	return netip.PrefixFrom(addr, 64).Masked().String()
}
