//go:build !windows

package tunsim

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"golang.org/x/net/dns/dnsmessage"
	wgtun "golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv6"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/testing/natlab"
)

var (
	publicEchoIP = netip.MustParseAddr("93.184.216.34")
	publicCNIP   = netip.MustParseAddr("223.5.5.5")
)

const (
	publicEchoHost = "echo.example"
	directTestHost = "direct.example"
	cnBypassHost   = "baidu.com"
	echoPort       = uint16(9000)
)

// simPipeTUN is an in-memory wireguard-go tun.Device that passes every packet
// entering tun.Engine through fakeOSRouter.InspectTUNInbound.
type simPipeTUN struct {
	rxCh      chan []byte
	txCh      chan []byte
	events    chan wgtun.Event
	mtu       int
	router    *fakeOSRouter
	closeOnce sync.Once
	closed    chan struct{}
}

func newSimPipeTUN(mtu int, router *fakeOSRouter) *simPipeTUN {
	return &simPipeTUN{
		rxCh:   make(chan []byte, 256),
		txCh:   make(chan []byte, 256),
		events: make(chan wgtun.Event, 1),
		mtu:    mtu,
		router: router,
		closed: make(chan struct{}),
	}
}

func (p *simPipeTUN) File() *os.File { return nil }

func (p *simPipeTUN) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case <-p.closed:
		return 0, os.ErrClosed
	case pkt := <-p.rxCh:
		if p.router != nil {
			p.router.InspectTUNInbound(pkt)
		}
		n := copy(bufs[0][offset:], pkt)
		sizes[0] = n
		return 1, nil
	}
}

func (p *simPipeTUN) Write(bufs [][]byte, offset int) (int, error) {
	written := 0
	for _, b := range bufs {
		if offset > len(b) {
			continue
		}
		cp := make([]byte, len(b)-offset)
		copy(cp, b[offset:])
		select {
		case <-p.closed:
			return written, os.ErrClosed
		case p.txCh <- cp:
			written++
		}
	}
	return written, nil
}

func (p *simPipeTUN) MTU() (int, error)          { return p.mtu, nil }
func (p *simPipeTUN) Name() (string, error)      { return "sim-pipe-tun", nil }
func (p *simPipeTUN) Events() <-chan wgtun.Event { return p.events }
func (p *simPipeTUN) BatchSize() int             { return 1 }

func (p *simPipeTUN) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)
		close(p.events)
	})
	return nil
}

// simTUNClientStack wraps a client-side gVisor stack wired to simPipeTUN.
type simTUNClientStack struct {
	stack     *stack.Stack
	ep        *channel.Endpoint
	dev       *simPipeTUN
	cancel    context.CancelFunc
	wg        sync.WaitGroup
	closeOnce sync.Once
}

func newSimTUNClientStack(t *testing.T, dev *simPipeTUN, mtu int) *simTUNClientStack {
	t.Helper()

	s := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocolWithOptions(ipv4.Options{
				AllowExternalLoopbackTraffic: true,
			}),
			ipv6.NewProtocolWithOptions(ipv6.Options{
				AllowExternalLoopbackTraffic: true,
			}),
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocol,
			udp.NewProtocol,
		},
	})

	ep := channel.New(256, uint32(mtu), "")
	if err := s.CreateNIC(1, ep); err != nil {
		s.Close()
		t.Fatalf("client CreateNIC: %s", err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: netip.MustParsePrefix("10.0.0.2/24"),
	}, stack.AddressProperties{}); err != nil {
		s.Close()
		t.Fatalf("client AddProtocolAddress v4: %s", err)
	}
	if err := s.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv6.ProtocolNumber,
		AddressWithPrefix: netip.MustParsePrefix("fd00::2/64"),
	}, stack.AddressProperties{}); err != nil {
		s.Close()
		t.Fatalf("client AddProtocolAddress v6: %s", err)
	}
	s.SetRouteTable([]tcpip.Route{
		{Destination: header.IPv4EmptySubnet, NIC: 1},
		{Destination: header.IPv6EmptySubnet, NIC: 1},
	})

	ctx, cancel := context.WithCancel(context.Background())
	cs := &simTUNClientStack{
		stack:  s,
		ep:     ep,
		dev:    dev,
		cancel: cancel,
	}

	// Client stack -> tun.Engine
	cs.wg.Add(1)
	go func() {
		defer cs.wg.Done()
		for {
			pkt := ep.ReadContext(ctx)
			if pkt == nil {
				return
			}
			raw := make([]byte, 0, pkt.Size())
			for _, slice := range pkt.AsSlices() {
				raw = append(raw, slice...)
			}
			pkt.DecRef()
			if len(raw) == 0 {
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-dev.closed:
				return
			case dev.rxCh <- raw:
			}
		}
	}()

	// tun.Engine -> Client stack
	cs.wg.Add(1)
	go func() {
		defer cs.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case <-dev.closed:
				return
			case raw := <-dev.txCh:
				if len(raw) == 0 {
					continue
				}
				var proto tcpip.NetworkProtocolNumber
				switch header.IPVersion(raw) {
				case header.IPv4Version:
					proto = header.IPv4ProtocolNumber
				case header.IPv6Version:
					proto = header.IPv6ProtocolNumber
				default:
					continue
				}
				pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
					Payload: buffer.MakeWithData(raw),
				})
				ep.InjectInbound(proto, pkt)
				pkt.DecRef()
			}
		}
	}()

	return cs
}

func (cs *simTUNClientStack) Close() {
	cs.closeOnce.Do(func() {
		cs.cancel()
		cs.ep.Close()
		cs.stack.Close()
		cs.stack.Wait()
		_ = cs.dev.Close()
		cs.wg.Wait()
	})
}

func (cs *simTUNClientStack) dialTCP(ctx context.Context, ip netip.Addr, port uint16) (*gonet.TCPConn, error) {
	addr := tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(ip.AsSlice()),
		Port: port,
	}
	proto := ipv4.ProtocolNumber
	if ip.Is6() {
		proto = ipv6.ProtocolNumber
	}
	return gonet.DialContextTCP(ctx, cs.stack, addr, proto)
}

func (cs *simTUNClientStack) dialUDP(ip netip.Addr, port uint16) (*gonet.UDPConn, error) {
	raddr := &tcpip.FullAddress{
		NIC:  1,
		Addr: tcpip.AddrFromSlice(ip.AsSlice()),
		Port: port,
	}
	proto := ipv4.ProtocolNumber
	if ip.Is6() {
		proto = ipv6.ProtocolNumber
	}
	return gonet.DialUDP(cs.stack, nil, raddr, proto)
}

func (cs *simTUNClientStack) queryDNSRaw(ctx context.Context, domain string, qtype dnsmessage.Type) (dnsmessage.Message, error) {
	conn, err := cs.dialUDP(tun.DefaultDNSAddr, 53)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	defer conn.Close()
	dl := time.Now().Add(5 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)

	name := domain
	if !strings.HasSuffix(name, ".") {
		name += "."
	}
	dnsName, err := dnsmessage.NewName(name)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               0x5151,
		RecursionDesired: true,
	})
	if err := b.StartQuestions(); err != nil {
		return dnsmessage.Message{}, err
	}
	if err := b.Question(dnsmessage.Question{
		Name:  dnsName,
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		return dnsmessage.Message{}, err
	}
	raw, err := b.Finish()
	if err != nil {
		return dnsmessage.Message{}, err
	}
	if _, err := conn.Write(raw); err != nil {
		return dnsmessage.Message{}, err
	}
	buf := make([]byte, 4096)
	n, err := conn.Read(buf)
	if err != nil {
		return dnsmessage.Message{}, err
	}
	var msg dnsmessage.Message
	if err := msg.Unpack(buf[:n]); err != nil {
		return dnsmessage.Message{}, err
	}
	return msg, nil
}

func (cs *simTUNClientStack) queryDNSA(ctx context.Context, domain string) (netip.Addr, error) {
	msg, err := cs.queryDNSRaw(ctx, domain, dnsmessage.TypeA)
	if err != nil {
		return netip.Addr{}, err
	}
	if len(msg.Answers) == 0 {
		return netip.Addr{}, fmt.Errorf("DNS A for %q: 0 answers (rcode=%v)", domain, msg.Header.RCode)
	}
	a, ok := msg.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		return netip.Addr{}, fmt.Errorf("DNS A for %q: unexpected %T", domain, msg.Answers[0].Body)
	}
	return netip.AddrFrom4(a.A), nil
}

