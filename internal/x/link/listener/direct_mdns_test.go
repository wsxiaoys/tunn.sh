package listener

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/mdns"
)

func testDirectNode(t *testing.T, hub *mdns.Hub, room, name string) *Listener {
	t.Helper()
	priv := hostKey(t)
	d, err := New(Config{
		HostKey:        priv,
		Stun:           StunConfig{Primary: "off"},
		DisableMDNS:    false,
		Log:            io.Discard,
		OnStream:       echoStream,
		OnDiagStream:   echoStream,
		mdnsTransports: []mdns.Transport{hub.Join()},
	})
	if err != nil || d == nil {
		t.Fatalf("New returned (%v, %v)", d, err)
	}
	d.SetRoom(room, name)
	t.Cleanup(func() { _ = d.Close() })
	go d.Start(t.Context())
	return d
}

// TestMDNSTwoNodesZeroRelayLANDirect is the two-node zero-relay acceptance
// test: Node A and Node B run with NO relay at all, discover each other over an
// injected in-process multicast group, and establish a real QUIC +
// pinned-host-key + room-scoped LAN-token direct connection.
func TestMDNSTwoNodesZeroRelayLANDirect(t *testing.T) {
	t.Parallel()
	hub := mdns.NewHub()
	room := "airgap-lab-7"

	nodeA := testDirectNode(t, hub, room, "node-a")
	nodeB := testDirectNode(t, hub, room, "node-b")

	// Wait for nodeA's mDNS service to discover nodeB (and vice versa) with zero
	// relay involvement.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	waitSvc := func(d *Listener) *mdns.Service {
		t.Helper()
		var svc *mdns.Service
		eventually(t, time.Second, "Listener to start mDNS service", func() bool {
			svc = d.mdns.service()
			return svc != nil
		})
		return svc
	}

	svcA := waitSvc(nodeA)
	svcB := waitSvc(nodeB)

	peerB, ok := svcA.Lookup(ctx, mdns.RoomToken(room), mdns.PeerTag(room, "node-b"))
	if !ok {
		t.Fatal("nodeA failed to discover nodeB over mDNS without a relay")
	}
	peerA, ok := svcB.Lookup(ctx, mdns.RoomToken(room), mdns.PeerTag(room, "node-a"))
	if !ok {
		t.Fatal("nodeB failed to discover nodeA over mDNS without a relay")
	}
	if int(peerB.Port) != nodeB.port || int(peerA.Port) != nodeA.port {
		t.Fatalf("discovered ports (%d, %d) != actual (%d, %d)", peerB.Port, peerA.Port, nodeB.port, nodeA.port)
	}

	// Establish a direct QUIC connection from nodeA to nodeB using ONLY what
	// mDNS discovered (IP:Port + pinned HostPub) + room-derived LANAuthToken.
	lanTok := mdns.LANAuthToken(room)
	tlsConf := directClientTLS3(peerB.HostPub, lanTok, 0, nil)
	targetAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: int(peerB.Port)}
	if len(peerB.Addrs) > 0 {
		targetAddr = &net.UDPAddr{IP: peerB.Addrs[0].AsSlice(), Port: int(peerB.Port)}
	}
	qconn, err := nodeA.quicTr.Dial(ctx, targetAddr, tlsConf, &quic.Config{})
	if err != nil {
		t.Fatalf("direct QUIC dial to discovered nodeB failed: %v", err)
	}
	defer qconn.CloseWithError(0, "")

	st, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	qc := &quicStreamConn{Stream: st, conn: qconn}
	defer qc.Close()

	const msg = "hello-zero-relay-mdns"
	if _, err := qc.Write([]byte(msg)); err != nil {
		t.Fatalf("write over mDNS-discovered direct link: %v", err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(qc, got); err != nil {
		t.Fatalf("read over mDNS-discovered direct link: %v", err)
	}
	if string(got) != msg {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

func TestDirectLANTokenRoomScopeAndPublicRejection(t *testing.T) {
	t.Parallel()
	hub := mdns.NewHub()
	room := "scope-room-1"
	d := testDirectNode(t, hub, room, "node-s")
	pub := d.hostPriv.Public().(ed25519.PublicKey)

	// 1. Public WAN IP and nil addresses must be rejected by validLANToken even with the right token.
	lanTok := mdns.LANAuthToken(room)
	if d.validLANToken(lanTok, nil) {
		t.Fatal("validLANToken must reject nil remote address")
	}
	if d.validLANToken(lanTok, (*net.UDPAddr)(nil)) {
		t.Fatal("validLANToken must reject typed-nil *net.UDPAddr")
	}
	if d.validLANToken(lanTok, (*net.TCPAddr)(nil)) {
		t.Fatal("validLANToken must reject typed-nil *net.TCPAddr")
	}
	if d.validLANToken(lanTok, &net.UDPAddr{IP: net.ParseIP("198.51.100.10"), Port: 40000}) {
		t.Fatal("validLANToken must reject public IPv4 source")
	}
	if d.validLANToken(lanTok, &net.UDPAddr{IP: net.ParseIP("2606:4700::1"), Port: 40000}) {
		t.Fatal("validLANToken must reject public IPv6 source")
	}
	if !d.validLANToken(lanTok, &net.UDPAddr{IP: net.ParseIP("192.168.1.5"), Port: 40000}) {
		t.Fatal("validLANToken should accept RFC1918 LAN source")
	}
	if !d.validLANToken(lanTok, &net.UDPAddr{IP: net.ParseIP("127.0.0.1"), Port: 40000}) {
		t.Fatal("validLANToken should accept loopback source")
	}

	// 2. Wrong room token and raw mDNS RoomToken must be rejected at QUIC TLS handshake.
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	tr := &quic.Transport{Conn: pc}
	defer tr.Close()

	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.port}
	for _, tc := range []struct {
		name string
		tok  string
	}{
		{"wrong_room", mdns.LANAuthToken("other-room-2")},
		{"wire_room_token_not_auth", mdns.RoomToken(room)},
		{"random_token", "deadbeefdeadbeefdeadbeefdeadbeef"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			tlsConf := directClientTLS3(pub, tc.tok, 0, nil)
			if conn, err := tr.Dial(ctx, addr, tlsConf, &quic.Config{}); err == nil {
				_ = conn.CloseWithError(0, "")
				t.Fatalf("expected handshake rejection for %s", tc.name)
			}
		})
	}

	// 3. Existing relay-minted one-time punch token path continues working unchanged.
	relayTok := "0123456789abcdef0123456789abcdef"
	d.tokens.add(relayTok)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	qconn, err := tr.Dial(ctx, addr, directClientTLS3(pub, relayTok, 0, nil), &quic.Config{})
	if err != nil {
		t.Fatalf("relay-minted punch token failed: %v", err)
	}
	_ = qconn.CloseWithError(0, "")

	// 4. Probe with LAN token is answered with Pong. Use a fresh UDP socket so
	// stray packets from the rejected/closed QUIC handshakes above cannot race
	// the read, and skip any expected prflx spray Ping that handleProbe fires
	// concurrently with the Pong. Re-send the Ping on a short cadence because
	// Listener.Start launches readNonQUIC asynchronously and quic-go drops
	// non-QUIC datagrams arriving before ReadNonQUICPacket arms its queue.
	probePC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer probePC.Close()
	pingPkt := link.EncodePunchProbe(link.PunchKindPing, lanTok)
	buf := make([]byte, 256)
	deadline := time.Now().Add(5 * time.Second)
	sendPing := true
	for {
		if !time.Now().Before(deadline) {
			t.Fatal("expected Pong for LAN token probe: timed out")
		}
		if sendPing {
			if _, err := probePC.WriteTo(pingPkt, addr); err != nil {
				t.Fatal(err)
			}
			sendPing = false
		}
		readDeadline := time.Now().Add(100 * time.Millisecond)
		if readDeadline.After(deadline) {
			readDeadline = deadline
		}
		if err := probePC.SetReadDeadline(readDeadline); err != nil {
			t.Fatal(err)
		}
		n, _, err := probePC.ReadFrom(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				sendPing = true
				continue
			}
			t.Fatalf("expected Pong for LAN token probe: %v", err)
		}
		pkt := buf[:n]
		if !link.IsPunchProbe(pkt) || link.PunchToken(pkt) != lanTok {
			t.Fatalf("unexpected probe response: len=%d isProbe=%v kind=%d tok=%q hex=%x",
				n, link.IsPunchProbe(pkt), link.PunchKind(pkt), link.PunchToken(pkt), pkt)
		}
		if link.PunchKind(pkt) == link.PunchKindPing {
			continue // handleProbe also starts a prflx spray Ping to our source addr
		}
		if link.PunchKind(pkt) != link.PunchKindPong {
			t.Fatalf("unexpected probe kind: len=%d kind=%d tok=%q hex=%x",
				n, link.PunchKind(pkt), link.PunchToken(pkt), pkt)
		}
		break
	}
}

