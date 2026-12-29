package push

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

type memRegistry struct {
	mu     sync.Mutex
	eps    map[string]store.PushEndpoint
	claims map[string]string
}

func newMemRegistry() *memRegistry {
	return &memRegistry{
		eps:    map[string]store.PushEndpoint{},
		claims: map[string]string{},
	}
}

func (r *memRegistry) PutPushEndpoint(ep store.PushEndpoint) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.eps[ep.FP] = ep
	return nil
}

func (r *memRegistry) GetPushEndpoint(fp string) (store.PushEndpoint, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	ep, ok := r.eps[fp]
	return ep, ok, nil
}

func (r *memRegistry) DeletePushEndpoint(fp string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.eps, fp)
	delete(r.claims, fp)
	return nil
}

func (r *memRegistry) UpdatePushEndpoint(fp string, fn func(cur store.PushEndpoint, found bool) (store.PushEndpoint, store.PushUpdateAction, error)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	cur, found := r.eps[fp]
	next, action, err := fn(cur, found)
	if err != nil {
		return err
	}
	switch action {
	case store.PushUpdateAbort:
		return nil
	case store.PushUpdatePut:
		if next.FP == "" {
			next.FP = fp
		}
		r.eps[fp] = next
		return nil
	case store.PushUpdateDelete:
		delete(r.eps, fp)
		delete(r.claims, fp)
		return nil
	default:
		return nil
	}
}

func (r *memRegistry) ClaimLiveStart(fp, startToken string, _ time.Duration) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.claims[fp]; exists {
		return false, nil
	}
	r.claims[fp] = startToken
	return true, nil
}

func (r *memRegistry) ReleaseLiveStart(fp string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.claims, fp)
	return nil
}

func (r *memRegistry) hasClaim(fp string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.claims[fp]
	return ok
}

// stubProvider is a zero-HTTP, zero-crypto Provider for testing Sender directly.
type stubProvider struct {
	fn   func(ctx context.Context, ep Endpoint) error
	done chan struct{}
}

func (s *stubProvider) call(ctx context.Context, ep Endpoint) error {
	var err error
	if s.fn != nil {
		err = s.fn(ctx, ep)
	}
	if s.done != nil {
		s.done <- struct{}{}
	}
	return err
}

func (s *stubProvider) Push(ctx context.Context, ep Endpoint, _ *proto.AlertEnvelope) error {
	return s.call(ctx, ep)
}

func (s *stubProvider) Dismiss(ctx context.Context, ep Endpoint, _ *proto.AlertDismiss) error {
	return s.call(ctx, ep)
}

func (s *stubProvider) PushLive(ctx context.Context, ep Endpoint, _ LiveSummary) error {
	return s.call(ctx, ep)
}

