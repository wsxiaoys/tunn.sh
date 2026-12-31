package ping

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/device"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/stun"
)

// ── Static skip / fail matrix ────────────────────────────────────────────────

func TestRouteSkipAndFailMatrix(t *testing.T) {
	t.Parallel()
	callerSrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 42000}
	nodeSrflx := []link.Candidate{{Type: "srflx", Host: "198.51.100.7", Port: 20433}}
	nodeHost := []link.Candidate{{Type: "host", Host: "10.0.0.2", Port: 20433}}

	cases := []struct {
		name           string
		tr             func() *fakePingTransport
		run            func(p *pinger, tr *fakePingTransport) routeAttempt
		wantStatus     string
		wantDetail     string
		wantDetailSub  string
		wantZeroPunch  bool
		wantZeroConnMs bool
	}{
		{
			name: "wan_symmetric_node_unknown_caller_no_srflx",
			tr:   func() *fakePingTransport { return &fakePingTransport{} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, stun.NATUnknown, proto.ResolveInfo{NAT: stun.NATSymmetric})
			},
			wantStatus: StatusSkipped, wantDetail: "node symmetric NAT", wantZeroPunch: true,
		},
		{
			name: "wan_symmetric_caller_symmetric_node_with_srflx_and_srflx6",
			tr:   func() *fakePingTransport { return &fakePingTransport{} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				p.srflx6 = &link.Candidate{Type: "srflx", Host: "2001:db8::99", Port: 50000}
				return p.routeWAN(context.Background(), callerSrflx, stun.NATSymmetric, proto.ResolveInfo{NAT: stun.NATSymmetric})
			},
			wantStatus: StatusSkipped, wantDetail: "node symmetric NAT", wantZeroPunch: true,
		},
		{
			name: "wan_stun_timeout_symmetric_node",
			tr:   func() *fakePingTransport { return &fakePingTransport{} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, stun.NATStunTimeout, proto.ResolveInfo{NAT: stun.NATSymmetric})
			},
			wantStatus: StatusSkipped, wantDetail: "node symmetric NAT", wantZeroPunch: true,
		},
		{
			name: "wan_stun_timeout_no_node_wan_cands",
			tr:   func() *fakePingTransport { return &fakePingTransport{} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, stun.NATStunTimeout, proto.ResolveInfo{NAT: stun.NATCone, Candidates: nodeHost})
			},
			wantStatus: StatusSkipped, wantDetail: "no node srflx", wantZeroPunch: true,
		},
		{
			name: "wan_split_exit_caller_symmetric_node",
			tr:   func() *fakePingTransport { return &fakePingTransport{} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, stun.NATSplitExit, proto.ResolveInfo{NAT: stun.NATSymmetric, Candidates: nodeSrflx})
			},
			wantStatus: StatusSkipped, wantDetail: "node symmetric NAT", wantZeroPunch: true,
		},
		{
			name: "wan_split_exit_node_empty_cands",
			tr:   func() *fakePingTransport { return &fakePingTransport{} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), callerSrflx, stun.NATSplitExit, proto.ResolveInfo{NAT: stun.NATSplitExit, Candidates: []link.Candidate{}})
			},
			wantStatus: StatusSkipped, wantDetail: "no node srflx",
		},
		{
			name: "wan_classic_no_node_srflx",
			tr:   func() *fakePingTransport { return &fakePingTransport{punchCands: nodeHost} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), &link.Candidate{Type: "srflx"}, stun.NATCone, proto.ResolveInfo{})
			},
			wantStatus: StatusSkipped, wantDetail: "no node srflx",
		},
		{
			name: "wan_precheck_skips_redundant_punch",
			tr:   func() *fakePingTransport { return &fakePingTransport{punchCands: nodeSrflx} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), callerSrflx, stun.NATCone, proto.ResolveInfo{Candidates: nodeHost})
			},
			wantStatus: StatusSkipped, wantDetail: "no node srflx", wantZeroPunch: true,
		},
		{
			name: "lan_classic_no_host_cands",
			tr:   func() *fakePingTransport { return &fakePingTransport{punchCands: nodeSrflx} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeLAN(context.Background(), proto.ResolveInfo{})
			},
			wantStatus: StatusSkipped, wantDetail: "no host candidates",
		},
		{
			name: "lan_precheck_skips_redundant_punch",
			tr:   func() *fakePingTransport { return &fakePingTransport{punchCands: nodeHost} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeLAN(context.Background(), proto.ResolveInfo{Candidates: nodeSrflx})
			},
			wantStatus: StatusSkipped, wantDetail: "no host candidates", wantZeroPunch: true, wantZeroConnMs: true,
		},
		{
			name: "lan_punch_fails",
			tr:   func() *fakePingTransport { return &fakePingTransport{punchErr: errors.New("punch refused")} },
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeLAN(context.Background(), proto.ResolveInfo{})
			},
			wantStatus: StatusFailed, wantDetailSub: "punch refused",
		},
		{
			name: "peer_no_relay",
			tr: func() *fakePingTransport {
				return &fakePingTransport{relays: link.RelayResp{Error: "no peer relay available"}}
			},
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routePeer(context.Background(), nil)
			},
			wantStatus: StatusSkipped, wantDetail: "no peer relay available",
		},
	}

	for _, class := range []string{stun.NATCone, stun.NATUDPBlocked, stun.NATDisabled, stun.NATUnknown} {
		class := class
		cases = append(cases, struct {
			name           string
			tr             func() *fakePingTransport
			run            func(p *pinger, tr *fakePingTransport) routeAttempt
			wantStatus     string
			wantDetail     string
			wantDetailSub  string
			wantZeroPunch  bool
			wantZeroConnMs bool
		}{
			name: "wan_no_caller_srflx_" + class,
			tr:   func() *fakePingTransport { return &fakePingTransport{punchCands: nodeSrflx} },
			run: func(p *pinger, tr *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, class, proto.ResolveInfo{
					NAT: stun.NATCone, HostKey: tr.hostKey, Candidates: nodeSrflx,
				})
			},
			wantStatus: StatusSkipped, wantDetail: "no caller srflx", wantZeroPunch: true,
		})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := tc.tr()
			p := newTestPinger(t, tr)
			got := tc.run(p, tr)
			if got.res.Status != tc.wantStatus {
				t.Fatalf("status = %q, want %q (res=%+v)", got.res.Status, tc.wantStatus, got.res)
			}
			if tc.wantDetail != "" && got.res.Detail != tc.wantDetail {
				t.Fatalf("detail = %q, want %q", got.res.Detail, tc.wantDetail)
			}
			if tc.wantDetailSub != "" && !strings.Contains(got.res.Detail, tc.wantDetailSub) {
				t.Fatalf("detail = %q, want substring %q", got.res.Detail, tc.wantDetailSub)
			}
			if tc.wantZeroPunch && tr.punchCalls.Load() != 0 {
				t.Fatalf("punchCalls = %d; want 0", tr.punchCalls.Load())
			}
			if tc.wantZeroConnMs && got.res.ConnectMs != 0 {
				t.Fatalf("connect_ms = %v; want 0", got.res.ConnectMs)
			}
		})
	}
}

