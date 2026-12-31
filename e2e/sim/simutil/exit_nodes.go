package simutil

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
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

	"tunn.sh/internal/exit"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/testing/natlab"
)

// ExitNode is a simulated exit node with a real listener.Listener and exit.Server
// backed by natlab.Endpoint(s).
type ExitNode struct {
	Name        string
	HostPriv    ed25519.PrivateKey
	HostPub     ed25519.PublicKey
	HostKeyLine string

	EP    *natlab.Endpoint
	Ln    *listener.Listener
	AltEP *natlab.Endpoint
	AltLn *listener.Listener

	Srv         *exit.Server
	TCPEchoAddr string
	TCPHits     atomic.Int64
	UDPHits     atomic.Int64
}

// DirectIPs returns all direct IP addresses advertised by n.
func (n *ExitNode) DirectIPs() []netip.Addr {
	ips := []netip.Addr{n.EP.PublicAddr().Addr().Unmap()}
	if v6 := n.EP.V6Addr(); v6.IsValid() {
		ips = append(ips, v6.Addr().Unmap())
	}
	if n.AltEP != nil {
		ips = append(ips, n.AltEP.PublicAddr().Addr().Unmap())
	}
	return ips
}

// HandlePunch delegates punch handling to n's listener(s) and returns its
// non-symmetric direct candidates (IPv4, IPv6, and optional AltEP).
func (n *ExitNode) HandlePunch(ctx context.Context, req link.PunchReq) link.PunchResp {
	resp := n.Ln.HandlePunch(ctx, req)
	var cands []link.Candidate
	if n.EP.Kind() != natlab.Symmetric {
		if n.EP.PublicAddr().Addr().IsPrivate() {
			cands = append(cands, HostCand(n.EP.PublicAddr()))
		} else {
			cands = append(cands, SrflxCand(n.EP.PublicAddr()))
		}
	}
	if v6 := n.EP.V6Addr(); v6.IsValid() {
		cands = append(cands, HostCand(v6))
	}
	if n.AltLn != nil && n.AltEP != nil {
		_ = n.AltLn.HandlePunch(ctx, req)
		if n.AltEP.Kind() != natlab.Symmetric {
			cands = append(cands, SrflxCand(n.AltEP.PublicAddr()))
		}
	}
	resp.Candidates = cands
	return resp
}

// ExitNodeConfig configures NewExitNode.
type ExitNodeConfig struct {
	Name               string
	ClientFP           string
	EchoTargetIP       netip.Addr
	TCPEchoAddr        string // optional shared TCP echo server; if empty, starts a dedicated one using EchoPrefix
	EchoPrefix         string // optional prefix prepended to echoed TCP/UDP payloads
	UDPIdleTimeout     time.Duration
	NAT                natlab.NATKind
	EnableIPv6         bool
	V6StatefulFirewall bool
	WithAltDirectIP    bool
	LAN                bool
}

