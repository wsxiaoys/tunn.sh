package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// The daemon's state-dir file set shares one prefix — daemon.pid, daemon.log,
// daemon.json — so the runtime status file is $state/daemon.json.
func TestStatusFilePathName(t *testing.T) {
	t.Parallel()
	if got, want := statusFilePath("/state"), filepath.Join("/state", "daemon.json"); got != want {
		t.Fatalf("statusFilePath = %q, want %q", got, want)
	}
}

// A write lands on daemon.json itself, and nothing else is left in the state
// dir beside it.
func TestStatusWriterFileName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)
	w.connected(liveStatus{Node: "n"})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	sort.Strings(names)
	if len(names) != 1 || names[0] != "daemon.json" {
		t.Fatalf("state dir entries = %v, want [daemon.json]", names)
	}
	w.remove()
}

// readStatusFile decodes $state/daemon.json for assertions.
func readStatusFile(t *testing.T, dir string) liveStatus {
	t.Helper()
	b, err := os.ReadFile(statusFilePath(dir))
	if err != nil {
		t.Fatalf("read daemon.json: %v", err)
	}
	var ls liveStatus
	if err := json.Unmarshal(b, &ls); err != nil {
		t.Fatalf("daemon.json is not valid JSON: %v\n%s", err, b)
	}
	return ls
}

// connected() records a full live status and clears the reconnect error fields.
func TestStatusWriterConnected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)
	since := time.Now().Add(-2 * time.Hour)
	w.connected(liveStatus{
		Room:       "amber-fox-42",
		Node:       "macbook",
		Relay:      "tunn.sh",
		Transport:  ":22",
		NAT:        "cone",
		DirectPort: 54321,
		Candidates: 3,
		Shell:      "herdr",
		Since:      since,
		// A stale error from a previous reconnect must be cleared.
		LastError: "boom",
		RetryIn:   "8s",
	})

	ls := readStatusFile(t, dir)
	if ls.State != stateConnected {
		t.Errorf("state = %q, want %q", ls.State, stateConnected)
	}
	if ls.Room != "amber-fox-42" || ls.Node != "macbook" {
		t.Errorf("identity = %+v", ls)
	}
	if ls.Relay != "tunn.sh" || ls.Transport != ":22" {
		t.Errorf("relay = %q / %q", ls.Relay, ls.Transport)
	}
	if ls.NAT != "cone" || ls.DirectPort != 54321 || ls.Candidates != 3 {
		t.Errorf("direct = %+v", ls)
	}
	if ls.Shell != "herdr" {
		t.Errorf("shell = %q", ls.Shell)
	}
	if !ls.Since.Equal(since) {
		t.Errorf("since = %v, want %v", ls.Since, since)
	}
	if ls.LastError != "" || ls.RetryIn != "" {
		t.Errorf("reconnect error fields not cleared: %+v", ls)
	}
}

// reconnecting() records the failure and, being built from a fresh struct,
// clears the previous connection's identity and direct fields.
func TestStatusWriterReconnecting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)
	w.connected(liveStatus{Room: "r", Node: "n", Relay: "tunn.sh", Transport: ":22", NAT: "cone", DirectPort: 1})
	w.reconnecting(liveStatus{
		Relay:     "tunn.sh",
		Transport: ":443 fallback",
		LastError: "ssh: exit status 255 (connection timed out)",
		RetryIn:   "8s",
	})

	ls := readStatusFile(t, dir)
	if ls.State != stateReconnecting {
		t.Errorf("state = %q, want %q", ls.State, stateReconnecting)
	}
	if ls.Room != "" || ls.Node != "" || ls.NAT != "" || ls.DirectPort != 0 {
		t.Errorf("stale identity/direct fields survived a reconnect: %+v", ls)
	}
	if ls.LastError == "" || ls.RetryIn != "8s" {
		t.Errorf("error fields = %+v", ls)
	}
}

// updateDirect only refreshes the direct fields while a connection is recorded,
// and only when something actually changed.
func TestStatusWriterUpdateDirect(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)

	// No connection recorded yet: a STUN gather must not create a status file.
	w.updateDirect("cone", 5000, 2)
	if _, err := os.Stat(statusFilePath(dir)); !os.IsNotExist(err) {
		t.Fatalf("updateDirect wrote a status file before any connection (stat err = %v)", err)
	}

	w.connected(liveStatus{Node: "n", Relay: "tunn.sh", Transport: ":22", DirectPort: 5000, Candidates: 2})
	w.updateDirect("cone", 5000, 3)
	ls := readStatusFile(t, dir)
	if ls.NAT != "cone" || ls.DirectPort != 5000 || ls.Candidates != 3 {
		t.Errorf("direct fields not refreshed: %+v", ls)
	}

	// A reconnecting state must ignore a late direct refresh.
	w.reconnecting(liveStatus{Relay: "tunn.sh", Transport: ":22", LastError: "x", RetryIn: "1s"})
	w.updateDirect("symmetric", 9999, 9)
	ls = readStatusFile(t, dir)
	if ls.NAT != "" || ls.DirectPort != 0 || ls.Candidates != 0 {
		t.Errorf("updateDirect ran while reconnecting: %+v", ls)
	}
}

// remove() deletes the file, and readLiveStatus reports absence cleanly.
func TestStatusWriterRemove(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)
	w.connected(liveStatus{Node: "n"})
	if _, ok := readLiveStatus(dir); !ok {
		t.Fatal("readLiveStatus = not ok right after a connected write")
	}
	w.remove()
	if _, ok := readLiveStatus(dir); ok {
		t.Fatal("readLiveStatus = ok after remove()")
	}
}

func TestStatusWriterUpdateKeepAwake(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)

	// Setting keep-awake before any connection must not create daemon.json yet,
	// but must be preserved once connected() writes.
	w.updateKeepAwake("ac")
	if _, err := os.Stat(statusFilePath(dir)); !os.IsNotExist(err) {
		t.Fatalf("updateKeepAwake wrote daemon.json before any connection (stat err = %v)", err)
	}

	w.connected(liveStatus{Node: "n", Relay: "tunn.sh", Transport: ":22"})
	if ls := readStatusFile(t, dir); ls.KeepAwake != "ac" {
		t.Fatalf("connected KeepAwake = %q, want %q", ls.KeepAwake, "ac")
	}

	// Updating keep-awake while connected writes daemon.json immediately.
	w.updateKeepAwake("ac (on battery)")
	if ls := readStatusFile(t, dir); ls.KeepAwake != "ac (on battery)" {
		t.Fatalf("updated KeepAwake = %q, want %q", ls.KeepAwake, "ac (on battery)")
	}

	// Transitioning to reconnecting and back to connected preserves keep-awake.
	w.reconnecting(liveStatus{Relay: "tunn.sh", Transport: ":22", LastError: "lost", RetryIn: "1s"})
	if ls := readStatusFile(t, dir); ls.KeepAwake != "ac (on battery)" {
		t.Fatalf("reconnecting KeepAwake = %q, want %q", ls.KeepAwake, "ac (on battery)")
	}
	w.connected(liveStatus{Node: "n", Relay: "tunn.sh", Transport: ":22"})
	if ls := readStatusFile(t, dir); ls.KeepAwake != "ac (on battery)" {
		t.Fatalf("re-connected KeepAwake = %q, want %q", ls.KeepAwake, "ac (on battery)")
	}
}
