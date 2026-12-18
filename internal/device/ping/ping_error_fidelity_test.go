package ping

import (
	"context"
	"crypto/ed25519"
	"errors"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
)

// buildPeerRelayProbeTarget builds a single peer-relay dial.ProbeTarget via
// Prober.PeerRelayTargets and overrides its timeout for fast unit tests.
func buildPeerRelayProbeTarget(t *testing.T, p *pinger, key ed25519.PrivateKey, vni uint32, tok, bindTok, name string, cands []link.Candidate, timeout time.Duration) []dial.ProbeTarget {
	t.Helper()
	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
	targets := p.prober.PeerRelayTargets(context.Background(), srflx, []link.RelayOffer{{
		Name:          name,
		VNI:           vni,
		Token:         bindTok,
		TargetHostKey: linktest.AuthKeyLine(t, key),
		PunchToken:    tok,
		Candidates:    cands,
	}}, link.DirectFlagDiag, nil)
	if len(targets) != len(cands) {
		t.Fatalf("PeerRelayTargets returned %d targets; want %d", len(targets), len(cands))
	}
	for i := range targets {
		targets[i].Timeout = timeout
	}
	return targets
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
		key := linktest.TestHostKey(t)

		// Blackhole UDP port: never answers Geneve BindReq.
		bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = bh.Close() })
		tg := buildPeerRelayProbeTarget(t, p, key, 701, "tok-s1", "bind-s1", "relayR", []link.Candidate{
			{Type: "srflx", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port},
		}, shortTimeout)[0]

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
		key := linktest.TestHostKey(t)
		// Relay answers Geneve Bind, then drops QUIC (target B never bound).
		port := linktest.StartFakeGeneveRelay(t, nil, false, nil)
		tg := buildPeerRelayProbeTarget(t, p, key, 702, "tok-s2", "bind-s2", "relayR", []link.Candidate{
			{Type: "srflx", Host: "127.0.0.1", Port: port},
		}, shortTimeout)[0]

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
		key := linktest.TestHostKey(t)
		port := linktest.StartFakeGeneveRelay(t, key, true, nil)
		tg := buildPeerRelayProbeTarget(t, p, key, 703, "tok-s2r", "bind-s2r", "relayR", []link.Candidate{
			{Type: "srflx", Host: "127.0.0.1", Port: port},
		}, 2*time.Second)[0]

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
		key := linktest.TestHostKey(t)
		block := make(chan struct{})
		t.Cleanup(func() { close(block) })
		port := linktest.StartFakeGeneveRelay(t, key, false, func(_ *quic.Stream, _ *quic.Conn) {
			// Connected end-to-end, but target B never answers warmup diag.Ping.
			<-block
		})
		tg := buildPeerRelayProbeTarget(t, p, key, 704, "tok-s3", "bind-s3", "relayR", []link.Candidate{
			{Type: "srflx", Host: "127.0.0.1", Port: port},
		}, shortTimeout)[0]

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
	key := linktest.TestHostKey(t)
	port := linktest.StartFakeGeneveRelay(t, key, true, nil)
	bh, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = bh.Close() })

	targets := buildPeerRelayProbeTarget(t, p, key, 705, "tok-race", "bind-race", "relayR", []link.Candidate{
		// Blackhole finishes LAST (400ms), after the reachable candidate already
		// failed in pairing (~5ms).
		{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port},
		{Type: "srflx", Host: "127.0.0.1", Port: port},
	}, 400*time.Millisecond)

	_, _, err = p.raceCandidates(context.Background(), targets)
	if err == nil {
		t.Fatal("raceCandidates succeeded; want failure")
	}
	if got := err.Error(); !strings.HasPrefix(got, "via relayR: relay pairing: ") {
		t.Fatalf("raceCandidates err = %q; want deeper pairing refusal, not blackhole connect timeout", got)
	}
}
