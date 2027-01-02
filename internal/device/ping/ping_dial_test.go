package ping

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// ── Early PunchPing target selection & convergence ───────────────────────────

func localNonLoopbackLANSource(t *testing.T, port int) *net.UDPAddr {
	t.Helper()
	probe := func(ip net.IP) *net.UDPAddr {
		if ip == nil || ip.IsLoopback() {
			return nil
		}
		addr := &net.UDPAddr{IP: ip, Port: port}
		targets := dial.EarlyDirectTargets(nil, addr, true)
		if len(targets) == 1 && targets[0].Kind == "direct" {
			return addr
		}
		return nil
	}
	if addr := probe(net.ParseIP("192.168.1.20")); addr != nil {
		return addr
	}
	for _, a := range netiface.List() {
		if addr := probe(net.IP(a.IP.AsSlice())); addr != nil {
			return addr
		}
	}
	t.Fatal("could not find a non-loopback local subnet address classified as Kind=direct")
	return nil
}

func TestEarlyPunchPingTargets(t *testing.T) {
	t.Parallel()
	candA := link.Candidate{Type: "srflx", Host: "198.51.100.10", Port: 4433}
	candB := link.Candidate{Type: "srflx", Host: "198.51.100.20", Port: 4433}
	lanCand := link.Candidate{Type: "host", Host: "192.168.1.20", Port: 4433}
	unmatchedWAN := &net.UDPAddr{IP: net.ParseIP("198.51.100.99"), Port: 55123}
	keyOf := func(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }

	cases := []struct {
		name           string
		lanRoute       bool
		cands          []link.Candidate
		from           func(t *testing.T) net.Addr
		want0RTT       map[string]bool // key -> expected Allow0RTT
		wantExactCount bool
		wantCountOne   []string
		forbidKey      func(t *testing.T) string
	}{
		{
			name:           "0rtt_only_matching_candidate",
			cands:          []link.Candidate{candA, candB},
			from:           func(*testing.T) net.Addr { return &net.UDPAddr{IP: net.ParseIP(candA.Host), Port: candA.Port} },
			want0RTT:       map[string]bool{keyOf(candA.Host, candA.Port): true, keyOf(candB.Host, candB.Port): false},
			wantExactCount: true,
			wantCountOne:   []string{keyOf(candA.Host, candA.Port), keyOf(candB.Host, candB.Port)},
		},
		{
			name:  "unmatched_from_dialed_without_symmetric_nat",
			cands: []link.Candidate{candA, candB},
			from:  func(*testing.T) net.Addr { return unmatchedWAN },
			want0RTT: map[string]bool{
				keyOf(unmatchedWAN.IP.String(), unmatchedWAN.Port): true,
				keyOf(candA.Host, candA.Port):                      false,
				keyOf(candB.Host, candB.Port):                      false,
			},
			wantExactCount: true,
		},
		{
			name:           "nil_from_single_candidate_allows_0rtt",
			cands:          []link.Candidate{candA},
			from:           func(*testing.T) net.Addr { return nil },
			want0RTT:       map[string]bool{keyOf(candA.Host, candA.Port): true},
			wantExactCount: true,
		},
		{
			name:           "nil_from_multi_candidate_disables_0rtt",
			cands:          []link.Candidate{candA, candB},
			from:           func(*testing.T) net.Addr { return nil },
			want0RTT:       map[string]bool{keyOf(candA.Host, candA.Port): false, keyOf(candB.Host, candB.Port): false},
			wantExactCount: true,
		},
		{
			name:      "routeLAN_ignores_WAN_source",
			lanRoute:  true,
			cands:     []link.Candidate{lanCand},
			from:      func(*testing.T) net.Addr { return &net.UDPAddr{IP: net.ParseIP("198.51.100.99"), Port: 4433} },
			want0RTT:  map[string]bool{keyOf(lanCand.Host, lanCand.Port): false},
			forbidKey: func(*testing.T) string { return "198.51.100.99:4433" },
		},
		{
			name:  "routeWAN_ignores_LAN_source",
			cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.5", Port: 4433}, {Type: "srflx", Host: "203.0.113.6", Port: 4433}},
			from:  func(t *testing.T) net.Addr { return localNonLoopbackLANSource(t, 4433) },
			want0RTT: map[string]bool{
				"203.0.113.5:4433": false,
				"203.0.113.6:4433": false,
			},
			forbidKey: func(t *testing.T) string {
				a := localNonLoopbackLANSource(t, 4433)
				return keyOf(a.IP.String(), a.Port)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hostKey := testHostKeyLine(t)
			fromAddr := tc.from(t)
			respGate := make(chan struct{})
			punchCh := make(chan net.Addr, 4)
			tr := &fakePingTransport{
				hostKey:    hostKey,
				punchCands: tc.cands,
				respGate:   respGate,
				onExchange: func(link.PunchReq) { punchCh <- fromAddr },
			}
			p, _ := newRecordingTestPinger(t, tr, false, false, nil)
			stubColdSeams(p, punchCh, true)

			var (
				mu        sync.Mutex
				dialed    = map[string]bool{}
				dialCnt   = map[string]int{}
				allDialed = make(chan struct{})
				closeOnce sync.Once
			)
			p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
				k := keyOf(tg.Candidate.Host, tg.Candidate.Port)
				mu.Lock()
				dialed[k] = tg.Allow0RTT
				dialCnt[k]++
				ready := true
				for wk := range tc.want0RTT {
					if _, ok := dialed[wk]; !ok {
						ready = false
						break
					}
				}
				if ready {
					closeOnce.Do(func() { close(allDialed) })
				}
				mu.Unlock()
				return nil, errors.New("probe stopped")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: hostKey, Candidates: tc.cands}
			done := make(chan routeAttempt, 1)
			go func() {
				if tc.lanRoute {
					done <- p.routeLAN(ctx, info)
				} else {
					srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
					done <- p.routeWAN(ctx, srflx, stun.NATCone, info)
				}
			}()

			select {
			case <-allDialed:
			case <-time.After(3 * time.Second):
				close(respGate)
				mu.Lock()
				t.Fatalf("timed out waiting for expected dials; dialed=%v", dialed)
			}
			close(respGate)
			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("route hung")
			}

			mu.Lock()
			defer mu.Unlock()
			if tc.wantExactCount && len(dialed) != len(tc.want0RTT) {
				t.Fatalf("dialed %d targets (%v); want %d", len(dialed), dialed, len(tc.want0RTT))
			}
			for wk, wantAllow := range tc.want0RTT {
				got, ok := dialed[wk]
				if !ok || got != wantAllow {
					t.Fatalf("%s: ok=%v allow0RTT=%v; want ok=true allow0RTT=%v (dialed=%v)", wk, ok, got, wantAllow, dialed)
				}
			}
			for _, k := range tc.wantCountOne {
				if dialCnt[k] != 1 {
					t.Fatalf("dialCnt[%s] = %d; want 1", k, dialCnt[k])
				}
			}
			if tc.forbidKey != nil {
				fk := tc.forbidKey(t)
				if _, ok := dialed[fk]; ok {
					t.Fatalf("dialed forbidden source %s (dialed=%v)", fk, dialed)
				}
			}
		})
	}
}

