package store

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// testRevIncrements checks that every committed change advances a room's
// revision by exactly one, and that a refused or no-op call does not.
func testRevIncrements(t *testing.T, s Store) {
	t.Helper()
	admin, box, browser := newKey(t), newKey(t), newKey(t)
	room, err := s.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	want := uint64(1)
	check := func(step string) {
		t.Helper()
		r, ok, _ := s.Room(room.ID)
		if !ok || r.Rev != want {
			t.Fatalf("after %s: rev = %d, want %d", step, r.Rev, want)
		}
	}
	if room.Rev != want {
		t.Fatalf("new room rev = %d, want %d", room.Rev, want)
	}
	check("CreateRoom")

	if _, err := s.AddMember(room.ID, box+" me@gpu-box", "", nodeOnly); err != nil {
		t.Fatal(err)
	}
	want++
	check("AddMember")
	if _, err := s.AddMember(room.ID, box, "", nodeOnly); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("AddMember twice: %v", err)
	}
	check("refused AddMember")

	if _, err := s.AddDevice(room.ID, browser, "chrome"); err != nil {
		t.Fatal(err)
	}
	want++
	check("AddDevice")
	if _, err := s.AddDevice(room.ID, browser, "chrome"); err != nil {
		t.Fatal(err)
	}
	check("AddDevice of a device already in the room")

	m, changed, err := s.NameFromHost(room.ID, box, "gpu-1")
	if err != nil || !changed {
		t.Fatalf("NameFromHost: %+v %v %v", m, changed, err)
	}
	want++
	check("NameFromHost")
	if _, _, err := s.NameFromHost(room.ID, box, "other"); err != nil {
		t.Fatal(err)
	}
	check("NameFromHost of a frozen name")

	if _, err := s.UpdateMember(room.ID, "gpu-1", "gpu", reachable); err != nil {
		t.Fatal(err)
	}
	want++
	check("UpdateMember")
	if _, err := s.SetNote(room.ID, "gpu", "trains models"); err != nil {
		t.Fatal(err)
	}
	want++
	check("SetNote")
	if _, err := s.RemoveMember(room.ID, "gpu"); err != nil {
		t.Fatal(err)
	}
	want++
	check("RemoveMember")

	closed, err := s.CloseRoom(room.ID)
	if err != nil {
		t.Fatal(err)
	}
	if want++; closed.Rev != want {
		t.Fatalf("closed room rev = %d, want %d", closed.Rev, want)
	}
}

func TestRevIncrements(t *testing.T) { testRevIncrements(t, memStore(t)) }

func TestRedisRevIncrements(t *testing.T) { _, s := newRedis(t); testRevIncrements(t, s) }

// The revision is stored with the room: it survives a reload, and a room
// file written before revisions existed reads as 0 (no migration).
func TestRevPersistedAndMissingReadsZero(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	room, _ := s.CreateRoom(newKey(t))
	s.SetNote(room.ID, room.Members[0].Name, "hi")
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r, _, _ := s.Room(room.ID); r.Rev != 2 {
		t.Fatalf("reloaded rev = %d, want 2", r.Rev)
	}

	admin := newKey(t)
	os.WriteFile(filepath.Join(dir, RoomFile("old-room-02")), []byte(`{"id":"old-room-02","members":[
		{"name":"admin","key":"`+admin+`","admin":true}]}`), 0o600)
	s, err = Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if r, ok, _ := s.Room("old-room-02"); !ok || r.Rev != 0 {
		t.Fatalf("room without rev: %v rev %d", ok, r.Rev)
	}
	if _, err := s.SetNote("old-room-02", "admin", "hi"); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := s.Room("old-room-02"); r.Rev != 1 {
		t.Fatalf("rev after first change = %d, want 1", r.Rev)
	}
}

