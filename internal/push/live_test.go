package push

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"strings"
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
	ch      chan recordedLivePush
	fenceCh chan struct{}
}

func newFakeLiveProvider() *fakeLiveProvider {
	return &fakeLiveProvider{
		ch:      make(chan recordedLivePush, 32),
		fenceCh: make(chan struct{}, 8),
	}
}

func (f *fakeLiveProvider) signalFence(ep Endpoint) bool {
	if !strings.HasPrefix(ep.Token, "fence-") {
		return false
	}
	select {
	case f.fenceCh <- struct{}{}:
	default:
	}
	return true
}

func (f *fakeLiveProvider) Push(_ context.Context, ep Endpoint, _ *proto.PushEnvelope) error {
	f.signalFence(ep)
	return nil
}

func (f *fakeLiveProvider) Dismiss(_ context.Context, ep Endpoint, _ *proto.PushDismiss) error {
	f.signalFence(ep)
	return nil
}

func (f *fakeLiveProvider) PushLive(_ context.Context, ep Endpoint, summary LiveSummary) error {
	if f.signalFence(ep) {
		return nil
	}
	f.ch <- recordedLivePush{ep: ep, summary: summary}
	return nil
}

var liveFenceSeq atomic.Int64

type liveFence struct {
	sender *Sender
	prov   *fakeLiveProvider
}