func TestRouteWANUsesDefaultWanWindow(t *testing.T) {
	t.Parallel()
	cand := link.Candidate{Type: "srflx", Host: "198.51.100.30", Port: 4433}
	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}

	for _, classic := range []bool{false, true} {
		name := "early_punch_path"
		if classic {
			name = "classic_punch_path"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hostKey := testHostKeyLine(t)
			tr := &fakePingTransport{hostKey: hostKey, punchCands: []link.Candidate{cand}}
			p, _ := newRecordingTestPinger(t, tr, false, false, nil)
			if !classic {
				stubColdSeams(p, nil, false)
			}
			p.dialCandidateFn = func(context.Context, dial.ProbeTarget, string) (*liveDiag, error) {
				return nil, errors.New("stop")
			}
			var gotWindow time.Duration
			p.sprayFn = func(_ context.Context, _ []link.Candidate, _ string, w time.Duration) {
				gotWindow = w
			}
			info := proto.ResolveInfo{NAT: stun.NATCone}
			if !classic {
				info.HostKey = hostKey
				info.Candidates = []link.Candidate{cand}
			}
			_ = p.routeWAN(context.Background(), srflx, stun.NATCone, info)
			if gotWindow != dial.DefaultWanWindow {
				t.Fatalf("%s spray window = %s; want dial.DefaultWanWindow (%s)", name, gotWindow, dial.DefaultWanWindow)
			}
		})
	}
}

