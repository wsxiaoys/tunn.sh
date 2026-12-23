package natlab_test

import (
	"context"
	"net"
	"net/netip"
	"testing"
	"time"

	"tunn.sh/internal/x/stun"
	"tunn.sh/internal/x/testing/natlab"
)

// udpAddr turns a virtual AddrPort into the net.Addr production code passes.
func udpAddr(ap netip.AddrPort) *net.UDPAddr { return net.UDPAddrFromAddrPort(ap) }

// stunServers registers two public STUN responders on the WAN.
func stunServers(w *natlab.WAN) []stun.Leg {
	a := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	b := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
	return []stun.Leg{
		{Server: a.String(), Addr: udpAddr(a)},
		{Server: b.String(), Addr: udpAddr(b)},
	}
}

// TestDetectNATCone drives the real dual-STUN classifier against a Cone NAT: the
// two servers see the SAME mapping, so the class is cone and the mapping is a
// usable srflx.
func TestDetectNATCone(t *testing.T) {
	t.Parallel()
	w := natlab.New(1)
	legs := stunServers(w)
	ep := w.Add("cone", natlab.Cone)
	defer ep.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := stun.DetectNAT(ctx, ep, legs)
	if err != nil {
		t.Fatalf("DetectNAT: %v", err)
	}
	if res.Class != stun.NATCone {
		t.Fatalf("class = %q, want %q", res.Class, stun.NATCone)
	}
	if !res.Mapped.IsValid() || res.Mapped.Port() == 0 {
		t.Fatalf("mapped = %v, want a valid mapping", res.Mapped)
	}
}

// TestDetectNATSymmetric drives the classifier against a Symmetric NAT: the two
// servers observe different mappings, so the class is symmetric and punching is
// impossible.
func TestDetectNATSymmetric(t *testing.T) {
	t.Parallel()
	w := natlab.New(1)
	legs := stunServers(w)
	ep := w.Add("sym", natlab.Symmetric)
	defer ep.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := stun.DetectNAT(ctx, ep, legs)
	if err != nil {
		t.Fatalf("DetectNAT: %v", err)
	}
	if res.Class != stun.NATSymmetric {
		t.Fatalf("class = %q, want %q", res.Class, stun.NATSymmetric)
	}
	if !res.Mapped.IsValid() || !res.Mapped2.IsValid() {
		t.Fatalf("mapped=%v mapped2=%v, want both valid", res.Mapped, res.Mapped2)
	}
	if res.Mapped.Addr() != res.Mapped2.Addr() || res.Mapped.Port() == res.Mapped2.Port() {
		t.Fatalf("symmetric NAT should have same IP and different ports: %v vs %v", res.Mapped, res.Mapped2)
	}
}

// TestDetectNATSplitExit models a dev machine behind a rule-based split-tunnel
// VPN where one STUN server exits DIRECT and the other exits via a PROXY with a
// different public IP. The classifier must report split-exit (not symmetric)
// and retain the direct primary srflx mapping.
func TestDetectNATSplitExit(t *testing.T) {
	t.Parallel()
	w := natlab.New(1)
	primaryAP := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	secondaryAP := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
	ep := w.AddSplit("split", natlab.Cone)
	defer ep.Close()
	ep.ProxyRoute(secondaryAP)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	legs := []stun.Leg{
		{Server: primaryAP.String(), Addr: udpAddr(primaryAP)},
		{Server: secondaryAP.String(), Addr: udpAddr(secondaryAP)},
	}
	res, err := stun.DetectNAT(ctx, ep, legs)
	if err != nil {
		t.Fatalf("DetectNAT: %v", err)
	}
	if res.Class != stun.NATSplitExit {
		t.Fatalf("class = %q, want %q (mapped=%v mapped2=%v)", res.Class, stun.NATSplitExit, res.Mapped, res.Mapped2)
	}
	if !res.Mapped.IsValid() || res.Mapped != ep.PublicAddr() {
		t.Fatalf("mapped = %v, want direct public addr %v", res.Mapped, ep.PublicAddr())
	}
	if !res.Mapped2.IsValid() || res.Mapped2.Addr() == res.Mapped.Addr() {
		t.Fatalf("mapped2 = %v, want a distinct proxy external IP from %v", res.Mapped2, res.Mapped)
	}
}

