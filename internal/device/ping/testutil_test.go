package ping

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"io"
	"math/big"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/x/link"
)

// testGeneveAddr identifies a Geneve peer by (VNI, UDP AddrPort) for ping tests.
type testGeneveAddr struct {
	vni uint32
	ap  netip.AddrPort
}

func (a testGeneveAddr) Network() string { return "geneve" }
func (a testGeneveAddr) String() string {
	return strconv.FormatUint(uint64(a.vni), 10) + "@" + a.ap.String()
}

func testUDPAddrPort(addr net.Addr) (netip.AddrPort, bool) {
	if ua, ok := addr.(*net.UDPAddr); ok && ua != nil {
		ip, ok := netip.AddrFromSlice(ua.IP)
		if !ok || ua.Port <= 0 || ua.Port > 65535 {
			return netip.AddrPort{}, false
		}
		return netip.AddrPortFrom(ip.Unmap(), uint16(ua.Port)), true
	}
	ap, err := netip.ParseAddrPort(addr.String())
	if err != nil {
		return netip.AddrPort{}, false
	}
	return netip.AddrPortFrom(ap.Addr().Unmap(), ap.Port()), true
}

type testGenevePkt struct {
	addr testGeneveAddr
	data []byte
}

// testGenevePacketConn is a minimal virtual net.PacketConn for ping tests that
// strips/prepends the 8-byte Geneve QUIC header without importing the private
// internal/x/link/internal/geneve package.
type testGenevePacketConn struct {
	writeTo   func([]byte, net.Addr) (int, error)
	localAddr func() net.Addr
	in        chan testGenevePkt
	closed    chan struct{}
	once      sync.Once
}

func newTestGenevePacketConn(writeTo func([]byte, net.Addr) (int, error), localAddr func() net.Addr, stop <-chan struct{}) *testGenevePacketConn {
	g := &testGenevePacketConn{
		writeTo:   writeTo,
		localAddr: localAddr,
		in:        make(chan testGenevePkt, 256),
		closed:    make(chan struct{}),
	}
	if stop != nil {
		go func() {
			select {
			case <-stop:
				_ = g.Close()
			case <-g.closed:
			}
		}()
	}
	return g
}

func (g *testGenevePacketConn) Deliver(vni uint32, ap netip.AddrPort, payload []byte) {
	cp := make([]byte, len(payload))
	copy(cp, payload)
	select {
	case g.in <- testGenevePkt{addr: testGeneveAddr{vni: vni, ap: ap}, data: cp}:
	case <-g.closed:
	default:
	}
}

func (g *testGenevePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case pkt := <-g.in:
		return copy(p, pkt.data), pkt.addr, nil
	case <-g.closed:
		return 0, nil, net.ErrClosed
	}
}

