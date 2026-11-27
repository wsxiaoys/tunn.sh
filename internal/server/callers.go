package server

import (
	"log"
	"sync"
	"sync/atomic"
	"time"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// callerSweepInterval paces the periodic re-check of every live caller
// session, the bound behind the immediate event path (M11-D30): a session
// granted concurrently with a revocation can miss that revocation's
// notification, and then it is closed by the next sweep. So no session
// outlives its revocation by more than this. It equals the 5 s revocation
// bound the e2e gate holds the event path to; its cost is one revision read
// per distinct live caller per interval, noise next to the grants' own reads.
const callerSweepInterval = 5 * time.Second

// callerSession is one live `ssh -J` (or -L) channel this edge granted: the
// caller's member key, the node it reaches, and how to end it.
type callerSession struct {
	caller, node string // member keys
	fingerprint  string // the caller's, for the log
	close        func() // closes the caller's channel and the node stream

	ended atomic.Bool // set by the first end; the event path and the sweep may both reach it
}

// end closes the session granted in room, once: a second end (the event path
// and the sweep racing) neither closes nor logs again.
func (s *callerSession) end(room string) {
	if !s.ended.CompareAndSwap(false, true) {
		return
	}
	log.Printf("ssh -J: revoked caller %s in room %s: closing session", s.fingerprint, room)
	s.close()
}

// callerSessions is the registry of the live caller sessions this edge
// granted, by room and caller key. The edge that granted a session enforces
// its revocation (PLAN-M11 M11-D30): on every change to a room it re-runs the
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

	mu    sync.Mutex
	rooms map[string]map[string]map[*callerSession]bool // room → caller key → sessions
}

func newCallerSessions(st store.Store) *callerSessions {
	return &callerSessions{st: st, rooms: map[string]map[string]map[*callerSession]bool{}}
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
	return func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.rooms[room][s.caller], s)
		if len(c.rooms[room][s.caller]) == 0 {
			delete(c.rooms[room], s.caller)
		}
		if len(c.rooms[room]) == 0 {
			delete(c.rooms, room)
		}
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
// revoked, downgraded or moved, the node revoked or no longer reachable to
// it, or the room closed. A store it cannot read closes nothing: an outage
// is no answer about the caller (M11-D29); it is logged once per re-check.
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
		r, mem, ok, err := c.st.Lookup(caller)
		if err != nil {
			unread = err
			kept += len(sessions)
			continue
		}
		for _, s := range sessions {
			if !admits(r, mem, ok, rooms[s], s.node) {
				s.end(rooms[s])
			}
		}
	}
	if unread != nil {
		log.Printf("ssh -J: re-check: %v: keeping %d session(s)", unread, kept)
	}
}

// admits is the predicate handleDirectTCPIP's grant applied (the device
// refusal, then Mesh.Resolve), on the caller's Lookup: the caller is still a
// non-device member of room, and Allowed still holds for it on the node.
func admits(r store.Room, caller store.Member, ok bool, room, nodeKey string) bool {
	if !ok || r.ID != room || caller.Device {
		return false
	}
	node, ok := r.MemberByKey(nodeKey)
	return ok && node.Node && mesh.Allowed(caller, node)
}
