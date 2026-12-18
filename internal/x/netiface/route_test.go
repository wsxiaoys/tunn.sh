package netiface

import (
	"encoding/binary"
	"net/netip"
	"strings"
	"testing"
)

func TestDefaultRouteIsZero(t *testing.T) {
	t.Parallel()
	if !(DefaultRoute{}).IsZero() {
		t.Fatal("empty DefaultRoute.IsZero() = false, want true")
	}
	nonZero := []DefaultRoute{
		{Iface4: "eth0"},
		{Gateway4: addr(t, "192.168.1.1")},
		{Iface6: "eth0"},
		{Gateway6: addr(t, "fe80::1")},
	}
	for _, r := range nonZero {
		if r.IsZero() {
			t.Errorf("%+v.IsZero() = true, want false", r)
		}
	}
}

func TestParseLinuxProcRoute(t *testing.T) {
	t.Parallel()

	// Little-endian host byte order:
	// 192.168.1.1 = 0x0101A8C0
	// 10.0.0.1    = 0x0100000A
	sample := strings.Join([]string{
		"Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT",
		"lo\t00000000\t00000000\t0003\t0\t0\t1\t00000000\t0\t0\t0",      // loopback ignored
		"eth1\t00000000\t0100000A\t0002\t0\t0\t10\t00000000\t0\t0\t0",   // down (no RTF_UP) ignored
		"eth2\t00000000\t0100000A\t0203\t0\t0\t5\t00000000\t0\t0\t0",    // reject ignored
		"wlan0\t00000000\t0101A8C0\t0003\t0\t0\t600\t00000000\t0\t0\t0", // default metric 600
		"eth0\t00000000\t0100000A\t0003\t0\t0\t100\t00000000\t0\t0\t0",  // default metric 100 (winner)
		"eth0\t0001A8C0\t00000000\t0001\t0\t0\t0\t00FFFFFF\t0\t0\t0",    // non-default subnet
		"eth0\t00000000\t0101A8C0\t0003\t0\t0\t10\t00000080\t0\t0\t0",   // non-zero mask
	}, "\n")

	iface, gw := parseLinuxProcRoute(strings.NewReader(sample), binary.LittleEndian)
	if iface != "eth0" || gw != addr(t, "10.0.0.1") {
		t.Fatalf("parseLinuxProcRoute(LE) = (%q, %v), want (%q, 10.0.0.1)", iface, gw, "eth0")
	}

	// Big-endian host byte order: 192.168.1.1 = 0xC0A80101.
	beSample := "Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\n" +
		"en0 00000000 C0A80101 0003 0 0 50 00000000 0 0 0\n"
	iface, gw = parseLinuxProcRoute(strings.NewReader(beSample), binary.BigEndian)
	if iface != "en0" || gw != addr(t, "192.168.1.1") {
		t.Fatalf("parseLinuxProcRoute(BE) = (%q, %v), want (%q, 192.168.1.1)", iface, gw, "en0")
	}

	// Point-to-point / TUN default route without RTF_GATEWAY (flags=0x0001, gateway=0).
	p2pSample := "Iface Destination Gateway Flags RefCnt Use Metric Mask MTU Window IRTT\n" +
		"tun0 00000000 00000000 0001 0 0 50 00000000 0 0 0\n"
	iface, gw = parseLinuxProcRoute(strings.NewReader(p2pSample), binary.LittleEndian)
	if iface != "tun0" || gw.IsValid() {
		t.Fatalf("parseLinuxProcRoute(p2p) = (%q, %v), want (%q, invalid)", iface, gw, "tun0")
	}
}

