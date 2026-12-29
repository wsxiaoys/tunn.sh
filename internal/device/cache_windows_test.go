//go:build windows

package device

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func openExclusiveCacheFile(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateFile(
		p,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, // exclusive lock (no sharing) -> readers hit ERROR_SHARING_VIOLATION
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

func TestFileStoreUpdateRetriesOverOpenReader(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "ticket.json")
	if err := os.WriteFile(path, []byte(`{"entries":{}}`), 0o600); err != nil {
		t.Fatalf("seed ticket.json: %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open ticket.json: %v", err)
	}

	// Hold the read handle open across the first rename attempt, then release it
	// well within Update's bounded retry window.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		time.Sleep(25 * time.Millisecond)
		_ = f.Close()
	}()
	defer func() { <-closeDone }()

	store := NewFileStore(dir)
	want := []byte(`{"entries":{"node-a":{"ticket":"dA==","state":"cw=="}}}`)
	if err := store.Update("ticket", func([]byte) ([]byte, error) {
		return want, nil
	}); err != nil {
		t.Fatalf("Update failed: %v", err)
	}
	<-closeDone

	got, err := store.Load("ticket")
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestFileStoreUpdateRetriesTransientReadLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "peers.json")
	if err := os.WriteFile(path, []byte(`{"a":"1"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	h := openExclusiveCacheFile(t, path)
	closed := make(chan struct{})
	go func() {
		defer close(closed)
		time.Sleep(35 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	defer func() { <-closed }()

	store := NewFileStore(dir)
	if err := store.Update("peers", func(cur []byte) ([]byte, error) {
		if len(cur) == 0 {
			t.Errorf("cur was empty/nil after transient read lock")
		}
		m := map[string]string{}
		if err := json.Unmarshal(cur, &m); err != nil {
			return nil, err
		}
		m["b"] = "2"
		return json.Marshal(m)
	}); err != nil {
		t.Fatalf("Update over transient read lock failed: %v", err)
	}
	<-closed

	raw, err := store.Load("peers")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	var got map[string]string
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got["a"] != "1" || got["b"] != "2" {
		t.Fatalf("got %v, want a=1 and b=2", got)
	}
}

func TestFileStoreUpdateNeverWipesOnPersistentReadLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "peers.json")
	orig := []byte(`{"keep":"precious"}`)
	if err := os.WriteFile(path, orig, 0o600); err != nil {
		t.Fatal(err)
	}

	h := openExclusiveCacheFile(t, path)
	store := NewFileStore(dir)
	fnCalled := false
	err := store.Update("peers", func(cur []byte) ([]byte, error) {
		fnCalled = true
		return []byte(`{"wiped":true}`), nil
	})
	_ = windows.CloseHandle(h)

	if err == nil {
		t.Fatal("Update succeeded despite persistent exclusive lock, want error")
	}
	if fnCalled {
		t.Fatal("Update invoked fn (risking cache wipe) when ReadFile failed with sharing violation")
	}
	got, err := store.Load("peers")
	if err != nil {
		t.Fatalf("Load after release: %v", err)
	}
	if !bytes.Equal(got, orig) {
		t.Fatalf("cached data altered: got %q, want %q", got, orig)
	}
}
