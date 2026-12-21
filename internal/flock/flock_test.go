package flock

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTryLockExclusionAndRelease(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "test.lock")

	g1, err := TryLock(path, 0o644)
	if err != nil {
		t.Fatalf("first TryLock: %v", err)
	}
	if g1.File() == nil {
		t.Fatal("File() returned nil while held")
	}

	if g2, err := TryLock(path, 0o644); !errors.Is(err, ErrWouldBlock) {
		if g2 != nil {
			_ = g2.Release()
		}
		t.Fatalf("second TryLock err = %v, want ErrWouldBlock", err)
	}

	if err := g1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if g1.File() != nil {
		t.Error("File() non-nil after Release")
	}
	// Double release and nil release must be safe no-ops.
	if err := g1.Release(); err != nil {
		t.Fatalf("second Release: %v", err)
	}
	var nilGuard *Guard
	if err := nilGuard.Release(); err != nil {
		t.Fatalf("nil Release: %v", err)
	}

	g3, err := TryLock(path, 0o644)
	if err != nil {
		t.Fatalf("TryLock after Release: %v", err)
	}
	if err := g3.Release(); err != nil {
		t.Fatalf("Release g3: %v", err)
	}
}

func TestLockBlocksUntilReleased(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "blocking.lock")

	g1, err := Lock(path, 0o600)
	if err != nil {
		t.Fatalf("first Lock: %v", err)
	}

	acquired := make(chan error, 1)
	go func() {
		g2, err := Lock(path, 0o600)
		if err == nil {
			_ = g2.Release()
		}
		acquired <- err
	}()

	select {
	case err := <-acquired:
		t.Fatalf("blocking Lock returned while first lock was held: %v", err)
	case <-time.After(40 * time.Millisecond):
	}

	if err := g1.Release(); err != nil {
		t.Fatalf("Release: %v", err)
	}

	select {
	case err := <-acquired:
		if err != nil {
			t.Fatalf("second Lock after release: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second Lock did not acquire after Release")
	}
}

func TestTryLockFileProbe(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "probe.pid")

	g, err := TryLock(path, 0o644)
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		_ = g.Release()
		t.Fatalf("Open: %v", err)
	}
	defer f.Close()

	if err := TryLockFile(f); !errors.Is(err, ErrWouldBlock) {
		t.Fatalf("TryLockFile while held = %v, want ErrWouldBlock", err)
	}

	_ = g.Release()

	if err := TryLockFile(f); err != nil {
		t.Fatalf("TryLockFile after Release = %v, want nil", err)
	}
	if err := UnlockFile(f); err != nil {
		t.Fatalf("UnlockFile = %v, want nil", err)
	}
}

func TestReadFileWhileLocked(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.pid")

	g, err := TryLock(path, 0o600)
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}
	defer func() { _ = g.Release() }()

	if _, err := g.File().WriteString("12345\n"); err != nil {
		t.Fatalf("WriteString: %v", err)
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile while locked: %v", err)
	}
	if string(got) != "12345\n" {
		t.Fatalf("ReadFile = %q, want %q", string(got), "12345\n")
	}
}
