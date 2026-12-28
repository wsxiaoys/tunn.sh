package ping

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"strconv"
	"sync"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/stun"
)

// testHostKeyLine mints a valid ed25519 authorized_keys line, the shape a
// node's PunchResp.HostKey carries.
func testHostKeyLine(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
}

// fakePingTransport is a scripted RelayTransport + DiagTransport: it answers the
// punch, relay, resolve and diag calls from fixed values, so the runner's
// decision logic can be exercised without a node.
type fakePingTransport struct {
	linktest.StubRelayTransport
	resolve      proto.ResolveInfo
	resolveErr   error
	resolveDelay time.Duration
	resolveHook  func(context.Context)
	punchCands   []link.Candidate
	punchErr     error
	hostKey      string
	relays       link.RelayResp
	relayErr     error
	diag         diag.Stream
	diagErr      error
	// diagDelay makes DialDiag take measurable wall-clock time, the way a real
	// relay handshake does. Without it the fake returns in well under a
	// microsecond, and connect_ms (which truncates to whole microseconds) reads
	// 0 — the assertion cannot tell "recorded a fast handshake" from "never
	// recorded". A test that pins connect_ms must inject this.
	diagDelay time.Duration

	// punchCalls counts punch round-trips, so a test can prove the runner
	// skipped a redundant punch.
	punchCalls atomic.Int64
	lastPunch  atomic.Pointer[link.PunchReq]
}

func (f *fakePingTransport) StartPunch(context.Context) (link.RelayPunch, error) {
	f.punchCalls.Add(1)
	if f.punchErr != nil {
		return nil, f.punchErr
	}
	return &fakePunch{
		resp: link.PunchResp{OK: true, HostKey: f.hostKey, Candidates: f.punchCands},
		rec:  &f.lastPunch,
	}, nil
}
func (f *fakePingTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	return f.relays, f.relayErr
}
func (f *fakePingTransport) DialRelay(context.Context) (link.Duplex, error) {
	return nil, errors.New("no relay")
}
func (f *fakePingTransport) Resolve(ctx context.Context) (proto.ResolveInfo, error) {
	if f.resolveHook != nil {
		f.resolveHook(ctx)
	}
	if f.resolveDelay > 0 {
		select {
		case <-time.After(f.resolveDelay):
		case <-ctx.Done():
			return proto.ResolveInfo{}, ctx.Err()
		}
	}
	return f.resolve, f.resolveErr
}
func (f *fakePingTransport) DialDiag(ctx context.Context) (diag.Stream, error) {
	if f.diagDelay > 0 {
		select {
		case <-time.After(f.diagDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.diagErr != nil {
		return nil, f.diagErr
	}
	return f.diag, nil
}

// hostKey is set by the caller via newFakeTransport, since it needs a *testing.T.
type fakePunch struct {
	resp link.PunchResp
	rec  *atomic.Pointer[link.PunchReq]
}

func (p *fakePunch) Exchange(req link.PunchReq) (link.PunchResp, error) {
	if p.rec != nil {
		r := req
		p.rec.Store(&r)
	}
	return p.resp, nil
}
func (p *fakePunch) Close() error { return nil }

// newTestPinger builds a pinger wired to a real loopback UDP socket + QUIC
// transport (so routes that dial behave like production) and a scripted
// transport.
func newTestPinger(t *testing.T, tr link.RelayTransport) *pinger {
	t.Helper()
	p, _ := newTestPingerWithAddr(t, tr)
	return p
}

func newTestPingerWithAddr(t *testing.T, tr link.RelayTransport) (*pinger, *net.UDPAddr) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	localAddr := pc.LocalAddr().(*net.UDPAddr)
	cacheDir := t.TempDir()
	prober := dial.NewProber(dial.ProberConfig{
		NewSocket: func() (net.PacketConn, error) { return pc, nil },
	})
	if err := prober.Init(context.Background()); err != nil {
		_ = pc.Close()
		t.Fatalf("prober.Init: %v", err)
	}
	t.Cleanup(func() {
		prober.Close()
	})
	p := &pinger{
		cfg:       PingConfig{Target: "gpu", Count: 1, CacheDir: cacheDir, Log: io.Discard},
		transport: tr,
		prober:    prober,
	}
	if f, ok := tr.(*fakePingTransport); ok && f.hostKey == "" {
		f.hostKey = testHostKeyLine(t)
	}
	if dt, ok := tr.(DiagTransport); ok {
		p.diagTrans = dt
	}
	return p, localAddr
}

// blackholeCands returns n unreachable host candidates (TEST-NET-1), the private
// interfaces a node advertises ahead of a working address.
func blackholeCands(n int) []link.Candidate {
	out := make([]link.Candidate, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, link.Candidate{Type: "host", Host: fmt.Sprintf("192.0.2.%d", i+1), Port: 9})
	}
	return out
}

// diagNodeKey starts a loopback node sim whose direct leg serves the internal
// diag protocol with token, and returns the node plus its host key (whose public
// half a caller pins).
func diagNodeKey(t *testing.T, token string) (*linktest.TestNode, ed25519.PrivateKey) {
	t.Helper()
	key := linktest.TestHostKey(t)
	node := linktest.StartTestNode(t, key, token, func(c net.Conn) { _ = diag.Serve(c) })
	return node, key
}

// ── WAN route classification ─────────────────────────────────────────────────

func TestRouteWANCallerSymmetric(t *testing.T) {
	t.Parallel()
	node, _ := diagNodeKey(t, "")
	cands := []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}}
	tr := &fakePingTransport{hostKey: node.HostKeyLine, punchCands: cands}
	p := newTestPinger(t, tr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: node.HostKeyLine, Candidates: cands}
	a := p.routeWAN(ctx, nil, stun.NATSymmetric, info)
	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want connected session for symmetric caller -> cone node", a.res)
	}
	got := p.measure(context.Background(), a)
	if got.Status != StatusOK || got.Count != 1 {
		t.Fatalf("measure(direct-wan) = %+v; want status=%s count=1", got, StatusOK)
	}
	if req := tr.lastPunch.Load(); req != nil && hasCandidateType(req.Candidates, "srflx") {
		t.Fatalf("symmetric caller advertised srflx candidates: %+v", req.Candidates)
	}
}

func TestRouteWANCallerSymmetricNodeSymmetric(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{}
	p := newTestPinger(t, tr)
	got := p.routeWAN(context.Background(), nil, stun.NATSymmetric, proto.ResolveInfo{NAT: stun.NATSymmetric})
	if got.res.Status != StatusSkipped || got.res.Detail != "node symmetric NAT" {
		t.Fatalf("routeWAN = %+v; want skipped node symmetric NAT", got.res)
	}
}

