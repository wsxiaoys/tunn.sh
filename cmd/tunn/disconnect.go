package main

import (
	"context"
	"fmt"
	"io"
	"os"

	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
)

// disconnectCmd implements `tunn disconnect`: it disables the local Node
// subsystem (`prefs.node.enabled = false`) and stops it via daemon.sock. When
// no other subsystem remains active, it stops the unified daemon and uninstalls
// the single OS service; otherwise it leaves the daemon running. Idempotent.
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

	res, err := stopDaemonSubsystem(context.Background(), daemonStopOpts{
		StopOnline: func(ctx context.Context, dc *daemonClient) (subsystemSummary, error) {
			resp, err := dc.nodeStop(ctx)
			return resp.subsystemSummary, err
		},
		StopOffline: func() (subsystemSummary, error) {
			cur := p
			if hadNodePref || prefsExistsErr == nil {
				updated, err := prefs.Update(dataDir, func(pr *prefs.Prefs) error {
					pr.DaemonManaged = true
					pr.Node.Enabled = false
					return nil
				})
				if err != nil {
					return subsystemSummary{}, fmt.Errorf("prefs: %w", err)
				}
				cur = updated
			}
			return subsystemSummaryFromPrefs(cur), nil
		},
	})
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: disconnect:", err)
		return exitErr
	}

	if res.KeptAlive {
		msg := formatRemainingSubsystems(res.Summary)
		if res.DaemonLive || hadNodePref {
			fmt.Fprintf(stderr, "tunn.sh: node stopped (%s)\n", msg)
		} else {
			fmt.Fprintf(stderr, "tunn.sh: node already stopped (%s)\n", msg)
		}
		return 0
	}

	if len(res.Actions) == 0 && !res.DaemonLive && !hadNodePref {
		fmt.Fprintln(stderr, "tunn.sh: nothing installed or running; already disconnected")
		return 0
	}
	for _, a := range res.Actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	fmt.Fprintln(stderr, "tunn.sh: disconnected")
	return 0
}
