package mesh

import (
	"sync"
	"sync/atomic"
)

// WatchMask selects which room-scoped event classes wake a room Watcher.
type WatchMask uint8

const (
	// WatchRoomChanged wakes on room membership, access, or metadata changes.
	WatchRoomChanged WatchMask = 1 << iota
	// WatchNodePresence wakes on node attach/detach, note updates, or forgotten remote presence.
	WatchNodePresence
	// WatchPresence wakes on presence snapshot updates for a node in the room.
	WatchPresence
	// WatchAll wakes on every room-scoped event class.
	WatchAll = WatchRoomChanged | WatchNodePresence | WatchPresence
)

// Watcher receives coalesced change notifications for a specific room or node.
// Always call Close when done to unregister from the event bus.
type Watcher struct {
	ch    chan struct{}
	close func()
	once  sync.Once
}

// C returns a buffered-1 notification channel. Receiving a value means at
// least one matching event occurred since the previous receive.
func (w *Watcher) C() <-chan struct{} { return w.ch }

// Close unregisters the watcher from the event bus. It is safe to call more
// than once.
func (w *Watcher) Close() {
	if w == nil {
		return
	}
	w.once.Do(func() {
		if w.close != nil {
			w.close()
		}
	})
}

// eventBus fans out change notifications to watchers (UIs, watch streams,
// pairing claimers, and wake waiters). It is the mesh's internal seam for
// change events; localBus is the in-process implementation.
type eventBus interface {
	// generation is incremented on every published change.
	generation() uint64
	// watch returns a global channel closed at the next published change.
	watch() <-chan struct{}
	// watchRoom registers a room-scoped watcher filtered by mask.
	watchRoom(roomID string, mask WatchMask) *Watcher
	// watchNode registers a node-scoped watcher for nodeKey.
	watchNode(nodeKey string) *Watcher
	// publishAll wakes every watcher (used strictly for resync/unsubscribed).
	publishAll()
	// roomChanged records a change to roomID's membership, access or
	// metadata and wakes watchers of roomID matching WatchRoomChanged.
	roomChanged(roomID string)
	// nodeChanged records a presence/note change for nodeKey in roomID and
	// wakes room watchers matching WatchNodePresence plus watchers of nodeKey.
	nodeChanged(roomID, nodeKey string)
	// presenceChanged records a presence snapshot change in roomID and wakes
	// room watchers matching WatchPresence.
	presenceChanged(roomID string)
	// liveChanged announces that roomID's live-summary subscription changed
	// (e.g. `push live` or `push unregister`), optionally naming an app
	// fingerprint whose cached live-dispatch state peer edges should clear
	// before re-syncing TypeKeys{LiveCounts}.
	liveChanged(roomID, fp string)
	// exposeRevoke announces that an expose route was revoked so a peer edge
	// holding that hostLabel evicts and closes its SSH session immediately.
	exposeRevoke(hostLabel, ownerToken, by string)
}

type watchSub struct {
	ch   chan struct{}
	mask WatchMask
}

func (s *watchSub) notify() {
	select {
	case s.ch <- struct{}{}:
	default:
	}
}

// localBus is the in-process sharded event bus: exact room and node maps with
// buffered-1 channels, event masks, and zero-leak cleanup on Watcher.Close().
type localBus struct {
	gen atomic.Uint64

	mu    sync.Mutex
	all   chan struct{}                     // global Watch() channel (closed & replaced on any event)
	rooms map[string]map[*watchSub]struct{} // roomID -> subscribers
	nodes map[string]map[*watchSub]struct{} // nodeKey -> subscribers
}

func (b *localBus) generation() uint64 { return b.gen.Load() }

func (b *localBus) watch() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.all == nil {
		b.all = make(chan struct{})
	}
	return b.all
}

func (b *localBus) watchRoom(roomID string, mask WatchMask) *Watcher {
	s := &watchSub{ch: make(chan struct{}, 1), mask: mask}
	b.mu.Lock()
	if b.rooms == nil {
		b.rooms = map[string]map[*watchSub]struct{}{}
	}
	subs := b.rooms[roomID]
	if subs == nil {
		subs = map[*watchSub]struct{}{}
		b.rooms[roomID] = subs
	}
	subs[s] = struct{}{}
	b.mu.Unlock()

	return &Watcher{
		ch: s.ch,
		close: func() {
			b.mu.Lock()
			if subs := b.rooms[roomID]; subs != nil {
				delete(subs, s)
				if len(subs) == 0 {
					delete(b.rooms, roomID)
				}
			}
			b.mu.Unlock()
		},
	}
}

func (b *localBus) watchNode(nodeKey string) *Watcher {
	s := &watchSub{ch: make(chan struct{}, 1)}
	b.mu.Lock()
	if b.nodes == nil {
		b.nodes = map[string]map[*watchSub]struct{}{}
	}
	subs := b.nodes[nodeKey]
	if subs == nil {
		subs = map[*watchSub]struct{}{}
		b.nodes[nodeKey] = subs
	}
	subs[s] = struct{}{}
	b.mu.Unlock()

	return &Watcher{
		ch: s.ch,
		close: func() {
			b.mu.Lock()
			if subs := b.nodes[nodeKey]; subs != nil {
				delete(subs, s)
				if len(subs) == 0 {
					delete(b.nodes, nodeKey)
				}
			}
			b.mu.Unlock()
		},
	}
}

func (b *localBus) closeAllLocked() {
	if b.all != nil {
		close(b.all)
		b.all = nil
	}
}

func (b *localBus) roomChanged(roomID string) {
	if roomID == "" {
		b.publishAll()
		return
	}
	b.gen.Add(1)
	b.mu.Lock()
	b.closeAllLocked()
	for s := range b.rooms[roomID] {
		if s.mask&WatchRoomChanged != 0 {
			s.notify()
		}
	}
	b.mu.Unlock()
}

func (b *localBus) nodeChanged(roomID, nodeKey string) {
	b.gen.Add(1)
	b.mu.Lock()
	b.closeAllLocked()
	if roomID != "" {
		for s := range b.rooms[roomID] {
			if s.mask&WatchNodePresence != 0 {
				s.notify()
			}
		}
	}
	if nodeKey != "" {
		for s := range b.nodes[nodeKey] {
			s.notify()
		}
	}
	b.mu.Unlock()
}

func (b *localBus) presenceChanged(roomID string) {
	b.gen.Add(1)
	b.mu.Lock()
	b.closeAllLocked()
	if roomID != "" {
		for s := range b.rooms[roomID] {
			if s.mask&WatchPresence != 0 {
				s.notify()
			}
		}
	}
	b.mu.Unlock()
}

func (b *localBus) liveChanged(string, string) {}

func (b *localBus) exposeRevoke(string, string, string) {}

func (b *localBus) publishAll() {
	b.gen.Add(1)
	b.mu.Lock()
	b.closeAllLocked()
	for _, subs := range b.rooms {
		for s := range subs {
			s.notify()
		}
	}
	for _, subs := range b.nodes {
		for s := range subs {
			s.notify()
		}
	}
	b.mu.Unlock()
}
