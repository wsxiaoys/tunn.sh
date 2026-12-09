package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// ── a rung-3 stand-in node with 0-RTT ────────────────────────────────────────

// earlySim is a rung-3 stand-in for the real node's direct listener, mirroring
// node.startQUIC: it selects tunn-direct/3 from the ClientHello SNI, mints TLS
// session tickets with an EXPLICIT key (so a restarted instance with a
// different key rejects a resumed ticket), and — when allow0RTT is set —
// listens with ListenEarly + Allow0RTT exactly as the node now does.
type earlySim struct {
	port int
	pc   net.PacketConn
	tr   *quic.Transport
	ln   *quic.EarlyListener
	used chan bool

	once sync.Once
}

func startEarlySim(t *testing.T, key ed25519.PrivateKey, ticketKey [32]byte, allow0RTT bool, d time.Duration, backend func(net.Conn)) *earlySim {
	t.Helper()
	real, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	var pc net.PacketConn = real
	if d > 0 {
		pc = newDelayPC(real, d)
	}
	cert, err := selfSignedCert(key)
	if err != nil {
		t.Fatal(err)
	}
	v3 := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{proto.DirectALPN3}, MinVersion: tls.VersionTLS13}
	v3.SetSessionTicketKeys([][32]byte{ticketKey})
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.ListenEarly(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{proto.DirectALPN3},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if !hasALPN3(h.SupportedProtos) {
				return nil, errors.New("sim: unsupported ALPN")
			}
			tok, _, ok := proto.ParseDirectSNI(h.ServerName)
			if !ok || tok == "" {
				return nil, errors.New("sim: no punch token in SNI")
			}
			return v3, nil
		},
	}, &quic.Config{Allow0RTT: allow0RTT})
	if err != nil {
		t.Fatal(err)
	}
	s := &earlySim{port: real.LocalAddr().(*net.UDPAddr).Port, pc: pc, tr: tr, ln: ln, used: make(chan bool, 32)}
	t.Cleanup(func() { s.close() })
	go s.accept(backend)
	return s
}

func (s *earlySim) close() {
	s.once.Do(func() {
		_ = s.ln.Close()
		_ = s.tr.Close()
		_ = s.pc.Close()
	})
}

func (s *earlySim) accept(backend func(net.Conn)) {
	for {
		conn, err := s.ln.Accept(context.Background())
		if err != nil {
			return
		}
		go func(conn *quic.Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			st, err := conn.AcceptStream(ctx)
			if err != nil {
				return
			}
			// Used0RTT is only known once the handshake completes, and with
			// 0-RTT the stream arrives long before that: report it from a
			// separate goroutine so the backend can answer in 0.5-RTT, exactly
			// as the real node does (handleQUIC3 serves the stream at once).
			go func() {
				select {
				case <-conn.HandshakeComplete():
				case <-ctx.Done():
				}
				select {
				case s.used <- conn.ConnectionState().Used0RTT:
				default:
				}
			}()
			backend(&simStream{Stream: st, conn: conn})
		}(conn)
	}
}

// awaitUsed returns the Used0RTT verdict of the next served connection.
func (s *earlySim) awaitUsed(t *testing.T) bool {
	t.Helper()
	select {
	case u := <-s.used:
		return u
	case <-time.After(5 * time.Second):
		t.Fatal("sim served no connection")
		return false
	}
}

// earlyRunner builds a runner with a delayed client socket and an explicit,
// isolated ticket cache path (the documented test seam that re-enables the
// cache over a synthetic PacketConn).
func earlyRunner(t *testing.T, d time.Duration, cachePath string) *runner {
	t.Helper()
	real, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	var pc net.PacketConn = real
	if d > 0 {
		pc = newDelayPC(real, d)
	}
	r := &runner{cfg: Config{Log: io.Discard, TicketCachePath: cachePath}}
	r.pc = pc
	r.tr = &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = r.tr.Close()
		_ = pc.Close()
	})
	return r
}