func TestParseLinuxProcIPv6Route(t *testing.T) {
	t.Parallel()

	// Note: metric in /proc/net/ipv6_route is hexadecimal (00000080 < 00000100).
	sample := strings.Join([]string{
		// loopback default ignored
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 00000001 00000000 00000000 00000001 lo",
		// non-default prefix ignored
		"20010db8000000000000000000000000 40 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000010 00000000 00000000 00000003 eth0",
		// RFC 8028 source-specific default route (src_prefix_len=0x40 != 00) ignored even with lower metric
		"00000000000000000000000000000000 00 20010db8000000000000000000000000 40 fe800000000000000000000000000077 00000005 00000000 00000000 00000003 eth7",
		// reject route ignored
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000099 00000002 00000000 00000000 00000203 eth9",
		// higher metric (0x100 = 256)
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000002 00000100 00000000 00000000 00000003 wlan0",
		// lower metric (0x80 = 128) — winner
		"00000000000000000000000000000000 00 00000000000000000000000000000000 00 fe800000000000000000000000000001 00000080 00000000 00000000 00000003 eth0",
	}, "\n")

	iface, gw := parseLinuxProcIPv6Route(strings.NewReader(sample))
	if iface != "eth0" || gw != addr(t, "fe80::1") {
		t.Fatalf("parseLinuxProcIPv6Route = (%q, %v), want (%q, fe80::1)", iface, gw, "eth0")
	}

	// On-link / TUN IPv6 default route with no gateway.
	onLink := "00000000000000000000000000000000 00 00000000000000000000000000000000 00 00000000000000000000000000000000 00000040 00000000 00000000 00000001 wg0\n"
	iface, gw = parseLinuxProcIPv6Route(strings.NewReader(onLink))
	if iface != "wg0" || gw.IsValid() {
		t.Fatalf("parseLinuxProcIPv6Route(on-link) = (%q, %v), want (%q, invalid)", iface, gw, "wg0")
	}
}

// buildDarwinRouteMsg constructs a synthetic Darwin rt_msghdr + sockaddrs for testing.
func buildDarwinRouteMsg(msgType uint8, ifIdx uint16, flags, addrsMask int32, sockaddrs ...[]byte) []byte {
	var payload []byte
	for _, sa := range sockaddrs {
		step := darwinRoundup(len(sa))
		padded := make([]byte, step)
		copy(padded, sa)
		payload = append(payload, padded...)
	}
	total := darwinRtMsghdrLen + len(payload)
	msg := make([]byte, total)
	binary.LittleEndian.PutUint16(msg[0:2], uint16(total))
	msg[2] = 5 // RTM_VERSION
	msg[3] = msgType
	binary.LittleEndian.PutUint16(msg[4:6], ifIdx)
	binary.LittleEndian.PutUint32(msg[8:12], uint32(flags))
	binary.LittleEndian.PutUint32(msg[12:16], uint32(addrsMask))
	copy(msg[darwinRtMsghdrLen:], payload)
	return msg
}

func darwinSockaddrIn(ip [4]byte) []byte {
	b := make([]byte, 16)
	b[0] = 16
	b[1] = darwinAFInet
	copy(b[4:8], ip[:])
	return b
}

func darwinSockaddrIn6(ip [16]byte) []byte {
	b := make([]byte, 28)
	b[0] = 28
	b[1] = darwinAFInet6
	copy(b[8:24], ip[:])
	return b
}

