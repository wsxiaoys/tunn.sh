// Package yamuxcfg builds the shared hashicorp/yamux configuration from
// internal/netwin's transport flow-control constants without adding a yamux
// dependency to stdlib-only internal/netwin.
package yamuxcfg

import (
	"io"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin"
)

// Config returns the shared yamux configuration used by node<->edge and
// inter-edge tunnels: quiet logging, keepalive enabled at
// netwin.SessionKeepAlive, and stream window raised to
// netwin.SessionStreamWindow.
func Config() *yamux.Config {
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = true
	cfg.KeepAliveInterval = netwin.SessionKeepAlive
	cfg.MaxStreamWindowSize = netwin.SessionStreamWindow
	return cfg
}
