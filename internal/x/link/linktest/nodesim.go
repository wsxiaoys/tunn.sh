package linktest

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"io"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
)

// TestHostKey generates an ed25519 host key for tests.
func TestHostKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

// AuthKeyLine renders priv's public key in authorized_keys form, the same value
// the node returns as host_key and the caller pins. Encoded directly in RFC 4253
// / RFC 8709 wire format so internal/x/link/linktest stays free of x/crypto/ssh.
func AuthKeyLine(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()
	pub := priv.Public().(ed25519.PublicKey)
	const keyType = "ssh-ed25519"
	wire := make([]byte, 4+len(keyType)+4+len(pub))
	binary.BigEndian.PutUint32(wire[0:4], uint32(len(keyType)))
	copy(wire[4:4+len(keyType)], keyType)
	off := 4 + len(keyType)
	binary.BigEndian.PutUint32(wire[off:off+4], uint32(len(pub)))
	copy(wire[off+4:], pub)
	return keyType + " " + base64.StdEncoding.EncodeToString(wire)
}

// SelfSignedCert builds a TLS cert whose key is priv (ed25519), the same shape
// the node mints for its QUIC listener.
func SelfSignedCert(priv ed25519.PrivateKey) (tls.Certificate, error) {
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

// EchoBackend echoes whatever the caller sends, then half-closes its write
// side, so a direct link round-trips and the caller sees a clean EOF.
func EchoBackend(c net.Conn) {
	_, _ = io.Copy(c, c)
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// TestNode is a simulated node direct listener bound on loopback.
type TestNode struct {
	HostKeyLine string
	Port        int
	Sim         *NodeSim
}

// StartTestNode starts a plain (unfiltered) NodeSim bound on loopback.
func StartTestNode(t *testing.T, key ed25519.PrivateKey, token string, backend func(net.Conn)) *TestNode {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sim := StartSim(t, key, token, pc, nil, backend)
	return &TestNode{HostKeyLine: AuthKeyLine(t, key), Port: sim.Port, Sim: sim}
}

// NodeSim is a minimal node direct listener: a UDP PacketConn handed to
// quic.Transport that answers non-QUIC punch pings and Geneve Bind/QUIC
// datagrams, optionally sprays probes at caller candidates, and serves
// accepted QUIC streams into backend.
type NodeSim struct {
	Port     int
	PC       net.PacketConn
	Tr       *quic.Transport
	Ln       *quic.Listener
	GenevePC *GenevePacketConn
	RelayTr  *quic.Transport
	RelayLn  *quic.Listener
	stop     chan struct{}
	once     sync.Once
}

// StartSim starts a NodeSim over pc (taking ownership of pc on cleanup).
func StartSim(t *testing.T, key ed25519.PrivateKey, token string, pc net.PacketConn, sprayAt []*net.UDPAddr, backend func(net.Conn)) *NodeSim {
	t.Helper()
	cert, err := SelfSignedCert(key)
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
	genevePC := NewGenevePacketConn(tr.WriteTo, pc.LocalAddr, stop)
	relayTr := &quic.Transport{Conn: genevePC}
	relayLn, err := relayTr.Listen(tlsConf, &quic.Config{DisablePathMTUDiscovery: true, InitialPacketSize: 1200})
	if err != nil {
		_ = relayTr.Close()
		_ = genevePC.Close()
		_ = ln.Close()
		_ = tr.Close()
		t.Fatal(err)
	}
	sim := &NodeSim{
		Port:     pc.LocalAddr().(*net.UDPAddr).Port,
		PC:       pc,
		Tr:       tr,
		Ln:       ln,
		GenevePC: genevePC,
		RelayTr:  relayTr,
		RelayLn:  relayLn,
		stop:     stop,
	}
	t.Cleanup(func() { sim.Close() })
	go sim.accept(ln, backend)
	go sim.accept(relayLn, backend)
	go sim.answerProbes(token)
	if len(sprayAt) > 0 {
		go sim.Spray(sprayAt)
	}
	return sim
}

func (s *NodeSim) accept(ln *quic.Listener, backend func(net.Conn)) {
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
			backend(&SimStream{Stream: st, R: br, Conn: conn})
		}(conn)
	}
}

func (s *NodeSim) answerProbes(token string) {
	buf := make([]byte, 65535)
	var nonce [link.GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	for {
		n, addr, err := s.Tr.ReadNonQUICPacket(context.Background(), buf)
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
							_, _ = s.Tr.WriteTo(link.EncodeGeneveBindChallenge(vni, nonce), addr)
						}
					case link.GeneveBindAnswer:
						if got, _, ok := link.DecodeGeneveBindAnswer(payload); ok && got == nonce {
							_, _ = s.Tr.WriteTo(link.EncodeGeneveBindAck(vni), addr)
						}
					}
				}
			case link.GeneveProtoQUIC:
				if ap, ok := UDPAddrPort(addr); ok {
					s.GenevePC.Deliver(vni, ap, b[link.GeneveHeaderLen:])
				}
			}
			continue
		}
		if !link.IsPunchProbe(b) {
			continue
		}
		if (token == "" || link.PunchToken(b) == token) && link.PunchKind(b) == link.PunchKindPing {
			_, _ = s.Tr.WriteTo(link.EncodePunchProbe(link.PunchKindPong, link.PunchToken(b)), addr)
		}
	}
}

