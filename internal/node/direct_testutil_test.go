package node

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	tunndial "tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/link/listener"
)

func startNodeListener(t *testing.T, srv *innerServer, opts ...func(*listener.Config)) *listener.Listener {
	t.Helper()
	var exitSrv *exit.Server
	cfg := listener.Config{
		HostKey:      srv.hostPriv,
		StunPrimary:  "off",
		DisableMDNS:  true,
		Log:          io.Discard,
		OnStream:     func(_ context.Context, c net.Conn) { srv.serveConn(c) },
		OnDiagStream: func(_ context.Context, c net.Conn) { srv.serveDiag(c) },
		ExitHandler:  srv.exitHandler(exitSrv),
		OnUpdate:     func() { srv.publishCandidates() },
	}
	for _, fn := range opts {
		fn(&cfg)
	}
	dl, err := listener.New(cfg)
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	srv.direct = dl
	ctx, cancel := context.WithCancel(context.Background())
	go dl.Start(ctx)
	t.Cleanup(func() {
		cancel()
		_ = dl.Close()
	})
	return dl
}

// punch runs one StreamPunch exchange against srv over an in-memory pipe and
// returns the node's answer.
func punch(t *testing.T, srv *innerServer, req link.PunchReq) link.PunchResp {
	t.Helper()
	node, caller := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.servePunch(node)
	}()
	if err := proto.WritePunchLine(caller, req); err != nil {
		t.Fatal(err)
	}
	var resp link.PunchResp
	if err := proto.ReadPunchLine(caller, &resp); err != nil {
		t.Fatalf("read punch resp: %v", err)
	}
	_ = caller.Close()
	<-done
	return resp
}

type nodeQUICStreamConn struct {
	*quic.Stream
	conn *quic.Conn
}

func (c *nodeQUICStreamConn) LocalAddr() net.Addr  { return c.conn.LocalAddr() }
func (c *nodeQUICStreamConn) RemoteAddr() net.Addr { return c.conn.RemoteAddr() }
func (c *nodeQUICStreamConn) CloseWrite() error    { return c.Stream.Close() }
func (c *nodeQUICStreamConn) Close() error {
	c.Stream.CancelRead(0)
	_ = c.Stream.SetWriteDeadline(time.Now())
	return c.Stream.Close()
}

const (
	// quicHandshakeIdleTimeout bounds the QUIC handshake idle period.
	quicHandshakeIdleTimeout = 15 * time.Second
	// quicDialAttemptTimeout bounds one dial attempt. It matches the listener's
	// punchTokenTTL (15s): the token is refreshed after this timer starts, so it
	// cannot expire before the attempt deadline, while a handshake that stalls
	// is retried with a fresh socket and a refreshed token.
	quicDialAttemptTimeout = quicHandshakeIdleTimeout
)

// quicDialTimedOut reports whether a dial error is a timeout. quic-go's
// IdleTimeoutError and HandshakeTimeoutError unwrap to net.ErrClosed rather than
// context.DeadlineExceeded, but implement net.Error with Timeout() == true.
func quicDialTimedOut(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func quicDial(t *testing.T, dl *listener.Listener, hostPriv ed25519.PrivateKey, token string, flags byte) *quic.Conn {
	t.Helper()
	tlsConf := &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{link.DirectALPN3},
		ServerName:         link.EncodeDirectSNI(token, flags),
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPriv.Public()) {
				return errors.New("node cert key does not match host key")
			}
			return nil
		},
	}
	for attempt := range 2 {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		tr := &quic.Transport{Conn: pc}
		ctx, cancel := context.WithTimeout(context.Background(), quicDialAttemptTimeout)
		if token != "" {
			dl.HandlePunch(context.Background(), link.PunchReq{Token: token})
		}
		conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.Port()}, tlsConf, &quic.Config{HandshakeIdleTimeout: quicHandshakeIdleTimeout})
		cancel()
		if err == nil {
			t.Cleanup(func() {
				_ = conn.CloseWithError(0, "")
				_ = tr.Close()
				_ = pc.Close()
			})
			return conn
		}
		_ = tr.Close()
		_ = pc.Close()
		if attempt == 0 && quicDialTimedOut(err) {
			continue
		}
		t.Fatalf("quic dial: %v", err)
	}
	return nil
}

func quicSSH(t *testing.T, conn *quic.Conn, hostPub ssh.PublicKey, key ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	sc, chans, reqs, err := ssh.NewClientConn(&nodeQUICStreamConn{Stream: st, conn: conn}, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(hostPub),
	})
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	cl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { cl.Close() })
	return cl, nil
}

// ── minimal test-only Geneve client (uses shared linktest.GenevePacketConn) ──

type geneveChallenge struct {
	vni   uint32
	nonce [link.GeneveNonceLen]byte
}