func TestRouteWANCallerStunTimeout(t *testing.T) {
	t.Parallel()

	t.Run("cone_node_srflx_succeeds", func(t *testing.T) {
		t.Parallel()
		node, _ := diagNodeKey(t, "")
		cands := []link.Candidate{
			{Type: "host", Host: "10.0.0.2", Port: node.Port},
			{Type: "srflx", Host: "127.0.0.1", Port: node.Port},
		}
		tr := &fakePingTransport{hostKey: node.HostKeyLine, punchCands: cands}
		p := newTestPinger(t, tr)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: node.HostKeyLine, Candidates: cands}
		a := p.routeWAN(ctx, nil, stun.NATStunTimeout, info)
		if a.live == nil {
			t.Fatalf("routeWAN = %+v; want connected session for stun-timeout caller -> cone node", a.res)
		}
		got := p.measure(context.Background(), a)
		if got.Status != StatusOK || got.Count != 1 {
			t.Fatalf("measure(direct-wan) = %+v; want status=%s count=1", got, StatusOK)
		}
		if req := tr.lastPunch.Load(); req != nil && hasCandidateType(req.Candidates, "srflx") {
			t.Fatalf("stun-timeout caller advertised srflx candidates: %+v", req.Candidates)
		}
	})

	t.Run("symmetric_node_still_skips", func(t *testing.T) {
		t.Parallel()
		tr := &fakePingTransport{}
		p := newTestPinger(t, tr)
		got := p.routeWAN(context.Background(), nil, stun.NATStunTimeout, proto.ResolveInfo{NAT: stun.NATSymmetric})
		if got.res.Status != StatusSkipped || got.res.Detail != "node symmetric NAT" {
			t.Fatalf("routeWAN = %+v; want skipped node symmetric NAT", got.res)
		}
		if n := tr.punchCalls.Load(); n != 0 {
			t.Fatalf("punchCalls = %d; want 0", n)
		}
	})

	t.Run("no_node_wan_candidates_skips_no_node_srflx", func(t *testing.T) {
		t.Parallel()
		tr := &fakePingTransport{}
		p := newTestPinger(t, tr)
		got := p.routeWAN(context.Background(), nil, stun.NATStunTimeout, proto.ResolveInfo{
			NAT:        stun.NATCone,
			Candidates: []link.Candidate{{Type: "host", Host: "10.0.0.2", Port: 20433}},
		})
		if got.res.Status != StatusSkipped || got.res.Detail != "no node srflx" {
			t.Fatalf("routeWAN = %+v; want skipped no node srflx", got.res)
		}
		if n := tr.punchCalls.Load(); n != 0 {
			t.Fatalf("punchCalls = %d; want 0", n)
		}
	})
}

func TestRouteWANNoCallerSrflx(t *testing.T) {
	t.Parallel()
	coneSrflx := []link.Candidate{{Type: "srflx", Host: "198.51.100.7", Port: 20433}}
	for _, class := range []string{stun.NATCone, stun.NATUDPBlocked, stun.NATDisabled, stun.NATUnknown} {
		t.Run(class, func(t *testing.T) {
			t.Parallel()
			tr := &fakePingTransport{punchCands: coneSrflx}
			p := newTestPinger(t, tr)
			got := p.routeWAN(context.Background(), nil, class, proto.ResolveInfo{
				NAT:        stun.NATCone,
				HostKey:    tr.hostKey,
				Candidates: coneSrflx,
			})
			if got.res.Status != StatusSkipped || got.res.Detail != "no caller srflx" {
				t.Fatalf("routeWAN(class=%q) = %+v; want skipped no caller srflx", class, got.res)
			}
			if n := tr.punchCalls.Load(); n != 0 {
				t.Fatalf("routeWAN(class=%q) punchCalls = %d; want 0", class, n)
			}
		})
	}
}

func TestRouteWANNodeSymmetric(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{}
	p := newTestPinger(t, tr)
	// Without any caller srflx (IPv4 or IPv6), a symmetric node cannot be
	// reverse-punched and skips with "node symmetric NAT".
	got := p.routeWAN(context.Background(), nil, stun.NATUnknown, proto.ResolveInfo{NAT: stun.NATSymmetric})
	if got.res.Status != StatusSkipped || got.res.Detail != "node symmetric NAT" {
		t.Fatalf("routeWAN (no srflx) = %+v; want skipped node symmetric NAT", got.res)
	}
	// A symmetric caller against a symmetric node skips with "node symmetric
	// NAT" even if srflx or srflx6 is set.
	p.srflx6 = &link.Candidate{Type: "srflx", Host: "2001:db8::99", Port: 50000}
	got = p.routeWAN(context.Background(), &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 42000}, stun.NATSymmetric, proto.ResolveInfo{NAT: stun.NATSymmetric})
	if got.res.Status != StatusSkipped || got.res.Detail != "node symmetric NAT" {
		t.Fatalf("routeWAN (symmetric caller) = %+v; want skipped node symmetric NAT", got.res)
	}
}

// TestRouteWANReversePunchNonConeAndIPv6Only proves routeWAN attempts reverse
// punching against a symmetric node for non-symmetric callers with NATUnknown
// (IPv4 srflx) or IPv6-only srflx6 (srflx == nil), matching live dial.
func TestRouteWANReversePunchNonConeAndIPv6Only(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		callerClass string
		useV4       bool
		useV6       bool
	}{
		{name: "unknown_with_srflx", callerClass: stun.NATUnknown, useV4: true},
		{name: "ipv6_only_srflx6", callerClass: stun.NATUnknown, useV6: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := linktest.TestHostKey(t)
			node := linktest.StartTestNode(t, key, "", func(c net.Conn) { _ = diag.Serve(c) })
			candsCh := make(chan []link.Candidate, 1)
			tr := newWakeNodeTransport(node.HostKeyLine, nil, node.Sim.Tr, nil)
			p, callerAddr := newTestPingerWithAddr(t, tr)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			var srflx *link.Candidate
			if tc.useV4 {
				srflx = &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}
			}
			if tc.useV6 {
				p.srflx6 = &link.Candidate{Type: "srflx", Host: "2001:db8::99", Port: callerAddr.Port}
				// Wrap transport to verify srflx6 is advertised while spraying
				// the loopback caller address so the test does not depend on
				// host IPv6 loopback availability.
				p.transport = newReversePunchCallbackTransport(node.HostKeyLine, func(req link.PunchReq) {
					candsCh <- append([]link.Candidate(nil), req.Candidates...)
					sprayNodePunchPing(node.Sim.Tr, req.Token, []link.Candidate{
						{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port},
					})
				})
			}
			info := proto.ResolveInfo{NAT: stun.NATSymmetric, HostKey: node.HostKeyLine}

			a := p.routeWAN(ctx, srflx, tc.callerClass, info)
			if a.live == nil {
				t.Fatalf("routeWAN = %+v; want connected session via reverse PunchPing prflx", a.res)
			}
			got := p.measure(context.Background(), a)
			if got.Status != StatusOK || got.Count != 1 {
				t.Fatalf("measure(direct-wan) = %+v; want status=%s count=1", got, StatusOK)
			}
			if want := net.JoinHostPort("127.0.0.1", fmt.Sprint(node.Port)); a.detail != want {
				t.Fatalf("routeWAN detail = %q; want %q", a.detail, want)
			}
			if tc.useV6 {
				gotCands := <-candsCh
				foundV6 := false
				for _, c := range gotCands {
					if c == *p.srflx6 {
						foundV6 = true
						break
					}
				}
				if !foundV6 {
					t.Fatalf("PunchReq candidates %+v did not include srflx6 %+v", gotCands, *p.srflx6)
				}
			}
		})
	}
}

