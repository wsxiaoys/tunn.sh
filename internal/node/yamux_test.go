package node

import (
	"testing"

	"tunn.sh/internal/netwin"
)

// The node's dial-out yamux session uses the raised stream window, so the
// node<->edge tunnel is not capped at window/RTT on a high-BDP link.
func TestNodeYamuxConfigWindow(t *testing.T) {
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
