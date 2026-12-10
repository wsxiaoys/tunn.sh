package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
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

	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// bufWriter is a mutex-guarded sink the test can wait on for expected output
// without racing the copy goroutine.
type bufWriter struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	notify chan struct{}
}

func (w *bufWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	ch := w.notify
	w.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (w *bufWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func (w *bufWriter) len() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Len()
}

// waitFor blocks until at least n bytes have arrived or d elapses.
func (w *bufWriter) waitFor(n int, d time.Duration) bool {
	w.mu.Lock()
	if w.buf.Len() >= n {
		w.mu.Unlock()
		return true
	}
	if w.notify == nil {
		w.notify = make(chan struct{}, 1)
	}
	ch := w.notify
	w.mu.Unlock()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		if w.len() >= n {
			return true
		}
		select {
		case <-ch:
		case <-timer.C:
			return w.len() >= n
		}
	}
}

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
			cands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: port}},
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

// TestRunResumeEcho drives the resume path end to end over the direct QUIC leg:
// the caller's bytes are carried inside a resume session (its magic written on
// the raced transport) and the node's resume engine echoes them back. It proves
// the wiring from PunchResp.Resume to resume.Client to the byte pipe.
func TestRunResumeEcho(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	node := startTestNode(t, key, "", func(c net.Conn) { _ = mgr.Serve(c) })

	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: strings.NewReader("hello-resume\n"), Stdout: out, Log: io.Discard,
			HeadStart:    3 * time.Second,
			learnPeer:    resumePeerSeam(key, node.port, true),
			startRelayFn: func(context.Context, chan<- *winner) {},
		})
	}()

	if !out.waitFor(len("hello-resume\n"), 8*time.Second) {
		t.Fatalf("no resume echo; got %q", out.String())
	}
	cancel()
	<-done
	if got := out.String(); got != "hello-resume\n" {
		t.Fatalf("resume echo = %q, want %q", got, "hello-resume\n")
	}
}

// TestRunResumeReconnect drops the raced transport mid-session and proves the
// caller reattaches the SAME resume session over a fresh transport: output
// keeps flowing and the node's manager still holds exactly one session.
func TestRunResumeReconnect(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	var mu sync.Mutex
	var conns []net.Conn
	reattached := make(chan struct{})
	node := startTestNode(t, key, "", func(c net.Conn) {
		mu.Lock()
		conns = append(conns, c)
		if len(conns) == 2 {
			close(reattached)
		}
		mu.Unlock()
		_ = mgr.Serve(c)
	})

	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:    3 * time.Second,
			learnPeer:    resumePeerSeam(key, node.port, true),
			startRelayFn: func(context.Context, chan<- *winner) {},
		})
	}()

	if _, err := pw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("first\n"), 8*time.Second) {
		t.Fatalf("no first echo; got %q", out.String())
	}

	// Sever the live transport; the resume engine must reconnect and reattach.
	mu.Lock()
	var first net.Conn
	if len(conns) > 0 {
		first = conns[0]
	}
	mu.Unlock()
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
	if !out.waitFor(len("first\nsecond\n"), 8*time.Second) {
		t.Fatalf("no post-reconnect echo; got %q", out.String())
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1 (reattach, not a fresh session)", n)
	}
	cancel()
	<-done
}

