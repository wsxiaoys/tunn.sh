package dial

// Integration tests that drive the real dial/STUN/QUIC/resume code paths over
// the in-process natlab virtual WAN (internal/x/testing/natlab), rather than a loopback
// socket with a shimmed punch. They exercise real dual-STUN classification,
// real Cone↔Cone UDP hole punching (the node's own spray opens its pinhole), and
// the resume engine over an impaired (latency + loss) link.

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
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
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/testing/natlab"
)

// natAddr renders a virtual AddrPort as the *net.UDPAddr production code
// exchanges.
func natAddr(ap netip.AddrPort) *net.UDPAddr { return net.UDPAddrFromAddrPort(ap) }

// candOf builds a punch candidate for a virtual endpoint address.
func candOf(kind string, ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: kind, Host: ap.Addr().String(), Port: int(ap.Port())}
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
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: primary, StunSecondary: secondary,
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		Log:       io.Discard,
		newSocket: func() (net.PacketConn, error) { return callerEP, nil },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				wan:     true,
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []link.Candidate{candOf("srflx", nodeEP.PublicAddr())},
			}, nil
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	}, strings.NewReader("wan\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "wan\n" {
		t.Fatalf("WAN echo = %q, want %q", out.String(), "wan\n")
	}
}

// TestGatherStunConeVsSymmetric drives runner.gatherStun — the decision that
// gates the WAN punch — against a Cone and a Symmetric NAT on the virtual WAN.
// A cone yields a single usable srflx; a symmetric NAT classifies symmetric
// and exposes both dual-STUN mappings ("srflx" + "srflx-alt") via
// callerCandidates so a cone node can predict the port stride.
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
	for _, c := range coneRunner.callerCandidates(srflx, nil) {
		if c.Type == link.CandidateSRFLXAlt {
			t.Fatalf("cone NAT unexpectedly advertised %+v", c)
		}
	}

	symRunner := stunRunnerOn(t, sym, primary, secondary)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	srflx2, isSym2 := symRunner.gatherStun(ctx2)
	if !isSym2 {
		t.Fatal("symmetric NAT not classified symmetric")
	}
	if srflx2 == nil || srflx2.Type != "srflx" {
		t.Fatalf("symmetric NAT primary srflx = %+v, want a candidate for port-stride prediction", srflx2)
	}
	var sawAlt bool
	for _, c := range symRunner.callerCandidates(srflx2, nil) {
		if c.Type == link.CandidateSRFLXAlt && c.Host == srflx2.Host && c.Port != srflx2.Port {
			sawAlt = true
		}
	}
	if !sawAlt {
		t.Fatalf("symmetric NAT callerCandidates = %+v, want %q companion on host %s with port != %d",
			symRunner.callerCandidates(srflx2, nil), link.CandidateSRFLXAlt, srflx2.Host, srflx2.Port)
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
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: "off",
		HeadStart:   50 * time.Millisecond,
		Log:         io.Discard,
		newSocket:   func() (net.PacketConn, error) { return callerEP, nil },
		learnPeer: func(context.Context) (peer, error) {
			// The symmetric classification leaves wan=false: no WAN punch.
			return peer{
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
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
	}, strings.NewReader("relay\n"), &out)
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
		done <- runDialSplice(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			StunPrimary: "off",
			Log:         io.Discard,
			HeadStart:   3 * time.Second,
			newSocket:   newCallerSocket,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []link.Candidate{candOf("host", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		}, pr, out)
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

// TestUpgradeToDirectOverWAN proves the background path upgrade over the virtual
// WAN: the session first lands on the relay (a resume-capable leg), then the
// upgrade probe races the node's direct candidate — a real QUIC handshake over
// natlab — wins, and swaps the live session onto it without dropping bytes.
func TestUpgradeToDirectOverWAN(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(9)
		key := testHostKey(t)

		nodeEP := w.Add("node", natlab.Public)
		defer nodeEP.Close()
		nodeEP.SetImpairment(degradeCleanImpairment)

		var sockSeq atomic.Int32
		var epMu sync.Mutex
		var callerEPs []*natlab.Endpoint
		defer func() {
			epMu.Lock()
			eps := append([]*natlab.Endpoint(nil), callerEPs...)
			epMu.Unlock()
			for _, ep := range eps {
				_ = ep.Close()
			}
		}()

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
		defer pw.Close()
		out := &bufWriter{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- runDialSplice(ctx, Config{
				Relay: "relay", Target: "gpu.tunn", Port: "22",
				StunPrimary: "off", DisablePeerRelay: true,
				Log:           io.Discard,
				HeadStart:     500 * time.Millisecond,
				UpgradeDelay:  150 * time.Millisecond,
				UpgradeWindow: 3 * time.Second,
				OnRoute: func(rt link.Route) {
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
				newSocket: func() (net.PacketConn, error) {
					ep := w.Add(fmt.Sprintf("caller-%d", sockSeq.Add(1)), natlab.Cone)
					epMu.Lock()
					callerEPs = append(callerEPs, ep)
					epMu.Unlock()
					return ep, nil
				},
				learnPeer: func(context.Context) (peer, error) {
					return peer{
						resume:  true,
						hostPub: key.Public().(ed25519.PublicKey),
						cands:   []link.Candidate{candOf("host", nodeEP.PublicAddr())},
					}, nil
				},
				startRelayFn: func(_ context.Context, ch chan<- *winner) {
					c, srv := net.Pipe()
					go func() { _ = mgr.Serve(softClose{&slowConn{Conn: srv, d: 20 * time.Millisecond}}) }()
					ch <- &winner{kind: "relay", rw: relayDuplex{c}}
				},
			}, pr, out)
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
	})
}

// ── dual-stack IPv6 (5G symmetric IPv4 + global IPv6) ───────────────────────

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
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: primary, StunSecondary: secondary,
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		Log: io.Discard,
		OnRoute: func(rt link.Route) {
			mu.Lock()
			routeKinds = append(routeKinds, rt.Kind)
			mu.Unlock()
		},
		newSocket:   func() (net.PacketConn, error) { return callerEP, nil },
		hasPublicV6: func() bool { return true },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				wan:     false, // IPv4 symmetric NAT disables IPv4 srflx punching
				hostPub: key.Public().(ed25519.PublicKey),
				cands: []link.Candidate{
					candOf("host", nodeEP.PrivateAddr()),
					candOf("host", nodeV6),
				},
			}, nil
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	}, strings.NewReader("v6wan\n"), &out)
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
	r.hasPublicV6 = func() bool { return true }
	// Warm the gather before the asserted one. The assertion below is bounded by
	// the product's v6StunGrace (150ms, dial.go:115), measured from the moment
	// IPv4 STUN settles; on a cold runner the *first* in-process gather can
	// exceed that window under -race (measured: 1-3 nil srflx6 per 200
	// fresh-world runs), while every later gather on the same runner never did
	// (0/400, v6 RTT ~0.15ms). The throwaway call keeps the assertion on the
	// product's dual-STUN path instead of the process's cold-start scheduling.
	warmCtx, warmCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_, _, _ = r.gatherStunDual(warmCtx)
	warmCancel()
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
	err := runDialSplice(ctx2, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: v4Stun.String(), StunSecondary: v6Stun.String(),
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		Log:         io.Discard,
		hasPublicV6: func() bool { return true },
		OnRoute: func(rt link.Route) {
			mu.Lock()
			routeKinds = append(routeKinds, rt.Kind)
			mu.Unlock()
		},
		newSocket: func() (net.PacketConn, error) { return callerEP, nil },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				wan:     false,
				hostPub: key.Public().(ed25519.PublicKey),
				cands:   []link.Candidate{candOf("srflx", nodeV6)},
			}, nil
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	}, strings.NewReader("fw6\n"), &out)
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
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(45)
		key := testHostKey(t)

		// 5ms one-way latency (10ms RTT): slow enough that the synchronous 0ms
		// relay wins the initial race, while leaving wide headroom under
		// DirectRTTMargin (50ms) so acceptUpgrade admits the carryover swap even
		// under -race.
		imp := natlab.Impairment{Latency: 5 * time.Millisecond}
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
			logBuf     bufWriter
		)
		carriedCh := make(chan struct{}, 1)
		pr, pw := io.Pipe()
		defer pw.Close()
		out := &bufWriter{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- runDialSplice(ctx, Config{
				Relay: "relay", Target: "gpu.tunn", Port: "22",
				StunPrimary: "off", DisablePeerRelay: true,
				Debug:              true,
				Log:                &logBuf,
				HeadStart:          50 * time.Millisecond,
				CarryoverTimeout:   3 * time.Second,
				CarryoverSwapDelay: -1, // swap immediately once Ready + carry settles
				UpgradeDelay:       30 * time.Second,
				OnRoute: func(rt link.Route) {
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
				newSocket:   func() (net.PacketConn, error) { return callerEP, nil },
				hasPublicV6: func() bool { return true },
				learnPeer: func(context.Context) (peer, error) {
					return peer{
						wan:     false, // IPv4 symmetric NAT disables IPv4 srflx punching
						resume:  true,
						hostPub: key.Public().(ed25519.PublicKey),
						cands: []link.Candidate{
							candOf("host", nodeEP.PrivateAddr()),
							candOf("host", nodeV6),
						},
					}, nil
				},
				startRelayFn: func(_ context.Context, ch chan<- *winner) {
					c, srv := net.Pipe()
					go func() { _ = mgr.Serve(softClose{&slowConn{Conn: srv, d: 20 * time.Millisecond}}) }()
					ch <- &winner{kind: "relay", rw: relayDuplex{c}}
				},
			}, pr, out)
		}()

		if _, err := pw.Write([]byte("before\n")); err != nil {
			t.Fatal(err)
		}
		if !out.waitFor(len("before\n"), 5*time.Second) {
			t.Fatalf("no echo on initial relay leg; got %q", out.String())
		}

		dumpCarryoverDiag := func(reason string) string {
			mu.Lock()
			seen := append([]string(nil), routeKinds...)
			mu.Unlock()
			return fmt.Sprintf("%s; routes seen: %v\ndebug log:\n%s",
				reason, seen, logBuf.String())
		}
		select {
		case <-carriedCh:
		case err := <-done:
			t.Fatal(dumpCarryoverDiag(fmt.Sprintf("runDialSplice exited before IPv6 wanDirect carryover: %v", err)))
		case <-time.After(10 * time.Second):
			t.Fatal(dumpCarryoverDiag("IPv6 wanDirect carryover did not swap onto direct-wan"))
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
	})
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
		done <- runDialSplice(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			StunPrimary: "off",
			HeadStart:   200 * time.Millisecond,
			Log:         io.Discard,
			newSocket:   func() (net.PacketConn, error) { return callerEP, nil },
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []link.Candidate{candOf("host", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		}, pr, out)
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

	var fp atomic.Value
	fp.Store("roam-0")
	subscribed := make(chan struct{})
	var subOnce sync.Once

	probeCh := make(chan struct{}, 4)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runDialSplice(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			StunPrimary:           "off",
			HeadStart:             200 * time.Millisecond,
			ActiveMigrateCooldown: -1,
			Probe:                 probeCh,
			Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
				subOnce.Do(func() { close(subscribed) })
				return nil, func() {}
			},
			snapshotFn: func() string { return fp.Load().(string) },
			OnLink: func(up bool) {
				if !up {
					linkMu.Lock()
					downs++
					linkMu.Unlock()
				}
			},
			Log:       io.Discard,
			newSocket: newEP,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []link.Candidate{candOf("host", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		}, pr, out)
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
	select {
	case <-subscribed:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}

	for round := 1; round <= 3; round++ {
		epMu.Lock()
		prev := eps[len(eps)-1]
		beforeCount := len(eps)
		epMu.Unlock()

		prev.Blackhole(true)
		fp.Store(fmt.Sprintf("roam-%d", round))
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
// gatherStun runs stun.DetectNAT over the virtual WAN.
func stunRunnerOn(t *testing.T, ep *natlab.Endpoint, primary, secondary string) *runner {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{cfg: Config{StunPrimary: primary, StunSecondary: secondary}}
	b := wireUDP(ctx, ep, nil)
	r.installLocked(b)
	go r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
	t.Cleanup(func() {
		cancel()
		b.pc = nil // ep is closed by natlab world cleanup
		r.shutdownUDP()
	})
	return r
}

// newNatlabRelayTransport builds an in-process RelayTransport so tests can run
// the real runner.learnPeer (including dual-STUN gatherStun, peerCache, and
// warm/early punch paths) over natlab without shelling out to ssh.
func newNatlabRelayTransport(
	punchFn func(req link.PunchReq) (link.PunchResp, error),
	relayFn func(ctx context.Context, req link.RelayReq) (link.RelayResp, error),
	dialRelayFn func(ctx context.Context) (duplex, error),
) *stubRelayTransport {
	if dialRelayFn == nil {
		dialRelayFn = func(context.Context) (duplex, error) {
			return nil, errors.New("natlab: relay disabled")
		}
	}
	return &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{ExchangeFn: punchFn}, nil
		},
		DialRelayFn: dialRelayFn,
		RelayFn:     relayFn,
	}
}

