package pair

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/store"
)

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func newFakeClock(start time.Time) *fakeClock { return &fakeClock{t: start} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func TestLocalApproveConcurrencyRaces(t *testing.T) {
	t.Parallel()

	t.Run("deny_and_cancel_cannot_preempt_active_approve", func(t *testing.T) {
		t.Parallel()
		for _, action := range []struct {
			name string
			fn   func(*Link)
		}{
			{"deny", (*Link).Deny},
			{"cancel", (*Link).Cancel},
		} {
			action := action
			t.Run(action.name, func(t *testing.T) {
				t.Parallel()
				r := New()
				l := r.Create("room-1", KindNode)
				pending := make(chan struct{})
				claimCh := make(chan claimed, 1)
				go func() {
					room, name, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindNode, Key: "k1"}, func(string) { close(pending) })
					claimCh <- claimed{room, name, err}
				}()
				<-pending

				inAdd := make(chan struct{})
				releaseAdd := make(chan struct{})
				approveErr := make(chan error, 1)
				go func() {
					approveErr <- l.Approve(func(Claim) (string, error) {
						close(inAdd)
						<-releaseAdd
						return "gpu-1", nil
					})
				}()
				<-inAdd

				action.fn(l)
				close(releaseAdd)

				if err := <-approveErr; err != nil {
					t.Fatalf("Approve err = %v, want nil", err)
				}
				res := recvClaim(t, claimCh)
				if res.err != nil || res.name != "gpu-1" {
					t.Fatalf("claimer got %+v, want approved gpu-1", res)
				}
				if st, _, _, name := l.State(); st != StateApproved || name != "gpu-1" {
					t.Fatalf("State = (%q, %q), want (approved, gpu-1)", st, name)
				}
			})
		}
	})

	t.Run("expiry_cannot_preempt_active_approve", func(t *testing.T) {
		t.Parallel()
		r := New()
		l := r.Create("room-1", KindNode)
		l.Expires = time.Now().Add(250 * time.Millisecond)

		pending := make(chan struct{})
		claimCh := make(chan claimed, 1)
		go func() {
			room, name, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindNode, Key: "k1"}, func(string) { close(pending) })
			claimCh <- claimed{room, name, err}
		}()
		<-pending

		inAdd := make(chan struct{})
		approveErr := make(chan error, 1)
		go func() {
			approveErr <- l.Approve(func(Claim) (string, error) {
				close(inAdd)
				if d := time.Until(l.Expires) + 80*time.Millisecond; d > 0 {
					time.Sleep(d)
				}
				return "gpu-exp", nil
			})
		}()
		<-inAdd

		if err := <-approveErr; err != nil {
			t.Fatalf("Approve err = %v, want nil", err)
		}
		res := recvClaim(t, claimCh)
		if res.err != nil || res.name != "gpu-exp" {
			t.Fatalf("claimer got %+v, want approved gpu-exp", res)
		}
		if st, _, _, name := l.State(); st != StateApproved || name != "gpu-exp" {
			t.Fatalf("State = (%q, %q), want (approved, gpu-exp)", st, name)
		}
	})

	t.Run("duplicate_approve_serialized", func(t *testing.T) {
		t.Parallel()
		r := New()
		l := r.Create("room-1", KindNode)
		pending := make(chan struct{})
		claimCh := make(chan claimed, 1)
		go func() {
			room, name, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindNode, Key: "k1"}, func(string) { close(pending) })
			claimCh <- claimed{room, name, err}
		}()
		<-pending

		var calls atomic.Int32
		inAdd := make(chan struct{})
		releaseAdd := make(chan struct{})
		err1Ch := make(chan error, 1)
		go func() {
			err1Ch <- l.Approve(func(Claim) (string, error) {
				calls.Add(1)
				close(inAdd)
				<-releaseAdd
				return "gpu-1", nil
			})
		}()
		<-inAdd

		err2 := l.Approve(func(Claim) (string, error) {
			calls.Add(1)
			return "gpu-2", nil
		})
		if !errors.Is(err2, ErrApprovalInProgress) {
			t.Fatalf("concurrent second Approve err = %v, want ErrApprovalInProgress", err2)
		}
		close(releaseAdd)
		if err1 := <-err1Ch; err1 != nil {
			t.Fatalf("first Approve err = %v", err1)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("add called %d times, want 1", got)
		}
		res := recvClaim(t, claimCh)
		if res.err != nil || res.name != "gpu-1" {
			t.Fatalf("claimer got %+v, want gpu-1", res)
		}
	})

	t.Run("recoverable_vs_non_recoverable_errors", func(t *testing.T) {
		t.Parallel()
		r := New()
		l := r.Create("room-1", KindNode)
		pending := make(chan struct{})
		claimCh := make(chan claimed, 1)
		go func() {
			room, name, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindNode, Key: "k1"}, func(string) { close(pending) })
			claimCh <- claimed{room, name, err}
		}()
		<-pending

		// Recoverable errors release the lock and keep the link pending.
		for _, recErr := range []error{
			fmt.Errorf("enroll: %w", store.ErrNameTaken),
			fmt.Errorf("redis down: %w", store.ErrUnavailable),
		} {
			err := l.Approve(func(Claim) (string, error) { return "", recErr })
			if !errors.Is(err, recErr) {
				t.Fatalf("Approve err = %v, want %v", err, recErr)
			}
			if l.Done() {
				t.Fatalf("link became Done after recoverable error %v", recErr)
			}
			if _, ok := l.Pending(); !ok {
				t.Fatalf("link not Pending after recoverable error %v", recErr)
			}
		}
		// Retry with a free name succeeds.
		if err := l.Approve(func(Claim) (string, error) { return "gpu-retry", nil }); err != nil {
			t.Fatalf("retry Approve err = %v", err)
		}
		res := recvClaim(t, claimCh)
		if res.err != nil || res.name != "gpu-retry" {
			t.Fatalf("claimer got %+v, want gpu-retry", res)
		}

		// Non-recoverable store.ErrKeyTaken finalizes once and wakes claimer.
		l2 := r.Create("room-1", KindNode)
		p2 := make(chan struct{})
		c2 := make(chan claimed, 1)
		go func() {
			room, name, err := r.Claim(context.Background(), l2.Secret, Claim{Kind: KindNode, Key: "k2"}, func(string) { close(p2) })
			c2 <- claimed{room, name, err}
		}()
		<-p2
		if err := l2.Approve(func(Claim) (string, error) { return "", fmt.Errorf("dup: %w", store.ErrKeyTaken) }); !errors.Is(err, store.ErrKeyTaken) {
			t.Fatalf("ErrKeyTaken Approve err = %v", err)
		}
		if !l2.Done() {
			t.Fatal("link not Done after non-recoverable ErrKeyTaken")
		}
		if res2 := recvClaim(t, c2); !errors.Is(res2.err, store.ErrKeyTaken) {
			t.Fatalf("claimer got %+v, want ErrKeyTaken", res2)
		}
	})

	t.Run("stress_race_invariants", func(t *testing.T) {
		t.Parallel()
		r := New()
		for i := range 40 {
			l := r.Create("room-1", KindNode)
			pending := make(chan struct{})
			claimCh := make(chan claimed, 1)
			go func() {
				room, name, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindNode, Key: fmt.Sprintf("k-%d", i)}, func(string) { close(pending) })
				claimCh <- claimed{room, name, err}
			}()
			<-pending

			var enrolled atomic.Int32
			start := make(chan struct{})
			var wg sync.WaitGroup
			for range 2 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-start
					_ = l.Approve(func(Claim) (string, error) {
						enrolled.Add(1)
						return "gpu-win", nil
					})
				}()
			}
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				l.Deny()
			}()
			go func() {
				defer wg.Done()
				<-start
				l.Cancel()
			}()
			close(start)
			wg.Wait()

			res := recvClaim(t, claimCh)
			n := enrolled.Load()
			if n > 1 {
				t.Fatalf("iter %d: add(c) called %d times, want <= 1", i, n)
			}
			st, _, _, _ := l.State()
			if n == 1 {
				if st != StateApproved || res.err != nil || res.name != "gpu-win" {
					t.Fatalf("iter %d: enrolled=1 but state=%q claim=%+v (silently enrolled!)", i, st, res)
				}
			} else {
				if st == StateApproved || res.err == nil {
					t.Fatalf("iter %d: enrolled=0 but state=%q claim=%+v", i, st, res)
				}
			}
		}
	})

	t.Run("expired_claimed_link_gc_after_claimer_cancel_and_recoverable_error", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name string
			err  error
		}{
			{"name_taken", fmt.Errorf("dup: %w", store.ErrNameTaken)},
			{"unavailable", fmt.Errorf("down: %w", store.ErrUnavailable)},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				clk := newFakeClock(time.Now())
				r := New()
				r.now = clk.Now
				ll := r.links.(*localLinks)

				l := r.Create("room-1", KindNode)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				pending := make(chan struct{})
				claimCh := make(chan claimed, 1)
				go func() {
					room, name, err := r.Claim(ctx, l.Secret, Claim{Kind: KindNode, Key: "k1"}, func(string) { close(pending) })
					claimCh <- claimed{room, name, err}
				}()
				<-pending

				inAdd := make(chan struct{})
				releaseAdd := make(chan struct{})
				approveErr := make(chan error, 1)
				go func() {
					approveErr <- l.Approve(func(Claim) (string, error) {
						close(inAdd)
						<-releaseAdd
						return "", tc.err
					})
				}()
				<-inAdd

				// Claimer disconnects while Approve holds l.approving, so claim()
				// exits without calling finishLocked and drops its expire timer.
				cancel()
				if res := recvClaim(t, claimCh); !errors.Is(res.err, context.Canceled) {
					t.Fatalf("canceled claimer got %+v, want context.Canceled", res)
				}

				// Approve rolls back on recoverable error before expiry.
				close(releaseAdd)
				if err := <-approveErr; !errors.Is(err, tc.err) {
					t.Fatalf("Approve err = %v, want %v", err, tc.err)
				}
				if l.Done() {
					t.Fatal("unexpired rolled-back link reported Done")
				}

				// Advance past Expires: Done() and State() must agree it is expired.
				clk.Advance(NodeTTL + time.Second)
				if !l.Done() {
					t.Fatal("expired claimed link reported Done() == false")
				}
				if st, _, hasClaim, _ := l.State(); st != StateExpired || hasClaim {
					t.Fatalf("State = (%q, hasClaim=%v), want (%q, false)", st, hasClaim, StateExpired)
				}
				if _, ok := l.Pending(); ok {
					t.Fatal("expired claimed link still reported Pending")
				}

				// First GC marks the expired claimed link done via finishLocked(ErrInvalid)
				// and keeps it for decidedTTL.
				_ = r.Create("room-1", KindNode)
				ll.mu.Lock()
				done, hasResult, resErr := l.done, l.hasResult, l.res.Err
				_, keptDuringDecidedTTL := ll.links[l.Secret]
				ll.mu.Unlock()
				if !done || !hasResult || !errors.Is(resErr, ErrInvalid) {
					t.Fatalf("after GC: done=%v hasResult=%v resErr=%v, want (true, true, ErrInvalid)", done, hasResult, resErr)
				}
				if !keptDuringDecidedTTL {
					t.Fatal("expired claimed link deleted before decidedTTL elapsed")
				}

				// After decidedTTL + GC, the entry must be deleted from localLinks.links.
				clk.Advance(decidedTTL + time.Second)
				_ = r.Create("room-1", KindNode)
				ll.mu.Lock()
				_, leaked := ll.links[l.Secret]
				ll.mu.Unlock()
				if leaked {
					t.Fatal("expired claimed link leaked in localLinks.links after decidedTTL + gcLocked")
				}
			})
		}
	})

	t.Run("approve_rollback_after_expiry_finishes_and_wakes_claimer", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			addErr  error
			doPanic bool
		}{
			{"name_taken", store.ErrNameTaken, false},
			{"unavailable", store.ErrUnavailable, false},
			{"panic", nil, true},
		} {
			tc := tc
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				clk := newFakeClock(time.Now())
				r := New()
				r.now = clk.Now
				ll := r.links.(*localLinks)

				l := r.Create("room-1", KindNode)
				pending := make(chan struct{})
				claimCh := make(chan claimed, 1)
				go func() {
					room, name, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindNode, Key: "k1"}, func(string) { close(pending) })
					claimCh <- claimed{room, name, err}
				}()
				<-pending

				inAdd := make(chan struct{})
				releaseAdd := make(chan struct{})
				approveDone := make(chan error, 1)
				panicked := make(chan any, 1)
				go func() {
					defer func() {
						if v := recover(); v != nil {
							panicked <- v
						}
					}()
					approveDone <- l.Approve(func(Claim) (string, error) {
						close(inAdd)
						<-releaseAdd
						if tc.doPanic {
							panic("boom")
						}
						return "", tc.addErr
					})
				}()
				<-inAdd

				// Advance past Expires while Approve is active: active approval stays immune.
				clk.Advance(NodeTTL + time.Second)
				if l.Done() {
					t.Fatal("link reported Done while Approve was active")
				}

				close(releaseAdd)
				if tc.doPanic {
					if v := <-panicked; v != "boom" {
						t.Fatalf("panic = %v, want boom", v)
					}
				} else {
					if err := <-approveDone; !errors.Is(err, tc.addErr) {
						t.Fatalf("Approve err = %v, want %v", err, tc.addErr)
					}
				}

				// Rollback defer must have immediately run finishLocked(ErrInvalid).
				ll.mu.Lock()
				done, hasResult, resErr := l.done, l.hasResult, l.res.Err
				ll.mu.Unlock()
				if !done || !hasResult || !errors.Is(resErr, ErrInvalid) {
					t.Fatalf("after rollback: done=%v hasResult=%v resErr=%v, want (true, true, ErrInvalid)", done, hasResult, resErr)
				}
				if !l.Done() {
					t.Fatal("link not Done after post-expiry Approve rollback")
				}
				if st, _, _, _ := l.State(); st != StateExpired {
					t.Fatalf("State = %q, want %q", st, StateExpired)
				}
				res := recvClaim(t, claimCh)
				if !errors.Is(res.err, ErrInvalid) || res.name != "" {
					t.Fatalf("waiting claimer got %+v, want ErrInvalid", res)
				}

				// After decidedTTL + GC, entry is removed.
				clk.Advance(decidedTTL + time.Second)
				_ = r.Create("room-1", KindNode)
				ll.mu.Lock()
				_, leaked := ll.links[l.Secret]
				ll.mu.Unlock()
				if leaked {
					t.Fatal("rolled-back expired link leaked after decidedTTL + gcLocked")
				}
			})
		}
	})

	t.Run("gc_racing_live_claimer_at_expiry_returns_err_invalid", func(t *testing.T) {
		t.Parallel()

		// Deterministic path: gcLocked runs while a live claimer is waiting past Expires.
		clk := newFakeClock(time.Now())
		r := New()
		r.now = clk.Now
		l := r.Create("room-1", KindNode)
		pending := make(chan struct{})
		claimCh := make(chan claimed, 1)
		go func() {
			room, name, err := r.Claim(context.Background(), l.Secret, Claim{Kind: KindNode, Key: "k1"}, func(string) { close(pending) })
			claimCh <- claimed{room, name, err}
		}()
		<-pending

		clk.Advance(NodeTTL + time.Second)
		_ = r.Create("room-1", KindNode) // triggers gcLocked

		res := recvClaim(t, claimCh)
		if !errors.Is(res.err, ErrInvalid) || res.name != "" {
			t.Fatalf("live claimer after gcLocked got %+v, want ErrInvalid (never nil)", res)
		}
		if !l.Done() {
			t.Fatal("expired link not Done after gcLocked")
		}
		if st, _, _, _ := l.State(); st != StateExpired {
			t.Fatalf("State = %q, want %q", st, StateExpired)
		}

		// Concurrent real-timer race: gcLocked races expire.C right at expiry.
		rReal := New()
		llReal := rReal.links.(*localLinks)
		for i := range 20 {
			lr := rReal.Create("room-1", KindNode)
			llReal.mu.Lock()
			lr.Expires = time.Now().Add(5 * time.Millisecond)
			llReal.mu.Unlock()

			ch := make(chan claimed, 1)
			go func() {
				room, name, err := rReal.Claim(context.Background(), lr.Secret, Claim{Kind: KindNode, Key: fmt.Sprintf("k-%d", i)}, nil)
				ch <- claimed{room, name, err}
			}()

			stopGC := make(chan struct{})
			var gcWG sync.WaitGroup
			gcWG.Add(1)
			go func() {
				defer gcWG.Done()
				for {
					select {
					case <-stopGC:
						return
					default:
						llReal.mu.Lock()
						llReal.gcLocked()
						llReal.mu.Unlock()
					}
				}
			}()

			got := recvClaim(t, ch)
			close(stopGC)
			gcWG.Wait()
			if !errors.Is(got.err, ErrInvalid) || got.name != "" {
				t.Fatalf("iter %d: live claimer racing gcLocked got %+v, want ErrInvalid (never nil)", i, got)
			}
		}
	})
}

