package exitdial

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
)

func TestNodePoolDynamicNodesOptIn(t *testing.T) {
	t.Parallel()

	t.Run("default_false_rejects_unregistered_node", func(t *testing.T) {
		t.Parallel()
		var dialCalls atomic.Int32
		pool := NewNodePool(NodePoolConfig{
			Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				dialCalls.Add(1)
				return nil, nil, errors.New("unexpected dial")
			}),
		})
		defer pool.Close()

		_, err := pool.DialNode(context.Background(), "unregistered", "80")
		requireNodeErr(t, err, NodeErrUnknown)
		if dialCalls.Load() != 0 {
			t.Fatalf("Dialer called %d times with AllowDynamicNodes=false, want 0", dialCalls.Load())
		}
	})

	t.Run("opt_in_allows_valid_dynamic_nodes_and_rejects_invalid", func(t *testing.T) {
		t.Parallel()
		cl, cleanup := dialTestSSHClient(t, nil)
		t.Cleanup(cleanup)

		var dialCalls atomic.Int32
		var gotNode string
		var gotHostKeyNil atomic.Bool
		pool := NewNodePool(NodePoolConfig{
			AllowDynamicNodes: true,
			Dialer: funcDialer(func(_ context.Context, node string, hostKey ssh.PublicKey) (*ssh.Client, func(), error) {
				dialCalls.Add(1)
				gotNode = node
				gotHostKeyNil.Store(hostKey == nil)
				return cl, func() {}, nil
			}),
			DialChannel: dummyDialChannel,
		})

		for _, bad := range []string{"", "a.b", "-bad", "bad_name"} {
			_, err := pool.DialNode(context.Background(), bad, "80")
			requireNodeErr(t, err, NodeErrUnknown)
		}
		if dialCalls.Load() != 0 {
			t.Fatalf("invalid node names triggered %d dials, want 0", dialCalls.Load())
		}

		c1, err := pool.DialNode(context.Background(), "Laptop.tunn", "3000")
		if err != nil {
			t.Fatalf("first DialNode: %v", err)
		}
		c2, err := pool.DialNode(context.Background(), "laptop", "3001")
		if err != nil {
			t.Fatalf("second DialNode: %v", err)
		}
		_ = c1.Close()
		_ = c2.Close()

		if dialCalls.Load() != 1 {
			t.Fatalf("dialCalls = %d, want 1 (pooled)", dialCalls.Load())
		}
		if gotNode != "laptop" {
			t.Fatalf("dialed node = %q, want laptop", gotNode)
		}
		if !gotHostKeyNil.Load() {
			t.Fatal("dynamic node dial received non-nil hostKey, want nil")
		}

		pool.Close()
		_, err = pool.DialNode(context.Background(), "newbox", "3000")
		requireNodeErr(t, err, NodeErrReplaced)
	})
}

type halfCloseStubConn struct {
	net.Conn
	closeWriteCalls atomic.Int32
	closeCalls      atomic.Int32
}

func (c *halfCloseStubConn) CloseWrite() error {
	c.closeWriteCalls.Add(1)
	return nil
}

func (c *halfCloseStubConn) Close() error {
	c.closeCalls.Add(1)
	return c.Conn.Close()
}

func TestNodePoolActiveConnsAndHalfClose(t *testing.T) {
	t.Parallel()
	cl, cleanup := dialTestSSHClient(t, nil)
	t.Cleanup(cleanup)

	var lastStub *halfCloseStubConn
	var mu sync.Mutex
	pool := NewNodePool(NodePoolConfig{
		AllowDynamicNodes: true,
		Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
			return cl, func() {}, nil
		}),
		DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
			st := &halfCloseStubConn{Conn: dummyPipeConn()}
			mu.Lock()
			lastStub = st
			mu.Unlock()
			return st, nil
		},
	})
	defer pool.Close()

	if got := pool.ActiveConns(); got != 0 {
		t.Fatalf("initial ActiveConns = %d, want 0", got)
	}

	c1, err := pool.DialNode(context.Background(), "alpha", "80")
	if err != nil {
		t.Fatalf("DialNode alpha: %v", err)
	}
	mu.Lock()
	stub1 := lastStub
	mu.Unlock()

	c2, err := pool.DialNode(context.Background(), "beta", "80")
	if err != nil {
		t.Fatalf("DialNode beta: %v", err)
	}
	if got := pool.ActiveConns(); got != 2 {
		t.Fatalf("ActiveConns with 2 open = %d, want 2", got)
	}

	// CloseWrite must forward to underlying CloseWrite without closing conn or
	// decrementing ActiveConns.
	cw, ok := c1.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("returned conn does not implement CloseWrite")
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	if stub1.closeWriteCalls.Load() != 1 || stub1.closeCalls.Load() != 0 {
		t.Fatalf("CloseWrite calls=%d Close calls=%d, want 1 and 0", stub1.closeWriteCalls.Load(), stub1.closeCalls.Load())
	}
	if got := pool.ActiveConns(); got != 2 {
		t.Fatalf("ActiveConns after CloseWrite = %d, want 2", got)
	}

	// Repeated Close is idempotent on refcount.
	_ = c1.Close()
	_ = c1.Close()
	if got := pool.ActiveConns(); got != 1 {
		t.Fatalf("ActiveConns after closing c1 twice = %d, want 1", got)
	}
	_ = c2.Close()
	if got := pool.ActiveConns(); got != 0 {
		t.Fatalf("ActiveConns after closing all = %d, want 0", got)
	}
}

