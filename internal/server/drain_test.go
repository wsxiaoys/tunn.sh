package server

import (
	"io"
	"net"
	"net/http"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/alicebob/miniredis/v2"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/testport"
)

// assertAddrReleased verifies that addr is no longer bound. It polls briefly on
// EADDRINUSE because parallel tests in this package spawn subprocesses
// (exec.Command): on Unix, a forked child transiently inherits O_CLOEXEC socket
// descriptors until execve completes, so a listener closed in this goroutine
// can return EADDRINUSE for a few milliseconds after Close returns.
func assertAddrReleased(t *testing.T, network, addr, label string) {
	t.Helper()
	tryBind := func() error {
		if network == "tcp" {
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return err
			}
			_ = ln.Close()
			return nil
		}
		pc, err := net.ListenPacket("udp", addr)
		if err != nil {
			return err
		}
		_ = pc.Close()
		return nil
	}
	lastErr := tryBind()
	if lastErr == nil {
		return
	}
	if !testport.IsAddrInUse(lastErr) {
		t.Fatalf("%s (%s) still bound: %v", label, addr, lastErr)
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			lastErr = tryBind()
			if lastErr == nil {
				return
			}
			if !testport.IsAddrInUse(lastErr) {
				t.Fatalf("%s (%s) still bound: %v", label, addr, lastErr)
			}
		case <-timer.C:
			if err := tryBind(); err == nil {
				return
			} else {
				lastErr = err
			}
			t.Fatalf("%s (%s) still bound: %v", label, addr, lastErr)
		}
	}
}

// TestNewRollbackOnPartialInitError verifies that if New fails after openLive
// (or after binding STUN), it rolls back the inter-edge listener, STUN socket,
// Redis mesh loops/client, and caller sweeper rather than leaking them.
func TestNewRollbackOnPartialInitError(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		withSTUN bool
		mutate   func(t *testing.T, cfg *Config)
	}{
		{
			name: "fail_before_server_struct",
			mutate: func(t *testing.T, cfg *Config) {
				cfg.ClientsDir = filepath.Join(t.TempDir(), "does-not-exist")
			},
		},
		{
			name:     "fail_after_stun_bind",
			withSTUN: true,
			mutate: func(_ *testing.T, cfg *Config) {
				cfg.HostKeyPEM = []byte("dummy")
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			var edgeAddr, stunAddr string
			var newErr error
			for range 8 {
				edgeAddr = freeEdgeAddr(t)
				cfg := Config{
					Addr:        "127.0.0.1:0",
					RedisURL:    "redis://" + mr.Addr(),
					EdgeAddr:    edgeAddr,
					HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
					Public:      "tunn.sh",
				}
				stunAddr = ""
				if tc.withSTUN {
					stunAddr = freeUDPAddr(t)
					cfg.STUNAddr = stunAddr
				}
				tc.mutate(t, &cfg)
				_, newErr = New(cfg)
				if newErr == nil {
					t.Fatalf("New(%s): err = nil, want error", tc.name)
				}
				if !testport.IsAddrInUse(newErr) {
					break
				}
			}
			if testport.IsAddrInUse(newErr) {
				t.Fatalf("New(%s) collided on bind after retries: %v", tc.name, newErr)
			}
			assertAddrReleased(t, "tcp", edgeAddr, "edgeAddr after failed New")
			if stunAddr != "" {
				assertAddrReleased(t, "udp", stunAddr, "stunAddr after failed New")
			}
			waitFor(t, "redis pubsub subscribers to drop to 0", func() bool {
				return mr.PubSubNumSub("tunn:events")["tunn:events"] == 0
			})
		})
	}
}

// TestServerShutdownStopsBackground verifies that both Drain and Close release
// listeners and stop background Redis mesh subscriptions cleanly.
func TestServerShutdownStopsBackground(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		stop func(*Server)
	}{
		{name: "Drain", stop: func(s *Server) { s.Drain() }},
		{name: "Close", stop: func(s *Server) { _ = s.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			var edgeAddr, stunAddr string
			s := testport.RetryBind(t, 8, func() (*Server, error) {
				edgeAddr, stunAddr = freeEdgeAddr(t), freeUDPAddr(t)
				return New(Config{
					Addr:        "127.0.0.1:0",
					RedisURL:    "redis://" + mr.Addr(),
					EdgeAddr:    edgeAddr,
					STUNAddr:    stunAddr,
					HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
					Public:      "tunn.sh",
				})
			})
			waitFor(t, "redis pubsub subscriber active", func() bool {
				return mr.PubSubNumSub("tunn:events")["tunn:events"] == 1
			})

			tc.stop(s)
			_ = s.Close() // second Close must be a safe no-op

			assertAddrReleased(t, "tcp", edgeAddr, "edgeAddr after "+tc.name)
			assertAddrReleased(t, "udp", stunAddr, "stunAddr after "+tc.name)
			waitFor(t, "redis pubsub subscribers to drop to 0", func() bool {
				return mr.PubSubNumSub("tunn:events")["tunn:events"] == 0
			})
		})
	}
}