// ── WAN NAT classification & reverse punch ───────────────────────────────────

func TestRouteWANConnectedNATClasses(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		callerClass string
		extraHost   bool
	}{
		{name: "caller_symmetric", callerClass: stun.NATSymmetric},
		{name: "caller_stun_timeout", callerClass: stun.NATStunTimeout, extraHost: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node, _ := diagNodeKey(t, "")
			var cands []link.Candidate
			if tc.extraHost {
				cands = append(cands, link.Candidate{Type: "host", Host: "10.0.0.2", Port: node.Port})
			}
			cands = append(cands, link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: node.Port})
			tr := &fakePingTransport{hostKey: node.HostKeyLine, punchCands: cands}
			p := newTestPinger(t, tr)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: node.HostKeyLine, Candidates: cands}
			a := p.routeWAN(ctx, nil, tc.callerClass, info)
			if a.live == nil {
				t.Fatalf("routeWAN = %+v; want connected session", a.res)
			}
			got := p.measure(context.Background(), a)
			if got.Status != StatusOK || got.Count != 1 {
				t.Fatalf("measure(direct-wan) = %+v; want status=%s count=1", got, StatusOK)
			}
			if req := tr.lastPunch.Load(); req != nil && hasCandidateType(req.Candidates, "srflx") {
				t.Fatalf("%s caller advertised srflx candidates: %+v", tc.callerClass, req.Candidates)
			}
		})
	}
}

