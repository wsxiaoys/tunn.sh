package netiface

import (
	"net"
	"net/netip"
	"testing"
)

func pfx(t *testing.T, s string) netip.Prefix {
	t.Helper()
	p, err := netip.ParsePrefix(s)
	if err != nil {
		t.Fatalf("bad test prefix %q: %v", s, err)
	}
	return p
}

func addr(t *testing.T, s string) netip.Addr {
	t.Helper()
	a, err := netip.ParseAddr(s)
	if err != nil {
		t.Fatalf("bad test addr %q: %v", s, err)
	}
	return a
}

// Usable keeps RFC1918 / ULA / global and drops exactly the objectively
// unusable classes (loopback, link-local, multicast, unspecified, CGNAT).
func TestUsable(t *testing.T) {
	t.Parallel()
	keep := []string{
		"192.168.1.20", // RFC1918
		"10.0.0.5",     // RFC1918
		"172.17.0.1",   // docker bridge — reported (mesh rule)
		"10.8.0.3",     // VPN
		"203.0.113.5",  // global
		"fd00::1",      // ULA
		"2001:db8::1",  // global v6
		"100.128.0.1",  // just outside CGNAT /10
		"::ffff:10.1.2.3",
	}
	for _, s := range keep {
		if !Usable(addr(t, s)) {
			t.Errorf("Usable(%s) = false, want true", s)
		}
	}
	drop := []string{
		"127.0.0.1",       // loopback
		"127.9.9.9",       // loopback /8
		"::1",             // loopback
		"169.254.1.1",     // link-local
		"fe80::1",         // link-local
		"224.0.0.1",       // multicast
		"ff02::1",         // multicast
		"0.0.0.0",         // unspecified
		"::",              // unspecified
		"100.64.0.1",      // CGNAT start
		"100.127.255.254", // CGNAT end
		"198.18.0.1",      // RFC 2544 benchmarking / Fake-IP TUN start
		"198.19.255.254",  // RFC 2544 benchmarking / Fake-IP TUN end
		"::ffff:198.18.0.2",
	}
	for _, s := range drop {
		if Usable(addr(t, s)) {
			t.Errorf("Usable(%s) = true, want false", s)
		}
	}
	if Usable(netip.Addr{}) {
		t.Error("Usable(invalid) = true, want false")
	}
}

func TestIsPublic(t *testing.T) {
	t.Parallel()
	pub := []string{
		"192.0.2.1",
		"198.51.100.5",
		"203.0.113.9",
		"100.128.0.1",
		"::ffff:203.0.113.9",
		"2001:db8::1",
		"2001:db8:abcd::42",
	}
	for _, s := range pub {
		if !IsPublic(addr(t, s)) {
			t.Errorf("IsPublic(%s) = false, want true", s)
		}
	}
	nonPub := []string{
		"10.0.0.1",
		"172.16.0.1",
		"192.168.1.20",
		"100.64.0.1",
		"100.127.255.254",
		"127.0.0.1",
		"169.254.1.1",
		"224.0.0.1",
		"0.0.0.0",
		"::1",
		"::",
		"fe80::1",
		"fc00::1",
		"fd00::1",
		"ff02::1",
		"::ffff:10.1.2.3",
		"::ffff:100.64.0.1",
		"198.18.0.1",
		"198.19.255.254",
		"::ffff:198.18.0.2",
	}
	for _, s := range nonPub {
		if IsPublic(addr(t, s)) {
			t.Errorf("IsPublic(%s) = true, want false", s)
		}
	}
	if IsPublic(netip.Addr{}) {
		t.Error("IsPublic(invalid) = true, want false")
	}
}

func TestHasPublicIPv6(t *testing.T) {
	t.Parallel()
	if hasPublicIPv6(nil) {
		t.Error("hasPublicIPv6(nil) = true, want false")
	}
	v4AndULA := []Addr{
		{IP: addr(t, "192.168.1.20")},
		{IP: addr(t, "203.0.113.5")},
		{IP: addr(t, "fd00::1")},
		{IP: addr(t, "fe80::1")},
		{IP: addr(t, "::ffff:203.0.113.5")},
	}
	if hasPublicIPv6(v4AndULA) {
		t.Error("hasPublicIPv6(v4 + ULA + link-local + 4-in-6) = true, want false")
	}
	withGlobalV6 := append(v4AndULA, Addr{IP: addr(t, "2001:db8::1")})
	if !hasPublicIPv6(withGlobalV6) {
		t.Error("hasPublicIPv6(with 2001:db8::1) = false, want true")
	}
}

