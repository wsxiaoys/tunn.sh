package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/testing/natlab"
)

// ── a rung-3 node stand-in with TLS session tickets (warm LAN) ───────────────

// warmSim is a rung-3 stand-in for the real node's direct listener that mirrors
// startQUIC's ticket-only behavior: it mints TLS session tickets with an
// EXPLICIT key, selects tunn-direct/3 for either a token SNI (a fresh punch) or
// a ticket-only SNI (a warm resume), and serves a ticket-only connection ONLY
// when the handshake resumed (TLS.DidResume). A rotated key (rotate) makes a
// previously valid ticket stop resuming.
type warmSim struct {
	port                 int
	pc                   net.PacketConn
	tr                   *quic.Transport
	ln                   *quic.EarlyListener
	v3                   *tls.Config
	allowUnresumedTicket bool
	acceptStreamTimeout  time.Duration
	active               atomic.Int32
	tokenConns           atomic.Int32
	ticketConns          atomic.Int32

	once sync.Once
}

type warmSimConfig struct {
	pc                   net.PacketConn
	allow0RTT            bool
	allowUnresumedTicket bool
	handshakeIdleTimeout time.Duration
	acceptStreamTimeout  time.Duration
}

func startWarmSim(t *testing.T, key ed25519.PrivateKey, ticketKey [32]byte, backend func(net.Conn)) *warmSim {
	t.Helper()
	return startWarmSimConfig(t, key, ticketKey, warmSimConfig{allow0RTT: true}, backend)
}

func startWarmSimOpts(t *testing.T, key ed25519.PrivateKey, ticketKey [32]byte, allow0RTT bool, backend func(net.Conn)) *warmSim {
	t.Helper()
	return startWarmSimConfig(t, key, ticketKey, warmSimConfig{allow0RTT: allow0RTT}, backend)
}

func startWarmSimConfig(t *testing.T, key ed25519.PrivateKey, ticketKey [32]byte, cfg warmSimConfig, backend func(net.Conn)) *warmSim {
	t.Helper()
	real := cfg.pc
	if real == nil {
		real = mustLoopback(t)
	}
	cert, err := selfSignedCert(key)
	if err != nil {
		t.Fatal(err)
	}
	v3 := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{link.DirectALPN3}, MinVersion: tls.VersionTLS13}
	v3.SetSessionTicketKeys([][32]byte{ticketKey})
	tr := &quic.Transport{Conn: real}
	ln, err := tr.ListenEarly(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{link.DirectALPN3},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if !hasALPN3(h.SupportedProtos) {
				return nil, errors.New("warm sim: unsupported ALPN")
			}
			if tok, _, ok := link.ParseDirectSNI(h.ServerName); ok && tok != "" {
				return v3, nil
			}
			if _, ok := link.ParseDirectTicketSNI(h.ServerName); ok {
				return v3, nil
			}
			return nil, errors.New("warm sim: no token or ticket in SNI")
		},
	}, &quic.Config{
		Allow0RTT:            cfg.allow0RTT,
		HandshakeIdleTimeout: cfg.handshakeIdleTimeout,
	})
	if err != nil {
		t.Fatal(err)
	}
	acceptStreamTimeout := cfg.acceptStreamTimeout
	if acceptStreamTimeout <= 0 {
		acceptStreamTimeout = 5 * time.Second
	}
	s := &warmSim{
		port:                 real.LocalAddr().(*net.UDPAddr).Port,
		pc:                   real,
		tr:                   tr,
		ln:                   ln,
		v3:                   v3,
		allowUnresumedTicket: cfg.allowUnresumedTicket,
		acceptStreamTimeout:  acceptStreamTimeout,
	}
	t.Cleanup(func() { s.close() })
	go s.accept(backend)
	return s
}

func (s *warmSim) close() {
	s.once.Do(func() {
		_ = s.ln.Close()
		_ = s.tr.Close()
		_ = s.pc.Close()
	})
}

// rotate installs a fresh session-ticket key, invalidating every ticket minted
// before it (mirrors the real node's rotateTicketKey on a key revocation).
func (s *warmSim) rotate(key [32]byte) { s.v3.SetSessionTicketKeys([][32]byte{key}) }

func (s *warmSim) accept(backend func(net.Conn)) {
	for {
		conn, err := s.ln.Accept(context.Background())
		if err != nil {
			return
		}
		s.active.Add(1)
		go func(conn *quic.Conn) {
			<-conn.Context().Done()
			s.active.Add(-1)
		}(conn)
		go func(conn *quic.Conn) {
			state := conn.ConnectionState()
			if _, _, ok := link.ParseDirectSNI(state.TLS.ServerName); ok {
				s.tokenConns.Add(1)
			} else if _, ok := link.ParseDirectTicketSNI(state.TLS.ServerName); !ok || (!state.TLS.DidResume && !s.allowUnresumedTicket) {
				// A ticket-only name with no resumed session: refuse, as the
				// real node does.
				_ = conn.CloseWithError(0x1, "no punch token or resumed session")
				return
			} else {
				s.ticketConns.Add(1)
			}
			ctx, cancel := context.WithTimeout(context.Background(), s.acceptStreamTimeout)
			defer cancel()
			st, err := conn.AcceptStream(ctx)
			if err != nil {
				_ = conn.CloseWithError(0x1, "")
				return
			}
			// Do not close the connection here: the backend half-closes the
			// stream when it is done, exactly like the existing node sim, so an
			// in-flight echo is never cut off by a CONNECTION_CLOSE.
			backend(&simStream{Stream: st, Conn: conn})
		}(conn)
	}
}

