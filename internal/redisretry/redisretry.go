// Package redisretry is the one place the edge's Redis operation bound and
// the shape of its background retry cadence are defined, shared by the store,
// the mesh and pair.
//
// The read path already retries with per-attempt budgets and jittered waits
// (store.readWithRetry). What this package adds is the shape the background
// cadence lacked: LiveKit's min/max interval with exponentially growing
// waits, a total retry window, and full jitter — so that the several edges
// sharing one Redis do not fail and retry on the same schedule, the
// fleet-wide retry storm of docs/dev/BACKLOG.md ("Redis control-plane retry
// policy").
package redisretry

import (
	"math/rand/v2"
	"time"
)

// Timeout bounds one Redis operation, retries included: the one operation
// bound the store, the mesh and pair share, instead of the mesh's 3 s and the
// store's and pair's two 10 s drifting apart.
//
// It sits above the store's read path (three attempts of 1/2/3 s plus their
// jittered waits) and well below the mesh's 30 s leaseTTL, so a stalled
// operation costs a fraction of a lease, not the lease. The client's 5 s
// socket timeout (store.ConnectRedis) does not shorten a stalled operation:
// it bounds one attempt, and go-redis retries a timed-out read, so a
// black-holed read costs the full bound (measured 10.005 s in
// TestRedisBlockedReadBoundedByContext, and 10.0 s in a raw-client probe at a
// 5 s ReadTimeout, with and without ContextTimeoutEnabled). One bound per
// operation — this one — and one per attempt.
const Timeout = 10 * time.Second

// Policy is the shape of one background retry run: a wait before each attempt,
// drawn by full jitter below a cap that doubles from Min each attempt until it
// reaches Max, and a total window past which the run gives up. Min is the base
// wait (the cap's first value), Max the cap (at least Min), Window the total
// retry window.
type Policy struct {
	Min, Max, Window time.Duration
}

// Backoff is one run of a Policy against a Redis that is not answering. Next
// returns the wait before the next attempt until the run's window is spent.
type Backoff struct {
	p       Policy
	now     func() time.Time
	jitter  func(n int64) int64
	started time.Time
	attempt int
}

// New starts a run of p.
func (p Policy) New() *Backoff {
	return &Backoff{p: p, now: time.Now, jitter: rand.N[int64]}
}

// Next returns the jittered wait before the next attempt. ok is false once the
// run's total window has elapsed since its first call, when the caller gives
// up on the run rather than waiting again.
//
// The wait is a uniform draw from [0, cap): full jitter, so two edges that
// fail in the same instant do not wait the same time. cap doubles from Min
// each attempt and stops at Max (never below Min, so a base wider than the cap
// is honoured).
func (b *Backoff) Next() (wait time.Duration, ok bool) {
	if b.started.IsZero() {
		b.started = b.now()
	}
	if b.now().Sub(b.started) >= b.p.Window {
		return 0, false
	}
	cap := b.p.Min
	for i := 0; i < b.attempt && cap < b.p.Max; i++ {
		cap *= 2
	}
	if b.p.Max >= b.p.Min && cap > b.p.Max {
		cap = b.p.Max
	}
	b.attempt++
	if cap <= 0 {
		return 0, true
	}
	return time.Duration(b.jitter(int64(cap))), true
}

// Reset ends the run: Redis answered, so a later failure starts a fresh run,
// its first wait back at Min.
func (b *Backoff) Reset() {
	b.started = time.Time{}
	b.attempt = 0
}

// Jitter spreads a cadence that is otherwise healthy: a uniform draw from
// [d/2, d). A fixed interval makes every edge refresh and poll on the same
// tick even when Redis is well; spreading each tick breaks that just as the
// failure backoff breaks lockstep while Redis is down.
func Jitter(d time.Duration) time.Duration {
	half := d / 2
	if half <= 0 {
		return d
	}
	return half + time.Duration(rand.N(int64(d-half)))
}
