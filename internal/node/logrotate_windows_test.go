//go:build windows

package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func setWinReadOnly(t *testing.T, path string, ro bool) {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		t.Fatalf("GetFileAttributes(%s): %v", path, err)
	}
	if ro {
		attrs |= windows.FILE_ATTRIBUTE_READONLY
	} else {
		attrs &^= windows.FILE_ATTRIBUTE_READONLY
	}
	if err := windows.SetFileAttributes(p, attrs); err != nil {
		t.Fatalf("SetFileAttributes(%s, ro=%v): %v", path, ro, err)
	}
}

// TestWindowsRotateLogIfNeededWithOpenReaders verifies that RotateLogIfNeeded
// succeeds on Windows even when Go's os.Open (such as `tunn logs -f`, which
// omits FILE_SHARE_DELETE) holds daemon.log or daemon.log.1 open.
func TestWindowsRotateLogIfNeededWithOpenReaders(t *testing.T) {
	t.Parallel()

	t.Run("reader_holds_daemon_log", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "daemon.log")
		payload := strings.Repeat("a", 200)
		if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		reader, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()

		if err := RotateLogIfNeeded(path, 100); err != nil {
			t.Fatalf("RotateLogIfNeeded while reader holds daemon.log: %v", err)
		}
		if got := readFileT(t, backupPath(path)); got != payload {
			t.Errorf("daemon.log.1 len = %d, want %d", len(got), len(payload))
		}
		if got := readFileT(t, path); got != "" {
			t.Errorf("daemon.log after copy+truncate = %q, want empty", got)
		}
	})

	t.Run("reader_holds_backup_log", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "daemon.log")
		payload := strings.Repeat("b", 200)
		if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(backupPath(path), []byte("old-backup"), 0o600); err != nil {
			t.Fatal(err)
		}
		reader, err := os.Open(backupPath(path))
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()

		if err := RotateLogIfNeeded(path, 100); err != nil {
			t.Fatalf("RotateLogIfNeeded while reader holds daemon.log.1: %v", err)
		}
		if got := readFileT(t, backupPath(path)); got != payload {
			t.Errorf("daemon.log.1 len = %d, want %d", len(got), len(payload))
		}
		if got := readFileT(t, path); got != "" {
			t.Errorf("daemon.log after copy+truncate = %q, want empty", got)
		}
	})
}

// TestWindowsRotatingLogTruncateFailureNoStorm reproduces the O(N^2) rewrite
// storm when daemon.log has FILE_ATTRIBUTE_READONLY set (so existing append
// writes and copyFile succeed, while os.Truncate fails) and verifies backoff
// prevents repeated backup rewrites and recovers once cleared.
func TestWindowsRotatingLogTruncateFailureNoStorm(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	seed := strings.Repeat("s", 1024)
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}

	cur := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	rl, err := OpenRotatingLog(path, 1024)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()
	rl.now = func() time.Time { return cur }

	setWinReadOnly(t, path, true)
	t.Cleanup(func() { setWinReadOnly(t, path, false) })

	// 1st write past cap copies to daemon.log.1, fails os.Truncate, and backs off.
	if _, err := rl.Write([]byte(strings.Repeat("1", 100))); err != nil {
		t.Fatalf("1st write: %v", err)
	}
	bakInfo1, err := os.Stat(backupPath(path))
	if err != nil {
		t.Fatalf("stat backup after 1st write: %v", err)
	}
	if rl.rotateBackoff != rotateRetryInitial {
		t.Fatalf("rotateBackoff = %v, want %v", rl.rotateBackoff, rotateRetryInitial)
	}

	// Next 40 writes within the backoff window must NOT rewrite daemon.log.1.
	for i := 0; i < 40; i++ {
		if _, err := rl.Write([]byte(strings.Repeat("x", 100))); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	bakInfo2, err := os.Stat(backupPath(path))
	if err != nil {
		t.Fatalf("stat backup after 40 writes: %v", err)
	}
	if bakInfo2.Size() != bakInfo1.Size() {
		t.Fatalf("daemon.log.1 was rewritten during backoff: size %d -> %d", bakInfo1.Size(), bakInfo2.Size())
	}

	// Clear read-only and advance past backoff: next write rotates cleanly.
	setWinReadOnly(t, path, false)
	cur = rl.nextRotateAttempt
	if _, err := rl.Write([]byte("fresh\n")); err != nil {
		t.Fatalf("write after clearing read-only: %v", err)
	}
	if got := readFileT(t, path); got != "fresh\n" {
		t.Errorf("daemon.log after recovery = %q, want %q", got, "fresh\n")
	}
	if rl.rotateBackoff != 0 {
		t.Errorf("rotateBackoff = %v after recovery, want 0", rl.rotateBackoff)
	}
}

