package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	p.dl.HandlePunch(p.ctx, req)
	return link.PunchResp{
		OK:         true,
		HostKey:    p.hostKey,
		Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: p.dl.Port()}},
		Resume:     true,
	}, nil
}

func (p *inProcResumePunch) Close() error { return nil }

// TestSpliceStdioResumeEndToEndSequentialStdinEOF drives real dial.Dial +
// spliceStdio against a real listener.Listener (ServerDefaults MaxSessions=64,
// DefaultGraceTTL=15m) across 70 sequential connections closed via stdin EOF
// (simulating OpenSSH ProxyCommand exits), verifying every session flushes
// frameClose so ResumeSessionCount returns to 0 promptly.
func TestSpliceStdioResumeEndToEndSequentialStdinEOF(t *testing.T) {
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
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 20*time.Second)
		conn, err := dial.Dial(dialCtx, dial.Config{
			Relay:          "relay",
			Target:         "tinybox.tunn",
			Port:           "22",
			StunPrimary:    "off",
			Log:            io.Discard,
			HeadStart:      8 * time.Second,
			LANDialTimeout: 10 * time.Second,
			RelayTransport: relay,
			Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
				return nil, func() {}
			},
		})
		dialCancel()
		if err != nil {
			t.Fatalf("iter %d/%d: dial.Dial failed (ResumeSessionCount=%d): %v", i+1, totalConns, dl.ResumeSessionCount(), err)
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

		deadline := time.Now().Add(2 * time.Second)
		for dl.ResumeSessionCount() != 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if got := dl.ResumeSessionCount(); got != 0 {
			t.Fatalf("iter %d/%d: ResumeSessionCount = %d after stdin EOF, want 0", i+1, totalConns, got)
		}
	}
}
