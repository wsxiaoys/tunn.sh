package atomicfile

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestWriteReplacesAtomically(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "config.dat")

	if err := Write(dst, "config.*.tmp", []byte("first\n"), 0o600); err != nil {
		t.Fatalf("first Write: %v", err)
	}
	got, err := os.ReadFile(dst)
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
	got, err = os.ReadFile(dst)
	if err != nil {
		t.Fatalf("ReadFile after overwrite: %v", err)
	}
	if string(got) != "second\n" {
		t.Fatalf("content after overwrite = %q, want %q", got, "second\n")
	}
}
