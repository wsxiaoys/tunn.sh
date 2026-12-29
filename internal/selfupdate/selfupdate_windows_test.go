//go:build windows

package selfupdate

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func startLockedExeHelper(t *testing.T, exePath string) (stop func()) {
	t.Helper()
	cmd := exec.Command(exePath, "-test.run=^TestReplaceRunningExeHelper$")
	cmd.Env = append(os.Environ(), "TUNN_TEST_HOLD_EXE=1")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start locked helper %s: %v", exePath, err)
	}
	ready := make([]byte, 2)
	if _, err := io.ReadFull(stdout, ready); err != nil {
		_ = stdin.Close()
		_ = cmd.Wait()
		t.Fatalf("helper did not signal ready: %v", err)
	}
	var once sync.Once
	stop = func() {
		once.Do(func() {
			_ = stdin.Close()
			_ = cmd.Wait()
		})
	}
	t.Cleanup(stop)
	return stop
}

// TestReplaceRunningExeWindows verifies that consecutive same-PID ReplaceFile
// calls over genuinely running Windows executables succeed using unique
// .old.<pid>.<hex> backup names, and that CleanupStaleBackups reclaims
// unlocked backups while leaving in-use backups intact.
func TestReplaceRunningExeWindows(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(dir, "tunn.exe")
	if err := os.WriteFile(dst, raw, 0o755); err != nil {
		t.Fatal(err)
	}

	// 1. Start running exe #1 and replace it with another copy of the real exe.
	stop1 := startLockedExeHelper(t, dst)
	src1 := filepath.Join(dir, "tunn.dl.1.exe")
	if err := os.WriteFile(src1, raw, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceFile(src1, dst); err != nil {
		t.Fatalf("first ReplaceFile over running exe: %v", err)
	}

	pidPrefix := dst + ".old." + strconv.Itoa(os.Getpid()) + "."
	baks1, err := filepath.Glob(pidPrefix + "*")
	if err != nil {
		t.Fatal(err)
	}
	if len(baks1) != 1 {
		t.Fatalf("after 1st replace: matched backups = %v, want 1 unique .old.<pid>.<hex>", baks1)
	}
	if _, err := os.Stat(dst + ".old"); !os.IsNotExist(err) {
		t.Fatalf("unexpected fixed .old backup after replace: %v", err)
	}
	if _, err := os.Stat(dst + ".old." + strconv.Itoa(os.Getpid())); !os.IsNotExist(err) {
		t.Fatalf("unexpected bare .old.<pid> backup after replace: %v", err)
	}

	// 2. Start running exe #2 from the replaced dst and perform a SECOND
	// same-PID replacement while exe #1's backup is STILL locked!
	stop2 := startLockedExeHelper(t, dst)
	src2 := filepath.Join(dir, "tunn.dl.2.exe")
	wantFinal := []byte("replacement-binary-bytes-v3")
	if err := os.WriteFile(src2, wantFinal, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := ReplaceFile(src2, dst); err != nil {
		t.Fatalf("second same-PID ReplaceFile over running exe: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read replaced dst: %v", err)
	}
	if string(got) != string(wantFinal) {
		t.Fatalf("dst content mismatch: got %d bytes, want %d bytes", len(got), len(wantFinal))
	}

	baks2, err := filepath.Glob(pidPrefix + "*")
	if err != nil {
		t.Fatal(err)
	}
	if len(baks2) != 2 {
		t.Fatalf("after 2nd same-PID replace: matched backups = %v, want 2 distinct .old.<pid>.<hex>", baks2)
	}

	// 3. CleanupStaleBackups while both children run leaves both locked backups intact.
	CleanupStaleBackups(dir)
	if still, _ := filepath.Glob(pidPrefix + "*"); len(still) != 2 {
		t.Fatalf("CleanupStaleBackups while both running: got %v, want 2", still)
	}

	// 4. Stop child #1 only: CleanupStaleBackups reclaims child #1's unlocked
	// backup while leaving child #2's locked backup intact.
	stop1()
	CleanupStaleBackups(dir)
	remaining, err := filepath.Glob(pidPrefix + "*")
	if err != nil {
		t.Fatal(err)
	}
	if len(remaining) != 1 {
		t.Fatalf("after stopping child 1 + CleanupStaleBackups: remaining = %v, want 1", remaining)
	}
	if remaining[0] == baks1[0] {
		t.Fatalf("expected child 1 backup %s to be deleted, but it remained", baks1[0])
	}

	// 5. Stop child #2: CleanupStaleBackups reclaims the last backup cleanly.
	stop2()
	CleanupStaleBackups(dir)
	if finalBaks, _ := filepath.Glob(pidPrefix + "*"); len(finalBaks) != 0 {
		t.Fatalf("after stopping child 2 + CleanupStaleBackups: leftover = %v, want none", finalBaks)
	}
}

func TestReplaceFileConcurrentGoroutinesWindows(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "tunn.exe")
	if err := os.WriteFile(dst, []byte("initial"), 0o755); err != nil {
		t.Fatal(err)
	}

	const workers = 6
	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	start := make(chan struct{})
	for i := range workers {
		src := filepath.Join(dir, "tunn.dl."+strconv.Itoa(i)+".exe")
		body := []byte("version-" + strconv.Itoa(i))
		if err := os.WriteFile(src, body, 0o755); err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func(src string) {
			defer wg.Done()
			<-start
			if err := ReplaceFile(src, dst); err != nil {
				errCh <- err
			}
		}(src)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent ReplaceFile failed: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read final dst: %v", err)
	}
	if !strings.HasPrefix(string(got), "version-") {
		t.Fatalf("unexpected final dst content: %q", got)
	}
	if baks, _ := filepath.Glob(dst + ".old*"); len(baks) != 0 {
		t.Fatalf("leftover backups after unlocked concurrent replace: %v", baks)
	}
}

func TestReplaceRunningExeHelper(t *testing.T) {
	if os.Getenv("TUNN_TEST_HOLD_EXE") != "1" {
		return
	}
	_, _ = os.Stdout.Write([]byte("ok"))
	buf := make([]byte, 1)
	_, _ = os.Stdin.Read(buf)
}