// TestDetectNATStunTimeout drives the classifier against a STUN address with no
// route on the WAN: every request is dropped, so the class is stun-timeout (the
// blocked/silent UDP signature).
func TestDetectNATStunTimeout(t *testing.T) {
	t.Parallel()
	w := natlab.New(1)
	ep := w.Add("isolated", natlab.Cone)
	defer ep.Close()

	// 192.0.2.7 is not a registered STUN responder and has no route.
	primary := &net.UDPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 3478}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := stun.DetectNAT(ctx, ep, []stun.Leg{{Server: primary.String(), Addr: primary}})
	if err != nil {
		t.Fatalf("DetectNAT: %v", err)
	}
	if res.Class != stun.NATStunTimeout {
		t.Fatalf("class = %q, want %q", res.Class, stun.NATStunTimeout)
	}
}

// TestConeNATRestrictedPinhole proves the restricted-cone rule: a peer cannot
// reach the endpoint's WAN address until the endpoint has sent to it, after
// which the peer's datagrams are admitted.
func TestConeNATRestrictedPinhole(t *testing.T) {
	t.Parallel()
	w := natlab.New(1)
	cone := w.Add("cone", natlab.Cone)
	peer := w.Add("peer", natlab.Public)
	defer cone.Close()
	defer peer.Close()

	coneAddr := cone.PublicAddr()
	peerAddr := peer.PublicAddr()

	// Unsolicited: the peer writes to the cone's WAN address without the cone
	// having sent anything, so the cone's NAT drops it.
	if _, err := peer.WriteTo([]byte("hello"), udpAddr(coneAddr)); err != nil {
		t.Fatalf("peer write: %v", err)
	}
	cone.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := cone.ReadFrom(make([]byte, 64)); timedOut(err) == false {
		t.Fatalf("cone admitted an unsolicited datagram (err=%v)", err)
	}

	// The cone sends first, opening the pinhole toward the peer.
	if _, err := cone.WriteTo([]byte("ping"), udpAddr(peerAddr)); err != nil {
		t.Fatalf("cone write: %v", err)
	}
	buf := make([]byte, 64)
	peer.SetReadDeadline(time.Now().Add(time.Second))
	n, from, err := peer.ReadFrom(buf)
	if err != nil {
		t.Fatalf("peer read: %v", err)
	}
	if string(buf[:n]) != "ping" {
		t.Fatalf("peer got %q, want ping", buf[:n])
	}
	if got := from.(*net.UDPAddr); !addrPortEqual(got, coneAddr) {
		t.Fatalf("peer saw source %v, want cone WAN addr %v", got, coneAddr)
	}

	// Now the peer's datagram is admitted.
	if _, err := peer.WriteTo([]byte("pong"), udpAddr(coneAddr)); err != nil {
		t.Fatalf("peer write: %v", err)
	}
	cone.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := cone.ReadFrom(buf); err != nil {
		t.Fatalf("cone did not admit the pinned-back datagram: %v", err)
	}
}

// TestSymmetricNATPerDestinationMapping proves a Symmetric NAT hands out a
// distinct WAN port per destination.
func TestSymmetricNATPerDestinationMapping(t *testing.T) {
	t.Parallel()
	w := natlab.New(1)
	sym := w.Add("sym", natlab.Symmetric)
	a := w.Add("a", natlab.Public)
	b := w.Add("b", natlab.Public)
	defer sym.Close()
	defer a.Close()
	defer b.Close()

	sym.WriteTo([]byte("x"), udpAddr(a.PublicAddr()))
	sym.WriteTo([]byte("y"), udpAddr(b.PublicAddr()))

	// Each peer observes a different source port from the same endpoint.
	pa := readFrom(t, a)
	pb := readFrom(t, b)
	if pa.Port() == pb.Port() {
		t.Fatalf("symmetric NAT reused port %d across two destinations", pa.Port())
	}
	if pa.Addr() != pb.Addr() {
		t.Fatalf("symmetric NAT changed external IP: %v vs %v", pa.Addr(), pb.Addr())
	}
}

