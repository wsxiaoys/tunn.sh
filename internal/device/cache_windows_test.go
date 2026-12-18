//go:build windows

package device

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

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
	// well within Update's ~45ms retry window.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		time.Sleep(10 * time.Millisecond)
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
