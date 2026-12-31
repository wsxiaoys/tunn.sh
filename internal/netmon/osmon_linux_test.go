//go:build linux

package netmon

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestLinuxOSMonitorOpenCloseIdempotent(t *testing.T) {
	t.Parallel()

	mon, err := newOSMonitor()
	if err != nil {
		t.Skipf("AF_NETLINK unavailable in environment: %v", err)
	}
	if mon.Events() == nil {
		t.Fatal("Events() returned nil channel")
	}
	if err := mon.Close(); err != nil {
		t.Fatalf("first Close() failed: %v", err)
	}
	if err := mon.Close(); err != nil {
		t.Fatalf("second Close() failed: %v", err)
	}
}

func TestLinuxOSMonitorStickyPOLLERRRealSocket(t *testing.T) {
	t.Parallel()

	// Pick an unused loopback UDP port by binding and immediately closing a probe socket.
	probe, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Skipf("AF_INET UDP socket unavailable: %v", err)
	}
	if err := unix.Bind(probe, &unix.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		_ = unix.Close(probe)
		t.Skipf("loopback UDP bind unavailable: %v", err)
	}
	sa, err := unix.Getsockname(probe)
	_ = unix.Close(probe)
	if err != nil {
		t.Fatalf("Getsockname: %v", err)
	}
	unusedPort := sa.(*unix.SockaddrInet4).Port

	// Enable IP_RECVERR on a nonblocking UDP socket and send to the closed port:
	// loopback ICMP Port Unreachable queues an error on sk_error_queue so poll(2)
	// returns POLLERR while read(2) returns EAGAIN without clearing the error queue.
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		t.Fatalf("unix.Socket: %v", err)
	}
	if err := unix.SetsockoptInt(fd, unix.IPPROTO_IP, unix.IP_RECVERR, 1); err != nil {
		_ = unix.Close(fd)
		t.Skipf("IP_RECVERR unavailable: %v", err)
	}
	if err := unix.Sendto(fd, []byte("x"), 0, &unix.SockaddrInet4{Port: unusedPort, Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		_ = unix.Close(fd)
		t.Fatalf("unix.Sendto: %v", err)
	}

	wakeR, wakeW := makeTestPipe(t)
	mon := newUnixOSMonitor(fd, wakeR, wakeW, 256, true, nil)
	defer func() { _ = mon.Close() }()

	// Sticky POLLERR with EAGAIN (no progress) must exit loop and close Events()
	// rather than busy-spinning, even with allowENOBUFS enabled.
	waitEventsClosed(t, mon.Events())
}
