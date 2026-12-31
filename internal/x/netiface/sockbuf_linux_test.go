//go:build linux

package netiface

import (
	"net"
	"testing"

	"golang.org/x/sys/unix"
)

// A FORCE call without CAP_NET_ADMIN returns EPERM, and setSockBuf must fall
// back to the unforced option so the buffer still grows to the kernel's cap.
// When the test does run privileged the FORCE path simply succeeds; either way
// the call returns nil and the buffer is set.
func TestSetSockBufForceFallsBackToUnforced(t *testing.T) {
	t.Parallel()
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()

	var setErr error
	var got int
	if err := withUDPFD(uc, func(fd int) {
		setErr = setSockBuf(fd, unix.SO_RCVBUFFORCE, unix.SO_RCVBUF, 7<<20, true)
		if setErr == nil {
			got, _ = unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if setErr != nil {
		t.Fatalf("setSockBuf(force) = %v, want nil: an EPERM from SO_RCVBUFFORCE must fall back to SO_RCVBUF", setErr)
	}
	if got <= 0 {
		t.Errorf("SO_RCVBUF = %d after force fallback, want > 0", got)
	}
}

// The fallback is unconditional: a force option certain to fail still applies
// the unforced option, proving the fallback branch without depending on the
// test process's privileges.
func TestSetSockBufForceFallbackDeterministic(t *testing.T) {
	t.Parallel()
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()

	const bogusForceOpt = 0x7fff
	var setErr error
	var got int
	if err := withUDPFD(uc, func(fd int) {
		setErr = setSockBuf(fd, bogusForceOpt, unix.SO_RCVBUF, 1<<20, true)
		got, _ = unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_RCVBUF)
	}); err != nil {
		t.Fatal(err)
	}
	if setErr != nil {
		t.Fatalf("setSockBuf with a failing FORCE = %v, want nil via the unforced fallback", setErr)
	}
	if got <= 0 {
		t.Errorf("SO_RCVBUF = %d, want > 0", got)
	}
}

// On Linux, TuneUDPBuffers must read back SO_RCVBUF/SO_SNDBUF after setsockopt
// and return the actual kernel-granted size (raw / 2) rather than blindly
// reporting the 7 MiB target when the kernel silently clamped it to rmem_max.
func TestTuneUDPBuffersLinuxReadbackMatchesKernel(t *testing.T) {
	t.Parallel()
	uc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer uc.Close()

	rcv, snd := TuneUDPBuffers(uc)
	rawRcv, rawSnd := rawSockBufs(t, uc)
	if wantRcv := rawRcv / readbackFactor; rcv != wantRcv {
		t.Errorf("TuneUDPBuffers rcv = %d, want %d (raw SO_RCVBUF=%d / %d)", rcv, wantRcv, rawRcv, readbackFactor)
	}
	if wantSnd := rawSnd / readbackFactor; snd != wantSnd {
		t.Errorf("TuneUDPBuffers snd = %d, want %d (raw SO_SNDBUF=%d / %d)", snd, wantSnd, rawSnd, readbackFactor)
	}
}

// withUDPFD runs fn with the socket's file descriptor. The descriptor is only
// valid for the duration of the callback (RawConn.Control's contract).
func withUDPFD(uc *net.UDPConn, fn func(fd int)) error {
	rc, err := uc.SyscallConn()
	if err != nil {
		return err
	}
	return rc.Control(func(fd uintptr) { fn(int(fd)) })
}
