package atomicfile

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestWriteReplacesAtomically(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "config.dat")

	if err := Write(dst, "config.*.tmp", []byte("first\n"), 0o600); err != nil {
		t.Fatalf("first Write: %v", err)
	}
	got, err := ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "first\n" {
		t.Fatalf("content = %q, want %q", got, "first\n")
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(dst)
		if err != nil {
			t.Fatalf("Stat: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode = %o, want 0600", fi.Mode().Perm())
		}
	}

	if err := Write(dst, "config.*.tmp", []byte("second\n"), 0o600); err != nil {
		t.Fatalf("second Write: %v", err)
	}
	got, err = ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile after overwrite: %v", err)
	}
	if string(got) != "second\n" {
		t.Fatalf("content after overwrite = %q, want %q", got, "second\n")
	}
}

func TestWriteManagedReplacesReadOnlyFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "managed.json")
	if err := os.WriteFile(dst, []byte("old"), 0o444); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := WriteManaged(dst, "managed.*.tmp", []byte("new"), 0o600); err != nil {
		t.Fatalf("WriteManaged over 0444 file: %v", err)
	}
	got, err := ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if string(got) != "new" {
		t.Fatalf("content = %q, want %q", got, "new")
	}
}

func TestRetryWithBackoffBoundedAndFastFail(t *testing.T) {
	// Not parallel: swaps package-level clock/sleep seams.
	origSleep, origNow := sleepFn, nowFn
	t.Cleanup(func() {
		sleepFn, nowFn = origSleep, origNow
	})

	fakeNow := time.Unix(1_700_000_000, 0)
	var sleeps []time.Duration
	nowFn = func() time.Time { return fakeNow }
	sleepFn = func(d time.Duration) {
		sleeps = append(sleeps, d)
		fakeNow = fakeNow.Add(d)
	}

	errTransient := errors.New("transient")
	errPermanent := errors.New("permanent")
	isTransient := func(err error) bool { return errors.Is(err, errTransient) }

	// 1. Permanent error fails fast with 0 sleeps and 1 attempt.
	sleeps = nil
	attempts := 0
	err := retryWithBackoff(func() error {
		attempts++
		return errPermanent
	}, isTransient)
	if !errors.Is(err, errPermanent) {
		t.Fatalf("permanent err = %v, want %v", err, errPermanent)
	}
	if attempts != 1 || len(sleeps) != 0 {
		t.Fatalf("permanent error: attempts=%d sleeps=%v, want 1 attempt and 0 sleeps", attempts, sleeps)
	}

	// 2. Transient error that recovers on attempt 4 stops retrying.
	sleeps = nil
	attempts = 0
	err = retryWithBackoff(func() error {
		attempts++
		if attempts < 4 {
			return errTransient
		}
		return nil
	}, isTransient)
	if err != nil {
		t.Fatalf("recovering transient err = %v, want nil", err)
	}
	if attempts != 4 || len(sleeps) != 3 {
		t.Fatalf("recovering: attempts=%d sleeps=%v, want 4 attempts and 3 sleeps", attempts, sleeps)
	}

	// 3. Persistent transient error exhausts bounded schedule within maxRetryElapsed (<=400ms).
	sleeps = nil
	attempts = 0
	err = retryWithBackoff(func() error {
		attempts++
		return errTransient
	}, isTransient)
	if !errors.Is(err, errTransient) {
		t.Fatalf("exhausted err = %v, want %v", err, errTransient)
	}
	var total time.Duration
	for _, d := range sleeps {
		total += d
	}
	if total == 0 || total > maxRetryElapsed {
		t.Fatalf("total backoff = %v, want (0, %v] (sleeps=%v)", total, maxRetryElapsed, sleeps)
	}
	if attempts != len(retryBackoff)+1 {
		t.Fatalf("exhausted attempts = %d, want %d", attempts, len(retryBackoff)+1)
	}
}
