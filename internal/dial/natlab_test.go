package dial

// Integration tests that drive the real dial/STUN/QUIC/resume code paths over
// the in-process natlab virtual WAN (internal/natlab), rather than a loopback
// socket with a shimmed punch. They exercise real dual-STUN classification,
// real Cone↔Cone UDP hole punching (the node's own spray opens its pinhole), and
// the resume engine over an impaired (latency + loss) link.

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/natlab"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
	"tunn.sh/internal/stun"
)

// natAddr renders a virtual AddrPort as the *net.UDPAddr production code
// exchanges.
func natAddr(ap netip.AddrPort) *net.UDPAddr { return net.UDPAddrFromAddrPort(ap) }

// candOf builds a punch candidate for a virtual endpoint address.
func candOf(kind string, ap netip.AddrPort) proto.Candidate {
	return proto.Candidate{Type: kind, Host: ap.Addr().String(), Port: int(ap.Port())}
}

// natStunServers registers two public STUN responders on w and returns their
// host:port strings, as TUNN_STUN / config would carry them.
func natStunServers(w *natlab.WAN) (primary, secondary string) {
	a := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	b := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
	return a.String(), b.String()
}

// relayDuplex is a net.Pipe-backed duplex, so a fake relay winner can carry the
// caller's bytes when no direct path is available.
type relayDuplex struct{ net.Conn }

func (relayDuplex) CloseWrite() error { return nil }

// TestWANPunchThroughConeNATs punches a real UDP hole through two separate
// Port-Restricted Cone NATs on the virtual WAN: the caller's QUIC spray opens
// its pinhole toward the node and the node's own spray opens its pinhole toward
// the caller, so a direct-wan QUIC session completes with no shimmed punch.
func TestWANPunchThroughConeNATs(t *testing.T) {
	t.Parallel()
	w := natlab.New(11)
	primary, secondary := natStunServers(w)

	key := testHostKey(t)
	callerEP := w.Add("caller", natlab.Cone)
	nodeEP := w.Add("node", natlab.Cone)
	defer callerEP.Close()
	defer nodeEP.Close()

	// The node sprays at the caller's advertised WAN mapping (what real punch
	// signalling would hand it), opening the node's NAT pinhole.
	callerCand := natAddr(callerEP.PublicAddr())
	_ = startSim(t, key, "", nodeEP, []*net.UDPAddr{callerCand}, echoBackend)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
		CacheDir:    t.TempDir(),
		StunPrimary: primary, StunSecondary: secondary,
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		Stdin: strings.NewReader("wan\n"), Stdout: &out, Log: io.Discard,
		newSocket: func() (net.PacketConn, error) { return callerEP, nil },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				wan:     true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []proto.Candidate{candOf("srflx", nodeEP.PublicAddr())},
			}, nil
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "wan\n" {
		t.Fatalf("WAN echo = %q, want %q", out.String(), "wan\n")
	}
}

// TestGatherStunConeVsSymmetric drives runner.gatherStun — the decision that
// gates the WAN punch — against a Cone and a Symmetric NAT on the virtual WAN.
// A cone yields a usable srflx; a symmetric NAT yields no srflx and drops the
// punch (the caller then escalates to the relay).
func TestGatherStunConeVsSymmetric(t *testing.T) {
	t.Parallel()
	w := natlab.New(3)
	primary, secondary := natStunServers(w)

	cone := w.Add("cone", natlab.Cone)
	sym := w.Add("sym", natlab.Symmetric)
	defer cone.Close()
	defer sym.Close()

	coneRunner := stunRunnerOn(t, cone, primary, secondary)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srflx, isSym := coneRunner.gatherStun(ctx)
	if isSym {
		t.Fatal("cone NAT classified symmetric")
	}
	if srflx == nil || srflx.Type != "srflx" {
		t.Fatalf("cone NAT srflx = %+v, want a candidate", srflx)
	}

	symRunner := stunRunnerOn(t, sym, primary, secondary)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	srflx2, isSym2 := symRunner.gatherStun(ctx2)
	if !isSym2 {
		t.Fatal("symmetric NAT not classified symmetric; the WAN punch would not be skipped")
	}
	if srflx2 != nil {
		t.Fatalf("symmetric NAT advertised a srflx %+v; the punch must be skipped", srflx2)
	}
}

