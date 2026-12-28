package tun

import (
	"context"
	"io"
	"net"
	"net/netip"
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
)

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
