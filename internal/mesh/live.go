package mesh

// LiveObserver receives room-level live-status lifecycle events from Mesh.
// Implementations (such as *push.LiveCoordinator) own debounce timers,
// per-subscriber state, and platform-specific push dispatch.
type LiveObserver interface {
	Schedule(roomID string)
	ClearSubscriber(roomID, fp string)
	DropRoom(roomID string)
	Close()
}

// SetLiveObserver registers obs to receive room-level live-status lifecycle
// events (presence counter updates, node disconnects, room closures, and
// cross-edge subscriber clears). Passing nil clears the observer.
func (m *Mesh) SetLiveObserver(obs LiveObserver) {
	if m == nil {
		return
	}
	if obs == nil {
		m.liveObserver.Store(nil)
		return
	}
	m.liveObserver.Store(&obs)
}

func (m *Mesh) live() LiveObserver {
	if m == nil {
		return nil
	}
	if p := m.liveObserver.Load(); p != nil {
		return *p
	}
	return nil
}

// Close releases resources held by attached observers (such as pending
// live-summary debounce timers) so shutdown and tests never leak timers or
// goroutines. It is safe to call more than once.
func (m *Mesh) Close() {
	if obs := m.live(); obs != nil {
		obs.Close()
	}
}

// RoomPresenceCounters aggregates the latest opt-in presence counters across
// all online member nodes of roomID (held locally and on peer edges) into int
// sums keyed by counter name so rooms with 8+ nodes never wrap uint8.
// reported is true iff at least one online node has reported a non-nil
// counters map.
func (m *Mesh) RoomPresenceCounters(roomID string) (counters map[string]int, reported bool) {
	if m == nil || roomID == "" {
		return nil, false
	}
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return nil, false
	}
	seenNodes := map[string]bool{}
	var nodeKeys []string
	for _, n := range m.nodes.inRoom(roomID) {
		if _, isNode := room.NodeByKey(n.Key); !isNode {
			continue
		}
		if !seenNodes[n.Key] {
			seenNodes[n.Key] = true
			nodeKeys = append(nodeKeys, n.Key)
		}
	}
	for _, n := range m.nodes.elsewhere(roomID) {
		if _, isNode := room.NodeByKey(n.Key); !isNode {
			continue
		}
		if !seenNodes[n.Key] {
			seenNodes[n.Key] = true
			nodeKeys = append(nodeKeys, n.Key)
		}
	}
	if len(nodeKeys) == 0 {
		return nil, false
	}
	byNode := m.nodes.presenceCounters(nodeKeys)
	if len(byNode) == 0 {
		return nil, false
	}
	counters = make(map[string]int)
	for _, nc := range byNode {
		for k, v := range nc {
			counters[k] += v
		}
	}
	return counters, true
}