func TestRedisRoomWithoutRevReadsZero(t *testing.T) {
	mr, s := newRedis(t)
	admin := newKey(t)
	mr.Set(redisRoomKey("old-room-02"), `{"id":"old-room-02","members":[
		{"name":"admin","key":"`+admin+`","admin":true}]}`)
	mr.Set(redisKeyKey(admin), "old-room-02")
	if r, ok, _ := s.Room("old-room-02"); !ok || r.Rev != 0 {
		t.Fatalf("room without rev: %v rev %d", ok, r.Rev)
	}
	if _, err := s.SetNote("old-room-02", "admin", "hi"); err != nil {
		t.Fatal(err)
	}
	if r, _, _ := s.Room("old-room-02"); r.Rev != 1 {
		t.Fatalf("rev after first change = %d, want 1", r.Rev)
	}
	if rev := mr.HGet(redisRoomsKey, "old-room-02"); rev != "1" {
		t.Fatalf("tunn:rooms entry = %q, want 1", rev)
	}
}

// txRecorder is a go-redis hook that records the commands of every
// MULTI/EXEC and can run a function before one is sent.
type txRecorder struct {
	txs    [][]string  // command names of each MULTI/EXEC sent
	before func(n int) // called before the n-th (0-based) MULTI/EXEC
	count  int         // MULTI/EXECs seen
}

func (h *txRecorder) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}

func (h *txRecorder) ProcessHook(next redis.ProcessHook) redis.ProcessHook { return next }

func (h *txRecorder) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if len(cmds) == 0 || cmds[0].Name() != "multi" {
			return next(ctx, cmds)
		}
		if h.before != nil {
			h.before(h.count)
		}
		h.count++
		names := make([]string, len(cmds))
		for i, c := range cmds {
			names[i] = c.Name()
		}
		h.txs = append(h.txs, names)
		return next(ctx, cmds)
	}
}

// hookedRedis opens a store on mr as edge "a" through a client carrying h.
func hookedRedis(t *testing.T, mr *miniredis.Miniredis, h *txRecorder) *Redis {
	t.Helper()
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { c.Close() })
	c.AddHook(h)
	return NewRedis(c, "a")
}

// subscribeEvents subscribes to tunn:events and returns its messages.
func subscribeEvents(t *testing.T, mr *miniredis.Miniredis) <-chan *redis.Message {
	t.Helper()
	c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { c.Close() })
	ps := c.Subscribe(t.Context(), RedisEvents)
	t.Cleanup(func() { ps.Close() })
	if _, err := ps.Receive(t.Context()); err != nil { // the subscribe confirmation
		t.Fatal(err)
	}
	return ps.Channel()
}

// nextEvent returns the next room.changed on events.
func nextEvent(t *testing.T, events <-chan *redis.Message) roomChangedEvent {
	t.Helper()
	select {
	case msg := <-events:
		var ev roomChangedEvent
		if err := json.Unmarshal([]byte(msg.Payload), &ev); err != nil {
			t.Fatalf("event %q: %v", msg.Payload, err)
		}
		return ev
	case <-time.After(2 * time.Second):
		t.Fatal("no room.changed published")
	}
	return roomChangedEvent{}
}

