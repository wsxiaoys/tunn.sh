package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/node"
	"tunn.sh/internal/x/link"
)

const dialSessionsDirName = "sessions"

type dialSessionRecord struct {
	PID       int    `json:"pid"`
	Target    string `json:"target"`
	Port      string `json:"port,omitempty"`
	Route     string `json:"route,omitempty"` // direct-lan, direct-wan, peer-relay, relay
	Amp       bool   `json:"amp,omitempty"`
	RTTMs     int64  `json:"rtt_ms,omitempty"`
	StartedAt string `json:"started_at"`
	UpdatedAt string `json:"updated_at"`
}

func normalizeDialTarget(target string) string {
	t := strings.TrimSpace(target)
	if len(t) > 5 && strings.EqualFold(t[len(t)-5:], ".tunn") {
		t = t[:len(t)-5]
	}
	return strings.TrimSpace(t)
}

type dialSessionTracker struct {
	mu      sync.Mutex
	path    string
	rec     dialSessionRecord
	written bool
	closed  bool
}

func newDialSessionTracker(stateDir, target, port string) *dialSessionTracker {
	return newDialSessionTrackerWithPID(stateDir, os.Getpid(), target, port)
}

func newDialSessionTrackerWithPID(stateDir string, pid int, target, port string) *dialSessionTracker {
	if strings.TrimSpace(stateDir) == "" || pid <= 0 {
		return nil
	}
	norm := normalizeDialTarget(target)
	if norm == "" {
		return nil
	}
	now := time.Now().UTC().Format(time.RFC3339Nano)
	return &dialSessionTracker{
		path: filepath.Join(stateDir, dialSessionsDirName, fmt.Sprintf("%d.json", pid)),
		rec: dialSessionRecord{
			PID:       pid,
			Target:    norm,
			Port:      strings.TrimSpace(port),
			StartedAt: now,
			UpdatedAt: now,
		},
	}
}

func (t *dialSessionTracker) UpdateRoute(r link.Route) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return
	}
	t.rec.Route = strings.TrimSpace(r.Kind)
	t.rec.Amp = r.Amp
	if r.RTT > 0 {
		t.rec.RTTMs = r.RTT.Milliseconds()
	} else {
		t.rec.RTTMs = 0
	}
	t.rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	t.writeLocked()
}

func (t *dialSessionTracker) EnsureWritten() {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.written {
		return
	}
	t.rec.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	t.writeLocked()
}

func (t *dialSessionTracker) writeLocked() {
	dir := filepath.Dir(t.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return
	}
	data, err := json.Marshal(t.rec)
	if err != nil {
		return
	}
	data = append(data, '\n')
	if err := atomicfile.Write(t.path, ".session-*.tmp", data, 0o600); err != nil {
		return
	}
	t.written = true
}

func (t *dialSessionTracker) Close() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.closed = true
	p := t.path
	t.mu.Unlock()
	if p != "" {
		_ = os.Remove(p)
	}
}

// readLiveDialSessions returns active `tunn dial` sessions recorded under
// <stateDir>/sessions/*.json, pruning stale files whose PIDs are no longer
// alive. Results are sorted by StartedAt desc, then Target asc.
func readLiveDialSessions(stateDir string) []dialSessionRecord {
	return readLiveDialSessionsWithCheck(stateDir, node.PIDAlive)
}

func readLiveDialSessionsWithCheck(stateDir string, aliveFn func(int) bool) []dialSessionRecord {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	dir := filepath.Join(stateDir, dialSessionsDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var live []dialSessionRecord
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		fullPath := filepath.Join(dir, entry.Name())
		raw, err := os.ReadFile(fullPath)
		if err != nil {
			continue
		}
		var rec dialSessionRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			continue
		}
		rec.Target = normalizeDialTarget(rec.Target)
		if rec.PID <= 0 || rec.Target == "" {
			continue
		}
		if !aliveFn(rec.PID) {
			_ = os.Remove(fullPath)
			continue
		}
		live = append(live, rec)
	}
	if len(live) == 0 {
		return nil
	}
	sort.SliceStable(live, func(i, j int) bool {
		ti, ei := time.Parse(time.RFC3339Nano, live[i].StartedAt)
		tj, ej := time.Parse(time.RFC3339Nano, live[j].StartedAt)
		if ei == nil && ej == nil && !ti.Equal(tj) {
			return ti.After(tj)
		}
		if live[i].StartedAt != live[j].StartedAt {
			return live[i].StartedAt > live[j].StartedAt
		}
		li, lj := strings.ToLower(live[i].Target), strings.ToLower(live[j].Target)
		if li != lj {
			return li < lj
		}
		return live[i].PID < live[j].PID
	})
	return live
}
