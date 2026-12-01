package resume

import (
	"net"
	"time"
)

// addr is a minimal net.Addr for a VirtualConn.
type addr struct{ network, address string }

func (a addr) Network() string { return a.network }
func (a addr) String() string  { return a.address }

// VirtualConn is the net.Conn view of a session: the stable local handle to the
// logical byte stream whose transport may come and go.
type VirtualConn struct {
	s *session
}

func newVirtualConn(s *session) *VirtualConn { return &VirtualConn{s: s} }

// SID returns the session id, for logging and owner tagging.
func (v *VirtualConn) SID() SID { return v.s.sid }

// Read implements net.Conn.
func (v *VirtualConn) Read(p []byte) (int, error) { return v.s.read(p) }

// Write implements net.Conn.
func (v *VirtualConn) Write(p []byte) (int, error) { return v.s.write(p) }

// Close implements net.Conn: it sends a CLOSE frame and terminates the session.
func (v *VirtualConn) Close() error {
	v.s.closeGraceful()
	return nil
}

// LocalAddr implements net.Conn.
func (v *VirtualConn) LocalAddr() net.Addr {
	return addr{"resume", v.s.sid.String()}
}

// RemoteAddr implements net.Conn.
func (v *VirtualConn) RemoteAddr() net.Addr {
	return addr{"resume-peer", v.s.sid.String()}
}

// SetDeadline implements net.Conn.
func (v *VirtualConn) SetDeadline(t time.Time) error {
	v.s.mu.Lock()
	v.s.readDeadline = t
	v.s.writeDeadline = t
	v.s.broadcastLocked()
	v.s.mu.Unlock()
	return nil
}

// SetReadDeadline implements net.Conn.
func (v *VirtualConn) SetReadDeadline(t time.Time) error {
	v.s.mu.Lock()
	v.s.readDeadline = t
	v.s.broadcastLocked()
	v.s.mu.Unlock()
	return nil
}

// SetWriteDeadline implements net.Conn.
func (v *VirtualConn) SetWriteDeadline(t time.Time) error {
	v.s.mu.Lock()
	v.s.writeDeadline = t
	v.s.broadcastLocked()
	v.s.mu.Unlock()
	return nil
}

var _ net.Conn = (*VirtualConn)(nil)
