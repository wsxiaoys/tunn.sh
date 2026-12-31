package tun

import (
	"cmp"
	"context"
	"encoding/binary"
	"io"
	"math/bits"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"

	"golang.zx2c4.com/wireguard/tun"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

const (
	DefaultMTU                  = 1360
	DefaultFakeIPPoolSize       = 4096
	DefaultUpstreamDNS          = "1.1.1.1:53"
	DefaultUpstreamDNSV6        = "[2606:4700:4700::1111]:53"
	DefaultCNUpstreamDNS        = "223.5.5.5:53"
	DefaultCNUpstreamDNSV6      = "[2400:3200::1]:53"
	DefaultTCPCopyBufferSize    = 64 << 10
	DefaultTCPReceiveBufferSize = 256 << 10
	DefaultTCPSendBufferSize    = 256 << 10
	DefaultMaxInFlightTCP       = 512
	DefaultMaxInFlightUDP       = 256
	DefaultUDPIdleTimeout       = 60 * time.Second
)

var (
	DefaultDNSAddr      = netip.MustParseAddr("198.18.0.1")
	DefaultLocalAddr    = netip.MustParseAddr("198.18.0.2")
	DefaultFakeIPPrefix = netip.MustParsePrefix("198.18.0.0/15")

	defaultExcludedIPv4Prefixes = []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
		netip.MustParsePrefix("172.16.0.0/12"),
		netip.MustParsePrefix("192.168.0.0/16"),
		netip.MustParsePrefix("127.0.0.0/8"),
		netip.MustParsePrefix("169.254.0.0/16"),
	}
)

// NetworkConfig describes the authoritative L3 interface parameters and IPv4
// route table for a TUN VPN interface.
type NetworkConfig struct {
	MTU               int
	LocalAddress      netip.Addr
	PrefixLength      int
	SubnetMask        netip.Addr
	DNSAddress        netip.Addr
	ExcludedIPv4CIDRs []netip.Prefix
	IncludedIPv4CIDRs []netip.Prefix
}

// DefaultExcludedIPv4CIDRs returns a copy of the local/private IPv4 subnets
// excluded from the TUN interface.
func DefaultExcludedIPv4CIDRs() []netip.Prefix {
	return slices.Clone(defaultExcludedIPv4Prefixes)
}

// IPv4SubnetMask returns the IPv4 subnet mask address for prefixLen (clamped
// to [0, 32]).
func IPv4SubnetMask(prefixLen int) netip.Addr {
	if prefixLen <= 0 {
		return netip.AddrFrom4([4]byte{})
	}
	if prefixLen >= 32 {
		return netip.AddrFrom4([4]byte{255, 255, 255, 255})
	}
	mask := ^uint32(0) << uint(32-prefixLen)
	var b [4]byte
	binary.BigEndian.PutUint32(b[:], mask)
	return netip.AddrFrom4(b)
}

// ComputeIncludedIPv4CIDRs computes the minimal, sorted, non-overlapping list
// of canonical IPv4 CIDRs covering 0.0.0.0/0 minus excluded.
func ComputeIncludedIPv4CIDRs(excluded []netip.Prefix) []netip.Prefix {
	const maxAddr uint64 = 0xFFFFFFFF
	type ipv4Interval struct {
		start uint64
		end   uint64
	}

	intervals := make([]ipv4Interval, 0, len(excluded))
	for _, p := range excluded {
		if !p.IsValid() || !p.Addr().Is4() {
			continue
		}
		p = p.Masked()
		b := p.Addr().As4()
		start := uint64(binary.BigEndian.Uint32(b[:]))
		size := uint64(1) << uint(32-p.Bits())
		intervals = append(intervals, ipv4Interval{
			start: start,
			end:   start + size - 1,
		})
	}
	slices.SortFunc(intervals, func(a, b ipv4Interval) int {
		if c := cmp.Compare(a.start, b.start); c != 0 {
			return c
		}
		return cmp.Compare(a.end, b.end)
	})

	merged := make([]ipv4Interval, 0, len(intervals))
	for _, iv := range intervals {
		if len(merged) == 0 || iv.start > merged[len(merged)-1].end+1 {
			merged = append(merged, iv)
		} else if iv.end > merged[len(merged)-1].end {
			merged[len(merged)-1].end = iv.end
		}
	}

	included := make([]netip.Prefix, 0)
	var cursor uint64
	for _, ex := range merged {
		if cursor < ex.start {
			included = appendIPv4RangeAsCIDRs(included, cursor, ex.start-1)
		}
		cursor = ex.end + 1
	}
	if cursor <= maxAddr {
		included = appendIPv4RangeAsCIDRs(included, cursor, maxAddr)
	}
	return included
}

