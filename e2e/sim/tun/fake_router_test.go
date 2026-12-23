//go:build !windows

package tunsim

import (
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gvisor.dev/gvisor/pkg/tcpip/header"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/testing/natlab"
)

// routingLoopEvent records an offending 5-tuple that violated the simulated OS
// VPN routing policy (an unprotected, non-bypassed outbound packet targeting a
// non-local destination, or an infrastructure/underlay packet re-entering TUN).
type routingLoopEvent struct {
	At        time.Time
	Proto     string
	Src       netip.AddrPort
	Dst       netip.AddrPort
	Protected bool
	Reason    string
}

func (e routingLoopEvent) String() string {
	return fmt.Sprintf("%s %s -> %s (protected=%v): %s", e.Proto, e.Src, e.Dst, e.Protected, e.Reason)
}

// fakeOSRouter models an OS-level VPN routing table (such as macOS utun +
// IP_BOUND_IF or Android VpnService.protect) around natlab physical sockets
// and a tun.Engine instance.
//
// Outbound policy:
//   - A packet leaving via a physical natlab socket is permitted ONLY if:
//     1. The socket is explicitly protected (protected == true), OR
//     2. The destination IP is local/non-public (!IsAllowedExitIP) or in the
//     explicit local physical route set, OR
//     3. The destination IP is bypassed in tun.Engine (eng.IsBypassIP(dstIP))
//     or equals the active exitClient.RemoteIP().
//   - Any unprotected, non-bypassed packet targeting a non-local destination is
//     flagged as a routing loop (recording the exact 5-tuple and rejecting the
//     write).
//
// TUN-inbound policy:
//   - Any packet entering the TUN device whose destination IP is in the
//     forbidInTUN set (e.g., STUN servers that must always bypass TUN) is
//     flagged as a routing loop.
type fakeOSRouter struct {
	eng        atomic.Pointer[tun.Engine]
	exitClient atomic.Pointer[exit.Client]

	mu          sync.RWMutex
	localRoutes map[netip.Addr]struct{}
	forbidInTUN map[netip.Addr]string
	loops       []routingLoopEvent

	protectedFDs     atomic.Uint64
	checkedPackets   atomic.Uint64
	bypassAllowed    atomic.Uint64
	protectedAllowed atomic.Uint64
}

func newFakeOSRouter() *fakeOSRouter {
	return &fakeOSRouter{
		localRoutes: make(map[netip.Addr]struct{}),
		forbidInTUN: make(map[netip.Addr]string),
	}
}

func (r *fakeOSRouter) AttachEngine(eng *tun.Engine) {
	r.eng.Store(eng)
}

func (r *fakeOSRouter) SetExitClient(c *exit.Client) {
	r.exitClient.Store(c)
}

func (r *fakeOSRouter) AddLocalRoute(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	r.mu.Lock()
	r.localRoutes[ip.Unmap()] = struct{}{}
	r.mu.Unlock()
}

func (r *fakeOSRouter) ForbidInTUN(ip netip.Addr, label string) {
	if !ip.IsValid() {
		return
	}
	r.mu.Lock()
	r.forbidInTUN[ip.Unmap()] = label
	r.mu.Unlock()
}

// ProtectFD models the OS socket protection hook passed to tun.Config.ProtectFD.
func (r *fakeOSRouter) ProtectFD(fd int) error {
	if fd < 0 {
		return fmt.Errorf("fakeOSRouter: invalid fd %d", fd)
	}
	r.protectedFDs.Add(1)
	return nil
}

func (r *fakeOSRouter) ProtectedFDs() uint64   { return r.protectedFDs.Load() }
func (r *fakeOSRouter) CheckedPackets() uint64 { return r.checkedPackets.Load() }

func (r *fakeOSRouter) isAllowedDestination(dstIP netip.Addr) bool {
	if !dstIP.IsValid() {
		return false
	}
	u := dstIP.Unmap()
	if !netiface.IsAllowedExitIP(u) {
		return true
	}
	r.mu.RLock()
	_, isLocal := r.localRoutes[u]
	r.mu.RUnlock()
	if isLocal {
		return true
	}
	if eng := r.eng.Load(); eng != nil && eng.IsBypassIP(u) {
		return true
	}
	if ec := r.exitClient.Load(); ec != nil {
		if rip := ec.RemoteIP(); rip.IsValid() && rip.Unmap() == u {
			return true
		}
	}
	return false
}