func TestSenderPruneCAS(t *testing.T) {
	t.Parallel()

	t.Run("alert_and_dismiss_device_token", func(t *testing.T) {
		t.Parallel()
		for _, op := range []string{"alert", "dismiss"} {
			for _, tc := range []struct {
				name       string
				err        error
				reregister bool
				wantRemain bool
			}{
				{"ErrBadToken prunes matching token", ErrBadToken, false, false},
				{"ErrBadToken does not prune re-registered token", ErrBadToken, true, true},
				{"non-ErrBadToken error does not prune", errors.New("transient 500"), false, true},
			} {
				t.Run(op+"/"+tc.name, func(t *testing.T) {
					t.Parallel()
					reg := newMemRegistry()
					fp, oldTok, newTok := "SHA256:app-fp", "tok-old", "tok-new"
					_ = reg.PutPushEndpoint(store.PushEndpoint{
						FP: fp, RoomID: "room-1", Platform: "ios", Env: "prod", Token: oldTok,
					})

					done := make(chan struct{}, 1)
					prov := &stubProvider{
						done: done,
						fn: func(_ context.Context, _ Endpoint) error {
							if tc.reregister {
								_ = reg.PutPushEndpoint(store.PushEndpoint{
									FP: fp, RoomID: "room-1", Platform: "ios", Env: "prod", Token: newTok,
								})
							}
							return tc.err
						},
					}
					sender := NewSender(prov, reg, SenderOptions{Workers: 1, QueueSize: 4})
					ep := Endpoint{FP: fp, Platform: "ios", Env: "prod", Token: oldTok, Room: "room-1", Node: "gpu"}

					var ok bool
					if op == "alert" {
						ok = sender.Enqueue(ep, &proto.AlertEnvelope{
							ID: "id-1", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"},
						})
					} else {
						ok = sender.EnqueueDismiss(ep, &proto.AlertDismiss{ID: "id-1", Sig: "sig"})
					}
					if !ok {
						sender.Close()
						t.Fatalf("Enqueue(%s) returned false", op)
					}
					select {
					case <-done:
					case <-time.After(2 * time.Second):
						sender.Close()
						t.Fatalf("timed out waiting for %s delivery", op)
					}
					sender.Close() // waits for worker prune to finish

					got, found, err := reg.GetPushEndpoint(fp)
					if err != nil {
						t.Fatal(err)
					}
					if found != tc.wantRemain {
						t.Fatalf("found = %v, want %v (record=%+v)", found, tc.wantRemain, got)
					}
					if tc.reregister && got.Token != newTok {
						t.Fatalf("stored token = %q, want %q", got.Token, newTok)
					}
				})
			}
		}
	})

	t.Run("live_selective_pruning_and_claims", func(t *testing.T) {
		t.Parallel()
		reg := newMemRegistry()
		const fp = "SHA256:live-prune-app"
		if err := reg.PutPushEndpoint(store.PushEndpoint{
			FP:              fp,
			RoomID:          "hazy-gecko-59",
			Platform:        "ios",
			Env:             "prod",
			Token:           "devtoken01",
			LiveEnabled:     true,
			LiveStartToken:  "starttok01",
			LiveUpdateToken: "updatetok01",
			UpdatedAt:       time.Now().UTC(),
		}); err != nil {
			t.Fatal(err)
		}

		sendBadAndDrain := func(label string, ep Endpoint, sum LiveSummary) {
			t.Helper()
			done := make(chan struct{}, 1)
			badProv := &stubProvider{
				done: done,
				fn:   func(context.Context, Endpoint) error { return ErrBadToken },
			}
			sender := NewSender(badProv, reg, SenderOptions{Workers: 1, QueueSize: 4, LiveBurst: 10})
			if !sender.EnqueueLive(ep, sum) {
				sender.Close()
				t.Fatalf("EnqueueLive(%s) returned false", label)
			}
			select {
			case <-done:
			case <-time.After(2 * time.Second):
				sender.Close()
				t.Fatalf("timed out waiting for %s delivery", label)
			}
			sender.Close()
		}

		// 1. ErrBadToken on live_start clears ONLY LiveStartToken + releases claim.
		_, _ = reg.ClaimLiveStart(fp, "starttok01", time.Minute)
		sendBadAndDrain("live_start", Endpoint{
			FP: fp, Platform: "ios", Env: "prod", Token: "starttok01", TokenKind: TokenKindLiveStart, Room: "hazy-gecko-59",
		}, LiveSummary{Event: LiveEventStart, Working: 1})
		got, ok, err := reg.GetPushEndpoint(fp)
		if err != nil || !ok {
			t.Fatalf("endpoint unexpectedly deleted on live_start ErrBadToken: ok=%v err=%v", ok, err)
		}
		if got.LiveStartToken != "" || got.LiveUpdateToken != "updatetok01" || got.Token != "devtoken01" || !got.LiveEnabled {
			t.Fatalf("after live_start prune = %+v", got)
		}
		if reg.hasClaim(fp) {
			t.Fatal("live_start ErrBadToken did not release live-start claim")
		}

		// 2. ErrBadToken on live_update clears ONLY LiveUpdateToken + releases claim.
		_, _ = reg.ClaimLiveStart(fp, "starttok01", time.Minute)
		sendBadAndDrain("live_update", Endpoint{
			FP: fp, Platform: "ios", Env: "prod", Token: "updatetok01", TokenKind: TokenKindLiveUpdate, Room: "hazy-gecko-59",
		}, LiveSummary{Event: LiveEventUpdate, Working: 1})
		got, ok, err = reg.GetPushEndpoint(fp)
		if err != nil || !ok {
			t.Fatalf("endpoint unexpectedly deleted on live_update ErrBadToken: ok=%v err=%v", ok, err)
		}
		if got.LiveUpdateToken != "" || got.Token != "devtoken01" || !got.LiveEnabled {
			t.Fatalf("after live_update prune = %+v", got)
		}
		if reg.hasClaim(fp) {
			t.Fatal("live_update ErrBadToken did not release live-start claim")
		}

		// 3. Stale token mismatch preserves newly rotated live token and active claim.
		got.LiveUpdateToken = "newupdatetok02"
		if err := reg.PutPushEndpoint(got); err != nil {
			t.Fatal(err)
		}
		_, _ = reg.ClaimLiveStart(fp, "starttok02", time.Minute)
		sendBadAndDrain("stale live_update", Endpoint{
			FP: fp, Platform: "ios", Env: "prod", Token: "oldupdatetok", TokenKind: TokenKindLiveUpdate, Room: "hazy-gecko-59",
		}, LiveSummary{Event: LiveEventUpdate, Working: 1})
		got, ok, err = reg.GetPushEndpoint(fp)
		if err != nil || !ok || got.LiveUpdateToken != "newupdatetok02" {
			t.Fatalf("stale live_update cleared rotated token: %+v (ok=%v err=%v)", got, ok, err)
		}
		if !reg.hasClaim(fp) {
			t.Fatal("stale live_update unexpectedly released active live-start claim")
		}
		_ = reg.ReleaseLiveStart(fp)

		// 4. ErrBadToken on TokenKindDevice (e.g. Android FCM PushLive) deletes whole endpoint + releases claim.
		const androidFP = "SHA256:live-prune-android"
		if err := reg.PutPushEndpoint(store.PushEndpoint{
			FP: androidFP, RoomID: "hazy-gecko-59", Platform: "android", Env: "prod", Token: "fcm-tok-bad", LiveEnabled: true,
		}); err != nil {
			t.Fatal(err)
		}
		_, _ = reg.ClaimLiveStart(androidFP, "any", time.Minute)
		sendBadAndDrain("android live", Endpoint{
			FP: androidFP, Platform: "android", Env: "prod", Token: "fcm-tok-bad", TokenKind: TokenKindDevice, Room: "hazy-gecko-59",
		}, LiveSummary{Event: LiveEventUpdate, Working: 1})
		if _, ok, err := reg.GetPushEndpoint(androidFP); err != nil || ok {
			t.Fatalf("android endpoint still exists after device token ErrBadToken: ok=%v err=%v", ok, err)
		}
		if reg.hasClaim(androidFP) {
			t.Fatal("device ErrBadToken did not release live-start claim")
		}
	})
}