// startNatlabEarlySim starts a rung-3 0-RTT-capable QUIC listener on a natlab
// endpoint with an explicit TLS session ticket key, so restarting on a new
// endpoint with a rotated ticket key exercises real 0-RTT rejection + 1-RTT
// recovery.
func startNatlabEarlySim(t *testing.T, key ed25519.PrivateKey, ticketKey [32]byte, pc net.PacketConn, backend func(net.Conn)) *earlySim {
	t.Helper()
	cert, err := selfSignedCert(key)
	if err != nil {
		t.Fatal(err)
	}
	v3 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	v3.SetSessionTicketKeys([][32]byte{ticketKey})
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.ListenEarly(&tls.Config{
		Certificates: []tls.Certificate{cert},
		MinVersion:   tls.VersionTLS13,
		NextProtos:   []string{link.DirectALPN3},
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if !hasALPN3(h.SupportedProtos) {
				return nil, errors.New("sim: unsupported ALPN")
			}
			tok, _, ok := link.ParseDirectSNI(h.ServerName)
			if !ok || tok == "" {
				return nil, errors.New("sim: no punch token in SNI")
			}
			return v3, nil
		},
	}, &quic.Config{Allow0RTT: true})
	if err != nil {
		t.Fatal(err)
	}
	s := &earlySim{
		port: pc.LocalAddr().(*net.UDPAddr).Port,
		pc:   pc,
		tr:   tr,
		ln:   ln,
		used: make(chan bool, 32),
	}
	t.Cleanup(func() { s.close() })
	go s.accept(backend)
	return s
}

// ── Wave 2 natlab tests ─────────────────────────────────────────────────────

// TestNatlabRelayFirstCarryoverOverConeNAT proves the Relay-First carryover
// upgrade over two real Port-Restricted Cone NATs with dual STUN: the relay
// wins the initial connect while the node's UDP link is briefly blackholed,
// echoes bytes on "relay", and once UDP is released within CarryoverTimeout,
// Track B punches Cone↔Cone and carryoverSwap seamlessly upgrades the live
// resume session to "direct-wan" with zero dropped bytes and 1 server session.
func TestNatlabRelayFirstCarryoverOverConeNAT(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(51)
		primary, secondary := natStunServers(w)

		key := testHostKey(t)
		hostKeyLine := authKeyLine(t, key)

		callerEP := w.Add("caller", natlab.Cone)
		nodeEP := w.Add("node", natlab.Cone)
		defer callerEP.Close()
		defer nodeEP.Close()

		// Give the virtual WAN a small 5ms one-way latency (10ms RTT): slow enough
		// that the synchronous 0ms relay always wins the initial connect, while
		// leaving wide headroom under DirectRTTMargin (50ms) for acceptUpgrade even
		// under -race.
		wanImp := natlab.Impairment{Latency: 5 * time.Millisecond}
		callerEP.SetImpairment(wanImp)
		nodeEP.SetImpairment(wanImp)

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()
		echoAndOwn(mgr, "")

		callerCand := natAddr(callerEP.PublicAddr())
		_ = startSim(t, key, "", nodeEP, []*net.UDPAddr{callerCand}, func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})

		var (
			rtMu        sync.Mutex
			routes      []string
			gotDirectCh = make(chan struct{}, 1)
			stunSeen    atomic.Bool
			logBuf      bufWriter
		)

		tr := newNatlabRelayTransport(
			func(req link.PunchReq) (link.PunchResp, error) {
				for _, c := range req.Candidates {
					if c.Type == "srflx" {
						stunSeen.Store(true)
					}
				}
				return link.PunchResp{
					OK:         true,
					HostKey:    hostKeyLine,
					Resume:     true,
					Candidates: []link.Candidate{candOf("srflx", nodeEP.PublicAddr())},
				}, nil
			},
			nil,
			nil,
		)

		pr, pw := io.Pipe()
		defer pw.Close()
		out := &bufWriter{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- runDialSplice(ctx, Config{
				Relay: "relay", Target: "gpu.tunn", Port: "22",
				StunPrimary:        primary,
				StunSecondary:      secondary,
				DisablePeerRelay:   true,
				Debug:              true,
				HeadStart:          50 * time.Millisecond,
				WanWindow:          3 * time.Second,
				CarryoverTimeout:   5 * time.Second,
				CarryoverSwapDelay: 150 * time.Millisecond, // let initial relay echo complete before carryover swap
				UpgradeDelay:       30 * time.Second,       // ensure upgrade comes from carryoverSwap, not upgradeLoop
				RelayTransport:     tr,
				Log:                &logBuf,
				OnRoute: func(rt link.Route) {
					rtMu.Lock()
					routes = append(routes, rt.Kind)
					rtMu.Unlock()
					if rt.Kind == "direct-wan" {
						select {
						case gotDirectCh <- struct{}{}:
						default:
						}
					}
				},
				newSocket: func() (net.PacketConn, error) { return callerEP, nil },
				startRelayFn: func(_ context.Context, ch chan<- *winner) {
					c, srv := net.Pipe()
					go func() { _ = mgr.Serve(softClose{&slowConn{Conn: srv, d: 20 * time.Millisecond}}) }()
					ch <- &winner{kind: "relay", rw: relayDuplex{c}}
				},
			}, pr, out)
		}()

		// Phase 1: initial traffic flows over the relay.
		if _, err := pw.Write([]byte("before-carryover\n")); err != nil {
			t.Fatal(err)
		}
		if !out.waitFor(len("before-carryover\n"), 10*time.Second) {
			t.Fatalf("no echo on initial relay path; got %q", out.String())
		}
		if !stunSeen.Load() {
			t.Fatal("caller did not advertise a dual-STUN srflx candidate in PunchReq")
		}
		rtMu.Lock()
		firstKind := ""
		if len(routes) > 0 {
			firstKind = routes[0]
		}
		rtMu.Unlock()
		if firstKind != "relay" {
			t.Fatalf("initial route = %q, want %q", firstKind, "relay")
		}

		// Phase 2: Track B completes the Cone↔Cone punch inside CarryoverTimeout
		// and carryoverSwap upgrades the live session to direct-wan.
		dumpCarryoverDiag := func(reason string) string {
			rtMu.Lock()
			seen := append([]string(nil), routes...)
			rtMu.Unlock()
			relayCount := 0
			for _, k := range seen {
				if k == "relay" {
					relayCount++
				}
			}
			return fmt.Sprintf("%s; relay publications=%d, routes seen=%v\ndebug log:\n%s",
				reason, relayCount, seen, logBuf.String())
		}
		select {
		case <-gotDirectCh:
		case err := <-done:
			t.Fatal(dumpCarryoverDiag(fmt.Sprintf("runDialSplice exited before carryover upgrade: %v", err)))
		case <-time.After(10 * time.Second):
			t.Fatal(dumpCarryoverDiag("carryoverSwap did not upgrade to direct-wan within 10s"))
		}

		// Phase 3: traffic continues seamlessly on direct-wan with zero dropped bytes.
		if _, err := pw.Write([]byte("after-carryover\n")); err != nil {
			t.Fatal(err)
		}
		want := "before-carryover\nafter-carryover\n"
		if !out.waitFor(len(want), 10*time.Second) {
			t.Fatalf("no echo after carryover swap; got %q, want %q", out.String(), want)
		}
		if got := out.String(); got != want {
			t.Fatalf("stream mismatch: got %q, want %q", got, want)
		}
		if n := mgr.SessionCount(); n != 1 {
			t.Fatalf("node holds %d sessions, want 1", n)
		}
		cancel()
		<-done
	})
}

// TestNatlabAcceptUpgradeRejectsSlowDirect proves that upgradeLoop's speed
// selection (acceptUpgrade) probes a high-latency direct path (200ms one-way =>
// 400ms RTT, far exceeding DirectRTTMargin=50ms), rejects it in favor of the
// fast 0ms relay, stays on "relay", and keeps echoing cleanly.
func TestNatlabAcceptUpgradeRejectsSlowDirect(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(52)
		key := testHostKey(t)

		nodeEP := w.Add("node", natlab.Public)
		defer nodeEP.Close()

		// 200ms one-way each direction => 400ms RTT, far above DirectRTTMargin (50ms).
		slow := natlab.Impairment{Latency: 200 * time.Millisecond}
		nodeEP.SetImpairment(slow)

		var sockSeq atomic.Int32
		var epMu sync.Mutex
		var callerEPs []*natlab.Endpoint
		defer func() {
			epMu.Lock()
			eps := append([]*natlab.Endpoint(nil), callerEPs...)
			epMu.Unlock()
			for _, ep := range eps {
				_ = ep.Close()
			}
		}()

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()
		echoAndOwn(mgr, "")

		// Start blackholed so the initial race lands immediately on the fast relay.
		nodeEP.Blackhole(true)
		_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})

		var (
			rtMu   sync.Mutex
			routes []string
			logBuf bufWriter
		)
		pr, pw := io.Pipe()
		defer pw.Close()
		out := &bufWriter{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- runDialSplice(ctx, Config{
				Relay: "relay", Target: "gpu.tunn", Port: "22",
				StunPrimary:       "off",
				DisablePeerRelay:  true,
				DisableRelayFirst: true,
				Debug:             true,
				HeadStart:         50 * time.Millisecond,
				UpgradeDelay:      150 * time.Millisecond,
				UpgradeWindow:     3 * time.Second,
				UpgradeBackoff:    []time.Duration{2 * time.Second},
				Log:               &logBuf,
				OnRoute: func(rt link.Route) {
					rtMu.Lock()
					routes = append(routes, rt.Kind)
					rtMu.Unlock()
				},
				newSocket: func() (net.PacketConn, error) {
					ep := w.Add(fmt.Sprintf("caller-%d", sockSeq.Add(1)), natlab.Cone)
					ep.SetImpairment(slow)
					epMu.Lock()
					callerEPs = append(callerEPs, ep)
					epMu.Unlock()
					return ep, nil
				},
				learnPeer: func(context.Context) (peer, error) {
					return peer{
						resume:  true,
						hostPub: key.Public().(ed25519.PublicKey),
						cands:   []link.Candidate{candOf("host", nodeEP.PublicAddr())},
					}, nil
				},
				startRelayFn: func(_ context.Context, ch chan<- *winner) {
					c, srv := net.Pipe()
					go func() { _ = mgr.Serve(softClose{&slowConn{Conn: srv, d: degradeDefaultRelayDelay}}) }()
					ch <- &winner{kind: "relay", rw: relayDuplex{c}}
				},
			}, pr, out)
		}()

		if _, err := pw.Write([]byte("on-relay\n")); err != nil {
			t.Fatal(err)
		}
		if !out.waitFor(len("on-relay\n"), 10*time.Second) {
			t.Fatalf("no echo on initial relay; got %q", out.String())
		}

		// Unblock the slow direct path so upgradeLoop probes it and measures ~400ms RTT.
		nodeEP.Blackhole(false)

		eventually(t, 10*time.Second, "upgradeLoop rejecting slow direct path", func() bool {
			return logBuf.Contains("upgrade: rejected direct")
		})

		rtMu.Lock()
		seen := append([]string(nil), routes...)
		rtMu.Unlock()
		for _, k := range seen {
			if k != "relay" {
				t.Fatalf("session switched to %q despite slow direct path; routes: %v", k, seen)
			}
		}

		if _, err := pw.Write([]byte("still-relay\n")); err != nil {
			t.Fatal(err)
		}
		want := "on-relay\nstill-relay\n"
		if !out.waitFor(len(want), 10*time.Second) {
			t.Fatalf("no echo after rejected upgrade; got %q, want %q", out.String(), want)
		}
		if got := out.String(); got != want {
			t.Fatalf("stream mismatch: got %q, want %q", got, want)
		}
		if n := mgr.SessionCount(); n != 1 {
			t.Fatalf("node holds %d sessions, want 1", n)
		}
		cancel()
		<-done
	})
}

