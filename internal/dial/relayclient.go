package dial

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
)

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
	conn, err := c.dial(ctx)
	if err != nil {
		return nil, err
	}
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

// StartPunch opens the punch signaling channel: an ssh session on the relay
// running `punch <target>`. The relay proxies its bytes to the node's
// StreamPunch.
func (c *RelayClient) StartPunch(ctx context.Context) (RelayPunch, error) {
	cl, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	sess, err := cl.NewSession()
	if err != nil {
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	errb := &syncBuffer{}
	sess.Stderr = errb
	if err := sess.Start("punch " + c.cfg.Target); err != nil {
		_ = sess.Close()
		return nil, err
	}
	p := &sessionPunch{sess: sess, stdin: stdin, stdout: stdout, errb: errb, done: make(chan struct{})}
	// Bound the exchange: a node that never answers must not pin the session.
	go func() {
		t := time.NewTimer(punchTimeout)
		defer t.Stop()
		select {
		case <-ctx.Done():
			_ = sess.Close()
		case <-t.C:
			_ = sess.Close()
		case <-p.done:
		}
	}()
	return p, nil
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
	cl, err := c.connect(ctx)
	if err != nil {
		return proto.RelayResp{}, err
	}
	sess, err := cl.NewSession()
	if err != nil {
		return proto.RelayResp{}, err
	}
	defer sess.Close()
	stdin, err := sess.StdinPipe()
	if err != nil {
		return proto.RelayResp{}, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return proto.RelayResp{}, err
	}
	errb := &syncBuffer{}
	sess.Stderr = errb
	if err := sess.Start("relay " + c.cfg.Target); err != nil {
		return proto.RelayResp{}, err
	}
	// Bound the exchange: a node that never answers must not pin the session.
	done := make(chan struct{})
	go func() {
		t := time.NewTimer(relaySignalTimeout)
		defer t.Stop()
		select {
		case <-ctx.Done():
			_ = sess.Close()
		case <-t.C:
			_ = sess.Close()
		case <-done:
		}
	}()
	var resp proto.RelayResp
	if werr := proto.WriteRelayLine(stdin, req); werr != nil {
		close(done)
		return resp, werr
	}
	_ = stdin.Close()
	err = proto.ReadRelayLine(stdout, &resp)
	close(done)
	if err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return resp, errors.New(msg)
		}
	}
	return resp, err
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
	cl, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	dest := c.cfg.Target
	if c.resumeFallback {
		dest = proto.ResumeTargetPrefix + dest
	}
	payload := ssh.Marshal(directTCPIP{
		DestAddr:   dest,
		DestPort:   c.innerPort(),
		OriginAddr: "127.0.0.1",
	})
	ch, reqs, err := cl.OpenChannel("direct-tcpip", payload)
	if err != nil {
		return nil, err
	}
	go ssh.DiscardRequests(reqs)
	return &channelPipe{ch: ch}, nil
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
	cl, err := c.connect(ctx)
	if err != nil {
		return proto.ResolveInfo{}, err
	}
	sess, err := cl.NewSession()
	if err != nil {
		return proto.ResolveInfo{}, err
	}
	defer sess.Close()
	errb := &syncBuffer{}
	sess.Stderr = errb
	// Bound the exchange: a relay that never answers must not pin the session.
	done := make(chan struct{})
	go func() {
		t := time.NewTimer(resolveTimeout)
		defer t.Stop()
		select {
		case <-ctx.Done():
			_ = sess.Close()
		case <-t.C:
			_ = sess.Close()
		case <-done:
		}
	}()
	out, err := sess.Output("resolve " + c.cfg.Target)
	close(done)
	if err != nil {
		if msg := strings.TrimSpace(errb.String()); msg != "" {
			return proto.ResolveInfo{}, errors.New(msg)
		}
		return proto.ResolveInfo{}, err
	}
	var info proto.ResolveInfo
	if err := json.Unmarshal(bytes.TrimSpace(out), &info); err != nil {
		return proto.ResolveInfo{}, err
	}
	return info, nil
}

// DialDiag opens the relay diagnostic session (`diag <target>`) on the shared
// relay connection and returns its stdin/stdout as a duplex.
func (c *RelayClient) DialDiag(ctx context.Context) (DiagStream, error) {
	cl, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	sess, err := cl.NewSession()
	if err != nil {
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		_ = sess.Close()
		return nil, err
	}
	errb := &syncBuffer{}
	sess.Stderr = errb
	if err := sess.Start("diag " + c.cfg.Target); err != nil {
		_ = sess.Close()
		return nil, err
	}
	return &sessionDiag{sess: sess, stdin: stdin, stdout: stdout, errb: errb}, nil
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
