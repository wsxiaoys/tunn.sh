package interedge

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"
)

const (
	// dialTimeout bounds the TCP connect to a peer edge.
	dialTimeout = 5 * time.Second
	// backoffMin and backoffMax bound the pause after a failed dial or hello
	// before a peer is dialed again; it doubles per consecutive failure.
	backoffMin = 250 * time.Millisecond
	backoffMax = 10 * time.Second
	// peerIdleTTL is how long a peer with no live session is kept before its
	// entry is dropped from the pool. Every rolling redeploy of an edge brings
	// a new address, so without this the map would grow once per deploy
	// forever. A peer still in backoff is kept, so its pause survives.
	peerIdleTTL = 10 * time.Minute

	// DefaultDataStripes is the number of striped bulk-data TCP/yamux sessions
	// maintained per peer edge, isolated from the dedicated control session.
	DefaultDataStripes = 4
)

// ErrBackoff is returned, wrapping the last failure, while a peer that just
// failed is not dialed again.
var ErrBackoff = errors.New("inter-edge: peer backing off")

// Session is a pooled yamux client session to a peer edge.
type Session struct {
	*yamux.Session
	Edge string // the peer's edge id, from its hello
}

// dataStripes holds a fixed stripe of bulk-data peer slots for one peer edge
// address, selected round-robin via next so bulk transfers do not contend with
// or head-of-line block the dedicated control/signaling session.
type dataStripes struct {
	slots [DefaultDataStripes]*peer
	next  atomic.Uint64
}

// Pool keeps a dedicated control/signaling yamux client session (peers) and a
// striped pool of bulk-data yamux client sessions (dataPeers) per peer edge,
// keyed by the peer's inter-edge address. Sessions are dialed on first use and
// reused until they end (the peer closed them, or keepalive found them dead);
// the next use then redials. A failed dial or hello backs the slot off. Entries
// with no live session are dropped after peerIdleTTL (see prune), so a peer
// that moves to a new address across redeploys does not leak its old entry.
type Pool struct {
	edgeID     string
	poolCtx    context.Context
	poolCancel context.CancelFunc

	mu        sync.Mutex
	closed    bool
	peers     map[string]*peer        // addr -> dedicated control/signaling session
	dataPeers map[string]*dataStripes // addr -> striped bulk-data sessions
}

// dialCall tracks one in-flight dial to a peer address so concurrent callers
// share the attempt while each caller can independently cancel its wait, and
// Pool.Close cancels the underlying dial without blocking behind pr.mu.
type dialCall struct {
	done chan struct{}
	sess *Session
	err  error
}

// peer is the pool's state for one address. Its mutex protects state updates
// only (never held across network I/O), so neither prune nor Pool.Close stalls
// behind a hung dial.
type peer struct {
	mu       sync.Mutex
	closed   bool
	sess     *Session
	dialing  *dialCall
	lastUsed time.Time // last Session() call served by this entry
	failures int
	retryAt  time.Time
	lastErr  error
}

// NewPool returns an empty pool for edge edgeID, the id it sends in hellos.
func NewPool(edgeID string) *Pool {
	ctx, cancel := context.WithCancel(context.Background())
	return &Pool{
		edgeID:     edgeID,
		poolCtx:    ctx,
		poolCancel: cancel,
		peers:      map[string]*peer{},
		dataPeers:  map[string]*dataStripes{},
	}
}

// Session returns the dedicated control/signaling session to the edge at addr
// (alias for ControlSession).
func (p *Pool) Session(ctx context.Context, addr string) (*Session, error) {
	return p.ControlSession(ctx, addr)
}

// ControlSession returns the dedicated control/signaling session to the edge
// at addr (for non-data streams such as StreamPunch, StreamRelay, StreamDiag),
// dialing it if there is none. Caller cancellation via ctx stops waiting
// immediately without aborting a shared in-flight dial for other callers;
// Pool.Close cancels all in-flight dials via the pool lifecycle context.
func (p *Pool) ControlSession(ctx context.Context, addr string) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.prune(time.Now())

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, net.ErrClosed
	}
	pr := p.peers[addr]
	if pr == nil {
		pr = &peer{}
		p.peers[addr] = pr
	}
	p.mu.Unlock()

	return p.sessionFor(ctx, addr, pr)
}

func (p *Pool) dataStripesLocked(addr string) *dataStripes {
	ds := p.dataPeers[addr]
	if ds == nil {
		ds = &dataStripes{}
		for i := range ds.slots {
			ds.slots[i] = &peer{}
		}
		p.dataPeers[addr] = ds
	}
	return ds
}

