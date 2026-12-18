package relayssh

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/resume"
)

// ── fake relay (an x/crypto/ssh server standing in for tunn.sh) ─────────────

// fakeRelay is a minimal relay: it authenticates any caller, answers a `punch
// <target>` session with one PunchResp line, and serves every direct-tcpip
// channel into direct. It records how many fallback channels it opened, so a
// test can assert the relay carried no data on a direct link.
type fakeRelay struct {
	addr    string
	pub     ssh.PublicKey
	punch   link.PunchResp
	resolve proto.ResolveInfo
	direct  func(net.Conn)
	opened  atomic.Int32
	session atomic.Int32
	// sessionClosed counts the signaling sessions this relay has seen end, so a
	// test can wait for a session it abandoned to be gone from the relay's side.
	sessionClosed atomic.Int32

	// answerRelay, when set, makes the `signal` session answer a `relay` op
	// (with an empty OK RelayResp) instead of leaving it in flight. The
	// abandonment tests leave it off, so a relay op stays pending.
	answerRelay atomic.Bool

	// refuseDirect, when set, makes the relay reject a direct-tcpip channel
	// with an *ssh.OpenChannelError — a relay-level refusal on a healthy
	// connection (an offline or denied node), the case that must NOT drop the
	// shared connection.
	refuseDirect atomic.Bool

	// hangPunch, when set, makes the relay leave a single-shot `punch <target>`
	// unanswered, standing in for a silent or hung node: the client must bound
	// the exchange with punchTimeout / ctx.Done rather than pin the caller.
	hangPunch atomic.Bool

	// signalReqSeen receives the op name whenever the relay reads a signaling
	// request, so abandonment tests can wait deterministically instead of sleeping.
	signalReqSeen chan string
}

func startFakeRelay(t *testing.T, punch link.PunchResp, direct func(net.Conn)) *fakeRelay {
	t.Helper()
	signer, err := ssh.NewSignerFromKey(testHostKey(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return nil, nil // accept any key: the test drives one known caller
		},
	}
	cfg.AddHostKey(signer)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	fr := &fakeRelay{
		addr:          ln.Addr().String(),
		pub:           signer.PublicKey(),
		punch:         punch,
		direct:        direct,
		signalReqSeen: make(chan string, 16),
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go fr.serve(c, cfg)
		}
	}()
	return fr
}

func (f *fakeRelay) serve(c net.Conn, cfg *ssh.ServerConfig) {
	sc, chans, reqs, err := ssh.NewServerConn(c, cfg)
	if err != nil {
		_ = c.Close()
		return
	}
	defer sc.Close()
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		switch nc.ChannelType() {
		case "session":
			f.session.Add(1)
			ch, sreqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go f.serveSession(ch, sreqs)
		case "direct-tcpip":
			if f.refuseDirect.Load() {
				_ = nc.Reject(ssh.Prohibited, "node offline")
				continue
			}
			ch, dreqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(dreqs)
			f.opened.Add(1)
			// Serve the stream on its own goroutine: the real relay keeps
			// accepting channels on the connection while a data stream is
			// live, and a blocking handler here would hide any concurrent
			// session (the punch, the peer-relay signaling) the test drives
			// on the same connection.
			go f.direct(chanConn{Channel: ch})
		default:
			_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
		}
	}
}

func (f *fakeRelay) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer f.sessionClosed.Add(1) // the session is gone from the relay's side
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		var p struct{ Command string }
		_ = ssh.Unmarshal(req.Payload, &p)
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		switch {
		case p.Command == "signal":
			f.serveSignal(ch)
			return
		case strings.HasPrefix(p.Command, "punch "):
			select {
			case f.signalReqSeen <- proto.SignalOpPunch:
			default:
			}
			if f.hangPunch.Load() {
				// A silent node: leave the punch unanswered, so the client's
				// read blocks until its own watchdog closes the session.
				continue
			}
			_ = proto.WritePunchLine(ch, f.punch)
		case strings.HasPrefix(p.Command, "resolve "):
			b, _ := json.Marshal(f.resolve)
			_, _ = ch.Write(append(b, '\n'))
			// Report a clean exit, the way the real relay's sess.Exit(0)
			// would: a bare channel close without an exit status makes the
			// client's Wait() report a spurious error.
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			return
		}
	}
}

// serveSignal serves the multiplexed `signal` session the way internal/server's
// cmdSignal does: read NDJSON SignalReq lines, answer punch and resolve, and —
// like the real relay on a `relay` op with no eligible peer — leave a request
// the test drives as in-flight unanswered.
func (f *fakeRelay) serveSignal(ch ssh.Channel) {
	br := bufio.NewReader(ch)
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			return
		}
		select {
		case f.signalReqSeen <- req.Op:
		default:
		}
		resp := proto.SignalResp{ID: req.ID}
		switch req.Op {
		case proto.SignalOpPunch:
			if f.hangPunch.Load() {
				continue
			}
			b, _ := json.Marshal(f.punch)
			resp.OK, resp.Payload = true, b
		case proto.SignalOpResolve:
			b, _ := json.Marshal(f.resolve)
			resp.OK, resp.Payload = true, b
		case proto.SignalOpRelay:
			if !f.answerRelay.Load() {
				// No eligible peer: leave the request in flight, the state the
				// abandonment tests exercise.
				continue
			}
			b, _ := json.Marshal(link.RelayResp{OK: true})
			resp.OK, resp.Payload = true, b
		default:
			// An unknown op: no answer, so the caller's request stays in
			// flight.
			continue
		}
		if err := proto.WriteSignalResp(ch, resp); err != nil {
			return
		}
	}
}

// chanConn adapts an ssh.Channel to net.Conn for a backend (echoBackend etc.).
type chanConn struct{ ssh.Channel }

