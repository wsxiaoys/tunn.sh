package bridge

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/resume"
)

// fakeTransport stands in for the in-process relay client: its punch answers
// with no candidates (so the race goes straight to the relay) and its DialRelay
// dials a local echo server, so the test exercises the session wiring without a
// node.
type fakeTransport struct {
	echoAddr string
	dialed   atomic.Int32
}

func (f *fakeTransport) StartPunch(context.Context) (dial.RelayPunch, error) {
	return fakePunch{}, nil
}

func (f *fakeTransport) DialRelay(context.Context) (dial.Duplex, error) {
	f.dialed.Add(1)
	c, err := net.Dial("tcp", f.echoAddr)
	if err != nil {
		return nil, err
	}
	return c.(*net.TCPConn), nil // *net.TCPConn has Read/Write/Close/CloseWrite
}

// Relay answers the in-room peer-relay signaling with no relay, so the race
// skips its peer-relay window and falls straight to the relay.
func (f *fakeTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay available"}, nil
}

type fakePunch struct{}

func (fakePunch) Exchange(proto.PunchReq) (proto.PunchResp, error) {
	return proto.PunchResp{OK: false, Error: "no direct link"}, nil
}
func (fakePunch) Close() error { return nil }

// startEcho runs a loopback echo server and returns its address.
func startEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

type pipeDuplex struct {
	net.Conn
}

func (p pipeDuplex) CloseWrite() error { return nil }

func withTransport(t *testing.T, tr dial.RelayTransport) {
	t.Helper()
	old := newTransport
	newTransport = func(Config) dial.RelayTransport { return tr }
	t.Cleanup(func() { newTransport = old })
}