func TestSenderRateLimitAndBucketIsolation(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	curTime := time.Unix(1700000000, 0)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		mu.Lock()
		curTime = curTime.Add(d)
		mu.Unlock()
	}

	sender := NewSender(&stubProvider{}, nil, SenderOptions{
		Workers:   2,
		QueueSize: 64,
		Now:       nowFn,
	})
	defer sender.Close()

	fp := "SHA256:app-fp"
	ep := Endpoint{FP: fp, Platform: "ios", Env: "prod", Token: "tok-1", Room: "r", Node: "n"}
	env := &proto.AlertEnvelope{ID: "id", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}
	dismiss := &proto.AlertDismiss{ID: "id", Sig: "sig"}

	// 1. Alert burst (5): first 5 succeed, next 3 drop immediately.
	for i := range DefaultTokenBurst {
		if !sender.Enqueue(ep, env) {
			t.Fatalf("alert %d unexpectedly dropped", i)
		}
	}
	for i := range 3 {
		if sender.Enqueue(ep, env) {
			t.Fatalf("over-budget alert %d unexpectedly accepted", i)
		}
	}
	if _, rateDrops := sender.Dropped(); rateDrops != 3 {
		t.Fatalf("rateDrops = %d, want 3", rateDrops)
	}

	// Different token has its own independent alert bucket.
	ep2 := ep
	ep2.Token = "tok-2"
	if !sender.Enqueue(ep2, env) {
		t.Fatal("different token unexpectedly rate-limited")
	}

	// 2. Dismiss burst (10) is isolated from exhausted alert bucket on the same token.
	for i := range DefaultDismissTokenBurst {
		if !sender.EnqueueDismiss(ep, dismiss) {
			t.Fatalf("dismiss %d unexpectedly starved by exhausted alert bucket", i)
		}
	}
	if sender.EnqueueDismiss(ep, dismiss) {
		t.Fatal("dismiss over burst unexpectedly accepted")
	}
	// Invalid dismiss returns false without consuming or panicking.
	if sender.EnqueueDismiss(ep, nil) || sender.EnqueueDismiss(ep, &proto.AlertDismiss{ID: "x"}) {
		t.Fatal("invalid dismiss unexpectedly enqueued")
	}

	// 3. Live burst is isolated from alert and dismiss buckets on the same token.
	for i := range DefaultLiveTokenBurst {
		if !sender.EnqueueLive(ep, LiveSummary{Event: LiveEventUpdate, Working: i + 1}) {
			t.Fatalf("live %d unexpectedly starved by exhausted alert/dismiss buckets", i)
		}
	}
	if sender.EnqueueLive(ep, LiveSummary{Event: LiveEventUpdate, Working: 99}) {
		t.Fatal("live over burst unexpectedly accepted")
	}

	// 4. Advance 2s -> dismiss refills 1 token while alert (5s interval) is still empty.
	advance(DefaultDismissTokenInterval)
	if !sender.EnqueueDismiss(ep, dismiss) {
		t.Fatal("dismiss token did not refill after 2s")
	}
	if sender.Enqueue(ep, env) {
		t.Fatal("alert token refilled prematurely at 2s")
	}

	// Advance remaining 3s (total 5s) -> alert refills 1 token, then rejects next.
	advance(DefaultTokenInterval - DefaultDismissTokenInterval)
	if !sender.Enqueue(ep, env) {
		t.Fatal("alert token did not refill after 5s")
	}
	if sender.Enqueue(ep, env) {
		t.Fatal("second alert after 5s unexpectedly accepted")
	}

	// 5. Empty token is rejected cleanly without allocating rate limiters under "".
	emptyEP := Endpoint{FP: fp, Platform: "ios", Env: "prod", Token: "", Room: "r1"}
	if sender.Enqueue(emptyEP, env) || sender.EnqueueDismiss(emptyEP, dismiss) || sender.EnqueueLive(emptyEP, LiveSummary{Event: LiveEventUpdate, Working: 1}) {
		t.Fatal("empty token unexpectedly enqueued")
	}
	sender.mu.Lock()
	hasA := sender.limiters.has("")
	hasD := sender.dismissLimiters.has("")
	hasL := sender.liveLimiters.has("")
	sender.mu.Unlock()
	if hasA || hasD || hasL {
		t.Fatalf("empty token created limiter entries: alert=%v dismiss=%v live=%v", hasA, hasD, hasL)
	}
}