func (chanConn) LocalAddr() net.Addr              { return relayAddr{} }
func (chanConn) RemoteAddr() net.Addr             { return relayAddr{} }
func (chanConn) SetDeadline(time.Time) error      { return nil }
func (chanConn) SetReadDeadline(time.Time) error  { return nil }
func (chanConn) SetWriteDeadline(time.Time) error { return nil }

type relayAddr struct{}

func (relayAddr) Network() string { return "tcp" }
func (relayAddr) String() string  { return "relay" }

// relayBannerBackend is the node's inner sshd stand-in on the fallback stream:
// it sends a banner then echoes, so a test can see the relay path carried data.
func relayBannerBackend(c net.Conn) {
	_, _ = c.Write([]byte("SSH-2.0-fake\r\n"))
	_, _ = io.Copy(c, c)
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// testSigner is a fresh ed25519 caller key.
func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// ── transport unit tests ────────────────────────────────────────────────────

// TestRelayClientPunch: the in-process transport opens the punch session and
// round-trips one PunchReq/PunchResp over it.
func TestRelayClientPunch(t *testing.T) {
	t.Parallel()
	want := link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test", Candidates: []link.Candidate{{Type: "host", Host: "10.0.0.2", Port: 22}}}
	fr := startFakeRelay(t, want, func(net.Conn) {})

	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: newTestPool(t)})
	pch, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer pch.Close()
	got, err := pch.Exchange(link.PunchReq{Token: "tok", Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 5000}}})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !got.OK || got.HostKey != want.HostKey || len(got.Candidates) != 1 || got.Candidates[0].Host != "10.0.0.2" {
		t.Fatalf("punch resp = %+v, want %+v", got, want)
	}
}

// TestRelayClientDialRelay: the in-process transport opens a direct-tcpip
// channel to the target and the stream is a byte pipe with a half-close.
func TestRelayClientDialRelay(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)

	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: newTestPool(t)})
	rw, err := c.DialRelay(context.Background())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()
	if _, err := rw.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := rw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	got, err := io.ReadAll(rw)
	if err != nil && err != io.EOF {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(got), "SSH-2.0-fake") || !strings.Contains(string(got), "ping\n") {
		t.Fatalf("relay stream = %q", got)
	}
	if fr.opened.Load() != 1 {
		t.Fatalf("direct-tcpip opens = %d, want 1", fr.opened.Load())
	}
}

// TestRelayClientRejectsWrongHostKey: a relay whose host key does not match the
// pinned callback is refused, so an impostor relay cannot serve the caller. The
// handshake failure surfaces from Exchange (StartPunch returns before it).
func TestRelayClientRejectsWrongHostKey(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	other := testHostKey(t)
	otherSigner, err := ssh.NewSignerFromKey(other)
	if err != nil {
		t.Fatal(err)
	}
	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(otherSigner.PublicKey()), Pool: newTestPool(t)})
	pch, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch must not wait for the handshake: %v", err)
	}
	defer pch.Close()
	if _, err := pch.Exchange(link.PunchReq{Token: "t"}); err == nil {
		t.Fatal("Exchange accepted a relay with the wrong host key")
	}
}

// ── async StartPunch (overlap the relay handshake with the STUN gather) ──────

// gatedProxy is a TCP forwarder in front of the fake relay that pauses before
// opening each upstream connection until gate is closed, so tests can assert
// deterministically whether StartPunch returns before the SSH handshake runs.
type gatedProxy struct {
	ln       net.Listener
	addr     string
	upstream string
	accepted chan struct{}
	gate     chan struct{}
	gateOnce sync.Once
}

func startGatedProxy(t *testing.T, upstream string) *gatedProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &gatedProxy{
		ln:       ln,
		addr:     ln.Addr().String(),
		upstream: upstream,
		accepted: make(chan struct{}, 8),
		gate:     make(chan struct{}),
	}
	t.Cleanup(func() {
		p.release()
		_ = ln.Close()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case p.accepted <- struct{}{}:
			default:
			}
			go p.serve(c)
		}
	}()
	return p
}

func (p *gatedProxy) release() {
	p.gateOnce.Do(func() { close(p.gate) })
}

func (p *gatedProxy) serve(c net.Conn) {
	<-p.gate
	u, err := net.Dial("tcp", p.upstream)
	if err != nil {
		_ = c.Close()
		return
	}
	go func() { _, _ = io.Copy(u, c); _ = u.Close() }()
	go func() { _, _ = io.Copy(c, u); _ = c.Close() }()
}

// TestRelayClientStartPunchAsyncOverlap: StartPunch must return before the relay
// handshake finishes, so the caller's STUN gather runs in parallel with it. While
// the proxy gate holds the handshake back, StartPunch returns at once and dials
// in the background; releasing the gate completes the setup before Exchange.
func TestRelayClientStartPunchAsyncOverlap(t *testing.T) {
	t.Parallel()
	want := link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}
	fr := startFakeRelay(t, want, func(net.Conn) {})
	proxy := startGatedProxy(t, fr.addr)

	c := NewRelayClient(RelayClientConfig{Relay: proxy.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: newTestPool(t)})

	pch, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer pch.Close()
	ap := pch.(*asyncPunch)
	select {
	case <-ap.ready:
		t.Fatal("StartPunch setup finished while proxy gate was still closed")
	default:
	}

	// Background dial must already be in flight before Exchange is called.
	select {
	case <-proxy.accepted:
	case <-time.After(3 * time.Second):
		t.Fatal("StartPunch did not initiate background dial")
	}

	// Stand in for the caller's STUN gather: releasing the gate completes the
	// handshake in the background before Exchange runs.
	proxy.release()
	select {
	case <-ap.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("background handshake did not complete after gate opened")
	}

	got, err := pch.Exchange(link.PunchReq{Token: "tok"})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !got.OK || got.HostKey != want.HostKey {
		t.Fatalf("punch resp = %+v, want %+v", got, want)
	}
}

