//go:build windows

package dial

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestTicketCacheSaveRetriesOverOpenReader(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "ticket.json")
	if err := os.WriteFile(path, []byte(`{"entries":{}}`), 0o600); err != nil {
		t.Fatalf("seed ticket.json: %v", err)
	}

	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open ticket.json: %v", err)
	}

	// Hold the read handle open across the first rename attempt, then release it
	// well within save's ~45ms retry window.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		time.Sleep(10 * time.Millisecond)
		_ = f.Close()
	}()
	defer func() { <-closeDone }()

	c := &ticketCache{path: path, key: "node-a"}
	want := ticketEntry{Ticket: []byte("ticket-bytes"), State: []byte("state-bytes")}
	c.save(ticketFile{Entries: map[string]ticketEntry{c.key: want}})
	<-closeDone

	got, ok := c.load().Entries[c.key]
	if !ok {
		t.Fatal("cached entry missing after retried save")
	}
	if !bytes.Equal(got.Ticket, want.Ticket) || !bytes.Equal(got.State, want.State) {
		t.Fatalf("got entry %+v, want %+v", got, want)
	}
}