func TestDirectMDNSReloadOnNetworkChange(t *testing.T) {
	t.Parallel()
	hub := mdns.NewHub()
	room := "reload-netmon-room"
	d := testDirectNode(t, hub, room, "node-r")

	eventually(t, 2*time.Second, "mdnsSvc to start", func() bool {
		return d.mdns.service() != nil
	})

	// Trigger networkChanged (which calls reloadMDNS -> svc.Reload() + refreshMDNS())
	// and verify it completes cleanly under -race and keeps advertising.
	d.networkChanged(t.Context())

	client, err := mdns.New(mdns.Config{
		Advertise:       false,
		Transports:      []mdns.Transport{hub.Join()},
		InitialInterval: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go client.Run(ctx)

	lctx, lcancel := context.WithTimeout(ctx, 2*time.Second)
	defer lcancel()
	got, ok := client.Lookup(lctx, mdns.RoomToken(room), mdns.PeerTag(room, "node-r"))
	if !ok {
		t.Fatal("mDNS peer not discoverable after networkChanged")
	}
	if got.Port != uint16(d.port) {
		t.Fatalf("got port %d, want %d", got.Port, d.port)
	}
}

func TestDirectLANTokenRejectsDiagFlag(t *testing.T) {
	t.Parallel()
	hub := mdns.NewHub()
	room := "diag-lan-room"
	d := testDirectNode(t, hub, room, "node-diag")
	pub := d.hostPriv.Public().(ed25519.PublicKey)
	lanTok := mdns.LANAuthToken(room)

	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	tr := &quic.Transport{Conn: pc}
	defer tr.Close()

	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: d.port}

	// 1. LANAuthToken + DirectFlagDiag must be rejected.
	t.Run("lan_token_with_diag_rejected", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel()
		tlsConf := directClientTLS3(pub, lanTok, link.DirectFlagDiag, nil)
		if conn, err := tr.Dial(ctx, addr, tlsConf, &quic.Config{}); err == nil {
			_ = conn.CloseWithError(0, "")
			t.Fatal("expected QUIC handshake rejection for LANAuthToken + DirectFlagDiag")
		}
	})

	// 2. Normal LANAuthToken without DirectFlagDiag still works.
	t.Run("lan_token_normal_allowed", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		tlsConf := directClientTLS3(pub, lanTok, 0, nil)
		conn, err := tr.Dial(ctx, addr, tlsConf, &quic.Config{})
		if err != nil {
			t.Fatalf("expected normal LANAuthToken direct dial to succeed: %v", err)
		}
		_ = conn.CloseWithError(0, "")
	})

	// 3. LANAuthToken + flags=0 must not mint a TLS session ticket that can be
	// replayed against EncodeDirectTicketSNI(DirectFlagDiag).
	t.Run("lan_token_does_not_mint_diag_ticket", func(t *testing.T) {
		cache := &constSessionCache{}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		conn1, err := tr.Dial(ctx, addr, directClientTLS3(pub, lanTok, 0, cache), &quic.Config{})
		if err != nil {
			t.Fatalf("LANAuthToken dial failed: %v", err)
		}
		// Complete one post-handshake stream round-trip so any server
		// NewSessionTicket minted at handshake completion has arrived.
		st, err := conn1.OpenStreamSync(ctx)
		if err != nil {
			t.Fatalf("OpenStreamSync: %v", err)
		}
		if _, err := st.Write([]byte("x")); err != nil {
			t.Fatalf("stream Write: %v", err)
		}
		var b [1]byte
		if _, err := st.Read(b[:]); err != nil {
			t.Fatalf("stream Read: %v", err)
		}
		_ = st.Close()
		_ = conn1.CloseWithError(0, "")
		if cache.loaded() {
			t.Fatal("LANAuthToken handshake unexpectedly minted a TLS session ticket")
		}

		ticketTLS := ticketClientTLS(d.hostPriv, link.DirectFlagDiag)
		ticketTLS.ClientSessionCache = cache
		ctx2, cancel2 := context.WithTimeout(t.Context(), 500*time.Millisecond)
		defer cancel2()
		conn2, err := tr.Dial(ctx2, addr, ticketTLS, &quic.Config{})
		if err != nil {
			return // rejected at handshake — pass
		}
		defer conn2.CloseWithError(0, "")
		if conn2.ConnectionState().TLS.DidResume {
			t.Fatal("LANAuthToken handshake minted a resumable TLS session ticket")
		}
		// Even if the TLS handshake itself completed without resumption,
		// handleQUIC must close the connection rather than serving diag.
		stream, serr := conn2.OpenStreamSync(ctx2)
		if serr != nil {
			return
		}
		_ = stream.SetDeadline(time.Now().Add(300 * time.Millisecond))
		_, _ = stream.Write([]byte("ping\n"))
		buf := make([]byte, 16)
		if n, rerr := stream.Read(buf); rerr == nil && n > 0 {
			t.Fatalf("expected ticket-only diag stream to be rejected, read %q", buf[:n])
		}
	})

	// 4. Relay-minted one-time punch token + DirectFlagDiag still works.
	t.Run("punch_token_with_diag_allowed", func(t *testing.T) {
		relayTok := "fedcba9876543210fedcba9876543210"
		d.tokens.add(relayTok)
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		tlsConf := directClientTLS3(pub, relayTok, link.DirectFlagDiag, nil)
		conn, err := tr.Dial(ctx, addr, tlsConf, &quic.Config{})
		if err != nil {
			t.Fatalf("expected punch token + DirectFlagDiag to succeed: %v", err)
		}
		_ = conn.CloseWithError(0, "")
	})
}
