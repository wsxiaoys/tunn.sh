package dial

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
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
	Relay      string              // relay ssh host (or host:port): "tunn.sh"
	User       string              // ssh user; the relay keys off the public key, not the name
	Target     string              // the node as named: "gpu.tunn"
	Port       string              // inner ssh port (default "22")
	Signer     ssh.Signer          // the caller's key
	HostKey    ssh.HostKeyCallback // relay host-key check; nil means "accept any" (the caller must pin)
	HostKeyPin string              // canonical identity of the pinned relay host key (e.g. ssh.FingerprintSHA256); discriminates pool entries

	// Pool supplies the shared relay connections. Nil selects
	// DefaultRelayPool(), so every RelayClient in the process with the same
	// (relay, user, key, pin) shares one warm *ssh.Client. A private pool is
	// for tests that need isolation.
	Pool *RelayPool

	// punchTimeout overrides the per-attempt punch signaling timeout in tests
	// (0 defaults to punchTimeout).
	punchTimeout time.Duration

	// dialTCP overrides the direct TCP :22 dialer in tests (nil uses net.Dialer).
	dialTCP func(ctx context.Context, addr string) (net.Conn, error)
}

// RelayClient is the embedded (in-process) RelayTransport. It speaks ssh to the
// relay with golang.org/x/crypto/ssh, so it works where there is no stock ssh
// to exec (a mobile/desktop app sandbox). Its connection comes from a
// RelayPool, so concurrent clients for different targets — and the SOCKS dialer
// and the room-info lookup — share one warm relay *ssh.Client instead of a full
// TCP + SSH handshake apiece, and the signaling ops (punch/relay/resolve) ride
// one multiplexed `signal` stream on it. This is the embedded equivalent of the
// desktop ControlMaster plus persistent `_signal` proxy.
//
// The connection is rebuilt when it dies. A network change (interface switch,
// airplane-mode window, relay restart) kills the cached TCP, and every later
// operation on that dead client fails — so without a rebuild the resume loop
// could never reattach. A connection-level failure drops the pooled client (see
// invalidate) and the operation is retried once on a fresh connection. A healthy
// connection is kept, so one client still serves a whole session.
type RelayClient struct {
	cfg     RelayClientConfig
	key     string
	unkeyed bool

	// resumeFallback is set by the runner when the node supports resume, so
	// DialRelay marks the target to open the resume stream kind.
	resumeFallback atomic.Bool
}

// SetResumeFallback implements resumeFallbackTransport.
func (c *RelayClient) SetResumeFallback(v bool) { c.resumeFallback.Store(v) }

// RetireStalePool implements stalePoolRetirer: it retires this client's cached
// pooled connection when it predates before, without cancelling in-flight dials
// or affecting other pool keys. Active streams on the retired connection keep
// running until they close or detach on their own.
func (c *RelayClient) RetireStalePool(before time.Time) {
	if c.cfg.Pool != nil {
		c.cfg.Pool.retireStale(c.key, before)
	}
}

// NewRelayClient builds the in-process transport. A nil HostKey accepts any
// relay host key: the embedded app must supply a pinned callback (it already
// pins the relay as a trusted host) or this leg is unauthenticated.
func NewRelayClient(cfg RelayClientConfig) *RelayClient {
	if cfg.Pool == nil {
		cfg.Pool = DefaultRelayPool()
	}
	return &RelayClient{
		cfg:     cfg,
		key:     relayPoolKey(cfg),
		unkeyed: hasUnkeyedHostKey(cfg),
	}
}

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

// connect returns the shared relay connection from the pool, dialing it on
// first use so the handshake overlaps the caller's STUN gather (StartPunch is
// called first).
func (c *RelayClient) connect(ctx context.Context) (*relayConn, error) {
	return c.cfg.Pool.get(ctx, c.cfg, c.key)
}

