package ping

import (
	"bytes"
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// TestEarlyPunchPing0RTTOnlyMatchingCandidate verifies that on the first
// PunchPing with multiple known candidates, only the candidate matching the
// observed source address is dialed with Allow0RTT=true; other known candidates
// are dialed with Allow0RTT=false (matching dial.EarlyDirectTargets).
func TestEarlyPunchPing0RTTOnlyMatchingCandidate(t *testing.T) {
	t.Parallel()
	hostKey := testHostKeyLine(t)
	candA := link.Candidate{Type: "srflx", Host: "198.51.100.10", Port: 4433}
	candB := link.Candidate{Type: "srflx", Host: "198.51.100.20", Port: 4433}
	keyA := net.JoinHostPort(candA.Host, strconv.Itoa(candA.Port))
	keyB := net.JoinHostPort(candB.Host, strconv.Itoa(candB.Port))

	respGate := make(chan struct{})
	punchCh := make(chan net.Addr, 4)
	tr := newControlledPunchTransport(hostKey, []link.Candidate{candA, candB}, respGate, func(string) {
		punchCh <- &net.UDPAddr{IP: net.ParseIP(candA.Host), Port: candA.Port}
	})
	p, _ := newRecordingTestPinger(t, tr, false, false, nil)
	p.watchPunchFn = func(string) <-chan net.Addr { return punchCh }
	p.unwatchPunchFn = func(string) {}
	p.sprayFn = func(context.Context, []link.Candidate, string, time.Duration) {}

	var (
		mu      sync.Mutex
		dialed  = map[string]bool{}
		dialCnt = map[string]int{}
	)
	bothDialed := make(chan struct{})
	var closeOnce sync.Once
	p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
		k := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
		mu.Lock()
		dialed[k] = tg.Allow0RTT
		dialCnt[k]++
		if len(dialed) == 2 {
			closeOnce.Do(func() { close(bothDialed) })
		}
		mu.Unlock()
		return nil, errors.New("probe stopped")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
	info := proto.ResolveInfo{
		NAT:        stun.NATCone,
		HostKey:    hostKey,
		Candidates: []link.Candidate{candA, candB},
	}

	done := make(chan routeAttempt, 1)
	go func() { done <- p.routeWAN(ctx, srflx, stun.NATCone, info) }()

	select {
	case <-bothDialed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for early PunchPing dials")
	}
	close(respGate)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("routeWAN hung")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(dialed) != 2 {
		t.Fatalf("dialed %d targets (%v); want exactly 2", len(dialed), dialed)
	}
	if !dialed[keyA] {
		t.Fatalf("matching candidate %s dialed with Allow0RTT=false; want true", keyA)
	}
	if dialed[keyB] {
		t.Fatalf("unmatched known candidate %s dialed with Allow0RTT=true; want false", keyB)
	}
	if dialCnt[keyA] != 1 || dialCnt[keyB] != 1 {
		t.Fatalf("unexpected dial counts %v; want 1 each", dialCnt)
	}
}

// TestEarlyPunchPingUnmatchedFromDialedWithoutSymmetricNAT verifies that when
// the initial PunchPing arrives from a valid UDP address not in the known
// candidate list, ping dials that proven source with Allow0RTT=true even when
// neither peer is behind a symmetric NAT (allowReversePrflx=false), while
// keeping the unmatched known candidates on 1-RTT (Allow0RTT=false).
func TestEarlyPunchPingUnmatchedFromDialedWithoutSymmetricNAT(t *testing.T) {
	t.Parallel()
	hostKey := testHostKeyLine(t)
	candA := link.Candidate{Type: "srflx", Host: "198.51.100.10", Port: 4433}
	candB := link.Candidate{Type: "srflx", Host: "198.51.100.20", Port: 4433}
	fromAddr := &net.UDPAddr{IP: net.ParseIP("198.51.100.99"), Port: 55123}
	keyA := net.JoinHostPort(candA.Host, strconv.Itoa(candA.Port))
	keyB := net.JoinHostPort(candB.Host, strconv.Itoa(candB.Port))
	keyFrom := net.JoinHostPort(fromAddr.IP.String(), strconv.Itoa(fromAddr.Port))

	respGate := make(chan struct{})
	punchCh := make(chan net.Addr, 4)
	tr := newControlledPunchTransport(hostKey, []link.Candidate{candA, candB}, respGate, func(string) {
		punchCh <- fromAddr
	})
	p, _ := newRecordingTestPinger(t, tr, false, false, nil)
	p.watchPunchFn = func(string) <-chan net.Addr { return punchCh }
	p.unwatchPunchFn = func(string) {}
	p.sprayFn = func(context.Context, []link.Candidate, string, time.Duration) {}

	var (
		mu     sync.Mutex
		dialed = map[string]bool{}
	)
	allDialed := make(chan struct{})
	var closeOnce sync.Once
	p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
		k := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
		mu.Lock()
		dialed[k] = tg.Allow0RTT
		if len(dialed) == 3 {
			closeOnce.Do(func() { close(allDialed) })
		}
		mu.Unlock()
		return nil, errors.New("probe stopped")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
	info := proto.ResolveInfo{
		NAT:        stun.NATCone, // non-symmetric: allowReversePrflx is false
		HostKey:    hostKey,
		Candidates: []link.Candidate{candA, candB},
	}

	done := make(chan routeAttempt, 1)
	go func() { done <- p.routeWAN(ctx, srflx, stun.NATCone, info) }()

	select {
	case <-allDialed:
	case <-time.After(3 * time.Second):
		mu.Lock()
		got := make(map[string]bool, len(dialed))
		for k, v := range dialed {
			got[k] = v
		}
		mu.Unlock()
		t.Fatalf("timed out waiting for unmatched proven source to be dialed; dialed=%v", got)
	}
	close(respGate)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("routeWAN hung")
	}

	mu.Lock()
	defer mu.Unlock()
	if allow, ok := dialed[keyFrom]; !ok || !allow {
		t.Fatalf("unmatched proven source %s: ok=%v allow0RTT=%v; want dialed with Allow0RTT=true", keyFrom, ok, allow)
	}
	if dialed[keyA] {
		t.Fatalf("unmatched known candidate %s dialed with Allow0RTT=true; want false", keyA)
	}
	if dialed[keyB] {
		t.Fatalf("unmatched known candidate %s dialed with Allow0RTT=true; want false", keyB)
	}
}