// assertNoLivePush fences a single-worker FIFO push sender so any live push
// enqueued prior to this call has been delivered to f.prov.ch, then fails if
// f.prov.ch is non-empty.
func (f liveFence) assertNoLivePush(t *testing.T) {
	t.Helper()
	tok := fmt.Sprintf("fence-%d", liveFenceSeq.Add(1))
	if !f.sender.Enqueue(Endpoint{Token: tok}, nil) {
		t.Fatalf("failed to enqueue push sender fence %q", tok)
	}
	select {
	case <-f.prov.fenceCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for push sender fence %q", tok)
	}
	select {
	case extra := <-f.prov.ch:
		t.Fatalf("unexpected live summary push: %+v", extra)
	default:
	}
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

type liveHarnessOpts struct {
	wrapStore  func(*store.Redis) store.Store
	senderOpts SenderOptions
	liveOpts   LiveOptions
	dualRouter bool // register separate ios + android providers via Router
	useClock   bool // wire fake clock into senderOpts.Now and liveOpts.Now
}

type liveHarness struct {
	t       *testing.T
	mr      *miniredis.Miniredis
	redis   *store.Redis
	store   store.Store
	roomID  string
	ios     *fakeLiveProvider
	android *fakeLiveProvider
	sender  *Sender
	coord   *LiveCoordinator

	tmu     sync.Mutex
	curTime time.Time

	mu       sync.Mutex
	cur      LiveSummary
	reported bool
}

func newLiveHarness(t *testing.T, opts liveHarnessOpts) *liveHarness {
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

	h := &liveHarness{
		t:        t,
		mr:       mr,
		redis:    st,
		store:    st,
		roomID:   room.ID,
		ios:      newFakeLiveProvider(),
		curTime:  time.Unix(1770000000, 0),
		reported: true,
	}
	if opts.wrapStore != nil {
		h.store = opts.wrapStore(st)
	}

	var prov Provider = h.ios
	if opts.dualRouter {
		h.android = newFakeLiveProvider()
		prov = NewRouter(map[string]Provider{"ios": h.ios, "android": h.android})
	}

	sOpts := opts.senderOpts
	if sOpts.Workers == 0 {
		sOpts.Workers = 1
	}
	if sOpts.QueueSize == 0 {
		sOpts.QueueSize = 16
	}
	if sOpts.LiveBurst == 0 {
		sOpts.LiveBurst = 20
	}
	if opts.useClock && sOpts.Now == nil {
		sOpts.Now = h.now
	}
	h.sender = NewSender(prov, st, sOpts)
	t.Cleanup(h.sender.Close)

	lOpts := opts.liveOpts
	if lOpts.Debounce == 0 {
		lOpts.Debounce = 20 * time.Millisecond
	}
	if opts.useClock && lOpts.Now == nil {
		lOpts.Now = h.now
	}
	h.coord = NewLiveCoordinator(h.store, h.sender, h.getCounts, lOpts)
	t.Cleanup(h.coord.Close)
	return h
}

func (h *liveHarness) now() time.Time {
	h.tmu.Lock()
	defer h.tmu.Unlock()
	return h.curTime
}

func (h *liveHarness) advance(d time.Duration) {
	h.tmu.Lock()
	h.curTime = h.curTime.Add(d)
	h.tmu.Unlock()
	h.mr.FastForward(d)
}

func (h *liveHarness) setCounts(c LiveSummary, rep bool) {
	h.mu.Lock()
	h.cur, h.reported = c, rep
	h.mu.Unlock()
}

func (h *liveHarness) setActive(c LiveSummary) { h.setCounts(c, true) }

func (h *liveHarness) getCounts(string) (map[string]int, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.reported {
		return nil, false
	}
	return map[string]int{
		"working": h.cur.Working,
		"blocked": h.cur.Blocked,
		"error":   h.cur.Error,
		"done":    h.cur.Done,
	}, true
}

func (h *liveHarness) addEndpoint(name string, ep store.PushEndpoint) (string, store.PushEndpoint) {
	h.t.Helper()
	dev, err := h.redis.AddDevice(h.roomID, newTestPubKey(h.t), name)
	if err != nil {
		h.t.Fatal(err)
	}
	ep.FP = dev.Fingerprint()
	ep.RoomID = h.roomID
	if ep.Env == "" {
		ep.Env = "prod"
	}
	if ep.UpdatedAt.IsZero() {
		ep.UpdatedAt = time.Now().UTC()
	}
	if err := h.redis.PutPushEndpoint(ep); err != nil {
		h.t.Fatal(err)
	}
	return ep.FP, ep
}

func (h *liveHarness) addIOS(name, startTok, updTok string) (string, store.PushEndpoint) {
	h.t.Helper()
	return h.addEndpoint(name, store.PushEndpoint{
		Platform:         "ios",
		Token:            "dev-" + name,
		LiveEnabled:      true,
		PushToStartArmed: true,
		LiveStartToken:   startTok,
		LiveUpdateToken:  updTok,
	})
}

func (h *liveHarness) sync() { h.coord.Sync(h.roomID) }

func (h *liveHarness) assertNoLivePush() {
	h.t.Helper()
	liveFence{sender: h.sender, prov: h.ios}.assertNoLivePush(h.t)
}

func (h *liveHarness) waitLingerCleared(fp string) {
	h.t.Helper()
	var (
		stSnap liveDispatchState
		ok     bool
	)
	waitUntil(h.t, time.Second, func() bool {
		stSnap, ok = h.coord.getState(h.roomID, fp)
		return ok && !stSnap.lingering && stSnap.updateToken == ""
	}, func() {
		h.t.Fatalf("timed out waiting for finishLinger to clear lingering state (got %+v, ok=%v)", stSnap, ok)
	})
}

func TestLiveCoordinatorLifecycleAndPlatforms(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{
		dualRouter: true,
		senderOpts: SenderOptions{Workers: 2, QueueSize: 32, LiveBurst: 50},
		liveOpts:   LiveOptions{Debounce: 25 * time.Millisecond, EndLinger: 40 * time.Millisecond},
	})

	iosFP, iosEP := h.addIOS("iphone-live", "iosstart01", "")
	h.addEndpoint("iphone-off", store.PushEndpoint{
		Platform:       "ios",
		Token:          "iosoff01",
		LiveEnabled:    false,
		LiveStartToken: "iosoffstart",
	})
	andFP, _ := h.addEndpoint("pixel-live", store.PushEndpoint{
		Platform:    "android",
		Token:       "fcm-live-01",
		LiveEnabled: true,
	})

	// 1. Rapid Schedule calls coalesce into one dispatch per opted-in device.
	h.setActive(LiveSummary{Working: 1})
	h.coord.Schedule(h.roomID)
	h.setActive(LiveSummary{Working: 3})
	h.coord.Schedule(h.roomID)

	iosRec := recvLivePush(t, h.ios.ch)
	if iosRec.ep.FP != iosFP || iosRec.ep.Token != "iosstart01" ||
		iosRec.ep.TokenKind != TokenKindLiveStart ||
		iosRec.summary.Event != LiveEventStart ||
		iosRec.summary.Working != 3 || !iosRec.summary.HighPriority {
		t.Fatalf("unexpected iOS start: %+v", iosRec)
	}
	andRec := recvLivePush(t, h.android.ch)
	if andRec.ep.FP != andFP || andRec.ep.Token != "fcm-live-01" ||
		andRec.ep.TokenKind != TokenKindDevice ||
		andRec.summary.Event != LiveEventUpdate ||
		andRec.summary.Working != 3 || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android initial update: %+v", andRec)
	}
	// Timer-based expectNoLivePush calls in this test stay as-is because this
	// harness configures Workers: 2, where a single-worker FIFO fence is not sound.
	expectNoLivePush(t, h.ios.ch, 60*time.Millisecond)

	// 2. Update before iOS uploads update_token: iOS does NOT spam start, Android gets normal update.
	h.setActive(LiveSummary{Working: 4})
	h.sync()
	andRec = recvLivePush(t, h.android.ch)
	if andRec.summary.Event != LiveEventUpdate || andRec.summary.Working != 4 || andRec.summary.HighPriority {
		t.Fatalf("unexpected Android normal update: %+v", andRec)
	}
	expectNoLivePush(t, h.ios.ch, 60*time.Millisecond)

	// 3. iOS uploads update_token -> gets immediate update while Android is deduped.
	iosEP.LiveUpdateToken = "iosupd01"
	if err := h.redis.PutPushEndpoint(iosEP); err != nil {
		t.Fatal(err)
	}
	h.sync()
	iosRec = recvLivePush(t, h.ios.ch)
	if iosRec.ep.Token != "iosupd01" || iosRec.ep.TokenKind != TokenKindLiveUpdate ||
		iosRec.summary.Event != LiveEventUpdate || iosRec.summary.Working != 4 {
		t.Fatalf("unexpected iOS update after update_token: %+v", iosRec)
	}
	expectNoLivePush(t, h.android.ch, 60*time.Millisecond)

	// 4. Transition to blocked & error -> HighPriority=true on both platforms.
	h.setActive(LiveSummary{Working: 2, Blocked: 1, Error: 1})
	h.sync()
	iosRec = recvLivePush(t, h.ios.ch)
	andRec = recvLivePush(t, h.android.ch)
	if iosRec.summary.Blocked != 1 || iosRec.summary.Error != 1 || !iosRec.summary.HighPriority {
		t.Fatalf("unexpected iOS blocked/error update: %+v", iosRec)
	}
	if andRec.summary.Blocked != 1 || andRec.summary.Error != 1 || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android blocked/error update: %+v", andRec)
	}

	// 5. Unchanged counts -> deduped.
	h.sync()
	expectNoLivePush(t, h.ios.ch, 60*time.Millisecond)
	expectNoLivePush(t, h.android.ch, 60*time.Millisecond)

	// 6. Drop to 0 active -> iOS lingers active with Done=2 then receives end
	// after EndLinger; Android receives end immediately, then both dedupe.
	h.setActive(LiveSummary{Done: 2})
	h.sync()
	iosRec = recvLivePush(t, h.ios.ch)
	andRec = recvLivePush(t, h.android.ch)
	if iosRec.summary.Event != LiveEventUpdate || iosRec.summary.Done != 2 || !iosRec.summary.HighPriority ||
		iosRec.summary.StaleAfter != 40*time.Millisecond || iosRec.ep.Token != "iosupd01" {
		t.Fatalf("unexpected iOS linger update: %+v", iosRec)
	}
	if andRec.summary.Event != LiveEventEnd || andRec.summary.Done != 1 || andRec.ep.Token != "fcm-live-01" {
		t.Fatalf("unexpected Android end: %+v", andRec)
	}
	iosRec = recvLivePush(t, h.ios.ch)
	if iosRec.summary.Event != LiveEventEnd || iosRec.summary.Done != 2 || iosRec.ep.Token != "iosupd01" {
		t.Fatalf("unexpected iOS end after linger: %+v", iosRec)
	}
	h.sync()
	expectNoLivePush(t, h.ios.ch, 60*time.Millisecond)
	expectNoLivePush(t, h.android.ch, 60*time.Millisecond)

	// 7. ClearSubscriber resets cached state so re-syncing active counts starts fresh.
	h.setActive(LiveSummary{Working: 1})
	h.coord.ClearSubscriber(h.roomID, andFP)
	h.sync()
	iosRec = recvLivePush(t, h.ios.ch)
	if iosRec.ep.Token != "iosstart01" || iosRec.summary.Event != LiveEventStart {
		t.Fatalf("unexpected iOS restart after end: %+v", iosRec)
	}
	andRec = recvLivePush(t, h.android.ch)
	if andRec.summary.Event != LiveEventUpdate || !andRec.summary.HighPriority {
		t.Fatalf("unexpected Android update after clear: %+v", andRec)
	}
}