// dialRelayClient opens one relay *ssh.Client for cfg — the pool's dial path,
// shared by every RelayClient keyed to the same (relay, user, key, pin) — and
// returns the server's observed/verified host key in authorized_keys form.
func dialRelayClient(ctx context.Context, cfg RelayClientConfig) (*ssh.Client, string, error) {
	tmp := &RelayClient{cfg: cfg}
	if cfg.Signer == nil {
		return nil, "", errors.New("relay: no caller key")
	}
	dctx, cancel := context.WithTimeout(ctx, relaySetupTimeout)
	defer cancel()
	conn, err := tmp.dial(dctx)
	if err != nil {
		return nil, "", err
	}
	// Bound the SSH handshake too: ssh.NewClientConn takes no context, and a
	// black-holed TCP never resets, so without a deadline it would stall for
	// the OS timeout. Clear it once the handshake is done, so the long-lived
	// connection is not killed by it later.
	_ = conn.SetDeadline(time.Now().Add(relaySetupTimeout))
	stop := context.AfterFunc(dctx, func() {
		_ = conn.Close()
	})
	var observedHostKey string
	verify := cfg.HostKey
	auth := &ssh.ClientConfig{
		User: tmp.user(),
		Auth: []ssh.AuthMethod{ssh.PublicKeys(cfg.Signer)},
		HostKeyCallback: func(hostname string, remote net.Addr, key ssh.PublicKey) error {
			if verify != nil {
				if err := verify(hostname, remote, key); err != nil {
					return err
				}
			}
			if key != nil {
				observedHostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
			}
			return nil
		},
	}
	sc, chans, reqs, err := ssh.NewClientConn(conn, tmp.addr(), auth)
	if !stop() {
		if sc != nil {
			_ = sc.Close()
		}
		_ = conn.Close()
		if dctx.Err() != nil {
			return nil, "", dctx.Err()
		}
		return nil, "", err
	}
	if err != nil {
		_ = conn.Close()
		return nil, "", err
	}
	_ = conn.SetDeadline(time.Time{})
	return ssh.NewClient(sc, chans, reqs), observedHostKey, nil
}

// ssh443AutoHeadStart is how long RelayClient.dial gives direct TCP :22 before
// starting the :443 WebSocket fallback concurrently in auto mode. If :22 fails
// immediately (e.g. RST / connection refused), :443 starts at once; if :22 is
// silently blackholed, :443 still connects well within relaySetupTimeout.
var ssh443AutoHeadStart = 250 * time.Millisecond

func (c *RelayClient) dialTCP(ctx context.Context, addr string) (net.Conn, error) {
	if c.cfg.dialTCP != nil {
		return c.cfg.dialTCP(ctx, addr)
	}
	var d net.Dialer
	return d.DialContext(ctx, "tcp", addr)
}

// dial opens the transport to the relay: a direct TCP :22 connection normally,
// or the relay's SSH-over-HTTPS :443 endpoint (M-ssh-443) when :22 is blocked
// (auto) or forced (always). The two paths hand the same net.Conn to
// ssh.NewClientConn, so everything above is identical.
func (c *RelayClient) dial(ctx context.Context) (net.Conn, error) {
	mode := SSH443Mode()
	url, hasURL := SSH443URL(c.cfg.Relay)
	if mode == "off" || !hasURL {
		return c.dialTCP(ctx, c.addr())
	}
	if mode == "always" {
		if c.cfg.Signer == nil {
			return nil, errors.New("relay: no caller key for the :443 fallback")
		}
		return ssh443.DialURL(ctx, url, c.cfg.Signer)
	}
	return c.dialAuto(ctx, url)
}