// ── early-punch cold start without a srflx (stun-timeout) ────────────────────

// TestDialLANEarlyPunchWithoutSrflx proves the cold-start LAN early punch works
// when the caller has no srflx (a stun-timeout / symmetric-NAT caller): the
// cached host candidate is dialed the instant the node's direct PunchPing
// arrives, beating the relay's PunchResp. Before the change the early punch was
// gated on srflx != nil, so such a caller always paid the full PunchResp RTT.
func TestDialLANEarlyPunchWithoutSrflx(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	// Bind the caller's socket ourselves so the synthetic direct PunchPing can be
	// aimed at it: with srflx == nil the caller's candidates are its real
	// interfaces, which a loopback node sim cannot reach.
	var callerAddr atomic.Pointer[net.UDPAddr]
	respGate := make(chan struct{})
	defer close(respGate)
	tr := newRunnerWakeTransport(&runnerWakeTransport{
		hostKey:         node.HostKeyLine,
		cands:           []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		nodeTr:          node.Sim.Tr,
		respGate:        respGate,
		respGateTimeout: 5 * time.Second,
		wake: func() []*net.UDPAddr {
			if a := callerAddr.Load(); a != nil {
				return []*net.UDPAddr{a}
			}
			return nil
		},
	})
	cache := newMemCacheStore()
	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		HostKey:    node.HostKeyLine,
	})

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache) // StunPrimary "off" → no srflx
	cfg.newSocket = func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		callerAddr.Store(pc.LocalAddr().(*net.UDPAddr))
		return pc, nil
	}
	if err := runDialSplice(ctx, cfg, strings.NewReader("lan\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "lan\n" {
		t.Fatalf("echo = %q; want %q (the cached host candidate)", out.String(), "lan\n")
	}
	if tr.respReturned.Load() {
		t.Fatal("the relay PunchResp returned before Run finished; the srflx-less LAN early punch did not beat it")
	}
}

// ── warm (ticket-only) LAN start ─────────────────────────────────────────────

// countPunchTransport counts StartPunch calls, so a warm LAN hit can assert the
// relay was never touched.
type countPunchTransport struct {
	*runnerWakeTransport
	starts atomic.Int32
	// startedAt, when non-nil, receives the wall time of each StartPunch call so
	// a test can bound how long the warm head start delayed the relay punch.
	startedAt chan time.Time
}

func (c *countPunchTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	c.starts.Add(1)
	if c.startedAt != nil {
		select {
		case c.startedAt <- time.Now():
		default:
		}
	}
	return c.runnerWakeTransport.StartPunch(ctx)
}

// warmTicketCache warms ticketPath with a real session ticket from sim, using a
// token-authorized rung-3 dial through the shared host-key-bound cache.
func warmTicketCache(t *testing.T, sim *warmSim, key ed25519.PrivateKey, pub ed25519.PublicKey, store link.CacheStore) {
	t.Helper()
	r := earlyRunner(t, 0, store)
	cache := r.ticketCacheFor(pub)
	if cache == nil {
		t.Fatal("no ticket cache for the warm runner")
	}
	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.port}
	w, _, err := echoTrip(t, r, cand, "tok-warm", pinTLSDirectCached(pub, "tok-warm", 0, cache))
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	_ = w.rw.Close()
	waitTicket(t, r.ticketCacheFor(pub))
}

// TestDialWarmLANZeroPunch proves the warm LAN start: with peers.json (host
// candidates) and ticket.json (a cached TLS session ticket) warm, `tunn dial`
// establishes the session ticket-only in 0-RTT with ZERO StartPunch calls — the
// relay is never touched.
func TestDialWarmLANZeroPunch(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 7
	sim := startWarmSim(t, key, tk, echoBackend)

	cache := newMemCacheStore()
	warmTicketCache(t, sim, key, pub, cache)

	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.port}},
		HostKey:    authKeyLine(t, key),
	})

	tr := &countPunchTransport{runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
		hostKey: authKeyLine(t, key),
		cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.port}},
		nodeTr:  sim.tr,
	})}
	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache)
	// dialConfigFor's 50ms HeadStart is for the post-learn race; the warm LAN
	// head start must keep its 150ms default so a slow 0-RTT handshake on a
	// loaded runner does not fall through to StartPunch.
	cfg.HeadStart = 0
	if err := runDialSplice(ctx, cfg, strings.NewReader("warm\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "warm\n" {
		t.Fatalf("warm echo = %q; want %q", out.String(), "warm\n")
	}
	if n := tr.starts.Load(); n != 0 {
		t.Fatalf("StartPunch called %d time(s) on a warm LAN hit; want 0 (the relay must not be touched)", n)
	}
}

