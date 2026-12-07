package mesh

import (
	"sync"
	"time"

	"tunn.sh/internal/push"
	"tunn.sh/internal/store"
)

const defaultLiveDebounce = 2500 * time.Millisecond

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

func (m *Mesh) liveDebounce() time.Duration {
	if m.LiveDebounce > 0 {
		return m.LiveDebounce
	}
	return defaultLiveDebounce
}

// Close stops all pending room-level live-summary debounce timers so shutdown
// and tests never leak timers or goroutines. It is safe to call more than once.
func (m *Mesh) Close() {
	if m == nil {
		return
	}
	m.liveMu.Lock()
	m.liveClosed = true
	for id, t := range m.liveTimers {
		t.Stop()
		delete(m.liveTimers, id)
	}
	clear(m.liveState)
	m.liveMu.Unlock()
}

// ScheduleLive coalesces room-level Live Activity / Live Status summary
// dispatches for roomID over Mesh.LiveDebounce (default 2.5s).
func (m *Mesh) ScheduleLive(roomID string) {
	if m == nil || m.Push == nil || roomID == "" {
		return
	}
	if _, ok := m.Store.(store.PushRegistry); !ok {
		return
	}
	delay := m.liveDebounce()

	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if m.liveClosed {
		return
	}
	if m.liveTimers == nil {
		m.liveTimers = map[string]*time.Timer{}
	}
	if t, ok := m.liveTimers[roomID]; ok {
		t.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(delay, func() {
		m.liveMu.Lock()
		if m.liveTimers[roomID] == timer {
			delete(m.liveTimers, roomID)
		}
		closed := m.liveClosed
		m.liveMu.Unlock()
		if closed {
			return
		}
		m.flushLive(roomID)
	})
	m.liveTimers[roomID] = timer
}

// SyncLive cancels any pending debounce timer for roomID and immediately
// evaluates and dispatches Live Activity / Live Status summaries for roomID.
func (m *Mesh) SyncLive(roomID string) {
	if m == nil || m.Push == nil || roomID == "" {
		return
	}
	m.liveMu.Lock()
	closed := m.liveClosed
	if t, ok := m.liveTimers[roomID]; ok {
		t.Stop()
		delete(m.liveTimers, roomID)
	}
	m.liveMu.Unlock()
	if closed {
		return
	}
	m.flushLive(roomID)
}

// ClearLiveSubscriber forgets cached live-dispatch state for one app
// fingerprint in roomID (e.g. after `push live --enabled=false` or
// `push unregister`) locally and notifies peer edges over Redis to clear their
// cached state and re-sync TypeKeys{LiveCounts}.
func (m *Mesh) ClearLiveSubscriber(roomID, fp string) {
	m.clearLocalLiveSubscriber(roomID, fp)
	if m != nil && roomID != "" {
		m.events.liveChanged(roomID, fp)
	}
}

func (m *Mesh) clearLocalLiveSubscriber(roomID, fp string) {
	if m == nil || roomID == "" || fp == "" {
		return
	}
	m.liveMu.Lock()
	if byFP, ok := m.liveState[roomID]; ok {
		delete(byFP, fp)
		if len(byFP) == 0 {
			delete(m.liveState, roomID)
		}
	}
	m.liveMu.Unlock()
}

func (m *Mesh) dropLiveRoom(roomID string) {
	if m == nil || roomID == "" {
		return
	}
	m.liveMu.Lock()
	if t, ok := m.liveTimers[roomID]; ok {
		t.Stop()
		delete(m.liveTimers, roomID)
	}
	delete(m.liveState, roomID)
	delete(m.liveRoomMu, roomID)
	m.liveMu.Unlock()
}

func (m *Mesh) roomLiveMutex(roomID string) *sync.Mutex {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if m.liveClosed {
		return nil
	}
	if m.liveRoomMu == nil {
		m.liveRoomMu = map[string]*sync.Mutex{}
	}
	rmu, ok := m.liveRoomMu[roomID]
	if !ok {
		rmu = &sync.Mutex{}
		m.liveRoomMu[roomID] = rmu
	}
	return rmu
}

func (m *Mesh) getLiveState(roomID, fp string) (liveDispatchState, bool) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	byFP := m.liveState[roomID]
	if byFP == nil {
		return liveDispatchState{}, false
	}
	st, ok := byFP[fp]
	return st, ok
}

func (m *Mesh) setLiveState(roomID, fp string, st liveDispatchState) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	if m.liveClosed {
		return
	}
	if m.liveState == nil {
		m.liveState = map[string]map[string]liveDispatchState{}
	}
	byFP := m.liveState[roomID]
	if byFP == nil {
		byFP = map[string]liveDispatchState{}
		m.liveState[roomID] = byFP
	}
	byFP[fp] = st
}

func (m *Mesh) pruneLiveRoomFPs(roomID string, keep map[string]bool) {
	m.liveMu.Lock()
	defer m.liveMu.Unlock()
	byFP := m.liveState[roomID]
	if byFP == nil {
		return
	}
	for fp := range byFP {
		if !keep[fp] {
			delete(byFP, fp)
		}
	}
	if len(byFP) == 0 {
		delete(m.liveState, roomID)
	}
}

