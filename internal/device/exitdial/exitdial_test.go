package exitdial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
			synctest.Test(t, func(t *testing.T) {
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
				// Wait until the second caller is durably blocked on <-done.
				synctest.Wait()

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
		})
	}
}

// TestNodePoolFastPathFailureDoesNotRedialAfterEviction verifies that when a
// fast-path dialChannel fails because UpdateNodes or Close() evicted the node,
// DialNode returns NodeErrReplaced instead of starting a new dial on the dead
// nodeState.
func TestNodePoolFastPathFailureDoesNotRedialAfterEviction(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

type rawFuncDialer struct {
	dial    func(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error)
	dialRaw func(ctx context.Context, node string) (net.Conn, error)
}

func (r *rawFuncDialer) Dial(ctx context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
	if r.dial == nil {
		return nil, nil, errors.New("unexpected Dial call")
	}
	return r.dial(ctx, node, hostKey)
}

func (r *rawFuncDialer) DialRaw(ctx context.Context, node string) (net.Conn, error) {
	if r.dialRaw == nil {
		return nil, errors.New("unexpected DialRaw call")
	}
	return r.dialRaw(ctx, node)
}

// TestNodePoolPort22RoutesToDialRaw verifies that port "22" routes directly to
// RawNodeDialer.DialRaw without invoking Dial/DialChannel or populating the SSH
// client pool, while non-22 ports still use pooled Dial + DialChannel.
func TestNodePoolPort22RoutesToDialRaw(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := startSilentChannelSSHClient(t)
	t.Cleanup(cleanup)

	var dialCalls, rawCalls, chanCalls atomic.Int32
	var rawNode atomic.Value
	d := &rawFuncDialer{
		dial: func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
			dialCalls.Add(1)
			return cl, func() {}, nil
		},
		dialRaw: func(_ context.Context, node string) (net.Conn, error) {
			rawCalls.Add(1)
			rawNode.Store(node)
			c1, c2 := net.Pipe()
			go func() {
				_, _ = c2.Write([]byte("SSH-2.0-inner\r\n"))
				_ = c2.Close()
			}()
			return c1, nil
		},
	}

	pool := NewNodePool(NodePoolConfig{
		Dialer: d,
		DialChannel: func(_ context.Context, _ *ssh.Client, port string, _ time.Duration) (net.Conn, error) {
			chanCalls.Add(1)
			c1, c2 := net.Pipe()
			go func() {
				_, _ = c2.Write([]byte("chan:" + port))
				_ = c2.Close()
			}()
			return c1, nil
		},
	})
	pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk}})

	// Port 22 must go through DialRaw and not populate the SSH client pool.
	conn22, err := pool.DialNode(context.Background(), "workstation-a.tunn", "22")
	if err != nil {
		t.Fatalf("DialNode(port 22): %v", err)
	}
	buf := make([]byte, 32)
	n, _ := conn22.Read(buf)
	_ = conn22.Close()
	if got := string(buf[:n]); got != "SSH-2.0-inner\r\n" {
		t.Fatalf("port 22 banner = %q, want %q", got, "SSH-2.0-inner\r\n")
	}
	if rawCalls.Load() != 1 || dialCalls.Load() != 0 || chanCalls.Load() != 0 {
		t.Fatalf("counts after port 22: raw=%d dial=%d chan=%d, want 1/0/0", rawCalls.Load(), dialCalls.Load(), chanCalls.Load())
	}
	if got, _ := rawNode.Load().(string); got != "workstation-a" {
		t.Fatalf("DialRaw node = %q, want %q", got, "workstation-a")
	}
	pool.mu.Lock()
	ns := pool.nodes["workstation-a"]
	pool.mu.Unlock()
	if ns.current() != nil {
		t.Fatal("port 22 dial unexpectedly populated pooled *ssh.Client")
	}

	// Non-22 port must use pooled Dial + DialChannel.
	conn8080, err := pool.DialNode(context.Background(), "workstation-a", "8080")
	if err != nil {
		t.Fatalf("DialNode(port 8080): %v", err)
	}
	n, _ = conn8080.Read(buf)
	_ = conn8080.Close()
	if got := string(buf[:n]); got != "chan:8080" {
		t.Fatalf("port 8080 payload = %q, want %q", got, "chan:8080")
	}
	if rawCalls.Load() != 1 || dialCalls.Load() != 1 || chanCalls.Load() != 1 {
		t.Fatalf("counts after port 8080: raw=%d dial=%d chan=%d, want 1/1/1", rawCalls.Load(), dialCalls.Load(), chanCalls.Load())
	}
}

// TestNodePoolPort22UnknownAndMissingHostKey verifies that port "22" preserves
// unknown-node and missing-host-key validation before calling DialRaw.
func TestNodePoolPort22UnknownAndMissingHostKey(t *testing.T) {
	t.Parallel()
	var rawCalls atomic.Int32
	d := &rawFuncDialer{
		dialRaw: func(_ context.Context, _ string) (net.Conn, error) {
			rawCalls.Add(1)
			return nil, errors.New("should not be called")
		},
	}
	pool := NewNodePool(NodePoolConfig{Dialer: d})
	pool.UpdateNodes([]NodeEntry{{Name: "unpinned-node", HostKey: ""}})

	_, err := pool.DialNode(context.Background(), "missing-node", "22")
	var ne *NodeError
	if !errors.As(err, &ne) || ne.Kind != NodeErrUnknown {
		t.Fatalf("unknown node err = %v, want *NodeError{Kind: NodeErrUnknown}", err)
	}

	_, err = pool.DialNode(context.Background(), "unpinned-node", "22")
	if !errors.As(err, &ne) || ne.Kind != NodeErrNoHostKey {
		t.Fatalf("missing host key err = %v, want *NodeError{Kind: NodeErrNoHostKey}", err)
	}

	if rawCalls.Load() != 0 {
		t.Fatalf("DialRaw called %d times, want 0", rawCalls.Load())
	}
}