// dialAuto runs a Happy Eyeballs staggered race between direct TCP :22 and
// :443 WebSocket: TCP :22 starts immediately; if it fails fast (RST / refused),
// :443 starts at once; if :22 is still pending after ssh443AutoHeadStart, :443
// starts concurrently. First to succeed wins; the loser's context is cancelled
// and any late-arriving loser connection is closed.
func (c *RelayClient) dialAuto(ctx context.Context, url string) (net.Conn, error) {
	type result struct {
		conn net.Conn
		err  error
		isWS bool
	}
	tcpCtx, tcpCancel := context.WithCancel(ctx)
	wsCtx, wsCancel := context.WithCancel(ctx)
	defer tcpCancel()
	defer wsCancel()

	resCh := make(chan result, 2)
	go func() {
		conn, err := c.dialTCP(tcpCtx, c.addr())
		resCh <- result{conn: conn, err: err, isWS: false}
	}()

	var wsStarted bool
	startWS := func() {
		if wsStarted {
			return
		}
		wsStarted = true
		go func() {
			if c.cfg.Signer == nil {
				resCh <- result{err: errors.New("relay: no caller key for the :443 fallback"), isWS: true}
				return
			}
			conn, err := ssh443.DialURL(wsCtx, url, c.cfg.Signer)
			resCh <- result{conn: conn, err: err, isWS: true}
		}()
	}

	drainLater := func(n int) {
		if n <= 0 {
			return
		}
		go func() {
			for range n {
				if late := <-resCh; late.conn != nil {
					_ = late.conn.Close()
				}
			}
		}()
	}

	timer := time.NewTimer(ssh443AutoHeadStart)
	defer timer.Stop()

	var tcpErr, wsErr error
	remaining := 1

	select {
	case r := <-resCh:
		remaining--
		if r.err == nil {
			return r.conn, nil
		}
		tcpErr = r.err
		if ctx.Err() != nil {
			return nil, tcpErr
		}
		startWS()
		remaining++
	case <-timer.C:
		startWS()
		remaining++
	case <-ctx.Done():
		tcpCancel()
		drainLater(remaining)
		return nil, ctx.Err()
	}

	for remaining > 0 {
		select {
		case r := <-resCh:
			remaining--
			if r.err == nil {
				if r.isWS {
					tcpCancel()
				} else {
					wsCancel()
				}
				drainLater(remaining)
				return r.conn, nil
			}
			if r.isWS {
				wsErr = r.err
			} else {
				tcpErr = r.err
			}
		case <-ctx.Done():
			tcpCancel()
			wsCancel()
			drainLater(remaining)
			return nil, ctx.Err()
		}
	}
	if wsErr != nil {
		return nil, wsErr
	}
	return nil, tcpErr
}

// Close is a no-op for shared pooled clients: the relay connection is owned by
// the shared RelayPool and serves every client keyed to the same
// relay/identity/pin, so one client may not tear it down under the others. A
// foreground resume or network switch calls RelayPool.Reset instead.
//
// For a client with an unkeyed custom HostKey callback (HostKey != nil with
// HostKeyPin == ""), its private pool entry is never shared and is retired
// here (closing immediately if idle, or once any active stream closes).
func (c *RelayClient) Close() error {
	if c.unkeyed && c.cfg.Pool != nil {
		c.cfg.Pool.retireStale(c.key, time.Time{})
	}
	return nil
}

// errSessionAbandoned marks an operation cut short by the caller's context
// ending or the request's bound elapsing, as opposed to the relay connection
// dying. Only the second is grounds for dropping the cached connection: the
// client is shared with the live fallback stream, so dropping it over an
// abandoned request closes the caller's data stream out from under it.
var errSessionAbandoned = errors.New("tunn.sh: relay session abandoned by the caller")

// relayConnDead reports whether err means the relay connection itself is gone —
// the connection-level failures a network change produces (EOF, a closed or
// reset TCP: net.ErrClosed, EPIPE, ECONNRESET, ECONNABORTED) — as opposed to a
// relay-level refusal, where the relay answered and the connection is healthy.
// Only the former may drop the cached connection: invalidating on a refusal
// would turn one offline node into a re-dial storm.
func relayConnDead(err error) bool {
	if err == nil {
		return false
	}
	// An abandoned session says nothing about the connection, whatever the read
	// reported. Checked before the heuristics below so the wrapped cause is
	// never re-read as a connection-level failure.
	if errors.Is(err, errSessionAbandoned) {
		return false
	}
	if errors.Is(err, errRelayConnStalled) {
		return true
	}
	// The relay answered and refused the channel: the connection is fine.
	var oce *ssh.OpenChannelError
	if errors.As(err, &oce) {
		return false
	}
	if errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ECONNABORTED) ||
		errors.Is(err, syscall.ENOTCONN) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne)
}

