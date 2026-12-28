package mesh

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

const presenceHostKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIPresenceHostKeyForTests"

// connectGPU connects key to m as a node with a host key, as `tunn connect`
// says hello, and waits until its lease names m.
func connectGPU(t *testing.T, m *Mesh, key string) *fakeNode {
	t.Helper()
	n := connectHello(t, m, key, proto.Msg{Type: proto.TypeHello, Platform: "linux/arm64", Shell: "zsh",
		HostKey: presenceHostKey, Streams: []string{proto.StreamSSH, proto.StreamPunch}})
	edgeID := m.nodes.(*redisDirectory).edgeID
	waitFor(t, "lease registered", func() bool { l, ok := leaseOf(t, m, key); return ok && l.EdgeID == edgeID })
	return n
}

func onlineNames(m *Mesh, room string) []string {
	var names []string
	for _, n := range m.Online(room) {
		names = append(names, n.Name)
	}
	return names
}

func waitOnlineNames(t *testing.T, m *Mesh, room string, want ...string) {
	t.Helper()
	waitFor(t, fmt.Sprintf("online = %v", want), func() bool {
		return slices.Equal(onlineNames(m, room), want)
	})
}

// fencePubSub publishes a sentinel live event from `from` and waits until `to`
// has received and processed it on tunn:events. Because Redis pub/sub is FIFO
// and redisBus handles messages synchronously in arrival order, returning from
// fencePubSub guarantees `to` has already processed every event published
// before it, without advancing `to`'s Generation.
func fencePubSub(t *testing.T, from, to *Mesh) {
	t.Helper()
	sentinel := fmt.Sprintf("fence-%s-%d", t.Name(), time.Now().UnixNano())
	done := make(chan struct{}, 1)
	to.OnRoomChanged(func(roomID string) {
		if roomID == sentinel {
			select {
			case done <- struct{}{}:
			default:
			}
		}
	})
	from.events.(*redisBus).liveChanged(sentinel, "")
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for pubsub fence %s", sentinel)
	}
}

// A node registered on edge B is online on edge A with what its hello said —
// host key, platform, shell, stream kinds — under its room name, next to A's
// own nodes; a clean disconnect (node.offline) takes it out of A's view.
func TestPresenceRemoteNodeOnline(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	gpu, mac := f.addNode(t, a, "gpu"), f.addNode(t, a, "mac")
	connectNode(t, a, mac) // held by a itself
	gen := a.Generation()
	n := connectGPU(t, b, gpu)

	waitOnlineNames(t, a, f.room, "gpu", "mac")
	if a.Generation() == gen {
		t.Fatal("a's watchers were not woken by b's node.online")
	}
	got := a.Online(f.room)[0]
	if got.Key != gpu || got.HostKey != presenceHostKey || got.Platform != "linux/arm64" || got.Shell != "zsh" ||
		!sameKeys(got.Kinds, proto.StreamSSH, proto.StreamPunch) || got.Since.IsZero() {
		t.Fatalf("a's view of b's node = %+v", got)
	}
	if on := a.Online(f.room)[1]; on.Name != "mac" || on.Shell != "herdr" {
		t.Fatalf("a's own node = %+v", on)
	}
	// Both directions: b shows its own node from its tunnel, and a's.
	waitOnlineNames(t, b, f.room, "gpu", "mac")
	if on := b.Online(f.room); on[0].HostKey != presenceHostKey || on[1].Shell != "herdr" {
		t.Fatalf("b's view = %+v", on)
	}

	n.sess.Close()
	waitOnlineNames(t, a, f.room, "mac")
}

// A key that is no longer a member of the room is not shown, even while the
// other edge's node.offline has not arrived: membership gates the view.
func TestPresenceRevokedMemberDisappears(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	gpu := f.addNode(t, a, "gpu")
	connectGPU(t, b, gpu)
	waitOnlineNames(t, a, f.room, "gpu")

	// Keep the entry in a's view: only the membership check may hide it.
	ad := a.nodes.(*redisDirectory)
	l, _ := leaseOf(t, a, gpu)
	if err := a.RemoveNode(f.room, "gpu"); err != nil {
		t.Fatal(err)
	}
	ad.nodeOnline(gpu, l)
	if on := a.Online(f.room); len(on) != 0 {
		t.Fatalf("revoked node still online on a: %+v", on)
	}
}

