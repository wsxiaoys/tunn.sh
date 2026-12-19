package exitdial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link/dial"
)

func testSignerAndHostKey(t *testing.T) (ssh.Signer, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(signer.PublicKey())))
	return signer, line
}

type blockingNodeDialer struct {
	mu      sync.Mutex
	started chan string
	errs    map[string]error
}

func newBlockingNodeDialer() *blockingNodeDialer {
	return &blockingNodeDialer{
		started: make(chan string, 16),
		errs:    map[string]error{},
	}
}

func (b *blockingNodeDialer) Dial(ctx context.Context, node string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
	b.started <- node
	<-ctx.Done()
	err := ctx.Err()
	b.mu.Lock()
	b.errs[node] = err
	b.mu.Unlock()
	return nil, nil, err
}

func (b *blockingNodeDialer) errFor(node string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.errs[node]
}

// startSilentChannelSSHClient completes a real SSH handshake over net.Pipe()
// with a server that accepts the connection but never answers any
// "direct-tcpip" channel open requests (simulating a half-open mobile SSH
// connection after roam/suspend).
func startSilentChannelSSHClient(t *testing.T) (*ssh.Client, func()) {
	t.Helper()
	hostSigner, _ := testSignerAndHostKey(t)
	clientSigner, _ := testSignerAndHostKey(t)

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		defer ln.Close()
		sConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer sConn.Close()
		sc, chans, reqs, err := ssh.NewServerConn(sConn, srvCfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		// Drain NewChannel notifications without accepting or rejecting them so
		// the client's OpenChannel / DialContext blocks until ctx expires or
		// the connection is closed.
		for range chans {
		}
		_ = sc.Wait()
	}()

	cConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		<-srvDone
		t.Fatalf("net.Dial: %v", err)
	}
	cliCfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(hostSigner.PublicKey()),
	}
	sc, chans, reqs, err := ssh.NewClientConn(cConn, "laptop.tunn", cliCfg)
	if err != nil {
		_ = cConn.Close()
		_ = ln.Close()
		<-srvDone
		t.Fatalf("NewClientConn: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	cleanup := func() {
		_ = cl.Close()
		_ = cConn.Close()
		_ = ln.Close()
		<-srvDone
	}
	return cl, cleanup
}

// TestNodePoolResetCancelsInFlightDialImmediately verifies that Reset() never
// blocks behind a stalled 15s node dial and immediately cancels its context.
func TestNodePoolResetCancelsInFlightDialImmediately(t *testing.T) {
	_, hk := testSignerAndHostKey(t)
	bd := newBlockingNodeDialer()

	pool := NewNodePool(NodePoolConfig{
		Dialer:      bd,
		DialTimeout: func() time.Duration { return 15 * time.Second },
	})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

	dialDone := make(chan error, 1)
	go func() {
		_, err := pool.DialNode(context.Background(), "laptop", "80")
		dialDone <- err
	}()

	select {
	case <-bd.started:
	case <-time.After(2 * time.Second):
		t.Fatal("dial did not start within 2s")
	}

	resetStart := time.Now()
	pool.Reset()
	if elapsed := time.Since(resetStart); elapsed > 500*time.Millisecond {
		t.Fatalf("Reset() blocked for %v while dial was in flight, want <500ms", elapsed)
	}

	select {
	case err := <-dialDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DialNode err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight DialNode did not unblock promptly after Reset()")
	}

	if got := bd.errFor("laptop"); !errors.Is(got, context.Canceled) {
		t.Fatalf("dialer saw err = %v, want context.Canceled", got)
	}
}

