package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// ── rung-3 (tunn-direct/3) caller path ──────────────────────────────────────

// simV3 is a rung-3-capable stand-in for the real node's direct listener: it
// selects tunn-direct/3 from the ClientHello SNI (mirroring node.startQUIC,
// including the same token validation) and serves the first stream with no
// preface, dispatching DirectFlagDiag to a diagnostic handler. With enableV3
// false it accepts only tunn-direct/2, standing in for an older node.
type simV3 struct {
	port int
	pc   net.PacketConn
	tr   *quic.Transport
	ln   *quic.Listener
	once func()
	// acceptTimeout bounds how long an accepted connection may take to open its
	// first stream before the sim closes it: the real node's handleQUIC3 waits
	// only its directPrefaceTimeout for the first stream and then hangs up, so a
	// rung-3 session that stays silent (its stream open is local) is torn down.
	acceptTimeout time.Duration
}

func hasALPN3(protos []string) bool {
	for _, p := range protos {
		if p == proto.DirectALPN3 {
			return true
		}
	}
	return false
}

// startSimV3 starts the stand-in node over a socket that delays each outgoing
// datagram by d (so a test link has RTT ≈ 2*d when the caller is wrapped too).
// acceptTimeout is how long the sim waits for a connection's first stream
// before closing it, mirroring the real node's directPrefaceTimeout.
func startSimV3(t *testing.T, key ed25519.PrivateKey, token string, enableV3 bool, d, acceptTimeout time.Duration, backend, diagBackend func(net.Conn)) *simV3 {
	t.Helper()
	real, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	pc := newDelayPC(real, d)
	cert, err := selfSignedCert(key)
	if err != nil {
		t.Fatal(err)
	}
	v2 := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{proto.DirectALPN}, MinVersion: tls.VersionTLS13}
	v3 := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{proto.DirectALPN3}, MinVersion: tls.VersionTLS13}
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{proto.DirectALPN},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if !enableV3 || !hasALPN3(h.SupportedProtos) {
				return v2, nil
			}
			tok, _, ok := proto.ParseDirectSNI(h.ServerName)
			if !ok || (token != "" && tok != token) {
				return nil, errors.New("sim: bad token")
			}
			return v3, nil
		},
	}, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	s := &simV3{port: real.LocalAddr().(*net.UDPAddr).Port, pc: pc, tr: tr, ln: ln, acceptTimeout: acceptTimeout}
	var once bool
	s.once = func() {
		if once {
			return
		}
		once = true
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	}
	t.Cleanup(s.once)
	go s.accept(token, backend, diagBackend)
	return s
}

func (s *simV3) accept(token string, backend, diagBackend func(net.Conn)) {
	for {
		conn, err := s.ln.Accept(context.Background())
		if err != nil {
			return
		}
		go func(conn *quic.Conn) {
			// Mirror the node: the connection is torn down when the handler
			// returns, so a connection that never opens its first stream within
			// acceptTimeout is closed with application error 0.
			defer func() { _ = conn.CloseWithError(0, "") }()
			ctx, cancel := context.WithTimeout(context.Background(), s.acceptTimeout)
			defer cancel()
			st, err := conn.AcceptStream(ctx)
			if err != nil {
				return
			}
			ss := &simStream{Stream: st, conn: conn}
			if conn.ConnectionState().TLS.NegotiatedProtocol == proto.DirectALPN3 {
				_, flags, _ := proto.ParseDirectSNI(conn.ConnectionState().TLS.ServerName)
				if flags&proto.DirectFlagDiag != 0 && diagBackend != nil {
					diagBackend(ss)
					return
				}
				backend(ss)
				return
			}
			tok, flags, err := proto.ReadDirectHello(st)
			if err != nil || (token != "" && tok != token) {
				return
			}
			if err := proto.WriteDirectAck(st, flags); err != nil {
				return
			}
			if flags&proto.DirectFlagDiag != 0 && diagBackend != nil {
				diagBackend(ss)
				return
			}
			backend(ss)
		}(conn)
	}
}