// TestNodePoolPort22LifecycleCancelsInFlightRawDial verifies that Reset(),
// Close(), and UpdateNodes() (removal or host-key rotation) promptly cancel an
// in-flight port "22" raw dial and return NodeErrReplaced.
func TestNodePoolPort22LifecycleCancelsInFlightRawDial(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	cases := []struct {
		name     string
		trigger  func(p *NodePool)
		redialOK bool
	}{
		{
			name:     "reset",
			trigger:  func(p *NodePool) { p.Reset() },
			redialOK: true,
		},
		{
			name:    "close",
			trigger: func(p *NodePool) { p.Close() },
		},
		{
			name:    "update_remove",
			trigger: func(p *NodePool) { p.UpdateNodes(nil) },
		},
		{
			name:     "update_rotate_key",
			trigger:  func(p *NodePool) { p.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk2}}) },
			redialOK: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{}, 2)
			var blockFirst atomic.Bool
			blockFirst.Store(true)
			d := &rawFuncDialer{
				dialRaw: func(ctx context.Context, _ string) (net.Conn, error) {
					if blockFirst.Swap(false) {
						started <- struct{}{}
						<-ctx.Done()
						return nil, ctx.Err()
					}
					c1, c2 := net.Pipe()
					_ = c2.Close()
					return c1, nil
				},
			}

			pool := NewNodePool(NodePoolConfig{
				Dialer:      d,
				DialTimeout: func() time.Duration { return 15 * time.Second },
			})
			pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk1}})

			errCh := make(chan error, 1)
			go func() {
				_, err := pool.DialNode(context.Background(), "workstation-a", "22")
				errCh <- err
			}()

			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("DialRaw did not start within 2s")
			}

			trigStart := time.Now()
			tc.trigger(pool)
			if elapsed := time.Since(trigStart); elapsed > 500*time.Millisecond {
				t.Fatalf("%s blocked for %v while DialRaw was in flight, want <500ms", tc.name, elapsed)
			}

			select {
			case err := <-errCh:
				var ne *NodeError
				if !errors.As(err, &ne) || ne.Kind != NodeErrReplaced {
					t.Fatalf("DialNode err = %v, want *NodeError{Kind: NodeErrReplaced}", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("in-flight DialRaw did not unblock promptly")
			}

			if tc.redialOK {
				conn, err := pool.DialNode(context.Background(), "workstation-a", "22")
				if err != nil {
					t.Fatalf("follow-up DialNode(port 22) after %s: %v", tc.name, err)
				}
				_ = conn.Close()
			}
		})
	}
}

type closeTrackingConn struct {
	net.Conn
	closed atomic.Bool
}

func (c *closeTrackingConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// TestNodePoolPort22RejectsLateRawConn verifies that if DialRaw ignores
// cancellation and returns a connection after Reset/Close/UpdateNodes, NodePool
// closes the late connection and returns NodeErrReplaced.
func TestNodePoolPort22RejectsLateRawConn(t *testing.T) {
	t.Parallel()
	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	for _, tc := range []struct {
		name    string
		trigger func(p *NodePool)
	}{
		{"reset", func(p *NodePool) { p.Reset() }},
		{"close", func(p *NodePool) { p.Close() }},
		{"update_remove", func(p *NodePool) { p.UpdateNodes(nil) }},
		{"update_rotate_key", func(p *NodePool) { p.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk2}}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			started := make(chan struct{})
			proceed := make(chan struct{})
			c1, c2 := net.Pipe()
			t.Cleanup(func() { _ = c2.Close() })
			tracked := &closeTrackingConn{Conn: c1}

			d := &rawFuncDialer{
				dialRaw: func(_ context.Context, _ string) (net.Conn, error) {
					close(started)
					<-proceed
					return tracked, nil
				},
			}
			pool := NewNodePool(NodePoolConfig{Dialer: d})
			pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk1}})

			errCh := make(chan error, 1)
			go func() {
				_, err := pool.DialNode(context.Background(), "workstation-a", "22")
				errCh <- err
			}()

			<-started
			tc.trigger(pool)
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
			if !tracked.closed.Load() {
				t.Fatal("expected late-returned raw conn to be closed")
			}
		})
	}
}

