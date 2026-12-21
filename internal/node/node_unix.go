//go:build unix

package node

import "syscall"

func defaultExecSelf(argv0 string, argv []string, envv []string) error {
	return syscall.Exec(argv0, argv, envv)
}