func (cs *simTUNClientStack) queryDNSAWithRCode(ctx context.Context, domain string) (netip.Addr, dnsmessage.RCode, error) {
	msg, err := cs.queryDNSRaw(ctx, domain, dnsmessage.TypeA)
	if err != nil {
		return netip.Addr{}, 0, err
	}
	if len(msg.Answers) == 0 {
		return netip.Addr{}, msg.Header.RCode, nil
	}
	a, ok := msg.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		return netip.Addr{}, msg.Header.RCode, fmt.Errorf("DNS A for %q: unexpected %T", domain, msg.Answers[0].Body)
	}
	return netip.AddrFrom4(a.A), msg.Header.RCode, nil
}

func (cs *simTUNClientStack) queryDNSAAAA(ctx context.Context, domain string) (netip.Addr, error) {
	msg, err := cs.queryDNSRaw(ctx, domain, dnsmessage.TypeAAAA)
	if err != nil {
		return netip.Addr{}, err
	}
	if len(msg.Answers) == 0 {
		return netip.Addr{}, fmt.Errorf("DNS AAAA for %q: 0 answers (rcode=%v)", domain, msg.Header.RCode)
	}
	aaaa, ok := msg.Answers[0].Body.(*dnsmessage.AAAAResource)
	if !ok {
		return netip.Addr{}, fmt.Errorf("DNS AAAA for %q: unexpected %T", domain, msg.Answers[0].Body)
	}
	return netip.AddrFrom16(aaaa.AAAA), nil
}

type simExitNode struct {
	name        string
	hostPriv    ed25519.PrivateKey
	hostPub     ed25519.PublicKey
	hostKeyLine string

	ep  *natlab.Endpoint
	ln  *listener.Listener
	srv *exit.Server

	tcpEchoAddr string
	tcpHits     atomic.Int64
	udpHits     atomic.Int64
}

func (n *simExitNode) handlePunch(ctx context.Context, req link.PunchReq) link.PunchResp {
	resp := n.ln.HandlePunch(ctx, req)
	resp.Candidates = []link.Candidate{srflxCand(n.ep.PublicAddr())}
	return resp
}

type simAMPNode struct {
	name    string
	ep      *natlab.Endpoint
	ln      *listener.Listener
	enabled atomic.Bool
}

type dnsFaultKind int

const (
	dnsFaultKindNone dnsFaultKind = iota
	dnsFaultKindSERVFAIL
	dnsFaultKindNXDOMAIN
	dnsFaultKindREFUSED
	dnsFaultKindHang
	dnsFaultKindSlow
)

type dnsFaultMode struct {
	kind  dnsFaultKind
	delay time.Duration
}

var (
	dnsFaultNone     = dnsFaultMode{kind: dnsFaultKindNone}
	dnsFaultSERVFAIL = dnsFaultMode{kind: dnsFaultKindSERVFAIL}
	dnsFaultNXDOMAIN = dnsFaultMode{kind: dnsFaultKindNXDOMAIN}
	dnsFaultREFUSED  = dnsFaultMode{kind: dnsFaultKindREFUSED}
	dnsFaultHang     = dnsFaultMode{kind: dnsFaultKindHang}
)

func dnsFaultSlow(d time.Duration) dnsFaultMode {
	return dnsFaultMode{kind: dnsFaultKindSlow, delay: d}
}

type mockUpstreamDNS struct {
	addr     string
	pc       net.PacketConn
	answerV4 [4]byte
	answerV6 [16]byte

	closed    chan struct{}
	closeOnce sync.Once
	wg        sync.WaitGroup

	mu           sync.Mutex
	queries      []string
	globalFault  dnsFaultMode
	domainFaults map[string]dnsFaultMode
	dropRate     float64
	rng          *mathrand.Rand
	records      map[string][]netip.Addr
}

func startMockUpstreamDNS(t *testing.T, seed int64, answerV4 [4]byte, answerV6 [16]byte) *mockUpstreamDNS {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock upstream DNS: %v", err)
	}
	m := &mockUpstreamDNS{
		addr:         pc.LocalAddr().String(),
		pc:           pc,
		answerV4:     answerV4,
		answerV6:     answerV6,
		closed:       make(chan struct{}),
		domainFaults: make(map[string]dnsFaultMode),
		rng:          mathrand.New(mathrand.NewSource(seed ^ 0x51a7)),
		records:      make(map[string][]netip.Addr),
	}
	m.wg.Add(1)
	go func() {
		defer m.wg.Done()
		buf := make([]byte, 4096)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			hdr, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			qname := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))

			m.mu.Lock()
			m.queries = append(m.queries, qname)
			fault := m.globalFault
			if df, ok := m.domainFaults[qname]; ok {
				fault = df
			}
			dropped := false
			if fault.kind == dnsFaultKindNone && m.dropRate > 0 {
				if m.dropRate >= 1 || m.rng.Float64() < m.dropRate {
					dropped = true
				}
			}
			recs := slices.Clone(m.records[qname])
			m.mu.Unlock()

			if dropped || fault.kind == dnsFaultKindHang {
				continue
			}

			resp, ok := m.buildResponse(hdr, q, qname, fault, recs)
			if !ok {
				continue
			}

			if fault.kind == dnsFaultKindSlow && fault.delay > 0 {
				delay := fault.delay
				peer := addr
				payload := resp
				m.wg.Add(1)
				go func() {
					defer m.wg.Done()
					timer := time.NewTimer(delay)
					defer timer.Stop()
					select {
					case <-m.closed:
						return
					case <-timer.C:
						_, _ = pc.WriteTo(payload, peer)
					}
				}()
				continue
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	t.Cleanup(func() { m.Close() })
	return m
}

func (m *mockUpstreamDNS) buildResponse(hdr dnsmessage.Header, q dnsmessage.Question, qname string, fault dnsFaultMode, recs []netip.Addr) ([]byte, bool) {
	rcode := dnsmessage.RCodeSuccess
	switch fault.kind {
	case dnsFaultKindSERVFAIL:
		rcode = dnsmessage.RCodeServerFailure
	case dnsFaultKindNXDOMAIN:
		rcode = dnsmessage.RCodeNameError
	case dnsFaultKindREFUSED:
		rcode = dnsmessage.RCodeRefused
	}

	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 hdr.ID,
		Response:           true,
		RecursionDesired:   hdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              rcode,
	})
	if err := b.StartQuestions(); err != nil {
		return nil, false
	}
	if err := b.Question(q); err != nil {
		return nil, false
	}
	if err := b.StartAnswers(); err != nil {
		return nil, false
	}
	if rcode == dnsmessage.RCodeSuccess {
		switch q.Type {
		case dnsmessage.TypeA:
			var v4s [][4]byte
			if len(recs) > 0 {
				for _, ip := range recs {
					ip = ip.Unmap()
					if ip.Is4() {
						v4s = append(v4s, ip.As4())
					}
				}
			} else if strings.HasSuffix(qname, ".churn.example") {
				if strings.HasPrefix(qname, "cn-") {
					v4s = [][4]byte{publicCNIP.As4()}
				} else {
					v4s = [][4]byte{publicEchoIP.As4()}
				}
			} else {
				v4s = [][4]byte{m.answerV4}
			}
			for _, a := range v4s {
				if err := b.AResource(dnsmessage.ResourceHeader{
					Name:  q.Name,
					Type:  dnsmessage.TypeA,
					Class: dnsmessage.ClassINET,
					TTL:   60,
				}, dnsmessage.AResource{A: a}); err != nil {
					return nil, false
				}
			}
		case dnsmessage.TypeAAAA:
			var v6s [][16]byte
			if len(recs) > 0 {
				for _, ip := range recs {
					if ip.Is6() && !ip.Is4In6() {
						v6s = append(v6s, ip.As16())
					}
				}
			} else {
				v6s = [][16]byte{m.answerV6}
			}
			for _, aaaa := range v6s {
				if err := b.AAAAResource(dnsmessage.ResourceHeader{
					Name:  q.Name,
					Type:  dnsmessage.TypeAAAA,
					Class: dnsmessage.ClassINET,
					TTL:   60,
				}, dnsmessage.AAAAResource{AAAA: aaaa}); err != nil {
					return nil, false
				}
			}
		}
	}
	resp, err := b.Finish()
	if err != nil {
		return nil, false
	}
	return resp, true
}

