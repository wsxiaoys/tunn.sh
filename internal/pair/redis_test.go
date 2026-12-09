package pair

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"tunn.sh/internal/store"
)

// redisEdges returns two registries, edges A and B, sharing one Redis.
func redisEdges(t *testing.T) (mr *miniredis.Miniredis, a, b *Registry) {
	t.Helper()
	mr = miniredis.RunT(t)
	edge := func() *Registry {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { c.Close() })
		r := NewRedis(c, nil)
		r.links.(*redisLinks).poll = 5 * time.Millisecond
		return r
	}
	return mr, edge(), edge()
}

type claimed struct {
	room, name string
	err        error
}

// claimAsync claims secret on r in the background.
func claimAsync(ctx context.Context, r *Registry, secret string, c Claim) <-chan claimed {
	got := make(chan claimed, 1)
	go func() {
		room, name, err := r.Claim(ctx, secret, c, nil)
		got <- claimed{room, name, err}
	}()
	return got
}

func waitPending(t *testing.T, l *Link) Claim {
	t.Helper()
	if c, ok := l.Pending(); ok {
		return c
	}
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(2 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if c, ok := l.Pending(); ok {
				return c
			}
		case <-timer.C:
			if c, ok := l.Pending(); ok {
				return c
			}
			t.Fatal("no pending claim")
		}
	}
}

// waitCommand blocks until the Redis server has executed at least n commands.
// It gates a test on a specific background read having completed, without a
// fixed sleep.
func waitCommand(t *testing.T, mr *miniredis.Miniredis, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for mr.CommandCount() < n {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d Redis commands (at %d)", n, mr.CommandCount())
		}
		time.Sleep(time.Millisecond)
	}
}

func recvClaim(t *testing.T, got <-chan claimed) claimed {
	t.Helper()
	select {
	case c := <-got:
		return c
	case <-time.After(2 * time.Second):
		t.Fatal("claimer did not resolve")
	}
	return claimed{}
}

// The gate: a link minted on A is claimed on B, approved on A, and the
// claimer on B resolves with the member's name. The link is single use on
// both edges, and the decided link stays readable for decidedTTL.
func TestRedisApproveAcrossEdges(t *testing.T) {
	t.Parallel()
	mr, a, b := redisEdges(t)
	l := a.Create("room-1", KindDevice)
	if ttl := mr.TTL(redisPairKey(l.Secret)); ttl != TTL {
		t.Fatalf("link ttl = %v, want %v", ttl, TTL)
	}
	got := claimAsync(context.Background(), b, l.Secret, Claim{Kind: KindDevice, Key: "k", Fingerprint: "SHA256:x", Label: "chrome-macos"})
	if c := waitPending(t, l); c.Key != "k" || c.Label != "chrome-macos" || c.Fingerprint != "SHA256:x" {
		t.Fatalf("pending on a: %+v", c)
	}
	// Single use: a second claim is refused on either edge while the first
	// waits.
	for _, r := range []*Registry{a, b} {
		if _, _, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice, Key: "k2"}, nil); !errors.Is(err, ErrInvalid) {
			t.Fatalf("second claim: %v", err)
		}
	}
	if err := l.Approve(func(c Claim) (string, error) { return "chrome-macos", nil }); err != nil {
		t.Fatal(err)
	}
	if c := recvClaim(t, got); c.err != nil || c.room != "room-1" || c.name != "chrome-macos" {
		t.Fatalf("claim on b: %+v", c)
	}
	if !l.Done() {
		t.Fatal("link still usable")
	}
	if ttl := mr.TTL(redisPairKey(l.Secret)); ttl != decidedTTL {
		t.Fatalf("decided link ttl = %v, want %v", ttl, decidedTTL)
	}
	if _, _, err := b.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("reuse: %v", err)
	}
	mr.FastForward(decidedTTL)
	if !l.Done() {
		t.Fatal("link usable after the decided link expired")
	}
}

// Of many edges claiming one link at once, exactly one takes it.
func TestRedisClaimIsSingleUse(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	var regs []*Registry
	for range 8 {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { c.Close() })
		regs = append(regs, NewRedis(c, nil))
	}
	l := regs[0].Create("room-1", KindDevice)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	results := make(chan error, len(regs))
	for i, r := range regs {
		go func() {
			_, _, err := r.Claim(ctx, l.Secret, Claim{Kind: KindDevice, Key: fmt.Sprint("k", i)}, func(string) { results <- nil })
			if errors.Is(err, ErrInvalid) {
				results <- err
			}
		}()
	}
	won, lost := 0, 0
	for range regs {
		if err := <-results; err == nil {
			won++
		} else {
			lost++
		}
	}
	if won != 1 || lost != len(regs)-1 {
		t.Fatalf("won %d, lost %d", won, lost)
	}
}

