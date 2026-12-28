package relayssh

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
)

// ── unified fake SSH relay server ───────────────────────────────────────────

// testSSHRelay is an in-process x/crypto/ssh server standing in for tunn.sh.
type testSSHRelay struct {
	addr       string
	hostSigner ssh.Signer
	pub        ssh.PublicKey
	connNum    atomic.Int32
}

// testSSHRelayOpts configures startTestSSHRelay.
type testSSHRelayOpts struct {
	hostSigner      ssh.Signer
	publicKeyAuth   bool
	onConnOpen      func(connNum int32)
	onConnClose     func(connNum int32)
	preHandshake    func(connNum int32, c net.Conn)
	echoDirectTCPIP bool
	onDirectTCPIP   func(connNum int32, nc ssh.NewChannel)
	onSession       func(connNum int32, nc ssh.NewChannel) bool
	onGlobalRequest func(connNum int32, req *ssh.Request)
	onExec          func(connNum int32, cmd string, ch ssh.Channel, r *ssh.Request)
}

func startTestSSHRelay(t *testing.T, opts testSSHRelayOpts) *testSSHRelay {
	t.Helper()
	hostSigner := opts.hostSigner
	if hostSigner == nil {
		hostSigner = testSigner(t)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	if opts.publicKeyAuth {
		srvCfg = &ssh.ServerConfig{
			PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
				return nil, nil
			},
		}
	}
	srvCfg.AddHostKey(hostSigner)

	srv := &testSSHRelay{
		addr:       ln.Addr().String(),
		hostSigner: hostSigner,
		pub:        hostSigner.PublicKey(),
	}

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := srv.connNum.Add(1)
			if opts.onConnOpen != nil {
				opts.onConnOpen(n)
			}
			go func(c net.Conn, n int32) {
				defer func() {
					_ = c.Close()
					if opts.onConnClose != nil {
						opts.onConnClose(n)
					}
				}()
				if opts.preHandshake != nil {
					opts.preHandshake(n, c)
				}
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				if opts.onGlobalRequest != nil {
					go func(n int32, reqs <-chan *ssh.Request) {
						for r := range reqs {
							opts.onGlobalRequest(n, r)
						}
					}(n, reqs)
				} else {
					go ssh.DiscardRequests(reqs)
				}
				for nc := range chans {
					switch nc.ChannelType() {
					case "direct-tcpip":
						if opts.onDirectTCPIP != nil {
							opts.onDirectTCPIP(n, nc)
							continue
						}
						if !opts.echoDirectTCPIP {
							_ = nc.Reject(ssh.UnknownChannelType, "")
							continue
						}
						ch, dreqs, err := nc.Accept()
						if err != nil {
							return
						}
						go ssh.DiscardRequests(dreqs)
						go func() {
							defer ch.Close()
							_, _ = io.Copy(ch, ch)
						}()
					case "session":
						if opts.onSession != nil && opts.onSession(n, nc) {
							continue
						}
						ch, creqs, err := nc.Accept()
						if err != nil {
							return
						}
						go func() {
							defer ch.Close()
							for r := range creqs {
								if r.Type != "exec" {
									if r.WantReply {
										_ = r.Reply(false, nil)
									}
									continue
								}
								if opts.onExec == nil {
									if r.WantReply {
										_ = r.Reply(false, nil)
									}
									return
								}
								var p struct{ Command string }
								_ = ssh.Unmarshal(r.Payload, &p)
								opts.onExec(n, p.Command, ch, r)
								return
							}
						}()
					default:
						_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
					}
				}
			}(c, n)
		}
	}()

	return srv
}

func (s *testSSHRelay) cfg(t *testing.T, pool *RelayPool) RelayClientConfig {
	t.Helper()
	if pool == nil {
		pool = newTestPool(t)
	}
	return RelayClientConfig{
		Relay: s.addr, User: "tunn", Target: "gpu.tunn", Port: "22",
		Signer: testSigner(t), HostKey: ssh.FixedHostKey(s.pub),
		HostKeyPin: ssh.FingerprintSHA256(s.pub), Pool: pool,
	}
}

func startKeepAliveRelay(t *testing.T, reply bool) (*testSSHRelay, <-chan struct{}) {
	t.Helper()
	kaSeen := make(chan struct{}, 16)
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onGlobalRequest: func(_ int32, req *ssh.Request) {
			if req.Type == "keepalive@openssh.com" {
				if reply && req.WantReply {
					_ = req.Reply(true, nil)
				}
				select {
				case kaSeen <- struct{}{}:
				default:
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		},
	})
	return srv, kaSeen
}