func (m *Mesh) flushLive(roomID string) {
	if m == nil || m.Push == nil || roomID == "" {
		return
	}
	reg, ok := m.Store.(store.PushRegistry)
	if !ok {
		return
	}
	rmu := m.roomLiveMutex(roomID)
	if rmu == nil {
		return
	}
	rmu.Lock()
	defer rmu.Unlock()

	m.liveMu.Lock()
	closed := m.liveClosed
	m.liveMu.Unlock()
	if closed {
		return
	}

	room, ok, err := m.Store.Room(roomID)
	if err != nil {
		return
	}
	if !ok {
		m.dropLiveRoom(roomID)
		return
	}

	// Collect online node keys for roomID (held locally + held on peer edges).
	seenNodes := map[string]bool{}
	var nodeKeys []string
	for _, n := range m.nodes.inRoom(roomID) {
		if _, isMember := room.MemberByKey(n.Key); !isMember {
			continue
		}
		if !seenNodes[n.Key] {
			seenNodes[n.Key] = true
			nodeKeys = append(nodeKeys, n.Key)
		}
	}
	for _, n := range m.nodes.elsewhere(roomID) {
		if _, isMember := room.MemberByKey(n.Key); !isMember {
			continue
		}
		if !seenNodes[n.Key] {
			seenNodes[n.Key] = true
			nodeKeys = append(nodeKeys, n.Key)
		}
	}

	var agg liveCounts
	reportedCounts := false
	if len(nodeKeys) > 0 {
		countsByNode := m.nodes.agentCounts(nodeKeys)
		reportedCounts = len(countsByNode) > 0
		for _, c := range countsByNode {
			agg.working += int(c.Working)
			agg.blocked += int(c.Blocked)
			agg.error += int(c.Error)
			agg.done += int(c.Done)
		}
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
		ep, found, err := reg.GetPushEndpoint(fp)
		if err != nil {
			keepFPs[fp] = true
			continue
		}
		if !found || !ep.LiveEnabled {
			m.clearLocalLiveSubscriber(roomID, fp)
			continue
		}
		keepFPs[fp] = true

		prev, hasPrev := m.getLiveState(roomID, fp)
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
					if m.Push.EnqueueLive(push.Endpoint{
						FP:        ep.FP,
						Platform:  "ios",
						Env:       ep.Env,
						Token:     ep.LiveUpdateToken,
						TokenKind: push.TokenKindLiveUpdate,
						Room:      roomID,
					}, push.LiveSummary{
						Event:        push.LiveEventUpdate,
						Working:      agg.working,
						Blocked:      agg.blocked,
						Error:        agg.error,
						Done:         agg.done,
						HighPriority: highPriority,
					}) {
						m.setLiveState(roomID, fp, liveDispatchState{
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
					if m.Push.EnqueueLive(push.Endpoint{
						FP:        ep.FP,
						Platform:  "ios",
						Env:       ep.Env,
						Token:     ep.LiveStartToken,
						TokenKind: push.TokenKindLiveStart,
						Room:      roomID,
					}, push.LiveSummary{
						Event:        push.LiveEventStart,
						Working:      agg.working,
						Blocked:      agg.blocked,
						Error:        agg.error,
						Done:         agg.done,
						HighPriority: true,
					}) {
						m.setLiveState(roomID, fp, liveDispatchState{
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
					if m.Push.EnqueueLive(push.Endpoint{
						FP:        ep.FP,
						Platform:  "ios",
						Env:       ep.Env,
						Token:     ep.LiveUpdateToken,
						TokenKind: push.TokenKindLiveUpdate,
						Room:      roomID,
					}, push.LiveSummary{
						Event:        push.LiveEventEnd,
						Done:         1,
						HighPriority: true,
					}) {
						m.setLiveState(roomID, fp, liveDispatchState{
							active:      false,
							updateToken: ep.LiveUpdateToken,
							ended:       true,
						})
					}
				} else if hasPrev && (prev.active || prev.startSent) {
					m.setLiveState(roomID, fp, liveDispatchState{active: false})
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
				if m.Push.EnqueueLive(push.Endpoint{
					FP:        ep.FP,
					Platform:  "android",
					Env:       ep.Env,
					Token:     ep.Token,
					TokenKind: push.TokenKindDevice,
					Room:      roomID,
				}, push.LiveSummary{
					Event:        push.LiveEventUpdate,
					Working:      agg.working,
					Blocked:      agg.blocked,
					Error:        agg.error,
					Done:         agg.done,
					HighPriority: highPriority,
				}) {
					m.setLiveState(roomID, fp, liveDispatchState{
						working:     agg.working,
						blocked:     agg.blocked,
						error:       agg.error,
						active:      true,
						updateToken: ep.Token,
					})
				}
			} else if prevActive {
				if m.Push.EnqueueLive(push.Endpoint{
					FP:        ep.FP,
					Platform:  "android",
					Env:       ep.Env,
					Token:     ep.Token,
					TokenKind: push.TokenKindDevice,
					Room:      roomID,
				}, push.LiveSummary{
					Event:        push.LiveEventEnd,
					Done:         1,
					HighPriority: true,
				}) {
					m.setLiveState(roomID, fp, liveDispatchState{
						active:      false,
						updateToken: ep.Token,
					})
				}
			}
		}
	}

	m.pruneLiveRoomFPs(roomID, keepFPs)
}
