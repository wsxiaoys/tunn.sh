package mesh

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// ── pubsub PING watchdog ───────────────────────────────────────────────────

// A Redis that goes silent — the connection stays open but stops answering —
// is what the TCP keepalive would take ~45 s to notice. The bus's PING
// watchdog notices in pingTimeout instead: the unanswered PING ends the
// subscription and fires onUnsubscribed, so the cache is taken out of service
// within seconds.
func TestRedisBusWatchdogFailsClosedOnSilentRedis(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	p := newBlackHoleProxy(t, mr.Addr())
	c, err := store.ConnectRedis("redis://" + p.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })

	subscribed, unsubscribed := make(chan struct{}), make(chan struct{})
	b := newRedisBus(c, "a")
	b.pingInterval, b.pingTimeout = 30*time.Millisecond, 30*time.Millisecond
	b.onResync = func() {
		select {
		case subscribed <- struct{}{}:
		default:
		}
	}
	b.onUnsubscribed = func() {
		select {
		case unsubscribed <- struct{}{}:
		default:
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go b.run(ctx)

	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("the bus never subscribed")
	}

	// The proxy stops forwarding what the bus sends: the PING is never
	// answered, and nothing is read back.
	p.swallow.Store(true)
	start := time.Now()
	select {
	case <-unsubscribed:
		if took := time.Since(start); took > time.Second {
			t.Fatalf("a silent Redis was noticed after %v; want within the watchdog timeout", took)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a silent Redis did not fail the subscription closed: the PING watchdog is not running")
	}
}

// ── async reconcile ────────────────────────────────────────────────────────

// gatedRoomStore hands every other method to the embedded store and blocks
// Room(room) until release, with a deadline so a wedged reader fails the test
// rather than hanging it.
type gatedRoomStore struct {
	store.Store
	room    string
	entered chan struct{}
	release chan struct{}
}

func (g *gatedRoomStore) Room(id string) (store.Room, bool, error) {
	if id != g.room {
		return store.Room{}, false, nil
	}
	select {
	case g.entered <- struct{}{}:
	default:
	}
	select {
	case <-g.release:
	case <-time.After(5 * time.Second):
	}
	return store.Room{}, false, nil
}

// A slow reconcile for one room does not stall the event reader: the cache
// invalidation of the next room's event is applied inline, while the
// reconciliation runs on the worker.
func TestRoomReconcilerKeepsTheReaderFree(t *testing.T) {
	t.Parallel()
	g := &gatedRoomStore{room: "slow", entered: make(chan struct{}, 1), release: make(chan struct{})}
	m := New(g)
	m.reconcile = newRoomReconciler(t.Context(), m)
	notified := make(chan string, 8)
	m.OnRoomChanged(func(roomID string) { notified <- roomID })
	cache := store.NewCache(store.NewRedis(nil, "a"))

	start := time.Now()
	m.peerRoomChanged(cache, g.room, 1, false)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("applying a room.changed took %v: the reconcile is not dispatched off the reader", took)
	}
	select {
	case <-g.entered: // the worker is now blocked inside the room read
	case <-time.After(time.Second):
		t.Fatal("the reconciler never ran")
	}

	// A second room's event is applied and queued while the first reconcile
	// is still blocked: the reader never waits on the reconcile.
	start = time.Now()
	m.peerRoomChanged(cache, "other", 1, false)
	if took := time.Since(start); took > time.Second {
		t.Fatalf("a second room's room.changed waited %v for the first reconcile", took)
	}
	select {
	case id := <-notified:
		t.Fatalf("room %q was notified while another room's reconcile was still blocked", id)
	default:
	}

	// Releasing the slow read reconciles both rooms, in turn.
	close(g.release)
	seen := map[string]bool{}
	deadline := time.After(3 * time.Second)
	for len(seen) < 2 {
		select {
		case id := <-notified:
			seen[id] = true
		case <-deadline:
			t.Fatalf("rooms notified = %v; want both", seen)
		}
	}
	if !seen["slow"] || !seen["other"] {
		t.Fatalf("rooms notified = %v", seen)
	}
}

// ── holder from the live presence view ─────────────────────────────────────

// holder serves a remote node's lease from the live presence view with no
// Redis round trip — proven by answering with Redis down — and falls back to
// the lease in Redis on a miss, when the view is out of service, and after a
// splice answered offline (forget) so a node that moved edges self-heals.
func TestRedisDirectoryHolderServesFromRAM(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	c, err := store.ConnectRedis("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	d := newRedisDirectory(c, "a", "a.internal:7443", "")

	key := newKey(t)
	l := nodeLease{EdgeID: "b", EdgeAddr: "b.internal:7443", Epoch: newEpoch(),
		Kinds: []string{proto.StreamSSH}, Room: "room-1"}
	raw, _ := json.Marshal(l)
	mr.Set(redisNodeKey(key), string(raw))
	_, _ = mr.SAdd(redisEdgeNodesKey("b"), key)

	d.resyncPresence() // builds the view and marks it live
	if got, ok := d.holder(key); !ok || got.EdgeID != "b" {
		t.Fatalf("holder after resync = %+v, %v; want b's lease", got, ok)
	}

	// Redis gone: the RAM view still answers, so no round trip was made.
	mr.Close()
	if got, ok := d.holder(key); !ok || got.EdgeID != "b" || got.EdgeAddr != "b.internal:7443" {
		t.Fatalf("holder from RAM with Redis down = %+v, %v; want b's cached lease", got, ok)
	}
	// A key the view does not hold falls back to Redis: with Redis down that
	// is offline, not a stale answer.
	if got, ok := d.holder(newKey(t)); ok {
		t.Fatalf("holder of an unknown key with Redis down = %+v; want offline", got)
	}
	if err := mr.Restart(); err != nil {
		t.Fatal(err)
	}

	// Out of service (a lost subscription), the view is not trusted: the
	// fallback reads the lease from Redis.
	d.clearPresence()
	if got, ok := d.holder(key); !ok || got.EdgeID != "b" {
		t.Fatalf("holder out of service = %+v, %v; want the lease from Redis", got, ok)
	}

	// A splice answered offline forgets the entry, so the next read falls
	// back to Redis and the node's move is seen at once.
	d.resyncPresence()
	if _, ok := d.holder(key); !ok {
		t.Fatal("holder after resync = offline; want b's lease")
	}
	d.forget(key, l.Epoch)
	if got, ok := d.holder(key); !ok || got.EdgeID != "b" {
		t.Fatalf("holder after forget = %+v, %v; want the lease from Redis", got, ok)
	}
}