// holdSessionChannel records that a session channel-open arrived, holds it
// until release closes, then accepts, drains, and closes the channel.
func holdSessionChannel(t *testing.T, nc ssh.NewChannel, opened, release, closed chan struct{}) {
	close(opened)
	testDone := t.Context().Done()
	go func() {
		select {
		case <-release:
		case <-testDone:
			return
		}
		ch, creqs, err := nc.Accept()
		if err != nil {
			return
		}
		go ssh.DiscardRequests(creqs)
		_, _ = io.Copy(io.Discard, ch)
		_ = ch.Close()
		close(closed)
	}()
}

// fakeRelay is a high-level relay built on startTestSSHRelay: it authenticates
// any caller, answers `signal` / `punch <target>` / `resolve <target>`, and
// serves every direct-tcpip channel into direct.
type fakeRelay struct {
	addr          string
	pub           ssh.PublicKey
	punch         link.PunchResp
	resolve       proto.ResolveInfo
	direct        func(net.Conn)
	opened        atomic.Int32
	session       atomic.Int32
	sessionClosed atomic.Int32
	answerRelay   atomic.Bool
	refuseDirect  atomic.Bool
	hangPunch     atomic.Bool
	signalReqSeen chan string
}

func startFakeRelay(t *testing.T, punch link.PunchResp, direct func(net.Conn)) *fakeRelay {
	t.Helper()
	signer, err := ssh.NewSignerFromKey(linktest.TestHostKey(t))
	if err != nil {
		t.Fatal(err)
	}
	fr := &fakeRelay{
		pub:           signer.PublicKey(),
		punch:         punch,
		direct:        direct,
		signalReqSeen: make(chan string, 16),
	}
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		hostSigner:    signer,
		publicKeyAuth: true,
		onDirectTCPIP: func(_ int32, nc ssh.NewChannel) {
			if fr.refuseDirect.Load() {
				_ = nc.Reject(ssh.Prohibited, "node offline")
				return
			}
			ch, dreqs, err := nc.Accept()
			if err != nil {
				return
			}
			go ssh.DiscardRequests(dreqs)
			fr.opened.Add(1)
			go fr.direct(chanConn{Channel: ch})
		},
		onSession: func(_ int32, nc ssh.NewChannel) bool {
			fr.session.Add(1)
			ch, sreqs, err := nc.Accept()
			if err != nil {
				return true
			}
			go fr.serveSession(ch, sreqs)
			return true
		},
	})
	fr.addr = srv.addr
	return fr
}

func (f *fakeRelay) cfg(t *testing.T, pool *RelayPool) RelayClientConfig {
	t.Helper()
	if pool == nil {
		pool = newTestPool(t)
	}
	return RelayClientConfig{
		Relay: f.addr, User: "tunn", Target: "gpu.tunn", Port: "22",
		Signer: testSigner(t), HostKey: ssh.FixedHostKey(f.pub),
		HostKeyPin: ssh.FingerprintSHA256(f.pub), Pool: pool,
	}
}

func (f *fakeRelay) client(t *testing.T, pool *RelayPool) *RelayClient {
	t.Helper()
	return NewRelayClient(f.cfg(t, pool))
}

func (f *fakeRelay) clientAt(t *testing.T, addr string, pool *RelayPool) *RelayClient {
	t.Helper()
	cfg := f.cfg(t, pool)
	cfg.Relay = addr
	return NewRelayClient(cfg)
}

func (f *fakeRelay) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer f.sessionClosed.Add(1)
	defer ch.Close()
	for req := range reqs {
		if req.Type != "exec" {
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
			continue
		}
		var p struct{ Command string }
		_ = ssh.Unmarshal(req.Payload, &p)
		if req.WantReply {
			_ = req.Reply(true, nil)
		}
		if p.Command == "signal" {
			f.serveSignal(ch)
			return
		}
	}
}

// serveSignalLoop reads NDJSON SignalReqs from ch and invokes handle for each
// with a mutex-guarded response writer. Returning false stops the loop.
func serveSignalLoop(ch io.ReadWriter, handle func(req proto.SignalReq, write func(proto.SignalResp)) bool) {
	br := bufio.NewReader(ch)
	var wmu sync.Mutex
	write := func(resp proto.SignalResp) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = proto.WriteSignalResp(ch, resp)
	}
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			return
		}
		if !handle(req, write) {
			return
		}
	}
}

func signalRespOK(id uint64, more bool, payload any) proto.SignalResp {
	var b []byte
	if payload != nil {
		b, _ = json.Marshal(payload)
	}
	return proto.SignalResp{ID: id, OK: true, More: more, Payload: b}
}

func (f *fakeRelay) serveSignal(ch ssh.Channel) {
	serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
		select {
		case f.signalReqSeen <- req.Op:
		default:
		}
		switch req.Op {
		case proto.SignalOpPing:
			write(signalRespOK(req.ID, false, nil))
		case proto.SignalOpPunch:
			if !f.hangPunch.Load() {
				write(signalRespOK(req.ID, false, f.punch))
			}
		case proto.SignalOpResolve:
			write(signalRespOK(req.ID, false, f.resolve))
		case proto.SignalOpRelay:
			if f.answerRelay.Load() {
				write(signalRespOK(req.ID, false, link.RelayResp{OK: true}))
			}
		}
		return true
	})
}

