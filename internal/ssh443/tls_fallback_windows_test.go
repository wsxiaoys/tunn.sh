//go:build windows

package ssh443

import (
	"context"
	"net"
	"os"
	"syscall"
	"testing"
)

func TestShouldFallbackToClassicTLSWindowsErrors(t *testing.T) {
	t.Parallel()
	bg := context.Background()
	canceled, cancel := context.WithCancel(bg)
	cancel()

	wrapOpErr := func(errno syscall.Errno) error {
		return &net.OpError{
			Op:  "read",
			Net: "tcp",
			Err: os.NewSyscallError("wsarecv", errno),
		}
	}

	cases := []struct {
		name       string
		ctx        context.Context
		err        error
		probeState uint32
		want       bool
	}{
		{"WSAECONNRESET before server bytes", bg, syscall.WSAECONNRESET, probeStateWaiting, true},
		{"wrapped WSAECONNRESET before server bytes", bg, wrapOpErr(syscall.WSAECONNRESET), probeStateWaiting, true},
		{"WSAECONNABORTED before server bytes", bg, syscall.WSAECONNABORTED, probeStateWaiting, true},
		{"wrapped WSAECONNABORTED before server bytes", bg, wrapOpErr(syscall.WSAECONNABORTED), probeStateWaiting, true},
		{"ERROR_NETNAME_DELETED before server bytes", bg, syscall.ERROR_NETNAME_DELETED, probeStateWaiting, true},
		{"wrapped ERROR_NETNAME_DELETED before server bytes", bg, wrapOpErr(syscall.ERROR_NETNAME_DELETED), probeStateWaiting, true},
		{"WSAECONNRESET after server bytes", bg, syscall.WSAECONNRESET, probeStateServer, false},
		{"WSAECONNABORTED after server bytes", bg, syscall.WSAECONNABORTED, probeStateServer, false},
		{"ERROR_NETNAME_DELETED after server bytes", bg, syscall.ERROR_NETNAME_DELETED, probeStateServer, false},
		{"WSAECONNRESET with canceled ctx", canceled, syscall.WSAECONNRESET, probeStateWaiting, false},
	}
	for _, tc := range cases {
		if got := shouldFallbackToClassicTLS(tc.ctx, tc.err, tc.probeState); got != tc.want {
			t.Errorf("%s: shouldFallbackToClassicTLS = %v, want %v", tc.name, got, tc.want)
		}
	}
}
