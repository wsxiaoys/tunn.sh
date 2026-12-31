package dial

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
)

// openDirect wraps a non-resume winning path as a net.Conn (with CloseWrite)
// whose Close synchronously cancels the runner's session context, closes the
// underlying path, and shuts down the runner's UDP transport.
func (r *runner) openDirect(w *winner) net.Conn {
	cancel := r.sessCancel
	if cancel == nil {
		cancel = func() {}
	}
	return &directConn{
		transportConn: newTransportConn(w.rw),
		r:             r,
		cancel:        cancel,
		closed:        make(chan struct{}),
	}
}

type directConn struct {
	*transportConn
	r        *runner
	cancel   context.CancelFunc
	closing  atomic.Bool
	closed   chan struct{}
	closeErr error
}

func (c *directConn) Close() error {
	if c.closing.CompareAndSwap(false, true) {
		defer close(c.closed)
		c.cancel()
		c.closeErr = c.transportConn.Close()
		c.r.shutdownUDP()
		return c.closeErr
	}
	<-c.closed
	return c.closeErr
}

// ── resume (transport-agnostic session survival) ─────────────────────────────

// openResume starts a resume.Client on the already-raced winner so the inner
// SSH session survives a transport drop, waits for <-cl.Ready() under ctx, and
// returns a net.Conn (with a no-op CloseWrite) backed by the client's
// VirtualConn.
//
// Once openResume returns a conn, ctx is no longer observed: cl.Run,
// probeOnNetworkChange, startUpgradeWithCarry, Probe, and udpTransport run
// under the runner's internal sessCtx, which conn.Close() tears down
// synchronously (calling shutdownUDP) with zero goroutine or socket leaks.
//
// carry is the Relay-First carryover channel (see relayfirst.go): when the race
// landed on the relay with a direct-wan attempt still in flight, a non-nil carry
// is drained after Ready() and its settled winner is swapped in with zero
// interruption. A nil carry (the sequential race, or a non-punchable node)
// leaves the background upgrade loop to find a better path on its own schedule.
func (r *runner) openResume(ctx context.Context, w *winner, carry <-chan *winner) (net.Conn, error) {
	sessCtx, sessCancel := r.sessCtx, r.sessCancel
	if sessCtx == nil {
		sessCtx, sessCancel = context.WithCancel(context.Background())
		r.sessCtx, r.sessCancel = sessCtx, sessCancel
	}
	drainCarry := func() {
		if carry == nil {
			return
		}
		for cw := range carry {
			if cw != nil {
				cw.close()
			}
		}
	}
	cleanupSetup := func() {
		sessCancel()
		drainCarry()
		r.shutdownUDP()
	}

	var mu sync.Mutex
	var cl *resume.Client
	first := true
	dial := func() (net.Conn, error) {
		mu.Lock()
		if first {
			first = false
			mu.Unlock()
			return newTransportConn(w.rw), nil
		}
		mu.Unlock()
		var dropErr error
		if cl != nil {
			dropErr = cl.LastDropErr()
		}
		return r.redialWithReason(sessCtx, dropErr)
	}

	r.setRoute(w.kind, w.amp)
	rcfg := resume.ClientDefaults()
	if r.cfg.PingInterval > 0 && r.cfg.PingInterval < rcfg.DeadTimeout {
		rcfg.PingInterval = r.cfg.PingInterval
	}
	if r.cfg.WriteProbeDelay > 0 {
		rcfg.WriteProbeDelay = r.cfg.WriteProbeDelay
	}
	if r.cfg.HedgeDelay > 0 {
		rcfg.HedgeDelay = r.cfg.HedgeDelay
	}
	rcfg.OnRTT = r.reportLiveRTT
	rcfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
		dctx, hcancel := context.WithCancel(sessCtx)
		defer hcancel()
		stop := context.AfterFunc(hctx, hcancel)
		defer stop()
		return r.hedgeDial(dctx)
	}
	if onReconnect := r.cfg.OnReconnect; onReconnect != nil {
		rcfg.OnReconnect = func(st resume.ReconnectState) {
			if sessCtx.Err() != nil {
				return
			}
			onReconnect(link.ReconnectStatus{
				Phase:   st.Phase,
				Attempt: st.Attempt,
				LastErr: st.LastErr,
			})
		}
	}
	var err error
	cl, err = resume.NewClient(dial, rcfg)
	if err != nil {
		_ = w.rw.Close()
		cleanupSetup()
		return nil, err
	}
	r.dbg("resume: race won %s; waiting for cl.Ready()", w.kind)
	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(sessCtx) }()

	select {
	case <-cl.Ready():
		r.dbg("resume: cl.Ready() succeeded on %s", w.kind)
	case rerr := <-runDone:
		r.dbg("resume: cl.Run exited before Ready on %s: %v", w.kind, rerr)
		sessCancel()
		_ = cl.Close()
		drainCarry()
		r.shutdownUDP()
		return nil, rerr
	case <-ctx.Done():
		r.dbg("resume: cl.Ready() stalled on %s: %v", w.kind, ctx.Err())
		sessCancel()
		_ = cl.Close()
		<-runDone
		drainCarry()
		r.shutdownUDP()
		return nil, ctx.Err()
	}

	// Record the tier and active direct link before starting the network-change
	// watcher and upgrade loop so an immediate path change sees the live state.
	r.setPathTier(tierForKind(w.kind))
	if tierForKind(w.kind) == pathPeerRelay {
		r.pathCtrl.setActivePeerRelay(w.relayName)
	}
	r.setActiveDirect(w)
	if (w.rttPending && tierForKind(w.kind) == pathDirect) || tierForKind(w.kind) == pathPeerRelay {
		if rtt, ok := cl.LastRTT(); ok && rtt > 0 {
			r.observeDirectRTT(rtt)
		}
	}

	var bgWG sync.WaitGroup
	// A userspace network change or a wake from sleep can strand the live
	// transport on a dead path: watch for one and try 1-RTT QUIC active
	// migration (when direct) or probe the transport at once, so Run redials
	// within the probe window instead of waiting the full DeadTimeout.
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
		r.probeOnNetworkChange(sessCtx, cl)
	}()

	// Report the link state to the caller for the life of the session via
	// event-driven callbacks (replacing the old 500ms ticker), and track the
	// current detach cycle's start time so runner.redial only retires pooled
	// relay connections created before the drop. Registered only now, after
	// Ready(): before that the session is still being established and the caller
	// shows its own "connecting" state, so a not-yet-up transport must not be
	// reported as a drop. Client.OnTransport synchronously delivers the
	// authoritative current state (true or false) serialized under onConnMu, and
	// OnTransport(nil) fences any in-flight callback before returning.
	{
		onLink := r.cfg.OnLink
		var (
			linkMu      sync.Mutex
			hasReported bool
			lastUp      bool
		)
		emitLink := func(up bool) {
			if up {
				r.detachAt.Store(0)
				p := r.pathCtrl.onLinkUp()
				if sessCtx.Err() == nil && p != nil {
					r.emitRoute(p)
				}
			} else {
				r.detachAt.CompareAndSwap(0, time.Now().UnixNano())
				r.cancelUpgradeProbe()
				r.pathCtrl.onLinkDown()
			}
			if onLink != nil {
				linkMu.Lock()
				if sessCtx.Err() == nil {
					if !hasReported {
						hasReported = true
						if !up {
							// Detached in the brief instant between <-cl.Ready() and
							// cl.OnTransport(...): report the initial "up" before "down"
							// so callers observe the full transition without missing an
							// early drop.
							onLink(true)
						}
						lastUp = up
						onLink(up)
					} else if lastUp != up {
						lastUp = up
						onLink(up)
					}
				}
				linkMu.Unlock()
			}
		}
		cl.OnTransport(emitLink)
	}

	// Always run the background path upgrade: a session that lands on direct
	// stays idle, one on peer-relay upgrades to direct when it appears, and a
	// later fall back to the relay re-arms the probe (redial kicks it).
	upgradeDone := r.startUpgradeWithCarry(sessCtx, cl, carry)

	return &resumeConn{
		Conn:        cl.Conn(),
		cl:          cl,
		r:           r,
		cancel:      sessCancel,
		runDone:     runDone,
		upgradeDone: upgradeDone,
		bgWG:        &bgWG,
		closed:      make(chan struct{}),
	}, nil
}