// TestRouteWANReversePunch proves routeWAN dials the reverse PunchPing prflx
// source against a symmetric node for NATUnknown (IPv4/IPv6-only) and cone
// callers whether the reverse PunchPing arrives before or after PunchResp.
func TestRouteWANReversePunch(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name        string
		callerClass string
		useV4       bool
		useV6       bool
		afterResp   bool
	}{
		{name: "unknown_with_srflx", callerClass: stun.NATUnknown, useV4: true},
		{name: "ipv6_only_srflx6", callerClass: stun.NATUnknown, useV6: true},
		{name: "cone_ping_before_resp", callerClass: stun.NATCone, useV4: true},
		{name: "cone_ping_after_resp", callerClass: stun.NATCone, useV4: true, afterResp: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node, _ := diagNodeKey(t, "")
			candsCh := make(chan []link.Candidate, 1)
			tr := newWakeNodeTransport(node.HostKeyLine, nil, node.Sim.Tr, nil)
			p, callerAddr := newTestPingerWithAddr(t, tr)

			var srflx *link.Candidate
			if tc.useV4 {
				srflx = &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}
			}
			if tc.useV6 {
				p.srflx6 = &link.Candidate{Type: "srflx", Host: "2001:db8::99", Port: callerAddr.Port}
				tr.onExchange = func(req link.PunchReq) {
					go func() {
						candsCh <- append([]link.Candidate(nil), req.Candidates...)
						sprayNodePunchPing(node.Sim.Tr, req.Token, []link.Candidate{
							{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port},
						})
					}()
				}
			} else if tc.afterResp {
				tr.onExchange = func(req link.PunchReq) {
					cands := append([]link.Candidate(nil), req.Candidates...)
					tok := req.Token
					go func() {
						time.Sleep(30 * time.Millisecond)
						sprayNodePunchPing(node.Sim.Tr, tok, cands)
					}()
				}
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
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

// ── Parallel candidate & offer racing ────────────────────────────────────────

func TestOpenDirectRacesCandidates(t *testing.T) {
	t.Parallel()
	p := newTestPinger(t, &fakePingTransport{})
	node, _ := diagNodeKey(t, "tok")

	cands := append(blackholeCands(3), link.Candidate{Type: "host", Host: "127.0.0.1", Port: node.Port})
	start := time.Now()
	live, err := p.openDirect(context.Background(), cands, "tok", node.HostKeyLine, dial.LANDialTimeout)
	elapsed := time.Since(start)
	if err != nil || live == nil {
		t.Fatalf("openDirect: live=%v err=%v", live, err)
	}
	defer func() { _ = live.close() }()
	if want := net.JoinHostPort("127.0.0.1", fmt.Sprint(node.Port)); live.cand != want {
		t.Fatalf("winner = %q; want %q", live.cand, want)
	}
	if elapsed >= time.Second {
		t.Fatalf("parallel openDirect took %s; want <1s", elapsed)
	}
}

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
		t.Fatalf("routePeer took %s; want fast fail <1s", elapsed)
	}
}

func TestRoutePeerDialsAmpSRFLXWithoutCallerSrflx(t *testing.T) {
	t.Parallel()
	tr := &fakePingTransport{relays: link.RelayResp{OK: true, Relays: []link.RelayOffer{
		{
			Name:          "coneR",
			VNI:           105,
			Token:         "tok-cone",
			TargetHostKey: testHostKeyLine(t),
			PunchToken:    "punchConeR",
			Candidates:    []link.Candidate{{Type: "srflx", Host: "198.51.100.7", Port: 9}},
		},
		{
			Name:          "ampR",
			VNI:           106,
			Token:         "tok-amp",
			TargetHostKey: testHostKeyLine(t),
			PunchToken:    "punchAmpR",
			Amp:           true,
			Candidates:    []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 41641}},
		},
	}}}
	p := newTestPinger(t, tr)
	var (
		mu     sync.Mutex
		dialed []dial.ProbeTarget
	)
	p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
		mu.Lock()
		dialed = append(dialed, tg)
		mu.Unlock()
		return nil, errors.New("stop")
	}

	_ = p.routePeer(context.Background(), nil)
	if len(dialed) != 1 {
		t.Fatalf("dialed %d target(s), want 1 (%+v)", len(dialed), dialed)
	}
	if dialed[0].Detail != "via ampR" || !dialed[0].Amp || dialed[0].Allow0RTT {
		t.Fatalf("dialed[0] = (detail=%q, amp=%v, allow0RTT=%v), want (\"via ampR\", true, false)", dialed[0].Detail, dialed[0].Amp, dialed[0].Allow0RTT)
	}
}

