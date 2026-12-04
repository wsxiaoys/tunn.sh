package server

import (
	"context"
	"log"
	"net"
	"time"

	"tunn.sh/internal/proto"
)

// PushSender delivers an opaque, end-to-end encrypted push payload to an APNs
// device token. Satisfied by *apns.Client; nil means push is not configured.
type PushSender interface {
	Send(ctx context.Context, deviceToken, sealedPayload string) error
}

// notifyTimeout bounds reading the node's NotifyMsg line and handing it off to
// APNs.
const notifyTimeout = 10 * time.Second

// handleNotify serves one node-opened StreamNotify stream: it reads the single
// NotifyMsg JSON line, verifies in the room store that the sender is a node of
// roomID and the target Device is an authorized device of the same room, and
// forwards Token + Payload blindly to APNs. The edge never parses Payload.
func (s *Server) handleNotify(roomID, nodeKey string, st net.Conn) {
	defer st.Close()
	_ = st.SetReadDeadline(time.Now().Add(notifyTimeout))
	msg, err := proto.ReadNotifyLine(st)
	_ = st.SetReadDeadline(time.Time{})
	if err != nil {
		log.Printf("notify %s: bad message: %v", roomID, err)
		return
	}
	room, ok, err := s.Mesh.Store.Room(roomID)
	if err != nil || !ok {
		return
	}
	nodeMem, ok := room.MemberByKey(nodeKey)
	if !ok || !nodeMem.Node {
		return
	}
	dev, ok := room.Member(msg.Device)
	if !ok || dev.Kind == "" {
		log.Printf("notify %s: unknown or revoked device %q", roomID, msg.Device)
		return
	}
	if s.push == nil {
		return // push not configured; cleanly inert
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifyTimeout)
	defer cancel()
	if err := s.push.Send(ctx, msg.Token, msg.Payload); err != nil {
		log.Printf("notify %s/%s: %v", roomID, msg.Device, err)
	}
}
