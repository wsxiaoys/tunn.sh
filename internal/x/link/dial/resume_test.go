package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/testing/natlab"
)

// softClose wraps a transport so Close half-closes the stream (FIN) instead of
// resetting the whole connection — the node's real quicStreamConn.Close shape.
type softClose struct{ net.Conn }

func (s softClose) Close() error {
	if cw, ok := s.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return s.Conn.Close()
}

// resumePeerSeam returns a learnPeer seam naming the node's single host
// candidate and asking for resume (or not).
func resumePeerSeam(key ed25519.PrivateKey, port int, wantResume bool) func(context.Context) (peer, error) {
	return func(context.Context) (peer, error) {
		return peer{
			resume:  wantResume,
			hostPub: key.Public().(ed25519.PublicKey),
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: port}},
		}, nil
	}
}

// echoAndOwn serves a node-side resume manager: every resume transport is fed
// to m.Serve, and the first opened session's bytes are echoed back. When owner
// is non-empty the session is tagged with it, so a test can revoke the session
// with m.CloseByOwner the way the node's setKeys does.
func echoAndOwn(m *resume.Manager, owner string) {
	go func() {
		vc, err := m.Accept()
		if err != nil {
			return
		}
		if owner != "" {
			m.AttachOwner(vc.SID(), owner)
		}
		buf := make([]byte, 4096)
		for {
			n, rerr := vc.Read(buf)
			if n > 0 {
				_, _ = vc.Write(buf[:n])
			}
			if rerr != nil {
				return
			}
		}
	}()
}

// connRecorder records transports accepted by a test node and exposes the first
// one so tests can sever it mid-session.
type connRecorder struct {
	mu    sync.Mutex
	conns []net.Conn
	onAdd func(n int)
}

func (r *connRecorder) add(c net.Conn) {
	r.mu.Lock()
	r.conns = append(r.conns, c)
	n := len(r.conns)
	r.mu.Unlock()
	if r.onAdd != nil {
		r.onAdd(n)
	}
}

func (r *connRecorder) serve(m *resume.Manager, c net.Conn) { r.add(c); _ = m.Serve(c) }

func (r *connRecorder) first() net.Conn {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.conns) == 0 {
		return nil
	}
	return r.conns[0]
}

func (r *connRecorder) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.conns)
}

type resumeRunHarness struct {
	mgr    *resume.Manager
	node   *testNode
	out    *bufWriter
	ctx    context.Context
	cancel context.CancelFunc
	done   chan error
}

// startResumeRun builds the shared resume Dial() fixture. cfg carries the
// per-test overrides (HeadStart, RelayTransport, newSocket, Probe,
// startRelayFn, OnLink, ...); the helper fills the fields every test shares.
func startResumeRun(t *testing.T, owner string, serve func(*resume.Manager, net.Conn), stdin io.Reader, cfg Config) *resumeRunHarness {
	t.Helper()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })
	echoAndOwn(mgr, owner)
	if serve == nil {
		serve = func(m *resume.Manager, c net.Conn) { _ = m.Serve(c) }
	}
	node := startTestNode(t, key, "", func(c net.Conn) { serve(mgr, c) })

	out := &bufWriter{}
	cfg.Relay, cfg.Target, cfg.Port = "relay", "gpu.tunn", "22"
	cfg.StunPrimary = "off"
	cfg.Log = io.Discard
	cfg.learnPeer = resumePeerSeam(key, node.Port, true)
	if cfg.startRelayFn == nil && cfg.RelayTransport == nil {
		cfg.startRelayFn = func(context.Context, chan<- *winner) {}
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	done := make(chan error, 1)
	go func() { done <- runDialSplice(ctx, cfg, stdin, out) }()
	return &resumeRunHarness{mgr: mgr, node: node, out: out, ctx: ctx, cancel: cancel, done: done}
}

// TestRunResumeEcho drives the resume path end to end over the direct QUIC leg:
// the caller's bytes are carried inside a resume session (its magic written on
// the raced transport) and the node's resume engine echoes them back. It proves
// the wiring from PunchResp.Resume to resume.Client to the byte pipe.
func TestRunResumeEcho(t *testing.T) {
	t.Parallel()
	h := startResumeRun(t, "", nil, strings.NewReader("hello-resume\n"), Config{
		HeadStart: 3 * time.Second,
	})

	if !h.out.waitFor(len("hello-resume\n"), 8*time.Second) {
		t.Fatalf("no resume echo; got %q", h.out.String())
	}
	h.cancel()
	<-h.done
	if got := h.out.String(); got != "hello-resume\n" {
		t.Fatalf("resume echo = %q, want %q", got, "hello-resume\n")
	}
}

// TestRunResumeReconnect drops the raced transport mid-session and proves the
// caller reattaches the SAME resume session over a fresh transport: output
// keeps flowing and the node's manager still holds exactly one session.
func TestRunResumeReconnect(t *testing.T) {
	t.Parallel()
	reattached := make(chan struct{})
	rec := &connRecorder{onAdd: func(n int) {
		if n == 2 {
			close(reattached)
		}
	}}
	pr, pw := io.Pipe()
	h := startResumeRun(t, "", rec.serve, pr, Config{
		HeadStart: 3 * time.Second,
	})

	if _, err := pw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("first\n"), 8*time.Second) {
		t.Fatalf("no first echo; got %q", h.out.String())
	}

	// Sever the live transport; the resume engine must reconnect and reattach.
	first := rec.first()
	if first == nil {
		t.Fatal("no transport was recorded")
	}
	_ = first.Close()

	// Wait deterministically for the client to open the replacement transport.
	select {
	case <-reattached:
	case <-time.After(8 * time.Second):
		t.Fatal("client did not open a replacement transport after disconnect")
	}
	if _, err := pw.Write([]byte("second\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("first\nsecond\n"), 8*time.Second) {
		t.Fatalf("no post-reconnect echo; got %q", h.out.String())
	}
	if n := h.mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1 (reattach, not a fresh session)", n)
	}
	h.cancel()
	<-h.done
}

// TestRunResumeRedialDefersRouteReport proves a resume redial parks its
// Config.OnRoute publication until reattach succeeds, and emitLink(true)
// publishes the new route strictly BEFORE calling OnLink(true): no OnRoute event
// fires between link-down and the link-up flush, and the settled route appears
// immediately prior to OnLink(true).
func TestRunResumeRedialDefersRouteReport(t *testing.T) {
	t.Parallel()

	type ev struct {
		isLink bool
		up     bool
		route  link.Route
	}

	var (
		mu             sync.Mutex
		events         []ev
		sawInitialUp   bool
		sawDown        bool
		sawUpAfterDown bool
	)
	initialUpCh := make(chan struct{})
	upAfterDownCh := make(chan struct{})

	reattached := make(chan struct{})
	rec := &connRecorder{onAdd: func(n int) {
		if n == 2 {
			close(reattached)
		}
	}}

	pr, pw := io.Pipe()
	h := startResumeRun(t, "", rec.serve, pr, Config{
		HeadStart: 3 * time.Second,
		OnLink: func(up bool) {
			mu.Lock()
			events = append(events, ev{isLink: true, up: up})
			if up && !sawInitialUp {
				sawInitialUp = true
				close(initialUpCh)
			} else if !up && sawInitialUp {
				sawDown = true
			} else if up && sawDown && !sawUpAfterDown {
				sawUpAfterDown = true
				close(upAfterDownCh)
			}
			mu.Unlock()
		},
		OnRoute: func(rt link.Route) {
			mu.Lock()
			events = append(events, ev{isLink: false, route: rt})
			mu.Unlock()
		},
	})

	if _, err := pw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("first\n"), 8*time.Second) {
		t.Fatalf("no first echo; got %q", h.out.String())
	}
	select {
	case <-initialUpCh:
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for initial OnLink(true)")
	}

	// Sever the live transport; the resume engine must redial and reattach.
	first := rec.first()
	if first == nil {
		t.Fatal("no transport was recorded")
	}
	_ = first.Close()

	select {
	case <-reattached:
	case <-time.After(8 * time.Second):
		t.Fatal("client did not open a replacement transport after disconnect")
	}
	if _, err := pw.Write([]byte("second\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("first\nsecond\n"), 8*time.Second) {
		t.Fatalf("no post-reconnect echo; got %q", h.out.String())
	}
	select {
	case <-upAfterDownCh:
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for OnLink(true) after post-redial reattach")
	}

	h.cancel()
	<-h.done

	mu.Lock()
	got := append([]ev(nil), events...)
	mu.Unlock()

	downIdx := -1
	for i, e := range got {
		if e.isLink && !e.up {
			downIdx = i
			break
		}
	}
	if downIdx < 0 {
		t.Fatalf("missing link-down event in %+v", got)
	}
	upIdx := -1
	for i := downIdx + 1; i < len(got); i++ {
		if got[i].isLink && got[i].up {
			upIdx = i
			break
		}
	}
	if upIdx < 0 {
		t.Fatalf("missing link-up event after downIdx=%d in %+v", downIdx, got)
	}
	if upIdx <= downIdx+1 {
		t.Fatalf("missing flushed OnRoute immediately before link-up (downIdx=%d, upIdx=%d, events=%+v)", downIdx, upIdx, got)
	}
	for i := downIdx + 1; i < upIdx-1; i++ {
		if !got[i].isLink {
			t.Fatalf("unexpected premature OnRoute(%+v) at idx %d between link-down (idx %d) and link-up flush (idx %d); events=%+v", got[i].route, i, downIdx, upIdx-1, got)
		}
	}
	flushEv := got[upIdx-1]
	if flushEv.isLink {
		t.Fatalf("expected OnRoute immediately before OnLink(true) at idx %d, got link event %+v; events=%+v", upIdx-1, flushEv, got)
	}
	if flushEv.route.Kind != "direct" {
		t.Fatalf("flushed pre-up route kind = %q, want %q; events=%+v", flushEv.route.Kind, "direct", got)
	}
}

// TestRunResumeDisabled proves TUNN_RESUME forces the exact legacy raw pipe
// even when the node advertises resume: the raw echo backend (which does not
// speak the resume protocol) round-trips the bytes verbatim, whereas a resume
// session would have sent the tunnres! magic and echoed it back mangled.
func TestRunResumeDisabled(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: "off", DisableResume: true,
		Log:          io.Discard,
		HeadStart:    3 * time.Second,
		learnPeer:    resumePeerSeam(key, node.Port, true),
		startRelayFn: func(context.Context, chan<- *winner) {},
	}, strings.NewReader("raw\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "raw\n" {
		t.Fatalf("raw echo = %q, want %q", out.String(), "raw\n")
	}
}

