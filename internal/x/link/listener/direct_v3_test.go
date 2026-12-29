package listener

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/testing/natlab"
)

// ── rung-3 (tunn-direct/3) direct handshake auth ─────────────────────────────

func clientTLS3(t *testing.T, hostPriv ed25519.PrivateKey, token string, flags byte) *tls.Config {
	t.Helper()
	return directClientTLS3(hostPriv.Public().(ed25519.PublicKey), token, flags, nil)
}

// dialDirect dials the node's QUIC listener over pc with the given TLS config.
// It fails the test on a dial error and cleans the connection up; the caller
// owns closing pc and tr.
func dialDirect(t *testing.T, pc net.PacketConn, dl *Listener, tlsConf *tls.Config) (*quic.Conn, *quic.Transport) {
	t.Helper()
	tr := &quic.Transport{Conn: pc}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, tlsConf, testQUICConfig())
	if err != nil {
		_ = tr.Close()
		t.Fatalf("quic dial: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
		_ = tr.Close()
	})
	return conn, tr
}

// dialErr dials and returns the error instead of failing, for refusal cases.
func dialErr(t *testing.T, dl *Listener, hostPriv ed25519.PrivateKey, token string, flags byte) error {
	t.Helper()
	_, err := quicDialErr(t, dl, hostPriv, token, flags)
	return err
}

// An unknown or empty token is refused during the TLS handshake, and a token
// spent by one rung-3 connect is not admitted again (the listener consumes it
// once).
func TestDirectV3RejectsBadToken(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListener(t, priv, StunConfig{Primary: "off"})
	if r := dl.HandlePunch(t.Context(), link.PunchReq{Token: "v3-good"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	// An empty or unknown token aborts the handshake (GetConfigForClient).
	for _, tok := range []string{"", "v3-unknown"} {
		if err := dialErr(t, dl, priv, tok, 0); err == nil {
			t.Fatalf("rung-3 dial with token %q succeeded; want refusal", tok)
		}
	}

	// A good token admits one stream, then is spent.
	conn, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, priv, "v3-good", link.DirectFlagDiag))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if err := echoPing(&quicStreamConn{Stream: st, conn: conn}, []byte("spend")); err != nil {
		t.Fatalf("diag ping: %v", err)
	}
	_ = conn.CloseWithError(0, "")
	// handleQUIC consumes the token once the first stream is accepted; wait
	// for that before asserting the second dial is refused.
	eventually(t, 2*time.Second, "v3-good token to be spent", func() bool {
		return !dl.tokens.valid("v3-good")
	})
	if err := dialErr(t, dl, priv, "v3-good", 0); err == nil {
		t.Fatal("rung-3 dial with a spent token succeeded; want refusal")
	}
}

// A rung-3 connection that completes the handshake (or is half-open via
// ListenEarly) and closes without opening/writing a stream must NOT consume the
// one-time punch token. Callers race multiple LAN/WAN candidates in parallel
// with the same token; burning the token before AcceptStream lets a losing or
// asymmetric candidate kill every working candidate.
func TestDirectV3UnopenedConnDoesNotBurnToken(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListener(t, priv, StunConfig{Primary: "off"})
	if r := dl.HandlePunch(t.Context(), link.PunchReq{Token: "v3-race"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	// Simulate a losing / half-open parallel race candidate: completes QUIC
	// handshake on the listener, never writes a stream, and closes.
	loser, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, priv, "v3-race", link.DirectFlagDiag))
	_ = loser.CloseWithError(0, "")

	// Wait until the listener's accept goroutine observes the loser's AcceptStream
	// error; the token must remain valid.
	eventually(t, 2*time.Second, "listener to observe unopened loser close", func() bool {
		return dl.admission.acceptStreamErrs.Load() >= 1
	})
	if !dl.tokens.valid("v3-race") {
		t.Fatal("unopened rung-3 connection burned the one-time punch token")
	}

	// The winning parallel candidate with the same token must succeed.
	winner, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, priv, "v3-race", link.DirectFlagDiag))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := winner.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("winner open stream: %v", err)
	}
	if err := echoPing(&quicStreamConn{Stream: st, conn: winner}, []byte("winner")); err != nil {
		t.Fatalf("winner diag ping: %v", err)
	}
	_ = winner.CloseWithError(0, "")

	// Once the winning stream has been served, the token must be spent.
	eventually(t, 2*time.Second, "v3-race token to be spent", func() bool {
		return !dl.tokens.valid("v3-race")
	})
	if err := dialErr(t, dl, priv, "v3-race", link.DirectFlagDiag); err == nil {
		t.Fatal("rung-3 dial after winning stream succeeded; want refusal")
	}
}

