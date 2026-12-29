//go:build !windows

package skill

import "os"

func isRegularDir(_ string, fi os.FileInfo) bool {
	return fi.IsDir() && fi.Mode()&os.ModeSymlink == 0
}