// TestEarlyPunchPingNilFromRule verifies that when PunchPing delivers a nil
// source address (no proven addr), 0-RTT is enabled only when a single known
// candidate is present and disabled when multiple known candidates are raced.
func TestEarlyPunchPingNilFromRule(t *testing.T) {
	t.Parallel()
	hostKey := testHostKeyLine(t)
	candA := link.Candidate{Type: "srflx", Host: "198.51.100.11", Port: 4433}
	candB := link.Candidate{Type: "srflx", Host: "198.51.100.22", Port: 4433}

	cases := []struct {
		name     string
		cands    []link.Candidate
		want0RTT bool
	}{
		{name: "single_candidate_allows_0rtt", cands: []link.Candidate{candA}, want0RTT: true},
		{name: "multi_candidate_disables_0rtt", cands: []link.Candidate{candA, candB}, want0RTT: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			respGate := make(chan struct{})
			punchCh := make(chan net.Addr, 4)
			tr := newControlledPunchTransport(hostKey, tc.cands, respGate, func(string) {
				punchCh <- nil
			})
			p, _ := newRecordingTestPinger(t, tr, false, false, nil)
			p.watchPunchFn = func(string) <-chan net.Addr { return punchCh }
			p.unwatchPunchFn = func(string) {}
			p.sprayFn = func(context.Context, []link.Candidate, string, time.Duration) {}

			var (
				mu     sync.Mutex
				dialed = map[string]bool{}
			)
			allDialed := make(chan struct{})
			var closeOnce sync.Once
			p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
				k := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
				mu.Lock()
				dialed[k] = tg.Allow0RTT
				if len(dialed) == len(tc.cands) {
					closeOnce.Do(func() { close(allDialed) })
				}
				mu.Unlock()
				return nil, errors.New("probe stopped")
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
			info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: hostKey, Candidates: tc.cands}

			done := make(chan routeAttempt, 1)
			go func() { done <- p.routeWAN(ctx, srflx, stun.NATCone, info) }()

			<-allDialed
			close(respGate)
			<-done

			mu.Lock()
			defer mu.Unlock()
			for _, c := range tc.cands {
				k := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
				if dialed[k] != tc.want0RTT {
					t.Fatalf("%s: Allow0RTT=%v; want %v", k, dialed[k], tc.want0RTT)
				}
			}
		})
	}
}

