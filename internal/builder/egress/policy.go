package egress

import (
	"fmt"
	"net"
	"net/netip"
)

// deniedRanges are the address ranges a build may never reach, whatever name led to them: loopback, private,
// link-local, shared (CGNAT), multicast, reserved, documentation, benchmarking, the translation and tunnel prefixes
// that carry an IPv4 address inside an IPv6 one (NAT64, 6to4, Teredo), and the unspecified address. The test
// walks every row.
var deniedRanges = parsePrefixes(
	// IPv4
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12", "192.0.0.0/24",
	"192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24",
	"224.0.0.0/4", "240.0.0.0/4",
	// IPv6
	"::/96", "::ffff:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16",
	"3fff::/20", "5f00::/16", "fc00::/7", "fe80::/10", "fec0::/10", "ff00::/8",
)

// globalUnicast6 is the one IPv6 range that holds public addresses today. Everything else (translation forms such as
// ::ffff:0:a.b.c.d, reserved and future ranges) is refused without being listed.
var globalUnicast6 = netip.MustParsePrefix("2000::/3")

func parsePrefixes(list ...string) []netip.Prefix {
	prefixes := make([]netip.Prefix, 0, len(list))

	for _, s := range list {
		prefixes = append(prefixes, netip.MustParsePrefix(s))
	}

	return prefixes
}

// AddrAllowed says whether a build may connect to an address. The address must be a global unicast one (for IPv6, in
// 2000::/3), in none of
// the denied ranges and none of the server's own addresses. An IPv4 address written as IPv6 ("::ffff:a.b.c.d") is
// judged as the IPv4 address it is.
func AddrAllowed(addr netip.Addr, self []netip.Addr) bool {
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}

	addr = addr.Unmap()

	if !addr.IsGlobalUnicast() || (addr.Is6() && !globalUnicast6.Contains(addr)) {
		return false
	}

	for _, prefix := range deniedRanges {
		if prefix.Contains(addr) {
			return false
		}
	}

	for _, own := range self {
		if own.Unmap().WithZone("") == addr {
			return false
		}
	}

	return true
}

// InterfaceAddrs lists the addresses of this machine's own interfaces. An error is returned and not hidden: a proxy
// that cannot tell which addresses are its own refuses to dial.
func InterfaceAddrs() ([]netip.Addr, error) {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil, fmt.Errorf("egress: list the interface addresses: %w", err)
	}

	list := make([]netip.Addr, 0, len(addrs))

	for _, a := range addrs {
		prefix, err := netip.ParsePrefix(a.String())
		if err != nil {
			continue
		}

		list = append(list, prefix.Addr())
	}

	return list, nil
}