// newInMemoryWANPinger constructs a pinger with no kernel UDP socket or
// prober.Init background goroutines so pure in-memory routeWAN tests can run
// deterministically inside testing/synctest.Test.
func newInMemoryWANPinger(t *testing.T, tr link.RelayTransport) *pinger {
	t.Helper()
	prober := dial.NewProber(dial.ProberConfig{
		HasPublicV6: func() bool { return false },
		HasLocalV6:  func() bool { return false },
	})
	p := &pinger{
		cfg:       PingConfig{Target: "gpu", Count: 1, Log: io.Discard},
		transport: tr,
		prober:    prober,
	}
	if f, ok := tr.(*fakePingTransport); ok && f.hostKey == "" {
		f.hostKey = testHostKeyLine(t)
	}
	if dt, ok := tr.(DiagTransport); ok {
		p.diagTrans = dt
	}
	return p
}

// isolateNetifaceForSynctest installs package-global netiface test overrides so
// routeWAN, CallerCandidates, and SynthesizeNAT64 stay 100% in-memory inside
// testing/synctest.Test with zero OS netlink/UDP/DNS socket calls. Callers must
// remain sequential (no t.Parallel on the outer test or its subtests).
func isolateNetifaceForSynctest(t *testing.T) {
	t.Helper()
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{{
		Name:      "eth0",
		Addrs:     []netip.Prefix{netip.MustParsePrefix("192.0.2.10/24")},
		IsDefault: true,
		IsUp:      true,
	}})
	t.Cleanup(netiface.SetNAT64ForTest(netiface.NAT64Prefix{}))
}

// TestRouteDirectReadyDeduplicatesKnownAndPunchResp verifies launchedSet dedup
// both while known is in flight and after known has already failed.
//
// Not parallel: installs package-global netiface test overrides so synctest
// bubbles remain 100% in-memory with zero OS netlink/UDP/DNS socket calls.
func TestRouteDirectReadyDeduplicatesKnownAndPunchResp(t *testing.T) {
	isolateNetifaceForSynctest(t)
	for _, knownFailsFirst := range []bool{false, true} {
		name := "known_still_inflight"
		if knownFailsFirst {
			name = "known_failed_before_resp"
		}
		t.Run(name, func(t *testing.T) {
			hostKey := testHostKeyLine(t)
			synctest.Test(t, func(t *testing.T) {
				cand := link.Candidate{Type: "srflx", Host: "198.51.100.5", Port: 4433}
				candKey := net.JoinHostPort(cand.Host, strconv.Itoa(cand.Port))

				respGate := make(chan struct{})
				dialEntered := make(chan struct{}, 4)
				releaseDial := make(chan struct{})
				punchCh := make(chan net.Addr, 4)

				tr := &fakePingTransport{
					hostKey:    hostKey,
					punchCands: []link.Candidate{cand},
					respGate:   respGate,
					onExchange: func(link.PunchReq) {
						punchCh <- &net.UDPAddr{IP: net.ParseIP(cand.Host), Port: cand.Port}
					},
				}
				p := newInMemoryWANPinger(t, tr)
				stubColdSeams(p, punchCh, true)

				var (
					mu        sync.Mutex
					dialCount = map[string]int{}
				)
				p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
					k := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
					mu.Lock()
					dialCount[k]++
					mu.Unlock()
					dialEntered <- struct{}{}
					if !knownFailsFirst {
						<-releaseDial
						return nil, errors.New("dial failed")
					}
					return nil, errors.New("known failed early")
				}

				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
				info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: hostKey, Candidates: []link.Candidate{cand}}

				done := make(chan routeAttempt, 1)
				go func() { done <- p.routeWAN(ctx, srflx, stun.NATCone, info) }()

				<-dialEntered
				if knownFailsFirst {
					synctest.Wait()
					close(respGate)
				} else {
					close(respGate)
					synctest.Wait()
					close(releaseDial)
				}

				select {
				case a := <-done:
					if a.res.Status != StatusFailed {
						t.Fatalf("routeWAN = %+v; want status=%s", a.res, StatusFailed)
					}
					if knownFailsFirst && !strings.Contains(a.res.Detail, "known failed early") {
						t.Fatalf("routeWAN detail = %q; want known failure error", a.res.Detail)
					}
				case <-time.After(3 * time.Second):
					t.Fatal("routeWAN hung")
				}

				mu.Lock()
				got := dialCount[candKey]
				mu.Unlock()
				if got != 1 {
					t.Fatalf("dialCount[%s] = %d; want 1", candKey, got)
				}
				synctest.Wait()
			})
		})
	}
}

