package interedge

import (
	"bufio"
	"errors"
	"log"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

// Listener accepts other edges' connections on the inter-edge address:
// hello, then a yamux server session per connection. Nothing opens a splice
// yet (PLAN-M11 M11.3), so every stream a peer opens is closed at once.
type Listener struct {
	ln     net.Listener
	edgeID string

	mu       sync.Mutex
	closed   bool
	sessions map[*yamux.Session]bool
	accepted int // sessions that completed the hello
}

// Listen binds addr, which CheckAddr must accept, and serves edge edgeID's
// inter-edge listener on it until Close.
func Listen(addr, edgeID string) (*Listener, error) {
	if err := CheckAddr(addr); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	l := &Listener{ln: ln, edgeID: edgeID, sessions: map[*yamux.Session]bool{}}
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

// Close stops listening and ends every peer session.
func (l *Listener) Close() error {
	l.mu.Lock()
	l.closed = true
	sessions := make([]*yamux.Session, 0, len(l.sessions))
	for s := range l.sessions {
		sessions = append(sessions, s)
	}
	l.mu.Unlock()
	err := l.ln.Close()
	for _, s := range sessions {
		_ = s.Close()
	}
	return err
}

func (l *Listener) acceptLoop() {
	for {
		c, err := l.ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("inter-edge: accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go l.serveConn(c)
	}
}

// serveConn runs one peer connection: the hello exchange, then the yamux
// server session until it ends.
func (l *Listener) serveConn(c net.Conn) {
	_ = c.SetDeadline(time.Now().Add(helloTimeout))
	r := bufio.NewReaderSize(c, maxHello)
	peer, err := readHello(r)
	if err != nil {
		log.Printf("inter-edge: %s: %v", c.RemoteAddr(), err)
		_ = c.Close()
		return
	}
	if err := writeHello(c, hello{Version: Version, Edge: l.edgeID}); err != nil {
		log.Printf("inter-edge: %s (edge %s): %v", c.RemoteAddr(), peer.Edge, err)
		_ = c.Close()
		return
	}
	_ = c.SetDeadline(time.Time{})
	sess, err := yamux.Server(bufConn{Conn: c, r: r}, yamuxConfig())
	if err != nil {
		_ = c.Close()
		return
	}
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		_ = sess.Close()
		return
	}
	l.sessions[sess] = true
	l.accepted++
	l.mu.Unlock()
	log.Printf("inter-edge: edge %s connected from %s", peer.Edge, c.RemoteAddr())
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
		_ = st.Close() // no splices until M11.4
	}
}
