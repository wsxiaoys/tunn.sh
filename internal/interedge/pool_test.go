package interedge

import (
	"errors"
	"testing"
	"time"
)

// A peer whose very first dial fails must still be prunable: Session records
// lastUsed on a failed dial too, so once the backoff has expired and
// peerIdleTTL has passed without another attempt, prune drops the dead entry.
// Before the fix lastUsed stayed zero, prune's !IsZero() guard never held, and
// a dead address — an edge redeployed at a new 6PN address before anything
// ever dialed the old one — leaked in the pool forever.
//
// A peer still in backoff keeps its entry (its pause must not be reset), so
// the same prune pass must leave it alone.
func TestPoolPrunesPeerWhoseFirstDialFailed(t *testing.T) {
	t.Parallel()
	dead := freeAddr(t) // nothing listens: the first dial fails
	p := NewPool("a")
	defer p.Close()
	if _, err := p.Session(dead); err == nil || errors.Is(err, ErrBackoff) {
		t.Fatalf("first dial to a dead address: err = %v; want a dial error", err)
	}

	backing := freeAddr(t) // a second dead peer, still in backoff at prune time
	if _, err := p.Session(backing); err == nil || errors.Is(err, ErrBackoff) {
		t.Fatalf("first dial to a dead address: err = %v; want a dial error", err)
	}

	// Prune well past both peers' lastUsed and their (short) backoff, but hold
	// the second peer in backoff and backdate its lastUsed so that only the
	// backoff guard can save it.
	future := time.Now().Add(2 * peerIdleTTL)
	p.mu.Lock()
	back := p.peers[backing]
	p.mu.Unlock()
	back.mu.Lock()
	back.lastUsed = future.Add(-2 * peerIdleTTL) // idle well past the TTL
	back.retryAt = future.Add(time.Minute)       // ...but still backing off
	back.mu.Unlock()

	p.prune(future)

	p.mu.Lock()
	_, deadThere := p.peers[dead]
	_, backThere := p.peers[backing]
	n := len(p.peers)
	p.mu.Unlock()
	if deadThere {
		t.Errorf("peer %s whose first dial failed was not pruned after backoff + TTL (peers=%d)", dead, n)
	}
	if !backThere {
		t.Errorf("peer %s still in backoff was pruned; want its entry kept", backing)
	}
}