func TestNodePoolIdleReaperSynctest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var dialCalls, releaseCalls atomic.Int32
		pool := NewNodePool(NodePoolConfig{
			AllowDynamicNodes: true,
			IdleTimeout:       15 * time.Minute,
			Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				dialCalls.Add(1)
				return newStubSSHClient(), func() { releaseCalls.Add(1) }, nil
			}),
			DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
				return &noopConn{}, nil
			},
		})
		defer pool.Close()

		// Open a stream and hold it open past IdleTimeout: must NOT be reaped.
		c1, err := pool.DialNode(context.Background(), "laptop", "3000")
		if err != nil {
			t.Fatalf("DialNode: %v", err)
		}
		time.Sleep(20 * time.Minute)
		synctest.Wait()
		if releaseCalls.Load() != 0 {
			t.Fatalf("active node reaped while stream open: releases=%d", releaseCalls.Load())
		}

		// Close the stream: must remain pooled before IdleTimeout elapses.
		_ = c1.Close()
		time.Sleep(14 * time.Minute)
		synctest.Wait()
		if releaseCalls.Load() != 0 {
			t.Fatalf("idle node reaped early at 14m: releases=%d", releaseCalls.Load())
		}

		// Advance past IdleTimeout + reaper tick (1m): must be reaped.
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if releaseCalls.Load() != 1 {
			t.Fatalf("idle node not reaped after IdleTimeout: releases=%d, want 1", releaseCalls.Load())
		}

		// Next request transparently redials a fresh client.
		c2, err := pool.DialNode(context.Background(), "laptop", "3000")
		if err != nil {
			t.Fatalf("DialNode after reap: %v", err)
		}
		_ = c2.Close()
		if dialCalls.Load() != 2 {
			t.Fatalf("dialCalls = %d, want 2 after reap+respawn", dialCalls.Load())
		}

		pool.Close()
		synctest.Wait()
	})
}

