package node

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
	"tunn.sh/internal/stun"
)

// ── rung-3 (tunn-direct/3) direct handshake auth ─────────────────────────────

// pinClientTLS builds the caller's QUIC TLS config: it pins the node's host key,
// and — when v3 is set — offers tunn-direct/3 ahead of tunn-direct/2 with the
// token and flags carried in the ServerName, exactly as dial.pinTLSDirect does.
// The *testing.T variant fails the test on a dial error.
func pinClientTLS(hostPriv ed25519.PrivateKey, v3 bool, token string, flags byte) *tls.Config {
	cfg := &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN},
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("no certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPriv.Public()) {
				return errors.New("node certificate does not match its host key")
			}
			return nil
		},
	}
	if v3 {
		if sni := proto.EncodeDirectSNI(token, flags); sni != "" {
			cfg.ServerName = sni
			cfg.NextProtos = []string{proto.DirectALPN3, proto.DirectALPN}
		}
	}
	return cfg
}

// clientTLS3 is pinClientTLS(t, ..., v3: true) for the common case.
func clientTLS3(t *testing.T, hostPriv ed25519.PrivateKey, token string, flags byte) *tls.Config {
	t.Helper()
	return pinClientTLS(hostPriv, true, token, flags)
}

// loopbackPacketConn binds a loopback UDP socket for one end of a test link.
func loopbackPacketConn(t *testing.T) net.PacketConn {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

// dialDirect dials the node's QUIC listener over pc with the given TLS config.
// It fails the test on a dial error and cleans the connection up; the caller
// owns closing pc and tr.
func dialDirect(t *testing.T, pc net.PacketConn, dl *directLink, tlsConf *tls.Config) (*quic.Conn, *quic.Transport) {
	t.Helper()
	tr := &quic.Transport{Conn: pc}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, tlsConf, &quic.Config{})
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
func dialErr(t *testing.T, dl *directLink, hostPriv ed25519.PrivateKey, token string, flags byte) error {
	t.Helper()
	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, pinClientTLS(hostPriv, true, token, flags), &quic.Config{})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		return err
	}
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
		_ = tr.Close()
		_ = pc.Close()
	})
	return nil
}

// startDirectOn serves a direct listener over an injected PacketConn (so a test
// can wrap it with a link delay), mirroring listenDirect's construction.
func startDirectOn(t *testing.T, srv *innerServer, pc net.PacketConn) *directLink {
	t.Helper()
	dl := &directLink{
		srv:            srv,
		log:            io.Discard,
		pc:             pc,
		port:           pc.LocalAddr().(*net.UDPAddr).Port,
		stunCh:         make(chan stun.Datagram, 32),
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relaySlotTTL, relayMaxPairs),
		relayIdle:      relayIdleTimeout,
		punchSeen:      map[string]chan struct{}{},
		prefaceTimeout: directPrefaceTimeout,
		stun:           StunConfig{Primary: "off"},
		closed:         make(chan struct{}),
	}
	if err := dl.startQUIC(pc); err != nil {
		t.Fatalf("startQUIC: %v", err)
	}
	dl.nat = stun.NATDisabled
	dl.stunPC = stun.NewChanConn(dl.quicTr.WriteTo, dl.quicTr.Conn.LocalAddr, dl.stunCh, dl.closed)
	srv.direct = dl
	ctx, cancel := context.WithCancel(context.Background())
	go dl.serve(ctx)
	t.Cleanup(func() {
		cancel()
		_ = dl.Close()
	})
	return dl
}