// TestNodePoolPort22CallerCancelReturnsDialError verifies that cancelling the
// caller's context during a port "22" raw dial returns NodeErrDial wrapping
// context.Canceled.
func TestNodePoolPort22CallerCancelReturnsDialError(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	started := make(chan struct{})
	d := &rawFuncDialer{
		dialRaw: func(ctx context.Context, _ string) (net.Conn, error) {
			close(started)
			<-ctx.Done()
			return nil, ctx.Err()
		},
	}
	pool := NewNodePool(NodePoolConfig{
		Dialer:      d,
		DialTimeout: func() time.Duration { return 15 * time.Second },
	})
	pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk}})

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := pool.DialNode(ctx, "workstation-a", "22")
		errCh <- err
	}()

	<-started
	cancel()

	select {
	case err := <-errCh:
		var ne *NodeError
		if !errors.As(err, &ne) || ne.Kind != NodeErrDial {
			t.Fatalf("DialNode err = %v, want *NodeError{Kind: NodeErrDial}", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DialNode err = %v, want wrapped context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DialNode did not unblock promptly after caller cancel")
	}
}

// TestNodePoolPort22ConcurrentDialsRunInParallel verifies that concurrent port
// "22" dials to the same node execute concurrently without blocking each other.
func TestNodePoolPort22ConcurrentDialsRunInParallel(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)

	const n = 3
	var entered atomic.Int32
	allEntered := make(chan struct{})
	d := &rawFuncDialer{
		dialRaw: func(_ context.Context, _ string) (net.Conn, error) {
			if entered.Add(1) == n {
				close(allEntered)
			}
			select {
			case <-allEntered:
			case <-time.After(2 * time.Second):
				return nil, errors.New("concurrent port 22 dials serialized")
			}
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	}
	pool := NewNodePool(NodePoolConfig{Dialer: d})
	pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk}})

	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		go func() {
			conn, err := pool.DialNode(context.Background(), "workstation-a", "22")
			if conn != nil {
				_ = conn.Close()
			}
			errs <- err
		}()
	}
	for i := 0; i < n; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent DialNode(port 22) #%d: %v", i, err)
		}
	}
}

// TestNodePoolPort22FallbackWithoutRawNodeDialer verifies that when the
// configured NodeDialer does not implement RawNodeDialer, port "22" falls back
// to the pooled Dial + DialChannel path.
func TestNodePoolPort22FallbackWithoutRawNodeDialer(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl, cleanup := startSilentChannelSSHClient(t)
	t.Cleanup(cleanup)

	var dialCalls, chanCalls atomic.Int32
	d := funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
		dialCalls.Add(1)
		return cl, func() {}, nil
	})
	pool := NewNodePool(NodePoolConfig{
		Dialer: d,
		DialChannel: func(_ context.Context, _ *ssh.Client, port string, _ time.Duration) (net.Conn, error) {
			chanCalls.Add(1)
			if port != "22" {
				return nil, fmt.Errorf("unexpected port %q", port)
			}
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	})
	pool.UpdateNodes([]NodeEntry{{Name: "workstation-a", HostKey: hk}})

	conn, err := pool.DialNode(context.Background(), "workstation-a", "22")
	if err != nil {
		t.Fatalf("DialNode(port 22 fallback): %v", err)
	}
	_ = conn.Close()
	if dialCalls.Load() != 1 || chanCalls.Load() != 1 {
		t.Fatalf("fallback counts: dial=%d chan=%d, want 1/1", dialCalls.Load(), chanCalls.Load())
	}
}

type stubDialRelayPunch struct {
	hostKey string
}

func (p *stubDialRelayPunch) Exchange(link.PunchReq) (link.PunchResp, error) {
	return link.PunchResp{
		OK:      true,
		HostKey: p.hostKey,
	}, nil
}

func (p *stubDialRelayPunch) Close() error { return nil }

type stubDialRelayTransport struct {
	punchHostKey string
	relayFn      func(context.Context, link.RelayReq) (link.RelayResp, error)
}

func (s *stubDialRelayTransport) StartPunch(context.Context) (link.RelayPunch, error) {
	return &stubDialRelayPunch{hostKey: s.punchHostKey}, nil
}

func (s *stubDialRelayTransport) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	if s.relayFn != nil {
		return s.relayFn(ctx, req)
	}
	return link.RelayResp{OK: false}, nil
}

func (s *stubDialRelayTransport) DialRelay(context.Context) (link.Duplex, error) {
	return nil, errors.New("stub dial relay unavailable")
}

func (s *stubDialRelayTransport) Close() error { return nil }

