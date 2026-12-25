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
	if p.Node.Enabled || prefsExistsErr == nil {
		p.Node.Enabled = false
		if err := prefs.Save(dataDir, p); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: disconnect: prefs:", err)
			return exitErr
		}
	}

	dc := newDaemonClient(daemonSockPath())
	deviceActive := p.Device.Enabled
	daemonLive := false
	if raw, ok := dc.fetchStatus(); ok {
		daemonLive = true
		var rep statusReport
		if json.Unmarshal(raw, &rep) == nil {
			if rep.Device.Running || rep.DeviceEnabled {
				deviceActive = true
			}
		}
		if err := dc.nodeStop(context.Background()); err != nil {
			fmt.Fprintln(stderr, "tunn.sh: disconnect:", err)
			return exitErr
		}
	}

	if deviceActive {
		if daemonLive || hadNodePref {
			fmt.Fprintln(stderr, "tunn.sh: node stopped (daemon kept running for device; run `tunn down` to stop device too)")
		} else {
			fmt.Fprintln(stderr, "tunn.sh: node already stopped (daemon running for device)")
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
