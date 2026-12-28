package node

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/x/link/listener"
)

func TestRunFailsWhenFixedDirectPortOccupied(t *testing.T) {
	t.Parallel()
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
			connectOnce: func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error {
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