func TestRouteWANPunchPingBeatsDelayedPunchResp(t *testing.T) {
	t.Parallel()
	node, _ := diagNodeKey(t, "")
	gate := make(chan struct{})
	tr := newWakeNodeTransport(node.HostKeyLine, []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}}, node.Sim.Tr, gate)
	p, callerAddr := newTestPingerWithAddr(t, tr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srflx := &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}
	info := proto.ResolveInfo{Candidates: tr.punchCands, HostKey: node.HostKeyLine}

	done := make(chan routeAttempt, 1)
	go func() { done <- p.routeWAN(ctx, srflx, stun.NATCone, info) }()

	var a routeAttempt
	select {
	case a = <-done:
	case <-time.After(30 * time.Second):
		close(gate)
		t.Fatal("routeWAN never returned while PunchResp was withheld")
	}
	if tr.respReturned.Load() {
		close(gate)
		t.Fatal("PunchResp returned before routeWAN; dial did not ride PunchPing wakeup")
	}
	close(gate)
	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want a connected session", a.res)
	}
	defer func() { _ = a.live.close() }()
	if want := net.JoinHostPort("127.0.0.1", fmt.Sprint(node.Port)); a.detail != want {
		t.Fatalf("routeWAN detail = %q; want %q", a.detail, want)
	}
}

func TestRouteWANStaleKnownCandidateFallsBackToPunchResp(t *testing.T) {
	t.Parallel()
	node, _ := diagNodeKey(t, "")
	tr := newWakeNodeTransport(node.HostKeyLine, []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.Port}}, node.Sim.Tr, nil)
	p, callerAddr := newTestPingerWithAddr(t, tr)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	srflx := &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}
	stale := link.Candidate{Type: "srflx", Host: "192.0.2.9", Port: 9}
	a := p.routeWAN(ctx, srflx, stun.NATCone, proto.ResolveInfo{Candidates: []link.Candidate{stale}, HostKey: node.HostKeyLine})
	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want connected session via fresh PunchResp candidate", a.res)
	}
	defer func() { _ = a.live.close() }()
	if want := net.JoinHostPort("127.0.0.1", fmt.Sprint(node.Port)); a.detail != want {
		t.Fatalf("routeWAN detail = %q; want %q", a.detail, want)
	}
}

// ── Warm 0-RTT racing & LAN local gating ─────────────────────────────────────

func newWarmWANPinger(t *testing.T, host string, startGate <-chan struct{}, stubSpray bool) (*pinger, *fakePingTransport, proto.ResolveInfo, *link.Candidate) {
	t.Helper()
	hostKey := testHostKeyLine(t)
	wanCand := link.Candidate{Type: "srflx", Host: host, Port: 5000}
	tr := &fakePingTransport{
		hostKey:       hostKey,
		punchCands:    []link.Candidate{wanCand},
		startGate:     startGate,
		punchStarted:  make(chan struct{}, 1),
		punchCanceled: make(chan struct{}, 1),
	}
	p := newTestPinger(t, tr)
	p.hasCachedTicketFn = func(hk string) bool { return hk == hostKey }
	stubColdSeams(p, nil, stubSpray)
	srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
	info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}
	return p, tr, info, srflx
}