func ctx5(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// waitTicket blocks until the ticket cache holds an entry (the NewSessionTicket
// arrives just after the handshake, asynchronously).
func waitTicket(t *testing.T, c *ticketCache) {
	t.Helper()
	eventually(t, 3*time.Second, "session ticket to be cached", func() bool {
		_, ok := c.Get("")
		return ok
	})
}

// echoTrip dials one candidate, echoes one line over the returned stream, and
// reports the wall time from dial start through the echo.
func echoTrip(t *testing.T, r *runner, cand proto.Candidate, token string, tlsx *tls.Config) (*winner, time.Duration, error) {
	t.Helper()
	t0 := time.Now()
	w, err := r.dialWinner(ctx5(t), cand, "direct", token, tlsx, nil, true)
	if err != nil {
		return nil, 0, err
	}
	setDeadline(t, w)
	if _, err := w.rw.Write([]byte("ping\n")); err != nil {
		return w, 0, err
	}
	buf := make([]byte, 16)
	n, err := w.rw.Read(buf)
	if err != nil {
		return w, 0, err
	}
	if string(buf[:n]) != "ping\n" {
		return w, 0, errors.New("unexpected echo " + string(buf[:n]))
	}
	return w, time.Since(t0), nil
}

// TestDirectQUIC0RTTSavesOneRTT proves the production direct dial resumes the
// node's TLS session and sends its first byte in 0-RTT: over a delayed link the
// second dial to the same node — with a fresh punch token, hence a fresh SNI —
// is reported used0RTT on the node and completes dial + first echo in about one
// RTT, where a 1-RTT connect plus echo costs two. Dropping the session cache
// (no resumption) or disabling Allow0RTT on the node fails it.
func TestDirectQUIC0RTTSavesOneRTT(t *testing.T) {
	t.Parallel()
	const d = 60 * time.Millisecond
	rtt := 2 * d
	bound := time.Duration(1.5 * float64(rtt))

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 1
	sim := startEarlySim(t, key, tk, true, d, echoBackend)

	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	r := earlyRunner(t, d, cachePath)
	cache := r.ticketCacheFor(pub)
	if cache == nil {
		t.Fatal("no ticket cache for a direct node")
	}
	cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}

	// First dial warms the cache: a 1-RTT handshake with no cached ticket.
	w1, warm, err := echoTrip(t, r, cand, "tok-warm", pinTLSDirectCached(pub, "tok-warm", 0, cache))
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	if u := sim.awaitUsed(t); u {
		t.Fatal("the first dial reported 0-RTT; the cache cannot have been warm")
	}
	if warm <= bound {
		t.Fatalf("1-RTT warm dial+echo = %v; want > 1.5×RTT (%v)", warm, bound)
	}
	waitTicket(t, cache)
	_ = w1.rw.Close()

	// Second dial: a NEW punch token (new SNI) resumes the cached session.
	w2, fast, err := echoTrip(t, r, cand, "tok-fresh", pinTLSDirectCached(pub, "tok-fresh", 0, cache))
	if err != nil {
		t.Fatalf("0-RTT dial: %v", err)
	}
	if u := sim.awaitUsed(t); !u {
		t.Fatal("the second dial did not use 0-RTT on the node")
	}
	if fast > bound {
		t.Fatalf("0-RTT dial+echo = %v; want < 1.5×RTT (%v)", fast, bound)
	}
	_ = w2.rw.Close()
	t.Logf("rtt=%v warm(1-RTT)=%v fast(0-RTT)=%v", rtt, warm, fast)
}

