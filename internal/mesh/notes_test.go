package mesh

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

func TestLocalNoteHelloUpdateAndCache(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	gpuKey := f.gpu

	// 1. Connect with initial note in TypeHello.
	n1 := connectHello(t, f.m, gpuKey, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Note:     "  gpu:   training\nbox  ",
	})
	online := f.m.Online(f.room)
	if len(online) != 1 || online[0].Note != "gpu: training box" {
		t.Fatalf("Online after hello = %+v, want Note=%q", online, "gpu: training box")
	}
	if got := f.m.LastNotes([]string{gpuKey})[gpuKey]; got != "gpu: training box" {
		t.Fatalf("LastNotes after hello = %q, want %q", got, "gpu: training box")
	}

	// 2. Live TypeNote update wakes Watch() and updates Online + LastNotes.
	watch := f.m.Watch()
	if err := n1.ctrl.Send(proto.Msg{Type: proto.TypeNote, Note: "updated: H100"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-watch:
	case <-time.After(2 * time.Second):
		t.Fatal("Watch() did not wake on TypeNote")
	}
	if online := f.m.Online(f.room); len(online) != 1 || online[0].Note != "updated: H100" {
		t.Fatalf("Online after TypeNote = %+v, want Note=%q", online, "updated: H100")
	}
	if got := f.m.LastNotes([]string{gpuKey})[gpuKey]; got != "updated: H100" {
		t.Fatalf("LastNotes after TypeNote = %q, want %q", got, "updated: H100")
	}

	// 3. Disconnect keeps cached LastNotes for offline display.
	_ = n1.sess.Close()
	waitFor(t, "offline", func() bool { return len(f.m.Online(f.room)) == 0 })
	if got := f.m.LastNotes([]string{gpuKey})[gpuKey]; got != "updated: H100" {
		t.Fatalf("LastNotes after disconnect = %q, want %q", got, "updated: H100")
	}

	// 4. Reconnect with empty note clears cached LastNotes.
	n2 := connectHello(t, f.m, gpuKey, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
	})
	if online := f.m.Online(f.room); len(online) != 1 || online[0].Note != "" {
		t.Fatalf("Online after empty hello = %+v, want empty note", online)
	}
	if got := f.m.LastNotes([]string{gpuKey})[gpuKey]; got != "" {
		t.Fatalf("LastNotes after empty hello = %q, want empty", got)
	}

	// 5. Revoking a node deletes its cached LastNotes.
	if err := n2.ctrl.Send(proto.Msg{Type: proto.TypeNote, Note: "will be revoked"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "cached note before revoke", func() bool { return f.m.LastNotes([]string{gpuKey})[gpuKey] == "will be revoked" })
	if err := f.m.RemoveNode(f.room, "gpu"); err != nil {
		t.Fatal(err)
	}
	if got := f.m.LastNotes([]string{gpuKey})[gpuKey]; got != "" {
		t.Fatalf("LastNotes after RemoveNode = %q, want empty", got)
	}
}