type resumeConn struct {
	net.Conn    // *resume.VirtualConn
	cl          *resume.Client
	r           *runner
	cancel      context.CancelFunc
	runDone     <-chan error
	upgradeDone <-chan struct{}
	bgWG        *sync.WaitGroup

	closing  atomic.Bool
	closed   chan struct{}
	closeErr error
}

// CloseWrite is a strict no-op on a resume session: the inner SSH protocol
// carries the half-close, never the underlying resume VirtualConn.
func (c *resumeConn) CloseWrite() error { return nil }

// IsResumeConn reports that this connection is backed by a resumable session
// without transport-level half-close semantics.
func (c *resumeConn) IsResumeConn() bool { return true }

// IsResumeConn reports whether c is a resumable connection returned by Dial.
// Unlike direct or bare relay connections, a resume connection does not support
// transport-level half-close (CloseWrite is a no-op), so callers splicing stdio
// must close c on stdin EOF to flush frameClose instead of waiting for remote
// EOF after CloseWrite.
func IsResumeConn(c net.Conn) bool {
	rc, ok := c.(interface{ IsResumeConn() bool })
	return ok && rc.IsResumeConn()
}

// resumeCloseFlushTimeout bounds how long resumeConn.Close waits for the
// resume session to deliver frameClose and observe peer teardown before
// cancelling the session context.
const resumeCloseFlushTimeout = 250 * time.Millisecond