// TestRunResumeReattachRevoked proves the caller exits promptly when its session
// is revoked while detached: the transport is severed, the node-side manager
// then drops the session (as innerServer.setKeys does), and the reconnect's
// REATTACH is rejected with INVALID_SESSION, which is fatal — Run returns
// instead of retrying until the grace window.
func TestRunResumeReattachRevoked(t *testing.T) {
	t.Parallel()
	const owner = "ssh:revoked"
	rec := &connRecorder{}
	firstDone := make(chan struct{})
	revoked := make(chan struct{})
	var revokeOnce sync.Once
	releaseRevoked := func() { revokeOnce.Do(func() { close(revoked) }) }
	var served atomic.Int32
	pr, pw := io.Pipe()
	h := startResumeRun(t, owner, func(m *resume.Manager, c net.Conn) {
		n := served.Add(1)
		rec.add(c)
		if n > 1 {
			<-revoked
		}
		// Serve over a wrapper whose Close half-closes the stream instead of
		// resetting the whole QUIC connection: the sim's own Close tears the
		// connection down, which would discard the manager's frameInvalid
		// rejection before the client can read it.
		_ = m.Serve(softClose{c})
		if n == 1 {
			close(firstDone)
		}
	}, pr, Config{
		HeadStart: 3 * time.Second,
	})
	t.Cleanup(releaseRevoked)

	if _, err := pw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("first\n"), 8*time.Second) {
		t.Fatalf("no first echo; got %q", h.out.String())
	}

	// Sever the transport, wait for the node-side Serve call to detach the
	// session, and revoke it before releasing the client's immediate (0ms
	// first-detach) reconnect so REATTACH deterministically observes the
	// revoked state instead of reattaching first and receiving graceful CLOSE.
	first := rec.first()
	if first == nil {
		t.Fatal("no transport was recorded")
	}
	_ = first.Close()
	select {
	case <-firstDone:
	case <-time.After(5 * time.Second):
		t.Fatal("initial server transport did not detach after close")
	}
	if n := h.mgr.CloseByOwner(owner); n != 1 {
		t.Fatalf("CloseByOwner closed %d sessions, want 1", n)
	}
	releaseRevoked()

	select {
	case err := <-h.done:
		if !errors.Is(err, resume.ErrInvalidSession) {
			t.Fatalf("Run after revocation = %v, want ErrInvalidSession", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatalf("Run did not exit promptly after revocation; got %q (transports=%d, sessions=%d)", h.out.String(), rec.len(), h.mgr.SessionCount())
	}
}

// breakablePacketConn wraps a loopback net.PacketConn and, once broken, fails
// every WriteTo with ENOTCONN (mimicking an iOS/mobile UDP socket invalidated
// across suspend or Wi-Fi↔5G roaming).
type breakablePacketConn struct {
	net.PacketConn
	broken atomic.Bool
}

func (b *breakablePacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if b.broken.Load() {
		return 0, &net.OpError{Op: "write", Net: "udp", Err: syscall.ENOTCONN}
	}
	return b.PacketConn.WriteTo(p, addr)
}

func newFailingRelayTransport() *stubRelayTransport {
	return &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return nil, errors.New("relay disabled")
		},
		DialRelayFn: func(context.Context) (duplex, error) {
			return nil, errors.New("relay disabled")
		},
	}
}

// TestRunResumeRebindsBrokenUDPSocketOnRedial (R2) proves that when the initial
// UDP socket turns broken (ENOTCONN) after a disconnect, redial() rebinds a
// fresh UDP socket via newSocket and reattaches the same resume session over
// direct QUIC instead of staying wedged on the broken socket forever.
func TestRunResumeRebindsBrokenUDPSocketOnRedial(t *testing.T) {
	t.Parallel()
	rec := &connRecorder{}

	var (
		sockCount atomic.Int32
		firstSock *breakablePacketConn
		sockMu    sync.Mutex
	)
	newSocket := func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		n := sockCount.Add(1)
		if n == 1 {
			bp := &breakablePacketConn{PacketConn: pc}
			sockMu.Lock()
			firstSock = bp
			sockMu.Unlock()
			return bp, nil
		}
		return pc, nil
	}

	pr, pw := io.Pipe()
	h := startResumeRun(t, "", rec.serve, pr, Config{
		HeadStart:      300 * time.Millisecond,
		RelayTransport: newFailingRelayTransport(),
		newSocket:      newSocket,
	})

	if _, err := pw.Write([]byte("before-break\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("before-break\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", h.out.String())
	}

	// Simulate the UDP socket turning defunct (ENOTCONN) and severing the
	// first transport.
	sockMu.Lock()
	bp := firstSock
	sockMu.Unlock()
	if bp == nil {
		t.Fatal("first socket was never created")
	}
	firstConn := rec.first()
	if firstConn == nil {
		t.Fatal("no transport was recorded")
	}
	bp.broken.Store(true)
	_ = firstConn.Close()

	if _, err := pw.Write([]byte("after-rebind\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("before-break\nafter-rebind\n"), 5*time.Second) {
		t.Fatalf("failed to reattach over direct QUIC after UDP socket broke (newSocket calls=%d, got=%q)", sockCount.Load(), h.out.String())
	}
	if got := sockCount.Load(); got < 2 {
		t.Fatalf("newSocket calls = %d, want >= 2 (UDP socket must be rebound)", got)
	}
	if n := h.mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}
	h.cancel()
	<-h.done
}

// dummyPacketConn is an in-memory net.PacketConn whose ReadFrom blocks on a
// channel instead of an OS socket, keeping quic.Transport durably blocked in
// synctest bubbles and unblocking promptly on Close or SetReadDeadline.
type dummyPacketConn struct {
	closed chan struct{}
	once   sync.Once
}

func (d *dummyPacketConn) unblock() { d.once.Do(func() { close(d.closed) }) }
func (d *dummyPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-d.closed
	return 0, nil, net.ErrClosed
}
func (d *dummyPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) { return len(p), nil }
func (d *dummyPacketConn) Close() error                              { d.unblock(); return nil }
func (d *dummyPacketConn) LocalAddr() net.Addr                       { return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)} }
func (d *dummyPacketConn) SetDeadline(t time.Time) error             { return d.SetReadDeadline(t) }
func (d *dummyPacketConn) SetWriteDeadline(time.Time) error          { return nil }
func (d *dummyPacketConn) SetReadDeadline(t time.Time) error {
	if !t.IsZero() {
		d.unblock()
	}
	return nil
}

// TestRunResumeBlackholeRecoveryWithProbe (R3) proves that a silently
// blackholed live resume transport (no FIN/RST, no interface change) does NOT
// detach on its own quickly, and requires an explicit Probe trigger to sever
// within ProbeTimeout (~2s) and reattach well under DeadTimeout (15s).
func TestRunResumeBlackholeRecoveryWithProbe(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		key := testHostKey(t)
		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()
		echoAndOwn(mgr, "")

		var (
			mu      sync.Mutex
			firstBH *blackholeDuplex
			dials   int
		)
		startRelay := func(ctx context.Context, ch chan<- *winner) {
			c1, c2 := net.Pipe()
			go func() { _ = mgr.Serve(c2) }()
			mu.Lock()
			dials++
			n := dials
			var d duplex = pipeDuplex{c1}
			if n == 1 {
				bh := newBlackholeDuplex(d)
				firstBH = bh
				d = bh
			}
			mu.Unlock()
			ch <- &winner{kind: "relay", rw: d}
		}

		linkCh := make(chan bool, 16)
		probeCh := make(chan struct{})
		pr, pw := io.Pipe()
		defer pw.Close()
		defer pr.Close()
		out := &bufWriter{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- runDialSplice(ctx, Config{
				Relay: "relay", Target: "gpu.tunn", Port: "22",
				StunPrimary:    "off",
				Log:            io.Discard,
				HeadStart:      10 * time.Millisecond,
				OnLink:         func(up bool) { linkCh <- up },
				Probe:          probeCh,
				RelayTransport: newFailingRelayTransport(),
				newSocket:      func() (net.PacketConn, error) { return &dummyPacketConn{closed: make(chan struct{})}, nil },
				learnPeer: func(context.Context) (peer, error) {
					return peer{resume: true, hostPub: key.Public().(ed25519.PublicKey)}, nil
				},
				startRelayFn: startRelay,
			}, pr, out)
		}()

		if _, err := pw.Write([]byte("live\n")); err != nil {
			t.Fatal(err)
		}
		if !out.waitFor(len("live\n"), 5*time.Second) {
			t.Fatalf("no initial echo; got %q", out.String())
		}
		// Drain initial link up.
		select {
		case up := <-linkCh:
			if !up {
				t.Fatal("initial OnLink = false, want true")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for initial OnLink(true)")
		}

		// Silently blackhole transport #1 (no FIN/RST, no interface change).
		mu.Lock()
		bh := firstBH
		mu.Unlock()
		if bh == nil {
			t.Fatal("first transport not recorded")
		}
		bh.blackhole()

		// Without probing, a silent blackhole does NOT detach on its own quickly.
		select {
		case up := <-linkCh:
			t.Fatalf("unexpected OnLink(%v) before Probe on silent blackhole", up)
		case <-time.After(400 * time.Millisecond):
		}

		// Trigger Probe -> resume.Client.ProbeNow() severs after ProbeTimeout (~2s)
		// and redials a working transport well under DeadTimeout (15s).
		if _, err := pw.Write([]byte("after-blackhole\n")); err != nil {
			t.Fatal(err)
		}
		probeCh <- struct{}{}

		if !out.waitFor(len("live\nafter-blackhole\n"), 5*time.Second) {
			mu.Lock()
			n := dials
			mu.Unlock()
			t.Fatalf("silently blackholed transport did not recover after Probe within 5s (dials=%d, got=%q)", n, out.String())
		}
		if n := mgr.SessionCount(); n != 1 {
			t.Fatalf("node holds %d sessions, want 1", n)
		}
		cancel()
		<-done
	})
}

// TestRunResumeRebindUDPFailsFallsBackToRelay proves that if rebindUDP fails
// to bind a fresh UDP socket during redial, runner leaves r.pc/r.tr nil safely
// (no nil-pointer panic) and falls back to the relay cleanly.
func TestRunResumeRebindUDPFailsFallsBackToRelay(t *testing.T) {
	t.Parallel()
	rec := &connRecorder{}
	var (
		sockNum  atomic.Int32
		relayCnt atomic.Int32
	)
	newSocket := func() (net.PacketConn, error) {
		if sockNum.Add(1) == 1 {
			return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		}
		return nil, errors.New("simulated bind failure")
	}

	var h *resumeRunHarness
	ready := make(chan struct{})
	startRelay := func(ctx context.Context, ch chan<- *winner) {
		relayCnt.Add(1)
		c1, c2 := net.Pipe()
		go func() {
			<-ready
			_ = h.mgr.Serve(c2)
		}()
		ch <- &winner{kind: "relay", rw: pipeDuplex{c1}}
	}

	probeCh := make(chan struct{})
	pr, pw := io.Pipe()
	h = startResumeRun(t, "", rec.serve, pr, Config{
		HeadStart:    200 * time.Millisecond,
		Probe:        probeCh,
		newSocket:    newSocket,
		startRelayFn: startRelay,
	})
	close(ready)

	if _, err := pw.Write([]byte("one\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("one\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", h.out.String())
	}

	// Arm rebindNeeded via Probe. Sending twice on the unbuffered channel
	// deterministically proves probeOnNetworkChange finished handling the first
	// signal (setting rebindNeeded) and looped back to select.
	for i := 0; i < 2; i++ {
		select {
		case probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending probe signal %d", i+1)
		}
	}
	first := rec.first()
	if first == nil {
		t.Fatal("no initial direct transport recorded")
	}
	_ = first.Close()

	if _, err := pw.Write([]byte("two\n")); err != nil {
		t.Fatal(err)
	}
	if !h.out.waitFor(len("one\ntwo\n"), 6*time.Second) {
		t.Fatalf("did not recover via relay after failed UDP rebind (got=%q, relayCnt=%d)", h.out.String(), relayCnt.Load())
	}
	if relayCnt.Load() == 0 {
		t.Fatal("expected relay fallback after UDP rebind failure")
	}
	h.cancel()
	<-h.done
}

// TestRedialEarlyWinnerDefersRouteReport proves that when redial takes an early
// winner established during learnPeer (before a full race), it does NOT report
// the route via Config.OnRoute while the link is still down: the route KIND is
// set immediately (engine logic reads currentRouteKind back), but the OnRoute
// publication is parked until the link-up callback flushes it, so callers/UI
// observe the new path only once the transport is actually attached.
func TestRedialEarlyWinnerDefersRouteReport(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		routes []link.Route
	)
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var r *runner
	r = &runner{
		cfg: Config{
			Log: io.Discard,
			OnRoute: func(rt link.Route) {
				mu.Lock()
				routes = append(routes, rt)
				mu.Unlock()
			},
			learnPeer: func(ctx context.Context) (peer, error) {
				r.earlyW = &winner{
					kind: "direct-wan",
					rw:   pipeDuplex{c1},
					rtt:  14 * time.Millisecond,
				}
				return peer{resume: true}, nil
			},
		},
		upgradeKick: make(chan struct{}, 1),
	}
	defer r.shutdownUDP()

	conn, err := r.redial(context.Background())
	if err != nil {
		t.Fatalf("redial: %v", err)
	}
	defer conn.Close()

	// The route must NOT be published while the link is still down.
	mu.Lock()
	got := append([]link.Route(nil), routes...)
	mu.Unlock()
	if len(got) != 0 {
		t.Fatalf("OnRoute fired before link-up: %+v", got)
	}
	// The route KIND is still set immediately for engine logic that reads it back.
	if kind := r.currentRouteKind(); kind != "direct-wan" {
		t.Fatalf("currentRouteKind = %q, want %q (set immediately while parked)", kind, "direct-wan")
	}

	// The link-up callback publishes the parked route.
	r.flushParkedRoute()

	mu.Lock()
	got = append([]link.Route(nil), routes...)
	mu.Unlock()
	if len(got) != 1 || got[0].Kind != "direct-wan" || got[0].RTT != 14*time.Millisecond {
		t.Fatalf("OnRoute after link-up = %+v, want [{Kind:direct-wan RTT:14ms}]", got)
	}
}