// invalidate drops the pooled connection when an operation failed with a
// connection-level error. A relay-level refusal (a healthy connection) is left
// in place.
func (c *RelayClient) invalidate(rc *relayConn, err error) {
	if rc != nil && relayConnDead(err) {
		c.cfg.Pool.drop(rc)
	}
}

// setup runs one connection-touching setup step (NewSession, Start,
// OpenChannel) against the shared connection under relaySetupTimeout, so a
// stalled connection fails fast instead of pinning the caller past its own
// handshake deadline. A setup-bound timeout retires the connection, so the next
// call reaches dial() while any live stream sharing it keeps running; a
// connection-level error drops it. A relay-level refusal passes through with the
// connection kept.
//
// A step cut short by the CALLER's context ending is neither: it is an
// abandoned request (the race moved on to another path, or `probeUpgrade` gave
// up on a background probe), and the connection it is running on is shared with
// the live fallback stream, so dropping it would close that stream out from
// under the caller. Only the setup bound's own expiry retires it, activeRefs-aware.
func setup[T any](c *RelayClient, ctx context.Context, rc *relayConn, fn func() (T, error)) (T, error) {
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
	ch := make(chan outcome)
	go func() {
		v, err := fn()
		select {
		case ch <- outcome{v, err}:
		case <-sctx.Done():
			if err == nil {
				closeIfCloser(v)
			}
		}
	}()
	select {
	case o := <-ch:
		if o.err != nil {
			c.invalidate(rc, o.err)
		}
		return o.v, o.err
	case <-sctx.Done():
		// The caller's context ending means this request was abandoned, not
		// that the connection stalled: keep the shared client (see this
		// function's comment).
		if ctx.Err() == nil && rc != nil && c != nil && c.cfg.Pool != nil {
			// Retire (activeRefs-aware), not drop: the connection is shared
			// with the live fallback stream, so a slow setup step must not tear
			// it down under a sibling. Matches the pooled watch path.
			c.cfg.Pool.retire(rc)
		}
		var zero T
		return zero, sctx.Err()
	}
}

// closeIfCloser closes v if it implements io.Closer (guarding against typed
// nil pointers), so a setup step that completes after its caller already timed
// out or cancelled does not leak an opened session, pipe, or channel.
func closeIfCloser[T any](v T) {
	cl, ok := any(v).(io.Closer)
	if !ok || cl == nil {
		return
	}
	rv := reflect.ValueOf(cl)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return
	}
	_ = cl.Close()
}

// setupStep is setup for a connection-touching step that returns only an error
// (sess.Start).
func (c *RelayClient) setupStep(ctx context.Context, rc *relayConn, fn func() error) error {
	_, err := setup(c, ctx, rc, func() (struct{}, error) { return struct{}{}, fn() })
	return err
}