// ── IPv6 candidate filtering ─────────────────────────────────────────────────

func TestPingRoutesSkipUnreachableIPv6(t *testing.T) {
	t.Parallel()

	noDialCases := []struct {
		name          string
		tr            func(t *testing.T) *fakePingTransport
		run           func(p *pinger, tr *fakePingTransport) routeAttempt
		wantStatus    string
		wantDetail    string
		wantZeroPunch bool
	}{
		{
			name: "routeLAN_only_ULA_skipped",
			tr:   func(*testing.T) *fakePingTransport { return &fakePingTransport{} },
			run: func(p *pinger, tr *fakePingTransport) routeAttempt {
				return p.routeLAN(context.Background(), proto.ResolveInfo{
					HostKey:    tr.hostKey,
					Candidates: []link.Candidate{{Type: "host", Host: "fd00:db8::1", Port: 4433}},
				})
			},
			wantStatus: StatusSkipped, wantDetail: "no host candidates", wantZeroPunch: true,
		},
		{
			name: "routeLAN_classic_fallback_only_ULA_skipped",
			tr: func(*testing.T) *fakePingTransport {
				return &fakePingTransport{punchCands: []link.Candidate{{Type: "host", Host: "fd00:db8::1", Port: 4433}}}
			},
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeLAN(context.Background(), proto.ResolveInfo{})
			},
			wantStatus: StatusSkipped, wantDetail: "no host candidates",
		},
		{
			name: "routeWAN_no_caller_srflx_skips_unroutable_global_v6",
			tr: func(*testing.T) *fakePingTransport {
				return &fakePingTransport{punchCands: []link.Candidate{
					{Type: "srflx", Host: "198.51.100.1", Port: 4433},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
					{Type: "srflx", Host: "2001:db8::2", Port: 4433},
				}}
			},
			run: func(p *pinger, tr *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, stun.NATUnknown, proto.ResolveInfo{
					NAT: stun.NATCone, HostKey: tr.hostKey, Candidates: tr.punchCands,
				})
			},
			wantStatus: StatusSkipped, wantDetail: "no caller srflx", wantZeroPunch: true,
		},
		{
			name: "routeWAN_symmetric_node_skips_unroutable_global_v6",
			tr: func(*testing.T) *fakePingTransport {
				return &fakePingTransport{punchCands: []link.Candidate{
					{Type: "srflx", Host: "198.51.100.1", Port: 4433},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
				}}
			},
			run: func(p *pinger, tr *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, stun.NATUnknown, proto.ResolveInfo{
					NAT: stun.NATSymmetric, HostKey: tr.hostKey, Candidates: tr.punchCands,
				})
			},
			wantStatus: StatusSkipped, wantDetail: "node symmetric NAT",
		},
		{
			name: "routePeer_only_unroutable_v6_fails_fast",
			tr: func(t *testing.T) *fakePingTransport {
				return &fakePingTransport{relays: link.RelayResp{
					OK: true,
					Relays: []link.RelayOffer{{
						Name: "r-v6-only", VNI: 78, Token: "bind-tok",
						TargetHostKey: testHostKeyLine(t), PunchToken: "punch-tok",
						Candidates: []link.Candidate{
							{Type: "host", Host: "fd00:db8::1", Port: 4433},
							{Type: "host", Host: "2001:db8::1", Port: 4433},
						},
					}},
				}}
			},
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routePeer(context.Background(), nil)
			},
			wantStatus: StatusFailed,
		},
	}

	for _, tc := range noDialCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := tc.tr(t)
			p, rec := newRecordingTestPinger(t, tr, false, false, nil)
			a := tc.run(p, tr)
			if a.live != nil {
				_ = a.live.close()
				t.Fatalf("%s connected unexpectedly", tc.name)
			}
			if a.res.Status != tc.wantStatus || (tc.wantDetail != "" && a.res.Detail != tc.wantDetail) {
				t.Fatalf("%s = %+v; want status=%s detail=%q", tc.name, a.res, tc.wantStatus, tc.wantDetail)
			}
			if tc.wantZeroPunch && tr.punchCalls.Load() != 0 {
				t.Fatalf("expected 0 punch calls, got %d", tr.punchCalls.Load())
			}
			if got := rec.seen(); len(got) != 0 {
				t.Fatalf("expected no dialed addresses, got %v", got)
			}
		})
	}

	ipv4OnlyCases := []struct {
		name      string
		setup     func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt)
		wantSkips []string
	}{
		{
			name: "routeLAN_mixed_ULA_and_IPv4_dials_only_IPv4",
			setup: func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt) {
				node, _ := diagNodeKey(t, "")
				cands := []link.Candidate{
					{Type: "host", Host: "fd00:db8::1", Port: 4433},
					{Type: "host", Host: "127.0.0.1", Port: node.Port},
				}
				return &fakePingTransport{hostKey: node.HostKeyLine, punchCands: cands}, func(p *pinger) routeAttempt {
					return p.routeLAN(context.Background(), proto.ResolveInfo{HostKey: node.HostKeyLine, Candidates: cands})
				}
			},
			wantSkips: []string{"fd00:db8::1"},
		},
		{
			name: "routeWAN_ipv4_punch_usable_dials_only_ipv4_srflx",
			setup: func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt) {
				node, _ := diagNodeKey(t, "")
				cands := []link.Candidate{
					{Type: "srflx", Host: "127.0.0.1", Port: node.Port},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
					{Type: "srflx", Host: "2001:db8::2", Port: 4433},
				}
				callerSrflx := &link.Candidate{Type: "srflx", Host: "198.51.100.99", Port: 50000}
				return &fakePingTransport{hostKey: node.HostKeyLine, punchCands: cands}, func(p *pinger) routeAttempt {
					return p.routeWAN(context.Background(), callerSrflx, stun.NATCone, proto.ResolveInfo{
						NAT: stun.NATCone, HostKey: node.HostKeyLine, Candidates: cands,
					})
				}
			},
			wantSkips: []string{"2001:db8::1", "2001:db8::2"},
		},
		{
			name: "routePeer_skips_unroutable_v6_keeps_ipv4",
			setup: func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt) {
				key := linktest.TestHostKey(t)
				relayPort := linktest.StartFakeGeneveRelay(t, key, false, func(st *quic.Stream, _ *quic.Conn) {
					_ = diag.Serve(st)
				})
				off := link.RelayOffer{
					Name: "r1", VNI: 77, Token: "bind-tok",
					TargetHostKey: linktest.AuthKeyLine(t, key), PunchToken: "punch-tok",
					Candidates: []link.Candidate{
						{Type: "host", Host: "fd00:db8::1", Port: 4433},
						{Type: "host", Host: "2001:db8::1", Port: 4433},
						{Type: "srflx", Host: "2001:db8::2", Port: 4433},
						{Type: "host", Host: "127.0.0.1", Port: relayPort},
					},
				}
				return &fakePingTransport{relays: link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}}, func(p *pinger) routeAttempt {
					return p.routePeer(context.Background(), nil)
				}
			},
			wantSkips: []string{"fd00:db8::1", "2001:db8::1", "2001:db8::2"},
		},
	}

	for _, tc := range ipv4OnlyCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr, run := tc.setup(t)
			p, rec := newRecordingTestPinger(t, tr, false, false, nil)
			a := run(p)
			if a.live == nil {
				t.Fatalf("%s = %+v; want connected IPv4 session", tc.name, a.res)
			}
			got := p.measure(context.Background(), a)
			if got.Status != StatusOK || got.Count != 1 {
				t.Fatalf("measure = %+v; want status=%s count=1", got, StatusOK)
			}
			seen := rec.seen()
			if !seen["127.0.0.1"] {
				t.Errorf("expected 127.0.0.1 to be dialed, got %v", seen)
			}
			for _, h := range tc.wantSkips {
				if seen[h] {
					t.Errorf("expected unroutable IPv6 %s to be skipped, got %v", h, seen)
				}
			}
		})
	}

	t.Run("routeWAN_with_public_v6_dials_global_v6", func(t *testing.T) {
		t.Parallel()
		cands := []link.Candidate{
			{Type: "srflx", Host: "198.51.100.1", Port: 4433},
			{Type: "host", Host: "2001:db8::1", Port: 4433},
		}
		tr := &fakePingTransport{punchCands: cands}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		p, rec := newRecordingTestPinger(t, tr, true, true, func(ip string) {
			if ip == "2001:db8::1" {
				cancel()
			}
		})
		a := p.routeWAN(ctx, nil, stun.NATUnknown, proto.ResolveInfo{NAT: stun.NATCone, HostKey: tr.hostKey, Candidates: cands})
		if a.live != nil {
			_ = a.live.close()
		}
		seen := rec.seen()
		if !seen["2001:db8::1"] {
			t.Errorf("expected global IPv6 2001:db8::1 to be dialed when hasPublicV6=true, got %v", seen)
		}
		if seen["198.51.100.1"] {
			t.Errorf("expected IPv4 srflx 198.51.100.1 not to be dialed without caller srflx, got %v", seen)
		}
	})

	t.Run("Ping_wires_hasLocalV6_and_hasPublicV6_seams", func(t *testing.T) {
		t.Parallel()
		var rec *recordingPacketConn
		tr := &fakePingTransport{
			resolve: proto.ResolveInfo{
				NAT:     stun.NATCone,
				Streams: []string{proto.StreamDiag},
				HostKey: testHostKeyLine(t),
				Candidates: []link.Candidate{
					{Type: "host", Host: "fd00:db8::1", Port: 4433},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
					{Type: "srflx", Host: "198.51.100.1", Port: 4433},
				},
			},
			relays:  link.RelayResp{Error: "no peer relay available"},
			diagErr: errors.New("relay disabled for test"),
		}
		res, err := Ping(context.Background(), PingConfig{
			Target:      "gpu",
			Count:       1,
			CacheDir:    t.TempDir(),
			StunPrimary: "off",
			Transport:   tr,
			NewSocket: func() (net.PacketConn, error) {
				rec = &recordingPacketConn{PacketConn: loopbackUDP(t), dialed: map[string]bool{}}
				return rec, nil
			},
			HasPublicV6: func() bool { return false },
			hasLocalV6:  func() bool { return false },
		})
		if err != nil {
			t.Fatalf("Ping error: %v", err)
		}
		byRoute := map[string]RouteResult{}
		for _, rt := range res.Routes {
			byRoute[rt.Route] = rt
		}
		if rt := byRoute[RouteLAN]; rt.Status != StatusSkipped || rt.Detail != "no host candidates" {
			t.Errorf("direct-lan = %+v; want skipped (no host candidates)", rt)
		}
		if rt := byRoute[RouteWAN]; rt.Status != StatusSkipped || rt.Detail != "no caller srflx" {
			t.Errorf("direct-wan = %+v; want skipped (no caller srflx)", rt)
		}
		if rec != nil {
			if got := rec.seen(); len(got) != 0 {
				t.Errorf("expected no UDP writes on IPv4-only caller, got %v", got)
			}
		}
	})
}

