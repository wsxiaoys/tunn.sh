package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
)

// startFakeRelayQUIC spins up a loopback tunn-direct/3 QUIC listener that
// accepts one connection and hands its first stream to handle.
func startFakeRelayQUIC(t *testing.T, key ed25519.PrivateKey, handle func(*quic.Stream, *quic.Conn)) int {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	cert, err := selfSignedCert(key)
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatal(err)
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	ln, err := tr.ListenEarly(tlsConf, &quic.Config{Allow0RTT: true})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	})
	go func() {
		for {
			conn, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func(c *quic.Conn) {
				defer c.CloseWithError(0, "")
				st, err := c.AcceptStream(ctx)
				if err != nil {
					return
				}
				handle(st, c)
			}(conn)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr).Port
}

// TestPeerRelayErrorFidelityDistinguishesSurfaces verifies that dialCandidate
// and raceCandidates report the true phase that ended a peer-relay dial
// (Surface 1 connect timeout, Surface 2 pairing timeout vs refusal, Surface 3
// target diag probe timeout, and unsupported) rather than leaking a local QUIC
// stream cancel ("Application error 0x0 (local)").
func TestPeerRelayErrorFidelityDistinguishesSurfaces(t *testing.T) {
	t.Parallel()
	const shortTimeout = 250 * time.Millisecond

	t.Run("surface1_connect_timeout", func(t *testing.T) {
		t.Parallel()
		p := newTestPinger(t, &fakePingTransport{})
		key := testHostKey(t)
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-s1", proto.DirectFlagDiag)

		// Blackhole UDP port: never answers QUIC Initial.
		bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bh.Close() })
		cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port}

		_, err = p.dialCandidateDetail(context.Background(), cand, "tok-s1", tlsx, shortTimeout, false, true, "via relayR")
		if err == nil {
			t.Fatal("dialCandidate succeeded against blackhole")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v; want DeadlineExceeded", err)
		}
		if got := err.Error(); got != "via relayR: connecting to peer relay: timeout" {
			t.Fatalf("err = %q; want %q", got, "via relayR: connecting to peer relay: timeout")
		}
	})

	t.Run("surface1_0rtt_connect_timeout_not_local_cancel", func(t *testing.T) {
		t.Parallel()
		p := newTestPinger(t, &fakePingTransport{})
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		// Warm a real session ticket into p's cache so DialEarly sends 0-RTT.
		livePort := startFakeRelayQUIC(t, key, func(st *quic.Stream, c *quic.Conn) {
			_ = proto.ReadRelayLegOpen(st)
			<-c.Context().Done()
		})
		cache := p.ticketCacheFor(pub)
		warmTLS := pinTLSDirectCached(pub, "tok-warm", proto.DirectFlagDiag, cache)
		warmAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: livePort}
		wctx, wcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer wcancel()
		wc, err := p.dialQUIC(wctx, warmAddr, warmTLS, quicConfig(), false)
		if err != nil {
			t.Fatalf("warm dial: %v", err)
		}
		// Wait briefly for the server's NewSessionTicket to populate cache.
		deadline := time.Now().Add(time.Second)
		for !cache.hasTicket() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		_ = wc.CloseWithError(0, "")
		if !cache.hasTicket() {
			t.Fatal("session ticket cache stayed empty")
		}

		// Now dial a blackhole with allow0RTT=true: DialEarly returns before
		// handshake completes, then dctx expires. Must report Surface 1 connect
		// timeout, never Surface 2 pairing timeout or local cancel.
		bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bh.Close() })
		cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port}
		tlsx := pinTLSDirectCached(pub, "tok-s1-0rtt", proto.DirectFlagDiag, cache)

		_, err = p.dialCandidateDetail(context.Background(), cand, "tok-s1-0rtt", tlsx, shortTimeout, true, true, "via relayR")
		if err == nil {
			t.Fatal("0-RTT dialCandidate succeeded against blackhole")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v; want DeadlineExceeded", err)
		}
		if got := err.Error(); got != "via relayR: connecting to peer relay: timeout" {
			t.Fatalf("err = %q; want %q", got, "via relayR: connecting to peer relay: timeout")
		}
	})

	t.Run("surface2_pairing_timeout_not_local_cancel", func(t *testing.T) {
		t.Parallel()
		p := newTestPinger(t, &fakePingTransport{})
		key := testHostKey(t)
		block := make(chan struct{})
		t.Cleanup(func() { close(block) })
		port := startFakeRelayQUIC(t, key, func(st *quic.Stream, _ *quic.Conn) {
			// Accept caller's leg-open marker, then hold without sending DirectAck
			// (modeling a target B that never attached to R's slot).
			_ = proto.ReadRelayLegOpen(st)
			<-block
		})
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-s2", proto.DirectFlagDiag)
		cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port}

		_, err := p.dialCandidateDetail(context.Background(), cand, "tok-s2", tlsx, shortTimeout, false, true, "via relayR")
		if err == nil {
			t.Fatal("dialCandidate succeeded when relay never paired")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v; want DeadlineExceeded", err)
		}
		got := err.Error()
		if got != "via relayR: waiting for relay pairing: timeout" {
			t.Fatalf("err = %q; want %q", got, "via relayR: waiting for relay pairing: timeout")
		}
		if strings.Contains(got, "Application error 0x0") || strings.Contains(got, "canceled by local") {
			t.Fatalf("err leaked raw local cancel: %q", got)
		}
	})

	t.Run("surface2_pairing_refusal_vs_timeout", func(t *testing.T) {
		t.Parallel()
		p := newTestPinger(t, &fakePingTransport{})
		key := testHostKey(t)
		port := startFakeRelayQUIC(t, key, func(st *quic.Stream, _ *quic.Conn) {
			_ = proto.ReadRelayLegOpen(st)
			_ = st.Close() // R closes the stream without sending DirectAck
		})
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-s2r", proto.DirectFlagDiag)
		cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port}

		_, err := p.dialCandidateDetail(context.Background(), cand, "tok-s2r", tlsx, 2*time.Second, false, true, "via relayR")
		if err == nil {
			t.Fatal("dialCandidate succeeded when relay closed stream")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("peer close misclassified as timeout: %v", err)
		}
		if got := err.Error(); !strings.HasPrefix(got, "via relayR: relay pairing: ") {
			t.Fatalf("err = %q; want prefix %q", got, "via relayR: relay pairing: ")
		}
	})

	t.Run("surface3_target_diag_timeout", func(t *testing.T) {
		t.Parallel()
		p := newTestPinger(t, &fakePingTransport{})
		key := testHostKey(t)
		block := make(chan struct{})
		t.Cleanup(func() { close(block) })
		port := startFakeRelayQUIC(t, key, func(st *quic.Stream, _ *quic.Conn) {
			_ = proto.ReadRelayLegOpen(st)
			_ = proto.WriteDirectAck(st, proto.DirectFlagDiag)
			// Paired, but target B never answers the warmup diag.Ping.
			<-block
		})
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-s3", proto.DirectFlagDiag)
		cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port}

		_, err := p.dialCandidateDetail(context.Background(), cand, "tok-s3", tlsx, shortTimeout, false, true, "via relayR")
		if err == nil {
			t.Fatal("dialCandidate succeeded when target never answered diag")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v; want DeadlineExceeded", err)
		}
		if got := err.Error(); got != "via relayR: target diag probe: timeout" {
			t.Fatalf("err = %q; want %q", got, "via relayR: target diag probe: timeout")
		}
	})

	t.Run("unsupported_flag_preserved", func(t *testing.T) {
		t.Parallel()
		p := newTestPinger(t, &fakePingTransport{})
		key := testHostKey(t)
		port := startFakeRelayQUIC(t, key, func(st *quic.Stream, c *quic.Conn) {
			_ = proto.ReadRelayLegOpen(st)
			_ = proto.WriteDirectAck(st, 0) // target does not advertise DirectFlagDiag
			<-c.Context().Done()
		})
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-old", proto.DirectFlagDiag)
		cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port}

		_, err := p.dialCandidateDetail(context.Background(), cand, "tok-old", tlsx, 2*time.Second, false, true, "via relayR")
		if !errors.Is(err, errUnsupported) {
			t.Fatalf("err = %v; want errUnsupported", err)
		}
		if got := failureText(err); got != "unsupported (old node)" {
			t.Fatalf("failureText = %q; want %q", got, "unsupported (old node)")
		}
	})
}

