package push

import (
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

// RoomCountsFunc returns the aggregated opt-in desensitized agent counts across
// all online member nodes of roomID (using int fields so rooms with 8+ nodes
// never wrap uint8), along with whether at least one online node has reported
// a non-nil Counts snapshot.
type RoomCountsFunc func(roomID string) (counts LiveSummary, reported bool)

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

// LiveCoordinator owns per-room debounce timers, per-subscriber state, and
// platform-specific (iOS ActivityKit vs Android FCM) Live Activity / Live
// Status summary dispatch. A nil *LiveCoordinator is a no-op.
type LiveCoordinator struct {
	store         store.Store
	reg           store.PushRegistry
	claimer       store.LiveStartClaimer
	sender        *Sender
	counts        RoomCountsFunc
	debounce      time.Duration
	endLinger     time.Duration
	startCooldown time.Duration
	now           func() time.Time

	mu        sync.Mutex
	closed    bool
	lingerGen uint64
	timers    map[string]*time.Timer
	endTimers map[string]*time.Timer
	state     map[string]map[string]liveDispatchState
	watchers  map[string]map[string]int
	roomMu    map[string]*sync.Mutex
}

// NewLiveCoordinator constructs a LiveCoordinator backed by st, sender, and
// countsFn. If st, sender, or countsFn is nil, or st does not implement
// store.PushRegistry, it returns nil so callers can treat a nil
// *LiveCoordinator as disabled.
func NewLiveCoordinator(st store.Store, sender *Sender, countsFn RoomCountsFunc, opts LiveOptions) *LiveCoordinator {
	if st == nil || sender == nil || countsFn == nil {
		return nil
	}
	reg, ok := st.(store.PushRegistry)
	if !ok {
		return nil
	}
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
		watchers:      map[string]map[string]int{},
		roomMu:        map[string]*sync.Mutex{},
	}
}

// Close stops all pending room-level live-summary debounce and linger timers so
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
	clear(c.watchers)
	c.mu.Unlock()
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
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return
		}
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
	closed := c.closed
	if t, ok := c.timers[roomID]; ok {
		t.Stop()
		delete(c.timers, roomID)
	}
	c.mu.Unlock()
	if closed {
		return
	}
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
// live state for roomID (e.g. when a room is closed).
func (c *LiveCoordinator) DropRoom(roomID string) {
	if c == nil || roomID == "" {
		return
	}
	c.mu.Lock()
	if t, ok := c.timers[roomID]; ok {
		t.Stop()
		delete(c.timers, roomID)
	}
	c.stopRoomEndTimersLocked(roomID)
	delete(c.state, roomID)
	delete(c.watchers, roomID)
	delete(c.roomMu, roomID)
	c.mu.Unlock()
}

// WatchApp marks app fingerprint fp as having an active foreground
// `info --json --watch` stream in roomID. While at least one watcher is
// active, flush suppresses APNs push-to-start (LiveEventStart) for fp so
// local ActivityKit creation wins without racing the relay; LiveEventUpdate
// continues normally when a LiveUpdateToken is present. The returned unwatch
// function is idempotent and schedules a room sync when the last watcher for
// (roomID, fp) disconnects.
func (c *LiveCoordinator) WatchApp(roomID, fp string) func() {
	if c == nil || roomID == "" || fp == "" {
		return func() {}
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return func() {}
	}
	byFP := c.watchers[roomID]
	if byFP == nil {
		byFP = map[string]int{}
		c.watchers[roomID] = byFP
	}
	byFP[fp]++
	c.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			c.mu.Lock()
			schedule := false
			if byFP := c.watchers[roomID]; byFP != nil {
				if n := byFP[fp]; n > 1 {
					byFP[fp] = n - 1
				} else if n == 1 {
					delete(byFP, fp)
					if len(byFP) == 0 {
						delete(c.watchers, roomID)
					}
					schedule = !c.closed
				}
			}
			c.mu.Unlock()
			if schedule {
				c.Schedule(roomID)
			}
		})
	}
}

func (c *LiveCoordinator) isForegroundWatcher(roomID, fp string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.watchers[roomID][fp] > 0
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
		closed := c.closed
		c.mu.Unlock()
		if closed {
			return
		}
		c.finishLinger(roomID, fp, expectedToken, gen)
	})
	c.endTimers[key] = timer
}