type nodeGeneveTestClient struct {
	pc      net.PacketConn
	tr      *quic.Transport
	gpc     *linktest.GenevePacketConn
	relayTr *quic.Transport
	chalCh  chan geneveChallenge
	ackCh   chan uint32
}

func sendLatest[T any](ch chan T, v T) {
	for {
		select {
		case ch <- v:
			return
		default:
			select {
			case <-ch:
			default:
			}
		}
	}
}

func newNodeGeneveTestClient(t *testing.T) *nodeGeneveTestClient {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	gpc := linktest.NewGenevePacketConn(tr.WriteTo, pc.LocalAddr, nil)
	relayTr := &quic.Transport{Conn: gpc}
	cl := &nodeGeneveTestClient{
		pc:      pc,
		tr:      tr,
		gpc:     gpc,
		relayTr: relayTr,
		chalCh:  make(chan geneveChallenge, 8),
		ackCh:   make(chan uint32, 8),
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := tr.ReadNonQUICPacket(ctx, buf)
			if err != nil {
				return
			}
			raw := buf[:n]
			et, vni, ok := link.ParseGeneveHeader(raw)
			if !ok {
				continue
			}
			switch et {
			case link.GeneveProtoControl:
				payload := raw[link.GeneveHeaderLen:]
				if nonce, ok := link.DecodeGeneveBindChallenge(payload); ok {
					sendLatest(cl.chalCh, geneveChallenge{vni: vni, nonce: nonce})
				} else if link.IsGeneveBindAck(payload) {
					sendLatest(cl.ackCh, vni)
				}
			case link.GeneveProtoQUIC:
				if ua, ok := addr.(*net.UDPAddr); ok {
					if ip, ok := netip.AddrFromSlice(ua.IP); ok {
						gpc.Deliver(vni, netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port)), raw[link.GeneveHeaderLen:])
					}
				}
			}
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = gpc.Close()
		_ = relayTr.Close()
		_ = pc.Close()
		_ = tr.Close()
	})
	return cl
}

func (c *nodeGeneveTestClient) bind(ctx context.Context, rAddr *net.UDPAddr, vni uint32, tok string) error {
	// Drain stale control replies from any prior bind on this client.
drain:
	for {
		select {
		case <-c.chalCh:
		case <-c.ackCh:
		default:
			break drain
		}
	}

	req := link.EncodeGeneveBindReq(vni, tok)
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	var nonce [link.GeneveNonceLen]byte
	_, _ = c.tr.WriteTo(req, rAddr)
waitChal:
	for {
		select {
		case ch := <-c.chalCh:
			if ch.vni != vni {
				continue
			}
			nonce = ch.nonce
			break waitChal
		case <-tick.C:
			_, _ = c.tr.WriteTo(req, rAddr)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ans := link.EncodeGeneveBindAnswer(vni, nonce, tok)
	_, _ = c.tr.WriteTo(ans, rAddr)
	const reqRefreshEvery = 3
	retries := 0
	for {
		select {
		case ackVNI := <-c.ackCh:
			if ackVNI == vni {
				return nil
			}
		case ch := <-c.chalCh:
			if ch.vni != vni {
				continue
			}
			// A retransmitted BindReq replaces the relay's pending challenge
			// nonce for this peer; answer the newer challenge immediately.
			nonce = ch.nonce
			ans = link.EncodeGeneveBindAnswer(vni, nonce, tok)
			_, _ = c.tr.WriteTo(ans, rAddr)
		case <-tick.C:
			retries++
			if retries%reqRefreshEvery == 0 {
				_, _ = c.tr.WriteTo(req, rAddr)
			} else {
				_, _ = c.tr.WriteTo(ans, rAddr)
			}
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (c *nodeGeneveTestClient) dial(ctx context.Context, rAddr *net.UDPAddr, vni uint32, tokA string, targetPriv ed25519.PrivateKey, punchTok string, flags byte, alpn string) (*quic.Conn, error) {
	if err := c.bind(ctx, rAddr, vni, tokA); err != nil {
		return nil, err
	}
	if alpn == "" {
		alpn = link.DirectALPN3
	}
	ip, _ := netip.AddrFromSlice(rAddr.IP)
	gaddr := linktest.NewGeneveAddr(netip.AddrPortFrom(ip.Unmap(), uint16(rAddr.Port)), vni)
	tlsConf := &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{alpn},
		ServerName:         link.EncodeDirectSNI(punchTok, flags),
		MinVersion:         tls.VersionTLS13,
	}
	if targetPriv != nil {
		tlsConf.VerifyPeerCertificate = func(raw [][]byte, _ [][]*x509.Certificate) error {
			cert, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := cert.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(targetPriv.Public()) {
				return errors.New("cert mismatch")
			}
			return nil
		}
	}
	return c.relayTr.Dial(ctx, gaddr, tlsConf, &quic.Config{
		DisablePathMTUDiscovery: true,
		InitialPacketSize:       1200,
		HandshakeIdleTimeout:    quicHandshakeIdleTimeout,
	})
}

// armViaRelay drives one RelayControl through srv.serveRelay over an in-memory
// pipe and returns the node's answer, exactly as the server's armRelay does.
func armViaRelay(t *testing.T, srv *innerServer, ctrl link.RelayControl) link.RelayControlResp {
	t.Helper()
	node, caller := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.serveRelay(node)
	}()
	if err := proto.WriteRelayLine(caller, ctrl); err != nil {
		t.Fatal(err)
	}
	var resp link.RelayControlResp
	if err := proto.ReadRelayLine(caller, &resp); err != nil {
		t.Fatalf("read relay resp: %v", err)
	}
	_ = caller.Close()
	<-done
	return resp
}

func dialGeneveSSH(t *testing.T, dlR *listener.Listener, vni uint32, tokA string, b *innerServer, punchTok string, flags byte, key ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	cl := newNodeGeneveTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), quicDialAttemptTimeout)
	defer cancel()
	rAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.Port()}
	conn, err := cl.dial(ctx, rAddr, vni, tokA, b.hostPriv, punchTok, flags, "")
	if err != nil {
		return nil, err
	}
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0, "")
		return nil, err
	}
	sc, chans, reqs, err := ssh.NewClientConn(&nodeQUICStreamConn{Stream: st, conn: conn}, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(b.hostKey.PublicKey()),
	})
	if err != nil {
		_ = st.Close()
		_ = conn.CloseWithError(0, "")
		return nil, err
	}
	sshCl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { _ = sshCl.Close() })
	return sshCl, nil
}

