//go:build windows

package selfupdate

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

// TestReplaceRunningExeWindows verifies that ReplaceFile swaps a genuinely
// running Windows executable by moving the locked binary aside to a per-process
// .old.<pid> backup and installing the replacement at dst.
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

	// Start dst running a helper test that blocks until stdin closes so Windows
	// holds an active image lock on dst.
	cmd := exec.Command(dst, "-test.run=^TestReplaceRunningExeHelper$")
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
		t.Fatalf("start locked helper: %v", err)
	}
	t.Cleanup(func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	})

	ready := make([]byte, 2)
	if _, err := stdout.Read(ready); err != nil {
		t.Fatalf("helper did not signal ready: %v", err)
	}

	src := filepath.Join(dir, "tunn.dl.new.exe")
	want := []byte("replacement-binary-bytes")
	if err := os.WriteFile(src, want, 0o755); err != nil {
		t.Fatal(err)
	}

	if err := ReplaceFile(src, dst); err != nil {
		t.Fatalf("ReplaceFile over running exe: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatalf("read replaced dst: %v", err)
	}
	if string(got) != string(want) {
		t.Fatalf("dst content mismatch: got %d bytes, want %d bytes", len(got), len(want))
	}
	bak := dst + ".old." + strconv.Itoa(os.Getpid())
	if _, err := os.Stat(bak); err != nil {
		t.Fatalf("expected locked %s backup to remain while child runs: %v", bak, err)
	}
	if _, err := os.Stat(dst + ".old"); !os.IsNotExist(err) {
		t.Fatalf("unexpected fixed .old backup after replace: %v", err)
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