// TestRunResumeDisabled proves TUNN_RESUME forces the exact legacy raw pipe
// even when the node advertises resume: the raw echo backend (which does not
// speak the resume protocol) round-trips the bytes verbatim, whereas a resume
// session would have sent the tunnres! magic and echoed it back mangled.
func TestRunResumeDisabled(t *testing.T) {
	t.Setenv("TUNN_RESUME", "0")
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
		CacheDir: t.TempDir(), StunPrimary: "off",
		Stdin: strings.NewReader("raw\n"), Stdout: &out, Log: io.Discard,
		HeadStart:    3 * time.Second,
		learnPeer:    resumePeerSeam(key, node.port, true),
		startRelayFn: func(context.Context, chan<- *winner) {},
	})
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
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, owner)

	var mu sync.Mutex
	var conns []net.Conn
	node := startTestNode(t, key, "", func(c net.Conn) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		// Serve over a wrapper whose Close half-closes the stream instead of
		// resetting the whole QUIC connection: the sim's own Close tears the
		// connection down, which would discard the manager's frameInvalid
		// rejection before the client can read it.
		_ = mgr.Serve(softClose{c})
	})

	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:    3 * time.Second,
			learnPeer:    resumePeerSeam(key, node.port, true),
			startRelayFn: func(context.Context, chan<- *winner) {},
		})
	}()

	if _, err := pw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("first\n"), 8*time.Second) {
		t.Fatalf("no first echo; got %q", out.String())
	}

	// Sever the transport and, before the client's ~200ms reconnect, revoke the
	// session the way setKeys does.
	mu.Lock()
	var first net.Conn
	if len(conns) > 0 {
		first = conns[0]
	}
	mu.Unlock()
	if first == nil {
		t.Fatal("no transport was recorded")
	}
	_ = first.Close()
	if n := mgr.CloseByOwner(owner); n != 1 {
		t.Fatalf("CloseByOwner closed %d sessions, want 1", n)
	}

	select {
	case err := <-done:
		if !errors.Is(err, resume.ErrInvalidSession) {
			t.Fatalf("Run after revocation = %v, want ErrInvalidSession", err)
		}
	case <-time.After(6 * time.Second):
		mu.Lock()
		n := len(conns)
		mu.Unlock()
		t.Fatalf("Run did not exit promptly after revocation; got %q (transports=%d, sessions=%d)", out.String(), n, mgr.SessionCount())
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

type failingRelayTransport struct{}

func (failingRelayTransport) StartPunch(context.Context) (RelayPunch, error) {
	return nil, errors.New("relay disabled")
}
func (failingRelayTransport) DialRelay(context.Context) (duplex, error) {
	return nil, errors.New("relay disabled")
}
func (failingRelayTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay"}, nil
}

// TestRunResumeRebindsBrokenUDPSocketOnRedial (R2) proves that when the initial
// UDP socket turns broken (ENOTCONN) after a disconnect, redial() rebinds a
// fresh UDP socket via newSocket and reattaches the same resume session over
// direct QUIC instead of staying wedged on the broken socket forever.
func TestRunResumeRebindsBrokenUDPSocketOnRedial(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	var mu sync.Mutex
	var conns []net.Conn
	node := startTestNode(t, key, "", func(c net.Conn) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		_ = mgr.Serve(c)
	})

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
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:      300 * time.Millisecond,
			RelayTransport: failingRelayTransport{},
			newSocket:      newSocket,
			learnPeer:      resumePeerSeam(key, node.port, true),
		})
	}()

	if _, err := pw.Write([]byte("before-break\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before-break\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
	}

	// Simulate the UDP socket turning defunct (ENOTCONN) and severing the
	// first transport.
	sockMu.Lock()
	bp := firstSock
	sockMu.Unlock()
	if bp == nil {
		t.Fatal("first socket was never created")
	}
	mu.Lock()
	var firstConn net.Conn
	if len(conns) > 0 {
		firstConn = conns[0]
	}
	mu.Unlock()
	if firstConn == nil {
		t.Fatal("no transport was recorded")
	}
	bp.broken.Store(true)
	_ = firstConn.Close()

	if _, err := pw.Write([]byte("after-rebind\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before-break\nafter-rebind\n"), 5*time.Second) {
		t.Fatalf("failed to reattach over direct QUIC after UDP socket broke (newSocket calls=%d, got=%q)", sockCount.Load(), out.String())
	}
	if got := sockCount.Load(); got < 2 {
		t.Fatalf("newSocket calls = %d, want >= 2 (UDP socket must be rebound)", got)
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}
	cancel()
	<-done
}

