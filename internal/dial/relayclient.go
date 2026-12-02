package dial

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
)

// relaySetupTimeout bounds the relay connection setup — the TCP/SSH handshake
// in connect and the session open that follows it (NewSession, Start,
// OpenChannel). A black-holed path (what an interface change or airplane-mode
// window produces: no RST, just silence) would otherwise stall these on the
// long-lived runner context for the OS timeout, past the resume client's 10 s
// handshake deadline, so its retry loop could never make progress. The
// request/response exchanges keep their own, longer bounds (punchTimeout &c).
const relaySetupTimeout = 5 * time.Second

// RelayClientConfig configures the in-process RelayTransport. Relay is an ssh
// host (or host:port) reachable directly — the embedded app resolves it with
// plain DNS, not ~/.ssh/config — and Signer is the app's own SSH key (its
// Ed25519 identity from the Keychain), so the caller authenticates to the relay
// with no exec and no agent.
type RelayClientConfig struct {
	Relay   string              // relay ssh host (or host:port): "tunn.sh"
	User    string              // ssh user; the relay keys off the public key, not the name
	Target  string              // the node as named: "tunn.sh+gpu"
	Port    string              // inner ssh port (default "22")
	Signer  ssh.Signer          // the caller's key
	HostKey ssh.HostKeyCallback // relay host-key check; nil means "accept any" (the caller must pin)
}

// RelayClient is the embedded (in-process) RelayTransport. It speaks ssh to the
// relay with golang.org/x/crypto/ssh, so it works where there is no stock ssh
// to exec (a mobile/desktop app sandbox). It establishes one relay connection
// lazily and reuses it for the punch channel and the fallback stream, the way
// the desktop ControlMaster does.
//
// The connection is rebuilt when it dies. A network change (interface switch,
// airplane-mode window, relay restart) kills the cached TCP, and every later
// operation on that dead client fails — so without a rebuild the resume loop
// could never reattach. A connection-level failure drops the client (see
// invalidate) and the operation is retried once on a fresh connection. A
// healthy connection is kept, so one client still serves a whole session.
type RelayClient struct {
	cfg RelayClientConfig

	mu     sync.Mutex
	client *ssh.Client

	// resumeFallback is set by the runner when the node supports resume, so
	// DialRelay marks the target to open the resume stream kind.
	resumeFallback bool
}

// SetResumeFallback implements resumeFallbackTransport.
func (c *RelayClient) SetResumeFallback(v bool) { c.resumeFallback = v }

// NewRelayClient builds the in-process transport. A nil HostKey accepts any
// relay host key: the embedded app must supply a pinned callback (it already
// pins the relay as a trusted host) or this leg is unauthenticated.
func NewRelayClient(cfg RelayClientConfig) *RelayClient { return &RelayClient{cfg: cfg} }

func (c *RelayClient) addr() string {
	host, port := splitRelay(c.cfg.Relay)
	if port == "" {
		port = "22"
	}
	return net.JoinHostPort(host, port)
}

func (c *RelayClient) user() string {
	if c.cfg.User != "" {
		return c.cfg.User
	}
	return "tunn"
}

func (c *RelayClient) innerPort() uint32 {
	if p, err := strconv.Atoi(c.cfg.Port); err == nil && p > 0 {
		return uint32(p)
	}
	return 22
}

// connect returns the shared relay client, dialing it on first use so the
// handshake overlaps the caller's STUN gather (StartPunch is called first).
func (c *RelayClient) connect(ctx context.Context) (*ssh.Client, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client != nil {
		return c.client, nil
	}
	if c.cfg.Signer == nil {
		return nil, errors.New("relay: no caller key")
	}
	dctx, cancel := context.WithTimeout(ctx, relaySetupTimeout)
	defer cancel()
	conn, err := c.dial(dctx)
	if err != nil {
		return nil, err
	}
	// Bound the SSH handshake too: ssh.NewClientConn takes no context, and a
	// black-holed TCP never resets, so without a deadline it would stall for
	// the OS timeout. Clear it once the handshake is done, so the long-lived
	// connection is not killed by it later.
	_ = conn.SetDeadline(time.Now().Add(relaySetupTimeout))
	auth := &ssh.ClientConfig{
		User:            c.user(),
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(c.cfg.Signer)},
		HostKeyCallback: c.cfg.HostKey,
	}
	if auth.HostKeyCallback == nil {
		auth.HostKeyCallback = ssh.InsecureIgnoreHostKey()
	}
	sc, chans, reqs, err := ssh.NewClientConn(conn, c.addr(), auth)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	_ = conn.SetDeadline(time.Time{})
	c.client = ssh.NewClient(sc, chans, reqs)
	return c.client, nil
}