// delayPC delays each outgoing datagram by d; reads delegate to the socket, so
// a sender's packet arrives at the peer after d. Two wrapped peers give RTT=2*d.
type delayPC struct {
	net.PacketConn
	d    time.Duration
	done chan struct{}
}

func newDelayPC(pc net.PacketConn, d time.Duration) *delayPC {
	return &delayPC{PacketConn: pc, d: d, done: make(chan struct{})}
}

func (c *delayPC) WriteTo(b []byte, addr net.Addr) (int, error) {
	cp := append([]byte(nil), b...)
	time.AfterFunc(c.d, func() {
		select {
		case <-c.done:
		default:
			_, _ = c.PacketConn.WriteTo(cp, addr)
		}
	})
	return len(b), nil
}

func (c *delayPC) Close() error {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	return c.PacketConn.Close()
}

// probeOnce runs the real probeQUIC once and returns the winner plus the wall
// time from launching it to the winner landing (the connect).
func probeOnce(t *testing.T, r *runner, cand proto.Candidate, kind, token string, tlsx *tls.Config) (*winner, time.Duration) {
	t.Helper()
	ch := make(chan *winner, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	t.Cleanup(cancel)
	a := r.register(cancel)
	r.count.launch()
	t0 := time.Now()
	go r.probeQUIC(ctx, a, cand, kind, ch, token, tlsx, false)
	select {
	case w := <-ch:
		return w, time.Since(t0)
	case <-ctx.Done():
		t.Fatal("probeQUIC produced no winner")
		return nil, 0
	}
}

// newProbeRunner builds a runner with a driven QUIC transport over a delayed
// socket, the minimal state probeQUIC touches.
func newProbeRunner(t *testing.T, d time.Duration) *runner {
	t.Helper()
	pc := newDelayPC(mustLoopback(t), d)
	r := &runner{cfg: Config{Log: io.Discard}, count: newCounter(), pc: pc}
	r.tr = &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = r.tr.Close()
		_ = pc.Close()
	})
	return r
}