// TestDirect0RTTDefersRouteRTT: a 0-RTT dial returns before the handshake
// settles, so its elapsed time is not a latency sample. The winner is marked
// pending and the route's RTT is reported once the handshake finishes — a real
// measurement, never the instantaneous 0 that would otherwise reach the route
// display.
func TestDirect0RTTDefersRouteRTT(t *testing.T) {
	t.Parallel()
	const d = 60 * time.Millisecond
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 3
	sim := startEarlySim(t, key, tk, true, d, echoBackend)

	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	r := earlyRunner(t, d, cachePath)
	cache := r.ticketCacheFor(pub)
	cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}
	routes := make(chan Route, 8)
	r.cfg.OnRoute = func(rt Route) { routes <- rt }

	// Warm the ticket with a plain 1-RTT dial (no cached session yet).
	if _, _, err := echoTrip(t, r, cand, "tok-warm", pinTLSDirectCached(pub, "tok-warm", 0, cache)); err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	if u := sim.awaitUsed(t); u {
		t.Fatal("the warm dial reported 0-RTT")
	}
	waitTicket(t, cache)

	// Resume in 0-RTT: the winner must be marked pending, and the route report
	// must arrive late with the settled handshake time.
	w, _, err := echoTrip(t, r, cand, "tok-fresh", pinTLSDirectCached(pub, "tok-fresh", 0, cache))
	if err != nil {
		t.Fatalf("0-RTT dial: %v", err)
	}
	defer w.rw.Close()
	if u := sim.awaitUsed(t); !u {
		t.Fatal("the second dial did not use 0-RTT")
	}
	if !w.rttPending {
		t.Fatal("a 0-RTT winner was not marked pending: its RTT would be reported as ~0")
	}
	select {
	case rt := <-routes:
		if rt.RTT <= d {
			t.Fatalf("0-RTT route RTT = %v; want the settled handshake time (> %v)", rt.RTT, d)
		}
		t.Logf("0-RTT route reported rtt=%v (%s)", rt.RTT, rt.Kind)
	case <-time.After(5 * time.Second):
		t.Fatal("the 0-RTT dial never reported a route RTT")
	}
}

// TestDirectQUIC0RTTRejectedFallsBack proves a node that rotated its
// session-ticket key (a restart) is recovered transparently: the client offers
// its stale ticket with DialEarly, the node rejects the 0-RTT data, and the
// link still comes up with no error over the 1-RTT fallback.
func TestDirectQUIC0RTTRejectedFallsBack(t *testing.T) {
	t.Parallel()
	const d = 60 * time.Millisecond
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk1, tk2 [32]byte
	tk1[0] = 1
	tk2[0] = 2

	simA := startEarlySim(t, key, tk1, true, d, echoBackend)
	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	r := earlyRunner(t, d, cachePath)
	cache := r.ticketCacheFor(pub)

	w, _, err := echoTrip(t, r, proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: simA.port}, "tok-a", pinTLSDirectCached(pub, "tok-a", 0, cache))
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	_ = simA.awaitUsed(t)
	waitTicket(t, cache)
	_ = w.rw.Close()
	simA.close()

	// A restarted node: same host key, a different session-ticket key, so the
	// cached ticket cannot be decrypted and the 0-RTT attempt is rejected.
	simB := startEarlySim(t, key, tk2, true, d, echoBackend)
	w2, _, err := echoTrip(t, r, proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: simB.port}, "tok-b", pinTLSDirectCached(pub, "tok-b", 0, cache))
	if err != nil {
		t.Fatalf("dial after the node rotated its ticket key: %v", err)
	}
	if u := simB.awaitUsed(t); u {
		t.Fatal("the restarted node accepted 0-RTT with a stale ticket")
	}
	_ = w2.rw.Close()
}

// TestPingDialCandidateUses0RTT proves `tunn ping` shares the ticket cache with
// `tunn dial`: a second dig with a new punch token resumes in 0-RTT.
func TestPingDialCandidateUses0RTT(t *testing.T) {
	t.Parallel()
	const d = 60 * time.Millisecond
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 3
	sim := startEarlySim(t, key, tk, true, d, func(c net.Conn) { _ = diag.Serve(c) })

	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	pc := newDelayPC(mustLoopback(t), d)
	p := &pinger{cfg: PingConfig{Log: io.Discard, TicketCachePath: cachePath}, udpTransport: udpTransport{udpClosed: make(chan struct{}), stunCh: make(chan stun.Datagram, 8), pc: pc}}
	p.tr = &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = p.tr.Close()
		_ = pc.Close()
	})
	cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}

	live1, err := p.dialCandidate(ctx5(t), cand, "tok-1", p.directTLS(pub, "tok-1", proto.DirectFlagDiag), 5*time.Second, false, false)
	if err != nil {
		t.Fatalf("warm dig: %v", err)
	}
	// The diagnostic protocol is client-speaks-first: the ping is what makes
	// the node accept (and report) the stream, so send it before observing.
	if _, err := live1.c.Ping([]byte("warm")); err != nil {
		t.Fatalf("warm ping: %v", err)
	}
	if u := sim.awaitUsed(t); u {
		t.Fatal("the first dig reported 0-RTT")
	}
	waitTicket(t, p.ticketCacheFor(pub))
	live1.close()

	live2, err := p.dialCandidate(ctx5(t), cand, "tok-2", p.directTLS(pub, "tok-2", proto.DirectFlagDiag), 5*time.Second, true, false)
	if err != nil {
		t.Fatalf("0-RTT dig: %v", err)
	}
	defer live2.close()
	if _, err := live2.c.Ping([]byte("fast")); err != nil {
		t.Fatalf("0-RTT ping: %v", err)
	}
	if u := sim.awaitUsed(t); !u {
		t.Fatal("the second dig did not use 0-RTT")
	}
}