// DataSession returns a bulk-data session to the edge at addr from the striped
// data pool (for StreamSSH, StreamSSHResume, KindExposeHTTP), round-robin across
// DefaultDataStripes independent TCP/yamux connections so bulk traffic stays
// isolated from control/signaling streams.
func (p *Pool) DataSession(ctx context.Context, addr string) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.prune(time.Now())

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, net.ErrClosed
	}
	ds := p.dataStripesLocked(addr)
	idx := (ds.next.Add(1) - 1) % uint64(len(ds.slots))
	pr := ds.slots[idx]
	p.mu.Unlock()

	return p.sessionFor(ctx, addr, pr)
}

// nextDataStripe picks the next round-robin data stripe index for addr.
// Callers that retry pin this index (never a raw *peer pointer) and re-lookup
// the slot via dataSessionAt on each attempt so prune cannot orphan a *peer.
func (p *Pool) nextDataStripe(addr string) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return 0, net.ErrClosed
	}
	ds := p.dataStripesLocked(addr)
	return int((ds.next.Add(1) - 1) % uint64(len(ds.slots))), nil
}

// dataSessionAt returns the pooled bulk-data session for addr at stripeIdx,
// re-looking up ds.slots[stripeIdx] under p.mu on each attempt.
func (p *Pool) dataSessionAt(ctx context.Context, addr string, stripeIdx int) (*Session, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	p.prune(time.Now())

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, net.ErrClosed
	}
	ds := p.dataStripesLocked(addr)
	idx := int(uint(stripeIdx) % uint(len(ds.slots)))
	pr := ds.slots[idx]
	p.mu.Unlock()

	return p.sessionFor(ctx, addr, pr)
}

// evictEdge detaches and closes any cached control or data session for addr
// whose peer edge ID equals oldEdge. Callers invoke this only after a fresh
// redial confirms addr now serves a different edge ID, preventing stale leases
// from evicting healthy sibling stripes. Lock order matches Pool.Close:
// snapshot *peer pointers under p.mu, detach matching pr.sess under pr.mu, and
// call Close outside all locks.
func (p *Pool) evictEdge(addr, oldEdge string) {
	if oldEdge == "" {
		return
	}
	p.mu.Lock()
	peers := make([]*peer, 0, 1+DefaultDataStripes)
	if pr := p.peers[addr]; pr != nil {
		peers = append(peers, pr)
	}
	if ds := p.dataPeers[addr]; ds != nil {
		for _, pr := range ds.slots {
			if pr != nil {
				peers = append(peers, pr)
			}
		}
	}
	p.mu.Unlock()

	var toClose []*Session
	for _, pr := range peers {
		pr.mu.Lock()
		if pr.sess != nil && pr.sess.Edge == oldEdge {
			toClose = append(toClose, pr.sess)
			pr.sess = nil
		}
		pr.mu.Unlock()
	}
	for _, s := range toClose {
		_ = s.Close()
	}
}

func (p *Pool) sessionFor(ctx context.Context, addr string, pr *peer) (*Session, error) {
	pr.mu.Lock()
	if pr.closed || p.poolCtx.Err() != nil {
		pr.mu.Unlock()
		return nil, net.ErrClosed
	}
	if pr.sess != nil && !pr.sess.IsClosed() {
		pr.lastUsed = time.Now()
		s := pr.sess
		pr.mu.Unlock()
		return s, nil
	}
	pr.sess = nil
	call := pr.dialing
	if call == nil {
		if time.Now().Before(pr.retryAt) {
			lastErr := pr.lastErr
			pr.mu.Unlock()
			return nil, fmt.Errorf("%w: %s: %v", ErrBackoff, addr, lastErr)
		}
		call = &dialCall{done: make(chan struct{})}
		pr.dialing = call
		pr.mu.Unlock()
		go p.runDial(pr, addr, call)
	} else {
		pr.mu.Unlock()
	}

	select {
	case <-call.done:
		return call.sess, call.err
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-p.poolCtx.Done():
		return nil, net.ErrClosed
	}
}