// TestLossImpairmentDeterministic proves the seeded loss model is reproducible:
// the same seed drops the same datagrams.
func TestLossImpairmentDeterministic(t *testing.T) {
	t.Parallel()
	run := func() int {
		w := natlab.New(42)
		src := w.Add("src", natlab.Public)
		dst := w.Add("dst", natlab.Public)
		defer src.Close()
		defer dst.Close()
		src.SetImpairment(natlab.Impairment{LossRate: 0.5})
		got := 0
		for i := 0; i < 100; i++ {
			src.WriteTo([]byte("x"), udpAddr(dst.PublicAddr()))
		}
		for {
			dst.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
			if _, _, err := dst.ReadFrom(make([]byte, 8)); err != nil {
				break
			}
			got++
		}
		return got
	}
	if a, b := run(), run(); a != b {
		t.Fatalf("loss not deterministic: %d vs %d", a, b)
	} else if a == 0 || a == 100 {
		t.Fatalf("loss rate 0.5 delivered %d/100; expected a mix", a)
	}
}

// TestRebindDropsOldMapping proves Rebind roams a NATed endpoint to a fresh
// external address and tears down its old mapping and pinholes: replies to the
// old address are dropped, and traffic resumes on the new one.
func TestRebindDropsOldMapping(t *testing.T) {
	t.Parallel()
	w := natlab.New(1)
	cone := w.Add("cone", natlab.Cone)
	peer := w.Add("peer", natlab.Public)
	defer cone.Close()
	defer peer.Close()

	old := cone.PublicAddr()
	cone.WriteTo([]byte("hi"), udpAddr(peer.PublicAddr()))
	readFrom(t, peer) // peer learns the mapping

	cone.Rebind()
	fresh := cone.PublicAddr()
	if fresh.Addr() == old.Addr() {
		t.Fatalf("Rebind did not change the external address: %v", fresh)
	}

	// A reply to the stale address reaches nothing.
	peer.WriteTo([]byte("stale"), udpAddr(old))
	cone.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, _, err := cone.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("the stale mapping still delivered a datagram (err=%v)", err)
	}

	// Sending again re-opens a pinhole on the new address.
	cone.WriteTo([]byte("again"), udpAddr(peer.PublicAddr()))
	if got := readFrom(t, peer); got != fresh {
		t.Fatalf("peer saw source %v, want the rebound address %v", got, fresh)
	}
	peer.WriteTo([]byte("back"), udpAddr(fresh))
	cone.SetReadDeadline(time.Now().Add(time.Second))
	if _, _, err := cone.ReadFrom(make([]byte, 32)); err != nil {
		t.Fatalf("rebound pinhole did not admit the peer: %v", err)
	}
}

func TestIPv6DirectAndStatefulFirewall(t *testing.T) {
	t.Parallel()
	w := natlab.New(7)
	a := w.Add("a", natlab.Symmetric)
	b := w.Add("b", natlab.Symmetric)
	defer a.Close()
	defer b.Close()

	aV6 := a.EnableIPv6(true)
	bV6 := b.EnableIPv6(false)

	// Unsolicited datagram from b to firewalled a is dropped.
	if _, err := b.WriteTo([]byte("unsolicited"), udpAddr(aV6)); err != nil {
		t.Fatalf("b write: %v", err)
	}
	a.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, _, err := a.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("firewalled IPv6 endpoint admitted unsolicited datagram (err=%v)", err)
	}

	// a sends to b (direct IPv6), opening a's stateful pinhole toward b.
	if _, err := a.WriteTo([]byte("hello-v6"), udpAddr(bV6)); err != nil {
		t.Fatalf("a write: %v", err)
	}
	if got := readFrom(t, b); got != aV6 {
		t.Fatalf("b saw source %v, want %v", got, aV6)
	}
	if _, err := b.WriteTo([]byte("reply-v6"), udpAddr(aV6)); err != nil {
		t.Fatalf("b reply: %v", err)
	}
	if got := readFrom(t, a); got != bV6 {
		t.Fatalf("a saw source %v, want %v", got, bV6)
	}
}