// TestUnverifiedCandidateWithCachedTicketDoesNotFalseWin0RTT guards against the
// classic 0-RTT + Happy-Eyeballs trap: DialEarly returns immediately before any
// server packet arrives, so calling DialEarly on an unreachable candidate (e.g.
// a remote node's private LAN IP in routeLAN or r.race) would falsely "connect"
// in <1ms and blackhole the session or stall ping orchestration. With
// allow0RTT=false, plain Dial still mints tickets on reachable legs while
// failing cleanly at timeout on unreachable ones even when a ticket is cached.
func TestUnverifiedCandidateWithCachedTicketDoesNotFalseWin0RTT(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 4
	sim := startEarlySim(t, key, tk, true, 0, func(c net.Conn) { _ = diag.Serve(c) })

	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	pc := mustLoopback(t)
	p := &pinger{cfg: PingConfig{Log: io.Discard, TicketCachePath: cachePath}, udpTransport: udpTransport{udpClosed: make(chan struct{}), stunCh: make(chan stun.Datagram, 8), pc: pc}}
	p.tr = &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = p.tr.Close()
		_ = pc.Close()
	})
	reachable := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}
	live1, err := p.dialCandidate(ctx5(t), reachable, "tok-warm", p.directTLS(pub, "tok-warm", proto.DirectFlagDiag), 5*time.Second, false, false)
	if err != nil {
		t.Fatalf("warm dialCandidate: %v", err)
	}
	if _, err := live1.c.Ping([]byte("warm")); err != nil {
		t.Fatalf("warm ping: %v", err)
	}
	waitTicket(t, p.ticketCacheFor(pub))
	live1.close()

	// Bind a UDP socket that never replies (simulates an unreachable LAN IP).
	sink, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	blackhole := proto.Candidate{Type: "host", Host: "127.0.0.1", Port: sink.LocalAddr().(*net.UDPAddr).Port}

	live2, err := p.dialCandidate(ctx5(t), blackhole, "tok-dead", p.directTLS(pub, "tok-dead", proto.DirectFlagDiag), 150*time.Millisecond, false, false)
	if err == nil {
		live2.close()
		t.Fatal("unverified dialCandidate unexpectedly succeeded against blackhole with cached ticket")
	}
}

