package redisretry

import (
	"testing"
	"time"
)

// A run's wait grows to the cap: the jitter's upper bound doubles from Min to
// Max and stays there, and the wait never exceeds Max.
func TestBackoffGrowsToCap(t *testing.T) {
	t.Parallel()
	clock := time.Unix(0, 0)
	p := Policy{Min: time.Second, Max: 8 * time.Second, Window: time.Hour}
	b := p.New()
	b.now = func() time.Time { return clock }
	b.jitter = func(n int64) int64 { return n } // the cap, deterministically

	want := []time.Duration{
		time.Second, 2 * time.Second, 4 * time.Second, 8 * time.Second, 8 * time.Second,
	}
	for i, w := range want {
		got, ok := b.Next()
		if !ok {
			t.Fatalf("attempt %d: gave up, want to keep retrying", i)
		}
		if got != w {
			t.Fatalf("attempt %d: wait = %v, want %v", i, got, w)
		}
	}
}

// A wait is a full-jitter draw inside [0, cap]: never negative, never above
// Max, and never above the cap that has grown so far.
func TestBackoffWaitsAreWithinCap(t *testing.T) {
	t.Parallel()
	p := Policy{Min: 100 * time.Millisecond, Max: 3 * time.Second, Window: time.Hour}
	b := p.New()
	for i := 0; i < 1000; i++ {
		w, ok := b.Next()
		if !ok {
			t.Fatalf("attempt %d: gave up inside the window", i)
		}
		if w < 0 || w > p.Max {
			t.Fatalf("attempt %d: wait %v outside [0, %v]", i, w, p.Max)
		}
	}
}

// A run gives up once its total window has elapsed, and Reset starts it over.
func TestBackoffGivesUpAtWindow(t *testing.T) {
	t.Parallel()
	clock := time.Unix(0, 0)
	p := Policy{Min: time.Second, Max: 8 * time.Second, Window: 30 * time.Second}
	b := p.New()
	b.now = func() time.Time { return clock }

	if _, ok := b.Next(); !ok {
		t.Fatal("gave up before the window elapsed")
	}
	clock = clock.Add(29 * time.Second)
	if _, ok := b.Next(); !ok {
		t.Fatal("gave up a second before the window elapsed")
	}
	clock = clock.Add(2 * time.Second)
	if _, ok := b.Next(); ok {
		t.Fatal("did not give up after the window elapsed")
	}
	b.Reset()
	if _, ok := b.Next(); !ok {
		t.Fatal("did not retry again after Reset")
	}
}

// Two edges failing in the same instant do not wait the same time: the waits
// are independently jittered, so the schedules diverge. (The waits are random,
// but a run's worth of them matching by chance is negligible.)
func TestTwoEdgesDoNotRetryTogether(t *testing.T) {
	t.Parallel()
	p := Policy{Min: time.Second, Max: 30 * time.Second, Window: time.Hour}
	a, b := p.New(), p.New()
	const n = 8
	same := true
	for i := 0; i < n; i++ {
		wa, ok := a.Next()
		if !ok {
			t.Fatalf("edge a gave up at %d", i)
		}
		wb, ok := b.Next()
		if !ok {
			t.Fatalf("edge b gave up at %d", i)
		}
		if wa != wb {
			same = false
		}
		if wa > p.Max || wb > p.Max {
			t.Fatalf("attempt %d: waits %v/%v above Max %v", i, wa, wb, p.Max)
		}
	}
	if same {
		t.Fatalf("two edges waited the same time on all %d attempts: no jitter", n)
	}
}

// Jitter keeps a healthy cadence inside [d/2, d).
func TestJitterBelowInterval(t *testing.T) {
	t.Parallel()
	const d = 10 * time.Second
	for i := 0; i < 1000; i++ {
		got := Jitter(d)
		if got < d/2 || got >= d {
			t.Fatalf("Jitter(%v) = %v, want in [%v, %v)", d, got, d/2, d)
		}
	}
	if got := Jitter(time.Nanosecond); got != time.Nanosecond {
		t.Fatalf("Jitter(1ns) = %v, want unchanged", got)
	}
}