func TestDialerReportsRelayHostAndExternalRelayCandidateBypassIPs(t *testing.T) {
	t.Parallel()
	relayHostIP := netip.MustParseAddr("198.51.100.10")
	extRelayIP := netip.MustParseAddr("38.55.96.70")
	signer, hk := testSignerAndHostKey(t)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	var (
		mu   sync.Mutex
		seen = make(map[netip.Addr]bool)
	)
	record := func(ip netip.Addr) {
		mu.Lock()
		seen[ip] = true
		done := seen[relayHostIP] && seen[extRelayIP]
		mu.Unlock()
		if done {
			cancel()
		}
	}

	d := NewDialer(DialerConfig{
		Relay:  "relay.example.test:22",
		Signer: signer,
		ResolveDirect: func(_ context.Context, host string) (netip.Addr, error) {
			if host == "relay.example.test" {
				return relayHostIP, nil
			}
			return netip.Addr{}, errors.New("unexpected host")
		},
		OnBypassIP: record,
		NewTransport: func(relayssh.RelayClientConfig) link.RelayTransport {
			return &stubDialRelayTransport{
				punchHostKey: hk,
				relayFn: func(_ context.Context, _ link.RelayReq) (link.RelayResp, error) {
					return link.RelayResp{
						OK: true,
						Relays: []link.RelayOffer{{
							Name:          "cn2-relay",
							VNI:           7,
							Token:         "tok",
							TargetHostKey: hk,
							PunchToken:    "punch-tok",
							Amp:           true,
							Candidates:    []link.Candidate{{Type: "host", Host: extRelayIP.String(), Port: 41641}},
						}},
					}, nil
				},
			}
		},
	})

	// Run DialExit end-to-end through dial.DialExitQUIC: ctx cancels as soon as
	// both cfg.Relay's resolved IP and the external relay candidate IP are
	// reported via OnBypassIP.
	_, _ = d.DialExit(ctx, exit.ExitNode{Name: "rig"})

	mu.Lock()
	gotRelayHost := seen[relayHostIP]
	gotExtRelay := seen[extRelayIP]
	mu.Unlock()
	if !gotRelayHost {
		t.Fatalf("OnBypassIP did not receive resolved cfg.Relay IP %s (seen=%v)", relayHostIP, seen)
	}
	if !gotExtRelay {
		t.Fatalf("OnBypassIP did not receive external relay candidate IP %s (seen=%v)", extRelayIP, seen)
	}

	// IP-literal cfg.Relay must also be reported even when ResolveDirect is nil.
	literalRelayIP := netip.MustParseAddr("203.0.113.55")
	var gotLiteral netip.Addr
	dLit := NewDialer(DialerConfig{
		Relay:      literalRelayIP.String() + ":22",
		OnBypassIP: func(ip netip.Addr) { gotLiteral = ip },
	})
	_ = dLit.buildDialConfig(context.Background(), "rig.tunn")
	if gotLiteral != literalRelayIP {
		t.Fatalf("literal cfg.Relay OnBypassIP = %v, want %v", gotLiteral, literalRelayIP)
	}
}

// startSelectiveChannelSSHClient creates a real SSH client/server pair where
// direct-tcpip requests to port 80 are accepted (echoing writes back), port
// 9999 is explicitly rejected with ssh.ConnectionFailed (*ssh.OpenChannelError),
// and port 8080 stalls until the server closes (for caller-cancel testing).
func startSelectiveChannelSSHClient(t *testing.T) (*ssh.Client, <-chan struct{}, func()) {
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
	pending8080 := make(chan struct{}, 4)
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
		for nc := range chans {
			if nc.ChannelType() != "direct-tcpip" {
				_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
				continue
			}
			var req struct {
				Host       string
				Port       uint32
				OriginAddr string
				OriginPort uint32
			}
			if err := ssh.Unmarshal(nc.ExtraData(), &req); err != nil {
				_ = nc.Reject(ssh.Prohibited, "bad payload")
				continue
			}
			switch req.Port {
			case 80:
				ch, chReqs, err := nc.Accept()
				if err != nil {
					continue
				}
				go ssh.DiscardRequests(chReqs)
				go func() {
					defer ch.Close()
					_, _ = io.Copy(ch, ch)
				}()
			case 9999:
				_ = nc.Reject(ssh.ConnectionFailed, "connection refused")
			case 8080:
				// Intentionally leave pending so caller ctx cancellation fires.
				select {
				case pending8080 <- struct{}{}:
				default:
				}
			default:
				_ = nc.Reject(ssh.ConnectionFailed, "refused")
			}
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
	return cl, pending8080, cleanup
}

// TestNodePoolChannelRefusalAndCallerCancelKeepClientAlive verifies that
// receiving *ssh.OpenChannelError (ssh.ConnectionFailed) or caller
// context.Canceled during DialNode does not drop/close the pooled *ssh.Client
// or disturb sibling open streams, whereas a dead-transport error (io.EOF)
// drops the stale client and retries once on a fresh dial.
func TestNodePoolChannelRefusalAndCallerCancelKeepClientAlive(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl1, pending8080, cleanup1 := startSelectiveChannelSSHClient(t)
	t.Cleanup(cleanup1)
	cl2, _, cleanup2 := startSelectiveChannelSSHClient(t)
	t.Cleanup(cleanup2)

	var dialCalls atomic.Int32
	var released1 atomic.Bool
	d := funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
		if dialCalls.Add(1) == 1 {
			return cl1, func() { released1.Store(true) }, nil
		}
		return cl2, func() {}, nil
	})

	pool := NewNodePool(NodePoolConfig{
		Dialer:      d,
		DialTimeout: func() time.Duration { return 5 * time.Second },
	})
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

	// 1. Open a live sibling stream on port 80 and verify round-trip.
	sibling, err := pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("initial DialNode(80): %v", err)
	}
	defer sibling.Close()

	checkSibling := func(label string) {
		t.Helper()
		payload := []byte("ping-" + label)
		if _, err := sibling.Write(payload); err != nil {
			t.Fatalf("sibling Write after %s: %v", label, err)
		}
		buf := make([]byte, len(payload))
		if _, err := io.ReadFull(sibling, buf); err != nil {
			t.Fatalf("sibling Read after %s: %v", label, err)
		}
		if string(buf) != string(payload) {
			t.Fatalf("sibling echo after %s = %q, want %q", label, buf, payload)
		}
	}
	checkSibling("open")

	// 2. Remote channel refusal (*ssh.OpenChannelError / ssh.ConnectionFailed)
	// must return NodeErrChannel without dropping cl1 or breaking sibling.
	_, err = pool.DialNode(context.Background(), "laptop", "9999")
	var ne *NodeError
	if !errors.As(err, &ne) || ne.Kind != NodeErrChannel {
		t.Fatalf("DialNode(9999) err = %v, want *NodeError{Kind: NodeErrChannel}", err)
	}
	var openErr *ssh.OpenChannelError
	if !errors.As(err, &openErr) || openErr.Reason != ssh.ConnectionFailed {
		t.Fatalf("DialNode(9999) err = %v, want wrapped *ssh.OpenChannelError(ConnectionFailed)", err)
	}
	if released1.Load() {
		t.Fatal("*ssh.OpenChannelError dropped the healthy pooled *ssh.Client")
	}
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("dialCalls = %d after channel refusal, want 1", got)
	}
	checkSibling("channel-refusal")

	// 3. Caller context cancellation mid-flight during channel open must return
	// NodeErrChannel without dropping cl1 or breaking sibling.
	cancelCtx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := pool.DialNode(cancelCtx, "laptop", "8080")
		errCh <- err
	}()
	select {
	case <-pending8080:
	case <-time.After(2 * time.Second):
		t.Fatal("server did not receive port 8080 direct-tcpip open")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.As(err, &ne) || ne.Kind != NodeErrChannel {
			t.Fatalf("DialNode(cancelled) err = %v, want *NodeError{Kind: NodeErrChannel}", err)
		}
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("DialNode(cancelled) err = %v, want wrapped context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("DialNode did not unblock promptly after caller cancel")
	}
	if released1.Load() {
		t.Fatal("caller context.Canceled dropped the healthy pooled *ssh.Client")
	}
	if got := dialCalls.Load(); got != 1 {
		t.Fatalf("dialCalls = %d after caller cancel, want 1", got)
	}
	checkSibling("caller-cancel")

	// 4. Dead SSH transport (cl1 closed externally -> io.EOF / net.ErrClosed
	// while caller ctx is live) must drop cl1 and retry once on cl2.
	_ = cl1.Close()
	conn2, err := pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("DialNode(80) after dead transport: %v", err)
	}
	_ = conn2.Close()
	if !released1.Load() {
		t.Fatal("dead SSH transport did not drop and release cl1")
	}
	if got := dialCalls.Load(); got != 2 {
		t.Fatalf("dialCalls = %d after dead transport retry, want 2", got)
	}
}

