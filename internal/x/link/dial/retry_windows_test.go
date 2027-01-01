//go:build windows

package dial

import (
	"context"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

type syntheticTimeoutNetErr struct{}

func (syntheticTimeoutNetErr) Error() string   { return "caller deadline exceeded" }
func (syntheticTimeoutNetErr) Timeout() bool   { return true }
func (syntheticTimeoutNetErr) Temporary() bool { return true }

// liveWindowsConnRefused dials a freshly closed loopback TCP port to produce a
// real Winsock WSAECONNREFUSED *net.OpError.
func liveWindowsConnRefused(t *testing.T) error {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	c, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err == nil {
		_ = c.Close()
		t.Fatalf("net.DialTimeout(%s) unexpectedly succeeded", addr)
	}
	if !errors.Is(err, windows.WSAECONNREFUSED) {
		t.Fatalf("net.DialTimeout(%s) err = %v, want WSAECONNREFUSED", addr, err)
	}
	return err
}

// liveWindowsConnReset forces a loopback TCP RST via SO_LINGER=0 to produce a
// real Winsock WSAECONNRESET *net.OpError.
func liveWindowsConnReset(t *testing.T) error {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	defer ln.Close()

	accepted := make(chan net.Conn, 1)
	go func() {
		c, err := ln.Accept()
		if err == nil {
			accepted <- c
		}
	}()

	client, err := net.DialTimeout("tcp", ln.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("net.DialTimeout: %v", err)
	}
	defer client.Close()

	server := <-accepted
	if tc, ok := server.(*net.TCPConn); ok {
		_ = tc.SetLinger(0)
	}
	_ = server.Close()

	_ = client.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	_, err = client.Read(buf)
	if err == nil {
		t.Fatal("client.Read unexpectedly succeeded after peer RST")
	}
	if !errors.Is(err, windows.WSAECONNRESET) {
		t.Fatalf("client.Read after peer RST err = %v, want WSAECONNRESET", err)
	}
	return err
}

func TestWindowsTransientDialErrorWinsock(t *testing.T) {
	t.Parallel()

	liveRefused := liveWindowsConnRefused(t)
	liveReset := liveWindowsConnReset(t)

	wrapOp := func(op, syscallName string, errno syscall.Errno) error {
		return &net.OpError{
			Op:  op,
			Net: "tcp",
			Err: &os.SyscallError{Syscall: syscallName, Err: errno},
		}
	}

	transientCases := []struct {
		name string
		err  error
	}{
		{"live_WSAECONNREFUSED", liveRefused},
		{"live_WSAECONNRESET", liveReset},
		{"opErr_WSAECONNREFUSED", wrapOp("dial", "connectex", windows.WSAECONNREFUSED)},
		{"opErr_WSAECONNRESET", wrapOp("read", "wsarecv", windows.WSAECONNRESET)},
		{"opErr_WSAECONNABORTED", wrapOp("read", "wsarecv", windows.WSAECONNABORTED)},
		{"opErr_WSAETIMEDOUT", wrapOp("dial", "connectex", windows.WSAETIMEDOUT)},
		{"opErr_WSAENETUNREACH", wrapOp("dial", "connectex", windows.WSAENETUNREACH)},
		{"opErr_WSAEHOSTUNREACH", wrapOp("dial", "connectex", windows.WSAEHOSTUNREACH)},
		{"opErr_WSAENETRESET", wrapOp("read", "wsarecv", windows.WSAENETRESET)},
		{"opErr_WSAEHOSTDOWN", wrapOp("dial", "connectex", windows.WSAEHOSTDOWN)},
		{"opErr_WSAENETDOWN", wrapOp("dial", "connectex", windows.WSAENETDOWN)},
		{"opErr_WSAEADDRNOTAVAIL", wrapOp("dial", "connectex", windows.WSAEADDRNOTAVAIL)},
		{"opErr_WSAENOBUFS", wrapOp("dial", "connectex", windows.WSAENOBUFS)},
		{"opErr_ERROR_CONNECTION_ABORTED", wrapOp("read", "wsarecv", windows.ERROR_CONNECTION_ABORTED)},
		{"opErr_ERROR_SEM_TIMEOUT", wrapOp("dial", "connectex", windows.ERROR_SEM_TIMEOUT)},
	}
	for _, tc := range transientCases {
		if !transientDialError(tc.err) {
			t.Errorf("transientDialError(%s: %v) = false, want true", tc.name, tc.err)
		}
	}

	nonTransientCases := []struct {
		name string
		err  error
	}{
		{"opErr_WSAEACCES", wrapOp("dial", "connectex", windows.WSAEACCES)},
		{"opErr_WSAEINVAL", wrapOp("dial", "connectex", windows.WSAEINVAL)},
		{"opErr_WSAEADDRINUSE", wrapOp("dial", "connectex", windows.WSAEADDRINUSE)},
		{"opErr_ERROR_ACCESS_DENIED", wrapOp("dial", "connectex", windows.ERROR_ACCESS_DENIED)},
		{"opErr_ERROR_FILE_NOT_FOUND", wrapOp("dial", "connectex", windows.ERROR_FILE_NOT_FOUND)},
		{"opErr_deadline_exceeded", &net.OpError{Op: "dial", Net: "tcp", Err: context.DeadlineExceeded}},
		{"synthetic_net_timeout_only", syntheticTimeoutNetErr{}},
	}
	for _, tc := range nonTransientCases {
		if transientDialError(tc.err) {
			t.Errorf("transientDialError(%s: %v) = true, want false", tc.name, tc.err)
		}
	}
}

func TestWindowsColdStartRetriesLiveWinsockErrors(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		firstErr  error
		wantRetry bool
		wantDials int32
	}{
		{"live_WSAECONNREFUSED", liveWindowsConnRefused(t), true, 2},
		{"live_WSAECONNRESET", liveWindowsConnReset(t), true, 2},
		{"non_transient_WSAEACCES", &net.OpError{Op: "dial", Net: "tcp", Err: &os.SyscallError{Syscall: "connectex", Err: windows.WSAEACCES}}, false, 1},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := newRetryScriptTransport(
				errors.New("ssh: dial tcp: i/o timeout"),
				func(call int32) (duplex, error) {
					if call == 1 {
						return nil, tc.firstErr
					}
					return nopDuplex{}, nil
				},
			)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			conn, err := Dial(ctx, errSurfaceConfig(t, tr))
			if tc.wantRetry {
				if err != nil {
					t.Fatalf("Dial returned %v; want nil after retrying %s", err, tc.name)
				}
				_ = conn.Close()
			} else if err == nil {
				_ = conn.Close()
				t.Fatalf("Dial returned nil; want failure for non-transient %s", tc.name)
			}
			if got := tr.dials.Load(); got != tc.wantDials {
				t.Fatalf("DialRelay called %d time(s), want %d", got, tc.wantDials)
			}
		})
	}
}