func TestHasRoutedPublicIPv6(t *testing.T) {
	t.Parallel()
	if HasRoutedPublicIPv6(nil) {
		t.Error("HasRoutedPublicIPv6(nil) = true, want false")
	}
	// Default interface has only IPv4; secondary interface carries public IPv6.
	v4DefaultSecondaryV6 := []Addr{
		{IP: addr(t, "192.168.1.20"), Iface: "en0", Priority: prioDefault},
		{IP: addr(t, "2001:db8::20"), Iface: "en1", Priority: prioPhysical},
	}
	if HasRoutedPublicIPv6(v4DefaultSecondaryV6) {
		t.Error("HasRoutedPublicIPv6(default IPv4-only, secondary public v6) = true, want false")
	}
	// Default interface carries public IPv6.
	v6OnDefault := []Addr{
		{IP: addr(t, "192.168.1.20"), Iface: "en0", Priority: prioDefault},
		{IP: addr(t, "2001:db8::20"), Iface: "en0", Priority: prioDefault},
	}
	if !HasRoutedPublicIPv6(v6OnDefault) {
		t.Error("HasRoutedPublicIPv6(public v6 on default) = false, want true")
	}
	// No default-route priority reported: falls back to hasPublicIPv6.
	noDefaultWithV6 := []Addr{
		{IP: addr(t, "192.168.1.20"), Iface: "en0", Priority: prioPhysical},
		{IP: addr(t, "2001:db8::20"), Iface: "en1", Priority: prioPhysical},
	}
	if !HasRoutedPublicIPv6(noDefaultWithV6) {
		t.Error("HasRoutedPublicIPv6(no default route, public v6 present) = false, want true")
	}
}

// TestBuildCapsGlobalIPv6PerPrefix verifies that build caps global unicast IPv6
// addresses to at most 2 per (iface, /64 prefix) after deterministic sorting so
// SLAAC privacy address accumulation cannot flood candidate lists, while
// preserving addresses on different /64 prefixes or different interfaces.
func TestBuildCapsGlobalIPv6PerPrefix(t *testing.T) {
	t.Parallel()
	raw := []rawIface{
		{
			Name: "en0",
			Up:   true,
			Addrs: []netip.Prefix{
				pfx(t, "192.168.1.20/24"),
				pfx(t, "2001:db8:1::7/64"),
				pfx(t, "2001:db8:1::3/64"),
				pfx(t, "2001:db8:1::1/64"),
				pfx(t, "2001:db8:1::5/64"),
				pfx(t, "2001:db8:1::2/64"),
				pfx(t, "2001:db8:2::9/64"),
				pfx(t, "2001:db8:2::8/64"),
				pfx(t, "2001:db8:2::a/64"),
				pfx(t, "fd00:1::1/64"),
				pfx(t, "fd00:1::2/64"),
				pfx(t, "fd00:1::3/64"),
			},
		},
		{
			Name: "en1",
			Up:   true,
			Addrs: []netip.Prefix{
				pfx(t, "2001:db8:1::b/64"),
				pfx(t, "2001:db8:1::a/64"),
				pfx(t, "2001:db8:1::c/64"),
			},
		},
	}

	got := build(raw, "en0", "en0")
	want := []string{
		"192.168.1.20",
		// en0: 2001:db8:1::/64 capped to first 2 sorted
		"2001:db8:1::1",
		"2001:db8:1::2",
		// en0: 2001:db8:2::/64 capped to first 2 sorted
		"2001:db8:2::8",
		"2001:db8:2::9",
		// en0: ULA not capped by global unicast cap
		"fd00:1::1",
		"fd00:1::2",
		"fd00:1::3",
		// en1: same /64 on different interface gets its own cap of 2
		"2001:db8:1::a",
		"2001:db8:1::b",
	}
	var gotIPs []string
	for _, a := range got {
		gotIPs = append(gotIPs, a.IP.String())
	}
	if len(gotIPs) != len(want) {
		t.Fatalf("build kept %d addrs %v, want %d %v", len(gotIPs), gotIPs, len(want), want)
	}
	for i := range want {
		if gotIPs[i] != want[i] {
			t.Fatalf("build[%d] = %s, want %s (full=%v)", i, gotIPs[i], want[i], gotIPs)
		}
	}
}