// blackholeDuplex wraps a duplex so once blackholed it silently drops writes
// and blocks reads until Close (no FIN/RST).
type blackholeDuplex struct {
	duplex
	bh     atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func newBlackholeDuplex(d duplex) *blackholeDuplex {
	return &blackholeDuplex{duplex: d, closed: make(chan struct{})}
}

func (b *blackholeDuplex) blackhole() { b.bh.Store(true) }

func (b *blackholeDuplex) Read(p []byte) (int, error) {
	if b.bh.Load() {
		<-b.closed
		return 0, io.EOF
	}
	type res struct {
		n   int
		err error
	}
	ch := make(chan res, 1)
	go func() {
		n, err := b.duplex.Read(p)
		ch <- res{n, err}
	}()
	select {
	case r := <-ch:
		if b.bh.Load() {
			<-b.closed
			return 0, io.EOF
		}
		return r.n, r.err
	case <-b.closed:
		return 0, io.EOF
	}
}

func (b *blackholeDuplex) Write(p []byte) (int, error) {
	if b.bh.Load() {
		return len(p), nil
	}
	return b.duplex.Write(p)
}

func (b *blackholeDuplex) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.duplex.Close()
}

type pipeDuplexResume struct{ net.Conn }

func (pipeDuplexResume) CloseWrite() error { return nil }

// TestRunResumeBlackholeRecoveryWithProbe (R3) proves that a silently
// blackholed live resume transport (no FIN/RST, no interface change) does NOT
// detach on its own quickly, and requires an explicit Probe trigger to sever
// within ProbeTimeout (~2s) and reattach well under DeadTimeout (15s).
func TestRunResumeBlackholeRecoveryWithProbe(t *testing.T) {
	t.Parallel()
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
		var d duplex = pipeDuplexResume{c1}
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
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart: 10 * time.Millisecond,
			OnLink:    func(up bool) { linkCh <- up },
			Probe:     probeCh,
			learnPeer: func(context.Context) (peer, error) {
				return peer{resume: true, hostPub: key.Public().(ed25519.PublicKey)}, nil
			},
			startRelayFn: startRelay,
		})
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
}