// TestSymmetricNATFallsBackToRelay proves the outcome of the symmetric verdict:
// with WAN punching disabled (the peer carries no reachable WAN path) the race
// still completes over the relay fallback.
func TestSymmetricNATFallsBackToRelay(t *testing.T) {
	t.Parallel()
	w := natlab.New(4)
	callerEP := w.Add("caller", natlab.Symmetric)
	defer callerEP.Close()

	key := testHostKey(t)
	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
		CacheDir: t.TempDir(), StunPrimary: "off",
		HeadStart: 50 * time.Millisecond,
		Stdin:     strings.NewReader("relay\n"), Stdout: &out, Log: io.Discard,
		newSocket: func() (net.PacketConn, error) { return callerEP, nil },
		learnPeer: func(context.Context) (peer, error) {
			// The symmetric classification leaves wan=false: no WAN punch.
			return peer{
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []proto.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
			}, nil
		},
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			c, srv := net.Pipe()
			go func() {
				// Echo one write and close, so the caller's read side EOFs
				// (net.Pipe has no half-close).
				buf := make([]byte, 4096)
				n, err := srv.Read(buf)
				if n > 0 {
					_, _ = srv.Write(buf[:n])
				}
				_ = err
				_ = srv.Close()
			}()
			ch <- &winner{kind: "relay", rw: relayDuplex{c}}
		},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "relay\n" {
		t.Fatalf("relay echo = %q, want %q", out.String(), "relay\n")
	}
}

// TestResumeOverImpairedWAN runs the resume engine over a virtual link with a
// 50ms RTT and 2% seeded packet loss, then severs the live transport (as a NAT
// outage would) and proves the SAME session reattaches over the impaired WAN
// with no dropped bytes.
func TestResumeOverImpairedWAN(t *testing.T) {
	t.Parallel()
	w := natlab.New(5)
	key := testHostKey(t)

	imp := natlab.Impairment{Latency: 25 * time.Millisecond, LossRate: 0.02}
	nodeEP := w.Add("node", natlab.Public)
	defer nodeEP.Close()
	nodeEP.SetImpairment(imp)

	var (
		epMu        sync.Mutex
		epSeq       int
		curCallerEP *natlab.Endpoint
	)
	newCallerSocket := func() (net.PacketConn, error) {
		epMu.Lock()
		epSeq++
		name := fmt.Sprintf("caller-%d", epSeq)
		epMu.Unlock()
		ep := w.Add(name, natlab.Cone)
		ep.SetImpairment(imp)
		t.Cleanup(func() { _ = ep.Close() })
		epMu.Lock()
		curCallerEP = ep
		epMu.Unlock()
		return ep, nil
	}

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	var mu sync.Mutex
	var conns []net.Conn
	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) {
		mu.Lock()
		conns = append(conns, c)
		mu.Unlock()
		_ = mgr.Serve(c)
	})

	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart: 3 * time.Second,
			newSocket: newCallerSocket,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []proto.Candidate{candOf("host", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		})
	}()

	if _, err := pw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("first\n"), 10*time.Second) {
		t.Fatalf("no first echo over the impaired WAN; got %q", out.String())
	}

	// Sever the live transport; resume must reattach over the same impaired WAN.
	mu.Lock()
	var first net.Conn
	if len(conns) > 0 {
		first = conns[0]
	}
	mu.Unlock()
	if first == nil {
		t.Fatal("no transport was recorded")
	}
	_ = first.Close()

	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := pw.Write([]byte("second\n")); err != nil {
			t.Fatal(err)
		}
		if out.waitFor(len("first\nsecond\n"), 1500*time.Millisecond) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no post-reconnect echo over the impaired WAN; got %q", out.String())
		}
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1 (reattach, not a fresh session)", n)
	}

	// Roam the caller's NAT mid-session (a fresh external address, all pinholes
	// dropped). The session must survive: either QUIC migrates or resume
	// reattaches over the new mapping — either way the echo keeps flowing.
	epMu.Lock()
	activeEP := curCallerEP
	epMu.Unlock()
	if activeEP == nil {
		t.Fatal("no active caller endpoint recorded")
	}
	activeEP.Rebind()
	select {
	case err := <-done:
		t.Fatalf("Run exited after a mid-session NAT rebind: %v (got %q)", err, out.String())
	default:
	}
	// The node holds the OLD mapping; refresh the caller's advertised candidate
	// the way re-punch signalling would, and keep writing until the echo lands.
	deadline = time.Now().Add(15 * time.Second)
	for {
		if _, err := pw.Write([]byte("third\n")); err != nil {
			t.Fatal(err)
		}
		if out.waitFor(len("first\nsecond\nthird\n"), 1500*time.Millisecond) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no echo after a mid-session NAT rebind; got %q", out.String())
		}
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("after rebind the node holds %d sessions, want 1", n)
	}
	cancel()
	<-done
}