func TestNodePoolKeepaliveSynctest(t *testing.T) {
	t.Parallel()

	t.Run("failure_drops_client_and_next_dial_redials", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var dialCalls, releaseCalls, kaCalls atomic.Int32
			var failKA atomic.Bool

			pool := NewNodePool(NodePoolConfig{
				AllowDynamicNodes: true,
				KeepaliveInterval: 30 * time.Second,
				KeepaliveTimeout:  5 * time.Second,
				Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
					dialCalls.Add(1)
					return newStubSSHClient(), func() { releaseCalls.Add(1) }, nil
				}),
				DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
					return &noopConn{}, nil
				},
				SendKeepalive: func(_ context.Context, _ *ssh.Client) error {
					kaCalls.Add(1)
					if failKA.Load() {
						return errors.New("keepalive timeout")
					}
					return nil
				},
			})
			defer pool.Close()

			c1, err := pool.DialNode(context.Background(), "laptop", "3000")
			if err != nil {
				t.Fatalf("DialNode: %v", err)
			}
			_ = c1.Close()

			// Two healthy keepalive ticks keep client alive.
			time.Sleep(65 * time.Second)
			synctest.Wait()
			if kaCalls.Load() != 2 {
				t.Fatalf("kaCalls = %d, want 2", kaCalls.Load())
			}
			if releaseCalls.Load() != 0 {
				t.Fatalf("healthy keepalive dropped client: releases=%d", releaseCalls.Load())
			}

			// Next keepalive fails -> client dropped proactively.
			failKA.Store(true)
			time.Sleep(30 * time.Second)
			synctest.Wait()
			if releaseCalls.Load() != 1 {
				t.Fatalf("failed keepalive releases = %d, want 1", releaseCalls.Load())
			}

			// Next dial creates a fresh client.
			failKA.Store(false)
			c2, err := pool.DialNode(context.Background(), "laptop", "3000")
			if err != nil {
				t.Fatalf("DialNode after keepalive drop: %v", err)
			}
			_ = c2.Close()
			if dialCalls.Load() != 2 {
				t.Fatalf("dialCalls = %d, want 2", dialCalls.Load())
			}

			pool.Close()
			synctest.Wait()
		})
	})

	t.Run("healthy_keepalive_does_not_prevent_idle_reap", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var releaseCalls, kaCalls atomic.Int32
			pool := NewNodePool(NodePoolConfig{
				AllowDynamicNodes: true,
				IdleTimeout:       2 * time.Minute,
				KeepaliveInterval: 30 * time.Second,
				Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
					return newStubSSHClient(), func() { releaseCalls.Add(1) }, nil
				}),
				DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
					return &noopConn{}, nil
				},
				SendKeepalive: func(_ context.Context, _ *ssh.Client) error {
					kaCalls.Add(1)
					return nil
				},
			})
			defer pool.Close()

			c, err := pool.DialNode(context.Background(), "laptop", "3000")
			if err != nil {
				t.Fatalf("DialNode: %v", err)
			}
			_ = c.Close()

			time.Sleep(3 * time.Minute)
			synctest.Wait()
			if kaCalls.Load() < 3 {
				t.Fatalf("kaCalls = %d, want >= 3 before idle reap", kaCalls.Load())
			}
			if releaseCalls.Load() != 1 {
				t.Fatalf("idle node was not reaped despite keepalives: releases=%d", releaseCalls.Load())
			}

			pool.Close()
			synctest.Wait()
		})
	})

	t.Run("timeout_cancels_wedged_keepalive_and_drops_client", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var releaseCalls atomic.Int32
			pool := NewNodePool(NodePoolConfig{
				AllowDynamicNodes: true,
				KeepaliveInterval: 30 * time.Second,
				KeepaliveTimeout:  5 * time.Second,
				Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
					return newStubSSHClient(), func() { releaseCalls.Add(1) }, nil
				}),
				DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
					return &noopConn{}, nil
				},
				SendKeepalive: func(ctx context.Context, _ *ssh.Client) error {
					<-ctx.Done()
					return ctx.Err()
				},
			})
			defer pool.Close()

			c, err := pool.DialNode(context.Background(), "laptop", "3000")
			if err != nil {
				t.Fatalf("DialNode: %v", err)
			}
			_ = c.Close()

			// 30s interval + 5s timeout -> dropped.
			time.Sleep(36 * time.Second)
			synctest.Wait()
			if releaseCalls.Load() != 1 {
				t.Fatalf("wedged keepalive releases = %d, want 1", releaseCalls.Load())
			}

			pool.Close()
			synctest.Wait()
		})
	})
}

func TestNodePoolFlushIdlePreservesActiveSynctest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		dials := map[string]int{}
		releases := map[string]int{}

		inflightStarted := make(chan struct{})
		inflightProceed := make(chan struct{})

		pool := NewNodePool(NodePoolConfig{
			AllowDynamicNodes: true,
			Dialer: funcDialer(func(ctx context.Context, node string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				mu.Lock()
				dials[node]++
				mu.Unlock()
				if node == "inflight" {
					close(inflightStarted)
					select {
					case <-inflightProceed:
					case <-ctx.Done():
						return nil, nil, ctx.Err()
					}
				}
				return newStubSSHClient(), func() {
					mu.Lock()
					releases[node]++
					mu.Unlock()
				}, nil
			}),
			DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
				return &noopConn{}, nil
			},
		})
		defer pool.Close()

		// Idle node: dial and close immediately.
		cIdle, err := pool.DialNode(context.Background(), "idlebox", "3000")
		if err != nil {
			t.Fatalf("DialNode idlebox: %v", err)
		}
		_ = cIdle.Close()

		// Active node: keep stream open across FlushIdle.
		cActive, err := pool.DialNode(context.Background(), "activebox", "3000")
		if err != nil {
			t.Fatalf("DialNode activebox: %v", err)
		}
		defer cActive.Close()

		// In-flight dial: must NOT be cancelled by FlushIdle.
		inflightErr := dialNodeAsync(context.Background(), pool, "inflight", "3000")
		<-inflightStarted

		pool.FlushIdle()
		synctest.Wait()

		mu.Lock()
		idleRel := releases["idlebox"]
		activeRel := releases["activebox"]
		mu.Unlock()
		if idleRel != 1 {
			t.Fatalf("idlebox releases = %d, want 1", idleRel)
		}
		if activeRel != 0 {
			t.Fatalf("activebox releases = %d, want 0 (active stream preserved)", activeRel)
		}

		// Complete in-flight dial -> succeeds cleanly.
		close(inflightProceed)
		if err := <-inflightErr; err != nil {
			t.Fatalf("in-flight dial after FlushIdle err = %v, want nil", err)
		}

		// Subsequent dial to idlebox redials cleanly; activebox reuses existing client.
		cIdle2, err := pool.DialNode(context.Background(), "idlebox", "3000")
		if err != nil {
			t.Fatalf("redial idlebox: %v", err)
		}
		_ = cIdle2.Close()
		cActive2, err := pool.DialNode(context.Background(), "activebox", "3001")
		if err != nil {
			t.Fatalf("reuse activebox: %v", err)
		}
		_ = cActive2.Close()

		mu.Lock()
		idleDials := dials["idlebox"]
		activeDials := dials["activebox"]
		mu.Unlock()
		if idleDials != 2 {
			t.Fatalf("idlebox dials = %d, want 2", idleDials)
		}
		if activeDials != 1 {
			t.Fatalf("activebox dials = %d, want 1 (reused)", activeDials)
		}

		pool.Close()
		synctest.Wait()
	})
}