// TestSplitExitInboundAdmissionRoutesByDestination pins that inbound admission
// on a split-exit endpoint checks the pinhole table of the NAT router owning
// the datagram's DESTINATION external IP (not the sender's source IP): opening
// a direct pinhole for peer P must not admit packets from P addressed to the
// proxy external IP.
func TestSplitExitInboundAdmissionRoutesByDestination(t *testing.T) {
	t.Parallel()
	w := natlab.New(1)
	e := w.AddSplit("e", natlab.Cone)
	p := w.Add("p", natlab.Public)
	defer e.Close()
	defer p.Close()

	stunSrv := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	e.ProxyRoute(stunSrv)

	// Query the proxied STUN server to allocate and learn E's proxy external
	// mapping (opens proxyNat's pinhole for stunSrv only, NOT for P).
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	proxyAddr, err := stun.Bind(ctx, e, udpAddr(stunSrv))
	if err != nil {
		t.Fatalf("stun.Bind via proxy: %v", err)
	}
	directAddr := e.PublicAddr()
	if proxyAddr.Addr() == directAddr.Addr() {
		t.Fatalf("proxy external IP %v equals direct IP %v", proxyAddr, directAddr)
	}

	// E sends directly to P, opening E's DIRECT pinhole for P's mapping.
	if _, err := e.WriteTo([]byte("hi-direct"), udpAddr(p.PublicAddr())); err != nil {
		t.Fatalf("e write to p: %v", err)
	}
	if got := readFrom(t, p); got != directAddr {
		t.Fatalf("p saw source %v, want direct mapping %v", got, directAddr)
	}

	// A datagram from P addressed to E's PROXY external IP must be dropped:
	// proxyNat has no pinhole for P even though direct nat does.
	if _, err := p.WriteTo([]byte("to-proxy"), udpAddr(proxyAddr)); err != nil {
		t.Fatalf("p write to proxy addr: %v", err)
	}
	e.SetReadDeadline(time.Now().Add(80 * time.Millisecond))
	if _, _, err := e.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("datagram from P to E's proxy external IP was admitted (err=%v); want drop", err)
	}

	// A datagram from P addressed to E's DIRECT external IP must be admitted.
	if _, err := p.WriteTo([]byte("to-direct"), udpAddr(directAddr)); err != nil {
		t.Fatalf("p write to direct addr: %v", err)
	}
	if got := readFrom(t, e); got != p.PublicAddr() {
		t.Fatalf("e saw source %v, want %v", got, p.PublicAddr())
	}
}

func TestWANFlowStatsAndReset(t *testing.T) {
	t.Parallel()
	w := natlab.New(11)
	a := w.Add("a", natlab.Public)
	b := w.Add("b", natlab.Public)
	defer a.Close()
	defer b.Close()

	if _, err := a.WriteTo([]byte("hello"), udpAddr(b.PublicAddr())); err != nil {
		t.Fatalf("a write: %v", err)
	}
	readFrom(t, b)

	b.Blackhole(true)
	if _, err := a.WriteTo([]byte("dropme"), udpAddr(b.PublicAddr())); err != nil {
		t.Fatalf("a write while blackholed: %v", err)
	}
	b.Blackhole(false)

	st := w.StatsTo(b.PublicAddr())
	if st.DeliveredPackets != 1 || st.DeliveredBytes != 5 {
		t.Fatalf("StatsTo delivered = %+v, want 1 pkt / 5 bytes", st)
	}
	if st.DroppedPackets != 1 || st.DroppedBytes != 6 {
		t.Fatalf("StatsTo dropped = %+v, want 1 pkt / 6 bytes", st)
	}
	stIP := w.StatsToIP(b.PublicAddr().Addr())
	if stIP != st {
		t.Fatalf("StatsToIP = %+v, want %+v", stIP, st)
	}
	srcs := w.SourcesTo(b.PublicAddr())
	if len(srcs) != 1 || srcs[0] != a.PublicAddr() {
		t.Fatalf("SourcesTo = %v, want [%v]", srcs, a.PublicAddr())
	}

	w.ResetStats()
	if got := w.Stats(); len(got) != 0 {
		t.Fatalf("Stats after ResetStats = %v, want empty", got)
	}
}