func TestLiveCoordinatorOrphanedIOSUpdateTokenGuardedByReportedCounts(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{})
	h.addIOS("iphone-orphan", "start01", "orphanupd01")

	// Before any node reports Counts, Sync must NOT prematurely send LiveEventEnd.
	h.setCounts(LiveSummary{}, false)
	h.sync()
	h.assertNoLivePush()

	// Once a node explicitly reports 0-active Counts, send one LiveEventEnd then stop.
	h.setActive(LiveSummary{})
	h.sync()
	rec := recvLivePush(t, h.ios.ch)
	if rec.ep.Token != "orphanupd01" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventEnd || rec.summary.Done != 1 {
		t.Fatalf("unexpected orphan end: %+v", rec)
	}
	h.sync()
	h.assertNoLivePush()
}

func TestLiveCoordinatorNilAndCloseSafety(t *testing.T) {
	t.Parallel()
	var nilCoord *LiveCoordinator
	nilCoord.Schedule("room-1")
	nilCoord.Sync("room-1")
	nilCoord.ClearSubscriber("room-1", "fp-1")
	nilCoord.DropRoom("room-1")
	nilCoord.Close()

	h := newLiveHarness(t, liveHarnessOpts{
		liveOpts: LiveOptions{Debounce: 50 * time.Millisecond},
	})
	if c := NewLiveCoordinator(h.redis, nil, func(string) (map[string]int, bool) { return nil, false }, LiveOptions{}); c != nil {
		t.Fatalf("NewLiveCoordinator with nil sender = %v, want nil", c)
	}

	h.setActive(LiveSummary{Working: 1})
	h.coord.Schedule(h.roomID)
	h.coord.DropRoom(h.roomID)
	h.coord.Schedule(h.roomID)
	h.coord.Close()
	h.coord.Close() // idempotent
	h.coord.Schedule(h.roomID)
	h.sync()
	h.assertNoLivePush()
}

func TestLiveCoordinatorIOSLingerExpiryClearsTokenAndReleasesClaim(t *testing.T) {
	t.Parallel()
	const linger = 40 * time.Millisecond
	for _, tc := range []struct {
		name      string
		freshEdge bool
	}{
		{name: "same_edge_restarts", freshEdge: false},
		{name: "fresh_edge_starts", freshEdge: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newLiveHarness(t, liveHarnessOpts{
				liveOpts: LiveOptions{Debounce: 20 * time.Millisecond, EndLinger: linger},
			})
			fp, _ := h.addIOS("iphone-end", "start01", "upd01")
			// Seed an active start claim that must be released once linger ends.
			if ok, err := h.redis.ClaimLiveStart(fp, "start01", time.Minute); err != nil || !ok {
				t.Fatalf("seed ClaimLiveStart = (%v, %v)", ok, err)
			}

			// 1. Active snapshot updates the existing activity on upd01.
			h.setActive(LiveSummary{Working: 1})
			h.sync()
			rec := recvLivePush(t, h.ios.ch)
			if rec.ep.Token != "upd01" || rec.ep.TokenKind != TokenKindLiveUpdate ||
				rec.summary.Event != LiveEventUpdate || rec.summary.Working != 1 {
				t.Fatalf("unexpected initial update: %+v", rec)
			}

			// 2. Active drops to 0: active "All done" linger update first, then
			// after EndLinger LiveEventEnd clears LiveUpdateToken while preserving
			// LiveStartToken and LiveEnabled.
			h.setActive(LiveSummary{Done: 1})
			h.sync()
			rec = recvLivePush(t, h.ios.ch)
			if rec.ep.Token != "upd01" || rec.ep.TokenKind != TokenKindLiveUpdate ||
				rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 || rec.summary.StaleAfter != linger {
				t.Fatalf("unexpected linger update: %+v", rec)
			}
			rec = recvLivePush(t, h.ios.ch)
			if rec.ep.Token != "upd01" || rec.ep.TokenKind != TokenKindLiveUpdate ||
				rec.summary.Event != LiveEventEnd || rec.summary.Done != 1 {
				t.Fatalf("unexpected end after linger expiry: %+v", rec)
			}

			ep := waitForPushEndpoint(t, h.redis, fp, func(ep store.PushEndpoint, found bool) bool {
				return found && ep.LiveUpdateToken == ""
			})
			if ep.LiveStartToken != "start01" || !ep.LiveEnabled {
				t.Fatalf("endpoint after end = %+v, want LiveStartToken=start01 LiveEnabled=true", ep)
			}

			// 3. Subsequent active event must send LiveEventStart to start01
			// (proving start claim was released and cleared upd01 is not reused).
			if tc.freshEdge {
				provB := newFakeLiveProvider()
				senderB := NewSender(provB, h.redis, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
				t.Cleanup(senderB.Close)
				coordB := NewLiveCoordinator(h.redis, senderB, h.getCounts, LiveOptions{Debounce: 20 * time.Millisecond})
				t.Cleanup(coordB.Close)

				h.setActive(LiveSummary{Blocked: 1})
				coordB.Sync(h.roomID)
				rec = recvLivePush(t, provB.ch)
				if rec.ep.Token != "start01" || rec.ep.TokenKind != TokenKindLiveStart ||
					rec.summary.Event != LiveEventStart || rec.summary.Blocked != 1 || !rec.summary.HighPriority {
					t.Fatalf("unexpected push on fresh edgeB = %+v, want LiveEventStart to start01", rec)
				}
				liveFence{sender: senderB, prov: provB}.assertNoLivePush(t)
			} else {
				h.setActive(LiveSummary{Working: 1})
				h.sync()
				rec = recvLivePush(t, h.ios.ch)
				if rec.summary.Event != LiveEventStart || rec.ep.Token != "start01" || rec.ep.TokenKind != TokenKindLiveStart {
					t.Fatalf("unexpected restart after linger expiry: %+v", rec)
				}
			}
		})
	}
}