// TestNodePoolSingleflightCallerCancelDoesNotAbortWaiter verifies that when
// caller 1 initiates a singleflight node dial and cancels its context while the
// dial is in flight, the shared dial continues for concurrent caller 2.
func TestNodePoolSingleflightCallerCancelDoesNotAbortWaiter(t *testing.T) {
	t.Parallel()
	_, hk := testSignerAndHostKey(t)
	cl, _, cleanup := startSelectiveChannelSSHClient(t)
	t.Cleanup(cleanup)

	synctest.Test(t, func(t *testing.T) {

		var dialCalls atomic.Int32
		var dialCtxErr atomic.Value
		started := make(chan struct{})
		proceed := make(chan struct{})

		d := funcDialer(func(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
			dialCalls.Add(1)
			close(started)
			select {
			case <-proceed:
				return cl, func() {}, nil
			case <-ctx.Done():
				dialCtxErr.Store(ctx.Err())
				return nil, nil, ctx.Err()
			}
		})

		pool := NewNodePool(NodePoolConfig{
			Dialer:      d,
			DialTimeout: func() time.Duration { return 15 * time.Second },
			DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
				c1, c2 := net.Pipe()
				_ = c2.Close()
				return c1, nil
			},
		})
		pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

		ctx1, cancel1 := context.WithCancel(context.Background())
		err1 := make(chan error, 1)
		go func() {
			_, err := pool.DialNode(ctx1, "laptop", "80")
			err1 <- err
		}()

		<-started

		// Launch caller 2 which coalesces onto caller 1's in-flight dial.
		conn2Ch := make(chan net.Conn, 1)
		err2 := make(chan error, 1)
		go func() {
			c, err := pool.DialNode(context.Background(), "laptop", "80")
			conn2Ch <- c
			err2 <- err
		}()
		synctest.Wait()

		// Cancel caller 1: caller 1 must return context.Canceled immediately,
		// while the shared dial stays alive for caller 2.
		cancel1()
		select {
		case err := <-err1:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("caller 1 err = %v, want context.Canceled", err)
			}
		case <-time.After(time.Second):
			t.Fatal("caller 1 did not return promptly on cancel")
		}

		synctest.Wait()
		if errVal := dialCtxErr.Load(); errVal != nil {
			t.Fatalf("shared dial context was aborted by caller 1 cancel: %v", errVal)
		}

		// Let the shared dial complete; caller 2 must succeed without a second dial.
		close(proceed)
		select {
		case err := <-err2:
			if err != nil {
				t.Fatalf("caller 2 err = %v, want nil", err)
			}
			if c := <-conn2Ch; c != nil {
				_ = c.Close()
			}
		case <-time.After(2 * time.Second):
			t.Fatal("caller 2 did not complete after shared dial succeeded")
		}
		if got := dialCalls.Load(); got != 1 {
			t.Fatalf("dialCalls = %d, want 1", got)
		}
	})
}