// TestRaceCandidatesPrefersDeepestPhase proves that when multiple candidates
// fail in raceCandidates, an unreachable blackhole candidate that times out
// later cannot overwrite a deeper pairing refusal/timeout from the reachable
// candidate.
func TestRaceCandidatesPrefersDeepestPhase(t *testing.T) {
	t.Parallel()
	p := newTestPinger(t, &fakePingTransport{})
	key := testHostKey(t)
	port := startFakeRelayQUIC(t, key, func(st *quic.Stream, _ *quic.Conn) {
		_ = proto.ReadRelayLegOpen(st)
		_ = st.Close() // fast pairing refusal
	})
	bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh.Close() })

	tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-race", proto.DirectFlagDiag)
	targets := []dialTarget{
		{
			// Blackhole finishes LAST (400ms), after the reachable candidate already
			// failed in pairing (~5ms).
			cand:    proto.Candidate{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port},
			token:   "tok-race",
			tlsx:    tlsx,
			detail:  "via relayR",
			timeout: 400 * time.Millisecond,
			relay:   true,
		},
		{
			cand:    proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port},
			token:   "tok-race",
			tlsx:    tlsx,
			detail:  "via relayR",
			timeout: 400 * time.Millisecond,
			relay:   true,
		},
	}

	_, _, err = p.raceCandidates(context.Background(), targets)
	if err == nil {
		t.Fatal("raceCandidates succeeded; want failure")
	}
	if got := err.Error(); !strings.HasPrefix(got, "via relayR: relay pairing: ") {
		t.Fatalf("raceCandidates err = %q; want deeper pairing refusal, not blackhole connect timeout", got)
	}
}