// withRelay returns the shared relay connection and runs fn against it. When fn
// fails with a connection-level error the dead connection is dropped and fn is
// given one chance on a freshly dialed one, so a single operation survives the
// network blip that killed the cached connection — the recovery the embedded
// GUI transport needs and the desktop ControlMaster gets for free. A
// relay-level refusal is returned as-is, leaving the healthy connection in
// place.
func withRelay[T any](c *RelayClient, ctx context.Context, fn func(rc *relayConn) (T, error)) (T, error) {
	rc, err := c.connect(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	v, err := fn(rc)
	if err == nil || ctx.Err() != nil || !relayConnDead(err) {
		return v, err
	}
	if errors.Is(err, errRelayConnStalled) {
		c.cfg.Pool.retire(rc)
	} else {
		c.cfg.Pool.drop(rc)
	}
	rc, err = c.connect(ctx)
	if err != nil {
		var zero T
		return zero, err
	}
	return fn(rc)
}

// signalOp issues one signaling op over the connection's multiplexed `signal`
// stream, bounding the RPC by timeout while keeping caller parentCtx expiry
// (Canceled or DeadlineExceeded) distinct from an op timeout.
func (c *RelayClient) signalOp(rc *relayConn, parentCtx context.Context, timeout time.Duration, op, target string, payload any) (proto.SignalResp, error) {
	m, err := rc.ensureMux(parentCtx)
	if err != nil {
		return proto.SignalResp{}, err
	}
	opCtx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()
	return m.do(parentCtx, opCtx, op, target, payload)
}

// ── punch ───────────────────────────────────────────────────────────────────

// StartPunch begins the punch signaling channel. It launches the pooled relay
// connection's setup in the background, so StartPunch returns before the TCP
// dial and SSH handshake finish and the caller can overlap that relay setup
// with its own local STUN gather (the RelayTransport contract); any setup
// failure — a dial error or a relay refusal — surfaces verbatim from the
// handle's Exchange. The exchange itself is issued over the connection's
// multiplexed `signal` stream, falling back to a single-shot `punch <target>`
// session on a relay that does not serve `signal`.
func (c *RelayClient) StartPunch(ctx context.Context) (RelayPunch, error) {
	sctx, cancel := context.WithCancel(ctx)
	ap := &asyncPunch{cancel: cancel, ready: make(chan struct{})}
	go func() {
		_, err := c.connect(sctx)
		var p RelayPunch
		if err == nil {
			p = &clientPunch{c: c, ctx: sctx}
		}
		ap.finish(p, err)
	}()
	return ap, nil
}

// errPunchClosed is returned by an asyncPunch handle used after it was closed:
// the caller abandoned the punch before its relay connection was ready.
var errPunchClosed = errors.New("tunn.sh: relay punch closed before use")

// asyncPunch is a punch channel whose relay setup (dial, handshake) runs in the
// background, so StartPunch can return before that setup finishes — the overlap
// the caller's STUN gather needs. Exchange waits for the setup to conclude and
// then delegates to the opened channel; Close abandons a setup still in flight
// without dropping the shared *ssh.Client.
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
// running, the channel it produced is closed here, so an abandoned StartPunch
// leaks no session.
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
		// The background setup already concluded: we own the channel.
		if p != nil {
			return p.Close()
		}
		return nil
	}
	// Still in flight: the background setup owns the channel and finish closes
	// it once its outcome is known.
	return nil
}

// clientPunch is a punch channel served by the shared relay connection. Its
// Exchange is issued lazily over the multiplexed `signal` stream, so the
// background setup only has to warm the connection.
type clientPunch struct {
	c   *RelayClient
	ctx context.Context
}

func (p *clientPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	// Bound each attempt: a relay that accepts the op and then never answers (a
	// silent node or half-open TCP socket) must not pin the caller. Deriving
	// the op timeout inside signalOp gives a retry on a freshly dialed
	// connection its own budget while keeping caller p.ctx expiry distinct from
	// an op timeout.
	return withRelay(p.c, p.ctx, func(rc *relayConn) (proto.PunchResp, error) {
		timeout := punchTimeout
		if p.c.cfg.punchTimeout > 0 {
			timeout = p.c.cfg.punchTimeout
		}
		resp, err := p.c.signalOp(rc, p.ctx, timeout, proto.SignalOpPunch, p.c.cfg.Target, req)
		if err != nil {
			return proto.PunchResp{}, err
		}
		if !resp.OK {
			return proto.PunchResp{}, proto.NewSignalError(resp.Code, resp.Error)
		}
		var out proto.PunchResp
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			return out, err
		}
		return out, nil
	})
}

func (p *clientPunch) Close() error { return nil }

// ── peer-relay signaling ─────────────────────────────────────────────────────