func TestDialSSHConnDeadlineAndCancel(t *testing.T) {
	t.Parallel()
	signer, _ := testSignerAndHostKey(t)
	auth := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.FixedHostKey(signer.PublicKey()),
	}

	t.Run("deadline", func(t *testing.T) {
		local, remote := net.Pipe()
		t.Cleanup(func() {
			_ = local.Close()
			_ = remote.Close()
		})

		errCh := make(chan error, 1)
		go func() {
			_, err := DialSSHConn(context.Background(), remote, "laptop.tunn", auth, 200*time.Millisecond)
			errCh <- err
		}()

		select {
		case err := <-errCh:
			if err == nil {
				t.Fatal("DialSSHConn succeeded against a silent pipe, want error")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DialSSHConn hung past deadline watchdog")
		}

		_ = local.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, rerr := local.Read(make([]byte, 1))
		if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrClosedPipe) {
			t.Fatalf("far end Read err = %v, want io.EOF or io.ErrClosedPipe", rerr)
		}
	})

	t.Run("cancelled_context", func(t *testing.T) {
		local, remote := net.Pipe()
		t.Cleanup(func() {
			_ = local.Close()
			_ = remote.Close()
		})

		ctx, cancel := context.WithCancel(context.Background())
		errCh := make(chan error, 1)
		go func() {
			_, err := DialSSHConn(ctx, remote, "laptop.tunn", auth, 10*time.Second)
			errCh <- err
		}()
		time.AfterFunc(50*time.Millisecond, cancel)

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("DialSSHConn err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DialSSHConn did not return promptly on context cancel")
		}

		_ = local.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		_, rerr := local.Read(make([]byte, 1))
		if !errors.Is(rerr, io.EOF) && !errors.Is(rerr, io.ErrClosedPipe) {
			t.Fatalf("far end Read err = %v, want io.EOF or io.ErrClosedPipe", rerr)
		}
	})
}

type closeTrackingDuplex struct {
	*net.TCPConn
	closed atomic.Bool
}

func (c *closeTrackingDuplex) Close() error {
	c.closed.Store(true)
	return c.TCPConn.Close()
}

type relayOnlyTransport struct {
	dialRelayFn func(context.Context) (link.Duplex, error)
}

func (r *relayOnlyTransport) StartPunch(context.Context) (link.RelayPunch, error) {
	return nil, errors.New("relay-only test transport")
}

func (r *relayOnlyTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	return link.RelayResp{OK: false}, nil
}

func (r *relayOnlyTransport) DialRelay(ctx context.Context) (link.Duplex, error) {
	return r.dialRelayFn(ctx)
}

func (r *relayOnlyTransport) Close() error { return nil }

// TestDialerAndNodePoolRejectHostKeyMismatch verifies that inner-node SSH dials
// pin the advertised host key via ssh.FixedHostKey, reject mismatches, close
// the underlying transport connection, and do not cache a client in NodePool.
func TestDialerAndNodePoolRejectHostKeyMismatch(t *testing.T) {
	t.Parallel()

	realHostSigner, realHK := testSignerAndHostKey(t)
	wrongHostSigner, wrongHK := testSignerAndHostKey(t)
	clientSigner, _ := testSignerAndHostKey(t)

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(realHostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					_ = nc.Reject(ssh.Prohibited, "test")
				}
				_ = sc.Wait()
			}(c)
		}
	}()

	var (
		mu      sync.Mutex
		tracked []*closeTrackingDuplex
	)
	d := NewDialer(DialerConfig{
		Relay:  "relay.example.test:22",
		Signer: clientSigner,
		Log:    io.Discard,
		ConfigureDial: func(cfg *dial.Config) {
			cfg.StunPrimary = "off"
			cfg.StunSecondary = "off"
			cfg.DisableMDNS = true
			cfg.DisablePeerRelay = true
			cfg.DisableUpgrade = true
			cfg.DisablePeerCache = true
			cfg.DisableNATCache = true
		},
		NewTransport: func(relayssh.RelayClientConfig) link.RelayTransport {
			return &relayOnlyTransport{
				dialRelayFn: func(ctx context.Context) (link.Duplex, error) {
					var nd net.Dialer
					raw, err := nd.DialContext(ctx, "tcp", ln.Addr().String())
					if err != nil {
						return nil, err
					}
					td := &closeTrackingDuplex{TCPConn: raw.(*net.TCPConn)}
					mu.Lock()
					tracked = append(tracked, td)
					mu.Unlock()
					return td, nil
				},
			}
		},
	})

	// 1. Direct Dialer.Dial rejects mismatched host key and closes underlying transport.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cl, rel, err := d.Dial(ctx, "laptop", wrongHostSigner.PublicKey())
	if err == nil {
		if cl != nil {
			_ = cl.Close()
		}
		if rel != nil {
			rel()
		}
		t.Fatal("Dialer.Dial succeeded with mismatched host key, want error")
	}
	if !strings.Contains(err.Error(), "host key mismatch") {
		t.Fatalf("Dialer.Dial mismatch err = %v, want host key mismatch", err)
	}
	mu.Lock()
	if len(tracked) != 1 || !tracked[0].closed.Load() {
		mu.Unlock()
		t.Fatalf("underlying transport not closed after mismatch (count=%d)", len(tracked))
	}
	mu.Unlock()

	// 2. Through NodePool, mismatched key yields NodeErrDial, closes transport, and caches nothing.
	pool := NewNodePool(NodePoolConfig{
		Dialer: d,
		DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	})
	defer pool.Close()
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: wrongHK}})

	_, err = pool.DialNode(ctx, "laptop", "80")
	var ne *NodeError
	if !errors.As(err, &ne) || ne.Kind != NodeErrDial {
		t.Fatalf("NodePool.DialNode mismatch err = %v (ne=%+v), want NodeErrDial", err, ne)
	}
	mu.Lock()
	if len(tracked) != 2 || !tracked[1].closed.Load() {
		mu.Unlock()
		t.Fatalf("NodePool underlying transport not closed after mismatch (count=%d)", len(tracked))
	}
	mu.Unlock()

	// 3. Updating to the matching host key succeeds.
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: realHK}})
	c, err := pool.DialNode(ctx, "laptop", "80")
	if err != nil {
		t.Fatalf("NodePool.DialNode with matching host key: %v", err)
	}
	_ = c.Close()
}

