//go:build windows

package netiface

import (
	"net/netip"
	"runtime"
	"unsafe"

	"golang.org/x/sys/windows"
)

// enumerateRaw enumerates UP non-loopback Windows adapters and all of their
// unicast IP prefixes in a single GetAdaptersAddresses syscall instead of
// calling net.Interfaces() followed by per-interface net.(*Interface).Addrs()
// (which performs O(N) full GetAdaptersAddresses kernel traversals on Windows).
func enumerateRaw() []rawIface {
	const flags = windows.GAA_FLAG_INCLUDE_PREFIX |
		windows.GAA_FLAG_SKIP_ANYCAST |
		windows.GAA_FLAG_SKIP_MULTICAST |
		windows.GAA_FLAG_SKIP_DNS_SERVER
	const maxTries = 5

	var buf []byte
	size := uint32(15000)
	for tries := 0; tries < maxTries; tries++ {
		buf = make([]byte, size)
		err := windows.GetAdaptersAddresses(
			windows.AF_UNSPEC,
			flags,
			0,
			(*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])),
			&size,
		)
		if err == nil {
			if size == 0 {
				return nil
			}
			break
		}
		if err != windows.ERROR_BUFFER_OVERFLOW || size <= uint32(len(buf)) || tries == maxTries-1 {
			return nil
		}
	}

	var raw []rawIface
	for aa := (*windows.IpAdapterAddresses)(unsafe.Pointer(&buf[0])); aa != nil; aa = aa.Next {
		if aa.OperStatus != windows.IfOperStatusUp || aa.IfType == windows.IF_TYPE_SOFTWARE_LOOPBACK {
			continue
		}
		var prefixes []netip.Prefix
		for ua := aa.FirstUnicastAddress; ua != nil; ua = ua.Next {
			if p, ok := winUnicastPrefix(ua.Address, ua.OnLinkPrefixLength); ok {
				prefixes = append(prefixes, p)
			}
		}
		raw = append(raw, rawIface{
			Name:         windows.UTF16PtrToString(aa.FriendlyName),
			Up:           true,
			PointToPoint: aa.IfType == windows.IF_TYPE_PPP || aa.IfType == windows.IF_TYPE_TUNNEL,
			Addrs:        prefixes,
		})
	}
	runtime.KeepAlive(buf)
	return raw
}

func winUnicastPrefix(sa windows.SocketAddress, prefixLen uint8) (netip.Prefix, bool) {
	if sa.Sockaddr == nil || sa.SockaddrLength <= 0 {
		return netip.Prefix{}, false
	}
	switch sa.Sockaddr.Addr.Family {
	case windows.AF_INET:
		if uintptr(sa.SockaddrLength) < unsafe.Sizeof(windows.RawSockaddrInet4{}) {
			return netip.Prefix{}, false
		}
		v4 := (*windows.RawSockaddrInet4)(unsafe.Pointer(sa.Sockaddr))
		ip := netip.AddrFrom4(v4.Addr)
		bits := int(prefixLen)
		if bits > 32 {
			bits = 32
		}
		return netip.PrefixFrom(ip, bits), true
	case windows.AF_INET6:
		if uintptr(sa.SockaddrLength) < unsafe.Sizeof(windows.RawSockaddrInet6{}) {
			return netip.Prefix{}, false
		}
		v6 := (*windows.RawSockaddrInet6)(unsafe.Pointer(sa.Sockaddr))
		ip := netip.AddrFrom16(v6.Addr).Unmap()
		bits := int(prefixLen)
		if ip.Is4() {
			if bits > 32 {
				bits = 32
			}
		} else if bits > 128 {
			bits = 128
		}
		return netip.PrefixFrom(ip, bits), true
	default:
		return netip.Prefix{}, false
	}
}