// TestSSHCloseDuringAuthNoRace verifies that closing the server while an
// already-accepted SSH connection is completing authentication does not race
// between charm.land/ssh.(*Server).Shutdown's WaitGroup.Wait and
// (*Server).trackConn's WaitGroup.Add.
func TestSSHCloseDuringAuthNoRace(t *testing.T) {
	t.Parallel()
	signer, _ := mintSigner(t)

	const rounds = 20
	for range rounds {
		s := newSSHTestServer(t, Config{})

		var gateEnabled atomic.Bool
		inAuth := make(chan struct{})
		allowAuth := make(chan struct{})
		var gateOnce sync.Once

		origCfgCb := s.SSH.ServerConfigCallback
		s.SSH.ServerConfigCallback = func(ctx ssh.Context) *gossh.ServerConfig {
			cfg := origCfgCb(ctx)
			origVerify := cfg.VerifiedPublicKeyCallback
			cfg.VerifiedPublicKeyCallback = func(conn gossh.ConnMetadata, pk gossh.PublicKey, perms *gossh.Permissions, pat string) (*gossh.Permissions, error) {
				if gateEnabled.Load() {
					gateOnce.Do(func() {
						close(inAuth)
						<-allowAuth
					})
				}
				if origVerify != nil {
					return origVerify(conn, pk, perms, pat)
				}
				return perms, nil
			}
			return cfg
		}

		addr := listenSSHTest(t, s, true).Addr().String()
		c1, err := gossh.Dial("tcp", addr, sshClientConfig(signer))
		if err != nil {
			t.Fatalf("dial c1: %v", err)
		}

		gateEnabled.Store(true)
		c2Done := make(chan error, 1)
		c2Conn := make(chan *gossh.Client, 1)
		go func() {
			c, err := gossh.Dial("tcp", addr, sshClientConfig(signer))
			if c != nil {
				c2Conn <- c
			}
			c2Done <- err
		}()

		select {
		case <-inAuth:
		case err := <-c2Done:
			t.Fatalf("c2 exited before reaching auth gate: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for c2 to reach auth gate")
		}

		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			_ = s.Close()
		}()
		runtime.Gosched()
		close(allowAuth)

		<-closeDone
		select {
		case err := <-c2Done:
			if err == nil {
				_ = (<-c2Conn).Close()
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for c2 dial")
		}
		_ = c1.Close()
	}
}

// TestSSHStopAcceptingClosesListenerKeepsLiveConn verifies Drain's two-phase
// SSH teardown: stopAccepting closes the SSH listener immediately while
// keeping live SSH connections open until closeAll.
func TestSSHStopAcceptingClosesListenerKeepsLiveConn(t *testing.T) {
	t.Parallel()
	signer, _ := mintSigner(t)

	s := newSSHTestServer(t, Config{})
	ln := testport.RetryBind(t, 8, func() (net.Listener, error) {
		return net.Listen("tcp", testport.FreeTCPAddr(t))
	})
	serveLn := s.WrapSSHListener(ln)
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		_ = s.SSH.Serve(serveLn)
	}()
	addr := ln.Addr().String()

	c1 := dialSSH(t, addr, signer)
	s.stopAccepting()

	select {
	case <-serveDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for SSH Serve loop to exit after stopAccepting")
	}

	// Poll briefly: parallel exec.Command tests in this package can transiently
	// retain the O_CLOEXEC listening socket between fork() and execve(), letting
	// an immediate dial complete the TCP handshake until the child execs.
	waitFor(t, "dial after stopAccepting to be refused", func() bool {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err != nil {
			return true
		}
		_ = conn.Close()
		return false
	})
	if _, _, err := c1.SendRequest("keepalive@openssh.com", true, nil); err != nil {
		t.Fatalf("live SSH connection closed during stopAccepting: %v", err)
	}

	s.closeAll()
	waitFor(t, "live SSH connection to close after closeAll", func() bool {
		_, _, err := c1.SendRequest("keepalive@openssh.com", true, nil)
		return err != nil
	})
}

