package ping

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/stun"
)

// barrierSTUNServer is a loopback STUN server that signals arrived when it
// receives a binding request and waits for release before answering.
func barrierSTUNServer(t *testing.T, arrived chan<- struct{}, release <-chan struct{}) string {
	t.Helper()
	pc := loopbackUDP(t)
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

// TestStartupGatherAndResolveOverlap proves gatherNAT and Resolve run concurrently.
func TestStartupGatherAndResolveOverlap(t *testing.T) {
	t.Parallel()
	stunArrived := make(chan struct{}, 1)
	resolveEntered := make(chan struct{})
	stunAddr := barrierSTUNServer(t, stunArrived, resolveEntered)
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
		NewSocket:     func() (net.PacketConn, error) { return loopbackUDP(t), nil },
	})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}
}

// TestOrchestrateParallelConnectSerialMeasure proves orchestrate connects all
// four routes concurrently while measuring them one at a time.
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

// TestOrchestrateMeasuresFastRouteBeforeSlowConnectSettles verifies a fast
// rung-3 direct route is measured before an unrelated slow connect settles.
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
	var measuredBeforeSlow, slowDone atomic.Bool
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
	if out[0].Status != StatusOK || out[0].Count != 1 {
		t.Fatalf("direct route = %+v; want status=%s count=1", out[0], StatusOK)
	}
	if !measuredBeforeSlow.Load() {
		t.Fatal("fast direct route was not measured before slow connect settled")
	}
	if out[0].ConnectMs <= 0 || out[0].ConnectMs >= float64(slowConnect.Milliseconds()) {
		t.Fatalf("direct ConnectMs = %vms; want >0 and <%d", out[0].ConnectMs, slowConnect.Milliseconds())
	}
	if out[1].Status != StatusFailed {
		t.Fatalf("slow route = %+v; want failed", out[1])
	}
}

// TestPingRung3SurvivesLongMeasureWaitBehindOtherRoute verifies the zero-byte
// diag warmup ping keeps Rung-3 sessions alive while waiting on measureMu.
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
	<-time.After(measureWait)
	res := p.measure(context.Background(), connectedAttempt(RouteResult{Route: RouteWAN}, live, "127.0.0.1", start))
	if res.Status != StatusOK || res.Count != 1 {
		t.Fatalf("direct-wan after %s wait = %+v; want status=%s count=1", measureWait, res, StatusOK)
	}
}

func TestPingOldNodeAllRoutesUnsupported(t *testing.T) {
	t.Setenv("TUNN_STUN", "off")
	tr := &fakePingTransport{resolve: proto.ResolveInfo{Name: "gpu", Streams: []string{proto.StreamSSH}}}
	res, err := Ping(context.Background(), PingConfig{
		Target:    "gpu",
		Count:     1,
		Transport: tr,
		NewSocket: func() (net.PacketConn, error) { return loopbackUDP(t), nil },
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
		NewSocket: func() (net.PacketConn, error) { return loopbackUDP(t), nil },
	})
	if err == nil || !strings.Contains(err.Error(), "no such node") {
		t.Fatalf("Ping err = %v; want the resolve error", err)
	}
}

func TestPingNonDiagTransport(t *testing.T) {
	t.Parallel()
	_, err := Ping(context.Background(), PingConfig{Target: "gpu", Transport: &linktest.StubRelayTransport{}})
	if err == nil || !strings.Contains(err.Error(), "not supported") {
		t.Fatalf("Ping err = %v; want diagnostics-not-supported", err)
	}
}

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
	if got.ConnectMs == 0 {
		t.Fatal("relay connect_ms = 0; want the handshake time recorded")
	}
}

