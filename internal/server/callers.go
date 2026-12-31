package server

import (
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// callerSweepInterval paces the periodic re-check of every live caller
// session, the bound behind the immediate event path: a session
// granted concurrently with a revocation can miss that revocation's
// notification, and then it is closed by the next sweep. So no session
// outlives its revocation by more than this. It equals the 5 s revocation
// bound the e2e gate holds the event path to; its cost is one revision read
// per distinct live caller per interval, noise next to the grants' own reads.
const callerSweepInterval = 5 * time.Second

// callerSession is one live caller session this edge granted (`ssh -J`,
// `diag`, or room-scoped `signal`): the caller's member key, the target node
// key (empty for room-scoped sessions such as `signal`), and how to end it.
type callerSession struct {
	caller, node string // member keys; node == "" means room-scoped (e.g. signal, tui)
	kind         string // optional log prefix (default "ssh -J")
	deviceOnly   bool   // requires res.IsDevice() (e.g. TUI management sessions)
	fingerprint  string // the caller's, for the log
	close        func() // closes the caller's channel / stream

	ended atomic.Bool // set by the first end; the event path and the sweep may both reach it
}

// end closes the session granted in room, once: a second end (the event path
// and the sweep racing) neither closes nor logs again.
func (s *callerSession) end(room string) {
	if s.log(room) {
		s.close()
	}
}

// log records the revocation, once, and reports whether this call recorded
// it. It is separate from end so a path that did not close the session can
// still record that it was revoked (callerSessions.closed).
func (s *callerSession) log(room string) bool {
	if !s.ended.CompareAndSwap(false, true) {
		return false
	}
	kind := s.kind
	if kind == "" {
		kind = "ssh -J"
	}
	slog.Info(kind+" caller revoked", "fp", s.fingerprint, "room", room)
	return true
}

// callerSessions is the registry of the live caller sessions this edge
// granted, by room and caller key. The edge that granted a session enforces
// its revocation: on every change to a room it re-runs the
// predicate that admitted each session there, and closes the sessions whose
// answer changed. The relayed bytes are the end-to-end encrypted inner
// session, so closing the channel is all it can do: the caller sees its
// connection closed by the remote host.
//
// The re-check runs on every room change this edge learns of, which is
// immediate, and on a sweep every callerSweepInterval, which is the bound:
// a session registered just after a revocation's notification took its
// snapshot, but granted on a read from before that revocation, is closed by
// the next sweep.
type callerSessions struct {
	st store.Store

	active atomic.Int64

	mu    sync.Mutex
	rooms map[string]map[string]map[*callerSession]bool // room → caller key → sessions
}

func newCallerSessions(st store.Store) *callerSessions {
	return &callerSessions{st: st, rooms: map[string]map[string]map[*callerSession]bool{}}
}

// Count returns the current number of active caller sessions.
func (c *callerSessions) Count() int64 {
	return c.active.Load()
}

// add registers s, granted in room; call the returned func when it ends.
func (c *callerSessions) add(room string, s *callerSession) (remove func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.rooms[room] == nil {
		c.rooms[room] = map[string]map[*callerSession]bool{}
	}
	if c.rooms[room][s.caller] == nil {
		c.rooms[room][s.caller] = map[*callerSession]bool{}
	}
	c.rooms[room][s.caller][s] = true
	c.active.Add(1)
	var once sync.Once
	return func() {
		once.Do(func() {
			c.active.Add(-1)
			c.mu.Lock()
			defer c.mu.Unlock()
			delete(c.rooms[room][s.caller], s)
			if len(c.rooms[room][s.caller]) == 0 {
				delete(c.rooms[room], s.caller)
			}
			if len(c.rooms[room]) == 0 {
				delete(c.rooms, room)
			}
		})
	}
}

// sweep re-checks every session every interval until stop is called.
func (c *callerSessions) sweep(interval time.Duration) (stop func()) {
	t := time.NewTicker(interval)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-done:
				return
			case <-t.C:
				c.recheck("")
			}
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { t.Stop(); close(done) }) }
}

// recheck re-runs the admitting predicate for every session granted in
// roomID ("" = every room) and closes those it no longer admits: the caller
// revoked or moved, the node revoked or demoted, or the room closed. A store
// it cannot read closes nothing: an outage is no answer about the caller; it
// is logged once per re-check.
func (c *callerSessions) recheck(roomID string) {
	c.mu.Lock()
	byCaller := map[string][]*callerSession{}
	rooms := map[*callerSession]string{}
	for room, callers := range c.rooms {
		if roomID != "" && room != roomID {
			continue
		}
		for caller, sessions := range callers {
			for s := range sessions {
				byCaller[caller] = append(byCaller[caller], s)
				rooms[s] = room
			}
		}
	}
	c.mu.Unlock()
	var unread error
	kept := 0
	for caller, sessions := range byCaller {
		res, ok, err := c.st.Lookup(caller)
		if err != nil {
			unread = err
			kept += len(sessions)
			continue
		}
		for _, s := range sessions {
			if !admits(res, ok, rooms[s], s.node, s.deviceOnly) {
				s.end(rooms[s])
			}
		}
	}
	if unread != nil {
		slog.Warn("ssh -J re-check failed", "err", unread, "kept", kept)
	}
}

type authoritativeLookuper interface {
	LookupAuthoritative(string) (store.LookupResult, bool, error)
}

// lookupAuthoritative reads key from the underlying authoritative store when
// available, bypassing any edge RAM cache.
func (c *callerSessions) lookupAuthoritative(key string) (store.LookupResult, bool, error) {
	if auth, ok := c.st.(authoritativeLookuper); ok {
		return auth.LookupAuthoritative(key)
	}
	return c.st.Lookup(key)
}

// closed is called when a session's own stream has closed, with the room it
// was granted in. If the session already ended (the re-check, the sweep) this
// is a no-op. Otherwise the session ended without this edge ending it: that
// happens when the node closed it first — the node enforces the caller keys
// too, and its close tears the caller's splice down — so the re-check, which
// sees only the registry, finds nothing to end and would log nothing. Record
// the revocation here if the caller is no longer admitted, so a revoked
// session is never silently lost from the edge's log. The read bypasses the
// edge's RAM cache so it cannot be answered from a pre-revocation cached room
// before room.changed evicts it. A session that ended for any other reason
// (the caller disconnected, the node went away) leaves the caller admitted and
// is not logged.
func (c *callerSessions) closed(room string, s *callerSession) {
	if s.ended.Load() {
		return // the re-check or the sweep recorded it
	}
	res, ok, err := c.lookupAuthoritative(s.caller)
	if err != nil {
		return // an outage is no answer about the caller
	}
	if admits(res, ok, room, s.node, s.deviceOnly) {
		return // not a revocation
	}
	s.log(room)
}

// admits is the predicate a caller session's grant applied, on the caller's
// Lookup: the caller is still a member of room (a paired device included),
// when deviceOnly is true it is still a device of room, and when nodeKey is
// non-empty, Allowed still holds for it on that target node. Room-scoped
// sessions (nodeKey == "", such as `signal` or `tui`) remain admitted for as
// long as the caller key still belongs to room (and remains a device when
// deviceOnly is set).
func admits(res store.LookupResult, ok bool, room, nodeKey string, deviceOnly bool) bool {
	if !ok || res.Room.ID != room {
		return false
	}
	if deviceOnly && !res.IsDevice() {
		return false
	}
	if nodeKey == "" {
		return true
	}
	node, ok := res.Room.NodeByKey(nodeKey)
	return ok && mesh.Allowed(res.Device, res.Node, node)
}