type casInterceptStore struct {
	store.Store
	store.PushRegistry
	onUpdate func(fp string)
}

func (s *casInterceptStore) UpdatePushEndpoint(fp string, fn func(cur store.PushEndpoint, found bool) (store.PushEndpoint, store.PushUpdateAction, error)) error {
	if s.onUpdate != nil {
		s.onUpdate(fp)
	}
	return s.PushRegistry.UpdatePushEndpoint(fp, fn)
}

func TestLiveEndClearDoesNotClobberConcurrentUpdateToken(t *testing.T) {
	t.Parallel()
	var (
		armed       atomic.Bool
		updateCalls atomic.Int32
		targetFP    string
		initEP      store.PushEndpoint
		redisSt     *store.Redis
	)
	h := newLiveHarness(t, liveHarnessOpts{
		wrapStore: func(st *store.Redis) store.Store {
			redisSt = st
			return &casInterceptStore{
				Store:        st,
				PushRegistry: st,
				onUpdate: func(gotFP string) {
					if !armed.Load() || gotFP != targetFP {
						return
					}
					if updateCalls.Add(1) == 1 {
						updated := initEP
						updated.LiveUpdateToken = "upd-new"
						updated.UpdatedAt = time.Now().UTC()
						if err := redisSt.PutPushEndpoint(updated); err != nil {
							t.Errorf("concurrent PutPushEndpoint: %v", err)
						}
					}
				},
			}
		},
		liveOpts: LiveOptions{Debounce: 20 * time.Millisecond, EndLinger: -1},
	})
	targetFP, initEP = h.addIOS("iphone-cas", "start-cas", "upd-old")

	h.setActive(LiveSummary{Working: 1})
	h.sync()
	rec := recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventUpdate || rec.ep.Token != "upd-old" {
		t.Fatalf("unexpected initial update: %+v", rec)
	}

	armed.Store(true)
	h.setActive(LiveSummary{Done: 1})
	h.sync()

	rec = recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-old" {
		t.Fatalf("unexpected end push: %+v", rec)
	}
	if got := updateCalls.Load(); got < 1 {
		t.Fatalf("expected atomic CAS update (updateCalls >= 1), got %d", got)
	}

	ep, found, err := h.redis.GetPushEndpoint(targetFP)
	if err != nil || !found {
		t.Fatalf("GetPushEndpoint after CAS = (%+v, %v, %v), want found", ep, found, err)
	}
	if ep.LiveUpdateToken != "upd-new" {
		t.Fatalf("LiveUpdateToken = %q, want upd-new (must not clobber concurrent re-registration)", ep.LiveUpdateToken)
	}
}

func TestLiveCoordinatorIOSLingerReuseCancelsEnd(t *testing.T) {
	t.Parallel()
	const linger = 250 * time.Millisecond
	h := newLiveHarness(t, liveHarnessOpts{
		liveOpts: LiveOptions{Debounce: 20 * time.Millisecond, EndLinger: linger},
	})
	fp, _ := h.addIOS("iphone-linger-reuse", "start-reuse", "upd-reuse")

	// 1. Active -> update on upd-reuse.
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	rec := recvLivePush(t, h.ios.ch)
	if rec.ep.Token != "upd-reuse" || rec.summary.Event != LiveEventUpdate || rec.summary.Working != 1 {
		t.Fatalf("unexpected initial active update: %+v", rec)
	}

	// 2. Idle -> active "All done" linger update with StaleAfter == linger; token kept in Redis.
	h.setActive(LiveSummary{Done: 1})
	h.sync()
	rec = recvLivePush(t, h.ios.ch)
	if rec.ep.Token != "upd-reuse" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 ||
		!rec.summary.HighPriority || rec.summary.StaleAfter != linger {
		t.Fatalf("unexpected linger update: %+v", rec)
	}
	// Repeat idle flush while lingering is deduped.
	h.sync()
	h.assertNoLivePush()

	// 3. Active again BEFORE EndLinger expires -> reuses SAME upd-reuse via high-priority update.
	h.setActive(LiveSummary{Working: 2})
	h.sync()
	rec = recvLivePush(t, h.ios.ch)
	if rec.ep.Token != "upd-reuse" || rec.ep.TokenKind != TokenKindLiveUpdate ||
		rec.summary.Event != LiveEventUpdate || rec.summary.Working != 2 || !rec.summary.HighPriority {
		t.Fatalf("unexpected reuse update: %+v", rec)
	}

	// 4. Wait past the original EndLinger deadline: no late LiveEventEnd may fire.
	expectNoLivePush(t, h.ios.ch, linger+60*time.Millisecond)
	ep, found, err := h.redis.GetPushEndpoint(fp)
	if err != nil || !found || ep.LiveUpdateToken != "upd-reuse" {
		t.Fatalf("endpoint after linger reuse = (%+v, %v, %v), want LiveUpdateToken=upd-reuse", ep, found, err)
	}
}

func TestLiveCoordinatorCrossEdgeStartDedup(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{})
	h.addIOS("iphone-multi-edge", "start-multi", "")
	h.setActive(LiveSummary{Working: 1})

	senderB := NewSender(h.ios, h.redis, SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 10})
	t.Cleanup(senderB.Close)
	coordB := NewLiveCoordinator(h.redis, senderB, h.getCounts, LiveOptions{Debounce: 20 * time.Millisecond})
	t.Cleanup(coordB.Close)

	// Both edges flush concurrently while LiveUpdateToken == "".
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); h.sync() }()
	go func() { defer wg.Done(); coordB.Sync(h.roomID) }()
	wg.Wait()

	// Exactly ONE LiveEventStart must be dispatched across the two edges.
	rec := recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-multi" || rec.ep.TokenKind != TokenKindLiveStart {
		t.Fatalf("unexpected start push: %+v", rec)
	}
	liveFence{sender: h.sender, prov: h.ios}.assertNoLivePush(t)
	liveFence{sender: senderB, prov: h.ios}.assertNoLivePush(t)
}

type nonClaimerStore struct {
	store.Store
	store.PushRegistry
}

