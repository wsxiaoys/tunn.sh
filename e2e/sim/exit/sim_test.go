package exitsim

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/testing/natlab"
)

// echoTargetIP is a documentation/public IPv4 address allowed by exit.IsAllowedExitIP.
var echoTargetIP = netip.MustParseAddr("93.184.216.34")

const (
	echoTargetHost = "echo.example"
	echoTargetPort = uint16(9000)
)

type simExitNode struct {
	name        string
	hostPriv    ed25519.PrivateKey
	hostPub     ed25519.PublicKey
	hostKeyLine string

	ep    *natlab.Endpoint
	ln    *listener.Listener
	altEP *natlab.Endpoint
	altLn *listener.Listener

	srv *exit.Server
}

func (n *simExitNode) directIPs() []netip.Addr {
	ips := []netip.Addr{n.ep.PublicAddr().Addr().Unmap()}
	if v6 := n.ep.V6Addr(); v6.IsValid() {
		ips = append(ips, v6.Addr().Unmap())
	}
	if n.altEP != nil {
		ips = append(ips, n.altEP.PublicAddr().Addr().Unmap())
	}
	return ips
}

func (n *simExitNode) handlePunch(ctx context.Context, req link.PunchReq) link.PunchResp {
	resp := n.ln.HandlePunch(ctx, req)
	var cands []link.Candidate
	if n.ep.Kind() != natlab.Symmetric {
		cands = append(cands, srflxCand(n.ep.PublicAddr()))
	}
	if v6 := n.ep.V6Addr(); v6.IsValid() {
		cands = append(cands, hostCand(v6))
	}
	if n.altLn != nil && n.altEP != nil {
		_ = n.altLn.HandlePunch(ctx, req)
		if n.altEP.Kind() != natlab.Symmetric {
			cands = append(cands, srflxCand(n.altEP.PublicAddr()))
		}
	}
	resp.Candidates = cands
	return resp
}

type simAMPNode struct {
	name    string
	ep      *natlab.Endpoint
	ln      *listener.Listener
	enabled atomic.Bool
}

type relayCallRecord struct {
	At      time.Time
	Target  string
	Exclude []string
	Offered []string
}

type simOptions struct {
	seed               int64
	exitNAT            natlab.NATKind
	enableIPv6         bool
	v6StatefulFirewall bool
	withAltDirectIP    bool
	withSecondExit     bool
	portHopMaxHops     int
	portHopInterval    time.Duration
	portHopCooldown    time.Duration
	probeDelay         time.Duration
	minDwell           time.Duration
	healthInterval     time.Duration
	probeBackoff       []time.Duration
	degradedTTL        time.Duration
}

func defaultSimOptions(seed int64) simOptions {
	return simOptions{
		seed:            seed,
		portHopMaxHops:  2,
		portHopInterval: 100 * time.Millisecond,
		portHopCooldown: 150 * time.Millisecond,
		probeDelay:      120 * time.Millisecond,
		minDwell:        250 * time.Millisecond,
		healthInterval:  80 * time.Millisecond,
		probeBackoff:    []time.Duration{150 * time.Millisecond, 300 * time.Millisecond},
		degradedTTL:     5 * time.Second,
	}
}

type exitSim struct {
	t      *testing.T
	opts   simOptions
	ctx    context.Context
	cancel context.CancelFunc

	wan           *natlab.WAN
	stunPrimary   netip.AddrPort
	stunSecondary netip.AddrPort

	clientSigner ssh.Signer
	clientFP     string

	exitA *simExitNode
	exitB *simExitNode
	exits map[string]*simExitNode

	amp1 *simAMPNode
	amp2 *simAMPNode
	amps []*simAMPNode

	dialer *exitdial.Dialer
	client *exit.Client

	tcpEchoAddr string

	nextVNI atomic.Uint32

	logBuf syncBuffer

	mu                sync.Mutex
	nextClientEP      int
	clientNAT         natlab.NATKind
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
	relayCalls        []relayCallRecord
	degradedRelays    []string
	portHopCount      int
	portHopExhausted  int
	statusHistory     []exit.Status
}