// An edge that subscribes after a node went online elsewhere learns of it by
// the resync on subscribe (no replay on pub/sub), and a resync drops an
// entry whose lease is gone: an edge that died without node.offline.
func TestPresenceResyncFromLeases(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	b := f.edge(t, "b")
	gpu := f.addNode(t, b, "gpu")
	connectGPU(t, b, gpu)

	c := f.edge(t, "c") // subscribes after gpu's node.online
	waitOnlineNames(t, c, f.room, "gpu")
	if on := c.Online(f.room)[0]; on.HostKey != presenceHostKey {
		t.Fatalf("c's resynced view = %+v", on)
	}

	// A phantom: another edge's node.online without a lease behind it.
	cd := c.nodes.(*redisDirectory)
	phantom := f.addNode(t, b, "ghost")
	cd.nodeOnline(phantom, nodeLease{EdgeID: "dead", EdgeAddr: "dead.internal:7443", Epoch: newEpoch(), Room: f.room})
	waitOnlineNames(t, c, f.room, "ghost", "gpu")
	cd.resyncPresence()
	if got := onlineNames(c, f.room); !slices.Equal(got, []string{"gpu"}) {
		t.Fatalf("after resync online = %v, want [gpu]", got)
	}

	// A lost subscription fails closed: the view is empty until a resync.
	cd.clearPresence()
	if got := onlineNames(c, f.room); len(got) != 0 {
		t.Fatalf("after clear online = %v, want none", got)
	}
}

// Only nodes this edge could splice to are shown: an edge without an
// inter-edge address keeps no view (such a node is offline there),
// and a node held by an edge without one is not shown elsewhere.
func TestPresenceNeedsInterEdgeAddresses(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b, noAddr := f.edge(t, "a"), f.edge(t, "b"), f.edgeAt(t, "n", "")
	gpu, mac := f.addNode(t, a, "gpu"), f.addNode(t, a, "mac")
	connectGPU(t, b, gpu)
	connectGPU(t, noAddr, mac)
	waitOnlineNames(t, a, f.room, "gpu")
	fencePubSub(t, noAddr, a)
	if got := onlineNames(a, f.room); !slices.Equal(got, []string{"gpu"}) {
		t.Fatalf("a online = %v, want [gpu] (mac's edge has no address)", got)
	}
	fencePubSub(t, b, noAddr)
	if got := onlineNames(noAddr, f.room); !slices.Equal(got, []string{"mac"}) {
		t.Fatalf("edge without an address online = %v, want only its own [mac]", got)
	}
}

// A node that moves from edge B to edge A is shown once on A, from its local
// tunnel, and stays online there when B's late node.offline arrives.
func TestPresenceNodeMovesHere(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	gpu := f.addNode(t, a, "gpu")
	old := connectGPU(t, b, gpu)
	waitOnlineNames(t, a, f.room, "gpu")
	connectGPU(t, a, gpu)
	waitKickAndUnregister(t, old, "replaced by a newer connection with the same key")
	if b.node(f.room, gpu) != nil {
		t.Fatal("b did not drop its tunnel")
	}
	fencePubSub(t, b, a)
	if got := onlineNames(a, f.room); !slices.Equal(got, []string{"gpu"}) {
		t.Fatalf("a online = %v, want [gpu] once", got)
	}
	if a.node(f.room, gpu) == nil {
		t.Fatal("a lost the moved node")
	}
	waitOnlineNames(t, b, f.room, "gpu") // b now shows a's registration
}

// The in-process backend has no other edges: Online is the local tunnels.
func TestPresenceLocalBackend(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	connectNode(t, f.m, f.gpu)
	waitOnline(t, f.m, f.room, 1)
	if f.m.nodes.elsewhere(f.room) != nil || f.m.nodes.forget(f.gpu, newEpoch()) {
		t.Fatal("local directory has a presence view")
	}
}

