package push

import (
	"log/slog"
	"strings"
	"sync"
	"time"

	"tunn.sh/internal/store"
)

const (
	// DefaultLiveDebounce bounds how long room-level Live Activity / Live Status
	// count updates coalesce before dispatching when LiveOptions.Debounce is zero.
	DefaultLiveDebounce = 2500 * time.Millisecond
	// DefaultLiveEndLinger keeps an iOS Live Activity active in its "All done"
	// state before sending an immediate-dismissal APNs `end`, so a new agent
	// starting within that window reuses the existing activity via `update`
	// instead of stacking a second Live Activity card.
	DefaultLiveEndLinger = 90 * time.Second
	// DefaultLiveStartCooldown bounds how long push-to-start is suppressed for
	// the same LiveStartToken while waiting for the device to upload its
	// per-activity LiveUpdateToken (matching iOS ActivityKit's 8-hour active
	// Live Activity lifetime). This applies both to the cross-edge Redis claim
	// TTL and to per-edge in-memory dedup across idle -> active cycles.
	DefaultLiveStartCooldown = 8 * time.Hour
)

// RoomCountersFunc returns the aggregated opt-in desensitized agent counts across
// all online member nodes of roomID (using int fields so rooms with 8+ nodes
// never wrap uint8), along with whether at least one online node has reported
// a non-nil Counts snapshot.
type RoomCountersFunc func(roomID string) (counters map[string]int, reported bool)

// LiveOptions configures a LiveCoordinator. Zero values use defaults.
type LiveOptions struct {
	// Debounce bounds how long room-level count updates coalesce before
	// dispatching. Zero uses DefaultLiveDebounce (2500ms).
	Debounce time.Duration
	// EndLinger bounds how long an iOS Live Activity stays active in its
	// "All done" state before an immediate-dismissal `end` push is sent.
	// Zero uses DefaultLiveEndLinger (90s); negative disables lingering.
	EndLinger time.Duration
	// StartCooldown bounds the push-to-start dedup cooldown (cross-edge claim
	// TTL when the store implements LiveStartClaimer, or per-edge in-memory
	// suppression across idle -> active cycles when no claimer is present).
	// Zero uses DefaultLiveStartCooldown (8h); negative disables claiming and
	// cross-cycle cooldown suppression.
	StartCooldown time.Duration
	// Now returns the current time. Zero uses time.Now.
	Now func() time.Time
}

type liveCounts struct {
	working int
	blocked int
	error   int
	done    int
}

func (c liveCounts) active() int {
	return c.working + c.blocked + c.error
}

func (c liveCounts) matches(st liveDispatchState) bool {
	return c.working == st.working && c.blocked == st.blocked && c.error == st.error && c.done == st.done
}

func (c liveCounts) summary(event string, highPriority bool) LiveSummary {
	return LiveSummary{
		Event:        event,
		Working:      c.working,
		Blocked:      c.blocked,
		Error:        c.error,
		Done:         c.done,
		HighPriority: highPriority,
	}
}

func liveEndpoint(ep store.PushEndpoint, platform, token, kind, roomID string) Endpoint {
	return Endpoint{
		FP:        ep.FP,
		Platform:  platform,
		Env:       ep.Env,
		Token:     token,
		TokenKind: kind,
		Room:      roomID,
	}
}

func isDeadUpdateToken(prev liveDispatchState, hasPrev bool, updateToken string) bool {
	return hasPrev && prev.ended && updateToken != "" && prev.updateToken == updateToken
}

type liveDispatchState struct {
	working     int
	blocked     int
	error       int
	done        int
	active      bool
	lingering   bool
	lingerGen   uint64
	startSent   bool
	startToken  string
	startSentAt time.Time
	updateToken string
	ended       bool
}

type roomLock struct {
	mu   sync.Mutex
	refs int
}

// LiveCoordinator owns per-room debounce timers, per-subscriber state, and
// platform-specific (iOS ActivityKit vs Android FCM) Live Activity / Live
// Status summary dispatch. A nil *LiveCoordinator is a no-op.
type LiveCoordinator struct {
	store         store.Store
	reg           store.PushRegistry
	batch         store.PushBatchReader
	claimer       store.LiveStartClaimer
	sender        *Sender
	counts        RoomCountersFunc
	debounce      time.Duration
	endLinger     time.Duration
	startCooldown time.Duration
	now           func() time.Time

	mu        sync.Mutex
	wg        sync.WaitGroup
	closed    bool
	lingerGen uint64
	timers    map[string]*time.Timer
	endTimers map[string]*time.Timer
	state     map[string]map[string]liveDispatchState
	roomMu    map[string]*roomLock
}

