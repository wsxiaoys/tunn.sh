package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/redis/go-redis/v9"
)

// ── presence view ──────────────────────────────────────────────────────────
//
// An edge shows the nodes other edges hold from its presence map.
// Only nodes this edge could splice to are in it: an edge without
// an inter-edge address keeps none (such a node is offline here), and
// a lease without one is skipped. Entries come and go with node.online /
// node.offline (ordered by epoch) and are rebuilt from the leases on every
// (re)subscribe; a lost subscription or a failed rebuild clears the map, so
// the view fails closed to "offline", like the room cache.
//
// An edge that dies without publishing node.offline leaves its nodes in the
// other edges' views until those nodes reconnect (a newer registration
// replaces the entry), the next resync, or a splice to them is answered
// offline (forget). That phantom is accepted: presence is soft display state
// and every grant re-reads the lease, so a click on it is told
// offline. There is deliberately no heartbeat or TTL on the view; a timer
// rebuilds it from the leases (presenceResyncInterval), so a dead edge's
// nodes stop being shown once their leases expire.

// elsewhere lists the nodes of roomID that other edges hold, as this edge
// last heard of them, unnamed (Online names them from the room).
func (d *redisDirectory) elsewhere(roomID string) []NodeInfo {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []NodeInfo
	for key, l := range d.remoteLeases {
		if _, held := d.held[key]; l.Room == roomID && !held {
			out = append(out, l.info(key, ""))
		}
	}
	return out
}

// shows reports whether the presence view keeps lease l: another edge's,
// with an inter-edge address, on an edge that has one too.
func (d *redisDirectory) shows(l nodeLease) bool {
	return d.edgeAddr != "" && l.EdgeID != d.edgeID && l.EdgeAddr != "" && l.Room != ""
}

// peers lists the nodes of roomID this edge sees: the ones it holds, and the
// ones other edges hold from its presence view. Region is this edge's own for
// a held node (the node is homed here) and the lease's for a remote one, so a
// ranking that prefers the target's region reads it the same way wherever the
// candidate is held.
func (d *redisDirectory) peers(roomID string) []relayPeer {
	d.mu.Lock()
	defer d.mu.Unlock()
	var out []relayPeer
	for _, n := range d.local.inRoom(roomID) {
		out = append(out, relayPeer{
			Key: n.Key, Kinds: n.Kinds, Candidates: n.Candidates(), PublicIP: n.PublicIP,
			HostKey: n.HostKey, Platform: n.Platform, Region: d.region, Since: n.Since,
		})
	}
	for key, l := range d.remoteLeases {
		if l.Room != roomID {
			continue
		}
		if _, held := d.held[key]; held {
			continue // held here after all; already listed above
		}
		out = append(out, relayPeer{
			Key: key, Kinds: l.Kinds, Candidates: l.Candidates, PublicIP: l.PublicIP,
			HostKey: l.HostKey, Platform: l.Platform, Region: l.Region, Since: l.Since,
		})
	}
	return out
}

// nodeOnline records another edge's registration (or refresh) of node key,
// unless the view or this edge already has a strictly newer one (an event
// still in flight when the node reconnected here); it reports whether the
// view changed. The same epoch is a refresh of the registration — a live
// candidates update, which the holding edge republishes — and updates the
// entry in place.
func (d *redisDirectory) nodeOnline(key string, l nodeLease) bool {
	if !d.shows(l) {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.remoteLeases[key]; ok && cur.Epoch > l.Epoch {
		return false
	}
	if h, ok := d.held[key]; ok && h.epoch > l.Epoch {
		return false
	}
	if cur, ok := d.remoteLeases[key]; ok && cur.Epoch == l.Epoch && leasesEqual(cur, l) {
		return false
	}
	d.remoteLeases[key] = l
	if d.resyncActive > 0 {
		if d.resyncOnline == nil {
			d.resyncOnline = map[string]nodeLease{}
		}
		if prev, ok := d.resyncOnline[key]; !ok || l.Epoch >= prev.Epoch {
			d.resyncOnline[key] = l
		}
		if fg, ok := d.resyncForget[key]; ok && l.Epoch > fg {
			delete(d.resyncForget, key)
		}
	}
	return true
}

// leasesEqual reports whether a and b describe the same registration state,
// so a re-delivered refresh does not count as a view change.
func leasesEqual(a, b nodeLease) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return bytes.Equal(x, y)
}

