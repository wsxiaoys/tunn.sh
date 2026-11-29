package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// bufWriter is a mutex-guarded sink the test can poll for expected output
// without racing the copy goroutine.
type bufWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *bufWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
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

// waitFor polls until at least n bytes have arrived or d elapses.
func (w *bufWriter) waitFor(n int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if w.len() >= n {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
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
			Relay: "relay", Target: "tunn.sh+gpu", Port: "22", SSH: []string{"false"},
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

	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "tunn.sh+gpu", Port: "22", SSH: []string{"false"},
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

	// Give the client time to notice the drop and reattach before writing again.
	time.Sleep(700 * time.Millisecond)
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

// TestRunResumeDisabled proves TUNN_NO_RESUME forces the exact legacy raw pipe
// even when the node advertises resume: the raw echo backend (which does not
// speak the resume protocol) round-trips the bytes verbatim, whereas a resume
// session would have sent the tunnres! magic and echoed it back mangled.
func TestRunResumeDisabled(t *testing.T) {
	t.Setenv("TUNN_NO_RESUME", "1")
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "tunn.sh+gpu", Port: "22", SSH: []string{"false"},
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
			Relay: "relay", Target: "tunn.sh+gpu", Port: "22", SSH: []string{"false"},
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