// NewLiveCoordinator constructs a LiveCoordinator backed by st, sender, and
// countsFn. If st, sender, or countsFn is nil, or st does not implement
// store.PushRegistry, it returns nil so callers can treat a nil
// *LiveCoordinator as disabled.
func NewLiveCoordinator(st store.Store, sender *Sender, countsFn RoomCountersFunc, opts LiveOptions) *LiveCoordinator {
	if st == nil || sender == nil || countsFn == nil {
		return nil
	}
	reg, ok := st.(store.PushRegistry)
	if !ok {
		return nil
	}
	batch, _ := st.(store.PushBatchReader)
	claimer, _ := st.(store.LiveStartClaimer)
	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = DefaultLiveDebounce
	}
	endLinger := opts.EndLinger
	if endLinger == 0 {
		endLinger = DefaultLiveEndLinger
	} else if endLinger < 0 {
		endLinger = 0
	}
	startCooldown := opts.StartCooldown
	if startCooldown == 0 {
		startCooldown = DefaultLiveStartCooldown
	} else if startCooldown < 0 {
		startCooldown = 0
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &LiveCoordinator{
		store:         st,
		reg:           reg,
		batch:         batch,
		claimer:       claimer,
		sender:        sender,
		counts:        countsFn,
		debounce:      debounce,
		endLinger:     endLinger,
		startCooldown: startCooldown,
		now:           nowFn,
		timers:        map[string]*time.Timer{},
		endTimers:     map[string]*time.Timer{},
		state:         map[string]map[string]liveDispatchState{},
		roomMu:        map[string]*roomLock{},
	}
}

// Close stops all pending room-level live-summary debounce and linger timers
// and waits for any in-flight flush or finishLinger callbacks to complete so
// shutdown and tests never leak timers or goroutines. It is safe to call more
// than once or on a nil receiver.
func (c *LiveCoordinator) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.closed = true
	for id, t := range c.timers {
		t.Stop()
		delete(c.timers, id)
	}
	for k, t := range c.endTimers {
		t.Stop()
		delete(c.endTimers, k)
	}
	clear(c.state)
	c.mu.Unlock()
	c.wg.Wait()
}