// TestNatlabAsymmetricOnewayBlackhole proves that a pure one-way UDP blackhole
// (either C→S 100% loss or S→C 100% loss) on a live Direct QUIC resume session
// is detected by the liveness probe and fails over cleanly to the relay with
// zero dropped bytes and a single preserved server session.
func TestNatlabAsymmetricOnewayBlackhole(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		c2s  bool // true = caller→node 100% loss; false = node→caller 100% loss
		seed int64
	}{
		{name: "CtoS", c2s: true, seed: 53},
		{name: "StoC", c2s: false, seed: 54},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := natlab.New(tc.seed)
			key := testHostKey(t)

			nodeEP := w.Add("node", natlab.Public)
			defer nodeEP.Close()

			mgr := resume.NewManager(resume.ServerDefaults())
			defer mgr.Close()
			echoAndOwn(mgr, "")
			_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) {
				_ = mgr.Serve(softClose{c})
			})

			var (
				epMu       sync.Mutex
				eps        []*natlab.Endpoint
				c2sDropAll atomic.Bool
				relayReady atomic.Bool
				rtMu       sync.Mutex
				routes     []string
				relayWonCh = make(chan struct{}, 1)
			)
			newEP := func() (net.PacketConn, error) {
				epMu.Lock()
				defer epMu.Unlock()
				ep := w.Add(fmt.Sprintf("caller-%d", len(eps)), natlab.Cone)
				if c2sDropAll.Load() {
					ep.SetImpairment(natlab.Impairment{LossRate: 1.0})
				}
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
				done <- runDialSplice(ctx, Config{
					Relay: "relay", Target: "gpu.tunn", Port: "22",
					StunPrimary:           "off",
					HeadStart:             150 * time.Millisecond,
					UpgradeDelay:          30 * time.Second,
					ActiveMigrateTimeout:  200 * time.Millisecond,
					ActiveMigrateCooldown: -1,
					Probe:                 probeCh,
					Log:                   io.Discard,
					OnRoute: func(rt link.Route) {
						rtMu.Lock()
						routes = append(routes, rt.Kind)
						rtMu.Unlock()
						if rt.Kind == "relay" {
							select {
							case relayWonCh <- struct{}{}:
							default:
							}
						}
					},
					newSocket: newEP,
					learnPeer: func(context.Context) (peer, error) {
						return peer{
							resume:  true,
							hostPub: key.Public().(ed25519.PublicKey),
							cands:   []link.Candidate{candOf("host", nodeEP.PublicAddr())},
						}, nil
					},
					startRelayFn: func(rctx context.Context, ch chan<- *winner) {
						if !relayReady.Load() {
							// Let initial connect settle on direct before enabling relay.
							return
						}
						c, srv := net.Pipe()
						go func() { _ = mgr.Serve(softClose{srv}) }()
						select {
						case ch <- &winner{kind: "relay", rw: relayDuplex{c}}:
						case <-rctx.Done():
							_ = c.Close()
						}
					},
				}, pr, out)
			}()

			// Establish baseline on direct QUIC.
			if _, err := pw.Write([]byte("before-oneway\n")); err != nil {
				t.Fatal(err)
			}
			if !out.waitFor(len("before-oneway\n"), 10*time.Second) {
				t.Fatalf("no baseline echo on direct path; got %q", out.String())
			}
			rtMu.Lock()
			firstKind := ""
			if len(routes) > 0 {
				firstKind = routes[0]
			}
			rtMu.Unlock()
			if firstKind != "direct" && firstKind != "direct-wan" {
				t.Fatalf("initial route = %q, want direct or direct-wan", firstKind)
			}

			// Enable relay fallback and inject pure one-way 100% packet loss.
			relayReady.Store(true)
			if tc.c2s {
				c2sDropAll.Store(true)
				epMu.Lock()
				for _, ep := range eps {
					ep.SetImpairment(natlab.Impairment{LossRate: 1.0})
				}
				epMu.Unlock()
			} else {
				nodeEP.SetImpairment(natlab.Impairment{LossRate: 1.0})
			}

			// Trigger immediate liveness probe + send payload across the failover.
			probeCh <- struct{}{}
			if _, err := pw.Write([]byte("after-oneway\n")); err != nil {
				t.Fatal(err)
			}

			select {
			case <-relayWonCh:
			case <-time.After(15 * time.Second):
				rtMu.Lock()
				seen := append([]string(nil), routes...)
				rtMu.Unlock()
				t.Fatalf("did not fail over to relay under %s one-way blackhole; routes: %v", tc.name, seen)
			}

			want := "before-oneway\nafter-oneway\n"
			if !out.waitFor(len(want), 15*time.Second) {
				t.Fatalf("timed out waiting for post-failover echo; got %q, want %q", out.String(), want)
			}
			if got := out.String(); got != want {
				t.Fatalf("byte stream mismatch after %s failover: got %q, want %q", tc.name, got, want)
			}
			if n := mgr.SessionCount(); n != 1 {
				t.Fatalf("node holds %d sessions, want 1", n)
			}
			cancel()
			<-done
		})
	}
}

// TestNatlabRapidFlapBlackholeStorm drives 3 rapid blackhole flap cycles
// (Blackhole(true) -> ~150ms + probeCh -> Blackhole(false) -> echo verify) on a
// live Direct QUIC resume session under -race, exercising concurrent
// activeMigrate, ProbeNow, and resume reattach generation handoffs with zero
// races, zero deadlocks, zero dropped bytes, and 1 preserved server session.
func TestNatlabRapidFlapBlackholeStorm(t *testing.T) {
	t.Parallel()
	w := natlab.New(55)
	key := testHostKey(t)

	nodeEP := w.Add("node", natlab.Public)
	defer nodeEP.Close()

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) {
		_ = mgr.Serve(softClose{c})
	})

	var (
		epMu sync.Mutex
		eps  []*natlab.Endpoint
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

	probeCh := make(chan struct{}, 8)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- runDialSplice(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			StunPrimary:           "off",
			HeadStart:             200 * time.Millisecond,
			ActiveMigrateTimeout:  200 * time.Millisecond,
			ActiveMigrateCooldown: -1,
			Probe:                 probeCh,
			Log:                   io.Discard,
			newSocket:             newEP,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []link.Candidate{candOf("host", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) {},
		}, pr, out)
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

	for cycle := 1; cycle <= 3; cycle++ {
		nodeEP.Blackhole(true)
		probeCh <- struct{}{}
		time.Sleep(150 * time.Millisecond)
		nodeEP.Blackhole(false)
		sendAndWait(fmt.Sprintf("flap-%d\n", cycle))
	}

	if got := out.String(); got != want.String() {
		t.Fatalf("byte stream mismatch after flap storm: got %q, want %q", got, want.String())
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("node holds %d sessions, want 1", n)
	}
	cancel()
	<-done
}

// TestNatlabStalePeerCacheAndTicketRecovery populates CacheDir's peerCache and
// 0-RTT ticketCache via a completed Direct session to nodeEP1, then closes
// nodeEP1 (simulating a node restart on a new port/address nodeEP2 with rotated
// TLS ticket keys) and proves a new Run() sharing the same CacheDir recovers
// quickly onto nodeEP2 without stalling on the dead cached address or ticket.
func TestNatlabStalePeerCacheAndTicketRecovery(t *testing.T) {
	t.Parallel()
	w := natlab.New(56)
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	hostKeyLine := authKeyLine(t, key)

	cacheStore := newMemCacheStore()

	// ── Run 1: populate peerCache and 0-RTT ticketCache against nodeEP1 ──────
	nodeEP1 := w.Add("node-1", natlab.Public)
	callerEP1 := w.Add("caller-1", natlab.Cone)
	defer callerEP1.Close()

	var ticketKey1 [32]byte
	ticketKey1[0] = 0x11
	sim1 := startNatlabEarlySim(t, key, ticketKey1, nodeEP1, echoBackend)

	tr1 := newNatlabRelayTransport(
		func(link.PunchReq) (link.PunchResp, error) {
			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Candidates: []link.Candidate{candOf("host", nodeEP1.PublicAddr())},
			}, nil
		},
		nil,
		nil,
	)

	pr1, pw1 := io.Pipe()
	out1 := &bufWriter{}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel1()
	done1 := make(chan error, 1)
	go func() {
		done1 <- runDialSplice(ctx1, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			Cache:          cacheStore,
			StunPrimary:    "off",
			HeadStart:      500 * time.Millisecond,
			RelayTransport: tr1,
			Log:            io.Discard,
			newSocket:      func() (net.PacketConn, error) { return callerEP1, nil },
			startRelayFn:   func(context.Context, chan<- *winner) {},
		}, pr1, out1)
	}()

	if _, err := pw1.Write([]byte("session-1\n")); err != nil {
		t.Fatal(err)
	}
	if !out1.waitFor(len("session-1\n"), 10*time.Second) {
		t.Fatalf("Run 1 echo timed out; got %q", out1.String())
	}

	// Wait for the server's post-handshake NewSessionTicket to land in ticketCache.
	tc := &ticketCache{store: cacheStore, key: ticketCacheKey(pub)}
	eventually(t, 5*time.Second, "Run 1 populating ticketCache", tc.hasTicket)
	_ = pw1.Close()
	if err := <-done1; err != nil {
		t.Fatalf("Run 1: %v", err)
	}

	// Verify peerCache was populated with nodeEP1's address.
	pc := &peerCache{store: cacheStore}
	ent1, ok := pc.get(peerCacheKey("relay", "gpu.tunn"), time.Now())
	if !ok || len(ent1.Candidates) == 0 || ent1.Candidates[0].Host != nodeEP1.PublicAddr().Addr().String() {
		t.Fatalf("peerCache after Run 1 = (%+v, %v), want nodeEP1 %s", ent1, ok, nodeEP1.PublicAddr())
	}

	// ── Close nodeEP1 and restart the node on nodeEP2 with rotated ticket key ─
	sim1.close()
	_ = nodeEP1.Close()

	nodeEP2 := w.Add("node-2", natlab.Public)
	defer nodeEP2.Close()
	callerEP2 := w.Add("caller-2", natlab.Cone)
	defer callerEP2.Close()

	var ticketKey2 [32]byte
	ticketKey2[0] = 0x22
	_ = startNatlabEarlySim(t, key, ticketKey2, nodeEP2, echoBackend)

	tr2 := newNatlabRelayTransport(
		func(link.PunchReq) (link.PunchResp, error) {
			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Candidates: []link.Candidate{candOf("host", nodeEP2.PublicAddr())},
			}, nil
		},
		nil,
		nil,
	)

	// ── Run 2: stale peerCache (nodeEP1) + stale ticket (ticketKey1) ─────────
	var out2 strings.Builder
	start := time.Now()
	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	err := runDialSplice(ctx2, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		Cache:          cacheStore,
		StunPrimary:    "off",
		HeadStart:      500 * time.Millisecond,
		RelayTransport: tr2,
		Log:            io.Discard,
		newSocket:      func() (net.PacketConn, error) { return callerEP2, nil },
		startRelayFn:   func(context.Context, chan<- *winner) {},
	}, strings.NewReader("session-2\n"), &out2)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("Run 2 failed to recover onto nodeEP2: %v", err)
	}
	if out2.String() != "session-2\n" {
		t.Fatalf("Run 2 echo = %q, want %q", out2.String(), "session-2\n")
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Run 2 stalled for %s recovering from stale peerCache/ticket (want < 3s)", elapsed)
	}

	// Verify peerCache was refreshed to nodeEP2.
	ent2, ok := pc.get(peerCacheKey("relay", "gpu.tunn"), time.Now())
	if !ok || len(ent2.Candidates) == 0 || ent2.Candidates[0].Host != nodeEP2.PublicAddr().Addr().String() {
		t.Fatalf("peerCache after Run 2 = (%+v, %v), want refreshed nodeEP2 %s", ent2, ok, nodeEP2.PublicAddr())
	}
}

type directFallbackOpts struct {
	seed                 int64
	relay                string
	impairment           natlab.Impairment
	wanWindow            time.Duration
	activeMigrateTimeout time.Duration
	withProbe            bool
	relayDelay           time.Duration
	countRelayCallsOnly  bool
	trackFirstEPClose    bool
	disablePeerRelay     bool
}

type directFallbackHarness struct {
	t      *testing.T
	nodeEP *natlab.Endpoint
	mgr    *resume.Manager
	sim    *nodeSim

	epMu          sync.Mutex
	eps           []*natlab.Endpoint
	firstEPClosed atomic.Bool

	relayReady atomic.Bool
	probeArmed atomic.Bool
	relayCalls atomic.Int32
	probeCh    chan struct{}

	rtMu       sync.Mutex
	routes     []string
	relayWonCh chan struct{}

	pw     *io.PipeWriter
	out    *bufWriter
	cancel context.CancelFunc
	done   chan error

	stopOnce sync.Once
}

func newDirectFallbackHarness(t *testing.T, opts directFallbackOpts) *directFallbackHarness {
	t.Helper()
	w := natlab.New(opts.seed)
	primary, secondary := natStunServers(w)
	key := testHostKey(t)

	nodeEP := w.Add("node", natlab.Public)
	if opts.impairment != (natlab.Impairment{}) {
		nodeEP.SetImpairment(opts.impairment)
	}

	mgr := resume.NewManager(resume.ServerDefaults())
	go func() {
		for {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			go echoBackend(vc)
		}
	}()
	sim := startSim(t, key, "", nodeEP, nil, func(c net.Conn) {
		_ = mgr.Serve(softClose{c})
	})

	pr, pw := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	h := &directFallbackHarness{
		t:          t,
		nodeEP:     nodeEP,
		mgr:        mgr,
		sim:        sim,
		relayWonCh: make(chan struct{}, 1),
		pw:         pw,
		out:        &bufWriter{},
		cancel:     cancel,
		done:       make(chan error, 1),
	}
	if opts.withProbe {
		h.probeCh = make(chan struct{}, 1)
	}

	newEP := func() (net.PacketConn, error) {
		h.epMu.Lock()
		defer h.epMu.Unlock()
		idx := len(h.eps)
		ep := w.Add(fmt.Sprintf("caller-%d", idx), natlab.Cone)
		if opts.impairment != (natlab.Impairment{}) {
			ep.SetImpairment(opts.impairment)
		}
		h.eps = append(h.eps, ep)
		if opts.trackFirstEPClose && idx == 0 {
			return &closeTrackPacketConn{PacketConn: ep, closed: &h.firstEPClosed}, nil
		}
		return ep, nil
	}

	relay := opts.relay
	if relay == "" {
		relay = "127.0.0.1"
	}

	go func() {
		h.done <- runDialSplice(ctx, Config{
			Relay: relay, Target: "gpu.tunn", Port: "22",
			StunPrimary:           primary,
			StunSecondary:         secondary,
			DisablePeerRelay:      opts.disablePeerRelay,
			HeadStart:             150 * time.Millisecond,
			WanWindow:             opts.wanWindow,
			UpgradeDelay:          30 * time.Second,
			ActiveMigrateTimeout:  opts.activeMigrateTimeout,
			ActiveMigrateCooldown: -1,
			Probe:                 h.probeCh,
			Log:                   io.Discard,
			OnRoute: func(rt link.Route) {
				h.rtMu.Lock()
				h.routes = append(h.routes, rt.Kind)
				h.rtMu.Unlock()
				if rt.Kind == "relay" {
					select {
					case h.relayWonCh <- struct{}{}:
					default:
					}
				}
			},
			newSocket: newEP,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					wan:     true,
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []link.Candidate{candOf("srflx", nodeEP.PublicAddr())},
				}, nil
			},
			startRelayFn: func(rctx context.Context, ch chan<- *winner) {
				if opts.countRelayCallsOnly {
					if h.probeArmed.Load() {
						h.relayCalls.Add(1)
					}
					return
				}
				if !h.relayReady.Load() {
					return
				}
				c, srv := net.Pipe()
				var srvConn net.Conn = srv
				if opts.relayDelay > 0 {
					srvConn = &slowConn{Conn: srv, d: opts.relayDelay}
				}
				go func() { _ = mgr.Serve(softClose{srvConn}) }()
				select {
				case ch <- &winner{kind: "relay", rw: relayDuplex{c}}:
				case <-rctx.Done():
					_ = c.Close()
				}
			},
		}, pr, h.out)
	}()

	return h
}