func pickOffLANCandidate(t *testing.T, p *pinger) link.Candidate {
	t.Helper()
	for _, host := range []string{"198.18.254.1", "100.64.254.1", "10.255.254.1", "172.31.254.1", "192.168.254.1"} {
		c := link.Candidate{Type: "host", Host: host, Port: 5000}
		if !dial.HasLocalLAN([]link.Candidate{c}) && len(p.prober.SelectLANCandidates([]link.Candidate{c})) == 1 {
			return c
		}
	}
	t.Fatal("could not find an off-LAN non-public host candidate on this host")
	return link.Candidate{}
}

func TestRouteWANWarmHitBeatsPunch(t *testing.T) {
	t.Parallel()
	p, tr, info, srflx := newWarmWANPinger(t, "203.0.113.10", make(chan struct{}), false)

	var warmClosed atomic.Int32
	var warmSeen atomic.Bool
	p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
		if !tg.TicketOnly {
			t.Errorf("unexpected cold dial when neither PunchPing nor PunchResp arrived: %+v", tg)
			return nil, errors.New("unexpected cold dial")
		}
		if !tg.Allow0RTT || tg.Token != "" || tg.Timeout != dial.WANDialTimeout {
			t.Errorf("warm target mismatch: Allow0RTT=%v Token=%q Timeout=%s", tg.Allow0RTT, tg.Token, tg.Timeout)
		}
		warmSeen.Store(true)
		return newCountedLiveDiag(detail, &warmClosed), nil
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := p.routeWAN(ctx, srflx, stun.NATCone, info)
	if a.live == nil || a.res.Route != RouteWAN || a.detail != "203.0.113.10:5000" {
		t.Fatalf("routeWAN = %+v (detail=%q); want connected warm WAN", a.res, a.detail)
	}
	if !warmSeen.Load() || warmClosed.Load() != 0 {
		t.Fatalf("warmSeen=%v warmClosed=%d", warmSeen.Load(), warmClosed.Load())
	}
	_ = a.live.close()
	select {
	case <-tr.punchCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight punch was not cancelled after warm hit")
	}
}