// build keeps docker0/veth (deprioritized but reported) and drops down
// interfaces and unusable addresses; the default-route interface sorts first.
func TestBuildFilteringAndPriority(t *testing.T) {
	t.Parallel()
	raw := []rawIface{
		{Name: "eth0", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.1.20/24")}},
		{Name: "enp3s0", Up: true, Addrs: []netip.Prefix{pfx(t, "10.9.1.1/24")}}, // physical
		{Name: "docker0", Up: true, Addrs: []netip.Prefix{pfx(t, "172.17.0.1/16")}},
		{Name: "veth123", Up: true, Addrs: []netip.Prefix{pfx(t, "10.8.0.3/32")}},
		{Name: "lo", Up: true, Addrs: []netip.Prefix{pfx(t, "127.0.0.1/8"), pfx(t, "::1/128")}},
		{Name: "eth1", Up: false, Addrs: []netip.Prefix{pfx(t, "10.9.9.9/24")}},   // down
		{Name: "eth2", Up: true, Addrs: []netip.Prefix{pfx(t, "169.254.1.1/16")}}, // link-local
		{Name: "wg0", Up: true, Addrs: []netip.Prefix{pfx(t, "100.64.0.1/10")}},   // CGNAT
	}
	got := build(raw, "eth0", "eth0")

	// default first, then physical, then virtual (docker0 before veth123 by name).
	want := []string{"192.168.1.20", "10.9.1.1", "172.17.0.1", "10.8.0.3"}
	var gotIPs []string
	for _, a := range got {
		gotIPs = append(gotIPs, a.IP.String())
	}
	if len(gotIPs) != len(want) {
		t.Fatalf("build kept %v, want %v", gotIPs, want)
	}
	for i := range want {
		if gotIPs[i] != want[i] {
			t.Fatalf("order = %v, want %v", gotIPs, want)
		}
	}
	if got[0].Priority != prioDefault {
		t.Errorf("first candidate priority = %d, want default(%d)", got[0].Priority, prioDefault)
	}
	if got[1].Priority != prioPhysical {
		t.Errorf("physical priority = %d, want physical(%d)", got[1].Priority, prioPhysical)
	}
	if got[2].Priority != prioVirtual || got[3].Priority != prioVirtual {
		t.Errorf("docker0/veth priorities = %d/%d, want virtual(%d)", got[2].Priority, got[3].Priority, prioVirtual)
	}
	// The prefix is the interface subnet, so same-subnet matching works.
	if got[0].Prefix.String() != "192.168.1.0/24" {
		t.Errorf("eth0 prefix = %s, want 192.168.1.0/24", got[0].Prefix)
	}
}

// SameSubnet matches a remote address against the local interfaces' subnets.
func TestSameSubnet(t *testing.T) {
	t.Parallel()
	addrs := []Addr{
		{IP: addr(t, "192.168.1.20"), Prefix: pfx(t, "192.168.1.0/24"), Iface: "eth0"},
		{IP: addr(t, "10.8.0.3"), Prefix: pfx(t, "10.8.0.0/24"), Iface: "eth1"},
	}
	if p, ok := SameSubnet(addrs, addr(t, "192.168.1.99")); !ok || p.String() != "192.168.1.0/24" {
		t.Errorf("SameSubnet(192.168.1.99) = %v, %v; want 192.168.1.0/24", p, ok)
	}
	if _, ok := SameSubnet(addrs, addr(t, "8.8.8.8")); ok {
		t.Error("SameSubnet(8.8.8.8) matched, want no match")
	}
	// 4-in-6 remote form still matches the IPv4 subnet.
	if _, ok := SameSubnet(addrs, addr(t, "::ffff:10.8.0.9")); !ok {
		t.Error("SameSubnet(::ffff:10.8.0.9) = no match, want 10.8.0.0/24")
	}
}

func TestPrefixOf(t *testing.T) {
	t.Parallel()
	// A 4-byte IPv4 net and a 16-byte IPv6 net both convert, keeping the
	// interface's own address (not the masked network).
	v4 := &net.IPNet{IP: net.IP{192, 168, 1, 20}, Mask: net.CIDRMask(24, 32)}
	if p, ok := prefixOf(v4); !ok || p.Addr().String() != "192.168.1.20" || p.Masked().String() != "192.168.1.0/24" {
		t.Errorf("prefixOf(v4) = %v (addr %v), %v", p, p.Addr(), ok)
	}
	v6 := &net.IPNet{IP: net.ParseIP("fd00::1"), Mask: net.CIDRMask(64, 128)}
	if p, ok := prefixOf(v6); !ok || p.Addr().String() != "fd00::1" || p.Masked().String() != "fd00::/64" {
		t.Errorf("prefixOf(v6) = %v (addr %v), %v", p, p.Addr(), ok)
	}
}

// buildMonitor retains CGNAT (100.64.0.0/10) unicast addresses used by cellular
// and VPN/TUN interfaces while build (used by List) still excludes them, and
// both drop loopback, link-local, unspecified, multicast, and down interfaces.
func TestBuildMonitorIncludesCGNAT(t *testing.T) {
	t.Parallel()
	raw := []rawIface{
		{Name: "en0", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.1.20/24")}},
		{Name: "pdp_ip0", Up: true, Addrs: []netip.Prefix{pfx(t, "100.64.12.34/10")}}, // cellular CGNAT
		{Name: "utun3", Up: true, Addrs: []netip.Prefix{pfx(t, "100.100.1.2/32")}},    // VPN/Tailscale CGNAT
		{Name: "lo", Up: true, Addrs: []netip.Prefix{pfx(t, "127.0.0.1/8"), pfx(t, "::1/128")}},
		{Name: "en1", Up: true, Addrs: []netip.Prefix{pfx(t, "169.254.1.1/16"), pfx(t, "fe80::1/64")}},
		{Name: "en2", Up: true, Addrs: []netip.Prefix{pfx(t, "0.0.0.0/32"), pfx(t, "224.0.0.1/32")}},
		{Name: "utun4", Up: false, Addrs: []netip.Prefix{pfx(t, "100.64.99.9/32")}}, // down
	}

	dialable := build(raw, "en0", "en0")
	if len(dialable) != 1 || dialable[0].IP.String() != "192.168.1.20" {
		t.Fatalf("build (List) kept %+v, want only 192.168.1.20 (CGNAT excluded)", dialable)
	}

	mon := buildMonitor(raw, "en0", "en0")
	want := []string{"192.168.1.20", "100.64.12.34", "100.100.1.2"}
	var got []string
	for _, a := range mon {
		got = append(got, a.IP.String())
	}
	if len(got) != len(want) {
		t.Fatalf("buildMonitor kept %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("buildMonitor = %v, want %v", got, want)
		}
	}
}

func TestSetPlatformInterfaces(t *testing.T) {
	t.Cleanup(func() { SetPlatformInterfaces(nil) })

	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "wlan0",
			Addrs:     []netip.Prefix{pfx(t, "192.168.1.42/24"), pfx(t, "fe80::1/64")},
			IsDefault: true,
			IsUp:      true,
		},
		{
			Name:  "rmnet_data0",
			Addrs: []netip.Prefix{pfx(t, "100.64.5.6/10"), pfx(t, "2001:db8::5/64")},
			IsUp:  true,
		},
		{
			Name:           "vpn0",
			Addrs:          []netip.Prefix{pfx(t, "10.8.0.2/24")},
			IsUp:           true,
			IsPointToPoint: true,
		},
		{
			Name:       "lo",
			Addrs:      []netip.Prefix{pfx(t, "127.0.0.1/8")},
			IsUp:       true,
			IsLoopback: true,
		},
		{
			Name:  "eth1",
			Addrs: []netip.Prefix{pfx(t, "10.0.0.9/24")},
			IsUp:  false,
		},
	})

	// List excludes CGNAT, link-local, loopback, and down interfaces, and sorts
	// default first, then physical, then virtual.
	got := List()
	wantIPs := []string{"192.168.1.42", "2001:db8::5", "10.8.0.2"}
	if len(got) != len(wantIPs) {
		t.Fatalf("List() = %+v, want IPs %v", got, wantIPs)
	}
	for i, want := range wantIPs {
		if got[i].IP.String() != want {
			t.Fatalf("List()[%d] = %s, want %s (full: %+v)", i, got[i].IP, want, got)
		}
	}
	if got[0].Priority != prioDefault || got[0].Iface != "wlan0" || got[0].Prefix.String() != "192.168.1.0/24" {
		t.Fatalf("List()[0] = %+v, want default wlan0 192.168.1.0/24", got[0])
	}
	if got[1].Priority != prioPhysical || got[1].Iface != "rmnet_data0" {
		t.Fatalf("List()[1] = %+v, want physical rmnet_data0", got[1])
	}
	if got[2].Priority != prioVirtual || got[2].Iface != "vpn0" {
		t.Fatalf("List()[2] = %+v, want virtual vpn0 (IsPointToPoint)", got[2])
	}
	if !hasPublicIPv6(got) {
		t.Fatal("hasPublicIPv6(List()) = false, want true")
	}
	if HasRoutedPublicIPv6(got) {
		t.Fatal("HasRoutedPublicIPv6(List()) = true, want false (default wlan0 has no public IPv6)")
	}

	// ListMonitor retains CGNAT (100.64.5.6) as well.
	mon := ListMonitor()
	wantMon := []string{"192.168.1.42", "100.64.5.6", "2001:db8::5", "10.8.0.2"}
	if len(mon) != len(wantMon) {
		t.Fatalf("ListMonitor() = %+v, want IPs %v", mon, wantMon)
	}
	for i, want := range wantMon {
		if mon[i].IP.String() != want {
			t.Fatalf("ListMonitor()[%d] = %s, want %s", i, mon[i].IP, want)
		}
	}

	// Non-nil empty slice represents offline without falling back to OS net.Interfaces().
	SetPlatformInterfaces([]PlatformInterface{})
	if got := List(); len(got) != 0 {
		t.Fatalf("List() with empty platform snapshot = %+v, want empty", got)
	}

	// Clearing with nil restores OS enumeration.
	SetPlatformInterfaces(nil)
	if _, _, ok := platformSnapshot(); ok {
		t.Fatal("platformSnapshot() still active after SetPlatformInterfaces(nil)")
	}
}