func TestLiveCoordinatorNoUpdateTokenCycleDedup(t *testing.T) {
	t.Parallel()
	const cooldown = 8 * time.Hour

	for _, tc := range []struct {
		name        string
		withClaimer bool
		step        time.Duration
		expireStep  time.Duration
	}{
		{name: "with_redis_claimer", withClaimer: true, step: 30 * time.Minute, expireStep: cooldown},
		{name: "without_claimer", withClaimer: false, step: 2 * time.Hour, expireStep: 2 * time.Hour},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := liveHarnessOpts{
				useClock: true,
				liveOpts: LiveOptions{Debounce: 20 * time.Millisecond, StartCooldown: cooldown},
			}
			if !tc.withClaimer {
				opts.wrapStore = func(st *store.Redis) store.Store {
					w := &nonClaimerStore{Store: st, PushRegistry: st}
					if _, ok := any(w).(store.LiveStartClaimer); ok {
						t.Fatal("nonClaimerStore must not implement store.LiveStartClaimer")
					}
					return w
				}
			}
			h := newLiveHarness(t, opts)
			fp, _ := h.addIOS("iphone-cycle", "start-cycle", "")

			// 1. First active -> sends LiveEventStart.
			h.setActive(LiveSummary{Working: 1})
			h.sync()
			rec := recvLivePush(t, h.ios.ch)
			if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-cycle" {
				t.Fatalf("unexpected first start: %+v", rec)
			}

			// 2. Repeated idle -> active cycles without ever uploading LiveUpdateToken
			// within StartCooldown must NOT send a duplicate LiveEventStart.
			for range 3 {
				h.advance(tc.step)
				h.setActive(LiveSummary{Done: 1})
				h.sync()
				h.setActive(LiveSummary{Working: 1})
				h.sync()
				h.assertNoLivePush()
			}

			// 3. After StartCooldown expires, a new LiveEventStart IS allowed.
			h.advance(tc.expireStep)
			h.setActive(LiveSummary{Done: 1})
			h.sync()
			h.setActive(LiveSummary{Working: 1})
			h.sync()
			rec = recvLivePush(t, h.ios.ch)
			if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-cycle" {
				t.Fatalf("unexpected start after cooldown expiry: %+v", rec)
			}

			// 4. ClearSubscriber (+ ReleaseLiveStart when claimer present) allows
			// an immediate new LiveEventStart before cooldown expiry.
			h.advance(5 * time.Minute)
			if tc.withClaimer {
				if err := h.redis.ReleaseLiveStart(fp); err != nil {
					t.Fatal(err)
				}
			}
			h.coord.ClearSubscriber(h.roomID, fp)
			h.setActive(LiveSummary{Working: 1})
			h.sync()
			rec = recvLivePush(t, h.ios.ch)
			if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-cycle" {
				t.Fatalf("unexpected start after ClearSubscriber: %+v", rec)
			}
		})
	}
}

func TestLiveCoordinatorNegativeStartCooldownDisablesCrossCycleDedup(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{
		liveOpts: LiveOptions{Debounce: 20 * time.Millisecond, StartCooldown: -1},
	})
	h.addIOS("iphone-neg", "start-neg", "")

	// 1. First active -> sends LiveEventStart.
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	rec := recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-neg" {
		t.Fatalf("unexpected first start: %+v", rec)
	}

	// 2. Staying active within the same burst still suppresses duplicate start.
	h.setActive(LiveSummary{Working: 2})
	h.sync()
	h.assertNoLivePush()

	// 3. Idle -> active with StartCooldown < 0 allows a fresh LiveEventStart.
	h.setActive(LiveSummary{Done: 1})
	h.sync()
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	rec = recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-neg" {
		t.Fatalf("unexpected start after idle->active with negative StartCooldown: %+v", rec)
	}
}

func TestLiveCoordinatorRedisClaimReleaseWithoutClearSubscriber(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{
		liveOpts: LiveOptions{Debounce: 20 * time.Millisecond, StartCooldown: 8 * time.Hour},
	})
	fp, _ := h.addIOS("iphone-release", "start-release", "")

	// 1. Seed a claim as if another edge sent LiveEventStart; this edge loses
	// the claim and records startSent in memory.
	if ok, err := h.redis.ClaimLiveStart(fp, "start-release", 8*time.Hour); err != nil || !ok {
		t.Fatalf("seed ClaimLiveStart = (%v, %v)", ok, err)
	}
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	h.assertNoLivePush()

	// 2. Peer edge releases the Redis claim without NotifyLiveChanged; on the
	// next idle -> active cycle this edge consults Redis and sends LiveEventStart.
	if err := h.redis.ReleaseLiveStart(fp); err != nil {
		t.Fatal(err)
	}
	h.setActive(LiveSummary{Done: 1})
	h.sync()
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	rec := recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventStart || rec.ep.Token != "start-release" {
		t.Fatalf("unexpected start after peer ReleaseLiveStart: %+v", rec)
	}
}