// A splice the holding edge answers offline drops the node from the caller
// edge's view: the moment this edge learns its entry is a phantom.
func TestPresenceForgottenOnSpliceOffline(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	gpu := f.addNode(t, a.m, "gpu")
	connectGPU(t, b.m, gpu)
	waitOnlineNames(t, a.m, f.room, "gpu")

	// b loses the tunnel without a clean disconnect: lease and a's entry stay.
	b.m.nodes.(*redisDirectory).local.remove(b.m.node(f.room, gpu))
	tg, err := a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || tg.node != nil {
		t.Fatalf("resolve on a: %+v, %v; want a remote target", tg, err)
	}
	if _, err := a.m.Open(context.Background(), tg, proto.StreamSSH); !errors.Is(err, ErrOffline) {
		t.Fatalf("open = %v; want ErrOffline", err)
	}
	if got := onlineNames(a.m, f.room); len(got) != 0 {
		t.Fatalf("a online after an offline splice = %v, want none", got)
	}
}

// Another edge's node.online older than this edge's own registration of the
// node (still in flight when the node reconnected here) is not recorded, so
// it cannot resurface as a phantom once the local tunnel ends.
func TestPresenceIgnoresOlderRegistrationThanLocal(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edge(t, "a")
	gpu := f.addNode(t, a, "gpu")
	stale := nodeLease{EdgeID: "b", EdgeAddr: "b.internal:7443", Epoch: newEpoch(), Room: f.room}
	n := connectGPU(t, a, gpu)
	if a.nodes.(*redisDirectory).nodeOnline(gpu, stale) {
		t.Fatal("recorded a registration older than the local one")
	}
	n.sess.Close()
	waitOnlineNames(t, a, f.room)
}

// The lease carries the holding edge's region: a node held by edge B shows
// B's id and region on A (from the lease) and on B (its own identity); a
// node held by an edge without a region shows none, and its lease has no
// "region" field at all.
func TestPresenceLeaseCarriesRegion(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.edgeIn(t, "a", "a.internal:7443", "")
	b := f.edgeIn(t, "b", "b.internal:7443", "sin")
	gpu, mac := f.addNode(t, a, "gpu"), f.addNode(t, a, "mac")
	connectGPU(t, b, gpu)
	connectLeased(t, a, mac)

	if l, ok := leaseOf(t, a, gpu); !ok || l.EdgeID != "b" || l.Region != "sin" {
		t.Fatalf("gpu's lease = %+v, %v; want held by b in sin", l, ok)
	}
	if raw, _ := f.mr.Get(redisNodeKey(mac)); strings.Contains(raw, `"region"`) {
		t.Fatalf("lease of an edge without a region = %s; want no region field", raw)
	}
	for name, m := range map[string]*Mesh{"a": a, "b": b} {
		waitOnlineNames(t, m, f.room, "gpu", "mac")
		on := m.Online(f.room)
		if on[0].EdgeID != "b" || on[0].Region != "sin" || on[1].EdgeID != "a" || on[1].Region != "" {
			t.Errorf("%s's view = gpu %s/%q, mac %s/%q; want gpu b/sin, mac a/none",
				name, on[0].EdgeID, on[0].Region, on[1].EdgeID, on[1].Region)
		}
	}
}

// The periodic resync drops a phantom on its own: an edge that dies without
// publishing node.offline leaves its nodes in a sibling's presence view, and
// the timer rebuilds the view from the live leases, so once its leases are
// gone the sibling reads them offline without a reconnect or a splice.
func TestPresencePeriodicResyncDropsPhantom(t *testing.T) {
	old := presenceResyncInterval
	presenceResyncInterval = 50 * time.Millisecond
	t.Cleanup(func() { presenceResyncInterval = old })

	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	gpu := f.addNode(t, a, "gpu")
	connectGPU(t, a, gpu)
	waitOnlineNames(t, b, f.room, "gpu") // b sees a's node

	// a crashes ungracefully: its lease is gone, but no node.offline was
	// published. b's view must drop the phantom within a few ticks.
	f.mr.Del(redisNodeKey(gpu))
	waitOnlineNames(t, b, f.room)
}

