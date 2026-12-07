package mesh

import "tunn.sh/internal/proto"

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
// events (agent count updates, node disconnects, room closures, and cross-edge
// subscriber clears). Passing nil clears the observer.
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

// NotifyLiveChanged broadcasts a room-scoped live-subscription change on Redis
// (optionally naming an app fingerprint whose cached live-dispatch state peer
// edges should clear before re-syncing TypeKeys{LiveCounts}).
func (m *Mesh) NotifyLiveChanged(roomID, fp string) {
	if m == nil || roomID == "" {
		return
	}
	m.events.liveChanged(roomID, fp)
}

// RoomAgentCounts aggregates the latest opt-in desensitized AgentCounts across
// all online member nodes of roomID (held locally and on peer edges). reported
// is true iff at least one online node has reported a non-nil Counts snapshot.
func (m *Mesh) RoomAgentCounts(roomID string) (counts proto.AgentCounts, reported bool) {
	if m == nil || roomID == "" {
		return proto.AgentCounts{}, false
	}
	room, ok, err := m.Store.Room(roomID)
	if err != nil || !ok {
		return proto.AgentCounts{}, false
	}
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
	if len(nodeKeys) == 0 {
		return proto.AgentCounts{}, false
	}
	countsByNode := m.nodes.agentCounts(nodeKeys)
	if len(countsByNode) == 0 {
		return proto.AgentCounts{}, false
	}
	for _, c := range countsByNode {
		counts.Working += c.Working
		counts.Blocked += c.Blocked
		counts.Error += c.Error
		counts.Done += c.Done
	}
	return counts, true
}