func (c *resumeConn) Close() error {
	if c.closing.CompareAndSwap(false, true) {
		defer close(c.closed)
		c.cl.OnTransport(nil)
		c.closeErr = c.cl.CloseWithFlush(resumeCloseFlushTimeout)
		c.cancel()
		<-c.runDone
		<-c.upgradeDone
		c.bgWG.Wait()
		c.r.clearActiveDirect()
		c.r.shutdownUDP()
		return c.closeErr
	}
	<-c.closed
	return c.closeErr
}

// transportConn adapts a raced duplex path to net.Conn for the resume engine,
// which owns a transport as an opaque net.Conn. Deadlines are forwarded to the
// underlying path when it supports them (a QUIC stream and an ssh child's
// pipes do), so the resume handshake timeout is enforced on every transport.
type transportConn struct{ d duplex }

func newTransportConn(d duplex) *transportConn { return &transportConn{d: d} }

func (c *transportConn) Read(b []byte) (int, error) {
	n, err := c.d.Read(b)
	var ae *quic.ApplicationError
	if errors.As(err, &ae) && ae.ErrorCode == 0 {
		err = io.EOF
	}
	return n, err
}

func (c *transportConn) Write(b []byte) (int, error) { return c.d.Write(b) }
func (c *transportConn) Close() error                { return c.d.Close() }
func (c *transportConn) CloseWrite() error           { return c.d.CloseWrite() }

func (c *transportConn) LocalAddr() net.Addr {
	if a, ok := c.d.(interface{ LocalAddr() net.Addr }); ok {
		if addr := a.LocalAddr(); addr != nil {
			return addr
		}
	}
	return resumeAddr{}
}

func (c *transportConn) RemoteAddr() net.Addr {
	if a, ok := c.d.(interface{ RemoteAddr() net.Addr }); ok {
		if addr := a.RemoteAddr(); addr != nil {
			return addr
		}
	}
	return resumeAddr{}
}

func (c *transportConn) SetDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetDeadline(time.Time) error }); ok {
		return ds.SetDeadline(t)
	}
	return nil
}