func newReversePunchCallbackTransport(hostKey string, onPunch func(link.PunchReq)) *linktest.StubRelayTransport {
	return &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
					if onPunch != nil {
						go onPunch(req)
					}
					return link.PunchResp{OK: true, HostKey: hostKey}, nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) { return nil, errors.New("unused") },
		RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
			return link.RelayResp{Error: "unused"}, nil
		},
	}
}

// TestRouteWANConeCallerSymmetricNodeReversePunch proves the pinger observes a
// reverse PunchPing's source address on its shared punchWaiter and dials that
// prflx endpoint when a cone caller pings a symmetric node advertising no srflx,
// whether the reverse PunchPing arrives before or after PunchResp.
func TestRouteWANConeCallerSymmetricNodeReversePunch(t *testing.T) {
	t.Parallel()
	for _, afterResp := range []bool{false, true} {
		name := "ping_before_resp"
		if afterResp {
			name = "ping_after_resp"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			key := linktest.TestHostKey(t)
			node := linktest.StartTestNode(t, key, "", func(c net.Conn) { _ = diag.Serve(c) })
			var tr link.RelayTransport
			if !afterResp {
				// Symmetric node advertises no WAN/srflx candidates at all.
				tr = newWakeNodeTransport(node.HostKeyLine, nil, node.Sim.Tr, nil)
			} else {
				tr = newDelayedReversePunchTransport(node.HostKeyLine, node.Sim.Tr, 30*time.Millisecond)
			}
			p, callerAddr := newTestPingerWithAddr(t, tr)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()

			srflx := &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}
			info := proto.ResolveInfo{NAT: stun.NATSymmetric, HostKey: node.HostKeyLine}

			a := p.routeWAN(ctx, srflx, stun.NATCone, info)
			if a.live == nil {
				t.Fatalf("routeWAN = %+v; want connected session via reverse PunchPing prflx", a.res)
			}
			got := p.measure(context.Background(), a)
			if got.Status != StatusOK || got.Count != 1 {
				t.Fatalf("measure(direct-wan) = %+v; want status=%s count=1", got, StatusOK)
			}
			if want := net.JoinHostPort("127.0.0.1", fmt.Sprint(node.Port)); a.detail != want {
				t.Fatalf("routeWAN detail = %q; want %q", a.detail, want)
			}
		})
	}
}

// newDelayedReversePunchTransport answers PunchReq immediately with no WAN
// candidates, then sends the node's reverse PunchPing after delay so
// routeDirectReady observes the prflx source address after PunchResp.
func newDelayedReversePunchTransport(hostKey string, nodeTr *quic.Transport, delay time.Duration) *linktest.StubRelayTransport {
	return &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
					cands := append([]link.Candidate(nil), req.Candidates...)
					tok := req.Token
					go func() {
						time.Sleep(delay)
						sprayNodePunchPing(nodeTr, tok, cands)
					}()
					return link.PunchResp{OK: true, HostKey: hostKey}, nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) { return nil, errors.New("unused") },
		RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
			return link.RelayResp{Error: "unused"}, nil
		},
	}
}

func TestRouteWANNoNodeSrflx(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{punchCands: []link.Candidate{{Type: "host", Host: "10.0.0.1", Port: 9999}}}
	p := newTestPinger(t, tr)
	got := p.routeWAN(context.Background(), &link.Candidate{Type: "srflx"}, stun.NATCone, proto.ResolveInfo{})
	if got.res.Status != StatusSkipped || got.res.Detail != "no node srflx" {
		t.Fatalf("routeWAN = %+v; want skipped no node srflx", got.res)
	}
}

func TestRouteLANNoHostCandidates(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{punchCands: []link.Candidate{{Type: "srflx", Host: "203.0.113.5", Port: 5000}}}
	p := newTestPinger(t, tr)
	got := p.routeLAN(context.Background(), proto.ResolveInfo{})
	if got.res.Status != StatusSkipped || got.res.Detail != "no host candidates" {
		t.Fatalf("routeLAN = %+v; want skipped no host candidates", got.res)
	}
}

func TestRouteLANPunchFails(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{punchErr: errors.New("punch refused")}
	p := newTestPinger(t, tr)
	got := p.routeLAN(context.Background(), proto.ResolveInfo{})
	if got.res.Status != StatusFailed || !strings.Contains(got.res.Detail, "punch refused") {
		t.Fatalf("routeLAN = %+v; want failed on punch", got.res)
	}
}

func TestRoutePeerNoRelay(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{relays: link.RelayResp{Error: "no peer relay available"}}
	p := newTestPinger(t, tr)
	got := p.routePeer(context.Background(), nil)
	if got.res.Status != StatusSkipped || got.res.Detail != "no peer relay available" {
		t.Fatalf("routePeer = %+v; want skipped no peer relay available", got.res)
	}
}

// TestSkipRedundantPunch proves the runner consults ResolveInfo.Candidates
// before dialing: a node whose resolve already shows no host (for the LAN route)
// or no srflx (for the WAN route) is skipped at 0ms without a punch round.
func TestSkipRedundantPunch(t *testing.T) {
	t.Parallel()
	// LAN: resolve reports candidates, but none is a host.
	tr := &fakePingTransport{punchCands: []link.Candidate{{Type: "host", Host: "10.0.0.5", Port: 5000}}}
	p := newTestPinger(t, tr)
	lan := p.routeLAN(context.Background(), proto.ResolveInfo{Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 5000}}})
	if lan.res.Status != StatusSkipped || lan.res.Detail != "no host candidates" {
		t.Fatalf("routeLAN = %+v; want skipped no host candidates", lan.res)
	}
	if lan.res.ConnectMs != 0 {
		t.Fatalf("routeLAN connect_ms = %v; want 0 for a pre-check skip", lan.res.ConnectMs)
	}
	if n := tr.punchCalls.Load(); n != 0 {
		t.Fatalf("routeLAN punchCalls = %d; want 0", n)
	}

	// WAN: resolve reports candidates, but none is an srflx.
	tr2 := &fakePingTransport{punchCands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 5000}}}
	p2 := newTestPinger(t, tr2)
	wan := p2.routeWAN(context.Background(), &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 1}, stun.NATCone,
		proto.ResolveInfo{Candidates: []link.Candidate{{Type: "host", Host: "10.0.0.5", Port: 5000}}})
	if wan.res.Status != StatusSkipped || wan.res.Detail != "no node srflx" {
		t.Fatalf("routeWAN = %+v; want skipped no node srflx", wan.res)
	}
	if n := tr2.punchCalls.Load(); n != 0 {
		t.Fatalf("routeWAN punchCalls = %d; want 0", n)
	}
}

// ── parallel candidate racing ────────────────────────────────────────────────

// TestOpenDirectRacesCandidates proves openDirect dials every candidate at once:
// three unreachable host candidates plus a live loopback node connect in well
// under one second, where a serial loop would stall >12s on the blackholes.
func TestOpenDirectRacesCandidates(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{}
	p := newTestPinger(t, tr)
	node, _ := diagNodeKey(t, "tok")

	cands := append(blackholeCands(3), link.Candidate{Type: "host", Host: "127.0.0.1", Port: node.Port})
	start := time.Now()
	live, err := p.openDirect(context.Background(), cands, "tok", node.HostKeyLine, dial.LANDialTimeout)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("openDirect: %v", err)
	}
	if live == nil {
		t.Fatal("openDirect returned no session")
	}
	defer func() { _ = live.close() }()
	if want := net.JoinHostPort("127.0.0.1", fmt.Sprint(node.Port)); live.cand != want {
		t.Fatalf("winner = %q; want %q", live.cand, want)
	}
	if elapsed >= time.Second {
		t.Fatalf("parallel openDirect took %s; want <1s", elapsed)
	}
}