// Not parallel: mutates package-global netiface platform interfaces.
func TestRouteWANWarmSilentDropColdStartsImmediately(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{{
		Name:      "eth0",
		Addrs:     []netip.Prefix{netip.MustParsePrefix("192.0.2.10/24")},
		IsDefault: true,
		IsUp:      true,
	}})

	p, _, info, srflx := newWarmWANPinger(t, "203.0.113.20", nil, true)

	var start time.Time
	warmStarted := make(chan struct{}, 1)
	var coldLive *liveDiag
	var coldElapsed atomic.Int64
	coldElapsed.Store(-1)
	p.dialCandidateFn = func(ctx context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
		if tg.TicketOnly {
			select {
			case warmStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		coldElapsed.CompareAndSwap(-1, int64(time.Since(start)))
		coldLive = newCountedLiveDiag(detail, nil)
		return coldLive, nil
	}

	start = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := p.routeWAN(ctx, srflx, stun.NATCone, info)
	rawElapsed := coldElapsed.Load()
	if a.live == nil || a.live != coldLive {
		t.Fatalf("routeWAN = %+v; want cold connected session", a.res)
	}
	_ = a.live.close()

	select {
	case <-warmStarted:
	case <-time.After(time.Second):
		t.Fatal("warm dial was not started in parallel")
	}
	if rawElapsed == -1 || time.Duration(rawElapsed) >= dial.WarmLANTimeout {
		t.Fatalf("cold WAN elapsed = %s; want >=0 and < WarmLANTimeout (%s)", time.Duration(rawElapsed), dial.WarmLANTimeout)
	}
}

// Not parallel: installs package-global netiface test overrides so synctest
// bubbles remain 100% in-memory with zero OS netlink/UDP/DNS socket calls.
func TestRouteWANWarmFastFailDoesNotPolluteCold(t *testing.T) {
	isolateNetifaceForSynctest(t)

	t.Run("warm_fails_in_gate_cold_succeeds", func(t *testing.T) {
		hostKey := testHostKeyLine(t)
		synctest.Test(t, func(t *testing.T) {
			punchGate := make(chan struct{})
			wanCand := link.Candidate{Type: "srflx", Host: "203.0.113.30", Port: 5000}
			tr := &fakePingTransport{
				hostKey:       hostKey,
				punchCands:    []link.Candidate{wanCand},
				startGate:     punchGate,
				punchStarted:  make(chan struct{}, 1),
				punchCanceled: make(chan struct{}, 1),
			}
			p := newInMemoryWANPinger(t, tr)
			p.hasCachedTicketFn = func(hk string) bool { return hk == hostKey }
			stubColdSeams(p, nil, true)
			srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
			info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}

			warmFailed := make(chan struct{}, 1)
			var coldLive *liveDiag
			p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
				if tg.TicketOnly {
					defer func() {
						select {
						case warmFailed <- struct{}{}:
						default:
						}
					}()
					return nil, errUnsupported
				}
				coldLive = newCountedLiveDiag(detail, nil)
				return coldLive, nil
			}

			done := make(chan routeAttempt, 1)
			go func() {
				done <- p.routeWAN(context.Background(), srflx, stun.NATCone, info)
			}()

			<-warmFailed
			synctest.Wait()
			close(punchGate)

			a := <-done
			if a.live == nil || a.live != coldLive {
				t.Fatalf("routeWAN = %+v; want cold session after warm fast-fail", a.res)
			}
			_ = a.live.close()
			synctest.Wait()
		})
	})

	t.Run("warm_fails_in_race_loop_does_not_pollute_lastErr", func(t *testing.T) {
		hostKey := testHostKeyLine(t)
		synctest.Test(t, func(t *testing.T) {
			wanCand := link.Candidate{Type: "srflx", Host: "203.0.113.31", Port: 5000}
			tr := &fakePingTransport{
				hostKey:       hostKey,
				punchCands:    []link.Candidate{wanCand},
				punchStarted:  make(chan struct{}, 1),
				punchCanceled: make(chan struct{}, 1),
			}
			p := newInMemoryWANPinger(t, tr)
			p.hasCachedTicketFn = func(hk string) bool { return hk == hostKey }
			stubColdSeams(p, nil, true)
			srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
			info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}

			coldStarted := make(chan struct{})
			warmDone := make(chan struct{})
			releaseCold := make(chan struct{})
			p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
				if tg.TicketOnly {
					<-coldStarted
					defer close(warmDone)
					return nil, errors.New("warm: session did not resume")
				}
				close(coldStarted)
				<-releaseCold
				return nil, errors.New("cold: connection refused")
			}

			done := make(chan routeAttempt, 1)
			go func() {
				done <- p.routeWAN(context.Background(), srflx, stun.NATCone, info)
			}()

			<-warmDone
			synctest.Wait()
			close(releaseCold)

			a := <-done
			if a.res.Status != StatusFailed || !strings.Contains(a.res.Detail, "cold: connection refused") || strings.Contains(a.res.Detail, "warm") {
				t.Fatalf("routeWAN = %+v; want cold error without warm pollution", a.res)
			}
			synctest.Wait()
		})
	})
}

