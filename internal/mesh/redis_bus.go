package mesh

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/redisretry"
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
	subGen atomic.Uint64

	// pingInterval is how often, while subscribed, the bus sends a pubsub
	// PING, and pingTimeout how long it waits for the PONG; a PING not
	// answered in time (or a failed read) means the subscription is gone.
	// Both are captured from the package defaults (pubsubPingInterval /
	// pubsubPingTimeout) when the bus is built; a zero interval disables the
	// watchdog. It is what bounds the detection of a silently blackholed
	// Redis to seconds, rather than the ~45 s the TCP keepalive would take.
	pingInterval time.Duration
	pingTimeout  time.Duration

	// Reactions to other edges' messages, set before run.
	onRoomChanged  func(roomID string, rev uint64, closed bool)
	onKick         func(key string, olderThan epoch)
	onNodeOnline   func(key string, l nodeLease)
	onNodeOffline  func(key string, e epoch) string
	onLiveChanged  func(roomID, fp string)
	onExposeRevoke func(hostLabel, ownerToken, by string)
	// onResync runs on every (re)subscribe: messages may have been missed,
	// so the edge re-reads what it depends on (there is no replay).
	onResync func()
	// onUnsubscribed runs when the subscription fails: from then until the
	// next onResync, messages are being missed.
	onUnsubscribed func()
}

// The pubsub watchdog's defaults. It is a test seam: captured when a bus is
// built (newRedisBus).
var (
	pubsubPingInterval = 3 * time.Second
	pubsubPingTimeout  = 2 * time.Second
)

func newRedisBus(c *redis.Client, edgeID string) *redisBus {
	return &redisBus{c: c, edgeID: edgeID, pingInterval: pubsubPingInterval, pingTimeout: pubsubPingTimeout}
}

func (b *redisBus) liveChanged(roomID, fp string) {
	if roomID == "" {
		return
	}
	ctx, cancel := redisCtx()
	defer cancel()
	payload, _ := json.Marshal(meshEvent{Type: eventLive, Edge: b.edgeID, Room: roomID, Key: fp})
	if err := b.c.Publish(ctx, redisEvents, payload).Err(); err != nil {
		slog.Warn("mesh redis publish live event failed", "room", roomID, "err", err)
	}
}

func (b *redisBus) exposeRevoke(hostLabel, ownerToken, by string) {
	if hostLabel == "" {
		return
	}
	ctx, cancel := redisCtx()
	defer cancel()
	payload, _ := json.Marshal(meshEvent{
		Type:       eventExposeRevoke,
		Edge:       b.edgeID,
		HostLabel:  hostLabel,
		OwnerToken: ownerToken,
		By:         by,
	})
	if err := b.c.Publish(ctx, redisEvents, payload).Err(); err != nil {
		slog.Warn("mesh redis publish expose.revoke event failed", "host", hostLabel, "err", err)
	}
}

// handle reacts to one message from tunn:events.
func (b *redisBus) handle(payload string) {
	var ev meshEvent
	if err := json.Unmarshal([]byte(payload), &ev); err != nil {
		slog.Warn("mesh redis bad event", "err", err)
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
		b.roomChanged(ev.Room)
	case eventNodeOnline:
		room := ev.Room
		if ev.Lease != nil {
			if room == "" {
				room = ev.Lease.Room
			}
			if b.onNodeOnline != nil {
				b.onNodeOnline(ev.Key, *ev.Lease)
			}
		}
		b.nodeChanged(room, ev.Key)
	case eventNodeOffline:
		room := ev.Room
		if b.onNodeOffline != nil {
			if fr := b.onNodeOffline(ev.Key, ev.Epoch); room == "" {
				room = fr
			}
		}
		b.nodeChanged(room, ev.Key)
	case eventNodeKick:
		if b.onKick != nil {
			b.onKick(ev.Key, ev.OlderThan)
		}
	case eventPresence:
		b.presenceChanged(ev.Room)
	case eventLive:
		if b.onLiveChanged != nil && ev.Room != "" {
			b.onLiveChanged(ev.Room, ev.Key)
		}
	case eventExposeRevoke:
		if b.onExposeRevoke != nil && ev.HostLabel != "" {
			b.onExposeRevoke(ev.HostLabel, ev.OwnerToken, ev.By)
		}
	}
}

// run subscribes to tunn:events and handles its messages until ctx is done.
// A failed subscription (a read error, or a watchdog PING that went
// unanswered) is logged and retried with exponential backoff and full jitter
// (resubscribePolicy), so a Redis outage does not have every edge resubscribe
// on the same schedule; a run that lasts the policy's whole window is logged
// as the edge being off the mesh. Every (re)subscribe resyncs.
func (b *redisBus) run(ctx context.Context) {
	bo := resubscribePolicy.New()
	for ctx.Err() == nil {
		ps := b.c.Subscribe(ctx, redisEvents)
		if err := b.consume(ctx, ps, bo); err != nil {
			if b.onUnsubscribed != nil {
				b.onUnsubscribed()
			}
			if ctx.Err() == nil {
				slog.Warn("mesh redis events subscription failed", "err", err)
			}
		}
		_ = ps.Close()
		wait, ok := bo.Next()
		if !ok {
			slog.Error("mesh redis edge off mesh", "window", resubscribePolicy.Window)
			bo.Reset()
			wait, _ = bo.Next()
		}
		select {
		case <-ctx.Done():
		case <-time.After(wait):
		}
	}
}

// consume reads messages from ps until ctx is done or the subscription fails,
// returning the failure (nil when ctx ended). While subscribed it owes the
// connection a pubsub PING every pingInterval and requires the PONG back
// within pingTimeout: a PING that goes unanswered — like any read error —
// ends the subscription, so a silently blackholed Redis is noticed in seconds
// instead of waiting out the TCP keepalive.
func (b *redisBus) consume(ctx context.Context, ps *redis.PubSub, bo *redisretry.Backoff) error {
	nextPing := time.Now().Add(b.pingInterval)
	var pongDeadline time.Time
	awaitingPong := false
	for {
		timeout := time.Duration(0) // 0 = block until a message (watchdog off)
		if b.pingInterval > 0 {
			deadline := nextPing
			if awaitingPong {
				deadline = pongDeadline
			}
			if timeout = time.Until(deadline); timeout <= 0 {
				// The wait elapsed: owe the connection a PING, or, with one
				// already owed, fail the subscription closed.
				if awaitingPong {
					return fmt.Errorf("pubsub ping: no PONG within %v", b.pingTimeout)
				}
				if err := ps.Ping(ctx); err != nil {
					return fmt.Errorf("pubsub ping: %w", err)
				}
				awaitingPong = true
				pongDeadline = time.Now().Add(b.pingTimeout)
				continue
			}
		}
		msg, err := ps.ReceiveTimeout(ctx, timeout)
		if err != nil {
			if timeout > 0 && ctx.Err() == nil {
				// The read timed out (or the connection broke) mid-wait:
				// expire the deadline so the next turn either PINGs or fails
				// closed, rather than blocking on the same read again.
				nextPing = time.Time{}
				pongDeadline = time.Time{}
				continue
			}
			return err
		}
		switch msg := msg.(type) {
		case *redis.Subscription:
			if msg.Kind == "subscribe" {
				bo.Reset()
				if b.onResync != nil {
					b.onResync()
				} else {
					b.publishAll()
				}
			}
		case *redis.Pong:
			awaitingPong = false
			nextPing = time.Now().Add(b.pingInterval)
		case *redis.Message:
			b.handle(msg.Payload)
		}
	}
}