// TestWindowsRotatingLogLockedAndReadOnlyBackup verifies:
//  1. A Win32 FILE_SHARE_READ-only lock (no FILE_SHARE_WRITE) on daemon.log.1
//     preserves the existing backup intact, engages retry backoff, leaves no
//     temp files behind, and recovers cleanly once the lock is released.
//  2. FILE_ATTRIBUTE_READONLY on daemon.log.1 is cleared automatically so
//     rotation still succeeds.
func TestWindowsRotatingLogLockedAndReadOnlyBackup(t *testing.T) {
	t.Parallel()

	t.Run("exclusive_write_lock_preserves_backup_and_backs_off", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		path := filepath.Join(dir, "daemon.log")
		bak := backupPath(path)
		if err := os.WriteFile(path, []byte(strings.Repeat("m", 120)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bak, []byte("prior-backup-intact"), 0o600); err != nil {
			t.Fatal(err)
		}

		// Hold FILE_SHARE_READ only (blocks both MoveFileExW and O_WRONLY).
		bakPtr, err := windows.UTF16PtrFromString(bak)
		if err != nil {
			t.Fatal(err)
		}
		lockH, err := windows.CreateFile(
			bakPtr,
			windows.GENERIC_READ,
			windows.FILE_SHARE_READ,
			nil,
			windows.OPEN_EXISTING,
			windows.FILE_ATTRIBUTE_NORMAL,
			0,
		)
		if err != nil {
			t.Fatalf("CreateFile lock: %v", err)
		}
		closedLock := false
		t.Cleanup(func() {
			if !closedLock {
				_ = windows.CloseHandle(lockH)
			}
		})

		cur := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		rl, err := OpenRotatingLog(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		defer rl.Close()
		rl.now = func() time.Time { return cur }

		for i := 0; i < 30; i++ {
			if _, err := rl.Write([]byte("line\n")); err != nil {
				t.Fatalf("write %d under locked backup: %v", i, err)
			}
		}
		if rl.rotateBackoff != rotateRetryInitial {
			t.Fatalf("rotateBackoff = %v, want %v (single attempt during cooldown)", rl.rotateBackoff, rotateRetryInitial)
		}
		if got := readFileT(t, bak); got != "prior-backup-intact" {
			t.Fatalf("locked backup was corrupted/truncated: got %q", got)
		}

		// No stray temp files left behind.
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.Contains(e.Name(), ".tmp.") {
				t.Errorf("stray temp file left behind: %s", e.Name())
			}
		}

		// Release lock, advance past backoff, and verify rotation recovers.
		_ = windows.CloseHandle(lockH)
		closedLock = true
		cur = rl.nextRotateAttempt
		if _, err := rl.Write([]byte("after-unlock\n")); err != nil {
			t.Fatalf("write after unlock: %v", err)
		}
		if got := readFileT(t, path); got != "after-unlock\n" {
			t.Errorf("daemon.log after unlock = %q, want %q", got, "after-unlock\n")
		}
		if !strings.HasPrefix(readFileT(t, bak), strings.Repeat("m", 120)) {
			t.Errorf("daemon.log.1 after unlock missing prior main contents")
		}
	})

	t.Run("readonly_backup_is_replaced", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "daemon.log")
		bak := backupPath(path)
		if err := os.WriteFile(path, []byte(strings.Repeat("r", 120)), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bak, []byte("stale-ro"), 0o600); err != nil {
			t.Fatal(err)
		}
		setWinReadOnly(t, bak, true)

		rl, err := OpenRotatingLog(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		defer rl.Close()

		if _, err := rl.Write([]byte("fresh\n")); err != nil {
			t.Fatalf("write with read-only backup: %v", err)
		}
		if got := readFileT(t, path); got != "fresh\n" {
			t.Errorf("daemon.log = %q, want %q", got, "fresh\n")
		}
		if got := readFileT(t, bak); got != strings.Repeat("r", 120) {
			t.Errorf("daemon.log.1 = %q, want rotated 120B contents", got)
		}
	})
}
