package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
)

func TestNormalizeDialTarget(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"workstation-a", "workstation-a"},
		{"workstation-a.tunn", "workstation-a"},
		{"build-box.TUNN", "build-box"},
		{"  exit-box.Tunn  ", "exit-box"},
		{".tunn", ".tunn"},
		{"", ""},
	}
	for _, tc := range cases {
		if got := normalizeDialTarget(tc.in); got != tc.want {
			t.Errorf("normalizeDialTarget(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDialSessionTrackerLifecycle(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	pid := os.Getpid()

	tracker := newDialSessionTrackerWithPID(stateDir, pid, "build-box.tunn", "22")
	if tracker == nil {
		t.Fatal("expected non-nil tracker")
	}

	// EnsureWritten creates the initial record when OnRoute hasn't fired yet.
	tracker.EnsureWritten()
	sessions := readLiveDialSessions(stateDir)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 live session, got %d", len(sessions))
	}
	if sessions[0].Target != "build-box" || sessions[0].Port != "22" || sessions[0].Route != "" {
		t.Fatalf("unexpected initial session: %+v", sessions[0])
	}

	// UpdateRoute updates route, amp, and RTT.
	tracker.UpdateRoute(link.Route{
		Kind: "peer-relay",
		Amp:  true,
		RTT:  18 * time.Millisecond,
	})
	sessions = readLiveDialSessions(stateDir)
	if len(sessions) != 1 {
		t.Fatalf("expected 1 live session after route update, got %d", len(sessions))
	}
	if sessions[0].Route != "peer-relay" || !sessions[0].Amp || sessions[0].RTTMs != 18 {
		t.Fatalf("unexpected updated session: %+v", sessions[0])
	}

	// Close removes the session file.
	tracker.Close()
	if sessions := readLiveDialSessions(stateDir); len(sessions) != 0 {
		t.Fatalf("expected 0 sessions after Close, got %+v", sessions)
	}
}

func TestReadLiveDialSessionsPrunesDeadAndSorts(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	dir := filepath.Join(stateDir, dialSessionsDirName)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	writeRec := func(name string, rec dialSessionRecord) {
		t.Helper()
		b, err := json.Marshal(rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t1 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC).Format(time.RFC3339Nano)
	t2 := time.Date(2026, 4, 1, 10, 5, 0, 0, time.UTC).Format(time.RFC3339Nano)

	writeRec("101.json", dialSessionRecord{PID: 101, Target: "workstation-b.tunn", Route: "direct-wan", StartedAt: t1, UpdatedAt: t1})
	writeRec("102.json", dialSessionRecord{PID: 102, Target: "build-box", Route: "relay", StartedAt: t2, UpdatedAt: t2})
	writeRec("103.json", dialSessionRecord{PID: 103, Target: "alpha-box", Route: "direct-lan", StartedAt: t2, UpdatedAt: t2})
	writeRec("999.json", dialSessionRecord{PID: 999, Target: "dead-box", Route: "relay", StartedAt: t2, UpdatedAt: t2})

	// Non-json and malformed files should be ignored cleanly.
	if err := os.WriteFile(filepath.Join(dir, "ignore.txt"), []byte("nope"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "bad.json"), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}

	alive := map[int]bool{101: true, 102: true, 103: true}
	got := readLiveDialSessionsWithCheck(stateDir, func(pid int) bool { return alive[pid] })
	if len(got) != 3 {
		t.Fatalf("expected 3 live sessions, got %d: %+v", len(got), got)
	}
	// Sorted by StartedAt desc, then Target asc.
	if got[0].Target != "alpha-box" || got[1].Target != "build-box" || got[2].Target != "workstation-b" {
		t.Fatalf("unexpected order: %+v", got)
	}
	// Stale dead PID file must have been removed.
	if _, err := os.Stat(filepath.Join(dir, "999.json")); !os.IsNotExist(err) {
		t.Fatalf("expected 999.json to be removed, stat err = %v", err)
	}
}
