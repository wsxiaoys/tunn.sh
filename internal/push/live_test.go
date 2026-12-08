package push

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"golang.org/x/crypto/ssh"
	"golang.org/x/time/rate"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

type recordedLivePush struct {
	ep      Endpoint
	summary LiveSummary
}

type fakeLiveProvider struct {
	ch chan recordedLivePush
}

func newFakeLiveProvider() *fakeLiveProvider {
	return &fakeLiveProvider{ch: make(chan recordedLivePush, 32)}
}

func (f *fakeLiveProvider) Push(context.Context, Endpoint, *proto.AlertEnvelope) error { return nil }
func (f *fakeLiveProvider) Dismiss(context.Context, Endpoint, *proto.AlertDismiss) error {
	return nil
}
func (f *fakeLiveProvider) PushLive(_ context.Context, ep Endpoint, summary LiveSummary) error {
	f.ch <- recordedLivePush{ep: ep, summary: summary}
	return nil
}

func recvLivePush(t *testing.T, ch <-chan recordedLivePush) recordedLivePush {
	t.Helper()
	select {
	case rec := <-ch:
		return rec
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live summary push")
		return recordedLivePush{}
	}
}

func expectNoLivePush(t *testing.T, ch <-chan recordedLivePush, wait time.Duration) {
	t.Helper()
	select {
	case extra := <-ch:
		t.Fatalf("unexpected live summary push: %+v", extra)
	case <-time.After(wait):
	}
}

func waitUntil(t *testing.T, timeout time.Duration, cond func() bool, onTimeout func()) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			onTimeout()
			return
		}
	}
}

func waitForPushEndpoint(t *testing.T, reg store.PushRegistry, fp string, pred func(store.PushEndpoint, bool) bool) store.PushEndpoint {
	t.Helper()
	var (
		ep    store.PushEndpoint
		found bool
		err   error
	)
	waitUntil(t, time.Second, func() bool {
		ep, found, err = reg.GetPushEndpoint(fp)
		return err == nil && pred(ep, found)
	}, func() {
		t.Fatalf("timed out waiting for push endpoint %s condition (last=%+v found=%v err=%v)", fp, ep, found, err)
	})
	return ep
}

func newTestPubKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return store.KeyString(pk)
}