func TestSendSSHKeepaliveRealClient(t *testing.T) {
	t.Parallel()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	var gotType atomic.Value
	var stallReq atomic.Bool
	unblockStall := make(chan struct{})
	defer close(unblockStall)

	go func() {
		c2, err := ln.Accept()
		if err != nil {
			return
		}
		defer c2.Close()
		sc, chans, reqs, err := ssh.NewServerConn(c2, srvCfg)
		if err != nil {
			return
		}
		defer sc.Close()
		go func() {
			for nc := range chans {
				_ = nc.Reject(ssh.Prohibited, "none")
			}
		}()
		for req := range reqs {
			gotType.Store(req.Type)
			if stallReq.Load() {
				<-unblockStall
				return
			}
			_ = req.Reply(req.Type == "keepalive@openssh.com", nil)
		}
	}()

	cliCfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.FixedHostKey(hostSigner.PublicKey()),
	}
	c1, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c1.Close()
	sc, chans, reqs, err := ssh.NewClientConn(c1, "laptop.tunn", cliCfg)
	if err != nil {
		t.Fatalf("NewClientConn: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	defer cl.Close()

	if err := sendSSHKeepalive(context.Background(), cl); err != nil {
		t.Fatalf("sendSSHKeepalive healthy: %v", err)
	}
	if typ, _ := gotType.Load().(string); typ != "keepalive@openssh.com" {
		t.Fatalf("global request type = %q, want keepalive@openssh.com", typ)
	}

	// Stalled server -> context timeout closes cl and unblocks cleanly.
	stallReq.Store(true)
	tctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := sendSSHKeepalive(tctx, cl); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("sendSSHKeepalive stalled = %v, want context.DeadlineExceeded", err)
	}
}

type noopConn struct{}