func (c *transportConn) SetReadDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetReadDeadline(time.Time) error }); ok {
		return ds.SetReadDeadline(t)
	}
	return nil
}

func (c *transportConn) SetWriteDeadline(t time.Time) error {
	if ds, ok := c.d.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return ds.SetWriteDeadline(t)
	}
	return nil
}

// resumeAddr is a placeholder address for a transport whose endpoints are the
// resume engine's concern, not the caller's.
type resumeAddr struct{}

func (resumeAddr) Network() string { return "tunn" }
func (resumeAddr) String() string  { return "tunn" }

// quicPipe is a QUIC direct link: the stream carries the caller's end-to-end
// SSH bytes, the connection is closed with it. early is non-nil when the dial
// attempted 0-RTT resumption, in which case every operation goes through the
// link so a server-side rejection recovers transparently (see earlylink.go).
type quicPipe struct {
	st      *quic.Stream
	conn    *quic.Conn
	early   *earlyLink
	onWrite func() // test-only hook invoked before writing to the stream
	used    atomic.Bool

	onCloseOnce sync.Once
	onClose     func()

	bundleMu  sync.Mutex
	bundles   []*udpBundle
	localAddr string
	closed    bool
}

// ownBundle transfers ownership of b to p so b is torn down automatically when
// p.Close runs. If p is nil or already closed, b is closed immediately and
// ownBundle returns false.
func (p *quicPipe) ownBundle(b *udpBundle) bool {
	if b == nil {
		return p != nil
	}
	if p == nil {
		b.close()
		return false
	}
	p.bundleMu.Lock()
	if p.closed {
		p.bundleMu.Unlock()
		b.close()
		return false
	}
	p.bundles = append(p.bundles, b)
	p.bundleMu.Unlock()
	return true
}

func (p *quicPipe) bundleCount() int {
	if p == nil {
		return 0
	}
	p.bundleMu.Lock()
	n := len(p.bundles)
	p.bundleMu.Unlock()
	return n
}

func (p *quicPipe) currentLocalAddr() string {
	if p == nil {
		return ""
	}
	p.bundleMu.Lock()
	addr := p.localAddr
	p.bundleMu.Unlock()
	if addr != "" {
		return addr
	}
	if c := p.activeConn(); c != nil && c.LocalAddr() != nil {
		return c.LocalAddr().String()
	}
	return ""
}

func (p *quicPipe) setLocalAddr(addr string) {
	if p == nil || addr == "" {
		return
	}
	p.bundleMu.Lock()
	p.localAddr = addr
	p.bundleMu.Unlock()
}

func (p *quicPipe) Read(b []byte) (int, error) {
	p.used.Store(true)
	var (
		n   int
		err error
	)
	if p.early != nil {
		n, err = p.early.read(b)
	} else {
		n, err = p.st.Read(b)
	}
	// A QUIC application close with code 0 is the peer's normal end-of-stream
	// (both ends use it); read it as a clean EOF, not a failure.
	var ae *quic.ApplicationError
	if errors.As(err, &ae) && ae.ErrorCode == 0 {
		err = io.EOF
	}
	return n, err
}

func (p *quicPipe) Write(b []byte) (int, error) {
	p.used.Store(true)
	if p.onWrite != nil {
		p.onWrite()
	}
	if p.early != nil {
		return p.early.write(b)
	}
	return p.st.Write(b)
}

func (p *quicPipe) LocalAddr() net.Addr {
	if c := p.activeConn(); c != nil {
		return c.LocalAddr()
	}
	return resumeAddr{}
}

func (p *quicPipe) RemoteAddr() net.Addr {
	if c := p.activeConn(); c != nil {
		return c.RemoteAddr()
	}
	return resumeAddr{}
}

// SetDeadline forwards the deadline to the QUIC stream.
func (p *quicPipe) SetDeadline(t time.Time) error {
	if p.early != nil {
		return p.early.setDeadline(t)
	}
	return p.st.SetDeadline(t)
}