// TestRouteWANUsesDefaultWanWindow verifies that both the early-punch and
// classic punch-then-dial WAN paths pass dial.DefaultWanWindow to Spray.
func TestRouteWANUsesDefaultWanWindow(t *testing.T) {
	t.Parallel()
	hostKey := testHostKeyLine(t)
	cand := link.Candidate{Type: "srflx", Host: "198.51.100.30", Port: 4433}
	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}

	t.Run("early_punch_path", func(t *testing.T) {
		t.Parallel()
		tr := newControlledPunchTransport(hostKey, []link.Candidate{cand}, nil, nil)
		p, _ := newRecordingTestPinger(t, tr, false, false, nil)
		p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p.unwatchPunchFn = func(string) {}
		p.dialCandidateFn = func(context.Context, dial.ProbeTarget, string) (*liveDiag, error) {
			return nil, errors.New("stop")
		}
		var gotWindow time.Duration
		p.sprayFn = func(_ context.Context, _ []link.Candidate, _ string, w time.Duration) {
			gotWindow = w
		}

		info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: hostKey, Candidates: []link.Candidate{cand}}
		_ = p.routeWAN(context.Background(), srflx, stun.NATCone, info)
		if gotWindow != dial.DefaultWanWindow {
			t.Fatalf("early WAN spray window = %s; want dial.DefaultWanWindow (%s)", gotWindow, dial.DefaultWanWindow)
		}
	})

	t.Run("classic_punch_path", func(t *testing.T) {
		t.Parallel()
		tr := newControlledPunchTransport(hostKey, []link.Candidate{cand}, nil, nil)
		p, _ := newRecordingTestPinger(t, tr, false, false, nil)
		p.dialCandidateFn = func(context.Context, dial.ProbeTarget, string) (*liveDiag, error) {
			return nil, errors.New("stop")
		}
		var gotWindow time.Duration
		p.sprayFn = func(_ context.Context, _ []link.Candidate, _ string, w time.Duration) {
			gotWindow = w
		}

		// Empty HostKey forces the classic punch-then-dial fallback in routeWAN.
		info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: "", Candidates: nil}
		_ = p.routeWAN(context.Background(), srflx, stun.NATCone, info)
		if gotWindow != dial.DefaultWanWindow {
			t.Fatalf("classic WAN spray window = %s; want dial.DefaultWanWindow (%s)", gotWindow, dial.DefaultWanWindow)
		}
	})
}

type countingRelayTransport struct {
	*fakePingTransport
	calls atomic.Int32
}

func (c *countingRelayTransport) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	c.calls.Add(1)
	return c.fakePingTransport.Relay(ctx, req)
}

// TestDisablePeerRelaySkipsPeerRoute verifies that ping skips the peer-relay
// route both when PingConfig.DisablePeerRelay is set explicitly and when
// TUNN_PEER_RELAY=false is set in the environment.
func TestDisablePeerRelaySkipsPeerRoute(t *testing.T) {
	t.Run("config_flag", func(t *testing.T) {
		t.Parallel()
		tr := &countingRelayTransport{
			fakePingTransport: &fakePingTransport{
				relayErr: errors.New("Relay must not be called when DisablePeerRelay is set"),
			},
		}
		p, err := newPinger(PingConfig{
			Target:           "gpu",
			DisablePeerRelay: true,
			Transport:        tr,
		})
		if err != nil {
			t.Fatalf("newPinger: %v", err)
		}
		a := p.routePeer(context.Background(), &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000})
		if a.live != nil {
			t.Fatal("routePeer returned a live session when DisablePeerRelay=true")
		}
		if a.res.Status != StatusSkipped || a.res.Detail != "peer relay disabled" {
			t.Fatalf("routePeer = %+v; want status=%s detail=%q", a.res, StatusSkipped, "peer relay disabled")
		}
		if got := tr.calls.Load(); got != 0 {
			t.Fatalf("Relay() called %d times; want 0", got)
		}
	})

	t.Run("env_var", func(t *testing.T) {
		t.Setenv("TUNN_PEER_RELAY", "false")
		tr := &countingRelayTransport{
			fakePingTransport: &fakePingTransport{
				relayErr: errors.New("Relay must not be called when TUNN_PEER_RELAY=false"),
			},
		}
		p, err := newPinger(PingConfig{
			Target:    "gpu",
			Transport: tr,
		})
		if err != nil {
			t.Fatalf("newPinger: %v", err)
		}
		if !p.cfg.DisablePeerRelay {
			t.Fatal("newPinger did not set DisablePeerRelay=true when TUNN_PEER_RELAY=false")
		}
		a := p.routePeer(context.Background(), &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000})
		if a.live != nil {
			t.Fatal("routePeer returned a live session when TUNN_PEER_RELAY=false")
		}
		if a.res.Status != StatusSkipped || a.res.Detail != "peer relay disabled" {
			t.Fatalf("routePeer = %+v; want status=%s detail=%q", a.res, StatusSkipped, "peer relay disabled")
		}
		if got := tr.calls.Load(); got != 0 {
			t.Fatalf("Relay() called %d times; want 0", got)
		}
	})
}