type retireStaleStubTransport struct {
	stubRelayTransport
	mu      sync.Mutex
	cutoffs []time.Time
}

func (s *retireStaleStubTransport) RetireStalePool(before time.Time) {
	s.mu.Lock()
	s.cutoffs = append(s.cutoffs, before)
	s.mu.Unlock()
}

// TestRedialRebindsUDPAndRetiresStaleRelayPool proves that runner.redial:
//  1. Always rebinds the UDP socket even when no Probe/netmon signal preceded it.
//  2. Calls RetireStalePool with a non-zero detach cutoff timestamp.
//  3. Passes the same detach cutoff timestamp across subsequent backoff redials
//     in the same detach cycle so freshly dialed relay connections survive.
func TestRedialRebindsUDPAndRetiresStaleRelayPool(t *testing.T) {
	t.Parallel()
	tr := &retireStaleStubTransport{}

	var sockCount atomic.Int32
	newSocket := func() (net.PacketConn, error) {
		sockCount.Add(1)
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var r *runner
	r = &runner{
		cfg: Config{
			Log:          io.Discard,
			newSocket:    newSocket,
			startRelayFn: func(context.Context, chan<- *winner) {},
			learnPeer: func(ctx context.Context) (peer, error) {
				r.earlyW = &winner{
					kind: "direct",
					rw:   pipeDuplex{c1},
					rtt:  8 * time.Millisecond,
				}
				return peer{resume: true}, nil
			},
		},
		transport:    tr,
		upgradeKick:  make(chan struct{}, 1),
		udpTransport: udpTransport{newSocket: newSocket},
	}
	defer r.shutdownUDP()

	ctx := context.Background()
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	if sockCount.Load() != 1 {
		t.Fatalf("initial sockCount = %d, want 1", sockCount.Load())
	}

	beforeRedial := time.Now()
	conn, err := r.redial(ctx)
	if err != nil {
		t.Fatalf("redial: %v", err)
	}
	defer conn.Close()

	if got := sockCount.Load(); got != 2 {
		t.Fatalf("sockCount after redial without Probe = %d, want 2 (UDP must always rebind)", got)
	}
	tr.mu.Lock()
	if len(tr.cutoffs) != 1 {
		tr.mu.Unlock()
		t.Fatalf("RetireStalePool calls = %d, want 1", len(tr.cutoffs))
	}
	firstCutoff := tr.cutoffs[0]
	tr.mu.Unlock()
	if firstCutoff.IsZero() || firstCutoff.Before(beforeRedial.Add(-time.Second)) {
		t.Fatalf("first RetireStalePool cutoff = %v, want >= %v", firstCutoff, beforeRedial)
	}

	// A second redial in the same detach cycle must pass the same cutoff so
	// connections dialed after detach survive backoff retries.
	conn2, err := r.redial(ctx)
	if err != nil {
		t.Fatalf("second redial in same detach cycle: %v", err)
	}
	defer conn2.Close()

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if len(tr.cutoffs) != 2 {
		t.Fatalf("RetireStalePool calls after second redial = %d, want 2", len(tr.cutoffs))
	}
	if !tr.cutoffs[1].Equal(firstCutoff) {
		t.Fatalf("second RetireStalePool cutoff = %v, want %v (same detach cycle)", tr.cutoffs[1], firstCutoff)
	}
}

// TestRedialWithReasonRetireStalePoolPolicy verifies that redialWithReason:
//  1. Skips RetireStalePool when dropErr is resume.ErrSessionTableFull (direct
//     or wrapped), since the relay/signal path is healthy.
//  2. Still calls RetireStalePool on a normal transport drop or nil dropErr.
//  3. Logs the failure reason in the debug log line when dropErr is non-nil.
func TestRedialWithReasonRetireStalePoolPolicy(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		dropErr     error
		wantRetire  int
		wantLogPart string
	}{
		{
			name:        "session table full",
			dropErr:     resume.ErrSessionTableFull,
			wantRetire:  0,
			wantLogPart: "resume: transport dropped (resume: server session table full); reconnecting",
		},
		{
			name:        "wrapped session table full",
			dropErr:     fmt.Errorf("open rejected: %w", resume.ErrSessionTableFull),
			wantRetire:  0,
			wantLogPart: "resume: transport dropped (open rejected: resume: server session table full); reconnecting",
		},
		{
			name:        "normal transport drop",
			dropErr:     errors.New("read: EOF"),
			wantRetire:  1,
			wantLogPart: "resume: transport dropped (read: EOF); reconnecting",
		},
		{
			name:        "nil drop reason",
			dropErr:     nil,
			wantRetire:  1,
			wantLogPart: "resume: transport dropped; reconnecting",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := &retireStaleStubTransport{}
			var buf bytes.Buffer
			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()

			var r *runner
			r = &runner{
				cfg: Config{
					Log:          &buf,
					Debug:        true,
					startRelayFn: func(context.Context, chan<- *winner) {},
					learnPeer: func(ctx context.Context) (peer, error) {
						r.earlyW = &winner{
							kind: "direct",
							rw:   pipeDuplex{c1},
							rtt:  8 * time.Millisecond,
						}
						return peer{resume: true}, nil
					},
				},
				transport:   tr,
				upgradeKick: make(chan struct{}, 1),
			}

			conn, err := r.redialWithReason(context.Background(), tc.dropErr)
			if err != nil {
				t.Fatalf("redialWithReason(%v): %v", tc.dropErr, err)
			}
			defer conn.Close()

			tr.mu.Lock()
			gotRetire := len(tr.cutoffs)
			tr.mu.Unlock()
			if gotRetire != tc.wantRetire {
				t.Fatalf("RetireStalePool calls = %d, want %d", gotRetire, tc.wantRetire)
			}
			if !strings.Contains(buf.String(), tc.wantLogPart) {
				t.Fatalf("debug log = %q, want substring %q", buf.String(), tc.wantLogPart)
			}
		})
	}
}

type gatedRelayCall struct {
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
	rw      duplex
	err     error
}

func newGatedRelayTransport(calls []*gatedRelayCall) *stubRelayTransport {
	var (
		mu  sync.Mutex
		idx int
	)
	return &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return nil, errors.New("unused")
		},
		DialRelayFn: func(context.Context) (duplex, error) {
			mu.Lock()
			i := idx
			idx++
			call := calls[i]
			mu.Unlock()
			close(call.entered)
			<-call.release
			close(call.exited)
			return call.rw, call.err
		},
	}
}

// TestRacePerRaceCounterAndSeqIsolation proves that a delayed goroutine from an
// earlier race finishing after a new race starts neither closes the new race's
// counter prematurely ("no path") nor steals its chosen winner.
func TestRacePerRaceCounterAndSeqIsolation(t *testing.T) {
	t.Parallel()

	newGatedCall := func(rw duplex, err error) *gatedRelayCall {
		return &gatedRelayCall{
			entered: make(chan struct{}),
			release: make(chan struct{}),
			exited:  make(chan struct{}),
			rw:      rw,
			err:     err,
		}
	}
	waitCh := func(t *testing.T, ch <-chan struct{}, msg string) {
		t.Helper()
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal(msg)
		}
	}
	waitErr := func(t *testing.T, ch <-chan error, msg string) error {
		t.Helper()
		select {
		case err := <-ch:
			return err
		case <-time.After(2 * time.Second):
			t.Fatal(msg)
			return nil
		}
	}
	startAndCancelRace1 := func(t *testing.T, r *runner, call1 *gatedRelayCall) {
		t.Helper()
		ctx1, cancel1 := context.WithCancel(context.Background())
		err1Ch := make(chan error, 1)
		go func() {
			_, err := r.race(ctx1, peer{})
			err1Ch <- err
		}()
		waitCh(t, call1.entered, "race 1 DialRelay never started")
		cancel1()
		if err := waitErr(t, err1Ch, "race 1 did not exit on cancel"); !errors.Is(err, context.Canceled) {
			t.Fatalf("race 1 err = %v, want context.Canceled", err)
		}
	}

	for _, lateWin := range []bool{false, true} {
		name := "late_finish_error"
		if lateWin {
			name = "late_winner_rejected"
		}
		t.Run(name, func(t *testing.T) {
			lateC1, lateC2 := net.Pipe()
			defer lateC1.Close()
			defer lateC2.Close()
			winC1, winC2 := net.Pipe()
			defer winC1.Close()
			defer winC2.Close()

			call1 := newGatedCall(nil, errors.New("late dial error"))
			if lateWin {
				call1.rw = pipeDuplex{lateC1}
				call1.err = nil
			}
			win2 := pipeDuplex{winC1}
			call2 := newGatedCall(win2, nil)

			tr := newGatedRelayTransport([]*gatedRelayCall{call1, call2})
			r := &runner{
				cfg:       Config{Target: "gpu.tunn", Log: io.Discard, HeadStart: 10 * time.Millisecond, DisablePeerRelay: true},
				transport: tr,
			}

			// Race 1 enters DialRelay (launched=1, relayStarted=true), then cancels.
			startAndCancelRace1(t, r, call1)

			// Start Race 2 while Race 1's DialRelay goroutine is still blocked.
			type raceRes struct {
				w   *winner
				err error
			}
			ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel2()
			res2Ch := make(chan raceRes, 1)
			go func() {
				w, err := r.race(ctx2, peer{})
				res2Ch <- raceRes{w: w, err: err}
			}()
			waitCh(t, call2.entered, "race 2 DialRelay never started")

			// Release Race 1's delayed goroutine after Race 2 has fired relayStarted()
			// and has its own attempt in flight.
			close(call1.release)
			waitCh(t, call1.exited, "race 1 DialRelay did not exit")

			// Race 2 must NOT exit prematurely with "no path" or accept the stale winner.
			select {
			case res := <-res2Ch:
				t.Fatalf("race 2 exited prematurely after late finish: w=%+v err=%v", res.w, res.err)
			case <-time.After(50 * time.Millisecond):
			}

			if lateWin {
				// Late winner from race 1 must have been closed on its dead raceRun.
				closedCh := make(chan error, 1)
				go func() {
					var b [1]byte
					_, err := lateC2.Read(b[:])
					closedCh <- err
				}()
				if err := waitErr(t, closedCh, "late winner from race 1 was not closed"); err == nil {
					t.Fatal("expected late winner from race 1 to be closed")
				}
			}

			close(call2.release)
			select {
			case res := <-res2Ch:
				if res.err != nil {
					t.Fatalf("race 2 err = %v, want nil", res.err)
				}
				if res.w == nil || res.w.rw != win2 {
					t.Fatalf("race 2 winner = %+v, want race 2's own winner", res.w)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("race 2 did not return its winner")
			}
		})
	}

	t.Run("late_relay_err_does_not_clobber", func(t *testing.T) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		trQUIC := &quic.Transport{Conn: pc}
		t.Cleanup(func() {
			_ = trQUIC.Close()
			_ = pc.Close()
		})

		synctest.Test(t, func(t *testing.T) {
			probeEntered := make(chan struct{})
			probeRelease := make(chan struct{})
			call1 := newGatedCall(nil, context.Canceled)
			call2 := newGatedCall(nil, errors.New("target offline"))
			tr := newGatedRelayTransport([]*gatedRelayCall{call1, call2})
			r := &runner{
				cfg:          Config{Target: "gpu.tunn", Log: io.Discard, HeadStart: 10 * time.Millisecond},
				transport:    tr,
				udpTransport: udpTransport{bundle: newTransportBundle(trQUIC, pc)},
				tlsx:         &tls.Config{},
				dialFn: func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
					close(probeEntered)
					<-probeRelease
					return nil, errors.New("probe failed")
				},
			}

			startAndCancelRace1(t, r, call1)

			ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel2()
			err2Ch := make(chan error, 1)
			go func() {
				_, err := r.race(ctx2, peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}}})
				err2Ch <- err
			}()

			waitCh(t, probeEntered, "race 2 probe never started")
			waitCh(t, call2.entered, "race 2 DialRelay never started")

			// Race 2's DialRelay fails first with "target offline" while its probe is
			// still in flight; wait for its raceRun to record relayErr.
			close(call2.release)
			waitCh(t, call2.exited, "race 2 DialRelay did not exit")
			eventually(t, 2*time.Second, "race 2 relayErr recorded", func() bool {
				run := r.curRun.Load()
				return run != nil && run.relayFailure() != nil
			})

			// Now Race 1's delayed DialRelay exits with context.Canceled: it must not
			// clobber Race 2's "target offline" error.
			close(call1.release)
			waitCh(t, call1.exited, "race 1 DialRelay did not exit")
			synctest.Wait()

			close(probeRelease)
			if err := waitErr(t, err2Ch, "race 2 did not finish"); err == nil || err.Error() != "target offline" {
				t.Fatalf("race 2 err = %v, want %q", err, "target offline")
			}
		})
	})
}

