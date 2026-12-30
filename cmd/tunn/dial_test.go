package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/listener"
)

// fakeResumeDialConn simulates a resumeConn whose CloseWrite is a strict no-op
// and whose Read stays blocked until Close() is called (returning net.ErrClosed).
type fakeResumeDialConn struct {
	mu          sync.Mutex
	written     bytes.Buffer
	closeWrites int
	closed      bool
	closedCh    chan struct{}
	readEntered chan struct{}
	enterOnce   sync.Once
	readErr     error
	closeHook   func()
}

func newFakeResumeDialConn() *fakeResumeDialConn {
	return &fakeResumeDialConn{
		closedCh:    make(chan struct{}),
		readEntered: make(chan struct{}),
	}
}

func (c *fakeResumeDialConn) IsResumeConn() bool { return true }

func (c *fakeResumeDialConn) Read(p []byte) (int, error) {
	c.enterOnce.Do(func() { close(c.readEntered) })
	<-c.closedCh
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.readErr != nil {
		return 0, c.readErr
	}
	return 0, net.ErrClosed
}

func (c *fakeResumeDialConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, net.ErrClosed
	}
	return c.written.Write(p)
}

func (c *fakeResumeDialConn) CloseWrite() error {
	c.mu.Lock()
	c.closeWrites++
	c.mu.Unlock()
	return nil
}

func (c *fakeResumeDialConn) Close() error {
	c.mu.Lock()
	first := !c.closed
	c.closed = true
	hook := c.closeHook
	c.mu.Unlock()
	if first {
		if hook != nil {
			hook()
		}
		close(c.closedCh)
	}
	return nil
}

func (c *fakeResumeDialConn) failRead(err error) {
	c.mu.Lock()
	first := !c.closed
	c.readErr = err
	c.closed = true
	c.mu.Unlock()
	if first {
		close(c.closedCh)
	}
}

func (c *fakeResumeDialConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

func (c *fakeResumeDialConn) bytesWritten() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.written.String()
}

func (c *fakeResumeDialConn) LocalAddr() net.Addr              { return fakeDialAddr{} }
func (c *fakeResumeDialConn) RemoteAddr() net.Addr             { return fakeDialAddr{} }
func (c *fakeResumeDialConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeResumeDialConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeResumeDialConn) SetWriteDeadline(time.Time) error { return nil }

type fakeDialAddr struct{}

func (fakeDialAddr) Network() string { return "tunn-test" }
func (fakeDialAddr) String() string  { return "tunn-test" }

// fakeHalfCloseConn simulates a non-resume direct/relay connection that
// supports true half-close via CloseWrite: after CloseWrite is called, the
// remote sends replyPayload and then cleanly returns io.EOF.
type fakeHalfCloseConn struct {
	mu           sync.Mutex
	written      bytes.Buffer
	replyPayload []byte
	halfClosed   chan struct{}
	halfOnce     sync.Once
	closed       atomic.Bool
	closeOrder   []string
	sentReply    bool
}

func newFakeHalfCloseConn(reply string) *fakeHalfCloseConn {
	return &fakeHalfCloseConn{
		replyPayload: []byte(reply),
		halfClosed:   make(chan struct{}),
	}
}

func (c *fakeHalfCloseConn) Read(p []byte) (int, error) {
	<-c.halfClosed
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	if !c.sentReply {
		c.sentReply = true
		n := copy(p, c.replyPayload)
		return n, nil
	}
	return 0, io.EOF
}

func (c *fakeHalfCloseConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	return c.written.Write(p)
}

func (c *fakeHalfCloseConn) CloseWrite() error {
	c.halfOnce.Do(func() {
		c.mu.Lock()
		c.closeOrder = append(c.closeOrder, "CloseWrite")
		c.mu.Unlock()
		close(c.halfClosed)
	})
	return nil
}

func (c *fakeHalfCloseConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.mu.Lock()
		c.closeOrder = append(c.closeOrder, "Close")
		c.mu.Unlock()
		c.halfOnce.Do(func() { close(c.halfClosed) })
	}
	return nil
}

