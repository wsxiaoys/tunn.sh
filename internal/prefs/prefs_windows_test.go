//go:build windows

package prefs

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func openExclusivePrefsFile(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(
		p,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, // exclusive lock -> readers hit ERROR_SHARING_VIOLATION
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

func TestUpdateRetriesTransientSharingLockAndNeverQuarantinesWindows(t *testing.T) {
	dir := t.TempDir()
	seed := Prefs{SSHConfig: false, Skill: false, AutoUpdate: false, Relay: "keep.example:2222"}
	if err := Save(dir, seed); err != nil {
		t.Fatal(err)
	}

	// 1. Transient sharing lock (~35ms): Update retries via atomicfile.ReadFile
	// and succeeds without quarantining.
	h := openExclusivePrefsFile(t, Path(dir))
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		time.Sleep(35 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	defer func() { <-closed }()

	got, err := Update(dir, func(p *Prefs) error {
		p.SSH443 = true
		return nil
	})
	if err != nil {
		t.Fatalf("Update over transient sharing lock failed: %v", err)
	}
	<-closed
	if got.SSHConfig || got.Skill || got.AutoUpdate || !got.SSH443 || got.Relay != "keep.example:2222" {
		t.Fatalf("Update over transient sharing lock lost fields: %+v", got)
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "prefs.json.corrupt.*")); len(matches) != 0 {
		t.Fatalf("transient lock triggered quarantine: %v", matches)
	}

	// 2. Persistent sharing lock: Update propagates error and NEVER quarantines.
	var warnBuf strings.Builder
	origWarn := warnWriter
	warnWriter = &warnBuf
	t.Cleanup(func() { warnWriter = origWarn })

	h2 := openExclusivePrefsFile(t, Path(dir))
	_, err = Update(dir, func(p *Prefs) error {
		p.Relay = "should-not-write"
		return nil
	})
	_ = windows.CloseHandle(h2)

	if err == nil {
		t.Fatal("Update succeeded despite persistent sharing lock, want error")
	}
	if warnBuf.Len() != 0 {
		t.Fatalf("sharing error triggered quarantine warning: %q", warnBuf.String())
	}
	if matches, _ := filepath.Glob(filepath.Join(dir, "prefs.json.corrupt.*")); len(matches) != 0 {
		t.Fatalf("sharing error triggered quarantine: %v", matches)
	}
	after, err := Load(dir)
	if err != nil {
		t.Fatalf("Load after release: %v", err)
	}
	if after.Relay != "keep.example:2222" || after.SSHConfig || after.Skill || after.AutoUpdate {
		t.Fatalf("prefs corrupted or overwritten after sharing lock: %+v", after)
	}
}
