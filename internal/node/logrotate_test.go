package node

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

// setMaxLogBytes swaps the daemon log cap for the test's lifetime, so a test
// does not have to write 5 MiB to see a rotation.
func setMaxLogBytes(t *testing.T, n int64) {
	t.Helper()
	prev := maxLogBytes
	t.Cleanup(func() { maxLogBytes = prev })
	maxLogBytes = n
}

// claimStderrAsLog makes stderrIsDaemonLog report true for stateDir, without
// dup2-ing a real file onto fd 2.
func claimStderrAsLog(t *testing.T, stateDir string) {
	t.Helper()
	prev := stderrStat
	t.Cleanup(func() { stderrStat = prev })
	stderrStat = func() (os.FileInfo, error) { return os.Stat(daemonLogPath(stateDir)) }
}

func readFileT(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return string(b)
}

// A write that would push daemon.log past the cap rotates first: the previous
// chunk lands in daemon.log.1 and the new bytes start a fresh daemon.log.
func TestRotatingLogRotatesAtCap(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.log")
	rl, err := OpenRotatingLog(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()

	a := strings.Repeat("a", 40)
	b := strings.Repeat("b", 40)
	c := strings.Repeat("c", 40)
	for _, p := range []string{a, b, c} {
		if _, err := rl.Write([]byte(p)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if got, want := readFileT(t, path), c; got != want {
		t.Errorf("daemon.log = %q, want the newest chunk %q", got, want)
	}
	if got, want := readFileT(t, backupPath(path)), a+b; got != want {
		t.Errorf("daemon.log.1 = %q, want the previous chunks %q", got, want)
	}
	// The disk footprint is bounded by two generations.
	if n := int64(len(readFileT(t, path)) + len(readFileT(t, backupPath(path)))); n > 2*100 {
		t.Errorf("log pair holds %d bytes, want at most 2*max = 200", n)
	}
}

// Only one generation is kept: a second rotation replaces daemon.log.1 rather
// than leaving daemon.log.2 behind.
func TestRotatingLogKeepsOneBackup(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.log")
	rl, err := OpenRotatingLog(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()

	chunks := []string{
		strings.Repeat("1", 40),
		strings.Repeat("2", 40),
		strings.Repeat("3", 40),
		strings.Repeat("4", 40),
		strings.Repeat("5", 40),
	}
	for _, c := range chunks {
		if _, err := rl.Write([]byte(c)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	if got, want := readFileT(t, path), chunks[4]; got != want {
		t.Errorf("daemon.log = %q, want %q", got, want)
	}
	if got, want := readFileT(t, backupPath(path)), chunks[2]+chunks[3]; got != want {
		t.Errorf("daemon.log.1 = %q, want %q", got, want)
	}
	if _, err := os.Stat(path + ".2"); !os.IsNotExist(err) {
		t.Errorf("a .2 generation must not be created (stat err = %v)", err)
	}
}

// The file the writer inherits counts toward the cap: an oversized log rotates
// on the first write, and one under the bound keeps appending.
func TestRotatingLogCountsInheritedSize(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 60)), 0o600); err != nil {
		t.Fatal(err)
	}
	rl, err := OpenRotatingLog(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()

	if _, err := rl.Write([]byte(strings.Repeat("y", 30))); err != nil {
		t.Fatal(err)
	}
	if got := len(readFileT(t, path)); got != 90 {
		t.Errorf("daemon.log holds %d bytes, want 90 (60 inherited + 30 written)", got)
	}
	if _, err := os.Stat(backupPath(path)); !os.IsNotExist(err) {
		t.Errorf("no rotation was due (stat err = %v)", err)
	}
	if _, err := rl.Write([]byte(strings.Repeat("z", 30))); err != nil {
		t.Fatal(err)
	}
	if got := len(readFileT(t, backupPath(path))); got != 90 {
		t.Errorf("daemon.log.1 holds %d bytes, want the 90 it rotated with", got)
	}
	if got := readFileT(t, path); got != strings.Repeat("z", 30) {
		t.Errorf("daemon.log = %q, want the newest chunk", got)
	}
}

// A single write larger than the cap still goes out whole — into an emptied
// file — and the next write rotates that oversized file away.
func TestRotatingLogOversizedWriteGoesOutWhole(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.log")
	rl, err := OpenRotatingLog(path, 10)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()

	big := strings.Repeat("q", 25)
	if n, err := rl.Write([]byte(big)); err != nil || n != len(big) {
		t.Fatalf("oversized write = (%d, %v), want (%d, nil)", n, err, len(big))
	}
	if got := readFileT(t, path); got != big {
		t.Errorf("daemon.log = %q, want the whole oversized write", got)
	}
	if _, err := os.Stat(backupPath(path)); !os.IsNotExist(err) {
		t.Errorf("an empty log must not rotate on its first write (stat err = %v)", err)
	}
	if _, err := rl.Write([]byte("!")); err != nil {
		t.Fatal(err)
	}
	if got := readFileT(t, backupPath(path)); got != big {
		t.Errorf("daemon.log.1 = %q, want the oversized generation", got)
	}
	if got := readFileT(t, path); got != "!" {
		t.Errorf("daemon.log = %q, want %q", got, "!")
	}
}

// Concurrent writers are serialized: every line lands intact and the pair stays
// within two generations. Run under -race.
func TestRotatingLogConcurrentWrites(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.log")
	const (
		maxBytes  = 4096
		writers   = 8
		perWriter = 200
	)
	rl, err := OpenRotatingLog(path, maxBytes)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()

	var wg sync.WaitGroup
	errs := make(chan error, writers)
	for w := 0; w < writers; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < perWriter; i++ {
				if _, err := rl.Write([]byte(fmt.Sprintf("w%d line %04d", w, i) + strings.Repeat(".", 15) + "\n")); err != nil {
					errs <- err
					return
				}
			}
		}(w)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent write: %v", err)
	}

	log, backup := readFileT(t, path), readFileT(t, backupPath(path))
	if len(log) == 0 || len(backup) == 0 {
		t.Fatalf("expected both generations to hold bytes, got %d and %d", len(log), len(backup))
	}
	if n := int64(len(log) + len(backup)); n > 2*maxBytes {
		t.Errorf("log pair holds %d bytes, want at most %d", n, 2*maxBytes)
	}
	for name, content := range map[string]string{"daemon.log": log, "daemon.log.1": backup} {
		for _, line := range strings.Split(strings.TrimSuffix(content, "\n"), "\n") {
			if !strings.HasPrefix(line, "w") || !strings.HasSuffix(line, strings.Repeat(".", 15)) {
				t.Fatalf("%s holds an interleaved line %q", name, line)
			}
		}
	}
}

// The daemon log is owner-only: it carries node names and relay addresses.
func TestRotatingLogModeIs0600(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX file permission bits are not preserved on Windows")
	}
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.log")
	rl, err := OpenRotatingLog(path, 100)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("daemon.log mode = %o, want 600", got)
	}
}

