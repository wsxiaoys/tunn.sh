package push

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"golang.org/x/crypto/ssh"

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

	ep, found, err := st.GetPushEndpoint(fp)
	if err != nil || !found {
		t.Fatalf("GetPushEndpoint after end = (%+v, %v, %v), want found", ep, found, err)
	}
	if ep.LiveUpdateToken != "" {
		t.Fatalf("LiveUpdateToken after end = %q, want empty", ep.LiveUpdateToken)
	}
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
	const linger = 120 * time.Millisecond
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

	ep, found, err := st.GetPushEndpoint(fp)
	if err != nil || !found || ep.LiveUpdateToken != "" {
		t.Fatalf("endpoint after linger expiry = (%+v, %v, %v), want cleared LiveUpdateToken", ep, found, err)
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
	st, roomID := newTestRedisStore(t)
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
		StartCooldown: time.Minute,
	})
	t.Cleanup(coord.Close)

	// 1. First active -> sends LiveEventStart and acquires Redis start claim.
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec := recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-cycle" {
		t.Fatalf("unexpected first start: %+v", rec)
	}

	// 2. Drops to idle without ever uploading LiveUpdateToken, then goes active
	// again within StartCooldown -> must NOT send a duplicate LiveEventStart.
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 80*time.Millisecond)

	// 3. Releasing the claim (e.g. device ran clear-update-token or rotated start token)
	// and transitioning idle->active allows a new LiveEventStart.
	if err := st.ReleaseLiveStart(fp); err != nil {
		t.Fatal(err)
	}
	setCounts(LiveSummary{Done: 1})
	coord.Sync(roomID)
	setCounts(LiveSummary{Working: 1})
	coord.Sync(roomID)
	rec = recvLivePush(t, iosProv.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-cycle" {
		t.Fatalf("unexpected start after ReleaseLiveStart: %+v", rec)
	}
}