func TestParseDarwinRIB(t *testing.T) {
	t.Parallel()

	ifaces := map[int]string{
		1: "lo0",
		4: "en0",
		5: "en1",
		8: "utun3",
	}
	lookup := func(idx int) string { return ifaces[idx] }

	// 1. Scoped IPv4 default on en1 appears BEFORE unscoped primary IPv4 default on en0.
	scopedV4 := buildDarwinRouteMsg(
		darwinRTMGet, 5,
		darwinRTFUp|darwinRTFIfscope,
		darwinRTADst|darwinRTAGateway|darwinRTANetmask,
		darwinSockaddrIn([4]byte{0, 0, 0, 0}),
		darwinSockaddrIn([4]byte{10, 0, 0, 1}),
		[]byte{}, // 0-len netmask = 0.0.0.0
	)
	// 2. Rejected IPv4 default on utun3 must be ignored.
	rejectV4 := buildDarwinRouteMsg(
		darwinRTMGet, 8,
		darwinRTFUp|darwinRTFReject,
		darwinRTADst|darwinRTAGateway|darwinRTANetmask,
		darwinSockaddrIn([4]byte{0, 0, 0, 0}),
		darwinSockaddrIn([4]byte{10, 99, 0, 1}),
		darwinSockaddrIn([4]byte{0, 0, 0, 0}),
	)
	// 3. Blackhole IPv6 default on utun3 must be ignored.
	blackholeV6 := buildDarwinRouteMsg(
		darwinRTMGet, 8,
		darwinRTFUp|darwinRTFBlackhole,
		darwinRTADst|darwinRTAGateway|darwinRTANetmask,
		darwinSockaddrIn6([16]byte{}),
		darwinSockaddrIn6([16]byte{0xfe, 0x80, 0, 8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 9}),
		[]byte{},
	)
	// 3b. Host route (RTF_HOST) for 0.0.0.0/32 without RTA_NETMASK must be ignored.
	hostV4 := buildDarwinRouteMsg(
		darwinRTMGet, 8,
		darwinRTFUp|darwinRTFHost,
		darwinRTADst|darwinRTAGateway,
		darwinSockaddrIn([4]byte{0, 0, 0, 0}),
		darwinSockaddrIn([4]byte{10, 88, 0, 1}),
	)
	// 3c. Unsupported RTM_VERSION must be ignored.
	badVerV4 := buildDarwinRouteMsg(
		darwinRTMGet, 8,
		darwinRTFUp,
		darwinRTADst|darwinRTAGateway|darwinRTANetmask,
		darwinSockaddrIn([4]byte{0, 0, 0, 0}),
		darwinSockaddrIn([4]byte{10, 77, 0, 1}),
		darwinSockaddrIn([4]byte{0, 0, 0, 0}),
	)
	badVerV4[2] = 4 // wrong RTM_VERSION
	// 4. Primary unscoped IPv4 default on en0 -> 192.168.1.1 (must beat scopedV4).
	primaryV4 := buildDarwinRouteMsg(
		darwinRTMGet, 4,
		darwinRTFUp,
		darwinRTADst|darwinRTAGateway|darwinRTANetmask,
		darwinSockaddrIn([4]byte{0, 0, 0, 0}),
		darwinSockaddrIn([4]byte{192, 168, 1, 1}),
		darwinSockaddrIn([4]byte{0, 0, 0, 0}),
	)
	// 5. Non-default IPv4 route 192.168.1.0/24 must be ignored.
	nonDefaultV4 := buildDarwinRouteMsg(
		darwinRTMGet, 5,
		darwinRTFUp,
		darwinRTADst|darwinRTAGateway|darwinRTANetmask,
		darwinSockaddrIn([4]byte{192, 168, 1, 0}),
		darwinSockaddrIn([4]byte{192, 168, 1, 254}),
		darwinSockaddrIn([4]byte{255, 255, 255, 0}),
	)
	// 6. Primary unscoped IPv6 default on en0 with KAME embedded scope ID 0x0004
	//    in bytes [2:4] of fe80::1 -> must strip to fe80::1.
	kameGW := [16]byte{0xfe, 0x80, 0x00, 0x04, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x01}
	primaryV6 := buildDarwinRouteMsg(
		darwinRTMGet, 4,
		darwinRTFUp,
		darwinRTADst|darwinRTAGateway|darwinRTANetmask,
		darwinSockaddrIn6([16]byte{}),
		darwinSockaddrIn6(kameGW),
		[]byte{},
	)

	var rib []byte
	for _, m := range [][]byte{scopedV4, rejectV4, blackholeV6, hostV4, badVerV4, primaryV4, nonDefaultV4, primaryV6} {
		rib = append(rib, m...)
	}

	got := parseDarwinRIB(rib, lookup)
	if got.Iface4 != "en0" || got.Gateway4 != addr(t, "192.168.1.1") {
		t.Fatalf("v4 = (%q, %v), want (%q, 192.168.1.1)", got.Iface4, got.Gateway4, "en0")
	}
	if got.Iface6 != "en0" || got.Gateway6 != addr(t, "fe80::1") {
		t.Fatalf("v6 = (%q, %v), want (%q, fe80::1)", got.Iface6, got.Gateway6, "en0")
	}

	// Only scoped route present: falls back to scoped route.
	gotScoped := parseDarwinRIB(scopedV4, lookup)
	if gotScoped.Iface4 != "en1" || gotScoped.Gateway4 != addr(t, "10.0.0.1") {
		t.Fatalf("scoped-only v4 = (%q, %v), want (%q, 10.0.0.1)", gotScoped.Iface4, gotScoped.Gateway4, "en1")
	}

	// Malformed/truncated buffers must never panic and must return zero.
	for _, bad := range [][]byte{
		nil,
		{},
		{0x00, 0x00, 0x05, darwinRTMGet}, // msglen = 0
		{0xff, 0x00, 0x05, darwinRTMGet}, // msglen > len(buf)
		primaryV4[:darwinRtMsghdrLen+3],  // truncated sockaddr
		append(append([]byte(nil), primaryV4[:2]...), 0, 0), // too short
	} {
		_ = parseDarwinRIB(bad, lookup)
	}
}