// A rung-3 direct SSH session: the token rides the TLS handshake, there is no
// stream preface, and the first stream carries the inner SSH session.
func TestDirectV3SSHSession(t *testing.T) {
	srv := newInnerServer(hostKey(t), `printf ok`)
	good := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "v3-ssh"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	conn, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, srv.hostPriv, "v3-ssh", 0))
	if got := conn.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN3 {
		t.Fatalf("negotiated ALPN = %q; want %q", got, proto.DirectALPN3)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	// No WriteDirectHello/ReadDirectAck: the handshake authenticated the token.
	sc, chans, reqs, err := ssh.NewClientConn(&quicStreamConn{Stream: st, conn: conn}, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(good)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatalf("inner ssh over rung 3: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	defer cl.Close()
	s, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Output("echo v3")
	if err != nil || string(out) != "v3\n" {
		t.Fatalf("rung-3 exec = %q, %v", out, err)
	}
}

// A rung-3 stream carrying DirectFlagDiag is routed straight to the diagnostic
// handler (no SSH), the same as the rung-2 preface asked.
func TestDirectV3DiagDispatch(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "v3-diag"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}
	conn, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, srv.hostPriv, "v3-diag", proto.DirectFlagDiag))
	if got := conn.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN3 {
		t.Fatalf("negotiated ALPN = %q; want %q", got, proto.DirectALPN3)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	c := diag.NewConn(&quicStreamConn{Stream: st, conn: conn})
	for i := 0; i < 3; i++ {
		if _, err := c.Ping([]byte("v3-diag")); err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
	}
	res, err := c.BwDown(60 * time.Millisecond)
	if err != nil {
		t.Fatalf("bw-down: %v", err)
	}
	if res.Bytes <= 0 {
		t.Fatalf("bw-down Bytes = %d; want > 0", res.Bytes)
	}
}

// A rung-3 stream carrying DirectFlagResume is routed to the resume engine: the
// resume magic and the inner SSH session flow over a single stream with no
// preface.
func TestDirectV3ResumeDispatch(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	srv.enableResume()
	defer srv.closeResume()
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	// One token per transport attempt (each connect consumes one).
	tokens := []string{"v3r-0", "v3r-1", "v3r-2", "v3r-3", "v3r-4"}
	for _, tok := range tokens {
		if r := punch(t, srv, proto.PunchReq{Token: tok}); !r.OK {
			t.Fatalf("punch refused: %+v", r)
		}
	}
	var (
		mu sync.Mutex
		n  int
	)
	dial := func() (net.Conn, error) {
		mu.Lock()
		i := n
		if i >= len(tokens) {
			i = len(tokens) - 1
		}
		n++
		mu.Unlock()
		pc := loopbackPacketConn(t)
		tr := &quic.Transport{Conn: pc}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, pinClientTLS(srv.hostPriv, true, tokens[i], proto.DirectFlagResume), &quic.Config{})
		if err != nil {
			_ = tr.Close()
			_ = pc.Close()
			return nil, err
		}
		st, err := conn.OpenStreamSync(ctx)
		if err != nil {
			_ = tr.Close()
			_ = pc.Close()
			return nil, err
		}
		return &quicStreamConn{Stream: st, conn: conn}, nil
	}

	cl, err := resume.NewClient(dial, resume.ClientDefaults())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go cl.Run(ctx)
	select {
	case <-cl.Ready():
	case <-time.After(5 * time.Second):
		t.Fatal("resume client never became ready over rung 3")
	}
	client := sshOverResume(t, cl, srv, k)
	if got := mustOutput(t, client, "echo v3-resume"); !strings.Contains(got, "v3-resume") {
		t.Fatalf("rung-3 resume output = %q", got)
	}
}

// An unknown token is refused during the TLS handshake, and a token spent by one
// rung-3 connect is not admitted again (the node consumes it once).
func TestDirectV3RejectsBadToken(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "v3-good"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	// A token the node never minted aborts the handshake (GetConfigForClient).
	if err := dialErr(t, dl, srv.hostPriv, "v3-unknown", 0); err == nil {
		t.Fatal("rung-3 dial with an unknown token succeeded; want refusal")
	}

	// A good token admits one stream, then is spent.
	conn, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, srv.hostPriv, "v3-good", proto.DirectFlagDiag))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: conn}).Ping([]byte("spend")); err != nil {
		t.Fatalf("diag ping: %v", err)
	}
	_ = conn.CloseWithError(0, "")
	// handleQUIC3 consumes the token once the first stream is accepted; wait
	// for that before asserting the second dial is refused.
	deadline := time.Now().Add(2 * time.Second)
	for dl.tokens.valid("v3-good") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := dialErr(t, dl, srv.hostPriv, "v3-good", 0); err == nil {
		t.Fatal("rung-3 dial with a spent token succeeded; want refusal")
	}
}

