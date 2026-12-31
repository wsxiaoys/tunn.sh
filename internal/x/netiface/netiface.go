// Package netiface enumerates a host's usable local unicast addresses for
// tunn.sh's direct (LAN) links: the node advertises them as host candidates in
// its hello, and a `tunn` caller uses the same walk to rank candidates that
// share a subnet with it first.
//
// It follows Tailscale's mesh rule, not the browser ICE stack's: an address is
// a candidate if it is neither loopback nor link-local, so docker / VM /
// container / VPN interfaces are *reported* (a peer may be on the same overlay
// or VPC), only deprioritized — never dropped by name. Name heuristics are a
// priority hint, never an exclusion.
//
// It is stdlib-only on Darwin/BSD (net, net/netip, syscall), uses
// golang.org/x/sys/unix on Linux for privileged SO_*BUFFORCE socket buffer
// tuning, and uses golang.org/x/sys/windows on Windows for IP Helper
// default-route lookup and WinSock buffer tuning, so the tiny static `tunn`
// client grows no new dependencies.
package netiface

import (
	"net"
	"net/netip"
	"slices"
	"sort"
	"strings"
	"sync"
)

// Addr is one usable local address and the interface it came from. Prefix is
// the interface's subnet (the address masked by the interface mask), so a
// dialer can test whether a remote candidate shares a local subnet. Priority
// orders candidates, lower first.
type Addr struct {
	IP       netip.Addr
	Prefix   netip.Prefix
	Iface    string
	Priority int
}

// Priority tiers. The default-route interface is tried first, then plain
// physical interfaces, then virtual / container / VPN interfaces (still
// reported, just later — a same-overlay peer is a real, if less common, case).
const (
	prioDefault  = 0
	prioPhysical = 1
	prioVirtual  = 2
)

// PlatformInterface is a host-supplied snapshot of one network interface, used
// on platforms where Go's net.Interfaces() is blocked by sandboxing (e.g.
// Android 11+ SELinux EACCES on RTM_GETLINK netlink sockets).
type PlatformInterface struct {
	Name           string
	Addrs          []netip.Prefix
	IsDefault      bool
	IsUp           bool
	IsLoopback     bool
	IsPointToPoint bool
}

var (
	platformMu     sync.RWMutex
	platformIfaces []PlatformInterface // nil means enumerate via OS net.Interfaces()
)

func platformInterfacesEqual(a, b []PlatformInterface) bool {
	if (a == nil) != (b == nil) || len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name ||
			a[i].IsDefault != b[i].IsDefault ||
			a[i].IsUp != b[i].IsUp ||
			a[i].IsLoopback != b[i].IsLoopback ||
			a[i].IsPointToPoint != b[i].IsPointToPoint ||
			!slices.Equal(a[i].Addrs, b[i].Addrs) {
			return false
		}
	}
	return true
}

// SetPlatformInterfaces installs a platform-supplied interface snapshot (e.g.
// from Android's ConnectivityManager.LinkProperties or iOS PacketTunnel
// getifaddrs) that List, ListMonitor, and HasIPv4Route use in place of OS
// net.Interfaces(). Passing nil clears the snapshot and restores OS
// enumeration; passing a non-nil empty slice represents "currently offline"
// without falling back to OS enumeration. When the snapshot changes, cached
// NAT64 discovery state (including any prior platform NAT64 prefix) is
// invalidated.
func SetPlatformInterfaces(ifaces []PlatformInterface) {
	var cp []PlatformInterface
	if ifaces != nil {
		cp = make([]PlatformInterface, len(ifaces))
		for i, ifc := range ifaces {
			cp[i] = ifc
			if len(ifc.Addrs) > 0 {
				cp[i].Addrs = append([]netip.Prefix(nil), ifc.Addrs...)
			}
		}
	}
	platformMu.Lock()
	changed := !platformInterfacesEqual(platformIfaces, cp)
	platformIfaces = cp
	platformMu.Unlock()
	if changed {
		invalidateNAT64FromPlatformChange()
	}
}

func platformSnapshot() ([]rawIface, string, bool) {
	platformMu.RLock()
	defer platformMu.RUnlock()
	if platformIfaces == nil {
		return nil, "", false
	}
	raw := make([]rawIface, 0, len(platformIfaces))
	defaultName := ""
	for _, ifc := range platformIfaces {
		up := ifc.IsUp && !ifc.IsLoopback
		if defaultName == "" && ifc.IsDefault && up && ifc.Name != "" {
			defaultName = ifc.Name
		}
		raw = append(raw, rawIface{
			Name:         ifc.Name,
			Up:           up,
			PointToPoint: ifc.IsPointToPoint,
			Addrs:        ifc.Addrs,
		})
	}
	return raw, defaultName, true
}