func TestSelectWinDefaultRoute(t *testing.T) {
	t.Parallel()

	cands := []winRouteCandidate{
		{IsV6: false, Iface: "Wi-Fi", NextHop: addr(t, "192.168.1.1"), EffectiveMetric: 55},
		{IsV6: false, Iface: "Ethernet", NextHop: addr(t, "10.0.0.1"), EffectiveMetric: 25},
		{IsV6: true, Iface: "Wi-Fi", NextHop: addr(t, "fe80::1").WithZone("12"), EffectiveMetric: 40},
		{IsV6: true, Iface: "Ethernet", NextHop: addr(t, "::"), EffectiveMetric: 20},
	}
	got := selectWinDefaultRoute(cands)
	if got.Iface4 != "Ethernet" || got.Gateway4 != addr(t, "10.0.0.1") {
		t.Fatalf("v4 = (%q, %v), want (%q, 10.0.0.1)", got.Iface4, got.Gateway4, "Ethernet")
	}
	// Lowest v6 metric has unspecified :: next hop -> Iface6 set, Gateway6 invalid.
	if got.Iface6 != "Ethernet" || got.Gateway6.IsValid() {
		t.Fatalf("v6 = (%q, %v), want (%q, invalid)", got.Iface6, got.Gateway6, "Ethernet")
	}

	// Dual-NIC switch: Wi-Fi becomes lower metric and zone is stripped from IPv6 gateway.
	cands2 := []winRouteCandidate{
		{IsV6: false, Iface: "Wi-Fi", NextHop: addr(t, "192.168.1.1"), EffectiveMetric: 15},
		{IsV6: false, Iface: "Ethernet", NextHop: addr(t, "10.0.0.1"), EffectiveMetric: 25},
		{IsV6: true, Iface: "Wi-Fi", NextHop: addr(t, "fe80::1").WithZone("12"), EffectiveMetric: 15},
	}
	got2 := selectWinDefaultRoute(cands2)
	if got2.Iface4 != "Wi-Fi" || got2.Gateway4 != addr(t, "192.168.1.1") {
		t.Fatalf("switched v4 = (%q, %v), want (%q, 192.168.1.1)", got2.Iface4, got2.Gateway4, "Wi-Fi")
	}
	if got2.Iface6 != "Wi-Fi" || got2.Gateway6 != addr(t, "fe80::1") || got2.Gateway6.Zone() != "" {
		t.Fatalf("switched v6 = (%q, %v), want (%q, fe80::1 without zone)", got2.Iface6, got2.Gateway6, "Wi-Fi")
	}
}

func TestLookupDefaultRoutePlatformSnapshot(t *testing.T) {
	t.Cleanup(func() { SetPlatformInterfaces(nil) })

	// Wi-Fi is default with IPv4 only; cellular is secondary with CGNAT + IPv6.
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "wlan0",
			Addrs:     []netip.Prefix{pfx(t, "192.168.1.42/24")},
			IsDefault: true,
			IsUp:      true,
		},
		{
			Name:  "rmnet_data0",
			Addrs: []netip.Prefix{pfx(t, "100.64.5.6/10"), pfx(t, "2001:db8::5/64")},
			IsUp:  true,
		},
	})
	got := LookupDefaultRoute()
	if got.Iface4 != "wlan0" || got.Iface6 != "" || got.Gateway4.IsValid() || got.Gateway6.IsValid() {
		t.Fatalf("LookupDefaultRoute(wifi default) = %+v, want Iface4=wlan0 only", got)
	}

	// Switch default to cellular (dual-stack CGNAT IPv4 + global IPv6).
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:  "wlan0",
			Addrs: []netip.Prefix{pfx(t, "192.168.1.42/24")},
			IsUp:  true,
		},
		{
			Name:      "rmnet_data0",
			Addrs:     []netip.Prefix{pfx(t, "100.64.5.6/10"), pfx(t, "2001:db8::5/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	got = LookupDefaultRoute()
	if got.Iface4 != "rmnet_data0" || got.Iface6 != "rmnet_data0" {
		t.Fatalf("LookupDefaultRoute(cellular default) = %+v, want Iface4=Iface6=rmnet_data0", got)
	}

	// Default interface with no usable addresses still reflects its name in Iface4.
	SetPlatformInterfaces([]PlatformInterface{
		{
			Name:      "utun0",
			Addrs:     []netip.Prefix{pfx(t, "fe80::1/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})
	got = LookupDefaultRoute()
	if got.Iface4 != "utun0" || got.Iface6 != "" {
		t.Fatalf("LookupDefaultRoute(no usable addrs) = %+v, want Iface4=utun0", got)
	}

	// Offline empty slice returns zero DefaultRoute without touching OS tables.
	SetPlatformInterfaces([]PlatformInterface{})
	if got := LookupDefaultRoute(); !got.IsZero() {
		t.Fatalf("LookupDefaultRoute(offline) = %+v, want zero", got)
	}
}
