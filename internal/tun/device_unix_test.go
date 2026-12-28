//go:build linux || darwin

package tun

import (
	"errors"
	"os"
	"testing"

	"golang.org/x/sys/unix"
)

func TestOpenTUNFromFDInvalidFD(t *testing.T) {
	t.Parallel()
	for _, fd := range []int{-1, 0} {
		dev, err := OpenTUNFromFD(fd, DefaultMTU)
		if err == nil {
			_ = dev.Close()
			t.Fatalf("OpenTUNFromFD(%d) succeeded, want error", fd)
		}
	}
}

// Not parallel: asserts process-wide fd closure via F_GETFD, which races with concurrent fd allocations.
func TestOpenTUNFromFDClosesOwnedFDOnError(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	t.Cleanup(func() {
		_ = r.Close()
		_ = w.Close()
	})

	dupFD, err := unix.Dup(int(r.Fd()))
	if err != nil {
		t.Fatalf("unix.Dup: %v", err)
	}

	dev, err := OpenTUNFromFD(dupFD, DefaultMTU)
	if err == nil {
		_ = dev.Close()
		t.Fatal("OpenTUNFromFD(pipe fd) succeeded, want error")
	}

	// Ownership of dupFD transferred to OpenTUNFromFD, so it must be closed on
	// error (F_GETFD returns EBADF).
	if _, fcntlErr := unix.FcntlInt(uintptr(dupFD), unix.F_GETFD, 0); !errors.Is(fcntlErr, unix.EBADF) {
		_ = unix.Close(dupFD)
		t.Fatalf("expected dupFD %d to be closed on error, F_GETFD err = %v", dupFD, fcntlErr)
	}
}
