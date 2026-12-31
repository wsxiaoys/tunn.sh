package exitsim

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"slices"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/e2e/sim/simutil"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/relayssh"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/testing/natlab"
)

// echoTargetIP is a documentation/public IPv4 address allowed by exit.IsAllowedExitIP.
var echoTargetIP = netip.MustParseAddr("93.184.216.34")

const (
	echoTargetHost = "echo.example"
	echoTargetPort = uint16(9000)
)

type simOptions struct {
	seed               int64
	exitNAT            natlab.NATKind
	enableIPv6         bool
	v6StatefulFirewall bool
	withAltDirectIP    bool
	withSecondExit     bool
	lanExit            bool
	disablePortHop     bool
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

	exitA *simutil.ExitNode
	exitB *simutil.ExitNode
	exits map[string]*simutil.ExitNode

	amp1 *simutil.AMPNode
	amp2 *simutil.AMPNode
	amps []*simutil.AMPNode

	clients *simutil.ClientPool
	signals *simutil.ExitSignalFabric

	dialer *exitdial.Dialer
	client *exit.Client

	tcpEchoAddr string
	logBuf      simutil.SyncBuffer

	mu               sync.Mutex
	bypassIPs        []netip.Addr
	bypassIPSet      map[netip.Addr]bool
	degradedRelays   []string
	portHopCount     int
	portHopExhausted int
	statusHistory    []exit.Status
}

func newExitSim(t *testing.T, opts simOptions) *exitSim {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())

	wan := natlab.New(opts.seed)
	s := &exitSim{
		t:           t,
		opts:        opts,
		ctx:         ctx,
		cancel:      cancel,
		wan:         wan,
		exits:       make(map[string]*simutil.ExitNode),
		clients:     simutil.NewClientPool(wan, simutil.ClientPoolOptions{DefaultLatency: 10 * time.Millisecond, NAT: natlab.Cone, EnableIPv6: opts.enableIPv6, V6StatefulFirewall: opts.v6StatefulFirewall}),
		bypassIPSet: make(map[netip.Addr]bool),
	}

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
	s.tcpEchoAddr = simutil.StartTCPEcho(t, "tcp", "127.0.0.1:0", "")

	// Create Exit node(s).
	newExit := func(name string, withAlt bool) *simutil.ExitNode {
		return simutil.NewExitNode(t, ctx, wan, simutil.ExitNodeConfig{
			Name:               name,
			ClientFP:           s.clientFP,
			EchoTargetIP:       echoTargetIP,
			TCPEchoAddr:        s.tcpEchoAddr,
			UDPIdleTimeout:     5 * time.Second,
			NAT:                opts.exitNAT,
			EnableIPv6:         opts.enableIPv6,
			V6StatefulFirewall: opts.v6StatefulFirewall,
			WithAltDirectIP:    withAlt,
			LAN:                opts.lanExit,
		})
	}
	s.exitA = newExit("exit-a", opts.withAltDirectIP)
	s.exits["exit-a"] = s.exitA
	if opts.withSecondExit {
		s.exitB = newExit("exit-b", false)
		s.exits["exit-b"] = s.exitB
	}

	// Create AMP / peer-relay nodes.
	s.amp1 = simutil.NewAMPNode(t, ctx, wan, "amp-1")
	s.amp2 = simutil.NewAMPNode(t, ctx, wan, "amp-2")
	s.amps = []*simutil.AMPNode{s.amp1, s.amp2}
	s.signals = simutil.NewExitSignalFabric(s.exits, s.amps, 0x1000)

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
		ListenUDP: func(_, _ string) (net.PacketConn, error) {
			return s.clients.NewEndpoint("client"), nil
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
			mcfg.EnablePortHop = !opts.disablePortHop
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
		s.clients.CloseAll()
	})

	return s
}

func (s *exitSim) SetDirectImpairment(node *simutil.ExitNode, imp natlab.Impairment) {
	s.clients.SetPairImpairment(node.EP, imp)
}

func (s *exitSim) DegradeExistingClientFlows(node *simutil.ExitNode, imp natlab.Impairment) {
	s.clients.DegradeExistingFlows(node.EP, imp)
}

func (s *exitSim) SetAMPImpairment(amp *simutil.AMPNode, imp natlab.Impairment) {
	s.clients.SetPairImpairment(amp.EP, imp)
}

func (s *exitSim) SetDirectDownlinkImpairment(node *simutil.ExitNode, imp natlab.Impairment) {
	s.clients.SetDownlinkImpairment(node.EP, imp)
}

