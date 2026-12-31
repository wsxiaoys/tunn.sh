//go:build !windows

package tunsim

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	mathrand "math/rand"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tun"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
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
	seed              int64
	probeDelay        time.Duration
	minDwell          time.Duration
	healthInterval    time.Duration
	probeBackoff      []time.Duration
	udpIdleTimeout    time.Duration
	fakeIPPoolSize    int
	maxUDPSessions    int
	upstreamDNS       string
	directTCPDialer   func(ctx context.Context, network, addr string, protectFD func(int) error) (net.Conn, error)
	directUDPListener func(ctx context.Context, network string, protectFD func(int) error) (net.PacketConn, error)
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

	exitA *simutil.ExitNode
	exitB *simutil.ExitNode
	exits map[string]*simutil.ExitNode

	amp1 *simutil.AMPNode
	amp2 *simutil.AMPNode
	amps []*simutil.AMPNode

	clients *simutil.ClientPool
	signals *simutil.ExitSignalFabric

	directTCPV4Addr string
	directTCPV6Addr string
	directUDPV4Addr netip.AddrPort
	directUDPV6Addr netip.AddrPort
	upstreamDNS     *mockUpstreamDNS
	udpIdleTimeout  time.Duration

	dialer      *exitdial.Dialer
	client      *exit.Client
	routeRouter *exitroute.Router
	dev         *simutil.PipeTUN
	clientStack *simutil.TUNClientStack
	eng         *tun.Engine

	logBuf simutil.SyncBuffer

	mu             sync.Mutex
	bypassIPs      []netip.Addr
	bypassIPSet    map[netip.Addr]bool
	extraBypassCB  func(netip.Addr)
	degradedRelays []string
	nodeDialCalls  []string
	closed         bool
}