// A denial, a cancel and an approval error made on A reach the claimer on B
// as the same errors as in one process.
func TestRedisDecisionsAcrossEdges(t *testing.T) {
	t.Parallel()
	_, a, b := redisEdges(t)
	for _, c := range []struct {
		act  func(*Link)
		want error
	}{
		{(*Link).Deny, ErrDenied},
		{(*Link).Cancel, ErrCanceled},
		{func(l *Link) {
			_ = l.Approve(func(Claim) (string, error) { return "", fmt.Errorf("enroll: %w", store.ErrKeyTaken) })
		}, store.ErrKeyTaken},
	} {
		l := a.Create("room-1", KindNode)
		got := claimAsync(context.Background(), b, l.Secret, Claim{Kind: KindNode, Key: "node-key"})
		waitPending(t, l)
		c.act(l)
		res := recvClaim(t, got)
		if !errors.Is(res.err, c.want) {
			t.Fatalf("got %v want %v", res.err, c.want)
		}
		if c.want == store.ErrKeyTaken && res.err.Error() != "enroll: "+store.ErrKeyTaken.Error() {
			t.Fatalf("approval error text = %q", res.err)
		}
		if !l.Done() {
			t.Fatal("decided link not done")
		}
	}
}

// A link expires in Redis: a claim on another edge is refused and the link is
// done. A claimer whose link expires while it waits is told it is invalid.
func TestRedisExpired(t *testing.T) {
	t.Parallel()
	mr, a, b := redisEdges(t)
	l := a.Create("room-1", KindDevice)
	mr.FastForward(TTL)
	if _, _, err := b.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired: %v", err)
	}
	if !l.Done() {
		t.Fatal("expired link not done")
	}

	l = a.Create("room-1", KindDevice)
	got := claimAsync(context.Background(), b, l.Secret, Claim{Kind: KindDevice})
	waitPending(t, l)
	mr.FastForward(TTL)
	if c := recvClaim(t, got); !errors.Is(c.err, ErrInvalid) {
		t.Fatalf("expired while waiting: %v", c.err)
	}
}

// The claimer going away ends the link on the admin's edge.
func TestRedisClaimerLeaves(t *testing.T) {
	t.Parallel()
	_, a, b := redisEdges(t)
	l := a.Create("room-1", KindDevice)
	ctx, cancel := context.WithCancel(context.Background())
	got := claimAsync(ctx, b, l.Secret, Claim{Kind: KindDevice})
	waitPending(t, l)
	cancel()
	if c := recvClaim(t, got); !errors.Is(c.err, context.Canceled) {
		t.Fatalf("ctx: %v", c.err)
	}
	if !l.Done() {
		t.Fatal("link usable after the claimer left")
	}
	if err := l.Approve(func(Claim) (string, error) { return "late", nil }); err == nil {
		t.Fatal("approved a link whose claimer left")
	}
}

// An invite code minted on A is claimed on B as typed, with its own TTL;
// kinds do not cross, and a wrong-kind claim does not consume the code.
func TestRedisNodeInvite(t *testing.T) {
	t.Parallel()
	mr, a, b := redisEdges(t)
	l := a.Create("room-1", KindNode)
	if ttl := mr.TTL(redisPairKey(l.Secret)); ttl != NodeTTL {
		t.Fatalf("invite ttl = %v, want %v", ttl, NodeTTL)
	}
	if _, _, err := b.Claim(context.Background(), l.Secret, Claim{Kind: KindDevice}, nil); !errors.Is(err, ErrInvalid) {
		t.Fatalf("device claiming a node code: %v", err)
	}
	if l.Done() {
		t.Fatal("a wrong-kind claim must not consume the code")
	}
	got := claimAsync(context.Background(), b, strings.ToLower(GroupCode(l.Secret)), Claim{Kind: KindNode, Key: "node-key"})
	waitPending(t, l)
	if err := l.Approve(func(Claim) (string, error) { return "gpu-1", nil }); err != nil {
		t.Fatal(err)
	}
	if c := recvClaim(t, got); c.err != nil || c.name != "gpu-1" {
		t.Fatalf("node claim: %+v", c)
	}
}

// An approval wakes the claimer through the change feed (the room.changed
// event), without waiting for a poll.
func TestRedisApprovalWakesClaimer(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	changed := make(chan struct{})
	// The seam records the command count at the claim loop's first wake take,
	// which is the last thing before its first link read. That read (and only
	// it) follows, so once the server has executed one more command the loop is
	// demonstrably parked on the change feed.
	var (
		base      int
		watched   = make(chan struct{})
		watchOnce sync.Once
	)
	watch := func() <-chan struct{} {
		watchOnce.Do(func() {
			base = mr.CommandCount()
			close(watched)
		})
		return changed
	}
	edge := func() *Registry {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		t.Cleanup(func() { c.Close() })
		r := NewRedis(c, watch)
		r.links.(*redisLinks).poll = time.Hour
		return r
	}
	a, b := edge(), edge()
	l := a.Create("room-1", KindDevice)
	got := claimAsync(context.Background(), b, l.Secret, Claim{Kind: KindDevice, Key: "k"})
	waitPending(t, l)
	// Park the claimer on the change feed before approving. Without this gate a
	// loaded runner can resume the claim goroutine only after Approve has
	// written the result, so its FIRST read resolves the claim and the "must not
	// resolve before the room change" window below fails even though the change
	// feed is doing its job.
	<-watched
	waitCommand(t, mr, base+1)
	if err := l.Approve(func(Claim) (string, error) { return "chrome-macos", nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-got:
		t.Fatalf("resolved before the room change: %+v", c)
	case <-time.After(20 * time.Millisecond):
	}
	close(changed) // the member added by the approval: room.changed
	if c := recvClaim(t, got); c.err != nil || c.name != "chrome-macos" {
		t.Fatalf("claim on b: %+v", c)
	}
}