// TestNodePoolUpdateNodesCancelsRemovedAndRotatedInFlightDial verifies that
// UpdateNodes() immediately cancels in-flight dials for removed or
// key-rotated nodes without blocking.
func TestNodePoolUpdateNodesCancelsRemovedAndRotatedInFlightDial(t *testing.T) {
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)
	bd := newBlockingNodeDialer()

	pool := NewNodePool(NodePoolConfig{
		Dialer:      bd,
		DialTimeout: func() time.Duration { return 15 * time.Second },
	})
	pool.UpdateNodes([]NodeEntry{
		{Name: "removed", HostKey: hk1},
		{Name: "rotated", HostKey: hk1},
	})

	errRemoved := make(chan error, 1)
	errRotated := make(chan error, 1)
	go func() {
		_, err := pool.DialNode(context.Background(), "removed", "80")
		errRemoved <- err
	}()
	go func() {
		_, err := pool.DialNode(context.Background(), "rotated", "80")
		errRotated <- err
	}()

	for i := 0; i < 2; i++ {
		select {
		case <-bd.started:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight dials did not start within 2s")
		}
	}

	start := time.Now()
	pool.UpdateNodes([]NodeEntry{
		{Name: "rotated", HostKey: hk2},
	})
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("UpdateNodes() blocked for %v while dials were in flight, want <500ms", elapsed)
	}

	for name, ch := range map[string]chan error{"removed": errRemoved, "rotated": errRotated} {
		select {
		case err := <-ch:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("DialNode(%s) err = %v, want context.Canceled", name, err)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("DialNode(%s) did not unblock promptly after UpdateNodes()", name)
		}
	}
}

// TestNodePoolResetRejectsLateDialSuccess verifies that if a dialer ignores
// cancellation and succeeds after Reset() ran, NodePool tears down the stale
// client and returns NodeErrReplaced.
func TestNodePoolResetRejectsLateDialSuccess(t *testing.T) {
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := startSilentChannelSSHClient(t)
	t.Cleanup(cleanup)

	started := make(chan struct{})
	proceed := make(chan struct{})
	var released atomic.Bool

	d := funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
		close(started)
		<-proceed
		return cl, func() { released.Store(true) }, nil
	})

	pool := NewNodePool(NodePoolConfig{Dialer: d})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

	errCh := make(chan error, 1)
	go func() {
		_, err := pool.DialNode(context.Background(), "laptop", "80")
		errCh <- err
	}()

	<-started
	pool.Reset()
	close(proceed)

	select {
	case err := <-errCh:
		var ne *NodeError
		if !errors.As(err, &ne) || ne.Kind != NodeErrReplaced {
			t.Fatalf("DialNode err = %v, want *NodeError{Kind: NodeErrReplaced}", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DialNode did not return promptly")
	}
	if !released.Load() {
		t.Fatal("expected late dial's release func to be called after Reset()")
	}
}

type funcDialer func(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error)

func (f funcDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	return f(ctx, node, hostKey)
}

// TestDialSSHChannelRespectsTimeout verifies that DialSSHChannel bounds
// cl.DialContext on a half-open SSH connection (one that never answers
// direct-tcpip channel opens) rather than hanging indefinitely.
func TestDialSSHChannelRespectsTimeout(t *testing.T) {
	cl, cleanup := startSilentChannelSSHClient(t)
	defer cleanup()

	const bound = 150 * time.Millisecond
	start := time.Now()
	conn, err := DialSSHChannel(context.Background(), cl, "8080", bound)
	elapsed := time.Since(start)
	if conn != nil {
		_ = conn.Close()
		t.Fatal("DialSSHChannel succeeded against silent SSH server, want timeout error")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DialSSHChannel err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("DialSSHChannel took %v, want ~%v", elapsed, bound)
	}
}

// TestNodePoolDialChannelTimeoutEvictsClient verifies that when opening a
// channel on a pooled SSH client times out, NodePool returns NodeErrChannel
// promptly and evicts the wedged client.
func TestNodePoolDialChannelTimeoutEvictsClient(t *testing.T) {
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := startSilentChannelSSHClient(t)
	t.Cleanup(cleanup)

	var released atomic.Bool
	d := funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
		return cl, func() { released.Store(true) }, nil
	})

	const bound = 150 * time.Millisecond
	pool := NewNodePool(NodePoolConfig{
		Dialer:      d,
		DialTimeout: func() time.Duration { return bound },
	})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

	start := time.Now()
	_, err := pool.DialNode(context.Background(), "laptop", "8080")
	elapsed := time.Since(start)
	var ne *NodeError
	if !errors.As(err, &ne) || ne.Kind != NodeErrChannel {
		t.Fatalf("DialNode err = %v, want *NodeError{Kind: NodeErrChannel}", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DialNode err = %v, want wrapped context.DeadlineExceeded", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("DialNode took %v, want ~%v", elapsed, bound)
	}
	if !released.Load() {
		t.Fatal("expected timed-out SSH client to be evicted and released")
	}
}