func (c *fakeHalfCloseConn) LocalAddr() net.Addr              { return fakeDialAddr{} }
func (c *fakeHalfCloseConn) RemoteAddr() net.Addr             { return fakeDialAddr{} }
func (c *fakeHalfCloseConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeHalfCloseConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeHalfCloseConn) SetWriteDeadline(time.Time) error { return nil }

func TestSpliceStdioResumeClosesOnStdinEOF(t *testing.T) {
	t.Parallel()
	conn := newFakeResumeDialConn()
	var stdout bytes.Buffer

	done := make(chan error, 1)
	go func() {
		done <- spliceStdio(context.Background(), conn, strings.NewReader("bye-payload"), &stdout)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("spliceStdio returned error on clean stdin EOF: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = conn.Close()
		t.Fatal("spliceStdio hung after stdin EOF on resume connection")
	}

	if !conn.isClosed() {
		t.Fatal("expected resume conn.Close() to be called on stdin EOF")
	}
	if got := conn.bytesWritten(); got != "bye-payload" {
		t.Fatalf("written = %q, want %q", got, "bye-payload")
	}
}

func TestSpliceStdioNonResumePreservesHalfClose(t *testing.T) {
	t.Parallel()
	conn := newFakeHalfCloseConn("drained-response")
	if dial.IsResumeConn(conn) {
		t.Fatal("non-resume conn reported dial.IsResumeConn == true")
	}
	var stdout bytes.Buffer

	done := make(chan error, 1)
	go func() {
		done <- spliceStdio(context.Background(), conn, strings.NewReader("request"), &stdout)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("spliceStdio returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		_ = conn.Close()
		t.Fatal("spliceStdio hung on non-resume half-close connection")
	}

	if stdout.String() != "drained-response" {
		t.Fatalf("stdout = %q, want %q", stdout.String(), "drained-response")
	}
	conn.mu.Lock()
	order := append([]string(nil), conn.closeOrder...)
	written := conn.written.String()
	conn.mu.Unlock()
	if written != "request" {
		t.Fatalf("written = %q, want %q", written, "request")
	}
	if len(order) != 2 || order[0] != "CloseWrite" || order[1] != "Close" {
		t.Fatalf("close order = %v, want [CloseWrite Close]", order)
	}
}

func TestSpliceStdioContextCancelClosesWithoutError(t *testing.T) {
	t.Parallel()
	conn := newFakeResumeDialConn()
	stdinR, stdinW := io.Pipe()
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
	})
	var stdout bytes.Buffer

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- spliceStdio(ctx, conn, stdinR, &stdout)
	}()

	select {
	case <-conn.readEntered:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("spliceStdio never entered conn.Read")
	}

	cancel()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("spliceStdio returned error after ctx cancel: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("spliceStdio did not exit after ctx cancel")
	}
	if !conn.isClosed() {
		t.Fatal("expected conn.Close() to be called on ctx cancel")
	}
}

