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

	"tunn.sh/internal/geneve"
	"tunn.sh/internal/proto"
)

// startFakeGeneveRelay spins up a loopback UDP socket that answers Geneve
// 3-way Bind handshakes. When targetKey is non-nil it also runs a virtual
// Geneve QUIC listener (modeling target B) and hands accepted streams to
// handle; when targetKey is nil it drops GeneveProtoQUIC packets (modeling a
// target B that never bound to R).
func startFakeGeneveRelay(t *testing.T, targetKey ed25519.PrivateKey, rejectTLS bool, handle func(*quic.Stream, *quic.Conn)) int {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var (
		gpc     *geneve.PacketConn
		relayTr *quic.Transport
		ln      *quic.EarlyListener
	)
	if targetKey != nil {
		cert, err := selfSignedCert(targetKey)
		if err != nil {
			_ = pc.Close()
			t.Fatal(err)
		}
		gpc = geneve.NewPacketConn(pc.WriteTo, pc.LocalAddr, stop)
		relayTr = &quic.Transport{Conn: gpc}
		tlsConf := &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{proto.DirectALPN3},
			MinVersion:   tls.VersionTLS13,
		}
		if rejectTLS {
			tlsConf.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
				return nil, errors.New("rejected")
			}
		}
		ln, err = relayTr.ListenEarly(tlsConf, &quic.Config{Allow0RTT: true, DisablePathMTUDiscovery: true, InitialPacketSize: 1200})
		if err != nil {
			_ = relayTr.Close()
			_ = gpc.Close()
			_ = pc.Close()
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		close(stop)
		if ln != nil {
			_ = ln.Close()
		}
		if relayTr != nil {
			_ = relayTr.Close()
		}
		if gpc != nil {
			_ = gpc.Close()
		}
		_ = pc.Close()
	})

	// Serve Geneve control + optional QUIC delivery.
	go func() {
		buf := make([]byte, 65535)
		var nonce [proto.GeneveNonceLen]byte
		for i := range nonce {
			nonce[i] = byte(i + 1)
		}
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			raw := buf[:n]
			et, vni, ok := proto.ParseGeneveHeader(raw)
			if !ok {
				continue
			}
			switch et {
			case proto.GeneveProtoControl:
				payload := raw[proto.GeneveHeaderLen:]
				if len(payload) == 0 {
					continue
				}
				switch payload[0] {
				case proto.GeneveBindReq:
					if _, ok := proto.DecodeGeneveBindReq(payload); ok {
						_, _ = pc.WriteTo(proto.EncodeGeneveBindChallenge(vni, nonce), addr)
					}
				case proto.GeneveBindAnswer:
					if got, ok := proto.DecodeGeneveBindAnswer(payload); ok && got == nonce {
						_, _ = pc.WriteTo(proto.EncodeGeneveBindAck(vni), addr)
					}
				}
			case proto.GeneveProtoQUIC:
				if gpc != nil {
					if ap, ok := geneve.UDPAddrPort(addr); ok {
						gpc.Deliver(vni, ap, raw[proto.GeneveHeaderLen:])
					}
				}
			}
		}
	}()

	if ln != nil {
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
					if handle != nil {
						handle(st, c)
					}
				}(conn)
			}
		}()
	}

	return pc.LocalAddr().(*net.UDPAddr).Port
}

// TestPeerRelayErrorFidelityDistinguishesSurfaces verifies that
// dialCandidateTarget and raceCandidates report the true phase that ended a
// Geneve peer-relay dial (Surface 1 relay bind timeout, Surface 2 target
// handshake timeout vs refusal, Surface 3 target diag probe timeout) rather
// than leaking a local QUIC stream cancel ("Application error 0x0 (local)").
func TestPeerRelayErrorFidelityDistinguishesSurfaces(t *testing.T) {
	t.Parallel()
	const shortTimeout = 250 * time.Millisecond

	t.Run("surface1_connect_timeout", func(t *testing.T) {
		t.Parallel()
		p := newTestPinger(t, &fakePingTransport{})
		key := testHostKey(t)
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-s1", proto.DirectFlagDiag)

		// Blackhole UDP port: never answers Geneve BindReq.
		bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bh.Close() })
		tg := dialTarget{
			cand:      proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port},
			token:     "tok-s1",
			bindToken: "bind-s1",
			vni:       701,
			tlsx:      tlsx,
			timeout:   shortTimeout,
			relay:     true,
		}

		_, err = p.dialCandidateTarget(context.Background(), tg, "via relayR")
		if err == nil {
			t.Fatal("dialCandidateTarget succeeded against blackhole")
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
		// Relay answers Geneve Bind, then drops QUIC (target B never bound).
		port := startFakeGeneveRelay(t, nil, false, nil)
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-s2", proto.DirectFlagDiag)
		tg := dialTarget{
			cand:      proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port},
			token:     "tok-s2",
			bindToken: "bind-s2",
			vni:       702,
			tlsx:      tlsx,
			timeout:   shortTimeout,
			relay:     true,
		}

		_, err := p.dialCandidateTarget(context.Background(), tg, "via relayR")
		if err == nil {
			t.Fatal("dialCandidateTarget succeeded when target never bound")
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
		port := startFakeGeneveRelay(t, key, true, nil)
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-s2r", proto.DirectFlagDiag)
		tg := dialTarget{
			cand:      proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port},
			token:     "tok-s2r",
			bindToken: "bind-s2r",
			vni:       703,
			tlsx:      tlsx,
			timeout:   2 * time.Second,
			relay:     true,
		}

		_, err := p.dialCandidateTarget(context.Background(), tg, "via relayR")
		if err == nil {
			t.Fatal("dialCandidateTarget succeeded when target refused TLS")
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("peer refusal misclassified as timeout: %v", err)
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
		port := startFakeGeneveRelay(t, key, false, func(_ *quic.Stream, _ *quic.Conn) {
			// Connected end-to-end, but target B never answers warmup diag.Ping.
			<-block
		})
		tlsx := pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-s3", proto.DirectFlagDiag)
		tg := dialTarget{
			cand:      proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port},
			token:     "tok-s3",
			bindToken: "bind-s3",
			vni:       704,
			tlsx:      tlsx,
			timeout:   shortTimeout,
			relay:     true,
		}

		_, err := p.dialCandidateTarget(context.Background(), tg, "via relayR")
		if err == nil {
			t.Fatal("dialCandidateTarget succeeded when target never answered diag")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v; want DeadlineExceeded", err)
		}
		if got := err.Error(); got != "via relayR: target diag probe: timeout" {
			t.Fatalf("err = %q; want %q", got, "via relayR: target diag probe: timeout")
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
	port := startFakeGeneveRelay(t, key, true, nil)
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
			cand:      proto.Candidate{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port},
			token:     "tok-race",
			bindToken: "bind-race",
			vni:       705,
			tlsx:      tlsx,
			detail:    "via relayR",
			timeout:   400 * time.Millisecond,
			relay:     true,
		},
		{
			cand:      proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: port},
			token:     "tok-race",
			bindToken: "bind-race",
			vni:       705,
			tlsx:      tlsx,
			detail:    "via relayR",
			timeout:   400 * time.Millisecond,
			relay:     true,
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