func TestSenderBoundedQueueBackpressure(t *testing.T) {
	t.Parallel()
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	bp := &stubProvider{fn: func(ctx context.Context, _ Endpoint) error {
		select {
		case started <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}}
	sender := NewSender(bp, nil, SenderOptions{Workers: 1, QueueSize: 2, Burst: 100})
	defer func() {
		close(release)
		sender.Close()
	}()

	fp := "SHA256:app"
	env := &proto.AlertEnvelope{ID: "id", CT: "ct", Sig: "sig", Keys: map[string]string{fp: "dek"}}
	ep := Endpoint{FP: fp, Platform: "ios", Env: "prod", Token: "tok-1", Room: "r", Node: "n"}

	if !sender.Enqueue(ep, env) {
		t.Fatal("first Enqueue failed")
	}
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("worker did not start")
	}
	if !sender.Enqueue(ep, env) || !sender.Enqueue(ep, env) {
		t.Fatal("expected queue to accept 2 buffered jobs")
	}
	if sender.Enqueue(ep, env) || sender.Enqueue(ep, env) {
		t.Fatal("expected full queue to drop overflow jobs")
	}
	qDrops, rDrops := sender.Dropped()
	if qDrops != 2 || rDrops != 0 {
		t.Fatalf("Dropped() = (queue=%d, rate=%d), want (2, 0)", qDrops, rDrops)
	}
}