// Schedule coalesces room-level Live Activity / Live Status summary dispatches
// for roomID over the coordinator's debounce window.
func (c *LiveCoordinator) Schedule(roomID string) {
	if c == nil || roomID == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	if t, ok := c.timers[roomID]; ok {
		t.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(c.debounce, func() {
		c.mu.Lock()
		if c.timers[roomID] == timer {
			delete(c.timers, roomID)
		}
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.wg.Add(1)
		c.mu.Unlock()
		defer c.wg.Done()
		c.flush(roomID)
	})
	c.timers[roomID] = timer
}

// Sync cancels any pending debounce timer for roomID and immediately evaluates
// and dispatches Live Activity / Live Status summaries for roomID.
func (c *LiveCoordinator) Sync(roomID string) {
	if c == nil || roomID == "" {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	if t, ok := c.timers[roomID]; ok {
		t.Stop()
		delete(c.timers, roomID)
	}
	c.wg.Add(1)
	c.mu.Unlock()
	defer c.wg.Done()
	c.flush(roomID)
}

// ClearSubscriber forgets cached live-dispatch state for one app fingerprint
// in roomID (e.g. after `push live --enabled=false`, `push unregister`, or a
// cross-edge live invalidation event).
func (c *LiveCoordinator) ClearSubscriber(roomID, fp string) {
	if c == nil || roomID == "" || fp == "" {
		return
	}
	c.mu.Lock()
	c.stopEndTimerLocked(roomID, fp)
	if byFP, ok := c.state[roomID]; ok {
		delete(byFP, fp)
		if len(byFP) == 0 {
			delete(c.state, roomID)
		}
	}
	c.mu.Unlock()
}

// DropRoom stops any pending debounce and linger timers and forgets all cached
// live state for roomID (e.g. when a room is closed). It acquires the per-room
// lock so a concurrent flush cannot resurrect state or timers for the dropped
// room.
func (c *LiveCoordinator) DropRoom(roomID string) {
	if c == nil || roomID == "" {
		return
	}
	unlock, ok := c.lockRoom(roomID)
	if !ok {
		return
	}
	defer unlock()
	c.dropRoomState(roomID)
}

// dropRoomState clears timers and cached live state for roomID without
// acquiring the per-room lock. Callers must already hold lockRoom(roomID).
func (c *LiveCoordinator) dropRoomState(roomID string) {
	c.mu.Lock()
	if t, ok := c.timers[roomID]; ok {
		t.Stop()
		delete(c.timers, roomID)
	}
	c.stopRoomEndTimersLocked(roomID)
	delete(c.state, roomID)
	c.mu.Unlock()
}

func endTimerKey(roomID, fp string) string {
	return roomID + "\x00" + fp
}

func (c *LiveCoordinator) stopEndTimerLocked(roomID, fp string) {
	key := endTimerKey(roomID, fp)
	if t, ok := c.endTimers[key]; ok {
		t.Stop()
		delete(c.endTimers, key)
	}
}

func (c *LiveCoordinator) stopEndTimer(roomID, fp string) {
	c.mu.Lock()
	c.stopEndTimerLocked(roomID, fp)
	c.mu.Unlock()
}

func (c *LiveCoordinator) stopRoomEndTimersLocked(roomID string) {
	prefix := roomID + "\x00"
	for k, t := range c.endTimers {
		if strings.HasPrefix(k, prefix) {
			t.Stop()
			delete(c.endTimers, k)
		}
	}
}

func (c *LiveCoordinator) nextLingerGen() uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lingerGen++
	return c.lingerGen
}

func (c *LiveCoordinator) startEndTimer(roomID, fp, expectedToken string, gen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.endLinger <= 0 {
		return
	}
	key := endTimerKey(roomID, fp)
	if t, ok := c.endTimers[key]; ok {
		t.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(c.endLinger, func() {
		c.mu.Lock()
		if c.endTimers[key] == timer {
			delete(c.endTimers, key)
		}
		if c.closed {
			c.mu.Unlock()
			return
		}
		c.wg.Add(1)
		c.mu.Unlock()
		defer c.wg.Done()
		c.finishLinger(roomID, fp, expectedToken, gen)
	})
	c.endTimers[key] = timer
}

func (c *LiveCoordinator) releaseStartClaim(fp string) {
	if c.claimer != nil {
		if err := c.claimer.ReleaseLiveStart(fp); err != nil {
			slog.Warn("push live start claim release failed", "fp", fp, "err", err)
		}
	}
}

func (c *LiveCoordinator) clearUpdateTokenAndReleaseClaim(fp, expectedToken string) {
	// Release the cross-edge start claim before clearing LiveUpdateToken so any
	// peer edge that observes LiveUpdateToken == "" can immediately claim a
	// fresh LiveEventStart instead of racing against a still-held claim.
	c.releaseStartClaim(fp)
	if err := c.reg.UpdatePushEndpoint(fp, func(cur store.PushEndpoint, found bool) (store.PushEndpoint, store.PushUpdateAction, error) {
		if !found || cur.LiveUpdateToken != expectedToken {
			return store.PushEndpoint{}, store.PushUpdateAbort, nil
		}
		cur.LiveUpdateToken = ""
		cur.UpdatedAt = c.now().UTC()
		return cur, store.PushUpdatePut, nil
	}); err != nil {
		slog.Warn("push live update token clear failed", "fp", fp, "err", err)
	}
}

func (c *LiveCoordinator) finishLinger(roomID, fp, expectedToken string, gen uint64) {
	if c == nil || roomID == "" || fp == "" || expectedToken == "" {
		return
	}
	unlock, ok := c.lockRoom(roomID)
	if !ok {
		return
	}
	defer unlock()

	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return
	}

	st, ok := c.getState(roomID, fp)
	if !ok || !st.lingering || st.updateToken != expectedToken || st.lingerGen != gen {
		return
	}

	rawCounters, _ := c.counts(roomID)
	if rawCounters["working"]+rawCounters["blocked"]+rawCounters["error"] > 0 {
		st.lingering = false
		st.updateToken = ""
		st.lingerGen = 0
		c.setState(roomID, fp, st)
		c.Schedule(roomID)
		return
	}

	ep, found, err := c.reg.GetPushEndpoint(fp)
	if err != nil {
		st.lingering = false
		st.updateToken = ""
		st.lingerGen = 0
		c.setState(roomID, fp, st)
		return
	}
	if !found || !ep.LiveEnabled {
		c.ClearSubscriber(roomID, fp)
		return
	}
	if ep.LiveUpdateToken != expectedToken {
		st.lingering = false
		st.lingerGen = 0
		c.setState(roomID, fp, st)
		return
	}

	if c.sender.EnqueueLive(
		liveEndpoint(ep, "ios", expectedToken, TokenKindLiveUpdate, roomID),
		LiveSummary{
			Event:        LiveEventEnd,
			Done:         st.done,
			HighPriority: true,
		},
	) {
		c.clearUpdateTokenAndReleaseClaim(fp, expectedToken)
		c.setState(roomID, fp, liveDispatchState{
			active:      false,
			lingering:   false,
			updateToken: expectedToken,
			ended:       true,
		})
	} else {
		st.lingering = false
		st.updateToken = ""
		st.lingerGen = 0
		c.setState(roomID, fp, st)
	}
}

func (c *LiveCoordinator) lockRoom(roomID string) (func(), bool) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, false
	}
	rl, ok := c.roomMu[roomID]
	if !ok {
		rl = &roomLock{}
		c.roomMu[roomID] = rl
	}
	rl.refs++
	c.mu.Unlock()

	rl.mu.Lock()
	return func() {
		rl.mu.Unlock()
		c.mu.Lock()
		rl.refs--
		if rl.refs == 0 && c.roomMu[roomID] == rl {
			delete(c.roomMu, roomID)
		}
		c.mu.Unlock()
	}, true
}