// TestHedgeFallbackPublishesRouteBeforeLinkUp proves that when a direct-wan
// session detaches after a blackhole (OnLink(false)) and ProbeNow's hedged
// relay dial wins recovery, commitHedgeFallback parks "relay" before
// setReattach triggers OnTransport(true), and emitLink(true) flushes
// OnRoute("relay") strictly BEFORE OnLink(true) — with zero stale "direct-wan"
// route emitted after link-down.
func TestHedgeFallbackPublishesRouteBeforeLinkUp(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(97)
		primary, secondary := natStunServers(w)
		key := testHostKey(t)

		nodeEP := w.Add("node", natlab.Public)
		defer nodeEP.Close()
		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()
		echoAndOwn(mgr, "")
		sim := startSim(t, key, "", nodeEP, nil, func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})
		defer sim.Close()

		var (
			epMu sync.Mutex
			eps  []*natlab.Endpoint
		)
		newEP := func() (net.PacketConn, error) {
			epMu.Lock()
			defer epMu.Unlock()
			ep := w.Add(fmt.Sprintf("caller-%d", len(eps)), natlab.Cone)
			eps = append(eps, ep)
			return ep, nil
		}
		defer func() {
			epMu.Lock()
			for _, ep := range eps {
				_ = ep.Close()
			}
			epMu.Unlock()
		}()

		type routeOrLink struct {
			isLink bool
			up     bool
			route  link.Route
		}
		var (
			evMu       sync.Mutex
			events     []routeOrLink
			sawInitUp  bool
			sawDown    bool
			sawRelayUp bool
			initUpCh   = make(chan struct{})
			linkDownCh = make(chan struct{})
			relayUpCh  = make(chan struct{})
			probeCh    = make(chan struct{})
			allowRelay atomic.Bool
			blackholed atomic.Bool
		)

		pr, pw := io.Pipe()
		out := &bufWriter{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			err := runDialSplice(ctx, Config{
				Relay: "relay", Target: "gpu.tunn", Port: "22",
				StunPrimary:           primary,
				StunSecondary:         secondary,
				HeadStart:             150 * time.Millisecond,
				UpgradeDelay:          30 * time.Second,
				ActiveMigrateTimeout:  50 * time.Millisecond,
				ActiveMigrateCooldown: -1,
				RelayTransport:        newFailingRelayTransport(),
				Probe:                 probeCh,
				Log:                   io.Discard,
				newSocket:             newEP,
				OnLink: func(up bool) {
					evMu.Lock()
					events = append(events, routeOrLink{isLink: true, up: up})
					if up && !sawInitUp {
						sawInitUp = true
						close(initUpCh)
					} else if !up && sawInitUp && !sawDown {
						sawDown = true
						close(linkDownCh)
					} else if up && sawDown && !sawRelayUp {
						sawRelayUp = true
						close(relayUpCh)
					}
					evMu.Unlock()
				},
				OnRoute: func(rt link.Route) {
					evMu.Lock()
					events = append(events, routeOrLink{isLink: false, route: rt})
					evMu.Unlock()
				},
				learnPeer: func(lctx context.Context) (peer, error) {
					if blackholed.Load() {
						// Block redial so ProbeNow's hedged dial owns recovery cleanly.
						<-lctx.Done()
						return peer{}, lctx.Err()
					}
					return peer{
						wan:     true,
						resume:  true,
						hostPub: key.Public().(ed25519.PublicKey),
						cands:   []link.Candidate{candOf("srflx", nodeEP.PublicAddr())},
					}, nil
				},
				startRelayFn: func(rctx context.Context, ch chan<- *winner) {
					if !allowRelay.Load() {
						return
					}
					// Wait until ProbeTimeout detaches the blackholed direct session
					// (OnLink(false)), then deliver the hedged relay connection before
					// hedgeDialTimeout expires.
					select {
					case <-linkDownCh:
					case <-rctx.Done():
						return
					}
					c, srv := net.Pipe()
					go func() { _ = mgr.Serve(softClose{srv}) }()
					select {
					case ch <- &winner{kind: "relay", rw: pipeDuplex{c}}:
					case <-rctx.Done():
						_ = c.Close()
					}
				},
			}, pr, out)
			_ = pr.Close()
			done <- err
		}()

		if _, err := pw.Write([]byte("before-hedge\n")); err != nil {
			t.Fatal(err)
		}
		if !out.waitFor(len("before-hedge\n"), 10*time.Second) {
			t.Fatalf("no initial direct-wan echo; got %q", out.String())
		}
		select {
		case <-initUpCh:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for initial OnLink(true)")
		}

		// Blackhole UDP, trigger ProbeNow, and wait for ProbeTimeout -> OnLink(false)
		// followed by hedged relay fallback -> OnRoute(relay) -> OnLink(true).
		allowRelay.Store(true)
		blackholed.Store(true)
		nodeEP.Blackhole(true)
		probeCh <- struct{}{}

		select {
		case <-relayUpCh:
		case <-time.After(15 * time.Second):
			evMu.Lock()
			got := append([]routeOrLink(nil), events...)
			evMu.Unlock()
			t.Fatalf("timed out waiting for hedged relay link-up; events=%+v", got)
		}

		if _, err := pw.Write([]byte("after-hedge\n")); err != nil {
			t.Fatal(err)
		}
		if !out.waitFor(len("before-hedge\nafter-hedge\n"), 10*time.Second) {
			t.Fatalf("no post-hedge echo; got %q", out.String())
		}

		if n := mgr.SessionCount(); n != 1 {
			t.Fatalf("node holds %d sessions, want 1", n)
		}

		_ = pw.Close()
		cancel()
		<-done

		evMu.Lock()
		got := append([]routeOrLink(nil), events...)
		evMu.Unlock()

		initRouteOK := false
		downIdx := -1
		for i, e := range got {
			if !e.isLink && e.route.Kind == "direct-wan" {
				initRouteOK = true
			}
			if e.isLink && !e.up {
				downIdx = i
				break
			}
		}
		if !initRouteOK || downIdx < 0 {
			t.Fatalf("expected initial direct-wan route before OnLink(false); events=%+v", got)
		}

		upIdx := -1
		for i := downIdx + 1; i < len(got); i++ {
			if got[i].isLink && got[i].up {
				upIdx = i
				break
			}
		}
		if upIdx < 0 {
			t.Fatalf("missing OnLink(true) after OnLink(false) at idx %d; events=%+v", downIdx, got)
		}
		if upIdx <= downIdx+1 {
			t.Fatalf("expected flushed OnRoute(relay) strictly before OnLink(true) (downIdx=%d, upIdx=%d, events=%+v)", downIdx, upIdx, got)
		}

		// No premature or stale route between link-down and the link-up flush.
		for i := downIdx + 1; i < upIdx-1; i++ {
			if !got[i].isLink {
				t.Fatalf("unexpected OnRoute(%+v) at idx %d before link-up flush; events=%+v", got[i].route, i, got)
			}
		}

		preUp := got[upIdx-1]
		if preUp.isLink || preUp.route.Kind != "relay" {
			t.Fatalf("event immediately before OnLink(true) = %+v, want OnRoute(relay); events=%+v", preUp, got)
		}

		// Zero stale direct/direct-wan routes anywhere after OnLink(false).
		for i := downIdx + 1; i < len(got); i++ {
			if !got[i].isLink && got[i].route.Kind != "relay" {
				t.Fatalf("stale non-relay route %+v emitted at idx %d after link-down; events=%+v", got[i].route, i, got)
			}
		}
	})
}

// TestRedialFastCentralRelaySkipsLearnAndPeerRelay verifies that
// redialWithReason recovers via central relay immediately without blocking on
// a slow/hanging learn() (5s timeout) or peer-relay signaling (600ms), parks
// the relay route, and kicks the background upgrade loop.
func TestRedialFastCentralRelaySkipsLearnAndPeerRelay(t *testing.T) {
	t.Parallel()
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var learnCalls atomic.Int32
	var peerRelayCalls atomic.Int32
	tr := &stubRelayTransport{
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			return pipeDuplex{c1}, nil
		},
		RelayFn: func(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
			peerRelayCalls.Add(1)
			<-ctx.Done()
			return link.RelayResp{}, ctx.Err()
		},
	}

	r := &runner{
		cfg: Config{
			Log: io.Discard,
			learnPeer: func(ctx context.Context) (peer, error) {
				learnCalls.Add(1)
				// Simulate a 5s hanging learn() that would otherwise stall redial.
				<-ctx.Done()
				return peer{}, ctx.Err()
			},
		},
		transport:   tr,
		upgradeKick: make(chan struct{}, 1),
	}
	defer r.shutdownUDP()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("redialWithReason: %v", err)
	}
	defer conn.Close()

	if elapsed > 500*time.Millisecond {
		t.Fatalf("redial took %s, want fast central-relay recovery (< 500ms)", elapsed)
	}
	if got := learnCalls.Load(); got != 0 {
		t.Fatalf("learnPeer called %d times, want 0 (central relay must not wait on learn)", got)
	}
	if got := peerRelayCalls.Load(); got != 0 {
		t.Fatalf("peer-relay signaling called %d times, want 0", got)
	}
	if kind := r.currentRouteKind(); kind != "relay" {
		t.Fatalf("currentRouteKind = %q, want %q", kind, "relay")
	}
	select {
	case <-r.upgradeKick:
	default:
		t.Fatal("upgradeKick was not signalled after central-relay redial")
	}
}