func newTunSim(t *testing.T, opts tunSimOptions) *tunSim {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())

	wan := natlab.New(opts.seed)
	s := &tunSim{
		t:              t,
		ctx:            ctx,
		cancel:         cancel,
		wan:            wan,
		osRouter:       newFakeOSRouter(),
		exits:          make(map[string]*simutil.ExitNode),
		clients:        simutil.NewClientPool(wan, simutil.ClientPoolOptions{DefaultLatency: 10 * time.Millisecond, NAT: natlab.Cone}),
		bypassIPSet:    make(map[netip.Addr]bool),
		udpIdleTimeout: opts.udpIdleTimeout,
	}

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
	s.directTCPV4Addr = simutil.StartTCPEcho(t, "tcp4", "127.0.0.1:0", "direct:")
	s.directTCPV6Addr = simutil.StartTCPEcho(t, "tcp6", "[::1]:0", "direct:")
	s.directUDPV4Addr = simutil.StartUDPEcho(t, "udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}, "direct:")
	s.directUDPV6Addr = simutil.StartUDPEcho(t, "udp6", &net.UDPAddr{IP: net.IPv6loopback}, "direct:")

	// Mock direct upstream DNS returning 127.0.0.1 (A) and ::1 (AAAA).
	s.upstreamDNS = startMockUpstreamDNS(t, opts.seed, [4]byte{127, 0, 0, 1}, netip.MustParseAddr("::1").As16())

	// Exit nodes + AMP relays.
	newExit := func(name string) *simutil.ExitNode {
		return simutil.NewExitNode(t, ctx, wan, simutil.ExitNodeConfig{
			Name:           name,
			ClientFP:       s.clientFP,
			EchoTargetIP:   publicEchoIP,
			EchoPrefix:     name + ":",
			UDPIdleTimeout: s.udpIdleTimeout,
			NAT:            natlab.Public,
		})
	}
	s.exitA = newExit("exit-a")
	s.exitB = newExit("exit-b")
	s.exits["exit-a"] = s.exitA
	s.exits["exit-b"] = s.exitB

	s.amp1 = simutil.NewAMPNode(t, ctx, wan, "amp-1")
	s.amp2 = simutil.NewAMPNode(t, ctx, wan, "amp-2")
	s.amps = []*simutil.AMPNode{s.amp1, s.amp2}
	s.signals = simutil.NewExitSignalFabric(s.exits, s.amps, 0x2000)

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
		ListenUDP: func(_, _ string) (net.PacketConn, error) {
			// Client QUIC/STUN/punch/AMP sockets are protected sockets on the physical
			// interface (mirroring SocketControl: tun.ProtectControl(protectFD)).
			return s.osRouter.WrapPacketConn(s.clients.NewEndpoint("client"), true), nil
		},
		NewTransport: func(rcfg relayssh.RelayClientConfig) link.RelayTransport {
			return s.signals.NewTransport(rcfg.Target)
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

	s.dev = simutil.NewPipeTUN(tun.DefaultMTU, "sim-pipe-tun", s.osRouter.InspectTUNInbound)
	s.clientStack = simutil.NewTUNClientStack(t, s.dev, tun.DefaultMTU)

	eng, err := tun.Start(tun.Config{
		Device:         s.dev,
		MTU:            tun.DefaultMTU,
		FakeIPPoolSize: opts.fakeIPPoolSize,
		MaxInFlightUDP: opts.maxUDPSessions,
		UpstreamDNS: func() string {
			if opts.upstreamDNS != "" {
				return opts.upstreamDNS
			}
			return s.upstreamDNS.addr
		}(),
		ProtectFD:         s.osRouter.ProtectFD,
		DirectTCPDialer:   opts.directTCPDialer,
		DirectUDPListener: opts.directUDPListener,
		Router:            s.routeRouter,
		Exit:              s.client,
		DirectHosts:       []string{s.stunPrimary.Addr().String(), s.stunSecondary.Addr().String()},
		UDPIdleTimeout:    opts.udpIdleTimeout,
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
	s.mu.Unlock()

	s.clientStack.Close()
	_ = s.eng.Close()
	s.upstreamDNS.Close()
	_ = s.client.Close()
	s.cancel()
	s.clients.CloseAll()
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

func (s *tunSim) SetDirectImpairment(node *simutil.ExitNode, imp natlab.Impairment) {
	s.clients.SetPairImpairment(node.EP, imp)
}

func (s *tunSim) SetAMPImpairment(amp *simutil.AMPNode, imp natlab.Impairment) {
	s.clients.SetPairImpairment(amp.EP, imp)
}

func (s *tunSim) BlackholeDirect(node *simutil.ExitNode, on bool) {
	node.EP.Blackhole(on)
}

func (s *tunSim) BlackholeAMP(amp *simutil.AMPNode, on bool) {
	amp.EP.Blackhole(on)
}

func (s *tunSim) SetDirectDownlinkImpairment(node *simutil.ExitNode, imp natlab.Impairment) {
	s.clients.SetDownlinkImpairment(node.EP, imp)
}

func (s *tunSim) SetDirectUplinkImpairment(node *simutil.ExitNode, imp natlab.Impairment) {
	s.clients.SetUplinkImpairment(node.EP, imp)
}

func (s *tunSim) SetAMPDownlinkImpairment(amp *simutil.AMPNode, imp natlab.Impairment) {
	s.clients.SetDownlinkImpairment(amp.EP, imp)
}

func (s *tunSim) SetAMPUplinkImpairment(amp *simutil.AMPNode, imp natlab.Impairment) {
	s.clients.SetUplinkImpairment(amp.EP, imp)
}

func (s *tunSim) RebindClientSockets()                               { s.clients.RebindSockets() }
func (s *tunSim) SetClientIPv6(enabled bool)                         { s.clients.SetIPv6(enabled) }
func (s *tunSim) BlackholeClientIPv4(on bool)                        { s.clients.BlackholeIPv4(on) }
func (s *tunSim) BlackholeClientIPv6(on bool)                        { s.clients.BlackholeIPv6(on) }
func (s *tunSim) RebindClientIPv6()                                  { s.clients.RebindIPv6() }
func (s *tunSim) EnableClientNAT64(p netip.Prefix, k natlab.NATKind) { s.clients.EnableNAT64(p, k) }
func (s *tunSim) DisableClientNAT64()                                { s.clients.DisableNAT64() }
func (s *tunSim) ReclaimClientUDPSockets()                           { s.clients.ReclaimSockets() }

// tunEchoTCP dials ip:port through the simulated TUN client stack and returns
// the echoed response.
func (s *tunSim) tunEchoTCP(ctx context.Context, ip netip.Addr, port uint16, msg string) (string, error) {
	conn, err := s.clientStack.DialTCP(ctx, ip, port)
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
	conn, err := s.clientStack.DialUDP(ip, port)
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

func (s *tunSim) startTrafficPumper(ctx context.Context) func() {
	return simutil.StartExitTrafficPumper(ctx, s.client, publicEchoIP, echoPort)
}

// TestTunSimLifecycleAndNoLoop exercises the full tun.Engine + Fake-IP +
// exit.Client + exitdial + natlab lifecycle:
//
//	Direct Exit (exit-a) -> high RTT degrade -> hot-swap AMP-1 -> AMP-1 degrade
func (s *tunSim) withAMPsDisabled(fn func()) {
	prev1 := s.amp1.Enabled.Swap(false)
	prev2 := s.amp2.Enabled.Swap(false)
	defer func() {
		s.amp1.Enabled.Store(prev1)
		s.amp2.Enabled.Store(prev2)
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
	sim.amp2.Enabled.Store(false) // deterministic direct -> AMP-1 first

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()

	exitAIP := sim.exitA.EP.PublicAddr().Addr()
	exitBIP := sim.exitB.EP.PublicAddr().Addr()
	amp1IP := sim.amp1.EP.PublicAddr().Addr()
	amp2IP := sim.amp2.EP.PublicAddr().Addr()

	assertNoDirectPinned := func(stage string) {
		t.Helper()
		if sim.hasReportedBypassIP(exitAIP) || sim.hasReportedBypassIP(exitBIP) {
			t.Fatalf("%s: direct exit IP permanently pinned via OnBypassIP (exitA=%v exitB=%v reported=%v)",
				stage, exitAIP, exitBIP, sim.reportedBypassIPs())
		}
	}

	assertTunExitTraffic := func(stage, domain, wantPrefix string) netip.Addr {
		t.Helper()
		fakeIP, err := sim.clientStack.QueryDNSA(ctx, domain)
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
		st, err = sim.client.Select(ctx, exit.ExitNode{Name: "exit-a", HostKey: sim.exitA.HostKeyLine})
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
	simutil.WaitUntil(t, 8*time.Second, "hot-swap direct -> AMP-1", func() bool {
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
	sim.amp2.Enabled.Store(true)
	sim.SetAMPImpairment(sim.amp1, natlab.Impairment{
		Latency:  150 * time.Millisecond,
		LossRate: 0.45,
	})
	simutil.WaitUntil(t, 10*time.Second, "lateral switch AMP-1 -> AMP-2", func() bool {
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
	staleCNFakeIP, err := sim.clientStack.QueryDNSA(ctx, cnBypassHost)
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
	directCNIP, err := sim.clientStack.QueryDNSA(ctx, cnBypassHost)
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
		st, err = sim.client.Select(ctx, exit.ExitNode{Name: "exit-b", HostKey: sim.exitB.HostKeyLine})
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
	exitAHitsBefore := sim.exitA.TCPHits.Load() + sim.exitA.UDPHits.Load()
	exitBHitsBefore := sim.exitB.TCPHits.Load() + sim.exitB.UDPHits.Load()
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
	fallbackIP, err := sim.clientStack.QueryDNSAAAA(ctx, "fallback.example")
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
	if sim.exitA.TCPHits.Load()+sim.exitA.UDPHits.Load() != exitAHitsBefore ||
		sim.exitB.TCPHits.Load()+sim.exitB.UDPHits.Load() != exitBHitsBefore {
		t.Fatalf("phase7: exit node received traffic after Clear()")
	}
	if sim.osRouter.ProtectedFDs() == 0 {
		t.Fatal("expected ProtectFD to be invoked for direct TUN sockets")
	}
	sim.osRouter.AssertNoLoops(t, "phase7-clear")

	// Phase 8: Clean shutdown + zero leaked UDP sessions.
	sim.Close()
	simutil.WaitUntil(t, 5*time.Second, "all exit server UDP sessions reaped", func() bool {
		return sim.exitA.Srv.ActiveUDPSessions() == 0 && sim.exitB.Srv.ActiveUDPSessions() == 0
	})
	if st := sim.eng.Stats(); st.ActiveUDP != 0 || st.ActiveTCP != 0 {
		t.Fatalf("phase8: engine leaked active sessions after Close: %+v", st)
	}
	sim.osRouter.AssertNoLoops(t, "phase8-final")
}