func TestNewFromEnv(t *testing.T) {
	_, apnsPEM := newTestP8Key(t)
	_, fcmPEM := newTestRSAKeyPKCS8(t)
	rawSA := makeServiceAccountJSON(t, "proj-from-json", "svc@proj.iam.gserviceaccount.com", fcmPEM, "")
	b64SA := base64.StdEncoding.EncodeToString([]byte(rawSA))

	clearAll := func(t *testing.T) {
		t.Helper()
		for _, k := range []string{
			"TUNN_APNS_KEY_ID", "TUNN_APNS_TEAM_ID", "TUNN_APNS_BUNDLE_ID", "TUNN_APNS_KEY_P8",
			"TUNN_FCM_SERVICE_ACCOUNT_JSON", "TUNN_FCM_PROJECT_ID",
		} {
			t.Setenv(k, "")
		}
	}

	cases := []struct {
		name          string
		env           map[string]string
		wantNil       bool
		wantErr       bool
		wantPlatforms []string
		wantFCMProj   string
	}{
		{
			name:    "unset returns real nil provider",
			wantNil: true,
		},
		{
			name: "partial APNs env disables push cleanly",
			env: map[string]string{
				"TUNN_APNS_KEY_ID":    "KEY1",
				"TUNN_APNS_TEAM_ID":   "TEAM1",
				"TUNN_APNS_BUNDLE_ID": "sh.tunn.app",
			},
			wantNil: true,
		},
		{
			name: "APNs only",
			env: map[string]string{
				"TUNN_APNS_KEY_ID":    "KEY1",
				"TUNN_APNS_TEAM_ID":   "TEAM1",
				"TUNN_APNS_BUNDLE_ID": "sh.tunn.app",
				"TUNN_APNS_KEY_P8":    apnsPEM,
			},
			wantPlatforms: []string{"ios"},
		},
		{
			name: "FCM only raw JSON uses JSON project_id",
			env: map[string]string{
				"TUNN_FCM_SERVICE_ACCOUNT_JSON": rawSA,
			},
			wantPlatforms: []string{"android"},
			wantFCMProj:   "proj-from-json",
		},
		{
			name: "FCM base64 JSON with project_id override",
			env: map[string]string{
				"TUNN_FCM_SERVICE_ACCOUNT_JSON": b64SA,
				"TUNN_FCM_PROJECT_ID":           "proj-override",
			},
			wantPlatforms: []string{"android"},
			wantFCMProj:   "proj-override",
		},
		{
			name: "both APNs and FCM",
			env: map[string]string{
				"TUNN_APNS_KEY_ID":              "KEY1",
				"TUNN_APNS_TEAM_ID":             "TEAM1",
				"TUNN_APNS_BUNDLE_ID":           "sh.tunn.app",
				"TUNN_APNS_KEY_P8":              apnsPEM,
				"TUNN_FCM_SERVICE_ACCOUNT_JSON": rawSA,
			},
			wantPlatforms: []string{"android", "ios"},
		},
		{
			name: "invalid FCM JSON returns error",
			env: map[string]string{
				"TUNN_FCM_SERVICE_ACCOUNT_JSON": "{not-json",
			},
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearAll(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			prov, err := NewFromEnv()
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error from NewFromEnv")
				}
				return
			}
			if err != nil {
				t.Fatalf("NewFromEnv: %v", err)
			}
			if tc.wantNil {
				if prov != nil {
					t.Fatalf("NewFromEnv() = %#v, want real nil interface", prov)
				}
				if s := NewSender(prov, nil, SenderOptions{}); s != nil {
					t.Fatalf("NewSender(nil) = %#v, want nil", s)
				}
				if fp, ferr := NewFCMFromEnv(); ferr != nil || fp != nil {
					t.Fatalf("NewFCMFromEnv() = (%#v, %v), want (nil, nil)", fp, ferr)
				}
				return
			}
			r, ok := prov.(*Router)
			if !ok {
				t.Fatalf("provider type = %T, want *Router", prov)
			}
			if got := r.Platforms(); !slices.Equal(got, tc.wantPlatforms) {
				t.Fatalf("Platforms() = %v, want %v", got, tc.wantPlatforms)
			}
			if tc.wantFCMProj != "" {
				fp, ferr := NewFCMFromEnv()
				if ferr != nil {
					t.Fatalf("NewFCMFromEnv: %v", ferr)
				}
				fcm, ok := fp.(*FCM)
				if !ok || fcm.projectID != tc.wantFCMProj {
					t.Fatalf("NewFCMFromEnv() = %#v, want projectID=%q", fp, tc.wantFCMProj)
				}
			}
		})
	}
}