// ── Cached NoHairpin policy ──────────────────────────────────────────────────

type noHairpinCase struct {
	name            string
	seedFP          string
	netMon          link.NetMonitor
	noHairpin       bool
	cands           []link.Candidate
	wantDetail      string // empty => expect StatusSkipped & zero punches
	forbidDialed    string
	expectZeroPunch bool
}

func runNoHairpinCase(t *testing.T, tc noHairpinCase) {
	t.Helper()
	const (
		stunPrimary   = "203.0.113.1:3478"
		stunSecondary = "off"
	)
	callerSrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	hostKey := testHostKeyLine(t)
	store := linktest.NewMemCacheStore()
	seedPingNATCache(t, store, tc.seedFP, stunPrimary, stunSecondary, tc.noHairpin)

	tr := &fakePingTransport{hostKey: hostKey, punchCands: tc.cands}
	p := newTestPingerWithCache(t, tr, store, tc.netMon, stunPrimary, stunSecondary)
	p.hasCachedTicketFn = func(string) bool { return false }
	stubColdSeams(p, nil, false)

	var mu sync.Mutex
	var dialed []string
	p.dialCandidateFn = func(_ context.Context, _ dial.ProbeTarget, detail string) (*liveDiag, error) {
		if tc.wantDetail == "" {
			t.Errorf("unexpected dial of %s when routeWAN should skip", detail)
		}
		mu.Lock()
		dialed = append(dialed, detail)
		mu.Unlock()
		return newCountedLiveDiag(detail, nil), nil
	}

	info := proto.ResolveInfo{HostKey: hostKey, Candidates: tc.cands}
	a := p.routeWAN(context.Background(), callerSrflx, stun.NATCone, info)
	if tc.wantDetail == "" {
		if a.live != nil || a.res.Status != StatusSkipped {
			t.Fatalf("routeWAN = %+v; want skipped", a.res)
		}
		if tc.expectZeroPunch && tr.punchCalls.Load() != 0 {
			t.Fatalf("punchCalls = %d; want 0", tr.punchCalls.Load())
		}
		return
	}
	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want connected session (%s)", a.res, tc.wantDetail)
	}
	_ = a.live.close()
	if a.detail != tc.wantDetail {
		t.Fatalf("routeWAN detail = %q; want %q", a.detail, tc.wantDetail)
	}
	if tc.forbidDialed != "" {
		mu.Lock()
		defer mu.Unlock()
		for _, d := range dialed {
			if d == tc.forbidDialed {
				t.Fatalf("routeWAN dialed forbidden hairpin candidate %q (dialed=%v)", d, dialed)
			}
		}
	}
}

