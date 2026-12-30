package pair

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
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

// firstReadHook closes firstRead once, after the first completed GET command
// observed while armed.
type firstReadHook struct {
	armed     atomic.Bool
	firstRead chan struct{}
	once      sync.Once
}

func (h *firstReadHook) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *firstReadHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)
		if h.armed.Load() && cmd.Name() == "get" {
			h.once.Do(func() { close(h.firstRead) })
		}
		return err
	}
}

func (h *firstReadHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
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
		act      func(*Link)
		want     error
		wantText string
	}{
		{(*Link).Deny, ErrDenied, ""},
		{(*Link).Cancel, ErrCanceled, ""},
		{func(l *Link) {
			_ = l.Approve(func(Claim) (string, error) { return "", fmt.Errorf("enroll: %w", store.ErrKeyTaken) })
		}, store.ErrKeyTaken, "enroll: " + store.ErrKeyTaken.Error()},
	} {
		l := a.Create("room-1", KindNode)
		got := claimAsync(context.Background(), b, l.Secret, Claim{Kind: KindNode, Key: "node-key"})
		waitPending(t, l)
		c.act(l)
		res := recvClaim(t, got)
		if !errors.Is(res.err, c.want) {
			t.Fatalf("got %v want %v", res.err, c.want)
		}
		if c.wantText != "" && res.err.Error() != c.wantText {
			t.Fatalf("approval error text = %q want %q", res.err, c.wantText)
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
	changed := make(chan struct{}, 1)
	hook := &firstReadHook{firstRead: make(chan struct{})}
	// s.watchRoom(rl.Room) is subscribed before the first read (redis.go), so
	// changed is already captured as the loop's wake. Arming the hook here
	// means the next completed GET on b is the loop's first read (the CAS GET
	// ran before arming). Once firstRead closes, the loop either is already
	// parked on wake or will reach the select with wake already captured — so
	// sending on changed after Approve is never missed, and the first read
	// cannot itself resolve the claim because Approve has not run yet.
	var (
		watched   = make(chan struct{})
		watchOnce sync.Once
		closedCnt atomic.Int32
		watchedRm atomic.Value
	)
	watch := func(roomID string) (<-chan struct{}, func()) {
		watchedRm.Store(roomID)
		watchOnce.Do(func() {
			hook.armed.Store(true)
			close(watched)
		})
		return changed, func() { closedCnt.Add(1) }
	}
	edge := func(h redis.Hook) *Registry {
		c := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		if h != nil {
			c.AddHook(h)
		}
		t.Cleanup(func() { c.Close() })
		r := NewRedis(c, watch)
		r.links.(*redisLinks).poll = time.Hour
		return r
	}
	a, b := edge(nil), edge(hook)
	l := a.Create("room-1", KindDevice)
	got := claimAsync(context.Background(), b, l.Secret, Claim{Kind: KindDevice, Key: "k"})
	waitPending(t, l)
	// Park the claimer on the change feed before approving. Without this gate a
	// loaded runner can resume the claim goroutine only after Approve has
	// written the result, so its FIRST read resolves the claim and the "must not
	// resolve before the room change" window below fails even though the change
	// feed is doing its job.
	<-watched
	<-hook.firstRead
	if err := l.Approve(func(Claim) (string, error) { return "chrome-macos", nil }); err != nil {
		t.Fatal(err)
	}
	select {
	case c := <-got:
		t.Fatalf("resolved before the room change: %+v", c)
	case <-time.After(20 * time.Millisecond):
	}
	changed <- struct{}{} // the member added by the approval: room.changed
	if c := recvClaim(t, got); c.err != nil || c.name != "chrome-macos" {
		t.Fatalf("claim on b: %+v", c)
	}
	if gotRoom, _ := watchedRm.Load().(string); gotRoom != "room-1" {
		t.Fatalf("watchRoom called with %q, want room-1", gotRoom)
	}
	if closedCnt.Load() != 1 {
		t.Fatalf("watchRoom close called %d times, want 1", closedCnt.Load())
	}
}

func TestRedisGetAndStateAcrossEdges(t *testing.T) {
	t.Parallel()
	mr, a, b := redisEdges(t)

	// Mint on edge A, read/approve on edge B.
	nl := a.Create("room-1", KindNode)
	if _, err := b.Get("room-2", nl.Secret); !errors.Is(err, ErrInvalid) {
		t.Fatalf("wrong room Get = %v, want ErrInvalid", err)
	}
	if _, err := b.Get("room-1", "no-such-secret"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("unknown secret Get = %v, want ErrInvalid", err)
	}

	typed := strings.ToLower(GroupCode(nl.Secret))
	got, err := b.Get("room-1", typed)
	if err != nil || got.Secret != nl.Secret || got.Kind != KindNode {
		t.Fatalf("Get(%q) on edge B = (%+v, %v)", typed, got, err)
	}
	if st, _, hasClaim, name := got.State(); st != StateWaiting || hasClaim || name != "" {
		t.Fatalf("waiting State = (%q, %v, %q)", st, hasClaim, name)
	}

	claimCh := claimAsync(context.Background(), a, typed, Claim{Kind: KindNode, Key: "nk1", Fingerprint: "SHA256:nfp1", Label: "box1"})
	waitPending(t, got)
	st, cl, hasClaim, name := got.State()
	if st != StatePending || !hasClaim || cl.Fingerprint != "SHA256:nfp1" || cl.Label != "box1" || name != "" {
		t.Fatalf("pending State = (%q, %+v, %v, %q)", st, cl, hasClaim, name)
	}
	if err := got.Approve(func(Claim) (string, error) { return "box1", nil }); err != nil {
		t.Fatal(err)
	}
	if res := recvClaim(t, claimCh); res.err != nil || res.name != "box1" {
		t.Fatalf("claim result = %+v", res)
	}

	// Decided link stays readable via Get and reports approved + name.
	gotAfter, err := b.Get("room-1", typed)
	if err != nil {
		t.Fatalf("Get after approve = %v", err)
	}
	if st, _, hasClaim, name := gotAfter.State(); st != StateApproved || hasClaim || name != "box1" {
		t.Fatalf("approved State = (%q, %v, %q), want approved/box1", st, hasClaim, name)
	}

	// Device secret is case-sensitive.
	dl := a.Create("room-1", KindDevice)
	if _, err := b.Get("room-1", dl.Secret); err != nil {
		t.Fatalf("exact device Get = %v", err)
	}
	altCase := strings.ToUpper(dl.Secret)
	if altCase == dl.Secret {
		altCase = strings.ToLower(dl.Secret)
	}
	if _, err := b.Get("room-1", altCase); !errors.Is(err, ErrInvalid) {
		t.Fatalf("altered-case device Get = %v, want ErrInvalid", err)
	}

	// Deny and Cancel persist via Get.
	dlB, err := b.Get("room-1", dl.Secret)
	if err != nil {
		t.Fatal(err)
	}
	dlB.Deny()
	if st, _, _, _ := dlB.State(); st != StateDenied {
		t.Fatalf("denied State = %q, want %q", st, StateDenied)
	}

	cl2 := a.Create("room-1", KindDevice)
	cl2B, err := b.Get("room-1", cl2.Secret)
	if err != nil {
		t.Fatal(err)
	}
	cl2B.Cancel()
	if st, _, _, _ := cl2B.State(); st != StateCanceled {
		t.Fatalf("canceled State = %q, want %q", st, StateCanceled)
	}

	// Expired link returns ErrInvalid from Get.
	el := a.Create("room-1", KindDevice)
	mr.FastForward(TTL + time.Second)
	if _, err := b.Get("room-1", el.Secret); !errors.Is(err, ErrInvalid) {
		t.Fatalf("expired Get = %v, want ErrInvalid", err)
	}
}

type getCountHook struct {
	armed atomic.Bool
	gets  atomic.Int32
}

func (h *getCountHook) DialHook(next redis.DialHook) redis.DialHook { return next }
func (h *getCountHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if h.armed.Load() && strings.EqualFold(cmd.Name(), "get") {
			h.gets.Add(1)
		}
		return next(ctx, cmd)
	}
}
func (h *getCountHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// Proves pair.claim subscribes strictly to its own room via watchRoom,
// receives zero wakeups (zero extra Redis GETs) from events in other rooms,
// and invokes closeWatch cleanly when returning.
func TestRedisClaimScopedRoomWatcherIgnoresOtherRooms(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)

	var (
		mu       sync.Mutex
		watchers = map[string]chan struct{}{}
		closed   atomic.Int32
	)
	watchRoom := func(roomID string) (<-chan struct{}, func()) {
		ch := make(chan struct{}, 1)
		mu.Lock()
		watchers[roomID] = ch
		mu.Unlock()
		return ch, func() {
			mu.Lock()
			delete(watchers, roomID)
			mu.Unlock()
			closed.Add(1)
		}
	}
	notifyRoom := func(roomID string) {
		mu.Lock()
		ch := watchers[roomID]
		mu.Unlock()
		if ch != nil {
			select {
			case ch <- struct{}{}:
			default:
			}
		}
	}

	cA := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { cA.Close() })
	cB := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { cB.Close() })
	readHook := &firstReadHook{firstRead: make(chan struct{})}
	cntHook := &getCountHook{}
	cB.AddHook(readHook)
	cB.AddHook(cntHook)

	a := NewRedis(cA, nil)
	b := NewRedis(cB, func(roomID string) (<-chan struct{}, func()) {
		readHook.armed.Store(true)
		return watchRoom(roomID)
	})
	b.links.(*redisLinks).poll = time.Hour

	l := a.Create("room-alpha", KindDevice)
	got := claimAsync(context.Background(), b, l.Secret, Claim{Kind: KindDevice, Key: "k"})
	waitPending(t, l)
	<-readHook.firstRead

	// Arm GET counter after initial read; fire events in unrelated rooms.
	cntHook.armed.Store(true)
	for range 10 {
		notifyRoom("room-beta")
		notifyRoom("room-gamma")
	}
	time.Sleep(40 * time.Millisecond)
	if gets := cntHook.gets.Load(); gets != 0 {
		t.Fatalf("unrelated room notifications triggered %d Redis GETs, want 0", gets)
	}

	// Now approve and notify room-alpha: claimer resolves via 1 GET and closes watcher.
	if err := l.Approve(func(Claim) (string, error) { return "approved-dev", nil }); err != nil {
		t.Fatal(err)
	}
	notifyRoom("room-alpha")
	if c := recvClaim(t, got); c.err != nil || c.room != "room-alpha" || c.name != "approved-dev" {
		t.Fatalf("claim result = %+v", c)
	}
	if closed.Load() != 1 {
		t.Fatalf("watchRoom close count = %d, want 1", closed.Load())
	}
}