// TestRoutePeerRacesOffers proves routePeer races every offered relay: a dead
// first offer with blackhole candidates must not delay the second offer whose
// host candidates are also blackholes but whose srflx answers.
func TestRoutePeerRacesOffers(t *testing.T) {
	t.Parallel()
	node, nodeKey := diagNodeKey(t, "tok")
	deadKey := linktest.TestHostKey(t)

	cands := append(blackholeCands(2), link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: node.Port})
	tr := &fakePingTransport{relays: link.RelayResp{OK: true, Relays: []link.RelayOffer{
		{Name: "deadOffer1", VNI: 601, Token: "dead", TargetHostKey: linktest.AuthKeyLine(t, deadKey), PunchToken: "deadPunch", Candidates: blackholeCands(2)},
		{Name: "liveOffer2", VNI: 602, Token: "bindTok", TargetHostKey: linktest.AuthKeyLine(t, nodeKey), PunchToken: "tok", Candidates: cands},
	}}}
	p := newTestPinger(t, tr)

	start := time.Now()
	a := p.routePeer(context.Background(), nil)
	elapsed := time.Since(start)
	if a.live == nil {
		t.Fatalf("routePeer = %+v; want a connected session", a.res)
	}
	defer func() { _ = a.live.close() }()
	if a.detail != "via liveOffer2" {
		t.Fatalf("routePeer detail = %q; want via liveOffer2", a.detail)
	}
	if elapsed >= time.Second {
		t.Fatalf("routePeer racing took %s; want <1s", elapsed)
	}
}

// ── startup overlap ──────────────────────────────────────────────────────────

// barrierSTUNServer is a loopback STUN server that signals arrived when it
// receives a binding request and waits for release before answering.
func barrierSTUNServer(t *testing.T, arrived chan<- struct{}, release <-chan struct{}) string {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			b := append([]byte(nil), buf[:n]...)
			go func(b []byte, addr *net.UDPAddr) {
				msg, err := stun.Decode(b)
				if err != nil {
					return
				}
				select {
				case arrived <- struct{}{}:
				default:
				}
				<-release
				mapped := netip.AddrPortFrom(netip.MustParseAddr(addr.IP.String()), uint16(addr.Port))
				_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), addr)
			}(b, addr)
		}
	}()
	return pc.LocalAddr().String()
}

// TestStartupGatherAndResolveOverlap proves gatherNAT and Resolve run
// concurrently: STUN and Resolve rendezvous via channels (a serial startup
// would deadlock until the timeout).
func TestStartupGatherAndResolveOverlap(t *testing.T) {
	t.Parallel()
	stunArrived := make(chan struct{}, 1)
	resolveEntered := make(chan struct{})
	stunAddr := barrierSTUNServer(t, stunArrived, resolveEntered)
	// An old-node ResolveInfo keeps the run on the startup path only.
	tr := &fakePingTransport{
		resolve: proto.ResolveInfo{Name: "gpu", Streams: []string{proto.StreamSSH}},
		resolveHook: func(ctx context.Context) {
			close(resolveEntered)
			select {
			case <-stunArrived:
			case <-ctx.Done():
			}
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := Ping(ctx, PingConfig{
		Target:        "gpu",
		Count:         1,
		Transport:     tr,
		StunPrimary:   stunAddr,
		StunSecondary: "off",
		NewSocket:     func() (net.PacketConn, error) { return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}) },
	})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

// ── 4-route parallel connect + serial measurement ────────────────────────────

// TestOrchestrateParallelConnectSerialMeasure proves orchestrate connects all
// four routes concurrently (all four hit a rendezvous barrier before any
// returns — a serial connect would deadlock) while measuring them one at a time
// (max concurrent measurements == 1).
func TestOrchestrateParallelConnectSerialMeasure(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var arrived atomic.Int64
	allArrived := make(chan struct{})
	connects := make([]func(context.Context) routeAttempt, 4)
	for i := range connects {
		i := i
		connects[i] = func(ctx context.Context) routeAttempt {
			if arrived.Add(1) == 4 {
				close(allArrived)
			}
			select {
			case <-allArrived:
			case <-ctx.Done():
				return routeAttempt{res: RouteResult{Route: fmt.Sprintf("r%d", i), Status: StatusFailed, Detail: "connects did not run in parallel"}}
			}
			return routeAttempt{res: RouteResult{Route: fmt.Sprintf("r%d", i), Status: StatusOK}}
		}
	}

	var inFlight, maxInFlight atomic.Int64
	measure := func(_ context.Context, a routeAttempt) RouteResult {
		n := inFlight.Add(1)
		for {
			m := maxInFlight.Load()
			if n <= m || maxInFlight.CompareAndSwap(m, n) {
				break
			}
		}
		defer inFlight.Add(-1)
		timer := time.NewTimer(15 * time.Millisecond)
		defer timer.Stop()
		select {
		case <-timer.C:
		case <-ctx.Done():
		}
		return a.res
	}

	out := orchestrate(ctx, connects, measure)

	if len(out) != 4 {
		t.Fatalf("routes = %d; want 4", len(out))
	}
	for i, r := range out {
		if r.Status != StatusOK {
			t.Fatalf("route %d = %+v; want ok", i, r)
		}
	}
	if got := maxInFlight.Load(); got != 1 {
		t.Fatalf("max concurrent measurements = %d; want 1", got)
	}
}

// TestOrchestrateMeasuresFastRouteBeforeSlowConnectSettles reproduces the node's
// first-stream timeout killing a healthy tunn-direct/3 route: a rung-3 session
// writes nothing on the wire until its first probe, so the node closes it as
// idle if the caller does not open+use its stream within directPrefaceTimeout.
// When orchestrate deferred every measurement until all connects settled, a
// fast direct route held behind an unrelated slow route (peer-relay routinely
// takes >5s to time out) was torn down before its first probe and reported
// failed APPLICATION_ERROR (remote).
//
// The stand-in node here closes a connection that does not open its first
// stream within 150ms (the real node's directPrefaceTimeout is 5s); the slow
// route blocks until either fast is measured or 400ms elapses (so a regression
// that waits for slow still blows past the 150ms acceptTimeout).
func TestOrchestrateMeasuresFastRouteBeforeSlowConnectSettles(t *testing.T) {
	t.Parallel()
	const (
		acceptTimeout = 150 * time.Millisecond
		slowConnect   = 400 * time.Millisecond
	)
	key := linktest.TestHostKey(t)
	hostKeyLine := linktest.AuthKeyLine(t, key)
	sim := linktest.StartSimV3(t, key, "fast-tok", true, 0, acceptTimeout, linktest.EchoBackend, func(c net.Conn) { _ = diag.Serve(c) })

	p := newTestPinger(t, &fakePingTransport{})

	fastMeasured := make(chan struct{})
	var measuredBeforeSlow atomic.Bool
	var slowDone atomic.Bool
	measure := func(ctx context.Context, a routeAttempt) RouteResult {
		res := p.measure(ctx, a)
		if a.res.Route == RouteWAN {
			measuredBeforeSlow.Store(!slowDone.Load())
			close(fastMeasured)
		}
		return res
	}

	fast := func(ctx context.Context) routeAttempt {
		start := time.Now()
		live, err := p.openDirect(ctx, []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.Port}}, "fast-tok", hostKeyLine, 2*time.Second)
		if err != nil {
			return failedAttempt(RouteResult{Route: RouteWAN}, err.Error(), start)
		}
		return connectedAttempt(RouteResult{Route: RouteWAN}, live, "127.0.0.1", start)
	}
	slow := func(ctx context.Context) routeAttempt {
		start := time.Now()
		timer := time.NewTimer(slowConnect)
		defer timer.Stop()
		select {
		case <-fastMeasured:
		case <-timer.C:
		case <-ctx.Done():
		}
		slowDone.Store(true)
		return failedAttempt(RouteResult{Route: RoutePeer}, "peer-relay timeout", start)
	}

	out := orchestrate(context.Background(), []func(context.Context) routeAttempt{fast, slow}, measure)

	if out[0].Status != StatusOK {
		t.Fatalf("direct route = %+v; want status=%s — a silent rung-3 session was measured after the node's first-stream timeout", out[0], StatusOK)
	}
	if out[0].Count != 1 {
		t.Fatalf("direct route count = %d; want 1", out[0].Count)
	}
	if !measuredBeforeSlow.Load() {
		t.Fatal("fast direct route was not measured before slow connect settled")
	}
	if out[0].ConnectMs <= 0 || out[0].ConnectMs >= float64(slowConnect.Milliseconds()) {
		t.Fatalf("direct ConnectMs = %vms; want >0 and <%d (the connect phase must not include the slow route's wait or the measurement)", out[0].ConnectMs, slowConnect.Milliseconds())
	}
	if out[1].Status != StatusFailed {
		t.Fatalf("slow route = %+v; want failed", out[1])
	}
}