// pipeDuplex adapts a net.Pipe conn to the duplex interface (no half-close).
type pipeDuplex struct{ net.Conn }

func (pipeDuplex) CloseWrite() error { return nil }

// TestUpgradeToDirectOverWAN proves the background path upgrade over the virtual
// WAN: the session first lands on the relay (a resume-capable leg), then the
// upgrade probe races the node's direct candidate — a real QUIC handshake over
// natlab — wins, and swaps the live session onto it without dropping bytes.
func TestUpgradeToDirectOverWAN(t *testing.T) {
	t.Setenv("TUNN_PEER_RELAY", "0")
	w := natlab.New(9)
	key := testHostKey(t)

	callerEP := w.Add("caller", natlab.Cone)
	nodeEP := w.Add("node", natlab.Public)
	defer callerEP.Close()
	defer nodeEP.Close()

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	// Start with the node's WAN link down, so the initial race can only land on
	// the relay (the direct probe cannot reach the node). It comes back up for
	// the upgrade probe below.
	nodeEP.Blackhole(true)

	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

	var mu sync.Mutex
	var kinds []string
	upgradedCh := make(chan struct{}, 1)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:     500 * time.Millisecond,
			UpgradeDelay:  150 * time.Millisecond,
			UpgradeWindow: 3 * time.Second,
			OnRoute: func(rt Route) {
				mu.Lock()
				kinds = append(kinds, rt.Kind)
				mu.Unlock()
				if rt.Kind == "direct" || rt.Kind == "direct-wan" {
					select {
					case upgradedCh <- struct{}{}:
					default:
					}
				}
			},
			newSocket: func() (net.PacketConn, error) { return callerEP, nil },
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []proto.Candidate{candOf("host", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				c, srv := net.Pipe()
				go func() { _ = mgr.Serve(softClose{srv}) }()
				ch <- &winner{kind: "relay", rw: pipeDuplex{c}}
			},
		})
	}()

	if _, err := pw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("first\n"), 10*time.Second) {
		t.Fatalf("no echo on the initial relay path; got %q (routes: %v)", out.String(), kinds)
	}
	mu.Lock()
	firstKind := ""
	if len(kinds) > 0 {
		firstKind = kinds[0]
	}
	mu.Unlock()
	if firstKind != "relay" {
		t.Fatalf("initial path = %q, want the relay (so the upgrade has something to swap)", firstKind)
	}

	// Bring the node's WAN link up; the background upgrade must find the direct
	// path and swap onto it.
	nodeEP.Blackhole(false)
	select {
	case <-upgradedCh:
	case <-time.After(10 * time.Second):
		mu.Lock()
		seen := append([]string(nil), kinds...)
		mu.Unlock()
		t.Fatalf("no background upgrade to a direct path; routes seen: %v", seen)
	}

	if _, err := pw.Write([]byte("second\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("first\nsecond\n"), 10*time.Second) {
		t.Fatalf("no echo after the upgrade; got %q", out.String())
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1 (the upgrade must swap, not re-dial)", n)
	}
	cancel()
	<-done
}

// ── dual-stack IPv6 (5G symmetric IPv4 + global IPv6) ───────────────────────