// SetReadDeadline forwards the read deadline to the QUIC stream.
func (p *quicPipe) SetReadDeadline(t time.Time) error {
	if p.early != nil {
		return p.early.setReadDeadline(t)
	}
	return p.st.SetReadDeadline(t)
}

// SetWriteDeadline forwards the write deadline to the QUIC stream.
func (p *quicPipe) SetWriteDeadline(t time.Time) error {
	if p.early != nil {
		return p.early.setWriteDeadline(t)
	}
	return p.st.SetWriteDeadline(t)
}

// CloseWrite half-closes the stream (OpenSSH's channel CloseWrite); QUIC's
// Stream.Close ends the write direction.
func (p *quicPipe) CloseWrite() error {
	p.used.Store(true)
	if p.early != nil {
		return p.early.closeWrite()
	}
	return p.st.Close()
}

// activeConn returns the live QUIC connection backing this pipe. When the dial
// attempted 0-RTT resumption, earlyLink may have transparently replaced the
// connection on 0-RTT rejection, so it is read under early.mu.
func (p *quicPipe) activeConn() *quic.Conn {
	if p == nil {
		return nil
	}
	if p.early != nil {
		p.early.mu.Lock()
		c := p.early.conn
		p.early.mu.Unlock()
		return c
	}
	return p.conn
}

// handshakeComplete reports whether the pipe's live QUIC connection has
// completed its TLS handshake. A 0-RTT DialEarly returns before any peer packet
// arrives, so callers use this to distinguish "peer never answered" from
// "handshake succeeded and a later stream exchange stalled".
func (p *quicPipe) handshakeComplete() bool {
	c := p.activeConn()
	return c != nil && c.ConnectionState().TLS.HandshakeComplete
}

// closeQUICStreamAndConn terminates both directions of st and closes conn
// promptly. For resume sessions, delivery of frameClose is confirmed by the
// session's peer-close wait before this teardown runs, so this function must
// not block abort paths.
func closeQUICStreamAndConn(st *quic.Stream, conn *quic.Conn) error {
	var err error
	if st != nil {
		st.CancelRead(0)
		_ = st.SetWriteDeadline(time.Now()) // wake a flow-control-blocked writer without resetting; buffered bytes stay queued
		err = st.Close()
	}
	if conn != nil {
		_ = conn.CloseWithError(0, "")
	}
	return err
}

// Close terminates both directions of the stream and the connection, so a
// blocked read against a stalled peer unblocks, and tears down any owned UDP
// bundles.
func (p *quicPipe) Close() error {
	var err error
	if !p.used.Load() {
		// Never emit STOP_SENDING / STREAM(FIN) on an unused stream: losing
		// race candidates open stream 0 before winner selection, and any
		// stream frame would wake AcceptStream on the node and consume the
		// one-time punch token needed by the winning connection.
		conn := p.conn
		if p.early != nil {
			p.early.mu.Lock()
			p.early.closed = true
			p.early.recoverCancel()
			conn = p.early.conn
			p.early.mu.Unlock()
		}
		if conn != nil {
			err = conn.CloseWithError(0, "")
		}
	} else if p.early != nil {
		err = p.early.close()
	} else {
		err = closeQUICStreamAndConn(p.st, p.conn)
	}
	if p.onClose != nil {
		p.onCloseOnce.Do(p.onClose)
	}
	p.bundleMu.Lock()
	p.closed = true
	bundles := p.bundles
	p.bundles = nil
	p.bundleMu.Unlock()
	for _, b := range bundles {
		b.close()
	}
	return err
}

var (
	_ net.Conn                        = (*directConn)(nil)
	_ net.Conn                        = (*resumeConn)(nil)
	_ net.Conn                        = (*transportConn)(nil)
	_ net.Conn                        = (*quicPipe)(nil)
	_ interface{ CloseWrite() error } = (*directConn)(nil)
	_ interface{ CloseWrite() error } = (*resumeConn)(nil)
)
