//go:build windows

package node

import "context"

// procTermCwd returns empty on Windows where TIOCGPGRP / /proc/<pid>/cwd are
// unavailable.
func procTermCwd(_ context.Context, _ term) string {
	return ""
}