// ── unified TCP fault proxy (gate / kill / half-open modes) ─────────────────

type faultProxyOpts struct {
	gated    bool
	halfOpen bool
}

// faultProxy is a loopback TCP proxy supporting gated handshake release,
// killAll connection severing, and half-open blackhole stalling.
type faultProxy struct {
	ln       net.Listener
	addr     string
	upstream string
	opts     faultProxyOpts

	accepted chan struct{}
	gate     chan struct{}
	gateOnce sync.Once
	closed   chan struct{}
	bh       atomic.Bool

	mu    sync.Mutex
	conns map[net.Conn]struct{}
	total int
}

func startFaultProxy(t *testing.T, upstream string, opts faultProxyOpts) *faultProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &faultProxy{
		ln: ln, addr: ln.Addr().String(), upstream: upstream, opts: opts,
		accepted: make(chan struct{}, 8),
		gate:     make(chan struct{}),
		closed:   make(chan struct{}),
		conns:    map[net.Conn]struct{}{},
	}
	if !opts.gated {
		p.release()
	}
	t.Cleanup(func() {
		p.release()
		close(p.closed)
		_ = ln.Close()
		p.killAll()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			select {
			case p.accepted <- struct{}{}:
			default:
			}
			go p.serve(c)
		}
	}()
	return p
}

func startGatedProxy(t *testing.T, upstream string) *faultProxy {
	t.Helper()
	return startFaultProxy(t, upstream, faultProxyOpts{gated: true})
}

func startKillableProxy(t *testing.T, upstream string) *faultProxy {
	t.Helper()
	return startFaultProxy(t, upstream, faultProxyOpts{})
}

func startHalfOpenProxy(t *testing.T, upstream string) *faultProxy {
	t.Helper()
	return startFaultProxy(t, upstream, faultProxyOpts{halfOpen: true})
}

func (p *faultProxy) release()   { p.gateOnce.Do(func() { close(p.gate) }) }
func (p *faultProxy) blackhole() { p.bh.Store(true) }

func (p *faultProxy) killAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for c := range p.conns {
		_ = c.Close()
		delete(p.conns, c)
	}
}

func (p *faultProxy) connTotal() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.total
}

func (p *faultProxy) serve(c net.Conn) {
	<-p.gate
	u, err := net.Dial("tcp", p.upstream)
	if err != nil {
		_ = c.Close()
		return
	}
	p.mu.Lock()
	p.conns[c] = struct{}{}
	p.conns[u] = struct{}{}
	p.total++
	p.mu.Unlock()
	if p.opts.halfOpen {
		go p.pumpHalfOpen(u, c)
		go p.pumpHalfOpen(c, u)
		return
	}
	go func() { _, _ = io.Copy(u, c); _ = u.Close() }()
	go func() { _, _ = io.Copy(c, u); _ = c.Close() }()
}

func (p *faultProxy) pumpHalfOpen(dst, src net.Conn) {
	buf := make([]byte, 4096)
	for {
		n, err := src.Read(buf)
		if err != nil {
			return
		}
		if p.bh.Load() {
			<-p.closed
			return
		}
		if _, err := dst.Write(buf[:n]); err != nil {
			return
		}
	}
}

// startStallListener accepts TCP connections and never sends an SSH banner
// until test cleanup.
func startStallListener(t *testing.T) (addr string, firstAccepted <-chan struct{}, accepts *atomic.Int32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	accepted := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var count atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if count.Add(1) == 1 {
				close(accepted)
			}
			go func(c net.Conn) {
				defer c.Close()
				<-release
			}(c)
		}
	}()
	return ln.Addr().String(), accepted, &count
}

// ── shared SSH channel, pool & assertion helpers ────────────────────────────

func newTestPool(t *testing.T) *RelayPool {
	t.Helper()
	return newTestPoolWith(t, nil)
}

func newTestPoolWith(t *testing.T, fn func(*RelayPool)) *RelayPool {
	t.Helper()
	pool := &RelayPool{}
	if fn != nil {
		fn(pool)
	}
	t.Cleanup(func() { _ = pool.Close() })
	return pool
}

func newManualClockPool(t *testing.T, base time.Time) (*RelayPool, func(time.Time)) {
	t.Helper()
	var clockNs atomic.Int64
	clockNs.Store(base.UnixNano())
	pool := newTestPoolWith(t, func(p *RelayPool) {
		p.now = func() time.Time { return time.Unix(0, clockNs.Load()) }
	})
	return pool, func(ts time.Time) { clockNs.Store(ts.UnixNano()) }
}

