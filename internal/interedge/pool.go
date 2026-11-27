package interedge

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/hashicorp/yamux"
)

const (
	// dialTimeout bounds the TCP connect to a peer edge.
	dialTimeout = 5 * time.Second
	// backoffMin and backoffMax bound the pause after a failed dial or hello
	// before a peer is dialed again; it doubles per consecutive failure.
	backoffMin = 250 * time.Millisecond
	backoffMax = 10 * time.Second
)

// ErrBackoff is returned, wrapping the last failure, while a peer that just
// failed is not dialed again.
var ErrBackoff = errors.New("inter-edge: peer backing off")

// Session is a pooled yamux client session to a peer edge.
type Session struct {
	*yamux.Session
	Edge string // the peer's edge id, from its hello
}

// Pool keeps one yamux client session per peer edge, keyed by the peer's
// inter-edge address. A session is dialed on first use and reused until it
// ends (the peer closed it, or keepalive found it dead); the next use then
// redials. A failed dial or hello backs the peer off.
type Pool struct {
	edgeID string

	mu    sync.Mutex
	peers map[string]*peer
}

// peer is the pool's state for one address. Its mutex serializes dials, so
// concurrent first uses share one session.
type peer struct {
	mu       sync.Mutex
	sess     *Session
	failures int
	retryAt  time.Time
	lastErr  error
}

// NewPool returns an empty pool for edge edgeID, the id it sends in hellos.
func NewPool(edgeID string) *Pool {
	return &Pool{edgeID: edgeID, peers: map[string]*peer{}}
}

// Session returns the live session to the edge at addr, dialing it if there
// is none.
func (p *Pool) Session(addr string) (*Session, error) {
	p.mu.Lock()
	pr := p.peers[addr]
	if pr == nil {
		pr = &peer{}
		p.peers[addr] = pr
	}
	p.mu.Unlock()

	pr.mu.Lock()
	defer pr.mu.Unlock()
	if pr.sess != nil && !pr.sess.IsClosed() {
		return pr.sess, nil
	}
	pr.sess = nil
	if time.Now().Before(pr.retryAt) {
		return nil, fmt.Errorf("%w: %s: %v", ErrBackoff, addr, pr.lastErr)
	}
	s, err := p.dial(addr)
	if err != nil {
		pr.failures++
		pr.retryAt = time.Now().Add(backoff(pr.failures))
		pr.lastErr = err
		return nil, err
	}
	pr.failures, pr.retryAt, pr.lastErr = 0, time.Time{}, nil
	pr.sess = s
	return s, nil
}

// backoff is the pause after n consecutive failures.
func backoff(n int) time.Duration {
	d := backoffMin
	for i := 1; i < n && d < backoffMax; i++ {
		d *= 2
	}
	return min(d, backoffMax)
}

// dial connects to the edge at addr, exchanges hellos and starts a yamux
// client session.
func (p *Pool) dial(addr string) (*Session, error) {
	c, err := net.DialTimeout("tcp", addr, dialTimeout)
	if err != nil {
		return nil, fmt.Errorf("inter-edge: dial %s: %w", addr, err)
	}
	_ = c.SetDeadline(time.Now().Add(helloTimeout))
	if err := writeHello(c, hello{Version: Version, Edge: p.edgeID}); err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("inter-edge: %s: %w", addr, err)
	}
	r := bufio.NewReaderSize(c, maxHello)
	h, err := readHello(r)
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("inter-edge: %s: %w", addr, err)
	}
	_ = c.SetDeadline(time.Time{})
	sess, err := yamux.Client(bufConn{Conn: c, r: r}, yamuxConfig())
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("inter-edge: %s: %w", addr, err)
	}
	return &Session{Session: sess, Edge: h.Edge}, nil
}

// Close ends every pooled session.
func (p *Pool) Close() {
	p.mu.Lock()
	peers := make([]*peer, 0, len(p.peers))
	for _, pr := range p.peers {
		peers = append(peers, pr)
	}
	p.mu.Unlock()
	for _, pr := range peers {
		pr.mu.Lock()
		if pr.sess != nil {
			_ = pr.sess.Close()
		}
		pr.mu.Unlock()
	}
}