// TestNodePoolDialTimeoutAndFailureSingleflight verifies that NodePool.DialNode
// enforces DialTimeout against a blocking NodeDialer.Dial and coalesces
// concurrent waiters onto one shared failing dial without redialing.
func TestNodePoolDialTimeoutAndFailureSingleflight(t *testing.T) {
	t.Parallel()

	t.Run("dial_timeout_bounds_blocking_dial", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, hk := testSignerAndHostKey(t)
			bd := newBlockingNodeDialer()
			pool := NewNodePool(NodePoolConfig{
				Dialer:      bd,
				DialTimeout: func() time.Duration { return 50 * time.Millisecond },
			})
			defer pool.Close()
			pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

			_, err := pool.DialNode(context.Background(), "laptop", "80")
			var ne *NodeError
			if !errors.As(err, &ne) || ne.Kind != NodeErrDial || !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("DialNode timeout err = %v (ne=%+v), want NodeErrDial wrapping DeadlineExceeded", err, ne)
			}
		})
	})

	t.Run("failure_singleflight_coalesces_waiters", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, hk := testSignerAndHostKey(t)
			started := make(chan struct{}, 4)
			release := make(chan struct{})
			wantErr := errors.New("dial boom")
			var calls, inFlight, maxInFlight atomic.Int32

			d := funcDialer(func(ctx context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				calls.Add(1)
				cur := inFlight.Add(1)
				for {
					prev := maxInFlight.Load()
					if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer inFlight.Add(-1)
				started <- struct{}{}
				select {
				case <-release:
					return nil, nil, wantErr
				case <-ctx.Done():
					return nil, nil, ctx.Err()
				}
			})

			pool := NewNodePool(NodePoolConfig{
				Dialer:      d,
				DialTimeout: func() time.Duration { return 5 * time.Second },
			})
			defer pool.Close()
			pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk}})

			err1 := make(chan error, 1)
			err2 := make(chan error, 1)
			go func() {
				_, err := pool.DialNode(context.Background(), "laptop", "80")
				err1 <- err
			}()
			<-started
			go func() {
				_, err := pool.DialNode(context.Background(), "laptop", "80")
				err2 <- err
			}()
			synctest.Wait()

			close(release)
			for i, ch := range []chan error{err1, err2} {
				err := <-ch
				var ne *NodeError
				if !errors.As(err, &ne) || ne.Kind != NodeErrDial || !errors.Is(err, wantErr) {
					t.Fatalf("caller %d err = %v (ne=%+v), want NodeErrDial wrapping %v", i+1, err, ne, wantErr)
				}
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("dial calls = %d, want 1", got)
			}
			if got := maxInFlight.Load(); got != 1 {
				t.Fatalf("maxInFlight = %d, want 1", got)
			}
		})
	})
}