func TestDefaultIfaceNamesPerFamily(t *testing.T) {
	orig := udpRouteLocalIP
	t.Cleanup(func() { udpRouteLocalIP = orig })

	raw := []rawIface{
		{Name: "en0", Up: true, Addrs: []netip.Prefix{pfx(t, "2001:db8::42/64")}},
		{Name: "utun0", Up: true, Addrs: []netip.Prefix{pfx(t, "fd00::1/64")}},
	}

	// IPv6-only host: defaultV4 is "", defaultV6 is en0.
	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "[2001:4860:4860::8888]:53" {
			return addr(t, "2001:db8::42"), true
		}
		return netip.Addr{}, false
	}
	if got4, got6 := defaultIfaceNames(raw); got4 != "" || got6 != "en0" {
		t.Fatalf("defaultIfaceNames(IPv6-only) = (%q, %q), want (%q, %q)", got4, got6, "", "en0")
	}

	// Split-route dual-stack host: IPv4 on utun0, IPv6 on en0 resolved independently.
	rawSplit := []rawIface{
		{Name: "en0", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.1.10/24"), pfx(t, "2001:db8::42/64")}},
		{Name: "utun0", Up: true, Addrs: []netip.Prefix{pfx(t, "10.8.0.2/24")}},
	}
	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "8.8.8.8:53" {
			return addr(t, "10.8.0.2"), true
		}
		if target == "[2001:4860:4860::8888]:53" {
			return addr(t, "2001:db8::42"), true
		}
		return netip.Addr{}, false
	}
	if got4, got6 := defaultIfaceNames(rawSplit); got4 != "utun0" || got6 != "en0" {
		t.Fatalf("defaultIfaceNames(split-route) = (%q, %q), want (%q, %q)", got4, got6, "utun0", "en0")
	}

	// When IPv4 returns an unmatched address, IPv6 is still resolved.
	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "8.8.8.8:53" {
			return addr(t, "10.99.99.99"), true
		}
		if target == "[2001:4860:4860::8888]:53" {
			return addr(t, "2001:db8::42"), true
		}
		return netip.Addr{}, false
	}
	if got4, got6 := defaultIfaceNames(rawSplit); got4 != "" || got6 != "en0" {
		t.Fatalf("defaultIfaceNames(unmatched v4) = (%q, %q), want (%q, %q)", got4, got6, "", "en0")
	}

	// Empty raw returns ("", "").
	if got4, got6 := defaultIfaceNames(nil); got4 != "" || got6 != "" {
		t.Fatalf("defaultIfaceNames(nil) = (%q, %q), want empty", got4, got6)
	}
}