func newExitSim(t *testing.T, opts simOptions) *exitSim {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())

	s := &exitSim{
		t:               t,
		opts:            opts,
		ctx:             ctx,
		cancel:          cancel,
		wan:             natlab.New(opts.seed),
		clientNAT:       natlab.Cone,
		clientV6Enabled: opts.enableIPv6,
		exits:           make(map[string]*simExitNode),
		clientPeerImp:   make(map[netip.AddrPort]natlab.Impairment),
		peerToClientImp: make(map[*natlab.Endpoint]natlab.Impairment),
		bypassIPSet:     make(map[netip.Addr]bool),
	}
	s.nextVNI.Store(0x1000)

	s.stunPrimary = s.wan.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	s.stunSecondary = s.wan.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))

	// Client SSH signer for exit Stream 0 authentication.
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

	// Local loopback TCP echo server for exit.Server.DialTCP.
	tcpLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen tcp echo: %v", err)
	}
	s.tcpEchoAddr = tcpLn.Addr().String()
	go serveTCPEcho(tcpLn)
	t.Cleanup(func() { _ = tcpLn.Close() })

	// Create Exit node(s).
	s.exitA = s.newExitNode("exit-a", opts.withAltDirectIP)
	s.exits["exit-a"] = s.exitA
	if opts.withSecondExit {
		s.exitB = s.newExitNode("exit-b", false)
		s.exits["exit-b"] = s.exitB
	}

	// Create AMP / peer-relay nodes.
	s.amp1 = s.newAMPNode("amp-1")
	s.amp2 = s.newAMPNode("amp-2")
	s.amps = []*simAMPNode{s.amp1, s.amp2}

	// Default healthy baseline latencies:
	// Direct: 10ms one-way (~20ms RTT).
	// AMP-1 / AMP-2: 25ms one-way client<->amp + 10ms amp<->exit (~70ms RTT).
	s.SetDirectImpairment(s.exitA, natlab.Impairment{Latency: 10 * time.Millisecond})
	if s.exitB != nil {
		s.SetDirectImpairment(s.exitB, natlab.Impairment{Latency: 10 * time.Millisecond})
	}
	s.SetAMPImpairment(s.amp1, natlab.Impairment{Latency: 25 * time.Millisecond})
	s.SetAMPImpairment(s.amp2, natlab.Impairment{Latency: 25 * time.Millisecond})

	degradedRelays := exit.NewDegradedRelayTracker(opts.degradedTTL)

	// Wire real exitdial.Dialer.
	s.dialer = exitdial.NewDialer(exitdial.DialerConfig{
		DegradedRelays: degradedRelays,
		Relay:          "sim-relay",
		User:           "tunn",
		Signer:         s.clientSigner,
		OnBypassIP:     s.recordBypassIP,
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
			mcfg.EnablePortHop = true
			mcfg.PortHopInterval = opts.portHopInterval
			mcfg.PortHopCooldown = opts.portHopCooldown
			mcfg.PortHopMaxHops = opts.portHopMaxHops
			mcfg.Timeout = 500 * time.Millisecond
			prevExhausted := mcfg.OnPortHopExhausted
			mcfg.OnPortHopExhausted = func(curRTT time.Duration, lossRate float64) {
				s.mu.Lock()
				s.portHopExhausted++
				s.mu.Unlock()
				if prevExhausted != nil {
					prevExhausted(curRTT, lossRate)
				}
			}
			mcfg.OnPortHopped = func(probeRTT, prevRTT time.Duration) {
				s.mu.Lock()
				s.portHopCount++
				s.mu.Unlock()
			}
		},
		Log:       &s.logBuf,
		LogPrefix: "exitdial",
	})

	// Wire real exit.Client.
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
		OnStatusChange: func(_ exit.ExitNode, st exit.Status) {
			s.mu.Lock()
			s.statusHistory = append(s.statusHistory, st)
			s.mu.Unlock()
		},
		Log: &s.logBuf,
	})

	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("exitsim logs:\n%s", s.logBuf.String())
		}
		_ = s.client.Close()
		cancel()
		s.mu.Lock()
		eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
		s.mu.Unlock()
		for _, ep := range eps {
			_ = ep.Close()
		}
	})

	return s
}

