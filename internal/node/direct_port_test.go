package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"
)

func newTestInnerServerForPort(t *testing.T) *innerServer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srv := newInnerServer(priv, "")
	srv.ctx = t.Context()
	srv.log = io.Discard
	return srv
}

func TestListenDirectFixedPort(t *testing.T) {
	srv := newTestInnerServerForPort(t)

	// Pick a currently free UDP port by binding :0 and releasing it.
	probe, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("probe udp :0: %v", err)
	}
	freePort := probe.LocalAddr().(*net.UDPAddr).Port
	_ = probe.Close()

	dl, err := listenDirectWithExit(srv, io.Discard, StunConfig{Primary: "off"}, true, freePort)
	if err != nil {
		t.Fatalf("listenDirectWithExit(port=%d): %v", freePort, err)
	}
	defer dl.Close()

	if dl.port != freePort {
		t.Fatalf("dl.port = %d, want %d", dl.port, freePort)
	}
	if got := dl.pc.LocalAddr().(*net.UDPAddr).Port; got != freePort {
		t.Fatalf("bound UDP socket port = %d, want %d", got, freePort)
	}
	for _, c := range dl.candidates() {
		if c.Type == "host" && c.Port != freePort {
			t.Errorf("host candidate port = %d, want %d (candidate %+v)", c.Port, freePort, c)
		}
	}
}

func TestListenDirectFixedPortOccupiedFails(t *testing.T) {
	srv := newTestInnerServerForPort(t)

	// Hold a UDP socket open on a known port; requesting the same fixed port
	// must fail instead of falling back to an ephemeral port.
	holder, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("holder udp :0: %v", err)
	}
	defer holder.Close()
	busyPort := holder.LocalAddr().(*net.UDPAddr).Port

	dl, err := listenDirectWithExit(srv, io.Discard, StunConfig{Primary: "off"}, true, busyPort)
	if err == nil {
		if dl != nil {
			_ = dl.Close()
		}
		t.Fatalf("listenDirectWithExit(occupied port=%d) succeeded, want error", busyPort)
	}
	if dl != nil {
		_ = dl.Close()
		t.Fatalf("listenDirectWithExit(occupied port=%d) returned non-nil directLink alongside error %v", busyPort, err)
	}
}

func TestListenDirectDefaultPortRandom(t *testing.T) {
	srv := newTestInnerServerForPort(t)

	dl, err := listenDirectWithExit(srv, io.Discard, StunConfig{Primary: "off"}, true, 0)
	if err != nil {
		t.Fatalf("listenDirectWithExit(port=0): %v", err)
	}
	if dl == nil {
		t.Fatal("listenDirectWithExit(port=0) returned nil")
	}
	defer dl.Close()

	if dl.port <= 0 || dl.port > 65535 {
		t.Fatalf("ephemeral dl.port = %d, want 1..65535", dl.port)
	}
}

func TestListenDirectInvalidPort(t *testing.T) {
	srv := newTestInnerServerForPort(t)
	for _, bad := range []int{-1, 65536} {
		dl, err := listenDirectWithExit(srv, io.Discard, StunConfig{Primary: "off"}, true, bad)
		if err == nil {
			if dl != nil {
				_ = dl.Close()
			}
			t.Errorf("listenDirectWithExit(port=%d) succeeded, want error", bad)
		}
		if dl != nil {
			_ = dl.Close()
			t.Errorf("listenDirectWithExit(port=%d) returned non-nil directLink", bad)
		}
	}
}

func TestRunFailsWhenFixedDirectPortOccupied(t *testing.T) {
	holder, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("holder udp :0: %v", err)
	}
	defer holder.Close()
	busyPort := holder.LocalAddr().(*net.UDPAddr).Port

	dir := t.TempDir()
	cfg := Config{
		Server:     "", // skip SSH identity check in this unit test
		CacheDir:   filepath.Join(dir, "cache"),
		StateDir:   filepath.Join(dir, "state"),
		DataDir:    filepath.Join(dir, "data"),
		DirectPort: busyPort,
		Log:        io.Discard,
		hooks: &nodeHooks{
			connectOnce: func(context.Context, Config, *innerServer, *directLink, *bool, bool) error {
				t.Fatal("connectOnce must not be called when fixed direct port bind fails")
				return nil
			},
		},
	}

	err = Run(t.Context(), cfg)
	if err == nil {
		t.Fatalf("Run(DirectPort=%d occupied) returned nil, want error", busyPort)
	}
	var fatal *FatalError
	var running *DaemonRunningError
	if errors.As(err, &fatal) || errors.As(err, &running) {
		t.Fatalf("Run error = %T (%v), must be a normal startup error so _daemon exits non-zero", err, err)
	}
	if !strings.Contains(err.Error(), "direct listener") {
		t.Errorf("Run error = %q, want mention of direct listener", err.Error())
	}
}