func TestRouteWANWarmRaceClosesLoserBothOrders(t *testing.T) {
	t.Parallel()
	for _, warmWins := range []bool{false, true} {
		name := "cold_wins_closes_late_warm"
		if warmWins {
			name = "warm_wins_closes_late_cold"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, _, info, srflx := newWarmWANPinger(t, "203.0.113.40", nil, false)
			coldStarted := make(chan struct{})
			releaseLoser := make(chan struct{})
			var warmClosed, coldClosed atomic.Int32

			p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
				if tg.TicketOnly {
					if warmWins {
						<-coldStarted
						return newCountedLiveDiag(detail, &warmClosed), nil
					}
					<-releaseLoser
					return newCountedLiveDiag(detail, &warmClosed), nil
				}
				if warmWins {
					close(coldStarted)
					<-releaseLoser
				}
				return newCountedLiveDiag(detail, &coldClosed), nil
			}

			a := p.routeWAN(context.Background(), srflx, stun.NATCone, info)
			if a.live == nil {
				t.Fatalf("routeWAN = %+v; want winner", a.res)
			}
			close(releaseLoser)
			loser, winner := &warmClosed, &coldClosed
			if warmWins {
				loser, winner = &coldClosed, &warmClosed
			}
			waitAtomicPos(t, loser, "late loser liveDiag close")
			if loser.Load() != 1 || winner.Load() != 0 {
				t.Fatalf("close counts: loser=%d winner=%d; want 1 and 0", loser.Load(), winner.Load())
			}
			_ = a.live.close()
		})
	}
}

func TestRouteLANWarmLocalGatingParity(t *testing.T) {
	t.Parallel()
	localCand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: 5000}
	if !dial.HasLocalLAN([]link.Candidate{localCand}) {
		t.Fatal("expected loopback candidate to satisfy dial.HasLocalLAN")
	}

	cases := []struct {
		name           string
		offLAN         bool
		warmErr        error
		wantWarmCalled bool
		wantPunchCalls int64
	}{
		{name: "off_lan_skips_warm_wait", offLAN: true, wantWarmCalled: false, wantPunchCalls: 1},
		{name: "on_lan_warm_hit_skips_punch", wantWarmCalled: true, wantPunchCalls: 0},
		{name: "on_lan_warm_miss_falls_back_to_cold", warmErr: context.DeadlineExceeded, wantWarmCalled: true, wantPunchCalls: 1},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			hostKey := testHostKeyLine(t)
			tr := &fakePingTransport{hostKey: hostKey}
			p := newTestPinger(t, tr)
			cand := localCand
			if tc.offLAN {
				cand = pickOffLANCandidate(t, p)
			}
			tr.punchCands = []link.Candidate{cand}
			p.hasCachedTicketFn = func(string) bool { return true }
			stubColdSeams(p, nil, false)

			var warmCalled atomic.Bool
			p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
				if tg.TicketOnly {
					warmCalled.Store(true)
					if tc.offLAN {
						return nil, errors.New("should not warm off-LAN")
					}
					if tg.Timeout != dial.WarmLANTimeout {
						t.Errorf("warm LAN timeout = %s; want %s", tg.Timeout, dial.WarmLANTimeout)
					}
					if tc.warmErr != nil {
						return nil, tc.warmErr
					}
					return newCountedLiveDiag(detail, nil), nil
				}
				if tc.wantPunchCalls == 0 {
					t.Errorf("unexpected cold dial when warm should win")
				}
				return newCountedLiveDiag(detail, nil), nil
			}

			a := p.routeLAN(context.Background(), proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{cand}})
			if a.live == nil {
				t.Fatalf("routeLAN = %+v; want connected session", a.res)
			}
			_ = a.live.close()
			if warmCalled.Load() != tc.wantWarmCalled {
				t.Fatalf("warmCalled = %v; want %v", warmCalled.Load(), tc.wantWarmCalled)
			}
			if got := tr.punchCalls.Load(); got != tc.wantPunchCalls {
				t.Fatalf("punchCalls = %d; want %d", got, tc.wantPunchCalls)
			}
		})
	}
}

// ── Peer-relay dial error fidelity ───────────────────────────────────────────