// TestDualStackIPv6PingClassifiesAsWAN simulates a 5G dual-stack caller behind
// IPv4 symmetric NAT with global IPv6 reaching a dual-stack node (also IPv4
// symmetric NAT, advertising an unreachable private IPv4 host candidate plus a
// global IPv6 host candidate). Public IPv6 must NOT be probed or reported as
// direct-lan; it must succeed under direct-wan even when both ends have IPv4
// symmetric NAT.
func TestDualStackIPv6PingClassifiesAsWAN(t *testing.T) {
	t.Parallel()
	w := natlab.New(42)
	primary, secondary := natStunServers(w)

	key := testHostKey(t)
	sshPub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	callerEP := w.Add("caller-5g", natlab.Symmetric)
	callerEP.EnableIPv6(false)
	defer callerEP.Close()

	nodeEP := w.Add("node-dualstack", natlab.Symmetric)
	nodeV6 := nodeEP.EnableIPv6(false)
	defer nodeEP.Close()

	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) {
		_ = diag.Serve(c)
	})

	cands := []proto.Candidate{
		candOf("host", nodeEP.PrivateAddr()),
		candOf("host", nodeV6),
	}
	tr := &fakePingTransport{
		hostKey: hostKeyLine,
		resolve: proto.ResolveInfo{
			NAT:        stun.NATSymmetric,
			Region:     "test",
			Streams:    []string{proto.StreamDiag},
			HostKey:    hostKeyLine,
			Candidates: cands,
		},
		punchCands: cands,
		diagErr:    fmt.Errorf("no relay in test"),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := Ping(ctx, PingConfig{
		Relay:           "relay",
		Target:          "gpu",
		Count:           2,
		CacheDir:        t.TempDir(),
		TicketCachePath: t.TempDir() + "/ticket.json",
		StunPrimary:     primary,
		StunSecondary:   secondary,
		Log:             io.Discard,
		Transport:       tr,
		newSocket:       func() (net.PacketConn, error) { return callerEP, nil },
	})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}

	byRoute := map[string]RouteResult{}
	for _, rt := range res.Routes {
		byRoute[rt.Route] = rt
	}
	lan := byRoute[RouteLAN]
	if lan.Status == StatusOK {
		t.Fatalf("direct-lan unexpectedly succeeded (%+v); global IPv6 must not be classified as LAN", lan)
	}
	wan := byRoute[RouteWAN]
	if wan.Status != StatusOK {
		t.Fatalf("direct-wan status = %q (detail=%q), want ok via global IPv6 %s", wan.Status, wan.Detail, nodeV6)
	}
	if wan.Detail != nodeV6.String() {
		t.Fatalf("direct-wan detail = %q, want %q", wan.Detail, nodeV6.String())
	}
}

// TestDualStackIPv6DialRunWANKindAndRTT simulates a 5G dual-stack caller behind
// IPv4 symmetric NAT reaching a dual-stack node over a global IPv6 host
// candidate with ~200ms RTT (100ms one-way each side). Run must report route
// kind "direct-wan" (not "direct") and succeed without hitting short LAN
// timeouts.
func TestDualStackIPv6DialRunWANKindAndRTT(t *testing.T) {
	t.Parallel()
	w := natlab.New(43)
	primary, secondary := natStunServers(w)

	key := testHostKey(t)
	callerEP := w.Add("caller-5g", natlab.Symmetric)
	callerEP.EnableIPv6(false)
	callerEP.SetImpairment(natlab.Impairment{Latency: 100 * time.Millisecond})
	defer callerEP.Close()

	nodeEP := w.Add("node-dualstack", natlab.Symmetric)
	nodeV6 := nodeEP.EnableIPv6(false)
	nodeEP.SetImpairment(natlab.Impairment{Latency: 100 * time.Millisecond})
	defer nodeEP.Close()

	_ = startSim(t, key, "", nodeEP, nil, echoBackend)

	var (
		mu         sync.Mutex
		routeKinds []string
		out        strings.Builder
	)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
		CacheDir:    t.TempDir(),
		StunPrimary: primary, StunSecondary: secondary,
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		Stdin: strings.NewReader("v6wan\n"), Stdout: &out, Log: io.Discard,
		OnRoute: func(rt Route) {
			mu.Lock()
			routeKinds = append(routeKinds, rt.Kind)
			mu.Unlock()
		},
		newSocket: func() (net.PacketConn, error) { return callerEP, nil },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				wan:     false, // IPv4 symmetric NAT disables IPv4 srflx punching
				hostPub: key.Public().(ed25519.PublicKey),
				cands: []proto.Candidate{
					candOf("host", nodeEP.PrivateAddr()),
					candOf("host", nodeV6),
				},
			}, nil
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "v6wan\n" {
		t.Fatalf("echo = %q, want %q", out.String(), "v6wan\n")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(routeKinds) == 0 || routeKinds[0] != "direct-wan" {
		t.Fatalf("route kinds = %v, want first kind %q (not \"direct\")", routeKinds, "direct-wan")
	}
}

