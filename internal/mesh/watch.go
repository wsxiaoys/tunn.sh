package mesh

import (
	"sync"
	"time"
)

// AttachSSH registers an open SSH connection of key; call the returned func
// when the connection ends. Presence only: the server ends a revoked key's
// `ssh -J` sessions itself, and its commands re-check
// access as they run.
func (m *Mesh) AttachSSH(key string) (detach func()) {
	m.mu.Lock()
	m.ssh[key]++
	m.seen[key] = time.Now()
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if m.ssh[key]--; m.ssh[key] <= 0 {
				delete(m.ssh, key)
			}
			m.seen[key] = time.Now()
			m.mu.Unlock()
		})
	}
}

// SSHSeen reports whether key has open SSH connections, and when it was last
// active (zero if never since the server started).
func (m *Mesh) SSHSeen(key string) (connected bool, last time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ssh[key] > 0, m.seen[key]
}

// Generation is incremented on every membership or presence change.
func (m *Mesh) Generation() uint64 { return m.events.generation() }

// Watch returns a channel closed at the next change. Take it before reading
// state, then wait on it: no change is missed.
func (m *Mesh) Watch() <-chan struct{} { return m.events.watch() }

// bump records a presence change and wakes watchers.
func (m *Mesh) bump() { m.events.publish() }

// changed records a change to roomID in the store, wakes watchers, and
// runs the OnRoomChanged hook.
func (m *Mesh) changed(roomID string) {
	m.events.roomChanged(roomID)
	m.notifyRoomChanged(roomID)
}

// OnRoomChanged registers fn to run after every change to a room this edge
// learns of: its own, once committed, and on Redis another edge's
// room.changed, once applied to the store cache. roomID is "" after a
// resync, when changes may have been missed: any room may have changed. fn
// runs on the notifying goroutine (the TUI's action or the event
// subscription), so it must not block for long. It is how the server
// re-checks the caller sessions it granted; the mesh knows nothing of them.
func (m *Mesh) OnRoomChanged(fn func(roomID string)) { m.roomChanged.Store(&fn) }

func (m *Mesh) notifyRoomChanged(roomID string) {
	if fn := m.roomChanged.Load(); fn != nil {
		(*fn)(roomID)
	}
}

// dropSeen forgets key's last-seen record, so a key that is removed and later
// re-added starts with no last-seen timestamp until it connects again.
func (m *Mesh) dropSeen(key string) {
	m.mu.Lock()
	delete(m.seen, key)
	m.mu.Unlock()
}