func TestLiveCoordinatorFinishLingerActiveBlipRecovers(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{
		liveOpts: LiveOptions{Debounce: 35 * time.Millisecond, EndLinger: 50 * time.Millisecond},
	})
	fp, _ := h.addIOS("iphone-blip", "start-blip", "upd-blip")

	// 1. Active -> idle starts linger timer.
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	_ = recvLivePush(t, h.ios.ch)

	h.setActive(LiveSummary{Done: 1})
	h.sync()
	rec := recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 {
		t.Fatalf("unexpected linger update: %+v", rec)
	}

	// 2. Flip counts to active WITHOUT calling Sync/Schedule: finishLinger
	// must clear lingering, NOT send LiveEventEnd, and Schedule a flush.
	h.setActive(LiveSummary{Working: 2})
	rec = recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventUpdate || rec.summary.Working != 2 || rec.ep.Token != "upd-blip" {
		t.Fatalf("expected active update after finishLinger blip, got: %+v", rec)
	}

	// 3. Counts blip active when finishLinger runs and immediately drop back
	// to idle before debounce fires -> scheduled flush ends orphaned token cleanly.
	h.setActive(LiveSummary{Done: 1})
	h.sync()
	rec = recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 {
		t.Fatalf("unexpected second linger update: %+v", rec)
	}
	stSnap, ok := h.coord.getState(h.roomID, fp)
	if !ok || !stSnap.lingering {
		t.Fatalf("expected lingering state, got (%+v, %v)", stSnap, ok)
	}
	h.coord.stopEndTimer(h.roomID, fp)

	h.setActive(LiveSummary{Working: 1})
	h.coord.finishLinger(h.roomID, fp, "upd-blip", stSnap.lingerGen)
	// Drop back to idle before the 35ms debounce fires.
	h.setActive(LiveSummary{Done: 1})

	rec = recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-blip" {
		t.Fatalf("expected LiveEventEnd recovery after brief blip back to idle, got: %+v", rec)
	}
	waitForPushEndpoint(t, h.redis, fp, func(ep store.PushEndpoint, found bool) bool {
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

func TestLiveCoordinatorFinishLingerFailureRecovers(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name        string
		rateLimited bool
	}{
		{name: "rate_limited", rateLimited: true},
		{name: "transient_get_error", rateLimited: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var wrapped *failingGetRegistry
			opts := liveHarnessOpts{
				useClock: true,
				liveOpts: LiveOptions{Debounce: 20 * time.Millisecond, EndLinger: 30 * time.Millisecond},
			}
			if tc.rateLimited {
				// LiveBurst=2 lets initial active + linger update succeed, then
				// rejects finishLinger's LiveEventEnd until clock advances.
				opts.senderOpts = SenderOptions{LiveBurst: 2, LiveRate: rate.Every(10 * time.Second)}
			} else {
				opts.wrapStore = func(st *store.Redis) store.Store {
					wrapped = &failingGetRegistry{Store: st, PushRegistry: st}
					return wrapped
				}
			}
			h := newLiveHarness(t, opts)
			fp, _ := h.addIOS("iphone-fail", "start-fail", "upd-fail")

			h.setActive(LiveSummary{Working: 1})
			h.sync()
			_ = recvLivePush(t, h.ios.ch)

			h.setActive(LiveSummary{Done: 1})
			h.sync()
			rec := recvLivePush(t, h.ios.ch)
			if rec.summary.Event != LiveEventUpdate || rec.summary.Done != 1 {
				t.Fatalf("unexpected linger update: %+v", rec)
			}

			if !tc.rateLimited {
				wrapped.failGet.Store(true)
			}
			h.waitLingerCleared(fp)
			h.assertNoLivePush()

			// Clear the failure condition and re-sync idle -> must send LiveEventEnd.
			if tc.rateLimited {
				h.advance(15 * time.Second)
			} else {
				wrapped.failGet.Store(false)
			}
			h.sync()

			rec = recvLivePush(t, h.ios.ch)
			if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-fail" {
				t.Fatalf("expected recovery LiveEventEnd, got: %+v", rec)
			}
			waitForPushEndpoint(t, h.redis, fp, func(ep store.PushEndpoint, found bool) bool {
				return found && ep.LiveUpdateToken == ""
			})
		})
	}
}

func TestLiveCoordinatorFinishLingerIgnoresStaleGeneration(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{
		liveOpts: LiveOptions{Debounce: 20 * time.Millisecond, EndLinger: 250 * time.Millisecond},
	})
	fp, _ := h.addIOS("iphone-gen", "start-gen", "upd-gen")

	// Cycle 1: active -> idle starts linger gen 1 on upd-gen.
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	_ = recvLivePush(t, h.ios.ch)

	h.setActive(LiveSummary{Done: 1})
	h.sync()
	_ = recvLivePush(t, h.ios.ch)
	st1, ok := h.coord.getState(h.roomID, fp)
	if !ok || !st1.lingering || st1.lingerGen == 0 {
		t.Fatalf("expected gen 1 lingering state, got (%+v, %v)", st1, ok)
	}

	// Cycle 2: active -> idle starts linger gen 2 on the SAME upd-gen token.
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	_ = recvLivePush(t, h.ios.ch)

	h.setActive(LiveSummary{Done: 1})
	h.sync()
	_ = recvLivePush(t, h.ios.ch)
	st2, ok := h.coord.getState(h.roomID, fp)
	if !ok || !st2.lingering || st2.lingerGen <= st1.lingerGen {
		t.Fatalf("expected gen 2 > gen 1 (%d), got (%+v, %v)", st1.lingerGen, st2, ok)
	}

	// Simulate a stale gen-1 timer callback arriving after gen 2 has started:
	// must be ignored without ending the activity or perturbing gen 2!
	h.coord.finishLinger(h.roomID, fp, "upd-gen", st1.lingerGen)
	h.assertNoLivePush()
	stAfterStale, ok := h.coord.getState(h.roomID, fp)
	if !ok || !stAfterStale.lingering || stAfterStale.lingerGen != st2.lingerGen {
		t.Fatalf("stale finishLinger perturbed gen 2 state: got (%+v, %v), want gen=%d", stAfterStale, ok, st2.lingerGen)
	}

	// Gen 2 still ends cleanly once its own timer expires.
	rec := recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventEnd || rec.ep.Token != "upd-gen" {
		t.Fatalf("expected gen 2 LiveEventEnd, got: %+v", rec)
	}
}

func TestLiveCoordinatorDoneOnlyChangeTriggersUpdate(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{
		dualRouter: true,
		senderOpts: SenderOptions{Workers: 2, QueueSize: 32, LiveBurst: 50},
		liveOpts:   LiveOptions{Debounce: 20 * time.Millisecond},
	})

	h.addIOS("iphone-done", "iosstart-done", "iosupd-done")
	h.addEndpoint("pixel-done", store.PushEndpoint{
		Platform:    "android",
		Token:       "fcm-done-01",
		LiveEnabled: true,
	})

	// 1. Initial active state with working=2, done=0.
	h.setActive(LiveSummary{Working: 2, Done: 0})
	h.sync()
	iosRec := recvLivePush(t, h.ios.ch)
	andRec := recvLivePush(t, h.android.ch)
	if iosRec.summary.Event != LiveEventUpdate || iosRec.summary.Working != 2 || iosRec.summary.Done != 0 {
		t.Fatalf("unexpected initial iOS update: %+v", iosRec)
	}
	if andRec.summary.Event != LiveEventUpdate || andRec.summary.Working != 2 || andRec.summary.Done != 0 {
		t.Fatalf("unexpected initial Android update: %+v", andRec)
	}

	// 2. Only done changes (working stays 2) -> must trigger update on both iOS and Android.
	h.setActive(LiveSummary{Working: 2, Done: 1})
	h.sync()
	iosRec = recvLivePush(t, h.ios.ch)
	andRec = recvLivePush(t, h.android.ch)
	if iosRec.summary.Event != LiveEventUpdate || iosRec.summary.Working != 2 || iosRec.summary.Done != 1 {
		t.Fatalf("expected iOS update on done-only change, got: %+v", iosRec)
	}
	if andRec.summary.Event != LiveEventUpdate || andRec.summary.Working != 2 || andRec.summary.Done != 1 {
		t.Fatalf("expected Android update on done-only change, got: %+v", andRec)
	}

	// 3. Re-syncing identical counts (including same done=1) is deduped.
	// Timer-based expectNoLivePush stays here because Workers: 2 cannot use a
	// single-worker FIFO fence.
	h.sync()
	expectNoLivePush(t, h.ios.ch, 60*time.Millisecond)
	expectNoLivePush(t, h.android.ch, 60*time.Millisecond)
}