func TestRedisExpiredClaimedLinkDoneAfterLeaseRelease(t *testing.T) {
	t.Parallel()

	t.Run("lease_released_before_expiry_then_clock_expires", func(t *testing.T) {
		t.Parallel()
		_, a, b := redisEdges(t)
		clk := newFakeClock(time.Now())
		a.now = clk.Now
		b.now = clk.Now

		lA := a.Create("room-1", KindNode)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		got := claimAsync(ctx, b, lA.Secret, Claim{Kind: KindNode, Key: "nk-exp-done"})
		waitPending(t, lA)
		lB, err := b.Get("room-1", lA.Secret)
		if err != nil {
			t.Fatal(err)
		}

		inAdd := make(chan struct{})
		releaseAdd := make(chan struct{})
		approveErr := make(chan error, 1)
		go func() {
			approveErr <- lA.Approve(func(Claim) (string, error) {
				close(inAdd)
				<-releaseAdd
				return "", store.ErrNameTaken
			})
		}()
		<-inAdd

		// Claimer cancels while the approval lease is held, so finish() is ignored.
		cancel()
		if res := recvClaim(t, got); !errors.Is(res.err, context.Canceled) {
			t.Fatalf("canceled claimer got %+v, want context.Canceled", res)
		}

		// Recoverable error releases the lease before Expires: Result remains nil, Claim != nil.
		close(releaseAdd)
		if err := <-approveErr; !errors.Is(err, store.ErrNameTaken) {
			t.Fatalf("Approve err = %v, want ErrNameTaken", err)
		}
		if lA.Done() || lB.Done() {
			t.Fatal("unexpired claimed link reported Done after lease release")
		}

		// Advance clock past Expires while the key still exists in Redis (no Result yet).
		clk.Advance(NodeTTL + time.Second)
		if !lA.Done() || !lB.Done() {
			t.Fatalf("expired claimed Redis link Done = (A:%v, B:%v), want (true, true)", lA.Done(), lB.Done())
		}
		if st, _, hasClaim, _ := lA.State(); st != StateExpired || hasClaim {
			t.Fatalf("State = (%q, hasClaim=%v), want (%q, false)", st, hasClaim, StateExpired)
		}
		if _, ok := lA.Pending(); ok {
			t.Fatal("expired claimed Redis link still reported Pending")
		}
	})

	t.Run("lease_released_after_expiry_marks_done_and_wakes_claimer", func(t *testing.T) {
		t.Parallel()
		_, a, b := redisEdges(t)
		clk := newFakeClock(time.Now())
		a.now = clk.Now
		b.now = clk.Now

		lA := a.Create("room-1", KindNode)
		got := claimAsync(context.Background(), b, lA.Secret, Claim{Kind: KindNode, Key: "nk-exp-rb"})
		waitPending(t, lA)

		// Advance close to Expires so the approval lease outlives Expires.
		clk.Advance(NodeTTL - time.Second)

		inAdd := make(chan struct{})
		releaseAdd := make(chan struct{})
		approveErr := make(chan error, 1)
		go func() {
			approveErr <- lA.Approve(func(Claim) (string, error) {
				close(inAdd)
				<-releaseAdd
				return "", store.ErrNameTaken
			})
		}()
		<-inAdd

		// Cross Expires while lease is still active: Done() stays false.
		clk.Advance(2 * time.Second)
		if lA.Done() {
			t.Fatal("link reported Done while approval lease was still active")
		}

		close(releaseAdd)
		if err := <-approveErr; !errors.Is(err, store.ErrNameTaken) {
			t.Fatalf("Approve err = %v, want ErrNameTaken", err)
		}
		if !lA.Done() {
			t.Fatal("expired claimed Redis link not Done after post-expiry lease release")
		}
		if st, _, _, _ := lA.State(); st != StateExpired {
			t.Fatalf("State = %q, want %q", st, StateExpired)
		}
		if res := recvClaim(t, got); !errors.Is(res.err, ErrInvalid) || res.name != "" {
			t.Fatalf("waiting claimer got %+v, want ErrInvalid", res)
		}
	})
}
