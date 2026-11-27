package server

import (
	"log"
	"sync"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// callerSession is one live `ssh -J` (or -L) channel this edge granted: the
// caller's member key, the node it reaches, and how to end it.
type callerSession struct {
	caller, node string // member keys
	fingerprint  string // the caller's, for the log
	close        func() // closes the caller's channel and the node stream
}

// callerSessions is the registry of the live caller sessions this edge
// granted, by room and caller key. The edge that granted a session enforces
// its revocation (PLAN-M11 M11-D30): on every change to a room it re-runs the
// predicate that admitted each session there, and closes the sessions whose
// answer changed. The relayed bytes are the end-to-end encrypted inner
// session, so closing the channel is all it can do: the caller sees its
// connection closed by the remote host.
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

// recheck re-runs the admitting predicate for every session granted in
// roomID ("" = every room) and closes those it no longer admits: the caller
// revoked, downgraded or moved, the node revoked or no longer reachable to
// it, or the room closed. A store it cannot read closes nothing: an outage
// is no answer about the caller (M11-D29).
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
	for caller, sessions := range byCaller {
		r, mem, ok, err := c.st.Lookup(caller)
		if err != nil {
			log.Printf("ssh -J: re-check caller %s: %v: keeping its sessions", sessions[0].fingerprint, err)
			continue
		}
		for _, s := range sessions {
			if !admits(r, mem, ok, rooms[s], s.node) {
				log.Printf("ssh -J: revoked caller %s in room %s: closing session", s.fingerprint, rooms[s])
				s.close()
			}
		}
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
