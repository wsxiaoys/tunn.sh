package mdns

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func testKey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestTokensDomainSeparationAndPrivacy(t *testing.T) {
	t.Parallel()
	room := "amber-fox-42"
	node := "Workstation-A.tunn"

	rt := RoomToken(room)
	pt := PeerTag(room, node)
	lt := LANAuthToken(room)

	if len(rt) != 32 || len(pt) != 32 || len(lt) != 32 {
		t.Fatalf("unexpected token lengths: rt=%d pt=%d lt=%d", len(rt), len(pt), len(lt))
	}
	if rt == pt || rt == lt || pt == lt {
		t.Fatalf("tokens must be domain-separated: rt=%s pt=%s lt=%s", rt, pt, lt)
	}
	if pt != PeerTag(room, "workstation-a") {
		t.Fatalf("PeerTag should normalize case and .tunn suffix")
	}
	if PeerTag("other-room-1", "workstation-a") == pt {
		t.Fatalf("PeerTag must be scoped to room")
	}
	if RoomToken("") != "" || PeerTag("", "a") != "" || PeerTag("r", "") != "" || LANAuthToken("") != "" {
		t.Fatalf("empty inputs must return empty tokens")
	}
}

func TestWireRoundTripAndNoPlaintextLeak(t *testing.T) {
	t.Parallel()
	room := "quiet-owl-99"
	node := "workstation-a"
	pub := testKey(t)

	want := Peer{
		RoomToken: RoomToken(room),
		PeerTag:   PeerTag(room, node),
		HostPub:   pub,
		Addrs: []netip.Addr{
			netip.MustParseAddr("192.168.10.5"),
			netip.MustParseAddr("fd00::5"),
		},
		Port:   41234,
		Resume: true,
		TTL:    DefaultTTL,
	}

	pkt, err := EncodeResponse(want)
	if err != nil {
		t.Fatalf("EncodeResponse: %v", err)
	}
	// Plaintext room name, node name, and LANAuthToken must NEVER appear on the wire.
	for _, secret := range []string{room, node, LANAuthToken(room)} {
		if bytes.Contains(bytes.ToLower(pkt), []byte(strings.ToLower(secret))) {
			t.Fatalf("wire packet leaked %q", secret)
		}
	}

	isQ, queries, peers, err := DecodePacket(pkt)
	if err != nil {
		t.Fatalf("DecodePacket: %v", err)
	}
	if isQ || len(queries) != 0 {
		t.Fatalf("expected response, got query=%v queries=%v", isQ, queries)
	}
	if len(peers) != 1 {
		t.Fatalf("got %d peers, want 1", len(peers))
	}
	got := peers[0]
	if got.RoomToken != want.RoomToken || got.PeerTag != want.PeerTag {
		t.Fatalf("identity mismatch: got (%s,%s), want (%s,%s)", got.RoomToken, got.PeerTag, want.RoomToken, want.PeerTag)
	}
	if !got.HostPub.Equal(want.HostPub) {
		t.Fatalf("host key mismatch")
	}
	if got.Port != want.Port || got.Resume != want.Resume || got.TTL != want.TTL {
		t.Fatalf("fields mismatch: got port=%d resume=%v ttl=%d", got.Port, got.Resume, got.TTL)
	}
	if len(got.Addrs) != 2 || got.Addrs[0] != want.Addrs[0] || got.Addrs[1] != want.Addrs[1] {
		t.Fatalf("addrs mismatch: got %v, want %v", got.Addrs, want.Addrs)
	}

	// Query round-trip.
	qpkt := EncodeQuery(ServiceType)
	isQ, queries, peers, err = DecodePacket(qpkt)
	if err != nil || !isQ || len(peers) != 0 || len(queries) != 1 || queries[0] != ServiceType {
		t.Fatalf("query decode: err=%v isQ=%v queries=%v peers=%v", err, isQ, queries, peers)
	}

	// Malformed pointer-loop packet must error cleanly, never hang or panic.
	loopPkt := make([]byte, dnsHeaderLen+6)
	loopPkt[5] = 1     // QDCOUNT = 1
	loopPkt[12] = 0xC0 // pointer to offset 12 (self-loop)
	loopPkt[13] = 12
	if _, _, _, err := DecodePacket(loopPkt); err == nil {
		t.Fatalf("expected error on compression pointer loop")
	}
}