func TestPerPeerImpairment(t *testing.T) {
	t.Parallel()
	w := natlab.New(12)
	caller := w.Add("caller", natlab.Public)
	fast := w.Add("fast", natlab.Public)
	slow := w.Add("slow", natlab.Public)
	defer caller.Close()
	defer fast.Close()
	defer slow.Close()

	// Degrade only caller -> slow (100% loss by exact AddrPort), keeping caller -> fast clean.
	caller.SetPeerImpairment(slow.PublicAddr(), natlab.Impairment{LossRate: 1.0})

	for i := 0; i < 5; i++ {
		_, _ = caller.WriteTo([]byte("hi"), udpAddr(fast.PublicAddr()))
		_, _ = caller.WriteTo([]byte("hi"), udpAddr(slow.PublicAddr()))
	}
	for i := 0; i < 5; i++ {
		readFrom(t, fast)
	}
	slow.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := slow.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("slow received packet despite 100%% peer loss (err=%v)", err)
	}

	// Clear exact rule and test IP-wide rule (Port == 0).
	caller.ClearPeerImpairment(slow.PublicAddr())
	caller.SetPeerImpairment(netip.AddrPortFrom(slow.PublicAddr().Addr(), 0), natlab.Impairment{LossRate: 1.0})
	_, _ = caller.WriteTo([]byte("still-blocked"), udpAddr(slow.PublicAddr()))
	slow.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := slow.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("slow received packet despite IP-wide peer loss (err=%v)", err)
	}

	// Clearing IP-wide rule restores delivery.
	caller.ClearPeerImpairment(netip.AddrPortFrom(slow.PublicAddr().Addr(), 0))
	_, _ = caller.WriteTo([]byte("recovered"), udpAddr(slow.PublicAddr()))
	readFrom(t, slow)
}

func TestBlackholeExistingFlowsAndBlockSource(t *testing.T) {
	t.Parallel()
	w := natlab.New(13)
	oldClient := w.Add("client-old", natlab.Cone)
	newClient := w.Add("client-new", natlab.Cone)
	server := w.Add("server", natlab.Public)
	defer oldClient.Close()
	defer newClient.Close()
	defer server.Close()

	// Establish traffic from oldClient -> server.
	_, _ = oldClient.WriteTo([]byte("ping-old"), udpAddr(server.PublicAddr()))
	if got := readFrom(t, server); got != oldClient.PublicAddr() {
		t.Fatalf("server saw %v, want %v", got, oldClient.PublicAddr())
	}

	// Blackhole all existing flows on server.
	blocked := server.BlackholeExistingFlows()
	if len(blocked) != 1 || blocked[0] != oldClient.PublicAddr() {
		t.Fatalf("BlackholeExistingFlows = %v, want [%v]", blocked, oldClient.PublicAddr())
	}

	// oldClient packets are now silently dropped.
	_, _ = oldClient.WriteTo([]byte("dropped-old"), udpAddr(server.PublicAddr()))
	server.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := server.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("server admitted packet from blackholed flow (err=%v)", err)
	}

	// newClient (fresh source port / endpoint) passes cleanly.
	_, _ = newClient.WriteTo([]byte("ping-new"), udpAddr(server.PublicAddr()))
	if got := readFrom(t, server); got != newClient.PublicAddr() {
		t.Fatalf("server saw %v, want %v", got, newClient.PublicAddr())
	}

	// Unblocking oldClient restores its flow.
	server.UnblockSource(oldClient.PublicAddr())
	_, _ = oldClient.WriteTo([]byte("back-old"), udpAddr(server.PublicAddr()))
	if got := readFrom(t, server); got != oldClient.PublicAddr() {
		t.Fatalf("server saw %v after unblock, want %v", got, oldClient.PublicAddr())
	}
}