func TestCanRoute(t *testing.T) {
	t.Parallel()

	v4Only := []Addr{
		{IP: addr(t, "192.168.1.20"), Prefix: pfx(t, "192.168.1.0/24"), Iface: "en0", Priority: prioDefault},
	}
	v4DefaultSecondaryV6 := []Addr{
		{IP: addr(t, "192.168.1.20"), Prefix: pfx(t, "192.168.1.0/24"), Iface: "en0", Priority: prioDefault},
		{IP: addr(t, "2001:db8::20"), Prefix: pfx(t, "2001:db8::/64"), Iface: "en1", Priority: prioPhysical},
	}
	routedPublicV6 := []Addr{
		{IP: addr(t, "192.168.1.20"), Prefix: pfx(t, "192.168.1.0/24"), Iface: "en0", Priority: prioDefault},
		{IP: addr(t, "2001:db8::20"), Prefix: pfx(t, "2001:db8::/64"), Iface: "en0", Priority: prioDefault},
	}
	ulaLocal := []Addr{
		{IP: addr(t, "192.168.1.20"), Prefix: pfx(t, "192.168.1.0/24"), Iface: "en0", Priority: prioDefault},
		{IP: addr(t, "fd00:1::20"), Prefix: pfx(t, "fd00:1::/64"), Iface: "en0", Priority: prioDefault},
	}
	loopbackV6Only := []Addr{
		{IP: addr(t, "::1"), Prefix: pfx(t, "::1/128"), Iface: "lo0", Priority: prioVirtual},
	}

	cases := []struct {
		name  string
		addrs []Addr
		ip    netip.Addr
		want  bool
	}{
		{"invalid addr allowed", nil, netip.Addr{}, true},
		{"ipv4 allowed on empty addrs", nil, addr(t, "203.0.113.5"), true},
		{"ipv4 private allowed on v4-only", v4Only, addr(t, "10.0.0.1"), true},
		{"4-in-6 mapped ipv4 allowed", nil, addr(t, "::ffff:203.0.113.5"), true},
		{"loopback v6 allowed on v4-only", v4Only, addr(t, "::1"), true},
		{"public v6 rejected on v4-only", v4Only, addr(t, "2001:db8::99"), false},
		{"public v6 rejected when only on non-default iface", v4DefaultSecondaryV6, addr(t, "2001:db8::99"), false},
		{"public v6 allowed when on default iface", routedPublicV6, addr(t, "2001:db8::99"), true},
		{"nat64 v6 allowed when public v6 routed", routedPublicV6, addr(t, "64:ff9b::cb00:7105"), true},
		{"ula rejected on v4-only", v4Only, addr(t, "fd00:1::99"), false},
		{"ula rejected when host has only public v6", routedPublicV6, addr(t, "fd00:1::99"), false},
		{"ula rejected on foreign subnet", ulaLocal, addr(t, "fd00:2::99"), false},
		{"ula allowed on matching subnet", ulaLocal, addr(t, "fd00:1::99"), true},
		{"link-local rejected on v4-only", v4Only, addr(t, "fe80::1"), false},
		{"link-local rejected when only ::1 in addrs", loopbackV6Only, addr(t, "fe80::1"), false},
		{"link-local allowed when host has ULA", ulaLocal, addr(t, "fe80::1"), true},
		{"link-local allowed when host has non-default v6", v4DefaultSecondaryV6, addr(t, "fe80::1"), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := CanRoute(tc.addrs, tc.ip); got != tc.want {
				t.Errorf("CanRoute(%v, %v) = %v, want %v", tc.addrs, tc.ip, got, tc.want)
			}
		})
	}
}