func TestEncodeResponseCapsManyAddresses(t *testing.T) {
	t.Parallel()
	room := "wide-host-7"
	node := "docker-box"
	pub := testKey(t)

	addrs := make([]netip.Addr, 0, 40)
	for i := 1; i <= 25; i++ {
		addrs = append(addrs, netip.AddrFrom4([4]byte{192, 168, 10, byte(i)}))
	}
	for i := 1; i <= 15; i++ {
		addrs = append(addrs, netip.AddrFrom16([16]byte{0xfd, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, byte(i)}))
	}

	want := Peer{
		RoomToken: RoomToken(room),
		PeerTag:   PeerTag(room, node),
		HostPub:   pub,
		Addrs:     addrs,
		Port:      41234,
		Resume:    true,
		TTL:       DefaultTTL,
	}

	pkt, err := EncodeResponse(want)
	if err != nil {
		t.Fatalf("EncodeResponse with 40 addrs: %v", err)
	}
	if len(pkt) > maxWirePacket {
		t.Fatalf("encoded packet exceeds maxWirePacket: %d > %d", len(pkt), maxWirePacket)
	}

	isQ, queries, peers, err := DecodePacket(pkt)
	if err != nil {
		t.Fatalf("DecodePacket: %v", err)
	}
	if isQ || len(queries) != 0 || len(peers) != 1 {
		t.Fatalf("unexpected decode result: isQ=%v queries=%v peers=%d", isQ, queries, len(peers))
	}
	got := peers[0]
	if len(got.Addrs) == 0 || len(got.Addrs) >= len(addrs) {
		t.Fatalf("expected capped address count in (0, %d), got %d", len(addrs), len(got.Addrs))
	}
	for i, a := range got.Addrs {
		if a != addrs[i] {
			t.Fatalf("addr[%d] = %v, want %v", i, a, addrs[i])
		}
	}
}