// CheckOutbound verifies whether an outbound packet on the physical interface
// is permitted by the simulated OS VPN routing policy.
func (r *fakeOSRouter) CheckOutbound(proto string, src, dst netip.AddrPort, protected bool) error {
	r.checkedPackets.Add(1)
	if !dst.IsValid() {
		return nil
	}
	dstIP := dst.Addr().Unmap()
	if r.isAllowedDestination(dstIP) {
		r.bypassAllowed.Add(1)
		return nil
	}
	if protected {
		r.protectedAllowed.Add(1)
		return nil
	}
	ev := routingLoopEvent{
		At:        time.Now(),
		Proto:     proto,
		Src:       src,
		Dst:       dst,
		Protected: protected,
		Reason:    "unprotected outbound packet to non-bypassed public destination would loop into TUN",
	}
	r.recordLoop(ev)
	return fmt.Errorf("fakeOSRouter: routing loop detected: %s", ev)
}

// InspectTUNInbound inspects raw IPv4/IPv6 packets entering the TUN device and
// flags any packet whose destination is forbidden from entering TUN (e.g., STUN
// infrastructure packets).
func (r *fakeOSRouter) InspectTUNInbound(raw []byte) {
	if len(raw) == 0 {
		return
	}
	var (
		srcIP, dstIP     netip.Addr
		srcPort, dstPort uint16
		protoName        string
	)
	switch header.IPVersion(raw) {
	case header.IPv4Version:
		if len(raw) < header.IPv4MinimumSize {
			return
		}
		ip4 := header.IPv4(raw)
		srcIP = netip.AddrFrom4(ip4.SourceAddress().As4())
		dstIP = netip.AddrFrom4(ip4.DestinationAddress().As4())
		ihl := int(ip4.HeaderLength())
		switch ip4.TransportProtocol() {
		case header.UDPProtocolNumber:
			protoName = "udp"
			if len(raw) >= ihl+header.UDPMinimumSize {
				u := header.UDP(raw[ihl:])
				srcPort = u.SourcePort()
				dstPort = u.DestinationPort()
			}
		case header.TCPProtocolNumber:
			protoName = "tcp"
			if len(raw) >= ihl+header.TCPMinimumSize {
				t := header.TCP(raw[ihl:])
				srcPort = t.SourcePort()
				dstPort = t.DestinationPort()
			}
		default:
			protoName = fmt.Sprintf("ip4-proto-%d", ip4.TransportProtocol())
		}
	case header.IPv6Version:
		if len(raw) < header.IPv6MinimumSize {
			return
		}
		ip6 := header.IPv6(raw)
		srcIP = netip.AddrFrom16(ip6.SourceAddress().As16())
		dstIP = netip.AddrFrom16(ip6.DestinationAddress().As16())
		switch ip6.TransportProtocol() {
		case header.UDPProtocolNumber:
			protoName = "udp"
			if len(raw) >= header.IPv6MinimumSize+header.UDPMinimumSize {
				u := header.UDP(raw[header.IPv6MinimumSize:])
				srcPort = u.SourcePort()
				dstPort = u.DestinationPort()
			}
		case header.TCPProtocolNumber:
			protoName = "tcp"
			if len(raw) >= header.IPv6MinimumSize+header.TCPMinimumSize {
				t := header.TCP(raw[header.IPv6MinimumSize:])
				srcPort = t.SourcePort()
				dstPort = t.DestinationPort()
			}
		default:
			protoName = fmt.Sprintf("ip6-proto-%d", ip6.TransportProtocol())
		}
	default:
		return
	}

	r.mu.RLock()
	label, forbidden := r.forbidInTUN[dstIP.Unmap()]
	r.mu.RUnlock()
	if forbidden {
		r.recordLoop(routingLoopEvent{
			At:     time.Now(),
			Proto:  protoName,
			Src:    netip.AddrPortFrom(srcIP, srcPort),
			Dst:    netip.AddrPortFrom(dstIP, dstPort),
			Reason: fmt.Sprintf("infrastructure packet (%s) re-entered TUN", label),
		})
	}
}