func (p *Pool) runDial(pr *peer, addr string, call *dialCall) {
	s, err := p.dial(p.poolCtx, addr)

	var closeSess *Session
	pr.mu.Lock()
	closed := pr.closed || p.poolCtx.Err() != nil
	if closed {
		closeSess = s
		s, err = nil, net.ErrClosed
	} else if err != nil {
		pr.failures++
		pr.retryAt = time.Now().Add(backoff(pr.failures))
		pr.lastErr = err
		// Record the attempt too, so an address whose first dial fails is
		// still an idle candidate for prune once its backoff expires. Without
		// this lastUsed stays zero, prune's !IsZero() guard never holds, and a
		// dead address (an edge redeployed elsewhere) leaks forever.
		pr.lastUsed = time.Now()
	} else {
		pr.failures, pr.retryAt, pr.lastErr = 0, time.Time{}, nil
		pr.sess, pr.lastUsed = s, time.Now()
	}
	call.sess, call.err = s, err
	pr.dialing = nil
	pr.mu.Unlock()
	if closeSess != nil {
		_ = closeSess.Close()
	}
	close(call.done)
}

// prune drops peer entries whose session is gone and which have not been used
// for peerIdleTTL, so a dead address (an edge redeployed at a new one) does
// not sit in the map forever. It runs opportunistically on each Session call,
// so no background goroutine is needed. A peer still in backoff keeps its
// entry, so its pause is not reset. Peers currently dialing are skipped so an
// in-flight dial is never orphaned.
func peerPrunable(pr *peer, now time.Time) (prunable bool, used bool) {
	if !pr.mu.TryLock() {
		return false, true
	}
	dialing := pr.dialing != nil
	dead := pr.sess == nil || pr.sess.IsClosed()
	everUsed := !pr.lastUsed.IsZero()
	idle := !everUsed || now.Sub(pr.lastUsed) >= peerIdleTTL
	backingOff := now.Before(pr.retryAt)
	pr.mu.Unlock()
	return !dialing && dead && idle && !backingOff, everUsed
}

func (p *Pool) prune(now time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for addr, pr := range p.peers {
		if prunable, used := peerPrunable(pr, now); prunable && used {
			delete(p.peers, addr)
		}
	}
	for addr, ds := range p.dataPeers {
		allPrunable := true
		anyUsed := false
		for _, pr := range ds.slots {
			prunable, used := peerPrunable(pr, now)
			if used {
				anyUsed = true
			}
			if !prunable {
				allPrunable = false
				break
			}
		}
		if allPrunable && anyUsed {
			delete(p.dataPeers, addr)
		}
	}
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
// client session. ctx cancels the TCP connect and hello exchange immediately.
func (p *Pool) dial(ctx context.Context, addr string) (*Session, error) {
	d := &net.Dialer{Timeout: dialTimeout}
	c, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("inter-edge: dial %s: %w", addr, err)
	}
	deadline := time.Now().Add(helloTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = c.SetDeadline(deadline)
	stopCancel := context.AfterFunc(ctx, func() {
		_ = c.Close()
	})
	if err := writeHello(c, hello{Version: Version, Edge: p.edgeID}); err != nil {
		stopCancel()
		_ = c.Close()
		return nil, fmt.Errorf("inter-edge: %s: %w", addr, err)
	}
	r := bufio.NewReaderSize(c, maxHello)
	h, err := readHello(r)
	if err != nil {
		stopCancel()
		_ = c.Close()
		return nil, fmt.Errorf("inter-edge: %s: %w", addr, err)
	}
	if !stopCancel() {
		_ = c.Close()
		return nil, fmt.Errorf("inter-edge: %s: %w", addr, ctx.Err())
	}
	_ = c.SetDeadline(time.Time{})
	sess, err := yamux.Client(bufConn{Conn: c, r: r}, yamuxcfg.Config())
	if err != nil {
		_ = c.Close()
		return nil, fmt.Errorf("inter-edge: %s: %w", addr, err)
	}
	return &Session{Session: sess, Edge: h.Edge}, nil
}

// Close ends every pooled session, cancels all in-flight dials via the pool
// lifecycle context, and prevents subsequent Session calls from dialing new
// ones. It never blocks behind a stuck dial.
func (p *Pool) Close() {
	p.mu.Lock()
	p.closed = true
	p.poolCancel()
	peers := make([]*peer, 0, len(p.peers)+len(p.dataPeers)*DefaultDataStripes)
	for _, pr := range p.peers {
		peers = append(peers, pr)
	}
	for _, ds := range p.dataPeers {
		for _, pr := range ds.slots {
			peers = append(peers, pr)
		}
	}
	p.mu.Unlock()
	for _, pr := range peers {
		pr.mu.Lock()
		pr.closed = true
		s := pr.sess
		pr.sess = nil
		pr.mu.Unlock()
		if s != nil {
			_ = s.Close()
		}
	}
}