// dial opens the transport to the relay: a direct TCP :22 connection normally,
// or the relay's SSH-over-HTTPS :443 endpoint (M-ssh-443) when :22 is blocked
// (auto) or forced (always). The two paths hand the same net.Conn to
// ssh.NewClientConn, so everything above is identical.
func (c *RelayClient) dial(ctx context.Context) (net.Conn, error) {
	mode := dialSSH443Mode()
	url, hasURL := dialSSH443URL(c.cfg.Relay)
	if mode != "always" {
		var d net.Dialer
		conn, err := d.DialContext(ctx, "tcp", c.addr())
		if err == nil {
			return conn, nil
		}
		if mode == "off" || !hasURL {
			return nil, err
		}
		// auto, :22 unreachable: fall through to :443.
	}
	if !hasURL {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", c.addr())
	}
	if c.cfg.Signer == nil {
		return nil, errors.New("relay: no caller key for the :443 fallback")
	}
	return ssh443.DialURL(ctx, url, c.cfg.Signer)
}

// Close tears down the relay connection and every stream on it.
func (c *RelayClient) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client == nil {
		return nil
	}
	err := c.client.Close()
	c.client = nil
	return err
}

// errSessionAbandoned marks an operation cut short by our OWN teardown of its
// session — the watchdog closing it because the caller's context ended or the
// request's bound elapsed — as opposed to the relay connection dying. The two
// are indistinguishable to the read that fails, but only the second is grounds
// for dropping the cached client: the client is shared with the live fallback
// stream (and the punch channel), so dropping it over an abandoned request
// closes the caller's data stream out from under it.
var errSessionAbandoned = errors.New("tunn.sh: relay session abandoned by the caller")

// relayAfterArm is a test seam, nil in production: Relay calls it once the
// request's session watchdog is armed and before the request line is written, so
// a test can pin the interleaving in which the watchdog closes the session under
// a request that has not written yet — the abandonment that must not drop the
// shared connection.
var relayAfterArm func()

// relayConnDead reports whether err means the relay connection itself is gone —
// the connection-level failures a network change produces (EOF, a closed or
// reset TCP: "use of closed network connection", "broken pipe") — as opposed to
// a relay-level refusal, where the relay answered and the connection is
// healthy. Only the former may drop the cached connection: invalidating on a
// refusal would turn one offline node into a re-dial storm.
func relayConnDead(err error) bool {
	if err == nil {
		return false
	}
	// An abandoned session says nothing about the connection, whatever the read
	// reported. Checked before the heuristics below so the wrapped cause's text
	// is never re-read as a connection-level failure.
	if errors.Is(err, errSessionAbandoned) {
		return false
	}
	// The relay answered and refused the channel: the connection is fine.
	var oce *ssh.OpenChannelError
	if errors.As(err, &oce) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "use of closed network connection") ||
		strings.Contains(msg, "broken pipe") ||
		strings.Contains(msg, "connection reset by peer")
}

// drop closes the cached relay client if it is still cl, and clears it so the
// next operation reaches dial() and connects again. The pointer check keeps a
// concurrent operation that already dialed a fresh client from closing it out
// from under the caller.
func (c *RelayClient) drop(cl *ssh.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.client == cl {
		_ = cl.Close()
		c.client = nil
	}
}

// invalidate drops the cached connection when an operation failed with a
// connection-level error. A relay-level refusal (a healthy connection) is left
// in place.
func (c *RelayClient) invalidate(cl *ssh.Client, err error) {
	if cl != nil && relayConnDead(err) {
		c.drop(cl)
	}
}

