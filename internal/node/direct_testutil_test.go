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
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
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

func quicDial(t *testing.T, dl *listener.Listener, hostPriv ed25519.PrivateKey, token string, flags byte) *quic.Conn {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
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
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.Port()}, tlsConf, &quic.Config{HandshakeIdleTimeout: 15 * time.Second})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatalf("quic dial: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
		_ = tr.Close()
		_ = pc.Close()
	})
	return conn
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

// ── minimal test-only Geneve client (uses only public internal/x/link wire) ──

type nodeGeneveAddr struct {
	vni uint32
	ap  netip.AddrPort
}

func (a nodeGeneveAddr) Network() string { return "geneve" }
func (a nodeGeneveAddr) String() string {
	return strconv.FormatUint(uint64(a.vni), 10) + "@" + a.ap.String()
}

type nodeGenevePkt struct {
	addr nodeGeneveAddr
	data []byte
}

type nodeGenevePacketConn struct {
	writeTo   func([]byte, net.Addr) (int, error)
	localAddr func() net.Addr
	in        chan nodeGenevePkt
	closed    chan struct{}
	once      sync.Once
}

func newNodeGenevePacketConn(writeTo func([]byte, net.Addr) (int, error), localAddr func() net.Addr) *nodeGenevePacketConn {
	return &nodeGenevePacketConn{
		writeTo:   writeTo,
		localAddr: localAddr,
		in:        make(chan nodeGenevePkt, 256),
		closed:    make(chan struct{}),
	}
}

func (g *nodeGenevePacketConn) deliver(vni uint32, ap netip.AddrPort, payload []byte) {
	cp := append([]byte(nil), payload...)
	select {
	case g.in <- nodeGenevePkt{addr: nodeGeneveAddr{vni: vni, ap: ap}, data: cp}:
	case <-g.closed:
	default:
	}
}

func (g *nodeGenevePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case pkt := <-g.in:
		return copy(p, pkt.data), pkt.addr, nil
	case <-g.closed:
		return 0, nil, net.ErrClosed
	}
}

func (g *nodeGenevePacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	ga, ok := addr.(nodeGeneveAddr)
	if !ok {
		return 0, errors.New("unexpected addr type")
	}
	buf := make([]byte, link.GeneveHeaderLen+len(p))
	link.WriteGeneveHeader(buf, link.GeneveProtoQUIC, ga.vni)
	copy(buf[link.GeneveHeaderLen:], p)
	if _, err := g.writeTo(buf, net.UDPAddrFromAddrPort(ga.ap)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (g *nodeGenevePacketConn) Close() error {
	g.once.Do(func() { close(g.closed) })
	return nil
}
func (g *nodeGenevePacketConn) LocalAddr() net.Addr              { return g.localAddr() }
func (g *nodeGenevePacketConn) SetDeadline(time.Time) error      { return nil }
func (g *nodeGenevePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (g *nodeGenevePacketConn) SetWriteDeadline(time.Time) error { return nil }

type nodeGeneveTestClient struct {
	pc      net.PacketConn
	tr      *quic.Transport
	gpc     *nodeGenevePacketConn
	relayTr *quic.Transport
	chalCh  chan [link.GeneveNonceLen]byte
	ackCh   chan struct{}
}

func newNodeGeneveTestClient(t *testing.T) *nodeGeneveTestClient {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	gpc := newNodeGenevePacketConn(tr.WriteTo, pc.LocalAddr)
	relayTr := &quic.Transport{Conn: gpc}
	cl := &nodeGeneveTestClient{
		pc:      pc,
		tr:      tr,
		gpc:     gpc,
		relayTr: relayTr,
		chalCh:  make(chan [link.GeneveNonceLen]byte, 8),
		ackCh:   make(chan struct{}, 8),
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
					select {
					case cl.chalCh <- nonce:
					default:
					}
				} else if link.IsGeneveBindAck(payload) {
					select {
					case cl.ackCh <- struct{}{}:
					default:
					}
				}
			case link.GeneveProtoQUIC:
				if ua, ok := addr.(*net.UDPAddr); ok {
					if ip, ok := netip.AddrFromSlice(ua.IP); ok {
						gpc.deliver(vni, netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port)), raw[link.GeneveHeaderLen:])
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
	req := link.EncodeGeneveBindReq(vni, tok)
	tick := time.NewTicker(40 * time.Millisecond)
	defer tick.Stop()
	var nonce [link.GeneveNonceLen]byte
	_, _ = c.tr.WriteTo(req, rAddr)
waitChal:
	for {
		select {
		case nonce = <-c.chalCh:
			break waitChal
		case <-tick.C:
			_, _ = c.tr.WriteTo(req, rAddr)
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	ans := link.EncodeGeneveBindAnswer(vni, nonce)
	_, _ = c.tr.WriteTo(ans, rAddr)
	for {
		select {
		case <-c.ackCh:
			return nil
		case <-tick.C:
			_, _ = c.tr.WriteTo(ans, rAddr)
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
	gaddr := nodeGeneveAddr{vni: vni, ap: netip.AddrPortFrom(ip.Unmap(), uint16(rAddr.Port))}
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
		HandshakeIdleTimeout:    15 * time.Second,
	})
}