// TestDbgHonorsDialSetDebugAndConfig verifies that pinger.dbg emits to Log when
// dial.SetDebug(true) or PingConfig.Debug is set, even without TUNN_DEBUG.
// Not parallel: mutates package-global dial.SetDebug state and env.
func TestDbgHonorsDialSetDebugAndConfig(t *testing.T) {
	prev := dial.DebugEnabled()
	t.Cleanup(func() { dial.SetDebug(prev) })
	t.Setenv("TUNN_DEBUG", "false")
	dial.SetDebug(false)

	var buf bytes.Buffer
	p, err := newPinger(PingConfig{
		Target:    "gpu",
		Log:       &buf,
		Transport: &fakePingTransport{},
	})
	if err != nil {
		t.Fatalf("newPinger: %v", err)
	}

	p.dbg("suppressed")
	if buf.Len() != 0 {
		t.Fatalf("dbg emitted while disabled: %q", buf.String())
	}

	dial.SetDebug(true)
	p.dbg("dynamic %d", 42)
	if !strings.Contains(buf.String(), "tunn.sh: dynamic 42\n") {
		t.Fatalf("dbg did not emit with dial.SetDebug(true): %q", buf.String())
	}

	dial.SetDebug(false)
	buf.Reset()
	p.dbg("suppressed-again")
	if buf.Len() != 0 {
		t.Fatalf("dbg emitted after dial.SetDebug(false): %q", buf.String())
	}

	pCfg, err := newPinger(PingConfig{
		Target:    "gpu",
		Debug:     true,
		Log:       &buf,
		Transport: &fakePingTransport{},
	})
	if err != nil {
		t.Fatalf("newPinger (Debug: true): %v", err)
	}
	pCfg.dbg("config-enabled")
	if !strings.Contains(buf.String(), "tunn.sh: config-enabled\n") {
		t.Fatalf("dbg did not emit with PingConfig.Debug=true: %q", buf.String())
	}
}

// TestEarlyPunchPingRouteLANIgnoresWANSource verifies that routeLAN does not
// dial an unmatched public WAN PunchPing source appended by EarlyDirectTargets,
// while still dialing its known LAN host candidate.
func TestEarlyPunchPingRouteLANIgnoresWANSource(t *testing.T) {
	t.Parallel()
	hostKey := testHostKeyLine(t)
	lanCand := link.Candidate{Type: "host", Host: "192.168.1.20", Port: 4433}
	wanFrom := &net.UDPAddr{IP: net.ParseIP("198.51.100.99"), Port: 4433}
	keyLAN := net.JoinHostPort(lanCand.Host, strconv.Itoa(lanCand.Port))
	keyWAN := net.JoinHostPort(wanFrom.IP.String(), strconv.Itoa(wanFrom.Port))

	respGate := make(chan struct{})
	punchCh := make(chan net.Addr, 4)
	tr := newControlledPunchTransport(hostKey, []link.Candidate{lanCand}, respGate, func(string) {
		punchCh <- wanFrom
	})
	p, _ := newRecordingTestPinger(t, tr, false, false, nil)
	p.watchPunchFn = func(string) <-chan net.Addr { return punchCh }
	p.unwatchPunchFn = func(string) {}
	p.sprayFn = func(context.Context, []link.Candidate, string, time.Duration) {}

	var (
		mu     sync.Mutex
		dialed = map[string]bool{}
	)
	lanDialed := make(chan struct{})
	var closeOnce sync.Once
	p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
		k := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
		mu.Lock()
		dialed[k] = tg.Allow0RTT
		if k == keyLAN {
			closeOnce.Do(func() { close(lanDialed) })
		}
		mu.Unlock()
		return nil, errors.New("probe stopped")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	info := proto.ResolveInfo{
		NAT:        stun.NATCone,
		HostKey:    hostKey,
		Candidates: []link.Candidate{lanCand},
	}

	done := make(chan routeAttempt, 1)
	go func() { done <- p.routeLAN(ctx, info) }()

	select {
	case <-lanDialed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for known LAN candidate to be dialed")
	}
	close(respGate)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("routeLAN hung")
	}

	mu.Lock()
	defer mu.Unlock()
	if _, ok := dialed[keyLAN]; !ok {
		t.Fatalf("known LAN candidate %s was not dialed; dialed=%v", keyLAN, dialed)
	}
	if _, ok := dialed[keyWAN]; ok {
		t.Fatalf("routeLAN dialed WAN PunchPing source %s (allow0RTT=%v); want ignored", keyWAN, dialed[keyWAN])
	}
}