// setup runs one connection-touching setup step (NewSession, Start,
// OpenChannel) against the shared connection under relaySetupTimeout, so a
// stalled connection fails fast instead of pinning the caller past its own
// handshake deadline. A timeout drops the connection so the next call reaches
// dial(); a connection-level error drops it too. A relay-level refusal passes
// through with the connection kept.
//
// A step cut short by the CALLER's context ending is neither: it is an
// abandoned request (the race moved on to another path, or `probeUpgrade` gave
// up on a background probe), and the connection it is running on is shared with
// the live fallback stream, so dropping it would close that stream out from
// under the caller. Only the setup bound's own expiry drops.
func setup[T any](c *RelayClient, ctx context.Context, cl *ssh.Client, fn func() (T, error)) (T, error) {
	// The caller already abandoned this request: do not start the step at all.
	// Launching fn here would race it against ctx.Done and, losing that race,
	// leak whatever fn opened (a session with a live watchdog goroutine) — the
	// abandoned StartPunch case. Checking first makes the abandonment
	// deterministic: nothing is opened, so nothing is left to close.
	if err := ctx.Err(); err != nil {
		var zero T
		return zero, err
	}
	sctx, cancel := context.WithTimeout(ctx, relaySetupTimeout)
	defer cancel()
	type outcome struct {
		v   T
		err error
	}
	ch := make(chan outcome, 1)
	go func() {
		v, err := fn()
		ch <- outcome{v, err}
	}()
	select {
	case o := <-ch:
		if o.err != nil {
			c.invalidate(cl, o.err)
		}
		return o.v, o.err
	case <-sctx.Done():
		// The caller's context ending means this request was abandoned, not
		// that the connection stalled: keep the shared client (see this
		// function's comment).
		if ctx.Err() == nil {
			c.drop(cl)
		}
		var zero T
		return zero, sctx.Err()
	}
}

