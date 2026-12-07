//go:build !windows

package selfupdate

import (
	"errors"
	"syscall"
)

func isBusyRenameErr(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EBUSY) || errors.Is(err, syscall.ETXTBSY)
}