func (h *directFallbackHarness) establishBaseline(msg string) {
	h.t.Helper()
	if _, err := h.pw.Write([]byte(msg)); err != nil {
		h.t.Fatal(err)
	}
	if !h.out.waitFor(len(msg), 15*time.Second) {
		h.t.Fatalf("no baseline echo on direct-wan path; got %q", h.out.String())
	}
	h.rtMu.Lock()
	firstKind := ""
	if len(h.routes) > 0 {
		firstKind = h.routes[0]
	}
	h.rtMu.Unlock()
	if firstKind != "direct-wan" {
		h.t.Fatalf("initial route = %q, want %q", firstKind, "direct-wan")
	}
}

func (h *directFallbackHarness) seenRoutes() []string {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	return append([]string(nil), h.routes...)
}

func (h *directFallbackHarness) stop() {
	h.stopOnce.Do(func() {
		_ = h.pw.Close()
		h.cancel()
		<-h.done
		h.sim.Close()
		h.mgr.Close()
		_ = h.nodeEP.Close()
		h.epMu.Lock()
		for _, ep := range h.eps {
			_ = ep.Close()
		}
		h.epMu.Unlock()
	})
}

// TestNatlabWriteTriggeredProbeSilentBlackhole verifies that when a live
// direct-wan QUIC resume session hits a silent blackhole (no OS network-change
// event, no netmon/Probe signal), writing interactive data triggers an active
// liveness probe and fails over to the relay far faster than DeadTimeout (15s)
// with zero byte loss, zero duplication, and the same server session reattached.
func TestNatlabWriteTriggeredProbeSilentBlackhole(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		h := newDirectFallbackHarness(t, directFallbackOpts{
			seed:                 57,
			relay:                "relay",
			impairment:           degradeCleanImpairment,
			activeMigrateTimeout: 200 * time.Millisecond,
			disablePeerRelay:     true,
		})
		defer h.stop()

		// Establish baseline on direct-wan QUIC.
		h.establishBaseline("before-blackhole\n")

		// Enable relay fallback and create a silent blackhole on the active direct path.
		h.relayReady.Store(true)
		h.nodeEP.Blackhole(true)

		// Immediately write interactive data without triggering Probe/netmon.
		start := time.Now()
		if _, err := h.pw.Write([]byte("after-blackhole\n")); err != nil {
			t.Fatal(err)
		}

		// Wait for failover recovery (route switches to relay and echoed bytes arrive).
		select {
		case <-h.relayWonCh:
		case <-time.After(25 * time.Second):
			t.Fatalf("did not fail over to relay under silent blackhole; routes: %v", h.seenRoutes())
		}

		want := "before-blackhole\nafter-blackhole\n"
		if !h.out.waitFor(len(want), 10*time.Second) {
			t.Fatalf("timed out waiting for post-blackhole echo; got %q, want %q", h.out.String(), want)
		}
		elapsed := time.Since(start)
		t.Logf("silent blackhole recovery elapsed: %s", elapsed)

		if elapsed >= 7*time.Second {
			t.Fatalf("silent blackhole recovery took %s, want < 7s (DeadTimeout is 15s)", elapsed)
		}
		if got := h.out.String(); got != want {
			t.Fatalf("byte stream mismatch after failover: got %q, want %q", got, want)
		}
		if n := h.mgr.SessionCount(); n != 1 {
			t.Fatalf("node holds %d sessions, want 1 (same session reattached)", n)
		}
		h.stop()
	})
}

// ── Soft direct degradation downgrade tests ────────────────────────────────

// degradeCleanImpairment is the non-zero baseline latency used for "clean"
// natlab links in synctest-driven degrade tests. Inside testing/synctest,
// virtual time only advances while goroutines are durably blocked; a
// zero-latency endpoint delivers synchronously with 0ns elapsed, causing
// acceptDowngrade, acceptDirectRecoveryPolicy, and healthyHopRTT to reject
// zero-RTT samples. 200µs one-way (400µs RTT) mirrors real loopback/LAN
// latency while staying well below every production threshold.
var degradeCleanImpairment = natlab.Impairment{Latency: 200 * time.Microsecond}

// degradeDefaultRelayDelay is the default one-way delay applied to the
// in-memory net.Pipe relay when opts.relayDelay is zero, so a round-trip over
// net.Pipe measures a real non-zero virtual RTT under testing/synctest.
const degradeDefaultRelayDelay = 100 * time.Microsecond

type degradeOpts struct {
	seed               int64
	freshCallerSockets bool
	upgradeDelay       time.Duration
	upgradeWindow      time.Duration
	upgradeCooldown    time.Duration
	upgradeBackoff     []time.Duration
	relayDelay         time.Duration
	withPeerRelay      bool
}

type degradeHarness struct {
	t        *testing.T
	w        *natlab.WAN
	callerEP *natlab.Endpoint
	nodeEP   *natlab.Endpoint
	prEP     *natlab.Endpoint
	mgr      *resume.Manager
	ready    atomic.Bool

	epMu               sync.Mutex
	callerEPs          []*natlab.Endpoint
	callerEPCh         chan struct{}
	callerSocketImpair *natlab.Impairment

	pr   *io.PipeReader
	pw   *io.PipeWriter
	out  *bufWriter
	want strings.Builder

	srvWG sync.WaitGroup

	rtMu       sync.Mutex
	routeKinds []string
	routeCh    chan struct{}
	downs      atomic.Int32
	logBuf     syncBuffer
	eventsMu   sync.Mutex
	events     []string

	cancel context.CancelFunc
	done   chan error
	once   sync.Once
}

func newDegradeHarness(t *testing.T, opts degradeOpts) *degradeHarness {
	t.Helper()
	w := natlab.New(opts.seed)
	primary, secondary := natStunServers(w)

	key := testHostKey(t)
	hostKeyLine := authKeyLine(t, key)

	callerName := "caller"
	nodeKind := natlab.Cone
	if opts.freshCallerSockets {
		callerName = "caller-0"
		nodeKind = natlab.Public
	}
	callerEP := w.Add(callerName, natlab.Cone)
	nodeEP := w.Add("node", nodeKind)
	callerEP.SetImpairment(degradeCleanImpairment)
	nodeEP.SetImpairment(degradeCleanImpairment)

	mgr := resume.NewManager(resume.ServerDefaults())
	echoAndOwn(mgr, "")

	callerCand := natAddr(callerEP.PublicAddr())
	sim := startSim(t, key, "", nodeEP, []*net.UDPAddr{callerCand}, func(c net.Conn) {
		_ = mgr.Serve(softClose{c})
	})

	pr, pw := io.Pipe()
	h := &degradeHarness{
		t:          t,
		w:          w,
		callerEP:   callerEP,
		callerEPs:  []*natlab.Endpoint{callerEP},
		callerEPCh: make(chan struct{}, 1),
		nodeEP:     nodeEP,
		mgr:        mgr,
		pr:         pr,
		pw:         pw,
		out:        &bufWriter{},
		routeCh:    make(chan struct{}, 1),
		done:       make(chan error, 1),
	}
	t.Cleanup(func() {
		h.epMu.Lock()
		eps := append([]*natlab.Endpoint(nil), h.callerEPs...)
		h.epMu.Unlock()
		for _, ep := range eps {
			_ = ep.Close()
		}
		_ = nodeEP.Close()
	})

	var relayFn func(context.Context, link.RelayReq) (link.RelayResp, error)
	if opts.withPeerRelay {
		prKey := testHostKey(t)
		prHostKeyLine := authKeyLine(t, prKey)
		prEP := w.Add("peer-relay", natlab.Public)
		prEP.SetImpairment(degradeCleanImpairment)
		t.Cleanup(func() { _ = prEP.Close() })
		_ = startSim(t, prKey, "tok-pr", prEP, nil, func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})
		h.prEP = prEP
		relayFn = func(context.Context, link.RelayReq) (link.RelayResp, error) {
			if !h.ready.Load() {
				return link.RelayResp{Error: "no peer relay"}, nil
			}
			return link.RelayResp{
				OK: true,
				Relays: []link.RelayOffer{{
					Name:          "pr-clean",
					VNI:           501,
					Token:         "bind-pr",
					TargetHostKey: prHostKeyLine,
					PunchToken:    "tok-pr",
					Candidates:    []link.Candidate{candOf("host", prEP.PublicAddr()), candOf("srflx", prEP.PublicAddr())},
				}},
			}, nil
		}
	}

	var (
		sprayMu sync.Mutex
		sprayed = map[string]bool{callerCand.String(): true}
	)
	tr := newNatlabRelayTransport(
		func(req link.PunchReq) (link.PunchResp, error) {
			var newAddrs []*net.UDPAddr
			sprayMu.Lock()
			for _, c := range req.Candidates {
				if c.Type == "srflx" || c.Type == "srflx-alt" {
					if ip := net.ParseIP(c.Host); ip != nil && c.Port > 0 && c.Port <= 65535 {
						a := &net.UDPAddr{IP: ip, Port: c.Port}
						if !sprayed[a.String()] {
							sprayed[a.String()] = true
							newAddrs = append(newAddrs, a)
						}
					}
				}
			}
			sprayMu.Unlock()
			if len(newAddrs) > 0 {
				go sim.Spray(newAddrs)
			}
			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Resume:     true,
				Candidates: []link.Candidate{candOf("srflx", nodeEP.PublicAddr())},
			}, nil
		},
		relayFn,
		nil,
	)

	var (
		firstSocketBound bool
		activePC         = &closeTrackPacketConn{PacketConn: callerEP, closed: new(atomic.Bool)}
	)
	newSocketFn := func() (net.PacketConn, error) {
		h.epMu.Lock()
		defer h.epMu.Unlock()
		if !firstSocketBound {
			firstSocketBound = true
			return activePC, nil
		}
		// Keep returning the active socket while on direct when
		// freshCallerSockets is false so tryActiveMigrateGate skips
		// source-port hopping, EXCEPT when rebindUDP has closed it or the
		// session has downgraded off direct (probeUpgradeOpts binds a fresh
		// self-contained bundle).
		h.rtMu.Lock()
		var lastRoute string
		if len(h.routeKinds) > 0 {
			lastRoute = h.routeKinds[len(h.routeKinds)-1]
		}
		h.rtMu.Unlock()
		if !opts.freshCallerSockets && !activePC.closed.Load() && (lastRoute == "" || lastRoute == "direct" || lastRoute == "direct-wan") {
			return activePC, nil
		}
		ep := h.w.Add(fmt.Sprintf("caller-%d", len(h.callerEPs)), natlab.Cone)
		if h.callerSocketImpair != nil {
			ep.SetImpairment(*h.callerSocketImpair)
		} else {
			ep.SetImpairment(degradeCleanImpairment)
		}
		h.callerEPs = append(h.callerEPs, ep)
		activePC = &closeTrackPacketConn{PacketConn: ep, closed: new(atomic.Bool)}
		select {
		case h.callerEPCh <- struct{}{}:
		default:
		}
		return activePC, nil
	}

	relayDelay := opts.relayDelay
	if relayDelay == 0 {
		relayDelay = degradeDefaultRelayDelay
	}

	ctx, cancel := context.WithCancel(context.Background())
	h.cancel = cancel
	go func() {
		err := runDialSplice(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			StunPrimary:         primary,
			StunSecondary:       secondary,
			HeadStart:           50 * time.Millisecond,
			WanWindow:           3 * time.Second,
			UpgradeDelay:        opts.upgradeDelay,
			UpgradeWindow:       opts.upgradeWindow,
			UpgradeCooldown:     opts.upgradeCooldown,
			UpgradeBackoff:      opts.upgradeBackoff,
			PingInterval:        1 * time.Second,
			WriteProbeDelay:     5 * time.Minute,
			HedgeDelay:          5 * time.Minute,
			DegradeConfirmDelay: 400 * time.Millisecond,
			RelayTransport:      tr,
			Log:                 &h.logBuf,
			OnRoute: func(rt link.Route) {
				h.recordEvent(fmt.Sprintf("route %s rtt=%s", rt.Kind, rt.RTT))
				h.rtMu.Lock()
				if len(h.routeKinds) == 0 || h.routeKinds[len(h.routeKinds)-1] != rt.Kind {
					h.routeKinds = append(h.routeKinds, rt.Kind)
				}
				h.rtMu.Unlock()
				select {
				case h.routeCh <- struct{}{}:
				default:
				}
			},
			OnLink: func(up bool) {
				h.recordEvent(fmt.Sprintf("link up=%v", up))
				if !up {
					h.downs.Add(1)
				}
			},
			OnReconnect: func(st link.ReconnectStatus) {
				h.recordEvent(fmt.Sprintf("reconnect phase=%q attempt=%d err=%q", st.Phase, st.Attempt, st.LastErr))
			},
			newSocket: newSocketFn,
			startRelayFn: func(rctx context.Context, ch chan<- *winner) {
				if !h.ready.Load() {
					return
				}
				c, srv := net.Pipe()
				srvConn := &slowConn{Conn: srv, d: relayDelay}
				h.srvWG.Add(1)
				go func() {
					defer h.srvWG.Done()
					_ = mgr.Serve(softClose{srvConn})
				}()
				select {
				case ch <- &winner{kind: "relay", rw: relayDuplex{c}}:
				case <-rctx.Done():
					_ = c.Close()
				}
			},
		}, pr, h.out)
		_ = pr.Close()
		h.done <- err
	}()
	t.Cleanup(func() {
		h.stop()
		_ = mgr.Close()
		h.srvWG.Wait()
	})
	return h
}