// A rung-3 connection that completes the handshake (or is half-open via
// ListenEarly) and closes without opening/writing a stream must NOT consume the
// one-time punch token. Callers race multiple LAN/WAN candidates in parallel
// with the same token; burning the token before AcceptStream lets a losing or
// asymmetric candidate kill every working candidate.
func TestDirectV3UnopenedConnDoesNotBurnToken(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "v3-race"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	// Simulate a losing / half-open parallel race candidate: completes QUIC
	// handshake on the node, never writes a stream, and closes.
	loser, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, srv.hostPriv, "v3-race", proto.DirectFlagDiag))
	_ = loser.CloseWithError(0, "")

	// Give the node a moment to observe the loser; the token must remain valid.
	time.Sleep(50 * time.Millisecond)
	if !dl.tokens.valid("v3-race") {
		t.Fatal("unopened rung-3 connection burned the one-time punch token")
	}

	// The winning parallel candidate with the same token must succeed.
	winner, _ := dialDirect(t, loopbackPacketConn(t), dl, clientTLS3(t, srv.hostPriv, "v3-race", proto.DirectFlagDiag))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := winner.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("winner open stream: %v", err)
	}
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: winner}).Ping([]byte("winner")); err != nil {
		t.Fatalf("winner diag ping: %v", err)
	}
	_ = winner.CloseWithError(0, "")

	// Once the winning stream has been served, the token must be spent.
	deadline := time.Now().Add(2 * time.Second)
	for dl.tokens.valid("v3-race") && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if err := dialErr(t, dl, srv.hostPriv, "v3-race", proto.DirectFlagDiag); err == nil {
		t.Fatal("rung-3 dial after winning stream succeeded; want refusal")
	}
}

// A rung-2-only caller (an old client, or a peer-relay leg) still connects to a
// new node: the node negotiates tunn-direct/2 and the stream preface runs.
func TestDirectV3FallsBackForV2Caller(t *testing.T) {
	srv := newInnerServer(hostKey(t), `printf ok`)
	good := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "v2-tok"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}
	// v3=false: ALPN tunn-direct/2 only, no SNI — the old caller's config.
	conn, _ := dialDirect(t, loopbackPacketConn(t), dl, pinClientTLS(srv.hostPriv, false, "", 0))
	if got := conn.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN {
		t.Fatalf("negotiated ALPN = %q; want %q", got, proto.DirectALPN)
	}
	if _, err := quicSSH(t, conn, "v2-tok", srv.hostKey.PublicKey(), good); err != nil {
		t.Fatalf("rung-2 preface session: %v", err)
	}
}

// delayConn wraps a PacketConn and delays each outgoing datagram by d, so a link
// with one-way latency d shows up as 2*d of round-trip time when both ends are
// wrapped. Reads delegate straight to the socket.
type delayConn struct {
	net.PacketConn
	d    time.Duration
	done chan struct{}
}

func newDelayConn(pc net.PacketConn, d time.Duration) *delayConn {
	return &delayConn{PacketConn: pc, d: d, done: make(chan struct{})}
}