// TestRaceRedialSkipsPeerRelayAndWanWindow verifies that raceRedial starts the
// central relay immediately without waiting for wanWindow or peer-relay
// signaling when no local LAN candidate is present.
func TestRaceRedialSkipsPeerRelayAndWanWindow(t *testing.T) {
	t.Parallel()
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var peerRelayCalls atomic.Int32
	tr := &stubRelayTransport{
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			return pipeDuplex{c1}, nil
		},
		RelayFn: func(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
			peerRelayCalls.Add(1)
			<-ctx.Done()
			return link.RelayResp{}, ctx.Err()
		},
	}

	r := &runner{
		cfg: Config{
			Log:             io.Discard,
			WanWindow:       3 * time.Second,
			PeerRelayWindow: 2 * time.Second,
		},
		transport:   tr,
		upgradeKick: make(chan struct{}, 1),
	}
	defer r.shutdownUDP()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	start := time.Now()
	w, err := r.raceRedial(ctx, peer{
		wan:   true,
		cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}},
	})
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("raceRedial: %v", err)
	}
	defer w.rw.Close()

	if w.kind != "relay" {
		t.Fatalf("winner kind = %q, want %q", w.kind, "relay")
	}
	if elapsed > 500*time.Millisecond {
		t.Fatalf("raceRedial took %s, want < 500ms (must not block on wanWindow/peer-relay)", elapsed)
	}
	if got := peerRelayCalls.Load(); got != 0 {
		t.Fatalf("peer-relay signaling called %d times, want 0", got)
	}
}

// TestRedialWarmLANHeadStartBeatsRelay verifies that when lastPeer has a local
// LAN candidate and a cached TLS ticket, redialWithReason gives warm LAN a
// short head start and wins direct without even starting the central relay.
func TestRedialWarmLANHeadStartBeatsRelay(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	node := startTestNode(t, key, "", echoBackend)

	var relayDialed atomic.Int32
	tr := &stubRelayTransport{
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			relayDialed.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r := &runner{
		cfg: Config{
			Target:    "warm-lan-redial",
			Log:       io.Discard,
			HeadStart: 150 * time.Millisecond,
			Cache:     newMemCacheStore(),
		},
		transport:   tr,
		upgradeKick: make(chan struct{}, 1),
		resumeMode:  true,
		lastPeer: peer{
			hostPub: pub,
			resume:  true,
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
		},
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	// Seed the TLS ticket cache via one cold token dial so warm LAN can run 0-RTT.
	tok := newToken()
	seedTLS := r.directTLS(pub, tok, r.directFlags())
	seedW, err := r.dialWinner(ctx, link.Candidate{Type: "host", Host: "127.0.0.1", Port: node.Port}, "direct", tok, seedTLS, nil, false)
	if err != nil {
		t.Fatalf("seed direct dial: %v", err)
	}
	waitTicket(t, r.ticketCacheFor(pub))
	_ = seedW.rw.Close()

	conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
	if err != nil {
		t.Fatalf("redialWithReason: %v", err)
	}
	defer conn.Close()

	if kind := r.currentRouteKind(); kind != "direct" {
		t.Fatalf("currentRouteKind = %q, want %q", kind, "direct")
	}
	if got := relayDialed.Load(); got != 0 {
		t.Fatalf("central relay dialed %d times, want 0 (warm LAN should win during head start)", got)
	}
}

// TestRaceRedialImmediateRelayFailureStillDialsWanPunch verifies that when the
// central relay fails immediately inside raceRedial (fastRelay mode), cnt.done
// does not close prematurely before wanPunch probes are launched and can win.
func TestRaceRedialImmediateRelayFailureStillDialsWanPunch(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	node := startTestNode(t, key, "", echoBackend)

	tr := &stubRelayTransport{
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			return nil, errors.New("relay refused")
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	tok := newToken()
	r := &runner{
		cfg: Config{
			Target: "fast-relay-fallback",
			Log:    io.Discard,
		},
		transport:   tr,
		upgradeKick: make(chan struct{}, 1),
		token:       tok,
		tlsx:        nil,
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()
	r.tlsx = r.directTLS(pub, tok, r.directFlags())

	w, err := r.raceRedial(ctx, peer{
		wan:     true,
		hostPub: pub,
		cands:   []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}},
	})
	if err != nil {
		t.Fatalf("raceRedial failed despite reachable wanPunch candidate: %v", err)
	}
	defer w.rw.Close()
	if w.kind != "direct-wan" {
		t.Fatalf("winner kind = %q, want %q", w.kind, "direct-wan")
	}
}

// TestRedialFallsBackToLearnWhenCentralRelayFails verifies that when
// fastRedial's central relay fails (e.g. relay offline), redialWithReason falls
// back to learn() + raceRedial() and recovers over direct.
func TestRedialFallsBackToLearnWhenCentralRelayFails(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	node := startTestNode(t, key, "", echoBackend)

	var relayCalls atomic.Int32
	var learnCalls atomic.Int32
	tr := &stubRelayTransport{
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			relayCalls.Add(1)
			return nil, errors.New("relay offline")
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	var logBuf bufWriter
	r := &runner{
		cfg: Config{
			Target:         "offline-lan-fallback",
			Log:            &logBuf,
			Debug:          true,
			HeadStart:      100 * time.Millisecond,
			LANDialTimeout: 5 * time.Second,
			learnPeer: func(ctx context.Context) (peer, error) {
				learnCalls.Add(1)
				return peer{
					hostPub: pub,
					resume:  true,
					cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
				}, nil
			},
		},
		transport:   tr,
		upgradeKick: make(chan struct{}, 1),
		resumeMode:  true,
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
	if err != nil {
		t.Fatalf("redialWithReason failed on relay-offline fallback: %v\ndial log:\n%s", err, logBuf.String())
	}
	defer conn.Close()

	if got := relayCalls.Load(); got == 0 {
		t.Fatal("expected fastRedial to attempt central relay first")
	}
	if got := learnCalls.Load(); got != 1 {
		t.Fatalf("learnPeer calls = %d, want 1", got)
	}
	if kind := r.currentRouteKind(); kind != "direct" {
		t.Fatalf("currentRouteKind = %q, want %q", kind, "direct")
	}
}

type fakeRelayRefusalErr struct {
	msg string
}

func (e *fakeRelayRefusalErr) Error() string      { return e.msg }
func (e *fakeRelayRefusalErr) RelayRefused() bool { return true }

// TestRedialFailFastOnRelayTimeoutOrRefusal verifies that when fastRedial's
// central relay fails with a setup timeout (context.DeadlineExceeded) or an
// explicit relay-level refusal (RelayRefused() bool / definitiveRefusal),
// redialWithReason logs the failure and returns immediately to resume.Client
// instead of stacking another 5s learn() against the same relay.
func TestRedialFailFastOnRelayTimeoutOrRefusal(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "relay_timeout",
			err:  fmt.Errorf("dial relay: %w", context.DeadlineExceeded),
		},
		{
			name: "node_offline_relay_refused",
			err:  &fakeRelayRefusalErr{msg: "node-3.tunn: node is offline for 3s"},
		},
		{
			name: "definitive_refusal",
			err:  link.NewSignalError(link.ErrCodeDenied, "access revoked"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var relayCalls atomic.Int32
			var learnCalls atomic.Int32
			var logBuf bytes.Buffer

			tr := &stubRelayTransport{
				DialRelayFn: func(ctx context.Context) (duplex, error) {
					relayCalls.Add(1)
					return nil, tc.err
				},
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			r := &runner{
				cfg: Config{
					Target:    "fail-fast-target",
					Log:       &logBuf,
					Debug:     true,
					HeadStart: 50 * time.Millisecond,
					learnPeer: func(ctx context.Context) (peer, error) {
						learnCalls.Add(1)
						return peer{}, errors.New("learn should not be called")
					},
				},
				transport:   tr,
				upgradeKick: make(chan struct{}, 1),
				resumeMode:  true,
			}
			defer r.shutdownUDP()

			conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
			if conn != nil {
				_ = conn.Close()
				t.Fatalf("expected nil conn on fail-fast error, got %v", conn)
			}
			if !errors.Is(err, tc.err) {
				t.Fatalf("redialWithReason err = %v, want %v", err, tc.err)
			}
			if got := relayCalls.Load(); got != 1 {
				t.Fatalf("relayCalls = %d, want 1", got)
			}
			if got := learnCalls.Load(); got != 0 {
				t.Fatalf("learnCalls = %d, want 0 (should not fall through to learn)", got)
			}
			if !strings.Contains(logBuf.String(), "resume: fast redial relay failed") {
				t.Fatalf("expected debug log to contain fast redial failure, got:\n%s", logBuf.String())
			}
		})
	}
}

// TestRedialFailFastRecoversViaLastPeerDirectWithoutLearn verifies that when
// fastRedial's central relay fails with context.DeadlineExceeded or a relay
// refusal (e.g. node offline on relay) and r.lastPeer already has
// reachable direct candidates (even without a cached TLS ticket), redial recovers
// directly via r.lastPeer without calling learn() against the failing relay.
func TestRedialFailFastRecoversViaLastPeerDirectWithoutLearn(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		err  error
	}{
		{
			name: "relay_timeout",
			err:  fmt.Errorf("dial relay: %w", context.DeadlineExceeded),
		},
		{
			name: "node_offline_relay_refused",
			err:  &fakeRelayRefusalErr{msg: "node-3.tunn: node is offline for 3s"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			pub := key.Public().(ed25519.PublicKey)
			const tok = "known-direct-token"
			node := startTestNode(t, key, tok, echoBackend)

			var relayCalls atomic.Int32
			var learnCalls atomic.Int32
			tr := &stubRelayTransport{
				DialRelayFn: func(ctx context.Context) (duplex, error) {
					relayCalls.Add(1)
					return nil, tc.err
				},
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			r := &runner{
				cfg: Config{
					Target:    "direct-known-fallback",
					Log:       io.Discard,
					HeadStart: 50 * time.Millisecond,
					learnPeer: func(ctx context.Context) (peer, error) {
						learnCalls.Add(1)
						return peer{}, errors.New("learn should not be called")
					},
				},
				transport:   tr,
				upgradeKick: make(chan struct{}, 1),
				resumeMode:  true,
				lastPeer: peer{
					hostPub: pub,
					token:   tok,
					resume:  true,
					cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
				},
			}
			if err := r.initUDP(ctx, &r.waiter); err != nil {
				t.Fatalf("initUDP: %v", err)
			}
			defer r.shutdownUDP()

			conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
			if err != nil {
				t.Fatalf("redialWithReason failed to recover via lastPeer direct: %v", err)
			}
			defer conn.Close()

			if got := relayCalls.Load(); got != 1 {
				t.Fatalf("relayCalls = %d, want 1", got)
			}
			if got := learnCalls.Load(); got != 0 {
				t.Fatalf("learnCalls = %d, want 0 (should skip learn and try lastPeer direct)", got)
			}
			if kind := r.currentRouteKind(); kind != "direct" {
				t.Fatalf("currentRouteKind = %q, want %q", kind, "direct")
			}
			r.pathCtrl.mu.Lock()
			parked := r.pathCtrl.parkedRoute
			r.pathCtrl.mu.Unlock()
			if parked == nil || parked.kind != "direct" {
				t.Fatalf("parkedRoute = %+v, want non-nil direct route for OnRoute flush", parked)
			}
		})
	}
}

// TestRedialFailFastWithUnreachableLastPeerDoesNotDeadlock verifies that when
// fastRedial's central relay fails fast and r.lastPeer has unreachable direct
// candidates, redialKnownDirect is bounded by UpgradeWindow (never deadlocks
// waiting on cnt.done) and returns the original relay error without calling learn.
func TestRedialFailFastWithUnreachableLastPeerDoesNotDeadlock(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)

	// Bind and keep open a silent UDP socket that never replies so QUIC
	// handshakes time out rather than getting ICMP port unreachable.
	silentPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen silent udp: %v", err)
	}
	defer silentPC.Close()
	silentPort := silentPC.LocalAddr().(*net.UDPAddr).Port

	relayErr := &fakeRelayRefusalErr{msg: "node-3.tunn: node is offline for 3s"}
	var learnCalls atomic.Int32
	tr := &stubRelayTransport{
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			return nil, relayErr
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	r := &runner{
		cfg: Config{
			Target:        "unreachable-lastpeer",
			Log:           io.Discard,
			HeadStart:     30 * time.Millisecond,
			UpgradeWindow: 150 * time.Millisecond,
			learnPeer: func(ctx context.Context) (peer, error) {
				learnCalls.Add(1)
				return peer{}, errors.New("learn should not be called")
			},
		},
		transport:   tr,
		upgradeKick: make(chan struct{}, 1),
		resumeMode:  true,
		lastPeer: peer{
			hostPub: pub,
			token:   "stale-token",
			resume:  true,
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: silentPort}},
		},
	}
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	defer r.shutdownUDP()

	start := time.Now()
	conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
	elapsed := time.Since(start)
	if conn != nil {
		_ = conn.Close()
		t.Fatalf("expected nil conn, got %v", conn)
	}
	if !errors.Is(err, relayErr) {
		t.Fatalf("redialWithReason err = %v, want %v", err, relayErr)
	}
	if got := learnCalls.Load(); got != 0 {
		t.Fatalf("learnCalls = %d, want 0", got)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("redialWithReason took %s, want prompt bounded exit (< 2s)", elapsed)
	}
}

