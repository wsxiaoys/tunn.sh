package push

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"sync"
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
		cur      proto.AgentCounts
		reported bool
	)
	setCounts := func(c proto.AgentCounts, rep bool) {
		mu.Lock()
		cur, reported = c, rep
		mu.Unlock()
	}
	coord := NewLiveCoordinator(st, sender, func(string) (proto.AgentCounts, bool) {
		mu.Lock()
		defer mu.Unlock()
		return cur, reported
	}, LiveOptions{Debounce: 25 * time.Millisecond})
	t.Cleanup(coord.Close)

	// 1. Rapid Schedule calls coalesce into one dispatch per opted-in device.
	setCounts(proto.AgentCounts{Working: 1}, true)
	coord.Schedule(roomID)
	setCounts(proto.AgentCounts{Working: 3}, true)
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
	setCounts(proto.AgentCounts{Working: 4}, true)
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
	setCounts(proto.AgentCounts{Working: 2, Blocked: 1, Error: 1}, true)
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

	// 6. Drop to 0 active -> both platforms receive end with Done=1, then deduped.
	setCounts(proto.AgentCounts{Done: 2}, true)
	coord.Sync(roomID)
	iosRec = recvLivePush(t, iosProv.ch)
	andRec = recvLivePush(t, androidProv.ch)
	if iosRec.summary.Event != LiveEventEnd || iosRec.summary.Done != 1 || iosRec.ep.Token != "iosupd01" {
		t.Fatalf("unexpected iOS end: %+v", iosRec)
	}
	if andRec.summary.Event != LiveEventEnd || andRec.summary.Done != 1 || andRec.ep.Token != "fcm-live-01" {
		t.Fatalf("unexpected Android end: %+v", andRec)
	}
	coord.Sync(roomID)
	expectNoLivePush(t, iosProv.ch, 60*time.Millisecond)
	expectNoLivePush(t, androidProv.ch, 60*time.Millisecond)

	// 7. ClearSubscriber resets cached state so re-syncing active counts starts fresh.
	setCounts(proto.AgentCounts{Working: 1}, true)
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
	coord := NewLiveCoordinator(st, sender, func(string) (proto.AgentCounts, bool) {
		return proto.AgentCounts{}, reported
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
	var nilCoord *LiveCoordinator
	nilCoord.Schedule("room-1")
	nilCoord.Sync("room-1")
	nilCoord.ClearSubscriber("room-1", "fp-1")
	nilCoord.DropRoom("room-1")
	nilCoord.Close()

	st, roomID := newTestRedisStore(t)
	if c := NewLiveCoordinator(st, nil, func(string) (proto.AgentCounts, bool) { return proto.AgentCounts{}, false }, LiveOptions{}); c != nil {
		t.Fatalf("NewLiveCoordinator with nil sender = %v, want nil", c)
	}

	iosProv := newFakeLiveProvider()
	sender := NewSender(iosProv, st, SenderOptions{Workers: 1, QueueSize: 8, LiveBurst: 10})
	t.Cleanup(sender.Close)
	coord := NewLiveCoordinator(st, sender, func(string) (proto.AgentCounts, bool) {
		return proto.AgentCounts{Working: 1}, true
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