func TestSwitchNATTransitionsAndStaleRoutes(t *testing.T) {
	t.Parallel()
	w := natlab.New(21)
	legs := stunServers(w)
	ep := w.Add("roamer", natlab.Cone)
	peer := w.Add("peer", natlab.Public)
	defer ep.Close()
	defer peer.Close()

	// Start as Cone.
	oldCone := ep.PublicAddr()
	if _, err := ep.WriteTo([]byte("cone"), udpAddr(peer.PublicAddr())); err != nil {
		t.Fatalf("cone write: %v", err)
	}
	if got := readFrom(t, peer); got != oldCone {
		t.Fatalf("peer saw %v, want %v", got, oldCone)
	}

	// Switch to Symmetric: stale Cone route must stop delivering, STUN sees Symmetric.
	ep.SwitchNAT(natlab.Symmetric)
	if ep.Kind() != natlab.Symmetric {
		t.Fatalf("Kind() = %v, want Symmetric", ep.Kind())
	}
	_, _ = peer.WriteTo([]byte("to-stale-cone"), udpAddr(oldCone))
	ep.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := ep.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("stale Cone route delivered after SwitchNAT(Symmetric): err=%v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := stun.DetectNAT(ctx, ep, legs)
	if err != nil {
		t.Fatalf("DetectNAT(Symmetric): %v", err)
	}
	if res.Class != stun.NATSymmetric {
		t.Fatalf("DetectNAT after SwitchNAT(Symmetric) = %q, want symmetric", res.Class)
	}

	// Open a Symmetric mapping to peer, then switch to Public: old Sym route drops, Public admits unsolicited.
	_, _ = ep.WriteTo([]byte("sym"), udpAddr(peer.PublicAddr()))
	oldSym := readFrom(t, peer)

	ep.SwitchNAT(natlab.Public)
	if ep.Kind() != natlab.Public {
		t.Fatalf("Kind() = %v, want Public", ep.Kind())
	}
	_, _ = peer.WriteTo([]byte("to-stale-sym"), udpAddr(oldSym))
	ep.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := ep.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("stale Symmetric route delivered after SwitchNAT(Public): err=%v", err)
	}
	// Public admits unsolicited inbound.
	_, _ = peer.WriteTo([]byte("to-public"), udpAddr(ep.PublicAddr()))
	if got := readFrom(t, ep); got != peer.PublicAddr() {
		t.Fatalf("public ep saw %v, want %v", got, peer.PublicAddr())
	}

	// Switch back to Cone: STUN sees Cone again.
	ep.SwitchNAT(natlab.Cone)
	if ep.Kind() != natlab.Cone {
		t.Fatalf("Kind() = %v, want Cone", ep.Kind())
	}
	res, err = stun.DetectNAT(ctx, ep, legs)
	if err != nil {
		t.Fatalf("DetectNAT(Cone): %v", err)
	}
	if res.Class != stun.NATCone {
		t.Fatalf("DetectNAT after SwitchNAT(Cone) = %q, want cone", res.Class)
	}
}

