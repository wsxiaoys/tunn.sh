package link_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/bridge"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/linktest"
)

type bridgePipeDuplex struct {
	net.Conn
}

func (p bridgePipeDuplex) CloseWrite() error { return nil }

type bridgeOutputCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
	ch  chan struct{}
}

func newBridgeOutputCapture() *bridgeOutputCapture {
	return &bridgeOutputCapture{ch: make(chan struct{}, 1)}
}

func (o *bridgeOutputCapture) write(chunk []byte) bool {
	o.mu.Lock()
	o.buf.Write(chunk)
	o.mu.Unlock()
	select {
	case o.ch <- struct{}{}:
	default:
	}
	return true
}

func (o *bridgeOutputCapture) waitFor(t *testing.T, want string, timeout time.Duration) {
	t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		o.mu.Lock()
		got := o.buf.String()
		o.mu.Unlock()
		if got == want {
			return
		}
		select {
		case <-o.ch:
		case <-timer.C:
			o.mu.Lock()
			got = o.buf.String()
			o.mu.Unlock()
			if got == want {
				return
			}
			t.Fatalf("output = %q, want %q", got, want)
		}
	}
}

type bridgeBlackholePipeDuplex struct {
	net.Conn
	bh     atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func newBridgeBlackholePipeDuplex(c net.Conn) *bridgeBlackholePipeDuplex {
	return &bridgeBlackholePipeDuplex{Conn: c, closed: make(chan struct{})}
}

func (b *bridgeBlackholePipeDuplex) blackhole()        { b.bh.Store(true) }
func (b *bridgeBlackholePipeDuplex) CloseWrite() error { return nil }
func (b *bridgeBlackholePipeDuplex) Read(p []byte) (int, error) {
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
		n, err := b.Conn.Read(p)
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
func (b *bridgeBlackholePipeDuplex) Write(p []byte) (int, error) {
	if b.bh.Load() {
		return len(p), nil
	}
	return b.Conn.Write(p)
}
func (b *bridgeBlackholePipeDuplex) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.Conn.Close()
}

func newBridgeResumeEchoManager(t *testing.T) (*resume.Manager, string) {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { mgr.Close() })
	go func() {
		vc, err := mgr.Accept()
		if err != nil {
			return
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
	return mgr, hostKeyLine
}

// bridgeFakeResumeTransport wires dial.Dial (with resumeMode=true) to an
// in-process resume.Manager whose relay connections can be dropped on demand
// and gated on redial so tests can deterministically observe detached/reattached
// states.
type bridgeFakeResumeTransport struct {
	*linktest.StubRelayTransport
	hostKey        string
	mgr            *resume.Manager
	blackholeFirst bool

	mu          sync.Mutex
	conns       []net.Conn
	dialCount   int
	blockRedial <-chan struct{}
	firstBH     *bridgeBlackholePipeDuplex
}

func newBridgeFakeResumeTransport(hostKey string, mgr *resume.Manager, blockRedial <-chan struct{}, blackholeFirst bool) *bridgeFakeResumeTransport {
	t := &bridgeFakeResumeTransport{
		hostKey:        hostKey,
		mgr:            mgr,
		blockRedial:    blockRedial,
		blackholeFirst: blackholeFirst,
	}
	t.StubRelayTransport = &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return bridgeFakeResumePunch{hostKey: t.hostKey}, nil
		},
		DialRelayFn: func(ctx context.Context) (link.Duplex, error) {
			t.mu.Lock()
			t.dialCount++
			n := t.dialCount
			gate := t.blockRedial
			t.mu.Unlock()

			if n > 1 && gate != nil {
				select {
				case <-gate:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}

			c1, c2 := net.Pipe()
			var d link.Duplex = bridgePipeDuplex{c1}
			t.mu.Lock()
			t.conns = append(t.conns, c2)
			if t.blackholeFirst && n == 1 {
				bh := newBridgeBlackholePipeDuplex(c1)
				t.firstBH = bh
				d = bh
			}
			t.mu.Unlock()
			go func() { _ = t.mgr.Serve(c2) }()
			return d, nil
		},
	}
	return t
}

func (t *bridgeFakeResumeTransport) dropConn(idx int) {
	t.mu.Lock()
	var c net.Conn
	if idx < len(t.conns) {
		c = t.conns[idx]
	}
	t.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

type bridgeFakeResumePunch struct{ hostKey string }

func (p bridgeFakeResumePunch) Exchange(link.PunchReq) (link.PunchResp, error) {
	return link.PunchResp{OK: true, Resume: true, HostKey: p.hostKey}, nil
}
func (bridgeFakeResumePunch) Close() error { return nil }

// TestBridgeSessionSurvivesRemoteTransportDropAndReattaches is the R1
// regression test: wires a real resume.Manager + dial.Dial (resumeMode=true)
// through bridge.Session (no 127.0.0.1 TCP loopback), proves bidirectional
// bytes flow, drops the remote transport mid-session, verifies OnLink(false) ->
// buffered non-blocking writes -> REATTACH -> OnLink(true) with zero OnClose,
// ordered replay of buffered writes, and clean teardown on Close.
func TestBridgeSessionSurvivesRemoteTransportDropAndReattaches(t *testing.T) {
	t.Parallel()
	mgr, hostKeyLine := newBridgeResumeEchoManager(t)

	redialGate := make(chan struct{})
	tr := newBridgeFakeResumeTransport(hostKeyLine, mgr, redialGate, false)

	var (
		closedCnt atomic.Int32
		dataAfter atomic.Bool
	)
	out := newBridgeOutputCapture()
	linkCh := make(chan bool, 16)
	closedCh := make(chan error, 1)

	s, err := bridge.Start(bridge.Config{
		Relay: "127.0.0.1:2222", Target: "gpu.tunn", Port: "22",
		Transport: tr,
		OnData: func(chunk []byte) bool {
			if closedCnt.Load() > 0 {
				dataAfter.Store(true)
			}
			return out.write(chunk)
		},
		OnLink: func(up bool) {
			linkCh <- up
		},
		OnClose: func(err error) {
			closedCnt.Add(1)
			closedCh <- err
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Close() }()

	waitOutput := func(want string) {
		t.Helper()
		out.waitFor(t, want, 8*time.Second)
	}

	waitLink := func(want bool) {
		t.Helper()
		deadline := time.After(6 * time.Second)
		for {
			select {
			case got := <-linkCh:
				if got == want {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for OnLink(%v)", want)
			}
		}
	}

	// 1. Initial bidirectional flow over resume session.
	if err := s.Write([]byte("before-drop\n")); err != nil {
		t.Fatalf("Write(before-drop): %v", err)
	}
	waitOutput("before-drop\n")
	waitLink(true)
	if got := mgr.SessionCount(); got != 1 {
		t.Fatalf("mgr.SessionCount() = %d, want 1", got)
	}

	// 2. Drop the underlying remote transport while redial is gated.
	tr.dropConn(0)
	waitLink(false)

	// Session must remain open while detached (no OnClose).
	if closedCnt.Load() != 0 {
		t.Fatalf("OnClose fired %d times while link detached, want 0", closedCnt.Load())
	}

	// 3. Writes during the drop must succeed without blocking and replay in
	// order after REATTACH.
	if err := s.Write([]byte("buffered-1\n")); err != nil {
		t.Fatalf("Write(buffered-1): %v", err)
	}
	if err := s.Write([]byte("buffered-2\n")); err != nil {
		t.Fatalf("Write(buffered-2): %v", err)
	}

	// 4. Allow redial to complete -> REATTACH -> OnLink(true).
	close(redialGate)
	waitLink(true)
	waitOutput("before-drop\nbuffered-1\nbuffered-2\n")

	// Still the exact same resume session on the node.
	if got := mgr.SessionCount(); got != 1 {
		t.Fatalf("mgr.SessionCount() after reattach = %d, want 1", got)
	}
	if closedCnt.Load() != 0 {
		t.Fatalf("OnClose fired %d times after reattach, want 0", closedCnt.Load())
	}

	// 5. Further writes/reads keep working.
	if err := s.Write([]byte("after-reattach\n")); err != nil {
		t.Fatalf("Write(after-reattach): %v", err)
	}
	waitOutput("before-drop\nbuffered-1\nbuffered-2\nafter-reattach\n")

	// 6. Close tears down cleanly and fires OnClose exactly once, strictly
	// after the final OnData.
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("OnClose did not fire on Close")
	}
	if closedCnt.Load() != 1 {
		t.Fatalf("OnClose count = %d, want 1", closedCnt.Load())
	}
	if dataAfter.Load() {
		t.Fatal("OnData fired after OnClose")
	}
}

// TestBridgeSessionProbeRecoversBlackholedTransport (R3) verifies that
// Session.Probe() is non-blocking and wakes a silently blackholed live resume
// transport to detach within ProbeTimeout (~2s) and reattach well under
// DeadTimeout (15s).
func TestBridgeSessionProbeRecoversBlackholedTransport(t *testing.T) {
	t.Parallel()
	mgr, hostKeyLine := newBridgeResumeEchoManager(t)

	tr := newBridgeFakeResumeTransport(hostKeyLine, mgr, nil, true)

	out := newBridgeOutputCapture()
	linkCh := make(chan bool, 16)
	s, err := bridge.Start(bridge.Config{
		Relay:     "127.0.0.1:2222",
		Target:    "gpu.tunn",
		Port:      "22",
		Transport: tr,
		OnData:    out.write,
		OnLink:    func(up bool) { linkCh <- up },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Write([]byte("before-bh\n")); err != nil {
		t.Fatalf("Write(before-bh): %v", err)
	}
	out.waitFor(t, "before-bh\n", 5*time.Second)

	// Drain initial link=true.
	select {
	case up := <-linkCh:
		if !up {
			t.Fatal("initial OnLink = false, want true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial OnLink(true)")
	}

	tr.mu.Lock()
	bh := tr.firstBH
	tr.mu.Unlock()
	if bh == nil {
		t.Fatal("first transport not recorded")
	}
	bh.blackhole()

	// Without Probe(), silent blackhole does not detach quickly.
	select {
	case up := <-linkCh:
		t.Fatalf("unexpected OnLink(%v) before Probe()", up)
	case <-time.After(400 * time.Millisecond):
	}

	if err := s.Write([]byte("after-probe\n")); err != nil {
		t.Fatalf("Write(after-probe): %v", err)
	}
	// Repeated Probe() calls must remain non-blocking.
	s.Probe()
	s.Probe()

	out.waitFor(t, "before-bh\nafter-probe\n", 5*time.Second)
	if got := mgr.SessionCount(); got != 1 {
		t.Fatalf("mgr.SessionCount() = %d, want 1", got)
	}
}
