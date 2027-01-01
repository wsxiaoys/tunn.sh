//go:build windows

package netiface

import (
	"net"
	"net/netip"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func stdlibEnumerateRawReference(t *testing.T) []rawIface {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("net.Interfaces: %v", err)
	}
	var raw []rawIface
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		var prefixes []netip.Prefix
		for _, a := range addrs {
			ipnet, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			if p, ok := prefixOf(ipnet); ok {
				prefixes = append(prefixes, p)
			}
		}
		raw = append(raw, rawIface{
			Name:         ifc.Name,
			Up:           true,
			PointToPoint: ifc.Flags&net.FlagPointToPoint != 0,
			Addrs:        prefixes,
		})
	}
	return raw
}

func TestWindowsEnumerateRawMatchesStdlib(t *testing.T) {
	t.Parallel()

	gotRaw := enumerateRaw()
	wantRaw := stdlibEnumerateRawReference(t)

	gotDef4, gotDef6 := defaultIfaceNames(gotRaw)
	wantDef4, wantDef6 := defaultIfaceNames(wantRaw)
	if gotDef4 != wantDef4 || gotDef6 != wantDef6 {
		t.Fatalf("defaultIfaceNames mismatch: got (%q, %q), want (%q, %q)", gotDef4, gotDef6, wantDef4, wantDef6)
	}

	gotList := build(gotRaw, gotDef4, gotDef6)
	wantList := build(wantRaw, wantDef4, wantDef6)
	if len(gotList) != len(wantList) {
		t.Fatalf("build(enumerateRaw) len=%d (%+v), want len=%d (%+v)", len(gotList), gotList, len(wantList), wantList)
	}
	for i := range wantList {
		if gotList[i] != wantList[i] {
			t.Errorf("build[%d] = %+v, want %+v", i, gotList[i], wantList[i])
		}
	}

	gotMon := buildMonitor(gotRaw, gotDef4, gotDef6)
	wantMon := buildMonitor(wantRaw, wantDef4, wantDef6)
	if len(gotMon) != len(wantMon) {
		t.Fatalf("buildMonitor(enumerateRaw) len=%d (%+v), want len=%d (%+v)", len(gotMon), gotMon, len(wantMon), wantMon)
	}
	for i := range wantMon {
		if gotMon[i] != wantMon[i] {
			t.Errorf("buildMonitor[%d] = %+v, want %+v", i, gotMon[i], wantMon[i])
		}
	}
}

func TestWindowsDefaultRouteInterfaceNamesResolve(t *testing.T) {
	t.Parallel()
	r := osDefaultRoute()
	for _, name := range []string{r.Iface4, r.Iface6} {
		if name == "" {
			continue
		}
		ifc, err := net.InterfaceByName(name)
		if err != nil {
			t.Errorf("osDefaultRoute returned %q which net.InterfaceByName rejected: %v", name, err)
			continue
		}
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			t.Errorf("osDefaultRoute returned non-up or loopback interface %q (flags=%v)", name, ifc.Flags)
		}
	}
}

func TestWinUnicastPrefix(t *testing.T) {
	t.Parallel()

	v4 := windows.RawSockaddrInet4{
		Family: windows.AF_INET,
		Addr:   [4]byte{192, 168, 10, 42},
	}
	v4SA := windows.SocketAddress{
		Sockaddr:       (*syscall.RawSockaddrAny)(unsafe.Pointer(&v4)),
		SockaddrLength: int32(unsafe.Sizeof(v4)),
	}
	if p, ok := winUnicastPrefix(v4SA, 24); !ok || p.Addr().String() != "192.168.10.42" || p.Masked().String() != "192.168.10.0/24" {
		t.Errorf("winUnicastPrefix(v4 /24) = (%v, %v), want 192.168.10.42/24", p, ok)
	}
	if p, ok := winUnicastPrefix(v4SA, 255); !ok || p.Bits() != 32 || p.Addr().String() != "192.168.10.42" {
		t.Errorf("winUnicastPrefix(v4 /255 clamp) = (%v, %v), want /32", p, ok)
	}

	v6 := windows.RawSockaddrInet6{
		Family: windows.AF_INET6,
		Addr:   [16]byte{0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1},
	}
	v6SA := windows.SocketAddress{
		Sockaddr:       (*syscall.RawSockaddrAny)(unsafe.Pointer(&v6)),
		SockaddrLength: int32(unsafe.Sizeof(v6)),
	}
	if p, ok := winUnicastPrefix(v6SA, 64); !ok || p.Addr().String() != "2001:db8::1" || p.Masked().String() != "2001:db8::/64" {
		t.Errorf("winUnicastPrefix(v6 /64) = (%v, %v), want 2001:db8::1/64", p, ok)
	}
	if p, ok := winUnicastPrefix(v6SA, 255); !ok || p.Bits() != 128 {
		t.Errorf("winUnicastPrefix(v6 /255 clamp) = (%v, %v), want /128", p, ok)
	}

	mapped := windows.RawSockaddrInet6{
		Family: windows.AF_INET6,
		Addr:   [16]byte{0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 10, 0, 0, 7},
	}
	mappedSA := windows.SocketAddress{
		Sockaddr:       (*syscall.RawSockaddrAny)(unsafe.Pointer(&mapped)),
		SockaddrLength: int32(unsafe.Sizeof(mapped)),
	}
	if p, ok := winUnicastPrefix(mappedSA, 128); !ok || !p.Addr().Is4() || p.Addr().String() != "10.0.0.7" || p.Bits() != 32 {
		t.Errorf("winUnicastPrefix(4-in-6) = (%v, %v), want 10.0.0.7/32", p, ok)
	}

	// Nil, truncated, and unknown family sockaddrs return (_, false) without panicking.
	if _, ok := winUnicastPrefix(windows.SocketAddress{}, 24); ok {
		t.Error("winUnicastPrefix(nil) = true, want false")
	}
	if _, ok := winUnicastPrefix(windows.SocketAddress{Sockaddr: v4SA.Sockaddr, SockaddrLength: 4}, 24); ok {
		t.Error("winUnicastPrefix(truncated v4) = true, want false")
	}
	if _, ok := winUnicastPrefix(windows.SocketAddress{Sockaddr: v6SA.Sockaddr, SockaddrLength: 8}, 64); ok {
		t.Error("winUnicastPrefix(truncated v6) = true, want false")
	}
	unknown := windows.RawSockaddrInet4{Family: 99}
	if _, ok := winUnicastPrefix(windows.SocketAddress{
		Sockaddr:       (*syscall.RawSockaddrAny)(unsafe.Pointer(&unknown)),
		SockaddrLength: int32(unsafe.Sizeof(unknown)),
	}, 24); ok {
		t.Error("winUnicastPrefix(unknown family) = true, want false")
	}
}

func BenchmarkWindowsEnumerateRaw(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		if raw := enumerateRaw(); len(raw) == 0 {
			b.Fatal("enumerateRaw returned no interfaces")
		}
	}
}

func BenchmarkWindowsList(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = List()
	}
}

func BenchmarkWindowsLookupDefaultRoute(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = LookupDefaultRoute()
	}
}

func BenchmarkWindowsStdlibEnumerateRawReference(b *testing.B) {
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		ifaces, err := net.Interfaces()
		if err != nil {
			b.Fatal(err)
		}
		for _, ifc := range ifaces {
			_, _ = ifc.Addrs()
		}
	}
}