// TestPingRung3SurvivesLongMeasureWaitBehindOtherRoute reproduces `--count 32`
// (or `--bw`) where relay grabs measureMu first and holds it longer than the
// node's directPrefaceTimeout (5s). Because dialCandidate sends a zero-byte
// diag warmup ping on Rung-3 connect, the node's AcceptStream completes and
// hands the stream to diag.Serve immediately, so waiting on measureMu no longer
// kills direct-wan with Application error 0x0.
func TestPingRung3SurvivesLongMeasureWaitBehindOtherRoute(t *testing.T) {
	t.Parallel()
	const (
		acceptTimeout = 150 * time.Millisecond
		measureWait   = 350 * time.Millisecond
	)
	key := linktest.TestHostKey(t)
	hostKeyLine := linktest.AuthKeyLine(t, key)
	sim := linktest.StartSimV3(t, key, "warmup-tok", true, 0, acceptTimeout, linktest.EchoBackend, func(c net.Conn) { _ = diag.Serve(c) })

	p := newTestPinger(t, &fakePingTransport{})
	start := time.Now()
	live, err := p.openDirect(context.Background(), []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.Port}}, "warmup-tok", hostKeyLine, 2*time.Second)
	if err != nil {
		t.Fatalf("openDirect: %v", err)
	}
	// Simulate another route (e.g. relay with --count 32) holding measureMu
	// longer than the node's AcceptStream timeout before direct-wan is measured.
	<-time.After(measureWait)
	res := p.measure(context.Background(), connectedAttempt(RouteResult{Route: RouteWAN}, live, "127.0.0.1", start))
	if res.Status != StatusOK || res.Count != 1 {
		t.Fatalf("direct-wan after %s wait = %+v; want status=%s count=1", measureWait, res, StatusOK)
	}
}

// ── the runner: old node and resolve failure ─────────────────────────────────

func TestPingOldNodeAllRoutesUnsupported(t *testing.T) {
	t.Setenv("TUNN_STUN", "off")
	tr := &fakePingTransport{resolve: proto.ResolveInfo{Name: "gpu", Streams: []string{proto.StreamSSH}}}
	res, err := Ping(context.Background(), PingConfig{
		Target:    "gpu",
		Count:     1,
		Transport: tr,
		NewSocket: func() (net.PacketConn, error) { return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}) },
	})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
	if len(res.Routes) != 4 {
		t.Fatalf("routes = %d; want 4", len(res.Routes))
	}
	for _, rt := range res.Routes {
		if rt.Status != StatusSkipped || rt.Detail != "unsupported (old node)" {
			t.Fatalf("route %s = %+v; want skipped unsupported (old node)", rt.Route, rt)
		}
	}
	if !strings.Contains(res.Verdict, "old node") {
		t.Fatalf("verdict = %q; want it to name the old node", res.Verdict)
	}
}

func TestPingResolveError(t *testing.T) {
	t.Setenv("TUNN_STUN", "off")
	tr := &fakePingTransport{resolveErr: errors.New("gpu: no such node")}
	_, err := Ping(context.Background(), PingConfig{
		Target:    "gpu",
		Transport: tr,
		NewSocket: func() (net.PacketConn, error) { return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)}) },
	})
	if err == nil || !strings.Contains(err.Error(), "no such node") {
		t.Fatalf("Ping err = %v; want the resolve error", err)
	}
}

func TestPingNonDiagTransport(t *testing.T) {
	t.Parallel()
	// StubRelayTransport implements only RelayTransport (no DiagTransport).
	_, err := Ping(context.Background(), PingConfig{Target: "gpu", Transport: &linktest.StubRelayTransport{}})
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Ping err = %v; want diagnostics-not-supported", err)
	}
}

// ── relay route robustness ─────────────────────────────────────────────────

// fakeDiagStream is a DiagStream whose reads always fail and whose Reason is
// fixed, so measure() can be shown to surface the transport reason.
type fakeDiagStream struct{ reason string }

func (f *fakeDiagStream) Read([]byte) (int, error)    { return 0, io.EOF }
func (f *fakeDiagStream) Write(b []byte) (int, error) { return len(b), nil }
func (f *fakeDiagStream) CloseWrite() error           { return nil }
func (f *fakeDiagStream) Close() error                { return nil }
func (f *fakeDiagStream) Reason() string              { return f.reason }

// TestRouteRelaySurfacesReason proves a failing relay measurement reports
// the relay's own reason (an old node or a refusal) rather than a bare EOF.
func TestRouteRelaySurfacesReason(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{diag: &fakeDiagStream{reason: "relay: node too old for diag"}, diagDelay: 2 * time.Millisecond}
	p := newTestPinger(t, tr)
	a := p.routeRelay(context.Background())
	if a.live == nil {
		t.Fatalf("routeRelay = %+v; want a connected session", a.res)
	}
	got := p.measure(context.Background(), a)
	if got.Status != StatusFailed || got.Detail != "relay: node too old for diag" {
		t.Fatalf("measure = %+v; want failed with the surfaced reason", got)
	}
	// connect_ms truncates to whole microseconds, so an instantaneous fake
	// handshake reads 0 and cannot distinguish "recorded" from "forgotten".
	// diagDelay gives the handshake the measurable duration a real relay dial
	// has, so this pins the recording, not the clock's resolution.
	if got.ConnectMs == 0 {
		t.Fatal("relay connect_ms = 0; want the handshake time recorded")
	}
}