func (c *delayConn) WriteTo(b []byte, addr net.Addr) (int, error) {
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

func (c *delayConn) Close() error {
	select {
	case <-c.done:
	default:
		close(c.done)
	}
	return c.PacketConn.Close()
}

// TestDirectV3ConnectsInOneRTT proves the rung-3 handshake auth removes a round
// trip: over a link with RTT = 2*d, a rung-3 connect (handshake + local stream
// open, no preface) lands in about one RTT, while a rung-2 connect pays the
// handshake PLUS the preface round trip (about two RTTs). If the node stops
// offering tunn-direct/3, the rung-3 dial negotiates tunn-direct/2 and pays the
// preface, pushing it over the one-RTT bound.
func TestDirectV3ConnectsInOneRTT(t *testing.T) {
	const d = 70 * time.Millisecond
	rtt := 2 * d
	bound := time.Duration(1.6 * float64(rtt))

	srv := newInnerServer(hostKey(t), "")
	dl := startDirectOn(t, srv, newDelayConn(loopbackPacketConn(t), d))
	for _, tok := range []string{"rtt-v3", "rtt-v2"} {
		if r := punch(t, srv, proto.PunchReq{Token: tok}); !r.OK {
			t.Fatalf("punch refused: %+v", r)
		}
	}

	pc := newDelayConn(loopbackPacketConn(t), d)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	// Rung 3: handshake (2*d) + a local stream open (0-RTT) = ~1 RTT.
	dctx, dcancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer dcancel()
	t3 := time.Now()
	conn3, err := tr.Dial(dctx, addr, clientTLS3(t, srv.hostPriv, "rtt-v3", 0), &quic.Config{})
	if err != nil {
		t.Fatalf("rung-3 dial: %v", err)
	}
	defer conn3.CloseWithError(0, "")
	if got := conn3.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN3 {
		t.Fatalf("negotiated ALPN = %q; want %q", got, proto.DirectALPN3)
	}
	sctx, scancel := context.WithTimeout(context.Background(), 5*time.Second)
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

	// Rung 2: the handshake plus the WriteDirectHello → ReadDirectAck round trip
	// = ~2 RTT.
	t2 := time.Now()
	conn2, err := tr.Dial(dctx, addr, pinClientTLS(srv.hostPriv, false, "", 0), &quic.Config{})
	if err != nil {
		t.Fatalf("rung-2 dial: %v", err)
	}
	defer conn2.CloseWithError(0, "")
	if got := conn2.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN {
		t.Fatalf("negotiated ALPN = %q; want %q", got, proto.DirectALPN)
	}
	sctx2, scancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	st2, err := conn2.OpenStreamSync(sctx2)
	scancel2()
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	defer st2.Close()
	_ = st2.SetDeadline(time.Now().Add(5 * time.Second))
	if err := proto.WriteDirectHello(st2, "rtt-v2", 0); err != nil {
		t.Fatalf("hello: %v", err)
	}
	if _, err := proto.ReadDirectAck(st2); err != nil {
		t.Fatalf("ack: %v", err)
	}
	connect2 := time.Since(t2)

	if connect2 <= bound {
		t.Fatalf("rung-2 connect = %v; want > 1.6×RTT (%v) — the preface must cost a round trip", connect2, bound)
	}
	if connect3 >= connect2 {
		t.Fatalf("rung-3 connect (%v) is not faster than rung-2 (%v)", connect3, connect2)
	}
	t.Logf("rtt=%v rung3=%v rung2=%v", rtt, connect3, connect2)
}

// constSessionCache mirrors dial.ticketCache's host-key binding: it keeps one
// ClientSessionState and ignores the session key, because the node's SNI carries
// a fresh one-time punch token on every dial, so a stdlib cache keyed by the
// ServerName would never resume.
type constSessionCache struct {
	mu sync.Mutex
	cs *tls.ClientSessionState
}

func (c *constSessionCache) Get(string) (*tls.ClientSessionState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs, c.cs != nil
}

func (c *constSessionCache) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		return
	}
	c.mu.Lock()
	c.cs = cs
	c.mu.Unlock()
}

func (c *constSessionCache) loaded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs != nil
}

// TestDirectV30RTT proves the node's direct listener supports QUIC 0-RTT: after
// one connect warms a session ticket, a second connect with a NEW punch token
// (hence a new SNI) resumes from that ticket and the node reports Used0RTT, and
// the whole dial + first echo fits in about one RTT where a 1-RTT connect plus
// echo costs two. It fails if the listener stops calling ListenEarly / Allow0RTT
// or if the session-ticket key is not stable across connections.
func TestDirectV30RTT(t *testing.T) {
	const d = 60 * time.Millisecond
	rtt := 2 * d
	bound := time.Duration(1.5 * float64(rtt))

	srv := newInnerServer(hostKey(t), "")
	dl := startDirectOn(t, srv, newDelayConn(loopbackPacketConn(t), d))
	tokens := []string{"v3-0rtt-a", "v3-0rtt-b"}
	for _, tok := range tokens {
		if r := punch(t, srv, proto.PunchReq{Token: tok}); !r.OK {
			t.Fatalf("punch refused: %+v", r)
		}
	}

	pc := newDelayConn(loopbackPacketConn(t), d)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = tr.Close()
		_ = pc.Close()
	})
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}
	cache := &constSessionCache{}

	dctx, dcancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer dcancel()

	// Warm: a plain 1-RTT rung-3 connect that receives the session ticket.
	warmTLS := clientTLS3(t, srv.hostPriv, tokens[0], proto.DirectFlagDiag)
	warmTLS.ClientSessionCache = cache
	warm, err := tr.Dial(dctx, addr, warmTLS, &quic.Config{})
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	if warm.ConnectionState().Used0RTT {
		t.Fatal("the warm dial used 0-RTT (a ticket cannot exist yet)")
	}
	deadline := time.Now().Add(3 * time.Second)
	for !cache.loaded() {
		if time.Now().After(deadline) {
			t.Fatal("the node never issued a session ticket")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = warm.CloseWithError(0, "")

	// 0-RTT: a NEW punch token (new SNI) resumed from the cached ticket.
	earlyTLS := clientTLS3(t, srv.hostPriv, tokens[1], proto.DirectFlagDiag)
	earlyTLS.ClientSessionCache = cache
	t0 := time.Now()
	conn, err := tr.DialEarly(dctx, addr, earlyTLS, &quic.Config{})
	if err != nil {
		t.Fatalf("0-RTT dial: %v", err)
	}
	defer conn.CloseWithError(0, "")
	st, err := conn.OpenStreamSync(dctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: conn}).Ping([]byte("0rtt")); err != nil {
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
}

// TestDirectV2IssuesNoSessionTickets pins the invariant directRung3 relies on:
// only tunn-direct/3 mints session tickets, so a cached ticket always proves the
// node served rung 3 (never the rung-2 leg, whose only token check is the stream
// preface). It fails if v2 stops setting SessionTicketsDisabled.
func TestDirectV2IssuesNoSessionTickets(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirectOn(t, srv, loopbackPacketConn(t))

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() {
		_ = tr.Close()
		_ = pc.Close()
	})
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}
	cache := &constSessionCache{}

	tls2 := pinClientTLS(srv.hostPriv, false, "", 0)
	tls2.ClientSessionCache = cache
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, addr, tls2, &quic.Config{})
	if err != nil {
		t.Fatalf("rung-2 dial: %v", err)
	}
	defer conn.CloseWithError(0, "")
	select {
	case <-conn.HandshakeComplete():
	case <-ctx.Done():
		t.Fatal("the rung-2 handshake never completed")
	}
	if got := conn.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN {
		t.Fatalf("negotiated %q; want rung 2 (%q)", got, proto.DirectALPN)
	}
	// NewSessionTicket follows the handshake immediately: give it a moment to
	// (not) arrive.
	time.Sleep(300 * time.Millisecond)
	if cache.loaded() {
		t.Fatal("rung 2 issued a session ticket")
	}
}