func (h *degradeHarness) callerEndpointCount() int {
	h.epMu.Lock()
	defer h.epMu.Unlock()
	return len(h.callerEPs)
}

func (h *degradeHarness) impairCallerEndpoint(i int, imp natlab.Impairment) {
	h.epMu.Lock()
	var ep *natlab.Endpoint
	if i >= 0 && i < len(h.callerEPs) {
		ep = h.callerEPs[i]
	}
	h.epMu.Unlock()
	if ep != nil {
		ep.SetImpairment(imp)
	}
}

func (h *degradeHarness) impairAllCallerEndpoints(imp natlab.Impairment) {
	h.epMu.Lock()
	eps := append([]*natlab.Endpoint(nil), h.callerEPs...)
	h.epMu.Unlock()
	for _, ep := range eps {
		ep.SetImpairment(imp)
	}
}

func (h *degradeHarness) setCallerSocketImpairment(imp natlab.Impairment) {
	h.epMu.Lock()
	cp := imp
	h.callerSocketImpair = &cp
	h.epMu.Unlock()
}

func (h *degradeHarness) setCallerImpairment(imp natlab.Impairment) {
	h.setCallerSocketImpairment(imp)
	h.impairAllCallerEndpoints(imp)
}

func (h *degradeHarness) stop() {
	h.once.Do(func() {
		h.cancel()
		_ = h.pw.Close()
		_ = h.pr.Close()
		<-h.done
	})
}

func (h *degradeHarness) checkNotExited() {
	h.t.Helper()
	select {
	case err := <-h.done:
		h.t.Fatalf("Run exited unexpectedly: %v (routes: %v, out: %q)", err, h.routes(), h.out.String())
	default:
	}
}

func (h *degradeHarness) routes() []string {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	return append([]string(nil), h.routeKinds...)
}

func (h *degradeHarness) lastRoute() string {
	h.rtMu.Lock()
	defer h.rtMu.Unlock()
	if len(h.routeKinds) == 0 {
		return ""
	}
	return h.routeKinds[len(h.routeKinds)-1]
}

func (h *degradeHarness) write(msg string) {
	h.t.Helper()
	h.checkNotExited()
	if _, err := h.pw.Write([]byte(msg)); err != nil {
		h.t.Fatalf("write %q: %v", msg, err)
	}
	h.want.WriteString(msg)
}

func (h *degradeHarness) waitEcho(timeout time.Duration) {
	h.t.Helper()
	if !h.out.waitFor(h.want.Len(), timeout) {
		h.t.Fatalf("echo timed out after %s; got %d bytes (%q), want %d bytes (%q)", timeout, h.out.len(), h.out.String(), h.want.Len(), h.want.String())
	}
}

func (h *degradeHarness) writeAndEcho(msg string, timeout time.Duration) {
	h.t.Helper()
	h.write(msg)
	h.waitEcho(timeout)
}

func (h *degradeHarness) waitRoute(wantKind string, timeout time.Duration) bool {
	h.t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		if h.lastRoute() == wantKind {
			return true
		}
		select {
		case <-h.routeCh:
		case err := <-h.done:
			h.t.Fatalf("Run exited unexpectedly: %v (routes: %v, out: %q)", err, h.routes(), h.out.String())
		case <-timer.C:
			return h.lastRoute() == wantKind
		}
	}
}

func (h *degradeHarness) streamUntilRoute(prefix, wantKind string, timeout, interval time.Duration) bool {
	h.t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for i := 0; ; i++ {
		if h.lastRoute() == wantKind {
			return true
		}
		h.write(fmt.Sprintf("%s-%02d\n", prefix, i))
		for {
			if h.lastRoute() == wantKind {
				return true
			}
			select {
			case <-h.routeCh:
			case err := <-h.done:
				h.t.Fatalf("Run exited unexpectedly: %v (routes: %v, out: %q)", err, h.routes(), h.out.String())
			case <-timer.C:
				return h.lastRoute() == wantKind
			case <-ticker.C:
				goto nextWrite
			}
		}
	nextWrite:
	}
}

func (h *degradeHarness) holdRoutes(want []string, d time.Duration, failMsg string) {
	h.t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		if r := h.routes(); !slices.Equal(r, want) {
			h.t.Fatalf("%s; routes: %v", failMsg, r)
		}
		select {
		case <-h.routeCh:
		case err := <-h.done:
			h.t.Fatalf("Run exited unexpectedly: %v (routes: %v, out: %q)", err, h.routes(), h.out.String())
		case <-timer.C:
			if r := h.routes(); !slices.Equal(r, want) {
				h.t.Fatalf("%s; routes: %v", failMsg, r)
			}
			return
		}
	}
}

func (h *degradeHarness) streamAndHoldRoutes(prefix string, want []string, count int, interval time.Duration, failMsg string) {
	h.t.Helper()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for i := range count {
		h.write(fmt.Sprintf("%s-%02d\n", prefix, i))
		for {
			if r := h.routes(); !slices.Equal(r, want) {
				h.t.Fatalf("%s; routes: %v", failMsg, r)
			}
			select {
			case <-h.routeCh:
			case err := <-h.done:
				h.t.Fatalf("Run exited unexpectedly: %v (routes: %v, out: %q)", err, h.routes(), h.out.String())
			case <-ticker.C:
				goto nextIter
			}
		}
	nextIter:
		if r := h.routes(); !slices.Equal(r, want) {
			h.t.Fatalf("%s; routes: %v", failMsg, r)
		}
	}
}

func (h *degradeHarness) streamUntilCallerEndpoints(prefix string, wantCount int, timeout, interval time.Duration) bool {
	h.t.Helper()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for i := 0; ; i++ {
		if h.callerEndpointCount() >= wantCount {
			return true
		}
		h.write(fmt.Sprintf("%s-%02d\n", prefix, i))
		for {
			if h.callerEndpointCount() >= wantCount {
				return true
			}
			select {
			case <-h.callerEPCh:
			case err := <-h.done:
				h.t.Fatalf("Run exited unexpectedly: %v (routes: %v, out: %q)", err, h.routes(), h.out.String())
			case <-timer.C:
				return h.callerEndpointCount() >= wantCount
			case <-ticker.C:
				goto nextWrite
			}
		}
	nextWrite:
	}
}

func (h *degradeHarness) recordEvent(ev string) {
	h.eventsMu.Lock()
	h.events = append(h.events, fmt.Sprintf("%s %s", time.Now().Format("15:04:05.000"), ev))
	h.eventsMu.Unlock()
}

func (h *degradeHarness) dumpDebug() string {
	h.eventsMu.Lock()
	evs := strings.Join(h.events, "\n  ")
	h.eventsMu.Unlock()
	return fmt.Sprintf("events:\n  %s\nlog:\n%s", evs, h.logBuf.String())
}

func (h *degradeHarness) assertLosslessSingleSession() {
	h.t.Helper()
	if got := h.out.String(); got != h.want.String() {
		h.t.Fatalf("byte stream mismatch: got %d bytes (%q), want %d bytes (%q)\n%s", len(got), got, h.want.Len(), h.want.String(), h.dumpDebug())
	}
	if d := h.downs.Load(); d != 0 {
		h.t.Fatalf("observed %d OnLink(false) events, want 0 (lossless SwapTransport)\n%s", d, h.dumpDebug())
	}
	if n := h.mgr.SessionCount(); n != 1 {
		h.t.Fatalf("node holds %d sessions, want 1\n%s", n, h.dumpDebug())
	}
}

func TestNatlabDirectSoftDegradeDowngradesToRelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newDegradeHarness(t, degradeOpts{
			seed:            57,
			upgradeDelay:    100 * time.Millisecond,
			upgradeWindow:   2 * time.Second,
			upgradeCooldown: 500 * time.Millisecond,
			upgradeBackoff:  []time.Duration{400 * time.Millisecond},
		})

		// Phase 1: establish direct-wan and verify initial echo.
		h.writeAndEcho("before-degrade\n", 10*time.Second)
		if r := h.routes(); len(r) == 0 || r[0] != "direct-wan" {
			t.Fatalf("initial routes = %v, want [direct-wan]", r)
		}
		h.ready.Store(true)

		// Phase 2: inject soft degradation on both endpoints (non-blackhole: ~36%
		// round-trip loss + 400ms base RTT) and expect lossless SwapTransport
		// downgrade to central relay without tripping the silent-blackhole probe.
		imp := natlab.Impairment{
			Latency:  200 * time.Millisecond,
			Jitter:   50 * time.Millisecond,
			LossRate: 0.20,
		}
		h.setCallerImpairment(imp)
		h.nodeEP.SetImpairment(imp)

		if !h.streamUntilRoute("during-degrade", "relay", 18*time.Second, 250*time.Millisecond) {
			t.Fatalf("direct-wan did not downgrade to relay under soft degradation; routes seen: %v\n%s", h.routes(), h.dumpDebug())
		}
		h.waitEcho(10 * time.Second)
		h.assertLosslessSingleSession()

		// Phase 3: hold impaired for >2 UpgradeCooldown cycles without flipping back,
		// then clear impairment and expect clean re-upgrade to direct-wan.
		h.holdRoutes([]string{"direct-wan", "relay"}, 1200*time.Millisecond, "route flipped while direct-wan remained impaired")

		h.setCallerImpairment(degradeCleanImpairment)
		h.nodeEP.SetImpairment(degradeCleanImpairment)
		clearedAt := time.Now()
		h.writeAndEcho("after-recover\n", 10*time.Second)

		if !h.waitRoute("direct-wan", 10*time.Second) {
			t.Fatalf("relay did not re-upgrade to direct-wan after impairment cleared (sinceClear=%s); routes: %v\n%s", time.Since(clearedAt), h.routes(), h.dumpDebug())
		}
		if r := h.routes(); !slices.Equal(r, []string{"direct-wan", "relay", "direct-wan"}) {
			t.Fatalf("final routes = %v, want [direct-wan relay direct-wan]", r)
		}
		h.assertLosslessSingleSession()
	})
}

func TestNatlabDirectSoftDegradeDowngradesToPeerRelay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newDegradeHarness(t, degradeOpts{
			seed:            58,
			upgradeDelay:    100 * time.Millisecond,
			upgradeWindow:   2 * time.Second,
			upgradeCooldown: 500 * time.Millisecond,
			upgradeBackoff:  []time.Duration{400 * time.Millisecond},
			relayDelay:      10 * time.Millisecond,
			withPeerRelay:   true,
		})

		h.writeAndEcho("before-pr-degrade\n", 10*time.Second)
		if r := h.routes(); len(r) == 0 || r[0] != "direct-wan" {
			t.Fatalf("initial routes = %v, want [direct-wan]", r)
		}

		h.ready.Store(true)
		h.nodeEP.SetImpairment(natlab.Impairment{
			Latency:  300 * time.Millisecond,
			Jitter:   50 * time.Millisecond,
			LossRate: 0.35,
		})

		if !h.streamUntilRoute("during-pr-degrade", "peer-relay", 18*time.Second, 250*time.Millisecond) {
			t.Fatalf("direct-wan did not downgrade to peer-relay under soft degradation; routes seen: %v\n%s", h.routes(), h.dumpDebug())
		}
		h.waitEcho(10 * time.Second)
		h.assertLosslessSingleSession()
	})
}

func TestNatlabDirectMarginalDegradationAndAntiOscillation(t *testing.T) {
	t.Run("marginal-impairment-stays-direct", func(t *testing.T) {
		synctest.Test(t, testNatlabMarginalImpairmentStaysDirect)
	})
	t.Run("slow-relay-rejected-no-downgrade", func(t *testing.T) {
		synctest.Test(t, testNatlabSlowRelayRejectedNoDowngrade)
	})
	t.Run("anti-oscillation-stays-on-relay-until-recovered", func(t *testing.T) {
		synctest.Test(t, testNatlabAntiOscillationStaysOnRelayUntilRecovered)
	})
}