func TestSpliceStdioRemoteErrorSurfaced(t *testing.T) {
	t.Parallel()
	conn := newFakeResumeDialConn()
	stdinR, stdinW := io.Pipe()
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
	})
	var stdout bytes.Buffer

	done := make(chan error, 1)
	go func() {
		done <- spliceStdio(context.Background(), conn, stdinR, &stdout)
	}()

	select {
	case <-conn.readEntered:
	case <-time.After(2 * time.Second):
		_ = conn.Close()
		t.Fatal("spliceStdio never entered conn.Read")
	}

	wantErr := errors.New("resume: reattach grace period expired")
	conn.failRead(wantErr)

	select {
	case err := <-done:
		if !errors.Is(err, wantErr) {
			t.Fatalf("spliceStdio err = %v, want %v", err, wantErr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("spliceStdio hung waiting for stdin after remote error")
	}
}

func TestRunDialSessionContextCancelRemovesTracker(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	tracker := newDialSessionTrackerWithPID(stateDir, os.Getpid(), "tinybox.tunn", "22")
	conn := newFakeResumeDialConn()
	stdinR, stdinW := io.Pipe()
	t.Cleanup(func() {
		_ = stdinR.Close()
		_ = stdinW.Close()
	})
	var stdout, stderr bytes.Buffer

	ctx, cancel := context.WithCancel(context.Background())
	codeCh := make(chan int, 1)
	go func() {
		codeCh <- runDialSession(ctx, func(context.Context) (net.Conn, error) {
			return conn, nil
		}, tracker, stdinR, &stdout, &stderr)
	}()

	select {
	case <-conn.readEntered:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("spliceStdio never started reading")
	}

	sessionFile := filepath.Join(stateDir, dialSessionsDirName, fmt.Sprintf("%d.json", os.Getpid()))
	if _, err := os.Stat(sessionFile); err != nil {
		cancel()
		t.Fatalf("expected session tracker file %s to exist while active: %v", sessionFile, err)
	}

	cancel()

	select {
	case code := <-codeCh:
		if code != 0 {
			t.Fatalf("runDialSession exit code = %d, want 0 (stderr=%q)", code, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("runDialSession did not exit after ctx cancel")
	}

	if stderr.Len() != 0 {
		t.Fatalf("unexpected stderr on clean cancellation: %q", stderr.String())
	}
	if !conn.isClosed() {
		t.Fatal("expected conn.Close() to run on cancellation")
	}
	if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
		t.Fatalf("expected session tracker file %s to be removed, stat err = %v", sessionFile, err)
	}
}

// inProcResumeRelayTransport implements link.RelayTransport for end-to-end
// cmd/tunn dial tests against an in-process listener.Listener.
type inProcResumeRelayTransport struct {
	dl      *listener.Listener
	hostKey string
}

func (r *inProcResumeRelayTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	return &inProcResumePunch{ctx: ctx, dl: r.dl, hostKey: r.hostKey}, nil
}

func (r *inProcResumeRelayTransport) DialRelay(context.Context) (link.Duplex, error) {
	return nil, errors.New("relay fallback disabled in test")
}

func (r *inProcResumeRelayTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	return link.RelayResp{OK: false, Code: link.ErrCodeNoRelay}, nil
}

type inProcResumePunch struct {
	ctx     context.Context
	dl      *listener.Listener
	hostKey string
}

func (p *inProcResumePunch) Exchange(req link.PunchReq) (link.PunchResp, error) {
	// Register only the one-time token: this loopback-only spliceStdio test
	// advertises 127.0.0.1 exclusively, so omit caller NIC candidates to avoid
	// spraying competing prflx QUIC handshakes whose canceled losers pile up
	// in the listener's 64-slot unauthenticated handshake cap during 70 rapid iters.
	p.dl.HandlePunch(p.ctx, link.PunchReq{Token: req.Token})
	return link.PunchResp{
		OK:         true,
		HostKey:    p.hostKey,
		Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: p.dl.Port()}},
		Resume:     true,
	}, nil
}

func (p *inProcResumePunch) Close() error { return nil }