func appendIPv4RangeAsCIDRs(out []netip.Prefix, rangeStart, rangeEnd uint64) []netip.Prefix {
	cur := rangeStart
	for cur <= rangeEnd {
		remaining := rangeEnd - cur + 1
		var maxAligned uint64
		if cur == 0 {
			maxAligned = uint64(1) << 32
		} else {
			maxAligned = cur & -cur
		}
		blockSize := maxAligned
		for blockSize > remaining {
			blockSize >>= 1
		}
		prefixLen := 32 - bits.TrailingZeros64(blockSize)
		var b [4]byte
		binary.BigEndian.PutUint32(b[:], uint32(cur))
		out = append(out, netip.PrefixFrom(netip.AddrFrom4(b), prefixLen))
		cur += blockSize
	}
	return out
}

// DefaultNetworkConfig returns the authoritative TUN L3 interface parameters
// and IPv4 route table for mtu (defaulting to DefaultMTU when mtu <= 0).
// It is pure and stateless.
func DefaultNetworkConfig(mtu int) NetworkConfig {
	if mtu <= 0 {
		mtu = DefaultMTU
	}
	excluded := DefaultExcludedIPv4CIDRs()
	prefixLen := DefaultFakeIPPrefix.Bits()
	return NetworkConfig{
		MTU:               mtu,
		LocalAddress:      DefaultLocalAddr,
		PrefixLength:      prefixLen,
		SubnetMask:        IPv4SubnetMask(prefixLen),
		DNSAddress:        DefaultDNSAddr,
		ExcludedIPv4CIDRs: excluded,
		IncludedIPv4CIDRs: ComputeIncludedIPv4CIDRs(excluded),
	}
}

// ExitDialer is the minimal interface required from an exit client.
// *exit.Client satisfies this interface directly.
type ExitDialer interface {
	DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error)
	OpenUDP(ctx context.Context) (exit.ExitUDPSession, error)
}

var _ ExitDialer = (*exit.Client)(nil)

// Config configures a pure-Go TUN engine instance.
type Config struct {
	// Device is a pre-opened wireguard-go TUN device (used in tests or callers
	// that open TUN themselves). When nil, FD must be > 0.
	// On Start failure, a caller-provided Device is not closed; once Start
	// succeeds, Engine.Close closes it.
	Device tun.Device
	// FD is an existing TUN file descriptor (e.g. iOS NEPacketTunnelProvider or
	// Android VpnService.Builder.establish()). Ignored when Device != nil.
	FD int
	// MTU is the interface MTU (defaults to DefaultMTU = 1360).
	MTU int
	// DNSAddr is the virtual DNS server IP intercepted on UDP/53 and TCP/53
	// (defaults to 198.18.0.1).
	DNSAddr netip.Addr
	// LocalAddr is the TUN interface's own local IPv4 address (defaults to
	// 198.18.0.2). It is reserved from the Fake-IP pool so synthetic domain
	// allocations never collide with the OS TUN interface address.
	LocalAddr netip.Addr
	// FakeIPPrefix is the CIDR range used to allocate synthetic IPv4 addresses
	// for ActionExit and ActionNode domains (defaults to 198.18.0.0/15).
	FakeIPPrefix netip.Prefix
	// FakeIPPoolSize caps the LRU Fake-IP pool (defaults to 4096).
	FakeIPPoolSize int
	// UpstreamDNS is an optional explicit direct upstream DNS server or
	// comma-separated list of servers (host:port or bare IP literals, with
	// optional "default" sentinel to append policy dual-stack defaults as
	// fallbacks) used for ActionDirect queries. When empty, dnsHandler
	// dynamically picks dual-stack regional local DNS (e.g. DefaultCNUpstreamDNS
	// + DefaultCNUpstreamDNSV6 for bypass:86) or dual-stack defaults
	// (DefaultUpstreamDNS + DefaultUpstreamDNSV6 + secondary fallbacks).
	UpstreamDNS string
	// UpstreamDNSServers is an optional explicit slice of direct upstream DNS
	// servers merged after UpstreamDNS. Entries matching DNSAddr or LocalAddr
	// are ignored to prevent routing loops.
	UpstreamDNSServers []string
	// ProtectFD is an optional socket protection hook invoked on outbound
	// ActionDirect TCP, UDP, and DNS sockets to bypass the VPN interface.
	ProtectFD func(fd int) error
	// DirectTCPDialer optionally overrides the raw TCP dialer used by
	// ActionDirect after NAT64 synthesis. Nil uses net.Dialer with ProtectFD.
	DirectTCPDialer func(ctx context.Context, network, addr string, protectFD func(int) error) (net.Conn, error)
	// DirectUDPListener optionally overrides the UDP PacketConn listener used
	// by ActionDirect UDP sessions. Nil uses net.ListenConfig with ProtectFD.
	DirectUDPListener func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error)
	// Router decides ActionDirect / ActionExit / ActionNode per target.
	// Defaults to exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}).
	Router *exitroute.Router
	// Exit dials outbound TCP and UDP flows for ActionExit destinations.
	Exit ExitDialer
	// DialNode dials pure L4 TCP connections to room nodes (<node>.tunn) for
	// ActionNode destinations: port 22 connects directly to the node's inner
	// sshd, while other ports forward to 127.0.0.1:<port>.
	DialNode func(ctx context.Context, node string, port uint16) (net.Conn, error)
	// TCPCopyBufferSize configures the per-direction splice buffer size pooled
	// by the engine for TCP forwarding (defaults to DefaultTCPCopyBufferSize = 64 KiB).
	TCPCopyBufferSize int
	// TCPReceiveBufferSize configures gVisor's default TCP receive buffer size
	// (defaults to 256 KiB; auto-tuned up to TCPReceiveBufferMaxSize).
	TCPReceiveBufferSize int
	// TCPReceiveBufferMaxSize caps gVisor's auto-tuned TCP receive buffer size.
	// Zero preserves the default (max(TCPReceiveBufferSize*8, 2 MiB)); positive
	// values are clamped to at least TCPReceiveBufferSize.
	TCPReceiveBufferMaxSize int
	// TCPSendBufferSize configures gVisor's default TCP send buffer size
	// (defaults to 256 KiB; auto-tuned up to TCPSendBufferMaxSize).
	TCPSendBufferSize int
	// TCPSendBufferMaxSize caps gVisor's auto-tuned TCP send buffer size.
	// Zero preserves the default (max(TCPSendBufferSize*8, 2 MiB)); positive
	// values are clamped to at least TCPSendBufferSize.
	TCPSendBufferMaxSize int
	// MaxInFlightTCP caps concurrent TCP connections handled by the engine
	// (defaults to 512).
	MaxInFlightTCP int
	// MaxInFlightUDP caps concurrent UDP sessions handled by the engine
	// (defaults to 256).
	MaxInFlightUDP int
	// UDPIdleTimeout bounds how long an idle UDP NAT session is retained
	// (defaults to 60s).
	UDPIdleTimeout time.Duration
	// DirectHosts lists hostnames or IP literals (e.g. the relay host and STUN
	// servers) whose resolved IPs are pre-seeded as always-direct in the TUN
	// engine so traffic using OS-cached DNS entries from before VPN startup
	// never hairpins through the exit node.
	DirectHosts []string
	// Log receives optional diagnostic lines; nil discards them.
	Log io.Writer
}