// TestRelayClientStartPunchAsyncErrorPropagation: a background setup failure
// (here an unreachable relay: the dial is refused) surfaces from Exchange
// without deadlocking, and Close on the failed handle is clean.
func TestRelayClientStartPunchAsyncErrorPropagation(t *testing.T) {
	t.Parallel()
	// Reserve then release a port so nothing is listening on the dial.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	c := NewRelayClient(RelayClientConfig{Relay: addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), Pool: newTestPool(t)})
	pch, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch must not wait for the dial: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := pch.Exchange(link.PunchReq{Token: "t"})
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Exchange succeeded against an unreachable relay")
		}
	case <-time.After(relaySetupTimeout + 3*time.Second):
		t.Fatal("Exchange deadlocked on a failed setup")
	}
	if err := pch.Close(); err != nil {
		t.Fatalf("Close after a failed setup: %v", err)
	}
}

// TestRelayClientStartPunchEarlyClose: Close before the handshake completes
// cancels the setup cleanly — no signaling session reaches the relay, nothing
// is left running, and the shared *ssh.Client survives so the next punch works.
func TestRelayClientStartPunchEarlyClose(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}, func(net.Conn) {})
	proxy := startGatedProxy(t, fr.addr)
	c := NewRelayClient(RelayClientConfig{Relay: proxy.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: newTestPool(t)})

	pch, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	// Abandon before the handshake finishes.
	if err := pch.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// An Exchange on the abandoned handle must not hang and must report the
	// abandonment rather than a session.
	done := make(chan struct{})
	go func() {
		_, _ = pch.Exchange(link.PunchReq{Token: "t"})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(relaySetupTimeout + 3*time.Second):
		t.Fatal("Exchange on an early-closed punch hung")
	}

	// Release the gate and wait for the canceled background setup to finish;
	// it must not open a session on the relay.
	proxy.release()
	select {
	case <-pch.(*asyncPunch).ready:
	case <-time.After(5 * time.Second):
		t.Fatal("abandoned StartPunch background setup did not finish")
	}
	if n := fr.session.Load(); n != 0 {
		t.Fatalf("an early-closed StartPunch opened %d relay session(s), want 0", n)
	}

	// The shared *ssh.Client must survive the abandonment: a fresh punch on the
	// same client succeeds.
	p2, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch after the abandoned one: %v", err)
	}
	defer p2.Close()
	got, err := p2.Exchange(link.PunchReq{Token: "t2"})
	if err != nil {
		t.Fatalf("Exchange after the abandoned punch: %v", err)
	}
	if !got.OK {
		t.Fatalf("punch resp = %+v, want OK", got)
	}
}

// TestRelayClientAbandonedSignalingKeepsSharedStream: a signaling request the
// caller abandons — its context ends because the race moved on to the fallback
// stream — must not take the shared connection down with it.
//
// The transport's watchdog closes the abandoned session, and that local
// teardown fails the read exactly like a dead connection does. Reading it as
// one drops the cached client, and the client is shared: the fallback stream
// opened moments earlier on the same client dies with it, so the caller's
// bytes (here the echo of what it wrote) never come back.
func TestRelayClientAbandonedSignalingKeepsSharedStream(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: newTestPool(t)})

	rw, err := c.DialRelay(context.Background())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()

	// The fake relay answers only `punch`, so `relay <target>` stays in flight
	// until the caller abandons it: the state the race leaves behind when it
	// picks the central relay while the peer-relay signaling is still pending.
	sctx, scancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Relay(sctx, link.RelayReq{Version: 1})
		done <- err
	}()
	// Wait until the relay has read the signaling request (so the client is
	// blocked waiting for the unanswered response).
	select {
	case <-fr.signalReqSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("the signaling request never reached the relay")
	}
	scancel()
	if err := <-done; !errors.Is(err, errSessionAbandoned) {
		t.Fatalf("Relay on an abandoned session: err = %v, want %v", err, errSessionAbandoned)
	}

	// The stream opened before the abandonment must still carry bytes: the
	// server's banner and the echo of what we write.
	if _, err := rw.Write([]byte("hello\n")); err != nil {
		t.Fatalf("write to the live stream after the abandonment: %v", err)
	}
	const want = "SSH-2.0-fake\r\n" + "hello\n"
	got := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(rw, int64(len(want))))
		got <- string(b)
	}()
	select {
	case s := <-got:
		if s != want {
			t.Fatalf("live stream = %q, want %q", s, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the live stream stalled: the abandoned session dropped the shared connection")
	}
}

// TestSetupAbandonedStepKeepsSharedConnection: a setup step (NewSession,
// StdinPipe, …) cut short because the CALLER's context ended is an abandoned
// request, not a stalled connection. The client is shared with the live stream,
// so it must survive — the setup bound expiring is the other case and retires
// it (activeRefs-aware; see TestSetupTimeoutRetiresSharedConnection), while
// TestRelayClientRebuildsDeadConn covers the connection-level drop.
func TestSetupAbandonedStepKeepsSharedConnection(t *testing.T) {
	t.Parallel()
	pool := newTestPool(t)
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool})
	rc, err := c.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	// Pin the interleaving: the step is in flight, then the caller abandons.
	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	release := make(chan struct{})
	go func() {
		<-entered
		cancel()
	}()
	_, err = setup(c, ctx, rc, func() (struct{}, error) {
		close(entered)
		<-release // in flight when the context ends
		return struct{}{}, nil
	})
	close(release)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("setup on an abandoned step: err = %v, want context.Canceled", err)
	}
	if pool.cached(c.key) != rc {
		t.Fatal("an abandoned setup step dropped the shared connection")
	}
}