func TestSenderTokenLimiterBoundedLRUUnderChurn(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	now := time.Unix(1700000000, 0)
	nowFn := func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}

	sender := NewSender(&stubProvider{}, nil, SenderOptions{
		Workers:   1,
		QueueSize: 4,
		Now:       nowFn,
	})
	defer sender.Close()

	// Exhaust a hot token's alert bucket first, then churn 3x cap unique tokens
	// while periodically touching the hot token to verify LRU retention and cap.
	const hotTok = "tok-hot"
	for range DefaultTokenBurst {
		if !sender.allowToken(hotTok) {
			t.Fatal("hot token burst unexpectedly rejected")
		}
	}
	if sender.allowToken(hotTok) {
		t.Fatal("hot token unexpectedly allowed past burst")
	}

	n := limiterSweepThreshold * 3
	start := time.Now()
	for i := 0; i < n; i++ {
		tok := fmt.Sprintf("tok-%d", i)
		sender.allowToken(tok)
		sender.allowDismissToken(tok)
		sender.allowLiveToken(tok)
		if i%(limiterSweepThreshold/2) == 0 {
			// Touch hotTok so it stays near the MRU head and remains rate-limited.
			if sender.allowToken(hotTok) {
				t.Fatalf("hot token bucket reset prematurely at iter %d", i)
			}
		}
	}
	elapsed := time.Since(start)

	sender.mu.Lock()
	alertLen := sender.limiters.len()
	dismissLen := sender.dismissLimiters.len()
	liveLen := sender.liveLimiters.len()
	hasHot := sender.limiters.has(hotTok)
	hasOldest := sender.limiters.has("tok-0")
	sender.mu.Unlock()

	if alertLen > limiterSweepThreshold || dismissLen > limiterSweepThreshold || liveLen > limiterSweepThreshold {
		t.Fatalf("limiter sizes exceeded cap %d: alert=%d dismiss=%d live=%d",
			limiterSweepThreshold, alertLen, dismissLen, liveLen)
	}
	if !hasHot {
		t.Fatal("recently-touched hot token was evicted from LRU")
	}
	if hasOldest {
		t.Fatal("oldest token tok-0 was not evicted after 3x cap churn")
	}
	if elapsed > 5*time.Second {
		t.Fatalf("token churn took %v (expected linear O(1) per op)", elapsed)
	}

	// Advancing past limiterStaleAge prunes stale entries on next insert.
	advance(limiterStaleAge + time.Second)
	sender.allowToken("tok-after-expiry")
	sender.mu.Lock()
	afterLen := sender.limiters.len()
	sender.mu.Unlock()
	if afterLen != 1 {
		t.Fatalf("stale entries not evicted after expiry window: len=%d, want 1", afterLen)
	}
}