// TestPingConsecutive0RTT proves that consecutive 0-RTT dials (runs #2, #3, #4)
// all resume in 0-RTT without alternating back to 1-RTT, even when an
// unreachable LAN candidate races alongside them on every run.
func TestPingConsecutive0RTT(t *testing.T) {
	t.Parallel()
	const d = 40 * time.Millisecond
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 5
	sim := startEarlySim(t, key, tk, true, d, func(c net.Conn) { _ = diag.Serve(c) })

	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	pc := newDelayPC(mustLoopback(t), d)
	p := &pinger{cfg: PingConfig{Log: io.Discard, TicketCachePath: cachePath}, udpTransport: udpTransport{udpClosed: make(chan struct{}), stunCh: make(chan stun.Datagram, 8), pc: pc}}
	p.tr = &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = p.tr.Close()
		_ = pc.Close()
	})
	cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}

	// Run 1: cold 1-RTT warms the ticket cache.
	live1, err := p.dialCandidate(ctx5(t), cand, "tok-1", p.directTLS(pub, "tok-1", proto.DirectFlagDiag), 5*time.Second, false, false)
	if err != nil {
		t.Fatalf("warm: %v", err)
	}
	if _, err := live1.c.Ping([]byte("1")); err != nil {
		t.Fatalf("warm ping: %v", err)
	}
	if sim.awaitUsed(t) {
		t.Fatal("warm run unexpectedly reported 0-RTT")
	}
	waitTicket(t, p.ticketCacheFor(pub))
	live1.close()

	// Unreachable LAN candidate (simulates routeLAN on a remote caller).
	sink, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	blackhole := proto.Candidate{Type: "host", Host: "127.0.0.1", Port: sink.LocalAddr().(*net.UDPAddr).Port}

	// Runs 2, 3, 4: every single one must use 0-RTT despite the racing blackhole.
	for i := 2; i <= 4; i++ {
		tok := "tok-" + string(rune('0'+i))
		live, err := p.dialCandidate(ctx5(t), cand, tok, p.directTLS(pub, tok, proto.DirectFlagDiag), 5*time.Second, true, false)
		if err != nil {
			t.Fatalf("dial %d: %v", i, err)
		}
		if _, err := live.c.Ping([]byte(tok)); err != nil {
			live.close()
			t.Fatalf("ping %d: %v", i, err)
		}
		if !sim.awaitUsed(t) {
			live.close()
			t.Fatalf("dial %d did NOT use 0-RTT", i)
		}
		live.close()
		_, _ = p.dialCandidate(ctx5(t), blackhole, "tok-lan", p.directTLS(pub, "tok-lan", proto.DirectFlagDiag), 80*time.Millisecond, false, false)
	}
}

// ── ticketCache unit tests ───────────────────────────────────────────────────

// recordingCache captures a genuine ClientSessionState from a real handshake so
// the cache unit tests exercise serialization with a real state.
type recordingCache struct {
	mu sync.Mutex
	cs *tls.ClientSessionState
}

func (c *recordingCache) Get(string) (*tls.ClientSessionState, bool) { return nil, false }
func (c *recordingCache) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		return
	}
	c.mu.Lock()
	c.cs = cs
	c.mu.Unlock()
}
func (c *recordingCache) get() *tls.ClientSessionState {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs
}

func captureSessionState(t *testing.T, key ed25519.PrivateKey, pub ed25519.PublicKey) *tls.ClientSessionState {
	t.Helper()
	var tk [32]byte
	tk[0] = 9
	sim := startEarlySim(t, key, tk, true, 0, echoBackend)
	pc := mustLoopback(t)
	tr := &quic.Transport{Conn: pc}
	defer func() { _ = tr.Close(); _ = pc.Close() }()

	rec := &recordingCache{}
	tlsx := pinTLSDirectCached(pub, "cap", 0, nil)
	tlsx.ClientSessionCache = rec
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim.port}, tlsx, quicConfig())
	if err != nil {
		t.Fatalf("capture dial: %v", err)
	}
	defer conn.CloseWithError(0, "")
	select {
	case <-conn.HandshakeComplete():
	case <-time.After(5 * time.Second):
		t.Fatal("capture handshake never completed")
	}
	var cs *tls.ClientSessionState
	eventually(t, 3*time.Second, "ClientSessionState capture", func() bool {
		cs = rec.get()
		return cs != nil
	})
	return cs
}

func TestTicketCacheRoundTripIgnoresSessionKey(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	cs := captureSessionState(t, key, pub)
	wantTicket, _, err := cs.ResumptionState()
	if err != nil {
		t.Fatalf("ResumptionState: %v", err)
	}

	path := filepath.Join(t.TempDir(), "ticket.json")
	c := &ticketCache{path: path, key: ticketCacheKey(pub)}
	c.Put("sni-a.tunn", cs)

	// The file is 0600 and holds this node's entry.
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Fatalf("cache perms = %o; want 600", perm)
	}

	// A Get with a DIFFERENT session key (the rotating punch-token SNI) still
	// hits: this is the whole point of keying by hostPub.
	got, ok := c.Get("sni-b.tunn")
	if !ok {
		t.Fatal("rotating SNI missed: the cache must ignore the session key")
	}
	gotTicket, state, err := got.ResumptionState()
	if err != nil || state == nil {
		t.Fatalf("round-trip ResumptionState: %v", err)
	}
	if string(gotTicket) != string(wantTicket) {
		t.Fatal("round-trip ticket differs from the stored one")
	}

	// A fresh cache object (a new process) reads it back.
	c2 := &ticketCache{path: path, key: ticketCacheKey(pub)}
	if _, ok := c2.Get("sni-c.tunn"); !ok {
		t.Fatal("cache miss after reload from disk")
	}

	// Another node's host-key fingerprint does not see it.
	other := testHostKey(t).Public().(ed25519.PublicKey)
	c3 := &ticketCache{path: path, key: ticketCacheKey(other)}
	if _, ok := c3.Get("sni-d.tunn"); ok {
		t.Fatal("a different node's fingerprint read this node's ticket")
	}
}