// TestMapExitDialError verifies that typed dial.ErrNoDirectPath (direct or
// wrapped) is classified as exit.ErrUDPBlocked, while other errors are left
// untouched.
func TestMapExitDialError(t *testing.T) {
	if got := MapExitDialError(nil); got != nil {
		t.Fatalf("MapExitDialError(nil) = %v, want nil", got)
	}
	if got := MapExitDialError(dial.ErrNoDirectPath); !errors.Is(got, exit.ErrUDPBlocked) {
		t.Fatalf("MapExitDialError(ErrNoDirectPath) = %v, want errors.Is(exit.ErrUDPBlocked)", got)
	}
	wrapped := fmt.Errorf("race failed: %w", dial.ErrNoDirectPath)
	if got := MapExitDialError(wrapped); !errors.Is(got, exit.ErrUDPBlocked) {
		t.Fatalf("MapExitDialError(wrapped ErrNoDirectPath) = %v, want errors.Is(exit.ErrUDPBlocked)", got)
	}
	other := errors.New("connection refused")
	if got := MapExitDialError(other); errors.Is(got, exit.ErrUDPBlocked) || got != other {
		t.Fatalf("MapExitDialError(other) = %v, want %v (not ErrUDPBlocked)", got, other)
	}
}

// TestNodePoolConcurrentWaiterDoesNotRedialAfterEviction verifies that when
// UpdateNodes (remove or host-key rotate) or Close() tombstones a nodeState
// while a second caller is waiting on <-done, the waiter returns
// NodeErrReplaced promptly without starting a new dial using the old key.
func TestNodePoolConcurrentWaiterDoesNotRedialAfterEviction(t *testing.T) {
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	cases := []struct {
		name  string
		evict func(p *NodePool)
	}{
		{
			name:  "update_remove",
			evict: func(p *NodePool) { p.UpdateNodes(nil) },
		},
		{
			name:  "update_rotate_key",
			evict: func(p *NodePool) { p.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk2}}) },
		},
		{
			name:  "pool_close",
			evict: func(p *NodePool) { p.Close() },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dialCalls atomic.Int32
			started := make(chan struct{}, 2)
			d := funcDialer(func(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				dialCalls.Add(1)
				started <- struct{}{}
				<-ctx.Done()
				return nil, nil, ctx.Err()
			})

			pool := NewNodePool(NodePoolConfig{
				Dialer:      d,
				DialTimeout: func() time.Duration { return 15 * time.Second },
			})
			pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk1}})

			err1 := make(chan error, 1)
			go func() {
				_, err := pool.DialNode(context.Background(), "laptop", "80")
				err1 <- err
			}()

			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("first dial did not start within 2s")
			}

			// Launch a second concurrent caller that parks on <-done.
			err2 := make(chan error, 1)
			go func() {
				_, err := pool.DialNode(context.Background(), "laptop", "80")
				err2 <- err
			}()
			time.Sleep(25 * time.Millisecond)

			evictStart := time.Now()
			tc.evict(pool)
			if elapsed := time.Since(evictStart); elapsed > 500*time.Millisecond {
				t.Fatalf("eviction blocked for %v, want <500ms", elapsed)
			}

			select {
			case err := <-err1:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("first DialNode err = %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("first DialNode did not unblock promptly")
			}

			select {
			case err := <-err2:
				var ne *NodeError
				if !errors.As(err, &ne) || ne.Kind != NodeErrReplaced {
					t.Fatalf("waiter DialNode err = %v, want *NodeError{Kind: NodeErrReplaced}", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("waiter DialNode did not unblock promptly")
			}

			if got := dialCalls.Load(); got != 1 {
				t.Fatalf("Dial called %d times, want 1 (waiter must not redial tombstoned nodeState)", got)
			}
		})
	}
}