// TestFastRedialBoundsBlackholedRelay verifies that a silently blackholed
// central-relay TCP SYN (DialRelay blocking until ctx.Done) cannot wedge
// fastRedial indefinitely when the caller's session ctx has no deadline.
func TestFastRedialBoundsBlackholedRelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var dialCalls atomic.Int32
		tr := &stubRelayTransport{
			DialRelayFn: func(dctx context.Context) (duplex, error) {
				dialCalls.Add(1)
				<-dctx.Done()
				return nil, dctx.Err()
			},
		}
		r := &runner{
			cfg:         Config{Target: "blackhole-relay.tunn"},
			transport:   tr,
			upgradeKick: make(chan struct{}, 1),
			resumeMode:  true,
		}

		start := time.Now()
		conn, handled, err := r.fastRedial(ctx, ctx)
		elapsed := time.Since(start)
		if conn != nil {
			_ = conn.Close()
			t.Fatalf("expected nil conn, got %v", conn)
		}
		if !handled {
			t.Fatal("fastRedial handled = false, want true (fail-fast on relay timeout)")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("fastRedial err = %v, want context.DeadlineExceeded", err)
		}
		if dialCalls.Load() != 1 {
			t.Fatalf("DialRelay calls = %d, want 1", dialCalls.Load())
		}
		if elapsed < fastRedialRelayTimeout || elapsed > fastRedialRelayTimeout+time.Second {
			t.Fatalf("fastRedial elapsed = %s, want ~%s", elapsed, fastRedialRelayTimeout)
		}
	})
}

// TestRedialBoundsBlackholedLearn verifies that a silently blackholed learn()
// during redialWithReason (e.g. after a transient fastRedial relay error) is
// bounded by redialLearnTimeout rather than wedging until session/grace expiry:
// with empty lastPeer it returns context.DeadlineExceeded to resume.Client, and
// with cached lastPeer it falls through to cached candidates / raceRedial.
func TestRedialBoundsBlackholedLearn(t *testing.T) {
	t.Parallel()

	t.Run("empty_lastPeer_returns_deadline_exceeded", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var dialCalls atomic.Int32
			var learnCalls atomic.Int32
			tr := &stubRelayTransport{
				DialRelayFn: func(context.Context) (duplex, error) {
					dialCalls.Add(1)
					return nil, errors.New("transient relay error")
				},
			}
			r := &runner{
				cfg: Config{
					Target: "blackhole-learn-empty.tunn",
					Log:    io.Discard,
					learnPeer: func(lctx context.Context) (peer, error) {
						learnCalls.Add(1)
						<-lctx.Done()
						return peer{}, lctx.Err()
					},
				},
				transport: tr,
				udpTransport: udpTransport{
					newSocket: func() (net.PacketConn, error) {
						return nil, errors.New("no udp in synctest")
					},
				},
				upgradeKick: make(chan struct{}, 1),
				resumeMode:  true,
			}

			start := time.Now()
			conn, err := r.redialWithReason(ctx, errors.New("transport drop"))
			elapsed := time.Since(start)
			if conn != nil {
				_ = conn.Close()
				t.Fatalf("expected nil conn, got %v", conn)
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("redialWithReason err = %v, want context.DeadlineExceeded", err)
			}
			if dialCalls.Load() != 1 {
				t.Fatalf("DialRelay calls = %d, want 1", dialCalls.Load())
			}
			if learnCalls.Load() != 1 {
				t.Fatalf("learnPeer calls = %d, want 1", learnCalls.Load())
			}
			if elapsed < redialLearnTimeout || elapsed > redialLearnTimeout+time.Second {
				t.Fatalf("redialWithReason elapsed = %s, want ~%s", elapsed, redialLearnTimeout)
			}
		})
	})

	t.Run("cached_lastPeer_falls_through_to_raceRedial", func(t *testing.T) {
		t.Parallel()
		pub := testHostKey(t).Public().(ed25519.PublicKey)
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			c1, c2 := net.Pipe()
			defer c2.Close()

			var dialCalls atomic.Int32
			var learnCalls atomic.Int32
			var directCalls atomic.Int32
			var dialedAddr atomic.Value
			tr := &stubRelayTransport{
				DialRelayFn: func(context.Context) (duplex, error) {
					if dialCalls.Add(1) == 1 {
						return nil, errors.New("transient relay error")
					}
					return pipeDuplex{c1}, nil
				},
			}
			r := &runner{
				cfg: Config{
					Target:    "blackhole-learn-cached.tunn",
					Log:       io.Discard,
					HeadStart: 10 * time.Millisecond,
					learnPeer: func(lctx context.Context) (peer, error) {
						learnCalls.Add(1)
						<-lctx.Done()
						return peer{}, lctx.Err()
					},
				},
				transport: tr,
				udpTransport: udpTransport{
					newSocket: func() (net.PacketConn, error) {
						return nil, errors.New("no udp in synctest")
					},
				},
				dialFn: func(_ context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
					directCalls.Add(1)
					dialedAddr.Store(addr.String())
					return nil, errors.New("direct unreachable")
				},
				upgradeKick: make(chan struct{}, 1),
				resumeMode:  true,
				lastPeer: peer{
					hostPub: pub,
					resume:  true,
					cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9999}},
				},
			}

			start := time.Now()
			conn, err := r.redialWithReason(ctx, errors.New("transport drop"))
			elapsed := time.Since(start)
			if err != nil {
				t.Fatalf("redialWithReason err = %v, want fallback recovery via raceRedial", err)
			}
			if conn == nil {
				t.Fatal("redialWithReason returned nil conn")
			}
			_ = conn.Close()
			if learnCalls.Load() != 1 {
				t.Fatalf("learnPeer calls = %d, want 1", learnCalls.Load())
			}
			if directCalls.Load() != 1 {
				t.Fatalf("cached direct dialFn calls = %d, want 1", directCalls.Load())
			}
			if got, _ := dialedAddr.Load().(string); got != "127.0.0.1:9999" {
				t.Fatalf("cached direct dialed addr = %q, want %q", got, "127.0.0.1:9999")
			}
			if dialCalls.Load() != 2 {
				t.Fatalf("DialRelay calls = %d, want 2 (fastRedial + raceRedial)", dialCalls.Load())
			}
			if elapsed < redialLearnTimeout || elapsed > redialLearnTimeout+time.Second {
				t.Fatalf("redialWithReason elapsed = %s, want ~%s", elapsed, redialLearnTimeout)
			}
		})
	})
}

func TestOfflineRelayRedialAgainstRealListener(t *testing.T) {
	t.Parallel()

	startRealListener := func(t *testing.T, key ed25519.PrivateKey, room string) *listener.Listener {
		t.Helper()
		dl, err := listener.New(listener.Config{
			HostKey:     key,
			Stun:        listener.StunConfig{Primary: "off"},
			DisableMDNS: true,
			Log:         io.Discard,
			OnStream: func(_ context.Context, c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			},
		})
		if err != nil {
			t.Fatalf("listener.New: %v", err)
		}
		if room != "" {
			dl.SetRoom(room, "node")
		}
		dlCtx, dlCancel := context.WithCancel(context.Background())
		go dl.Start(dlCtx)
		t.Cleanup(func() {
			dlCancel()
			_ = dl.Close()
		})
		return dl
	}

	t.Run("redialKnownDirect_uses_ticket_SNI_across_srflx_during_relay_outage", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		dl := startRealListener(t, key, "")
		cacheStore := newMemCacheStore()

		// 1. Mint a real TLS 1.3 session ticket into cacheStore via a registered punch token.
		const seedTok = "seed-offline-ticket-tok"
		dl.HandlePunch(context.Background(), link.PunchReq{Token: seedTok})
		seeder := newPeerRelayRunner(t, Config{Target: "x", Cache: cacheStore}, newFailingRelayTransport())
		seeder.resumeMode = true
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 5*time.Second)
		wSeed, err := seeder.dialWinner(seedCtx, link.Candidate{Type: "host", Host: "127.0.0.1", Port: dl.Port()}, "direct", seedTok, pinTLSDirectCached(pub, seedTok, link.DirectFlagResume, seeder.ticketCacheFor(pub)), nil, false)
		seedCancel()
		if err != nil {
			t.Fatalf("seed dial: %v", err)
		}
		// Wait briefly for NewSessionTicket to land in cacheStore.
		eventually(t, 2*time.Second, "TLS session ticket cached", func() bool {
			return seeder.ticketCacheFor(pub).hasTicket()
		})
		wSeed.close()

		// 2. Now relay is completely offline (NO punch token registered on listener).
		//    lastPeer holds an srflx candidate with p.token == "".
		r := newPeerRelayRunner(t, Config{
			Target:        "offline-node.tunn",
			Cache:         cacheStore,
			UpgradeWindow: 3 * time.Second,
		}, newFailingRelayTransport())
		r.resumeMode = true
		r.token = newToken() // unregistered random token!
		r.lastPeer = peer{
			hostPub: pub,
			resume:  true,
			wan:     true,
			cands:   []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: dl.Port()}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, ok, err := r.redialKnownDirect(ctx, ctx)
		if err != nil || !ok || conn == nil {
			t.Fatalf("redialKnownDirect = (conn=%v, ok=%v, err=%v), want live direct conn via ticket SNI", conn, ok, err)
		}
		defer conn.Close()
		if r.currentRouteKind() != "direct-wan" {
			t.Fatalf("routeKind = %q, want direct-wan", r.currentRouteKind())
		}
	})

	t.Run("redialWithReason_uses_LANAuthToken_when_no_ticket_and_relay_offline", func(t *testing.T) {
		t.Parallel()
		const room = "offline-lan-room-test"
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		dl := startRealListener(t, key, room)

		r := newPeerRelayRunner(t, Config{
			Target:        "offline-lan.tunn",
			Room:          room,
			Disable0RTT:   true, // no ticket cache
			HeadStart:     100 * time.Millisecond,
			UpgradeWindow: 3 * time.Second,
			learnPeer: func(context.Context) (peer, error) {
				return peer{}, errors.New("relay offline")
			},
		}, newFailingRelayTransport())
		r.resumeMode = true
		r.lastPeer = peer{
			hostPub: pub,
			resume:  true,
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		conn, err := r.redialWithReason(ctx, nil)
		if err != nil || conn == nil {
			t.Fatalf("redialWithReason = (%v, %v), want live LAN conn via LANAuthToken", conn, err)
		}
		defer conn.Close()
		if r.currentRouteKind() != "direct" {
			t.Fatalf("routeKind = %q, want direct", r.currentRouteKind())
		}
	})

	t.Run("runIsolatedProbe_uses_ticket_SNI_when_falling_back_to_lastPeer", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		dl := startRealListener(t, key, "")
		cacheStore := newMemCacheStore()

		const seedTok = "seed-iso-ticket-tok"
		dl.HandlePunch(context.Background(), link.PunchReq{Token: seedTok})
		seeder := newPeerRelayRunner(t, Config{Target: "x", Cache: cacheStore}, newFailingRelayTransport())
		seeder.resumeMode = true
		seedCtx, seedCancel := context.WithTimeout(context.Background(), 5*time.Second)
		wSeed, err := seeder.dialWinner(seedCtx, link.Candidate{Type: "host", Host: "127.0.0.1", Port: dl.Port()}, "direct", seedTok, pinTLSDirectCached(pub, seedTok, link.DirectFlagResume, seeder.ticketCacheFor(pub)), nil, false)
		seedCancel()
		if err != nil {
			t.Fatalf("seed dial: %v", err)
		}
		eventually(t, 2*time.Second, "TLS session ticket cached", func() bool {
			return seeder.ticketCacheFor(pub).hasTicket()
		})
		wSeed.close()

		r := newPeerRelayRunner(t, Config{
			Target:        "offline-probe.tunn",
			Cache:         cacheStore,
			UpgradeWindow: 3 * time.Second,
			learnPeer: func(context.Context) (peer, error) {
				return peer{}, errors.New("relay offline")
			},
		}, newFailingRelayTransport())
		r.resumeMode = true
		r.lastPeer = peer{
			hostPub: pub,
			resume:  true,
			cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, err := r.runIsolatedProbe(ctx, isolatedProbeOpts{
			buildRaceOpts: func() raceOpts {
				return raceOpts{allowRelay: false, allowPeerRelay: false}
			},
		})
		if err != nil || w == nil {
			t.Fatalf("runIsolatedProbe = (%v, %v), want live direct winner via ticket SNI", w, err)
		}
		defer w.close()
		if w.kind != "direct" {
			t.Fatalf("winner.kind = %q, want direct", w.kind)
		}
	})
}

