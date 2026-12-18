package interedge

import (
	"testing"

	"tunn.sh/internal/netwin"
)

// The inter-edge yamux session uses the shared stream window (the precedent the
// node<->edge tunnel now matches), so a cross-region splice is not capped at
// window/RTT.
func TestInteredgeYamuxConfigWindow(t *testing.T) {
	t.Parallel()
	cfg := yamuxConfig()
	if cfg.MaxStreamWindowSize != netwin.SessionStreamWindow {
		t.Errorf("MaxStreamWindowSize = %d, want %d", cfg.MaxStreamWindowSize, netwin.SessionStreamWindow)
	}
	if cfg.KeepAliveInterval != netwin.SessionKeepAlive {
		t.Errorf("KeepAliveInterval = %s, want %s", cfg.KeepAliveInterval, netwin.SessionKeepAlive)
	}
	if !cfg.EnableKeepAlive {
		t.Error("keepalive must be enabled")
	}
}
