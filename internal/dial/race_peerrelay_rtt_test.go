package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
)

// TestDialPeerRelayWinnerReportsNoDialTimeRTT proves that a peer-relay
// first-dial winner does not report the elapsed QUIC handshake + relay-side
// pairing duration as winner.rtt: it leaves winner.rtt at 0 (matching the
// central relay) so the first published latency is the live session's 1-RTT
// sample.
func TestDialPeerRelayWinnerReportsNoDialTimeRTT(t *testing.T) {
	t.Parallel()
	const (
		d             = 15 * time.Millisecond
		slowHandshake = 300 * time.Millisecond
	)

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	sim := startSimV3(t, key, "tok-pr", true, d, 5*time.Second, echoBackend, nil)
	r := newProbeRunner(t, d)
	cand := proto.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.port}

	// Measure the harness's steady 1-RTT path latency before injecting the
	// slow handshake so both durations are verified distinct.
	dw, _ := probeOnce(t, r, cand, "direct", "tok-pr", pinTLSDirect(pub, "tok-pr", 0))
	steady := dw.rtt
	_ = dw.rw.Close()
	if steady <= 0 || slowHandshake < 5*steady {
		t.Fatalf("harness durations not separated: steady=%v, slowHandshake=%v (want steady > 0 and slowHandshake >= 5*steady)", steady, slowHandshake)
	}

	simAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim.port}
	r.dialFn = func(ctx context.Context, _ net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
		timer := time.NewTimer(slowHandshake)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return r.tr.Dial(ctx, simAddr, tlsCfg, qc)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w, err := r.dialPeerRelayWinner(ctx, cand, 100, "", pinTLSDirect(pub, "tok-pr", 0), nil, false)
	if err != nil {
		t.Fatalf("dialPeerRelayWinner: %v", err)
	}
	if w == nil {
		t.Fatal("dialPeerRelayWinner returned nil winner with nil error")
	}
	defer func() { _ = w.rw.Close() }()

	if w.rtt != 0 {
		t.Fatalf("peer-relay winner rtt = %v; want 0 (no 1-RTT sample at dial; harness handshake = %v, steady path RTT = %v)", w.rtt, slowHandshake, steady)
	}
}