// List returns the machine's usable local unicast addresses, highest priority
// first. It never returns an address a peer could not dial (see Usable).
func List() []Addr {
	if raw, def, ok := platformSnapshot(); ok {
		r := platformDefaultRoute(raw, def)
		return build(raw, r.Iface4, r.Iface6)
	}
	raw := enumerateRaw()
	if raw == nil {
		return nil
	}
	def4, def6 := defaultIfaceNames(raw)
	return build(raw, def4, def6)
}

// ListMonitor returns the machine's local unicast addresses for network-change
// monitoring (internal/netmon). Unlike List, it retains CGNAT (100.64.0.0/10)
// addresses used by cellular carriers and VPN/Tailscale/proxy TUN interfaces so
// switches involving those links are visible to change detection. Loopback,
// link-local, unspecified, and multicast addresses are still excluded.
func ListMonitor() []Addr {
	if raw, def, ok := platformSnapshot(); ok {
		r := platformDefaultRoute(raw, def)
		return buildMonitor(raw, r.Iface4, r.Iface6)
	}
	raw := enumerateRaw()
	if raw == nil {
		return nil
	}
	def4, def6 := defaultIfaceNames(raw)
	return buildMonitor(raw, def4, def6)
}

func enumerateRaw() []rawIface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	raw := make([]rawIface, 0, len(ifaces))
	for _, ifc := range ifaces {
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
			Name:  ifc.Name,
			Up:    ifc.Flags&net.FlagUp != 0,
			Addrs: prefixes,
		})
	}
	return raw
}

// Usable reports whether ip is an address a peer could dial: not loopback,
// link-local unicast, multicast or unspecified, and not CGNAT (100.64/10).
// RFC1918, ULA and global unicast are all kept.
func Usable(ip netip.Addr) bool {
	return usableAddr(ip, false)
}

// IsPublic reports whether ip is a globally routable public unicast address
// (not RFC1918, ULA fc00::/7, CGNAT 100.64/10, RFC 2544 benchmarking 198.18/15,
// loopback, link-local, multicast, or unspecified). 4-in-6 addresses are
// unmapped first.
func IsPublic(ip netip.Addr) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && !cgNat(ip) && !benchmarkRange(ip)
}

var (
	// Extra IPv4 special-purpose prefixes excluded beyond IsPublic.
	exitDenyV4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("0.0.0.0/8"),      // RFC 1122 "this network"
		netip.MustParsePrefix("192.0.0.0/24"),   // RFC 6890 IETF protocol assignments
		netip.MustParsePrefix("192.88.99.0/24"), // RFC 7526 deprecated 6to4 relay anycast
		netip.MustParsePrefix("240.0.0.0/4"),    // RFC 1112 reserved / future use
	}

	// Global unicast IPv6 allocation prefix required for non-4-in-6 IPv6.
	exitAllowV6Global = netip.MustParsePrefix("2000::/3")

	// Special-purpose IPv6 prefixes inside 2000::/3 excluded from exit egress.
	exitDenyV6Prefixes = []netip.Prefix{
		netip.MustParsePrefix("2002::/16"),    // RFC 3056 6to4
		netip.MustParsePrefix("2001::/32"),    // RFC 4380 Teredo
		netip.MustParsePrefix("2001:2::/48"),  // RFC 5180 benchmarking
		netip.MustParsePrefix("2001:10::/28"), // RFC 4843 ORCHID
		netip.MustParsePrefix("2001:20::/28"), // RFC 7343 ORCHIDv2
	}
)