func TestPeerRelayErrorFidelityDistinguishesSurfaces(t *testing.T) {
	t.Parallel()
	const shortTimeout = 250 * time.Millisecond

	cases := []struct {
		name          string
		vni           uint32
		timeout       time.Duration
		port          func(t *testing.T, key []byte) int
		wantDeadline  bool
		wantExact     string
		wantPrefix    string
		forbidSubstrs []string
	}{
		{
			name:         "surface1_connect_timeout",
			vni:          701,
			timeout:      shortTimeout,
			port:         func(t *testing.T, _ []byte) int { return blackholeUDPPort(t) },
			wantDeadline: true,
			wantExact:    "via relayR: connecting to peer relay: timeout",
		},
		{
			name:          "surface2_pairing_timeout_not_local_cancel",
			vni:           702,
			timeout:       shortTimeout,
			port:          func(t *testing.T, _ []byte) int { return linktest.StartFakeGeneveRelay(t, nil, false, nil) },
			wantDeadline:  true,
			wantExact:     "via relayR: waiting for relay pairing: timeout",
			forbidSubstrs: []string{"Application error 0x0", "canceled by local"},
		},
		{
			name:         "surface2_pairing_refusal_vs_timeout",
			vni:          703,
			timeout:      2 * time.Second,
			port:         func(t *testing.T, key []byte) int { return linktest.StartFakeGeneveRelay(t, key, true, nil) },
			wantDeadline: false,
			wantPrefix:   "via relayR: relay pairing: ",
		},
		{
			name:    "surface3_target_diag_timeout",
			vni:     704,
			timeout: shortTimeout,
			port: func(t *testing.T, key []byte) int {
				block := make(chan struct{})
				t.Cleanup(func() { close(block) })
				return linktest.StartFakeGeneveRelay(t, key, false, func(_ *quic.Stream, _ *quic.Conn) { <-block })
			},
			wantDeadline: true,
			wantExact:    "via relayR: target diag probe: timeout",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newTestPinger(t, &fakePingTransport{})
			key := linktest.TestHostKey(t)
			port := tc.port(t, key)
			tg := buildPeerRelayProbeTarget(t, p, key, tc.vni, "tok", "bind", "relayR", []link.Candidate{
				{Type: "srflx", Host: "127.0.0.1", Port: port},
			}, tc.timeout)[0]

			_, err := p.dialCandidateTarget(context.Background(), tg, "via relayR")
			if err == nil {
				t.Fatal("dialCandidateTarget succeeded unexpectedly")
			}
			if got := errors.Is(err, context.DeadlineExceeded); got != tc.wantDeadline {
				t.Fatalf("errors.Is(err, DeadlineExceeded) = %v; want %v (err=%v)", got, tc.wantDeadline, err)
			}
			msg := err.Error()
			if tc.wantExact != "" && msg != tc.wantExact {
				t.Fatalf("err = %q; want %q", msg, tc.wantExact)
			}
			if tc.wantPrefix != "" && !strings.HasPrefix(msg, tc.wantPrefix) {
				t.Fatalf("err = %q; want prefix %q", msg, tc.wantPrefix)
			}
			for _, bad := range tc.forbidSubstrs {
				if strings.Contains(msg, bad) {
					t.Fatalf("err leaked %q: %q", bad, msg)
				}
			}
		})
	}
}

func TestRaceCandidatesPrefersDeepestPhase(t *testing.T) {
	t.Parallel()
	p := newTestPinger(t, &fakePingTransport{})
	key := linktest.TestHostKey(t)
	port := linktest.StartFakeGeneveRelay(t, key, true, nil)

	targets := buildPeerRelayProbeTarget(t, p, key, 705, "tok-race", "bind-race", "relayR", []link.Candidate{
		{Type: "host", Host: "127.0.0.1", Port: blackholeUDPPort(t)},
		{Type: "srflx", Host: "127.0.0.1", Port: port},
	}, 400*time.Millisecond)

	_, _, err := p.raceCandidates(context.Background(), targets)
	if err == nil {
		t.Fatal("raceCandidates succeeded; want failure")
	}
	if got := err.Error(); !strings.HasPrefix(got, "via relayR: relay pairing: ") {
		t.Fatalf("raceCandidates err = %q; want deeper pairing refusal", got)
	}
}