type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestSpliceStdioResumeEndToEndSequentialStdinEOF drives real dial.Dial +
// spliceStdio against a real listener.Listener (ServerDefaults MaxSessions=64,
// DefaultGraceTTL=15m) across 70 sequential connections closed via stdin EOF
// (simulating OpenSSH ProxyCommand exits), verifying every session flushes
// frameClose so ResumeSessionCount returns to 0 promptly.
func TestSpliceStdioResumeEndToEndSequentialStdinEOF(t *testing.T) {
	t.Parallel()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("NewPublicKey: %v", err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	handlerDone := make(chan struct{}, 8)
	dl, err := listener.New(listener.Config{
		HostKey:     priv,
		Stun:        listener.StunConfig{Primary: "off"},
		DisableMDNS: true,
		Log:         io.Discard,
		OnStream: func(_ context.Context, c net.Conn) {
			defer func() {
				_ = c.Close()
				handlerDone <- struct{}{}
			}()
			_, _ = io.Copy(c, c)
		},
	})
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	dlCtx, dlCancel := context.WithCancel(context.Background())
	go dl.Start(dlCtx)
	t.Cleanup(func() {
		dlCancel()
		_ = dl.Close()
	})

	relay := &inProcResumeRelayTransport{dl: dl, hostKey: hostKeyLine}

	const totalConns = 70
	for i := range totalConns {
		var dialLog syncLogBuffer
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 20*time.Second)
		conn, err := dial.Dial(dialCtx, dial.Config{
			Relay:          "relay",
			Target:         "tinybox.tunn",
			Port:           "22",
			StunPrimary:    "off",
			Debug:          true,
			Log:            &dialLog,
			HeadStart:      8 * time.Second,
			LANDialTimeout: 10 * time.Second,
			RelayTransport: relay,
			Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
				return nil, func() {}
			},
		})
		dialCancel()
		if err != nil {
			t.Fatalf("iter %d/%d: dial.Dial failed (ResumeSessionCount=%d): %v\ndial log:\n%s",
				i+1, totalConns, dl.ResumeSessionCount(), err, dialLog.String())
		}
		if !dial.IsResumeConn(conn) {
			_ = conn.Close()
			t.Fatalf("iter %d/%d: dial.IsResumeConn(conn) = false, want true", i+1, totalConns)
		}

		stdinR, stdinW := io.Pipe()
		stdoutR, stdoutW := io.Pipe()
		spliceDone := make(chan error, 1)
		go func() {
			err := spliceStdio(context.Background(), conn, stdinR, stdoutW)
			_ = stdoutW.Close()
			spliceDone <- err
		}()

		msg := fmt.Sprintf("cmd-%02d", i)
		if _, err := io.WriteString(stdinW, msg); err != nil {
			_ = stdinW.Close()
			_ = stdoutR.Close()
			t.Fatalf("iter %d: write stdin: %v", i+1, err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(stdoutR, buf); err != nil {
			_ = stdinW.Close()
			_ = stdoutR.Close()
			t.Fatalf("iter %d: read echoed stdout: %v", i+1, err)
		}
		if string(buf) != msg {
			_ = stdinW.Close()
			_ = stdoutR.Close()
			t.Fatalf("iter %d: echo = %q, want %q", i+1, buf, msg)
		}

		// Simulate OpenSSH finishing the command and closing ProxyCommand stdin.
		_ = stdinW.Close()
		_ = stdoutR.Close()

		select {
		case err := <-spliceDone:
			if err != nil {
				t.Fatalf("iter %d/%d: spliceStdio returned error on stdin EOF: %v", i+1, totalConns, err)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("iter %d/%d: spliceStdio hung after stdin EOF", i+1, totalConns)
		}

		select {
		case <-handlerDone:
		case <-time.After(2 * time.Second):
			t.Fatalf("iter %d/%d: node OnStream handler did not exit after stdin EOF", i+1, totalConns)
		}

		waitForCond(t, 2*time.Second, fmt.Sprintf("iter %d/%d ResumeSessionCount == 0", i+1, totalConns), func() bool {
			return dl.ResumeSessionCount() == 0
		})
	}
}

// ── Dial session tracker (folded from dial_session_test.go) ──────────────

func TestNormalizeDialTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"workstation-a", "workstation-a"},
		{"workstation-a.tunn", "workstation-a"},
		{"build-box.TUNN", "build-box"},
		{"  exit-box.Tunn  ", "exit-box"},
		{".tunn", ".tunn"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeDialTarget(tc.in); got != tc.want {
			t.Errorf("normalizeDialTarget(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDialSessionTrackerLifecycle(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	pid := os.Getpid()

	tracker := newDialSessionTrackerWithPID(stateDir, pid, "build-box.tunn", "22")
	if tracker == nil {
		t.Fatal("expected non-nil tracker")
	}

	// EnsureWritten creates the initial record when OnRoute hasn't fired yet.
	tracker.EnsureWritten()
	sessions := readLiveDialSessions(stateDir)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 live session, got %d", len(sessions))
	}
	if sessions[0].Target != "build-box" || sessions[0].Port != "22" || sessions[0].Route != "" {
		t.Fatalf("unexpected initial session: %+v", sessions[0])
	}

	// UpdateRoute updates route, amp, and RTT.
	tracker.UpdateRoute(link.Route{
		Kind: "peer-relay",
		Amp:  true,
		RTT:  18 * time.Millisecond,
	})
	sessions = readLiveDialSessions(stateDir)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 live session after route update, got %d", len(sessions))
	}
	if sessions[0].Route != "peer-relay" || !sessions[0].Amp || sessions[0].RTTMs != 18 {
		t.Fatalf("unexpected updated session: %+v", sessions[0])
	}

	// Close removes the session file.
	tracker.Close()
	if sessions := readLiveDialSessions(stateDir); len(sessions) != 0 {
		t.Fatalf("expected 0 sessions after Close, got %+v", sessions)
	}
}

func TestReadLiveDialSessionsPrunesDeadAndSorts(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, dialSessionsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	writeRec := func(name string, rec dialSessionRecord) {
		t.Helper()
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t1 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	t2 := time.Date(2026, 4, 1, 10, 5, 0, 0, time.UTC).Format(time.RFC3339Nano)

	writeRec("101.json", dialSessionRecord{PID: 101, Target: "workstation-b.tunn", Route: "direct-wan", StartedAt: t1, UpdatedAt: t1})
	writeRec("102.json", dialSessionRecord{PID: 102, Target: "build-box", Route: "relay", StartedAt: t2, UpdatedAt: t2})
	writeRec("103.json", dialSessionRecord{PID: 103, Target: "alpha-box", Route: "direct-lan", StartedAt: t2, UpdatedAt: t2})
	writeRec("999.json", dialSessionRecord{PID: 999, Target: "dead-box", Route: "relay", StartedAt: t2, UpdatedAt: t2})

	// Non-json and malformed files should be ignored cleanly.
	if err := os.WriteFile(filepath.Join(dir, "ignore.txt"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	alive := map[int]bool{101: true, 102: true, 103: true}
	got := readLiveDialSessionsWithCheck(stateDir, func(pid int) bool { return alive[pid] })
	if len(got) != 3 {
		t.Fatalf("expected 3 live sessions, got %d: %+v", len(got), got)
	}
	// Sorted by StartedAt desc, then Target asc.
	if got[0].Target != "alpha-box" || got[1].Target != "build-box" || got[2].Target != "workstation-b" {
		t.Fatalf("unexpected order: %+v", got)
	}
	// Stale dead PID file must have been removed.
	if _, err := os.Stat(filepath.Join(dir, "999.json")); !os.IsNotExist(err) {
		t.Fatalf("expected 999.json to be removed, stat err = %v", err)
	}
}

// fakeBlackholeHalfCloseConn implements CloseWrite() as a no-op that never
// unblocks Read, simulating a non-resume transport whose peer silently dropped.
type fakeBlackholeHalfCloseConn struct {
	mu          sync.Mutex
	written     bytes.Buffer
	closeOrder  []string
	closed      atomic.Bool
	closedCh    chan struct{}
	readEntered chan struct{}
	enterOnce   sync.Once
}

func newFakeBlackholeHalfCloseConn() *fakeBlackholeHalfCloseConn {
	return &fakeBlackholeHalfCloseConn{
		closedCh:    make(chan struct{}),
		readEntered: make(chan struct{}),
	}
}

func (c *fakeBlackholeHalfCloseConn) Read([]byte) (int, error) {
	c.enterOnce.Do(func() { close(c.readEntered) })
	<-c.closedCh
	return 0, net.ErrClosed
}

func (c *fakeBlackholeHalfCloseConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed.Load() {
		return 0, net.ErrClosed
	}
	return c.written.Write(p)
}

func (c *fakeBlackholeHalfCloseConn) CloseWrite() error {
	c.mu.Lock()
	c.closeOrder = append(c.closeOrder, "CloseWrite")
	c.mu.Unlock()
	return nil
}

func (c *fakeBlackholeHalfCloseConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		c.mu.Lock()
		c.closeOrder = append(c.closeOrder, "Close")
		c.mu.Unlock()
		close(c.closedCh)
	}
	return nil
}

func (c *fakeBlackholeHalfCloseConn) LocalAddr() net.Addr              { return fakeDialAddr{} }
func (c *fakeBlackholeHalfCloseConn) RemoteAddr() net.Addr             { return fakeDialAddr{} }
func (c *fakeBlackholeHalfCloseConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeBlackholeHalfCloseConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeBlackholeHalfCloseConn) SetWriteDeadline(time.Time) error { return nil }

// fakeNoCloseWriteConn is a plain net.Conn without CloseWrite().
type fakeNoCloseWriteConn struct {
	closed   atomic.Bool
	closedCh chan struct{}
}

func (c *fakeNoCloseWriteConn) Read([]byte) (int, error) {
	<-c.closedCh
	return 0, net.ErrClosed
}
func (c *fakeNoCloseWriteConn) Write(p []byte) (int, error) { return len(p), nil }
func (c *fakeNoCloseWriteConn) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		close(c.closedCh)
	}
	return nil
}
func (c *fakeNoCloseWriteConn) LocalAddr() net.Addr              { return fakeDialAddr{} }
func (c *fakeNoCloseWriteConn) RemoteAddr() net.Addr             { return fakeDialAddr{} }
func (c *fakeNoCloseWriteConn) SetDeadline(time.Time) error      { return nil }
func (c *fakeNoCloseWriteConn) SetReadDeadline(time.Time) error  { return nil }
func (c *fakeNoCloseWriteConn) SetWriteDeadline(time.Time) error { return nil }

func TestSpliceStdioNonResumeBlackholeClosesAfterDrainTimeout(t *testing.T) {
	t.Parallel()
	conn := newFakeBlackholeHalfCloseConn()
	var stdout bytes.Buffer

	done := make(chan error, 1)
	go func() {
		done <- spliceStdioWithDrain(context.Background(), conn, strings.NewReader("req"), &stdout, 50*time.Millisecond)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("spliceStdioWithDrain returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		_ = conn.Close()
		t.Fatal("spliceStdioWithDrain hung after stdin EOF on blackholed non-resume conn")
	}

	conn.mu.Lock()
	order := append([]string(nil), conn.closeOrder...)
	conn.mu.Unlock()
	if len(order) != 2 || order[0] != "CloseWrite" || order[1] != "Close" {
		t.Fatalf("close order = %v, want [CloseWrite Close]", order)
	}
}

func TestSpliceStdioNonResumeNoCloseWriteClosesOnStdinEOF(t *testing.T) {
	t.Parallel()
	conn := &fakeNoCloseWriteConn{closedCh: make(chan struct{})}
	var stdout bytes.Buffer

	done := make(chan error, 1)
	go func() {
		done <- spliceStdio(context.Background(), conn, strings.NewReader("req"), &stdout)
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("spliceStdio returned %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		_ = conn.Close()
		t.Fatal("spliceStdio hung after stdin EOF on conn without CloseWrite")
	}
	if !conn.closed.Load() {
		t.Fatal("expected conn.Close() to be called on stdin EOF")
	}
}

func TestDialDeniedHostKeyHint(t *testing.T) {
	dataDir := t.TempDir()
	hostKey := filepath.Join(dataDir, "host_ed25519")
	hostSSH := []string{"ssh", "-i", hostKey, "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
	otherSSH := []string{"ssh", "-i", filepath.Join(dataDir, "other_key")}

	deniedCodeErr := link.NewSignalError(link.ErrCodeDenied, "tunn.sh: node is restricted")
	deniedTextErr := errors.New("tunn.sh: " + link.ErrDenied)
	offlineErr := link.NewSignalError(link.ErrCodeOffline, "tunn.sh: offline")

	if got := dialDeniedHostKeyHint(deniedCodeErr, hostSSH, dataDir); !strings.Contains(got, "host_ed25519") || !strings.Contains(got, "Restricted") {
		t.Fatalf("hint(deniedCode, hostSSH) = %q, want Restricted host_ed25519 hint", got)
	}
	if got := dialDeniedHostKeyHint(deniedTextErr, hostSSH, dataDir); got == "" {
		t.Fatal("hint(deniedText, hostSSH) = empty, want hint")
	}
	if got := dialDeniedHostKeyHint(offlineErr, hostSSH, dataDir); got != "" {
		t.Fatalf("hint(offline, hostSSH) = %q, want empty", got)
	}
	if got := dialDeniedHostKeyHint(deniedCodeErr, otherSSH, dataDir); got != "" {
		t.Fatalf("hint(denied, otherSSH) = %q, want empty", got)
	}
	if got := dialDeniedHostKeyHint(nil, hostSSH, dataDir); got != "" {
		t.Fatalf("hint(nil, hostSSH) = %q, want empty", got)
	}
}