func (c *LiveCoordinator) getState(roomID, fp string) (liveDispatchState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	byFP := c.state[roomID]
	if byFP == nil {
		return liveDispatchState{}, false
	}
	st, ok := byFP[fp]
	return st, ok
}

func (c *LiveCoordinator) setState(roomID, fp string, st liveDispatchState) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	byFP := c.state[roomID]
	if byFP == nil {
		byFP = map[string]liveDispatchState{}
		c.state[roomID] = byFP
	}
	byFP[fp] = st
}

func (c *LiveCoordinator) pruneRoomFPs(roomID string, keep map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	prefix := roomID + "\x00"
	for k, t := range c.endTimers {
		if strings.HasPrefix(k, prefix) {
			fp := k[len(prefix):]
			if !keep[fp] {
				t.Stop()
				delete(c.endTimers, k)
			}
		}
	}
	byFP := c.state[roomID]
	if byFP == nil {
		return
	}
	for fp := range byFP {
		if !keep[fp] {
			delete(byFP, fp)
		}
	}
	if len(byFP) == 0 {
		delete(c.state, roomID)
	}
}

func (c *LiveCoordinator) flush(roomID string) {
	if c == nil || roomID == "" {
		return
	}
	unlock, ok := c.lockRoom(roomID)
	if !ok {
		return
	}
	defer unlock()

	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return
	}

	room, ok, err := c.store.Room(roomID)
	if err != nil {
		return
	}
	if !ok {
		c.dropRoomState(roomID)
		return
	}

	rawCounters, reportedCounts := c.counts(roomID)
	agg := liveCounts{
		working: rawCounters["working"],
		blocked: rawCounters["blocked"],
		error:   rawCounters["error"],
		done:    rawCounters["done"],
	}

	var (
		batchEps map[string]store.PushEndpoint
		useBatch bool
	)
	if c.batch != nil && len(room.Devices) > 0 {
		fps := make([]string, 0, len(room.Devices))
		for _, dev := range room.Devices {
			if fp := dev.Fingerprint(); fp != "" {
				fps = append(fps, fp)
			}
		}
		if len(fps) > 0 {
			var err error
			batchEps, err = c.batch.GetPushEndpoints(fps)
			if err != nil {
				// Outage-safe early return: preserve active Live Activity state
				// and end timers without clearing subscribers or pruning FPs.
				return
			}
			useBatch = true
		}
	}

	nowActive := agg.active() > 0
	keepFPs := map[string]bool{}

	for _, dev := range room.Devices {
		fp := dev.Fingerprint()
		if fp == "" {
			continue
		}
		var (
			ep    store.PushEndpoint
			found bool
		)
		if useBatch {
			ep, found = batchEps[fp]
		} else {
			var err error
			ep, found, err = c.reg.GetPushEndpoint(fp)
			if err != nil {
				keepFPs[fp] = true
				continue
			}
		}
		if !found || !ep.LiveEnabled {
			c.ClearSubscriber(roomID, fp)
			continue
		}
		keepFPs[fp] = true

		prev, hasPrev := c.getState(roomID, fp)
		prevActive := hasPrev && prev.active
		highPriority := (agg.blocked > prev.blocked) || (agg.error > prev.error) || (nowActive && !prevActive)

		switch ep.Platform {
		case "ios":
			if nowActive {
				c.flushIOSActive(roomID, fp, ep, agg, prev, hasPrev, highPriority)
			} else {
				c.flushIOSIdle(roomID, fp, ep, agg, prev, hasPrev, reportedCounts)
			}
		case "android":
			c.flushAndroid(roomID, fp, ep, agg, prev, prevActive, nowActive, highPriority)
		}
	}

	c.pruneRoomFPs(roomID, keepFPs)
}