// TestDualStackIPv6STUNAndBidirectionalFirewallPunch proves dual-stack IPv6
// STUN discovery and bidirectional IPv6 punch spray across two strict IPv6
// stateful firewalls: both caller and node sit behind IPv4 symmetric NAT AND
// drop unsolicited inbound IPv6 datagrams. The caller discovers its IPv6 srflx
// via gatherStunDual, includes it in callerCandidates, and both ends punch
// through their IPv6 stateful firewalls to complete a direct-wan QUIC session.
func TestDualStackIPv6STUNAndBidirectionalFirewallPunch(t *testing.T) {
	t.Parallel()
	w := natlab.New(44)
	v4Stun := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	v6Stun := w.STUN(netip.MustParseAddr("2001:db8:ffff::1"))

	key := testHostKey(t)
	callerEP := w.Add("caller-fw6", natlab.Symmetric)
	callerV6 := callerEP.EnableIPv6(true) // strict IPv6 stateful firewall
	defer callerEP.Close()

	nodeEP := w.Add("node-fw6", natlab.Symmetric)
	nodeV6 := nodeEP.EnableIPv6(true) // strict IPv6 stateful firewall
	defer nodeEP.Close()

	// Verify gatherStunDual discovers the caller's IPv6 srflx and includes it
	// in callerCandidates (for PunchReq).
	probeEP := w.Add("caller-probe", natlab.Symmetric)
	probeV6 := probeEP.EnableIPv6(true)
	defer probeEP.Close()
	r := stunRunnerOn(t, probeEP, v4Stun.String(), v6Stun.String())
	r.cfg.hasPublicV6 = func() bool { return true }
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, srflx6, _ := r.gatherStunDual(ctx)
	if srflx6 == nil || srflx6.Type != "srflx" || srflx6.Host != probeV6.Addr().String() || srflx6.Port != int(probeV6.Port()) {
		t.Fatalf("gatherStunDual srflx6 = %+v, want srflx %s", srflx6, probeV6)
	}
	foundV6 := false
	for _, c := range r.callerCandidates(nil, srflx6) {
		if c == *srflx6 {
			foundV6 = true
			break
		}
	}
	if !foundV6 {
		t.Fatalf("callerCandidates did not include srflx6 %+v", srflx6)
	}

	// Bidirectional IPv6 firewall punch: node sprays at caller's IPv6 srflx
	// (learned from PunchReq.Candidates), while caller sprays + dials node's
	// IPv6 srflx. Neither side admits unsolicited IPv6, so both must open
	// pinholes for the QUIC handshake to succeed.
	_ = startSim(t, key, "", nodeEP, []*net.UDPAddr{natAddr(callerV6)}, echoBackend)

	var (
		mu         sync.Mutex
		routeKinds []string
		out        strings.Builder
	)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	err := Run(ctx2, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
		CacheDir:    t.TempDir(),
		StunPrimary: v4Stun.String(), StunSecondary: v6Stun.String(),
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		Stdin: strings.NewReader("fw6\n"), Stdout: &out, Log: io.Discard,
		hasPublicV6: func() bool { return true },
		OnRoute: func(rt Route) {
			mu.Lock()
			routeKinds = append(routeKinds, rt.Kind)
			mu.Unlock()
		},
		newSocket: func() (net.PacketConn, error) { return callerEP, nil },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				wan:     false,
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []proto.Candidate{candOf("srflx", nodeV6)},
			}, nil
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	})
	if err != nil {
		t.Fatalf("Run over dual IPv6 stateful firewalls: %v", err)
	}
	if out.String() != "fw6\n" {
		t.Fatalf("echo = %q, want %q", out.String(), "fw6\n")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(routeKinds) == 0 || routeKinds[0] != "direct-wan" {
		t.Fatalf("route kinds = %v, want first kind %q", routeKinds, "direct-wan")
	}
}

