package mesh

import (
	"context"
	"encoding/json"
	"log"
	"time"

	"github.com/redis/go-redis/v9"
)

// ── event bus ──────────────────────────────────────────────────────────────

// redisBus is the event bus shared through Redis: local watchers are woken
// as by the in-process bus, and the other edges' messages on tunn:events
// wake local watchers too. Room changes are not published here: the redis
// store publishes room.changed in the commit of the change, so roomChanged
// (localBus's) only wakes local watchers.
type redisBus struct {
	localBus
	c      *redis.Client
	edgeID string

	// Reactions to other edges' messages, set before run.
	onRoomChanged func(roomID string, rev uint64, closed bool)
	onKick        func(key string, olderThan epoch)
	onNodeOnline  func(key string, l nodeLease)
	onNodeOffline func(key string, e epoch)
	// onResync runs on every (re)subscribe: messages may have been missed,
	// so the edge re-reads what it depends on (there is no replay).
	onResync func()
	// onUnsubscribed runs when the subscription fails: from then until the
	// next onResync, messages are being missed.
	onUnsubscribed func()
}

func newRedisBus(c *redis.Client, edgeID string) *redisBus {
	return &redisBus{c: c, edgeID: edgeID}
}

// handle reacts to one message from tunn:events.
func (b *redisBus) handle(payload string) {
	var ev meshEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		log.Printf("mesh: redis: bad event: %v", err)
		return
	}
	if ev.Edge == b.edgeID {
		return // our own, already applied
	}
	switch ev.Type {
	case eventRoomChanged:
		if b.onRoomChanged != nil {
			b.onRoomChanged(ev.Room, ev.Rev, ev.Closed)
		}
		b.publish()
	case eventNodeOnline:
		if b.onNodeOnline != nil && ev.Lease != nil {
			b.onNodeOnline(ev.Key, *ev.Lease)
		}
		b.publish()
	case eventNodeOffline:
		if b.onNodeOffline != nil {
			b.onNodeOffline(ev.Key, ev.Epoch)
		}
		b.publish()
	case eventNodeKick:
		if b.onKick != nil {
			b.onKick(ev.Key, ev.OlderThan)
		}
	}
}

// run subscribes to tunn:events and handles its messages until ctx is done.
// A failed subscription is logged and retried with exponential backoff and
// full jitter (resubscribePolicy), so a Redis outage does not have every edge
// resubscribe on the same schedule; a run that lasts the policy's whole window
// is logged as the edge being off the mesh. Every (re)subscribe resyncs.
func (b *redisBus) run(ctx context.Context) {
	bo := resubscribePolicy.New()
	for ctx.Err() == nil {
		ps := b.c.Subscribe(ctx, redisEvents)
		for {
			msg, err := ps.Receive(ctx)
			if err != nil {
				if b.onUnsubscribed != nil {
					b.onUnsubscribed()
				}
				if ctx.Err() == nil {
					log.Printf("mesh: redis: events: %v", err)
				}
				break
			}
			switch msg := msg.(type) {
			case *redis.Subscription:
				if msg.Kind == "subscribe" {
					bo.Reset()
					if b.onResync != nil {
						b.onResync()
					}
					b.publish()
				}
			case *redis.Message:
				b.handle(msg.Payload)
			}
		}
		_ = ps.Close()
		wait, ok := bo.Next()
		if !ok {
			log.Printf("mesh: redis: events: no subscription for %v: this edge is off the mesh", resubscribePolicy.Window)
			bo.Reset()
			wait, _ = bo.Next()
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}