func TestRedisNodeRegistrationAndHoldsNode(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.edge(t, "a"), f.edge(t, "b")
	gpu := f.addNode(t, a, "gpu")

	if a.HoldsNode(f.room, gpu) {
		t.Fatal("HoldsNode before connect = true, want false")
	}
	if a.NodeAttachable(f.room, gpu) || b.NodeAttachable(f.room, gpu) {
		t.Fatal("NodeAttachable before connect = true, want false")
	}
	if reg, ok := a.NodeRegistration(f.room, gpu); ok || reg != "" {
		t.Fatalf("NodeRegistration before connect = (%q, %v), want (\"\", false)", reg, ok)
	}

	// Connect on b: b holds it locally, a sees it remotely via presence + lease.
	n1 := connectGPU(t, b, gpu)
	waitOnlineNames(t, a, f.room, "gpu")
	if !b.HoldsNode(f.room, gpu) {
		t.Fatal("b.HoldsNode = false, want true")
	}
	if a.HoldsNode(f.room, gpu) {
		t.Fatal("a.HoldsNode = true, want false")
	}
	if !b.NodeAttachable(f.room, gpu) {
		t.Fatal("b.NodeAttachable = false, want true")
	}
	if !a.NodeAttachable(f.room, gpu) {
		t.Fatal("a.NodeAttachable = false, want true")
	}
	if a.NodeAttachable("other-room", gpu) {
		t.Fatal("wrong-room NodeAttachable = true, want false")
	}
	reg1, ok := a.NodeRegistration(f.room, gpu)
	if !ok || reg1 == "" {
		t.Fatalf("a.NodeRegistration = (%q, %v), want non-empty, true", reg1, ok)
	}
	if regB, ok := b.NodeRegistration(f.room, gpu); !ok || regB != reg1 {
		t.Fatalf("b.NodeRegistration = (%q, %v), want (%q, true)", regB, ok, reg1)
	}
	if reg, ok := a.NodeRegistration("other-room", gpu); ok || reg != "" {
		t.Fatalf("wrong-room NodeRegistration = (%q, %v), want (\"\", false)", reg, ok)
	}
	// Target.LeaseEpoch is empty for a local target and equals the lease epoch for a remote target.
	tLocal, err := b.Resolve(f.admin, "gpu")
	if err != nil {
		t.Fatalf("b.Resolve: %v", err)
	}
	if got := tLocal.LeaseEpoch(); got != "" {
		t.Fatalf("local Target.LeaseEpoch() = %q, want \"\"", got)
	}
	tRemote, err := a.Resolve(f.admin, "gpu")
	if err != nil {
		t.Fatalf("a.Resolve: %v", err)
	}
	if got := tRemote.LeaseEpoch(); got != reg1 {
		t.Fatalf("remote Target.LeaseEpoch() = %q, want %q", got, reg1)
	}

	// Lease-only (presence cleared) still reports the lease epoch.
	rawLease, err := f.mr.Get(redisNodeKey(gpu))
	if err != nil {
		t.Fatal(err)
	}
	a.nodes.(*redisDirectory).clearPresence()
	if reg, ok := a.NodeRegistration(f.room, gpu); !ok || reg != reg1 {
		t.Fatalf("lease-only NodeRegistration = (%q, %v), want (%q, true)", reg, ok, reg1)
	}

	// Reconnect on b produces a strictly newer registration token.
	n1.sess.Close()
	waitFor(t, "b drops n1", func() bool { return !b.HoldsNode(f.room, gpu) && !f.mr.Exists(redisNodeKey(gpu)) })
	n2 := connectGPU(t, b, gpu)
	waitOnlineNames(t, a, f.room, "gpu")
	reg2, ok := a.NodeRegistration(f.room, gpu)
	if !ok || reg2 == "" || reg2 == reg1 {
		t.Fatalf("reattach NodeRegistration = (%q, %v), want distinct from %q", reg2, ok, reg1)
	}

	// Presence-only phantom (lease deleted from Redis) still reports reg2.
	f.mr.Del(redisNodeKey(gpu))
	if reg, ok := a.NodeRegistration(f.room, gpu); !ok || reg != reg2 {
		t.Fatalf("presence-only phantom NodeRegistration = (%q, %v), want (%q, true)", reg, ok, reg2)
	}

	// Stale lease naming this edge (b) while b does not hold it is ignored.
	n2.sess.Close()
	waitFor(t, "b drops n2", func() bool { return !b.HoldsNode(f.room, gpu) && !f.mr.Exists(redisNodeKey(gpu)) })
	waitOnlineNames(t, a, f.room)
	if a.NodeAttachable(f.room, gpu) || b.NodeAttachable(f.room, gpu) {
		t.Fatal("NodeAttachable after disconnect = true, want false")
	}
	if err := f.mr.Set(redisNodeKey(gpu), rawLease); err != nil {
		t.Fatal(err)
	}
	if b.NodeAttachable(f.room, gpu) {
		t.Fatal("self-naming stale lease NodeAttachable = true, want false")
	}
	if reg, ok := b.NodeRegistration(f.room, gpu); ok || reg != "" {
		t.Fatalf("self-naming stale lease NodeRegistration = (%q, %v), want (\"\", false)", reg, ok)
	}
	// Remote edge a resolving against the stale lease gets its stale epoch.
	tStale, err := a.Resolve(f.admin, "gpu")
	if err != nil {
		t.Fatalf("a.Resolve stale lease: %v", err)
	}
	if got := tStale.LeaseEpoch(); got != reg1 {
		t.Fatalf("stale Target.LeaseEpoch() = %q, want %q", got, reg1)
	}
}