// TestRelayFirstIPv6Carryover verifies that in relayFirstRace, when the relay
// wins first while a slower global IPv6 wanDirect probe is still in flight
// (e.g. IPv4 symmetric NAT on both ends with ~240ms IPv6 RTT), directTrack
// keeps running under directCtx, delivers the IPv6 winner on carry, and
// seamlessly swaps the live resumed session onto "direct-wan" without waiting
// for the background upgrade loop.
func TestRelayFirstIPv6Carryover(t *testing.T) {
	t.Setenv("TUNN_PEER_RELAY", "0")
	w := natlab.New(45)
	key := testHostKey(t)

	// 15ms one-way latency (30ms RTT): slow enough that the instant net.Pipe
	// relay wins the initial race, yet under DirectRTTMargin (50ms) so
	// acceptUpgrade admits the carryover swap onto direct-wan.
	imp := natlab.Impairment{Latency: 15 * time.Millisecond}
	callerEP := w.Add("caller-5g", natlab.Symmetric)
	callerEP.EnableIPv6(false)
	callerEP.SetImpairment(imp)
	defer callerEP.Close()

	nodeEP := w.Add("node-v6", natlab.Symmetric)
	nodeV6 := nodeEP.EnableIPv6(false)
	nodeEP.SetImpairment(imp)
	defer nodeEP.Close()

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

	var (
		mu         sync.Mutex
		routeKinds []string
	)
	carriedCh := make(chan struct{}, 1)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:          50 * time.Millisecond,
			CarryoverTimeout:   3 * time.Second,
			CarryoverSwapDelay: -1, // swap immediately once Ready + carry settles
			UpgradeDelay:       30 * time.Second,
			OnRoute: func(rt Route) {
				mu.Lock()
				routeKinds = append(routeKinds, rt.Kind)
				mu.Unlock()
				if rt.Kind == "direct-wan" {
					select {
					case carriedCh <- struct{}{}:
					default:
					}
				}
			},
			newSocket: func() (net.PacketConn, error) { return callerEP, nil },
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					wan:     false, // IPv4 symmetric NAT disables IPv4 srflx punching
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands: []proto.Candidate{
						candOf("host", nodeEP.PrivateAddr()),
						candOf("host", nodeV6),
					},
				}, nil
			},
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				c, srv := net.Pipe()
				go func() { _ = mgr.Serve(softClose{srv}) }()
				ch <- &winner{kind: "relay", rw: pipeDuplex{c}}
			},
		})
	}()

	if _, err := pw.Write([]byte("before\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before\n"), 5*time.Second) {
		t.Fatalf("no echo on initial relay leg; got %q", out.String())
	}

	select {
	case <-carriedCh:
	case <-time.After(10 * time.Second):
		mu.Lock()
		seen := append([]string(nil), routeKinds...)
		mu.Unlock()
		t.Fatalf("IPv6 wanDirect carryover did not swap onto direct-wan; routes seen: %v", seen)
	}

	mu.Lock()
	firstKind := ""
	if len(routeKinds) > 0 {
		firstKind = routeKinds[0]
	}
	mu.Unlock()
	if firstKind != "relay" {
		t.Fatalf("initial route = %q, want %q before carryover swap", firstKind, "relay")
	}

	if _, err := pw.Write([]byte("after\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before\nafter\n"), 5*time.Second) {
		t.Fatalf("no echo after IPv6 carryover swap; got %q", out.String())
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1 (carryover swap, not fresh session)", n)
	}
	cancel()
	<-done
}

// TestNatlabNATPortDriftAndHighLoss proves that a live direct QUIC resume
// session survives repeated mid-session NAT mapping drifts (callerEP.Rebind)
// and sustained 20% bidirectional UDP packet loss + jitter without dropping
// bytes or rebuilding the session.
func TestNatlabNATPortDriftAndHighLoss(t *testing.T) {
	t.Parallel()
	w := natlab.New(41)
	key := testHostKey(t)

	callerEP := w.Add("caller", natlab.Cone)
	nodeEP := w.Add("node", natlab.Public)
	defer callerEP.Close()
	defer nodeEP.Close()

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			HeadStart: 200 * time.Millisecond,
			Stdin:     pr, Stdout: out, Log: io.Discard,
			newSocket: func() (net.PacketConn, error) { return callerEP, nil },
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []proto.Candidate{candOf("host", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		})
	}()

	var want strings.Builder
	sendAndWait := func(msg string) {
		t.Helper()
		if _, err := pw.Write([]byte(msg)); err != nil {
			t.Fatalf("write %q: %v", msg, err)
		}
		want.WriteString(msg)
		if !out.waitFor(want.Len(), 15*time.Second) {
			t.Fatalf("timed out waiting for %q; got %q", want.String(), out.String())
		}
	}

	sendAndWait("baseline\n")

	// Phase A: Two mid-session NAT mapping drifts without closing the client socket.
	for i := 1; i <= 2; i++ {
		callerEP.Rebind()
		sendAndWait(fmt.Sprintf("nat-drift-%d\n", i))
	}

	// Phase B: Sustained 20% bidirectional UDP packet loss + latency/jitter.
	imp := natlab.Impairment{
		Latency:  25 * time.Millisecond,
		Jitter:   15 * time.Millisecond,
		LossRate: 0.20,
	}
	callerEP.SetImpairment(imp)
	nodeEP.SetImpairment(imp)

	var burst strings.Builder
	for i := range 20 {
		fmt.Fprintf(&burst, "loss-line-%02d\n", i)
	}
	sendAndWait(burst.String())

	if got := out.String(); got != want.String() {
		t.Fatalf("byte stream mismatch after NAT drift + 20%% loss: got %d bytes, want %d", len(got), want.Len())
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}
	cancel()
	<-done
}