func testNatlabMarginalImpairmentStaysDirect(t *testing.T) {
	h := newDegradeHarness(t, degradeOpts{
		seed:            59,
		upgradeDelay:    100 * time.Millisecond,
		upgradeWindow:   2 * time.Second,
		upgradeCooldown: 500 * time.Millisecond,
		upgradeBackoff:  []time.Duration{400 * time.Millisecond},
	})

	h.writeAndEcho("before-marginal\n", 10*time.Second)
	if r := h.routes(); !slices.Equal(r, []string{"direct-wan"}) {
		t.Fatalf("initial routes = %v, want [direct-wan]", r)
	}

	h.ready.Store(true)
	// Marginal impairment: moderate latency plus jitter, deliberately
	// lossless. With any loss here (this scenario originally used
	// LossRate: 0.03) QUIC occasionally retransmits the resume PING/PONG
	// frame, so the end-to-end round-trip sample is legitimately inflated
	// past DirectDegradeRTTThreshold (measured at 3% loss: ~50 samples
	// >=300ms per 1000 iterations, max 604ms) and production intentionally
	// downgrades a direct link whose sampled RTT crosses that threshold.
	// "Stays direct-wan" is therefore only an invariant for a lossless
	// link; loss-driven degradation stays covered by the port-hop and
	// anti-oscillation subtests below (20% loss).
	imp := natlab.Impairment{
		Latency: 55 * time.Millisecond,
		Jitter:  15 * time.Millisecond,
	}
	h.callerEP.SetImpairment(imp)
	h.nodeEP.SetImpairment(imp)

	h.streamAndHoldRoutes("marginal", []string{"direct-wan"}, 14, 500*time.Millisecond, "marginal impairment caused route change")
	h.waitEcho(10 * time.Second)
	h.assertLosslessSingleSession()
}

func testNatlabSlowRelayRejectedNoDowngrade(t *testing.T) {
	h := newDegradeHarness(t, degradeOpts{
		seed:            60,
		upgradeDelay:    100 * time.Millisecond,
		upgradeWindow:   2 * time.Second,
		upgradeCooldown: 500 * time.Millisecond,
		upgradeBackoff:  []time.Duration{400 * time.Millisecond},
		relayDelay:      150 * time.Millisecond,
	})

	h.writeAndEcho("before-slow-relay\n", 10*time.Second)
	if r := h.routes(); !slices.Equal(r, []string{"direct-wan"}) {
		t.Fatalf("initial routes = %v, want [direct-wan]", r)
	}

	h.ready.Store(true)
	imp := natlab.Impairment{Latency: 180 * time.Millisecond}
	h.callerEP.SetImpairment(imp)
	h.nodeEP.SetImpairment(imp)

	h.streamAndHoldRoutes("slow-relay", []string{"direct-wan"}, 16, 500*time.Millisecond, "slow relay was not rejected")
	h.waitEcho(10 * time.Second)
	h.assertLosslessSingleSession()
}

func testNatlabAntiOscillationStaysOnRelayUntilRecovered(t *testing.T) {
	h := newDegradeHarness(t, degradeOpts{
		seed:            61,
		upgradeDelay:    100 * time.Millisecond,
		upgradeWindow:   2 * time.Second,
		upgradeCooldown: 300 * time.Millisecond,
		upgradeBackoff:  []time.Duration{300 * time.Millisecond},
		relayDelay:      10 * time.Millisecond,
	})

	h.writeAndEcho("before-anti-osc\n", 10*time.Second)
	if r := h.routes(); !slices.Equal(r, []string{"direct-wan"}) {
		t.Fatalf("initial routes = %v, want [direct-wan]", r)
	}

	h.ready.Store(true)
	imp := natlab.Impairment{
		Latency:  160 * time.Millisecond,
		LossRate: 0.20,
	}
	h.setCallerImpairment(imp)
	h.nodeEP.SetImpairment(imp)

	if !h.streamUntilRoute("during-anti-osc", "relay", 18*time.Second, 250*time.Millisecond) {
		t.Fatalf("direct-wan did not downgrade to relay; routes seen: %v\n%s", h.routes(), h.dumpDebug())
	}
	h.waitEcho(10 * time.Second)
	h.assertLosslessSingleSession()

	h.streamAndHoldRoutes("hold-relay", []string{"direct-wan", "relay"}, 8, 250*time.Millisecond, "route oscillated while direct-wan remained impaired")

	h.setCallerImpairment(degradeCleanImpairment)
	h.nodeEP.SetImpairment(degradeCleanImpairment)
	clearedAt := time.Now()
	h.writeAndEcho("recovered\n", 10*time.Second)

	if !h.waitRoute("direct-wan", 10*time.Second) {
		t.Fatalf("relay did not re-upgrade to direct-wan after impairment cleared (sinceClear=%s); routes: %v\n%s", time.Since(clearedAt), h.routes(), h.dumpDebug())
	}
	if r := h.routes(); !slices.Equal(r, []string{"direct-wan", "relay", "direct-wan"}) {
		t.Fatalf("final routes = %v, want [direct-wan relay direct-wan]", r)
	}
	h.assertLosslessSingleSession()
}

func TestNatlabDegradePortHopStaysDirectOnFreshPort(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newDegradeHarness(t, degradeOpts{
			seed:               62,
			freshCallerSockets: true,
			upgradeDelay:       100 * time.Millisecond,
			upgradeWindow:      2 * time.Second,
			upgradeCooldown:    500 * time.Millisecond,
			upgradeBackoff:     []time.Duration{400 * time.Millisecond},
		})

		h.writeAndEcho("before-hop\n", 10*time.Second)
		if r := h.routes(); !slices.Equal(r, []string{"direct-wan"}) {
			t.Fatalf("initial routes = %v, want [direct-wan]", r)
		}
		h.ready.Store(true)

		// Throttle only the first caller source port (per-5-tuple QoS), leaving
		// nodeEP and all future caller ports clean. The one-way latency is set
		// above the product's DirectDegradeRTTThreshold (300ms, degrade.go) so the
		// throttled path is suspect on its measured RTT alone. At 200ms the sampled
		// RTT was ~210-250ms — UNDER the threshold — so the suspect verdict (and
		// the hop with it) depended on a jitter/loss retransmit occasionally
		// sampling >300ms; on a loaded -race runner that sometimes never happened
		// inside the observation window (measured: 1/20 red under concurrent
		// race-suite load, missing the window at 18.05s). At 350ms the sampled RTT
		// stays above the threshold deterministically.
		h.impairCallerEndpoint(0, natlab.Impairment{
			Latency:  350 * time.Millisecond,
			Jitter:   50 * time.Millisecond,
			LossRate: 0.20,
		})

		if !h.streamUntilCallerEndpoints("during-hop", 2, 18*time.Second, 200*time.Millisecond) {
			t.Fatalf("expected source-port hop to bind a fresh caller endpoint; count=%d, routes=%v\n%s",
				h.callerEndpointCount(), h.routes(), h.dumpDebug())
		}

		if r := h.routes(); !slices.Equal(r, []string{"direct-wan"}) {
			t.Fatalf("expected session to stay direct-wan after port hop; routes=%v\n%s", r, h.dumpDebug())
		}

		for i := range 4 {
			h.writeAndEcho(fmt.Sprintf("after-hop-%02d\n", i), 10*time.Second)
		}
		if r := h.routes(); !slices.Equal(r, []string{"direct-wan"}) {
			t.Fatalf("routes changed after port hop; routes=%v\n%s", r, h.dumpDebug())
		}
		h.assertLosslessSingleSession()
	})
}

func TestNatlabDegradePortHopFallsBackToRelayWhenFreshPortThrottled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newDegradeHarness(t, degradeOpts{
			seed:               63,
			freshCallerSockets: true,
			upgradeDelay:       100 * time.Millisecond,
			upgradeWindow:      2 * time.Second,
			upgradeCooldown:    500 * time.Millisecond,
			upgradeBackoff:     []time.Duration{400 * time.Millisecond},
		})

		h.writeAndEcho("before-hop-relay\n", 10*time.Second)
		if r := h.routes(); !slices.Equal(r, []string{"direct-wan"}) {
			t.Fatalf("initial routes = %v, want [direct-wan]", r)
		}
		h.ready.Store(true)

		imp := natlab.Impairment{
			Latency:  400 * time.Millisecond,
			LossRate: 0.15,
		}
		h.setCallerSocketImpairment(imp)
		h.impairAllCallerEndpoints(imp)

		if !h.streamUntilRoute("during-hop-relay", "relay", 18*time.Second, 250*time.Millisecond) {
			t.Fatalf("direct-wan did not fall back to relay when fresh port was throttled; routes=%v, callerEPs=%d\n%s",
				h.routes(), h.callerEndpointCount(), h.dumpDebug())
		}
		if n := h.callerEndpointCount(); n < 2 {
			t.Fatalf("expected port hop to be attempted before relay fallback; callerEndpointCount=%d, want >= 2\n%s",
				n, h.dumpDebug())
		}
		h.waitEcho(10 * time.Second)
		h.assertLosslessSingleSession()
	})
}

func TestHealthyHopRTT(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		probeRTT time.Duration
		info     directDegradeInfo
		want     bool
	}{
		{
			name:     "zero probe RTT rejected",
			probeRTT: 0,
			info:     directDegradeInfo{rtt: 400 * time.Millisecond},
			want:     false,
		},
		{
			name:     "negative probe RTT rejected",
			probeRTT: -10 * time.Millisecond,
			info:     directDegradeInfo{rtt: 400 * time.Millisecond},
			want:     false,
		},
		{
			name:     "at threshold rejected",
			probeRTT: DirectDegradeRTTThreshold,
			info:     directDegradeInfo{rtt: 500 * time.Millisecond},
			want:     false,
		},
		{
			name:     "above threshold rejected",
			probeRTT: DirectDegradeRTTThreshold + 50*time.Millisecond,
			info:     directDegradeInfo{rtt: 500 * time.Millisecond},
			want:     false,
		},
		{
			name:     "below threshold with unknown direct RTT accepted",
			probeRTT: 50 * time.Millisecond,
			info:     directDegradeInfo{rtt: 0, lossDegraded: true},
			want:     true,
		},
		{
			name:     "below threshold and faster than degraded direct accepted",
			probeRTT: 60 * time.Millisecond,
			info:     directDegradeInfo{rtt: 400 * time.Millisecond},
			want:     true,
		},
		{
			name:     "below threshold and equal to degraded direct accepted",
			probeRTT: 150 * time.Millisecond,
			info:     directDegradeInfo{rtt: 150 * time.Millisecond, lossDegraded: true},
			want:     true,
		},
		{
			name:     "below threshold but slower than degraded direct rejected",
			probeRTT: 200 * time.Millisecond,
			info:     directDegradeInfo{rtt: 150 * time.Millisecond, lossDegraded: true},
			want:     false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldSwitch(
				pathSnapshot{Tier: pathDirect, Kind: "direct", RTT: tc.info.rtt, LossDeg: tc.info.lossDegraded},
				pathSnapshot{Tier: pathDirect, Kind: "direct", RTT: tc.probeRTT},
				switchOpts{IgnoreDwell: true},
			)
			if got != tc.want {
				t.Fatalf("shouldSwitch(direct(%+v) -> direct(%s)) = %v, want %v", tc.info, tc.probeRTT, got, tc.want)
			}
		})
	}
}