func newTestRedisStore(t *testing.T) (*store.Redis, string) {
	t.Helper()
	mr := miniredis.RunT(t)
	c, err := store.ConnectRedis("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	st := store.NewRedis(c, "test-edge")
	room, err := st.CreateRoom(newTestPubKey(t))
	if err != nil {
		t.Fatal(err)
	}
	return st, room.ID
}

func TestLiveCoordinatorLifecycleAndPlatforms(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)

	iosOptIn, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-live")
	if err != nil {
		t.Fatal(err)
	}
	iosOptOut, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-off")
	if err != nil {
		t.Fatal(err)
	}
	androidOptIn, err := st.AddDevice(roomID, newTestPubKey(t), "pixel-live")
	if err != nil {
		t.Fatal(err)
	}

	iosEP := store.PushEndpoint{
		FP:             iosOptIn.Fingerprint(),
		RoomID:         roomID,
		Platform:       "ios",
		Env:            "prod",
		Token:          "iosdev01",
		LiveEnabled:    true,
		LiveStartToken: "iosstart01",
		UpdatedAt:      time.Now().UTC(),
	}
	if err := st.PutPushEndpoint(iosEP); err != nil {
		t.Fatal(err)
	}
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:             iosOptOut.Fingerprint(),
		RoomID:         roomID,
		Platform:       "ios",
		Env:            "prod",
		Token:          "iosoff01",
		LiveEnabled:    false,
		LiveStartToken: "iosoffstart",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:          androidOptIn.Fingerprint(),
		RoomID:      roomID,
		Platform:    "android",
		Env:         "prod",
		Token:       "fcm-live-01",
		LiveEnabled: true,
		UpdatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	androidProv := newFakeLiveProvider()
	router := NewRouter(map[string]Provider{
		"ios":     iosProv,
		"android": androidProv,
	})
	sender := NewSender(router, st, SenderOptions{Workers: 2, QueueSize: 32, LiveBurst: 50})
	t.Cleanup(sender.Close)

	var (
		mu       sync.Mutex
		cur      LiveSummary
		reported bool
	)
	setCounts := func(c LiveSummary, rep bool) {
		mu.Lock()
		cur, reported = c, rep
		mu.Unlock()
	}
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, reported
	}, LiveOptions{
		Debounce:  25 * time.Millisecond,
		EndLinger: 40 * time.Millisecond,
	})
	t.Cleanup(coord.Close)

	// 1. Rapid Schedule calls coalesce into one dispatch per opted-in device.
	setCounts(LiveSummary{Working: 1}, true)
	coord.Schedule(roomID)
	setCounts(LiveSummary{Working: 3}, true)
	coord.Schedule(roomID)

	iosRec := recvLivePush(t, iosProv.ch)
	if iosRec.ep.FP != iosOptIn.Fingerprint() || iosRec.ep.Token != "iosstart01" ||
		iosRec.ep.TokenKind != TokenKindLiveStart ||
		iosRec.summary.Event != LiveEventStart ||
		iosRec.summary.Working != 3 || !iosRec.summary.HighPriority {
		t.Fatalf("unexpected iOS start: %+v", iosRec)
	}
	andRec := recvLivePush(t, androidProv.ch)
	if andRec.ep.FP != androidOptIn.Fingerprint() || andRec.ep.Token != "fcm-live-01" ||
		andRec.ep.TokenKind != TokenKindDevice ||
		andRec.summary.Event != LiveEventUpdate ||
		andRec.summary.Working != 3 || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android initial update: %+v", andRec)
	}
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)

	// 2. Update before iOS uploads update_token: iOS does NOT spam start, Android gets normal update.
	setCounts(LiveSummary{Working: 4}, true)
	coord.Sync(roomID)
	andRec = recvLivePush(t, androidProv.ch)
	if andRec.summary.Event != LiveEventUpdate || andRec.summary.Working != 4 || andRec.summary.HighPriority {
		t.Fatalf("unexpected Android normal update: %+v", andRec)
	}
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)

	// 3. iOS uploads update_token -> gets immediate update while Android is deduped.
	iosEP.LiveUpdateToken = "iosupd01"
	if err := st.PutPushEndpoint(iosEP); err != nil {
		t.Fatal(err)
	}
	coord.Sync(roomID)
	iosRec = recvLivePush(t, iosProv.ch)
	if iosRec.ep.Token != "iosupd01" || iosRec.ep.TokenKind != TokenKindLiveUpdate ||
		iosRec.summary.Event != LiveEventUpdate || iosRec.summary.Working != 4 {
		t.Fatalf("unexpected iOS update after update_token: %+v", iosRec)
	}
	expectNoLivePush(t, androidProv.ch, 60*time.Millisecond)

	// 4. Transition to blocked & error -> HighPriority=true on both platforms.
	setCounts(LiveSummary{Working: 2, Blocked: 1, Error: 1}, true)
	coord.Sync(roomID)
	iosRec = recvLivePush(t, iosProv.ch)
	andRec = recvLivePush(t, androidProv.ch)
	if iosRec.summary.Blocked != 1 || iosRec.summary.Error != 1 || !iosRec.summary.HighPriority {
		t.Fatalf("unexpected iOS blocked/error update: %+v", iosRec)
	}
	if andRec.summary.Blocked != 1 || andRec.summary.Error != 1 || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android blocked/error update: %+v", andRec)
	}

	// 5. Unchanged counts -> deduped.
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)
	expectNoLivePush(t, androidProv.ch, 60*time.Millisecond)

	// 6. Drop to 0 active -> iOS lingers active with Done=1 then receives end
	// after EndLinger; Android receives end immediately, then both dedupe.
	setCounts(LiveSummary{Done: 2}, true)
	coord.Sync(roomID)
	iosRec = recvLivePush(t, iosProv.ch)
	andRec = recvLivePush(t, androidProv.ch)
	if iosRec.summary.Event != LiveEventUpdate || iosRec.summary.Done != 1 || !iosRec.summary.HighPriority ||
		iosRec.summary.StaleAfter != 40*time.Millisecond || iosRec.ep.Token != "iosupd01" {
		t.Fatalf("unexpected iOS linger update: %+v", iosRec)
	}
	if andRec.summary.Event != LiveEventEnd || andRec.summary.Done != 1 || andRec.ep.Token != "fcm-live-01" {
		t.Fatalf("unexpected Android end: %+v", andRec)
	}
	// After EndLinger expires, iOS receives immediate-dismissal LiveEventEnd.
	iosRec = recvLivePush(t, iosProv.ch)
	if iosRec.summary.Event != LiveEventEnd || iosRec.summary.Done != 1 || iosRec.ep.Token != "iosupd01" {
		t.Fatalf("unexpected iOS end after linger: %+v", iosRec)
	}
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)
	expectNoLivePush(t, androidProv.ch, 60*time.Millisecond)

	// 7. ClearSubscriber resets cached state so re-syncing active counts starts fresh.
	setCounts(LiveSummary{Working: 1}, true)
	coord.ClearSubscriber(roomID, androidOptIn.Fingerprint())
	coord.Sync(roomID)
	// iOS has ended its old update_token, so it falls back to LiveStartToken.
	iosRec = recvLivePush(t, iosProv.ch)
	if iosRec.ep.Token != "iosstart01" || iosRec.summary.Event != LiveEventStart {
		t.Fatalf("unexpected iOS restart after end: %+v", iosRec)
	}
	andRec = recvLivePush(t, androidProv.ch)
	if andRec.summary.Event != LiveEventUpdate || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android update after clear: %+v", andRec)
	}
}

