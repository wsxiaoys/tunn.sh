package push

import (
	"sync"
	"time"

	"tunn.sh/internal/store"
)

// DefaultLiveDebounce bounds how long room-level Live Activity / Live Status
// count updates coalesce before dispatching when LiveOptions.Debounce is zero.
const DefaultLiveDebounce = 2500 * time.Millisecond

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
	active      bool
	startSent   bool
	startToken  string
	updateToken string
	ended       bool
}

// LiveCoordinator owns per-room debounce timers, per-subscriber state, and
// platform-specific (iOS ActivityKit vs Android FCM) Live Activity / Live
// Status summary dispatch. A nil *LiveCoordinator is a no-op.
type LiveCoordinator struct {
	store    store.Store
	reg      store.PushRegistry
	sender   *Sender
	counts   RoomCountsFunc
	debounce time.Duration

	mu     sync.Mutex
	closed bool
	timers map[string]*time.Timer
	state  map[string]map[string]liveDispatchState
	roomMu map[string]*sync.Mutex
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
	debounce := opts.Debounce
	if debounce <= 0 {
		debounce = DefaultLiveDebounce
	}
	return &LiveCoordinator{
		store:    st,
		reg:      reg,
		sender:   sender,
		counts:   countsFn,
		debounce: debounce,
		timers:   map[string]*time.Timer{},
		state:    map[string]map[string]liveDispatchState{},
		roomMu:   map[string]*sync.Mutex{},
	}
}

// Close stops all pending room-level live-summary debounce timers so shutdown
// and tests never leak timers or goroutines. It is safe to call more than once
// or on a nil receiver.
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
	clear(c.state)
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
	if byFP, ok := c.state[roomID]; ok {
		delete(byFP, fp)
		if len(byFP) == 0 {
			delete(c.state, roomID)
		}
	}
	c.mu.Unlock()
}

// DropRoom stops any pending debounce timer and forgets all cached live state
// for roomID (e.g. when a room is closed).
func (c *LiveCoordinator) DropRoom(roomID string) {
	if c == nil || roomID == "" {
		return
	}
	c.mu.Lock()
	if t, ok := c.timers[roomID]; ok {
		t.Stop()
		delete(c.timers, roomID)
	}
	delete(c.state, roomID)
	delete(c.roomMu, roomID)
	c.mu.Unlock()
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
				usableUpdate := ep.LiveUpdateToken != "" && !(hasPrev && prev.ended && prev.updateToken == ep.LiveUpdateToken)
				if usableUpdate {
					newUpdateToken := !hasPrev || prev.updateToken != ep.LiveUpdateToken
					if !newUpdateToken && prevActive &&
						agg.working == prev.working && agg.blocked == prev.blocked && agg.error == prev.error {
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
						c.setState(roomID, fp, liveDispatchState{
							working:     agg.working,
							blocked:     agg.blocked,
							error:       agg.error,
							active:      true,
							updateToken: ep.LiveUpdateToken,
						})
					}
				} else if ep.LiveStartToken != "" {
					if hasPrev && prev.startSent && prev.startToken == ep.LiveStartToken {
						continue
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
						c.setState(roomID, fp, liveDispatchState{
							working:     agg.working,
							blocked:     agg.blocked,
							error:       agg.error,
							active:      true,
							startSent:   true,
							startToken:  ep.LiveStartToken,
							updateToken: ep.LiveUpdateToken,
						})
					}
				}
			} else {
				if ep.LiveUpdateToken != "" {
					// Avoid firing LiveEventEnd to a brand-new subscriber before
					// online nodes have responded to TypeKeys{LiveCounts: true}
					// with their first non-nil Counts snapshot.
					shouldEnd := (hasPrev && prev.active) ||
						(reportedCounts && (!hasPrev || ep.LiveUpdateToken != prev.updateToken))
					if !shouldEnd {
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
						Event:        LiveEventEnd,
						Done:         1,
						HighPriority: true,
					}) {
						if cur, found, err := c.reg.GetPushEndpoint(fp); err == nil && found && cur.LiveUpdateToken == ep.LiveUpdateToken {
							cur.LiveUpdateToken = ""
							cur.UpdatedAt = time.Now().UTC()
							_ = c.reg.PutPushEndpoint(cur)
						}
						c.setState(roomID, fp, liveDispatchState{
							active:      false,
							updateToken: ep.LiveUpdateToken,
							ended:       true,
						})
					}
				} else if hasPrev && (prev.active || prev.startSent) {
					c.setState(roomID, fp, liveDispatchState{active: false})
				}
			}

		case "android":
			if ep.Token == "" {
				continue
			}
			if nowActive {
				if prevActive && prev.updateToken == ep.Token &&
					agg.working == prev.working && agg.blocked == prev.blocked && agg.error == prev.error {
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
