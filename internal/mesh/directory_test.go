package mesh

import "testing"

// A newer node replaces an older one under the same key, and the older one's
// late unregister leaves the newer one in place.
func TestLocalDirectoryReplaceAndStaleRemove(t *testing.T) {
	t.Parallel()
	d := newLocalDirectory()
	a := &Node{Room: "r", Key: "k"}
	b := &Node{Room: "r", Key: "k"}
	if old := d.put(a); old != nil {
		t.Fatalf("first put replaced %v", old)
	}
	if old := d.put(b); old != a {
		t.Fatalf("second put replaced %v, want the first node", old)
	}
	d.remove(a) // stale: a was replaced
	if got := d.get("r", "k"); got != b {
		t.Fatalf("after stale remove: %v, want the newer node", got)
	}
	d.remove(b)
	if got := d.get("r", "k"); got != nil {
		t.Fatalf("after remove: %v, want offline", got)
	}
	if got := d.inRoom("r"); len(got) != 0 {
		t.Fatalf("empty room lists %v", got)
	}
}

func TestLocalDirectoryInRoom(t *testing.T) {
	t.Parallel()
	d := newLocalDirectory()
	d.put(&Node{Room: "r", Key: "a"})
	d.put(&Node{Room: "r", Key: "b"})
	d.put(&Node{Room: "other", Key: "c"})
	if got := d.inRoom("r"); len(got) != 2 {
		t.Fatalf("inRoom(r) = %d nodes, want 2", len(got))
	}
	if d.get("r", "c") != nil {
		t.Fatal("node of another room found in r")
	}
}