// A legacy rung-2-only caller (tunn-direct/2) is rejected at the TLS handshake.
func TestDirectV3RejectsV2Caller(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListener(t, priv, StunConfig{Primary: "off"})
	if r := dl.HandlePunch(t.Context(), link.PunchReq{Token: "v2-tok"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}
	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}
	v2TLS := &tls.Config{
		InsecureSkipVerify:    true,
		NextProtos:            []string{"tunn-direct/2"},
		MinVersion:            tls.VersionTLS13,
		VerifyPeerCertificate: pinHostKeyVerifier(priv.Public().(ed25519.PublicKey)),
	}
	if _, err := tr.Dial(ctx, addr, v2TLS, testQUICConfig()); err == nil {
		t.Fatal("legacy tunn-direct/2 caller was accepted")
	}
}

// TestDirectV3ConnectsInOneRTT proves the rung-3 handshake auth removes a round
// trip: over a link with RTT = 2*d, a rung-3 connect (handshake + local stream
// open, no preface) lands in about one RTT, while a rung-2 connect pays the
// handshake PLUS the preface round trip (about two RTTs). If the node stops
// offering tunn-direct/3, the rung-3 dial negotiates tunn-direct/2 and pays the
// preface, pushing it over the one-RTT bound.
//
// Runs inside testing/synctest over in-memory natlab endpoints so RTT timing
// uses the deterministic virtual clock instead of wall-clock UDP + OS timers.
func TestDirectV3ConnectsInOneRTT(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const d = 120 * time.Millisecond
		rtt := 2 * d
		bound := time.Duration(1.6 * float64(rtt))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		w := natlab.New(1)
		serverEP := w.Add("server", natlab.Public)
		clientEP := w.Add("client", natlab.Public)
		defer serverEP.Close()
		defer clientEP.Close()
		serverEP.SetImpairment(natlab.Impairment{Latency: d})
		clientEP.SetImpairment(natlab.Impairment{Latency: d})

		priv := hostKey(t)
		dl := newNatlabDirectLink(t, ctx, priv, serverEP)
		for _, tok := range []string{"rtt-v3", "rtt-v2"} {
			if r := dl.HandlePunch(ctx, link.PunchReq{Token: tok}); !r.OK {
				t.Fatalf("punch refused: %+v", r)
			}
		}

		tr := &quic.Transport{Conn: clientEP}
		defer tr.Close()
		addr := net.UDPAddrFromAddrPort(serverEP.PublicAddr())

		// Rung 3: handshake (2*d) + a local stream open (0-RTT) = ~1 RTT.
		dctx, dcancel := context.WithTimeout(ctx, 10*time.Second)
		defer dcancel()
		t3 := time.Now()
		conn3, err := tr.Dial(dctx, addr, clientTLS3(t, priv, "rtt-v3", 0), testQUICConfig())
		if err != nil {
			t.Fatalf("rung-3 dial: %v", err)
		}
		defer conn3.CloseWithError(0, "")
		if got := conn3.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPN3 {
			t.Fatalf("negotiated ALPN = %q; want %q", got, link.DirectALPN3)
		}
		sctx, scancel := context.WithTimeout(ctx, 5*time.Second)
		st3, err := conn3.OpenStreamSync(sctx)
		scancel()
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		defer st3.Close()
		connect3 := time.Since(t3)

		if connect3 > bound {
			t.Fatalf("rung-3 connect = %v; want < 1.6×RTT (%v) — the preface RTT was not saved", connect3, bound)
		}
		t.Logf("rtt=%v rung3=%v", rtt, connect3)
	})
}