// TestDialWarmLANFallsBackOnRotatedTicket proves the warm miss is seamless: when
// the node rotated its session-ticket key (so the cached ticket no longer
// resumes), the warm dial fails fast and the dial falls through to the cold
// start (a relay punch), still establishing the session.
func TestDialWarmLANFallsBackOnRotatedTicket(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 8
	sim := startWarmSim(t, key, tk, echoBackend)

	cache := newMemCacheStore()
	warmTicketCache(t, sim, key, pub, cache)

	// Rotate the ticket key: the cached ticket no longer resumes.
	var tk2 [32]byte
	tk2[0] = 9
	sim.rotate(tk2)

	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.port}},
		HostKey:    authKeyLine(t, key),
	})

	tr := &countPunchTransport{runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
		hostKey: authKeyLine(t, key),
		cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.port}},
		nodeTr:  sim.tr,
	})}
	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache)
	if err := runDialSplice(ctx, cfg, strings.NewReader("fallback\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "fallback\n" {
		t.Fatalf("fallback echo = %q; want %q", out.String(), "fallback\n")
	}
	if n := tr.starts.Load(); n == 0 {
		t.Fatal("StartPunch was never called: a rotated ticket must fall through to the cold start, not win")
	}
}

// TestDialWarmLANOffLanNoStall proves the warm head start is bounded: when the
// caller holds a cached host candidate that is now unreachable (off-LAN) and a
// warm ticket, learnPeer must not stall for lanDialTimeout before the cold start
// — StartPunch has to fire within the short warmHeadStart window, and the dial
// still establishes the session on the fresh candidates the relay returns.
func TestDialWarmLANOffLanNoStall(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 11
	sim := startWarmSim(t, key, tk, echoBackend)

	cache := newMemCacheStore()
	warmTicketCache(t, sim, key, pub, cache)

	// A cached host candidate pointing at a silent local UDP socket (bound but
	// never replying): the warm ticket-only dial sends its Initial and hangs
	// until the context ends, so the head start must expire into the relay punch
	// instead of blocking for lanDialTimeout.
	silent, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	silentPort := silent.LocalAddr().(*net.UDPAddr).Port
	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: silentPort}},
		HostKey:    authKeyLine(t, key),
	})

	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey: authKeyLine(t, key),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.port}},
			nodeTr:  sim.tr,
		}),
		startedAt: make(chan time.Time, 4),
	}
	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache)
	// Keep the 150ms warmHeadStart default (not dialConfigFor's 50ms race head
	// start): this test bounds the pre-punch warm head start at warmHeadStart.
	cfg.HeadStart = 0
	begin := time.Now()
	if err := runDialSplice(ctx, cfg, strings.NewReader("offlan\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "offlan\n" {
		t.Fatalf("echo = %q; want %q (the fresh PunchResp candidate)", out.String(), "offlan\n")
	}
	select {
	case first := <-tr.startedAt:
		// The old code waited the full lanDialTimeout (1s) here; the fix caps the
		// pre-punch warm head start at warmHeadStart (150ms). Allow generous
		// slack for a loaded CI box while still failing loudly on a 1s stall.
		if d := first.Sub(begin); d > 700*time.Millisecond {
			t.Fatalf("cold start began %s after the dial: the warm head start stalled the relay punch", d)
		}
	default:
		t.Fatal("StartPunch was never called: the off-LAN warm miss did not fall through to the cold start")
	}
}

// TestPingWarmLANBlackholeRespectsTimeout guards against dialCandidate
// overriding warmLanTimeout (300ms) with prefaceTimeout (5s) when allow0RTT is
// true: DialEarly returns immediately before any packet arrives from a silent
// candidate, so the warmup diag.Ping must stay bounded by timeout.
func TestPingWarmLANBlackholeRespectsTimeout(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 29
	sim := startWarmSim(t, key, tk, echoBackend)

	cache := newMemCacheStore()
	warmTicketCache(t, sim, key, pub, cache)

	silent, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	silentPort := silent.LocalAddr().(*net.UDPAddr).Port

	p := newTestProber(t, cache)

	hostKeyLine := authKeyLine(t, key)
	if !p.HasCachedTicket(hostKeyLine) {
		t.Fatal("expected cached ticket")
	}
	begin := time.Now()
	_, err = p.Dial(
		context.Background(),
		ProbeTarget{
			Candidate:  link.Candidate{Type: "host", Host: "127.0.0.1", Port: silentPort},
			HostKey:    hostKeyLine,
			Flags:      link.DirectFlagDiag,
			Timeout:    WarmLANTimeout,
			Allow0RTT:  true,
			TicketOnly: true,
		},
		func(c ProbeConn) error {
			// Mirror ping's warmup diag.Ping: a silent peer never answers.
			var b [1]byte
			_, err := c.Read(b[:])
			return err
		},
	)
	if err == nil {
		t.Fatal("expected error dialing silent UDP socket")
	}
	if d := time.Since(begin); d > 1500*time.Millisecond {
		t.Fatalf("Prober.Dial took %s (want ~%s, not prefaceTimeout 5s)", d, warmLanTimeout)
	}
}

// warmTicketTestTimeout gives contract tests headroom under -race contention
// without relaxing production WarmLANTimeout.
const warmTicketTestTimeout = 2 * time.Second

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