// ── PunchPing wakeup (early WAN dial) ────────────────────────────────────────

// wakeNodeTransport answers the punch like a real node: on PunchReq it sprays a
// direct PunchPing at the caller's candidates from the node's own socket, then
// withholds the PunchResp until respGate is closed. That lets a test show the
// caller's PunchPing wakeup dials before the relay's PunchResp comes back, by
// ordering rather than by a wall-clock bound that flakes on a loaded host.
type wakeNodeTransport struct {
	*linktest.StubRelayTransport
	cands        []link.Candidate
	respReturned atomic.Bool
}

func newWakeNodeTransport(hostKey string, cands []link.Candidate, nodeTr *quic.Transport, respGate chan struct{}) *wakeNodeTransport {
	w := &wakeNodeTransport{cands: cands}
	w.StubRelayTransport = &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
					sprayNodePunchPing(nodeTr, req.Token, req.Candidates)
					if respGate != nil {
						<-respGate
					}
					w.respReturned.Store(true)
					return link.PunchResp{OK: true, HostKey: hostKey, Candidates: cands}, nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) { return nil, errors.New("no relay") },
		RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
			return link.RelayResp{}, errors.New("no relay")
		},
	}
	return w
}

// sprayNodePunchPing writes a node PunchPing to each caller candidate several
// times, so a single dropped loopback datagram under -race/parallel load cannot
// lose the reverse punch. A real node retransmits its probes; the caller's
// launched set dedupes the repeated prflx source address.
func sprayNodePunchPing(tr *quic.Transport, tok string, cands []link.Candidate) {
	pkt := link.EncodePunchProbe(link.PunchKindPing, tok)
	for i := 0; i < 5; i++ {
		for _, c := range cands {
			if a, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, fmt.Sprint(c.Port))); err == nil {
				_, _ = tr.WriteTo(pkt, a)
			}
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// TestRouteWANPunchPingBeatsDelayedPunchResp proves routeWAN dials the node's
// known srflx candidates on the direct PunchPing, before the relay's PunchResp
// returns: the PunchResp is withheld entirely (respGate) until routeWAN has
// already returned, so a connected session can only have ridden the wakeup. It
// fails if readNonQUIC drops the PunchPing, because then routeWAN would wait on
// a PunchResp that never comes.
func TestRouteWANPunchPingBeatsDelayedPunchResp(t *testing.T) {
	t.Parallel()
	key := linktest.TestHostKey(t)
	node := linktest.StartTestNode(t, key, "", func(c net.Conn) { _ = diag.Serve(c) })
	gate := make(chan struct{})
	tr := newWakeNodeTransport(node.HostKeyLine, []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}}, node.Sim.Tr, gate)
	p, callerAddr := newTestPingerWithAddr(t, tr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srflx := &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}
	info := proto.ResolveInfo{Candidates: tr.cands, HostKey: node.HostKeyLine}

	// Run routeWAN off the test goroutine so a route that ignores the wakeup and
	// blocks on the withheld PunchResp does not hang the whole test binary; the
	// wait is only a deadlock guard, not a latency assertion — a healthy route
	// connects in milliseconds, and the ordering is pinned by respReturned, not
	// by this clock.
	type outcome struct{ a routeAttempt }
	done := make(chan outcome, 1)
	go func() { done <- outcome{p.routeWAN(ctx, srflx, stun.NATCone, info)} }()

	var a routeAttempt
	select {
	case o := <-done:
		a = o.a
	case <-time.After(30 * time.Second):
		close(gate)
		t.Fatal("routeWAN never returned while the relay's PunchResp was withheld; the PunchPing wakeup did not fire")
	}
	// The PunchResp is still withheld here, so a route that connected cannot
	// have ridden the relay round trip — it rode the direct PunchPing.
	if tr.respReturned.Load() {
		close(gate)
		t.Fatal("the relay's PunchResp returned before routeWAN; the dial did not ride the PunchPing wakeup")
	}
	close(gate) // release the punch goroutine so it can finish instead of leaking
	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want a connected session", a.res)
	}
	defer func() { _ = a.live.close() }()
	if want := net.JoinHostPort("127.0.0.1", fmt.Sprint(node.Port)); a.detail != want {
		t.Fatalf("routeWAN detail = %q; want %q", a.detail, want)
	}
}

// TestRouteWANStaleKnownCandidateFallsBackToPunchResp proves a known srflx
// candidate the punch cannot use (a blackhole port) degrades to the fresh
// candidates the PunchResp names, with no failure: the early dial of the stale
// candidate loses, and the fresh one wins.
func TestRouteWANStaleKnownCandidateFallsBackToPunchResp(t *testing.T) {
	t.Parallel()
	key := linktest.TestHostKey(t)
	node := linktest.StartTestNode(t, key, "", func(c net.Conn) { _ = diag.Serve(c) })
	// The fresh PunchResp names the real node candidate; the caller's
	// ResolveInfo below names a stale one.
	tr := newWakeNodeTransport(node.HostKeyLine, []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}}, node.Sim.Tr, nil)
	p, callerAddr := newTestPingerWithAddr(t, tr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srflx := &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}
	// A stale candidate: 192.0.2.0/24 is TEST-NET-1, never routable.
	stale := link.Candidate{Type: "srflx", Host: "192.0.2.9", Port: 9}
	info := proto.ResolveInfo{Candidates: []link.Candidate{stale}, HostKey: node.HostKeyLine}

	a := p.routeWAN(ctx, srflx, stun.NATCone, info)
	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want a connected session via the fresh PunchResp candidate", a.res)
	}
	defer func() { _ = a.live.close() }()
	if want := net.JoinHostPort("127.0.0.1", fmt.Sprint(node.Port)); a.detail != want {
		t.Fatalf("routeWAN detail = %q; want the fresh candidate %q", a.detail, want)
	}
}

// ── verdict ──────────────────────────────────────────────────────────────────

func TestVerdictFastestDirect(t *testing.T) {
	t.Parallel()
	routes := []RouteResult{
		{Route: RouteLAN, Status: StatusOK, MinMs: 2},
		{Route: RoutePeer, Status: StatusSkipped, Detail: "no peer relay available"},
		{Route: RouteRelay, Status: StatusOK, MinMs: 40},
	}
	got := verdict(routes)
	if !strings.Contains(got, "direct-lan") || !strings.Contains(got, "20.0x faster") {
		t.Fatalf("verdict = %q", got)
	}
}

func TestVerdictRelayFastest(t *testing.T) {
	t.Parallel()
	routes := []RouteResult{
		{Route: RoutePeer, Status: StatusOK, MinMs: 60},
		{Route: RouteRelay, Status: StatusOK, MinMs: 20},
	}
	got := verdict(routes)
	if got != "fastest: relay (20.0ms)" {
		t.Fatalf("verdict = %q", got)
	}
}

func TestVerdictRelayDown(t *testing.T) {
	t.Parallel()
	routes := []RouteResult{
		{Route: RouteLAN, Status: StatusOK, MinMs: 1},
		{Route: RouteRelay, Status: StatusFailed, Detail: "unreachable"},
	}
	got := verdict(routes)
	if !strings.Contains(got, "direct-lan") || !strings.Contains(got, "unreachable") {
		t.Fatalf("verdict = %q", got)
	}
}