func mustLoopback(t *testing.T) *net.UDPConn {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

// TestProbeQUICRung3ConnectsInOneRTT proves the real caller's probeQUIC takes the
// rung-3 fast path: over a link with RTT = 2*d, the caller reaches a winner in
// about one RTT with no preface (the token rode the handshake), while against a
// tunn-direct/2-only node it falls back to the preface and pays a second RTT.
// If pinTLSDirect drops DirectALPN3, the rung-3 probe negotiates rung 2 and this
// test's one-RTT bound fails.
func TestProbeQUICRung3ConnectsInOneRTT(t *testing.T) {
	const d = 70 * time.Millisecond
	rtt := 2 * d
	bound := time.Duration(1.6 * float64(rtt))

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1"}

	t.Run("rung3", func(t *testing.T) {
		sim := startSimV3(t, key, "tok-v3", true, d, 5*time.Second, echoBackend, nil)
		cand.Port = sim.port
		r := newProbeRunner(t, d)
		w, connect := probeOnce(t, r, cand, "direct", "tok-v3", pinTLSDirect(pub, "tok-v3", 0))
		if connect > bound {
			t.Fatalf("rung-3 connect = %v; want < 1.6×RTT (%v)", connect, bound)
		}
		if w.rtt > bound {
			t.Fatalf("rung-3 winner rtt = %v; want < 1.6×RTT (%v)", w.rtt, bound)
		}
		// Prove the stream is live end to end with no preface written.
		setDeadline(t, w)
		if _, err := w.rw.Write([]byte("ping\n")); err != nil {
			t.Fatalf("write over rung-3 stream: %v", err)
		}
		buf := make([]byte, 16)
		n, err := w.rw.Read(buf)
		if err != nil || string(buf[:n]) != "ping\n" {
			t.Fatalf("rung-3 echo = %q, %v", buf[:n], err)
		}
		_ = w.rw.Close()
		t.Logf("rtt=%v rung3 connect=%v winner.rtt=%v", rtt, connect, w.rtt)
	})

	t.Run("rung2fallback", func(t *testing.T) {
		sim := startSimV3(t, key, "tok-v2", false, d, 5*time.Second, echoBackend, nil)
		cand.Port = sim.port
		r := newProbeRunner(t, d)
		w, connect := probeOnce(t, r, cand, "direct", "tok-v2", pinTLSDirect(pub, "tok-v2", 0))
		if connect <= bound {
			t.Fatalf("rung-2 fallback connect = %v; want > 1.6×RTT (%v)", connect, bound)
		}
		setDeadline(t, w)
		if _, err := w.rw.Write([]byte("ping\n")); err != nil {
			t.Fatalf("write over fallback stream: %v", err)
		}
		buf := make([]byte, 16)
		n, err := w.rw.Read(buf)
		if err != nil || string(buf[:n]) != "ping\n" {
			t.Fatalf("fallback echo = %q, %v", buf[:n], err)
		}
		_ = w.rw.Close()
		t.Logf("rtt=%v rung2 fallback connect=%v", rtt, connect)
	})
}

// TestProbeQUICRung3RejectsBadToken proves the new caller's rung-3 dial fails
// fast when the node does not know the token (the handshake aborts), so it never
// reaches a winner.
func TestProbeQUICRung3RejectsBadToken(t *testing.T) {
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	sim := startSimV3(t, key, "the-token", true, 0, 5*time.Second, echoBackend, nil)
	r := newProbeRunner(t, 0)

	ch := make(chan *winner, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := r.register(cancel)
	r.count.launch()
	go r.probeQUIC(ctx, a, proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}, "direct", ch, "wrong", pinTLSDirect(pub, "wrong", 0), false)
	select {
	case w := <-ch:
		_ = w.rw.Close()
		t.Fatal("probeQUIC offered a winner with a token the node never minted")
	case <-time.After(1500 * time.Millisecond):
		// no winner within a grace window: the handshake was refused.
	}
}

// setDeadline bounds reads on a probe winner, whose stream is a quicPipe.
func setDeadline(t *testing.T, w *winner) {
	t.Helper()
	p, ok := w.rw.(*quicPipe)
	if !ok {
		t.Fatalf("winner stream is %T; want *quicPipe", w.rw)
	}
	_ = p.SetDeadline(time.Now().Add(5 * time.Second))
}

// pingRunner builds a pinger with a driven QUIC transport.
func pingRunner(t *testing.T) *pinger {
	t.Helper()
	pc := mustLoopback(t)
	p := &pinger{closed: make(chan struct{}), stunCh: make(chan stun.Datagram, 8)}
	p.pc = pc
	p.tr = &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = p.tr.Close()
		_ = pc.Close()
	})
	return p
}

// TestDialCandidateRung3 proves ping's dialCandidate takes the rung-3 path (no
// preface, DirectFlagDiag in the handshake) against a rung-3 node, and still
// falls back to the rung-2 hello/ack against a tunn-direct/2-only node.
func TestDialCandidateRung3(t *testing.T) {
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	diagBackend := func(c net.Conn) { _ = diag.Serve(c) }
	const tok = "ping-tok"

	for _, tc := range []struct {
		name     string
		enableV3 bool
	}{
		{"rung3", true},
		{"rung2fallback", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sim := startSimV3(t, key, tok, tc.enableV3, 0, 5*time.Second, echoBackend, diagBackend)
			p := pingRunner(t)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			cand := proto.Candidate{Type: "srflx", Host: "127.0.0.1", Port: sim.port}
			live, err := p.dialCandidate(ctx, cand, tok, pinTLSDirect(pub, tok, proto.DirectFlagDiag), 5*time.Second, false, false)
			if err != nil {
				t.Fatalf("dialCandidate: %v", err)
			}
			defer live.close()
			if _, err := live.c.Ping([]byte("hi")); err != nil {
				t.Fatalf("ping over %s: %v", tc.name, err)
			}
		})
	}
}