func TestLiveCoordinatorOrphanedIOSUpdateTokenGuardedByReportedCounts(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-orphan")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:              iosApp.Fingerprint(),
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev01",
		LiveEnabled:     true,
		LiveStartToken:  "start01",
		LiveUpdateToken: "orphanupd01",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	t.Cleanup(sender.Close)

	reported := false
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		return LiveSummary{}, reported
	}, LiveOptions{Debounce: 20 * time.Millisecond})
	t.Cleanup(coord.Close)

	// Before any node reports Counts, Sync must NOT prematurely send LiveEventEnd.
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)

	// Once a node explicitly reports 0-active Counts, send one LiveEventEnd then stop.
	reported = true
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.ep.Token != "orphanupd01" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventEnd || rec.summary.Done != 1 {
		t.Fatalf("unexpected orphan end: %+v", rec)
	}
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)
}

func TestLiveCoordinatorNilAndCloseSafety(t *testing.T) {
	t.Parallel()
	var nilCoord *LiveCoordinator
	nilCoord.Schedule("room-1")
	nilCoord.Sync("room-1")
	nilCoord.ClearSubscriber("room-1", "fp-1")
	nilCoord.DropRoom("room-1")
	nilCoord.Close()

	st, roomID := newTestRedisStore(t)
	if c := NewLiveCoordinator(st, nil, func(string) (LiveSummary, bool) { return LiveSummary{}, false }, LiveOptions{}); c != nil {
		t.Fatalf("NewLiveCoordinator with nil sender = %v, want nil", c)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 8, LiveBurst: 10})
	t.Cleanup(sender.Close)
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		return LiveSummary{Working: 1}, true
	}, LiveOptions{Debounce: 50 * time.Millisecond})

	coord.Schedule(roomID)
	coord.DropRoom(roomID)
	coord.Schedule(roomID)
	coord.Close()
	coord.Close() // idempotent
	coord.Schedule(roomID)
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 80*time.Millisecond)
}