func TestDisableAndRebindIPv6(t *testing.T) {
	t.Parallel()
	w := natlab.New(22)
	a := w.Add("a", natlab.Cone)
	b := w.Add("b", natlab.Cone)
	defer a.Close()
	defer b.Close()

	aV6 := a.EnableIPv6(true)
	bV6 := b.EnableIPv6(false)

	// Open pinhole from a -> b and verify reply.
	_, _ = a.WriteTo([]byte("hi"), udpAddr(bV6))
	readFrom(t, b)
	_, _ = b.WriteTo([]byte("ok"), udpAddr(aV6))
	readFrom(t, a)

	// RebindIPv6 allocates a fresh address and drops old route/pinholes.
	aV6New := a.RebindIPv6(true)
	if !aV6New.IsValid() || aV6New == aV6 {
		t.Fatalf("RebindIPv6 returned %v, want distinct from %v", aV6New, aV6)
	}
	_, _ = b.WriteTo([]byte("old"), udpAddr(aV6))
	_, _ = b.WriteTo([]byte("unsolicited-new"), udpAddr(aV6New))
	a.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := a.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("expected stale/unsolicited IPv6 drop after RebindIPv6, got err=%v", err)
	}

	// Re-open pinhole on new IPv6 address.
	_, _ = a.WriteTo([]byte("reopen"), udpAddr(bV6))
	if got := readFrom(t, b); got != aV6New {
		t.Fatalf("b saw %v, want %v", got, aV6New)
	}
	_, _ = b.WriteTo([]byte("reply"), udpAddr(aV6New))
	readFrom(t, a)

	// DisableIPv6 clears address and stops delivery.
	a.DisableIPv6()
	if a.V6Addr().IsValid() {
		t.Fatalf("V6Addr() = %v after DisableIPv6, want invalid", a.V6Addr())
	}
	_, _ = b.WriteTo([]byte("after-disable"), udpAddr(aV6New))
	a.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := a.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("expected drop after DisableIPv6, got err=%v", err)
	}
}

func TestBlackholeIPv4AndIPv6Independent(t *testing.T) {
	t.Parallel()
	w := natlab.New(23)
	a := w.Add("a", natlab.Public)
	b := w.Add("b", natlab.Public)
	defer a.Close()
	defer b.Close()

	aV6 := a.EnableIPv6(false)
	bV6 := b.EnableIPv6(false)

	// Blackhole IPv6 on a: IPv6 drops (both ways), IPv4 still works.
	a.BlackholeIPv6(true)
	_, _ = a.WriteTo([]byte("v6-drop"), udpAddr(bV6))
	_, _ = b.WriteTo([]byte("v6-drop-in"), udpAddr(aV6))
	a.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, _, err := a.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("a received IPv6 despite BlackholeIPv6(true): err=%v", err)
	}
	b.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, _, err := b.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("b received IPv6 despite a.BlackholeIPv6(true): err=%v", err)
	}
	_, _ = a.WriteTo([]byte("v4-ok"), udpAddr(b.PublicAddr()))
	readFrom(t, b)
	_, _ = b.WriteTo([]byte("v4-reply"), udpAddr(a.PublicAddr()))
	readFrom(t, a)

	// Swap: recover IPv6, blackhole IPv4 on a.
	a.BlackholeIPv6(false)
	a.BlackholeIPv4(true)
	_, _ = a.WriteTo([]byte("v4-drop"), udpAddr(b.PublicAddr()))
	_, _ = b.WriteTo([]byte("v4-drop-in"), udpAddr(a.PublicAddr()))
	a.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, _, err := a.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("a received IPv4 despite BlackholeIPv4(true): err=%v", err)
	}
	b.SetReadDeadline(time.Now().Add(50 * time.Millisecond))
	if _, _, err := b.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("b received IPv4 despite a.BlackholeIPv4(true): err=%v", err)
	}
	_, _ = a.WriteTo([]byte("v6-ok"), udpAddr(bV6))
	readFrom(t, b)
	_, _ = b.WriteTo([]byte("v6-reply"), udpAddr(aV6))
	readFrom(t, a)
}

