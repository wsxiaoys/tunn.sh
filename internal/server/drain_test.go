package server

import (
	"net"
	"path/filepath"
	"testing"

	"github.com/alicebob/miniredis/v2"
)

func freeUDPAddr(t *testing.T) string {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	return pc.LocalAddr().String()
}

// TestNewRollbackOnPartialInitError verifies that if New fails after openLive
// (or after binding STUN), it rolls back the inter-edge listener, STUN socket,
// Redis mesh loops/client, and caller sweeper rather than leaking them.
func TestNewRollbackOnPartialInitError(t *testing.T) {
	t.Run("fail_before_server_struct", func(t *testing.T) {
		mr := miniredis.RunT(t)
		edgeAddr := freeEdgeAddr(t)
		// ClientsDir pointing to a nonexistent directory causes loadClientSet
		// to fail immediately after openLive has started Redis + inter-edge.
		_, err := New(Config{
			Addr:        "127.0.0.1:0",
			RedisURL:    "redis://" + mr.Addr(),
			EdgeAddr:    edgeAddr,
			ClientsDir:  filepath.Join(t.TempDir(), "does-not-exist"),
			HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
			Public:      "tunn.sh",
		})
		if err == nil {
			t.Fatal("New with missing ClientsDir: err = nil, want error")
		}
		// Inter-edge listener must be released.
		ln, err := net.Listen("tcp", edgeAddr)
		if err != nil {
			t.Fatalf("edgeAddr %s still bound after failed New: %v", edgeAddr, err)
		}
		_ = ln.Close()
		// Redis mesh subscription must be torn down.
		waitFor(t, "redis pubsub subscribers to drop to 0", func() bool {
			return mr.PubSubNumSub("tunn:events")["tunn:events"] == 0
		})
	})

	t.Run("fail_after_stun_bind", func(t *testing.T) {
		mr := miniredis.RunT(t)
		edgeAddr := freeEdgeAddr(t)
		stunAddr := freeUDPAddr(t)
		// Setting both HostKeyPath and HostKeyPEM fails after openLive,
		// caller sweeper start, and STUN socket bind.
		_, err := New(Config{
			Addr:        "127.0.0.1:0",
			RedisURL:    "redis://" + mr.Addr(),
			EdgeAddr:    edgeAddr,
			STUNAddr:    stunAddr,
			HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
			HostKeyPEM:  []byte("dummy"),
			Public:      "tunn.sh",
		})
		if err == nil {
			t.Fatal("New with both HostKeyPath and HostKeyPEM: err = nil, want error")
		}
		ln, err := net.Listen("tcp", edgeAddr)
		if err != nil {
			t.Fatalf("edgeAddr %s still bound after failed New: %v", edgeAddr, err)
		}
		_ = ln.Close()
		pc, err := net.ListenPacket("udp", stunAddr)
		if err != nil {
			t.Fatalf("stunAddr %s still bound after failed New: %v", stunAddr, err)
		}
		_ = pc.Close()
		waitFor(t, "redis pubsub subscribers to drop to 0", func() bool {
			return mr.PubSubNumSub("tunn:events")["tunn:events"] == 0
		})
	})
}

// TestServerShutdownStopsBackground verifies that both Drain and Close release
// listeners and stop background Redis mesh subscriptions cleanly.
func TestServerShutdownStopsBackground(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(*Server)
	}{
		{name: "Drain", stop: func(s *Server) { s.Drain() }},
		{name: "Close", stop: func(s *Server) { _ = s.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mr := miniredis.RunT(t)
			edgeAddr := freeEdgeAddr(t)
			stunAddr := freeUDPAddr(t)
			s, err := New(Config{
				Addr:        "127.0.0.1:0",
				RedisURL:    "redis://" + mr.Addr(),
				EdgeAddr:    edgeAddr,
				STUNAddr:    stunAddr,
				HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"),
				Public:      "tunn.sh",
			})
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			waitFor(t, "redis pubsub subscriber active", func() bool {
				return mr.PubSubNumSub("tunn:events")["tunn:events"] == 1
			})

			tc.stop(s)
			// Calling Close a second time must be a safe no-op.
			_ = s.Close()

			ln, err := net.Listen("tcp", edgeAddr)
			if err != nil {
				t.Fatalf("edgeAddr %s still bound after %s: %v", edgeAddr, tc.name, err)
			}
			_ = ln.Close()
			pc, err := net.ListenPacket("udp", stunAddr)
			if err != nil {
				t.Fatalf("stunAddr %s still bound after %s: %v", stunAddr, tc.name, err)
			}
			_ = pc.Close()
			waitFor(t, "redis pubsub subscribers to drop to 0", func() bool {
				return mr.PubSubNumSub("tunn:events")["tunn:events"] == 0
			})
		})
	}
}
