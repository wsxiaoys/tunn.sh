package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
)

// warmTicketTestTimeout gives contract tests headroom under -race contention
// without relaxing production WarmLANTimeout.
const warmTicketTestTimeout = 2 * time.Second

func newTestProber(t *testing.T, cache link.CacheStore) *Prober {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	p := NewProber(ProberConfig{
		Cache:     cache,
		NewSocket: func() (net.PacketConn, error) { return pc, nil },
	})
	if err := p.Init(context.Background()); err != nil {
		_ = pc.Close()
		t.Fatalf("Prober.Init: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func newWarmedCache(t *testing.T, sim *warmSim, key ed25519.PrivateKey, pub ed25519.PublicKey) *memCacheStore {
	t.Helper()
	cache := newMemCacheStore()
	warmTicketCache(t, sim, key, pub, cache)
	return cache
}

func assertEcho(t *testing.T, rw io.ReadWriter, msg string) {
	t.Helper()
	if _, err := rw.Write([]byte(msg)); err != nil {
		t.Fatalf("write %q: %v", msg, err)
	}
	buf := make([]byte, len(msg)+16)
	n, err := rw.Read(buf)
	if err != nil {
		t.Fatalf("read echo for %q: %v", msg, err)
	}
	if string(buf[:n]) != msg {
		t.Fatalf("echo = %q; want %q", string(buf[:n]), msg)
	}
}

// TestWarmTicket0RTTHitBothSurfaces covers contract (a): 0-RTT resumed warm hit
// on both (*Prober).Dial (TicketOnly: true) and runner.ticketDirectRace.
func TestWarmTicket0RTTHitBothSurfaces(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 41
	sim := startWarmSim(t, key, tk, echoBackend)

	cache1 := newWarmedCache(t, sim, key, pub)
	cache2 := newWarmedCache(t, sim, key, pub)

	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.port}
	hostKeyLine := authKeyLine(t, key)

	// Surface 1: (*Prober).Dial with TicketOnly: true.
	p := newTestProber(t, cache1)
	conn, err := p.Dial(
		ctx5(t),
		ProbeTarget{
			Candidate:  cand,
			HostKey:    hostKeyLine,
			Flags:      link.DirectFlagDiag,
			Timeout:    warmTicketTestTimeout,
			Allow0RTT:  true,
			TicketOnly: true,
		},
		func(c ProbeConn) error {
			assertEcho(t, c, "probe-warm\n")
			return nil
		},
	)
	if err != nil {
		t.Fatalf("Prober.Dial TicketOnly: %v", err)
	}
	qp, ok := conn.(*quicPipe)
	if !ok {
		_ = conn.Close()
		t.Fatalf("Prober.Dial returned %T; want *quicPipe", conn)
	}
	if qp.early != nil {
		_ = conn.Close()
		t.Fatal("Prober.Dial warm hit attached earlyLink; want early == nil")
	}
	if !qp.handshakeComplete() {
		_ = conn.Close()
		t.Fatal("Prober.Dial warm hit did not complete handshake")
	}
	st := qp.activeConn().ConnectionState()
	if !st.TLS.DidResume || !st.Used0RTT {
		_ = conn.Close()
		t.Fatalf("Prober.Dial state DidResume=%v Used0RTT=%v; want both true", st.TLS.DidResume, st.Used0RTT)
	}
	_ = conn.Close()

	// Surface 2: runner.ticketDirectRace.
	r := earlyRunner(t, 0, cache2)
	tc := r.ticketCacheFor(pub)
	w := r.ticketDirectRace(ctx5(t), []link.Candidate{cand}, pub, 0, tc)
	if w == nil {
		t.Fatal("runner.ticketDirectRace returned nil; want warm hit")
	}
	defer w.rw.Close()
	assertEcho(t, w.rw, "dial-warm\n")
	qp2, ok := w.rw.(*quicPipe)
	if !ok {
		t.Fatalf("ticketDirectRace returned %T; want *quicPipe", w.rw)
	}
	if qp2.early != nil {
		t.Fatal("ticketDirectRace warm hit attached earlyLink; want early == nil")
	}
	st2 := qp2.activeConn().ConnectionState()
	if !st2.TLS.DidResume || !st2.Used0RTT {
		t.Fatalf("ticketDirectRace state DidResume=%v Used0RTT=%v; want both true", st2.TLS.DidResume, st2.Used0RTT)
	}
}

// TestWarmTicketRotatedKeyMissBothSurfaces covers contract (b): rotated ticket
// key (warmSim.rotate) produces a clean warm miss error on both (*Prober).Dial
// (TicketOnly: true) and runner.ticketDirectRace, never returning a non-resumed
// 1-RTT connection.
func TestWarmTicketRotatedKeyMissBothSurfaces(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk1, tk2 [32]byte
	tk1[0] = 42
	tk2[0] = 43
	sim := startWarmSim(t, key, tk1, echoBackend)

	// Warm separate caches before rotating the ticket key so any post-handshake
	// NewSessionTicket delivered during Surface 1's non-resumed 1-RTT handshake
	// cannot pollute Surface 2's cache.
	cache1 := newWarmedCache(t, sim, key, pub)
	cache2 := newWarmedCache(t, sim, key, pub)

	// Rotate the node's session-ticket key so the cached ticket cannot resume.
	sim.rotate(tk2)

	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.port}
	hostKeyLine := authKeyLine(t, key)

	// Surface 1: (*Prober).Dial with TicketOnly: true and verify == nil so the
	// DidResume gate itself must reject the non-resumed connection.
	p := newTestProber(t, cache1)
	conn, err := p.Dial(
		ctx5(t),
		ProbeTarget{
			Candidate:  cand,
			HostKey:    hostKeyLine,
			Flags:      link.DirectFlagDiag,
			Timeout:    warmTicketTestTimeout,
			Allow0RTT:  true,
			TicketOnly: true,
		},
		nil,
	)
	if err == nil {
		_ = conn.Close()
		t.Fatal("Prober.Dial TicketOnly succeeded on rotated ticket key; want warm miss error")
	}
	if !errors.Is(err, errWarmNoResume) {
		t.Fatalf("Prober.Dial error = %v; want errWarmNoResume", err)
	}
	if phase, _ := raceErrorRank(err); phase != phaseConnect {
		t.Fatalf("Prober.Dial error phase = %v; want phaseConnect", phase)
	}

	// Surface 2: runner.ticketDirectRace.
	r := earlyRunner(t, 0, cache2)
	tc := r.ticketCacheFor(pub)
	if w := r.ticketDirectRace(ctx5(t), []link.Candidate{cand}, pub, 0, tc); w != nil {
		_ = w.rw.Close()
		t.Fatal("runner.ticketDirectRace returned a winner on rotated ticket key; want nil warm miss")
	}
}