// NewExitNode creates and starts a simulated exit node on wan.
func NewExitNode(t testing.TB, ctx context.Context, wan *natlab.WAN, cfg ExitNodeConfig) *ExitNode {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate exit key %s: %v", cfg.Name, err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh pubkey %s: %v", cfg.Name, err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	tcpAddr := cfg.TCPEchoAddr
	dialNetwork := "tcp"
	if tcpAddr == "" {
		tcpAddr = StartTCPEcho(t, "tcp4", "127.0.0.1:0", cfg.EchoPrefix)
		dialNetwork = "tcp4"
	}

	udpIdle := cfg.UDPIdleTimeout
	if udpIdle <= 0 {
		udpIdle = 5 * time.Second
	}

	node := &ExitNode{
		Name:        cfg.Name,
		HostPriv:    priv,
		HostPub:     pub,
		HostKeyLine: hostKeyLine,
		TCPEchoAddr: tcpAddr,
	}
	node.Srv = &exit.Server{
		DialTimeout:    3 * time.Second,
		UDPIdleTimeout: udpIdle,
		LookupIP: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{cfg.EchoTargetIP}, nil
		},
		DialTCP: func(dctx context.Context, _ netip.AddrPort) (net.Conn, error) {
			node.TCPHits.Add(1)
			var d net.Dialer
			return d.DialContext(dctx, dialNetwork, tcpAddr)
		},
		ListenUDP: func() (net.PacketConn, error) {
			node.UDPHits.Add(1)
			return NewEchoPacketConn(cfg.EchoPrefix), nil
		},
	}

	startLn := func(ep *natlab.Endpoint) *listener.Listener {
		ln, err := listener.New(listener.Config{
			HostKey:          priv,
			StunPrimary:      "off",
			DisableMDNS:      true,
			DisablePeerRelay: true,
			ListenUDP:        func(string, string) (net.PacketConn, error) { return ep, nil },
			OnExitStream: func(sctx context.Context, conn *quic.Conn, stream0 *quic.Stream, pathKind string, onAuthSuccess func()) {
				node.Srv.ServeConn(sctx, conn, stream0, exit.ServeOptions{
					HostPub: pub,
					AuthAndRegister: func(_ []byte, fp string, _ *quic.Conn, _ func()) bool {
						return fp == cfg.ClientFP
					},
					OnAuthSuccess: onAuthSuccess,
					PathKind:      pathKind,
				})
			},
			Log: io.Discard,
		})
		if err != nil {
			t.Fatalf("listener.New(%s): %v", ep.Name(), err)
		}
		go ln.Start(ctx)
		t.Cleanup(func() {
			_ = ln.Close()
			_ = ep.Close()
		})
		return ln
	}

	var ep *natlab.Endpoint
	if cfg.LAN {
		ep = wan.AddLAN(cfg.Name)
	} else {
		ep = wan.Add(cfg.Name, cfg.NAT)
	}
	ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	if cfg.EnableIPv6 {
		ep.EnableIPv6(cfg.V6StatefulFirewall)
	}
	node.EP = ep
	node.Ln = startLn(ep)

	if cfg.WithAltDirectIP {
		altEP := wan.Add(cfg.Name+"-alt", natlab.Public)
		altEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
		node.AltEP = altEP
		node.AltLn = startLn(altEP)
	}
	return node
}

// AMPNode is a simulated AMP / peer-relay node backed by a natlab.Public
// endpoint and real listener.Listener.
type AMPNode struct {
	Name    string
	EP      *natlab.Endpoint
	Ln      *listener.Listener
	Enabled atomic.Bool
}

// NewAMPNode creates and starts a simulated AMP relay node on wan.
func NewAMPNode(t testing.TB, ctx context.Context, wan *natlab.WAN, name string) *AMPNode {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate amp key %s: %v", name, err)
	}
	ep := wan.Add(name, natlab.Public)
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
		t.Fatalf("listener.New(%s): %v", name, err)
	}
	go ln.Start(ctx)
	t.Cleanup(func() {
		_ = ln.Close()
		_ = ep.Close()
	})
	node := &AMPNode{
		Name: name,
		EP:   ep,
		Ln:   ln,
	}
	node.Enabled.Store(true)
	return node
}

// RelayCallRecord logs one control-plane Relay() signaling call for assertions.
type RelayCallRecord struct {
	At      time.Time
	Target  string
	Exclude []string
	Offered []string
}

// ExitSignalFabric provides in-process punch and AMP relay signaling for exit
// and TUN simulators.
type ExitSignalFabric struct {
	exits   map[string]*ExitNode
	amps    []*AMPNode
	nextVNI atomic.Uint32

	mu         sync.Mutex
	relayCalls []RelayCallRecord
}

