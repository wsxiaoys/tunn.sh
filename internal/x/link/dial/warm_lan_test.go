package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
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
	defer p.Close()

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
