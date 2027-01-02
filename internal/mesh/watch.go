package mesh

import (
	"container/list"
	"sync"
	"time"
)

const defaultMaxSeen = 4096

type seenEntry struct {
	key string
	at  time.Time
}

// touchSeen records activity for key at time at, maintaining an LRU bounded by
// maxSeen (defaultMaxSeen when <= 0). Caller must hold m.mu.
func (m *Mesh) touchSeen(key string, at time.Time) {
	if m.seen == nil {
		m.seen = map[string]*list.Element{}
	}
	if m.seenLRU == nil {
		m.seenLRU = list.New()
	}
	if el, ok := m.seen[key]; ok {
		el.Value.(*seenEntry).at = at
		m.seenLRU.MoveToFront(el)
		return
	}
	el := m.seenLRU.PushFront(&seenEntry{key: key, at: at})
	m.seen[key] = el
	limit := m.maxSeen
	if limit <= 0 {
		limit = defaultMaxSeen
	}
	for len(m.seen) > limit {
		var victim *list.Element
		for e := m.seenLRU.Back(); e != nil; e = e.Prev() {
			if m.ssh[e.Value.(*seenEntry).key] == 0 {
				victim = e
				break
			}
		}
		if victim == nil {
			victim = m.seenLRU.Back()
		}
		if victim == nil {
			break
		}
		m.seenLRU.Remove(victim)
		delete(m.seen, victim.Value.(*seenEntry).key)
	}
}

// AttachSSH registers an open SSH connection of key; call the returned func
// when the connection ends. Presence only: the server ends a revoked key's
// `ssh -J` sessions itself, and its commands re-check
// access as they run.
func (m *Mesh) AttachSSH(key string) (detach func()) {
	m.mu.Lock()
	if m.ssh == nil {
		m.ssh = map[string]int{}
	}
	m.ssh[key]++
	m.touchSeen(key, time.Now())
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if m.ssh[key]--; m.ssh[key] <= 0 {
				delete(m.ssh, key)
			}
			if _, ok := m.seen[key]; ok {
				m.touchSeen(key, time.Now())
			}
			m.mu.Unlock()
		})
	}
}

// SSHSeen reports whether key has open SSH connections, and when it was last
// active (zero if never since the server started).
func (m *Mesh) SSHSeen(key string) (connected bool, last time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if el, ok := m.seen[key]; ok {
		last = el.Value.(*seenEntry).at
	}
	return m.ssh[key] > 0, last
}

// Generation is incremented on every membership or presence change.
func (m *Mesh) Generation() uint64 { return m.events.generation() }

// Watch returns a global channel closed at the next change. Prefer WatchRoom
// or WatchNode for scoped subscriptions.
func (m *Mesh) Watch() <-chan struct{} { return m.events.watch() }

// WatchRoom subscribes to change notifications for roomID matching mask.
// Subscribe before reading state so no change is missed; call Close when done.
func (m *Mesh) WatchRoom(roomID string, mask WatchMask) *Watcher {
	return m.events.watchRoom(roomID, mask)
}

// WatchNode subscribes to presence change notifications for nodeKey (and
// fleet-wide resyncs). Subscribe before reading state so no attach is missed;
// call Close when done.
func (m *Mesh) WatchNode(nodeKey string) *Watcher {
	return m.events.watchNode(nodeKey)
}

// nodeChanged records a presence or note change for nodeKey in roomID and
// wakes matching room and node watchers.
func (m *Mesh) nodeChanged(roomID, nodeKey string) { m.events.nodeChanged(roomID, nodeKey) }

// presenceChanged records a presence snapshot change in roomID and wakes room
// watchers subscribed to WatchPresence.
func (m *Mesh) presenceChanged(roomID string) { m.events.presenceChanged(roomID) }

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
// subscription), so it must not block for long. Multiple hooks may be
// registered and are invoked in registration order. It is how the server
// re-checks the caller sessions and expose routes it granted; the mesh knows
// nothing of them.
func (m *Mesh) OnRoomChanged(fn func(roomID string)) {
	if fn == nil {
		return
	}
	m.roomChangedMu.Lock()
	var next []func(roomID string)
	if cur := m.roomChanged.Load(); cur != nil {
		next = make([]func(roomID string), len(*cur)+1)
		copy(next, *cur)
		next[len(*cur)] = fn
	} else {
		next = []func(roomID string){fn}
	}
	m.roomChanged.Store(&next)
	m.roomChangedMu.Unlock()
}

func (m *Mesh) notifyRoomChanged(roomID string) {
	hooks := m.roomChanged.Load()
	if hooks == nil {
		return
	}
	for _, fn := range *hooks {
		fn(roomID)
	}
}

// OnExposeRevoke registers fn to run when another edge publishes an
// expose.revoke event on tunn:events.
func (m *Mesh) OnExposeRevoke(fn func(hostLabel, ownerToken, by string)) {
	if fn == nil {
		return
	}
	m.exposeRevokeMu.Lock()
	var next []func(hostLabel, ownerToken, by string)
	if cur := m.exposeRevoke.Load(); cur != nil {
		next = make([]func(hostLabel, ownerToken, by string), len(*cur)+1)
		copy(next, *cur)
		next[len(*cur)] = fn
	} else {
		next = []func(hostLabel, ownerToken, by string){fn}
	}
	m.exposeRevoke.Store(&next)
	m.exposeRevokeMu.Unlock()
}

func (m *Mesh) notifyExposeRevoke(hostLabel, ownerToken, by string) {
	hooks := m.exposeRevoke.Load()
	if hooks == nil {
		return
	}
	for _, fn := range *hooks {
		fn(hostLabel, ownerToken, by)
	}
}

// PublishExposeRevoke publishes an expose.revoke event on tunn:events so a
// peer edge holding hostLabel tears down its session immediately.
func (m *Mesh) PublishExposeRevoke(hostLabel, ownerToken, by string) {
	if m == nil || hostLabel == "" {
		return
	}
	m.events.exposeRevoke(hostLabel, ownerToken, by)
}

// dropSeen forgets key's last-seen record, so a key that is removed and later
// re-added starts with no last-seen timestamp until it connects again.
func (m *Mesh) dropSeen(key string) {
	m.mu.Lock()
	if el, ok := m.seen[key]; ok {
		if m.seenLRU != nil {
			m.seenLRU.Remove(el)
		}
		delete(m.seen, key)
	}
	m.mu.Unlock()
}
