//go:build windows

package workspace

import (
	"os"
	"path/filepath"

	"golang.org/x/sys/windows"
)

// diskPercent is used space on the volume holding the user's home directory.
func diskPercent() int {
	dir, err := os.UserHomeDir()
	if err != nil || dir == "" {
		dir = `C:\`
	}
	return diskPercentPath(dir)
}

func diskPercentPath(dir string) int {
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	p, err := windows.UTF16PtrFromString(dir)
	if err != nil {
		return -1
	}
	var freeBytesAvail, totalBytes, totalFreeBytes uint64
	if err := windows.GetDiskFreeSpaceEx(p, &freeBytesAvail, &totalBytes, &totalFreeBytes); err != nil {
		return -1
	}
	return percentUsed(totalBytes, freeBytesAvail)
}
