package resume

import (
	"fmt"
	"os"
)

// probeLog is temporary instrumentation for the herdr pane-switch banner
// investigation (which side severs the session transport, and why). Remove
// before merge.
func probeLog(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "[probe] resume: "+format+"\n", args...)
}