// TestTicketCachePutNilPreservesTicket verifies that Put(_, nil) does NOT wipe
// an existing on-disk ticket: crypto/tls calls Put(_, nil) optimistically when
// starting a TLS 1.3 resumption attempt, which would let a racing unreachable
// candidate or a short-lived 0-RTT ping evict the ticket for subsequent runs.
func TestTicketCachePutNilPreservesTicket(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	cs := captureSessionState(t, key, pub)
	path := filepath.Join(t.TempDir(), "ticket.json")
	c := &ticketCache{path: path, key: ticketCacheKey(pub)}
	c.Put("k", cs)
	if _, ok := c.Get("k"); !ok {
		t.Fatal("put/get round trip failed")
	}
	c.Put("k", nil)
	if _, ok := c.Get("k"); !ok {
		t.Fatal("Put(nil) must not evict the cached ticket")
	}
}

func TestTicketCacheCorruptFileDegrades(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ticket.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	c := &ticketCache{path: path, key: "k"}
	if _, ok := c.Get("x"); ok {
		t.Fatal("a corrupt file must degrade to a miss, not an error")
	}
	// A Put over the corrupt file must not panic and must leave a valid file.
	c.Put("x", nil)
}

func TestTicketCacheDisabled(t *testing.T) {
	pub := testHostKey(t).Public().(ed25519.PublicKey)
	pc := mustLoopback(t)
	defer pc.Close()
	dir := t.TempDir()
	r := &runner{cfg: Config{CacheDir: dir}, udpTransport: udpTransport{pc: pc}}

	got := r.ticketCacheFor(pub)
	if got == nil {
		t.Fatal("a production-style runner must enable the cache")
	}
	if want := filepath.Join(dir, "ticket.json"); got.path != want {
		t.Fatalf("cache path = %q; want %q", got.path, want)
	}

	// An injected socket disables it, unless a path is explicit.
	r.cfg.newSocket = func() (net.PacketConn, error) { return pc, nil }
	if r.ticketCacheFor(pub) != nil {
		t.Fatal("an injected socket must disable the cache")
	}
	r.cfg.newSocket = nil

	// A non-*net.UDPConn socket disables it too.
	r.pc = &fakePC{}
	if r.ticketCacheFor(pub) != nil {
		t.Fatal("a synthetic PacketConn must disable the cache")
	}

	// An explicit path re-enables it over any socket.
	r.cfg.TicketCachePath = filepath.Join(dir, "explicit.json")
	if r.ticketCacheFor(pub) == nil {
		t.Fatal("an explicit TicketCachePath must re-enable the cache")
	}

	// TUNN_0RTT=false disables 0-RTT entirely.
	t.Setenv("TUNN_0RTT", "0")
	if r.ticketCacheFor(pub) != nil {
		t.Fatal("TUNN_0RTT=0 must disable the cache")
	}
}

// fakePC is a net.PacketConn that is not a *net.UDPConn, standing in for a
// synthetic test transport.
type fakePC struct{ net.PacketConn }

