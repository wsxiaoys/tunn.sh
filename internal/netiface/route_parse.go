package netiface

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"io"
	"net/netip"
	"strconv"
	"strings"
)

// Linux route flags (from linux/route.h).
const (
	linuxRTFUp      = 0x0001
	linuxRTFGateway = 0x0002
	linuxRTFReject  = 0x0200
)

// parseLinuxProcRoute parses Linux's /proc/net/route table and returns the
// lowest-metric active IPv4 default route's interface name and gateway IP (or
// zero values if none exists). bo specifies the host byte order used by the
// kernel when formatting 32-bit hex IPv4 addresses in /proc/net/route.
func parseLinuxProcRoute(r io.Reader, bo binary.ByteOrder) (iface string, gw netip.Addr) {
	sc := bufio.NewScanner(r)
	first := true
	var bestMetric uint64
	found := false

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if first {
			first = false
			if strings.HasPrefix(line, "Iface") {
				continue
			}
		}
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		ifName := fields[0]
		if ifName == "" || ifName == "lo" {
			continue
		}
		// Default route: destination 0.0.0.0 and mask 0.0.0.0.
		if fields[1] != "00000000" || fields[7] != "00000000" {
			continue
		}
		flags, err := strconv.ParseUint(fields[3], 16, 32)
		if err != nil || flags&linuxRTFUp == 0 || flags&linuxRTFReject != 0 {
			continue
		}
		metric, err := strconv.ParseUint(fields[6], 10, 64)
		if err != nil {
			continue
		}
		if found && metric >= bestMetric {
			continue
		}
		var candGW netip.Addr
		if flags&linuxRTFGateway != 0 {
			if gwU32, err := strconv.ParseUint(fields[2], 16, 32); err == nil && gwU32 != 0 {
				var b [4]byte
				bo.PutUint32(b[:], uint32(gwU32))
				candGW = netip.AddrFrom4(b)
			}
		}
		iface = ifName
		gw = candGW
		bestMetric = metric
		found = true
	}
	return iface, gw
}

// parseLinuxProcIPv6Route parses Linux's /proc/net/ipv6_route table and returns
// the lowest-metric active IPv6 default route's interface name and next-hop IP
// (or zero values if none exists).
func parseLinuxProcIPv6Route(r io.Reader) (iface string, gw netip.Addr) {
	sc := bufio.NewScanner(r)
	var bestMetric uint64
	found := false

	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 10 {
			continue
		}
		ifName := fields[9]
		if ifName == "" || ifName == "lo" {
			continue
		}
		if fields[0] != "00000000000000000000000000000000" || fields[1] != "00" || fields[3] != "00" {
			continue
		}
		flags, err := strconv.ParseUint(fields[8], 16, 32)
		if err != nil || flags&linuxRTFUp == 0 || flags&linuxRTFReject != 0 {
			continue
		}
		metric, err := strconv.ParseUint(fields[5], 16, 64)
		if err != nil {
			continue
		}
		if found && metric >= bestMetric {
			continue
		}
		var candGW netip.Addr
		if flags&linuxRTFGateway != 0 && len(fields[4]) == 32 && fields[4] != "00000000000000000000000000000000" {
			if raw, err := hex.DecodeString(fields[4]); err == nil && len(raw) == 16 {
				var b [16]byte
				copy(b[:], raw)
				candGW = netip.AddrFrom16(b)
			}
		}
		iface = ifName
		gw = candGW
		bestMetric = metric
		found = true
	}
	return iface, gw
}

