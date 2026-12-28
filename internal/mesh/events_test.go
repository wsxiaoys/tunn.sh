package mesh

import "testing"

// A channel taken from watch is closed by the next publish (take-then-read),
// and the generation advances once per publish.
func TestLocalBusWatch(t *testing.T) {
	t.Parallel()
	var b localBus
	gen := b.generation()
	ch := b.watch()
	if b.watch() != ch {
		t.Fatal("watch before a change returned a different channel")
	}
	select {
	case <-ch:
		t.Fatal("watch channel closed before any change")
	default:
	}
	b.publishAll()
	select {
	case <-ch:
	default:
		t.Fatal("publish did not close the watch channel")
	}
	if b.generation() != gen+1 {
		t.Fatalf("generation %d, want %d", b.generation(), gen+1)
	}
	if next := b.watch(); next == ch {
		t.Fatal("watch after a change returned the closed channel")
	}
}