// TestWarmTicketClientDidResumeGateBothSurfaces independently pins the
// client-side DidResume gate against a permissive node that would otherwise
// serve a non-resumed ticket-only 1-RTT connection.
func TestWarmTicketClientDidResumeGateBothSurfaces(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk1, tk2 [32]byte
	tk1[0] = 47
	tk2[0] = 48
	sim := startWarmSimConfig(t, key, tk1, warmSimConfig{
		allow0RTT:            true,
		allowUnresumedTicket: true,
	}, echoBackend)

	// Warm separate caches before rotating the ticket key so any post-handshake
	// NewSessionTicket delivered during Surface 1's non-resumed 1-RTT handshake
	// cannot pollute Surface 2's cache.
	cache1 := newWarmedCache(t, sim, key, pub)
	cache2 := newWarmedCache(t, sim, key, pub)
	sim.rotate(tk2)

	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.port}
	hostKeyLine := authKeyLine(t, key)

	// Surface 1: (*Prober).Dial with TicketOnly must reject the non-resumed
	// 1-RTT connection client-side with errWarmNoResume.
	p := newTestProber(t, cache1)
	conn, err := p.Dial(
		ctx5(t),
		ProbeTarget{
			Candidate:  cand,
			HostKey:    hostKeyLine,
			Flags:      link.DirectFlagDiag,
			Timeout:    warmTicketTestTimeout,
			Allow0RTT:  true,
			TicketOnly: true,
		},
		nil,
	)
	if err == nil {
		_ = conn.Close()
		t.Fatal("Prober.Dial TicketOnly succeeded on non-resumed 1-RTT connection; want errWarmNoResume")
	}
	if !errors.Is(err, errWarmNoResume) {
		t.Fatalf("Prober.Dial error = %v; want errWarmNoResume", err)
	}

	// Surface 2: runner.ticketDirectRace must return nil (never a non-resumed
	// 1-RTT winner) even when the server allows unresumed ticket-only sessions.
	r := earlyRunner(t, 0, cache2)
	tc := r.ticketCacheFor(pub)
	if w := r.ticketDirectRace(ctx5(t), []link.Candidate{cand}, pub, 0, tc); w != nil {
		_ = w.rw.Close()
		t.Fatal("runner.ticketDirectRace returned a non-resumed 1-RTT winner; want nil")
	}
}