func TestVerdictNothingAnswered(t *testing.T) {
	t.Parallel()
	routes := []RouteResult{{Route: RouteLAN, Status: StatusFailed, Detail: "unreachable"}}
	if got := verdict(routes); !strings.Contains(got, "no route") {
		t.Fatalf("verdict = %q", got)
	}
}

// ── formatting ───────────────────────────────────────────────────────────────

func sampleResult() PingResult {
	return PingResult{
		Target: "gpu", CallerNAT: "cone", NodeNAT: "cone", Region: "fra",
		Routes: []RouteResult{
			{Route: RouteLAN, Status: StatusOK, Detail: "10.0.0.5:53412", Count: 5, MinMs: 0.4, AvgMs: 0.6, P95Ms: 1.1, ConnectMs: 3.2},
			{Route: RouteWAN, Status: StatusSkipped, Detail: "node symmetric NAT"},
			{Route: RoutePeer, Status: StatusOK, Detail: "via mac", Count: 5, MinMs: 12.3, AvgMs: 15.1, P95Ms: 22.0, UpMbs: 3.2, DownMbs: 9.9, ConnectMs: 145.5},
			{Route: RouteRelay, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 41.0, AvgMs: 44.2, P95Ms: 60.5, ConnectMs: 210.0},
		},
		Verdict: "fastest: direct-lan (0.4ms vs relay 41.0ms, 102.5x faster)",
	}
}

func TestWriteHuman(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	sampleResult().WriteHuman(&b)
	out := b.String()
	for _, want := range []string{"tunn ping gpu", "you cone", "node cone",
		"direct-lan", "10.0.0.5:53412", "0.4 / 0.6 / 1.1", "direct-wan", "node symmetric NAT",
		"peer-relay", "via mac", "up/down MB/s", "3.2 / 9.9", "relay",
		"fastest: direct-lan"} {
		if !strings.Contains(out, want) {
			t.Fatalf("human output missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "region") {
		t.Errorf("human output must not name a region:\n%s", out)
	}
	if strings.Contains(out, "connect") {
		t.Errorf("human output must not add a connect_ms column:\n%s", out)
	}
}

func TestWriteHumanNoBwOmitsColumn(t *testing.T) {
	t.Parallel()
	res := PingResult{
		Target: "gpu",
		Routes: []RouteResult{
			{Route: RouteLAN, Status: StatusOK, Detail: "10.0.0.5:53412", Count: 5, MinMs: 0.4, AvgMs: 0.6, P95Ms: 1.1},
			{Route: RouteRelay, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 41, AvgMs: 44, P95Ms: 60},
		},
		Verdict: "fastest: direct-lan (0.4ms vs relay 41.0ms, 102.5x faster)",
	}
	var b strings.Builder
	res.WriteHuman(&b)
	if strings.Contains(b.String(), "up/down MB/s") {
		t.Fatalf("human output should omit the bw column when no --bw ran:\n%s", b.String())
	}
}

func TestWriteJSONRoundTrips(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	if err := sampleResult().WriteJSON(&b); err != nil {
		t.Fatal(err)
	}
	var got PingResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(b.String())), &got); err != nil {
		t.Fatalf("json: %v\n%s", err, b.String())
	}
	if got.Target != "gpu" || got.CallerNAT != "cone" || len(got.Routes) != 4 {
		t.Fatalf("round-tripped = %+v", got)
	}
	if got.Routes[0].MinMs != 0.4 || got.Routes[2].DownMbs != 9.9 {
		t.Fatalf("round-tripped routes = %+v", got.Routes)
	}
	if got.Routes[0].ConnectMs != 3.2 || got.Routes[2].ConnectMs != 145.5 {
		t.Fatalf("round-tripped connect_ms = %+v", got.Routes)
	}
	// The skipped direct-wan route carries no connect_ms (omitempty, 0).
	if n := strings.Count(b.String(), "connect_ms"); n != 3 {
		t.Fatalf("connect_ms appeared %d times; want 3 (skipped route omits it):\n%s", n, b.String())
	}
}

func TestAmpPeerRelayFormattingAndVerdict(t *testing.T) {
	t.Parallel()
	ampRoutes := []RouteResult{
		{Route: RouteLAN, Status: StatusSkipped, Detail: "no host candidates"},
		{Route: RouteWAN, Status: StatusSkipped, Detail: "node symmetric NAT"},
		{Route: RoutePeer, Amp: true, Status: StatusOK, Detail: "via amp-fra-1", Count: 5, MinMs: 12.0, AvgMs: 14.0, P95Ms: 18.0},
		{Route: RouteRelay, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 48.0, AvgMs: 50.0, P95Ms: 55.0},
	}
	gotVerdict := verdict(ampRoutes)
	if !strings.HasPrefix(gotVerdict, "fastest: amp (12.0ms vs relay 48.0ms") {
		t.Fatalf("amp verdict = %q, want prefix %q", gotVerdict, "fastest: amp (12.0ms vs relay 48.0ms")
	}

	res := PingResult{Target: "gpu", Routes: ampRoutes, Verdict: gotVerdict}
	var human strings.Builder
	res.WriteHuman(&human)
	out := human.String()
	if !strings.Contains(out, "\namp ") {
		t.Fatalf("human output missing amp route row:\n%s", out)
	}
	if strings.Contains(out, "peer-relay") {
		t.Fatalf("human output should display amp instead of peer-relay when Amp=true:\n%s", out)
	}

	var js strings.Builder
	if err := res.WriteJSON(&js); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(js.String(), `"route":"peer-relay","amp":true`) {
		t.Fatalf("JSON output missing route=peer-relay + amp=true:\n%s", js.String())
	}

	// Non-amp peer-relay keeps "peer-relay" in verdict, human table, and omits amp in JSON.
	inRoomRoutes := []RouteResult{
		{Route: RoutePeer, Amp: false, Status: StatusOK, Detail: "via mac", Count: 5, MinMs: 10.0, AvgMs: 11.0, P95Ms: 12.0},
		{Route: RouteRelay, Status: StatusOK, Detail: "relay", Count: 5, MinMs: 40.0, AvgMs: 42.0, P95Ms: 45.0},
	}
	inRoomVerdict := verdict(inRoomRoutes)
	if !strings.HasPrefix(inRoomVerdict, "fastest: peer-relay (10.0ms") {
		t.Fatalf("in-room verdict = %q, want prefix %q", inRoomVerdict, "fastest: peer-relay (10.0ms")
	}
	var inRoomJS strings.Builder
	if err := (PingResult{Target: "gpu", Routes: inRoomRoutes, Verdict: inRoomVerdict}).WriteJSON(&inRoomJS); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(inRoomJS.String(), `"amp"`) {
		t.Fatalf("non-amp JSON must omit amp field:\n%s", inRoomJS.String())
	}
}