// setupStep is setup for a connection-touching step that returns only an error
// (sess.Start).
func (c *RelayClient) setupStep(ctx context.Context, cl *ssh.Client, fn func() error) error {
	_, err := setup(c, ctx, cl, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

// withRelay returns the shared relay connection and runs fn against it. When fn
// fails with a connection-level error the dead connection is dropped and fn is
// given one chance on a freshly dialed one, so a single operation survives the
// network blip that killed the cached connection — the recovery the embedded
// GUI transport needs and the desktop ControlMaster gets for free. A
// relay-level refusal is returned as-is, leaving the healthy connection in
// place.
func withRelay[T any](c *RelayClient, ctx context.Context, fn func(cl *ssh.Client) (T, error)) (T, error) {
	cl, err := c.connect(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	v, err := fn(cl)
	if err == nil || !relayConnDead(err) {
		return v, err
	}
	c.drop(cl)
	cl, err = c.connect(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	return fn(cl)
}

// StartPunch begins the punch signaling channel: an ssh session on the relay
// running `punch <target>`. The relay proxies its bytes to the node's
// StreamPunch.
//
// It returns an async handle as soon as the session open is *launched*, without
// waiting for the TCP dial, SSH handshake, NewSession or Start to finish, so
// the caller can overlap that relay setup with its own local STUN gather (the
// RelayTransport contract). Any setup failure — a dial error or a relay
// refusal — surfaces verbatim from the handle's Exchange, preserving the
// definitiveRefusal and relay-fallback semantics the caller relies on.
func (c *RelayClient) StartPunch(ctx context.Context) (RelayPunch, error) {
	sctx, cancel := context.WithCancel(ctx)
	ap := &asyncPunch{cancel: cancel, ready: make(chan struct{})}
	go func() {
		p, err := withRelay(c, sctx, func(cl *ssh.Client) (RelayPunch, error) {
			sess, err := setup(c, sctx, cl, cl.NewSession)
			if err != nil {
				return nil, err
			}
			stdin, err := setup(c, sctx, cl, sess.StdinPipe)
			if err != nil {
				_ = sess.Close()
				return nil, err
			}
			stdout, err := setup(c, sctx, cl, sess.StdoutPipe)
			if err != nil {
				_ = sess.Close()
				return nil, err
			}
			errb := &syncBuffer{}
			sess.Stderr = errb
			if err := c.setupStep(sctx, cl, func() error { return sess.Start("punch " + c.cfg.Target) }); err != nil {
				_ = sess.Close()
				return nil, err
			}
			p := &sessionPunch{sess: sess, stdin: stdin, stdout: stdout, errb: errb, done: make(chan struct{})}
			// Bound the exchange: a node that never answers must not pin the session.
			go func() {
				t := time.NewTimer(punchTimeout)
				defer t.Stop()
				select {
				case <-sctx.Done():
					_ = sess.Close()
				case <-t.C:
					_ = sess.Close()
				case <-p.done:
				}
			}()
			return p, nil
		})
		ap.finish(p, err)
	}()
	return ap, nil
}

// errPunchClosed is returned by an asyncPunch handle used after it was closed:
// the caller abandoned the punch before its relay session was ready.
var errPunchClosed = errors.New("tunn.sh: relay punch closed before use")

// asyncPunch is a punch channel whose relay setup (dial, handshake, session
// open) runs in the background, so StartPunch can return before that setup
// finishes — the overlap the caller's STUN gather needs. Exchange waits for the
// setup to conclude and then delegates to the opened session; Close abandons a
// setup still in flight without dropping the shared *ssh.Client.
type asyncPunch struct {
	cancel context.CancelFunc

	// ready is closed once the background setup has concluded (punch/err set).
	ready chan struct{}

	mu       sync.Mutex
	punch    RelayPunch
	err      error
	closed   bool
	finished bool
}

// finish records the background setup's outcome and releases any Exchange
// waiting on it. When the handle was already closed while setup was still
// running, the session it produced is closed here, so an abandoned StartPunch
// leaks neither an SSH session nor its watchdog goroutine.
func (a *asyncPunch) finish(p RelayPunch, err error) {
	a.mu.Lock()
	a.punch, a.err, a.finished = p, err, true
	closeIt := a.closed && p != nil
	a.mu.Unlock()
	if closeIt {
		_ = p.Close()
	}
	close(a.ready)
}

func (a *asyncPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	<-a.ready
	a.mu.Lock()
	p, err, closed := a.punch, a.err, a.closed
	a.mu.Unlock()
	if err != nil {
		return proto.PunchResp{}, err
	}
	if closed || p == nil {
		return proto.PunchResp{}, errPunchClosed
	}
	return p.Exchange(req)
}

func (a *asyncPunch) Close() error {
	// Cancel the child context so a setup still in flight stops promptly. The
	// shared *ssh.Client is kept: setup treats a caller cancellation as an
	// abandonment, not a dead connection (see errSessionAbandoned).
	a.cancel()
	a.mu.Lock()
	a.closed = true
	p, finished := a.punch, a.finished
	a.mu.Unlock()
	if finished {
		// The background setup already concluded: we own the session.
		if p != nil {
			return p.Close()
		}
		return nil
	}
	// Still in flight: the background setup owns the session and finish closes
	// it once its outcome is known.
	return nil
}

// sessionPunch is one live punch session on the in-process relay client.
type sessionPunch struct {
	sess   *ssh.Session
	stdin  io.WriteCloser
	stdout io.Reader
	errb   *syncBuffer
	done   chan struct{}
	closed sync.Once
}

func (p *sessionPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	if err := proto.WritePunchLine(p.stdin, req); err != nil {
		return proto.PunchResp{}, err
	}
	_ = p.stdin.Close()
	var resp proto.PunchResp
	err := proto.ReadPunchLine(p.stdout, &resp)
	if err != nil {
		if msg := strings.TrimSpace(p.errb.String()); msg != "" {
			return resp, errors.New(msg)
		}
	}
	return resp, err
}

func (p *sessionPunch) Close() error {
	p.closed.Do(func() { close(p.done) })
	_ = p.stdin.Close()
	return p.sess.Close()
}

// Relay runs the in-room peer-relay signaling on the existing relay
// connection: an ssh session running `relay <target>`, carrying one RelayReq
// and one RelayResp line. It reuses the connection StartPunch and DialRelay
// share, so it costs no extra SSH handshake.
func (c *RelayClient) Relay(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error) {
	return withRelay(c, ctx, func(cl *ssh.Client) (proto.RelayResp, error) {
		sess, err := setup(c, ctx, cl, cl.NewSession)
		if err != nil {
			return proto.RelayResp{}, err
		}
		defer sess.Close()
		stdin, err := setup(c, ctx, cl, sess.StdinPipe)
		if err != nil {
			return proto.RelayResp{}, err
		}
		stdout, err := setup(c, ctx, cl, sess.StdoutPipe)
		if err != nil {
			return proto.RelayResp{}, err
		}
		errb := &syncBuffer{}
		sess.Stderr = errb
		if err := c.setupStep(ctx, cl, func() error { return sess.Start("relay " + c.cfg.Target) }); err != nil {
			return proto.RelayResp{}, err
		}
		// Bound the exchange: a node that never answers must not pin the session.
		done := make(chan struct{})
		// abandoned records that the watchdog below is about to close the
		// session itself (the caller's context ended — the race moved on to
		// another path — or the bound elapsed). The read then fails on that
		// local teardown, which is not evidence about the shared connection:
		// dropping the client over it would kill the fallback stream the
		// caller just won on the very same client.
		var abandoned atomic.Bool
		go func() {
			t := time.NewTimer(relaySignalTimeout)
			defer t.Stop()
			select {
			case <-ctx.Done():
				abandoned.Store(true)
				_ = sess.Close()
			case <-t.C:
				abandoned.Store(true)
				_ = sess.Close()
			case <-done:
			}
		}()
		if relayAfterArm != nil {
			relayAfterArm()
		}
		var resp proto.RelayResp
		if werr := proto.WriteRelayLine(stdin, req); werr != nil {
			close(done)
			if abandoned.Load() {
				// The watchdog closed this session under the write: our own
				// teardown, not a dead relay connection — dropping the shared
				// client here would close the fallback stream the caller won on
				// (see errSessionAbandoned).
				return resp, fmt.Errorf("%w: %v", errSessionAbandoned, werr)
			}
			c.invalidate(cl, werr)
			return resp, werr
		}
		_ = stdin.Close()
		err = proto.ReadRelayLine(stdout, &resp)
		close(done)
		if err != nil {
			// A reason on stderr means the relay answered and refused on a
			// healthy connection: surface it without dropping the connection.
			if msg := strings.TrimSpace(errb.String()); msg != "" {
				return resp, errors.New(msg)
			}
			if abandoned.Load() {
				return resp, fmt.Errorf("%w: %v", errSessionAbandoned, err)
			}
			c.invalidate(cl, err)
		}
		return resp, err
	})
}

// directTCPIP is the direct-tcpip channel payload the relay's handleDirectTCPIP
// decodes (`ssh -W` sends the same struct), addressed at the node's name.
type directTCPIP struct {
	DestAddr   string
	DestPort   uint32
	OriginAddr string
	OriginPort uint32
}

// DialRelay opens the relay fallback stream: a direct-tcpip channel to the
// target's inner ssh port. OpenChannel returns only once the relay has accepted
// the channel, which it does only after the node stream is open, so a returned
// stream is a ready path.
func (c *RelayClient) DialRelay(ctx context.Context) (duplex, error) {
	return withRelay(c, ctx, func(cl *ssh.Client) (duplex, error) {
		dest := c.cfg.Target
		if c.resumeFallback {
			dest = proto.ResumeTargetPrefix + dest
		}
		payload := ssh.Marshal(directTCPIP{
			DestAddr:   dest,
			DestPort:   c.innerPort(),
			OriginAddr: "127.0.0.1",
		})
		type opened struct {
			ch   ssh.Channel
			reqs <-chan *ssh.Request
		}
		oc, err := setup(c, ctx, cl, func() (opened, error) {
			ch, reqs, err := cl.OpenChannel("direct-tcpip", payload)
			return opened{ch: ch, reqs: reqs}, err
		})
		if err != nil {
			return nil, err
		}
		go ssh.DiscardRequests(oc.reqs)
		return &channelPipe{ch: oc.ch}, nil
	})
}

// channelPipe adapts an ssh.Channel (which has a half-close) to duplex.
type channelPipe struct{ ch ssh.Channel }

func (p *channelPipe) Read(b []byte) (int, error)  { return p.ch.Read(b) }
func (p *channelPipe) Write(b []byte) (int, error) { return p.ch.Write(b) }
func (p *channelPipe) CloseWrite() error           { return p.ch.CloseWrite() }
func (p *channelPipe) Close() error                { return p.ch.Close() }

// Resolve runs `resolve <target>` on the shared relay connection and decodes
// the one JSON line. A relay that exits with a reason on stderr (an unknown,
// offline or denied target) surfaces that message as the error.
func (c *RelayClient) Resolve(ctx context.Context) (proto.ResolveInfo, error) {
	return withRelay(c, ctx, func(cl *ssh.Client) (proto.ResolveInfo, error) {
		sess, err := setup(c, ctx, cl, cl.NewSession)
		if err != nil {
			return proto.ResolveInfo{}, err
		}
		defer sess.Close()
		errb := &syncBuffer{}
		sess.Stderr = errb
		// Bound the exchange: a relay that never answers must not pin the session.
		done := make(chan struct{})
		// See Relay: a session this watchdog closed is an abandoned request,
		// not evidence that the shared connection died.
		var abandoned atomic.Bool
		go func() {
			t := time.NewTimer(resolveTimeout)
			defer t.Stop()
			select {
			case <-ctx.Done():
				abandoned.Store(true)
				_ = sess.Close()
			case <-t.C:
				abandoned.Store(true)
				_ = sess.Close()
			case <-done:
			}
		}()
		out, err := sess.Output("resolve " + c.cfg.Target)
		close(done)
		if err != nil {
			// A stderr reason is a relay-level refusal on a healthy connection.
			if msg := strings.TrimSpace(errb.String()); msg != "" {
				return proto.ResolveInfo{}, errors.New(msg)
			}
			if abandoned.Load() {
				return proto.ResolveInfo{}, fmt.Errorf("%w: %v", errSessionAbandoned, err)
			}
			c.invalidate(cl, err)
			return proto.ResolveInfo{}, err
		}
		var info proto.ResolveInfo
		if err := json.Unmarshal(bytes.TrimSpace(out), &info); err != nil {
			return proto.ResolveInfo{}, err
		}
		return info, nil
	})
}

// DialDiag opens the relay diagnostic session (`diag <target>`) on the shared
// relay connection and returns its stdin/stdout as a duplex.
func (c *RelayClient) DialDiag(ctx context.Context) (DiagStream, error) {
	return withRelay(c, ctx, func(cl *ssh.Client) (DiagStream, error) {
		sess, err := setup(c, ctx, cl, cl.NewSession)
		if err != nil {
			return nil, err
		}
		stdin, err := setup(c, ctx, cl, sess.StdinPipe)
		if err != nil {
			_ = sess.Close()
			return nil, err
		}
		stdout, err := setup(c, ctx, cl, sess.StdoutPipe)
		if err != nil {
			_ = sess.Close()
			return nil, err
		}
		errb := &syncBuffer{}
		sess.Stderr = errb
		if err := c.setupStep(ctx, cl, func() error { return sess.Start("diag " + c.cfg.Target) }); err != nil {
			_ = sess.Close()
			return nil, err
		}
		return &sessionDiag{sess: sess, stdin: stdin, stdout: stdout, errb: errb}, nil
	})
}

// sessionDiag is one live diagnostic session on the in-process relay client.
type sessionDiag struct {
	sess   *ssh.Session
	stdin  io.WriteCloser
	stdout io.Reader
	errb   *syncBuffer
}

func (d *sessionDiag) Read(b []byte) (int, error)  { return d.stdout.Read(b) }
func (d *sessionDiag) Write(b []byte) (int, error) { return d.stdin.Write(b) }
func (d *sessionDiag) CloseWrite() error           { return d.stdin.Close() }
func (d *sessionDiag) Close() error                { return d.sess.Close() }
func (d *sessionDiag) Reason() string              { return strings.TrimSpace(d.errb.String()) }