// TestDirectV30RTT proves the node's direct listener supports QUIC 0-RTT: after
// one connect warms a session ticket, a second connect with a NEW punch token
// (hence a new SNI) resumes from that ticket and the node reports Used0RTT, and
// the whole dial + first echo fits in about one RTT where a 1-RTT connect plus
// echo costs two. It fails if the listener stops calling ListenEarly / Allow0RTT
// or if the session-ticket key is not stable across connections.
//
// Runs inside testing/synctest over in-memory natlab endpoints so RTT timing
// uses the deterministic virtual clock instead of wall-clock UDP + OS timers.
func TestDirectV30RTT(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const d = 60 * time.Millisecond
		rtt := 2 * d
		bound := time.Duration(1.5 * float64(rtt))

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		w := natlab.New(2)
		serverEP := w.Add("server", natlab.Public)
		clientEP := w.Add("client", natlab.Public)
		defer serverEP.Close()
		defer clientEP.Close()
		serverEP.SetImpairment(natlab.Impairment{Latency: d})
		clientEP.SetImpairment(natlab.Impairment{Latency: d})

		priv := hostKey(t)
		dl := newNatlabDirectLink(t, ctx, priv, serverEP)
		tokens := []string{"v3-0rtt-a", "v3-0rtt-b"}
		for _, tok := range tokens {
			if r := dl.HandlePunch(ctx, link.PunchReq{Token: tok}); !r.OK {
				t.Fatalf("punch refused: %+v", r)
			}
		}

		tr := &quic.Transport{Conn: clientEP}
		defer tr.Close()
		addr := net.UDPAddrFromAddrPort(serverEP.PublicAddr())
		cache := &constSessionCache{}

		dctx, dcancel := context.WithTimeout(ctx, 15*time.Second)
		defer dcancel()

		// Warm: a plain 1-RTT rung-3 connect that receives the session ticket.
		warmTLS := clientTLS3(t, priv, tokens[0], link.DirectFlagDiag)
		warmTLS.ClientSessionCache = cache
		warm, err := tr.Dial(dctx, addr, warmTLS, testQUICConfig())
		if err != nil {
			t.Fatalf("warm dial: %v", err)
		}
		if warm.ConnectionState().Used0RTT {
			t.Fatal("the warm dial used 0-RTT (a ticket cannot exist yet)")
		}
		eventually(t, 3*time.Second, "the listener to issue a session ticket", cache.loaded)
		_ = warm.CloseWithError(0, "")

		// 0-RTT: a NEW punch token (new SNI) resumed from the cached ticket.
		earlyTLS := clientTLS3(t, priv, tokens[1], link.DirectFlagDiag)
		earlyTLS.ClientSessionCache = cache
		t0 := time.Now()
		conn, err := tr.DialEarly(dctx, addr, earlyTLS, testQUICConfig())
		if err != nil {
			t.Fatalf("0-RTT dial: %v", err)
		}
		defer conn.CloseWithError(0, "")
		st, err := conn.OpenStreamSync(dctx)
		if err != nil {
			t.Fatalf("open stream: %v", err)
		}
		if err := echoPing(&quicStreamConn{Stream: st, conn: conn}, []byte("0rtt")); err != nil {
			t.Fatalf("0-RTT ping: %v", err)
		}
		elapsed := time.Since(t0)
		select {
		case <-conn.HandshakeComplete():
		case <-time.After(5 * time.Second):
			t.Fatal("the 0-RTT handshake never completed")
		}
		if !conn.ConnectionState().Used0RTT {
			t.Fatal("the node did not accept 0-RTT (Allow0RTT / ListenEarly missing?)")
		}
		if elapsed > bound {
			t.Fatalf("0-RTT dial + first echo = %v; want < 1.5×RTT (%v)", elapsed, bound)
		}
		t.Logf("rtt=%v 0-RTT dial+echo=%v", rtt, elapsed)
	})
}

