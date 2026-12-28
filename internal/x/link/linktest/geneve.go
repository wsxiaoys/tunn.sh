package linktest

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
)

// GeneveAddr identifies a Geneve peer by (VNI, UDP AddrPort) for tests.
type GeneveAddr struct {
	VNI      uint32
	AddrPort netip.AddrPort
}

// NewGeneveAddr constructs a GeneveAddr for ap and vni.
func NewGeneveAddr(ap netip.AddrPort, vni uint32) GeneveAddr {
	return GeneveAddr{VNI: vni, AddrPort: ap}
}

func (a GeneveAddr) Network() string { return "geneve" }
func (a GeneveAddr) String() string {
	return strconv.FormatUint(uint64(a.VNI), 10) + "@" + a.AddrPort.String()
}

// UDPAddrPort normalizes a net.Addr (typically *net.UDPAddr) into an unmapped
// netip.AddrPort.
func UDPAddrPort(addr net.Addr) (netip.AddrPort, bool) {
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

type genevePkt struct {
	addr GeneveAddr
	data []byte
}

// GenevePacketConn is a virtual net.PacketConn for tests that strips/prepends
// the 8-byte Geneve QUIC header using only the public internal/x/link wire
// helpers.
type GenevePacketConn struct {
	writeTo   func([]byte, net.Addr) (int, error)
	localAddr func() net.Addr
	in        chan genevePkt
	closed    chan struct{}
	once      sync.Once
}

// NewGenevePacketConn constructs a GenevePacketConn backed by writeTo/localAddr.
// If stop is non-nil, closing stop closes the PacketConn.
func NewGenevePacketConn(writeTo func([]byte, net.Addr) (int, error), localAddr func() net.Addr, stop <-chan struct{}) *GenevePacketConn {
	g := &GenevePacketConn{
		writeTo:   writeTo,
		localAddr: localAddr,
		in:        make(chan genevePkt, 256),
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

// Deliver enqueues a Geneve-unwrapped QUIC payload from (vni, ap) for ReadFrom.
func (g *GenevePacketConn) Deliver(vni uint32, ap netip.AddrPort, payload []byte) {
	cp := make([]byte, len(payload))
	copy(cp, payload)
	select {
	case g.in <- genevePkt{addr: GeneveAddr{VNI: vni, AddrPort: ap}, data: cp}:
	case <-g.closed:
	default:
	}
}

func (g *GenevePacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case pkt := <-g.in:
		return copy(p, pkt.data), pkt.addr, nil
	case <-g.closed:
		return 0, nil, net.ErrClosed
	}
}

func (g *GenevePacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	ga, ok := addr.(GeneveAddr)
	if !ok {
		return 0, errors.New("linktest.GenevePacketConn: unexpected addr type")
	}
	buf := make([]byte, link.GeneveHeaderLen+len(p))
	link.WriteGeneveHeader(buf, link.GeneveProtoQUIC, ga.VNI)
	copy(buf[link.GeneveHeaderLen:], p)
	if _, err := g.writeTo(buf, net.UDPAddrFromAddrPort(ga.AddrPort)); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (g *GenevePacketConn) Close() error {
	g.once.Do(func() { close(g.closed) })
	return nil
}

func (g *GenevePacketConn) LocalAddr() net.Addr              { return g.localAddr() }
func (g *GenevePacketConn) SetDeadline(time.Time) error      { return nil }
func (g *GenevePacketConn) SetReadDeadline(time.Time) error  { return nil }
func (g *GenevePacketConn) SetWriteDeadline(time.Time) error { return nil }

// StartFakeGeneveRelay spins up a loopback UDP socket that answers Geneve
// 3-way Bind handshakes. When targetKey is non-nil it also runs a virtual
// Geneve QUIC listener (modeling target B) and hands accepted streams to
// handle; when targetKey is nil it drops GeneveProtoQUIC packets (modeling a
// target B that never bound to R).
func StartFakeGeneveRelay(t *testing.T, targetKey ed25519.PrivateKey, rejectTLS bool, handle func(*quic.Stream, *quic.Conn)) int {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var (
		gpc     *GenevePacketConn
		relayTr *quic.Transport
		ln      *quic.EarlyListener
	)
	if targetKey != nil {
		cert, err := SelfSignedCert(targetKey)
		if err != nil {
			_ = pc.Close()
			t.Fatal(err)
		}
		gpc = NewGenevePacketConn(pc.WriteTo, pc.LocalAddr, stop)
		relayTr = &quic.Transport{Conn: gpc}
		tlsConf := &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{link.DirectALPN3},
			MinVersion:   tls.VersionTLS13,
		}
		if rejectTLS {
			tlsConf.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
				return nil, errors.New("rejected")
			}
		}
		ln, err = relayTr.ListenEarly(tlsConf, &quic.Config{Allow0RTT: true, DisablePathMTUDiscovery: true, InitialPacketSize: 1200})
		if err != nil {
			_ = relayTr.Close()
			_ = gpc.Close()
			_ = pc.Close()
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		close(stop)
		if ln != nil {
			_ = ln.Close()
		}
		if relayTr != nil {
			_ = relayTr.Close()
		}
		if gpc != nil {
			_ = gpc.Close()
		}
		_ = pc.Close()
	})

	go func() {
		buf := make([]byte, 65535)
		var nonce [link.GeneveNonceLen]byte
		for i := range nonce {
			nonce[i] = byte(i + 1)
		}
		for {
			n, addr, err := pc.ReadFrom(buf)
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
				if len(payload) == 0 {
					continue
				}
				switch payload[0] {
				case link.GeneveBindReq:
					if _, ok := link.DecodeGeneveBindReq(payload); ok {
						_, _ = pc.WriteTo(link.EncodeGeneveBindChallenge(vni, nonce), addr)
					}
				case link.GeneveBindAnswer:
					if got, _, ok := link.DecodeGeneveBindAnswer(payload); ok && got == nonce {
						_, _ = pc.WriteTo(link.EncodeGeneveBindAck(vni), addr)
					}
				}
			case link.GeneveProtoQUIC:
				if gpc != nil {
					if ap, ok := UDPAddrPort(addr); ok {
						gpc.Deliver(vni, ap, raw[link.GeneveHeaderLen:])
					}
				}
			}
		}
	}()

	if ln != nil {
		go func() {
			for {
				conn, err := ln.Accept(ctx)
				if err != nil {
					return
				}
				go func(c *quic.Conn) {
					defer c.CloseWithError(0, "")
					st, err := c.AcceptStream(ctx)
					if err != nil {
						return
					}
					if handle != nil {
						handle(st, c)
					}
				}(conn)
			}
		}()
	}

	return pc.LocalAddr().(*net.UDPAddr).Port
}
