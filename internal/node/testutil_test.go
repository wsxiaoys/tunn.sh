package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/muxer"
)

func hostKey(t *testing.T) ed25519.PrivateKey {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	return priv
}

func signer(t *testing.T) ssh.Signer {
	_, priv, _ := ed25519.GenerateKey(rand.Reader)
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func dial(t *testing.T, srv *innerServer, key ssh.Signer) (*ssh.Client, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	served := make(chan struct{})
	go func() {
		defer close(served)
		if a, err := l.Accept(); err == nil {
			srv.serveConn(a)
		}
	}()
	b, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		_ = l.Close()
		<-served
		t.Fatal(err)
	}
	c, chans, reqs, err := ssh.NewClientConn(b, "test", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		_ = b.Close()
		_ = l.Close()
		<-served
		return nil, err
	}
	cl := ssh.NewClient(c, chans, reqs)
	t.Cleanup(func() {
		_ = cl.Close()
		<-served
	})
	return cl, nil
}

// eventually polls cond until it returns true or timeout elapses, using a
// ticker + select instead of time.Sleep.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
	}
}

// lockedBuf is a concurrency-safe bytes.Buffer for capturing log output in tests.
type lockedBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuf) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// fakeSSHChannel is a minimal ssh.Channel for unit tests.
// Its zero value (&fakeSSHChannel{}) acts as a discard/EOF stub (Read returns
// io.EOF, Close is a no-op). Construct with newFakeSSHChannel() for a pipe-backed
// channel that supports feedInput and records writes for output().
type fakeSSHChannel struct {
	inR      *io.PipeReader
	inWriter *io.PipeWriter

	mu  sync.Mutex
	out bytes.Buffer
}

func newFakeSSHChannel() *fakeSSHChannel {
	r, w := io.Pipe()
	return &fakeSSHChannel{inR: r, inWriter: w}
}

func (c *fakeSSHChannel) feedInput(s string) {
	_, _ = c.inWriter.Write([]byte(s))
}

func (c *fakeSSHChannel) output() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.String()
}

func (c *fakeSSHChannel) Read(p []byte) (int, error) {
	if c.inR == nil {
		return 0, io.EOF
	}
	return c.inR.Read(p)
}