// TestGuardEarly0RTTClosesBlackholedAndDisables0RTT reproduces the VPN/MTU
// blackhole case where small UDP PunchPing packets pass (so earlyDirectRace
// fires with a cached ticket) but QUIC handshake datagrams drop: DialEarly
// returns an unsettled 0-RTT winner immediately, and without a handshake guard
// the caller would hang until HandshakeTimeout/directPrefaceTimeout. With
// guardEarly0RTT, the dead link is closed at WanWindow and no0RTT is set so a
// subsequent earlyDirectRace (resume redial) uses 1-RTT instead of repeating
// the false win.
func TestGuardEarly0RTTClosesBlackholedAndDisables0RTT(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 9
	sim := startEarlySim(t, key, tk, true, 0, echoBackend)

	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	r := earlyRunner(t, 0, cachePath)
	r.cfg.WanWindow = 120 * time.Millisecond
	cache := r.ticketCacheFor(pub)

	// Warm the session-ticket cache against the live sim.
	wWarm, _, err := echoTrip(t, r, proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}, "tok-warm", pinTLSDirectCached(pub, "tok-warm", 0, cache))
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	_ = sim.awaitUsed(t)
	waitTicket(t, cache)
	_ = wWarm.rw.Close()
	sim.close()

	// Bind a silent UDP socket standing in for a QUIC-blackholed WAN peer.
	blackhole := mustLoopback(t)
	defer blackhole.Close()
	bhCand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: blackhole.LocalAddr().(*net.UDPAddr).Port}

	seen := make(chan net.Addr, 1)
	seen <- blackhole.LocalAddr()
	w := r.earlyDirectRace(ctx5(t), []proto.Candidate{bhCand}, pub, "tok-bh-1", seen)
	if w == nil || w.handshakeDone == nil {
		t.Fatalf("expected an unsettled 0-RTT winner from earlyDirectRace; got %+v", w)
	}

	start := time.Now()
	r.guardEarly0RTT(ctx5(t), w)

	// Writing + reading on the blackholed 0-RTT link must unblock when
	// guardEarly0RTT closes w.rw at WanWindow (120ms), not wait seconds.
	_, _ = w.rw.Write([]byte("hello"))
	buf := make([]byte, 16)
	_, rerr := w.rw.Read(buf)
	elapsed := time.Since(start)
	if rerr == nil {
		t.Fatal("Read on blackholed 0-RTT link succeeded; want close error")
	}
	if elapsed >= time.Second {
		t.Fatalf("blackholed 0-RTT link stayed open for %v; want close near WanWindow (%v)", elapsed, r.cfg.WanWindow)
	}
	if !r.no0RTT.Load() {
		t.Fatal("no0RTT was not set after 0-RTT handshake failed to settle")
	}

	// A subsequent earlyDirectRace (e.g. resume redial) must not false-win
	// 0-RTT now that no0RTT is set: it falls back to 1-RTT Dial and fails
	// cleanly when its short context expires.
	rctx, rcancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer rcancel()
	seen2 := make(chan net.Addr, 1)
	seen2 <- blackhole.LocalAddr()
	if w2 := r.earlyDirectRace(rctx, []proto.Candidate{bhCand}, pub, "tok-bh-2", seen2); w2 != nil {
		_ = w2.rw.Close()
		t.Fatal("second earlyDirectRace returned a false 0-RTT winner after no0RTT was set")
	}
}

