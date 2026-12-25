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
func (v *VirtualConn) SID() SID { return v.s.sidOf() }

// RouteKind returns the classified transport route kind of the current (or
// most recent) transport backing this logical session.
func (v *VirtualConn) RouteKind() string { return v.s.routeOf() }

// OnRouteChange registers f to be called when the logical session reattaches
// onto a transport with a different classified route kind. Passing nil clears
// the callback.
func (v *VirtualConn) OnRouteChange(f func(route string)) { v.s.setRouteCallback(f) }

func connRouteKind(c net.Conn) string {
	for c != nil {
		if rk, ok := c.(interface{ RouteKind() string }); ok {
			return rk.RouteKind()
		}
		if u, ok := c.(interface{ Unwrap() net.Conn }); ok {
			c = u.Unwrap()
			continue
		}
		break
	}
	return ""
}

func (s *session) routeOf() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.route
}

func (s *session) setRouteCallback(f func(route string)) {
	s.onRouteMu.Lock()
	s.mu.Lock()
	s.onRoute = f
	s.mu.Unlock()
	if f == nil {
		s.lastNotifiedRoute = ""
	}
	s.onRouteMu.Unlock()
}

func (s *session) notifyRouteChange() {
	s.onRouteMu.Lock()
	defer s.onRouteMu.Unlock()
	s.mu.Lock()
	cb := s.onRoute
	route := s.route
	s.mu.Unlock()
	if cb == nil || route == "" || route == s.lastNotifiedRoute {
		return
	}
	s.lastNotifiedRoute = route
	cb(route)
}

// OnTransport registers f to observe the logical session's transport coming and
// going: f(true) as soon as a transport is installed (immediately, if one is
// already up when f is registered, and again after every reattach) and f(false)
// when the transport detaches or the session ends. The session itself survives
// both, so a consumer uses this to drop anything it only needs while a viewer is
// present — e.g. a node hanging up an exclusive terminal its detached session
// would otherwise keep claimed for the whole reattach grace window. f runs on
// the session's own goroutines and must not block or call back into the session;
// a nil f clears any previous registration.
func (v *VirtualConn) OnTransport(f func(up bool)) { v.s.setConnCallback(f) }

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
	return addr{"resume", v.s.sidOf().String()}
}

// RemoteAddr implements net.Conn.
func (v *VirtualConn) RemoteAddr() net.Addr {
	return addr{"resume-peer", v.s.sidOf().String()}
}

func (s *session) sidOf() SID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sid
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