func TestIsNoisyRoamIface(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		want bool
	}{
		{"awdl0", true},
		{"AWDL0", true},
		{"llw0", true},
		{"anpi0", true},
		{"anpi1", true},
		{"ap1", true},
		{"ipsec0", true},
		{"bridge0", true},
		{"bridge100", true},
		{"lo0", true},
		{"lo", true},
		{"loopback", true},
		{"Loopback", true},
		{"", false},
		{"Local Area Connection", false},
		{"Local Area Connection 2", false},
		{"Apple Mobile Device Ethernet", false},
		{"bridge-lan", false},
		{"bridge", false},
		{"ap", false},
		{"en0", false},
		{"en1", false},
		{"pdp_ip0", false},
		{"utun3", false},
		{"eth0", false},
		{"wlan0", false},
		{"wg0", false},
		{"tailscale0", false},
		{"rmnet_data0", false},
	}
	for _, tc := range cases {
		if got := IsNoisyRoamIface(tc.name); got != tc.want {
			t.Errorf("IsNoisyRoamIface(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestHasRoutedPublicIPv6SplitRouteAndUnroutedV6(t *testing.T) {
	orig := udpRouteLocalIP
	t.Cleanup(func() { udpRouteLocalIP = orig })

	// Case 1: Split-route host — IPv4-only VPN (utun0) is defaultV4 while
	// native physical interface (en0) carries public IPv6 and is defaultV6.
	rawSplit := []rawIface{
		{Name: "utun0", Up: true, PointToPoint: true, Addrs: []netip.Prefix{pfx(t, "10.8.0.2/24")}},
		{Name: "en0", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.1.20/24"), pfx(t, "2001:db8::20/64")}},
	}
	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		switch target {
		case "8.8.8.8:53":
			return addr(t, "10.8.0.2"), true
		case "[2001:4860:4860::8888]:53":
			return addr(t, "2001:db8::20"), true
		}
		return netip.Addr{}, false
	}
	def4, def6 := defaultIfaceNames(rawSplit)
	if def4 != "utun0" || def6 != "en0" {
		t.Fatalf("defaultIfaceNames(split) = (%q, %q), want (utun0, en0)", def4, def6)
	}
	addrs := build(rawSplit, def4, def6)
	if !HasRoutedPublicIPv6(addrs) {
		t.Fatalf("HasRoutedPublicIPv6(split-route VPN) = false, want true (addrs=%+v)", addrs)
	}
	if !CanRoute(addrs, addr(t, "2001:db8::99")) {
		t.Fatalf("CanRoute(public IPv6 on split-route VPN) = false, want true")
	}
	// Verify per-family prioDefault assignment: utun0 v4 and en0 v6 are prioDefault,
	// while en0 v4 is prioPhysical.
	for _, a := range addrs {
		switch {
		case a.Iface == "utun0" && a.IP.Is4() && a.Priority != prioDefault:
			t.Errorf("utun0 v4 priority = %d, want prioDefault", a.Priority)
		case a.Iface == "en0" && a.IP.Is6() && a.Priority != prioDefault:
			t.Errorf("en0 v6 priority = %d, want prioDefault", a.Priority)
		case a.Iface == "en0" && a.IP.Is4() && a.Priority != prioPhysical:
			t.Errorf("en0 v4 priority = %d, want prioPhysical", a.Priority)
		}
	}

	// Case 2: Global IPv6 address sits on defaultV4 interface (en0), but there
	// is NO IPv6 default route (defaultV6 == ""). Must NOT falsely report true.
	rawNoV6Default := []rawIface{
		{Name: "en0", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.1.20/24"), pfx(t, "2001:db8::20/64")}},
	}
	udpRouteLocalIP = func(target string) (netip.Addr, bool) {
		if target == "8.8.8.8:53" {
			return addr(t, "192.168.1.20"), true
		}
		return netip.Addr{}, false
	}
	def4, def6 = defaultIfaceNames(rawNoV6Default)
	if def4 != "en0" || def6 != "" {
		t.Fatalf("defaultIfaceNames(no v6 route) = (%q, %q), want (en0, empty)", def4, def6)
	}
	addrsNoV6 := build(rawNoV6Default, def4, def6)
	if HasRoutedPublicIPv6(addrsNoV6) {
		t.Fatalf("HasRoutedPublicIPv6(unrouted v6 on defaultV4) = true, want false (addrs=%+v)", addrsNoV6)
	}
	if CanRoute(addrsNoV6, addr(t, "2001:db8::99")) {
		t.Fatalf("CanRoute(public IPv6 with no v6 default route) = true, want false")
	}
}

func TestBuildWindowsVirtualNICClassification(t *testing.T) {
	t.Parallel()
	raw := []rawIface{
		{Name: "Wi-Fi", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.1.50/24")}},
		{Name: "Ethernet", Up: true, Addrs: []netip.Prefix{pfx(t, "10.10.0.50/24")}},
		{Name: "vEthernet (WSL (Hyper-V firewall))", Up: true, Addrs: []netip.Prefix{pfx(t, "172.24.16.1/20")}},
		{Name: "vEthernet (Default Switch)", Up: true, Addrs: []netip.Prefix{pfx(t, "172.28.144.1/20")}},
		{Name: "VMware Network Adapter VMnet1", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.152.1/24")}},
		{Name: "VMware Network Adapter VMnet8", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.234.1/24")}},
		{Name: "VirtualBox Host-Only Network", Up: true, Addrs: []netip.Prefix{pfx(t, "192.168.56.1/24")}},
		{Name: "Tailscale", Up: true, Addrs: []netip.Prefix{pfx(t, "fd7a:115c:a1e0::1/128")}},
		{Name: "WireGuard Tunnel", Up: true, Addrs: []netip.Prefix{pfx(t, "10.66.66.2/32")}},
	}

	got := build(raw, "Wi-Fi", "Wi-Fi")
	byIface := make(map[string]Addr, len(got))
	for _, a := range got {
		byIface[a.Iface] = a
	}

	wantPrio := map[string]int{
		"Wi-Fi":                              prioDefault,
		"Ethernet":                           prioPhysical,
		"vEthernet (WSL (Hyper-V firewall))": prioVirtual,
		"vEthernet (Default Switch)":         prioVirtual,
		"VMware Network Adapter VMnet1":      prioVirtual,
		"VMware Network Adapter VMnet8":      prioVirtual,
		"VirtualBox Host-Only Network":       prioVirtual,
		"Tailscale":                          prioVirtual,
		"WireGuard Tunnel":                   prioVirtual,
	}
	for name, want := range wantPrio {
		a, ok := byIface[name]
		if !ok {
			t.Errorf("interface %q missing from build() output", name)
			continue
		}
		if a.Priority != want {
			t.Errorf("interface %q priority = %d, want %d", name, a.Priority, want)
		}
	}

	// vEthernet (WSL ...) must remain included in List() so Windows <-> WSL2
	// direct QUIC SameSubnet matching continues to work.
	if _, ok := SameSubnet(got, addr(t, "172.24.16.42")); !ok {
		t.Fatal("SameSubnet failed to match WSL2 peer 172.24.16.42 on vEthernet (WSL)")
	}
}

func TestIsNoisyRoamIfaceWindowsVirtualAdapters(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		want bool
	}{
		{"vEthernet (WSL)", true},
		{"vEthernet (WSL (Hyper-V firewall))", true},
		{"vEthernet (Default Switch)", true},
		{"vEthernet (External)", true},
		{"VMware Network Adapter VMnet1", true},
		{"VMware Network Adapter VMnet8", true},
		{"VirtualBox Host-Only Network", true},
		{"VirtualBox Host-Only Ethernet Adapter", true},
		{"Hyper-V Virtual Ethernet Adapter", true},
		{"Loopback Pseudo-Interface 1", true},
		{"vmnet1", true},
		{"vmnet8", true},
		{"vboxnet0", true},
		// Physical and VPN adapters remain visible to roam detection.
		{"Ethernet", false},
		{"Ethernet 2", false},
		{"Wi-Fi", false},
		{"Tailscale", false},
		{"WireGuard", false},
		{"WireGuard Tunnel", false},
	}
	for _, tc := range cases {
		if got := IsNoisyRoamIface(tc.name); got != tc.want {
			t.Errorf("IsNoisyRoamIface(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