func TestLiveEndClearsIOSUpdateTokenAndFreshEdgeStartsNewActivity(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-end")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:              fp,
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev01",
		LiveEnabled:     true,
		LiveStartToken:  "start01",
		LiveUpdateToken: "upd01",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	provA := newFakeLiveProvider()
	senderA := NewSender(provA, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	t.Cleanup(senderA.Close)

	var (
		mu       sync.Mutex
		cur      LiveSummary
		reported bool
	)
	setCounts := func(c LiveSummary, rep bool) {
		mu.Lock()
		cur, reported = c, rep
		mu.Unlock()
	}
	getCounts := func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, reported
	}

	coordA := NewLiveCoordinator(st, senderA, getCounts, LiveOptions{
		Debounce:  20 * time.Millisecond,
		EndLinger: 40 * time.Millisecond,
	})
	t.Cleanup(coordA.Close)

	// 1. Active snapshot updates the existing activity on upd01.
	setCounts(LiveSummary{Working: 1}, true)
	coordA.Sync(roomID)
	rec := recvLivePush(t, provA.ch)
	if rec.ep.Token != "upd01" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventUpdate || rec.summary.Working != 1 {
		t.Fatalf("unexpected initial update on edgeA: %+v", rec)
	}

	// 2. Active drops to 0: coordA sends active "All done" linger update first,
	// then after EndLinger sends LiveEventEnd to upd01 and clears LiveUpdateToken
	// in the shared registry while preserving LiveStartToken and LiveEnabled.
	setCounts(LiveSummary{Done: 1}, true)
	coordA.Sync(roomID)
	rec = recvLivePush(t, provA.ch)
	if rec.ep.Token != "upd01" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 || rec.summary.StaleAfter != 40*time.Millisecond {
		t.Fatalf("unexpected linger update on edgeA: %+v", rec)
	}
	rec = recvLivePush(t, provA.ch)
	if rec.ep.Token != "upd01" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventEnd || rec.summary.Done != 1 {
		t.Fatalf("unexpected end on edgeA: %+v", rec)
	}

	ep := waitForPushEndpoint(t, st, fp, func(ep store.PushEndpoint, found bool) bool {
		return found && ep.LiveUpdateToken == ""
	})
	if ep.LiveStartToken != "start01" || !ep.LiveEnabled {
		t.Fatalf("endpoint after end = %+v, want LiveStartToken=start01 LiveEnabled=true", ep)
	}

	// 3. Fresh edgeB (new LiveCoordinator with empty state) sees a new blocked
	// agent and must send LiveEventStart to start01, NOT LiveEventUpdate to the
	// dead upd01.
	provB := newFakeLiveProvider()
	senderB := NewSender(provB, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	t.Cleanup(senderB.Close)
	coordB := NewLiveCoordinator(st, senderB, getCounts, LiveOptions{Debounce: 20 * time.Millisecond})
	t.Cleanup(coordB.Close)

	setCounts(LiveSummary{Blocked: 1}, true)
	coordB.Sync(roomID)
	rec = recvLivePush(t, provB.ch)
	if rec.ep.Token != "start01" || rec.ep.TokenKind != TokenKindLiveStart ||
		rec.summary.Event != LiveEventStart || rec.summary.Blocked != 1 || !rec.summary.HighPriority {
		t.Fatalf("unexpected push on fresh edgeB = %+v, want LiveEventStart to start01", rec)
	}
	expectNoLivePush(t, provB.ch, 60*time.Millisecond)
}

type casInterceptStore struct {
	store.Store
	store.PushRegistry
	onGet func(fp string)
}

func (s *casInterceptStore) GetPushEndpoint(fp string) (store.PushEndpoint, bool, error) {
	if s.onGet != nil {
		s.onGet(fp)
	}
	return s.PushRegistry.GetPushEndpoint(fp)
}

func TestLiveEndClearDoesNotClobberConcurrentUpdateToken(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-cas")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	initialEP := store.PushEndpoint{
		FP:              fp,
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev-cas",
		LiveEnabled:     true,
		LiveStartToken:  "start-cas",
		LiveUpdateToken: "upd-old",
		UpdatedAt:       time.Now().UTC(),
	}
	if err := st.PutPushEndpoint(initialEP); err != nil {
		t.Fatal(err)
	}

	var armed atomic.Bool
	var getCalls atomic.Int32
	wrapped := &casInterceptStore{
		Store:        st,
		PushRegistry: st,
		onGet: func(gotFP string) {
			if !armed.Load() || gotFP != fp {
				return
			}
			// Call 1 is the initial read in flush; call 2 is the CAS re-read
			// right after EnqueueLive(LiveEventEnd).
			if getCalls.Add(1) == 2 {
				updated := initialEP
				updated.LiveUpdateToken = "upd-new"
				updated.UpdatedAt = time.Now().UTC()
				if err := st.PutPushEndpoint(updated); err != nil {
					t.Errorf("concurrent PutPushEndpoint: %v", err)
				}
			}
		},
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	coord := NewLiveCoordinator(wrapped, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:  20 * time.Millisecond,
		EndLinger: -1,
	})
	t.Cleanup(coord.Close)

	mu.Lock()
	cur = LiveSummary{Working: 1}
	mu.Unlock()
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventUpdate || rec.ep.Token != "upd-old" {
		t.Fatalf("unexpected initial update: %+v", rec)
	}

	armed.Store(true)
	mu.Lock()
	cur = LiveSummary{Done: 1}
	mu.Unlock()
	coord.Sync(roomID)

	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-old" {
		t.Fatalf("unexpected end push: %+v", rec)
	}
	if got := getCalls.Load(); got < 2 {
		t.Fatalf("expected CAS re-read (getCalls >= 2), got %d", got)
	}

	ep, found, err := st.GetPushEndpoint(fp)
	if err != nil || !found {
		t.Fatalf("GetPushEndpoint after CAS = (%+v, %v, %v), want found", ep, found, err)
	}
	if ep.LiveUpdateToken != "upd-new" {
		t.Fatalf("LiveUpdateToken = %q, want upd-new (must not clobber concurrent re-registration)", ep.LiveUpdateToken)
	}
}

func TestLiveCoordinatorIOSLingerReuseCancelsEnd(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-linger-reuse")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:              fp,
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev-reuse",
		LiveEnabled:     true,
		LiveStartToken:  "start-reuse",
		LiveUpdateToken: "upd-reuse",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	const linger = 250 * time.Millisecond
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:  20 * time.Millisecond,
		EndLinger: linger,
	})
	t.Cleanup(coord.Close)

	// 1. Active -> update on upd-reuse.
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.ep.Token != "upd-reuse" || rec.summary.Event != LiveEventUpdate || rec.summary.Working != 1 {
		t.Fatalf("unexpected initial active update: %+v", rec)
	}

	// 2. Idle -> active "All done" linger update with StaleAfter == linger; token kept in Redis.
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.ep.Token != "upd-reuse" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 ||
		!rec.summary.HighPriority || rec.summary.StaleAfter != linger {
		t.Fatalf("unexpected linger update: %+v", rec)
	}
	// Repeat idle flush while lingering is deduped.
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 25*time.Millisecond)

	// 3. Active again BEFORE EndLinger expires -> reuses SAME upd-reuse via high-priority update,
	// with NO LiveEventEnd and NO LiveEventStart.
	setCounts(LiveSummary{Working: 2})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.ep.Token != "upd-reuse" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventUpdate || rec.summary.Working != 2 || !rec.summary.HighPriority {
		t.Fatalf("unexpected reuse update: %+v", rec)
	}

	// 4. Wait past the original EndLinger deadline: no late LiveEventEnd may fire.
	expectNoLivePush(t, iosProv.ch, linger+60*time.Millisecond)
	ep, found, err := st.GetPushEndpoint(fp)
	if err != nil || !found || ep.LiveUpdateToken != "upd-reuse" {
		t.Fatalf("endpoint after linger reuse = (%+v, %v, %v), want LiveUpdateToken=upd-reuse", ep, found, err)
	}
}