// IsAllowedExitIP reports whether ip is a strictly public, globally routable
// unicast destination allowed for outbound exit traffic.
//
// Rules:
//   - Reject invalid addresses.
//   - Reject any zoned address (ip.Zone() != "") BEFORE calling ip.Unmap().
//   - Unmap 4-in-6 addresses and require IsPublic(ip) (which excludes
//     loopback, link-local, multicast, unspecified, RFC1918, ULA fc00::/7,
//     CGNAT 100.64.0.0/10, and RFC 2544 benchmarking 198.18.0.0/15).
//   - For IPv4, additionally reject 0.0.0.0/8, 192.0.0.0/24, 192.88.99.0/24,
//     and 240.0.0.0/4.
//   - For non-4-in-6 IPv6, require 2000::/3 and exclude 2002::/16, 2001::/32,
//     2001:2::/48, 2001:10::/28, and 2001:20::/28.
func IsAllowedExitIP(ip netip.Addr) bool {
	if !ip.IsValid() || ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !IsPublic(ip) {
		return false
	}
	if ip.Is4() {
		for _, p := range exitDenyV4Prefixes {
			if p.Contains(ip) {
				return false
			}
		}
		return true
	}
	if !exitAllowV6Global.Contains(ip) {
		return false
	}
	for _, p := range exitDenyV6Prefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// hasPublicIPv6 reports whether addrs contains at least one globally routable
// public unicast IPv6 address (excluding ULA, link-local, loopback, and
// 4-in-6 mapped IPv4 addresses).
func hasPublicIPv6(addrs []Addr) bool {
	for _, a := range addrs {
		ip := a.IP.Unmap()
		if ip.Is6() && IsPublic(ip) {
			return true
		}
	}
	return false
}

// HasRoutedPublicIPv6 reports whether a globally routable public unicast IPv6
// address is one the host can actually route to: it must sit on the IPv6
// default-route interface (Priority prioDefault, assigned per address family
// from defaultV6). On split-route hosts where defaultV4 is an IPv4-only VPN
// and defaultV6 is a physical interface with native public IPv6, the physical
// interface's public IPv6 carries prioDefault and this returns true; conversely
// a public IPv6 address on defaultV4 without an IPv6 default route does not
// carry prioDefault and this returns false. When no address carries
// prioDefault (e.g. a platform that could not report any default route), it
// falls back to hasPublicIPv6 so such platforms are not blanket-filtered.
func HasRoutedPublicIPv6(addrs []Addr) bool {
	haveDefault := false
	for _, a := range addrs {
		if a.Priority != prioDefault {
			continue
		}
		haveDefault = true
		if ip := a.IP.Unmap(); ip.Is6() && IsPublic(ip) {
			return true
		}
	}
	if !haveDefault {
		return hasPublicIPv6(addrs)
	}
	return false
}

func usableAddr(ip netip.Addr, allowCGNAT bool) bool {
	if !ip.IsValid() {
		return false
	}
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	if benchmarkRange(ip) {
		return false
	}
	if !allowCGNAT && cgNat(ip) {
		return false
	}
	return true
}

// SameSubnet reports the prefix shared between ip and one of addrs, so a dialer
// can try same-LAN candidates before the rest. ok is false when ip shares no
// subnet with any local address.
func SameSubnet(addrs []Addr, ip netip.Addr) (netip.Prefix, bool) {
	ip = ip.Unmap()
	if !ip.IsValid() {
		return netip.Prefix{}, false
	}
	for _, a := range addrs {
		if a.Prefix.IsValid() && a.Prefix.Contains(ip) {
			return a.Prefix, true
		}
	}
	return netip.Prefix{}, false
}

// CanRoute reports whether a host with local addresses addrs can plausibly
// route packets to ip. Invalid addresses, IPv4 (including 4-in-6 mapped IPv4),
// and IPv6 loopback (::1) are always allowed. Globally routable public IPv6
// requires HasRoutedPublicIPv6(addrs); ULA IPv6 (fc00::/7) requires a matching
// local subnet via SameSubnet(addrs, ip); other IPv6 addresses (e.g.
// link-local) require any non-loopback IPv6 address in addrs.
func CanRoute(addrs []Addr, ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.Unmap()
	if !ip.Is6() || ip.IsLoopback() {
		return true
	}
	if IsPublic(ip) {
		return HasRoutedPublicIPv6(addrs)
	}
	if ip.IsPrivate() {
		_, ok := SameSubnet(addrs, ip)
		return ok
	}
	for _, a := range addrs {
		if aip := a.IP.Unmap(); aip.Is6() && !aip.IsLoopback() {
			return true
		}
	}
	return false
}

// rawIface is one interface as enumeration found it, before filtering and
// ordering; the pure build step takes this so tests can drive it without a
// real host.
type rawIface struct {
	Name         string
	Up           bool
	PointToPoint bool
	Addrs        []netip.Prefix
}

// maxGlobalIPv6PerPrefix caps how many global unicast IPv6 addresses are kept
// per (interface, /64 prefix) in build() so OS SLAAC privacy address
// accumulation cannot flood candidate lists with redundant handshakes.
const maxGlobalIPv6PerPrefix = 2

// build filters and orders raw interfaces into the candidate list. It is pure.
func build(ifaces []rawIface, defaultV4, defaultV6 string) []Addr {
	return capGlobalIPv6PerPrefix(buildWithFilter(ifaces, defaultV4, defaultV6, false), maxGlobalIPv6PerPrefix)
}

func capGlobalIPv6PerPrefix(addrs []Addr, max int) []Addr {
	if max <= 0 || len(addrs) <= max {
		return addrs
	}
	type key struct {
		iface    string
		prefix64 netip.Prefix
	}
	counts := make(map[key]int)
	out := make([]Addr, 0, len(addrs))
	for _, a := range addrs {
		if a.IP.Is6() && IsPublic(a.IP) {
			k := key{
				iface:    a.Iface,
				prefix64: netip.PrefixFrom(a.IP, 64).Masked(),
			}
			if counts[k] >= max {
				continue
			}
			counts[k]++
		}
		out = append(out, a)
	}
	return out
}

// buildMonitor filters and orders raw interfaces for network-change monitoring,
// retaining CGNAT (100.64.0.0/10) unicast addresses. It is pure.
func buildMonitor(ifaces []rawIface, defaultV4, defaultV6 string) []Addr {
	return buildWithFilter(ifaces, defaultV4, defaultV6, true)
}

func buildWithFilter(ifaces []rawIface, defaultV4, defaultV6 string, allowCGNAT bool) []Addr {
	var out []Addr
	for _, ifc := range ifaces {
		if !ifc.Up {
			continue
		}
		for _, p := range ifc.Addrs {
			ip := p.Addr().Unmap()
			if !usableAddr(ip, allowCGNAT) {
				continue
			}
			defName := defaultV4
			if ip.Is6() {
				defName = defaultV6
			}
			out = append(out, Addr{
				IP:       ip,
				Prefix:   p.Masked(),
				Iface:    ifc.Name,
				Priority: priority(ifc.Name, defName, ifc.PointToPoint),
			})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Priority != out[j].Priority {
			return out[i].Priority < out[j].Priority
		}
		// IPv4 before IPv6 (the common LAN case), then a stable interface/address
		// ordering so the list does not flap between enumerations.
		if out[i].IP.Is4() != out[j].IP.Is4() {
			return out[i].IP.Is4()
		}
		if out[i].Iface != out[j].Iface {
			return out[i].Iface < out[j].Iface
		}
		return out[i].IP.Less(out[j].IP)
	})
	return out
}

// priority is the ordering tier for an interface: the default-route interface
// first, virtual / container / VPN (or non-default point-to-point) interfaces
// last, everything else in between.
func priority(name, defaultName string, pointToPoint bool) int {
	if name != "" && name == defaultName {
		return prioDefault
	}
	if pointToPoint || virtualName(name) {
		return prioVirtual
	}
	return prioPhysical
}

// virtualPrefixes name the virtual / container / VPN interface families that
// are deprioritized (never excluded). Matching is by name prefix and is a hint
// only: an address is still reported, just later in the list.
var virtualPrefixes = []string{
	"docker", "veth", "br-", "bridge", "virbr", "vmnet", "vboxnet",
	"utun", "wg", "tailscale", "tun", "tap", "zt", "cni", "flannel",
	"podman", "lxc", "kube", "nerdctl",
	"vethernet", "hyper-v", "vmware", "virtualbox", "wireguard", "wintun", "zerotier",
}

func virtualName(name string) bool {
	lower := strings.ToLower(name)
	for _, p := range virtualPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

// noisyRoamPrefixes name virtual, peer-to-peer, loopback, and OS-internal
// interfaces (particularly on iOS/macOS and Unix hypervisors) whose transient
// address/link churn should not trigger network-roam or NAT-cache fingerprint
// changes. VPN/tunnel interfaces such as utun*, wg*, and tailscale* are
// deliberately excluded so VPN switches remain visible to roam detection.
var noisyRoamPrefixes = []string{
	"awdl",
	"llw",
	"anpi",
	"ap",
	"ipsec",
	"bridge",
	"lo",
	"vmnet",
	"vboxnet",
}

// noisyRoamNamedPrefixes match human-readable virtual switch and loopback
// adapter names (primarily on Windows) whose non-default address churn should
// not trigger network-roam or NAT-cache resets. VPN adapters (Tailscale,
// WireGuard) are deliberately excluded so VPN switches remain visible, and
// netmon exempts whichever interface carries the active default route (e.g. a
// Hyper-V VM using vEthernet (External)).
var noisyRoamNamedPrefixes = []string{
	"vethernet ",
	"vethernet(",
	"vmware ",
	"virtualbox ",
	"hyper-v ",
	"loopback pseudo-interface",
}

// IsNoisyRoamIface reports whether name belongs to an internal, loopback,
// hypervisor virtual-switch, or peer-to-peer interface family that should be
// excluded from roam and NAT-cache interface fingerprints. It matches "lo",
// "loopback", or "vethernet" exactly, a known noisy prefix followed strictly by
// ASCII digits (e.g. awdl0, llw0, anpi0, ap1, ipsec0, bridge0, lo0, vmnet1,
// vboxnet0), or a known Windows virtual-switch / loopback adapter prefix so
// physical names such as "Ethernet", "Wi-Fi", "Local Area Connection", or
// "Apple Mobile Device Ethernet" are never matched.
func IsNoisyRoamIface(name string) bool {
	if name == "" {
		return false
	}
	lower := strings.ToLower(name)
	if lower == "lo" || lower == "loopback" || lower == "vethernet" {
		return true
	}
	for _, p := range noisyRoamPrefixes {
		if rest, ok := strings.CutPrefix(lower, p); ok && allASCIIDigits(rest) {
			return true
		}
	}
	for _, p := range noisyRoamNamedPrefixes {
		if strings.HasPrefix(lower, p) {
			return true
		}
	}
	return false
}

func allASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// cgNat reports whether ip is in 100.64.0.0/10, the carrier-grade NAT range no
// peer can reach.
func cgNat(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 100 && b[1]&0xc0 == 0x40
}

// benchmarkRange reports whether ip is in 198.18.0.0/15 (RFC 2544 benchmarking,
// also commonly used by local proxy Fake-IP TUN adapters). No remote peer can
// route to it.
func benchmarkRange(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 198 && b[1]&0xfe == 18
}

// prefixOf converts a *net.IPNet to a netip.Prefix, unmapping 4-in-6 forms.
// The prefix keeps the interface's own address (not the masked network): callers
// read Prefix.Addr() as the dialable address and Prefix.Masked() as the subnet.
func prefixOf(n *net.IPNet) (netip.Prefix, bool) {
	ip, ok := netip.AddrFromSlice(n.IP)
	if !ok {
		return netip.Prefix{}, false
	}
	ip = ip.Unmap()
	ones, bits := n.Mask.Size()
	if ones < 0 || bits != ip.BitLen() {
		return netip.Prefix{}, false
	}
	// PrefixFrom (unlike Addr.Prefix) does not mask the host bits, so the
	// address a peer must dial is preserved.
	return netip.PrefixFrom(ip, ones), true
}

// udpRouteLocalIP resolves the local IP the kernel would pick for a UDP route
// to target (no packets are sent). Injectable for tests.
var udpRouteLocalIP = defaultUDPRouteLocalIP

func defaultUDPRouteLocalIP(target string) (netip.Addr, bool) {
	c, err := net.Dial("udp", target)
	if err != nil {
		return netip.Addr{}, false
	}
	defer c.Close()
	la, ok := c.LocalAddr().(*net.UDPAddr)
	if !ok || la.IP == nil {
		return netip.Addr{}, false
	}
	want, ok := netip.AddrFromSlice(la.IP)
	if !ok {
		return netip.Addr{}, false
	}
	return want.Unmap(), true
}

// matchRawIface returns the name of the interface in raw that owns want, or ""
// when none matches.
func matchRawIface(raw []rawIface, want netip.Addr) string {
	want = want.Unmap()
	for _, ifc := range raw {
		for _, p := range ifc.Addrs {
			if p.Addr().Unmap() == want {
				return ifc.Name
			}
		}
	}
	return ""
}

// defaultIfaceNames resolves the interfaces the kernel would use for IPv4 and
// IPv6 default routes independently. A UDP "dial" only runs a route lookup — it
// sends nothing — so this works with no network access as long as a default
// route exists, matching against the already-enumerated raw interface list so
// net.Interfaces() is only called once. Each family returns "" when it has no
// default route or cannot be matched.
func defaultIfaceNames(raw []rawIface) (defaultV4, defaultV6 string) {
	if len(raw) == 0 {
		return "", ""
	}
	if want, ok := udpRouteLocalIP("8.8.8.8:53"); ok {
		defaultV4 = matchRawIface(raw, want)
	}
	if want, ok := udpRouteLocalIP("[2001:4860:4860::8888]:53"); ok {
		defaultV6 = matchRawIface(raw, want)
	}
	return defaultV4, defaultV6
}