func dialProberTicketOnly(t *testing.T, cache link.CacheStore, cand link.Candidate, hostKeyLine string, verify func(ProbeConn) error) (ProbeConn, error) {
	t.Helper()
	p := newTestProber(t, cache)
	return p.Dial(
		ctx5(t),
		ProbeTarget{
			Candidate:  cand,
			HostKey:    hostKeyLine,
			Flags:      link.DirectFlagDiag,
			Timeout:    warmTicketTestTimeout,
			Allow0RTT:  true,
			TicketOnly: true,
		},
		verify,
	)
}

func assertWarmQUICState(t *testing.T, surface string, rw any, want0RTT bool) {
	t.Helper()
	qp, ok := rw.(*quicPipe)
	if !ok {
		t.Fatalf("%s returned %T; want *quicPipe", surface, rw)
	}
	if qp.early != nil {
		t.Fatalf("%s attached earlyLink; want early == nil", surface)
	}
	if !qp.handshakeComplete() {
		t.Fatalf("%s did not complete handshake", surface)
	}
	st := qp.activeConn().ConnectionState()
	if !st.TLS.DidResume || st.Used0RTT != want0RTT {
		t.Fatalf("%s state DidResume=%v Used0RTT=%v; want DidResume=true Used0RTT=%v", surface, st.TLS.DidResume, st.Used0RTT, want0RTT)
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
	cache1, cache2 := newWarmedCache(t, sim, key, pub), newWarmedCache(t, sim, key, pub)
	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.port}

	conn, err := dialProberTicketOnly(t, cache1, cand, authKeyLine(t, key), func(c ProbeConn) error {
		assertEcho(t, c, "probe-warm\n")
		return nil
	})
	if err != nil {
		t.Fatalf("Prober.Dial TicketOnly: %v", err)
	}
	defer conn.Close()
	assertWarmQUICState(t, "Prober.Dial", conn, true)

	r := earlyRunner(t, 0, cache2)
	w := r.ticketDirectRace(ctx5(t), []link.Candidate{cand}, pub, 0, r.ticketCacheFor(pub))
	if w == nil {
		t.Fatal("runner.ticketDirectRace returned nil; want warm hit")
	}
	defer w.rw.Close()
	assertEcho(t, w.rw, "dial-warm\n")
	assertWarmQUICState(t, "ticketDirectRace", w.rw, true)
}

// TestWarmTicketRotatedKeyAndDidResumeGateBothSurfaces covers contract (b)
// (rotated ticket key miss on both strict and permissive nodes) verifying both
// surfaces reject non-resumed 1-RTT connections with errWarmNoResume / nil.
func TestWarmTicketRotatedKeyAndDidResumeGateBothSurfaces(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                 string
		tk1, tk2             byte
		allowUnresumedTicket bool
		checkPhase           bool
	}{
		{"rotated_key_strict_node", 42, 43, false, true},
		{"client_did_resume_gate_permissive_node", 47, 48, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			pub := key.Public().(ed25519.PublicKey)
			var tk1, tk2 [32]byte
			tk1[0], tk2[0] = tc.tk1, tc.tk2
			sim := startWarmSimConfig(t, key, tk1, warmSimConfig{
				allow0RTT:            true,
				allowUnresumedTicket: tc.allowUnresumedTicket,
			}, echoBackend)
			cache1, cache2 := newWarmedCache(t, sim, key, pub), newWarmedCache(t, sim, key, pub)
			sim.rotate(tk2)
			cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: sim.port}

			conn, err := dialProberTicketOnly(t, cache1, cand, authKeyLine(t, key), nil)
			if err == nil {
				_ = conn.Close()
				t.Fatal("Prober.Dial TicketOnly succeeded on rotated/unresumed session; want errWarmNoResume")
			}
			if !errors.Is(err, errWarmNoResume) {
				t.Fatalf("Prober.Dial error = %v; want errWarmNoResume", err)
			}
			if tc.checkPhase {
				if phase, _ := raceErrorRank(err); phase != phaseConnect {
					t.Fatalf("Prober.Dial error phase = %v; want phaseConnect", phase)
				}
			}

			r := earlyRunner(t, 0, cache2)
			if w := r.ticketDirectRace(ctx5(t), []link.Candidate{cand}, pub, 0, r.ticketCacheFor(pub)); w != nil {
				_ = w.rw.Close()
				t.Fatal("runner.ticketDirectRace returned a non-resumed winner; want nil")
			}
		})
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

	simWarm := startWarmSimOpts(t, key, tk, true, echoBackend)
	cacheCheck, cache1, cache2 := newWarmedCache(t, simWarm, key, pub), newWarmedCache(t, simWarm, key, pub), newWarmedCache(t, simWarm, key, pub)
	simReject := startWarmSimOpts(t, key, tk, false, echoBackend)
	cand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: simReject.port}

	// Sanity check: confirm raw DialEarly + OpenStreamSync observes DidResume + Err0RTTRejected.
	rCheck := earlyRunner(t, 0, cacheCheck)
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: simReject.port}
	qc, err := rCheck.udpTransport.dialQUIC(ctx5(t), addr, pinTLSTicketCached(pub, 0, rCheck.ticketCacheFor(pub)), quicConfig(), true)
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

	conn, err := dialProberTicketOnly(t, cache1, cand, authKeyLine(t, key), func(c ProbeConn) error {
		assertEcho(t, c, "probe-1rtt\n")
		return nil
	})
	if err != nil {
		t.Fatalf("Prober.Dial TicketOnly on 0-RTT-rejected resumed session: %v", err)
	}
	defer conn.Close()
	assertWarmQUICState(t, "Prober.Dial", conn, false)

	r := earlyRunner(t, 0, cache2)
	w := r.ticketDirectRace(ctx5(t), []link.Candidate{cand}, pub, 0, r.ticketCacheFor(pub))
	if w == nil {
		t.Fatal("runner.ticketDirectRace returned nil on 0-RTT-rejected resumed session; want 1-RTT warm hit")
	}
	defer w.rw.Close()
	assertEcho(t, w.rw, "dial-1rtt\n")
	assertWarmQUICState(t, "ticketDirectRace", w.rw, false)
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