// TestDrainClosesExposeImmediately verifies that Drain closes s.Expose inside
// stopAccepting() alongside s.Web and s.InterEdge so Redis expose leases are
// deleted and expose@ tunnels disconnect immediately instead of blackholing
// behind a closed inter-edge listener for up to drainTimeout while unrelated
// SSH streams finish.
func TestDrainClosesExposeImmediately(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	sharedKeyPEM, _ := mintHostKeyPEM(t)

	startEdge := func() (*Server, string, string) {
		srv := testport.RetryBind(t, 8, func() (*Server, error) {
			return New(Config{
				HostKeyPEM:        sharedKeyPEM,
				RedisURL:          "redis://" + mr.Addr(),
				EdgeAddr:          freeEdgeAddr(t),
				WebAddr:           "127.0.0.1:0",
				Public:            "tunn.sh",
				ExposeDomain:      testExposeDomain,
				exposeGraceWindow: 20 * time.Millisecond,
			})
		})
		t.Cleanup(func() { _ = srv.Close() })
		sshAddr := listenSSHTest(t, srv, true).Addr().String()
		webLn, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen web: %v", err)
		}
		go func() { _ = srv.Web.Serve(webLn) }()
		t.Cleanup(func() {
			_ = webLn.Close()
			_ = srv.Web.Close()
		})
		return srv, sshAddr, webLn.Addr().String()
	}

	edgeA, sshAddrA, _ := startEdge()
	edgeB, sshAddrB, webAddrB := startEdge()

	devSigner, devKey := mintSigner(t)
	room := mustCreateRoom(t, edgeA, devKey)
	nodeSigner, nodeKey := mintSigner(t)
	mustAddNode(t, edgeA, room.ID, nodeKey, "gpu")

	// Connect a node over SSH to edgeA and open an active direct-tcpip stream
	// so edgeA.Drain() blocks inside its wait loop.
	nodeSSH := dialSSH(t, sshAddrA, nodeSigner)
	nodeSess, _ := connectSSHNodeTunnel(t, nodeSSH, proto.Msg{
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  []string{proto.StreamSSH},
	})
	echoNode(nodeSess)
	waitFor(t, "gpu online on edgeA", func() bool {
		return edgeA.Mesh.HeldNodes() == 1 && len(edgeA.Mesh.Online(room.ID)) == 1
	})

	callerSSH := dialSSH(t, sshAddrA, devSigner)
	streamConn := directTCPIP(t, callerSSH, "gpu")
	waitFor(t, "edgeA has active SSH stream", func() bool {
		return edgeA.Mesh.LiveStreams().Total() == 1
	})

	// Open an active expose@ tunnel on edgeA backed by a Redis lease.
	exposeA, _ := openExposeTunnel(t, sshAddrA, devSigner, "app:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "edgeA-backend")
	}))
	label := mustExposeLabel(t, edgeA, room.ID, "app")
	host := label + "." + testExposeDomain
	leaseKey := "tunn:expose:" + label
	waitForRouteActive(t, edgeA, label)
	if !mr.Exists(leaseKey) {
		t.Fatalf("expected Redis expose lease %q to exist before Drain", leaseKey)
	}
	mustExposeGet(t, webAddrB, host, "/", 200, "edgeA-backend")

	// Start Drain() on edgeA; it must stay in its wait loop for streamConn
	// while immediately releasing expose leases and closing expose@ tunnels.
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		edgeA.Drain()
	}()
	t.Cleanup(func() {
		_ = streamConn.Close()
		_ = callerSSH.Close()
		_ = nodeSSH.Close()
		<-drainDone
	})

	waitForTimeout(t, "expose Redis lease deleted on stopAccepting", 2*time.Second, func() bool {
		return !mr.Exists(leaseKey)
	})
	waitForTimeout(t, "edgeA expose routes cleared on stopAccepting", 2*time.Second, func() bool {
		return edgeA.Expose.Count() == 0
	})
	waitSSHClosed(t, exposeA, "expose@ connection closed on stopAccepting")
	mustExposeGet(t, webAddrB, host, "/", 404, "")

	select {
	case <-drainDone:
		t.Fatal("Drain() returned before active SSH stream closed")
	default:
	}

	// Verify the unrelated SSH stream is still live during Drain().
	if _, err := streamConn.Write([]byte("live\n")); err != nil {
		t.Fatalf("write active SSH stream during Drain: %v", err)
	}
	buf := make([]byte, 5)
	_ = streamConn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := io.ReadFull(streamConn, buf); err != nil || string(buf) != "live\n" {
		t.Fatalf("active SSH stream echo during Drain = (%q, %v), want live", buf, err)
	}

	// Client immediately reconnects expose@ to healthy edgeB without waiting 8s.
	openExposeTunnel(t, sshAddrB, devSigner, "app:80", "", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "edgeB-backend")
	}))
	waitForRouteActive(t, edgeB, label)
	mustExposeGet(t, webAddrB, host, "/", 200, "edgeB-backend")

	select {
	case <-drainDone:
		t.Fatal("Drain() returned while active SSH stream still open")
	default:
	}

	// Closing the unrelated SSH stream allows Drain() to finish cleanly and
	// idempotently without disturbing edgeB's newly acquired expose lease.
	_ = streamConn.Close()
	select {
	case <-drainDone:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Drain() to complete after stream closed")
	}
	_ = edgeA.Close()
	mustExposeGet(t, webAddrB, host, "/", 200, "edgeB-backend")
}