func TestUDPTransportDetectsAsyncCloseAndRebinds(t *testing.T) {
	t.Parallel()

	t.Run("transportDead-on-async-socket-close", func(t *testing.T) {
		t.Parallel()
		r := &runner{
			cfg: Config{Log: io.Discard},
			udpTransport: udpTransport{
				newSocket: func() (net.PacketConn, error) {
					return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				},
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		if r.transportDead() {
			t.Fatal("freshly initialized transport reported dead")
		}

		// Simulate OS invalidating the UDP socket (e.g. ENOTCONN) while ctx is live.
		_ = r.packetConn().Close()

		eventually(t, 2*time.Second, "transportDead becomes true after async socket close", r.transportDead)

		// Rebinding must install a live transport and clear transportDead.
		r.rebind(ctx)
		if r.transportDead() {
			t.Fatal("rebound transport still reported dead")
		}
	})

	t.Run("probeUpgrade-rebinds-dead-transport-on-relay", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		node := startTestNode(t, key, "", echoBackend)

		var binds atomic.Int32
		r := &runner{
			cfg: Config{
				Target:        "x",
				Log:           io.Discard,
				HeadStart:     100 * time.Millisecond,
				UpgradeWindow: 2 * time.Second,
				learnPeer: func(context.Context) (peer, error) {
					return peer{
						hostPub: pub,
						cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
					}, nil
				},
			},
			udpTransport: udpTransport{
				newSocket: func() (net.PacketConn, error) {
					binds.Add(1)
					return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				},
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()
		r.setPathTier(pathRelay)

		// Kill the underlying socket asynchronously (rebindNeeded stays false).
		_ = r.packetConn().Close()
		eventually(t, 2*time.Second, "transportDead after socket close", r.transportDead)

		w, err := r.probeUpgrade(ctx, false)
		if err != nil {
			t.Fatalf("probeUpgrade failed after dead transport: %v", err)
		}
		defer w.rw.Close()
		if w.kind != "direct" {
			t.Fatalf("probeUpgrade kind = %q, want direct", w.kind)
		}
		if got := binds.Load(); got < 2 {
			t.Fatalf("socket binds = %d, want >= 2 (rebound before racing)", got)
		}
	})

	t.Run("redial-rebinds-transport-that-died-during-learn", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		node := startTestNode(t, key, "", echoBackend)

		var binds atomic.Int32
		var r *runner
		r = &runner{
			transport: newPRTransport(link.RelayResp{Error: "no peer relay"}, 0),
			cfg: Config{
				Target:       "x",
				Log:          io.Discard,
				HeadStart:    100 * time.Millisecond,
				startRelayFn: func(context.Context, chan<- *winner) {},
				learnPeer: func(context.Context) (peer, error) {
					// Simulate the freshly-bound UDP socket dying while learn() is in flight.
					if pc := r.packetConn(); pc != nil {
						_ = pc.Close()
					}
					eventually(t, time.Second, "transportDead()", r.transportDead)
					return peer{
						hostPub: pub,
						cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}},
					}, nil
				},
			},
			udpTransport: udpTransport{
				newSocket: func() (net.PacketConn, error) {
					binds.Add(1)
					return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				},
			},
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
		defer cancel()
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		conn, err := r.redial(ctx)
		if err != nil {
			t.Fatalf("redial failed after socket died during learn: %v", err)
		}
		defer conn.Close()
		// initUDP (1) + redial initial rebind (2) + rebind after learn (3).
		if got := binds.Load(); got < 3 {
			t.Fatalf("socket binds = %d, want >= 3 (rebound after dying during learn)", got)
		}
	})
}

// TestQuicPipeCloseUnblocksFlowControlBlockedWriterPromptly verifies that
// quicPipe.Close is a prompt abort path: it does not wait 250ms for the peer
// to close the connection, and it wakes a goroutine blocked in Write on QUIC
// flow control via SetWriteDeadline(time.Now()).
func TestQuicPipeCloseUnblocksFlowControlBlockedWriterPromptly(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	releaseServer := make(chan struct{})
	t.Cleanup(func() { close(releaseServer) })

	node := startTestNode(t, key, "tok-abort", func(c net.Conn) {
		defer c.Close()
		// Never read so the client exhausts the stream flow-control window.
		<-releaseServer
	})

	r := newPeerRelayRunner(t, Config{Target: "x", Log: io.Discard}, &stubRelayTransport{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	t.Cleanup(r.shutdownUDP)

	qconn, err := r.dialQUIC(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-abort", 0), quicConfig(), false)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	st, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		t.Fatalf("OpenStreamSync: %v", err)
	}

	qp := &quicPipe{st: st, conn: qconn}
	// Safety deadline so a regression that forgets SetWriteDeadline cannot hang
	// the test indefinitely.
	_ = qp.SetWriteDeadline(time.Now().Add(5 * time.Second))

	var (
		writesDone     atomic.Int64
		writeEnteredAt atomic.Int64
		inWrite        atomic.Bool
		writeErrCh     = make(chan error, 1)
	)
	go func() {
		chunk := make([]byte, 64<<10)
		for {
			writeEnteredAt.Store(time.Now().UnixNano())
			inWrite.Store(true)
			_, werr := qp.Write(chunk)
			inWrite.Store(false)
			if werr != nil {
				writeErrCh <- werr
				return
			}
			writesDone.Add(1)
		}
	}()

	// Wait until the writer goroutine has remained inside a single qp.Write call
	// for >= 100ms (stalled on QUIC flow control, not transiently preempted).
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	blocked := false
	for !blocked {
		select {
		case werr := <-writeErrCh:
			_ = qp.Close()
			t.Fatalf("writer exited unexpectedly before blocking on flow control: %v", werr)
		case <-deadline.C:
			_ = qp.Close()
			t.Fatalf("writer never blocked on flow control (writesDone=%d)", writesDone.Load())
		case <-ticker.C:
			n := writesDone.Load()
			entered := writeEnteredAt.Load()
			if n > 0 && inWrite.Load() && entered > 0 &&
				time.Since(time.Unix(0, entered)) >= 100*time.Millisecond &&
				writesDone.Load() == n {
				blocked = true
			}
		}
	}

	closeStart := time.Now()
	if err := qp.Close(); err != nil {
		t.Fatalf("quicPipe.Close: %v", err)
	}
	// 500ms / 1s give generous -race CI headroom while still staying far below
	// the 5s safety write deadline if SetWriteDeadline were omitted.
	closeElapsed := time.Since(closeStart)
	if closeElapsed >= 500*time.Millisecond {
		t.Fatalf("quicPipe.Close took %v, want < 500ms (no unconditional flush wait)", closeElapsed)
	}

	select {
	case werr := <-writeErrCh:
		if werr == nil {
			t.Fatal("blocked Write returned nil error after Close")
		}
		if unblocked := time.Since(closeStart); unblocked >= time.Second {
			t.Fatalf("blocked Write took %v to unblock after Close, want < 1s", unblocked)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked Write did not unblock after quicPipe.Close")
	}
}

// TestUnusedQuicPipeCloseDoesNotConsumePunchToken verifies that closing an
// unused quicPipe (for example a losing parallel candidate aborted by runRace
// after openDirectRung3 opened stream 0) sends only CONNECTION_CLOSE and never
// emits STOP_SENDING / STREAM(FIN) on stream 0, which would otherwise wake
// listener.handleQUIC's AcceptStream and consume the one-time punch token
// needed by the winning connection.
func TestUnusedQuicPipeCloseDoesNotConsumePunchToken(t *testing.T) {
	for _, tc := range []struct {
		name  string
		early bool
	}{
		{name: "1rtt", early: false},
		{name: "earlyLink", early: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := testHostKey(t)
			pub := key.Public().(ed25519.PublicKey)
			var accepted atomic.Int32
			dl, dlCtx := startRealListener(t, key, func(_ context.Context, c net.Conn) {
				accepted.Add(1)
				defer c.Close()
				_, _ = io.Copy(c, c)
			})

			const tok = "tok-single-use-race"
			dl.HandlePunch(dlCtx, link.PunchReq{Token: tok})

			r := newPeerRelayRunner(t, Config{Target: "x", Log: io.Discard}, &stubRelayTransport{})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := r.initUDP(ctx, &r.waiter); err != nil {
				t.Fatalf("initUDP: %v", err)
			}
			t.Cleanup(r.shutdownUDP)

			addr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.Port()}
			dialCandidate := func() *quicPipe {
				t.Helper()
				qconn, err := r.dialQUIC(ctx, addr, pinTLSDirect(pub, tok, 0), quicConfig(), false)
				if err != nil {
					t.Fatalf("dialQUIC: %v", err)
				}
				_, qp, err := openDirectRung3(ctx, qconn, tc.early)
				if err != nil {
					_ = qconn.CloseWithError(0, "")
					t.Fatalf("openDirectRung3: %v", err)
				}
				return qp
			}

			// Two parallel candidates complete QUIC handshake and open stream 0
			// under the same one-time punch token.
			winner := dialCandidate()
			t.Cleanup(func() { _ = winner.Close() })
			loser := dialCandidate()

			// Abort the losing candidate before the winner writes its first byte.
			if err := loser.Close(); err != nil {
				t.Fatalf("loser.Close: %v", err)
			}
			// Give the listener goroutine a brief moment to process loser's
			// teardown packets before the winner sends its first stream frame so
			// a regression that emits STOP_SENDING / STREAM(FIN) reliably burns
			// the one-time token first.
			time.Sleep(25 * time.Millisecond)

			const msg = "winner-still-holds-token"
			_ = winner.SetDeadline(time.Now().Add(3 * time.Second))
			if _, err := io.WriteString(winner, msg); err != nil {
				t.Fatalf("winner.Write: %v", err)
			}
			buf := make([]byte, len(msg))
			if _, err := io.ReadFull(winner, buf); err != nil {
				t.Fatalf("winner.ReadFull failed (punch token likely consumed by loser, accepted=%d): %v", accepted.Load(), err)
			}
			if string(buf) != msg {
				t.Fatalf("winner echo = %q, want %q", buf, msg)
			}
			if got := accepted.Load(); got != 1 {
				t.Fatalf("listener accepted %d stream(s), want 1 (loser must not wake AcceptStream)", got)
			}
		})
	}
}

// TestResumeCloseFlushesFrameCloseAgainstRealListener exercises the real
// listener.Listener + handleQUIC path to verify that closing a direct-QUIC
// resume connection delivers frameClose and tears down both sides in ~1 RTT
// without a 250ms mutual standoff, and that 70 sequential connections do not
// exhaust MaxSessions (64).
func TestResumeCloseFlushesFrameCloseAgainstRealListener(t *testing.T) {
	// Not t.Parallel(): 70 sequential QUIC handshakes under -race should not
	// contend with the sister 70-conn test or other parallel QUIC tests.

	key := testHostKey(t)
	handlerDone := make(chan time.Time, 8)
	dl, dlCtx := startRealListener(t, key, func(_ context.Context, c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(c, c)
		handlerDone <- time.Now()
	})

	dialReal := func(tok string) net.Conn {
		t.Helper()
		dl.HandlePunch(dlCtx, link.PunchReq{Token: tok})
		logBuf := &bufWriter{}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		conn, err := Dial(ctx, Config{
			Relay:          "relay",
			Target:         "gpu.tunn",
			Port:           "22",
			StunPrimary:    "off",
			Log:            logBuf,
			Debug:          true,
			HeadStart:      3 * time.Second,
			LANDialTimeout: 5 * time.Second,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
					token:   tok,
				}, nil
			},
			RelayTransport: newFailingRelayTransport(),
			Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
				return nil, func() {}
			},
		})
		if err != nil {
			busy, _ := dl.BusyResumeSessions(time.Minute)
			t.Fatalf("Dial(%s) failed (busy=%d): %v\nlog:\n%s", tok, busy, err, logBuf.String())
		}
		return conn
	}

	// Single-connection latency check: must complete well below the 250ms
	// standoff bound on both client Close() and server OnStream handler exit.
	{
		conn := dialReal("tok-real-latency")
		const msg = "hello-real-listener"
		if _, err := io.WriteString(conn, msg); err != nil {
			_ = conn.Close()
			t.Fatalf("Write: %v", err)
		}
		buf := make([]byte, len(msg))
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(conn, buf); err != nil {
			_ = conn.Close()
			t.Fatalf("ReadFull: %v", err)
		}
		if string(buf) != msg {
			_ = conn.Close()
			t.Fatalf("echo = %q, want %q", buf, msg)
		}

		closeStart := time.Now()
		if err := conn.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Generous 1s CI/-race budget still catches hung closes and 15m GraceTTL leaks.
		closeElapsed := time.Since(closeStart)
		if closeElapsed >= time.Second {
			t.Fatalf("conn.Close() took %v, want < 1s", closeElapsed)
		}

		select {
		case doneAt := <-handlerDone:
			if handlerElapsed := doneAt.Sub(closeStart); handlerElapsed >= time.Second {
				t.Fatalf("OnStream handler exited %v after Close, want < 1s", handlerElapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for OnStream handler to exit after Close")
		}

		eventually(t, 2*time.Second, "listener BusyResumeSessions == 0 after Close", func() bool {
			n, _ := dl.BusyResumeSessions(time.Minute)
			return n == 0
		})
	}

	// Sequential 70-connection check against the same real Listener
	// (ServerDefaults MaxSessions=64, DefaultGraceTTL=15m).
	const totalConns = 70
	for i := range totalConns {
		conn := dialReal(fmt.Sprintf("tok-real-seq-%02d", i))
		msg := fmt.Sprintf("seq-%02d", i)
		if _, err := io.WriteString(conn, msg); err != nil {
			_ = conn.Close()
			t.Fatalf("iter %d: Write: %v", i+1, err)
		}
		buf := make([]byte, len(msg))
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(conn, buf); err != nil {
			_ = conn.Close()
			t.Fatalf("iter %d: ReadFull: %v", i+1, err)
		}
		if string(buf) != msg {
			_ = conn.Close()
			t.Fatalf("iter %d: echo = %q, want %q", i+1, buf, msg)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("iter %d: Close: %v", i+1, err)
		}
		select {
		case <-handlerDone:
		case <-time.After(time.Second):
			t.Fatalf("iter %d: OnStream handler did not exit after Close", i+1)
		}
		eventually(t, time.Second, fmt.Sprintf("iter %d/%d: BusyResumeSessions == 0", i+1, totalConns), func() bool {
			n, _ := dl.BusyResumeSessions(time.Minute)
			return n == 0
		})
	}
}

// TestResumeConnCloseFlushesBeforeCancel pins the ordering in resumeConn.Close:
// CloseWithFlush must run before cancel(). The underlying transport closes as
// soon as the session context is cancelled, so inverting the order would tear
// down the pipe before frameClose is delivered and leave the server session
// detached for DefaultGraceTTL (15m).
func TestResumeConnCloseFlushesBeforeCancel(t *testing.T) {
	t.Parallel()

	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })

	go func() {
		for {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			go func(c *resume.VirtualConn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var dialCount atomic.Int32
	cl, err := resume.NewClient(func() (net.Conn, error) {
		if dialCount.Add(1) > 1 {
			return nil, net.ErrClosed
		}
		c, s := net.Pipe()
		go func() { _ = mgr.Serve(s) }()
		// Tie the client transport lifetime directly to ctx so cancelling ctx
		// before CloseWithFlush immediately drops the pipe.
		go func() {
			<-ctx.Done()
			_ = c.Close()
		}()
		return c, nil
	}, resume.ClientDefaults())
	if err != nil {
		t.Fatalf("resume.NewClient: %v", err)
	}

	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(ctx) }()

	select {
	case <-cl.Ready():
	case err := <-runDone:
		t.Fatalf("cl.Run exited before Ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cl.Ready")
	}

	// Echo one byte to ensure OPEN/OK has completed on both sides.
	if _, err := cl.Conn().Write([]byte("x")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var b [1]byte
	_ = cl.Conn().SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(cl.Conn(), b[:]); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if mgr.SessionCount() != 1 {
		t.Fatalf("SessionCount = %d, want 1", mgr.SessionCount())
	}

	closedUpgrade := make(chan struct{})
	close(closedUpgrade)
	rc := &resumeConn{
		Conn:        cl.Conn(),
		cl:          cl,
		r:           &runner{cfg: Config{Log: io.Discard}},
		cancel:      cancel,
		runDone:     runDone,
		upgradeDone: closedUpgrade,
		bgWG:        &sync.WaitGroup{},
		closed:      make(chan struct{}),
	}

	if err := rc.Close(); err != nil {
		t.Fatalf("resumeConn.Close: %v", err)
	}

	eventually(t, 2*time.Second, "mgr.SessionCount() == 0 after resumeConn.Close", func() bool {
		return mgr.SessionCount() == 0
	})
}

// TestPipeResumeNoGoroutineLeakOnEOF verifies that when a resume conn exits
// normally on remote EOF and is closed while the caller's setup context stays
// uncancelled, no background goroutine leaks waiting on ctx.Done().
//
// Inside testing/synctest.Test, any goroutine spawned in the bubble that is
// still blocked when the bubble returns fails the test immediately.
func TestPipeResumeNoGoroutineLeakOnEOF(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Keep parentCtx uncancelled across the entire synctest bubble so a
		// leaked goroutine waiting on parentCtx.Done() stays blocked and trips
		// synctest's goroutine-leak detector.
		parentCtx, parentCancel := context.WithCancel(context.Background())
		_ = parentCancel

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()

		cConn, sConn := net.Pipe()
		defer sConn.Close()

		out := &bufWriter{}

		go func() {
			_ = mgr.Serve(sConn)
		}()
		go func() {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(vc, "bye")
			out.waitFor(1, time.Second)
			_ = vc.Close()
		}()

		r := &runner{
			cfg: Config{
				Log: io.Discard,
				Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
					return nil, func() {}
				},
			},
			localAddrsFn: func() []netiface.Addr { return nil },
			upgradeKick:  make(chan struct{}, 1),
			degradeWake:  make(chan struct{}, 1),
		}

		w := &winner{
			kind: "direct",
			rw:   pipeDuplex{cConn},
		}
		conn, err := r.openResume(parentCtx, w, nil)
		if err != nil {
			t.Fatalf("openResume returned %v, want nil", err)
		}
		// CloseWrite on a resume conn must be a strict no-op returning nil
		// (never closing the session).
		cw, ok := conn.(interface{ CloseWrite() error })
		if !ok {
			t.Fatal("resume conn does not implement CloseWrite() error")
		}
		if err := cw.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite returned %v, want nil", err)
		}
		if _, err := io.Copy(out, conn); err != nil {
			t.Fatalf("Copy returned %v, want nil", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("Close returned %v, want nil", err)
		}
		if got := out.String(); got != "bye" {
			t.Fatalf("stdout = %q, want %q", got, "bye")
		}
		// Close mgr and sConn before the bubble returns so server-side
		// goroutines exit cleanly; parentCtx remains uncancelled.
		_ = mgr.Close()
		_ = sConn.Close()
		synctest.Wait()
	})
}