func (m *mockUpstreamDNS) SetFault(mode dnsFaultMode) {
	m.mu.Lock()
	m.globalFault = mode
	m.mu.Unlock()
}

func (m *mockUpstreamDNS) SetDomainFault(domain string, mode dnsFaultMode) {
	dom := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	m.mu.Lock()
	if mode.kind == dnsFaultKindNone {
		delete(m.domainFaults, dom)
	} else {
		m.domainFaults[dom] = mode
	}
	m.mu.Unlock()
}

func (m *mockUpstreamDNS) ClearDomainFaults() {
	m.mu.Lock()
	clear(m.domainFaults)
	m.mu.Unlock()
}

func (m *mockUpstreamDNS) DropRate(rate float64) {
	m.mu.Lock()
	m.dropRate = rate
	m.mu.Unlock()
}

func (m *mockUpstreamDNS) SetRecord(domain string, ips ...netip.Addr) {
	dom := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(domain), "."))
	m.mu.Lock()
	if len(ips) == 0 {
		delete(m.records, dom)
	} else {
		m.records[dom] = slices.Clone(ips)
	}
	m.mu.Unlock()
}

func (m *mockUpstreamDNS) Close() {
	m.closeOnce.Do(func() {
		close(m.closed)
		_ = m.pc.Close()
		m.wg.Wait()
	})
}

func (m *mockUpstreamDNS) Queries() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.queries)
}

func (m *mockUpstreamDNS) HasTunnQuery() (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, q := range m.queries {
		if strings.HasSuffix(q, ".tunn") || q == "tunn" {
			return q, true
		}
	}
	return "", false
}

type tunSimOptions struct {
	seed           int64
	probeDelay     time.Duration
	minDwell       time.Duration
	healthInterval time.Duration
	probeBackoff   []time.Duration
	udpIdleTimeout time.Duration
	fakeIPPoolSize int
	maxUDPSessions int
}

func defaultTunSimOptions(seed int64) tunSimOptions {
	return tunSimOptions{
		seed:           seed,
		probeDelay:     120 * time.Millisecond,
		minDwell:       220 * time.Millisecond,
		healthInterval: 70 * time.Millisecond,
		probeBackoff:   []time.Duration{150 * time.Millisecond, 300 * time.Millisecond},
		udpIdleTimeout: 3 * time.Second,
	}
}

type tunSim struct {
	t      *testing.T
	ctx    context.Context
	cancel context.CancelFunc

	wan           *natlab.WAN
	stunPrimary   netip.AddrPort
	stunSecondary netip.AddrPort
	osRouter      *fakeOSRouter

	clientSigner ssh.Signer
	clientFP     string

	exitA *simExitNode
	exitB *simExitNode
	exits map[string]*simExitNode

	amp1 *simAMPNode
	amp2 *simAMPNode
	amps []*simAMPNode

	directTCPV4Addr string
	directTCPV6Addr string
	directUDPV4Addr netip.AddrPort
	directUDPV6Addr netip.AddrPort
	upstreamDNS     *mockUpstreamDNS
	udpIdleTimeout  time.Duration

	dialer      *exitdial.Dialer
	client      *exit.Client
	routeRouter *exitroute.Router
	dev         *simPipeTUN
	clientStack *simTUNClientStack
	eng         *tun.Engine

	nextVNI atomic.Uint32
	logBuf  syncBuffer

	mu                sync.Mutex
	nextClientEP      int
	clientV6Enabled   bool
	clientV4Blackhole bool
	clientV6Blackhole bool
	clientNAT64Prefix netip.Prefix
	clientNAT64Kind   natlab.NATKind
	clientEPs         []*natlab.Endpoint
	clientPeerImp     map[netip.AddrPort]natlab.Impairment
	peerToClientImp   map[*natlab.Endpoint]natlab.Impairment
	bypassIPs         []netip.Addr
	bypassIPSet       map[netip.Addr]bool
	extraBypassCB     func(netip.Addr)
	degradedRelays    []string
	nodeDialCalls     []string
	closed            bool
}

func newTunSim(t *testing.T, opts tunSimOptions) *tunSim {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())

	s := &tunSim{
		t:               t,
		ctx:             ctx,
		cancel:          cancel,
		wan:             natlab.New(opts.seed),
		osRouter:        newFakeOSRouter(),
		exits:           make(map[string]*simExitNode),
		clientPeerImp:   make(map[netip.AddrPort]natlab.Impairment),
		peerToClientImp: make(map[*natlab.Endpoint]natlab.Impairment),
		bypassIPSet:     make(map[netip.Addr]bool),
		udpIdleTimeout:  opts.udpIdleTimeout,
	}
	s.nextVNI.Store(0x2000)

	s.stunPrimary = s.wan.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	s.stunSecondary = s.wan.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
	s.osRouter.ForbidInTUN(s.stunPrimary.Addr(), "stun-primary")
	s.osRouter.ForbidInTUN(s.stunSecondary.Addr(), "stun-secondary")

	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatalf("new ssh signer: %v", err)
	}
	s.clientSigner = signer
	s.clientFP = ssh.FingerprintSHA256(signer.PublicKey())

	// Direct echo servers (IPv4 and IPv6 loopback).
	s.directTCPV4Addr = startTaggedTCPEcho(t, "tcp4", "127.0.0.1:0", "direct:")
	s.directTCPV6Addr = startTaggedTCPEcho(t, "tcp6", "[::1]:0", "direct:")
	s.directUDPV4Addr = startTaggedUDPEcho(t, "udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, "direct:")
	s.directUDPV6Addr = startTaggedUDPEcho(t, "udp6", &net.UDPAddr{IP: net.IPv6loopback}, "direct:")

	// Mock direct upstream DNS returning 127.0.0.1 (A) and ::1 (AAAA).
	s.upstreamDNS = startMockUpstreamDNS(t, opts.seed, [4]byte{127, 0, 0, 1}, netip.MustParseAddr("::1").As16())

	// Exit nodes + AMP relays.
	s.exitA = s.newExitNode("exit-a")
	s.exitB = s.newExitNode("exit-b")
	s.exits["exit-a"] = s.exitA
	s.exits["exit-b"] = s.exitB

	s.amp1 = s.newAMPNode("amp-1")
	s.amp2 = s.newAMPNode("amp-2")
	s.amps = []*simAMPNode{s.amp1, s.amp2}

	s.SetDirectImpairment(s.exitA, natlab.Impairment{Latency: 10 * time.Millisecond})
	s.SetDirectImpairment(s.exitB, natlab.Impairment{Latency: 10 * time.Millisecond})
	s.SetAMPImpairment(s.amp1, natlab.Impairment{Latency: 25 * time.Millisecond})
	s.SetAMPImpairment(s.amp2, natlab.Impairment{Latency: 25 * time.Millisecond})

	degradedRelays := exit.NewDegradedRelayTracker(5 * time.Second)

	// Real exitdial.Dialer wired over fakeOSRouter-wrapped natlab sockets.
	s.dialer = exitdial.NewDialer(exitdial.DialerConfig{
		DegradedRelays: degradedRelays,
		Relay:          "sim-relay",
		User:           "tunn",
		Signer:         s.clientSigner,
		OnBypassIP:     s.onBypassIP,
		ListenUDP:      s.listenClientUDP,
		NewTransport: func(rcfg relayssh.RelayClientConfig) link.RelayTransport {
			return s.newSignalTransport(rcfg.Target)
		},
		ConfigureDial: func(dcfg *dial.Config) {
			dcfg.StunPrimary = s.stunPrimary.String()
			dcfg.StunSecondary = s.stunSecondary.String()
			dcfg.DisableMDNS = true
			dcfg.DisableNATCache = true
			dcfg.DisablePeerCache = true
			dcfg.HeadStart = 20 * time.Millisecond
			dcfg.WanWindow = 250 * time.Millisecond
			dcfg.PeerRelayWindow = 1500 * time.Millisecond
			dcfg.ActiveMigrateTimeout = 600 * time.Millisecond
		},
		ConfigureExitMigrate: func(mcfg *dial.ExitMigrateConfig) {
			mcfg.EnablePortHop = false
		},
		Log:       &s.logBuf,
		LogPrefix: "exitdial",
	})

	// Real exit.Client.
	s.client = exit.NewClient(exit.ClientConfig{
		Dial:                  s.dialer.DialExit,
		PeerRelayDial:         s.dialer.DialExitPeerRelay,
		DirectDial:            s.dialer.DialExitDirect,
		PeerRelayRTTThreshold: 100 * time.Millisecond,
		PeerRelayProbeTimeout: 3 * time.Second,
		ProbeDelay:            opts.probeDelay,
		MinDwell:              opts.minDwell,
		HealthCheckInterval:   opts.healthInterval,
		ProbeBackoff:          opts.probeBackoff,
		DegradedRelays:        degradedRelays,
		IdleTimeout:           30 * time.Second,
		OnReset:               s.dialer.ClearDegraded,
		OnPeerRelayDegraded: func(node exit.ExitNode, relayName string) {
			s.mu.Lock()
			s.degradedRelays = append(s.degradedRelays, relayName)
			s.mu.Unlock()
		},
		Log: &s.logBuf,
	})
	s.osRouter.SetExitClient(s.client)

	// Shared exitroute.Router + tun.Engine over simPipeTUN.
	s.routeRouter = exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	s.routeRouter.SetDirectHosts([]string{directTestHost})

	s.dev = newSimPipeTUN(tun.DefaultMTU, s.osRouter)
	s.clientStack = newSimTUNClientStack(t, s.dev, tun.DefaultMTU)

	eng, err := tun.Start(tun.Config{
		Device:         s.dev,
		MTU:            tun.DefaultMTU,
		FakeIPPoolSize: opts.fakeIPPoolSize,
		MaxInFlightUDP: opts.maxUDPSessions,
		UpstreamDNS:    s.upstreamDNS.addr,
		ProtectFD:      s.osRouter.ProtectFD,
		Router:         s.routeRouter,
		Exit:           s.client,
		DirectHosts:    []string{s.stunPrimary.Addr().String(), s.stunSecondary.Addr().String()},
		UDPIdleTimeout: opts.udpIdleTimeout,
		DialNode: func(_ context.Context, node string, port uint16) (net.Conn, error) {
			s.mu.Lock()
			s.nodeDialCalls = append(s.nodeDialCalls, fmt.Sprintf("%s:%d", node, port))
			s.mu.Unlock()
			return nil, fmt.Errorf("unknown room node %q", node)
		},
		Log: &s.logBuf,
	})
	if err != nil {
		s.clientStack.Close()
		_ = s.client.Close()
		cancel()
		t.Fatalf("tun.Start: %v", err)
	}
	s.eng = eng
	s.osRouter.AttachEngine(eng)

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("tunsim logs:\n%s", s.logBuf.String())
		}
		s.Close()
	})
	return s
}