// ── ticket-only (warm LAN) resumption ────────────────────────────────────────

// ticketClientTLS builds a caller TLS config for a ticket-only dial: the SNI is
// proto.EncodeDirectTicketSNI(flags) (no punch token), the node's host key is
// pinned, and both rung-3 and rung-2 ALPNs are offered.
func ticketClientTLS(hostPriv ed25519.PrivateKey, flags byte) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3, proto.DirectALPN},
		MinVersion:         tls.VersionTLS13,
		ServerName:         proto.EncodeDirectTicketSNI(flags),
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("no certificate")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPriv.Public()) {
				return errors.New("node certificate does not match its host key")
			}
			return nil
		},
	}
}

// warmTicket mints a ticket-only-capable session on the node: it dials with a
// fresh token SNI (so the node serves rung 3) and waits for the client cache to
// receive the TLS session ticket.
func warmTicket(t *testing.T, tr *quic.Transport, addr *net.UDPAddr, srv *innerServer, token string, cache tls.ClientSessionCache) {
	t.Helper()
	tlsWarm := pinClientTLS(srv.hostPriv, true, token, proto.DirectFlagDiag)
	tlsWarm.ClientSessionCache = cache
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, addr, tlsWarm, &quic.Config{})
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("warm open stream: %v", err)
	}
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: conn}).Ping([]byte("warm")); err != nil {
		t.Fatalf("warm diag ping: %v", err)
	}
	// The ticket arrives just after the handshake.
	sc, ok := cache.(*constSessionCache)
	if !ok {
		t.Fatal("warmTicket needs a *constSessionCache")
	}
	deadline := time.Now().Add(3 * time.Second)
	for !sc.loaded() {
		if time.Now().After(deadline) {
			t.Fatal("the node never issued a session ticket")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = conn.CloseWithError(0, "")
}

// servedDiag dials the node with tlsConf and reports whether a diagnostic
// stream was actually served (a dial + ping both succeed).
func servedDiag(t *testing.T, tr *quic.Transport, addr *net.UDPAddr, tlsConf *tls.Config, early bool) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var (
		conn *quic.Conn
		err  error
	)
	if early {
		conn, err = tr.DialEarly(ctx, addr, tlsConf, &quic.Config{Allow0RTT: true})
	} else {
		conn, err = tr.Dial(ctx, addr, tlsConf, &quic.Config{})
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
	if _, err := diag.NewConn(&quicStreamConn{Stream: st, conn: conn}).Ping([]byte("tix")); err != nil {
		return false
	}
	return true
}

// TestDirectV3TicketOnlyResumption: a ticket-only SNI (no punch) is served when
// the handshake resumes a prior rung-3 session, and refused (immediate close) on
// the same connection without a cached ticket.
func TestDirectV3TicketOnlyResumption(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirectOn(t, srv, loopbackPacketConn(t))
	if r := punch(t, srv, proto.PunchReq{Token: "tix-warm"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	cache := &constSessionCache{}
	warmTicket(t, tr, addr, srv, "tix-warm", cache)

	// Warm resume: a cached ticket + a ticket-only SNI → DidResume → served.
	hitTLS := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	hitTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, hitTLS, false) {
		t.Fatal("ticket-only dial with a cached session was not served")
	}

	// Warm resume in 0-RTT: the same cached ticket dialed with DialEarly is
	// served too — the node's DidResume gate sees the resumption from the
	// ClientHello onward, before the handshake completes.
	earlyTLS := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	earlyTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, earlyTLS, true) {
		t.Fatal("0-RTT ticket-only dial with a cached session was not served")
	}

	// Cold miss: a ticket-only SNI with NO cached ticket → !DidResume → refused.
	if servedDiag(t, tr, addr, ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag), false) {
		t.Fatal("ticket-only dial without a session ticket was served; want refusal")
	}
}