func (c *LiveCoordinator) flushIOSActive(
	roomID, fp string,
	ep store.PushEndpoint,
	agg liveCounts,
	prev liveDispatchState,
	hasPrev, highPriority bool,
) {
	deadUpdate := isDeadUpdateToken(prev, hasPrev, ep.LiveUpdateToken)
	if ep.LiveUpdateToken != "" && !deadUpdate {
		newUpdateToken := !hasPrev || prev.updateToken != ep.LiveUpdateToken
		if !newUpdateToken && prev.active && agg.matches(prev) {
			return
		}
		if c.sender.EnqueueLive(
			liveEndpoint(ep, "ios", ep.LiveUpdateToken, TokenKindLiveUpdate, roomID),
			agg.summary(LiveEventUpdate, highPriority),
		) {
			c.stopEndTimer(roomID, fp)
			c.setState(roomID, fp, liveDispatchState{
				working:     agg.working,
				blocked:     agg.blocked,
				error:       agg.error,
				done:        agg.done,
				active:      true,
				lingering:   false,
				updateToken: ep.LiveUpdateToken,
			})
		}
		return
	}
	if ep.LiveStartToken != "" {
		c.flushIOSPushToStart(roomID, fp, ep, agg, prev, hasPrev, deadUpdate)
	}
}

func (c *LiveCoordinator) flushIOSPushToStart(
	roomID, fp string,
	ep store.PushEndpoint,
	agg liveCounts,
	prev liveDispatchState,
	hasPrev, deadUpdate bool,
) {
	if !ep.PushToStartArmed {
		return
	}
	if hasPrev && prev.startSent && prev.startToken == ep.LiveStartToken {
		if prev.active {
			return
		}
		if c.claimer == nil && c.startCooldown > 0 &&
			(prev.startSentAt.IsZero() || c.now().Before(prev.startSentAt.Add(c.startCooldown))) {
			return
		}
	}
	claimed := false
	if c.claimer != nil && c.startCooldown > 0 {
		ok, err := c.claimer.ClaimLiveStart(fp, ep.LiveStartToken, c.startCooldown)
		if err != nil {
			return
		}
		if !ok {
			next := liveDispatchState{
				working:     agg.working,
				blocked:     agg.blocked,
				error:       agg.error,
				done:        agg.done,
				active:      true,
				startSent:   true,
				startToken:  ep.LiveStartToken,
				startSentAt: c.now(),
			}
			if deadUpdate {
				next.updateToken = ep.LiveUpdateToken
				next.ended = true
			}
			c.setState(roomID, fp, next)
			return
		}
		claimed = true
	}
	if c.sender.EnqueueLive(
		liveEndpoint(ep, "ios", ep.LiveStartToken, TokenKindLiveStart, roomID),
		agg.summary(LiveEventStart, true),
	) {
		c.stopEndTimer(roomID, fp)
		c.setState(roomID, fp, liveDispatchState{
			working:     agg.working,
			blocked:     agg.blocked,
			error:       agg.error,
			done:        agg.done,
			active:      true,
			startSent:   true,
			startToken:  ep.LiveStartToken,
			startSentAt: c.now(),
			updateToken: ep.LiveUpdateToken,
			ended:       deadUpdate,
		})
	} else if claimed {
		c.releaseStartClaim(fp)
	}
}