// TestSymmetricCallerPortStrideDirectWAN drives a real symmetric caller
// against a Port-Restricted Cone node over natlab. The caller's dual-STUN
// probe yields (p1, p2) which it advertises in PunchReq.Candidates as "srflx"
// and "srflx-alt"; the node sprays a bounded port window around p2 + (p2 - p1)
// so its cone pinhole opens for the caller's actual p3 mapping toward the node
// and direct-wan succeeds instead of falling back to the relay.
func TestSymmetricCallerPortStrideDirectWAN(t *testing.T) {
	t.Parallel()
	w := natlab.New(21)
	primary, secondary := natStunServers(w)

	key := testHostKey(t)
	sshPub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	callerEP := w.Add("caller", natlab.Symmetric)
	nodeEP := w.Add("node", natlab.Cone)
	defer callerEP.Close()
	defer nodeEP.Close()

	sim := startSim(t, key, "", nodeEP, nil, echoBackend)

	var (
		punchMu    sync.Mutex
		punchCands []link.Candidate
		routeMu    sync.Mutex
		gotRoute   string
	)

	tr := newNatlabRelayTransport(
		func(req link.PunchReq) (link.PunchResp, error) {
			punchMu.Lock()
			punchCands = append([]link.Candidate(nil), req.Candidates...)
			punchMu.Unlock()

			// Mirror the node's servePunch spray: spray any advertised srflx
			// and, when a ("srflx", "srflx-alt") same-host pair is present,
			// expand a bounded window around p2 + (p2 - p1).
			var (
				addrs   []*net.UDPAddr
				primary *link.Candidate
				alt     *link.Candidate
			)
			for i := range req.Candidates {
				c := &req.Candidates[i]
				if c.Type == "srflx" && primary == nil {
					primary = c
				}
				if c.Type == "srflx-alt" && alt == nil {
					alt = c
				}
				if c.Type == "srflx" || c.Type == "srflx-alt" {
					if ip := net.ParseIP(c.Host); ip != nil && c.Port > 0 && c.Port <= 65535 {
						addrs = append(addrs, &net.UDPAddr{IP: ip, Port: c.Port})
					}
				}
			}
			if primary != nil && alt != nil && primary.Host == alt.Host && primary.Port != alt.Port {
				if ip := net.ParseIP(primary.Host); ip != nil {
					pred := alt.Port + (alt.Port - primary.Port)
					for off := -5; off <= 5; off++ {
						if p := pred + off; p >= 1 && p <= 65535 {
							addrs = append(addrs, &net.UDPAddr{IP: ip, Port: p})
						}
					}
				}
			}
			if len(addrs) > 0 {
				go sim.Spray(addrs)
			}

			return link.PunchResp{
				OK:         true,
				HostKey:    hostKeyLine,
				Candidates: []link.Candidate{candOf("srflx", nodeEP.PublicAddr())},
			}, nil
		},
		nil,
		nil,
	)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary:    primary,
		StunSecondary:  secondary,
		HeadStart:      50 * time.Millisecond,
		WanWindow:      1500 * time.Millisecond,
		RelayTransport: tr,
		Log:            io.Discard,
		OnRoute: func(rt link.Route) {
			routeMu.Lock()
			gotRoute = rt.Kind
			routeMu.Unlock()
		},
		newSocket: func() (net.PacketConn, error) { return callerEP, nil },
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			c, srv := net.Pipe()
			go echoBackend(srv)
			ch <- &winner{kind: "relay", rw: relayDuplex{c}}
		},
	}, strings.NewReader("sym-stride\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "sym-stride\n" {
		t.Fatalf("echo = %q, want %q", out.String(), "sym-stride\n")
	}

	routeMu.Lock()
	rk := gotRoute
	routeMu.Unlock()
	if rk != "direct-wan" {
		t.Fatalf("route kind = %q, want %q (PunchReq.Candidates = %+v)", rk, "direct-wan", punchCands)
	}

	punchMu.Lock()
	cands := punchCands
	punchMu.Unlock()
	var sawPrimary, sawAlt bool
	for _, c := range cands {
		if c.Type == "srflx" {
			sawPrimary = true
		}
		if c.Type == "srflx-alt" {
			sawAlt = true
		}
	}
	if !sawPrimary || !sawAlt {
		t.Fatalf("PunchReq.Candidates = %+v, want both srflx and srflx-alt", cands)
	}
}

// TestNatlabQUIC0RTTFirstEchoSingleRTT warms up a QUIC 0-RTT session ticket on
// a 50ms one-way (100ms RTT) natlab WAN, then performs a second direct dial
// using the cached 0-RTT ticket (earlyLink) + resume and measures elapsed time
// from dial start to receiving the echoed byte back. With 0-RTT + optimistic
// resume OPEN pipelining, the first echo completes in ~1 RTT (100ms), not 2 RTT
// (200ms).
func TestNatlabQUIC0RTTFirstEchoSingleRTT(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const oneWay = 50 * time.Millisecond
		imp := natlab.Impairment{Latency: oneWay}

		w := natlab.New(71)
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)

		nodeEP := w.Add("node", natlab.Public)
		callerEP := w.Add("caller", natlab.Cone)
		nodeEP.SetImpairment(imp)
		callerEP.SetImpairment(imp)
		defer func() {
			_ = callerEP.Close()
			_ = nodeEP.Close()
		}()

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()
		go func() {
			for {
				vc, err := mgr.Accept()
				if err != nil {
					return
				}
				go echoBackend(vc)
			}
		}()

		var ticketKey [32]byte
		ticketKey[0] = 0x42
		sim := startNatlabEarlySim(t, key, ticketKey, nodeEP, func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})
		defer sim.close()

		r := &runner{
			cfg: Config{
				Log:   io.Discard,
				Cache: newMemCacheStore(),
			},
			udpTransport: udpTransport{
				bundle: newTransportBundle(&quic.Transport{Conn: callerEP}, nil),
			},
		}
		defer r.shutdownUDP()

		cand := candOf("srflx", nodeEP.PublicAddr())
		cache := r.ticketCacheFor(pub)

		// ── Warmup dial (1-RTT) to populate the TLS 0-RTT session ticket ──────
		warmCtx, warmCancel := context.WithTimeout(context.Background(), 5*time.Second)
		w1, err := r.dialWinner(warmCtx, cand, "direct-wan", "tok-warm", pinTLSDirectCached(pub, "tok-warm", 0, cache), nil, false)
		warmCancel()
		if err != nil {
			t.Fatalf("warm dialWinner: %v", err)
		}
		var warmDialed atomic.Bool
		warmCl, err := resume.NewClient(func() (net.Conn, error) {
			if warmDialed.Swap(true) {
				return nil, errors.New("unexpected warm redial")
			}
			return newTransportConn(w1.rw), nil
		}, resume.ClientDefaults())
		if err != nil {
			t.Fatal(err)
		}
		warmRunCtx, warmRunCancel := context.WithCancel(context.Background())
		warmDone := make(chan error, 1)
		go func() { warmDone <- warmCl.Run(warmRunCtx) }()
		select {
		case <-warmCl.Ready():
		case <-time.After(5 * time.Second):
			t.Fatal("warm resume client never became ready")
		}
		if _, err := warmCl.Conn().Write([]byte("warm\n")); err != nil {
			t.Fatalf("warm write: %v", err)
		}
		warmBuf := make([]byte, len("warm\n"))
		if _, err := io.ReadFull(warmCl.Conn(), warmBuf); err != nil {
			t.Fatalf("warm read: %v", err)
		}
		if sim.awaitUsed(t) {
			t.Fatal("warm dial unexpectedly used 0-RTT")
		}
		waitTicket(t, cache)
		_ = warmCl.Close()
		warmRunCancel()
		<-warmDone

		// ── Second dial: 0-RTT (earlyLink) + resume ──────────────────────────
		t0 := time.Now()
		dialCtx, dialCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dialCancel()
		w2, err := r.dialWinner(dialCtx, cand, "direct-wan", "tok-0rtt", pinTLSDirectCached(pub, "tok-0rtt", 0, cache), nil, true)
		if err != nil {
			t.Fatalf("0-RTT dialWinner: %v", err)
		}

		var dialed2 atomic.Bool
		cl, err := resume.NewClient(func() (net.Conn, error) {
			if dialed2.Swap(true) {
				return nil, errors.New("unexpected redial")
			}
			return newTransportConn(w2.rw), nil
		}, resume.ClientDefaults())
		if err != nil {
			t.Fatal(err)
		}
		runCtx, runCancel := context.WithCancel(context.Background())
		runDone := make(chan error, 1)
		go func() { runDone <- cl.Run(runCtx) }()

		const payload = "ping\n"
		select {
		case <-cl.Ready():
		case <-time.After(5 * time.Second):
			t.Fatal("0-RTT resume client never became ready")
		}
		if _, err := cl.Conn().Write([]byte(payload)); err != nil {
			t.Fatalf("0-RTT write: %v", err)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(cl.Conn(), got); err != nil {
			t.Fatalf("0-RTT read: %v", err)
		}
		elapsed := time.Since(t0)

		if string(got) != payload {
			t.Fatalf("echo = %q, want %q", string(got), payload)
		}
		if !sim.awaitUsed(t) {
			t.Fatal("second dial did not use QUIC 0-RTT")
		}

		_ = cl.Close()
		runCancel()
		<-runDone

		t.Logf("QUIC 0-RTT + resume first echo elapsed: %s (oneWay=%s, 1 RTT=%s)", elapsed, oneWay, 2*oneWay)
		if elapsed >= 150*time.Millisecond {
			t.Fatalf("QUIC 0-RTT + resume first echo took %s, want < 150ms (~1 RTT = %s)", elapsed, 2*oneWay)
		}
	})
}

// TestNatlabProbeNowHedgedDialBeatsProbeTimeout verifies that when a live
// direct-wan session is blackholed and ProbeNow() is triggered (simulating a
// network change / wake), recovery onto a fresh transport completes well before
// ProbeTimeout (2s) expires.
func TestNatlabProbeNowHedgedDialBeatsProbeTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newDirectFallbackHarness(t, directFallbackOpts{
			seed:                 72,
			impairment:           degradeCleanImpairment,
			activeMigrateTimeout: 50 * time.Millisecond,
			withProbe:            true,
			relayDelay:           degradeDefaultRelayDelay,
		})
		defer h.stop()

		// Establish baseline on direct-wan QUIC.
		h.establishBaseline("before-blackhole\n")

		// Enable relay fallback, blackhole the active direct transport, and
		// immediately trigger ProbeNow() (simulating network change / wake).
		h.relayReady.Store(true)
		h.nodeEP.Blackhole(true)

		start := time.Now()
		h.probeCh <- struct{}{}
		if _, err := h.pw.Write([]byte("after-probe\n")); err != nil {
			t.Fatal(err)
		}

		select {
		case <-h.relayWonCh:
		case <-time.After(15 * time.Second):
			t.Fatalf("did not recover onto relay after ProbeNow; routes: %v", h.seenRoutes())
		}

		want := "before-blackhole\nafter-probe\n"
		if !h.out.waitFor(len(want), 10*time.Second) {
			t.Fatalf("timed out waiting for post-probe echo; got %q, want %q", h.out.String(), want)
		}
		elapsed := time.Since(start)
		t.Logf("ProbeNow blackhole recovery elapsed: %s (ProbeTimeout=%s)", elapsed, resume.ClientDefaults().ProbeTimeout)

		got := h.out.String()
		sessions := h.mgr.SessionCount()
		h.stop()

		if got != want {
			t.Fatalf("byte stream mismatch after recovery: got %q, want %q", got, want)
		}
		if sessions != 1 {
			t.Fatalf("node holds %d sessions, want 1 (same session reattached)", sessions)
		}
		if elapsed >= 1200*time.Millisecond {
			t.Fatalf("ProbeNow recovery took %s, want < 1200ms (well below ProbeTimeout = %s)", elapsed, resume.ClientDefaults().ProbeTimeout)
		}
	})
}

// TestNatlabProbeNowHealthyHighRTTDirectNotKilled verifies that on a healthy
// direct-wan link whose RTT (500ms = 250ms one-way) exceeds the base 400ms
// HedgeDelay, ProbeNow adapts HedgeDelay upward to measured RTT so the PONG
// returns before hedging triggers, the live direct transport is NOT killed or
// rebound, and traffic continues on direct-wan.
func TestNatlabProbeNowHealthyHighRTTDirectNotKilled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newDirectFallbackHarness(t, directFallbackOpts{
			seed:                 73,
			impairment:           natlab.Impairment{Latency: 250 * time.Millisecond}, // 500ms RTT > 400ms base HedgeDelay
			wanWindow:            3 * time.Second,
			activeMigrateTimeout: 50 * time.Millisecond,
			withProbe:            true,
			countRelayCallsOnly:  true,
			trackFirstEPClose:    true,
		})
		defer h.stop()

		// Establish baseline on direct-wan QUIC (500ms RTT).
		h.establishBaseline("before-probe\n")

		// Trigger ProbeNow on the healthy 500ms-RTT direct-wan link.
		// Because effectiveHedgeDelay adapts to 1.5*RTT (~750ms), the PONG
		// returns at ~500ms before hedging fires, so the live direct link is
		// neither hedged nor rebound.
		h.probeArmed.Store(true)
		h.probeCh <- struct{}{}
		time.Sleep(1200 * time.Millisecond)

		if _, err := h.pw.Write([]byte("after-probe\n")); err != nil {
			t.Fatal(err)
		}
		want := "before-probe\nafter-probe\n"
		if !h.out.waitFor(len(want), 10*time.Second) {
			t.Fatalf("timed out waiting for post-probe echo; got %q, want %q", h.out.String(), want)
		}

		got := h.out.String()
		sessions := h.mgr.SessionCount()
		firstClosedBeforeTeardown := h.firstEPClosed.Load()
		seenRoutes := h.seenRoutes()
		relays := h.relayCalls.Load()
		h.stop()

		if got != want {
			t.Fatalf("byte stream mismatch: got %q, want %q", got, want)
		}
		if sessions != 1 {
			t.Fatalf("node holds %d sessions, want 1", sessions)
		}
		if relays != 0 {
			t.Fatalf("startRelayFn called %d times, want 0 (hedged dial must not fire on healthy 500ms-RTT link)", relays)
		}
		if firstClosedBeforeTeardown {
			t.Fatal("initial direct-wan UDP socket was closed/rebound during ProbeNow on healthy high-RTT link")
		}
		for _, rk := range seenRoutes {
			if rk != "direct-wan" {
				t.Fatalf("unexpected route transition in %v, want only direct-wan", seenRoutes)
			}
		}
	})
}

type closeTrackPacketConn struct {
	net.PacketConn
	closed *atomic.Bool
}

func (c *closeTrackPacketConn) Close() error {
	c.closed.Store(true)
	return c.PacketConn.Close()
}