func TestLiveCoordinatorIOSLingerExpiryEndsClearsAndReleasesClaim(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-linger-exp")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:              fp,
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev-exp",
		LiveEnabled:     true,
		LiveStartToken:  "start-exp",
		LiveUpdateToken: "upd-exp",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate an active start claim that should be released once linger ends.
	if ok, err := st.ClaimLiveStart(fp, "start-exp", time.Minute); err != nil || !ok {
		t.Fatalf("seed ClaimLiveStart = (%v, %v)", ok, err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	const linger = 40 * time.Millisecond
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:  20 * time.Millisecond,
		EndLinger: linger,
	})
	t.Cleanup(coord.Close)

	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)

	// Drop to idle -> linger update, then LiveEventEnd after EndLinger.
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 || rec.summary.StaleAfter != linger {
		t.Fatalf("unexpected linger update: %+v", rec)
	}
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventEnd || rec.summary.Done != 1 || rec.ep.Token != "upd-exp" {
		t.Fatalf("unexpected end after linger expiry: %+v", rec)
	}

	ep := waitForPushEndpoint(t, st, fp, func(ep store.PushEndpoint, found bool) bool {
		return found && ep.LiveUpdateToken == ""
	})
	if ep.LiveStartToken != "start-exp" || !ep.LiveEnabled {
		t.Fatalf("endpoint after linger expiry = %+v, want LiveStartToken=start-exp LiveEnabled=true", ep)
	}

	// Next active sends LiveEventStart (proving start claim was released).
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-exp" || rec.ep.TokenKind != TokenKindLiveStart {
		t.Fatalf("unexpected restart after linger expiry: %+v", rec)
	}
}

func TestLiveCoordinatorCrossEdgeStartDedup(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-multi-edge")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:             iosApp.Fingerprint(),
		RoomID:         roomID,
		Platform:       "ios",
		Env:            "prod",
		Token:          "dev-multi",
		LiveEnabled:    true,
		LiveStartToken: "start-multi",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	prov := newFakeLiveProvider()
	senderA := NewSender(prov, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	t.Cleanup(senderA.Close)
	senderB := NewSender(prov, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	t.Cleanup(senderB.Close)

	countsFn := func(string) (LiveSummary, bool) {
		return LiveSummary{Working: 1}, true
	}
	coordA := NewLiveCoordinator(st, senderA, countsFn, LiveOptions{Debounce: 20 * time.Millisecond})
	t.Cleanup(coordA.Close)
	coordB := NewLiveCoordinator(st, senderB, countsFn, LiveOptions{Debounce: 20 * time.Millisecond})
	t.Cleanup(coordB.Close)

	// Both edges flush concurrently while LiveUpdateToken == "".
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		coordA.Sync(roomID)
	}()
	go func() {
		defer wg.Done()
		coordB.Sync(roomID)
	}()
	wg.Wait()

	// Exactly ONE LiveEventStart must be dispatched across the two edges.
	rec := recvLivePush(t, prov.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-multi" || rec.ep.TokenKind != TokenKindLiveStart {
		t.Fatalf("unexpected start push: %+v", rec)
	}
	expectNoLivePush(t, prov.ch, 80*time.Millisecond)
}

func TestLiveCoordinatorSingleEdgeNoUpdateTokenCycleDedup(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	c, err := store.ConnectRedis("redis://" + mr.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	st := store.NewRedis(c, "test-edge")
	room, err := st.CreateRoom(newTestPubKey(t))
	if err != nil {
		t.Fatal(err)
	}
	roomID := room.ID

	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-cycle")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:             fp,
		RoomID:         roomID,
		Platform:       "ios",
		Env:            "prod",
		Token:          "dev-cycle",
		LiveEnabled:    true,
		LiveStartToken: "start-cycle",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		tmu     sync.Mutex
		curTime = time.Unix(1770000000, 0)
	)
	nowFn := func() time.Time {
		tmu.Lock()
		defer tmu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		tmu.Lock()
		curTime = curTime.Add(d)
		tmu.Unlock()
		mr.FastForward(d)
	}

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	const cooldown = 8 * time.Hour
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:      20 * time.Millisecond,
		StartCooldown: cooldown,
		Now:           nowFn,
	})
	t.Cleanup(coord.Close)

	// 1. First active -> sends LiveEventStart and acquires Redis start claim.
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-cycle" {
		t.Fatalf("unexpected first start: %+v", rec)
	}

	// 2. Repeated idle -> active cycles without ever uploading LiveUpdateToken
	// within StartCooldown must NOT send a duplicate LiveEventStart.
	for i := 0; i < 3; i++ {
		advance(30 * time.Minute)
		setCounts(LiveSummary{Done: 1})
		coord.Sync(roomID)
		setCounts(LiveSummary{Working: 1})
		coord.Sync(roomID)
		expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)
	}

	// 3. After StartCooldown expires, a new LiveEventStart IS allowed.
	advance(cooldown)
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-cycle" {
		t.Fatalf("unexpected start after cooldown expiry: %+v", rec)
	}

	// 4. Calling ClearSubscriber + ReleaseLiveStart allows an immediate new
	// LiveEventStart before cooldown expiry.
	advance(5 * time.Minute)
	if err := st.ReleaseLiveStart(fp); err != nil {
		t.Fatal(err)
	}
	coord.ClearSubscriber(roomID, fp)
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-cycle" {
		t.Fatalf("unexpected start after ClearSubscriber + ReleaseLiveStart: %+v", rec)
	}
}