func (c *LiveCoordinator) flushIOSIdle(
	roomID, fp string,
	ep store.PushEndpoint,
	agg liveCounts,
	prev liveDispatchState,
	hasPrev, reportedCounts bool,
) {
	deadUpdate := isDeadUpdateToken(prev, hasPrev, ep.LiveUpdateToken)
	if ep.LiveUpdateToken == "" || deadUpdate {
		c.clearIOSIdleWithoutUpdateToken(roomID, fp, ep, prev, hasPrev, deadUpdate)
		return
	}
	if hasPrev && prev.lingering && prev.updateToken == ep.LiveUpdateToken {
		return
	}
	if hasPrev && prev.active && c.endLinger > 0 {
		if c.sender.EnqueueLive(
			liveEndpoint(ep, "ios", ep.LiveUpdateToken, TokenKindLiveUpdate, roomID),
			LiveSummary{
				Event:        LiveEventUpdate,
				Done:         agg.done,
				HighPriority: true,
				StaleAfter:   c.endLinger,
			},
		) {
			gen := c.nextLingerGen()
			c.setState(roomID, fp, liveDispatchState{
				done:        agg.done,
				active:      false,
				lingering:   true,
				lingerGen:   gen,
				updateToken: ep.LiveUpdateToken,
			})
			c.startEndTimer(roomID, fp, ep.LiveUpdateToken, gen)
		}
		return
	}
	if (hasPrev && prev.active) ||
		(reportedCounts && (!hasPrev || ep.LiveUpdateToken != prev.updateToken)) {
		// Avoid firing LiveEventEnd to a brand-new subscriber before
		// online nodes have responded to TypeKeys{LiveCounts: true}
		// with their first non-nil Counts snapshot.
		c.stopEndTimer(roomID, fp)
		if c.sender.EnqueueLive(
			liveEndpoint(ep, "ios", ep.LiveUpdateToken, TokenKindLiveUpdate, roomID),
			LiveSummary{
				Event:        LiveEventEnd,
				Done:         1,
				HighPriority: true,
			},
		) {
			c.clearUpdateTokenAndReleaseClaim(fp, ep.LiveUpdateToken)
			c.setState(roomID, fp, liveDispatchState{
				active:      false,
				lingering:   false,
				updateToken: ep.LiveUpdateToken,
				ended:       true,
			})
		}
	}
}

func (c *LiveCoordinator) clearIOSIdleWithoutUpdateToken(
	roomID, fp string,
	ep store.PushEndpoint,
	prev liveDispatchState,
	hasPrev, deadUpdate bool,
) {
	c.stopEndTimer(roomID, fp)
	if hasPrev && prev.startSent && c.claimer == nil && c.startCooldown > 0 {
		next := liveDispatchState{
			active:      false,
			startSent:   true,
			startToken:  prev.startToken,
			startSentAt: prev.startSentAt,
		}
		if deadUpdate {
			next.updateToken = ep.LiveUpdateToken
			next.ended = true
		}
		c.setState(roomID, fp, next)
	} else if hasPrev && (prev.active || prev.startSent || prev.lingering) {
		next := liveDispatchState{active: false}
		if deadUpdate {
			next.updateToken = ep.LiveUpdateToken
			next.ended = true
		}
		c.setState(roomID, fp, next)
	}
}

func (c *LiveCoordinator) flushAndroid(
	roomID, fp string,
	ep store.PushEndpoint,
	agg liveCounts,
	prev liveDispatchState,
	prevActive, nowActive, highPriority bool,
) {
	if ep.Token == "" {
		return
	}
	if nowActive {
		if prevActive && prev.updateToken == ep.Token && agg.matches(prev) {
			return
		}
		if c.sender.EnqueueLive(
			liveEndpoint(ep, "android", ep.Token, TokenKindDevice, roomID),
			agg.summary(LiveEventUpdate, highPriority),
		) {
			c.setState(roomID, fp, liveDispatchState{
				working:     agg.working,
				blocked:     agg.blocked,
				error:       agg.error,
				done:        agg.done,
				active:      true,
				updateToken: ep.Token,
			})
		}
		return
	}
	if prevActive {
		if c.sender.EnqueueLive(
			liveEndpoint(ep, "android", ep.Token, TokenKindDevice, roomID),
			LiveSummary{
				Event:        LiveEventEnd,
				Done:         1,
				HighPriority: true,
			},
		) {
			c.setState(roomID, fp, liveDispatchState{
				active:      false,
				updateToken: ep.Token,
			})
		}
	}
}