// Darwin BSD routing message constants (matching macOS/iOS net/route.h and
// sys/socket.h on arm64/amd64).
const (
	darwinRtMsghdrLen  = 0x5c // sizeof(struct rt_msghdr) on Darwin
	darwinRTMVersion   = 0x5
	darwinRTMAdd       = 0x1
	darwinRTMGet       = 0x4
	darwinRTFUp        = 0x1
	darwinRTFHost      = 0x4
	darwinRTFReject    = 0x8
	darwinRTFBlackhole = 0x1000
	darwinRTFIfscope   = 0x1000000
	darwinRTADst       = 0x1
	darwinRTAGateway   = 0x2
	darwinRTANetmask   = 0x4
	darwinAFInet       = 0x2
	darwinAFInet6      = 0x1e
)

// darwinRoundup computes Darwin's BSD sockaddr alignment stride (4-byte
// uint32_t alignment, with zero-length sockaddrs occupying 4 bytes).
func darwinRoundup(saLen int) int {
	if saLen <= 0 {
		return 4
	}
	return (saLen + 3) &^ 3
}

// parseDarwinRIB parses a Darwin NET_RT_DUMP routing table buffer and returns
// the primary default-route egress for IPv4 and IPv6. Unscoped primary default
// routes (!RTF_IFSCOPE) are preferred over per-interface scoped default routes
// (RTF_IFSCOPE) so dual-NIC macOS hosts report the active primary interface.
func parseDarwinRIB(buf []byte, ifaceName func(int) string) DefaultRoute {
	var out DefaultRoute
	var have4, unscoped4 bool
	var have6, unscoped6 bool

	for len(buf) >= 4 {
		msglen := int(binary.LittleEndian.Uint16(buf[0:2]))
		if msglen < 4 || msglen > len(buf) {
			break
		}
		msg := buf[:msglen]
		buf = buf[msglen:]

		if len(msg) < darwinRtMsghdrLen {
			continue
		}
		if msg[2] != darwinRTMVersion {
			continue
		}
		msgType := msg[3]
		if msgType != darwinRTMGet && msgType != darwinRTMAdd {
			continue
		}
		ifIndex := int(binary.LittleEndian.Uint16(msg[4:6]))
		flags := int32(binary.LittleEndian.Uint32(msg[8:12]))
		addrsMask := int32(binary.LittleEndian.Uint32(msg[12:16]))

		if flags&darwinRTFUp == 0 || flags&(darwinRTFReject|darwinRTFBlackhole|darwinRTFHost) != 0 {
			continue
		}
		if addrsMask&darwinRTADst == 0 {
			continue
		}

		// Extract RTA_DST (bit 0), RTA_GATEWAY (bit 1), and RTA_NETMASK (bit 2).
		payload := msg[darwinRtMsghdrLen:]
		var dstSA, gwSA, maskSA []byte
		var hasMask bool
		malformed := false
		for bit := 0; bit <= 2; bit++ {
			if addrsMask&(1<<bit) == 0 {
				continue
			}
			if len(payload) < 2 {
				malformed = true
				break
			}
			saLen := int(payload[0])
			step := darwinRoundup(saLen)
			if step > len(payload) || saLen > len(payload) {
				malformed = true
				break
			}
			sa := payload[:saLen]
			payload = payload[step:]
			switch bit {
			case 0:
				dstSA = sa
			case 1:
				gwSA = sa
			case 2:
				maskSA = sa
				hasMask = true
			}
		}
		if malformed || len(dstSA) < 2 {
			continue
		}

		isScoped := flags&darwinRTFIfscope != 0

		switch dstSA[1] {
		case darwinAFInet:
			if !isDarwinDefaultV4(dstSA, maskSA, hasMask) {
				continue
			}
			if have4 && (unscoped4 || isScoped) {
				continue
			}
			name := ""
			if ifaceName != nil {
				name = ifaceName(ifIndex)
			}
			if name == "" || name == "lo0" || name == "lo" {
				continue
			}
			out.Iface4 = name
			out.Gateway4 = parseDarwinGatewayV4(gwSA)
			have4 = true
			unscoped4 = !isScoped

		case darwinAFInet6:
			if !isDarwinDefaultV6(dstSA, maskSA, hasMask) {
				continue
			}
			if have6 && (unscoped6 || isScoped) {
				continue
			}
			name := ""
			if ifaceName != nil {
				name = ifaceName(ifIndex)
			}
			if name == "" || name == "lo0" || name == "lo" {
				continue
			}
			out.Iface6 = name
			out.Gateway6 = parseDarwinGatewayV6(gwSA)
			have6 = true
			unscoped6 = !isScoped
		}
	}
	return out
}