// warmTicketCacheAt populates store with a real TLS session ticket from a
// warmSim reachable at cand over ep (a natlab endpoint).
func warmTicketCacheAt(t *testing.T, ep *natlab.Endpoint, cand link.Candidate, pub ed25519.PublicKey, store link.CacheStore) {
	t.Helper()
	r := &runner{
		cfg: Config{
			Log:   io.Discard,
			Cache: store,
		},
		udpTransport: udpTransport{
			bundle: newTransportBundle(&quic.Transport{Conn: ep}, nil),
		},
	}
	defer r.shutdownUDP()

	cache := r.ticketCacheFor(pub)
	if cache == nil {
		t.Fatal("no ticket cache for warm runner")
	}
	w, _, err := echoTrip(t, r, cand, "tok-warm-wan", pinTLSDirectCached(pub, "tok-warm-wan", 0, cache))
	if err != nil {
		t.Fatalf("warm WAN dial: %v", err)
	}
	waitTicket(t, cache)
	_ = w.rw.Close()
}

type warmWANFixture struct {
	callerEP *natlab.Endpoint
	nodeEP   *natlab.Endpoint
	sim      *warmSim
	key      ed25519.PrivateKey
	nodeCand link.Candidate
	cache    *memCacheStore
}

func newWarmWANFixture(t *testing.T, seed int64, callerKind, nodeKind natlab.NATKind, lat time.Duration, tkByte byte, pinholeWarm bool) *warmWANFixture {
	t.Helper()
	w := natlab.New(seed)
	callerEP := w.Add("caller", callerKind)
	nodeEP := w.Add("node", nodeKind)
	warmEP := w.Add("warm-pub", natlab.Public)
	t.Cleanup(func() { _ = callerEP.Close(); _ = nodeEP.Close(); _ = warmEP.Close() })
	if lat > 0 {
		callerEP.SetImpairment(natlab.Impairment{Latency: lat})
		nodeEP.SetImpairment(natlab.Impairment{Latency: lat})
	}
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = tkByte
	sim := startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)
	if pinholeWarm {
		_, _ = nodeEP.WriteTo([]byte("pinhole"), net.UDPAddrFromAddrPort(warmEP.PublicAddr()))
	}
	nodeCand := candOf("host", nodeEP.PublicAddr())
	cache := newMemCacheStore()
	warmTicketCacheAt(t, warmEP, nodeCand, pub, cache)
	sim.tokenConns.Store(0)
	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{nodeCand},
		HostKey:    authKeyLine(t, key),
	})
	return &warmWANFixture{callerEP: callerEP, nodeEP: nodeEP, sim: sim, key: key, nodeCand: nodeCand, cache: cache}
}

// TestDialWarmWANHit verifies that a cached public-unicast WAN candidate +
// warmed TLS session ticket wins in parallel with StartPunch without waiting
// for the relay PunchResp or consuming a punch token, and reports route kind
// "direct-wan".
func TestDialWarmWANHit(t *testing.T) {
	t.Parallel()
	f := newWarmWANFixture(t, 301, natlab.Cone, natlab.Public, 10*time.Millisecond, 61, false)
	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey: authKeyLine(t, f.key), cands: []link.Candidate{f.nodeCand}, nodeTr: f.sim.tr, respDelay: 1500 * time.Millisecond,
		}),
		startedAt: make(chan time.Time, 4),
	}
	var (
		mu    sync.Mutex
		route link.Route
		out   strings.Builder
	)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", f.cache)
	cfg.HeadStart = 3 * time.Second
	cfg.newSocket = func() (net.PacketConn, error) { return f.callerEP, nil }
	cfg.OnRoute = func(rt link.Route) { mu.Lock(); route = rt; mu.Unlock() }

	begin := time.Now()
	if err := runDialSplice(ctx, cfg, strings.NewReader("warm-wan\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "warm-wan\n" || tr.respReturned.Load() || f.sim.ticketConns.Load() != 1 || f.sim.tokenConns.Load() != 0 {
		t.Fatalf("warm WAN mismatch: out=%q respReturned=%v ticket=%d token=%d",
			out.String(), tr.respReturned.Load(), f.sim.ticketConns.Load(), f.sim.tokenConns.Load())
	}
	mu.Lock()
	gotRoute := route
	mu.Unlock()
	if gotRoute.Kind != "direct-wan" {
		t.Fatalf("route.Kind = %q; want direct-wan", gotRoute.Kind)
	}
	select {
	case first := <-tr.startedAt:
		if d := first.Sub(begin); d >= time.Second {
			t.Fatalf("StartPunch delayed by %s; WAN warm must not take HeadStart (%s)", d, cfg.HeadStart)
		}
	default:
		t.Fatal("StartPunch was not started in parallel with WAN warm")
	}
}

