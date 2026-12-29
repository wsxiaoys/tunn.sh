package server

import (
	"net"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/alicebob/miniredis/v2"
	gossh "golang.org/x/crypto/ssh"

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