// armPeerRelayPair arms both the relay slot on r and the target slot on b.
func armPeerRelayPair(t *testing.T, r *innerServer, dlR *listener.Listener, b *innerServer, vni uint32, tokA, tokB, punchTok string) {
	t.Helper()
	if resp := armViaRelay(t, r, link.RelayControl{Role: "relay", VNI: vni, TokenA: tokA, TokenB: tokB}); !resp.OK {
		t.Fatalf("arm relay slot: %+v", resp)
	}
	if resp := armViaRelay(t, b, link.RelayControl{
		Role:       "target",
		VNI:        vni,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
		Token:      tokB,
		PunchToken: punchTok,
	}); !resp.OK {
		t.Fatalf("arm target: %+v", resp)
	}
}

type resumeTestTransport struct {
	*linktest.StubRelayTransport
	srv     *innerServer
	mu      sync.Mutex
	offline bool
	last    net.Conn
	dials   int
	fails   int
}

type pipeDuplex struct{ net.Conn }

func (pipeDuplex) CloseWrite() error { return nil }

func newResumeTestTransport(srv *innerServer) *resumeTestTransport {
	u := &resumeTestTransport{srv: srv}
	u.StubRelayTransport = &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			hostKey := u.srv.hostKeyString()
			return &linktest.PunchFunc{
				ExchangeFn: func(link.PunchReq) (link.PunchResp, error) {
					return link.PunchResp{OK: true, Resume: true, HostKey: hostKey}, nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			u.mu.Lock()
			off := u.offline
			if off {
				u.fails++
				u.mu.Unlock()
				return nil, errors.New("offline")
			}
			u.mu.Unlock()

			cc, sc := net.Pipe()
			go u.srv.serveStream(sc)
			if err := proto.WriteStreamHeader(cc, proto.StreamSSHResume); err != nil {
				_ = cc.Close()
				return nil, err
			}
			u.mu.Lock()
			u.last = cc
			u.dials++
			u.mu.Unlock()
			return pipeDuplex{cc}, nil
		},
	}
	return u
}

func (u *resumeTestTransport) setOffline(v bool) {
	u.mu.Lock()
	u.offline = v
	u.mu.Unlock()
}

func (u *resumeTestTransport) cut() {
	u.mu.Lock()
	c := u.last
	u.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (u *resumeTestTransport) counts() (dials, fails int) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.dials, u.fails
}

func dialSSHOverResume(t *testing.T, srv *innerServer, tr *resumeTestTransport, k ssh.Signer, probeCh <-chan struct{}) *ssh.Client {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, err := tunndial.Dial(ctx, tunndial.Config{
		Relay:          "127.0.0.1:2222",
		Target:         "node.tunn",
		StunPrimary:    "off",
		DisableMDNS:    true,
		Log:            io.Discard,
		RelayTransport: tr,
		Probe:          probeCh,
	})
	if err != nil {
		t.Fatalf("dial.Dial(resume): %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	sc, chans, reqs, err := ssh.NewClientConn(conn, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatalf("inner ssh over resume: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { _ = cl.Close() })
	return cl
}