// forget drops node key from the view if its entry is the registration upTo
// or an older one: on node.offline, and when the edge a splice reached
// answered that it does not hold the node. It reports whether the view
// changed.
func (d *redisDirectory) forget(key string, upTo epoch) bool {
	_, changed := d.forgetRoom(key, upTo)
	return changed
}

// recordResyncForgetLocked records a forget or local takeover up to epoch upTo
// while a presence resync is in flight so applyPresence will not install an
// older remote lease. Caller holds d.mu.
func (d *redisDirectory) recordResyncForgetLocked(key string, upTo epoch) {
	if d.resyncActive <= 0 {
		return
	}
	if d.resyncForget == nil {
		d.resyncForget = map[string]epoch{}
	}
	if prev, ok := d.resyncForget[key]; !ok || upTo > prev {
		d.resyncForget[key] = upTo
	}
	if ol, ok := d.resyncOnline[key]; ok && ol.Epoch <= upTo {
		delete(d.resyncOnline, key)
	}
}

// forgetRoom is forget, also returning the room ID of the removed entry (if
// any) so a peer's node.offline without a room field still scopes its wakeup.
func (d *redisDirectory) forgetRoom(key string, upTo epoch) (room string, changed bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.recordResyncForgetLocked(key, upTo)
	if cur, ok := d.remoteLeases[key]; ok && cur.Epoch <= upTo {
		room = cur.Room
		delete(d.remoteLeases, key)
		return room, true
	}
	return "", false
}

// clearPresence empties the view and takes it out of service: from a lost
// subscription until the next resync, the other edges' nodes read offline
// here, and holder falls back to Redis rather than serving a stale entry.
func (d *redisDirectory) clearPresence() {
	d.mu.Lock()
	d.remoteLeases = map[string]nodeLease{}
	d.live = false
	d.clearGen++
	clear(d.resyncOnline)
	clear(d.resyncForget)
	d.mu.Unlock()
}

func (d *redisDirectory) fetchPresenceForResync() (map[string]nodeLease, uint64, error) {
	d.mu.Lock()
	startClearGen := d.clearGen
	d.resyncActive++
	d.mu.Unlock()

	view, err := d.readPresence()
	if err != nil {
		d.endResync()
		return nil, 0, err
	}
	return view, startClearGen, nil
}

// resyncPresence rebuilds the view from the live edge node sets: SCAN
// tunn:edge:*:nodes (skipping 30d :note and 24h :seen keys), pipelined SMEMBERS,
// and chunked MGET of tunn:node:<key>, once per (re)subscribe. A failure clears it.
func (d *redisDirectory) resyncPresence() {
	if d.edgeAddr == "" {
		return
	}
	view, startClearGen, err := d.fetchPresenceForResync()
	if err != nil {
		// The subscribe-time resync fails closed: from a lost subscription
		// until a rebuild succeeds, the other edges' nodes read offline here.
		slog.Warn("mesh redis presence resync failed", "mode", "subscribe", "err", err)
		d.clearPresence()
		return
	}
	n := d.applyPresence(view, true, startClearGen)
	slog.Info("mesh presence synced", "remote_nodes", n)
}

// runPresenceResync refreshes the presence view from the live leases every
// resyncInterval until ctx is done, so an edge that crashed without
// publishing node.offline stops being shown as online on its siblings once
// its leases expire. Presence is soft display state, so a failed read keeps
// the current view (logged, retried on the next tick) rather than clearing
// it as the subscribe-time resync does.
func (d *redisDirectory) runPresenceResync(ctx context.Context) {
	t := time.NewTicker(d.resyncInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			d.periodicResyncPresence()
		}
	}
}

// periodicResyncPresence is the timer's resync: rebuild the view from the
// leases, keeping the current view when Redis cannot be read.
func (d *redisDirectory) periodicResyncPresence() {
	if d.edgeAddr == "" {
		return
	}
	view, startClearGen, err := d.fetchPresenceForResync()
	if err != nil {
		slog.Warn("mesh redis presence resync failed", "mode", "periodic", "err", err)
		return
	}
	d.applyPresence(view, false, startClearGen)
}