func (g *testGenevePacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	ga, ok := addr.(testGeneveAddr)
	if !ok {
		return 0, errors.New("testGenevePacketConn: unexpected addr type")
	}
	buf := make([]byte, link.GeneveHeaderLen+len(p))
	link.WriteGeneveHeader(buf, link.GeneveProtoQUIC, ga.vni)
	copy(buf[link.GeneveHeaderLen:], p)
	if _, err := g.writeTo(buf, net.UDPAddrFromAddrPort(ga.ap)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (g *testGenevePacketConn) Close() error {
	g.once.Do(func() { close(g.closed) })
	return nil
}

func (g *testGenevePacketConn) LocalAddr() net.Addr              { return g.localAddr() }
func (g *testGenevePacketConn) SetDeadline(time.Time) error      { return nil }
func (g *testGenevePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (g *testGenevePacketConn) SetWriteDeadline(time.Time) error { return nil }

func testHostKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func authKeyLine(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func selfSignedCert(priv ed25519.PrivateKey) (tls.Certificate, error) {
	pub := priv.Public().(ed25519.PublicKey)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tunn.sh test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, nil
}

func hasCandidateType(cands []link.Candidate, typ string) bool {
	for _, c := range cands {
		if c.Type == typ {
			return true
		}
	}
	return false
}

// testNode is a node sim bound on loopback.
type testNode struct {
	hostKeyLine string
	port        int
	sim         *nodeSim
}

func startTestNode(t *testing.T, key ed25519.PrivateKey, token string, backend func(net.Conn)) *testNode {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sim := startSim(t, key, token, pc, nil, backend)
	return &testNode{hostKeyLine: authKeyLine(t, key), port: sim.port, sim: sim}
}

type nodeSim struct {
	port     int
	pc       net.PacketConn
	tr       *quic.Transport
	ln       *quic.Listener
	genevePC *testGenevePacketConn
	relayTr  *quic.Transport
	relayLn  *quic.Listener
	stop     chan struct{}
	once     sync.Once
}

func startSim(t *testing.T, key ed25519.PrivateKey, token string, pc net.PacketConn, sprayAt []*net.UDPAddr, backend func(net.Conn)) *nodeSim {
	t.Helper()
	cert, err := selfSignedCert(key)
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	v3 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if token != "" {
				tok, _, ok := link.ParseDirectSNI(h.ServerName)
				if !ok || tok != token {
					return nil, errors.New("sim: bad token")
				}
			}
			return v3, nil
		},
	}
	ln, err := tr.Listen(tlsConf, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	genevePC := newTestGenevePacketConn(tr.WriteTo, pc.LocalAddr, stop)
	relayTr := &quic.Transport{Conn: genevePC}
	relayLn, err := relayTr.Listen(tlsConf, &quic.Config{DisablePathMTUDiscovery: true, InitialPacketSize: 1200})
	if err != nil {
		_ = relayTr.Close()
		_ = genevePC.Close()
		_ = ln.Close()
		_ = tr.Close()
		t.Fatal(err)
	}
	sim := &nodeSim{
		port:     pc.LocalAddr().(*net.UDPAddr).Port,
		pc:       pc,
		tr:       tr,
		ln:       ln,
		genevePC: genevePC,
		relayTr:  relayTr,
		relayLn:  relayLn,
		stop:     stop,
	}
	t.Cleanup(func() { sim.close() })
	go sim.accept(ln, backend)
	go sim.accept(relayLn, backend)
	go sim.answerProbes(token)
	if len(sprayAt) > 0 {
		go sim.spray(sprayAt)
	}
	return sim
}

func (s *nodeSim) accept(ln *quic.Listener, backend func(net.Conn)) {
	for {
		conn, err := ln.Accept(context.Background())
		if err != nil {
			return
		}
		go func(conn *quic.Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			st, err := conn.AcceptStream(ctx)
			if err != nil {
				return
			}
			br := bufio.NewReader(st)
			backend(&simStream{Stream: st, r: br, conn: conn})
		}(conn)
	}
}

func (s *nodeSim) answerProbes(token string) {
	buf := make([]byte, 65535)
	var nonce [link.GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	for {
		n, addr, err := s.tr.ReadNonQUICPacket(context.Background(), buf)
		if err != nil {
			return
		}
		b := buf[:n]
		if et, vni, ok := link.ParseGeneveHeader(b); ok {
			switch et {
			case link.GeneveProtoControl:
				payload := b[link.GeneveHeaderLen:]
				if len(payload) > 0 {
					switch payload[0] {
					case link.GeneveBindReq:
						if _, ok := link.DecodeGeneveBindReq(payload); ok {
							_, _ = s.tr.WriteTo(link.EncodeGeneveBindChallenge(vni, nonce), addr)
						}
					case link.GeneveBindAnswer:
						if got, ok := link.DecodeGeneveBindAnswer(payload); ok && got == nonce {
							_, _ = s.tr.WriteTo(link.EncodeGeneveBindAck(vni), addr)
						}
					}
				}
			case link.GeneveProtoQUIC:
				if ap, ok := testUDPAddrPort(addr); ok {
					s.genevePC.Deliver(vni, ap, b[link.GeneveHeaderLen:])
				}
			}
			continue
		}
		if !link.IsPunchProbe(b) {
			continue
		}
		if (token == "" || link.PunchToken(b) == token) && link.PunchKind(b) == link.PunchKindPing {
			_, _ = s.tr.WriteTo(link.EncodePunchProbe(link.PunchKindPong, link.PunchToken(b)), addr)
		}
	}
}

func (s *nodeSim) spray(addrs []*net.UDPAddr) {
	pkt := link.EncodePunchProbe(link.PunchKindPing, "spray")
	for {
		for _, a := range addrs {
			_, _ = s.tr.WriteTo(pkt, a)
		}
		select {
		case <-s.stop:
			return
		case <-time.After(80 * time.Millisecond):
		}
	}
}

func (s *nodeSim) close() {
	s.once.Do(func() {
		close(s.stop)
		if s.relayLn != nil {
			_ = s.relayLn.Close()
		}
		if s.relayTr != nil {
			_ = s.relayTr.Close()
		}
		if s.genevePC != nil {
			_ = s.genevePC.Close()
		}
		_ = s.ln.Close()
		_ = s.tr.Close()
		_ = s.pc.Close()
	})
}

type simStream struct {
	*quic.Stream
	r    *bufio.Reader
	conn *quic.Conn
}

func (s *simStream) Read(b []byte) (int, error) {
	if s.r != nil {
		return s.r.Read(b)
	}
	return s.Stream.Read(b)
}
func (s *simStream) Close() error         { return s.Stream.Close() }
func (s *simStream) LocalAddr() net.Addr  { return s.conn.LocalAddr() }
func (s *simStream) RemoteAddr() net.Addr { return s.conn.RemoteAddr() }
func (s *simStream) CloseWrite() error    { return s.Stream.Close() }

func echoBackend(c net.Conn) {
	_, _ = io.Copy(c, c)
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

type simV3 struct {
	port          int
	pc            net.PacketConn
	tr            *quic.Transport
	ln            *quic.Listener
	acceptTimeout time.Duration
}

func hasALPN3(protos []string) bool {
	for _, p := range protos {
		if p == link.DirectALPN3 {
			return true
		}
	}
	return false
}

func startSimV3(t *testing.T, key ed25519.PrivateKey, token string, enableV3 bool, acceptTimeout time.Duration, backend, diagBackend func(net.Conn)) *simV3 {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	cert, err := selfSignedCert(key)
	if err != nil {
		_ = pc.Close()
		t.Fatal(err)
	}
	v3 := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{link.DirectALPN3}, MinVersion: tls.VersionTLS13}
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{link.DirectALPN3},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if !enableV3 || !hasALPN3(h.SupportedProtos) {
				return nil, errors.New("sim: unsupported ALPN")
			}
			tok, _, ok := link.ParseDirectSNI(h.ServerName)
			if !ok || (token != "" && tok != token) {
				return nil, errors.New("sim: bad token")
			}
			return v3, nil
		},
	}, &quic.Config{})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatal(err)
	}
	s := &simV3{port: pc.LocalAddr().(*net.UDPAddr).Port, pc: pc, tr: tr, ln: ln, acceptTimeout: acceptTimeout}
	var closeOnce sync.Once
	t.Cleanup(func() {
		closeOnce.Do(func() {
			_ = ln.Close()
			_ = tr.Close()
			_ = pc.Close()
		})
	})
	go func() {
		for {
			conn, err := ln.Accept(context.Background())
			if err != nil {
				return
			}
			go func(conn *quic.Conn) {
				defer func() { _ = conn.CloseWithError(0, "") }()
				ctx, cancel := context.WithTimeout(context.Background(), s.acceptTimeout)
				defer cancel()
				st, err := conn.AcceptStream(ctx)
				if err != nil {
					return
				}
				ss := &simStream{Stream: st, conn: conn}
				_, flags, _ := link.ParseDirectSNI(conn.ConnectionState().TLS.ServerName)
				if flags&link.DirectFlagDiag != 0 && diagBackend != nil {
					diagBackend(ss)
					return
				}
				backend(ss)
			}(conn)
		}
	}()
	return s
}