// TestNodePoolFastPathFailureDoesNotRedialAfterEviction verifies that when a
// fast-path dialChannel fails because UpdateNodes or Close() evicted the node,
// DialNode returns NodeErrReplaced instead of starting a new dial on the dead
// nodeState.
func TestNodePoolFastPathFailureDoesNotRedialAfterEviction(t *testing.T) {
	_, hk1 := testSignerAndHostKey(t)

	for _, tc := range []struct {
		name  string
		evict func(p *NodePool)
	}{
		{"update_remove", func(p *NodePool) { p.UpdateNodes(nil) }},
		{"pool_close", func(p *NodePool) { p.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cl, cleanup := startSilentChannelSSHClient(t)
			t.Cleanup(cleanup)

			var dialCalls atomic.Int32
			d := funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				dialCalls.Add(1)
				return cl, func() {}, nil
			})

			var chanCalls atomic.Int32
			fastEntered := make(chan struct{})
			fastRelease := make(chan struct{})
			pool := NewNodePool(NodePoolConfig{
				Dialer: d,
				DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
					if chanCalls.Add(1) == 1 {
						c1, c2 := net.Pipe()
						_ = c2.Close()
						return c1, nil
					}
					close(fastEntered)
					<-fastRelease
					return nil, errors.New("ssh client closed by eviction")
				},
			})
			pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk1}})

			// First call populates the pooled client.
			conn, err := pool.DialNode(context.Background(), "laptop", "80")
			if err != nil {
				t.Fatalf("initial DialNode: %v", err)
			}
			_ = conn.Close()

			// Second call enters fast-path DialChannel.
			errCh := make(chan error, 1)
			go func() {
				_, err := pool.DialNode(context.Background(), "laptop", "80")
				errCh <- err
			}()
			<-fastEntered

			// Evict the node while fast-path DialChannel is in flight, then let
			// DialChannel fail.
			tc.evict(pool)
			close(fastRelease)

			select {
			case err := <-errCh:
				var ne *NodeError
				if !errors.As(err, &ne) || ne.Kind != NodeErrReplaced {
					t.Fatalf("fast-path DialNode err = %v, want *NodeError{Kind: NodeErrReplaced}", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("fast-path DialNode did not return promptly")
			}

			if got := dialCalls.Load(); got != 1 {
				t.Fatalf("Dial called %d times, want 1 (must not redial tombstoned nodeState)", got)
			}
		})
	}
}

// TestNodePoolAlreadyCancelledContextDoesNotEvictHealthyClient verifies that
// calling DialNode with an already-cancelled context returns context.Canceled
// without evicting a healthy pooled SSH client.
func TestNodePoolAlreadyCancelledContextDoesNotEvictHealthyClient(t *testing.T) {
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := startSilentChannelSSHClient(t)
	t.Cleanup(cleanup)

	var dialCalls atomic.Int32
	var released atomic.Bool
	d := funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
		dialCalls.Add(1)
		return cl, func() { released.Store(true) }, nil
	})

	pool := NewNodePool(NodePoolConfig{
		Dialer: d,
		DialChannel: func(ctx context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

	// Establish a healthy pooled client.
	conn, err := pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("initial DialNode: %v", err)
	}
	_ = conn.Close()

	// Call with an already-cancelled context: must fail without evicting cl.
	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = pool.DialNode(cancelledCtx, "laptop", "80")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("DialNode(cancelledCtx) err = %v, want context.Canceled", err)
	}
	if released.Load() {
		t.Fatal("already-cancelled ctx evicted healthy pooled client")
	}

	// Subsequent live call must reuse the same pooled client (no redial).
	conn2, err := pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("follow-up DialNode: %v", err)
	}
	_ = conn2.Close()
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("Dial called %d times, want 1 (healthy client should have been reused)", got)
	}
}
