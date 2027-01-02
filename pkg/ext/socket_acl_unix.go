//go:build !windows

package ext

import "os"

// SecureSocketDir restricts dir to owner-only permissions on Unix (0700).
func SecureSocketDir(dir string) error {
	return os.Chmod(dir, 0o700)
}

// SecureSocketFile restricts the Unix domain socket file to owner-only (0600).
func SecureSocketFile(path string) error {
	return os.Chmod(path, 0o600)
}