// TestNatlabResumeRoamsQUICToSSH443WSAndUpgradesBack proves end-to-end
// cross-transport roaming for a resumed session:
//  1. Opens a resumed session over direct QUIC on natlab.WAN (with :22 reachable).
//  2. Simulates roaming to a :443-only restricted network: UDP is blackholed on
//     natlab.WAN AND TCP :22 is blackholed (blocks until ctx.Done), then triggers
//     a network change probe.
//  3. Verifies the SAME resumed session seamlessly reattaches over the :443
//     WebSocket relay endpoint with zero lost bytes.
//  4. Unblocks UDP on natlab.WAN and verifies the session upgrades back to
//     direct QUIC with zero lost bytes.
func TestNatlabResumeRoamsQUICToSSH443WSAndUpgradesBack(t *testing.T) {
	t.Parallel()

	w := natlab.New(88)
	primary, secondary := natStunServers(w)
	nodeKey := testHostKey(t)
	nodeSSHPub, err := ssh.NewPublicKey(nodeKey.Public())
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(nodeSSHPub)))

	nodeEP := w.Add("node", natlab.Public)
	defer nodeEP.Close()

	var (
		epMu  sync.Mutex
		epSeq int
	)
	newCallerSocket := func() (net.PacketConn, error) {
		epMu.Lock()
		epSeq++
		name := fmt.Sprintf("caller-%d", epSeq)
		epMu.Unlock()
		ep := w.Add(name, natlab.Cone)
		t.Cleanup(func() { _ = ep.Close() })
		return ep, nil
	}

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")

	_ = startSim(t, nodeKey, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

	// Local :22/:443 RelayTransport fake serving both punch signaling and the
	// resume fallback stream into the same resume.Manager. When block22 is
	// flipped on (simulating a :443-only restricted network), :22 fails and the
	// transport falls back to the :443 WebSocket path (incrementing wsHits).
	var (
		refuseDirect atomic.Bool
		block22      atomic.Bool
		wsHits       atomic.Int32
	)
	// Refuse relay fallback during initial connect so the session
	// deterministically opens over direct QUIC first, then re-enable before
	// roaming to :443 WS.
	refuseDirect.Store(true)

	punchResp := link.PunchResp{
		OK:         true,
		Resume:     true,
		HostKey:    hostKeyLine,
		Candidates: []link.Candidate{candOf("host", nodeEP.PublicAddr())},
	}
	rc := newRoam443FakeTransport(punchResp, &refuseDirect, &block22, &wsHits, func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	var (
		routeMu sync.Mutex
		routes  []string
	)
	relayCh := make(chan struct{}, 4)
	upgradedCh := make(chan struct{}, 4)
	var expectUpgrade atomic.Bool

	probeCh := make(chan struct{}, 4)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- runDialSplice(ctx, Config{
			Relay:                 "relay.example:22",
			Target:                "gpu.tunn",
			Port:                  "22",
			StunPrimary:           primary,
			StunSecondary:         secondary,
			DisablePeerRelay:      true,
			Log:                   io.Discard,
			HeadStart:             2 * time.Second,
			UpgradeDelay:          150 * time.Millisecond,
			UpgradeWindow:         3 * time.Second,
			UpgradeCooldown:       50 * time.Millisecond,
			UpgradeBackoff:        []time.Duration{20 * time.Millisecond},
			ActiveMigrateTimeout:  50 * time.Millisecond,
			ActiveMigrateCooldown: -1,
			RelayTransport:        rc,
			Probe:                 probeCh,
			newSocket:             newCallerSocket,
			OnRoute: func(rt link.Route) {
				routeMu.Lock()
				routes = append(routes, rt.Kind)
				routeMu.Unlock()
				switch rt.Kind {
				case "relay":
					select {
					case relayCh <- struct{}{}:
					default:
					}
				case "direct", "direct-wan":
					if expectUpgrade.Load() {
						select {
						case upgradedCh <- struct{}{}:
						default:
						}
					}
				}
			},
		}, pr, out)
	}()

	seenRoutes := func() []string {
		routeMu.Lock()
		defer routeMu.Unlock()
		return append([]string(nil), routes...)
	}

	// 1. Verify initial session runs over direct QUIC.
	if _, err := pw.Write([]byte("before-roam\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("before-roam\n"), 10*time.Second) {
		t.Fatalf("no initial echo over direct QUIC; got %q (routes: %v)", out.String(), seenRoutes())
	}
	if rts := seenRoutes(); len(rts) == 0 || (rts[0] != "direct" && rts[0] != "direct-wan") {
		t.Fatalf("initial route = %v, want direct or direct-wan", rts)
	}
	if wsHits.Load() != 0 {
		t.Fatalf("unexpected :443 WS hits before roam: %d", wsHits.Load())
	}

	// 2. Roam to a :443-only restricted network: blackhole UDP and TCP :22,
	// sever old :22 sockets, and trigger a network change probe.
	refuseDirect.Store(false)
	nodeEP.Blackhole(true)
	block22.Store(true)
	rc.sever22()
	probeCh <- struct{}{}

	if _, err := pw.Write([]byte("during-443\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-relayCh:
	case <-time.After(15 * time.Second):
		t.Fatalf("did not roam onto :443 WS relay; routes: %v, wsHits: %d", seenRoutes(), wsHits.Load())
	}
	wantMid := "before-roam\nduring-443\n"
	if !out.waitFor(len(wantMid), 10*time.Second) {
		t.Fatalf("no echo over :443 WS relay; got %q, want %q", out.String(), wantMid)
	}
	if got := out.String(); got != wantMid {
		t.Fatalf("byte stream mismatch on :443 WS: got %q, want %q", got, wantMid)
	}
	if wsHits.Load() == 0 {
		t.Fatal("expected :443 WebSocket server to carry traffic after roam, got 0 hits")
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("after roam to :443 WS, node holds %d sessions, want 1", n)
	}

	// 3. Unblock UDP and verify background upgrade returns to direct QUIC.
	expectUpgrade.Store(true)
	nodeEP.Blackhole(false)
	select {
	case <-upgradedCh:
	case <-time.After(15 * time.Second):
		t.Fatalf("did not upgrade back to direct QUIC; routes: %v", seenRoutes())
	}

	if _, err := pw.Write([]byte("after-upgrade\n")); err != nil {
		t.Fatal(err)
	}
	wantFinal := "before-roam\nduring-443\nafter-upgrade\n"
	if !out.waitFor(len(wantFinal), 10*time.Second) {
		t.Fatalf("no echo after upgrade back to direct QUIC; got %q, want %q", out.String(), wantFinal)
	}
	if got := out.String(); got != wantFinal {
		t.Fatalf("final byte stream mismatch: got %q, want %q", got, wantFinal)
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Fatalf("after upgrade back to QUIC, node holds %d sessions, want 1", n)
	}

	cancel()
	_ = pw.Close()
	_ = pr.Close()
	<-done
}

// roam443FakeTransport is a local :22/:443 RelayTransport fake for
// TestNatlabResumeRoamsQUICToSSH443WSAndUpgradesBack.
type roam443FakeTransport struct {
	*stubRelayTransport
	punchResp     link.PunchResp
	refuseDirect  *atomic.Bool
	block22       *atomic.Bool
	wsHits        *atomic.Int32
	serveFallback func(net.Conn)

	mu      sync.Mutex
	conns22 []net.Conn
}

func newRoam443FakeTransport(punchResp link.PunchResp, refuseDirect, block22 *atomic.Bool, wsHits *atomic.Int32, serveFallback func(net.Conn)) *roam443FakeTransport {
	f := &roam443FakeTransport{
		punchResp:     punchResp,
		refuseDirect:  refuseDirect,
		block22:       block22,
		wsHits:        wsHits,
		serveFallback: serveFallback,
	}
	f.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(ctx context.Context) (link.RelayPunch, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if f.block22.Load() {
				f.wsHits.Add(1)
			}
			return &linktest.PunchFunc{
				ExchangeFn: func(link.PunchReq) (link.PunchResp, error) { return f.punchResp, nil },
			}, nil
		},
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if f.refuseDirect.Load() {
				return nil, &fakeRelayRefusalErr{msg: "direct-tcpip refused"}
			}
			clientSide, serverSide := net.Pipe()
			if f.block22.Load() {
				f.wsHits.Add(1)
			} else {
				f.mu.Lock()
				f.conns22 = append(f.conns22, clientSide, serverSide)
				f.mu.Unlock()
			}
			go func() {
				defer serverSide.Close()
				f.serveFallback(serverSide)
			}()
			return pipeDuplexResume{clientSide}, nil
		},
		RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
			return link.RelayResp{OK: false}, nil
		},
		RetireStalePoolFn: func(time.Time) { f.sever22() },
	}
	return f
}

func (f *roam443FakeTransport) SetResumeFallback(bool) {}

func (f *roam443FakeTransport) sever22() {
	f.mu.Lock()
	conns := f.conns22
	f.conns22 = nil
	f.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

// syncBuffer is an io.Writer over a bytes.Buffer guarded by a mutex.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// TestStunTimeoutCallerBlindDirectWAN proves that when STUN times out
// (NATStunTimeout, srflx == nil) while general UDP still reaches a cone /
// static-DNAT / port-forwarded node that only advertises private host + public
// IPv4 srflx candidates, live dial succeeds over direct-wan instead of skipping
// WAN and falling back to the relay. Explicit stun-disabled (NATDisabled) stays
// on the relay.
func TestStunTimeoutCallerBlindDirectWAN(t *testing.T) {
	t.Parallel()

	runCase := func(t *testing.T, stunPrimary, stunSecondary string, seedPeerCache bool, wantRoute string) {
		t.Helper()
		w := natlab.New(29)
		key := testHostKey(t)
		sshPub, err := ssh.NewPublicKey(key.Public())
		if err != nil {
			t.Fatal(err)
		}
		hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

		// Caller behind a cone NAT; node behind a public/static-DNAT endpoint
		// that accepts unsolicited inbound UDP but only advertises a private
		// host candidate + public IPv4 srflx candidate.
		callerEP := w.Add("caller", natlab.Cone)
		nodeEP := w.Add("node", natlab.Public)
		defer callerEP.Close()
		defer nodeEP.Close()

		_ = startSim(t, key, "", nodeEP, nil, echoBackend)

		nodeCands := []link.Candidate{
			{Type: "host", Host: "10.0.0.2", Port: int(nodeEP.PublicAddr().Port())},
			candOf("srflx", nodeEP.PublicAddr()),
		}

		var (
			punchMu    sync.Mutex
			punchCands []link.Candidate
			routeMu    sync.Mutex
			gotRoute   string
		)

		tr := newNatlabRelayTransport(
			func(req link.PunchReq) (link.PunchResp, error) {
				punchMu.Lock()
				punchCands = append([]link.Candidate(nil), req.Candidates...)
				punchMu.Unlock()
				return link.PunchResp{
					OK:         true,
					HostKey:    hostKeyLine,
					Candidates: nodeCands,
				}, nil
			},
			nil,
			nil,
		)

		store := newMemCacheStore()
		if seedPeerCache {
			(&peerCache{store: store}).put("relay\x00node.tunn", peerCacheEntry{
				Candidates: nodeCands,
				HostKey:    hostKeyLine,
			})
		}

		var out strings.Builder
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		err = runDialSplice(ctx, Config{
			Relay:          "relay",
			Target:         "node.tunn",
			Port:           "22",
			StunPrimary:    stunPrimary,
			StunSecondary:  stunSecondary,
			Cache:          store,
			HeadStart:      50 * time.Millisecond,
			WanWindow:      1500 * time.Millisecond,
			RelayTransport: tr,
			Log:            io.Discard,
			OnRoute: func(rt link.Route) {
				routeMu.Lock()
				gotRoute = rt.Kind
				routeMu.Unlock()
			},
			newSocket: func() (net.PacketConn, error) { return callerEP, nil },
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				c, srv := net.Pipe()
				go func() {
					buf := make([]byte, 4096)
					n, _ := srv.Read(buf)
					if n > 0 {
						_, _ = srv.Write(buf[:n])
					}
					_ = srv.Close()
				}()
				ch <- &winner{kind: "relay", rw: relayDuplex{c}}
			},
		}, strings.NewReader("blind-wan\n"), &out)
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		if out.String() != "blind-wan\n" {
			t.Fatalf("echo = %q, want %q", out.String(), "blind-wan\n")
		}
		routeMu.Lock()
		rk := gotRoute
		routeMu.Unlock()
		if rk != wantRoute {
			t.Fatalf("route kind = %q, want %q", rk, wantRoute)
		}
		punchMu.Lock()
		cands := punchCands
		punchMu.Unlock()
		for _, c := range cands {
			if c.Type == "srflx" {
				t.Fatalf("expected no caller srflx in PunchReq, got %+v", cands)
			}
		}
	}

	t.Run("stun_timeout_direct_wan", func(t *testing.T) {
		t.Parallel()
		// 192.0.2.7 / 192.0.2.8 (RFC 5737 TEST-NET-1) are unregistered on the
		// virtual WAN, so STUN packets drop silently -> NATStunTimeout.
		runCase(t, "192.0.2.7:3478", "192.0.2.8:3478", false, "direct-wan")
	})

	t.Run("stun_timeout_with_peer_cache_direct_wan", func(t *testing.T) {
		t.Parallel()
		runCase(t, "192.0.2.7:3478", "192.0.2.8:3478", true, "direct-wan")
	})

	t.Run("stun_disabled_skips_direct_wan", func(t *testing.T) {
		t.Parallel()
		runCase(t, "off", "off", false, "relay")
	})
}
