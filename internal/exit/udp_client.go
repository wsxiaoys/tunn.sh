package exit

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"sync/atomic"
)

const udpSessionRecvBuf = 64

// ErrSessionClosed is returned when operating on a closed exit Session or UDPSession.
var ErrSessionClosed = errors.New("exit: session closed")

// udpMessage is one decoded/reassembled inbound UDP reply delivered to a UDPSession.
type udpMessage struct {
	source  TargetAddr
	payload []byte
}

// UDPSession represents one logical Full-Cone NAT UDP session (identified by a
// 16-bit SessionID) multiplexed over an authenticated exit Session's QUIC Datagrams.
type UDPSession struct {
	sess     *Session
	id       uint16
	packetID atomic.Uint32

	reassembler *udpReassembler
	recvCh      chan udpMessage
	closedCh    chan struct{}
	closeOnce   sync.Once
}

// ID returns the 16-bit SessionID assigned to this UDP session.
func (u *UDPSession) ID() uint16 {
	return u.id
}

// SendTo sends a UDP datagram to host:port through the exit node, fragmenting
// automatically if the payload exceeds the current max QUIC datagram size.
func (u *UDPSession) SendTo(host string, port uint16, payload []byte) error {
	target, err := TargetAddrFromHostPort(host, port)
	if err != nil {
		return err
	}
	return u.SendTarget(target, payload)
}

// SendTarget sends a UDP datagram to target through the exit node.
func (u *UDPSession) SendTarget(target TargetAddr, payload []byte) error {
	select {
	case <-u.closedCh:
		return ErrSessionClosed
	case <-u.sess.ctx.Done():
		return ErrSessionClosed
	default:
	}
	return u.sess.udpSender.Send(u.id, u.nextPacketID, target, payload)
}

func (u *UDPSession) nextPacketID() uint16 {
	return uint16(u.packetID.Add(1) - 1)
}

// Receive blocks until an inbound UDP reply arrives for this SessionID, the
// session is closed, or ctx is canceled.
func (u *UDPSession) Receive(ctx context.Context) (TargetAddr, []byte, error) {
	select {
	case msg := <-u.recvCh:
		return msg.source, msg.payload, nil
	case <-u.closedCh:
		return TargetAddr{}, nil, ErrSessionClosed
	case <-u.sess.ctx.Done():
		return TargetAddr{}, nil, ErrSessionClosed
	case <-ctx.Done():
		return TargetAddr{}, nil, ctx.Err()
	}
}

func (u *UDPSession) deliver(src TargetAddr, payload []byte) {
	cp := make([]byte, len(payload))
	copy(cp, payload)
	select {
	case u.recvCh <- udpMessage{source: src, payload: cp}:
	default:
		// Drop on overflow like real UDP so one stalled session cannot block
		// datagram reception for other UDP sessions on the same QUIC conn.
	}
}

func (u *UDPSession) markClosed() {
	u.closeOnce.Do(func() {
		close(u.closedCh)
	})
}

// Close unregisters this UDP session locally and sends CtrlCloseUDP on Stream 0
// so the node reclaims the remote UDP NAT socket immediately. Safe to call
// multiple times.
func (u *UDPSession) Close() error {
	var err error
	u.closeOnce.Do(func() {
		close(u.closedCh)
		u.sess.udpMu.Lock()
		if u.sess.udpSessions[u.id] == u {
			delete(u.sess.udpSessions, u.id)
		}
		u.sess.udpMu.Unlock()
		err = u.sess.CloseUDP(u.id)
	})
	return err
}

// SetPathKind configures the initial max QUIC datagram payload size for UDP
// sending based on the dial PathKind ("peer-relay" -> 1080, otherwise 1140).
func (s *Session) SetPathKind(pathKind string) {
	s.udpSender.SetPathKind(pathKind)
}

// SetMaxDatagramSize overrides the current max QUIC datagram payload size for
// outbound UDP fragmentation.
func (s *Session) SetMaxDatagramSize(n int) {
	s.udpSender.SetMaxSize(n)
}

// MaxDatagramSize returns the current effective max QUIC datagram payload size.
func (s *Session) MaxDatagramSize() int {
	return s.udpSender.MaxSize()
}

// OpenUDP allocates a new logical UDP session on this authenticated exit
// Session and starts the background datagram receive loop if not yet running.
func (s *Session) OpenUDP() (*UDPSession, error) {
	s.udpMu.Lock()
	if s.udpClosed {
		s.udpMu.Unlock()
		return nil, ErrSessionClosed
	}
	if len(s.udpSessions) >= 65536 {
		s.udpMu.Unlock()
		return nil, errors.New("exit: no free UDP session IDs")
	}
	var id uint16
	for i := 0; i < 65536; i++ {
		s.udpNextID++
		cand := s.udpNextID
		if _, exists := s.udpSessions[cand]; !exists {
			id = cand
			break
		}
	}
	u := &UDPSession{
		sess:        s,
		id:          id,
		reassembler: newUDPReassembler(nil),
		recvCh:      make(chan udpMessage, udpSessionRecvBuf),
		closedCh:    make(chan struct{}),
	}
	s.udpSessions[id] = u
	s.udpMu.Unlock()

	s.udpReaderOnce.Do(func() {
		go s.readDatagramsLoop()
	})
	return u, nil
}

// OpenUDPSession adapts OpenUDP to satisfy ExitSession.
func (s *Session) OpenUDPSession() (ExitUDPSession, error) {
	return s.OpenUDP()
}

// CloseUDP writes a CtrlCloseUDP (0x01) + SessionID (2B) control frame on
// Stream 0 so the node immediately closes the remote UDP NAT socket.
func (s *Session) CloseUDP(sessionID uint16) error {
	var frame [3]byte
	frame[0] = CtrlCloseUDP
	binary.BigEndian.PutUint16(frame[1:3], sessionID)

	s.s0WriteMu.Lock()
	defer s.s0WriteMu.Unlock()
	if s.s0Closed || s.stream0 == nil {
		return net.ErrClosed
	}
	_, err := s.stream0.Write(frame[:])
	return err
}

func (s *Session) readDatagramsLoop() {
	for {
		raw, err := s.conn.ReceiveDatagram(s.ctx)
		if err != nil {
			s.closeAllUDPSessions()
			return
		}
		frame, err := DecodeUDPFrame(raw)
		if err != nil {
			continue
		}
		s.udpMu.Lock()
		u := s.udpSessions[frame.SessionID]
		s.udpMu.Unlock()
		if u == nil {
			continue
		}
		if frame.FragTotal == 1 && frame.FragID == 0 {
			u.deliver(frame.Target, frame.Payload)
			continue
		}
		if src, payload, ok := u.reassembler.Push(frame); ok {
			u.deliver(src, payload)
		}
	}
}

func (s *Session) closeAllUDPSessions() {
	s.udpMu.Lock()
	s.udpClosed = true
	sessions := make([]*UDPSession, 0, len(s.udpSessions))
	for id, u := range s.udpSessions {
		sessions = append(sessions, u)
		delete(s.udpSessions, id)
	}
	s.udpMu.Unlock()

	for _, u := range sessions {
		u.markClosed()
	}
}
