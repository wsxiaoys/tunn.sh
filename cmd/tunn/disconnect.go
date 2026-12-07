//go:build unix

package main

import (
	"fmt"
	"io"

	"tunn.sh/internal/node"
)

// disconnectCmd implements `tunn disconnect`: it stops and removes the local
// node installation (systemd unit / launchd plist / detached daemon) and prints
// what it did to stderr. It returns the exit code, so a test can drive it
// without os.Exit. It is idempotent.
func disconnectCmd(args []string, stderr io.Writer) int {
	fs := newFlagSet("disconnect", usageDisconnect, stderr)
	if code := parseFlags(fs, args); code >= 0 {
		return code
	}
	if fs.NArg() > 0 {
		fmt.Fprintln(stderr, "usage: "+usageDisconnect)
		return exitUsage
	}
	actions, err := node.Disconnect(statusConfig())
	if err != nil {
		fmt.Fprintln(stderr, "tunn.sh: disconnect:", err)
		return exitErr
	}
	if len(actions) == 0 {
		fmt.Fprintln(stderr, "tunn.sh: nothing installed or running; already disconnected")
		return 0
	}
	for _, a := range actions {
		fmt.Fprintln(stderr, "tunn.sh: "+a)
	}
	fmt.Fprintln(stderr, "tunn.sh: disconnected")
	return 0
}