func (s *exitSim) newExitNode(name string, withAlt bool) *simExitNode {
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

	srv := &exit.Server{
		DialTimeout:    3 * time.Second,
		UDPIdleTimeout: 5 * time.Second,
		LookupIP: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{echoTargetIP}, nil
		},
		DialTCP: func(ctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "tcp", s.tcpEchoAddr)
		},
		ListenUDP: func() (net.PacketConn, error) {
			return newEchoPacketConn(), nil
		},
	}

	startLn := func(ep *natlab.Endpoint) *listener.Listener {
		ln, err := listener.New(listener.Config{
			HostKey:          priv,
			StunPrimary:      "off",
			DisableMDNS:      true,
			DisablePeerRelay: true,
			ListenUDP:        func(string, string) (net.PacketConn, error) { return ep, nil },
			OnExitStream: func(ctx context.Context, conn *quic.Conn, stream0 *quic.Stream, pathKind string, onAuthSuccess func()) {
				srv.ServeConn(ctx, conn, stream0, exit.ServeOptions{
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
			s.t.Fatalf("listener.New(%s): %v", ep.Name(), err)
		}
		go ln.Start(s.ctx)
		s.t.Cleanup(func() {
			_ = ln.Close()
			_ = ep.Close()
		})
		return ln
	}

	ep := s.wan.Add(name, s.opts.exitNAT)
	ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	if s.opts.enableIPv6 {
		ep.EnableIPv6(s.opts.v6StatefulFirewall)
	}
	node := &simExitNode{
		name:        name,
		hostPriv:    priv,
		hostPub:     pub,
		hostKeyLine: hostKeyLine,
		ep:          ep,
		ln:          startLn(ep),
		srv:         srv,
	}
	if withAlt {
		altEP := s.wan.Add(name+"-alt", natlab.Public)
		altEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
		node.altEP = altEP
		node.altLn = startLn(altEP)
	}
	return node
}

func (s *exitSim) newAMPNode(name string) *simAMPNode {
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

func (s *exitSim) listenClientUDP(_, _ string) (net.PacketConn, error) {
	s.mu.Lock()
	s.nextClientEP++
	id := s.nextClientEP
	clientNAT := s.clientNAT
	v6Enabled := s.clientV6Enabled
	v4BH := s.clientV4Blackhole
	v6BH := s.clientV6Blackhole
	nat64Pfx := s.clientNAT64Prefix
	nat64Kind := s.clientNAT64Kind
	ep := s.wan.Add(fmt.Sprintf("client-%d", id), clientNAT)
	ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	if v6Enabled {
		ep.EnableIPv6(s.opts.v6StatefulFirewall)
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
	return ep, nil
}

// SetDirectImpairment symmetrically configures the link impairment between all
// client sockets and node's primary direct endpoint (without affecting AMP
// relay legs to/from node).
func (s *exitSim) SetDirectImpairment(node *simExitNode, imp natlab.Impairment) {
	s.setEndpointPairImpairment(node.ep, imp)
}

// DegradeExistingClientFlows applies imp symmetrically ONLY to the currently
// existing client sockets talking to node.ep (modelling per-5-tuple UDP QoS
// throttling). Newly bound client sockets (such as a port-hopped socket) keep
// the clean baseline impairment.
func (s *exitSim) DegradeExistingClientFlows(node *simExitNode, imp natlab.Impairment) {
	peerAddr := node.ep.PublicAddr()
	s.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.SetPeerImpairment(peerAddr, imp)
		node.ep.SetPeerImpairment(cep.PublicAddr(), imp)
	}
}

// SetAMPImpairment symmetrically configures the link impairment between all
// client sockets and amp's endpoint.
func (s *exitSim) SetAMPImpairment(amp *simAMPNode, imp natlab.Impairment) {
	s.setEndpointPairImpairment(amp.ep, imp)
}

// SetDirectDownlinkImpairment configures asymmetric downlink-only impairment
// (exit -> client) while leaving uplink (client -> exit) at its existing
// impairment.
func (s *exitSim) SetDirectDownlinkImpairment(node *simExitNode, imp natlab.Impairment) {
	s.setEndpointDownlinkImpairment(node.ep, imp)
}

// SetAMPDownlinkImpairment configures asymmetric downlink-only impairment
// (amp -> client) while leaving uplink (client -> amp) at its existing
// impairment.
func (s *exitSim) SetAMPDownlinkImpairment(amp *simAMPNode, imp natlab.Impairment) {
	s.setEndpointDownlinkImpairment(amp.ep, imp)
}

// SetDirectUplinkImpairment configures asymmetric uplink-only impairment
// (client -> exit) while leaving downlink (exit -> client) at its existing
// impairment.
func (s *exitSim) SetDirectUplinkImpairment(node *simExitNode, imp natlab.Impairment) {
	s.setEndpointUplinkImpairment(node.ep, imp)
}

// SetAMPUplinkImpairment configures asymmetric uplink-only impairment
// (client -> amp) while leaving downlink (amp -> client) at its existing
// impairment.
func (s *exitSim) SetAMPUplinkImpairment(amp *simAMPNode, imp natlab.Impairment) {
	s.setEndpointUplinkImpairment(amp.ep, imp)
}

// BlackholeAMP turns a 100% hard blackhole on or off for amp's endpoint,
// modelling an abrupt AMP node crash or total network drop mid-session.
func (s *exitSim) BlackholeAMP(amp *simAMPNode, on bool) {
	amp.ep.Blackhole(on)
}

func (s *exitSim) setEndpointDownlinkImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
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

func (s *exitSim) setEndpointUplinkImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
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

func (s *exitSim) setEndpointPairImpairment(peerEP *natlab.Endpoint, imp natlab.Impairment) {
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

// RebindClientSockets simulates a client network roam by rebinding all active
// client NAT endpoints to fresh external IPs, updating symmetric per-peer
// impairments for their new addresses.
func (s *exitSim) RebindClientSockets() {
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

// SwitchClientNAT dynamically transitions all active and future client sockets
// to the given IPv4 NAT kind.
func (s *exitSim) SwitchClientNAT(kind natlab.NATKind) {
	s.mu.Lock()
	s.clientNAT = kind
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	peerImps := make(map[*natlab.Endpoint]natlab.Impairment, len(s.peerToClientImp))
	for k, v := range s.peerToClientImp {
		peerImps[k] = v
	}
	s.mu.Unlock()
	for _, cep := range eps {
		cep.SwitchNAT(kind)
		newAddr := cep.PublicAddr()
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newAddr, imp)
		}
	}
}

// SwitchExitNAT dynamically transitions an exit node's primary endpoint to the
// given IPv4 NAT kind, updating client-side per-peer impairments.
func (s *exitSim) SwitchExitNAT(node *simExitNode, kind natlab.NATKind) {
	oldAddr := node.ep.PublicAddr()
	node.ep.SwitchNAT(kind)
	newAddr := node.ep.PublicAddr()
	s.mu.Lock()
	uplink, hasUplink := s.clientPeerImp[oldAddr]
	if hasUplink {
		delete(s.clientPeerImp, oldAddr)
		s.clientPeerImp[newAddr] = uplink
	}
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	if hasUplink {
		for _, cep := range eps {
			cep.ClearPeerImpairment(oldAddr)
			cep.SetPeerImpairment(newAddr, uplink)
		}
	}
}

// BlackholeClientIPv4 enables or disables an IPv4-only blackhole on all active
// and future client sockets.
func (s *exitSim) BlackholeClientIPv4(on bool) {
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
func (s *exitSim) BlackholeClientIPv6(on bool) {
	s.mu.Lock()
	s.clientV6Blackhole = on
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.mu.Unlock()
	for _, cep := range eps {
		cep.BlackholeIPv6(on)
	}
}

// SetClientIPv6 enables or disables IPv6 on all active and future client sockets
// without modifying exit nodes (allowing IPv6-only client -> IPv4-only exit tests).
func (s *exitSim) SetClientIPv6(enabled bool) {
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
				newV6 := cep.EnableIPv6(s.opts.v6StatefulFirewall)
				for peerEP, imp := range peerImps {
					peerEP.SetPeerImpairment(newV6, imp)
				}
			}
		} else {
			cep.DisableIPv6()
		}
	}
}

// EnableClientNAT64 configures NAT64 on all active and future client sockets.
func (s *exitSim) EnableClientNAT64(prefix netip.Prefix, kind natlab.NATKind) {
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
func (s *exitSim) DisableClientNAT64() {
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
func (s *exitSim) ReclaimClientUDPSockets() {
	s.mu.Lock()
	eps := append([]*natlab.Endpoint(nil), s.clientEPs...)
	s.clientEPs = nil
	s.mu.Unlock()
	for _, cep := range eps {
		_ = cep.Close()
	}
}

// RebindClientIPv6 roams IPv6 addresses on all active client sockets (when IPv6
// is enabled), updating per-peer impairments for the new IPv6 addresses.
func (s *exitSim) RebindClientIPv6() {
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
		newV6 := cep.RebindIPv6(s.opts.v6StatefulFirewall)
		for peerEP, imp := range peerImps {
			peerEP.SetPeerImpairment(newV6, imp)
		}
	}
}

func (s *exitSim) newSignalTransport(target string) link.RelayTransport {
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

func (s *exitSim) handleRelaySignal(ctx context.Context, nodeName string, req link.RelayReq) (link.RelayResp, error) {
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

	var (
		offers  []link.RelayOffer
		offered []string
	)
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
		offered = append(offered, amp.name)
	}

	s.mu.Lock()
	s.relayCalls = append(s.relayCalls, relayCallRecord{
		At:      time.Now(),
		Target:  nodeName,
		Exclude: slices.Clone(req.Exclude),
		Offered: offered,
	})
	s.mu.Unlock()

	if len(offers) == 0 {
		return link.RelayResp{OK: false, Error: "no eligible amp relays"}, nil
	}
	return link.RelayResp{OK: true, Relays: offers}, nil
}

func (s *exitSim) recordBypassIP(ip netip.Addr) {
	if !ip.IsValid() {
		return
	}
	ip = ip.Unmap()
	s.mu.Lock()
	s.bypassIPs = append(s.bypassIPs, ip)
	s.bypassIPSet[ip] = true
	s.mu.Unlock()
}

func (s *exitSim) hasBypassIP(ip netip.Addr) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bypassIPSet[ip.Unmap()]
}

func (s *exitSim) bypassIPList() []netip.Addr {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.bypassIPs)
}

func (s *exitSim) getRelayCalls() []relayCallRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]relayCallRecord, len(s.relayCalls))
	copy(out, s.relayCalls)
	return out
}