// TestSetupTimeoutRetiresSharedConnection: when a setup step's OWN bound
// expires while the caller's context is still live on a connection that also
// carries an active long-lived stream (activeRefs > 0), setup must retire the
// connection from the pool rather than hard-drop it — the shared stream keeps
// running until its pin releases, while the next call dials a fresh connection.
func TestSetupTimeoutRetiresSharedConnection(t *testing.T) {
	t.Parallel()
	pool := &RelayPool{setupTimeout: 80 * time.Millisecond}
	t.Cleanup(func() { _ = pool.Close() })
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool})
	rc, err := c.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	// Pin a live long-lived stream sharing the pooled connection.
	rc.acquire()
	defer rc.release()

	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	// No caller deadline: only the setup bound expires, so the shared
	// connection must be retired, not hard-dropped.
	_, err = setup(c, context.Background(), rc, func() (struct{}, error) {
		<-release // still in flight when the setup bound expires
		return struct{}{}, nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("setup err = %v, want context.DeadlineExceeded", err)
	}

	rc.mu.Lock()
	retired, refs, closed := rc.retired, rc.activeRefs, rc.closed
	rc.mu.Unlock()
	if !retired || refs != 1 || closed {
		t.Fatalf("rc state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
	}
	if pool.cached(c.key) == rc {
		t.Fatal("setup timeout left the retired connection cached in the pool")
	}
}

// TestRelayClientAbandonedPunchKeepsSharedConnection: a punch whose caller
// cancels the context while waiting for the response must unblock promptly and
// must NOT drop the shared pooled connection.
func TestRelayClientAbandonedPunchKeepsSharedConnection(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, relayBannerBackend)
	fr.hangPunch.Store(true)
	pool := newTestPool(t)
	c := NewRelayClient(RelayClientConfig{Relay: fr.addr, Target: "gpu.tunn", Port: "22", Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool})

	// Warm and pin the shared connection.
	rc, err := c.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		p, err := c.StartPunch(ctx)
		if err != nil {
			done <- err
			return
		}
		_, err = p.Exchange(link.PunchReq{Token: "t"})
		done <- err
	}()

	// Wait for the punch request to reach the relay (so the client is blocked
	// on the unanswered node) before abandoning it.
	select {
	case <-fr.signalReqSeen:
	case <-time.After(5 * time.Second):
		t.Fatal("the punch request never reached the relay")
	}
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, errSessionAbandoned) {
			t.Fatalf("punch on an abandoned session: err = %v, want %v", err, errSessionAbandoned)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a canceled punchSession did not unblock")
	}

	if pool.cached(c.key) != rc {
		t.Fatal("an abandoned punch session dropped the shared connection")
	}
}

// ── end-to-end Run tests through the in-process transport ────────────────────

// TestRunInProcessDirectWins is TestRunDirect with the embedded transport: the
// caller has no stock ssh to exec, yet the direct QUIC link wins and the relay
// channel is never opened (zero relay bytes).
//
// The win is pinned by behaviour, not by the clock. HeadStart keeps the relay
// fallback ineligible long enough for a healthy direct link to settle, so a run
// that returns with fr.opened == 0 (and the raw "hello" echo, not the relay
// banner) proves the direct link won the race without the relay ever serving as
// a data path. A wall-clock bound here would measure host CPU contention as
// much as the dial, and reds the test under load while the link is healthy.
func TestRunInProcessDirectWins(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := link.PunchResp{OK: true, HostKey: node.hostKeyLine, Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}}}
	fr := startFakeRelay(t, resp, relayBannerBackend)

	conn, err := dial.Dial(context.Background(), dial.Config{
		Relay: fr.addr, Target: "gpu.tunn", Port: "22", StunPrimary: "off",
		Log: io.Discard,
		// Defer the relay fallback far past a loopback direct handshake: the
		// ordering gate the assertions below rely on.
		HeadStart: 3 * time.Second,
		RelayTransport: NewRelayClient(RelayClientConfig{
			Relay: fr.addr, Target: "gpu.tunn", Port: "22",
			Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: newTestPool(t),
		}),
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	go func() {
		_, _ = io.WriteString(conn, "hello\n")
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	var out strings.Builder
	if _, err := io.Copy(&out, conn); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	// The relay's node stand-in sends an "SSH-2.0-fake" banner before echoing,
	// so a bare "hello\n" proves the bytes came over the direct link.
	if out.String() != "hello\n" {
		t.Fatalf("echo = %q, want %q", out.String(), "hello\n")
	}
	if n := fr.opened.Load(); n != 0 {
		t.Errorf("the relay fallback opened %d channel(s) on a direct link", n)
	}
}

// TestRunInProcessRelayFallback: an unreachable candidate falls back to the
// relay channel the embedded transport opens, and the node's banner plus the
// echoed bytes come back.
func TestRunInProcessRelayFallback(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := link.PunchResp{OK: true, HostKey: node.hostKeyLine, Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 1}}}
	fr := startFakeRelay(t, resp, relayBannerBackend)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := dial.Dial(ctx, dial.Config{
		Relay: fr.addr, Target: "gpu.tunn", Port: "22", StunPrimary: "off",
		Log:       io.Discard,
		HeadStart: 50 * time.Millisecond,
		RelayTransport: NewRelayClient(RelayClientConfig{
			Relay: fr.addr, Target: "gpu.tunn", Port: "22",
			Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: newTestPool(t),
		}),
	})
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer conn.Close()
	go func() {
		_, _ = io.WriteString(conn, "hello\n")
		if cw, ok := conn.(interface{ CloseWrite() error }); ok {
			_ = cw.CloseWrite()
		}
	}()
	var out strings.Builder
	if _, err := io.Copy(&out, conn); err != nil {
		t.Fatalf("Copy: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") || !strings.Contains(out.String(), "hello\n") {
		t.Fatalf("relay output = %q", out.String())
	}
	if fr.opened.Load() < 1 {
		t.Error("the relay fallback did not open a channel")
	}
}

// ── connection-rebuild tests (the network-change recovery the GUI needs) ─────

// killableProxy is a TCP forwarder in front of the fake relay whose every live
// connection can be severed at once, standing in for an interface change /
// airplane-mode window that kills the caller's established relay TCP.
type killableProxy struct {
	ln    net.Listener
	addr  string
	mu    sync.Mutex
	conns map[net.Conn]struct{}
	total int
}

func startKillableProxy(t *testing.T, upstream string) *killableProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &killableProxy{ln: ln, addr: ln.Addr().String(), conns: map[net.Conn]struct{}{}}
	t.Cleanup(func() {
		_ = ln.Close()
		p.killAll()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", upstream)
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns[c] = struct{}{}
			p.conns[u] = struct{}{}
			p.total++
			p.mu.Unlock()
			go func() { _, _ = io.Copy(u, c); _ = u.Close() }()
			go func() { _, _ = io.Copy(c, u); _ = c.Close() }()
		}
	}()
	return p
}

