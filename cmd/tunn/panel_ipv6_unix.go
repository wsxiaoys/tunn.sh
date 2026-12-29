//go:build unix

package main

import (
	"errors"
	"syscall"
)

func isIPv6DisabledErr(err error) bool {
	return errors.Is(err, syscall.EAFNOSUPPORT) ||
		errors.Is(err, syscall.EPROTONOSUPPORT) ||
		errors.Is(err, syscall.EADDRNOTAVAIL)
}

func isAddrInUseErr(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}
