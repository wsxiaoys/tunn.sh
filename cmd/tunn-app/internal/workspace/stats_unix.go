//go:build unix

package workspace

import (
	"os"

	"golang.org/x/sys/unix"
)

// diskPercent is used space on the filesystem holding the home directory
// (the one a web shell starts in).
func diskPercent() int {
	dir, err := os.UserHomeDir()
	if err != nil || dir == "" {
		dir = "/"
	}
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return -1
	}
	return percentUsed(st.Blocks, st.Bavail)
}