// TestDialWarmWANRestrictedConeFallback verifies that when a cached WAN
// candidate sits behind a Restricted Cone NAT, StartPunch fires immediately
// with no warmHeadStart stall and the cold punch connects.
func TestDialWarmWANRestrictedConeFallback(t *testing.T) {
	t.Parallel()
	f := newWarmWANFixture(t, 302, natlab.Cone, natlab.Cone, 10*time.Millisecond, 62, true)
	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey: authKeyLine(t, f.key), cands: []link.Candidate{f.nodeCand}, nodeTr: f.sim.tr,
			wakeDelay: 250 * time.Millisecond,
			wake:      func() []*net.UDPAddr { return []*net.UDPAddr{net.UDPAddrFromAddrPort(f.callerEP.PublicAddr())} },
		}),
		startedAt: make(chan time.Time, 4),
	}
	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", f.cache)
	cfg.HeadStart = 3 * time.Second
	cfg.newSocket = func() (net.PacketConn, error) { return f.callerEP, nil }

	begin := time.Now()
	if err := runDialSplice(ctx, cfg, strings.NewReader("restricted-cone\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "restricted-cone\n" || f.sim.ticketConns.Load() != 0 || f.sim.tokenConns.Load() == 0 {
		t.Fatalf("restricted-cone mismatch: out=%q ticket=%d token=%d", out.String(), f.sim.ticketConns.Load(), f.sim.tokenConns.Load())
	}
	select {
	case first := <-tr.startedAt:
		if d := first.Sub(begin); d >= time.Second {
			t.Fatalf("StartPunch delayed by %s; Restricted Cone WAN warm must not wait HeadStart", d)
		}
	default:
		t.Fatal("StartPunch was never called")
	}
}

// TestDialWarmWANRotatedTicketFallback verifies that when the peer rotated its
// session-ticket key, the warm WAN dial misses cleanly and the cold punch connects.
func TestDialWarmWANRotatedTicketFallback(t *testing.T) {
	t.Parallel()
	f := newWarmWANFixture(t, 303, natlab.Public, natlab.Public, 0, 63, false)
	var tk2 [32]byte
	tk2[0] = 64
	f.sim.rotate(tk2)
	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey: authKeyLine(t, f.key), cands: []link.Candidate{f.nodeCand}, nodeTr: f.sim.tr,
			wake: func() []*net.UDPAddr { return []*net.UDPAddr{net.UDPAddrFromAddrPort(f.callerEP.PublicAddr())} },
		}),
	}
	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", f.cache)
	cfg.newSocket = func() (net.PacketConn, error) { return f.callerEP, nil }
	if err := runDialSplice(ctx, cfg, strings.NewReader("rotated-wan\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "rotated-wan\n" || tr.starts.Load() == 0 || f.sim.ticketConns.Load() != 0 || f.sim.tokenConns.Load() == 0 {
		t.Fatalf("rotated-wan mismatch: out=%q starts=%d ticket=%d token=%d", out.String(), tr.starts.Load(), f.sim.ticketConns.Load(), f.sim.tokenConns.Load())
	}
}

// TestDialWarmWAN0RTTRejectedRecovers1RTT verifies that when the peer resumes
// the TLS session (DidResume == true) but rejects 0-RTT early data, the warm
// WAN race recovers onto the resumed 1-RTT connection as a warm hit with route
// kind "direct-wan".
func TestDialWarmWAN0RTTRejectedRecovers1RTT(t *testing.T) {
	t.Parallel()
	w := natlab.New(304)
	callerEP := w.Add("caller-pub", natlab.Public)
	nodeWarmEP := w.Add("node-warm", natlab.Public)
	nodeRejectEP := w.Add("node-reject", natlab.Public)
	warmEP := w.Add("warm-pub", natlab.Public)
	defer callerEP.Close()
	defer nodeWarmEP.Close()
	defer nodeRejectEP.Close()
	defer warmEP.Close()

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 65
	_ = startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeWarmEP, allow0RTT: true}, echoBackend)
	simReject := startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeRejectEP, allow0RTT: false}, echoBackend)

	cache := newMemCacheStore()
	warmTicketCacheAt(t, warmEP, candOf("host", nodeWarmEP.PublicAddr()), pub, cache)

	rejectCand := candOf("host", nodeRejectEP.PublicAddr())
	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{rejectCand},
		HostKey:    authKeyLine(t, key),
	})

	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey:   authKeyLine(t, key),
			cands:     []link.Candidate{rejectCand},
			nodeTr:    simReject.tr,
			respDelay: 1500 * time.Millisecond,
		}),
	}

	var (
		mu    sync.Mutex
		route link.Route
		out   strings.Builder
	)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache)
	cfg.newSocket = func() (net.PacketConn, error) { return callerEP, nil }
	cfg.OnRoute = func(rt link.Route) {
		mu.Lock()
		route = rt
		mu.Unlock()
	}

	if err := runDialSplice(ctx, cfg, strings.NewReader("1rtt-wan\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "1rtt-wan\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "1rtt-wan\n")
	}
	if tr.respReturned.Load() {
		t.Fatal("relay PunchResp returned before Dial finished; 1-RTT resumed warm WAN did not beat the relay punch")
	}
	if got := simReject.ticketConns.Load(); got != 1 {
		t.Fatalf("ticketConns = %d; want 1", got)
	}
	if got := simReject.tokenConns.Load(); got != 0 {
		t.Fatalf("tokenConns = %d; want 0", got)
	}
	mu.Lock()
	gotRoute := route
	mu.Unlock()
	if gotRoute.Kind != "direct-wan" {
		t.Fatalf("route.Kind = %q; want %q", gotRoute.Kind, "direct-wan")
	}
}