// Spray sends punch pings at addrs periodically until the sim is closed.
func (s *NodeSim) Spray(addrs []*net.UDPAddr) {
	pkt := link.EncodePunchProbe(link.PunchKindPing, "spray")
	for {
		for _, a := range addrs {
			_, _ = s.Tr.WriteTo(pkt, a)
		}
		select {
		case <-s.stop:
			return
		case <-time.After(80 * time.Millisecond):
		}
	}
}

// Close shuts down the NodeSim and its underlying sockets.
func (s *NodeSim) Close() {
	s.once.Do(func() {
		close(s.stop)
		if s.RelayLn != nil {
			_ = s.RelayLn.Close()
		}
		if s.RelayTr != nil {
			_ = s.RelayTr.Close()
		}
		if s.GenevePC != nil {
			_ = s.GenevePC.Close()
		}
		_ = s.Ln.Close()
		_ = s.Tr.Close()
		_ = s.PC.Close()
	})
}

// SimStream adapts a QUIC stream to net.Conn (with CloseWrite) for test backends.
type SimStream struct {
	*quic.Stream
	R    io.Reader
	Conn *quic.Conn
}

func (s *SimStream) Read(b []byte) (int, error) {
	if s.R != nil {
		return s.R.Read(b)
	}
	return s.Stream.Read(b)
}

func (s *SimStream) LocalAddr() net.Addr  { return s.Conn.LocalAddr() }
func (s *SimStream) RemoteAddr() net.Addr { return s.Conn.RemoteAddr() }
func (s *SimStream) CloseWrite() error    { return s.Stream.Close() }
func (s *SimStream) Close() error {
	s.Stream.CancelRead(0)
	err := s.Stream.Close()
	_ = s.Conn.CloseWithError(0, "")
	return err
}

// DelayPacketConn delays each outgoing datagram by d; reads delegate directly
// to the underlying PacketConn.
type DelayPacketConn struct {
	net.PacketConn
	d    time.Duration
	done chan struct{}
	once sync.Once
}

// NewDelayPacketConn wraps pc so each WriteTo is delayed by d.
func NewDelayPacketConn(pc net.PacketConn, d time.Duration) *DelayPacketConn {
	return &DelayPacketConn{PacketConn: pc, d: d, done: make(chan struct{})}
}

func (c *DelayPacketConn) WriteTo(b []byte, addr net.Addr) (int, error) {
	if c.d <= 0 {
		return c.PacketConn.WriteTo(b, addr)
	}
	cp := append([]byte(nil), b...)
	go func() {
		t := time.NewTimer(c.d)
		defer t.Stop()
		select {
		case <-t.C:
			_, _ = c.PacketConn.WriteTo(cp, addr)
		case <-c.done:
		}
	}()
	return len(b), nil
}

func (c *DelayPacketConn) Close() error {
	c.once.Do(func() { close(c.done) })
	return c.PacketConn.Close()
}

// SimV3 is a rung-3-capable stand-in for the node's direct listener: it checks
// DirectALPN3 + SNI token and dispatches DirectFlagDiag to diagBackend.
type SimV3 struct {
	Port          int
	PC            net.PacketConn
	Tr            *quic.Transport
	Ln            *quic.Listener
	acceptTimeout time.Duration
	once          sync.Once
}

// HasALPN3 reports whether protos contains link.DirectALPN3.
func HasALPN3(protos []string) bool {
	for _, p := range protos {
		if p == link.DirectALPN3 {
			return true
		}
	}
	return false
}

// StartSimV3 starts a rung-3 stand-in node on loopback, optionally delaying
// outgoing datagrams by d when d > 0.
func StartSimV3(t *testing.T, key ed25519.PrivateKey, token string, enableV3 bool, d, acceptTimeout time.Duration, backend, diagBackend func(net.Conn)) *SimV3 {
	t.Helper()
	realPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	var pc net.PacketConn = realPC
	if d > 0 {
		pc = NewDelayPacketConn(realPC, d)
	}
	cert, err := SelfSignedCert(key)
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
			if !enableV3 || !HasALPN3(h.SupportedProtos) {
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
	s := &SimV3{Port: realPC.LocalAddr().(*net.UDPAddr).Port, PC: pc, Tr: tr, Ln: ln, acceptTimeout: acceptTimeout}
	t.Cleanup(func() { s.Close() })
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
				ss := &SimStream{Stream: st, Conn: conn}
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

// Close shuts down the SimV3 listener and underlying socket.
func (s *SimV3) Close() {
	s.once.Do(func() {
		_ = s.Ln.Close()
		_ = s.Tr.Close()
		_ = s.PC.Close()
	})
}