// ── ticket-only (warm LAN) resumption ────────────────────────────────────────

// warmTicket mints a ticket-only-capable session on the node: it dials with a
// fresh token SNI (so the node serves rung 3) and waits for the client cache to
// receive the TLS session ticket.
func warmTicket(t *testing.T, tr *quic.Transport, addr *net.UDPAddr, hostPriv ed25519.PrivateKey, token string, cache tls.ClientSessionCache) {
	t.Helper()
	tlsWarm := directClientTLS3(hostPriv.Public().(ed25519.PublicKey), token, link.DirectFlagDiag, cache)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, addr, tlsWarm, testQUICConfig())
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("warm open stream: %v", err)
	}
	if err := echoPing(&quicStreamConn{Stream: st, conn: conn}, []byte("warm")); err != nil {
		t.Fatalf("warm diag ping: %v", err)
	}
	// The ticket arrives just after the handshake.
	sc, ok := cache.(*constSessionCache)
	if !ok {
		t.Fatal("warmTicket needs a *constSessionCache")
	}
	eventually(t, 3*time.Second, "the listener to issue a session ticket", sc.loaded)
	_ = conn.CloseWithError(0, "")
}

// servedDiag dials the listener with tlsConf and reports whether a diagnostic
// stream was actually served (a dial + echo both succeed).
func servedDiag(t *testing.T, tr *quic.Transport, addr *net.UDPAddr, tlsConf *tls.Config, early bool) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var (
		conn *quic.Conn
		err  error
	)
	if early {
		qconf := testQUICConfig()
		qconf.Allow0RTT = true
		conn, err = tr.DialEarly(ctx, addr, tlsConf, qconf)
	} else {
		conn, err = tr.Dial(ctx, addr, tlsConf, testQUICConfig())
	}
	if err != nil {
		return false
	}
	defer conn.CloseWithError(0, "")
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		return false
	}
	_ = st.SetDeadline(time.Now().Add(3 * time.Second))
	if err := echoPing(&quicStreamConn{Stream: st, conn: conn}, []byte("tix")); err != nil {
		return false
	}
	return true
}

// TestDirectV3TicketOnlyResumption: a ticket-only SNI (no punch) is served when
// the handshake resumes a prior rung-3 session, and refused (immediate close) on
// the same connection without a cached ticket.
func TestDirectV3TicketOnlyResumption(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListenerOn(t, priv, loopbackPacketConn(t))
	if r := dl.HandlePunch(t.Context(), link.PunchReq{Token: "tix-warm"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	cache := &constSessionCache{}
	warmTicket(t, tr, addr, priv, "tix-warm", cache)

	// Warm resume: a cached ticket + a ticket-only SNI → DidResume → served.
	hitTLS := ticketClientTLS(priv, link.DirectFlagDiag)
	hitTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, hitTLS, false) {
		t.Fatal("ticket-only dial with a cached session was not served")
	}

	// Warm resume in 0-RTT: the same cached ticket dialed with DialEarly is
	// served too — the listener's DidResume gate sees the resumption from the
	// ClientHello onward, before the handshake completes.
	earlyTLS := ticketClientTLS(priv, link.DirectFlagDiag)
	earlyTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, earlyTLS, true) {
		t.Fatal("0-RTT ticket-only dial with a cached session was not served")
	}

	// Cold miss: a ticket-only SNI with NO cached ticket → !DidResume → refused.
	if servedDiag(t, tr, addr, ticketClientTLS(priv, link.DirectFlagDiag), false) {
		t.Fatal("ticket-only dial without a session ticket was served; want refusal")
	}
}

