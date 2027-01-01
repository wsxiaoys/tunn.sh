//go:build !windows

package node

import "os"

func replaceBackupFile(tmpPath, dst string) error {
	return os.Rename(tmpPath, dst)
}

func rotateLogFile(src, dst string) error {
	return os.Rename(src, dst)
}
