package dial

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/resume"
)

// pipe copies the caller's stdin/stdout to the winning path until the remote
// side closes. It does not wait for the stdin copy goroutine after remote EOF:
// on an abrupt disconnect (e.g. revocation), OpenSSH will not close stdin until
// the ProxyCommand exits and closes stdout.
func (r *runner) pipe(w *winner) error {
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
	return err
}

// ── resume (transport-agnostic session survival) ─────────────────────────────

// pipeResume holds the caller's stdio with a resume.Client so the inner SSH
// session survives a transport drop. The first dial hands the already-raced
// winner to the client; every later dial re-punches and re-races, so the session
// can migrate across transports (LAN QUIC ↔ WAN QUIC ↔ relay) without the
// OpenSSH on the far end noticing. The session id, buffers and reattach HMAC
// live in the client/node resume engines; the relay stays a blind forwarder.
func (r *runner) pipeResume(ctx context.Context, w *winner) error {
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

	cl, err := resume.NewClient(dial, resume.ClientDefaults())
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

	// A userspace network change or a wake from sleep can strand the live
	// transport on a dead path: watch for one and probe the transport at once,
	// so Run redials within the probe window instead of waiting the full
	// DeadTimeout.
	go r.probeOnNetworkChange(rctx, cl)

	// Report the link state to the caller for the life of the session. It is
	// started only now, after Ready(): before that the session is still being
	// established and the caller shows its own "connecting" state, so a
	// not-yet-up transport must not be reported as a drop.
	go r.watchLink(rctx, cl)

	// Always run the background path upgrade: a session that lands on direct
	// stays idle, one on peer-relay upgrades to direct when it appears, and a
	// later fall back to the relay re-arms the probe (redial kicks it). Record
	// the tier the session actually landed on first.
	r.setPathTier(tierForKind(w.kind))
	r.startUpgrade(rctx, cl)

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
	br   *bufio.Reader
	w    io.WriteCloser
	rd   io.ReadCloser
	proc *process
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

// ── demux views ─────────────────────────────────────────────────────────────

// stunConn is the STUN client's view of the caller's shared UDP socket. The raw
// socket now belongs to quic.Transport, so reads come from the non-QUIC channel
// that readNonQUIC fills and writes go through the transport (tr.WriteTo); this
// lets the STUN client gather on the same NAT mapping QUIC uses without either
// reading the other's datagrams. It satisfies stun.PacketConn.
type stunConn struct {
	tr     *quic.Transport
	ch     chan datagram
	closed <-chan struct{}

	mu       sync.Mutex
	deadline time.Time
}

func (c *stunConn) ReadFrom(p []byte) (int, net.Addr, error) {
	c.mu.Lock()
	dl := c.deadline
	c.mu.Unlock()
	var timeout <-chan time.Time
	if !dl.IsZero() {
		t := time.NewTimer(time.Until(dl))
		defer t.Stop()
		timeout = t.C
	}
	select {
	case d := <-c.ch:
		n := copy(p, d.data)
		return n, d.addr, nil
	case <-timeout:
		return 0, nil, os.ErrDeadlineExceeded
	case <-c.closed:
		return 0, nil, net.ErrClosed
	}
}

func (c *stunConn) WriteTo(p []byte, addr net.Addr) (int, error) { return c.tr.WriteTo(p, addr) }

func (c *stunConn) Close() error { return nil } // the shared socket is closed by runner

func (c *stunConn) LocalAddr() net.Addr { return c.tr.Conn.LocalAddr() }

func (c *stunConn) SetDeadline(t time.Time) error { return c.SetReadDeadline(t) }

func (c *stunConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.deadline = t
	c.mu.Unlock()
	return nil
}

func (c *stunConn) SetWriteDeadline(time.Time) error { return nil }