func (s *tunSim) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()

	s.clientStack.Close()
	_ = s.eng.Close()
	s.upstreamDNS.Close()
	_ = s.client.Close()
	s.cancel()
	for _, ep := range eps {
		_ = ep.Close()
	}
}

func (s *tunSim) newExitNode(name string) *simExitNode {
	s.t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		s.t.Fatalf("generate exit key %s: %v", name, err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		s.t.Fatalf("ssh pubkey %s: %v", name, err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	prefix := name + ":"
	tcpAddr := startTaggedTCPEcho(s.t, "tcp4", "127.0.0.1:0", prefix)

	node := &simExitNode{
		name:        name,
		hostPriv:    priv,
		hostPub:     pub,
		hostKeyLine: hostKeyLine,
		tcpEchoAddr: tcpAddr,
	}

	exitUDPIdle := s.udpIdleTimeout
	if exitUDPIdle <= 0 {
		exitUDPIdle = 5 * time.Second
	}
	node.srv = &exit.Server{
		DialTimeout:    3 * time.Second,
		UDPIdleTimeout: exitUDPIdle,
		LookupIP: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{publicEchoIP}, nil
		},
		DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			node.tcpHits.Add(1)
			var d net.Dialer
			return d.DialContext(ctx, "tcp4", tcpAddr)
		},
		ListenUDP: func() (net.PacketConn, error) {
			node.udpHits.Add(1)
			return newTaggedEchoPacketConn(prefix), nil
		},
	}

	ep := s.wan.Add(name, natlab.Public)
	ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	ln, err := listener.New(listener.Config{
		HostKey:          priv,
		StunPrimary:      "off",
		DisableMDNS:      true,
		DisablePeerRelay: true,
		ListenUDP:        func(string, string) (net.PacketConn, error) { return ep, nil },
		OnExitStream: func(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, pathKind string, onAuthSuccess func()) {
			node.srv.ServeConn(ctx, conn, stream0, exit.ServeOptions{
				HostPub: pub,
				AuthAndRegister: func(_ []byte, fp string, _ *quic.Conn, _ func()) bool {
					return fp == s.clientFP
				},
				OnAuthSuccess: onAuthSuccess,
				PathKind:      pathKind,
			})
		},
		Log: io.Discard,
	})
	if err != nil {
		s.t.Fatalf("listener.New(%s): %v", name, err)
	}
	go ln.Start(s.ctx)
	s.t.Cleanup(func() {
		_ = ln.Close()
		_ = ep.Close()
	})
	node.ep = ep
	node.ln = ln
	return node
}

func (s *tunSim) newAMPNode(name string) *simAMPNode {
	s.t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		s.t.Fatalf("generate amp key %s: %v", name, err)
	}
	ep := s.wan.Add(name, natlab.Public)
	ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	ln, err := listener.New(listener.Config{
		HostKey:     priv,
		StunPrimary: "off",
		DisableMDNS: true,
		DisableExit: true,
		ListenUDP:   func(string, string) (net.PacketConn, error) { return ep, nil },
		Log:         io.Discard,
	})
	if err != nil {
		s.t.Fatalf("listener.New(%s): %v", name, err)
	}
	go ln.Start(s.ctx)
	s.t.Cleanup(func() {
		_ = ln.Close()
		_ = ep.Close()
	})
	node := &simAMPNode{
		name: name,
		ep:   ep,
		ln:   ln,
	}
	node.enabled.Store(true)
	return node
}

func (s *tunSim) listenClientUDP(_, _ string) (net.PacketConn, error) {
	s.mu.Lock()
	s.nextClientEP++
	id := s.nextClientEP
	v6Enabled := s.clientV6Enabled
	v4BH := s.clientV4Blackhole
	v6BH := s.clientV6Blackhole
	nat64Pfx := s.clientNAT64Prefix
	nat64Kind := s.clientNAT64Kind
	ep := s.wan.Add(fmt.Sprintf("client-%d", id), natlab.Cone)
	ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	if v6Enabled {
		ep.EnableIPv6(false)
	}
	if v4BH {
		ep.BlackholeIPv4(true)
	}
	if v6BH {
		ep.BlackholeIPv6(true)
	}
	if nat64Pfx.IsValid() {
		ep.EnableNAT64(nat64Pfx, nat64Kind)
	}
	for peer, imp := range s.clientPeerImp {
		ep.SetPeerImpairment(peer, imp)
	}
	clientAddr := ep.PublicAddr()
	clientV6 := ep.V6Addr()
	for peerEP, imp := range s.peerToClientImp {
		peerEP.SetPeerImpairment(clientAddr, imp)
		if clientV6.IsValid() {
			peerEP.SetPeerImpairment(clientV6, imp)
		}
	}
	s.clientEPs = append(s.clientEPs, ep)
	s.mu.Unlock()
	// Client QUIC/STUN/punch/AMP sockets are protected sockets on the physical
	// interface (mirroring SocketControl: tun.ProtectControl(protectFD)).
	return s.osRouter.WrapPacketConn(ep, true), nil
}

func (s *tunSim) onBypassIP(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	u := ip.Unmap()
	s.mu.Lock()
	s.bypassIPs = append(s.bypassIPs, u)
	s.bypassIPSet[u] = true
	extra := s.extraBypassCB
	s.mu.Unlock()
	if s.eng != nil {
		s.eng.AddBypassIP(u)
	}
	if extra != nil {
		extra(u)
	}
}