func TestHubDiscoveryRoomIsolationAndGoodbye(t *testing.T) {
	t.Parallel()
	hub := NewHub()
	roomA := "amber-fox-42"
	roomB := "quiet-owl-11"
	pubA := testKey(t)
	pubB := testKey(t)

	advA, err := New(Config{
		Advertise:       true,
		Transports:      []Transport{hub.Join()},
		InitialInterval: 20 * time.Millisecond,
		MaxInterval:     200 * time.Millisecond,
		MinResponseGap:  10 * time.Millisecond,
		ResponseJitter:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	advA.SetSelf(Peer{
		RoomToken: RoomToken(roomA),
		PeerTag:   PeerTag(roomA, "node-a"),
		HostPub:   pubA,
		Addrs:     []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		Port:      45001,
		Resume:    true,
	})

	advB, err := New(Config{
		Advertise:       true,
		Transports:      []Transport{hub.Join()},
		InitialInterval: 20 * time.Millisecond,
		MaxInterval:     200 * time.Millisecond,
		MinResponseGap:  10 * time.Millisecond,
		ResponseJitter:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	advB.SetSelf(Peer{
		RoomToken: RoomToken(roomB),
		PeerTag:   PeerTag(roomB, "node-a"),
		HostPub:   pubB,
		Addrs:     []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		Port:      45002,
	})

	// Passive client (Advertise: false).
	client, err := New(Config{
		Advertise:       false,
		Transports:      []Transport{hub.Join()},
		InitialInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go advA.Run(ctx)
	go advB.Run(ctx)
	go client.Run(ctx)

	lctx, lcancel := context.WithTimeout(ctx, 2*time.Second)
	defer lcancel()
	got, ok := client.Lookup(lctx, RoomToken(roomA), PeerTag(roomA, "node-a"))
	if !ok {
		t.Fatal("client failed to discover node-a in roomA")
	}
	if !got.HostPub.Equal(pubA) || got.Port != 45001 || !got.Resume {
		t.Fatalf("unexpected peer: port=%d resume=%v keyMatch=%v", got.Port, got.Resume, got.HostPub.Equal(pubA))
	}

	// Room isolation: Peers(roomA) must only contain roomA's node.
	roomAPeers := client.Peers(RoomToken(roomA))
	if len(roomAPeers) != 1 || !roomAPeers[0].HostPub.Equal(pubA) {
		t.Fatalf("roomA peers = %d, want only pubA", len(roomAPeers))
	}

	// Closing advA sends a TTL=0 goodbye packet; client evicts it promptly.
	_ = advA.Close()
	deadline := time.NewTimer(time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for len(client.Peers(RoomToken(roomA))) != 0 {
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatalf("peer was not evicted after goodbye; still have %d peer(s)", len(client.Peers(RoomToken(roomA))))
		}
	}
}

// countingTransport wraps a Transport and counts outbound WriteTo calls.
type countingTransport struct {
	Transport
	writes atomic.Int64
}

func (c *countingTransport) WriteTo(p []byte, addr net.Addr) (int, error) {
	c.writes.Add(1)
	return c.Transport.WriteTo(p, addr)
}

func TestAdaptiveRateControlAndQueryFloodSuppression(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		hub := NewHub()
		ct := &countingTransport{Transport: hub.Join()}

		adv, err := New(Config{
			Advertise:       true,
			Transports:      []Transport{ct},
			InitialInterval: 40 * time.Millisecond,
			MaxInterval:     320 * time.Millisecond,
			MinResponseGap:  120 * time.Millisecond,
			ResponseJitter:  -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		adv.SetSelf(Peer{
			RoomToken: RoomToken("room-rate"),
			PeerTag:   PeerTag("room-rate", "node-r"),
			HostPub:   testKey(t),
			Addrs:     []netip.Addr{netip.MustParseAddr("127.0.0.1")},
			Port:      45100,
		})

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		defer func() {
			cancel()
			wg.Wait()
		}()
		wg.Add(1)
		go func() {
			defer wg.Done()
			adv.Run(ctx)
		}()

		// Wait for initial announce, then flood 20 queries inside MinResponseGap.
		time.Sleep(15 * time.Millisecond)
		synctest.Wait()
		querier := hub.Join()
		defer querier.Close()
		q := EncodeQuery(ServiceType)
		for i := 0; i < 20; i++ {
			_, _ = querier.WriteTo(q, querier.GroupAddr())
		}
		time.Sleep(60 * time.Millisecond)
		synctest.Wait()

		// Within ~75ms (< MinResponseGap=120ms), the initial announce + 20 flooded
		// queries must have produced at most 1 packet (no amplification).
		if got := ct.writes.Load(); got > 2 {
			t.Fatalf("query flood caused %d outbound packets in 75ms (MinResponseGap=120ms); expected <= 2", got)
		}

		// Passive service must never broadcast unsolicited announcements.
		pct := &countingTransport{Transport: hub.Join()}
		passive, err := New(Config{
			Advertise:       false,
			Transports:      []Transport{pct},
			InitialInterval: 10 * time.Millisecond,
			MaxInterval:     20 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		passive.SetSelf(Peer{
			RoomToken: RoomToken("room-rate"),
			PeerTag:   PeerTag("room-rate", "passive-client"),
			HostPub:   testKey(t),
			Addrs:     []netip.Addr{netip.MustParseAddr("127.0.0.1")},
			Port:      45101,
		})
		wg.Add(1)
		go func() {
			defer wg.Done()
			passive.Run(ctx)
		}()
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		if got := pct.writes.Load(); got != 0 {
			t.Fatalf("passive service sent %d unsolicited packets, want 0", got)
		}
	})
}

// TestLoopbackMulticastRealSocket probes real OS IPv4 multicast on loopback
// (224.0.0.251:5353) and skips cleanly if the host environment does not permit
// loopback multicast.
func TestLoopbackMulticastRealSocket(t *testing.T) {
	t.Parallel()
	lo := loopbackInterface()
	if lo == nil {
		t.Skip("no loopback interface with multicast capability found")
	}

	tr1, err := ListenMulticastOn(lo, true, false)
	if err != nil {
		t.Skipf("loopback multicast join unavailable: %v", err)
	}
	tr2, err := ListenMulticastOn(lo, true, false)
	if err != nil {
		for _, tr := range tr1 {
			_ = tr.Close()
		}
		t.Skipf("second loopback multicast join unavailable: %v", err)
	}

	// Probe that loopback multicast actually delivers packets on this host.
	probe := []byte("tunn-mdns-loopback-probe")
	_ = tr2[0].SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if _, err := tr1[0].WriteTo(probe, tr1[0].GroupAddr()); err != nil {
		_ = tr1[0].Close()
		_ = tr2[0].Close()
		t.Skipf("loopback multicast send unavailable: %v", err)
	}
	buf := make([]byte, 256)
	received := false
	for {
		n, _, err := tr2[0].ReadFrom(buf)
		if err != nil {
			break
		}
		if bytes.Equal(buf[:n], probe) {
			received = true
			break
		}
	}
	_ = tr2[0].SetReadDeadline(time.Time{})
	if !received {
		_ = tr1[0].Close()
		_ = tr2[0].Close()
		t.Skip("loopback multicast probe was not delivered on this host")
	}

	// Real-socket end-to-end mDNS discovery over 224.0.0.251:5353.
	room := "loopback-room-7"
	pub := testKey(t)
	adv, err := New(Config{
		Advertise:       true,
		Transports:      tr1,
		InitialInterval: 50 * time.Millisecond,
		MaxInterval:     500 * time.Millisecond,
		MinResponseGap:  20 * time.Millisecond,
		ResponseJitter:  -1,
	})
	if err != nil {
		t.Fatal(err)
	}
	adv.SetSelf(Peer{
		RoomToken: RoomToken(room),
		PeerTag:   PeerTag(room, "lo-node"),
		HostPub:   pub,
		Addrs:     []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		Port:      46001,
		Resume:    true,
	})

	client, err := New(Config{
		Advertise:       false,
		Transports:      tr2,
		InitialInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go adv.Run(ctx)
	go client.Run(ctx)

	lctx, lcancel := context.WithTimeout(ctx, 2*time.Second)
	defer lcancel()
	got, ok := client.Lookup(lctx, RoomToken(room), PeerTag(room, "lo-node"))
	if !ok {
		t.Fatal("real-socket loopback mDNS lookup failed")
	}
	if !got.HostPub.Equal(pub) || got.Port != 46001 {
		t.Fatalf("unexpected loopback peer: port=%d keyMatch=%v", got.Port, got.HostPub.Equal(pub))
	}
}

func loopbackInterface() *net.Interface {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for i := range ifaces {
		if ifaces[i].Flags&net.FlagLoopback != 0 && ifaces[i].Flags&net.FlagUp != 0 {
			return &ifaces[i]
		}
	}
	return nil
}

func TestSelectMulticastIfaces(t *testing.T) {
	t.Parallel()
	ifaces := []net.Interface{
		{Index: 1, Name: "lo", Flags: net.FlagUp | net.FlagLoopback | net.FlagMulticast},
		{Index: 2, Name: "eth0", Flags: net.FlagUp | net.FlagMulticast},
		{Index: 3, Name: "wlan0", Flags: net.FlagUp | net.FlagMulticast},
		{Index: 4, Name: "eth1", Flags: net.FlagMulticast}, // down
		{Index: 5, Name: "utun0", Flags: net.FlagUp | net.FlagMulticast | net.FlagPointToPoint},
		{Index: 6, Name: "nomc", Flags: net.FlagUp}, // no multicast
		{Index: 7, Name: "empty0", Flags: net.FlagUp | net.FlagMulticast},
	}
	addrsMap := map[string][]net.Addr{
		"lo":     {&net.IPNet{IP: net.IPv4(127, 0, 0, 1), Mask: net.CIDRMask(8, 32)}},
		"eth0":   {&net.IPNet{IP: net.IPv4(192, 168, 1, 10), Mask: net.CIDRMask(24, 32)}, &net.IPNet{IP: net.ParseIP("fe80::1"), Mask: net.CIDRMask(64, 128)}},
		"wlan0":  {&net.IPNet{IP: net.ParseIP("2001:db8::5"), Mask: net.CIDRMask(64, 128)}},
		"eth1":   {&net.IPNet{IP: net.IPv4(10, 0, 0, 2), Mask: net.CIDRMask(24, 32)}},
		"utun0":  {&net.IPNet{IP: net.IPv4(100, 64, 0, 1), Mask: net.CIDRMask(32, 32)}},
		"nomc":   {&net.IPNet{IP: net.IPv4(10, 1, 1, 1), Mask: net.CIDRMask(24, 32)}},
		"empty0": nil,
	}
	got := selectMulticastIfaces(ifaces, func(i net.Interface) ([]net.Addr, error) {
		return addrsMap[i.Name], nil
	})
	if len(got) != 2 {
		t.Fatalf("selectMulticastIfaces = %+v, want 2 (eth0, wlan0)", got)
	}
	if got[0].Iface.Name != "eth0" || !got[0].IPv4 || !got[0].IPv6 {
		t.Errorf("got[0] = %+v, want eth0 (v4=true, v6=true)", got[0])
	}
	if got[1].Iface.Name != "wlan0" || got[1].IPv4 || !got[1].IPv6 {
		t.Errorf("got[1] = %+v, want wlan0 (v4=false, v6=true)", got[1])
	}
}

func TestReloadTransports(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		hub1 := NewHub()
		hub2 := NewHub()

		room := "reload-room"
		pub := testKey(t)

		adv, err := New(Config{
			Advertise:       true,
			Transports:      []Transport{hub1.Join()},
			InitialInterval: 20 * time.Millisecond,
			MaxInterval:     100 * time.Millisecond,
			MinResponseGap:  10 * time.Millisecond,
			ResponseJitter:  -1,
		})
		if err != nil {
			t.Fatal(err)
		}
		adv.SetSelf(Peer{
			RoomToken: RoomToken(room),
			PeerTag:   PeerTag(room, "node-a"),
			HostPub:   pub,
			Addrs:     []netip.Addr{netip.MustParseAddr("192.168.1.10")},
			Port:      46100,
		})

		client2, err := New(Config{
			Advertise:       false,
			Transports:      []Transport{hub2.Join()},
			InitialInterval: 20 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { defer wg.Done(); adv.Run(ctx) }()
		go func() { defer wg.Done(); client2.Run(ctx) }()
		defer func() {
			cancel()
			wg.Wait()
		}()

		// Before reload, client2 on hub2 does not see adv on hub1.
		time.Sleep(40 * time.Millisecond)
		if peers := client2.Peers(RoomToken(room)); len(peers) != 0 {
			t.Fatalf("expected 0 peers on hub2 before reload, got %d", len(peers))
		}

		// Reload adv onto hub2: old reader exits cleanly, new reader starts, and
		// adv re-announces on hub2 so client2 discovers it promptly.
		if err := adv.ReloadTransports([]Transport{hub2.Join()}); err != nil {
			t.Fatalf("ReloadTransports: %v", err)
		}

		lctx, lcancel := context.WithTimeout(ctx, 2*time.Second)
		defer lcancel()
		got, ok := client2.Lookup(lctx, RoomToken(room), PeerTag(room, "node-a"))
		if !ok {
			t.Fatal("client2 did not discover adv after ReloadTransports")
		}
		if !got.HostPub.Equal(pub) || got.Port != 46100 {
			t.Fatalf("unexpected peer after reload: port=%d keyMatch=%v", got.Port, got.HostPub.Equal(pub))
		}

		// Reload() is a safe no-op when custom transports were injected.
		if err := adv.Reload(); err != nil {
			t.Fatalf("Reload() on custom-transport service returned error: %v", err)
		}
	})
}