// ── Node note caching and atomic lease updates (folded from notes_test.go) ──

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
	gpuKey := f.addNode(t, a, "gpu")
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

func TestRedisAtomicNoteUpdateAndStaleEpoch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name         string
		updatedNote  string
		staleNote    string
		wantStaleRet bool
		apply        func(a *Mesh, n *Node) bool
	}{
		{
			name:         "updateLease",
			updatedNote:  "gpu: H100",
			staleNote:    "stale-edge-note",
			wantStaleRet: false,
			apply:        func(a *Mesh, n *Node) bool { return a.nodes.updateLease(n) },
		},
		{
			name:         "refresh",
			updatedNote:  "gpu: B200",
			staleNote:    "stale-refresh-note",
			wantStaleRet: true,
			apply:        func(a *Mesh, _ *Node) bool { return a.nodes.(*redisDirectory).refresh() },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newRedisFleet(t)
			a := f.edge(t, "a")
			gpuKey := f.addNode(t, a, "gpu")
			_ = connectHello(t, a, gpuKey, proto.Msg{
				Type: proto.TypeHello, Version: proto.Version, Platform: "linux/amd64", Note: "gpu: A100",
			})
			n := a.nodes.get(f.room, gpuKey)
			if n == nil {
				t.Fatal("node not registered in local directory")
			}

			n.setNote(tc.updatedNote)
			if !tc.apply(a, n) {
				t.Fatalf("%s returned false, want true", tc.name)
			}
			noteKey := redisNodeNoteKey(gpuKey)
			if got, err := f.mr.Get(noteKey); err != nil || got != tc.updatedNote {
				t.Fatalf("redis %s = (%q, %v), want %q", noteKey, got, err, tc.updatedNote)
			}
			l, ok := leaseOf(t, a, gpuKey)
			if !ok || l.Note != tc.updatedNote {
				t.Fatalf("lease = (%+v, %v), want Note=%q", l, ok, tc.updatedNote)
			}

			// Strictly newer epoch in Redis rejects stale writes to both lease and note key.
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

			n.setNote(tc.staleNote)
			if got := tc.apply(a, n); got != tc.wantStaleRet {
				t.Fatalf("%s(stale) = %v, want %v", tc.name, got, tc.wantStaleRet)
			}
			if gotLease, ok := leaseOf(t, a, gpuKey); !ok || gotLease.Epoch != newerLease.Epoch || gotLease.Note != "newer-edge-note" {
				t.Fatalf("lease after stale %s = (%+v, %v), want Epoch=%q Note=newer-edge-note", tc.name, gotLease, ok, newerLease.Epoch)
			}
			if got, err := f.mr.Get(noteKey); err != nil || got != "newer-edge-note" {
				t.Fatalf("redis %s after stale %s = (%q, %v), want newer-edge-note", noteKey, tc.name, got, err)
			}
		})
	}
}