type nonClaimerStore struct {
	store.Store
	store.PushRegistry
}

func TestLiveCoordinatorNoClaimerNoUpdateTokenCycleDedup(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	wrapped := &nonClaimerStore{Store: st, PushRegistry: st}
	if _, ok := any(wrapped).(store.LiveStartClaimer); ok {
		t.Fatal("nonClaimerStore must not implement store.LiveStartClaimer")
	}

	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-noclaimer")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:             fp,
		RoomID:         roomID,
		Platform:       "ios",
		Env:            "prod",
		Token:          "dev-noclaimer",
		LiveEnabled:    true,
		LiveStartToken: "start-noclaimer",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		tmu     sync.Mutex
		curTime = time.Unix(1770000000, 0)
	)
	nowFn := func() time.Time {
		tmu.Lock()
		defer tmu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		tmu.Lock()
		curTime = curTime.Add(d)
		tmu.Unlock()
	}

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	const cooldown = 8 * time.Hour
	coord := NewLiveCoordinator(wrapped, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:      20 * time.Millisecond,
		StartCooldown: cooldown,
		Now:           nowFn,
	})
	t.Cleanup(coord.Close)

	// 1. First active -> sends LiveEventStart.
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-noclaimer" {
		t.Fatalf("unexpected first start: %+v", rec)
	}

	// 2. Repeated idle -> active cycles without a claimer and with empty
	// LiveUpdateToken must NOT send duplicate LiveEventStart before cooldown.
	for i := 0; i < 3; i++ {
		advance(2 * time.Hour)
		setCounts(LiveSummary{Done: 1})
		coord.Sync(roomID)
		setCounts(LiveSummary{Working: 1})
		coord.Sync(roomID)
		expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)
	}

	// 3. After StartCooldown expires, a new idle -> active cycle allows a fresh
	// LiveEventStart.
	advance(2 * time.Hour) // total 8h elapsed
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-noclaimer" {
		t.Fatalf("unexpected start after cooldown expiry: %+v", rec)
	}

	// 4. ClearSubscriber allows immediate new LiveEventStart before cooldown expiry.
	advance(10 * time.Minute)
	coord.ClearSubscriber(roomID, fp)
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-noclaimer" {
		t.Fatalf("unexpected start after ClearSubscriber: %+v", rec)
	}
}

func TestLiveCoordinatorNegativeStartCooldownDisablesCrossCycleDedup(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-neg")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:             fp,
		RoomID:         roomID,
		Platform:       "ios",
		Env:            "prod",
		Token:          "dev-neg",
		LiveEnabled:    true,
		LiveStartToken: "start-neg",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:      20 * time.Millisecond,
		StartCooldown: -1,
	})
	t.Cleanup(coord.Close)

	// 1. First active -> sends LiveEventStart.
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-neg" {
		t.Fatalf("unexpected first start: %+v", rec)
	}

	// 2. Staying active within the same burst still suppresses duplicate start.
	setCounts(LiveSummary{Working: 2})
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)

	// 3. Idle -> active with StartCooldown < 0 allows a fresh LiveEventStart.
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-neg" {
		t.Fatalf("unexpected start after idle->active with negative StartCooldown: %+v", rec)
	}
}