func newResumeEchoManager(t *testing.T) (*resume.Manager, string) {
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

type outputCapture struct {
	mu  sync.Mutex
	buf bytes.Buffer
	ch  chan struct{}
}

func newOutputCapture() *outputCapture {
	return &outputCapture{ch: make(chan struct{}, 1)}
}

func (o *outputCapture) write(chunk []byte) bool {
	o.mu.Lock()
	o.buf.Write(chunk)
	o.mu.Unlock()
	select {
	case o.ch <- struct{}{}:
	default:
	}
	return true
}

func (o *outputCapture) waitFor(t *testing.T, want string, timeout time.Duration) {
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

// fakeResumeTransport wires dial.Run (with resumeMode=true) to an in-process
// resume.Manager whose relay connections can be dropped on demand and gated on
// redial so tests can deterministically observe detached/reattached states.
type fakeResumeTransport struct {
	hostKey        string
	mgr            *resume.Manager
	blackholeFirst bool

	mu          sync.Mutex
	conns       []net.Conn
	dialCount   int
	blockRedial <-chan struct{}
	firstBH     *blackholeablePipeDuplex
}

func (t *fakeResumeTransport) StartPunch(context.Context) (dial.RelayPunch, error) {
	return fakeResumePunch{hostKey: t.hostKey}, nil
}

func (t *fakeResumeTransport) DialRelay(ctx context.Context) (dial.Duplex, error) {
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
	var d dial.Duplex = pipeDuplex{c1}
	t.mu.Lock()
	t.conns = append(t.conns, c2)
	if t.blackholeFirst && n == 1 {
		bh := newBlackholeablePipeDuplex(c1)
		t.firstBH = bh
		d = bh
	}
	t.mu.Unlock()
	go func() { _ = t.mgr.Serve(c2) }()
	return d, nil
}

func (t *fakeResumeTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay available"}, nil
}

func (t *fakeResumeTransport) dropConn(idx int) {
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

type fakeResumePunch struct{ hostKey string }

func (p fakeResumePunch) Exchange(proto.PunchReq) (proto.PunchResp, error) {
	return proto.PunchResp{OK: true, Resume: true, HostKey: p.hostKey}, nil
}
func (fakeResumePunch) Close() error { return nil }

// blockingTransport accepts DialRelay only when ctx is canceled, keeping
// dial.Run from reading Stdin so Session.Write can deterministically hit the
// bounded write queue cap.
type blockingTransport struct{}

func (blockingTransport) StartPunch(context.Context) (dial.RelayPunch, error) {
	return fakePunch{}, nil
}
func (blockingTransport) DialRelay(ctx context.Context) (dial.Duplex, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}
func (blockingTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay available"}, nil
}

// TestSessionSurvivesRemoteTransportDropAndReattaches is the R1 regression
// test: wires a real resume.Manager + dial.Run (resumeMode=true) through
// dialbridge.Session (no 127.0.0.1 TCP loopback), proves bidirectional bytes
// flow, drops the remote transport mid-session, verifies OnLink(false) ->
// buffered non-blocking writes -> REATTACH -> OnLink(true) with zero OnClose,
// ordered replay of buffered writes, and clean teardown on Close.
func TestSessionSurvivesRemoteTransportDropAndReattaches(t *testing.T) {
	mgr, hostKeyLine := newResumeEchoManager(t)

	redialGate := make(chan struct{})
	tr := &fakeResumeTransport{
		hostKey:     hostKeyLine,
		mgr:         mgr,
		blockRedial: redialGate,
	}
	withTransport(t, tr)

	var (
		closedCnt atomic.Int32
		dataAfter atomic.Bool
	)
	out := newOutputCapture()
	linkCh := make(chan bool, 16)
	closedCh := make(chan error, 1)

	s, err := Start(Config{
		Relay: "127.0.0.1:2222", Target: "gpu.tunn", Port: "22",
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

// TestSessionServesRelayPath: a caller writing to Session.Write and calling
// CloseWrite gets the relay path echo back through OnData, followed by OnClose.
func TestSessionServesRelayPath(t *testing.T) {
	ft := &fakeTransport{echoAddr: startEcho(t)}
	withTransport(t, ft)

	var (
		mu        sync.Mutex
		got       bytes.Buffer
		closed    atomic.Bool
		dataAfter atomic.Bool
	)
	done := make(chan error, 1)
	routeCh := make(chan dial.Route, 4)

	s, err := Start(Config{
		Relay: "127.0.0.1:2222", Target: "gpu.tunn", Port: "22",
		OnData: func(chunk []byte) bool {
			if closed.Load() {
				dataAfter.Store(true)
			}
			mu.Lock()
			got.Write(chunk)
			mu.Unlock()
			return true
		},
		OnRoute: func(rt dial.Route) { routeCh <- rt },
		OnClose: func(err error) {
			closed.Store(true)
			done <- err
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Write([]byte("hi\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case rt := <-routeCh:
		if rt.Kind != "relay" {
			t.Fatalf("OnRoute kind = %q, want relay", rt.Kind)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("OnRoute was never called after a live relay session")
	}
	if rt, ok := s.Route(); !ok || rt.Kind != "relay" {
		t.Fatalf("Route() = (%+v, %v), want relay", rt, ok)
	}
	if err := s.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}

	select {
	case cerr := <-done:
		if cerr != nil {
			t.Fatalf("OnClose err = %v, want nil", cerr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for OnClose")
	}

	mu.Lock()
	echo := got.String()
	mu.Unlock()
	if echo != "hi\n" {
		t.Fatalf("echo through session = %q, want %q", echo, "hi\n")
	}
	if dataAfter.Load() {
		t.Fatal("OnData fired after OnClose")
	}
	if ft.dialed.Load() != 1 {
		t.Fatalf("relay dials = %d, want 1", ft.dialed.Load())
	}
}

// TestSessionOnDataFalseStopsSession: returning false from OnData signals a
// closed consumer port, stopping dial.Run and invoking OnClose once.
func TestSessionOnDataFalseStopsSession(t *testing.T) {
	ft := &fakeTransport{echoAddr: startEcho(t)}
	withTransport(t, ft)

	var closedCnt atomic.Int32
	done := make(chan error, 1)

	s, err := Start(Config{
		Relay: "127.0.0.1:2222", Target: "gpu.tunn", Port: "22",
		OnData: func([]byte) bool {
			return false
		},
		OnClose: func(err error) {
			closedCnt.Add(1)
			done <- err
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Write([]byte("ping\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("OnClose err = nil, want non-nil consumer closed error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for session to stop after OnData returned false")
	}
	if closedCnt.Load() != 1 {
		t.Fatalf("OnClose count = %d, want 1", closedCnt.Load())
	}
}

// TestSessionCloseIsIdempotentAndRejectsWrites: Close stops the session
// cleanly, tolerates repeated calls, and rejects subsequent writes.
func TestSessionCloseIsIdempotentAndRejectsWrites(t *testing.T) {
	withTransport(t, blockingTransport{})

	var closedCnt atomic.Int32
	s, err := Start(Config{
		Relay: "127.0.0.1:2222", Target: "gpu.tunn", Port: "22",
		OnClose: func(error) { closedCnt.Add(1) },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if err := s.Close(); err != nil {
		t.Fatalf("Close(1): %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close(2): %v", err)
	}
	if closedCnt.Load() != 1 {
		t.Fatalf("OnClose count = %d, want 1", closedCnt.Load())
	}
	if err := s.Write([]byte("late")); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("Write after Close = %v, want io.ErrClosedPipe", err)
	}
}

// TestSessionWriteBufferFull: Write never blocks even if dial.Run has not
// started draining Stdin, and returns ErrWriteBufferFull once the 4 MiB cap
// would be exceeded.
func TestSessionWriteBufferFull(t *testing.T) {
	withTransport(t, blockingTransport{})

	s, err := Start(Config{
		Relay: "127.0.0.1:2222", Target: "gpu.tunn", Port: "22",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Close() }()

	chunk := make([]byte, 1<<20) // 1 MiB
	for i := 0; i < 4; i++ {
		if err := s.Write(chunk); err != nil {
			t.Fatalf("Write %d within cap: %v", i, err)
		}
	}
	if err := s.Write([]byte{1}); !errors.Is(err, ErrWriteBufferFull) {
		t.Fatalf("Write over cap = %v, want ErrWriteBufferFull", err)
	}
	// Empty write is still a no-op even at cap.
	if err := s.Write(nil); err != nil {
		t.Fatalf("Write(nil) = %v, want nil", err)
	}
}

// TestSessionLinkReportsState: the dial engine reports the resume transport's
// state through Config.OnLink; the session caches it and forwards it.
func TestSessionLinkReportsState(t *testing.T) {
	withTransport(t, blockingTransport{})

	var (
		mu       sync.Mutex
		reported []bool
	)
	s, err := Start(Config{
		Relay: "127.0.0.1:2222", Target: "gpu.tunn", Port: "22",
		OnLink: func(up bool) {
			mu.Lock()
			reported = append(reported, up)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = s.Close() }()

	if up, known := s.Link(); known || up {
		t.Fatalf("Link before any report = (%v,%v), want (false,false)", up, known)
	}

	s.cfg.OnLink(true)
	if up, known := s.Link(); !known || !up {
		t.Fatalf("Link after up = (%v,%v), want (true,true)", up, known)
	}

	s.cfg.OnLink(false)
	if up, known := s.Link(); !known || up {
		t.Fatalf("Link after down = (%v,%v), want (false,true)", up, known)
	}
	if _, ok := s.Route(); ok {
		t.Fatal("a link change must not fabricate a route")
	}

	s.cfg.OnLink(true)
	if up, known := s.Link(); !known || !up {
		t.Fatalf("Link after reattach = (%v,%v), want (true,true)", up, known)
	}

	want := []bool{true, false, true}
	mu.Lock()
	got := append([]bool(nil), reported...)
	mu.Unlock()
	if len(got) != len(want) {
		t.Fatalf("forwarded reports = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("forwarded reports = %v, want %v", got, want)
		}
	}
}

// blackholeDuplex simulates a stalled non-resume connection whose Read ignores
// CloseWrite and only unblocks when Close is called.
type blackholeDuplex struct {
	once   sync.Once
	closed chan struct{}
}

func (b *blackholeDuplex) Read([]byte) (int, error) {
	<-b.closed
	return 0, io.EOF
}
func (b *blackholeDuplex) Write(p []byte) (int, error) { return len(p), nil }
func (b *blackholeDuplex) CloseWrite() error           { return nil }
func (b *blackholeDuplex) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

type blackholeRelayTransport struct{}

func (blackholeRelayTransport) StartPunch(context.Context) (dial.RelayPunch, error) {
	return fakePunch{}, nil
}
func (blackholeRelayTransport) DialRelay(context.Context) (dial.Duplex, error) {
	return &blackholeDuplex{closed: make(chan struct{})}, nil
}
func (blackholeRelayTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay available"}, nil
}

// TestSessionCloseUnblocksBlackholedNonResumePipe verifies that Session.Close
// cancels a non-resume dial.Run even when the remote connection ignores
// CloseWrite and only unblocks Read on Close.
func TestSessionCloseUnblocksBlackholedNonResumePipe(t *testing.T) {
	withTransport(t, blackholeRelayTransport{})

	routeCh := make(chan dial.Route, 1)
	s, err := Start(Config{
		Relay: "127.0.0.1:2222", Target: "gpu.tunn", Port: "22",
		OnRoute: func(rt dial.Route) { routeCh <- rt },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	select {
	case <-routeCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for non-resume relay route to settle")
	}

	done := make(chan error, 1)
	go func() { done <- s.Close() }()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Session.Close hung on blackholed non-resume pipe")
	}
}

// blackholeablePipeDuplex wraps a net.Conn so it behaves normally until
// blackhole() is called, after which writes silently succeed and reads block
// until Close() (no FIN/RST).
type blackholeablePipeDuplex struct {
	net.Conn
	bh     atomic.Bool
	closed chan struct{}
	once   sync.Once
}

func newBlackholeablePipeDuplex(c net.Conn) *blackholeablePipeDuplex {
	return &blackholeablePipeDuplex{Conn: c, closed: make(chan struct{})}
}

func (b *blackholeablePipeDuplex) blackhole()        { b.bh.Store(true) }
func (b *blackholeablePipeDuplex) CloseWrite() error { return nil }
func (b *blackholeablePipeDuplex) Read(p []byte) (int, error) {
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
func (b *blackholeablePipeDuplex) Write(p []byte) (int, error) {
	if b.bh.Load() {
		return len(p), nil
	}
	return b.Conn.Write(p)
}
func (b *blackholeablePipeDuplex) Close() error {
	b.once.Do(func() { close(b.closed) })
	return b.Conn.Close()
}

// TestSessionProbeRecoversBlackholedTransport (R3) verifies that Session.Probe()
// is non-blocking and wakes a silently blackholed live resume transport to
// detach within ProbeTimeout (~2s) and reattach well under DeadTimeout (15s).
func TestSessionProbeRecoversBlackholedTransport(t *testing.T) {
	mgr, hostKeyLine := newResumeEchoManager(t)

	tr := &fakeResumeTransport{hostKey: hostKeyLine, mgr: mgr, blackholeFirst: true}
	withTransport(t, tr)

	out := newOutputCapture()
	linkCh := make(chan bool, 16)
	s, err := Start(Config{
		Relay:  "127.0.0.1:2222",
		Target: "gpu.tunn",
		Port:   "22",
		OnData: out.write,
		OnLink: func(up bool) { linkCh <- up },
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
