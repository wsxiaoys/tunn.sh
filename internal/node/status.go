package node

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

// InboundSession describes one active inbound SSH or Exit session currently
// served by this node daemon, persisted in $state/daemon.json for `tunn status`
// and the `tunn up` topology map.
type InboundSession struct {
	ID        string `json:"id"`
	Service   string `json:"service"`             // "ssh" | "exit"
	Peer      string `json:"peer"`                // node name, device name, or short fp fallback
	PeerKind  string `json:"peer_kind,omitempty"` // "node" | "device" | "unknown"
	Device    string `json:"device,omitempty"`    // populated when key is BOTH a node and a device
	FP        string `json:"fp,omitempty"`        // SHA256 fingerprint
	Route     string `json:"route,omitempty"`     // "direct-lan" | "direct-wan" | "peer-relay" | "relay"
	StartedAt string `json:"started_at"`
	UpdatedAt string `json:"updated_at"`
}

// Live-daemon connection states recorded in $state/daemon.json.
const (
	stateConnected    = "connected"
	stateReconnecting = "reconnecting"
)

// liveStatus is the daemon's live runtime state, persisted to
// $state/daemon.json so `tunn status` can report real connection state instead
// of only pid and paths. It is written by the daemon and read only when the
// daemon's flock is held (see Status), so a crashed daemon's stale file is
// never reported as a live connection.
type liveStatus struct {
	State           string           `json:"state"`
	Room            string           `json:"room,omitempty"`
	Node            string           `json:"node,omitempty"`
	Relay           string           `json:"relay,omitempty"`
	Transport       string           `json:"transport,omitempty"`
	NAT             string           `json:"nat,omitempty"`
	DirectPort      int              `json:"direct_port,omitempty"`
	Candidates      int              `json:"candidates,omitempty"`
	Shell           string           `json:"shell,omitempty"`
	Since           time.Time        `json:"since,omitempty"`
	LastError       string           `json:"last_error,omitempty"`
	RetryIn         string           `json:"retry_in,omitempty"`
	InboundSessions []InboundSession `json:"inbound_sessions,omitempty"`
}

// statusFilePath is the runtime status file the daemon writes into its state
// dir, beside daemon.pid and daemon.log.
func statusFilePath(state string) string { return filepath.Join(state, "daemon.json") }

// statusWriter owns $state/daemon.json: it serializes writers (the Run loop and
// the listener's NAT/candidate refresh goroutine), and every write is
// atomic — a temp file in the state dir renamed over daemon.json — so a reader
// never observes a half-written file. Every write is best-effort: a failure
// (e.g. a read-only state dir) is dropped, never propagated, so the status file
// can never fail or disrupt the daemon loop.
type statusWriter struct {
	dir string

	mu sync.Mutex
	st liveStatus
}

func newStatusWriter(dir string) *statusWriter { return &statusWriter{dir: dir} }

// connected records a successful handshake: it stores ls, forces State to
// "connected", and clears the reconnect-only error fields.
func (w *statusWriter) connected(ls liveStatus) {
	ls.State = stateConnected
	ls.LastError = ""
	ls.RetryIn = ""
	w.set(ls)
}

// reconnecting records a dropped/failed connection awaiting the next attempt:
// it stores ls (a fresh struct, so the previous connection's identity and
// direct fields are cleared) with State forced to "reconnecting".
func (w *statusWriter) reconnecting(ls liveStatus) {
	ls.State = stateReconnecting
	w.set(ls)
}

// updateDirect refreshes the direct-link fields (NAT class, UDP port, candidate
// count) after a STUN gather or network change. It is a no-op unless a live
// connection is recorded, because the direct fields only describe an active
// connection, and a no-op when nothing changed. Nil-safe.
func (w *statusWriter) updateDirect(nat string, port, candidates int) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.st.State != stateConnected {
		return
	}
	if w.st.NAT == nat && w.st.DirectPort == port && w.st.Candidates == candidates {
		return
	}
	w.st.NAT, w.st.DirectPort, w.st.Candidates = nat, port, candidates
	w.writeLocked()
}

// updateInboundSessions refreshes the active inbound SSH/Exit sessions list in
// $state/daemon.json. It is a no-op unless a live connection is recorded and
// a no-op when unchanged. Nil-safe.
func (w *statusWriter) updateInboundSessions(sessions []InboundSession) {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.st.State != stateConnected {
		return
	}
	if slices.Equal(w.st.InboundSessions, sessions) {
		return
	}
	if len(sessions) == 0 {
		w.st.InboundSessions = nil
	} else {
		w.st.InboundSessions = append([]InboundSession(nil), sessions...)
	}
	w.writeLocked()
}

func (w *statusWriter) set(ls liveStatus) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.st = ls
	w.writeLocked()
}

// writeLocked marshals the current state and atomically replaces daemon.json.
// Callers hold w.mu.
func (w *statusWriter) writeLocked() {
	b, err := json.Marshal(&w.st)
	if err != nil {
		return
	}
	f, err := os.CreateTemp(w.dir, "daemon.json.tmp.*")
	if err != nil {
		return
	}
	tmp := f.Name()
	if _, err := f.Write(b); err != nil {
		f.Close()
		os.Remove(tmp)
		return
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return
	}
	_ = os.Chmod(tmp, 0o644)
	if err := os.Rename(tmp, statusFilePath(w.dir)); err != nil {
		os.Remove(tmp)
	}
}

// remove deletes daemon.json, so a cleanly stopped daemon leaves no stale file
// behind. Best-effort.
func (w *statusWriter) remove() {
	if w == nil {
		return
	}
	_ = os.Remove(statusFilePath(w.dir))
}

// readLiveStatus reads and decodes $state/daemon.json. ok is false when the
// file is absent or unreadable/malformed (an older daemon or a just-started
// one), so the caller falls back to the plain running summary.
func readLiveStatus(state string) (liveStatus, bool) {
	b, err := os.ReadFile(statusFilePath(state))
	if err != nil {
		return liveStatus{}, false
	}
	var ls liveStatus
	if err := json.Unmarshal(b, &ls); err != nil {
		return liveStatus{}, false
	}
	return ls, true
}

// transportLabel names the transport a connection attempt used: the relay's
// SSH-over-HTTPS :443 fallback, or the default :22.
func transportLabel(fallback bool) string {
	if fallback {
		return ":443 fallback"
	}
	return ":22"
}