// TestRunResumeRebindUDPFailsFallsBackToRelay proves that if rebindUDP fails
// to bind a fresh UDP socket during redial, runner leaves r.pc/r.tr nil safely
// (no nil-pointer panic) and falls back to the relay cleanly.
func TestRunResumeRebindUDPFailsFallsBackToRelay(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	var (
		mu       sync.Mutex
		conns    []net.Conn
		sockNum  atomic.Int32
		relayCnt atomic.Int32
	)
	node := startTestNode(t, key, "", func(c net.Conn) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		_ = mgr.Serve(c)
	})

	newSocket := func() (net.PacketConn, error) {
		if sockNum.Add(1) == 1 {
			return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		}
		return nil, errors.New("simulated bind failure")
	}

	startRelay := func(ctx context.Context, ch chan<- *winner) {
		relayCnt.Add(1)
		c1, c2 := net.Pipe()
		go func() { _ = mgr.Serve(c2) }()
		ch <- &winner{kind: "relay", rw: pipeDuplexResume{c1}}
	}

	probeCh := make(chan struct{})
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:    200 * time.Millisecond,
			Probe:        probeCh,
			newSocket:    newSocket,
			learnPeer:    resumePeerSeam(key, node.port, true),
			startRelayFn: startRelay,
		})
	}()

	if _, err := pw.Write([]byte("one\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("one\n"), 6*time.Second) {
		t.Fatalf("no initial echo; got %q", out.String())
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
	mu.Lock()
	var first net.Conn
	if len(conns) > 0 {
		first = conns[0]
	}
	mu.Unlock()
	if first == nil {
		t.Fatal("no initial direct transport recorded")
	}
	_ = first.Close()

	if _, err := pw.Write([]byte("two\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("one\ntwo\n"), 6*time.Second) {
		t.Fatalf("did not recover via relay after failed UDP rebind (got=%q, relayCnt=%d)", out.String(), relayCnt.Load())
	}
	if relayCnt.Load() == 0 {
		t.Fatal("expected relay fallback after UDP rebind failure")
	}
	cancel()
	<-done
}

// TestRedialEarlyWinnerReportsRoute proves that when redial takes an early
// winner established during learnPeer (before a full race), it still reports
// the route via Config.OnRoute so callers/UI observe the new path.
func TestRedialEarlyWinnerReportsRoute(t *testing.T) {
	t.Parallel()
	var (
		mu     sync.Mutex
		routes []Route
	)
	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	var r *runner
	r = &runner{
		cfg: Config{
			Log: io.Discard,
			OnRoute: func(rt Route) {
				mu.Lock()
				routes = append(routes, rt)
				mu.Unlock()
			},
			learnPeer: func(ctx context.Context) (peer, error) {
				r.earlyW = &winner{
					kind: "direct-wan",
					rw:   pipeDuplexResume{c1},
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

	mu.Lock()
	got := append([]Route(nil), routes...)
	mu.Unlock()
	if len(got) != 1 || got[0].Kind != "direct-wan" || got[0].RTT != 14*time.Millisecond {
		t.Fatalf("OnRoute reports = %+v, want [{Kind:direct-wan RTT:14ms}]", got)
	}
}

// TestRedialRebindsUDPAndRetiresStaleRelayPool proves that runner.redial:
//  1. Always rebinds the UDP socket even when no Probe/netmon signal preceded it.
//  2. Retires a stale pooled relay connection for this client's key (created
//     before the detach cycle), closing it when idle.
//  3. Leaves other pool keys untouched, does NOT cancel in-flight relay dials
//     (so concurrent tabs coalesce onto one fresh dial), and does NOT retire a
//     freshly dialed connection created after the detach cutoff on backoff retries.
func TestRedialRebindsUDPAndRetiresStaleRelayPool(t *testing.T) {
	t.Parallel()
	pool := &RelayPool{}
	defer pool.Close()

	rcTransport := NewRelayClient(RelayClientConfig{
		Relay:  "relay.example:22",
		Target: "gpu.tunn",
		Pool:   pool,
	})
	staleCreated := time.Now().Add(-time.Minute)
	staleRC := &relayConn{pool: pool, key: rcTransport.key, createdAt: staleCreated}
	otherRC := &relayConn{pool: pool, key: "other-key", createdAt: staleCreated}
	inflightCtx, inflightCancel := context.WithCancel(context.Background())
	defer inflightCancel()
	inflightCall := &dialCall{done: make(chan struct{}), cancel: inflightCancel}
	pool.mu.Lock()
	pool.conns()[staleRC.key] = staleRC
	pool.conns()[otherRC.key] = otherRC
	pool.inflights()[rcTransport.key] = inflightCall
	pool.mu.Unlock()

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
			Log:       io.Discard,
			newSocket: newSocket,
			learnPeer: func(ctx context.Context) (peer, error) {
				r.earlyW = &winner{
					kind: "direct",
					rw:   pipeDuplexResume{c1},
					rtt:  8 * time.Millisecond,
				}
				return peer{resume: true}, nil
			},
		},
		transport:    rcTransport,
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
	// Confirm rebindNeeded is false (no Probe / netmon signal fired).
	if r.rebindNeeded.Load() {
		t.Fatal("rebindNeeded unexpectedly true before redial")
	}

	conn, err := r.redial(ctx)
	if err != nil {
		t.Fatalf("redial: %v", err)
	}
	defer conn.Close()

	if got := sockCount.Load(); got != 2 {
		t.Fatalf("sockCount after redial without Probe = %d, want 2 (UDP must always rebind)", got)
	}
	if pool.cached(staleRC.key) != nil {
		t.Fatal("expected stale pooled conn for this key to be retired on redial")
	}
	staleRC.mu.Lock()
	staleRetired, staleClosed := staleRC.retired, staleRC.closed
	staleRC.mu.Unlock()
	if !staleRetired || !staleClosed {
		t.Fatalf("stale idle pooled conn state: retired=%v closed=%v, want true/true", staleRetired, staleClosed)
	}

	// Other pool keys must remain untouched.
	if pool.cached(otherRC.key) != otherRC {
		t.Fatal("redial unexpectedly retired another pool key's connection")
	}
	otherRC.mu.Lock()
	otherRetired, otherClosed := otherRC.retired, otherRC.closed
	otherRC.mu.Unlock()
	if otherRetired || otherClosed {
		t.Fatalf("other key pooled conn state: retired=%v closed=%v, want false/false", otherRetired, otherClosed)
	}

	// Concurrent in-flight dial must NOT be cancelled.
	if err := inflightCtx.Err(); err != nil {
		t.Fatalf("redial cancelled concurrent in-flight relay dial: %v", err)
	}

	// A freshly dialed conn created after the detach cutoff must survive
	// subsequent backoff redials in the same detach cycle.
	freshRC := &relayConn{pool: pool, key: rcTransport.key, createdAt: time.Now().Add(time.Millisecond)}
	pool.mu.Lock()
	pool.conns()[freshRC.key] = freshRC
	pool.mu.Unlock()

	conn2, err := r.redial(ctx)
	if err != nil {
		t.Fatalf("second redial in same detach cycle: %v", err)
	}
	defer conn2.Close()

	if pool.cached(freshRC.key) != freshRC {
		t.Fatal("backoff retry retired a freshly dialed relay conn created after detach")
	}
	freshRC.mu.Lock()
	freshRetired, freshClosed := freshRC.retired, freshRC.closed
	freshRC.mu.Unlock()
	if freshRetired || freshClosed {
		t.Fatalf("fresh pooled conn state: retired=%v closed=%v, want false/false", freshRetired, freshClosed)
	}
}

type gatedRelayCall struct {
	entered chan struct{}
	release chan struct{}
	exited  chan struct{}
	rw      duplex
	err     error
}

type gatedRelayTransport struct {
	mu    sync.Mutex
	calls []*gatedRelayCall
	idx   int
}

func (g *gatedRelayTransport) DialRelay(context.Context) (duplex, error) {
	g.mu.Lock()
	i := g.idx
	g.idx++
	call := g.calls[i]
	g.mu.Unlock()
	close(call.entered)
	<-call.release
	close(call.exited)
	return call.rw, call.err
}

func (g *gatedRelayTransport) StartPunch(context.Context) (RelayPunch, error) {
	return nil, errors.New("unused")
}

func (g *gatedRelayTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay"}, nil
}

// TestRacePerRaceCounterAndSeqIsolation proves that a delayed goroutine from an
// earlier race finishing after a new race starts neither closes the new race's
// counter prematurely ("no path") nor steals its chosen winner.
func TestRacePerRaceCounterAndSeqIsolation(t *testing.T) {
	t.Setenv("TUNN_PEER_RELAY", "0")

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

			call1 := &gatedRelayCall{
				entered: make(chan struct{}),
				release: make(chan struct{}),
				exited:  make(chan struct{}),
				err:     errors.New("late dial error"),
			}
			if lateWin {
				call1.rw = pipeDuplexResume{lateC1}
				call1.err = nil
			}
			win2 := pipeDuplexResume{winC1}
			call2 := &gatedRelayCall{
				entered: make(chan struct{}),
				release: make(chan struct{}),
				exited:  make(chan struct{}),
				rw:      win2,
			}

			tr := &gatedRelayTransport{calls: []*gatedRelayCall{call1, call2}}
			r := &runner{
				cfg:       Config{Target: "gpu.tunn", Log: io.Discard, HeadStart: 10 * time.Millisecond},
				transport: tr,
			}

			// Race 1 enters DialRelay (launched=1, relayStarted=true), then cancels.
			ctx1, cancel1 := context.WithCancel(context.Background())
			err1Ch := make(chan error, 1)
			go func() {
				_, err := r.race(ctx1, peer{})
				err1Ch <- err
			}()
			select {
			case <-call1.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("race 1 DialRelay never started")
			}
			cancel1()
			select {
			case err := <-err1Ch:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("race 1 err = %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("race 1 did not exit on cancel")
			}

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
			select {
			case <-call2.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("race 2 DialRelay never started")
			}

			// Release Race 1's delayed goroutine after Race 2 has fired relayStarted()
			// and has its own attempt in flight.
			close(call1.release)
			select {
			case <-call1.exited:
			case <-time.After(2 * time.Second):
				t.Fatal("race 1 DialRelay did not exit")
			}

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
				select {
				case err := <-closedCh:
					if err == nil {
						t.Fatal("expected late winner from race 1 to be closed")
					}
				case <-time.After(2 * time.Second):
					t.Fatal("late winner from race 1 was not closed")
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
			call1 := &gatedRelayCall{
				entered: make(chan struct{}),
				release: make(chan struct{}),
				exited:  make(chan struct{}),
				err:     context.Canceled,
			}
			call2 := &gatedRelayCall{
				entered: make(chan struct{}),
				release: make(chan struct{}),
				exited:  make(chan struct{}),
				err:     errors.New("target offline"),
			}
			tr := &gatedRelayTransport{calls: []*gatedRelayCall{call1, call2}}
			r := &runner{
				cfg:       Config{Target: "gpu.tunn", Log: io.Discard, HeadStart: 10 * time.Millisecond},
				transport: tr,
				pc:        pc,
				tr:        trQUIC,
				tlsx:      &tls.Config{},
				dialFn: func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
					close(probeEntered)
					<-probeRelease
					return nil, errors.New("probe failed")
				},
			}

			ctx1, cancel1 := context.WithCancel(context.Background())
			err1Ch := make(chan error, 1)
			go func() {
				_, err := r.race(ctx1, peer{})
				err1Ch <- err
			}()
			select {
			case <-call1.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("race 1 DialRelay never started")
			}
			cancel1()
			select {
			case err := <-err1Ch:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("race 1 err = %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("race 1 did not exit on cancel")
			}

			ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel2()
			err2Ch := make(chan error, 1)
			go func() {
				_, err := r.race(ctx2, peer{cands: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}}})
				err2Ch <- err
			}()

			select {
			case <-probeEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("race 2 probe never started")
			}
			select {
			case <-call2.entered:
			case <-time.After(2 * time.Second):
				t.Fatal("race 2 DialRelay never started")
			}

			// Race 2's DialRelay fails first with "target offline" while its probe is
			// still in flight; wait for its raceRun to record relayErr.
			close(call2.release)
			select {
			case <-call2.exited:
			case <-time.After(2 * time.Second):
				t.Fatal("race 2 DialRelay did not exit")
			}
			eventually(t, 2*time.Second, "race 2 relayErr recorded", func() bool {
				run := r.curRun.Load()
				return run != nil && run.relayFailure() != nil
			})

			// Now Race 1's delayed DialRelay exits with context.Canceled: it must not
			// clobber Race 2's "target offline" error.
			close(call1.release)
			select {
			case <-call1.exited:
			case <-time.After(2 * time.Second):
				t.Fatal("race 1 DialRelay did not exit")
			}
			synctest.Wait()

			close(probeRelease)
			select {
			case err := <-err2Ch:
				if err == nil || err.Error() != "target offline" {
					t.Fatalf("race 2 err = %v, want %q", err, "target offline")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("race 2 did not finish")
			}
		})
	})
}
