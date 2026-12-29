//go:build windows

package atomicfile

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func openExclusiveWin(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(
		p,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, // shareMode = 0 (exclusive, triggers ERROR_SHARING_VIOLATION)
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatalf("CreateFile exclusive %s: %v", path, err)
	}
	return h
}

func TestWriteRetriesTransientOpenReaderWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "state.json")
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	// os.Open on Windows opens without FILE_SHARE_DELETE, causing os.Rename
	// to fail with ERROR_ACCESS_DENIED until the handle closes.
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		time.Sleep(35 * time.Millisecond)
		_ = f.Close()
	}()
	defer func() { <-closed }()

	if err := Write(dst, "state.*.tmp", []byte("updated"), 0o600); err != nil {
		t.Fatalf("Write over transient reader failed: %v", err)
	}
	got, err := ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "updated" {
		t.Fatalf("got %q, want %q", got, "updated")
	}
}

func TestWriteBoundedWhenLockPersistsWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "locked.json")
	if err := os.WriteFile(dst, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	start := time.Now()
	err = Write(dst, "locked.*.tmp", []byte("new"), 0o600)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Write succeeded while reader held dst open without FILE_SHARE_DELETE")
	}
	if elapsed > 2*time.Second {
		t.Fatalf("Write took %v, expected bounded retry <= ~400ms", elapsed)
	}
}

func TestWriteRefusesReadOnlyFastAndWriteManagedClearsItWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dst := filepath.Join(dir, "ro.json")
	if err := os.WriteFile(dst, []byte("orig"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := windows.UTF16PtrFromString(dst)
	if err != nil {
		t.Fatal(err)
	}
	attrs, err := windows.GetFileAttributes(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetFileAttributes(p, attrs|windows.FILE_ATTRIBUTE_READONLY); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.SetFileAttributes(p, attrs&^windows.FILE_ATTRIBUTE_READONLY) })

	// Generic Write must fail fast without clearing read-only or sleeping.
	start := time.Now()
	err = Write(dst, "ro.*.tmp", []byte("should-fail"), 0o600)
	elapsed := time.Since(start)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("generic Write over read-only err = %v, want ERROR_ACCESS_DENIED", err)
	}
	if elapsed > 200*time.Millisecond {
		t.Fatalf("generic Write over read-only retried instead of failing fast (%v)", elapsed)
	}
	if got, _ := os.ReadFile(dst); string(got) != "orig" {
		t.Fatalf("generic Write modified read-only file: %q", got)
	}

	// WriteManaged clears FILE_ATTRIBUTE_READONLY on regular managed files and succeeds.
	if err := WriteManaged(dst, "ro.*.tmp", []byte("managed-ok"), 0o600); err != nil {
		t.Fatalf("WriteManaged over read-only regular file: %v", err)
	}
	if got, _ := os.ReadFile(dst); string(got) != "managed-ok" {
		t.Fatalf("after WriteManaged got %q, want %q", got, "managed-ok")
	}
}

func TestWriteManagedSkipsSymlinksAndJunctionsWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// 1. Directory junction (reparse point): WriteManaged must refuse/fail fast
	// without clearing attributes or touching the junction target.
	targetDir := filepath.Join(dir, "target-dir")
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		t.Fatal(err)
	}
	junc := filepath.Join(dir, "junc")
	if out, err := exec.Command("cmd", "/c", "mklink", "/J", junc, targetDir).CombinedOutput(); err != nil {
		t.Fatalf("mklink /J failed: %v (%s)", err, out)
	}
	start := time.Now()
	err := WriteManaged(junc, "junc.*.tmp", []byte("nope"), 0o600)
	if err == nil {
		t.Fatal("WriteManaged over directory junction succeeded, want error")
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("WriteManaged over directory junction did not fail fast")
	}

	// 2. File symlink pointing to a read-only target: WriteManaged must NEVER
	// clear FILE_ATTRIBUTE_READONLY on the target file or alter its contents.
	targetFile := filepath.Join(dir, "target.txt")
	if err := os.WriteFile(targetFile, []byte("keep-target"), 0o600); err != nil {
		t.Fatal(err)
	}
	tp, err := windows.UTF16PtrFromString(targetFile)
	if err != nil {
		t.Fatal(err)
	}
	tAttrs, err := windows.GetFileAttributes(tp)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetFileAttributes(tp, tAttrs|windows.FILE_ATTRIBUTE_READONLY); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.SetFileAttributes(tp, tAttrs&^windows.FILE_ATTRIBUTE_READONLY) })

	linkFile := filepath.Join(dir, "link.txt")
	if err := os.Symlink(targetFile, linkFile); err != nil {
		t.Skipf("os.Symlink unavailable (no Developer Mode/elevation): %v", err)
	}
	// Mark the symlink reparse point itself read-only: clearReadOnlyIfRegular
	// must skip FILE_ATTRIBUTE_REPARSE_POINT so WriteManaged refuses it fast.
	lp, err := windows.UTF16PtrFromString(linkFile)
	if err != nil {
		t.Fatal(err)
	}
	lAttrs, err := windows.GetFileAttributes(lp)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetFileAttributes(lp, lAttrs|windows.FILE_ATTRIBUTE_READONLY); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = windows.SetFileAttributes(lp, lAttrs&^windows.FILE_ATTRIBUTE_READONLY) })
	start = time.Now()
	err = WriteManaged(linkFile, "link.*.tmp", []byte("replaced"), 0o600)
	if !errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		t.Fatalf("WriteManaged over read-only symlink err = %v, want ERROR_ACCESS_DENIED", err)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("WriteManaged over read-only symlink did not fail fast")
	}

	// Verify target file is still read-only and untouched.
	afterTargetAttrs, err := windows.GetFileAttributes(tp)
	if err != nil {
		t.Fatal(err)
	}
	if afterTargetAttrs&windows.FILE_ATTRIBUTE_READONLY == 0 {
		t.Fatal("WriteManaged cleared FILE_ATTRIBUTE_READONLY on symlink target")
	}
	if got, _ := os.ReadFile(targetFile); string(got) != "keep-target" {
		t.Fatalf("symlink target modified: %q", got)
	}
}

func TestReadFileRetriesTransientSharingViolationWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "cache.json")
	if err := os.WriteFile(path, []byte(`{"ok":true}`), 0o600); err != nil {
		t.Fatal(err)
	}

	h := openExclusiveWin(t, path)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		time.Sleep(35 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	defer func() { <-closed }()

	got, err := ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile over transient exclusive lock failed: %v", err)
	}
	if string(got) != `{"ok":true}` {
		t.Fatalf("got %q, want %q", got, `{"ok":true}`)
	}

	// Non-existent file fails fast without sleeping.
	start := time.Now()
	_, err = ReadFile(filepath.Join(dir, "missing.json"))
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ReadFile missing err = %v, want ErrNotExist", err)
	}
	if time.Since(start) > 200*time.Millisecond {
		t.Fatalf("ReadFile missing did not fail fast")
	}
}