func (r *fakeOSRouter) recordLoop(ev routingLoopEvent) {
	r.mu.Lock()
	r.loops = append(r.loops, ev)
	r.mu.Unlock()
}

func (r *fakeOSRouter) Loops() []routingLoopEvent {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]routingLoopEvent, len(r.loops))
	copy(out, r.loops)
	return out
}

func (r *fakeOSRouter) AssertNoLoops(t *testing.T, where string) {
	t.Helper()
	if loops := r.Loops(); len(loops) > 0 {
		t.Fatalf("routing loop(s) detected at %s: %v", where, loops)
	}
}

// WrapPacketConn wraps a natlab.Endpoint so every outbound WriteTo is checked
// against the simulated OS VPN routing policy.
func (r *fakeOSRouter) WrapPacketConn(ep *natlab.Endpoint, protected bool) net.PacketConn {
	return &routedPacketConn{
		PacketConn: ep,
		ep:         ep,
		router:     r,
		protected:  protected,
	}
}

type routedPacketConn struct {
	net.PacketConn
	ep        *natlab.Endpoint
	router    *fakeOSRouter
	protected bool
}

func (c *routedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	var srcAP, dstAP netip.AddrPort
	if la, ok := c.ep.LocalAddr().(*net.UDPAddr); ok {
		srcAP = la.AddrPort()
	}
	if ua, ok := addr.(*net.UDPAddr); ok {
		dstAP = ua.AddrPort()
	}
	if err := c.router.CheckOutbound("udp", srcAP, dstAP, c.protected); err != nil {
		return 0, err
	}
	return c.PacketConn.WriteTo(p, addr)
}

// TestFakeOSRouterDetectsUnprotectedLoop verifies the fake OS router's core
// invariant: unprotected packets to non-bypassed public IPs are flagged with
// their 5-tuple, while protected sockets, local/private destinations, and
// bypassed IPs are allowed.
func TestFakeOSRouterDetectsUnprotectedLoop(t *testing.T) {
	t.Parallel()

	wan := natlab.New(42)
	dstEP := wan.Add("dst", natlab.Public)
	srcEP := wan.Add("src", natlab.Cone)
	defer dstEP.Close()
	defer srcEP.Close()

	router := newFakeOSRouter()

	// 1. Unprotected write to a non-bypassed public IP must be flagged as a loop.
	unprotected := router.WrapPacketConn(srcEP, false)
	dstUDP := net.UDPAddrFromAddrPort(dstEP.PublicAddr())
	if _, err := unprotected.WriteTo([]byte("boom"), dstUDP); err == nil {
		t.Fatal("expected unprotected write to non-bypassed public IP to fail as routing loop")
	}
	loops := router.Loops()
	if len(loops) != 1 {
		t.Fatalf("loops = %d, want 1 (%v)", len(loops), loops)
	}
	if loops[0].Dst != dstEP.PublicAddr() || loops[0].Proto != "udp" || loops[0].Protected {
		t.Fatalf("unexpected loop record: %+v", loops[0])
	}

	// 2. Protected socket to the same public IP is allowed.
	protected := router.WrapPacketConn(srcEP, true)
	if _, err := protected.WriteTo([]byte("ok-protected"), dstUDP); err != nil {
		t.Fatalf("protected write failed: %v", err)
	}
	if got := len(router.Loops()); got != 1 {
		t.Fatalf("protected write should not record loop; loops=%d", got)
	}

	// 3. Local route / bypass IP allows even an unprotected socket.
	router.AddLocalRoute(dstEP.PublicAddr().Addr())
	if _, err := unprotected.WriteTo([]byte("ok-bypassed"), dstUDP); err != nil {
		t.Fatalf("bypassed write failed: %v", err)
	}
	if got := len(router.Loops()); got != 1 {
		t.Fatalf("bypassed write should not record loop; loops=%d", got)
	}
}
