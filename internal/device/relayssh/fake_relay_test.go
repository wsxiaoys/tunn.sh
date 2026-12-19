package relayssh

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"io"
	"net"
	"strings"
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
	// hostSigner overrides the generated host key when non-nil.
	hostSigner ssh.Signer
	// publicKeyAuth accepts any client public key via PublicKeyCallback instead
	// of NoClientAuth.
	publicKeyAuth bool
	// onConnOpen and onConnClose run when a TCP connection is accepted / closed.
	onConnOpen  func(connNum int32)
	onConnClose func(connNum int32)
	// preHandshake, if set, runs before ssh.NewServerConn on each accepted TCP
	// connection (e.g. to gate or stall the SSH handshake).
	preHandshake func(connNum int32, c net.Conn)
	// echoDirectTCPIP accepts "direct-tcpip" channels and echoes bytes back.
	echoDirectTCPIP bool
	// onDirectTCPIP handles incoming "direct-tcpip" channels when set.
	onDirectTCPIP func(connNum int32, nc ssh.NewChannel)
	// onSession handles incoming "session" channels before Accept (e.g. to
	// stall or delay channel-open). Return true if handled; false falls through
	// to Accept + onExec.
	onSession func(connNum int32, nc ssh.NewChannel) bool
	// onGlobalRequest handles incoming SSH global requests when set (e.g.
	// "keepalive@openssh.com"). When nil, requests are discarded via
	// ssh.DiscardRequests.
	onGlobalRequest func(connNum int32, req *ssh.Request)
	// onExec handles the "exec" request on an accepted session channel.
	// The channel is closed when onExec returns.
	onExec func(connNum int32, cmd string, ch ssh.Channel, r *ssh.Request)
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

	var srvCfg *ssh.ServerConfig
	if opts.publicKeyAuth {
		srvCfg = &ssh.ServerConfig{
			PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
				return nil, nil
			},
		}
	} else {
		srvCfg = &ssh.ServerConfig{NoClientAuth: true}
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
	return RelayClientConfig{
		Relay:      s.addr,
		User:       "tunn",
		Target:     "gpu.tunn",
		Port:       "22",
		Signer:     testSigner(t),
		HostKey:    ssh.FixedHostKey(s.pub),
		HostKeyPin: ssh.FingerprintSHA256(s.pub),
		Pool:       pool,
	}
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
		switch {
		case p.Command == "signal":
			f.serveSignal(ch)
			return
		case strings.HasPrefix(p.Command, "punch "):
			select {
			case f.signalReqSeen <- proto.SignalOpPunch:
			default:
			}
			if f.hangPunch.Load() {
				continue
			}
			_ = proto.WritePunchLine(ch, f.punch)
		case strings.HasPrefix(p.Command, "resolve "):
			b, _ := json.Marshal(f.resolve)
			_, _ = ch.Write(append(b, '\n'))
			writeExitStatus0(ch)
			return
		}
	}
}

func (f *fakeRelay) serveSignal(ch ssh.Channel) {
	br := bufio.NewReader(ch)
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			return
		}
		select {
		case f.signalReqSeen <- req.Op:
		default:
		}
		resp := proto.SignalResp{ID: req.ID}
		switch req.Op {
		case proto.SignalOpPunch:
			if f.hangPunch.Load() {
				continue
			}
			b, _ := json.Marshal(f.punch)
			resp.OK, resp.Payload = true, b
		case proto.SignalOpResolve:
			b, _ := json.Marshal(f.resolve)
			resp.OK, resp.Payload = true, b
		case proto.SignalOpRelay:
			if !f.answerRelay.Load() {
				continue
			}
			b, _ := json.Marshal(link.RelayResp{OK: true})
			resp.OK, resp.Payload = true, b
		default:
			continue
		}
		if err := proto.WriteSignalResp(ch, resp); err != nil {
			return
		}
	}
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
		ln:       ln,
		addr:     ln.Addr().String(),
		upstream: upstream,
		opts:     opts,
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

func (p *faultProxy) release() {
	p.gateOnce.Do(func() { close(p.gate) })
}

func (p *faultProxy) blackhole() {
	p.bh.Store(true)
}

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

// ── shared SSH channel & test helpers ───────────────────────────────────────

type chanConn struct{ ssh.Channel }

func (chanConn) LocalAddr() net.Addr              { return relayAddr{} }
func (chanConn) RemoteAddr() net.Addr             { return relayAddr{} }
func (chanConn) SetDeadline(time.Time) error      { return nil }
func (chanConn) SetReadDeadline(time.Time) error  { return nil }
func (chanConn) SetWriteDeadline(time.Time) error { return nil }

type relayAddr struct{}

func (relayAddr) Network() string { return "tcp" }
func (relayAddr) String() string  { return "relay" }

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
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stream.Read(%q): %v", msg, err)
		}
		if string(buf) != msg {
			t.Fatalf("stream echoed %q, want %q", buf, msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out reading echo for %q", msg)
	}
}
