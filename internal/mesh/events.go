package mesh

import (
	"sync"
	"sync/atomic"
)

// eventBus fans out "something changed" to watchers (UIs, the web snapshot
// stream). It is the mesh's internal seam for change events; localBus is the
// in-process implementation.
type eventBus interface {
	// generation is incremented on every published change.
	generation() uint64
	// watch returns a channel closed at the next published change.
	watch() <-chan struct{}
	// publish records a change and wakes watchers.
	publish()
	// roomChanged records a change to roomID's membership, access or
	// metadata and wakes watchers. The other edges hear of it from the
	// store: the redis store publishes room.changed in the change's commit.
	roomChanged(roomID string)
	// liveChanged announces that roomID's live-summary subscription changed
	// (e.g. `push live` or `push unregister`), optionally naming an app
	// fingerprint whose cached live-dispatch state peer edges should clear
	// before re-syncing TypeKeys{LiveCounts}.
	liveChanged(roomID, fp string)
}

// localBus is the in-process event bus: a generation counter and a channel
// closed and replaced on every change.
type localBus struct {
	gen atomic.Uint64

	mu sync.Mutex
	ch chan struct{} // closed and replaced on every publish
}

func (b *localBus) generation() uint64 { return b.gen.Load() }

func (b *localBus) watch() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil {
		b.ch = make(chan struct{})
	}
	return b.ch
}

func (b *localBus) roomChanged(string)         { b.publish() }
func (b *localBus) liveChanged(string, string) {}

func (b *localBus) publish() {
	b.gen.Add(1)
	b.mu.Lock()
	if b.ch != nil {
		close(b.ch)
		b.ch = nil
	}
	b.mu.Unlock()
}
