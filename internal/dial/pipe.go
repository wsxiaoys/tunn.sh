package dial

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/resume"
)

// pipe copies the caller's stdin/stdout to the winning path until the remote
// side closes or ctx is canceled. It does not wait for the stdin copy
// goroutine after remote EOF: on an abrupt disconnect (e.g. revocation),
// OpenSSH will not close stdin until the ProxyCommand exits and closes stdout.
func (r *runner) pipe(ctx context.Context, w *winner) error {
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-ctx.Done():
			_ = w.rw.Close()
		case <-done:
		}
	}()
	go func() {
		_, _ = io.Copy(w.rw, r.cfg.Stdin)
		_ = w.rw.CloseWrite()
	}()
	_, err := io.Copy(r.cfg.Stdout, w.rw)
	// A QUIC application close with code 0 is the peer's normal end-of-stream
	// (both ends use it); read it as a clean EOF, not a failure.
	var ae *quic.ApplicationError
	if errors.As(err, &ae) && ae.ErrorCode == 0 {
		err = nil
	}
	_ = w.rw.Close()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

// ── resume (transport-agnostic session survival) ─────────────────────────────

// pipeResume holds the caller's stdio with a resume.Client so the inner SSH
// session survives a transport drop. The first dial hands the already-raced
// winner to the client; every later dial re-punches and re-races, so the session
// can migrate across transports (LAN QUIC ↔ WAN QUIC ↔ relay) without the
// OpenSSH on the far end noticing. The session id, buffers and reattach HMAC
// live in the client/node resume engines; the relay stays a blind forwarder.
//
// carry is the Relay-First carryover channel (see relayfirst.go): when the race
// landed on the relay with a direct-wan attempt still in flight, a non-nil carry
// is drained after Ready() and its settled winner is swapped in with zero
// interruption. A nil carry (the sequential race, or a non-punchable node)
// leaves the background upgrade loop to find a better path on its own schedule.
func (r *runner) pipeResume(ctx context.Context, w *winner, carry <-chan *winner) error {
	rctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var mu sync.Mutex
	first := true
	dial := func() (net.Conn, error) {
		mu.Lock()
		if first {
			first = false
			mu.Unlock()
			return newTransportConn(w.rw), nil
		}
		mu.Unlock()
		return r.redial(rctx)
	}

	r.setRouteKind(w.kind)
	rcfg := resume.ClientDefaults()
	if r.cfg.PingInterval > 0 && r.cfg.PingInterval < rcfg.DeadTimeout {
		rcfg.PingInterval = r.cfg.PingInterval
	}
	rcfg.OnRTT = r.reportLiveRTT
	rcfg.HedgeDial = func(hctx context.Context) (net.Conn, func(), error) {
		dctx, hcancel := context.WithCancel(rctx)
		defer hcancel()
		stop := context.AfterFunc(hctx, hcancel)
		defer stop()
		return r.hedgeDial(dctx)
	}
	if onReconnect := r.cfg.OnReconnect; onReconnect != nil {
		rcfg.OnReconnect = func(st resume.ReconnectState) {
			if rctx.Err() != nil {
				return
			}
			onReconnect(ReconnectStatus{
				Phase:   st.Phase,
				Attempt: st.Attempt,
				LastErr: st.LastErr,
			})
		}
	}
	cl, err := resume.NewClient(dial, rcfg)
	if err != nil {
		_ = w.rw.Close()
		return err
	}
	done := make(chan error, 1)
	go func() { done <- cl.Run(rctx) }()

	select {
	case <-cl.Ready():
	case rerr := <-done:
		return rerr
	case <-ctx.Done():
		return ctx.Err()
	}

	// Record the tier and active direct link before starting the network-change
	// watcher and upgrade loop so an immediate path change sees the live state.
	r.setPathTier(tierForKind(w.kind))
	r.setActiveDirect(w)
	if w.rttPending && tierForKind(w.kind) == pathDirect {
		if rtt, ok := cl.LastRTT(); ok && rtt > 0 {
			r.observeDirectRTT(rtt)
		}
	}
	defer r.clearActiveDirect()

	// A userspace network change or a wake from sleep can strand the live
	// transport on a dead path: watch for one and try 1-RTT QUIC active
	// migration (when direct) or probe the transport at once, so Run redials
	// within the probe window instead of waiting the full DeadTimeout.
	go r.probeOnNetworkChange(rctx, cl)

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
			} else {
				r.detachAt.CompareAndSwap(0, time.Now().UnixNano())
			}
			if onLink == nil {
				return
			}
			linkMu.Lock()
			defer linkMu.Unlock()
			if rctx.Err() != nil {
				return
			}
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
				return
			}
			if lastUp == up {
				return
			}
			lastUp = up
			onLink(up)
		}
		cl.OnTransport(emitLink)
		defer cl.OnTransport(nil)
	}

	// Always run the background path upgrade: a session that lands on direct
	// stays idle, one on peer-relay upgrades to direct when it appears, and a
	// later fall back to the relay re-arms the probe (redial kicks it).
	r.startUpgradeWithCarry(rctx, cl, carry)

	// End the session if the caller's context is cancelled, so the byte pipe
	// and Run unblock instead of lingering on an idle-but-live transport.
	go func() {
		<-ctx.Done()
		_ = cl.Close()
	}()

	// The read side drives termination: when the node closes the session (the
	// inner sshd exits) the stream reads EOF and we return, without joining the
	// stdin copy goroutine — OpenSSH does not close its stdin until this
	// ProxyCommand exits, so joining it would deadlock. A local stdin EOF is not
	// a session end (the half-close rides the inner SSH protocol, not the
	// transport), so the goroutine simply stops copying.
	go func() { _, _ = io.Copy(cl.Conn(), r.cfg.Stdin) }()
	_, cerr := io.Copy(r.cfg.Stdout, cl.Conn())
	cl.OnTransport(nil)
	_ = cl.Close()
	return cerr
}