// localNonLoopbackLANSource returns a non-loopback UDPAddr on one of this
// host's local subnets that dial.EarlyDirectTargets classifies as Kind="direct".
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

// TestEarlyPunchPingRouteWANIgnoresLANSource verifies that routeWAN does not
// dial an unmatched non-loopback LAN PunchPing source appended by
// EarlyDirectTargets, while still dialing its known WAN srflx candidates.
func TestEarlyPunchPingRouteWANIgnoresLANSource(t *testing.T) {
	t.Parallel()
	hostKey := testHostKeyLine(t)
	candA := link.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 4433}
	candB := link.Candidate{Type: "srflx", Host: "203.0.113.6", Port: 4433}
	lanFrom := localNonLoopbackLANSource(t, 4433)
	keyA := net.JoinHostPort(candA.Host, strconv.Itoa(candA.Port))
	keyB := net.JoinHostPort(candB.Host, strconv.Itoa(candB.Port))
	keyLAN := net.JoinHostPort(lanFrom.IP.String(), strconv.Itoa(lanFrom.Port))

	respGate := make(chan struct{})
	punchCh := make(chan net.Addr, 4)
	tr := newControlledPunchTransport(hostKey, []link.Candidate{candA, candB}, respGate, func(string) {
		punchCh <- lanFrom
	})
	p, _ := newRecordingTestPinger(t, tr, false, false, nil)
	p.watchPunchFn = func(string) <-chan net.Addr { return punchCh }
	p.unwatchPunchFn = func(string) {}
	p.sprayFn = func(context.Context, []link.Candidate, string, time.Duration) {}

	var (
		mu     sync.Mutex
		dialed = map[string]bool{}
	)
	knownDialed := make(chan struct{})
	var closeOnce sync.Once
	p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
		k := net.JoinHostPort(tg.Candidate.Host, strconv.Itoa(tg.Candidate.Port))
		mu.Lock()
		dialed[k] = tg.Allow0RTT
		if _, okA := dialed[keyA]; okA {
			if _, okB := dialed[keyB]; okB {
				closeOnce.Do(func() { close(knownDialed) })
			}
		}
		mu.Unlock()
		return nil, errors.New("probe stopped")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
	info := proto.ResolveInfo{
		NAT:        stun.NATCone, // non-symmetric: allowReversePrflx is false
		HostKey:    hostKey,
		Candidates: []link.Candidate{candA, candB},
	}

	done := make(chan routeAttempt, 1)
	go func() { done <- p.routeWAN(ctx, srflx, stun.NATCone, info) }()

	select {
	case <-knownDialed:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for known WAN srflx candidates to be dialed")
	}
	close(respGate)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("routeWAN hung")
	}

	mu.Lock()
	defer mu.Unlock()
	if _, ok := dialed[keyLAN]; ok {
		t.Fatalf("routeWAN dialed LAN PunchPing source %s (allow0RTT=%v); want ignored", keyLAN, dialed[keyLAN])
	}
	if _, ok := dialed[keyA]; !ok {
		t.Fatalf("known srflx candidate %s was not dialed; dialed=%v", keyA, dialed)
	}
	if _, ok := dialed[keyB]; !ok {
		t.Fatalf("known srflx candidate %s was not dialed; dialed=%v", keyB, dialed)
	}
}