func TestRedisNotePresenceAndTTLCache(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	gpuKey := newKey(t)
	if _, err := a.AddNode(f.room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	fencePubSub(t, a, b)

	// 1. Node connects to edge A with initial note; edge B sees it via presence,
	//    and Redis stores tunn:node:<key>:note with a 30d TTL.
	n1 := connectHello(t, a, gpuKey, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Note:     "gpu: A100",
	})
	waitFor(t, "edge B sees initial note", func() bool {
		on := b.Online(f.room)
		return len(on) == 1 && on[0].Note == "gpu: A100"
	})
	noteKey := redisNodeNoteKey(gpuKey)
	if got, err := f.mr.Get(noteKey); err != nil || got != "gpu: A100" {
		t.Fatalf("redis %s = (%q, %v), want %q", noteKey, got, err, "gpu: A100")
	}
	if ttl := f.mr.TTL(noteKey); ttl < 29*24*time.Hour || ttl > 30*24*time.Hour {
		t.Fatalf("redis %s TTL = %v, want ~30d", noteKey, ttl)
	}

	// 2. Live TypeNote update propagates to edge B's presence view and wakes Watch().
	watchB := b.Watch()
	if err := n1.ctrl.Send(proto.Msg{Type: proto.TypeNote, Note: "gpu: H100"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-watchB:
	case <-time.After(2 * time.Second):
		t.Fatal("edge B Watch() did not wake on peer TypeNote")
	}
	waitFor(t, "edge B sees updated note", func() bool {
		on := b.Online(f.room)
		return len(on) == 1 && on[0].Note == "gpu: H100"
	})
	if got, err := f.mr.Get(noteKey); err != nil || got != "gpu: H100" {
		t.Fatalf("redis %s after TypeNote = (%q, %v), want %q", noteKey, got, err, "gpu: H100")
	}

	// 3. Disconnect removes lease, but edge B's LastNotes still reads cached note.
	_ = n1.sess.Close()
	waitFor(t, "edge B sees offline", func() bool { return len(b.Online(f.room)) == 0 })
	if got := b.LastNotes([]string{gpuKey})[gpuKey]; got != "gpu: H100" {
		t.Fatalf("b.LastNotes after disconnect = %q, want %q", got, "gpu: H100")
	}

	// 4. Clearing note via TypeNote deletes the Redis key.
	n2 := connectHello(t, a, gpuKey, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Note:     "gpu: H100",
	})
	if err := n2.ctrl.Send(proto.Msg{Type: proto.TypeNote, Note: ""}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "redis note key deleted", func() bool { return !f.mr.Exists(noteKey) })

	// 5. Revoking the node deletes tunn:node:<key>:note.
	if err := n2.ctrl.Send(proto.Msg{Type: proto.TypeNote, Note: "temp note"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "redis note key restored", func() bool { return f.mr.Exists(noteKey) })
	if err := a.RemoveNode(f.room, "gpu"); err != nil {
		t.Fatal(err)
	}
	if f.mr.Exists(noteKey) {
		t.Fatalf("redis %s still exists after RemoveNode", noteKey)
	}
}

func TestRedisUpdateLeaseAtomicNoteAndStaleEpoch(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	gpuKey := newKey(t)
	if _, err := a.AddNode(f.room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}

	_ = connectHello(t, a, gpuKey, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Note:     "gpu: A100",
	})
	n := a.nodes.get(f.room, gpuKey)
	if n == nil {
		t.Fatal("node not registered in local directory")
	}

	// Update note in-memory and call updateLease ONCE without setLastNote.
	// Both the lease JSON and tunn:node:<key>:note must reflect the new note
	// immediately and atomically.
	n.setNote("gpu: H100")
	if !a.nodes.updateLease(n) {
		t.Fatal("updateLease returned false, want true")
	}
	noteKey := redisNodeNoteKey(gpuKey)
	if got, err := f.mr.Get(noteKey); err != nil || got != "gpu: H100" {
		t.Fatalf("redis %s after updateLease = (%q, %v), want %q", noteKey, got, err, "gpu: H100")
	}
	l, ok := leaseOf(t, a, gpuKey)
	if !ok || l.Note != "gpu: H100" {
		t.Fatalf("lease after updateLease = (%+v, %v), want Note=%q", l, ok, "gpu: H100")
	}

	// Stale-epoch rejection: when Redis holds a strictly newer epoch,
	// updateLease returns false and touches neither the lease nor the note key.
	newerLease := l
	newerLease.Epoch = epoch(fmt.Sprintf("%019d-%016x", time.Now().Add(time.Second).UnixNano(), 1))
	newerLease.Note = "newer-edge-note"
	newerJSON, err := json.Marshal(newerLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.mr.Set(redisNodeKey(gpuKey), string(newerJSON)); err != nil {
		t.Fatal(err)
	}
	if err := f.mr.Set(noteKey, "newer-edge-note"); err != nil {
		t.Fatal(err)
	}

	n.setNote("stale-edge-note")
	if a.nodes.updateLease(n) {
		t.Fatal("updateLease with stale epoch returned true, want false")
	}
	gotLease, ok := leaseOf(t, a, gpuKey)
	if !ok || gotLease.Epoch != newerLease.Epoch || gotLease.Note != "newer-edge-note" {
		t.Fatalf("lease after stale updateLease = (%+v, %v), want Epoch=%q Note=%q",
			gotLease, ok, newerLease.Epoch, "newer-edge-note")
	}
	if got, err := f.mr.Get(noteKey); err != nil || got != "newer-edge-note" {
		t.Fatalf("redis %s after stale updateLease = (%q, %v), want %q", noteKey, got, err, "newer-edge-note")
	}
}

func TestRedisRefreshAtomicNoteAndStaleEpoch(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	gpuKey := newKey(t)
	if _, err := a.AddNode(f.room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}

	_ = connectHello(t, a, gpuKey, proto.Msg{
		Type:     proto.TypeHello,
		Version:  proto.Version,
		Platform: "linux/amd64",
		Note:     "gpu: A100",
	})
	n := a.nodes.get(f.room, gpuKey)
	if n == nil {
		t.Fatal("node not registered in local directory")
	}

	// Update note in-memory and run bulk refresh() (EvalSha path) without setLastNote.
	// Both the lease JSON and tunn:node:<key>:note must reflect the new note atomically.
	n.setNote("gpu: B200")
	dir := a.nodes.(*redisDirectory)
	if !dir.refresh() {
		t.Fatal("refresh returned false, want true")
	}
	noteKey := redisNodeNoteKey(gpuKey)
	if got, err := f.mr.Get(noteKey); err != nil || got != "gpu: B200" {
		t.Fatalf("redis %s after refresh = (%q, %v), want %q", noteKey, got, err, "gpu: B200")
	}
	l, ok := leaseOf(t, a, gpuKey)
	if !ok || l.Note != "gpu: B200" {
		t.Fatalf("lease after refresh = (%+v, %v), want Note=%q", l, ok, "gpu: B200")
	}

	// Stale-epoch rejection through refresh(): when Redis holds a strictly newer epoch,
	// refresh() touches neither the lease nor the note key.
	newerLease := l
	newerLease.Epoch = epoch(fmt.Sprintf("%019d-%016x", time.Now().Add(time.Second).UnixNano(), 1))
	newerLease.Note = "newer-edge-note"
	newerJSON, err := json.Marshal(newerLease)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.mr.Set(redisNodeKey(gpuKey), string(newerJSON)); err != nil {
		t.Fatal(err)
	}
	if err := f.mr.Set(noteKey, "newer-edge-note"); err != nil {
		t.Fatal(err)
	}

	n.setNote("stale-refresh-note")
	if !dir.refresh() {
		t.Fatal("refresh returned false, want true")
	}
	gotLease, ok := leaseOf(t, a, gpuKey)
	if !ok || gotLease.Epoch != newerLease.Epoch || gotLease.Note != "newer-edge-note" {
		t.Fatalf("lease after stale refresh = (%+v, %v), want Epoch=%q Note=%q",
			gotLease, ok, newerLease.Epoch, "newer-edge-note")
	}
	if got, err := f.mr.Get(noteKey); err != nil || got != "newer-edge-note" {
		t.Fatalf("redis %s after stale refresh = (%q, %v), want %q", noteKey, got, err, "newer-edge-note")
	}
}