// TestOpenResumeSurvivesSetupCtxCancel verifies the two-context lifecycle:
// cancelling the setup ctx passed to openResume after it returns does NOT tear
// down the live session; conn.Close() tears down all background goroutines
// synchronously with zero leaks.
func TestOpenResumeSurvivesSetupCtxCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		setupCtx, setupCancel := context.WithCancel(context.Background())

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()

		cConn, sConn := net.Pipe()
		defer sConn.Close()

		go func() { _ = mgr.Serve(sConn) }()
		go func() {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			_, _ = io.Copy(vc, vc)
			_ = vc.Close()
		}()

		r := &runner{
			cfg: Config{
				Log: io.Discard,
				Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
					return nil, func() {}
				},
			},
			localAddrsFn: func() []netiface.Addr { return nil },
			upgradeKick:  make(chan struct{}, 1),
			degradeWake:  make(chan struct{}, 1),
		}

		w := &winner{kind: "direct", rw: pipeDuplex{cConn}}
		conn, err := r.openResume(setupCtx, w, nil)
		if err != nil {
			t.Fatalf("openResume: %v", err)
		}

		// Cancel setupCtx immediately after openResume returns.
		setupCancel()

		// Session must still echo bytes cleanly.
		if _, err := io.WriteString(conn, "still-alive"); err != nil {
			t.Fatalf("Write after setupCtx cancel: %v", err)
		}
		buf := make([]byte, len("still-alive"))
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("ReadFull after setupCtx cancel: %v", err)
		}
		if string(buf) != "still-alive" {
			t.Fatalf("got %q, want %q", buf, "still-alive")
		}

		if err := conn.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		_ = mgr.Close()
		_ = sConn.Close()
		synctest.Wait()
	})
}