// gateReadPacketConn wraps a net.PacketConn and holds delivered inbound packets
// until gate closes, while honoring Close, ctx cancellation, and Set(Read)Deadline.
type gateReadPacketConn struct {
	net.PacketConn
	gate      <-chan struct{}
	ctx       context.Context
	mu        sync.Mutex
	deadline  time.Time
	ddl       chan struct{}
	closed    chan struct{}
	closeOnce sync.Once
}

func newGateReadPacketConn(ctx context.Context, pc net.PacketConn, gate <-chan struct{}) *gateReadPacketConn {
	return &gateReadPacketConn{
		PacketConn: pc,
		gate:       gate,
		ctx:        ctx,
		ddl:        make(chan struct{}),
		closed:     make(chan struct{}),
	}
}

func (g *gateReadPacketConn) updateDeadline(t time.Time) {
	g.mu.Lock()
	g.deadline = t
	close(g.ddl)
	g.ddl = make(chan struct{})
	g.mu.Unlock()
}

func (g *gateReadPacketConn) SetReadDeadline(t time.Time) error {
	err := g.PacketConn.SetReadDeadline(t)
	g.updateDeadline(t)
	return err
}

func (g *gateReadPacketConn) SetDeadline(t time.Time) error {
	err := g.PacketConn.SetDeadline(t)
	g.updateDeadline(t)
	return err
}

func (g *gateReadPacketConn) Close() error {
	g.closeOnce.Do(func() { close(g.closed) })
	return g.PacketConn.Close()
}

func (g *gateReadPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := g.PacketConn.ReadFrom(p)
	if err != nil {
		return n, addr, err
	}
	for {
		g.mu.Lock()
		dl := g.deadline
		ddl := g.ddl
		g.mu.Unlock()
		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(d)
			timeout = timer.C
		}
		select {
		case <-g.gate:
			if timer != nil {
				timer.Stop()
			}
			return n, addr, nil
		case <-g.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-g.ctx.Done():
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, g.ctx.Err()
		case <-ddl:
			if timer != nil {
				timer.Stop()
			}
		case <-timeout:
			return 0, nil, os.ErrDeadlineExceeded
		}
	}
}