func (*noopConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (*noopConn) Write(p []byte) (int, error)      { return len(p), nil }
func (*noopConn) Close() error                     { return nil }
func (*noopConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (*noopConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (*noopConn) SetDeadline(time.Time) error      { return nil }
func (*noopConn) SetReadDeadline(time.Time) error  { return nil }
func (*noopConn) SetWriteDeadline(time.Time) error { return nil }

type stubSSHConn struct {
	ssh.Conn
	closed atomic.Bool
}

func (s *stubSSHConn) Close() error {
	s.closed.Store(true)
	return nil
}

func newStubSSHClient() *ssh.Client {
	return &ssh.Client{Conn: &stubSSHConn{}}
}

func TestNodePoolProbeAllSynctest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		dials := map[string]int{}
		releases := map[string]int{}
		clientNode := map[*ssh.Client]string{}
		probeStarted := map[string]chan struct{}{
			"healthy":   make(chan struct{}),
			"errnode":   make(chan struct{}),
			"blackhole": make(chan struct{}),
		}

		pool := NewNodePool(NodePoolConfig{
			AllowDynamicNodes: true,
			Dialer: funcDialer(func(_ context.Context, node string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				cl := newStubSSHClient()
				mu.Lock()
				dials[node]++
				clientNode[cl] = node
				mu.Unlock()
				return cl, func() {
					mu.Lock()
					releases[node]++
					mu.Unlock()
				}, nil
			}),
			DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
				return &noopConn{}, nil
			},
			SendKeepalive: func(ctx context.Context, cl *ssh.Client) error {
				mu.Lock()
				node := clientNode[cl]
				ch := probeStarted[node]
				mu.Unlock()
				if ch != nil {
					select {
					case <-ch:
					default:
						close(ch)
					}
				}
				switch node {
				case "healthy":
					return nil
				case "errnode":
					return errors.New("connection reset by peer")
				case "blackhole":
					<-ctx.Done()
					return ctx.Err()
				default:
					return nil
				}
			},
		})
		defer pool.Close()

		// Open streams on all three nodes (keep "healthy" active across ProbeAll).
		cHealthy, err := pool.DialNode(context.Background(), "healthy", "7318")
		if err != nil {
			t.Fatalf("DialNode healthy: %v", err)
		}
		defer cHealthy.Close()

		cErr, err := pool.DialNode(context.Background(), "errnode", "7318")
		if err != nil {
			t.Fatalf("DialNode errnode: %v", err)
		}
		_ = cErr.Close()

		cBlack, err := pool.DialNode(context.Background(), "blackhole", "7318")
		if err != nil {
			t.Fatalf("DialNode blackhole: %v", err)
		}
		_ = cBlack.Close()

		start := time.Now()
		pool.ProbeAll(2 * time.Second)
		elapsed := time.Since(start)
		if elapsed != 2*time.Second {
			t.Fatalf("ProbeAll elapsed = %v, want 2s (concurrent timeout)", elapsed)
		}

		mu.Lock()
		relHealthy := releases["healthy"]
		relErr := releases["errnode"]
		relBlack := releases["blackhole"]
		mu.Unlock()
		if relHealthy != 0 {
			t.Fatalf("healthy client was dropped: releases=%d", relHealthy)
		}
		if relErr != 1 {
			t.Fatalf("errnode client releases = %d, want 1", relErr)
		}
		if relBlack != 1 {
			t.Fatalf("blackhole client releases = %d, want 1", relBlack)
		}

		// Healthy node reuses existing pooled client; dead nodes dial fresh.
		cHealthy2, err := pool.DialNode(context.Background(), "healthy", "7318")
		if err != nil {
			t.Fatalf("DialNode healthy #2: %v", err)
		}
		_ = cHealthy2.Close()

		cErr2, err := pool.DialNode(context.Background(), "errnode", "7318")
		if err != nil {
			t.Fatalf("DialNode errnode #2: %v", err)
		}
		_ = cErr2.Close()

		cBlack2, err := pool.DialNode(context.Background(), "blackhole", "7318")
		if err != nil {
			t.Fatalf("DialNode blackhole #2: %v", err)
		}
		_ = cBlack2.Close()

		mu.Lock()
		dHealthy := dials["healthy"]
		dErr := dials["errnode"]
		dBlack := dials["blackhole"]
		mu.Unlock()
		if dHealthy != 1 || dErr != 2 || dBlack != 2 {
			t.Fatalf("dials = (healthy=%d, errnode=%d, blackhole=%d), want (1, 2, 2)", dHealthy, dErr, dBlack)
		}

		pool.Close()
		synctest.Wait()
	})
}

func TestNodePoolProbeAllUnblocksOnResetSynctest(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		probeEntered := make(chan struct{})
		pool := NewNodePool(NodePoolConfig{
			AllowDynamicNodes: true,
			Dialer: funcDialer(func(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
				return newStubSSHClient(), func() {}, nil
			}),
			DialChannel: func(_ context.Context, _ *ssh.Client, _ string, _ time.Duration) (net.Conn, error) {
				return &noopConn{}, nil
			},
			SendKeepalive: func(ctx context.Context, _ *ssh.Client) error {
				close(probeEntered)
				<-ctx.Done()
				return ctx.Err()
			},
		})
		defer pool.Close()

		c, err := pool.DialNode(context.Background(), "slowbox", "7318")
		if err != nil {
			t.Fatalf("DialNode: %v", err)
		}
		_ = c.Close()

		done := make(chan struct{})
		go func() {
			pool.ProbeAll(10 * time.Second)
			close(done)
		}()
		<-probeEntered

		// Reset cancels genCtx, unblocking ProbeAll immediately.
		pool.Reset()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("ProbeAll did not unblock immediately on Reset")
		}
	})
}