func (s *tunSim) hasReportedBypassIP(ip netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bypassIPSet[ip.Unmap()]
}

func (s *tunSim) reportedBypassIPs() []netip.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.bypassIPs)
}

func (s *tunSim) getDegradedRelays() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.degradedRelays)
}

func (s *tunSim) SetDirectImpairment(node *simExitNode, imp natlab.Impairment) {
	s.setEndpointPairImpairment(node.ep, imp)
}

func (s *tunSim) SetAMPImpairment(amp *simAMPNode, imp natlab.Impairment) {
	s.setEndpointPairImpairment(amp.ep, imp)
}

func (s *tunSim) BlackholeDirect(node *simExitNode, on bool) {
	node.ep.Blackhole(on)
}

func (s *tunSim) BlackholeAMP(amp *simAMPNode, on bool) {
	amp.ep.Blackhole(on)
}

func (s *tunSim) SetDirectDownlinkImpairment(node *simExitNode, imp natlab.Impairment) {
	s.setEndpointDownlinkImpairment(node.ep, imp)
}

func (s *tunSim) SetDirectUplinkImpairment(node *simExitNode, imp natlab.Impairment) {
	s.setEndpointUplinkImpairment(node.ep, imp)
}

func (s *tunSim) SetAMPDownlinkImpairment(amp *simAMPNode, imp natlab.Impairment) {
	s.setEndpointDownlinkImpairment(amp.ep, imp)
}

func (s *tunSim) SetAMPUplinkImpairment(amp *simAMPNode, imp natlab.Impairment) {
	s.setEndpointUplinkImpairment(amp.ep, imp)
}

func (s *tunSim) setEndpointDownlinkImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
	s.mu.Lock()
	s.peerToClientImp[peerEP] = imp
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		peerEP.SetPeerImpairment(cep.PublicAddr(), imp)
		if cv6 := cep.V6Addr(); cv6.IsValid() {
			peerEP.SetPeerImpairment(cv6, imp)
		}
	}
}

func (s *tunSim) setEndpointUplinkImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
	peerAddr := peerEP.PublicAddr()
	peerV6 := peerEP.V6Addr()
	s.mu.Lock()
	s.clientPeerImp[peerAddr] = imp
	if peerV6.IsValid() {
		s.clientPeerImp[peerV6] = imp
	}
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.SetPeerImpairment(peerAddr, imp)
		if peerV6.IsValid() {
			cep.SetPeerImpairment(peerV6, imp)
		}
	}
}

func (s *tunSim) setEndpointPairImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
	peerAddr := peerEP.PublicAddr()
	peerV6 := peerEP.V6Addr()
	s.mu.Lock()
	s.clientPeerImp[peerAddr] = imp
	if peerV6.IsValid() {
		s.clientPeerImp[peerV6] = imp
	}
	s.peerToClientImp[peerEP] = imp
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.SetPeerImpairment(peerAddr, imp)
		if peerV6.IsValid() {
			cep.SetPeerImpairment(peerV6, imp)
		}
		peerEP.SetPeerImpairment(cep.PublicAddr(), imp)
		if cv6 := cep.V6Addr(); cv6.IsValid() {
			peerEP.SetPeerImpairment(cv6, imp)
		}
	}
}

func (s *tunSim) RebindClientSockets() {
	s.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(s.peerToClientImp))
	for k, v := range s.peerToClientImp {
		peerImps[k] = v
	}
	s.mu.Unlock()
	for _, cep := range eps {
		cep.Rebind()
		newAddr := cep.PublicAddr()
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newAddr, imp)
		}
	}
}

// SetClientIPv6 enables or disables IPv6 on all active and future client sockets.
func (s *tunSim) SetClientIPv6(enabled bool) {
	s.mu.Lock()
	s.clientV6Enabled = enabled
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(s.peerToClientImp))
	for k, v := range s.peerToClientImp {
		peerImps[k] = v
	}
	s.mu.Unlock()
	for _, cep := range eps {
		if enabled {
			if !cep.V6Addr().IsValid() {
				newV6 := cep.EnableIPv6(false)
				for peerEP, imp := range peerImps {
					peerEP.SetPeerImpairment(newV6, imp)
				}
			}
		} else {
			cep.DisableIPv6()
		}
	}
}

// BlackholeClientIPv4 enables or disables an IPv4-only blackhole on all active
// and future client sockets.
func (s *tunSim) BlackholeClientIPv4(on bool) {
	s.mu.Lock()
	s.clientV4Blackhole = on
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.BlackholeIPv4(on)
	}
}

// BlackholeClientIPv6 enables or disables an IPv6-only blackhole on all active
// and future client sockets.
func (s *tunSim) BlackholeClientIPv6(on bool) {
	s.mu.Lock()
	s.clientV6Blackhole = on
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.BlackholeIPv6(on)
	}
}

// RebindClientIPv6 roams IPv6 addresses on all active client sockets (when IPv6
// is enabled), updating per-peer impairments for the new IPv6 addresses.
func (s *tunSim) RebindClientIPv6() {
	s.mu.Lock()
	enabled := s.clientV6Enabled
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(s.peerToClientImp))
	for k, v := range s.peerToClientImp {
		peerImps[k] = v
	}
	s.mu.Unlock()
	if !enabled {
		return
	}
	for _, cep := range eps {
		newV6 := cep.RebindIPv6(false)
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newV6, imp)
		}
	}
}

// EnableClientNAT64 configures NAT64 on all active and future client sockets.
func (s *tunSim) EnableClientNAT64(prefix netip.Prefix, kind natlab.NATKind) {
	s.mu.Lock()
	s.clientNAT64Prefix = prefix
	s.clientNAT64Kind = kind
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.EnableNAT64(prefix, kind)
	}
}

// DisableClientNAT64 disables NAT64 on all active and future client sockets.
func (s *tunSim) DisableClientNAT64() {
	s.mu.Lock()
	s.clientNAT64Prefix = netip.Prefix{}
	s.clientNAT64Kind = 0
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.DisableNAT64()
	}
}

// ReclaimClientUDPSockets simulates iOS/Android OS reclaiming UDP sockets on
// sleep/wake by closing all currently tracked client endpoints.
func (s *tunSim) ReclaimClientUDPSockets() {
	s.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.clientEPs = nil
	s.mu.Unlock()
	for _, cep := range eps {
		_ = cep.Close()
	}
}

func (s *tunSim) newSignalTransport(target string) link.RelayTransport {
	nodeName := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(target)), ".tunn")
	return &linktest.StubRelayTransport{
		StartPunchFn: func(ctx context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
					node := s.exits[nodeName]
					if node == nil {
						return link.PunchResp{OK: false, Error: "unknown target " + nodeName}, nil
					}
					return node.handlePunch(ctx, req), nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			return nil, errors.New("central relay disabled for exit")
		},
		RelayFn: func(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
			return s.handleRelaySignal(ctx, nodeName, req)
		},
	}
}

func (s *tunSim) handleRelaySignal(ctx context.Context, nodeName string, req link.RelayReq) (link.RelayResp, error) {
	node := s.exits[nodeName]
	if node == nil {
		return link.RelayResp{OK: false, Error: "unknown target"}, nil
	}
	excluded := make(map[string]bool, len(req.Exclude))
	for _, raw := range req.Exclude {
		if n := strings.ToLower(strings.TrimSpace(raw)); n != "" {
			excluded[n] = true
		}
	}
	var offers []link.RelayOffer
	exitCands := []link.Candidate{srflxCand(node.ep.PublicAddr())}
	for _, amp := range s.amps {
		if !amp.enabled.Load() || excluded[strings.ToLower(amp.name)] {
			continue
		}
		vni := s.nextVNI.Add(1)
		tokA := randHex(16)
		tokB := randHex(16)
		punchTok := randHex(16)
		ampCands := []link.Candidate{srflxCand(amp.ep.PublicAddr())}

		armResp, cleanup := amp.ln.HandleRelay(ctx, link.RelayControl{
			Role:                  "relay",
			VNI:                   vni,
			TokenA:                tokA,
			TokenB:                tokB,
			PeerACands:            req.Candidates,
			PeerBCands:            exitCands,
			BindLifetimeMs:        15000,
			SteadyStateLifetimeMs: 600000,
		})
		if !armResp.OK {
			continue
		}
		tResp, _ := node.ln.HandleRelay(ctx, link.RelayControl{
			Role:           "target",
			VNI:            vni,
			Token:          tokB,
			PunchToken:     punchTok,
			RelayCands:     ampCands,
			BindLifetimeMs: 15000,
		})
		if !tResp.OK {
			if cleanup != nil {
				cleanup()
			}
			continue
		}
		offers = append(offers, link.RelayOffer{
			Name:          amp.name,
			VNI:           vni,
			Token:         tokA,
			PunchToken:    punchTok,
			TargetHostKey: node.hostKeyLine,
			Candidates:    ampCands,
			Amp:           true,
		})
	}
	if len(offers) == 0 {
		return link.RelayResp{OK: false, Error: "no eligible amp relays"}, nil
	}
	return link.RelayResp{OK: true, Relays: offers}, nil
}