func TestBetterRaceErrorRanking(t *testing.T) {
	t.Parallel()
	cancelErr := &dialPhaseError{phase: phaseCanceled, err: context.Canceled}
	connTimeout := &dialPhaseError{phase: phaseConnect, relay: true, detail: "via R", timeout: true, err: context.DeadlineExceeded}
	connRefuse := &dialPhaseError{phase: phaseConnect, relay: true, detail: "via R", err: errors.New("tls: alert")}
	pairTimeout := &dialPhaseError{phase: phasePair, relay: true, detail: "via R", timeout: true, err: context.DeadlineExceeded}
	pairRefuse := &dialPhaseError{phase: phasePair, relay: true, detail: "via R", err: io.EOF}
	diagTimeout := &dialPhaseError{phase: phaseDiag, relay: true, detail: "via R", timeout: true, err: context.DeadlineExceeded}

	ordered := []error{cancelErr, connTimeout, connRefuse, pairTimeout, pairRefuse, diagTimeout}
	for i := 0; i < len(ordered); i++ {
		for j := i + 1; j < len(ordered); j++ {
			if got := betterRaceError(ordered[i], ordered[j]); got != ordered[j] {
				t.Errorf("betterRaceError(%v, %v) = %v; want %v", ordered[i], ordered[j], got, ordered[j])
			}
			if got := betterRaceError(ordered[j], ordered[i]); got != ordered[j] {
				t.Errorf("betterRaceError(%v, %v) = %v; want %v", ordered[j], ordered[i], got, ordered[j])
			}
		}
	}
}
