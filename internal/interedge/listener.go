package interedge

import (
	"bufio"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"
)

// Listener accepts other edges' connections on the inter-edge address:
// hello, then a yamux server session per connection. Every stream a peer
// opens on it is one splice, handed to the listener's handler.
type Listener struct {
	ln     net.Listener
	edgeID string
	handle Handler

	mu             sync.Mutex
	closed         bool
	sessionsClosed bool
	handshaking    map[net.Conn]bool
	sessions       map[*yamux.Session]bool // the live peer sessions; Close leaves them up
	accepted       int                     // sessions that completed the hello
	streams        int                     // streams peers opened
}

// Handler serves one splice stream opened by the edge called peer. It owns
// the stream and closes it.
type Handler func(st *yamux.Stream, peer string)

// Listen binds addr, which CheckAddr must accept, and serves edge edgeID's
// inter-edge listener on it until Close. Each stream a peer opens is passed
// to handle; a nil handle closes it at once.
func Listen(addr, edgeID string, handle Handler) (*Listener, error) {
	if err := CheckAddr(addr); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	l := &Listener{
		ln:          ln,
		edgeID:      edgeID,
		handle:      handle,
		handshaking: map[net.Conn]bool{},
		sessions:    map[*yamux.Session]bool{},
	}
	go l.acceptLoop()
	return l, nil
}

// Addr is the address the listener is bound to.
func (l *Listener) Addr() net.Addr { return l.ln.Addr() }

// Accepted counts the peer sessions that completed the hello.
func (l *Listener) Accepted() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.accepted
}

// Streams counts the streams peers opened on this listener: the splices
// this edge was asked to serve.
func (l *Listener) Streams() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.streams
}

// Close stops accepting peer connections: it stops answering hellos, so a
// further dial is refused, and it closes the listener. The peer sessions
// already established stay up, so the splices on them keep relaying (a
// draining edge, M-edge-network Phase 4): they end with their node tunnels or
// the process.
//
// "Established" is decided once, under l.mu, and only then does serveConn
// answer the hello; a dialer treats its session as established the moment its
// dial returns, which is after that answer. So Close can never land between
// the two sides' idea of established: a dial still in flight at Close is
// refused cleanly (its hello goes unanswered), and a session the dialer
// holds was registered before Close and is kept.
func (l *Listener) Close() error {
	l.mu.Lock()
	l.closed = true
	l.mu.Unlock()
	return l.ln.Close()
}

// CloseSessions closes every established peer yamux session currently tracked
// by the listener (without reopening acceptance). Called by Server.closeAll
// after draining or on shutdown so peer edges' pools drop the dead edge and
// reconnect cleanly after a restart.
func (l *Listener) CloseSessions() {
	l.mu.Lock()
	l.closed = true
	l.sessionsClosed = true
	conns := make([]net.Conn, 0, len(l.handshaking))
	for c := range l.handshaking {
		conns = append(conns, c)
	}
	sessions := make([]*yamux.Session, 0, len(l.sessions))
	for s := range l.sessions {
		sessions = append(sessions, s)
	}
	l.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	for _, s := range sessions {
		_ = s.Close()
	}
}

func (l *Listener) acceptLoop() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			slog.Warn("inter-edge accept failed", "err", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go l.serveConn(c)
	}
}

// serveConn runs one peer connection: read the peer's hello, admit and track
// it in handshaking under l.mu, answer the hello while helloTimeout is active,
// and then start and register the yamux server session. The answer is the
// admission ack: a dial racing Close is refused before answering, and a peer
// that receives the answer is kept open across Close() until CloseSessions().
func (l *Listener) serveConn(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(helloTimeout))
	r := bufio.NewReaderSize(c, maxHello)
	peer, err := readHello(r)
	if err != nil {
		slog.Warn("inter-edge hello failed", "addr", c.RemoteAddr().String(), "err", err)
		_ = c.Close()
		return
	}
	// Decide admission under l.mu and write the hello reply BEFORE starting
	// yamux.Server (and while helloTimeout is still active), so CloseSessions
	// or yamux keepalive can never interleave binary yamux frames with the JSON
	// hello line on the wire, while preserving the Close() guarantee that a
	// peer dial whose hello was answered is kept open during Drain().
	l.mu.Lock()
	if l.closed || l.sessionsClosed {
		l.mu.Unlock()
		_ = c.Close()
		return
	}
	l.handshaking[c] = true
	l.accepted++
	l.mu.Unlock()
	if err := writeHello(c, hello{Version: Version, Edge: l.edgeID}); err != nil {
		slog.Warn("inter-edge hello reply failed", "addr", c.RemoteAddr().String(), "peer", peer.Edge, "err", err)
		l.mu.Lock()
		delete(l.handshaking, c)
		l.accepted--
		l.mu.Unlock()
		_ = c.Close()
		return
	}
	_ = c.SetDeadline(time.Time{})
	sess, err := yamux.Server(bufConn{Conn: c, r: r}, yamuxcfg.Config())
	if err != nil {
		l.mu.Lock()
		delete(l.handshaking, c)
		l.accepted--
		l.mu.Unlock()
		_ = c.Close()
		return
	}
	l.mu.Lock()
	delete(l.handshaking, c)
	if l.sessionsClosed {
		l.mu.Unlock()
		_ = sess.Close()
		return
	}
	l.sessions[sess] = true
	l.mu.Unlock()
	slog.Info("inter-edge peer connected", "peer", peer.Edge, "addr", c.RemoteAddr().String())
	defer func() {
		l.mu.Lock()
		delete(l.sessions, sess)
		l.mu.Unlock()
		_ = sess.Close()
	}()
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		l.mu.Lock()
		l.streams++
		l.mu.Unlock()
		if l.handle == nil {
			_ = st.Close()
			continue
		}
		go l.handle(st, peer.Edge)
	}
}