func TestLiveCoordinatorPrunesRevokedDevice(t *testing.T) {
	t.Parallel()
	h := newLiveHarness(t, liveHarnessOpts{
		senderOpts: SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 50},
		liveOpts:   LiveOptions{Debounce: 20 * time.Millisecond},
	})

	fp, _ := h.addIOS("laptop-live", "iosstart-revoke", "iosupd-revoke")

	h.setActive(LiveSummary{Working: 1})
	h.sync()
	rec := recvLivePush(t, h.ios.ch)
	if rec.summary.Event != LiveEventUpdate || rec.ep.FP != fp {
		t.Fatalf("expected initial iOS update for %s, got: %+v", fp, rec)
	}
	if _, ok := h.coord.getState(h.roomID, fp); !ok {
		t.Fatal("expected live state to be tracked before revoke")
	}

	if _, err := h.redis.RemoveDevice(h.roomID, "laptop-live"); err != nil {
		t.Fatalf("RemoveDevice: %v", err)
	}

	// Next sync prunes the revoked device's live state and emits no further push.
	h.setActive(LiveSummary{Working: 2})
	h.sync()
	h.assertNoLivePush()
	if _, ok := h.coord.getState(h.roomID, fp); ok {
		t.Fatal("revoked device's live state was not pruned")
	}
}

type blockingRoomStore struct {
	store.Store
	store.PushRegistry
	inRoom  chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingRoomStore) Room(id string) (store.Room, bool, error) {
	b.once.Do(func() {
		close(b.inRoom)
		<-b.release
	})
	return b.Store.Room(id)
}

func TestLiveCoordinatorDropRoomConcurrentWithFlush(t *testing.T) {
	t.Parallel()
	inRoom := make(chan struct{})
	release := make(chan struct{})
	h := newLiveHarness(t, liveHarnessOpts{
		liveOpts: LiveOptions{Debounce: 10 * time.Millisecond},
		wrapStore: func(st *store.Redis) store.Store {
			return &blockingRoomStore{
				Store:        st,
				PushRegistry: st,
				inRoom:       inRoom,
				release:      release,
			}
		},
	})
	fp, _ := h.addIOS("iphone-drop-race", "start-drop", "upd-drop")
	h.setActive(LiveSummary{Working: 1})

	// Start a flush via Sync; it will pause inside store.Room while holding lockRoom.
	syncDone := make(chan struct{})
	go func() {
		defer close(syncDone)
		h.coord.Sync(h.roomID)
	}()
	<-inRoom

	// Concurrent DropRoom must serialize behind the in-flight flush, then clear
	// any state the flush wrote (never deadlocking or letting flush resurrect state).
	dropDone := make(chan struct{})
	go func() {
		defer close(dropDone)
		h.coord.DropRoom(h.roomID)
	}()

	close(release)
	<-syncDone
	<-dropDone

	if _, ok := h.coord.getState(h.roomID, fp); ok {
		t.Fatal("DropRoom left stale state after concurrent flush")
	}

	// Verify refcounted roomMu map entry was cleaned up once all holders released.
	h.coord.mu.Lock()
	remaining := len(h.coord.roomMu)
	h.coord.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("len(roomMu) = %d after DropRoom+flush completed, want 0", remaining)
	}
}

func TestLiveCoordinatorCloseWaitsForInFlightFlush(t *testing.T) {
	t.Parallel()
	inRoom := make(chan struct{})
	release := make(chan struct{})
	h := newLiveHarness(t, liveHarnessOpts{
		liveOpts: LiveOptions{Debounce: 5 * time.Millisecond},
		wrapStore: func(st *store.Redis) store.Store {
			return &blockingRoomStore{
				Store:        st,
				PushRegistry: st,
				inRoom:       inRoom,
				release:      release,
			}
		},
	})
	h.addIOS("iphone-close-wait", "start-close", "upd-close")
	h.setActive(LiveSummary{Working: 1})

	// Schedule triggers flush in a timer goroutine.
	h.coord.Schedule(h.roomID)
	<-inRoom

	// Close must block until the in-flight flush finishes.
	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		h.coord.Close()
	}()

	select {
	case <-closeDone:
		t.Fatal("Close returned before in-flight flush finished")
	case <-time.After(50 * time.Millisecond):
	}

	close(release)
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after in-flight flush unblocked")
	}
}

type batchCountingPushStore struct {
	store.Store
	store.PushRegistry
	batch     store.PushBatchReader
	claimer   store.LiveStartClaimer
	getCalls  atomic.Int64
	mgetCalls atomic.Int64
	failBatch atomic.Bool
}

func (s *batchCountingPushStore) GetPushEndpoint(fp string) (store.PushEndpoint, bool, error) {
	s.getCalls.Add(1)
	return s.PushRegistry.GetPushEndpoint(fp)
}

func (s *batchCountingPushStore) GetPushEndpoints(fps []string) (map[string]store.PushEndpoint, error) {
	s.mgetCalls.Add(1)
	if s.failBatch.Load() {
		return nil, errors.New("simulated redis mget outage")
	}
	return s.batch.GetPushEndpoints(fps)
}

func (s *batchCountingPushStore) ClaimLiveStart(fp, startToken string, ttl time.Duration) (bool, error) {
	return s.claimer.ClaimLiveStart(fp, startToken, ttl)
}