// transportConn adapts a raced duplex path to net.Conn for the resume engine,
// which owns a transport as an opaque net.Conn. Deadlines are forwarded to the
// underlying path when it supports them (a QUIC stream and an ssh child's
// pipes do), so the resume handshake timeout is enforced on every transport.
type transportConn struct{ d duplex }

func newTransportConn(d duplex) *transportConn { return &transportConn{d: d} }

func (c *transportConn) Read(b []byte) (int, error)  { return c.d.Read(b) }
func (c *transportConn) Write(b []byte) (int, error) { return c.d.Write(b) }
func (c *transportConn) Close() error                { return c.d.Close() }
func (c *transportConn) CloseWrite() error           { return c.d.CloseWrite() }
func (c *transportConn) LocalAddr() net.Addr         { return resumeAddr{} }
func (c *transportConn) RemoteAddr() net.Addr        { return resumeAddr{} }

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
	st    *quic.Stream
	conn  *quic.Conn
	early *earlyLink
}

func (p *quicPipe) Read(b []byte) (int, error) {
	if p.early != nil {
		return p.early.read(b)
	}
	return p.st.Read(b)
}

func (p *quicPipe) Write(b []byte) (int, error) {
	if p.early != nil {
		return p.early.write(b)
	}
	return p.st.Write(b)
}

// SetDeadline forwards the resume handshake deadline to the QUIC stream.
func (p *quicPipe) SetDeadline(t time.Time) error {
	if p.early != nil {
		return p.early.setDeadline(t)
	}
	return p.st.SetDeadline(t)
}

// CloseWrite half-closes the stream (OpenSSH's channel CloseWrite); QUIC's
// Stream.Close ends the write direction.
func (p *quicPipe) CloseWrite() error {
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

// Close terminates both directions of the stream and the connection, so a
// blocked read against a stalled peer unblocks.
func (p *quicPipe) Close() error {
	if p.early != nil {
		return p.early.close()
	}
	p.st.CancelRead(0)
	err := p.st.Close()
	_ = p.conn.CloseWithError(0, "")
	return err
}

// relayPipe is the `ssh -W` fallback: the process's stdout is the read side and
// its stdin the write side. br is a buffered reader so the readiness peek's
// bytes are not lost (io.Copy emits them first). rd is the raw stdout, so the
// resume engine's handshake deadline can be set on the child's pipe; it is an
// explicit os.Pipe read end (not cmd.StdoutPipe) so the child's reaper never
// closes it, and Close closes it here.
type relayPipe struct {
	br     *bufio.Reader
	w      io.WriteCloser
	rd     io.ReadCloser
	proc   *process
	waited <-chan struct{}
}

func (p *relayPipe) Read(b []byte) (int, error)  { return p.br.Read(b) }
func (p *relayPipe) Write(b []byte) (int, error) { return p.w.Write(b) }
func (p *relayPipe) CloseWrite() error           { return p.w.Close() }
func (p *relayPipe) Close() error {
	err := p.w.Close()
	if p.proc != nil {
		p.proc.Kill()
	}
	if p.rd != nil {
		_ = p.rd.Close()
	}
	return err
}

// SetDeadline forwards the resume handshake deadline to the ssh child's pipes,
// so a relay that accepts the connection but never speaks does not stall the
// handshake until the OS gives up.
func (p *relayPipe) SetDeadline(t time.Time) error {
	_ = p.SetReadDeadline(t)
	return p.SetWriteDeadline(t)
}

func (p *relayPipe) SetReadDeadline(t time.Time) error {
	if d, ok := p.rd.(interface{ SetReadDeadline(time.Time) error }); ok {
		return d.SetReadDeadline(t)
	}
	return nil
}

func (p *relayPipe) SetWriteDeadline(t time.Time) error {
	if d, ok := p.w.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return d.SetWriteDeadline(t)
	}
	return nil
}