// tunEchoTCP dials ip:port through the simulated TUN client stack and returns
// the echoed response.
func (s *tunSim) tunEchoTCP(ctx context.Context, ip netip.Addr, port uint16, msg string) (string, error) {
	conn, err := s.clientStack.dialTCP(ctx, ip, port)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	dl := time.Now().Add(5 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	_ = conn.SetDeadline(dl)
	if _, err := conn.Write([]byte(msg)); err != nil {
		return "", err
	}
	if err := conn.CloseWrite(); err != nil {
		return "", err
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		return "", err
	}
	return string(got), nil
}

// tunEchoUDP sends msg to ip:port through the simulated TUN client stack and
// returns the echoed response, retrying lost datagrams within the 5s deadline.
func (s *tunSim) tunEchoUDP(ctx context.Context, ip netip.Addr, port uint16, msg string) (string, error) {
	conn, err := s.clientStack.dialUDP(ip, port)
	if err != nil {
		return "", err
	}
	defer conn.Close()
	dl := time.Now().Add(5 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	const attemptTimeout = 500 * time.Millisecond
	buf := make([]byte, 4096)
	for {
		now := time.Now()
		if !now.Before(dl) {
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			return "", context.DeadlineExceeded
		}
		attemptDL := now.Add(attemptTimeout)
		if dl.Before(attemptDL) {
			attemptDL = dl
		}
		_ = conn.SetDeadline(attemptDL)
		if _, err := conn.Write([]byte(msg)); err != nil {
			var netErr net.Error
			if ctx.Err() == nil && errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(dl) {
				continue
			}
			return "", err
		}
		n, err := conn.Read(buf)
		if err == nil {
			return string(buf[:n]), nil
		}
		var netErr net.Error
		if ctx.Err() == nil && errors.As(err, &netErr) && netErr.Timeout() && time.Now().Before(dl) {
			continue
		}
		return "", err
	}
}

// startTrafficPumper drives lightweight UDP datagrams over exit.Client so QUIC
// observes real RTT/loss deltas during degradation transitions.
func (s *tunSim) startTrafficPumper(ctx context.Context) func() {
	pctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		target := exit.TargetAddr{ATYP: exit.AtypIPv4, IP: publicEchoIP, Port: echoPort}
		payload := bytes.Repeat([]byte("P"), 256)
		var (
			u         exit.ExitUDPSession
			uRemoteIP netip.Addr
		)
		defer func() {
			if u != nil {
				_ = u.Close()
			}
		}()
		ticker := time.NewTicker(12 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-pctx.Done():
				return
			case <-ticker.C:
				curRemote := s.client.RemoteIP()
				if u != nil && curRemote.IsValid() && uRemoteIP.IsValid() && curRemote != uRemoteIP {
					_ = u.Close()
					u = nil
				}
				if u == nil {
					dctx, dcancel := context.WithTimeout(pctx, 500*time.Millisecond)
					sess, err := s.client.OpenUDP(dctx)
					dcancel()
					if err != nil {
						continue
					}
					u = sess
					uRemoteIP = s.client.RemoteIP()
					go func(us exit.ExitUDPSession) {
						for {
							if _, _, err := us.Receive(pctx); err != nil {
								return
							}
						}
					}(u)
				}
				if err := u.SendTarget(target, payload); err != nil {
					_ = u.Close()
					u = nil
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// TestTunSimLifecycleAndNoLoop exercises the full tun.Engine + Fake-IP +
// exit.Client + exitdial + natlab lifecycle:
//
//	Direct Exit (exit-a) -> high RTT degrade -> hot-swap AMP-1 -> AMP-1 degrade
func (s *tunSim) withAMPsDisabled(fn func()) {
	prev1 := s.amp1.enabled.Swap(false)
	prev2 := s.amp2.enabled.Swap(false)
	defer func() {
		s.amp1.enabled.Store(prev1)
		s.amp2.enabled.Store(prev2)
	}()
	fn()
}

//	-> lateral switch AMP-2 -> roam (Rebind + Reset + ClearDegraded)
//	-> policy hot-swap (ModeAll <-> bypass:86) -> swap exit node (exit-a -> exit-b)
//	-> clear exit (direct fallback) -> clean shutdown
//
// Verifying zero routing loops, dynamic bypass-IP invariants, Fake-IP safety,
// and zero leaked UDP sessions throughout.
func TestTunSimLifecycleAndNoLoop(t *testing.T) {
	t.Parallel()

	sim := newTunSim(t, defaultTunSimOptions(501))
	sim.amp2.enabled.Store(false) // deterministic direct -> AMP-1 first

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	exitAIP := sim.exitA.ep.PublicAddr().Addr()
	exitBIP := sim.exitB.ep.PublicAddr().Addr()
	amp1IP := sim.amp1.ep.PublicAddr().Addr()
	amp2IP := sim.amp2.ep.PublicAddr().Addr()

	assertNoDirectPinned := func(stage string) {
		t.Helper()
		if sim.hasReportedBypassIP(exitAIP) || sim.hasReportedBypassIP(exitBIP) {
			t.Fatalf("%s: direct exit IP permanently pinned via OnBypassIP (exitA=%v exitB=%v reported=%v)",
				stage, exitAIP, exitBIP, sim.reportedBypassIPs())
		}
	}

	assertTunExitTraffic := func(stage, domain, wantPrefix string) netip.Addr {
		t.Helper()
		fakeIP, err := sim.clientStack.queryDNSA(ctx, domain)
		if err != nil {
			t.Fatalf("%s: queryDNSA(%s): %v", stage, domain, err)
		}
		if !tun.DefaultFakeIPPrefix.Contains(fakeIP) {
			t.Fatalf("%s: DNS(%s) = %v, want Fake-IP in %v", stage, domain, fakeIP, tun.DefaultFakeIPPrefix)
		}
		gotTCP, err := sim.tunEchoTCP(ctx, fakeIP, echoPort, "tcp-"+stage)
		if err != nil {
			t.Fatalf("%s: tunEchoTCP(%s): %v", stage, fakeIP, err)
		}
		if want := wantPrefix + "tcp-" + stage; gotTCP != want {
			t.Fatalf("%s: TCP echo = %q, want %q", stage, gotTCP, want)
		}
		gotUDP, err := sim.tunEchoUDP(ctx, fakeIP, echoPort, "udp-"+stage)
		if err != nil {
			t.Fatalf("%s: tunEchoUDP(%s): %v", stage, fakeIP, err)
		}
		if want := wantPrefix + "udp-" + stage; gotUDP != want {
			t.Fatalf("%s: UDP echo = %q, want %q", stage, gotUDP, want)
		}
		return fakeIP
	}

	// Phase 1: Direct Exit (exit-a).
	var (
		st  exit.Status
		err error
	)
	sim.withAMPsDisabled(func() {
		st, err = sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine})
	})
	if err != nil || st != exit.StatusDirectWAN {
		t.Fatalf("Phase 1 Select(exit-a): status=%q err=%v", st, err)
	}
	assertNoDirectPinned("phase1-direct")
	if !sim.eng.IsBypassIP(exitAIP) {
		t.Fatalf("phase1: eng.IsBypassIP(exitA=%v) = false, want true", exitAIP)
	}
	if sim.eng.IsBypassIP(exitBIP) {
		t.Fatalf("phase1: eng.IsBypassIP(exitB=%v) = true, want false", exitBIP)
	}
	assertTunExitTraffic("phase1-direct", publicEchoHost, "exit-a:")
	sim.osRouter.AssertNoLoops(t, "phase1-direct")

	// Phase 2: High RTT degrade on direct -> hot-swap to AMP-1.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{
		Latency:  130 * time.Millisecond,
		LossRate: 0.05,
	})
	stopPump := sim.startTrafficPumper(ctx)
	waitUntil(t, 8*time.Second, "hot-swap direct -> AMP-1", func() bool {
		return sim.client.Status() == exit.StatusPeerRelay && sim.client.RemoteIP() == amp1IP
	})
	assertNoDirectPinned("phase2-amp1")
	if !sim.hasReportedBypassIP(amp1IP) || !sim.eng.IsBypassIP(amp1IP) {
		t.Fatalf("phase2: AMP-1 IP %v must be bypassed (reported=%v eng=%v)",
			amp1IP, sim.hasReportedBypassIP(amp1IP), sim.eng.IsBypassIP(amp1IP))
	}
	if sim.eng.IsBypassIP(exitAIP) {
		t.Fatalf("phase2: inactive direct exit-a IP %v should no longer be bypassed while on AMP-1", exitAIP)
	}
	assertTunExitTraffic("phase2-amp1", publicEchoHost, "exit-a:")
	sim.osRouter.AssertNoLoops(t, "phase2-amp1")

	// Phase 3: AMP-1 degrade -> lateral switch to AMP-2.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{LossRate: 1.0})
	sim.amp2.enabled.Store(true)
	sim.SetAMPImpairment(sim.amp1, natlab.Impairment{
		Latency:  150 * time.Millisecond,
		LossRate: 0.45,
	})
	waitUntil(t, 10*time.Second, "lateral switch AMP-1 -> AMP-2", func() bool {
		return sim.client.Status() == exit.StatusPeerRelay && sim.client.RemoteIP() == amp2IP
	})
	stopPump()
	assertNoDirectPinned("phase3-amp2")
	if !sim.hasReportedBypassIP(amp2IP) || !sim.eng.IsBypassIP(amp2IP) {
		t.Fatalf("phase3: AMP-2 IP %v must be bypassed (reported=%v eng=%v)",
			amp2IP, sim.hasReportedBypassIP(amp2IP), sim.eng.IsBypassIP(amp2IP))
	}
	assertTunExitTraffic("phase3-amp2", publicEchoHost, "exit-a:")
	sim.osRouter.AssertNoLoops(t, "phase3-amp2")

	// Phase 4: Roam (Rebind + Reset + ClearDegraded) and recover direct.
	sim.SetDirectImpairment(sim.exitA, natlab.Impairment{Latency: 10 * time.Millisecond})
	sim.SetAMPImpairment(sim.amp1, natlab.Impairment{Latency: 25 * time.Millisecond})
	sim.RebindClientSockets()
	sim.client.Reset()
	sim.dialer.ClearDegraded()

	sim.withAMPsDisabled(func() {
		assertTunExitTraffic("phase4-roam", publicEchoHost, "exit-a:")
	})
	if got := sim.client.Status(); got != exit.StatusDirectWAN {
		t.Fatalf("phase4: status after roam = %q, want %q", got, exit.StatusDirectWAN)
	}
	if !sim.eng.IsBypassIP(exitAIP) {
		t.Fatalf("phase4: eng.IsBypassIP(exitA=%v) = false after roam direct recovery", exitAIP)
	}
	assertNoDirectPinned("phase4-roam")
	sim.osRouter.AssertNoLoops(t, "phase4-roam")

	// Phase 5: Policy hot-swap (ModeAll -> bypass:86 -> ModeAll) + stale Fake-IP check.
	// Allocate a Fake-IP for baidu.com while in ModeAll.
	staleCNFakeIP, err := sim.clientStack.queryDNSA(ctx, cnBypassHost)
	if err != nil || !tun.DefaultFakeIPPrefix.Contains(staleCNFakeIP) {
		t.Fatalf("phase5: ModeAll DNS(%s) = %v, err=%v; want Fake-IP", cnBypassHost, staleCNFakeIP, err)
	}
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86})

	// Dialing the stale Fake-IP after baidu.com became ActionDirect must fail fast (RST),
	// never dialing an unroutable Fake-IP directly.
	staleCtx, staleCancel := context.WithTimeout(ctx, 2*time.Second)
	_, staleErr := sim.tunEchoTCP(staleCtx, staleCNFakeIP, echoPort, "stale-fakeip")
	staleCancel()
	if staleErr == nil {
		t.Fatalf("phase5: expected stale Fake-IP %v to fail after policy switch to bypass:86", staleCNFakeIP)
	}

	// Fresh DNS lookup for baidu.com under bypass:86 resolves direct (127.0.0.1), not Fake-IP.
	directCNIP, err := sim.clientStack.queryDNSA(ctx, cnBypassHost)
	if err != nil {
		t.Fatalf("phase5: bypass:86 DNS(%s): %v", cnBypassHost, err)
	}
	if tun.DefaultFakeIPPrefix.Contains(directCNIP) {
		t.Fatalf("phase5: bypass:86 DNS(%s) returned Fake-IP %v, want direct IP", cnBypassHost, directCNIP)
	}
	directTCPPort := netip.MustParseAddrPort(sim.directTCPV4Addr).Port()
	gotDirectTCP, err := sim.tunEchoTCP(ctx, directCNIP, directTCPPort, "cn-direct-tcp")
	if err != nil || gotDirectTCP != "direct:cn-direct-tcp" {
		t.Fatalf("phase5: direct TCP(%v) = %q, err=%v", directCNIP, gotDirectTCP, err)
	}
	gotDirectUDP, err := sim.tunEchoUDP(ctx, directCNIP, sim.directUDPV4Addr.Port(), "cn-direct-udp")
	if err != nil || gotDirectUDP != "direct:cn-direct-udp" {
		t.Fatalf("phase5: direct UDP(%v) = %q, err=%v", directCNIP, gotDirectUDP, err)
	}
	// Meanwhile echo.example still routes via exit-a.
	assertTunExitTraffic("phase5-bypass86", publicEchoHost, "exit-a:")
	sim.eng.SetRoutePolicy(exitroute.Policy{Mode: exitroute.ModeAll})
	sim.osRouter.AssertNoLoops(t, "phase5-policy")

	// Phase 6: Swap exit node (exit-a -> exit-b).
	sim.withAMPsDisabled(func() {
		st, err = sim.client.Select(ctx, exit.ExitNode{Name: "exit-b", HostKey: sim.exitB.hostKeyLine})
	})
	if err != nil || st != exit.StatusDirectWAN {
		t.Fatalf("phase6 Select(exit-b): status=%q err=%v", st, err)
	}
	if !sim.eng.IsBypassIP(exitBIP) {
		t.Fatalf("phase6: eng.IsBypassIP(exitB=%v) = false, want true", exitBIP)
	}
	if sim.eng.IsBypassIP(exitAIP) {
		t.Fatalf("phase6: eng.IsBypassIP(exitA=%v) = true after swap to exit-b, want false", exitAIP)
	}
	assertNoDirectPinned("phase6-swap-exitb")
	staleExitFakeIP := assertTunExitTraffic("phase6-exitb", publicEchoHost, "exit-b:")
	sim.osRouter.AssertNoLoops(t, "phase6-exitb")

	// Phase 7: Clear exit -> Direct fallback.
	exitAHitsBefore := sim.exitA.tcpHits.Load() + sim.exitA.udpHits.Load()
	exitBHitsBefore := sim.exitB.tcpHits.Load() + sim.exitB.udpHits.Load()
	sim.client.Clear()
	if sim.eng.IsBypassIP(exitBIP) {
		t.Fatalf("phase7: eng.IsBypassIP(exitB=%v) = true after Clear(), want false", exitBIP)
	}

	// Stale Fake-IP from before Clear() must be rejected (never dialed directly).
	staleCtx2, staleCancel2 := context.WithTimeout(ctx, 2*time.Second)
	_, staleErr2 := sim.tunEchoTCP(staleCtx2, staleExitFakeIP, echoPort, "stale-after-clear")
	staleCancel2()
	if staleErr2 == nil {
		t.Fatalf("phase7: expected stale Fake-IP %v to fail after exit Clear()", staleExitFakeIP)
	}

	// Fresh DNS AAAA lookup under ModeAll with exit cleared resolves direct to ::1.
	fallbackIP, err := sim.clientStack.queryDNSAAAA(ctx, "fallback.example")
	if err != nil {
		t.Fatalf("phase7: queryDNSAAAA(fallback.example): %v", err)
	}
	if fallbackIP != netip.MustParseAddr("::1") {
		t.Fatalf("phase7: DNS after Clear() = %v, want ::1", fallbackIP)
	}
	if sim.eng.IsBypassIP(fallbackIP) {
		t.Fatalf("phase7: ::1 unexpectedly in bypassIPs")
	}
	directV6TCPPort := netip.MustParseAddrPort(sim.directTCPV6Addr).Port()
	gotFBV6TCP, err := sim.tunEchoTCP(ctx, fallbackIP, directV6TCPPort, "fb-tcp")
	if err != nil || gotFBV6TCP != "direct:fb-tcp" {
		t.Fatalf("phase7: fallback TCP = %q, err=%v", gotFBV6TCP, err)
	}
	gotFBV6UDP, err := sim.tunEchoUDP(ctx, fallbackIP, sim.directUDPV6Addr.Port(), "fb-udp")
	if err != nil || gotFBV6UDP != "direct:fb-udp" {
		t.Fatalf("phase7: fallback UDP = %q, err=%v", gotFBV6UDP, err)
	}
	if sim.exitA.tcpHits.Load()+sim.exitA.udpHits.Load() != exitAHitsBefore ||
		sim.exitB.tcpHits.Load()+sim.exitB.udpHits.Load() != exitBHitsBefore {
		t.Fatalf("phase7: exit node received traffic after Clear()")
	}
	if sim.osRouter.ProtectedFDs() == 0 {
		t.Fatal("expected ProtectFD to be invoked for direct TUN sockets")
	}
	sim.osRouter.AssertNoLoops(t, "phase7-clear")

	// Phase 8: Clean shutdown + zero leaked UDP sessions.
	sim.Close()
	waitUntil(t, 5*time.Second, "all exit server UDP sessions reaped", func() bool {
		return sim.exitA.srv.ActiveUDPSessions() == 0 && sim.exitB.srv.ActiveUDPSessions() == 0
	})
	if st := sim.eng.Stats(); st.ActiveUDP != 0 || st.ActiveTCP != 0 {
		t.Fatalf("phase8: engine leaked active sessions after Close: %+v", st)
	}
	sim.osRouter.AssertNoLoops(t, "phase8-final")
}