func startRoomWatch(ctx context.Context, cfg RelayClientConfig) (<-chan string, <-chan error) {
	lines := make(chan string, 4)
	done := make(chan error, 1)
	go func() {
		done <- RoomWatch(ctx, cfg, func(line []byte) { lines <- string(line) })
	}()
	return lines, done
}

// deadPort returns a loopback port nothing is listening on.
func deadPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// dialAndSplice returns a HandleSSH callback that forwards each incoming
// WebSocket net.Conn to a test TCP listener at addr.
func dialAndSplice(addr string) func(net.Conn) {
	return func(c net.Conn) {
		defer c.Close()
		back, err := net.Dial("tcp", addr)
		if err != nil {
			return
		}
		defer back.Close()
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(back, c)
			_ = back.Close()
			_ = c.Close()
			close(done)
		}()
		_, _ = io.Copy(c, back)
		_ = back.Close()
		_ = c.Close()
		<-done
	}
}

func waitChan[T any](t *testing.T, ch <-chan T, timeout time.Duration, desc string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		var zero T
		return zero
	}
}

func waitClosed(t *testing.T, ch <-chan struct{}, timeout time.Duration, desc string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for %s", timeout, desc)
	}
}

func rcState(rc *relayConn) (retired bool, refs int, closed bool) {
	rc.mu.Lock()
	defer rc.mu.Unlock()
	return rc.retired, rc.activeRefs, rc.closed
}

func assertConnAlive(t *testing.T, rc *relayConn) {
	t.Helper()
	if _, _, err := rc.client.SendRequest("keepalive@test", true, nil); err != nil {
		t.Fatalf("pooled connection is not live: %v", err)
	}
}

func assertConnDead(t *testing.T, rc *relayConn) {
	t.Helper()
	if _, _, err := rc.client.SendRequest("keepalive@test", true, nil); err == nil {
		t.Fatal("pooled ssh.Client is still open, want closed")
	}
}

func mustPunch(t *testing.T, c *RelayClient, token string) link.PunchResp {
	t.Helper()
	p, err := c.StartPunch(t.Context())
	if err != nil {
		t.Fatalf("StartPunch(%q): %v", token, err)
	}
	defer p.Close()
	resp, err := p.Exchange(link.PunchReq{Token: token})
	if err != nil {
		t.Fatalf("Exchange(%q): %v", token, err)
	}
	return resp
}

type chanConn struct{ ssh.Channel }

func (chanConn) LocalAddr() net.Addr              { return relayAddr{} }
func (chanConn) RemoteAddr() net.Addr             { return relayAddr{} }
func (chanConn) SetDeadline(time.Time) error      { return nil }
func (chanConn) SetReadDeadline(time.Time) error  { return nil }
func (chanConn) SetWriteDeadline(time.Time) error { return nil }

type relayAddr struct{}

func (relayAddr) Network() string { return "tcp" }
func (relayAddr) String() string  { return "relay" }

// transportConn adapts link.Duplex to net.Conn for channelPipe / resume tests.
type transportConn struct{ d link.Duplex }

func newTransportConn(d link.Duplex) *transportConn  { return &transportConn{d: d} }
func (c *transportConn) Read(b []byte) (int, error)  { return c.d.Read(b) }
func (c *transportConn) Write(b []byte) (int, error) { return c.d.Write(b) }
func (c *transportConn) Close() error                { return c.d.Close() }
func (c *transportConn) CloseWrite() error           { return c.d.CloseWrite() }
func (c *transportConn) LocalAddr() net.Addr         { return relayAddr{} }
func (c *transportConn) RemoteAddr() net.Addr        { return relayAddr{} }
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

func echoConn(c net.Conn) {
	defer c.Close()
	_, _ = io.Copy(c, c)
}

// relayBannerBackend is the node's inner sshd stand-in on the fallback stream:
// it sends a banner then echoes, so a test can see the relay path carried data.
func relayBannerBackend(c net.Conn) {
	_, _ = c.Write([]byte("SSH-2.0-fake\r\n"))
	_, _ = io.Copy(c, c)
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// testSigner is a fresh ed25519 caller key.
func testSigner(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func writeExitStatus0(ch ssh.Channel) {
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
}

func assertStreamEcho(t *testing.T, rw link.Duplex, msg string) {
	t.Helper()
	if _, err := rw.Write([]byte(msg)); err != nil {
		t.Fatalf("stream.Write(%q): %v", msg, err)
	}
	buf := make([]byte, len(msg))
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(rw, buf)
		done <- err
	}()
	if err := waitChan(t, done, 2*time.Second, "echo for "+msg); err != nil {
		t.Fatalf("stream.Read(%q): %v", msg, err)
	}
	if string(buf) != msg {
		t.Fatalf("stream echoed %q, want %q", buf, msg)
	}
}
