//go:build windows

package main

import (
	"errors"

	"golang.org/x/sys/windows"
)

func isIPv6DisabledErr(err error) bool {
	return errors.Is(err, windows.WSAEAFNOSUPPORT) ||
		errors.Is(err, windows.WSAEPROTONOSUPPORT) ||
		errors.Is(err, windows.WSAEADDRNOTAVAIL)
}

func isAddrInUseErr(err error) bool {
	return errors.Is(err, windows.WSAEADDRINUSE)
}