// --- shared helpers ---

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func srflxCand(ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: "srflx", Host: ap.Addr().String(), Port: int(ap.Port())}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func startTaggedTCPEcho(t *testing.T, network, addr, prefix string) string {
	t.Helper()
	ln, err := net.Listen(network, addr)
	if err != nil {
		t.Fatalf("listen %s %s: %v", network, addr, err)
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				buf := make([]byte, 4096)
				for {
					n, err := conn.Read(buf)
					if n > 0 {
						out := append([]byte(prefix), buf[:n]...)
						if _, werr := conn.Write(out); werr != nil {
							return
						}
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	t.Cleanup(func() { _ = ln.Close() })
	return ln.Addr().String()
}

func startTaggedUDPEcho(t *testing.T, network string, laddr *net.UDPAddr, prefix string) netip.AddrPort {
	t.Helper()
	pc, err := net.ListenUDP(network, laddr)
	if err != nil {
		t.Fatalf("listen %s: %v", network, err)
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			out := append([]byte(prefix), buf[:n]...)
			_, _ = pc.WriteToUDP(out, raddr)
		}
	}()
	t.Cleanup(func() { _ = pc.Close() })
	return pc.LocalAddr().(*net.UDPAddr).AddrPort()
}

type taggedEchoPacketConn struct {
	prefix string
	inbox  chan taggedEchoDgram
	closed chan struct{}
	ddl    chan struct{}
	once   sync.Once
	mu     sync.Mutex
	rdl    time.Time
}

type taggedEchoDgram struct {
	data []byte
	from net.Addr
}

func newTaggedEchoPacketConn(prefix string) *taggedEchoPacketConn {
	return &taggedEchoPacketConn{
		prefix: prefix,
		inbox:  make(chan taggedEchoDgram, 256),
		closed: make(chan struct{}),
		ddl:    make(chan struct{}, 1),
	}
}

func (c *taggedEchoPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	out := make([]byte, len(c.prefix)+len(p))
	copy(out, c.prefix)
	copy(out[len(c.prefix):], p)
	select {
	case c.inbox <- taggedEchoDgram{data: out, from: addr}:
	default:
	}
	return len(p), nil
}

func (c *taggedEchoPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		c.mu.Lock()
		dl := c.rdl
		c.mu.Unlock()

		var timer *time.Timer
		var timeout <-chan time.Time
		if !dl.IsZero() {
			d := time.Until(dl)
			if d <= 0 {
				return 0, nil, echoTimeoutErr{}
			}
			timer = time.NewTimer(d)
			timeout = timer.C
		}
		select {
		case <-c.closed:
			if timer != nil {
				timer.Stop()
			}
			return 0, nil, net.ErrClosed
		case <-c.ddl:
			if timer != nil {
				timer.Stop()
			}
			continue
		case <-timeout:
			return 0, nil, echoTimeoutErr{}
		case dg := <-c.inbox:
			if timer != nil {
				timer.Stop()
			}
			n := copy(p, dg.data)
			return n, dg.from, nil
		}
	}
}

func (c *taggedEchoPacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *taggedEchoPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53000}
}