func TestRedisApproveConcurrencyRaces(t *testing.T) {
	t.Parallel()

	t.Run("cross_edge_deny_cancel_cannot_preempt_active_approve", func(t *testing.T) {
		t.Parallel()
		for _, action := range []struct {
			name string
			fn   func(*Link)
		}{
			{"deny", (*Link).Deny},
			{"cancel", (*Link).Cancel},
		} {
			action := action
			t.Run(action.name, func(t *testing.T) {
				t.Parallel()
				_, a, b := redisEdges(t)
				lA := a.Create("room-1", KindNode)
				got := claimAsync(context.Background(), b, lA.Secret, Claim{Kind: KindNode, Key: "nk1"})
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
						return "gpu-redis", nil
					})
				}()
				<-inAdd

				// Edge B tries to Deny/Cancel while Edge A holds the approval lease.
				action.fn(lB)
				close(releaseAdd)

				if err := <-approveErr; err != nil {
					t.Fatalf("Approve err = %v", err)
				}
				res := recvClaim(t, got)
				if res.err != nil || res.name != "gpu-redis" {
					t.Fatalf("claimer got %+v, want approved gpu-redis", res)
				}
				if st, _, _, name := lB.State(); st != StateApproved || name != "gpu-redis" {
					t.Fatalf("Edge B state = (%q, %q), want (approved, gpu-redis)", st, name)
				}
			})
		}
	})

	t.Run("cross_edge_duplicate_approve_serialized", func(t *testing.T) {
		t.Parallel()
		_, a, b := redisEdges(t)
		lA := a.Create("room-1", KindNode)
		got := claimAsync(context.Background(), b, lA.Secret, Claim{Kind: KindNode, Key: "nk1"})
		waitPending(t, lA)
		lB, err := b.Get("room-1", lA.Secret)
		if err != nil {
			t.Fatal(err)
		}

		var calls atomic.Int32
		inAdd := make(chan struct{})
		releaseAdd := make(chan struct{})
		errACh := make(chan error, 1)
		go func() {
			errACh <- lA.Approve(func(Claim) (string, error) {
				calls.Add(1)
				close(inAdd)
				<-releaseAdd
				return "gpu-a", nil
			})
		}()
		<-inAdd

		errB := lB.Approve(func(Claim) (string, error) {
			calls.Add(1)
			return "gpu-b", nil
		})
		if !errors.Is(errB, ErrApprovalInProgress) {
			t.Fatalf("Edge B concurrent Approve err = %v, want ErrApprovalInProgress", errB)
		}
		close(releaseAdd)
		if errA := <-errACh; errA != nil {
			t.Fatalf("Edge A Approve err = %v", errA)
		}
		if calls.Load() != 1 {
			t.Fatalf("add called %d times, want 1", calls.Load())
		}
		if res := recvClaim(t, got); res.err != nil || res.name != "gpu-a" {
			t.Fatalf("claimer got %+v, want gpu-a", res)
		}
	})

	t.Run("cross_edge_recoverable_errors_allow_retry", func(t *testing.T) {
		t.Parallel()
		_, a, b := redisEdges(t)
		lA := a.Create("room-1", KindNode)
		got := claimAsync(context.Background(), b, lA.Secret, Claim{Kind: KindNode, Key: "nk1"})
		waitPending(t, lA)
		lB, err := b.Get("room-1", lA.Secret)
		if err != nil {
			t.Fatal(err)
		}

		// Edge A fails with ErrNameTaken, then ErrUnavailable; both release the lease.
		if err := lA.Approve(func(Claim) (string, error) { return "", fmt.Errorf("dup: %w", store.ErrNameTaken) }); !errors.Is(err, store.ErrNameTaken) {
			t.Fatalf("ErrNameTaken err = %v", err)
		}
		if lA.Done() || lB.Done() {
			t.Fatal("link became Done after recoverable ErrNameTaken")
		}
		if err := lA.Approve(func(Claim) (string, error) { return "", store.ErrUnavailable }); !errors.Is(err, store.ErrUnavailable) {
			t.Fatalf("ErrUnavailable err = %v", err)
		}
		if lA.Done() || lB.Done() {
			t.Fatal("link became Done after recoverable ErrUnavailable")
		}

		// Edge B retries with a new name and succeeds.
		if err := lB.Approve(func(Claim) (string, error) { return "gpu-edge-b", nil }); err != nil {
			t.Fatalf("Edge B retry Approve err = %v", err)
		}
		if res := recvClaim(t, got); res.err != nil || res.name != "gpu-edge-b" {
			t.Fatalf("claimer got %+v, want gpu-edge-b", res)
		}
	})

	t.Run("cross_edge_expiry_waits_for_active_approve", func(t *testing.T) {
		t.Parallel()
		_, a, b := redisEdges(t)
		now := time.Now()
		a.now = func() time.Time { return now }
		b.now = func() time.Time { return now }
		lA := a.Create("room-1", KindNode)
		// Rewrite link with a very short real expiry so claimer's expire timer fires mid-add.
		shortExp := time.Now().Add(250 * time.Millisecond)
		lA.Expires = shortExp
		ctx, cancel := redisCtx()
		_ = a.links.(*redisLinks).cas(ctx, lA.Secret, func(cur redisLink, ok bool) (redisLink, time.Duration, bool, error) {
			cur.Expires = shortExp
			return cur, 5 * time.Second, true, nil
		})
		cancel()
		a.now = time.Now
		b.now = time.Now

		got := claimAsync(context.Background(), b, lA.Secret, Claim{Kind: KindNode, Key: "nk-exp"})
		waitPending(t, lA)

		inAdd := make(chan struct{})
		approveErr := make(chan error, 1)
		go func() {
			approveErr <- lA.Approve(func(Claim) (string, error) {
				close(inAdd)
				if d := time.Until(shortExp) + 80*time.Millisecond; d > 0 {
					time.Sleep(d)
				}
				return "gpu-redis-exp", nil
			})
		}()
		<-inAdd

		if err := <-approveErr; err != nil {
			t.Fatalf("Approve err = %v", err)
		}
		if res := recvClaim(t, got); res.err != nil || res.name != "gpu-redis-exp" {
			t.Fatalf("claimer got %+v, want approved gpu-redis-exp", res)
		}
	})
}