func (p *killableProxy) killAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *killableProxy) connTotal() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

// TestRelayClientRebuildsDeadConn: a network blip kills the cached relay
// connection, and the next StartPunch must drop the dead client, re-dial and
// succeed — the recovery a detached resume session needs to reattach. Without
// the rebuild this reds with "EOF" and exactly one relay connection opened, the
// embedded GUI transport reusing a dead client forever.
func TestRelayClientRebuildsDeadConn(t *testing.T) {
	t.Parallel()
	want := link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}
	fr := startFakeRelay(t, want, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := newTestPool(t)

	c := NewRelayClient(RelayClientConfig{
		Relay: proxy.addr, Target: "gpu.tunn", Port: "22",
		Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
	})

	p1, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("first StartPunch: %v", err)
	}
	if _, err := p1.Exchange(link.PunchReq{Token: "t1"}); err != nil {
		t.Fatalf("first Exchange: %v", err)
	}
	_ = p1.Close()
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay connections after the first punch = %d, want 1", got)
	}

	// The network blipped: every live connection to the relay is gone. Wait
	// deterministically for the cached ssh.Client to observe the close.
	rc := pool.cached(c.key)
	if rc == nil {
		t.Fatal("expected cached relayConn after first punch")
	}
	clientDead := make(chan struct{})
	go func() {
		_ = rc.client.Wait()
		close(clientDead)
	}()
	proxy.killAll()
	select {
	case <-clientDead:
	case <-time.After(5 * time.Second):
		t.Fatal("cached ssh.Client did not observe killed proxy connection")
	}

	done := make(chan error, 1)
	go func() {
		p2, err := c.StartPunch(context.Background())
		if err == nil {
			_, err = p2.Exchange(link.PunchReq{Token: "t2"})
			if p2 != nil {
				_ = p2.Close()
			}
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("StartPunch after the relay connection died: %v (the transport never re-dials; relay connections opened = %d)", err, proxy.connTotal())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("StartPunch after the relay connection died: hung (relay connections opened = %d)", proxy.connTotal())
	}
	if got := proxy.connTotal(); got < 2 {
		t.Fatalf("relay connections opened = %d, want a fresh re-dial", got)
	}
}

// TestRelayClientRefusalKeepsConn is the other half of the guard: a relay-level
// refusal (*ssh.OpenChannelError — an offline or denied node) is not a dead
// connection, so it must leave the shared connection in place. Invalidating
// here would turn one refused node into a re-dial storm, one SSH handshake per
// attempt.
func TestRelayClientRefusalKeepsConn(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	fr.refuseDirect.Store(true)
	proxy := startKillableProxy(t, fr.addr)

	c := NewRelayClient(RelayClientConfig{
		Relay: proxy.addr, Target: "gpu.tunn", Port: "22",
		Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: newTestPool(t),
	})

	// Establish the shared connection with a punch so the refusal below lands
	// on an already-cached client, not on a first dial.
	p, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	if _, err := p.Exchange(link.PunchReq{Token: "t1"}); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	_ = p.Close()
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay connections after the punch = %d, want 1", got)
	}

	for i := 0; i < 3; i++ {
		_, err := c.DialRelay(context.Background())
		if err == nil {
			t.Fatal("DialRelay accepted a channel the relay refused")
		}
		var oce *ssh.OpenChannelError
		if !errors.As(err, &oce) {
			t.Fatalf("DialRelay error = %v (%T), want *ssh.OpenChannelError", err, err)
		}
	}
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay connections opened = %d, want 1 (a relay-level refusal must not invalidate)", got)
	}
}

type trackingCloser struct {
	closed chan struct{}
	once   sync.Once
}

func newTrackingCloser() *trackingCloser {
	return &trackingCloser{closed: make(chan struct{})}
}

func (c *trackingCloser) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// TestSetupClosesLateCloser verifies that if fn completes with a valid
// io.Closer after the caller's context is cancelled or times out, setup closes
// it instead of leaking it.
func TestSetupClosesLateCloser(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		timeout time.Duration // 0 => cancel after fn starts
		wantErr error
	}{
		{"cancel", 0, context.Canceled},
		{"timeout", 20 * time.Millisecond, context.DeadlineExceeded},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pool := newTestPool(t)
			c := NewRelayClient(RelayClientConfig{Relay: "127.0.0.1:1", Target: "gpu.tunn", Port: "22", Pool: pool})

			var (
				ctx    context.Context
				cancel context.CancelFunc
			)
			entered := make(chan struct{})
			if tc.timeout == 0 {
				ctx, cancel = context.WithCancel(context.Background())
				go func() {
					<-entered
					cancel()
				}()
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), tc.timeout)
			}
			defer cancel()

			release := make(chan struct{})
			closer := newTrackingCloser()
			v, err := setup(c, ctx, nil, func() (*trackingCloser, error) {
				close(entered)
				<-release
				return closer, nil
			})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("setup err = %v, want %v", err, tc.wantErr)
			}
			if v != nil {
				t.Fatalf("setup returned non-nil value on %s: %v", tc.name, v)
			}

			close(release)
			select {
			case <-closer.closed:
			case <-time.After(2 * time.Second):
				t.Fatalf("late-completing closer was not closed after setup %s", tc.name)
			}
		})
	}
}

