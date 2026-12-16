package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/mdns"
	"tunn.sh/internal/proto"
)

func testDirectNode(t *testing.T, hub *mdns.Hub, room, name string, authorized ...ssh.PublicKey) (*directLink, ssh.Signer) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	srv := newInnerServer(priv, "")
	srv.ctx = t.Context()
	srv.log = io.Discard
	if len(authorized) > 0 {
		var lines []string
		for _, k := range authorized {
			lines = append(lines, string(bytes.TrimSpace(ssh.MarshalAuthorizedKey(k))))
		}
		srv.setKeys(lines)
	}
	d := listenDirect(srv, io.Discard, StunConfig{Primary: "off"})
	if d == nil {
		t.Fatal("listenDirect returned nil")
	}
	d.mdnsEnabled = true
	d.mdnsTransports = []mdns.Transport{hub.Join()}
	d.setRoom(room, name)
	t.Cleanup(func() { _ = d.Close() })
	go d.serve(t.Context())
	return d, signer
}

// TestMDNSTwoNodesZeroRelayLANDirect is the card's two-node zero-relay
// acceptance test: Node A and Node B run with NO relay at all, discover each
// other over an injected in-process multicast group, and establish a real
// QUIC + pinned-host-key + room-scoped LAN-token direct SSH connection.
func TestMDNSTwoNodesZeroRelayLANDirect(t *testing.T) {
	// Point TUNN_DIRECT_ADVERTISE to loopback? No — each node binds its own
	// ephemeral UDP port, so we let each node advertise its real local port.
	hub := mdns.NewHub()
	room := "airgap-lab-7"

	// Create a shared caller SSH keypair authorized on both nodes (as in a room).
	_, callerPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	callerSigner, err := ssh.NewSignerFromKey(callerPriv)
	if err != nil {
		t.Fatal(err)
	}

	nodeA, _ := testDirectNode(t, hub, room, "node-a", callerSigner.PublicKey())
	nodeB, _ := testDirectNode(t, hub, room, "node-b", callerSigner.PublicKey())

	// Wait for nodeA's mDNS service to discover nodeB (and vice versa) with zero
	// relay involvement.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()

	waitSvc := func(d *directLink) *mdns.Service {
		t.Helper()
		var svc *mdns.Service
		eventually(t, time.Second, "directLink to start mDNS service", func() bool {
			d.mu.Lock()
			svc = d.mdnsSvc
			d.mu.Unlock()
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

	// Complete an end-to-end SSH handshake over the discovered LAN direct link,
	// pinning nodeB's SSH host key to the same key learned via mDNS.
	sshConf := &ssh.ClientConfig{
		User: "dev",
		Auth: []ssh.AuthMethod{ssh.PublicKeys(callerSigner)},
		HostKeyCallback: func(_ string, _ net.Addr, key ssh.PublicKey) error {
			cp, ok := key.(ssh.CryptoPublicKey)
			if !ok {
				t.Fatal("not a crypto key")
			}
			pub, ok := cp.CryptoPublicKey().(ed25519.PublicKey)
			if !ok || !pub.Equal(peerB.HostPub) {
				t.Fatalf("SSH host key does not match mDNS-pinned key")
			}
			return nil
		},
		Timeout: 2 * time.Second,
	}
	cc, chans, reqs, err := ssh.NewClientConn(qc, net.JoinHostPort(targetAddr.IP.String(), strconv.Itoa(targetAddr.Port)), sshConf)
	if err != nil {
		t.Fatalf("SSH handshake over mDNS-discovered direct link failed: %v", err)
	}
	client := ssh.NewClient(cc, chans, reqs)
	defer client.Close()
}

func TestDirectLANTokenRoomScopeAndPublicRejection(t *testing.T) {
	hub := mdns.NewHub()
	room := "scope-room-1"
	d, _ := testDirectNode(t, hub, room, "node-s")
	pub := d.srv.hostPriv.Public().(ed25519.PublicKey)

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
	// concurrently with the Pong.
	probePC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer probePC.Close()
	if err := probePC.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := probePC.WriteTo(proto.EncodePunchProbe(proto.PunchKindPing, lanTok), addr); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 256)
	for {
		n, _, err := probePC.ReadFrom(buf)
		if err != nil {
			t.Fatalf("expected Pong for LAN token probe: %v", err)
		}
		pkt := buf[:n]
		if !proto.IsPunchProbe(pkt) || proto.PunchToken(pkt) != lanTok {
			t.Fatalf("unexpected probe response: len=%d isProbe=%v kind=%d tok=%q hex=%x",
				n, proto.IsPunchProbe(pkt), proto.PunchKind(pkt), proto.PunchToken(pkt), pkt)
		}
		if proto.PunchKind(pkt) == proto.PunchKindPing {
			continue // handleProbe also starts a prflx spray Ping to our source addr
		}
		if proto.PunchKind(pkt) != proto.PunchKindPong {
			t.Fatalf("unexpected probe kind: len=%d kind=%d tok=%q hex=%x",
				n, proto.PunchKind(pkt), proto.PunchToken(pkt), pkt)
		}
		break
	}
}

func TestDirectMDNSReloadOnNetworkChange(t *testing.T) {
	hub := mdns.NewHub()
	room := "reload-netmon-room"
	d, _ := testDirectNode(t, hub, room, "node-r")

	eventually(t, 2*time.Second, "mdnsSvc to start", func() bool {
		d.mu.Lock()
		svc := d.mdnsSvc
		d.mu.Unlock()
		return svc != nil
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
	hub := mdns.NewHub()
	room := "diag-lan-room"
	d, _ := testDirectNode(t, hub, room, "node-diag")
	pub := d.srv.hostPriv.Public().(ed25519.PublicKey)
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
		tlsConf := directClientTLS3(pub, lanTok, proto.DirectFlagDiag, nil)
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
		// Give any server NewSessionTicket message a brief chance to arrive if minted.
		time.Sleep(50 * time.Millisecond)
		_ = conn1.CloseWithError(0, "")
		if cache.loaded() {
			t.Fatal("LANAuthToken handshake unexpectedly minted a TLS session ticket")
		}

		ticketTLS := ticketClientTLS(d.srv.hostPriv, proto.DirectFlagDiag)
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
		tlsConf := directClientTLS3(pub, relayTok, proto.DirectFlagDiag, nil)
		conn, err := tr.Dial(ctx, addr, tlsConf, &quic.Config{})
		if err != nil {
			t.Fatalf("expected punch token + DirectFlagDiag to succeed: %v", err)
		}
		_ = conn.CloseWithError(0, "")
	})
}