// TestDirectV3TicketOnlyRefusedAfterKeyRotation: removing a previously
// authorized caller key rotates the node's ticket key (setKeys), so a ticket
// minted before the removal no longer resumes and the ticket-only dial is
// refused at once.
func TestDirectV3TicketOnlyRefusedAfterKeyRotation(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	good := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dl := startDirectOn(t, srv, loopbackPacketConn(t))
	if r := punch(t, srv, proto.PunchReq{Token: "tix-rot"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	cache := &constSessionCache{}
	warmTicket(t, tr, addr, srv, "tix-rot", cache)

	// Sanity: the ticket resumes before rotation.
	preTLS := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	preTLS.ClientSessionCache = cache
	if !servedDiag(t, tr, addr, preTLS, false) {
		t.Fatal("ticket-only dial was not served before rotation")
	}

	// Drop the authorized key (add an unrelated one): setKeys rotates the key.
	other := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(other.PublicKey()))})

	postTLS := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	postTLS.ClientSessionCache = cache
	if servedDiag(t, tr, addr, postTLS, false) {
		t.Fatal("a ticket minted before the key was revoked still resumes; want refusal")
	}
}

// TestDirectV3TicketOnlyRefusedAfterRotateTicketKey exercises rotateTicketKey
// directly: after it runs, a ticket minted before it no longer resumes.
func TestDirectV3TicketOnlyRefusedAfterRotateTicketKey(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirectOn(t, srv, loopbackPacketConn(t))
	if r := punch(t, srv, proto.PunchReq{Token: "tix-dir"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}

	cache := &constSessionCache{}
	warmTicket(t, tr, addr, srv, "tix-dir", cache)

	dl.rotateTicketKey()

	tlsConf := ticketClientTLS(srv.hostPriv, proto.DirectFlagDiag)
	tlsConf.ClientSessionCache = cache
	if servedDiag(t, tr, addr, tlsConf, false) {
		t.Fatal("a ticket minted before rotateTicketKey still resumes; want refusal")
	}
}

// ── rung-3 peer-relay leg helpers ────────────────────────────────────────────

// quicDial3 dials a node's QUIC listener with a rung-3 TLS config: the token and
// the leg's flags ride the ServerName (proto.EncodeDirectSNI), so no stream
// preface is needed. It fails the test on a dial error.
func quicDial3(t *testing.T, dl *directLink, hostPriv ed25519.PrivateKey, token string, flags byte) *quic.Conn {
	t.Helper()
	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, clientTLS3(t, hostPriv, token, flags), &quic.Config{})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatalf("rung-3 dial: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
		_ = tr.Close()
		_ = pc.Close()
	})
	return conn
}