// TestRelayConnDead verifies relayConnDead classifies dead connections via
// typed errors (io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, syscall.EPIPE,
// syscall.ECONNRESET, syscall.ECONNABORTED, net.Error) rather than English
// substring matching, while leaving healthy-connection refusals and abandoned
// sessions intact.
func TestRelayConnDead(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"eof", io.EOF, true},
		{"wrapped_eof", fmt.Errorf("read: %w", io.EOF), true},
		{"unexpected_eof", io.ErrUnexpectedEOF, true},
		{"net_closed", net.ErrClosed, true},
		{"wrapped_net_closed", fmt.Errorf("write: %w", net.ErrClosed), true},
		{"epipe", syscall.EPIPE, true},
		{"wrapped_epipe", fmt.Errorf("write: %w", syscall.EPIPE), true},
		{"econnreset", syscall.ECONNRESET, true},
		{"wrapped_econnreset", fmt.Errorf("read: %w", syscall.ECONNRESET), true},
		{"econnaborted", syscall.ECONNABORTED, true},
		{"enotconn", syscall.ENOTCONN, true},
		{"wrapped_enotconn", fmt.Errorf("read: %w", syscall.ENOTCONN), true},
		{"net_op_error", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{"abandoned_session", errSessionAbandoned, false},
		{"abandoned_wrapping_closed", fmt.Errorf("%w: %v", errSessionAbandoned, net.ErrClosed), false},
		{"stalled_conn", errRelayConnStalled, true},
		{"stalled_wrapping_deadline", fmt.Errorf("%w: %w", errRelayConnStalled, context.DeadlineExceeded), true},
		{"open_channel_refusal", &ssh.OpenChannelError{Reason: ssh.Prohibited, Message: "offline"}, false},
		{"signal_refusal", link.NewSignalError(link.ErrCodeOffline, "gpu is offline"), false},
		// Plain English strings without typed errors must not trigger dead-conn classification.
		{"plain_string_broken_pipe", errors.New("broken pipe"), false},
		{"plain_string_conn_reset", errors.New("connection reset by peer"), false},
		{"plain_string_closed_conn", errors.New("use of closed network connection"), false},
	}
	for _, tc := range cases {
		if got := relayConnDead(tc.err); got != tc.want {
			t.Errorf("relayConnDead(%s: %v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// TestChannelPipeSetDeadline verifies that channelPipe (via transportConn)
// enforces SetDeadline on a stalled ssh.Channel Read and disarms the timer
// cleanly when SetDeadline(time.Time{}) is called.
func TestChannelPipeSetDeadline(t *testing.T) {
	t.Parallel()
	t.Run("unblocks-stalled-read", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		fr := startFakeRelay(t, link.PunchResp{}, func(c net.Conn) {
			defer c.Close()
			<-release
		})
		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(RelayClientConfig{
			Relay: fr.addr, Target: "gpu.tunn", Port: "22",
			Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
		})
		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		cp := rw.(*channelPipe)
		cp.now = clock.Now
		cp.afterFunc = clock.AfterFunc

		tc := newTransportConn(rw)
		if err := tc.SetDeadline(clock.Now().Add(60 * time.Millisecond)); err != nil {
			t.Fatalf("SetDeadline: %v", err)
		}

		done := make(chan error, 1)
		go func() {
			buf := make([]byte, 16)
			_, err := tc.Read(buf)
			done <- err
		}()

		clock.Advance(59 * time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("Read unblocked before 60ms deadline elapsed: %v", err)
		default:
		}

		clock.Advance(1 * time.Millisecond)
		select {
		case err := <-done:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("stalled channelPipe Read did not unblock when SetDeadline expired")
		}
	})

	t.Run("zero-disarms-deadline", func(t *testing.T) {
		t.Parallel()
		sendData := make(chan struct{})
		fr := startFakeRelay(t, link.PunchResp{}, func(c net.Conn) {
			defer c.Close()
			<-sendData
			_, _ = c.Write([]byte("hello\n"))
		})
		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(RelayClientConfig{
			Relay: fr.addr, Target: "gpu.tunn", Port: "22",
			Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
		})
		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()

		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		cp := rw.(*channelPipe)
		cp.now = clock.Now
		cp.afterFunc = clock.AfterFunc

		tc := newTransportConn(rw)
		if err := tc.SetDeadline(clock.Now().Add(60 * time.Millisecond)); err != nil {
			t.Fatalf("SetDeadline(arm): %v", err)
		}
		if err := tc.SetDeadline(time.Time{}); err != nil {
			t.Fatalf("SetDeadline(zero): %v", err)
		}

		// Advance well past the original 60ms deadline before sending data.
		clock.Advance(150 * time.Millisecond)
		close(sendData)

		buf := make([]byte, len("hello\n"))
		if _, err := io.ReadFull(tc, buf); err != nil {
			t.Fatalf("Read after disarmed deadline: %v", err)
		}
		if string(buf) != "hello\n" {
			t.Fatalf("Read = %q, want %q", buf, "hello\n")
		}
	})
}

// blackholeSSHChannel stands in for an ssh.Channel riding a blackholed TCP
// socket (e.g. after VPN teardown): Read, Write, and Close all block until
// test cleanup closes release.
type blackholeSSHChannel struct {
	readEntered  chan struct{}
	writeEntered chan struct{}
	closeEntered chan struct{}
	release      chan struct{}

	readOnce  sync.Once
	writeOnce sync.Once
	closeOnce sync.Once
}

func newBlackholeSSHChannel(t *testing.T) *blackholeSSHChannel {
	t.Helper()
	ch := &blackholeSSHChannel{
		readEntered:  make(chan struct{}),
		writeEntered: make(chan struct{}),
		closeEntered: make(chan struct{}),
		release:      make(chan struct{}),
	}
	t.Cleanup(func() { close(ch.release) })
	return ch
}

func (c *blackholeSSHChannel) Read([]byte) (int, error) {
	c.readOnce.Do(func() { close(c.readEntered) })
	<-c.release
	return 0, io.EOF
}

func (c *blackholeSSHChannel) Write([]byte) (int, error) {
	c.writeOnce.Do(func() { close(c.writeEntered) })
	<-c.release
	return 0, io.EOF
}

func (c *blackholeSSHChannel) Close() error {
	c.closeOnce.Do(func() { close(c.closeEntered) })
	<-c.release
	return nil
}

func (c *blackholeSSHChannel) CloseWrite() error { return nil }
func (c *blackholeSSHChannel) SendRequest(string, bool, []byte) (bool, error) {
	return false, nil
}
func (c *blackholeSSHChannel) Stderr() io.ReadWriter { return nil }

// TestChannelPipeBlackholeCloseUnblocksReadWrite verifies that Close on a
// channelPipe wrapping a blackholed ssh.Channel returns immediately, invokes
// onClose exactly once, and immediately unblocks concurrent Read and Write
// with net.ErrClosed.
func TestChannelPipeBlackholeCloseUnblocksReadWrite(t *testing.T) {
	t.Parallel()
	ch := newBlackholeSSHChannel(t)
	var onCloseCalls atomic.Int32
	p := newChannelPipe(ch, func() { onCloseCalls.Add(1) })

	readErrCh := make(chan error, 1)
	go func() {
		buf := make([]byte, 16)
		_, err := p.Read(buf)
		readErrCh <- err
	}()

	writeErrCh := make(chan error, 1)
	writeBuf := []byte("hello-blackhole")
	go func() {
		_, err := p.Write(writeBuf)
		writeErrCh <- err
	}()

	select {
	case <-ch.readEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("channel Read was not entered")
	}
	select {
	case <-ch.writeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("channel Write was not entered")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close err = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on blackholed ssh.Channel")
	}

	// Second Close must be a no-op and must not re-invoke onClose.
	if err := p.Close(); err != nil {
		t.Fatalf("second Close err = %v, want nil", err)
	}
	if got := onCloseCalls.Load(); got != 1 {
		t.Fatalf("onClose calls = %d, want 1", got)
	}

	select {
	case err := <-readErrCh:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Read err = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Read did not unblock after Close on blackholed channel")
	}

	select {
	case err := <-writeErrCh:
		if !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Write err = %v, want net.ErrClosed", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not unblock after Close on blackholed channel")
	}
	// Mutate caller's write buffer immediately after Write returns to verify
	// no data race with the still-blocked p.ch.Write goroutine under -race.
	writeBuf[0] = 'X'

	select {
	case <-ch.closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("underlying channel Close was not invoked asynchronously")
	}

	if err := p.CloseWrite(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("CloseWrite after Close = %v, want net.ErrClosed", err)
	}
}

// TestChannelPipeBlackholeSetDeadlineUnblocksReadWrite verifies that
// SetDeadline immediately unblocks concurrent Read and Write with
// os.ErrDeadlineExceeded even when ch.Read, ch.Write, and ch.Close are all
// blocked on a blackholed socket.
func TestChannelPipeBlackholeSetDeadlineUnblocksReadWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		deadline func() time.Time
	}{
		{"timer-expiry", func() time.Time { return time.Now().Add(30 * time.Millisecond) }},
		{"past-deadline", func() time.Time { return time.Now().Add(-time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ch := newBlackholeSSHChannel(t)
			p := newChannelPipe(ch, nil)

			readErrCh := make(chan error, 1)
			go func() {
				_, err := p.Read(make([]byte, 16))
				readErrCh <- err
			}()

			writeErrCh := make(chan error, 1)
			go func() {
				_, err := p.Write([]byte("hello"))
				writeErrCh <- err
			}()

			select {
			case <-ch.readEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("channel Read was not entered")
			}
			select {
			case <-ch.writeEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("channel Write was not entered")
			}

			if err := p.SetDeadline(tc.deadline()); err != nil {
				t.Fatalf("SetDeadline: %v", err)
			}

			select {
			case err := <-readErrCh:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Read did not unblock on SetDeadline")
			}

			select {
			case err := <-writeErrCh:
				if !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("Write err = %v, want os.ErrDeadlineExceeded", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("Write did not unblock on SetDeadline")
			}

			if err := p.CloseWrite(); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("CloseWrite after deadline = %v, want os.ErrDeadlineExceeded", err)
			}
		})
	}
}