func (c *LiveCoordinator) releaseStartClaim(fp string) {
	if c.claimer != nil {
		_ = c.claimer.ReleaseLiveStart(fp)
	}
}

func (c *LiveCoordinator) clearUpdateTokenAndReleaseClaim(fp, expectedToken string) {
	if cur, found, err := c.reg.GetPushEndpoint(fp); err == nil && found && cur.LiveUpdateToken == expectedToken {
		cur.LiveUpdateToken = ""
		cur.UpdatedAt = c.now().UTC()
		_ = c.reg.PutPushEndpoint(cur)
	}
	c.releaseStartClaim(fp)
}

func (c *LiveCoordinator) finishLinger(roomID, fp, expectedToken string, gen uint64) {
	if c == nil || roomID == "" || fp == "" || expectedToken == "" {
		return
	}
	rmu := c.roomMutex(roomID)
	if rmu == nil {
		return
	}
	rmu.Lock()
	defer rmu.Unlock()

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

	rawCounts, _ := c.counts(roomID)
	if rawCounts.Working+rawCounts.Blocked+rawCounts.Error > 0 {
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

	if c.sender.EnqueueLive(Endpoint{
		FP:        ep.FP,
		Platform:  "ios",
		Env:       ep.Env,
		Token:     expectedToken,
		TokenKind: TokenKindLiveUpdate,
		Room:      roomID,
	}, LiveSummary{
		Event:        LiveEventEnd,
		Done:         st.done,
		HighPriority: true,
	}) {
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

func (c *LiveCoordinator) roomMutex(roomID string) *sync.Mutex {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	rmu, ok := c.roomMu[roomID]
	if !ok {
		rmu = &sync.Mutex{}
		c.roomMu[roomID] = rmu
	}
	return rmu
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
	rmu := c.roomMutex(roomID)
	if rmu == nil {
		return
	}
	rmu.Lock()
	defer rmu.Unlock()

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
		c.DropRoom(roomID)
		return
	}

	rawCounts, reportedCounts := c.counts(roomID)
	agg := liveCounts{
		working: rawCounts.Working,
		blocked: rawCounts.Blocked,
		error:   rawCounts.Error,
		done:    rawCounts.Done,
	}

	nowActive := agg.active() > 0
	keepFPs := map[string]bool{}

	for _, mem := range room.Members {
		if mem.Kind != store.KindApp {
			continue
		}
		fp := mem.Fingerprint()
		if fp == "" {
			continue
		}
		ep, found, err := c.reg.GetPushEndpoint(fp)
		if err != nil {
			keepFPs[fp] = true
			continue
		}
		if !found || !ep.LiveEnabled {
			c.ClearSubscriber(roomID, fp)
			continue
		}
		keepFPs[fp] = true

		prev, hasPrev := c.getState(roomID, fp)
		prevActive := hasPrev && prev.active
		highPriority := (agg.blocked > prev.blocked) || (agg.error > prev.error) || (nowActive && !prevActive)

		platform := ep.Platform
		if platform == "" {
			platform = "ios"
		}

		switch platform {
		case "ios":
			if nowActive {
				deadUpdate := hasPrev && prev.ended && ep.LiveUpdateToken != "" && prev.updateToken == ep.LiveUpdateToken
				usableUpdate := ep.LiveUpdateToken != "" && !deadUpdate
				if usableUpdate {
					newUpdateToken := !hasPrev || prev.updateToken != ep.LiveUpdateToken
					if !newUpdateToken && prevActive &&
						agg.working == prev.working && agg.blocked == prev.blocked && agg.error == prev.error && agg.done == prev.done {
						continue
					}
					if c.sender.EnqueueLive(Endpoint{
						FP:        ep.FP,
						Platform:  "ios",
						Env:       ep.Env,
						Token:     ep.LiveUpdateToken,
						TokenKind: TokenKindLiveUpdate,
						Room:      roomID,
					}, LiveSummary{
						Event:        LiveEventUpdate,
						Working:      agg.working,
						Blocked:      agg.blocked,
						Error:        agg.error,
						Done:         agg.done,
						HighPriority: highPriority,
					}) {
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
				} else if ep.LiveStartToken != "" {
					if c.isForegroundWatcher(roomID, fp) {
						continue
					}
					if hasPrev && prev.startSent && prev.startToken == ep.LiveStartToken {
						if prev.active {
							continue
						}
						if c.claimer == nil && c.startCooldown > 0 &&
							(prev.startSentAt.IsZero() || c.now().Before(prev.startSentAt.Add(c.startCooldown))) {
							continue
						}
					}
					claimed := false
					if c.claimer != nil && c.startCooldown > 0 {
						ok, err := c.claimer.ClaimLiveStart(fp, ep.LiveStartToken, c.startCooldown)
						if err != nil {
							continue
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
							continue
						}
						claimed = true
					}
					if c.sender.EnqueueLive(Endpoint{
						FP:        ep.FP,
						Platform:  "ios",
						Env:       ep.Env,
						Token:     ep.LiveStartToken,
						TokenKind: TokenKindLiveStart,
						Room:      roomID,
					}, LiveSummary{
						Event:        LiveEventStart,
						Working:      agg.working,
						Blocked:      agg.blocked,
						Error:        agg.error,
						Done:         agg.done,
						HighPriority: true,
					}) {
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
			} else {
				deadUpdate := hasPrev && prev.ended && ep.LiveUpdateToken != "" && prev.updateToken == ep.LiveUpdateToken
				if ep.LiveUpdateToken != "" && !deadUpdate {
					if hasPrev && prev.lingering && prev.updateToken == ep.LiveUpdateToken {
						continue
					}
					if hasPrev && prev.active && c.endLinger > 0 {
						if c.sender.EnqueueLive(Endpoint{
							FP:        ep.FP,
							Platform:  "ios",
							Env:       ep.Env,
							Token:     ep.LiveUpdateToken,
							TokenKind: TokenKindLiveUpdate,
							Room:      roomID,
						}, LiveSummary{
							Event:        LiveEventUpdate,
							Done:         agg.done,
							HighPriority: true,
							StaleAfter:   c.endLinger,
						}) {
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
					} else if (hasPrev && prev.active) ||
						(reportedCounts && (!hasPrev || ep.LiveUpdateToken != prev.updateToken)) {
						// Avoid firing LiveEventEnd to a brand-new subscriber before
						// online nodes have responded to TypeKeys{LiveCounts: true}
						// with their first non-nil Counts snapshot.
						c.stopEndTimer(roomID, fp)
						if c.sender.EnqueueLive(Endpoint{
							FP:        ep.FP,
							Platform:  "ios",
							Env:       ep.Env,
							Token:     ep.LiveUpdateToken,
							TokenKind: TokenKindLiveUpdate,
							Room:      roomID,
						}, LiveSummary{
							Event:        LiveEventEnd,
							Done:         1,
							HighPriority: true,
						}) {
							c.clearUpdateTokenAndReleaseClaim(fp, ep.LiveUpdateToken)
							c.setState(roomID, fp, liveDispatchState{
								active:      false,
								lingering:   false,
								updateToken: ep.LiveUpdateToken,
								ended:       true,
							})
						}
					}
				} else {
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
			}

		case "android":
			if ep.Token == "" {
				continue
			}
			if nowActive {
				if prevActive && prev.updateToken == ep.Token &&
					agg.working == prev.working && agg.blocked == prev.blocked && agg.error == prev.error && agg.done == prev.done {
					continue
				}
				if c.sender.EnqueueLive(Endpoint{
					FP:        ep.FP,
					Platform:  "android",
					Env:       ep.Env,
					Token:     ep.Token,
					TokenKind: TokenKindDevice,
					Room:      roomID,
				}, LiveSummary{
					Event:        LiveEventUpdate,
					Working:      agg.working,
					Blocked:      agg.blocked,
					Error:        agg.error,
					Done:         agg.done,
					HighPriority: highPriority,
				}) {
					c.setState(roomID, fp, liveDispatchState{
						working:     agg.working,
						blocked:     agg.blocked,
						error:       agg.error,
						done:        agg.done,
						active:      true,
						updateToken: ep.Token,
					})
				}
			} else if prevActive {
				if c.sender.EnqueueLive(Endpoint{
					FP:        ep.FP,
					Platform:  "android",
					Env:       ep.Env,
					Token:     ep.Token,
					TokenKind: TokenKindDevice,
					Room:      roomID,
				}, LiveSummary{
					Event:        LiveEventEnd,
					Done:         1,
					HighPriority: true,
				}) {
					c.setState(roomID, fp, liveDispatchState{
						active:      false,
						updateToken: ep.Token,
					})
				}
			}
		}
	}

	c.pruneRoomFPs(roomID, keepFPs)
}