// TestAwaitEarly0RTTFallsBackOnBlackholeAndPassesOnHealthy covers the
// non-resume path: awaitEarly0RTT confirms a healthy 0-RTT link quickly, and
// rejects a blackholed 0-RTT link at WanWindow (closing it, clearing chosen,
// and setting no0RTT) so run() falls straight through to race().
func TestAwaitEarly0RTTFallsBackOnBlackholeAndPassesOnHealthy(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 10
	sim := startEarlySim(t, key, tk, true, 0, echoBackend)

	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	r := earlyRunner(t, 0, cachePath)
	r.cfg.WanWindow = 120 * time.Millisecond
	cache := r.ticketCacheFor(pub)

	liveCand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}
	wWarm, _, err := echoTrip(t, r, liveCand, "tok-w", pinTLSDirectCached(pub, "tok-w", 0, cache))
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	_ = sim.awaitUsed(t)
	waitTicket(t, cache)
	_ = wWarm.rw.Close()

	// Healthy 0-RTT winner settles well within WanWindow.
	seen := make(chan net.Addr, 1)
	seen <- &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim.port}
	wOK := r.earlyDirectRace(ctx5(t), []proto.Candidate{liveCand}, pub, "tok-ok", seen)
	if wOK == nil {
		t.Fatal("expected healthy 0-RTT winner")
	}
	if !r.awaitEarly0RTT(ctx5(t), wOK) {
		t.Fatal("awaitEarly0RTT rejected a healthy 0-RTT winner")
	}
	if r.no0RTT.Load() {
		t.Fatal("no0RTT must stay false after a healthy 0-RTT settle")
	}
	_ = wOK.rw.Close()
	sim.close()

	// Blackholed 0-RTT winner fails within WanWindow, clears chosen, and sets no0RTT.
	blackhole := mustLoopback(t)
	defer blackhole.Close()
	bhCand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: blackhole.LocalAddr().(*net.UDPAddr).Port}
	seen2 := make(chan net.Addr, 1)
	seen2 <- blackhole.LocalAddr()
	wBH := r.earlyDirectRace(ctx5(t), []proto.Candidate{bhCand}, pub, "tok-bh", seen2)
	if wBH == nil {
		t.Fatal("expected unsettled 0-RTT winner against blackhole")
	}
	run := r.newRace()
	run.chosen.Store(wBH)
	start := time.Now()
	if r.awaitEarly0RTT(ctx5(t), wBH) {
		t.Fatal("awaitEarly0RTT accepted a blackholed 0-RTT winner")
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("awaitEarly0RTT waited %v; want ~WanWindow (%v)", elapsed, r.cfg.WanWindow)
	}
	if run.chosen.Load() != nil {
		t.Fatal("awaitEarly0RTT must clear chosen on fallback so race() can claim a winner")
	}
	if !r.no0RTT.Load() {
		t.Fatal("awaitEarly0RTT must set no0RTT on timeout")
	}
}

// TestEarlyDirectRace0RTTOnlyOnProvenPunchSource reproduces the remote-WAN +
// cached-LAN Happy-Eyeballs trap: peer cache carries unreachable private host
// candidates ahead of the live srflx candidate. When PunchPing arrives from the
// live srflx address with a cached TLS ticket, earlyDirectRace must only allow
// 0-RTT DialEarly on the proven srflx source so an unreachable host candidate
// cannot false-win at 0ms and cancel the live WAN dial.
func TestEarlyDirectRace0RTTOnlyOnProvenPunchSource(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 12
	sim := startEarlySim(t, key, tk, true, 0, echoBackend)
	defer sim.close()

	cachePath := filepath.Join(t.TempDir(), "ticket.json")
	r := earlyRunner(t, 0, cachePath)
	r.cfg.WanWindow = 300 * time.Millisecond
	cache := r.ticketCacheFor(pub)

	liveCand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}
	wWarm, _, err := echoTrip(t, r, liveCand, "tok-warm-mix", pinTLSDirectCached(pub, "tok-warm-mix", 0, cache))
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	_ = sim.awaitUsed(t)
	waitTicket(t, cache)
	_ = wWarm.rw.Close()

	// Three silent sockets standing in for unreachable remote LAN host IPs,
	// placed AHEAD of the live srflx candidate just as learnPeer builds cached.cands.
	var cands []proto.Candidate
	for i := 0; i < 3; i++ {
		bh := mustLoopback(t)
		defer bh.Close()
		cands = append(cands, proto.Candidate{Type: "host", Host: "127.0.0.1", Port: bh.LocalAddr().(*net.UDPAddr).Port})
	}
	cands = append(cands, liveCand)

	seen := make(chan net.Addr, 1)
	seen <- &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim.port}
	w := r.earlyDirectRace(ctx5(t), cands, pub, "tok-live-mix", seen)
	if w == nil {
		t.Fatal("earlyDirectRace returned nil; want live srflx 0-RTT winner")
	}
	defer w.rw.Close()
	if w.kind != "direct-wan" {
		t.Fatalf("winner kind = %q; want direct-wan", w.kind)
	}
	if !r.awaitEarly0RTT(ctx5(t), w) {
		t.Fatal("awaitEarly0RTT timed out: an unreachable host candidate false-won over the proven srflx source")
	}
	if r.no0RTT.Load() {
		t.Fatal("no0RTT was set despite a healthy proven srflx path")
	}
}
