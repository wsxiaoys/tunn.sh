package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

// disconnectCmd implements `tunn disconnect`: it disables the local Node
// subsystem (`prefs.node.enabled = false`) and stops it via daemon.sock. When
// the Device subsystem is also disabled, it stops the unified daemon and
// uninstalls the single OS service; otherwise it leaves the daemon running for
// Device. Idempotent.
func disconnectCmd(args []string, stderr io.Writer) int {
	fs := newFlagSet("disconnect", usageDisconnect, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageDisconnect)
		return exitUsage
	}

	dataDir := env.DataDir()
	p, _ := prefs.Load(dataDir)
	_, prefsExistsErr := os.Stat(prefs.Path(dataDir))
	hadNodePref := p.Node.Enabled

	dc := newDaemonClient(daemonSockPath())
	deviceActive := p.Device.Enabled
	exposeActive := len(p.Expose) > 0
	daemonLive := false
	if raw, ok := dc.fetchStatus(); ok {
		daemonLive = true
		var rep statusReport
		if json.Unmarshal(raw, &rep) == nil {
			if rep.Device.Running || rep.DeviceEnabled {
				deviceActive = true
			}
			if len(rep.Expose) > 0 {
				exposeActive = true
			}
		}
		if err := dc.nodeStop(context.Background()); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: disconnect:", err)
			return exitErr
		}
	}

	// When the daemon was live, dc.nodeStop() already persisted Node.Enabled=false
	// via prefs.Update. Only persist locally on the offline fallback path.
	if !daemonLive && (hadNodePref || prefsExistsErr == nil) {
		if _, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
			cur.Node.Enabled = false
			return nil
		}); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: disconnect: prefs:", err)
			return exitErr
		}
	}

	if deviceActive || exposeActive {
		var msg string
		switch {
		case deviceActive && exposeActive:
			msg = "daemon kept running for device and expose; run `tunn down` and `tunn expose rm --all` to stop them too"
		case deviceActive:
			msg = "daemon kept running for device; run `tunn down` to stop device too"
		default:
			msg = "daemon kept running for expose; run `tunn expose rm --all` to stop expose too"
		}
		if daemonLive || hadNodePref {
			fmt.Fprintf(stderr, "tunn.sh: node stopped (%s)\n", msg)
		} else {
			fmt.Fprintf(stderr, "tunn.sh: node already stopped (%s)\n", msg)
		}
		return 0
	}

	if daemonLive {
		dc.shutdownAndWait(context.Background())
	}

	actions, err := node.Disconnect(statusConfig())
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: disconnect:", err)
		return exitErr
	}
	if len(actions) == 0 && !daemonLive && !hadNodePref {
		fmt.Fprintln(stderr, "tunn.sh: nothing installed or running; already disconnected")
		return 0
	}
	for _, a := range actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	fmt.Fprintln(stderr, "tunn.sh: disconnected")
	return 0
}