func (s *exitSim) getDegradedRelays() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.degradedRelays)
}

func (s *exitSim) getPortHopStats() (hopped, exhausted int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.portHopCount, s.portHopExhausted
}

// clientStatsTo aggregates WAN stats for datagrams sent from any client socket
// to dst (excluding server-side Geneve control/close traffic from exit nodes).
func (s *exitSim) clientStatsTo(dst netip.AddrPort) natlab.FlowStats {
	s.mu.Lock()
	clientAddrs := make(map[netip.AddrPort]bool, len(s.clientEPs))
	for _, ep := range s.clientEPs {
		clientAddrs[ep.PublicAddr()] = true
	}
	s.mu.Unlock()
	var sum natlab.FlowStats
	for k, v := range s.wan.Stats() {
		if k.Dst == dst && clientAddrs[k.Src] {
			sum.DeliveredPackets += v.DeliveredPackets
			sum.DeliveredBytes += v.DeliveredBytes
			sum.DroppedPackets += v.DroppedPackets
			sum.DroppedBytes += v.DroppedBytes
		}
	}
	return sum
}

// echoTCP dials echo.example:9000 over exit.Client and verifies a round-trip echo.
func (s *exitSim) echoTCP(ctx context.Context, msg string) error {
	conn, err := s.client.DialTCP(ctx, echoTargetHost, echoTargetPort)
	if err != nil {
		return err
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	if _, err := conn.Write([]byte(msg)); err != nil {
		return err
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(conn, buf); err != nil {
		return err
	}
	if string(buf) != msg {
		return fmt.Errorf("tcp echo mismatch: got %q want %q", buf, msg)
	}
	return nil
}

// echoUDP opens a UDP session over exit.Client, sends msg to echoTargetIP:9000,
// and verifies the echoed reply.
func (s *exitSim) echoUDP(ctx context.Context, msg string) error {
	u, err := s.client.OpenUDP(ctx)
	if err != nil {
		return err
	}
	defer u.Close()
	target := exit.TargetAddr{ATYP: exit.AtypIPv4, IP: echoTargetIP, Port: echoTargetPort}
	if err := u.SendTarget(target, []byte(msg)); err != nil {
		return err
	}
	_, got, err := u.Receive(ctx)
	if err != nil {
		return err
	}
	if !bytes.Equal(got, []byte(msg)) {
		return fmt.Errorf("udp echo mismatch: got %q want %q", got, msg)
	}
	return nil
}

// startTrafficPumper drives steady lightweight UDP datagrams over an open
// exit.Client UDP session so QUIC's congestion/RTT/loss tracker observes real
// packet deltas (>= DegradeMinPackets per window) during degradation tests.
func (s *exitSim) startTrafficPumper(ctx context.Context) func() {
	pctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		target := exit.TargetAddr{ATYP: exit.AtypIPv4, IP: echoTargetIP, Port: echoTargetPort}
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
					// Drain replies in background so UDP buffers never stall.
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

func hostCand(ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: "host", Host: ap.Addr().String(), Port: int(ap.Port())}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func serveTCPEcho(ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func(conn net.Conn) {
			defer conn.Close()
			_, _ = io.Copy(conn, conn)
		}(c)
	}
}

// echoPacketConn is an in-memory net.PacketConn for exit.Server.ListenUDP that
// echoes every datagram sent via WriteTo back to ReadFrom with the same remote
// address, avoiding real OS UDP sockets in simulation tests.
type echoPacketConn struct {
	inbox  chan echoDgram
	closed chan struct{}
	ddl    chan struct{}
	once   sync.Once
	mu     sync.Mutex
	rdl    time.Time
}

type echoDgram struct {
	data []byte
	from net.Addr
}

func newEchoPacketConn() *echoPacketConn {
	return &echoPacketConn{
		inbox:  make(chan echoDgram, 256),
		closed: make(chan struct{}),
		ddl:    make(chan struct{}, 1),
	}
}

func (c *echoPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case <-c.closed:
		return 0, net.ErrClosed
	default:
	}
	cp := append([]byte(nil), p...)
	select {
	case c.inbox <- echoDgram{data: cp, from: addr}:
	default:
	}
	return len(p), nil
}

func (c *echoPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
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

func (c *echoPacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *echoPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 53000}
}

func (c *echoPacketConn) SetDeadline(t time.Time) error    { return c.SetReadDeadline(t) }
func (c *echoPacketConn) SetWriteDeadline(time.Time) error { return nil }
func (c *echoPacketConn) SetReadDeadline(t time.Time) error {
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

func (echoTimeoutErr) Error() string   { return "echoPacketConn: timeout" }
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
