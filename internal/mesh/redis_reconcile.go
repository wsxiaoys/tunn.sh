package mesh

import (
	"context"
	"sync"
)

// roomReconciler dispatches the per-room work a room.changed event triggers
// (reconcileRoom, then notifyRoomChanged) off the event subscription's read
// goroutine and onto one worker, coalescing repeated changes to the same room
// into a single pass.
//
// The cache invalidation (Store.ApplyRoomChanged) stays inline on the read
// goroutine, before the reconcile is scheduled, so the invalidation of the
// next event is never delayed by a reconcile: a reconcile reads the room from
// Redis, which can block for the whole operation timeout, and doing that on
// the reader would stall every other room's invalidation behind it.
//
// A change marked while its room is already being reconciled (or already
// queued) is kept and reconciled again after the current pass, so a burst of
// changes to one room costs one pass per change but never loses the last one.
// The worker runs until ctx is done.
type roomReconciler struct {
	m *Mesh

	wake chan struct{}
	mu   sync.Mutex
	todo map[string]bool
}

// newRoomReconciler starts the reconciler for m, running until ctx is done.
func newRoomReconciler(ctx context.Context, m *Mesh) *roomReconciler {
	r := &roomReconciler{m: m, wake: make(chan struct{}, 1), todo: map[string]bool{}}
	go r.run(ctx)
	return r
}

// schedule queues roomID for reconciliation and wakes the worker. It never
// blocks: a worker already awake (or already scheduled) will see the new room.
func (r *roomReconciler) schedule(roomID string) {
	r.mu.Lock()
	r.todo[roomID] = true
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

// run reconciles queued rooms until ctx is done.
func (r *roomReconciler) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-r.wake:
		}
		r.drain()
	}
}

// drain reconciles every queued room, so a room re-queued during its own
// reconcile is picked up again.
func (r *roomReconciler) drain() {
	for {
		r.mu.Lock()
		roomID, found := "", false
		for id := range r.todo {
			roomID, found = id, true
			delete(r.todo, id)
			break
		}
		r.mu.Unlock()
		if !found {
			return
		}
		r.m.reconcileRoom(roomID)
		r.m.notifyRoomChanged(roomID)
	}
}

// pending reports whether roomID is queued for reconciliation (tests).
func (r *roomReconciler) pending(roomID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.todo[roomID]
}