// TestWarmTicket0RTTRejectedRecovers1RTTBothSurfaces covers contract (c): when
// the node accepts TLS session resumption (DidResume == true) but rejects 0-RTT
// early data (Allow0RTT == false), the client sees quic.Err0RTTRejected and
// recovers via NextConnection onto the resumed 1-RTT connection as a warm hit
// on both surfaces, without attaching earlyLink.
func TestWarmTicket0RTTRejectedRecovers1RTTBothSurfaces(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 44

	// Mint 0-RTT-capable tickets from a listener with Allow0RTT: true into
	// separate stores so post-handshake non-0RTT tickets from simReject cannot
	// leak across the sanity check and the two surfaces.
	simWarm := startWarmSimOpts(t, key, tk, true, echoBackend)
	cacheCheck := newWarmedCache(t, simWarm, key, pub)
	cache1 := newWarmedCache(t, simWarm, key, pub)
	cache2 := newWarmedCache(t, simWarm, key, pub)

	// Target listener shares key + ticket key (so TLS resumption succeeds with
	// DidResume == true) but disables Allow0RTT (so 0-RTT early data is
	// rejected with quic.Err0RTTRejected).
	simReject := startWarmSimOpts(t, key, tk, false, echoBackend)
	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: simReject.port}
	hostKeyLine := authKeyLine(t, key)

	// Sanity check: confirm a raw DialEarly + OpenStreamSync against simReject
	// actually observes DidResume == true and quic.Err0RTTRejected.
	{
		rCheck := earlyRunner(t, 0, cacheCheck)
		tcCheck := rCheck.ticketCacheFor(pub)
		addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: simReject.port}
		qc, err := rCheck.udpTransport.dialQUIC(ctx5(t), addr, pinTLSTicketCached(pub, 0, tcCheck), quicConfig(), true)
		if err != nil {
			t.Fatalf("sanity DialEarly: %v", err)
		}
		<-qc.HandshakeComplete()
		if !qc.ConnectionState().TLS.DidResume {
			_ = qc.CloseWithError(0, "")
			t.Fatal("sanity check: expected DidResume == true against simReject")
		}
		if _, err := qc.OpenStreamSync(ctx5(t)); !errors.Is(err, quic.Err0RTTRejected) {
			_ = qc.CloseWithError(0, "")
			t.Fatalf("sanity check: OpenStreamSync err = %v; want quic.Err0RTTRejected", err)
		}
		_ = qc.CloseWithError(0, "")
	}

	// Surface 1: (*Prober).Dial with TicketOnly: true recovers via NextConnection.
	p := newTestProber(t, cache1)
	conn, err := p.Dial(
		ctx5(t),
		ProbeTarget{
			Candidate:  cand,
			HostKey:    hostKeyLine,
			Flags:      link.DirectFlagDiag,
			Timeout:    warmTicketTestTimeout,
			Allow0RTT:  true,
			TicketOnly: true,
		},
		func(c ProbeConn) error {
			assertEcho(t, c, "probe-1rtt\n")
			return nil
		},
	)
	if err != nil {
		t.Fatalf("Prober.Dial TicketOnly on 0-RTT-rejected resumed session: %v", err)
	}
	qp := conn.(*quicPipe)
	if qp.early != nil {
		_ = conn.Close()
		t.Fatal("Prober.Dial 1-RTT warm recovery attached earlyLink; want early == nil")
	}
	st := qp.activeConn().ConnectionState()
	if !st.TLS.DidResume || st.Used0RTT {
		_ = conn.Close()
		t.Fatalf("Prober.Dial state DidResume=%v Used0RTT=%v; want DidResume=true Used0RTT=false", st.TLS.DidResume, st.Used0RTT)
	}
	_ = conn.Close()

	// Surface 2: runner.ticketDirectRace recovers via NextConnection.
	r := earlyRunner(t, 0, cache2)
	tc := r.ticketCacheFor(pub)
	w := r.ticketDirectRace(ctx5(t), []link.Candidate{cand}, pub, 0, tc)
	if w == nil {
		t.Fatal("runner.ticketDirectRace returned nil on 0-RTT-rejected resumed session; want 1-RTT warm hit")
	}
	defer w.rw.Close()
	assertEcho(t, w.rw, "dial-1rtt\n")
	qp2 := w.rw.(*quicPipe)
	if qp2.early != nil {
		t.Fatal("ticketDirectRace 1-RTT warm recovery attached earlyLink; want early == nil")
	}
	st2 := qp2.activeConn().ConnectionState()
	if !st2.TLS.DidResume || st2.Used0RTT {
		t.Fatalf("ticketDirectRace state DidResume=%v Used0RTT=%v; want DidResume=true Used0RTT=false", st2.TLS.DidResume, st2.Used0RTT)
	}
}