func (c *taggedEchoPacketConn) SetDeadline(t time.Time) error      { return c.SetReadDeadline(t) }
func (c *taggedEchoPacketConn) SetWriteDeadline(t time.Time) error { return nil }
func (c *taggedEchoPacketConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.rdl = t
	c.mu.Unlock()
	select {
	case c.ddl <- struct{}{}:
	default:
	}
	return nil
}

type echoTimeoutErr struct{}

func (echoTimeoutErr) Error() string   { return "taggedEchoPacketConn: timeout" }
func (echoTimeoutErr) Timeout() bool   { return true }
func (echoTimeoutErr) Temporary() bool { return true }

var _ net.Error = echoTimeoutErr{}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type dropFirstWritePacketConn struct {
	net.PacketConn
	writes *atomic.Int64
	drops  *atomic.Int64
}

func (c *dropFirstWritePacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.writes.Add(1) == 1 {
		c.drops.Add(1)
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, addr)
}

func TestTunSimEchoUDPRetriesDroppedDatagram(t *testing.T) {
	t.Parallel()

	sim := newTunSim(t, defaultTunSimOptions(502))

	var writes, drops atomic.Int64
	origListenUDP := sim.exitA.srv.ListenUDP
	sim.exitA.srv.ListenUDP = func() (net.PacketConn, error) {
		pc, err := origListenUDP()
		if err != nil {
			return nil, err
		}
		return &dropFirstWritePacketConn{
			PacketConn: pc,
			writes:     &writes,
			drops:      &drops,
		}, nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sim.withAMPsDisabled(func() {
		if _, err := sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.hostKeyLine}); err != nil {
			t.Fatalf("Select(exit-a): %v", err)
		}
	})

	fakeIP, err := sim.clientStack.queryDNSA(ctx, "retry-drop.churn.example")
	if err != nil {
		t.Fatalf("queryDNSA: %v", err)
	}
	got, err := sim.tunEchoUDP(ctx, fakeIP, echoPort, "retry-udp")
	if err != nil {
		t.Fatalf("tunEchoUDP after first-datagram drop: %v", err)
	}
	if got != "exit-a:retry-udp" {
		t.Fatalf("tunEchoUDP = %q, want %q", got, "exit-a:retry-udp")
	}
	if drops.Load() != 1 || writes.Load() < 2 {
		t.Fatalf("expected 1 dropped datagram and >=2 writes, got drops=%d writes=%d", drops.Load(), writes.Load())
	}
}