func TestPingConfigSocketControlPropagatedAndNotShadowed(t *testing.T) {
	t.Parallel()

	t.Run("invoked on prober Init", func(t *testing.T) {
		var calls atomic.Int32
		p, err := newPinger(PingConfig{
			Relay:     "tunn.sh",
			Target:    "node",
			Transport: &fakePingTransport{},
			SocketControl: func(network, address string, c syscall.RawConn) error {
				calls.Add(1)
				if c == nil {
					return errors.New("nil RawConn")
				}
				return nil
			},
		})
		if err != nil {
			t.Fatalf("newPinger: %v", err)
		}
		if err := p.prober.Init(context.Background()); err != nil {
			t.Fatalf("prober.Init: %v", err)
		}
		p.prober.Close()
		if got := calls.Load(); got != 1 {
			t.Fatalf("SocketControl calls = %d, want 1", got)
		}
	})

	t.Run("error propagates from Ping", func(t *testing.T) {
		wantErr := errors.New("protect rejected udp socket")
		var calls atomic.Int32
		_, err := Ping(context.Background(), PingConfig{
			Relay:     "tunn.sh",
			Target:    "node",
			Transport: &fakePingTransport{},
			SocketControl: func(network, address string, c syscall.RawConn) error {
				calls.Add(1)
				return wantErr
			},
		})
		if !errors.Is(err, wantErr) {
			t.Fatalf("Ping err = %v, want %v", err, wantErr)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("SocketControl calls = %d, want 1", got)
		}
	})

	t.Run("nil SocketControl is no-op", func(t *testing.T) {
		p, err := newPinger(PingConfig{
			Relay:     "tunn.sh",
			Target:    "node",
			Transport: &fakePingTransport{},
		})
		if err != nil {
			t.Fatalf("newPinger: %v", err)
		}
		if err := p.prober.Init(context.Background()); err != nil {
			t.Fatalf("prober.Init: %v", err)
		}
		p.prober.Close()
	})
}

func TestDisablePeerRelaySkipsPeerRoute(t *testing.T) {
	checkSkipped := func(t *testing.T, cfg PingConfig, tr *fakePingTransport) {
		t.Helper()
		p, err := newPinger(cfg)
		if err != nil {
			t.Fatalf("newPinger: %v", err)
		}
		if !p.cfg.DisablePeerRelay {
			t.Fatal("DisablePeerRelay = false; want true")
		}
		a := p.routePeer(context.Background(), &link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000})
		if a.live != nil {
			t.Fatal("routePeer returned a live session when peer relay disabled")
		}
		if a.res.Status != StatusSkipped || a.res.Detail != "peer relay disabled" {
			t.Fatalf("routePeer = %+v; want status=%s detail=%q", a.res, StatusSkipped, "peer relay disabled")
		}
		if got := tr.relayCalls.Load(); got != 0 {
			t.Fatalf("Relay() called %d times; want 0", got)
		}
	}

	t.Run("config_flag", func(t *testing.T) {
		t.Parallel()
		tr := &fakePingTransport{relayErr: errors.New("Relay must not be called")}
		checkSkipped(t, PingConfig{Target: "gpu", DisablePeerRelay: true, Transport: tr}, tr)
	})

	t.Run("env_var", func(t *testing.T) {
		t.Setenv("TUNN_PEER_RELAY", "false")
		tr := &fakePingTransport{relayErr: errors.New("Relay must not be called")}
		checkSkipped(t, PingConfig{Target: "gpu", Transport: tr}, tr)
	})
}

// Not parallel: mutates package-global dial.SetDebug state and env.
func TestDbgHonorsDialSetDebugAndConfig(t *testing.T) {
	prev := dial.DebugEnabled()
	t.Cleanup(func() { dial.SetDebug(prev) })
	t.Setenv("TUNN_DEBUG", "false")
	dial.SetDebug(false)

	var buf bytes.Buffer
	p, err := newPinger(PingConfig{Target: "gpu", Log: &buf, Transport: &fakePingTransport{}})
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

	pCfg, err := newPinger(PingConfig{Target: "gpu", Debug: true, Log: &buf, Transport: &fakePingTransport{}})
	if err != nil {
		t.Fatalf("newPinger (Debug: true): %v", err)
	}
	pCfg.dbg("config-enabled")
	if !strings.Contains(buf.String(), "tunn.sh: config-enabled\n") {
		t.Fatalf("dbg did not emit with PingConfig.Debug=true: %q", buf.String())
	}
}