func (c *Config) applyDefaults() {
	if c.MTU <= 0 {
		c.MTU = DefaultMTU
	}
	if !c.DNSAddr.IsValid() {
		c.DNSAddr = DefaultDNSAddr
	}
	c.DNSAddr = c.DNSAddr.Unmap()
	if !c.LocalAddr.IsValid() {
		c.LocalAddr = DefaultLocalAddr
	}
	c.LocalAddr = c.LocalAddr.Unmap()
	if !c.FakeIPPrefix.IsValid() {
		c.FakeIPPrefix = DefaultFakeIPPrefix
	}
	c.FakeIPPrefix = c.FakeIPPrefix.Masked()
	if c.FakeIPPoolSize <= 0 {
		c.FakeIPPoolSize = DefaultFakeIPPoolSize
	}
	c.UpstreamDNS = strings.TrimSpace(c.UpstreamDNS)
	if c.Router == nil {
		c.Router = exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	}
	if c.TCPCopyBufferSize <= 0 {
		c.TCPCopyBufferSize = DefaultTCPCopyBufferSize
	}
	if c.TCPReceiveBufferSize <= 0 {
		c.TCPReceiveBufferSize = DefaultTCPReceiveBufferSize
	}
	if c.TCPReceiveBufferMaxSize > 0 && c.TCPReceiveBufferMaxSize < c.TCPReceiveBufferSize {
		c.TCPReceiveBufferMaxSize = c.TCPReceiveBufferSize
	}
	if c.TCPSendBufferSize <= 0 {
		c.TCPSendBufferSize = DefaultTCPSendBufferSize
	}
	if c.TCPSendBufferMaxSize > 0 && c.TCPSendBufferMaxSize < c.TCPSendBufferSize {
		c.TCPSendBufferMaxSize = c.TCPSendBufferSize
	}
	if c.MaxInFlightTCP <= 0 {
		c.MaxInFlightTCP = DefaultMaxInFlightTCP
	}
	if c.MaxInFlightUDP <= 0 {
		c.MaxInFlightUDP = DefaultMaxInFlightUDP
	}
	if c.UDPIdleTimeout <= 0 {
		c.UDPIdleTimeout = DefaultUDPIdleTimeout
	}
	if c.Log == nil {
		c.Log = io.Discard
	}
}
