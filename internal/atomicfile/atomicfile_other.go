//go:build !windows

package atomicfile

import "os"

func renameFile(src, dst string, _ bool) error {
	return os.Rename(src, dst)
}

func readFile(path string) ([]byte, error) {
	return os.ReadFile(path)
}