func isDarwinDefaultV4(dst, mask []byte, hasMask bool) bool {
	if len(dst) < 8 {
		return false
	}
	if dst[4] != 0 || dst[5] != 0 || dst[6] != 0 || dst[7] != 0 {
		return false
	}
	if !hasMask || len(mask) == 0 {
		return true
	}
	end := len(mask)
	if end > 8 {
		end = 8
	}
	for i := 4; i < end; i++ {
		if mask[i] != 0 {
			return false
		}
	}
	return true
}

func isDarwinDefaultV6(dst, mask []byte, hasMask bool) bool {
	if len(dst) < 24 {
		return false
	}
	for i := 8; i < 24; i++ {
		if dst[i] != 0 {
			return false
		}
	}
	if !hasMask || len(mask) == 0 {
		return true
	}
	end := len(mask)
	if end > 24 {
		end = 24
	}
	for i := 8; i < end; i++ {
		if mask[i] != 0 {
			return false
		}
	}
	return true
}

func parseDarwinGatewayV4(gw []byte) netip.Addr {
	if len(gw) < 8 || gw[1] != darwinAFInet {
		return netip.Addr{}
	}
	var b [4]byte
	copy(b[:], gw[4:8])
	ip := netip.AddrFrom4(b)
	if ip.IsUnspecified() {
		return netip.Addr{}
	}
	return ip
}

func parseDarwinGatewayV6(gw []byte) netip.Addr {
	if len(gw) < 24 || gw[1] != darwinAFInet6 {
		return netip.Addr{}
	}
	var b [16]byte
	copy(b[:], gw[8:24])
	// Strip KAME embedded scope ID in bytes [2:4] for link-local unicast
	// (fe80::/10) and interface/link-local multicast (ff01::/16, ff02::/16).
	if (b[0] == 0xfe && b[1]&0xc0 == 0x80) || (b[0] == 0xff && (b[1]&0x0f == 0x01 || b[1]&0x0f == 0x02)) {
		b[2] = 0
		b[3] = 0
	}
	ip := netip.AddrFrom16(b)
	if ip.IsUnspecified() {
		return netip.Addr{}
	}
	return ip
}

// winRouteCandidate is a single IPv4 or IPv6 default-route entry extracted from
// Windows' MIB_IPFORWARD_TABLE2, used by the pure selection helper below so
// selection logic is unit-tested on all platforms.
type winRouteCandidate struct {
	IsV6            bool
	Iface           string
	NextHop         netip.Addr
	EffectiveMetric uint64
}

func selectWinDefaultRoute(candidates []winRouteCandidate) DefaultRoute {
	var out DefaultRoute
	var best4, best6 uint64
	var have4, have6 bool

	for _, c := range candidates {
		if c.Iface == "" {
			continue
		}
		var gw netip.Addr
		if c.NextHop.IsValid() {
			ip := c.NextHop.Unmap().WithZone("")
			if !ip.IsUnspecified() {
				gw = ip
			}
		}
		if c.IsV6 {
			if have6 && c.EffectiveMetric >= best6 {
				continue
			}
			out.Iface6 = c.Iface
			out.Gateway6 = gw
			best6 = c.EffectiveMetric
			have6 = true
		} else {
			if have4 && c.EffectiveMetric >= best4 {
				continue
			}
			out.Iface4 = c.Iface
			out.Gateway4 = gw
			best4 = c.EffectiveMetric
			have4 = true
		}
	}
	return out
}