// attachRelayLeg dials R over rung-3 (no preface) and opens the first stream,
// returning the connection, stream and the DirectAck R wrote (the partner leg's
// flags). It blocks until the pairing completes, so callers that need both legs
// open first must open both streams before reading their acks (see openLeg).
func attachRelayLeg(t *testing.T, dl *directLink, hostPriv ed25519.PrivateKey, token string, flags byte) (*quic.Conn, *quic.Stream, byte) {
	t.Helper()
	conn := quicDial3(t, dl, hostPriv, token, flags)
	st := openLeg(t, conn)
	_ = st.SetReadDeadline(time.Now().Add(8 * time.Second))
	ack, err := proto.ReadDirectAck(st)
	if err != nil {
		t.Fatalf("relay ack: %v", err)
	}
	_ = st.SetReadDeadline(time.Time{})
	return conn, st, ack
}

// openLeg opens the first bidirectional stream on a rung-3 relay connection and
// writes the one-byte leg-open marker R consumes before pairing.
func openLeg(t *testing.T, conn *quic.Conn) *quic.Stream {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if err := proto.WriteRelayLegOpen(st); err != nil {
		t.Fatalf("leg-open marker: %v", err)
	}
	return st
}

// quicSSH3 dials R over rung-3 as the caller leg (token + flags in the SNI),
// reads R's DirectAck (the target's flags), and completes the inner SSH
// handshake with key.
func quicSSH3(t *testing.T, dl *directLink, token string, flags byte, hostPub ssh.PublicKey, key ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	conn, st, _ := attachRelayLeg(t, dl, dl.srv.hostPriv, token, flags)
	sc, chans, reqs, err := ssh.NewClientConn(&quicStreamConn{Stream: st, conn: conn}, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(hostPub),
	})
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	cl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { cl.Close() })
	return cl, nil
}

// TestRelayLeg0RTTResume proves a peer-relay leg (the token and flags in the TLS
// SNI, no stream preface) resumes in 0-RTT: after one relay leg warms a session
// ticket, a second leg with a fresh relay token (hence a new SNI) resumes from
// that ticket and the node accepts the early data. It fails if the node serves
// relay legs over a config that disables session tickets, or drops ListenEarly /
// Allow0RTT for a relay-token ClientHello.
func TestRelayLeg0RTTResume(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	for _, toks := range [][2]string{{"rl0warm", "rl0warm-b"}, {"rl0early", "rl0early-b"}} {
		if _, ok := dl.relays.install(toks[0], toks[1], nil, nil); !ok {
			t.Fatalf("install relay slot %v", toks)
		}
	}

	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	t.Cleanup(func() { _ = tr.Close(); _ = pc.Close() })
	addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}
	cache := &constSessionCache{}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Warm: a plain 1-RTT rung-3 relay leg that receives the session ticket.
	warmTLS := clientTLS3(t, srv.hostPriv, "rl0warm", proto.DirectFlagResume)
	warmTLS.ClientSessionCache = cache
	warm, err := tr.Dial(ctx, addr, warmTLS, &quic.Config{})
	if err != nil {
		t.Fatalf("warm relay leg: %v", err)
	}
	if got := warm.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN3 {
		t.Fatalf("warm relay leg negotiated %q; want tunn-direct/3", got)
	}
	if warm.ConnectionState().Used0RTT {
		t.Fatal("the warm relay leg used 0-RTT (a ticket cannot exist yet)")
	}
	deadline := time.Now().Add(3 * time.Second)
	for !cache.loaded() {
		if time.Now().After(deadline) {
			t.Fatal("the node never issued a session ticket on a relay leg")
		}
		time.Sleep(5 * time.Millisecond)
	}
	_ = warm.CloseWithError(0, "")

	// 0-RTT: a NEW relay token (new SNI) resumed from the cached ticket.
	earlyTLS := clientTLS3(t, srv.hostPriv, "rl0early", proto.DirectFlagDiag)
	earlyTLS.ClientSessionCache = cache
	conn, err := tr.DialEarly(ctx, addr, earlyTLS, &quic.Config{})
	if err != nil {
		t.Fatalf("0-RTT relay leg: %v", err)
	}
	defer conn.CloseWithError(0, "")
	_ = openLeg(t, conn) // the marker rides the 0-RTT data
	select {
	case <-conn.HandshakeComplete():
	case <-time.After(5 * time.Second):
		t.Fatal("the 0-RTT relay-leg handshake never completed")
	}
	if !conn.ConnectionState().TLS.DidResume {
		t.Fatal("the relay leg did not resume a cached session")
	}
	if !conn.ConnectionState().Used0RTT {
		t.Fatal("the node did not accept 0-RTT early data on a relay leg")
	}
}