func TestLiveCoordinatorRedisClaimReleaseWithoutClearSubscriber(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-release")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:             fp,
		RoomID:         roomID,
		Platform:       "ios",
		Env:            "prod",
		Token:          "dev-release",
		LiveEnabled:    true,
		LiveStartToken: "start-release",
		UpdatedAt:      time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:      20 * time.Millisecond,
		StartCooldown: 8 * time.Hour,
	})
	t.Cleanup(coord.Close)

	// 1. Seed a claim as if another edge sent LiveEventStart; this edge loses
	// the claim and records startSent in memory.
	if ok, err := st.ClaimLiveStart(fp, "start-release", 8*time.Hour); err != nil || !ok {
		t.Fatalf("seed ClaimLiveStart = (%v, %v)", ok, err)
	}
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)

	// 2. Peer edge releases the Redis claim without NotifyLiveChanged; on the
	// next idle -> active cycle this edge consults Redis and sends LiveEventStart.
	if err := st.ReleaseLiveStart(fp); err != nil {
		t.Fatal(err)
	}
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-release" {
		t.Fatalf("unexpected start after peer ReleaseLiveStart: %+v", rec)
	}
}

func TestLiveCoordinatorFinishLingerActiveBlipRecovers(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-blip")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:              fp,
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev-blip",
		LiveEnabled:     true,
		LiveStartToken:  "start-blip",
		LiveUpdateToken: "upd-blip",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:  35 * time.Millisecond,
		EndLinger: 50 * time.Millisecond,
	})
	t.Cleanup(coord.Close)

	// 1. Active -> idle starts linger timer.
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)

	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 {
		t.Fatalf("unexpected linger update: %+v", rec)
	}

	// 2. Flip counts to active WITHOUT calling Sync/Schedule (simulating an
	// active blip whose debounce hasn't flushed yet when finishLinger fires).
	// finishLinger must clear lingering, NOT send LiveEventEnd, and Schedule a flush.
	setCounts(LiveSummary{Working: 2})
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventUpdate || rec.summary.Working != 2 || rec.ep.Token != "upd-blip" {
		t.Fatalf("expected active update after finishLinger blip, got: %+v", rec)
	}

	// 3. Now test the sub-case where counts blip active when finishLinger runs
	// and immediately drop back to idle before the scheduled debounce fires:
	// the scheduled flush must end the orphaned token cleanly rather than sticking.
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 {
		t.Fatalf("unexpected second linger update: %+v", rec)
	}
	stSnap, ok := coord.getState(roomID, fp)
	if !ok || !stSnap.lingering {
		t.Fatalf("expected lingering state, got (%+v, %v)", stSnap, ok)
	}
	coord.stopEndTimer(roomID, fp)

	setCounts(LiveSummary{Working: 1})
	coord.finishLinger(roomID, fp, "upd-blip", stSnap.lingerGen)
	// Drop back to idle before the 35ms debounce fires.
	setCounts(LiveSummary{Done: 1})

	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-blip" {
		t.Fatalf("expected LiveEventEnd recovery after brief blip back to idle, got: %+v", rec)
	}
	waitForPushEndpoint(t, st, fp, func(ep store.PushEndpoint, found bool) bool {
		return found && ep.LiveUpdateToken == ""
	})
}

func TestLiveCoordinatorFinishLingerRateLimitedRecovers(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-rl")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:              fp,
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev-rl",
		LiveEnabled:     true,
		LiveStartToken:  "start-rl",
		LiveUpdateToken: "upd-rl",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	var (
		tmu     sync.Mutex
		curTime = time.Unix(1770000000, 0)
	)
	nowFn := func() time.Time {
		tmu.Lock()
		defer tmu.Unlock()
		return curTime
	}
	iosProv := newFakeLiveProvider()
	// LiveBurst=2 lets initial active update + linger update succeed, then rejects
	// finishLinger's LiveEventEnd until clock advances.
	sender := NewSender(iosProv, st, SenderOptions{
		Workers:   1,
		QueueSize: 16,
		LiveBurst: 2,
		LiveRate:  rate.Every(10 * time.Second),
		Now:       nowFn,
	})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:  20 * time.Millisecond,
		EndLinger: 30 * time.Millisecond,
	})
	t.Cleanup(coord.Close)

	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)

	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 {
		t.Fatalf("unexpected linger update: %+v", rec)
	}

	// Wait for finishLinger to fire and hit rate limit (EnqueueLive == false).
	var (
		stSnap liveDispatchState
		ok     bool
	)
	waitUntil(t, time.Second, func() bool {
		stSnap, ok = coord.getState(roomID, fp)
		return ok && !stSnap.lingering && stSnap.updateToken == ""
	}, func() {
		t.Fatalf("timed out waiting for rate-limited finishLinger to clear lingering state (got %+v, ok=%v)", stSnap, ok)
	})
	expectNoLivePush(t, iosProv.ch, 40*time.Millisecond)

	// Refill rate bucket and re-sync idle -> must recover and send LiveEventEnd.
	tmu.Lock()
	curTime = curTime.Add(15 * time.Second)
	tmu.Unlock()
	coord.Sync(roomID)

	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-rl" {
		t.Fatalf("expected recovery LiveEventEnd after rate limit refill, got: %+v", rec)
	}
	waitForPushEndpoint(t, st, fp, func(ep store.PushEndpoint, found bool) bool {
		return found && ep.LiveUpdateToken == ""
	})
}