// TestRouteWANAllowsSplitExit pins that routeWAN treats NATSplitExit on the
// node or caller as punch-usable (never skipping with "node symmetric NAT"),
// while still skipping NATSymmetric on the node.
func TestRouteWANAllowsSplitExit(t *testing.T) {
	t.Parallel()
	p := newTestPinger(t, &fakePingTransport{})
	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 42000}

	// Node with NATSymmetric and no caller srflx skips immediately with "node symmetric NAT".
	sym := p.routeWAN(context.Background(), nil, stun.NATSplitExit, proto.ResolveInfo{
		NAT:        stun.NATSymmetric,
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.20", Port: 43000}},
	})
	if sym.res.Status != StatusSkipped || sym.res.Detail != "node symmetric NAT" {
		t.Fatalf("symmetric node: got %+v, want skipped/node symmetric NAT", sym.res)
	}

	// Node with NATSplitExit and empty candidates skips only for "no node srflx"
	// (NOT "node symmetric NAT"), proving ipv4PunchUsable is true for split-exit.
	split := p.routeWAN(context.Background(), srflx, stun.NATSplitExit, proto.ResolveInfo{
		NAT:        stun.NATSplitExit,
		Candidates: []link.Candidate{},
	})
	if split.res.Status != StatusSkipped || split.res.Detail != "no node srflx" {
		t.Fatalf("split-exit node (no cands): got %+v, want skipped/no node srflx", split.res)
	}
}

// TestRoutePeerFailsFastWithoutCallerSrflx: a caller with no srflx and a cone-NAT
// R that advertises no public IP has no plausible path to the peer relay, so
// routePeer gives up at once (the srflx dial is skipped) instead of stalling the
// full candidate timeout.
func TestRoutePeerFailsFastWithoutCallerSrflx(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{relays: link.RelayResp{OK: true, Relays: []link.RelayOffer{{
		Name:          "coneR",
		VNI:           105,
		Token:         "tok",
		TargetHostKey: testHostKeyLine(t),
		PunchToken:    "punchConeR",
		Candidates:    []link.Candidate{{Type: "srflx", Host: "198.51.100.7", Port: 9}},
	}}}}
	p := newTestPinger(t, tr)

	start := time.Now()
	a := p.routePeer(context.Background(), nil)
	elapsed := time.Since(start)
	if a.live != nil {
		t.Fatal("routePeer connected to an unreachable relay")
	}
	if elapsed >= time.Second {
		t.Fatalf("routePeer took %s; want a fast fail well under the 4.4s stall", elapsed)
	}
}

// newControlledPunchTransport delivers a PunchPing (via onExchange) and holds
// the PunchResp behind respGate so tests can deterministically order
// known-candidate dials relative to PunchResp arrival.
func newControlledPunchTransport(hostKey string, cands []link.Candidate, respGate <-chan struct{}, onExchange func(tok string)) *linktest.StubRelayTransport {
	return &linktest.StubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return &linktest.PunchFunc{
				ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
					if onExchange != nil {
						onExchange(req.Token)
					}
					if respGate != nil {
						<-respGate
					}
					return link.PunchResp{
						OK:         true,
						HostKey:    hostKey,
						Candidates: cands,
					}, nil
				},
			}, nil
		},
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			return nil, errors.New("unused")
		},
		RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
			return link.RelayResp{Error: "unused"}, nil
		},
	}
}

// TestRouteDirectReadyDeduplicatesKnownAndPunchResp verifies that
// routeDirectReady's unified launchedSet deduplicates identical candidates
// across `known` and `PunchResp` both while `known` is still in flight and
// after `known` has already failed (terminating cleanly without hanging).
func TestRouteDirectReadyDeduplicatesKnownAndPunchResp(t *testing.T) {
	t.Parallel()

	t.Run("known_still_inflight", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		cand := link.Candidate{Type: "srflx", Host: "198.51.100.5", Port: 4433}
		candKey := net.JoinHostPort(cand.Host, strconv.Itoa(cand.Port))

		respGate := make(chan struct{})
		dialStarted := make(chan struct{}, 4)
		releaseDial := make(chan struct{})
		punchCh := make(chan net.Addr, 4)

		tr := newControlledPunchTransport(hostKey, []link.Candidate{cand}, respGate, func(string) {
			punchCh <- &net.UDPAddr{IP: net.ParseIP("198.51.100.5"), Port: 4433}
		})
		p, _ := newRecordingTestPinger(t, tr, false, false, nil)
		p.watchPunchFn = func(string) <-chan net.Addr { return punchCh }
		p.unwatchPunchFn = func(string) {}

		var (
			mu        sync.Mutex
			dialCount = map[string]int{}
		)
		p.dialCandidateFn = func(ctx context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
			k := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
			mu.Lock()
			dialCount[k]++
			mu.Unlock()
			dialStarted <- struct{}{}
			<-releaseDial
			return nil, errors.New("dial failed")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
		info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: hostKey, Candidates: []link.Candidate{cand}}

		done := make(chan routeAttempt, 1)
		go func() { done <- p.routeWAN(ctx, srflx, stun.NATCone, info) }()

		<-dialStarted
		close(respGate)
		time.Sleep(30 * time.Millisecond)
		close(releaseDial)

		select {
		case a := <-done:
			if a.res.Status != StatusFailed {
				t.Fatalf("routeWAN = %+v; want status=%s", a.res, StatusFailed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("routeWAN hung")
		}

		mu.Lock()
		got := dialCount[candKey]
		mu.Unlock()
		if got != 1 {
			t.Fatalf("dialCount[%s] = %d; want 1 (no double-dial across known and PunchResp)", candKey, got)
		}
	})

	t.Run("known_failed_before_resp", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		cand := link.Candidate{Type: "srflx", Host: "198.51.100.6", Port: 4433}
		candKey := net.JoinHostPort(cand.Host, strconv.Itoa(cand.Port))

		respGate := make(chan struct{})
		knownFailed := make(chan struct{}, 4)
		punchCh := make(chan net.Addr, 4)

		tr := newControlledPunchTransport(hostKey, []link.Candidate{cand}, respGate, func(string) {
			punchCh <- &net.UDPAddr{IP: net.ParseIP("198.51.100.6"), Port: 4433}
		})
		p, _ := newRecordingTestPinger(t, tr, false, false, nil)
		p.watchPunchFn = func(string) <-chan net.Addr { return punchCh }
		p.unwatchPunchFn = func(string) {}

		var (
			mu        sync.Mutex
			dialCount = map[string]int{}
		)
		p.dialCandidateFn = func(ctx context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
			k := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
			mu.Lock()
			dialCount[k]++
			mu.Unlock()
			knownFailed <- struct{}{}
			return nil, errors.New("known failed early")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
		info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: hostKey, Candidates: []link.Candidate{cand}}

		done := make(chan routeAttempt, 1)
		go func() { done <- p.routeWAN(ctx, srflx, stun.NATCone, info) }()

		<-knownFailed
		time.Sleep(30 * time.Millisecond)
		close(respGate)

		select {
		case a := <-done:
			if a.res.Status != StatusFailed {
				t.Fatalf("routeWAN = %+v; want status=%s", a.res, StatusFailed)
			}
			if !strings.Contains(a.res.Detail, "known failed early") {
				t.Fatalf("routeWAN detail = %q; want to preserve known failure error", a.res.Detail)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("routeWAN hung when known failed before PunchResp returned identical candidates")
		}

		mu.Lock()
		got := dialCount[candKey]
		mu.Unlock()
		if got != 1 {
			t.Fatalf("dialCount[%s] = %d; want 1 (no double-dial)", candKey, got)
		}
	})
}