func (s *exitSim) SetAMPDownlinkImpairment(amp *simutil.AMPNode, imp natlab.Impairment) {
	s.clients.SetDownlinkImpairment(amp.EP, imp)
}

func (s *exitSim) SetDirectUplinkImpairment(node *simutil.ExitNode, imp natlab.Impairment) {
	s.clients.SetUplinkImpairment(node.EP, imp)
}

func (s *exitSim) SetAMPUplinkImpairment(amp *simutil.AMPNode, imp natlab.Impairment) {
	s.clients.SetUplinkImpairment(amp.EP, imp)
}

func (s *exitSim) BlackholeAMP(amp *simutil.AMPNode, on bool) {
	amp.EP.Blackhole(on)
}

func (s *exitSim) RebindClientSockets()                { s.clients.RebindSockets() }
func (s *exitSim) SwitchClientNAT(kind natlab.NATKind) { s.clients.SwitchNAT(kind) }
func (s *exitSim) SwitchExitNAT(node *simutil.ExitNode, k natlab.NATKind) {
	s.clients.SwitchPeerNAT(node.EP, k)
}
func (s *exitSim) BlackholeClientIPv4(on bool)                        { s.clients.BlackholeIPv4(on) }
func (s *exitSim) BlackholeClientIPv6(on bool)                        { s.clients.BlackholeIPv6(on) }
func (s *exitSim) SetClientIPv6(enabled bool)                         { s.clients.SetIPv6(enabled) }
func (s *exitSim) EnableClientNAT64(p netip.Prefix, k natlab.NATKind) { s.clients.EnableNAT64(p, k) }
func (s *exitSim) DisableClientNAT64()                                { s.clients.DisableNAT64() }
func (s *exitSim) ReclaimClientUDPSockets()                           { s.clients.ReclaimSockets() }
func (s *exitSim) RebindClientIPv6()                                  { s.clients.RebindIPv6() }
func (s *exitSim) clientStatsTo(dst netip.AddrPort) natlab.FlowStats  { return s.clients.StatsTo(dst) }
func (s *exitSim) getRelayCalls() []simutil.RelayCallRecord           { return s.signals.RelayCalls() }

// waitClientQuietTo waits until no client-originated datagrams have been
// delivered to dst for quiet, draining in-flight teardown frames from retiring
// sessions before resetting WAN stats.
func (s *exitSim) waitClientQuietTo(dst netip.AddrPort, quiet time.Duration) {
	s.t.Helper()
	lastPkts := s.clientStatsTo(dst).DeliveredPackets
	quietSince := time.Now()
	simutil.WaitUntil(s.t, 3*time.Second, "retiring client traffic to drain", func() bool {
		cur := s.clientStatsTo(dst).DeliveredPackets
		if cur != lastPkts {
			lastPkts = cur
			quietSince = time.Now()
			return false
		}
		return time.Since(quietSince) >= quiet
	})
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
// and verifies the echoed reply, retrying lost datagrams within the deadline.
func (s *exitSim) echoUDP(ctx context.Context, msg string) error {
	u, err := s.client.OpenUDP(ctx)
	if err != nil {
		return err
	}
	defer u.Close()
	target := exit.TargetAddr{ATYP: exit.AtypIPv4, IP: echoTargetIP, Port: echoTargetPort}
	dl := time.Now().Add(5 * time.Second)
	if ctxDL, ok := ctx.Deadline(); ok && ctxDL.Before(dl) {
		dl = ctxDL
	}
	const attemptTimeout = 500 * time.Millisecond
	for {
		now := time.Now()
		if !now.Before(dl) {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return context.DeadlineExceeded
		}
		if err := u.SendTarget(target, []byte(msg)); err != nil {
			return err
		}
		attemptDL := now.Add(attemptTimeout)
		if dl.Before(attemptDL) {
			attemptDL = dl
		}
		rctx, rcancel := context.WithDeadline(ctx, attemptDL)
		_, got, err := u.Receive(rctx)
		rcancel()
		if err == nil {
			if !bytes.Equal(got, []byte(msg)) {
				return fmt.Errorf("udp echo mismatch: got %q want %q", got, msg)
			}
			return nil
		}
		if ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) && time.Now().Before(dl) {
			continue
		}
		return err
	}
}

func (s *exitSim) startTrafficPumper(ctx context.Context) func() {
	return simutil.StartExitTrafficPumper(ctx, s.client, echoTargetIP, echoTargetPort)
}
