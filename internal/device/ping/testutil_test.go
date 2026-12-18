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
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/geneve"
)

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

func hasCandidateType(cands []proto.Candidate, typ string) bool {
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
	genevePC *geneve.PacketConn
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
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if token != "" {
				tok, _, ok := proto.ParseDirectSNI(h.ServerName)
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
	genevePC := geneve.NewPacketConn(tr.WriteTo, pc.LocalAddr, stop)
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
	var nonce [proto.GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	for {
		n, addr, err := s.tr.ReadNonQUICPacket(context.Background(), buf)
		if err != nil {
			return
		}
		b := buf[:n]
		if et, vni, ok := proto.ParseGeneveHeader(b); ok {
			switch et {
			case proto.GeneveProtoControl:
				payload := b[proto.GeneveHeaderLen:]
				if len(payload) > 0 {
					switch payload[0] {
					case proto.GeneveBindReq:
						if _, ok := proto.DecodeGeneveBindReq(payload); ok {
							_, _ = s.tr.WriteTo(proto.EncodeGeneveBindChallenge(vni, nonce), addr)
						}
					case proto.GeneveBindAnswer:
						if got, ok := proto.DecodeGeneveBindAnswer(payload); ok && got == nonce {
							_, _ = s.tr.WriteTo(proto.EncodeGeneveBindAck(vni), addr)
						}
					}
				}
			case proto.GeneveProtoQUIC:
				if ap, ok := geneve.UDPAddrPort(addr); ok {
					s.genevePC.Deliver(vni, ap, b[proto.GeneveHeaderLen:])
				}
			}
			continue
		}
		if !proto.IsPunchProbe(b) {
			continue
		}
		if (token == "" || proto.PunchToken(b) == token) && proto.PunchKind(b) == proto.PunchKindPing {
			_, _ = s.tr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPong, proto.PunchToken(b)), addr)
		}
	}
}

func (s *nodeSim) spray(addrs []*net.UDPAddr) {
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, "spray")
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
		if p == proto.DirectALPN3 {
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
	v3 := &tls.Config{Certificates: []tls.Certificate{cert}, NextProtos: []string{proto.DirectALPN3}, MinVersion: tls.VersionTLS13}
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{proto.DirectALPN3},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if !enableV3 || !hasALPN3(h.SupportedProtos) {
				return nil, errors.New("sim: unsupported ALPN")
			}
			tok, _, ok := proto.ParseDirectSNI(h.ServerName)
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
				_, flags, _ := proto.ParseDirectSNI(conn.ConnectionState().TLS.ServerName)
				if flags&proto.DirectFlagDiag != 0 && diagBackend != nil {
					diagBackend(ss)
					return
				}
				backend(ss)
			}(conn)
		}
	}()
	return s
}