func TestRouteWANHonorsCachedNoHairpin(t *testing.T) {
	t.Parallel()
	monitor := staticPingNetMonitor{fp: "eth0:172.16.0.6/30;def4=eth0/172.16.0.5;"}
	hairpinCand := link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 50001}
	otherCand := link.Candidate{Type: "srflx", Host: "198.51.100.9", Port: 50002}

	cases := []noHairpinCase{
		{
			name:         "drops_hairpin_and_dials_other_srflx",
			seedFP:       monitor.Fingerprint(),
			netMon:       monitor,
			noHairpin:    true,
			cands:        []link.Candidate{hairpinCand, otherCand},
			wantDetail:   "198.51.100.9:50002",
			forbidDialed: "203.0.113.7:50001",
		},
		{
			name:            "skips_when_only_hairpin_candidate",
			seedFP:          monitor.Fingerprint(),
			netMon:          monitor,
			noHairpin:       true,
			cands:           []link.Candidate{hairpinCand},
			expectZeroPunch: true,
		},
		{
			name:       "dials_hairpin_when_cache_no_hairpin_false",
			seedFP:     monitor.Fingerprint(),
			netMon:     monitor,
			noHairpin:  false,
			cands:      []link.Candidate{hairpinCand},
			wantDetail: "203.0.113.7:50001",
		},
		{
			name:      "default_device_netmonitor_wiring",
			seedFP:    device.NetMonitor().Fingerprint(),
			netMon:    nil, // exercises newPinger default device.NetMonitor()
			noHairpin: true,
			cands:     []link.Candidate{hairpinCand},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			runNoHairpinCase(t, tc)
		})
	}
}

// Not parallel: mutates TUNN_NAT_CACHE env.
func TestRouteWANHonorsDisableNATCacheEnv(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "0")
	monitor := staticPingNetMonitor{fp: "eth0:172.16.0.6/30;def4=eth0/172.16.0.5;"}
	runNoHairpinCase(t, noHairpinCase{
		seedFP:     monitor.Fingerprint(),
		netMon:     monitor,
		noHairpin:  true,
		cands:      []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 50001}},
		wantDetail: "203.0.113.7:50001",
	})
}
