package mesh

import (
	"testing"

	"tunn.sh/internal/netwin"
)

// The edge's node-tunnel yamux session uses the raised stream window, matching
// the node's dial-out client, so neither side caps the tunnel at window/RTT.
func TestYamuxConfigWindow(t *testing.T) {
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
