package server

import (
	"net"
	"net/http"
	"path/filepath"
	"testing"
	"time"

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

// TestDrainMarksDraining verifies that Drain sets the server's draining flag.
func TestDrainMarksDraining(t *testing.T) {
	dir := t.TempDir()
	s, err := New(Config{
		Addr:        "127.0.0.1:0",
		RoomsDir:    dir,
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		Public:      "tunn.sh",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if s.draining.Load() {
		t.Fatal("draining = true before Drain, want false")
	}
	s.Drain()
	if !s.draining.Load() {
		t.Fatal("draining = false after Drain, want true")
	}
}

// TestDrainHealthzStaysReachable verifies that the first two steps of drain
// (setting draining and calling stopAccepting) leave the HTTP listener up so a
// real GET /healthz against the same listener observes 503 rather than a
// refused connection.
func TestDrainHealthzStaysReachable(t *testing.T) {
	// Hold the listener here and hand it to the server, rather than closing a
	// probe listener and letting ListenAndServe re-bind the port: between the
	// two a concurrent test could take it.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen free port: %v", err)
	}
	webAddr := ln.Addr().String()

	dir := t.TempDir()
	s, err := New(Config{
		Addr:        "127.0.0.1:0",
		RoomsDir:    dir,
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		Public:      "tunn.sh",
		WebAddr:     webAddr,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer func() { _ = s.Close() }()

	go func() { _ = s.Web.Serve(ln) }()

	client := &http.Client{Timeout: 500 * time.Millisecond}
	healthURL := "http://" + webAddr + "/healthz"
	deadline := time.Now().Add(2 * time.Second)
	ready := false
	for time.Now().Before(deadline) {
		resp, err := client.Get(healthURL)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		t.Fatalf("GET %s never returned 200 within 2s", healthURL)
	}

	s.draining.Store(true)
	s.stopAccepting()

	resp, err := client.Get(healthURL)
	if err != nil {
		t.Fatalf("GET %s while draining failed: %v", healthURL, err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("GET %s while draining: status = %d, want %d", healthURL, resp.StatusCode, http.StatusServiceUnavailable)
	}
}