func (d *redisDirectory) finishResyncLocked() {
	d.resyncActive--
	if d.resyncActive <= 0 {
		d.resyncActive = 0
		clear(d.resyncOnline)
		clear(d.resyncForget)
	}
}

func (d *redisDirectory) endResync() {
	d.mu.Lock()
	d.finishResyncLocked()
	d.mu.Unlock()
}

// applyPresence replaces the view with view, merging any node.online / forget
// events observed while readPresence was in flight. live marks the view usable
// for holder's RAM shortcut — a subscribe-time resync sets it unless
// clearPresence ran meanwhile; a periodic rebuild leaves live unchanged.
func (d *redisDirectory) applyPresence(view map[string]nodeLease, live bool, startClearGen uint64) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	defer d.finishResyncLocked()
	if d.clearGen != startClearGen {
		return 0
	}
	for k, upTo := range d.resyncForget {
		if cur, ok := view[k]; ok && cur.Epoch <= upTo {
			delete(view, k)
		}
	}
	for k, h := range d.held {
		if cur, ok := view[k]; ok && cur.Epoch <= h.epoch {
			delete(view, k)
		}
	}
	for k, l := range d.resyncOnline {
		if !d.shows(l) {
			continue
		}
		if cur, ok := view[k]; !ok || l.Epoch >= cur.Epoch {
			if h, held := d.held[k]; !held || l.Epoch >= h.epoch {
				view[k] = l
			}
		}
	}
	d.remoteLeases = view
	if live {
		d.live = true
	}
	return len(view)
}

// presenceScanCount is the SCAN batch hint of resyncPresence.
const (
	presenceScanCount = 1000
	presenceMGetChunk = 500
)

func (d *redisDirectory) readPresence() (map[string]nodeLease, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	selfEdgeNodesKey := redisEdgeNodesKey(d.edgeID)
	seenEdgeSets := map[string]struct{}{}
	var edgeSetKeys []string
	for cursor := uint64(0); ; {
		batch, next, err := d.c.Scan(ctx, cursor, redisEdgePrefix+"*:nodes", presenceScanCount).Result()
		if err != nil {
			return nil, err
		}
		for _, k := range batch {
			if k == selfEdgeNodesKey {
				continue
			}
			if _, dup := seenEdgeSets[k]; dup {
				continue
			}
			seenEdgeSets[k] = struct{}{}
			edgeSetKeys = append(edgeSetKeys, k)
		}
		if cursor = next; cursor == 0 {
			break
		}
	}
	view := map[string]nodeLease{}
	if len(edgeSetKeys) == 0 {
		return view, nil
	}

	cmds := make([]*redis.StringSliceCmd, len(edgeSetKeys))
	if _, err := d.c.Pipelined(ctx, func(p redis.Pipeliner) error {
		for i, k := range edgeSetKeys {
			cmds[i] = p.SMembers(ctx, k)
		}
		return nil
	}); err != nil {
		return nil, err
	}

	seenNodes := map[string]struct{}{}
	var nodeKeys []string
	for _, cmd := range cmds {
		members, err := cmd.Result()
		if err != nil {
			return nil, err
		}
		for _, nk := range members {
			if _, dup := seenNodes[nk]; dup {
				continue
			}
			seenNodes[nk] = struct{}{}
			nodeKeys = append(nodeKeys, nk)
		}
	}
	if len(nodeKeys) == 0 {
		return view, nil
	}

	for start := 0; start < len(nodeKeys); start += presenceMGetChunk {
		end := min(start+presenceMGetChunk, len(nodeKeys))
		chunk := nodeKeys[start:end]
		rkeys := make([]string, len(chunk))
		for i, nk := range chunk {
			rkeys[i] = redisNodeKey(nk)
		}
		vals, err := d.c.MGet(ctx, rkeys...).Result()
		if err != nil {
			return nil, err
		}
		for i, v := range vals {
			raw, ok := mgetValueBytes(v)
			if !ok {
				continue // expired between SMEMBERS and MGET
			}
			var l nodeLease
			if err := json.Unmarshal(raw, &l); err != nil || !d.shows(l) {
				continue
			}
			view[chunk[i]] = l
		}
	}
	return view, nil
}