// TestFastRedialWarmWANNoHeadStart verifies that detached-resume fastRedial
// with only WAN cached candidates warms WAN without delaying the central-relay
// dial: when WAN answers faster it wins as "direct-wan", and when WAN is
// silently dropped the central relay wins immediately with no warmHeadStart
// stall.
func TestFastRedialWarmWANNoHeadStart(t *testing.T) {
	t.Parallel()

	t.Run("warm_wan_wins_alongside_slow_relay", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(305)
		nodeEP := w.Add("node-pub", natlab.Public)
		warmEP := w.Add("warm-pub", natlab.Public)
		defer nodeEP.Close()
		defer warmEP.Close()
		nodeEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})

		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		var tk [32]byte
		tk[0] = 66
		sim := startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)

		nodeCand := candOf("host", nodeEP.PublicAddr())
		cache := newMemCacheStore()
		warmTicketCacheAt(t, warmEP, nodeCand, pub, cache)
		sim.tokenConns.Store(0)

		relayStarted := make(chan time.Time, 1)
		relayEntered := make(chan struct{})
		var relayOnce sync.Once
		tr := &stubRelayTransport{
			DialRelayFn: func(ctx context.Context) (duplex, error) {
				select {
				case relayStarted <- time.Now():
				default:
				}
				relayOnce.Do(func() { close(relayEntered) })
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		// Hold the warm WAN response until DialRelayFn has entered so a fast
		// warm handshake (or slow netiface.List before spawning dialCentralRelay)
		// cannot cancel relayCtx before DialRelayFn records relayStarted. If a
		// regression mistakenly waits HeadStart before starting the relay,
		// relayEntered stays closed past lanDialTimeout and the test fails.
		newSock := func() (net.PacketConn, error) {
			ep := w.Add("caller-pub", natlab.Public)
			ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
			gp := newGateReadPacketConn(ctx, ep, relayEntered)
			t.Cleanup(func() { _ = gp.Close() })
			return gp, nil
		}
		r := &runner{
			cfg: Config{
				Target:    "warm-wan-redial",
				Log:       io.Discard,
				HeadStart: 3 * time.Second,
				Cache:     cache,
				newSocket: newSock,
			},
			udpTransport: udpTransport{newSocket: newSock},
			transport:    tr,
			upgradeKick:  make(chan struct{}, 1),
			resumeMode:   true,
			lastPeer: peer{
				hostPub: pub,
				resume:  true,
				cands:   []link.Candidate{nodeCand},
			},
		}
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		begin := time.Now()
		conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
		if err != nil {
			t.Fatalf("redialWithReason: %v", err)
		}
		defer conn.Close()

		select {
		case at := <-relayStarted:
			if d := at.Sub(begin); d >= time.Second {
				t.Fatalf("central relay dial delayed by %s; WAN warm must not wait HeadStart (%s)", d, r.cfg.HeadStart)
			}
		case <-time.After(time.Second):
			t.Fatal("central relay dial was not started in parallel with WAN warm")
		}
		if kind := r.currentRouteKind(); kind != "direct-wan" {
			t.Fatalf("currentRouteKind = %q; want %q", kind, "direct-wan")
		}
		// 0-RTT DialEarly returns on the client before the 10ms one-way packet
		// reaches the server accept loop, so wait briefly for server accounting.
		dl := time.NewTimer(2 * time.Second)
		tick := time.NewTicker(5 * time.Millisecond)
		for sim.ticketConns.Load() != 1 {
			select {
			case <-tick.C:
			case <-dl.C:
				tick.Stop()
				dl.Stop()
				t.Fatalf("ticketConns = %d; want 1", sim.ticketConns.Load())
			}
		}
		tick.Stop()
		dl.Stop()
		if got := sim.tokenConns.Load(); got != 0 {
			t.Fatalf("tokenConns = %d; want 0", got)
		}
	})

	t.Run("dropped_wan_does_not_delay_fast_relay", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(306)
		nodeEP := w.Add("node-cone", natlab.Cone)
		warmEP := w.Add("warm-pub", natlab.Public)
		defer nodeEP.Close()
		defer warmEP.Close()

		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		var tk [32]byte
		tk[0] = 67
		_ = startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)

		// Mint a ticket via warmEP only so callerEP's warm Initial is silently
		// dropped by nodeEP's Restricted Cone NAT.
		_, _ = nodeEP.WriteTo([]byte("pinhole"), net.UDPAddrFromAddrPort(warmEP.PublicAddr()))
		nodeCand := candOf("host", nodeEP.PublicAddr())
		cache := newMemCacheStore()
		warmTicketCacheAt(t, warmEP, nodeCand, pub, cache)

		relayStarted := make(chan time.Time, 1)
		tr := &stubRelayTransport{
			DialRelayFn: func(ctx context.Context) (duplex, error) {
				select {
				case relayStarted <- time.Now():
				default:
				}
				c1, c2 := net.Pipe()
				t.Cleanup(func() { _ = c2.Close() })
				return pipeDuplex{c1}, nil
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		newSock := func() (net.PacketConn, error) {
			ep := w.Add("caller-cone", natlab.Cone)
			t.Cleanup(func() { _ = ep.Close() })
			return ep, nil
		}
		r := &runner{
			cfg: Config{
				Target:    "warm-wan-redial-drop",
				Log:       io.Discard,
				HeadStart: 3 * time.Second,
				Cache:     cache,
				newSocket: newSock,
			},
			udpTransport: udpTransport{newSocket: newSock},
			transport:    tr,
			upgradeKick:  make(chan struct{}, 1),
			resumeMode:   true,
			lastPeer: peer{
				hostPub: pub,
				resume:  true,
				cands:   []link.Candidate{nodeCand},
			},
		}
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		begin := time.Now()
		conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
		if err != nil {
			t.Fatalf("redialWithReason: %v", err)
		}
		defer conn.Close()

		select {
		case at := <-relayStarted:
			// Keep this clearly under the 1s lanDialTimeout bound on the warm
			// race, so a stalled head-start regression misses by a wide margin.
			if d := at.Sub(begin); d >= 500*time.Millisecond {
				t.Fatalf("central relay dial delayed by %s; WAN warm must not wait HeadStart (%s)", d, r.cfg.HeadStart)
			}
		default:
			t.Fatal("central relay dial was never started")
		}
		if kind := r.currentRouteKind(); kind != "relay" {
			t.Fatalf("currentRouteKind = %q; want %q", kind, "relay")
		}
	})
}

// TestDialWarmWANExcludesIPv4Srflx verifies that IPv4 srflx (WANPunch)
// candidates are never included in the pre-STUN warm race.
func TestDialWarmWANExcludesIPv4Srflx(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 68
	sim := startWarmSim(t, key, tk, echoBackend)

	cache := newMemCacheStore()
	warmTicketCache(t, sim, key, pub, cache)
	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 44333}},
		HostKey:    authKeyLine(t, key),
	})

	r := earlyRunner(t, 0, cache)
	warm := r.startWarmLAN(context.Background(), r.peerCache(), peerCacheKey("relay", "gpu.tunn"))
	if warm.cancel != nil {
		defer warm.cancel()
	}
	if warm.ch != nil {
		t.Fatalf("expected no warm start for IPv4 srflx-only cache entry, got cands=%+v", warm.peer.cands)
	}
}