// TestNodePoolUpdateNodesAndResetIdleClientLifecycle verifies that already-pooled
// idle SSH clients are preserved across unchanged UpdateNodes and closed on
// host-key rotation, node removal, and Reset().
func TestNodePoolUpdateNodesAndResetIdleClientLifecycle(t *testing.T) {
	t.Parallel()

	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	var dialCalls, releaseCalls atomic.Int32
	d := funcDialer(func(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
		dialCalls.Add(1)
		cl, cleanup := startSilentChannelSSHClient(t)
		return cl, func() {
			releaseCalls.Add(1)
			cleanup()
		}, nil
	})

	pool := NewNodePool(NodePoolConfig{
		Dialer: d,
		DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	})
	defer pool.Close()

	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk1}})

	c, err := pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("initial DialNode: %v", err)
	}
	_ = c.Close()
	if dialCalls.Load() != 1 || releaseCalls.Load() != 0 {
		t.Fatalf("after initial dial: dials=%d releases=%d, want 1/0", dialCalls.Load(), releaseCalls.Load())
	}

	// Unchanged (Name, HostKey) preserves the pooled client.
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk1}})
	if releaseCalls.Load() != 0 {
		t.Fatalf("unchanged UpdateNodes closed pooled client: releases=%d", releaseCalls.Load())
	}
	c, err = pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("DialNode after unchanged UpdateNodes: %v", err)
	}
	_ = c.Close()
	if dialCalls.Load() != 1 {
		t.Fatalf("unchanged UpdateNodes forced redial: dials=%d, want 1", dialCalls.Load())
	}

	// Host-key rotation closes the idle pooled client and forces a redial.
	pool.UpdateNodes([]NodeEntry{{Name: "laptop", HostKey: hk2}})
	if releaseCalls.Load() != 1 {
		t.Fatalf("key rotation releases = %d, want 1", releaseCalls.Load())
	}
	c, err = pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("DialNode after rotation: %v", err)
	}
	_ = c.Close()
	if dialCalls.Load() != 2 {
		t.Fatalf("dials after rotation = %d, want 2", dialCalls.Load())
	}

	// Reset closes the idle pooled client while keeping the node entry registered.
	pool.Reset()
	if releaseCalls.Load() != 2 {
		t.Fatalf("Reset releases = %d, want 2", releaseCalls.Load())
	}
	c, err = pool.DialNode(context.Background(), "laptop", "80")
	if err != nil {
		t.Fatalf("DialNode after Reset: %v", err)
	}
	_ = c.Close()
	if dialCalls.Load() != 3 {
		t.Fatalf("dials after Reset = %d, want 3", dialCalls.Load())
	}

	// Removing the node closes its idle pooled client and rejects subsequent dials.
	pool.UpdateNodes(nil)
	if releaseCalls.Load() != 3 {
		t.Fatalf("removal releases = %d, want 3", releaseCalls.Load())
	}
	_, err = pool.DialNode(context.Background(), "laptop", "80")
	var ne *NodeError
	if !errors.As(err, &ne) || ne.Kind != NodeErrUnknown {
		t.Fatalf("DialNode after removal err = %v (ne=%+v), want NodeErrUnknown", err, ne)
	}
}

type stubSyncExitSession struct {
	closed atomic.Bool
}

func (s *stubSyncExitSession) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, errors.New("unused")
}

func (s *stubSyncExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (s *stubSyncExitSession) Close() error {
	s.closed.Store(true)
	return nil
}

// TestNodePoolSyncExit verifies all SyncExit branches: nil/empty no-op,
// unchanged key preservation, rotated key clear, unpinned key clear, and
// removed node clear.
func TestNodePoolSyncExit(t *testing.T) {
	t.Parallel()

	_, hk1 := testSignerAndHostKey(t)
	_, hk2 := testSignerAndHostKey(t)

	var (
		mu       sync.Mutex
		sessions []*stubSyncExitSession
	)
	ec := exit.NewClient(exit.ClientConfig{
		Dial: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
			s := &stubSyncExitSession{}
			mu.Lock()
			sessions = append(sessions, s)
			mu.Unlock()
			return exit.DialResult{Session: s, PathKind: "direct"}, nil
		},
	})
	defer ec.Close()

	pool := NewNodePool(NodePoolConfig{Dialer: newBlockingNodeDialer()})
	defer pool.Close()

	// Nil client and empty selection are safe no-ops.
	pool.SyncExit(nil)
	pool.SyncExit(ec)

	selectNode := func(hk string) *stubSyncExitSession {
		t.Helper()
		if _, err := ec.Select(context.Background(), exit.ExitNode{Name: "tokyo-vps", HostKey: hk}); err != nil {
			t.Fatalf("Select: %v", err)
		}
		mu.Lock()
		defer mu.Unlock()
		return sessions[len(sessions)-1]
	}

	// Unchanged (Name, HostKey) preserves selected exit.
	pool.UpdateNodes([]NodeEntry{{Name: "tokyo-vps", HostKey: hk1}})
	s1 := selectNode(hk1)
	pool.SyncExit(ec)
	if ec.SelectedNode().Name != "tokyo-vps" || s1.closed.Load() {
		t.Fatalf("unchanged SyncExit cleared selection: node=%q closed=%v", ec.SelectedNode().Name, s1.closed.Load())
	}

	// Rotated host key clears selected exit.
	pool.UpdateNodes([]NodeEntry{{Name: "tokyo-vps", HostKey: hk2}})
	pool.SyncExit(ec)
	if ec.SelectedNode().Name != "" || !s1.closed.Load() {
		t.Fatalf("rotated key SyncExit did not clear: node=%q closed=%v", ec.SelectedNode().Name, s1.closed.Load())
	}

	// Unpinned (empty HostKey) clears selected exit.
	s2 := selectNode(hk2)
	pool.UpdateNodes([]NodeEntry{{Name: "tokyo-vps", HostKey: ""}})
	pool.SyncExit(ec)
	if ec.SelectedNode().Name != "" || !s2.closed.Load() {
		t.Fatalf("unpinned key SyncExit did not clear: node=%q closed=%v", ec.SelectedNode().Name, s2.closed.Load())
	}

	// Removed node clears selected exit.
	pool.UpdateNodes([]NodeEntry{{Name: "tokyo-vps", HostKey: hk2}})
	s3 := selectNode(hk2)
	pool.UpdateNodes(nil)
	pool.SyncExit(ec)
	if ec.SelectedNode().Name != "" || !s3.closed.Load() {
		t.Fatalf("removed node SyncExit did not clear: node=%q closed=%v", ec.SelectedNode().Name, s3.closed.Load())
	}
}