// blackholeableSSHChannel delegates to an underlying net.Conn until blackhole()
// is called, after which Read, Write, and Close block until release is closed.
// This reproduces a relay channel that completed OPEN/OK and then had its TCP
// socket blackholed (e.g. VPN disabled) while the peer never delivers EOF.
type blackholeableSSHChannel struct {
	conn       net.Conn
	blackholed atomic.Bool
	release    chan struct{}
}

func newBlackholeableSSHChannel(t *testing.T, conn net.Conn) *blackholeableSSHChannel {
	t.Helper()
	ch := &blackholeableSSHChannel{
		conn:    conn,
		release: make(chan struct{}),
	}
	t.Cleanup(func() {
		close(ch.release)
		_ = conn.Close()
	})
	return ch
}

func (c *blackholeableSSHChannel) blackhole() { c.blackholed.Store(true) }

func (c *blackholeableSSHChannel) Read(b []byte) (int, error) {
	if c.blackholed.Load() {
		<-c.release
		return 0, io.EOF
	}
	n, err := c.conn.Read(b)
	if c.blackholed.Load() {
		<-c.release
		return 0, io.EOF
	}
	return n, err
}

func (c *blackholeableSSHChannel) Write(b []byte) (int, error) {
	if c.blackholed.Load() {
		<-c.release
		return 0, io.EOF
	}
	return c.conn.Write(b)
}