// TestWarmTicketRaceClosesLosers covers contract (d): racing multiple warm
// candidates cancels and closes all losing QUIC connections with no leaks.
func TestWarmTicketRaceClosesLosers(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 45

	// Cap both HandshakeIdleTimeout and AcceptStream's timeout below the 3s
	// eventually window: when a losing goroutine is canceled inside quic-go's
	// Transport.DialEarly/doDial, quic-go destroys the client connection without
	// sending a wire CONNECTION_CLOSE. If canceled before handshake completion,
	// the losing EarlyListener holds the half-open connection until
	// handshakeIdleTimeout (1s); if canceled after the server already completed
	// the handshake (ctx chosen over HandshakeComplete), handshakeIdleTimeout no
	// longer fires and the sim holds active until acceptStreamTimeout (1500ms).
	// A genuinely leaked loser with an established connection and an open stream
	// stays active past the window, so the leak check remains real.
	simCfg := warmSimConfig{
		allow0RTT:            true,
		handshakeIdleTimeout: time.Second,
		acceptStreamTimeout:  1500 * time.Millisecond,
	}
	sims := []*warmSim{
		startWarmSimConfig(t, key, tk, simCfg, echoBackend),
		startWarmSimConfig(t, key, tk, simCfg, echoBackend),
		startWarmSimConfig(t, key, tk, simCfg, echoBackend),
	}
	cache := newMemCacheStore()
	warmTicketCache(t, sims[0], key, pub, cache)

	// Wait for the warmup connection to finish closing before counting.
	eventually(t, 3*time.Second, "warmup connection closed", func() bool {
		return sims[0].active.Load() == 0
	})

	silent, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()

	cands := []link.Candidate{
		{Type: "host", Host: "127.0.0.1", Port: silent.LocalAddr().(*net.UDPAddr).Port},
		{Type: "host", Host: "127.0.0.1", Port: sims[0].port},
		{Type: "host", Host: "127.0.0.1", Port: sims[1].port},
		{Type: "host", Host: "127.0.0.1", Port: sims[2].port},
	}

	r := earlyRunner(t, 0, cache)
	tc := r.ticketCacheFor(pub)
	w := r.ticketDirectRace(ctx5(t), cands, pub, 0, tc)
	if w == nil {
		t.Fatal("ticketDirectRace returned nil; want winner")
	}
	assertEcho(t, w.rw, "race-win\n")

	totalActive := func() int32 {
		var n int32
		for _, s := range sims {
			n += s.active.Load()
		}
		return n
	}

	// Every losing connection must be closed, leaving only the single winner.
	eventually(t, 3*time.Second, "losing QUIC connections closed (only winner active)", func() bool {
		return totalActive() == 1
	})

	// Closing the winner must drop active connections to 0.
	_ = w.rw.Close()
	eventually(t, 3*time.Second, "winner QUIC connection closed", func() bool {
		return totalActive() == 0
	})
}

// TestWarmTicketProbePhaseAttribution verifies that Prober.Dial preserves
// BetterProbeError phase attribution for TicketOnly dials: a failure during
// warmTicketDial is phaseConnect, while a failure during verify after handshake
// completion is phaseDiag.
func TestWarmTicketProbePhaseAttribution(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 46
	sim := startWarmSim(t, key, tk, echoBackend)

	cache := newMemCacheStore()
	warmTicketCache(t, sim, key, pub, cache)

	p := newTestProber(t, cache)
	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.port}
	hostKeyLine := authKeyLine(t, key)

	diagBoom := errors.New("diag boom")
	_, diagErr := p.Dial(
		ctx5(t),
		ProbeTarget{
			Candidate:  cand,
			HostKey:    hostKeyLine,
			Flags:      link.DirectFlagDiag,
			Timeout:    warmTicketTestTimeout,
			Allow0RTT:  true,
			TicketOnly: true,
		},
		func(ProbeConn) error { return diagBoom },
	)
	if !errors.Is(diagErr, diagBoom) {
		t.Fatalf("diagErr = %v; want %v", diagErr, diagBoom)
	}
	if phase, _ := raceErrorRank(diagErr); phase != phaseDiag {
		t.Fatalf("diagErr phase = %v; want phaseDiag", phase)
	}
}