// RotateLogIfNeeded is the startup half: it moves an oversized log aside,
// replaces an older generation, and leaves a small or missing file alone.
func TestRotateLogIfNeeded(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	if err := os.WriteFile(path, []byte("small"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RotateLogIfNeeded(path, 100); err != nil {
		t.Fatalf("small file: %v", err)
	}
	if got := readFileT(t, path); got != "small" {
		t.Errorf("a file under the cap was touched: %q", got)
	}
	if _, err := os.Stat(backupPath(path)); !os.IsNotExist(err) {
		t.Errorf("a file under the cap must not rotate (stat err = %v)", err)
	}

	// An oversized file moves aside, replacing any previous generation.
	if err := os.WriteFile(path, []byte(strings.Repeat("o", 200)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(backupPath(path), []byte("stale"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RotateLogIfNeeded(path, 100); err != nil {
		t.Fatalf("oversized file: %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the oversized log is still in place (stat err = %v)", err)
	}
	if got := readFileT(t, backupPath(path)); got != strings.Repeat("o", 200) {
		t.Errorf("daemon.log.1 = %q, want the oversized generation", got)
	}

	// A missing file is not an error and creates nothing.
	missing := filepath.Join(dir, "elsewhere.log")
	if err := RotateLogIfNeeded(missing, 100); err != nil {
		t.Fatalf("missing file: %v", err)
	}
	if _, err := os.Stat(missing); !os.IsNotExist(err) {
		t.Errorf("RotateLogIfNeeded created the log (stat err = %v)", err)
	}
}

// The daemon rotates its log only when the supervisor bound stderr to it. A
// caller's own writer, a terminal and a journald socket are all left untouched.
func TestDaemonRotatingLogOnlyForStderrLog(t *testing.T) {
	dir := t.TempDir()
	claimStderrAsLog(t, dir)
	path := daemonLogPath(dir)
	if err := os.WriteFile(path, []byte("seed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	setMaxLogBytes(t, 8)

	// cfg.Log = stderr, and stderr *is* $state/daemon.log: rotate.
	rl := daemonRotatingLog(Config{StateDir: dir, Log: os.Stderr})
	if rl == nil {
		t.Fatal("stderr-logged daemon got no rotating log")
	}
	if _, err := rl.Write([]byte("0123456789\n")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(backupPath(path)); err != nil {
		t.Errorf("expected a rotation: %v", err)
	}
	if err := rl.Close(); err != nil {
		t.Errorf("close: %v", err)
	}

	// A caller's own writer is never wrapped, whatever stderr is.
	var buf bytes.Buffer
	if rl := daemonRotatingLog(Config{StateDir: dir, Log: &buf}); rl != nil {
		t.Error("a caller-supplied writer must not be replaced by the rotating log")
	}

	// stderr is not the daemon log (a terminal, a journald socket, a pipe).
	prev := stderrStat
	t.Cleanup(func() { stderrStat = prev })
	stderrStat = func() (os.FileInfo, error) { return os.Stat(backupPath(path)) }
	if rl := daemonRotatingLog(Config{StateDir: dir, Log: os.Stderr}); rl != nil {
		t.Error("a daemon whose stderr is not daemon.log must be left alone")
	}
}

// The daemon log is shared: launchd and the detached launcher hold their own
// descriptor on daemon.log (that is what they redirect stdout/stderr onto). A
// rotation must therefore empty the file in place, not replace it — a rename
// would strand those writers on the rotated copy, where nothing bounds them.
func TestRotatingLogEmptiesTheFileInPlace(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	seed := strings.Repeat("x", 40)
	if err := os.WriteFile(path, []byte(seed), 0o600); err != nil {
		t.Fatal(err)
	}
	// The inherited stdout/stderr descriptor, as the launcher leaves it.
	inherited, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer inherited.Close()
	before, err := inherited.Stat()
	if err != nil {
		t.Fatal(err)
	}

	rl, err := OpenRotatingLog(path, 50)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()
	fresh := strings.Repeat("y", 30)
	if _, err := rl.Write([]byte(fresh)); err != nil {
		t.Fatal(err)
	}

	after, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatal("rotation replaced daemon.log; a writer holding its own descriptor would be stranded on the backup")
	}
	if got := readFileT(t, backupPath(path)); got != seed {
		t.Errorf("daemon.log.1 = %q, want the pre-rotation contents", got)
	}
	if _, err := inherited.WriteString("stderr line\n"); err != nil {
		t.Fatal(err)
	}
	if got := readFileT(t, path); got != fresh+"stderr line\n" {
		t.Errorf("daemon.log = %q, want the rotated writer's and the inherited writer's bytes", got)
	}
}

// A rotation that cannot complete (here the backup path is a directory) must
// not cost the caller its log line: the daemon has to keep logging.
func TestRotatingLogRotationFailureStillWrites(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "daemon.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(backupPath(path), 0o755); err != nil {
		t.Fatal(err)
	}
	rl, err := OpenRotatingLog(path, 50)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()

	p := []byte(strings.Repeat("y", 30))
	n, err := rl.Write(p)
	if err != nil || n != len(p) {
		t.Fatalf("write = (%d, %v), want (%d, nil)", n, err, len(p))
	}
	if got := readFileT(t, path); got != strings.Repeat("x", 40)+strings.Repeat("y", 30) {
		t.Errorf("daemon.log = %q, want the file left growing with the new bytes", got)
	}
}

// maxBytes <= 0 defaults to DefaultMaxLogBytes rather than rotating on every
// write and silently discarding log history.
func TestRotatingLogNonPositiveMaxBytesDefaults(t *testing.T) {
	t.Parallel()
	for _, badMax := range []int64{0, -1, -4096} {
		t.Run(fmt.Sprintf("max=%d", badMax), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "daemon.log")
			rl, err := OpenRotatingLog(path, badMax)
			if err != nil {
				t.Fatal(err)
			}
			defer rl.Close()
			if rl.maxBytes != DefaultMaxLogBytes {
				t.Fatalf("rl.maxBytes = %d, want DefaultMaxLogBytes (%d)", rl.maxBytes, DefaultMaxLogBytes)
			}
			for _, line := range []string{"line1\n", "line2\n", "line3\n"} {
				if _, err := rl.Write([]byte(line)); err != nil {
					t.Fatalf("Write(%q): %v", line, err)
				}
			}
			if got := readFileT(t, path); got != "line1\nline2\nline3\n" {
				t.Errorf("daemon.log = %q, want all three lines preserved", got)
			}
			if _, err := os.Stat(backupPath(path)); !os.IsNotExist(err) {
				t.Errorf("unexpected rotation with default 5 MiB cap (stat err = %v)", err)
			}

			// RotateLogIfNeeded with maxBytes <= 0 must also default to DefaultMaxLogBytes.
			if err := RotateLogIfNeeded(path, badMax); err != nil {
				t.Fatalf("RotateLogIfNeeded(%d): %v", badMax, err)
			}
			if _, err := os.Stat(backupPath(path)); !os.IsNotExist(err) {
				t.Errorf("RotateLogIfNeeded(%d) rotated a 18-byte file", badMax)
			}
		})
	}
}

// Failed rotations back off exponentially (1s -> 2s -> ... -> 30s) and reset on
// success so a persistent rotation failure never triggers per-write copy/fsync
// storms, and removes temporary files left from failed copies.
func TestRotatingLogFailureBackoffAndRecovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "daemon.log")
	if err := os.WriteFile(path, []byte(strings.Repeat("x", 40)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(backupPath(path), 0o755); err != nil {
		t.Fatal(err)
	}

	cur := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	rl, err := OpenRotatingLog(path, 50)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()
	rl.now = func() time.Time { return cur }

	// First oversized write triggers a failed rotation and arms 1s backoff.
	if _, err := rl.Write([]byte(strings.Repeat("a", 20))); err != nil {
		t.Fatal(err)
	}
	if rl.rotateBackoff != rotateRetryInitial || !rl.nextRotateAttempt.Equal(cur.Add(rotateRetryInitial)) {
		t.Fatalf("after 1st failure: backoff=%v next=%v, want %v / %v",
			rl.rotateBackoff, rl.nextRotateAttempt, rotateRetryInitial, cur.Add(rotateRetryInitial))
	}

	// Writes inside the cooldown window must not advance backoff or leave temp files.
	cur = cur.Add(500 * time.Millisecond)
	for i := 0; i < 20; i++ {
		if _, err := rl.Write([]byte("b")); err != nil {
			t.Fatal(err)
		}
	}
	if rl.rotateBackoff != rotateRetryInitial {
		t.Fatalf("backoff changed during cooldown: got %v, want %v", rl.rotateBackoff, rotateRetryInitial)
	}

	// Once cooldown elapses, retry fails again and doubles backoff (1s -> 2s).
	cur = cur.Add(500 * time.Millisecond)
	if _, err := rl.Write([]byte("c")); err != nil {
		t.Fatal(err)
	}
	if rl.rotateBackoff != 2*rotateRetryInitial {
		t.Fatalf("after 2nd failure: backoff=%v, want %v", rl.rotateBackoff, 2*rotateRetryInitial)
	}

	// Verify exponential backoff caps at rotateRetryMax (30s).
	for i := 0; i < 10; i++ {
		cur = rl.nextRotateAttempt
		if _, err := rl.Write([]byte("d")); err != nil {
			t.Fatal(err)
		}
	}
	if rl.rotateBackoff != rotateRetryMax {
		t.Fatalf("capped backoff = %v, want %v", rl.rotateBackoff, rotateRetryMax)
	}

	// Remove the blocker, advance past cooldown, and verify rotation succeeds
	// and resets backoff state cleanly.
	if err := os.Remove(backupPath(path)); err != nil {
		t.Fatal(err)
	}
	cur = rl.nextRotateAttempt
	if _, err := rl.Write([]byte("recovered\n")); err != nil {
		t.Fatal(err)
	}
	if rl.rotateBackoff != 0 || !rl.nextRotateAttempt.IsZero() {
		t.Fatalf("backoff not reset after recovery: backoff=%v next=%v", rl.rotateBackoff, rl.nextRotateAttempt)
	}
	if got := readFileT(t, path); got != "recovered\n" {
		t.Errorf("daemon.log after recovery = %q, want %q", got, "recovered\n")
	}
	if got := readFileT(t, backupPath(path)); len(got) == 0 {
		t.Error("daemon.log.1 is empty after recovery")
	}

	// No stray .tmp.* files left in the state directory.
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".tmp.") {
			t.Errorf("stray temp file left behind: %s", e.Name())
		}
	}
}

// External writers appending directly to the shared daemon.log (e.g. os.Stderr,
// quic-go, panic traces) are picked up by periodic l.f.Stat() refreshes so
// daemon.log cannot grow unboundedly past maxBytes.
func TestRotatingLogDetectsExternalWriterGrowth(t *testing.T) {
	t.Parallel()

	t.Run("by_stat_interval", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "daemon.log")
		cur := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		rl, err := OpenRotatingLog(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		defer rl.Close()
		rl.now = func() time.Time { return cur }
		rl.lastStatAt = cur

		// External writer (simulating os.Stderr) appends 250 bytes directly.
		ext, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer ext.Close()
		extPayload := strings.Repeat("e", 250)
		if _, err := ext.WriteString(extPayload); err != nil {
			t.Fatal(err)
		}

		// Advance clock past statRefreshInterval: next write sees the 250B size and rotates.
		cur = cur.Add(statRefreshInterval)
		if _, err := rl.Write([]byte("after-ext\n")); err != nil {
			t.Fatal(err)
		}
		if got := readFileT(t, path); got != "after-ext\n" {
			t.Errorf("daemon.log = %q, want %q", got, "after-ext\n")
		}
		if got := readFileT(t, backupPath(path)); got != extPayload {
			t.Errorf("daemon.log.1 len = %d, want external 250B payload", len(got))
		}
	})

	t.Run("by_write_count", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "daemon.log")
		cur := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		rl, err := OpenRotatingLog(path, 100)
		if err != nil {
			t.Fatal(err)
		}
		defer rl.Close()
		rl.now = func() time.Time { return cur }
		rl.lastStatAt = cur

		ext, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer ext.Close()
		if _, err := ext.WriteString(strings.Repeat("e", 250)); err != nil {
			t.Fatal(err)
		}

		// Write statRefreshWrites+1 single-byte lines without advancing time.
		for i := 0; i <= statRefreshWrites; i++ {
			if _, err := rl.Write([]byte("x")); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(backupPath(path)); err != nil {
			t.Fatalf("expected rotation after %d writes with external growth: %v", statRefreshWrites+1, err)
		}
		if got := len(readFileT(t, path)); got > 100 {
			t.Errorf("daemon.log len = %d after write-count refresh, want <= 100", got)
		}
	})
}
