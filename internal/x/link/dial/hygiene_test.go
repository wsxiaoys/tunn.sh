package dial

import (
	"fmt"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/proto"
)

func TestBackoffJitterBoundsAndDeterminism(t *testing.T) {
	t.Parallel()

	// Non-positive durations are untouched.
	if got := jitterBackoff(0); got != 0 {
		t.Fatalf("jitterBackoff(0) = %v, want 0", got)
	}
	if got := jitterBackoff(-time.Second); got != -time.Second {
		t.Fatalf("jitterBackoff(-1s) = %v, want -1s", got)
	}

	// Default backoffs jitter within ±20% and vary across calls.
	base := time.Second
	lo := time.Duration(float64(base) * 0.8)
	hi := time.Duration(float64(base) * 1.2)
	seen := make(map[time.Duration]struct{})
	for i := 0; i < 64; i++ {
		d := jitterBackoff(base)
		if d < lo || d > hi {
			t.Fatalf("jitterBackoff(%v) = %v, outside [%v, %v]", base, d, lo, hi)
		}
		seen[d] = struct{}{}
	}
	if len(seen) < 2 {
		t.Fatalf("jitterBackoff produced only %d distinct value(s), expected variation", len(seen))
	}

	// Runner default schedules stay within ±20% of their defaults.
	rDefault := &runner{}
	for i := 0; i < 32; i++ {
		d, ok := rDefault.coldStartRetry(syscall.ECONNREFUSED, 0)
		if !ok {
			t.Fatal("coldStartRetry(ECONNREFUSED, 0) = false, want true")
		}
		want := defaultColdStartBackoff[0]
		if d < want*4/5 || d > want*6/5 {
			t.Fatalf("coldStartRetry = %v, outside ±20%% of %v", d, want)
		}

		ud := rDefault.upgradeBackoff(0)
		uWant := DefaultUpgradeBackoff[0]
		if ud < uWant*4/5 || ud > uWant*6/5 {
			t.Fatalf("upgradeBackoff = %v, outside ±20%% of %v", ud, uWant)
		}

		dd := rDefault.degradeBackoff(0)
		dWant := DefaultDegradeBackoff[0]
		if dd < dWant*4/5 || dd > dWant*6/5 {
			t.Fatalf("degradeBackoff = %v, outside ±20%% of %v", dd, dWant)
		}
	}

	// Explicit custom backoff overrides remain deterministic.
	rCustom := &runner{
		cfg: Config{
			ColdStartBackoff: []time.Duration{17 * time.Millisecond},
			UpgradeBackoff:   []time.Duration{23 * time.Millisecond},
			DegradeBackoff:   []time.Duration{29 * time.Millisecond},
		},
	}
	for i := 0; i < 16; i++ {
		if d, ok := rCustom.coldStartRetry(syscall.ECONNREFUSED, 0); !ok || d != 17*time.Millisecond {
			t.Fatalf("custom coldStartRetry = (%v, %v), want (17ms, true)", d, ok)
		}
		if d := rCustom.upgradeBackoff(0); d != 23*time.Millisecond {
			t.Fatalf("custom upgradeBackoff = %v, want 23ms", d)
		}
		if d := rCustom.degradeBackoff(0); d != 29*time.Millisecond {
			t.Fatalf("custom degradeBackoff = %v, want 29ms", d)
		}
	}
}

func TestCacheConcurrentWritesPreserveAllEntries(t *testing.T) {
	t.Parallel()
	const workers = 16

	t.Run("peerCache", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "peers.json")
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(i int) {
				defer wg.Done()
				c := &peerCache{path: path}
				key := peerCacheKey("relay", fmt.Sprintf("node-%d", i))
				c.put(key, peerCacheEntry{
					Candidates: []proto.Candidate{{Type: "host", Host: "10.0.0.1", Port: 4000 + i}},
					HostKey:    fmt.Sprintf("key-%d", i),
				})
			}(i)
		}
		wg.Wait()

		c := &peerCache{path: path}
		now := time.Now()
		for i := 0; i < workers; i++ {
			key := peerCacheKey("relay", fmt.Sprintf("node-%d", i))
			e, ok := c.get(key, now)
			if !ok {
				t.Fatalf("missing peerCache entry for %q after concurrent puts", key)
			}
			if e.HostKey != fmt.Sprintf("key-%d", i) {
				t.Fatalf("entry %q HostKey = %q, want %q", key, e.HostKey, fmt.Sprintf("key-%d", i))
			}
		}
	})

	t.Run("natCache", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "nat.json")
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(i int) {
				defer wg.Done()
				c := &natCache{path: path}
				key := natCacheKey(fmt.Sprintf("fp-%d", i), "p1", "p2")
				c.put(key, natCacheCone)
			}(i)
		}
		wg.Wait()

		c := &natCache{path: path}
		now := time.Now()
		for i := 0; i < workers; i++ {
			key := natCacheKey(fmt.Sprintf("fp-%d", i), "p1", "p2")
			e, ok := c.get(key, now)
			if !ok || e.Class != natCacheCone {
				t.Fatalf("missing or wrong natCache entry for %q: (%+v, %v)", key, e, ok)
			}
		}
	})

	t.Run("ticketCache", func(t *testing.T) {
		t.Parallel()
		path := filepath.Join(t.TempDir(), "ticket.json")
		var wg sync.WaitGroup
		wg.Add(workers)
		for i := 0; i < workers; i++ {
			go func(i int) {
				defer wg.Done()
				k := fmt.Sprintf("node-key-%d", i)
				c := &ticketCache{path: path, key: k}
				c.save(ticketFile{
					Entries: map[string]ticketEntry{
						k: {Ticket: []byte(fmt.Sprintf("t-%d", i)), State: []byte(fmt.Sprintf("s-%d", i))},
					},
				})
			}(i)
		}
		wg.Wait()

		c := &ticketCache{path: path}
		f := c.load()
		for i := 0; i < workers; i++ {
			k := fmt.Sprintf("node-key-%d", i)
			e, ok := f.Entries[k]
			if !ok {
				t.Fatalf("missing ticketCache entry for %q after concurrent saves", k)
			}
			if string(e.Ticket) != fmt.Sprintf("t-%d", i) || string(e.State) != fmt.Sprintf("s-%d", i) {
				t.Fatalf("entry %q = %+v, want t-%d/s-%d", k, e, i, i)
			}
		}
	})
}