func (c *fakeSSHChannel) Write(p []byte) (int, error) {
	if c.inR == nil {
		return len(p), nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.out.Write(p)
}

func (c *fakeSSHChannel) Close() error {
	if c.inWriter != nil {
		_ = c.inWriter.Close()
	}
	if c.inR != nil {
		return c.inR.Close()
	}
	return nil
}

func (c *fakeSSHChannel) CloseWrite() error                              { return nil }
func (c *fakeSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return true, nil }

func (c *fakeSSHChannel) Stderr() io.ReadWriter {
	return struct {
		io.Reader
		io.Writer
	}{bytes.NewReader(nil), io.Discard}
}

func waitOutput(t *testing.T, ch *fakeSSHChannel, want string) {
	t.Helper()
	eventually(t, 2*time.Second, "output containing "+want, func() bool {
		return strings.Contains(ch.output(), want)
	})
}

func runDetachedTestHelper(mode string) int {
	switch mode {
	case "exit0":
		return 0
	case "exit1":
		return 1
	case "hang-nolock":
		time.Sleep(10 * time.Second)
		return 0
	case "hold":
		stateDir := os.Getenv("TUNN_WIN_DETACHED_STATE")
		if stateDir == "" {
			return 2
		}
		l, err := lockDaemon(stateDir)
		if err != nil {
			return 3
		}
		defer l.release()
		if outFile := os.Getenv("TUNN_WIN_DETACHED_OUT"); outFile != "" {
			content := strings.Join(os.Args, "|") + "\nTUNN_DIRECT_PORT=" + os.Getenv("TUNN_DIRECT_PORT") + "\n"
			_ = os.WriteFile(outFile, []byte(content), 0o600)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		watchCtx, cleanup := watchStopEvent(ctx, stateDir)
		defer cleanup()
		<-watchCtx.Done()
		return 0
	default:
		return 4
	}
}

func TestMain(m *testing.M) {
	if mode := os.Getenv("TUNN_WIN_DETACHED_HELPER"); mode != "" {
		os.Exit(runDetachedTestHelper(mode))
	}
	// Scrub host muxer environment markers (e.g. REX_SERVER / REX_BLOCK when
	// tests run inside a live Rex terminal) so plain-shell unit tests never
	// pick up the developer's host muxer. Tests that exercise Rex override the
	// muxer environment via withEnviron explicitly.
	_ = os.Unsetenv("REX_SERVER")
	_ = os.Unsetenv("REX_BLOCK")

	// An upgrade refreshes the node's persisted user service; point the lookup at
	// a scratch home so no unit test can touch the developer's real systemd /
	// launchd config.
	dir, err := os.MkdirTemp("", "tunn-node-home")
	if err != nil {
		panic(err)
	}
	userHomeDir = func() (string, error) { return dir, nil }
	// Isolate local tunn-sh-chat discovery from any live chat.json on the
	// developer host so unrelated TermState tests stay deterministic.
	defaultChatDiscovery = newChatDiscovery()
	defaultChatDiscovery.stateDir = func() string { return filepath.Join(dir, "state") }
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func withRun(t *testing.T, fn func(ctx context.Context, name string, args ...string) ([]byte, error)) {
	t.Helper()
	t.Cleanup(muxer.WithRunForTest(fn))
}

func withRunDir(t *testing.T, fn func(ctx context.Context, dir, name string, args ...string) ([]byte, error)) {
	t.Helper()
	t.Cleanup(muxer.WithRunDirForTest(fn))
}

func withRunLog(t *testing.T, fn func(name string, args []string) ([]byte, error)) *[]string {
	t.Helper()
	var calls []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		if fn != nil {
			return fn(name, args)
		}
		return nil, nil
	})
	return &calls
}

func withEnviron(t *testing.T, env []string) {
	t.Helper()
	t.Cleanup(muxer.WithEnvironForTest(env))
}

func withTabStatusClock(t *testing.T, fn func() time.Time) {
	t.Helper()
	t.Cleanup(muxer.WithClockForTest(fn))
}

func withLookPath(t *testing.T, fn func(file string) (string, error)) {
	t.Helper()
	t.Cleanup(muxer.WithLookPathForTest(fn))
}

func withChatDiscovery(t *testing.T, d *chatDiscovery) {
	t.Helper()
	chatDiscoveryMu.Lock()
	prev := defaultChatDiscovery
	defaultChatDiscovery = d
	chatDiscoveryMu.Unlock()
	t.Cleanup(func() {
		chatDiscoveryMu.Lock()
		defaultChatDiscovery = prev
		chatDiscoveryMu.Unlock()
	})
}

// newAuthedServer creates an innerServer authorized for a fresh Ed25519 signer.
func newAuthedServer(t *testing.T, shell string) (*innerServer, ssh.Signer) {
	t.Helper()
	srv := newInnerServer(hostKey(t), shell)
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	return srv, k
}

// dialAuthed starts an innerServer with one authorized key, dials it, and
// returns the client (and server).
func dialAuthed(t *testing.T, shell string) (*ssh.Client, *innerServer) {
	t.Helper()
	srv, k := newAuthedServer(t, shell)
	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}
	return cl, srv
}

// startMultiAcceptSSHServer listens on 127.0.0.1:0 serving srv for multiple
// sequential/concurrent SSH client connections and returns a dialClient helper.
func startMultiAcceptSSHServer(t *testing.T, shell string) (*innerServer, func(t *testing.T) *ssh.Client) {
	t.Helper()
	srv, k := newAuthedServer(t, shell)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go srv.serveConn(c)
		}
	}()
	return srv, func(t *testing.T) *ssh.Client {
		t.Helper()
		raw, err := net.Dial("tcp", l.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		cc, chans, reqs, err := ssh.NewClientConn(raw, l.Addr().String(), &ssh.ClientConfig{
			User:            "dev",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
			HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
		})
		if err != nil {
			_ = raw.Close()
			t.Fatal(err)
		}
		client := ssh.NewClient(cc, chans, reqs)
		t.Cleanup(func() { _ = client.Close() })
		return client
	}
}

// seedFile ensures parent directories exist and writes content to path.
func seedFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// testClock is a concurrency-safe fake wall clock for unit tests.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// startLocalTCPEcho binds an ephemeral IPv4 loopback TCP echo server.
func startLocalTCPEcho(t *testing.T) (string, func()) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp echo: %v", err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(c)
		}
	}()
	return ln.Addr().String(), func() { _ = ln.Close() }
}