// Relay runs the in-room peer-relay signaling on the shared relay connection
// over the multiplexed `signal` stream.
func (c *RelayClient) Relay(ctx context.Context, req proto.RelayReq) (proto.RelayResp, error) {
	return withRelay(c, ctx, func(rc *relayConn) (proto.RelayResp, error) {
		resp, err := c.signalOp(rc, ctx, relaySignalTimeout, proto.SignalOpRelay, c.cfg.Target, req)
		if err != nil {
			return proto.RelayResp{}, err
		}
		if !resp.OK {
			return proto.RelayResp{}, proto.NewSignalError(resp.Code, resp.Error)
		}
		var out proto.RelayResp
		if err := json.Unmarshal(resp.Payload, &out); err != nil {
			return proto.RelayResp{}, fmt.Errorf("relay: %w", err)
		}
		return out, nil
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
	return withRelay(c, ctx, func(rc *relayConn) (duplex, error) {
		dest := c.cfg.Target
		if c.resumeFallback.Load() {
			dest = proto.ResumeTargetPrefix + dest
		}
		payload := ssh.Marshal(directTCPIP{
			DestAddr:   dest,
			DestPort:   c.innerPort(),
			OriginAddr: "127.0.0.1",
		})
		rc.acquire()
		oc, err := setup(c, ctx, rc, func() (openedChannel, error) {
			ch, reqs, err := rc.client.OpenChannel("direct-tcpip", payload)
			return openedChannel{ch: ch, reqs: reqs}, err
		})
		if err != nil {
			rc.release()
			return nil, err
		}
		go ssh.DiscardRequests(oc.reqs)
		return newChannelPipe(oc.ch, rc.release), nil
	})
}

// openedChannel bundles an OpenChannel result and implements io.Closer so
// setup closes both the channel and its incoming request queue if the caller
// already timed out or cancelled before OpenChannel returned.
type openedChannel struct {
	ch   ssh.Channel
	reqs <-chan *ssh.Request
}

func (o openedChannel) Close() error {
	if o.reqs != nil {
		go ssh.DiscardRequests(o.reqs)
	}
	if o.ch != nil {
		return o.ch.Close()
	}
	return nil
}

type readChunk struct {
	data []byte
	err  error
}

type writeResult struct {
	n   int
	err error
}

type writeReq struct {
	data []byte
	res  chan writeResult
}

// channelPipe adapts an ssh.Channel (which has a half-close) to duplex and
// enforces SetDeadline via a timer because ssh.Channel has no native deadlines.
//
// Read and Write are decoupled from p.ch via lazily-started background
// goroutines so that Close and SetDeadline unblock callers immediately even
// when the underlying TCP socket is blackholed (where x/crypto/ssh's
// ch.Close() only queues SSH_MSG_CHANNEL_CLOSE and does not wake a blocked
// ch.Read/ch.Write — and ch.Close() itself can block on the dead socket).
// SetDeadline(time.Time{}) disarms the timer so steady-state I/O after the
// resume handshake is unaffected.
type channelPipe struct {
	ch        ssh.Channel
	closeOnce sync.Once
	closedCh  chan struct{}
	onClose   func()

	// Optional clock test seams (default time.Now / time.AfterFunc).
	now       func() time.Time
	afterFunc func(time.Duration, func()) func() bool

	dlMu       sync.Mutex
	dlStop     func() bool
	dlGen      uint64
	dlExceeded bool
	closed     bool

	readOnce sync.Once
	readCh   chan readChunk
	readMu   sync.Mutex
	readBuf  []byte
	readErr  error

	writeOnce sync.Once
	writeCh   chan writeReq
	writeDone chan struct{}
	writeErr  error
}

func newChannelPipe(ch ssh.Channel, onClose func()) *channelPipe {
	return &channelPipe{
		ch:        ch,
		closedCh:  make(chan struct{}),
		onClose:   onClose,
		readCh:    make(chan readChunk),
		writeCh:   make(chan writeReq),
		writeDone: make(chan struct{}),
	}
}

func (p *channelPipe) deadlineExceeded() bool {
	p.dlMu.Lock()
	v := p.dlExceeded
	p.dlMu.Unlock()
	return v
}

func (p *channelPipe) closeErr() error {
	if p.deadlineExceeded() {
		return os.ErrDeadlineExceeded
	}
	return net.ErrClosed
}

func (p *channelPipe) finishClose() {
	p.closeOnce.Do(func() {
		close(p.closedCh)
		go func() { _ = p.ch.Close() }()
		if p.onClose != nil {
			p.onClose()
		}
	})
}

func (p *channelPipe) clockNow() time.Time {
	if p.now != nil {
		return p.now()
	}
	return time.Now()
}

func (p *channelPipe) clockAfterFunc(d time.Duration, f func()) func() bool {
	if p.afterFunc != nil {
		return p.afterFunc(d, f)
	}
	return time.AfterFunc(d, f).Stop
}

func (p *channelPipe) SetDeadline(t time.Time) error {
	p.dlMu.Lock()
	if p.dlStop != nil {
		p.dlStop()
		p.dlStop = nil
	}
	p.dlGen++
	gen := p.dlGen
	if p.closed || t.IsZero() {
		p.dlMu.Unlock()
		return nil
	}
	d := t.Sub(p.clockNow())
	if d <= 0 {
		p.dlExceeded = true
		p.closed = true
		p.dlMu.Unlock()
		p.finishClose()
		return nil
	}
	p.dlStop = p.clockAfterFunc(d, func() {
		p.dlMu.Lock()
		if p.closed || p.dlGen != gen {
			p.dlMu.Unlock()
			return
		}
		p.dlExceeded = true
		p.closed = true
		p.dlStop = nil
		p.dlMu.Unlock()
		p.finishClose()
	})
	p.dlMu.Unlock()
	return nil
}

func (p *channelPipe) readLoop() {
	var buf [32 * 1024]byte
	for {
		n, err := p.ch.Read(buf[:])
		if n > 0 {
			data := append([]byte(nil), buf[:n]...)
			select {
			case p.readCh <- readChunk{data: data}:
			case <-p.closedCh:
				return
			}
		}
		if err != nil {
			select {
			case p.readCh <- readChunk{err: err}:
			case <-p.closedCh:
			}
			return
		}
	}
}

func (p *channelPipe) Read(b []byte) (int, error) {
	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	default:
	}

	p.readMu.Lock()
	defer p.readMu.Unlock()

	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	default:
	}

	if len(p.readBuf) > 0 {
		n := copy(b, p.readBuf)
		p.readBuf = p.readBuf[n:]
		return n, nil
	}
	if p.readErr != nil {
		return 0, p.readErr
	}

	p.readOnce.Do(func() { go p.readLoop() })

	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	case chunk := <-p.readCh:
		if len(chunk.data) > 0 {
			n := copy(b, chunk.data)
			if n < len(chunk.data) {
				p.readBuf = chunk.data[n:]
			}
			if chunk.err != nil {
				p.readErr = chunk.err
			}
			return n, nil
		}
		if chunk.err != nil {
			p.readErr = chunk.err
			select {
			case <-p.closedCh:
				return 0, p.closeErr()
			default:
			}
			return 0, chunk.err
		}
		return 0, nil
	}
}