// TestDirectV3TicketOnlyRefusedAfterKeyRotation: calling RotateTicketKey
// invalidates tickets minted before rotation so a ticket-only dial is refused
// at once.
func TestDirectV3TicketOnlyRefusedAfterKeyRotation(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListenerOn(t, priv, loopbackPacketConn(t))
	if r := dl.HandlePunch(t.Context(), link.PunchReq{Token: "tix-rot"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	cache := &constSessionCache{}
	warmTicket(t, tr, addr, priv, "tix-rot", cache)

	// Sanity: the ticket resumes before rotation.
	preTLS := ticketClientTLS(priv, link.DirectFlagDiag)
	preTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, preTLS, false) {
		t.Fatal("ticket-only dial was not served before rotation")
	}

	dl.RotateTicketKey()

	postTLS := ticketClientTLS(priv, link.DirectFlagDiag)
	postTLS.ClientSessionCache = cache
	if servedDiag(t, tr, addr, postTLS, false) {
		t.Fatal("a ticket minted before key rotation still resumes; want refusal")
	}
}

// TestRelayLeg0RTTResume proves that end-to-end tunn-direct/3 over the Geneve
// peer relay resumes in 0-RTT directly with target B: after one Geneve-relayed
// handshake warms B's session ticket, a second Geneve-relayed connection on a
// fresh VNI + punch token resumes from that ticket and B accepts 0-RTT early
// data on its virtual Geneve listener.
func TestRelayLeg0RTTResume(t *testing.T) {
	t.Parallel()
	dlR := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	bPriv := hostKey(t)
	dlB := startListener(t, bPriv, StunConfig{Primary: "off"})

	armPair := func(vni uint32, tokA, tokB, punchTok string) {
		if _, ok := dlR.relays.install(vni, tokA, tokB, nil, nil, 0, 0); !ok {
			t.Fatalf("install relay slot vni=%d", vni)
		}
		dlB.tokens.add(punchTok)
		go dlB.bindRelay(link.RelayControl{
			Role:       "target",
			VNI:        vni,
			RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.port}},
			Token:      tokB,
			PunchToken: punchTok,
		})
	}

	armPair(101, "rl0warmA", "rl0warmB", "rl0punch1")
	armPair(102, "rl0earlyA", "rl0earlyB", "rl0punch2")

	cl, clCleanup := newGeneveTestClient(t, context.Background(), nil)
	defer clCleanup()
	rAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.port}
	cache := &constSessionCache{}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Warm: 1-RTT end-to-end QUIC handshake with B through R that receives B's ticket.
	warm, err := cl.dial(ctx, rAddr, 101, "rl0warmA", bPriv, "rl0punch1", link.DirectFlagDiag, cache, false)
	if err != nil {
		t.Fatalf("warm geneve relay dial: %v", err)
	}
	if got := warm.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPN3 {
		t.Fatalf("warm relay leg negotiated %q; want tunn-direct/3", got)
	}
	if warm.ConnectionState().Used0RTT {
		t.Fatal("the warm relay leg used 0-RTT (a ticket cannot exist yet)")
	}
	eventually(t, 3*time.Second, "B to issue a session ticket over Geneve", cache.loaded)
	_ = warm.CloseWithError(0, "")

	// 0-RTT: a NEW VNI + punch token resumed from B's cached ticket.
	conn, err := cl.dial(ctx, rAddr, 102, "rl0earlyA", bPriv, "rl0punch2", link.DirectFlagDiag, cache, true)
	if err != nil {
		t.Fatalf("0-RTT geneve relay dial: %v", err)
	}
	defer conn.CloseWithError(0, "")
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	_, _ = st.Write([]byte{0}) // trigger 0-RTT early data on the wire
	select {
	case <-conn.HandshakeComplete():
	case <-time.After(5 * time.Second):
		t.Fatal("the 0-RTT geneve relay handshake never completed")
	}
	if !conn.ConnectionState().TLS.DidResume {
		t.Fatal("the geneve relay leg did not resume B's cached session")
	}
	if !conn.ConnectionState().Used0RTT {
		t.Fatal("B did not accept 0-RTT early data over Geneve")
	}
}