func (c *blackholeableSSHChannel) Close() error {
	if c.blackholed.Load() {
		<-c.release
		return nil
	}
	return c.conn.Close()
}

func (c *blackholeableSSHChannel) CloseWrite() error { return nil }
func (c *blackholeableSSHChannel) SendRequest(string, bool, []byte) (bool, error) {
	return false, nil
}
func (c *blackholeableSSHChannel) Stderr() io.ReadWriter { return nil }

// TestResumeClientSwapTransportFromBlackholedChannelPipe reproduces the VPN-off
// relay->direct upgrade deadlock: a live resume.Client riding a channelPipe has
// its underlying SSH channel blackholed, then SwapTransport installs a healthy
// direct transport. serveTransport must switch promptly without hanging on the
// blackholed channelPipe, and bidirectional data must flow over the new path.
func TestResumeClientSwapTransportFromBlackholedChannelPipe(t *testing.T) {
	t.Parallel()
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })

	relayClientRaw, relayServer := net.Pipe()
	t.Cleanup(func() { _ = relayServer.Close() })
	go mgr.Serve(relayServer)

	bhCh := newBlackholeableSSHChannel(t, relayClientRaw)
	relayPipe := newChannelPipe(bhCh, nil)
	relayTr := newTransportConn(relayPipe)

	var dialed atomic.Int32
	client, err := resume.NewClient(func() (net.Conn, error) {
		if dialed.Add(1) == 1 {
			return relayTr, nil
		}
		return nil, errors.New("unexpected redial")
	}, resume.ClientDefaults())
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	runDone := make(chan error, 1)
	go func() { runDone <- client.Run(ctx) }()
	t.Cleanup(func() {
		_ = client.Close()
		cancel()
		select {
		case <-runDone:
		case <-time.After(2 * time.Second):
		}
	})

	var serverConn *resume.VirtualConn
	acceptDone := make(chan error, 1)
	go func() {
		var err error
		serverConn, err = mgr.Accept()
		acceptDone <- err
	}()

	select {
	case <-client.Ready():
	case <-time.After(3 * time.Second):
		t.Fatal("resume.Client did not become ready on initial channelPipe")
	}
	select {
	case err := <-acceptDone:
		if err != nil {
			t.Fatalf("mgr.Accept: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("mgr.Accept did not return")
	}
	t.Cleanup(func() { _ = serverConn.Close() })

	clientConn := client.Conn()
	t.Cleanup(func() { _ = clientConn.Close() })

	// Verify the session is live on the relay channelPipe before blackholing.
	if _, err := clientConn.Write([]byte("before-swap")); err != nil {
		t.Fatalf("client Write before swap: %v", err)
	}
	buf := make([]byte, len("before-swap"))
	if _, err := io.ReadFull(serverConn, buf); err != nil {
		t.Fatalf("server Read before swap: %v", err)
	}
	if string(buf) != "before-swap" {
		t.Fatalf("server got %q, want %q", buf, "before-swap")
	}

	// Blackhole the relay channel (VPN off: Read/Write/Close all hang).
	bhCh.blackhole()

	// Upgrade to a healthy direct transport via SwapTransport.
	directClient, directServer := net.Pipe()
	t.Cleanup(func() {
		_ = directClient.Close()
		_ = directServer.Close()
	})
	go mgr.Serve(directServer)

	swapCtx, swapCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer swapCancel()
	if err := client.SwapTransport(swapCtx, directClient); err != nil {
		t.Fatalf("SwapTransport: %v", err)
	}

	// Bidirectional data must flow promptly over the swapped direct transport;
	// if serveTransport were wedged waiting on the blackholed channelPipe,
	// these reads/writes would hang until timeout.
	ioDone := make(chan error, 1)
	go func() {
		if _, err := clientConn.Write([]byte("after-swap-ping")); err != nil {
			ioDone <- fmt.Errorf("client Write after swap: %w", err)
			return
		}
		gotPing := make([]byte, len("after-swap-ping"))
		if _, err := io.ReadFull(serverConn, gotPing); err != nil {
			ioDone <- fmt.Errorf("server Read after swap: %w", err)
			return
		}
		if string(gotPing) != "after-swap-ping" {
			ioDone <- fmt.Errorf("server got %q, want %q", gotPing, "after-swap-ping")
			return
		}
		if _, err := serverConn.Write([]byte("after-swap-pong")); err != nil {
			ioDone <- fmt.Errorf("server Write after swap: %w", err)
			return
		}
		gotPong := make([]byte, len("after-swap-pong"))
		if _, err := io.ReadFull(clientConn, gotPong); err != nil {
			ioDone <- fmt.Errorf("client Read after swap: %w", err)
			return
		}
		if string(gotPong) != "after-swap-pong" {
			ioDone <- fmt.Errorf("client got %q, want %q", gotPong, "after-swap-pong")
			return
		}
		ioDone <- nil
	}()

	select {
	case err := <-ioDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("bidirectional data stalled after SwapTransport (serveTransport wedged on blackholed channelPipe)")
	}
}
