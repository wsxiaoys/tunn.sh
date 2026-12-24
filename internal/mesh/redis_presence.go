package mesh

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"time"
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
	for key, l := range d.presence {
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
	for key, l := range d.presence {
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
	if cur, ok := d.presence[key]; ok && cur.Epoch > l.Epoch {
		return false
	}
	if h, ok := d.held[key]; ok && h.epoch > l.Epoch {
		return false
	}
	if cur, ok := d.presence[key]; ok && cur.Epoch == l.Epoch && leasesEqual(cur, l) {
		return false
	}
	d.presence[key] = l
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
	d.mu.Lock()
	defer d.mu.Unlock()
	if cur, ok := d.presence[key]; ok && cur.Epoch <= upTo {
		delete(d.presence, key)
		return true
	}
	return false
}

// clearPresence empties the view and takes it out of service: from a lost
// subscription until the next resync, the other edges' nodes read offline
// here, and holder falls back to Redis rather than serving a stale entry.
func (d *redisDirectory) clearPresence() {
	d.mu.Lock()
	d.presence = map[string]nodeLease{}
	d.live = false
	d.mu.Unlock()
}

// resyncPresence rebuilds the view from the leases: one SCAN of
// tunn:node:* (a round trip per presenceScanCount keys) and one MGET, once
// per (re)subscribe, never per view. It is the resync the mesh prescribes:
// pub/sub has no replay, so an edge that just (re)subscribed would otherwise
// never hear of the nodes already online elsewhere. A failure clears it.
func (d *redisDirectory) resyncPresence() {
	if d.edgeAddr == "" {
		return
	}
	view, err := d.readPresence()
	if err != nil {
		// The subscribe-time resync fails closed: from a lost subscription
		// until a rebuild succeeds, the other edges' nodes read offline here.
		slog.Warn("mesh redis presence resync failed", "mode", "subscribe", "err", err)
		d.clearPresence()
		return
	}
	n := len(view)
	d.applyPresence(view, true)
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
	view, err := d.readPresence()
	if err != nil {
		slog.Warn("mesh redis presence resync failed", "mode", "periodic", "err", err)
		return
	}
	d.applyPresence(view, false)
}

// applyPresence replaces the view with view. live marks the view usable for
// holder's RAM shortcut — a subscribe-time resync sets it; a periodic rebuild
// leaves the shortcut as it is, so a timer tick while unsubscribed cannot
// quietly put a stale view back in service.
func (d *redisDirectory) applyPresence(view map[string]nodeLease, live bool) {
	d.mu.Lock()
	d.presence = view
	if live {
		d.live = true
	}
	d.mu.Unlock()
}

// presenceScanCount is the SCAN batch hint of resyncPresence.
const presenceScanCount = 1000

func (d *redisDirectory) readPresence() (map[string]nodeLease, error) {
	ctx, cancel := redisCtx()
	defer cancel()
	var keys []string
	for cursor := uint64(0); ; {
		batch, next, err := d.c.Scan(ctx, cursor, redisNodePrefix+"*", presenceScanCount).Result()
		if err != nil {
			return nil, err
		}
		for _, k := range batch {
			if strings.HasSuffix(k, ":agents") || strings.HasSuffix(k, ":seen") || strings.HasSuffix(k, ":note") {
				continue
			}
			keys = append(keys, k)
		}
		if cursor = next; cursor == 0 {
			break
		}
	}
	view := map[string]nodeLease{}
	if len(keys) == 0 {
		return view, nil
	}
	vals, err := d.c.MGet(ctx, keys...).Result()
	if err != nil {
		return nil, err
	}
	for i, v := range vals {
		raw, ok := v.(string)
		if !ok {
			continue // expired between SCAN and MGET
		}
		var l nodeLease
		if err := json.Unmarshal([]byte(raw), &l); err != nil || !d.shows(l) {
			continue
		}
		view[strings.TrimPrefix(keys[i], redisNodePrefix)] = l
	}
	return view, nil
}
