package egress

import (
	"net/netip"
	"testing"
)

func TestAddrAllowedWalksEveryDeniedRange(t *testing.T) {
	// One row per range of deniedRanges (first, middle and last address), then the neighbors that must pass.
	for _, tc := range []struct {
		why  string
		addr string
	}{
		{"this network, first", "0.0.0.0"},
		{"this network, last", "0.255.255.255"},
		{"private 10/8", "10.1.2.3"},
		{"shared (CGNAT) first", "100.64.0.1"},
		{"shared (CGNAT) last", "100.127.255.254"},
		{"loopback", "127.0.0.1"},
		{"loopback, other host", "127.8.8.8"},
		{"link-local and the metadata address", "169.254.169.254"},
		{"private 172.16/12 first", "172.16.0.1"},
		{"private 172.16/12 last", "172.31.255.254"},
		{"protocol assignments", "192.0.0.8"},
		{"documentation 192.0.2/24", "192.0.2.10"},
		{"6to4 relay anycast", "192.88.99.1"},
		{"private 192.168/16", "192.168.1.1"},
		{"benchmarking first", "198.18.0.1"},
		{"benchmarking last", "198.19.255.254"},
		{"documentation 198.51.100/24", "198.51.100.7"},
		{"documentation 203.0.113/24", "203.0.113.7"},
		{"multicast", "224.0.0.1"},
		{"multicast, last", "239.255.255.255"},
		{"reserved", "240.0.0.1"},
		{"broadcast", "255.255.255.255"},
		{"IPv6 unspecified", "::"},
		{"IPv6 loopback", "::1"},
		{"IPv4-compatible IPv6 of loopback", "::127.0.0.1"},
		{"IPv4 loopback mapped into IPv6", "::ffff:127.0.0.1"},
		{"IPv4 private mapped into IPv6", "::ffff:10.0.0.1"},
		{"IPv4 metadata address mapped into IPv6", "::ffff:169.254.169.254"},
		{"NAT64 of a private address", "64:ff9b::a00:1"},
		{"NAT64 of a public address", "64:ff9b::808:808"},
		{"local-use NAT64", "64:ff9b:1::1"},
		{"discard prefix", "100::1"},
		{"IETF protocol assignments, Teredo", "2001:0:4136:e378:8000:63bf:3fff:fdd2"},
		{"IETF protocol assignments, benchmarking", "2001:2::1"},
		{"documentation 2001:db8", "2001:db8::1"},
		{"6to4 of a private address", "2002:a00:1::1"},
		{"6to4 of a public address", "2002:808:808::1"},
		{"new documentation prefix", "3fff::1"},
		{"segment routing prefix", "5f00::1"},
		{"unique local first", "fc00::1"},
		{"unique local last", "fdff:ffff:ffff:ffff:ffff:ffff:ffff:ffff"},
		{"link-local", "fe80::1"},
		{"site-local", "fec0::1"},
		{"multicast", "ff02::1"},
		{"a zone", "fe80::1%eth0"},
		{"IPv4 loopback in a translation form", "::ffff:0:127.0.0.1"},
		{"IPv6 outside 2000::/3, below", "1fff:ffff::1"},
		{"IPv6 outside 2000::/3, above", "4000::1"},
		{"IPv6 outside 2000::/3, reserved", "8000::1"},
	} {
		addr, err := netip.ParseAddr(tc.addr)
		if err != nil {
			t.Fatalf("%s: %v", tc.why, err)
		}

		if AddrAllowed(addr, nil) {
			t.Errorf("%s (%s) must be refused", tc.why, tc.addr)
		}
	}

	if AddrAllowed(netip.Addr{}, nil) {
		t.Error("an invalid address must be refused")
	}

	for _, ok := range []string{
		"8.8.8.8", "93.184.216.34", "1.1.1.1", "100.63.255.255", "100.128.0.1", "172.15.255.255", "172.32.0.1", "192.0.1.1",
		"192.167.255.255", "192.169.0.1", "198.17.255.255", "198.20.0.1", "223.255.255.255", "126.255.255.255", "128.0.0.1",
		"2606:4700:4700::1111", "2001:4860:4860::8888", "2a00:1450:4001::1", "2001:200::1", "2400:cb00::1",
	} {
		if !AddrAllowed(netip.MustParseAddr(ok), nil) {
			t.Errorf("%s is a public address and must pass", ok)
		}
	}
}

func TestAddrAllowedRefusesTheServersOwnAddresses(t *testing.T) {
	own := []netip.Addr{netip.MustParseAddr("203.1.2.3"), netip.MustParseAddr("2606:4700::7")}

	for _, addr := range []string{"203.1.2.3", "::ffff:203.1.2.3", "2606:4700::7"} {
		if AddrAllowed(netip.MustParseAddr(addr), own) {
			t.Errorf("the server's own address %s must be refused", addr)
		}
	}

	if !AddrAllowed(netip.MustParseAddr("203.1.2.4"), own) {
		t.Error("another address must pass")
	}
}

// With no list given, the proxy asks the interfaces of the machine, and a machine whose list cannot be read refuses.
func TestTheServersOwnAddressesComeFromTheInterfacesByDefault(t *testing.T) {
	p, err := New(Options{Hosts: []string{"git.example.org"}})
	if err != nil {
		t.Fatal(err)
	}

	own, err := p.opts.SelfAddrs()
	if err != nil {
		t.Skipf("no interface list on this machine: %v", err)
	}

	loopback := false

	for _, addr := range own {
		loopback = loopback || addr.IsLoopback()
	}

	if !loopback {
		t.Fatalf("the default list lacks the loopback address of this machine: %v", own)
	}
}
