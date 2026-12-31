package mesh

import (
	"fmt"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func TestLocalDirectoryCacheOfflineDisabled(t *testing.T) {
	t.Parallel()
	d := newLocalDirectory(false)
	if d.seenAt != nil || d.lastNote != nil {
		t.Fatalf("cacheOffline=false initialized maps: seenAt=%v lastNote=%v", d.seenAt, d.lastNote)
	}

	n := &Node{Room: "r", Key: "k1"}
	n.setNote("workstation note")
	d.put(n)
	d.setLastNote("k1", "updated note")
	d.remove(n)
	d.moveLastNote("k1", "k2", "migrated note")
	d.delLastNote("k2")
	d.delLastSeen("k1")

	if len(d.seenAt) != 0 || d.seenAt != nil {
		t.Fatalf("seenAt populated when cacheOffline=false: %v", d.seenAt)
	}
	if len(d.lastNote) != 0 || d.lastNote != nil {
		t.Fatalf("lastNote populated when cacheOffline=false: %v", d.lastNote)
	}
	if _, ok := d.lastSeen("k1"); ok {
		t.Fatal("lastSeen(k1) = true when cacheOffline=false")
	}
	if got := d.lastNotes([]string{"k1", "k2"}); len(got) != 0 {
		t.Fatalf("lastNotes = %v when cacheOffline=false, want empty", got)
	}
}

func TestLocalDirectoryOfflineTTLAndDisconnectRefresh(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	d := newLocalDirectory(true)
	d.nowFn = func() time.Time { return now }

	// Connect with a note, stay connected for 20d, then disconnect:
	// disconnect refreshes note TTL (like Redis EXPIRE) and records seenAt.
	n := &Node{Room: "r", Key: "k1"}
	n.setNote("training box")
	d.put(n)
	now = now.Add(20 * 24 * time.Hour)
	d.remove(n)

	// 1s before lastSeenTTL (24h): seenAt is still valid.
	now = now.Add(lastSeenTTL - time.Second)
	if _, ok := d.lastSeen("k1"); !ok {
		t.Fatal("lastSeen(k1) expired before 24h TTL")
	}
	// At lastSeenTTL (24h): seenAt expires and is pruned.
	now = now.Add(time.Second)
	if _, ok := d.lastSeen("k1"); ok {
		t.Fatal("lastSeen(k1) still present at 24h TTL")
	}
	if _, exists := d.seenAt["k1"]; exists {
		t.Fatal("expired seenAt entry was not pruned on read")
	}

	// Note TTL was refreshed at disconnect (24h ago), so 29d-1s later it is still valid.
	now = now.Add(noteCacheTTL - lastSeenTTL - time.Second)
	if got := d.lastNotes([]string{"k1"})["k1"]; got != "training box" {
		t.Fatalf("lastNotes(k1) before 30d TTL = %q, want %q", got, "training box")
	}
	// At 30d from disconnect: note expires and is pruned.
	now = now.Add(time.Second)
	if got := d.lastNotes([]string{"k1"}); len(got) != 0 {
		t.Fatalf("lastNotes(k1) at 30d TTL = %v, want empty", got)
	}
	if _, exists := d.lastNote["k1"]; exists {
		t.Fatal("expired lastNote entry was not pruned on read")
	}

	// moveLastNote must not migrate an expired note.
	d.setLastNote("old", "stale note")
	now = now.Add(noteCacheTTL)
	d.moveLastNote("old", "new", "")
	if got := d.lastNotes([]string{"old", "new"}); len(got) != 0 {
		t.Fatalf("moveLastNote migrated expired note: %v", got)
	}

	// remove must not resurrect a note that delLastNote already deleted (e.g. kick+prune race).
	n2 := &Node{Room: "r", Key: "k2"}
	n2.setNote("ephemeral box")
	d.put(n2)
	d.delLastNote("k2")
	d.remove(n2)
	if got := d.lastNotes([]string{"k2"}); len(got) != 0 {
		t.Fatalf("remove resurrected deleted note: %v", got)
	}
}

func TestLocalDirectoryOfflineCapPrunesExpiredBeforeOldest(t *testing.T) {
	t.Parallel()

	t.Run("seenAt_small_cap_prunes_expired_first", func(t *testing.T) {
		t.Parallel()
		base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		now := base
		d := newLocalDirectory(true)
		d.maxOffline = 4
		d.nowFn = func() time.Time { return now }

		// Insert 2 entries at base, then advance 23h and insert 2 fresher entries.
		for _, k := range []string{"exp1", "exp2"} {
			n := &Node{Room: "r", Key: k}
			d.put(n)
			d.remove(n)
			now = now.Add(time.Second)
		}
		now = base.Add(23 * time.Hour)
		for _, k := range []string{"fresh1", "fresh2"} {
			n := &Node{Room: "r", Key: k}
			d.put(n)
			d.remove(n)
			now = now.Add(time.Minute)
		}

		// Advance past base+24h so exp1/exp2 are expired while fresh1/fresh2 are not.
		now = base.Add(24*time.Hour + time.Minute)
		nNew := &Node{Room: "r", Key: "fresh3"}
		d.put(nNew)
		d.remove(nNew)

		// Expired entries pruned first: fresh1, fresh2, fresh3 all survive.
		if len(d.seenAt) != 3 {
			t.Fatalf("len(seenAt) = %d, want 3 (2 expired pruned)", len(d.seenAt))
		}
		for _, k := range []string{"fresh1", "fresh2", "fresh3"} {
			if _, ok := d.lastSeen(k); !ok {
				t.Fatalf("unexpired key %q was unexpectedly evicted", k)
			}
		}

		// Fill to cap (4) and insert one more: oldest unexpired (fresh1) must be evicted.
		now = now.Add(time.Minute)
		n4 := &Node{Room: "r", Key: "fresh4"}
		d.put(n4)
		d.remove(n4)
		now = now.Add(time.Minute)
		n5 := &Node{Room: "r", Key: "fresh5"}
		d.put(n5)
		d.remove(n5)

		if len(d.seenAt) != 4 {
			t.Fatalf("len(seenAt) = %d, want 4", len(d.seenAt))
		}
		if _, ok := d.lastSeen("fresh1"); ok {
			t.Fatal("oldest unexpired key fresh1 should have been evicted")
		}
		for _, k := range []string{"fresh2", "fresh3", "fresh4", "fresh5"} {
			if _, ok := d.lastSeen(k); !ok {
				t.Fatalf("key %q missing after oldest eviction", k)
			}
		}
	})

	t.Run("lastNote_small_cap_prunes_expired_first", func(t *testing.T) {
		t.Parallel()
		base := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
		now := base
		d := newLocalDirectory(true)
		d.maxOffline = 4
		d.nowFn = func() time.Time { return now }

		d.setLastNote("exp1", "n1")
		now = now.Add(time.Second)
		d.setLastNote("exp2", "n2")
		now = base.Add(29 * 24 * time.Hour)
		d.setLastNote("fresh1", "f1")
		now = now.Add(time.Minute)
		d.setLastNote("fresh2", "f2")

		now = base.Add(30*24*time.Hour + time.Minute)
		d.setLastNote("fresh3", "f3")
		if len(d.lastNote) != 3 {
			t.Fatalf("len(lastNote) = %d, want 3 (2 expired pruned)", len(d.lastNote))
		}
		notes := d.lastNotes([]string{"fresh1", "fresh2", "fresh3"})
		if len(notes) != 3 {
			t.Fatalf("unexpired notes lost: %v", notes)
		}

		now = now.Add(time.Minute)
		d.setLastNote("fresh4", "f4")
		now = now.Add(time.Minute)
		d.setLastNote("fresh5", "f5")
		if len(d.lastNote) != 4 {
			t.Fatalf("len(lastNote) = %d, want 4", len(d.lastNote))
		}
		if got := d.lastNotes([]string{"fresh1"})["fresh1"]; got != "" {
			t.Fatalf("oldest note fresh1 should have been evicted, got %q", got)
		}
		for _, k := range []string{"fresh2", "fresh3", "fresh4", "fresh5"} {
			if got := d.lastNotes([]string{k})[k]; got == "" {
				t.Fatalf("note %q missing after oldest eviction", k)
			}
		}
	})

	t.Run("default_4096_cap_enforced", func(t *testing.T) {
		t.Parallel()
		now := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
		d := newLocalDirectory(true)
		d.nowFn = func() time.Time { return now }

		const total = localOfflineCap + 50
		for i := range total {
			k := fmt.Sprintf("node-%05d", i)
			now = now.Add(time.Millisecond)
			n := &Node{Room: "r", Key: k}
			n.setNote(fmt.Sprintf("note-%05d", i))
			d.put(n)
			d.remove(n)
		}
		if len(d.seenAt) != localOfflineCap {
			t.Fatalf("len(seenAt) = %d, want %d", len(d.seenAt), localOfflineCap)
		}
		if len(d.lastNote) != localOfflineCap {
			t.Fatalf("len(lastNote) = %d, want %d", len(d.lastNote), localOfflineCap)
		}
		if _, ok := d.lastSeen("node-00000"); ok {
			t.Fatal("oldest seenAt entry node-00000 should have been evicted")
		}
		if _, ok := d.lastSeen(fmt.Sprintf("node-%05d", total-1)); !ok {
			t.Fatal("newest seenAt entry missing")
		}
		if got := d.lastNotes([]string{"node-00000"})["node-00000"]; got != "" {
			t.Fatalf("oldest lastNote entry node-00000 should have been evicted, got %q", got)
		}
		newestKey := fmt.Sprintf("node-%05d", total-1)
		if got := d.lastNotes([]string{newestKey})[newestKey]; got == "" {
			t.Fatal("newest lastNote entry missing")
		}
	})
}

func TestMeshDelLastSeenOnLifecycleMutations(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	dir := f.m.nodes.(*localDirectory)

	disconnectWithNote := func(key, note string) {
		t.Helper()
		fn := connectHello(t, f.m, key, proto.Msg{
			Type:     proto.TypeHello,
			Platform: "linux/amd64",
			Note:     note,
			Streams:  []string{proto.StreamSSH},
		})
		waitOnline(t, f.m, f.room, 1)
		_ = fn.sess.Close()
		waitOnline(t, f.m, f.room, 0)
		if _, ok := f.m.nodes.lastSeen(key); !ok {
			t.Fatalf("expected lastSeen(%s) after disconnect", key)
		}
	}

	// 1. RemoveNode clears lastSeen and lastNote.
	disconnectWithNote(f.gpu, "gpu note")
	if err := f.m.RemoveNode(f.room, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.m.nodes.lastSeen(f.gpu); ok {
		t.Fatal("lastSeen(gpu) still set after RemoveNode")
	}
	if got := f.m.LastNotes([]string{f.gpu})[f.gpu]; got != "" {
		t.Fatalf("LastNotes(gpu) after RemoveNode = %q, want empty", got)
	}

	// 2. RotateNodeKey clears oldKey's lastSeen and moves lastNote.
	disconnectWithNote(f.mac, "mac note")
	rotatedMac := newKey(t)
	if _, err := f.m.RotateNodeKey(f.room, f.mac, rotatedMac); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.m.nodes.lastSeen(f.mac); ok {
		t.Fatal("lastSeen(old mac) still set after RotateNodeKey")
	}
	if got := f.m.LastNotes([]string{rotatedMac})[rotatedMac]; got != "mac note" {
		t.Fatalf("LastNotes(rotatedMac) = %q, want %q", got, "mac note")
	}

	// 3. EnrollNode rotation clears oldKey's lastSeen.
	hostKey := newKey(t)
	legacyKey := newKey(t)
	if _, err := f.m.EnrollNode(f.room, legacyKey, store.EnrollNodeOptions{
		Name:    "legacy",
		HostKey: hostKey,
	}); err != nil {
		t.Fatal(err)
	}
	disconnectWithNote(legacyKey, "legacy note")
	rBefore, _, _ := f.m.Store.Room(f.room)
	if _, err := f.m.EnrollNode(f.room, hostKey, store.EnrollNodeOptions{
		ExpectedRev:           rBefore.Rev,
		HostKey:               hostKey,
		SuffixOnClash:         true,
		RotateMatchingHostKey: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.m.nodes.lastSeen(legacyKey); ok {
		t.Fatal("lastSeen(legacyKey) still set after EnrollNode rotation")
	}

	// 4. PruneExpiredNodes clears expired node's lastSeen and lastNote.
	ephKey := newKey(t)
	exp := time.Now().UTC().Add(20 * time.Millisecond)
	if _, err := f.m.EnrollNode(f.room, ephKey, store.EnrollNodeOptions{
		Name:      "expired-box",
		ExpiresAt: &exp,
	}); err != nil {
		t.Fatal(err)
	}
	dir.mu.Lock()
	dir.seenAt[ephKey] = time.Now().Add(-5 * time.Minute)
	dir.lastNote[ephKey] = cachedNote{note: "eph note", at: time.Now()}
	dir.mu.Unlock()
	time.Sleep(35 * time.Millisecond)
	pruned, err := f.m.PruneExpiredNodes(f.room)
	if err != nil || len(pruned) != 1 {
		t.Fatalf("PruneExpiredNodes = (%v, %v), want 1 pruned", pruned, err)
	}
	if _, ok := f.m.nodes.lastSeen(ephKey); ok {
		t.Fatal("lastSeen(ephKey) still set after PruneExpiredNodes")
	}
	if got := f.m.LastNotes([]string{ephKey})[ephKey]; got != "" {
		t.Fatalf("LastNotes(ephKey) after PruneExpiredNodes = %q, want empty", got)
	}

	// 5. CloseRoom clears lastSeen and lastNote of remaining room nodes.
	disconnectWithNote(f.cpu, "cpu note")
	if err := f.m.CloseRoom(f.room); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.m.nodes.lastSeen(f.cpu); ok {
		t.Fatal("lastSeen(cpu) still set after CloseRoom")
	}
	if got := f.m.LastNotes([]string{f.cpu})[f.cpu]; got != "" {
		t.Fatalf("LastNotes(cpu) after CloseRoom = %q, want empty", got)
	}
}