func TestNAT64DirectSTUNAndFiltering(t *testing.T) {
	t.Parallel()
	w := natlab.New(24)
	pfx := netip.MustParsePrefix("64:ff9b::/96")

	synth := func(ap4 netip.AddrPort) netip.AddrPort {
		p16 := pfx.Addr().As16()
		v4 := ap4.Addr().As4()
		copy(p16[12:16], v4[:])
		return netip.AddrPortFrom(netip.AddrFrom16(p16), ap4.Port())
	}

	client := w.Add("v6only", natlab.Cone)
	peer := w.Add("v4peer", natlab.Public)
	other := w.Add("v4other", natlab.Public)
	defer client.Close()
	defer peer.Close()
	defer other.Close()

	client.EnableIPv6(true)
	client.BlackholeIPv4(true)
	client.EnableNAT64(pfx, natlab.Cone)

	// 1. Direct v6 -> v4 via NAT64 and v4 -> v6 reply.
	peerSynth := synth(peer.PublicAddr())
	if _, err := client.WriteTo([]byte("hello-nat64"), udpAddr(peerSynth)); err != nil {
		t.Fatalf("client NAT64 write: %v", err)
	}
	clientMapped4 := readFrom(t, peer)
	if !clientMapped4.Addr().Is4() {
		t.Fatalf("peer expected IPv4 source from NAT64, got %v", clientMapped4)
	}

	// Unsolicited from other IPv4 peer to clientMapped4 is dropped by Cone pinhole.
	_, _ = other.WriteTo([]byte("unsolicited"), udpAddr(clientMapped4))
	client.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := client.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("Cone NAT64 admitted unsolicited packet from other peer: err=%v", err)
	}

	// Reply from peer is admitted and translated back to synth64(peer).
	if _, err := peer.WriteTo([]byte("reply-nat64"), udpAddr(clientMapped4)); err != nil {
		t.Fatalf("peer reply: %v", err)
	}
	if got := readFrom(t, client); got != peerSynth {
		t.Fatalf("client saw reply from %v, want %v", got, peerSynth)
	}

	// 2. STUN over NAT64 (Cone): both STUN servers report the same IPv4 mapping.
	stunA := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 20}))
	stunB := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 21}))
	synthLegs := []stun.Leg{
		{Server: stunA.String(), Addr: udpAddr(synth(stunA))},
		{Server: stunB.String(), Addr: udpAddr(synth(stunB))},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := stun.DetectNAT(ctx, client, synthLegs)
	if err != nil {
		t.Fatalf("DetectNAT over Cone NAT64: %v", err)
	}
	if res.Class != stun.NATCone {
		t.Fatalf("Cone NAT64 class = %q, want cone", res.Class)
	}
	if res.Mapped != clientMapped4 {
		t.Fatalf("Cone NAT64 STUN mapped = %v, want %v", res.Mapped, clientMapped4)
	}

	// 3. Switch NAT64 to Symmetric: STUN sees Symmetric and per-dest filtering applies.
	client.EnableNAT64(pfx, natlab.Symmetric)
	res, err = stun.DetectNAT(ctx, client, synthLegs)
	if err != nil {
		t.Fatalf("DetectNAT over Symmetric NAT64: %v", err)
	}
	if res.Class != stun.NATSymmetric {
		t.Fatalf("Symmetric NAT64 class = %q, want symmetric", res.Class)
	}

	// DisableNAT64 stops forwarding.
	client.DisableNAT64()
	_, _ = client.WriteTo([]byte("after-disable"), udpAddr(peerSynth))
	peer.SetReadDeadline(time.Now().Add(60 * time.Millisecond))
	if _, _, err := peer.ReadFrom(make([]byte, 32)); !timedOut(err) {
		t.Fatalf("peer received packet after DisableNAT64: err=%v", err)
	}
}

// ── helpers ─────────────────────────────────────────────────────────────────

func readFrom(t *testing.T, ep *natlab.Endpoint) netip.AddrPort {
	t.Helper()
	ep.SetReadDeadline(time.Now().Add(time.Second))
	buf := make([]byte, 64)
	_, from, err := ep.ReadFrom(buf)
	if err != nil {
		t.Fatalf("read from %s: %v", ep.Name(), err)
	}
	ap, _ := netip.ParseAddrPort(from.String())
	return ap
}

func addrPortEqual(a *net.UDPAddr, b netip.AddrPort) bool {
	ap, ok := netip.AddrFromSlice(a.IP)
	if !ok {
		return false
	}
	return netip.AddrPortFrom(ap.Unmap(), uint16(a.Port)) == b
}

func timedOut(err error) bool {
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}