func (p *channelPipe) writeLoop() {
	defer close(p.writeDone)
	for {
		select {
		case <-p.closedCh:
			return
		case req := <-p.writeCh:
			n, err := p.ch.Write(req.data)
			req.res <- writeResult{n: n, err: err}
			if err != nil {
				p.writeErr = err
				return
			}
		}
	}
}

func (p *channelPipe) writeClosedErr() error {
	select {
	case <-p.closedCh:
		return p.closeErr()
	default:
	}
	if p.writeErr != nil {
		return p.writeErr
	}
	return p.closeErr()
}

func (p *channelPipe) Write(b []byte) (int, error) {
	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	default:
	}

	p.writeOnce.Do(func() { go p.writeLoop() })

	data := append([]byte(nil), b...)
	res := make(chan writeResult, 1)
	req := writeReq{data: data, res: res}

	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	case <-p.writeDone:
		return 0, p.writeClosedErr()
	case p.writeCh <- req:
	}

	select {
	case <-p.closedCh:
		return 0, p.closeErr()
	case r := <-res:
		if r.err != nil {
			select {
			case <-p.closedCh:
				return r.n, p.closeErr()
			default:
			}
		}
		return r.n, r.err
	case <-p.writeDone:
		select {
		case r := <-res:
			if r.err != nil {
				select {
				case <-p.closedCh:
					return r.n, p.closeErr()
				default:
				}
			}
			return r.n, r.err
		default:
			return 0, p.writeClosedErr()
		}
	}
}