// TestNatlabActiveMigrateMultiRoam proves that 3 consecutive interface roams on
// a direct QUIC session complete via 1-RTT active migration (binding a fresh
// UDP socket each time) without ever detaching the resume transport (zero
// OnLink(false) notifications) and without rebuilding the server session.
func TestNatlabActiveMigrateMultiRoam(t *testing.T) {
	t.Parallel()
	w := natlab.New(42)
	key := testHostKey(t)

	nodeEP := w.Add("node", natlab.Public)
	defer nodeEP.Close()

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

	var (
		epMu   sync.Mutex
		eps    []*natlab.Endpoint
		linkMu sync.Mutex
		downs  int
	)
	newEP := func() (net.PacketConn, error) {
		epMu.Lock()
		defer epMu.Unlock()
		ep := w.Add(fmt.Sprintf("caller-%d", len(eps)), natlab.Cone)
		eps = append(eps, ep)
		return ep, nil
	}
	t.Cleanup(func() {
		epMu.Lock()
		defer epMu.Unlock()
		for _, ep := range eps {
			_ = ep.Close()
		}
	})

	probeCh := make(chan struct{}, 4)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			HeadStart: 200 * time.Millisecond,
			Probe:     probeCh,
			OnLink: func(up bool) {
				if !up {
					linkMu.Lock()
					downs++
					linkMu.Unlock()
				}
			},
			Stdin:     pr, Stdout: out, Log: io.Discard,
			newSocket: newEP,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []proto.Candidate{candOf("host", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		})
	}()

	var want strings.Builder
	sendAndWait := func(msg string) {
		t.Helper()
		if _, err := pw.Write([]byte(msg)); err != nil {
			t.Fatalf("write %q: %v", msg, err)
		}
		want.WriteString(msg)
		if !out.waitFor(want.Len(), 15*time.Second) {
			t.Fatalf("timed out waiting for %q; got %q", want.String(), out.String())
		}
	}

	sendAndWait("pre-roam\n")

	for round := 1; round <= 3; round++ {
		epMu.Lock()
		prev := eps[len(eps)-1]
		beforeCount := len(eps)
		epMu.Unlock()

		prev.Blackhole(true)
		probeCh <- struct{}{}

		sendAndWait(fmt.Sprintf("roam-%d\n", round))

		epMu.Lock()
		afterCount := len(eps)
		epMu.Unlock()
		if afterCount <= beforeCount {
			t.Fatalf("roam #%d did not bind a new UDP socket (count stayed %d)", round, afterCount)
		}
	}

	linkMu.Lock()
	downCount := downs
	linkMu.Unlock()
	if downCount != 0 {
		t.Fatalf("observed %d OnLink(false) events during 3 active migrations, want 0", downCount)
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}
	cancel()
	<-done
}

// ── helpers ─────────────────────────────────────────────────────────────────

// stunRunnerOn wires a runner's STUN client onto a natlab endpoint, so
// gatherStun runs stun.DetectSymmetric over the virtual WAN.
func stunRunnerOn(t *testing.T, ep *natlab.Endpoint, primary, secondary string) *runner {
	t.Helper()
	closed := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{cfg: Config{StunPrimary: primary, StunSecondary: secondary}, pc: ep}
	r.tr = &quic.Transport{Conn: ep}
	r.stunCh = make(chan stun.Datagram, 32)
	r.stunPC = stun.NewChanConn(r.tr.WriteTo, r.tr.Conn.LocalAddr, r.stunCh, closed)
	go r.readNonQUIC(ctx, r.tr, r.stunCh)
	t.Cleanup(func() {
		cancel()
		close(closed)
		_ = r.tr.Close()
	})
	return r
}
