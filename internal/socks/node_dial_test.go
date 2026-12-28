package socks

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
)

// blockingDialer simulates a black-holed node dial: Dial blocks until its ctx
// is done and then returns ctx.Err(). It tracks concurrency so tests can assert
// that per-node serialization prevents overlapping dials for the same node.
type blockingDialer struct {
	mu          sync.Mutex
	calls       int
	inFlight    int
	maxInFlight int
	lastErr     error
	started     chan struct{}
	finished    chan struct{}
}

func newBlockingDialer() *blockingDialer {
	return &blockingDialer{
		started:  make(chan struct{}, 8),
		finished: make(chan struct{}, 8),
	}
}

func (b *blockingDialer) Dial(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
	b.mu.Lock()
	b.calls++
	b.inFlight++
	if b.inFlight > b.maxInFlight {
		b.maxInFlight = b.inFlight
	}
	b.mu.Unlock()

	select {
	case b.started <- struct{}{}:
	default:
	}

	<-ctx.Done()
	err := ctx.Err()

	b.mu.Lock()
	b.inFlight--
	b.lastErr = err
	b.mu.Unlock()
	select {
	case b.finished <- struct{}{}:
	default:
	}
	return nil, nil, err
}

func (b *blockingDialer) stats() (calls, maxInFlight int, lastErr error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls, b.maxInFlight, b.lastErr
}

// withShortNodeDialTimeout shortens nodeDialTimeout for the duration of t and
// restores the previous value on cleanup.
func withShortNodeDialTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := nodeDialTimeout
	nodeDialTimeout = d
	t.Cleanup(func() { nodeDialTimeout = prev })
}

// testHostKeyLine mints a valid authorized_keys line for a test node entry.
func testHostKeyLine(t *testing.T) string {
	t.Helper()
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(testSigner(t).PublicKey())))
}