func (s *batchCountingPushStore) ReleaseLiveStart(fp string) error {
	return s.claimer.ReleaseLiveStart(fp)
}

func TestLiveCoordinatorFlushUsesBatchReaderAndOutageSafe(t *testing.T) {
	t.Parallel()
	var wrapped *batchCountingPushStore
	h := newLiveHarness(t, liveHarnessOpts{
		senderOpts: SenderOptions{Workers: 1, QueueSize: 32, LiveBurst: 50},
		liveOpts:   LiveOptions{Debounce: 20 * time.Millisecond, EndLinger: 5 * time.Second},
		wrapStore: func(st *store.Redis) store.Store {
			wrapped = &batchCountingPushStore{
				Store:        st,
				PushRegistry: st,
				batch:        st,
				claimer:      st,
			}
			return wrapped
		},
	})

	fpA, _ := h.addIOS("iphone-batch-a", "start-a", "upd-a")
	fpB, _ := h.addIOS("iphone-batch-b", "start-b", "upd-b")
	if _, err := h.redis.AddDevice(h.roomID, newTestPubKey(t), "laptop-nopush"); err != nil {
		t.Fatal(err)
	}

	// 1. Active flush uses 1 batched GetPushEndpoints call and 0 per-FP GetPushEndpoint calls.
	h.setActive(LiveSummary{Working: 2})
	h.sync()
	got := map[string]recordedLivePush{}
	for range 2 {
		rec := recvLivePush(t, h.ios.ch)
		got[rec.ep.FP] = rec
	}
	if got[fpA].summary.Event != LiveEventUpdate || got[fpB].summary.Event != LiveEventUpdate {
		t.Fatalf("unexpected batched live pushes: %+v", got)
	}
	if g, mg := wrapped.getCalls.Load(), wrapped.mgetCalls.Load(); g != 0 || mg != 1 {
		t.Fatalf("batch flush calls: GetPushEndpoint=%d GetPushEndpoints=%d, want 0 and 1", g, mg)
	}

	// 2. Idle flush enters linger state and arms end timers for both subscribers.
	h.setActive(LiveSummary{Done: 2})
	h.sync()
	for range 2 {
		rec := recvLivePush(t, h.ios.ch)
		if rec.summary.Event != LiveEventUpdate || rec.summary.StaleAfter != 5*time.Second {
			t.Fatalf("unexpected linger push: %+v", rec)
		}
	}
	h.coord.mu.Lock()
	timersBefore := len(h.coord.endTimers)
	h.coord.mu.Unlock()
	if timersBefore != 2 {
		t.Fatalf("endTimers before outage = %d, want 2", timersBefore)
	}

	// 3. Simulated MGET outage during flush MUST return early without calling
	// ClearSubscriber or pruneRoomFPs, preserving active/lingering state and end timers.
	wrapped.failBatch.Store(true)
	h.setActive(LiveSummary{Working: 1})
	h.sync()
	h.assertNoLivePush()

	stA, okA := h.coord.getState(h.roomID, fpA)
	stB, okB := h.coord.getState(h.roomID, fpB)
	h.coord.mu.Lock()
	timersAfter := len(h.coord.endTimers)
	h.coord.mu.Unlock()
	if !okA || !stA.lingering || !okB || !stB.lingering || timersAfter != 2 {
		t.Fatalf("outage flush corrupted state/timers: stA=(%+v,%v) stB=(%+v,%v) timers=%d", stA, okA, stB, okB, timersAfter)
	}

	// 4. Once MGET recovers, flush resumes cleanly with a single batch read.
	wrapped.getCalls.Store(0)
	wrapped.mgetCalls.Store(0)
	wrapped.failBatch.Store(false)
	h.sync()
	for range 2 {
		rec := recvLivePush(t, h.ios.ch)
		if rec.summary.Event != LiveEventUpdate || rec.summary.Working != 1 {
			t.Fatalf("unexpected recovery push: %+v", rec)
		}
	}
	if g, mg := wrapped.getCalls.Load(), wrapped.mgetCalls.Load(); g != 0 || mg != 1 {
		t.Fatalf("recovery flush calls: GetPushEndpoint=%d GetPushEndpoints=%d, want 0 and 1", g, mg)
	}
}

type serialOnlyPushStore struct {
	store.Store
	store.PushRegistry
	getCalls atomic.Int64
	failGet  atomic.Bool
}

func (s *serialOnlyPushStore) GetPushEndpoint(fp string) (store.PushEndpoint, bool, error) {
	s.getCalls.Add(1)
	if s.failGet.Load() {
		return store.PushEndpoint{}, false, errors.New("simulated serial get outage")
	}
	return s.PushRegistry.GetPushEndpoint(fp)
}

func TestLiveCoordinatorFlushSerialFallback(t *testing.T) {
	t.Parallel()
	var wrapped *serialOnlyPushStore
	h := newLiveHarness(t, liveHarnessOpts{
		senderOpts: SenderOptions{Workers: 1, QueueSize: 16, LiveBurst: 50},
		liveOpts:   LiveOptions{Debounce: 20 * time.Millisecond},
		wrapStore: func(st *store.Redis) store.Store {
			wrapped = &serialOnlyPushStore{Store: st, PushRegistry: st}
			if _, ok := any(wrapped).(store.PushBatchReader); ok {
				t.Fatal("serialOnlyPushStore unexpectedly implements PushBatchReader")
			}
			return wrapped
		},
	})
	fp, _ := h.addIOS("iphone-serial", "start-ser", "upd-ser")

	h.setActive(LiveSummary{Working: 1})
	h.sync()
	rec := recvLivePush(t, h.ios.ch)
	if rec.ep.FP != fp || rec.summary.Event != LiveEventUpdate {
		t.Fatalf("serial fallback push = %+v", rec)
	}
	if wrapped.getCalls.Load() == 0 {
		t.Fatal("expected serial fallback to call GetPushEndpoint")
	}

	// Outage on serial GetPushEndpoint preserves tracked subscriber state.
	wrapped.failGet.Store(true)
	h.sync()
	h.assertNoLivePush()
	if _, ok := h.coord.getState(h.roomID, fp); !ok {
		t.Fatal("serial GetPushEndpoint outage cleared subscriber state")
	}
}