// The write, its tunn:rooms entry and its room.changed are one MULTI/EXEC
// (M11-D10/D11): each committed change publishes exactly one event carrying
// its new revision, and a refused change publishes none.
func TestRedisRoomChangedInCommit(t *testing.T) {
	mr := miniredis.RunT(t)
	events := subscribeEvents(t, mr)
	h := &txRecorder{}
	s := hookedRedis(t, mr, h)

	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, events); ev != (roomChangedEvent{Type: EventRoomChanged, Edge: "a", Room: room.ID, Rev: 1}) {
		t.Fatalf("create event = %+v", ev)
	}
	box := newKey(t)
	if _, err := s.AddMember(room.ID, box, "gpu", nodeOnly); err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, events); ev.Room != room.ID || ev.Rev != 2 || ev.Closed {
		t.Fatalf("add event = %+v", ev)
	}
	if rev := mr.HGet(redisRoomsKey, room.ID); rev != "2" {
		t.Fatalf("tunn:rooms entry = %q, want 2", rev)
	}

	// Refused: no EXEC, no event. The next event is the next change's.
	if _, err := s.AddMember(room.ID, box, "gpu-2", nodeOnly); !errors.Is(err, ErrKeyTaken) {
		t.Fatalf("AddMember twice: %v", err)
	}
	if _, err := s.SetNote(room.ID, "gpu", "hi"); err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, events); ev.Rev != 3 {
		t.Fatalf("event after a refused change = %+v, want the note's (rev 3)", ev)
	}
	select {
	case msg := <-events:
		t.Fatalf("extra event: %s", msg.Payload)
	case <-time.After(50 * time.Millisecond):
	}

	// Every change was one MULTI/EXEC holding the room write, the revision
	// and the event.
	if len(h.txs) != 3 {
		t.Fatalf("%d MULTI/EXECs for 3 changes: %v", len(h.txs), h.txs)
	}
	for _, tx := range h.txs {
		has := map[string]int{}
		for _, name := range tx {
			has[name]++
		}
		if has["set"] < 1 || has["hset"] != 1 || has["publish"] != 1 || has["exec"] != 1 {
			t.Fatalf("MULTI/EXEC %v lacks the room write, its revision or its one event", tx)
		}
	}
}

// A WATCH conflict makes a mutation retry; the retry re-reads the room, so
// one logical change advances the revision once and publishes one event,
// and the aborted attempt publishes nothing.
func TestRedisWatchConflictDoesNotDoubleBump(t *testing.T) {
	mr := miniredis.RunT(t)
	other := openRedis(t, mr) // a second edge on the same Redis
	h := &txRecorder{}
	s := hookedRedis(t, mr, h)
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	admin := room.Members[0].Name
	events := subscribeEvents(t, mr)

	// Just before a's first SetNote commits, the other edge changes the
	// room: a's EXEC aborts and a retries.
	first := h.count
	h.before = func(n int) {
		if n == first {
			if _, err := other.SetNote(room.ID, admin, "from b"); err != nil {
				t.Error(err)
			}
		}
	}
	if _, err := s.SetNote(room.ID, admin, "from a"); err != nil {
		t.Fatal(err)
	}
	if got := h.count - first; got != 2 {
		t.Fatalf("a sent %d MULTI/EXECs, want 2 (a conflict and its retry)", got)
	}

	r, _, _ := s.Room(room.ID)
	if r.Rev != room.Rev+2 || r.Members[0].Note != "from a" {
		t.Fatalf("room after two changes = rev %d note %q, want rev %d note %q",
			r.Rev, r.Members[0].Note, room.Rev+2, "from a")
	}
	if rev := mr.HGet(redisRoomsKey, room.ID); rev != strconv.FormatUint(room.Rev+2, 10) {
		t.Fatalf("tunn:rooms entry = %q, want %d", rev, room.Rev+2)
	}
	for _, want := range []uint64{room.Rev + 1, room.Rev + 2} {
		if ev := nextEvent(t, events); ev.Rev != want {
			t.Fatalf("event = %+v, want rev %d", ev, want)
		}
	}
	select {
	case msg := <-events:
		t.Fatalf("the aborted attempt published: %s", msg.Payload)
	case <-time.After(50 * time.Millisecond):
	}
}

// CloseRoom removes the room's tunn:rooms entry and publishes closed: true
// at the revision of the close, in the same MULTI/EXEC.
func TestRedisCloseRoomPublishesClosed(t *testing.T) {
	mr := miniredis.RunT(t)
	events := subscribeEvents(t, mr)
	s := hookedRedis(t, mr, &txRecorder{})
	room, err := s.CreateRoom(newKey(t))
	if err != nil {
		t.Fatal(err)
	}
	nextEvent(t, events)
	if _, err := s.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	if ev := nextEvent(t, events); ev != (roomChangedEvent{Type: EventRoomChanged, Edge: "a", Room: room.ID, Rev: 2, Closed: true}) {
		t.Fatalf("close event = %+v", ev)
	}
	if mr.Exists(redisRoomsKey) {
		t.Fatal("tunn:rooms still holds the closed room")
	}
}