// TestNodeDialIsBounded verifies that a black-holed node dial fails with a
// typed *socksError (repHostUnreachable over the wire) within nodeDialTimeout
// rather than hanging indefinitely.
func TestNodeDialIsBounded(t *testing.T) {
	const bound = 200 * time.Millisecond
	withShortNodeDialTimeout(t, bound)

	bd := newBlockingDialer()
	s, err := Start(Config{
		Dialer: bd,
		Nodes:  []NodeEntry{{Name: "laptop", HostKey: testHostKeyLine(t)}},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// 1. Direct dialTunn check: must return a typed *exit.SOCKS5ReplyError (not a bare ctx error).
	openDone := make(chan error, 1)
	go func() {
		_, err := s.dialTunn(context.Background(), "laptop", 80)
		openDone <- err
	}()
	select {
	case err := <-openDone:
		var se *exit.SOCKS5ReplyError
		if !errors.As(err, &se) {
			t.Fatalf("dialTunn err = %T (%v), want *exit.SOCKS5ReplyError", err, err)
		}
		if se.Code != repHostUnreachable {
			t.Fatalf("dialTunn code = %#x, want %#x (repHostUnreachable)", se.Code, repHostUnreachable)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("dialTunn wedged past watchdog (bound=%v)", bound)
	}

	// 2. End-to-end SOCKS5 CONNECT over the loopback listener.
	repCh := make(chan byte, 1)
	go func() {
		_, rep := via(t, s, "laptop.tunn", 80)
		repCh <- rep
	}()
	select {
	case rep := <-repCh:
		if rep != repHostUnreachable {
			t.Fatalf("SOCKS5 CONNECT reply = %#x, want %#x (repHostUnreachable)", rep, repHostUnreachable)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("SOCKS5 CONNECT wedged past watchdog (bound=%v)", bound)
	}
}

// TestNodeDialConcurrentRequestNotWedged verifies that a second concurrent
// request for the same node is neither wedged indefinitely behind a black-holed
// dial nor allowed to start a second overlapping dial for that node; instead it
// coalesces onto the single in-flight dial and receives the same
// repHostUnreachable failure within the same bound (no second dial).
func TestNodeDialConcurrentRequestNotWedged(t *testing.T) {
	const bound = 200 * time.Millisecond
	withShortNodeDialTimeout(t, bound)

	bd := newBlockingDialer()
	s, err := Start(Config{
		Dialer: bd,
		Nodes:  []NodeEntry{{Name: "laptop", HostKey: testHostKeyLine(t)}},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	rep1 := make(chan byte, 1)
	rep2 := make(chan byte, 1)

	go func() {
		_, rep := via(t, s, "laptop.tunn", 80)
		rep1 <- rep
	}()

	// Wait until the first request has entered Dial under ns.mu before launching
	// the concurrent second request for the same node.
	select {
	case <-bd.started:
	case <-time.After(2 * time.Second):
		t.Fatal("first dial did not start within 2s")
	}

	go func() {
		_, rep := via(t, s, "laptop.tunn", 80)
		rep2 <- rep
	}()

	watchdog := time.After(3 * time.Second)
	for i, ch := range []chan byte{rep1, rep2} {
		select {
		case rep := <-ch:
			if rep != repHostUnreachable {
				t.Fatalf("request %d reply = %#x, want %#x (repHostUnreachable)", i+1, rep, repHostUnreachable)
			}
		case <-watchdog:
			t.Fatalf("request %d wedged past watchdog (bound=%v)", i+1, bound)
		}
	}

	calls, maxInFlight, _ := bd.stats()
	if calls != 1 {
		t.Fatalf("dial calls = %d, want 1", calls)
	}
	if maxInFlight != 1 {
		t.Fatalf("max concurrent dials for same node = %d, want 1", maxInFlight)
	}
}

// TestNodeDialHandshakeBoundedByDeadline verifies that dialSSHConn bounds a
// silent peer on a net.Pipe by nodeDialTimeout (even with context.Background())
// and closes the pipe on failure so the abandoned far end observes EOF/error
// immediately instead of hanging.
func TestNodeDialHandshakeBoundedByDeadline(t *testing.T) {
	signer := testSigner(t)
	auth := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()),
	}

	t.Run("deadline", func(t *testing.T) {
		const bound = 200 * time.Millisecond
		withShortNodeDialTimeout(t, bound)

		local, remote := net.Pipe()
		t.Cleanup(func() {
			_ = local.Close()
			_ = remote.Close()
		})

		errCh := make(chan error, 1)
		go func() {
			_, err := exitdial.DialSSHConn(context.Background(), remote, "laptop.tunn", auth, nodeDialTimeout)
			errCh <- err
		}()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("dialSSHConn succeeded against a silent pipe, want error")
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("dialSSHConn hung past watchdog (bound=%v)", bound)
		}

		// The pipe must be closed on failure so a read on the abandoned far end
		// returns EOF/error promptly rather than blocking.
		_ = local.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, rerr := local.Read(make([]byte, 1))
		if rerr == nil {
			t.Fatal("far end Read returned nil error, want EOF/closed")
		}
		var ne net.Error
		if errors.As(rerr, &ne) && ne.Timeout() {
			t.Fatalf("far end Read timed out (%v); pipe was not closed on handshake failure", rerr)
		}
		if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrClosedPipe) {
			t.Fatalf("far end Read err = %v, want io.EOF or io.ErrClosedPipe", rerr)
		}
	})

	t.Run("cancelled context", func(t *testing.T) {
		withShortNodeDialTimeout(t, 10*time.Second)

		local, remote := net.Pipe()
		t.Cleanup(func() {
			_ = local.Close()
			_ = remote.Close()
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := exitdial.DialSSHConn(ctx, remote, "laptop.tunn", auth, nodeDialTimeout)
			errCh <- err
		}()

		time.AfterFunc(50*time.Millisecond, cancel)

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("dialSSHConn err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("dialSSHConn did not return promptly on context cancel")
		}

		_ = local.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, rerr := local.Read(make([]byte, 1))
		if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrClosedPipe) {
			t.Fatalf("far end Read err = %v, want io.EOF or io.ErrClosedPipe", rerr)
		}
	})
}

// hybridDialer routes one node through a real dialer and blocks another to test
// Close() tearing down both an established pool entry and an in-flight dial.
type hybridDialer struct {
	real   Dialer
	wedged *blockingDialer
}

func (h *hybridDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	if node == "wedged" {
		return h.wedged.Dial(ctx, node, hostKey)
	}
	return h.real.Dial(ctx, node, hostKey)
}

// TestCloseCancelsNodeDial verifies that Server.Close cancels an in-flight node
// dial promptly (well before nodeDialTimeout) and closes any already-pooled
// SSH client.
func TestCloseCancelsNodeDial(t *testing.T) {
	signer := testSigner(t)
	port := startEchoPort(t)
	fn := startFakeNode(t, signer.PublicKey())
	routeRelay(t, fn.addr)

	bd := newBlockingDialer()
	hd := &hybridDialer{
		real:   newTestDialer(signer),
		wedged: bd,
	}

	s, err := Start(Config{
		Dialer: hd,
		Nodes: []NodeEntry{
			{Name: "ready", HostKey: fn.hostKeyLine},
			{Name: "wedged", HostKey: testHostKeyLine(t)},
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })

	// Establish a pooled SSH client for "ready".
	echoVia(t, s, "ready.tunn", port, "pooled before close\n")
	if got := fn.liveConns(); got != 1 {
		t.Fatalf("ready node live conns = %d, want 1", got)
	}

	// Start an in-flight dial to "wedged" (using the full 15s nodeDialTimeout so
	// only Server.Close's ctx cancellation can unblock it promptly).
	reqDone := make(chan struct{})
	go func() {
		defer close(reqDone)
		c, method := greet(t, s.Addr(), methodUserPass)
		if method != methodUserPass {
			return
		}
		if authenticate(t, c, s.Username(), s.Password()) != 0x00 {
			return
		}
		req := []byte{socksVersion, cmdConnect, 0x00, atypDomain, byte(len("wedged.tunn"))}
		req = append(req, "wedged.tunn"...)
		req = append(req, 0x00, 0x50)
		_, _ = c.Write(req)
		_, _ = io.ReadFull(c, make([]byte, 10))
	}()

	select {
	case <-bd.started:
	case <-time.After(2 * time.Second):
		t.Fatal("wedged dial did not start within 2s")
	}

	closeDone := make(chan error, 1)
	go func() {
		closeDone <- s.Close()
	}()

	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Server.Close hung while a node dial was in flight")
	}

	<-reqDone

	select {
	case <-bd.finished:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight node dial did not return after Server.Close")
	}

	_, _, lastErr := bd.stats()
	if !errors.Is(lastErr, context.Canceled) {
		t.Fatalf("in-flight dial err = %v, want context.Canceled", lastErr)
	}
	waitLiveConns(t, fn, 0)
}