// NewExitSignalFabric creates an ExitSignalFabric over exits and amps.
func NewExitSignalFabric(exits map[string]*ExitNode, amps []*AMPNode, initialVNI uint32) *ExitSignalFabric {
	f := &ExitSignalFabric{
		exits: exits,
		amps:  amps,
	}
	f.nextVNI.Store(initialVNI)
	return f
}

// NewTransport builds a StubRelayTransport targeting target (e.g. "exit-a.tunn").
func (f *ExitSignalFabric) NewTransport(target string) link.RelayTransport {
	nodeName := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(target)), ".tunn")
	return &linktest.StubRelayTransport{
		StartPunchFn: func(ctx context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
					node := f.exits[nodeName]
					if node == nil {
						return link.PunchResp{OK: false, Error: "unknown target " + nodeName}, nil
					}
					return node.HandlePunch(ctx, req), nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			return nil, errors.New("central relay disabled for exit")
		},
		RelayFn: func(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
			return f.HandleRelaySignal(ctx, nodeName, req)
		},
	}
}

// HandleRelaySignal arms eligible AMP relays for nodeName and records the call.
func (f *ExitSignalFabric) HandleRelaySignal(ctx context.Context, nodeName string, req link.RelayReq) (link.RelayResp, error) {
	node := f.exits[nodeName]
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
	exitCands := []link.Candidate{SrflxCand(node.EP.PublicAddr())}
	for _, amp := range f.amps {
		if !amp.Enabled.Load() || excluded[strings.ToLower(amp.Name)] {
			continue
		}
		vni := f.nextVNI.Add(1)
		tokA := RandHex(16)
		tokB := RandHex(16)
		punchTok := RandHex(16)
		ampCands := []link.Candidate{SrflxCand(amp.EP.PublicAddr())}

		armResp, cleanup := amp.Ln.HandleRelay(ctx, link.RelayControl{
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
		tResp, _ := node.Ln.HandleRelay(ctx, link.RelayControl{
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
			Name:          amp.Name,
			VNI:           vni,
			Token:         tokA,
			PunchToken:    punchTok,
			TargetHostKey: node.HostKeyLine,
			Candidates:    ampCands,
			Amp:           true,
		})
		offered = append(offered, amp.Name)
	}

	f.mu.Lock()
	f.relayCalls = append(f.relayCalls, RelayCallRecord{
		At:      time.Now(),
		Target:  nodeName,
		Exclude: slices.Clone(req.Exclude),
		Offered: offered,
	})
	f.mu.Unlock()

	if len(offers) == 0 {
		return link.RelayResp{OK: false, Error: "no eligible amp relays"}, nil
	}
	return link.RelayResp{OK: true, Relays: offers}, nil
}

// RelayCalls returns a snapshot of all recorded Relay() signaling calls.
func (f *ExitSignalFabric) RelayCalls() []RelayCallRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]RelayCallRecord, len(f.relayCalls))
	copy(out, f.relayCalls)
	return out
}

// StartExitTrafficPumper drives steady lightweight UDP datagrams over an open
// exit.Client UDP session so QUIC's congestion/RTT/loss tracker observes real
// packet deltas during degradation tests.
func StartExitTrafficPumper(ctx context.Context, client *exit.Client, targetIP netip.Addr, targetPort uint16) func() {
	pctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		target := exit.TargetAddr{ATYP: exit.AtypIPv4, IP: targetIP, Port: targetPort}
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
				curRemote := client.RemoteIP()
				if u != nil && curRemote.IsValid() && uRemoteIP.IsValid() && curRemote != uRemoteIP {
					_ = u.Close()
					u = nil
				}
				if u == nil {
					remoteBefore := client.RemoteIP()
					dctx, dcancel := context.WithTimeout(pctx, 500*time.Millisecond)
					sess, err := client.OpenUDP(dctx)
					dcancel()
					if err != nil {
						continue
					}
					u = sess
					uRemoteIP = remoteBefore
					if !uRemoteIP.IsValid() {
						uRemoteIP = client.RemoteIP()
					}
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