func (p *channelPipe) CloseWrite() error {
	select {
	case <-p.closedCh:
		return p.closeErr()
	default:
	}
	return p.ch.CloseWrite()
}

func (p *channelPipe) Close() error {
	p.dlMu.Lock()
	p.closed = true
	p.dlGen++
	if p.dlStop != nil {
		p.dlStop()
		p.dlStop = nil
	}
	p.dlMu.Unlock()
	p.finishClose()
	return nil
}

// Resolve asks the relay for the target's metadata over the multiplexed
// `signal` stream.
func (c *RelayClient) Resolve(ctx context.Context) (proto.ResolveInfo, error) {
	return withRelay(c, ctx, func(rc *relayConn) (proto.ResolveInfo, error) {
		resp, err := c.signalOp(rc, ctx, resolveTimeout, proto.SignalOpResolve, c.cfg.Target, nil)
		if err != nil {
			return proto.ResolveInfo{}, err
		}
		if !resp.OK {
			return proto.ResolveInfo{}, proto.NewSignalError(resp.Code, resp.Error)
		}
		var info proto.ResolveInfo
		if err := json.Unmarshal(resp.Payload, &info); err != nil {
			return proto.ResolveInfo{}, err
		}
		return info, nil
	})
}

// DialDiag opens the relay diagnostic session (`diag <target>`) on the shared
// relay connection and returns its stdin/stdout as a duplex.
func (c *RelayClient) DialDiag(ctx context.Context) (DiagStream, error) {
	return withRelay(c, ctx, func(rc *relayConn) (DiagStream, error) {
		rc.acquire()
		ok := false
		defer func() {
			if !ok {
				rc.release()
			}
		}()
		sess, err := setup(c, ctx, rc, rc.client.NewSession)
		if err != nil {
			return nil, err
		}
		stdin, err := setup(c, ctx, rc, sess.StdinPipe)
		if err != nil {
			_ = sess.Close()
			return nil, err
		}
		stdout, err := setup(c, ctx, rc, sess.StdoutPipe)
		if err != nil {
			_ = sess.Close()
			return nil, err
		}
		errb := &syncBuffer{}
		sess.Stderr = errb
		if err := c.setupStep(ctx, rc, func() error { return sess.Start("diag " + c.cfg.Target) }); err != nil {
			_ = sess.Close()
			return nil, err
		}
		ok = true
		return &sessionDiag{sess: sess, stdin: stdin, stdout: stdout, errb: errb, onClose: rc.release}, nil
	})
}

// sessionDiag is one live diagnostic session on the in-process relay client.
type sessionDiag struct {
	sess      *ssh.Session
	stdin     io.WriteCloser
	stdout    io.Reader
	errb      *syncBuffer
	closeOnce sync.Once
	onClose   func()
}

func (d *sessionDiag) Read(b []byte) (int, error)  { return d.stdout.Read(b) }
func (d *sessionDiag) Write(b []byte) (int, error) { return d.stdin.Write(b) }
func (d *sessionDiag) CloseWrite() error           { return d.stdin.Close() }
func (d *sessionDiag) Close() error {
	err := d.sess.Close()
	d.closeOnce.Do(func() {
		if d.onClose != nil {
			d.onClose()
		}
	})
	return err
}
func (d *sessionDiag) Reason() string { return strings.TrimSpace(d.errb.String()) }