type failingGetRegistry struct {
	store.Store
	store.PushRegistry
	failGet atomic.Bool
}

func (f *failingGetRegistry) GetPushEndpoint(fp string) (store.PushEndpoint, bool, error) {
	if f.failGet.Load() {
		return store.PushEndpoint{}, false, errors.New("transient redis timeout")
	}
	return f.PushRegistry.GetPushEndpoint(fp)
}

func TestLiveCoordinatorFinishLingerTransientGetErrorRecovers(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-err")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:              fp,
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev-err",
		LiveEnabled:     true,
		LiveStartToken:  "start-err",
		LiveUpdateToken: "upd-err",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	wrapped := &failingGetRegistry{Store: st, PushRegistry: st}
	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	coord := NewLiveCoordinator(wrapped, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:  20 * time.Millisecond,
		EndLinger: 30 * time.Millisecond,
	})
	t.Cleanup(coord.Close)

	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)

	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)

	// Inject transient GetPushEndpoint error while finishLinger fires.
	wrapped.failGet.Store(true)
	var (
		stSnap liveDispatchState
		ok     bool
	)
	waitUntil(t, time.Second, func() bool {
		stSnap, ok = coord.getState(roomID, fp)
		return ok && !stSnap.lingering && stSnap.updateToken == ""
	}, func() {
		t.Fatalf("timed out waiting for transient-error finishLinger to clear lingering state (got %+v, ok=%v)", stSnap, ok)
	})
	expectNoLivePush(t, iosProv.ch, 40*time.Millisecond)

	// Clear error and re-sync idle -> must send LiveEventEnd and clear token.
	wrapped.failGet.Store(false)
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-err" {
		t.Fatalf("expected recovery LiveEventEnd after transient error cleared, got: %+v", rec)
	}
	waitForPushEndpoint(t, st, fp, func(ep store.PushEndpoint, found bool) bool {
		return found && ep.LiveUpdateToken == ""
	})
}

func TestLiveCoordinatorFinishLingerIgnoresStaleGeneration(t *testing.T) {
	t.Parallel()
	st, roomID := newTestRedisStore(t)
	iosApp, err := st.AddDevice(roomID, newTestPubKey(t), "iphone-gen")
	if err != nil {
		t.Fatal(err)
	}
	fp := iosApp.Fingerprint()
	if err := st.PutPushEndpoint(store.PushEndpoint{
		FP:              fp,
		RoomID:          roomID,
		Platform:        "ios",
		Env:             "prod",
		Token:           "dev-gen",
		LiveEnabled:     true,
		LiveStartToken:  "start-gen",
		LiveUpdateToken: "upd-gen",
		UpdatedAt:       time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 20})
	t.Cleanup(sender.Close)

	var (
		mu  sync.Mutex
		cur LiveSummary
	)
	setCounts := func(c LiveSummary) {
		mu.Lock()
		cur = c
		mu.Unlock()
	}
	coord := NewLiveCoordinator(st, sender, func(string) (LiveSummary, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, true
	}, LiveOptions{
		Debounce:  20 * time.Millisecond,
		EndLinger: 250 * time.Millisecond,
	})
	t.Cleanup(coord.Close)

	// Cycle 1: active -> idle starts linger gen 1 on upd-gen.
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)

	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)
	st1, ok := coord.getState(roomID, fp)
	if !ok || !st1.lingering || st1.lingerGen == 0 {
		t.Fatalf("expected gen 1 lingering state, got (%+v, %v)", st1, ok)
	}

	// Cycle 2: active -> idle starts linger gen 2 on the SAME upd-gen token.
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)

	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	_ = recvLivePush(t, iosProv.ch)
	st2, ok := coord.getState(roomID, fp)
	if !ok || !st2.lingering || st2.lingerGen <= st1.lingerGen {
		t.Fatalf("expected gen 2 > gen 1 (%d), got (%+v, %v)", st1.lingerGen, st2, ok)
	}

	// Simulate a stale gen-1 timer callback arriving after gen 2 has started:
	// must be ignored without ending the activity or perturbing gen 2!
	coord.finishLinger(roomID, fp, "upd-gen", st1.lingerGen)
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)
	stAfterStale, ok := coord.getState(roomID, fp)
	if !ok || !stAfterStale.lingering || stAfterStale.lingerGen != st2.lingerGen {
		t.Fatalf("stale finishLinger perturbed gen 2 state: got (%+v, %v), want gen=%d", stAfterStale, ok, st2.lingerGen)
	}

	// Gen 2 still ends cleanly once its own timer expires.
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-gen" {
		t.Fatalf("expected gen 2 LiveEventEnd, got: %+v", rec)
	}
}
