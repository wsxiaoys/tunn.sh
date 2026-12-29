//go:build windows

package main

import (
	"bytes"
	"net"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestListenPanelIPv6CompanionWindowsErrors(t *testing.T) {
	t.Parallel()

	for _, err := range []error{windows.WSAEAFNOSUPPORT, windows.WSAEPROTONOSUPPORT, windows.WSAEADDRNOTAVAIL} {
		var buf bytes.Buffer
		ln := listenPanelIPv6Companion(func(string, string) (net.Listener, error) {
			return nil, &net.OpError{Op: "listen", Net: "tcp6", Err: err}
		}, 22879, "127.0.0.1:22879", &buf)
		if ln != nil {
			_ = ln.Close()
			t.Fatalf("expected nil listener for %v", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("IPv6-disabled error %v unexpectedly logged %q", err, buf.String())
		}
	}

	var buf bytes.Buffer
	ln := listenPanelIPv6Companion(func(string, string) (net.Listener, error) {
		return nil, &net.OpError{Op: "listen", Net: "tcp6", Err: windows.WSAEADDRINUSE}
	}, 22879, "127.0.0.1:22879", &buf)
	if ln != nil {
		_ = ln.Close()
		t.Fatal("expected nil listener for WSAEADDRINUSE")
	}
	if !strings.Contains(buf.String(), "warning:") || !strings.Contains(buf.String(), "already in use") {
		t.Fatalf("WSAEADDRINUSE log = %q, want warning mentioning already in use", buf.String())
	}
}
