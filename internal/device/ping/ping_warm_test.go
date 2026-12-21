package ping

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// blockingPunchTransport lets a test control exactly when StartPunch / Exchange
// returns and observe whether the punch context was cancelled.
type blockingPunchTransport struct {
	hostKey       string
	punchCands    []link.Candidate
	gate          chan struct{}
	punchStarted  chan struct{}
	punchCanceled chan struct{}
	punchCalls    atomic.Int64
}

func (t *blockingPunchTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	t.punchCalls.Add(1)
	if t.punchStarted != nil {
		select {
		case t.punchStarted <- struct{}{}:
		default:
		}
	}
	if t.gate != nil {
		select {
		case <-t.gate:
		case <-ctx.Done():
			if t.punchCanceled != nil {
				select {
				case t.punchCanceled <- struct{}{}:
				default:
				}
			}
			return nil, ctx.Err()
		}
	}
	return &fakePunch{
		resp: link.PunchResp{OK: true, HostKey: t.hostKey, Candidates: t.punchCands},
	}, nil
}

func (t *blockingPunchTransport) DialRelay(context.Context) (link.Duplex, error) {
	return nil, errors.New("no relay")
}
func (t *blockingPunchTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	return link.RelayResp{Error: "no relay"}, nil
}

func waitAtomicPos(t *testing.T, v *atomic.Int32, desc string) {
	t.Helper()
	if v.Load() > 0 {
		return
	}
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if v.Load() > 0 {
				return
			}
		case <-deadline.C:
			t.Fatalf("timed out waiting for %s", desc)
		}
	}
}

func newCountedLiveDiag(detail string, closed *atomic.Int32) *liveDiag {
	return &liveDiag{
		cand: detail,
		close: func() error {
			if closed != nil {
				closed.Add(1)
			}
			return nil
		},
	}
}

// pickOffLANCandidate returns a non-public host candidate that matches no local
// interface/subnet on this machine, so Change 7's off-LAN test is deterministic
// on any host.
func pickOffLANCandidate(t *testing.T, p *pinger) link.Candidate {
	t.Helper()
	probes := []string{
		"198.18.254.1",
		"100.64.254.1",
		"10.255.254.1",
		"172.31.254.1",
		"192.168.254.1",
	}
	for _, host := range probes {
		c := link.Candidate{Type: "host", Host: host, Port: 5000}
		if !dial.HasLocalLAN([]link.Candidate{c}) && len(p.prober.SelectLANCandidates([]link.Candidate{c})) == 1 {
			return c
		}
	}
	t.Fatal("could not find an off-LAN non-public host candidate on this host")
	return link.Candidate{}
}

// TestRouteWANWarmHitBeatsPunch proves that when a cached ticket and known WAN
// candidates exist, a warm ticket-only dial wins in the gate select without any
// PunchPing or PunchResp being delivered, carries no punch token, and cancels
// the in-flight punch.
func TestRouteWANWarmHitBeatsPunch(t *testing.T) {
	t.Parallel()
	hostKey := testHostKeyLine(t)
	wanCand := link.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 5000}

	tr := &blockingPunchTransport{
		hostKey:       hostKey,
		punchCands:    []link.Candidate{wanCand},
		gate:          make(chan struct{}), // never closed: PunchResp is withheld
		punchStarted:  make(chan struct{}, 1),
		punchCanceled: make(chan struct{}, 1),
	}
	p := newTestPinger(t, tr)
	p.hasCachedTicketFn = func(hk string) bool { return hk == hostKey }
	// Never deliver a PunchPing.
	p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
	p.unwatchPunchFn = func(string) {}

	var warmClosed atomic.Int32
	var warmSeen atomic.Bool
	p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
		if !tg.TicketOnly {
			t.Errorf("unexpected cold dial when neither PunchPing nor PunchResp arrived: %+v", tg)
			return nil, errors.New("unexpected cold dial")
		}
		if !tg.Allow0RTT {
			t.Errorf("warm target Allow0RTT = false; want true")
		}
		if tg.Token != "" {
			t.Errorf("warm target Token = %q; want empty (no punch token)", tg.Token)
		}
		if tg.Timeout != dial.WANDialTimeout {
			t.Errorf("warm target Timeout = %s; want %s", tg.Timeout, dial.WANDialTimeout)
		}
		warmSeen.Store(true)
		return newCountedLiveDiag(detail, &warmClosed), nil
	}

	srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
	info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := p.routeWAN(ctx, srflx, stun.NATCone, info)

	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want connected warm session", a.res)
	}
	if a.res.Route != RouteWAN {
		t.Fatalf("routeWAN Route = %q; want %q", a.res.Route, RouteWAN)
	}
	if a.detail != "203.0.113.10:5000" {
		t.Fatalf("routeWAN detail = %q; want 203.0.113.10:5000", a.detail)
	}
	if !warmSeen.Load() {
		t.Fatal("warm ticket-only dial was not invoked")
	}
	if warmClosed.Load() != 0 {
		t.Fatalf("winning warm liveDiag was closed (%d times)", warmClosed.Load())
	}
	_ = a.live.close()

	// The in-flight punch must have been cancelled when warm won.
	select {
	case <-tr.punchCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight punch was not cancelled after warm hit")
	}
}

// TestRouteWANWarmSilentDropColdStartsImmediately simulates a Restricted Cone
// NAT that silently drops the unpunched warm Initial: cold punching and cold
// dialing must start immediately in parallel (no warm head-start delay) and
// connect while the warm dial is still blocked.
func TestRouteWANWarmSilentDropColdStartsImmediately(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "eth0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("192.0.2.10/24")},
			IsDefault: true,
			IsUp:      true,
		},
	})

	hostKey := testHostKeyLine(t)
	wanCand := link.Candidate{Type: "srflx", Host: "203.0.113.20", Port: 5000}

	tr := &blockingPunchTransport{
		hostKey:      hostKey,
		punchCands:   []link.Candidate{wanCand},
		punchStarted: make(chan struct{}, 1),
	}
	p := newTestPinger(t, tr)
	p.hasCachedTicketFn = func(string) bool { return true }
	p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
	p.unwatchPunchFn = func(string) {}
	p.sprayFn = func(context.Context, []link.Candidate, string, time.Duration) {}

	var start time.Time
	warmStarted := make(chan struct{}, 1)
	var coldClosed atomic.Int32
	var coldLive *liveDiag
	var coldElapsed atomic.Int64
	coldElapsed.Store(-1)
	p.dialCandidateFn = func(ctx context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
		if tg.TicketOnly {
			select {
			case warmStarted <- struct{}{}:
			default:
			}
			// Silently dropped: never answers until cancelled.
			<-ctx.Done()
			return nil, ctx.Err()
		}
		coldElapsed.CompareAndSwap(-1, int64(time.Since(start)))
		coldLive = newCountedLiveDiag(detail, &coldClosed)
		return coldLive, nil
	}

	srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
	info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}

	start = time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	a := p.routeWAN(ctx, srflx, stun.NATCone, info)
	rawElapsed := coldElapsed.Load()

	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want cold connected session", a.res)
	}
	if a.live != coldLive {
		t.Fatal("routeWAN did not return the cold session")
	}
	_ = a.live.close()

	// Verify warm actually ran and cold did not wait for any head-start timer.
	select {
	case <-warmStarted:
	case <-time.After(time.Second):
		t.Fatal("warm dial was not started in parallel")
	}
	if rawElapsed == -1 {
		t.Fatal("cold dialCandidateFn was never entered")
	}
	elapsed := time.Duration(rawElapsed)
	if elapsed >= dial.WarmLANTimeout {
		t.Fatalf("cold WAN took %s (>= WarmLANTimeout %s); cold must start immediately with no head-start delay", elapsed, dial.WarmLANTimeout)
	}
}

// TestRouteWANWarmFastFailDoesNotPolluteCold proves that a fast warm failure
// (e.g., rotated ticket / errUnsupported) neither cancels ctx, nor ends the
// race, nor pollutes lastErr when the cold path later succeeds or fails.
func TestRouteWANWarmFastFailDoesNotPolluteCold(t *testing.T) {
	t.Parallel()

	t.Run("warm_fails_in_gate_cold_succeeds", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		wanCand := link.Candidate{Type: "srflx", Host: "203.0.113.30", Port: 5000}

		punchGate := make(chan struct{})
		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{wanCand},
			gate:       punchGate,
		}
		p := newTestPinger(t, tr)
		p.hasCachedTicketFn = func(string) bool { return true }
		p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p.unwatchPunchFn = func(string) {}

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

		// Release PunchResp only after warm has already failed, so warm misses
		// inside the gate select.
		go func() {
			<-warmFailed
			time.Sleep(10 * time.Millisecond)
			close(punchGate)
		}()

		srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}
		a := p.routeWAN(context.Background(), srflx, stun.NATCone, info)
		if a.live == nil || a.live != coldLive {
			t.Fatalf("routeWAN = %+v; want cold session after warm fast-fail", a.res)
		}
		_ = a.live.close()
	})

	t.Run("warm_fails_in_race_loop_does_not_pollute_lastErr", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		wanCand := link.Candidate{Type: "srflx", Host: "203.0.113.31", Port: 5000}

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{wanCand},
		}
		p := newTestPinger(t, tr)
		p.hasCachedTicketFn = func(string) bool { return true }
		p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p.unwatchPunchFn = func(string) {}

		coldStarted := make(chan struct{})
		warmDone := make(chan struct{})
		p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, _ string) (*liveDiag, error) {
			if tg.TicketOnly {
				// Wait until cold has entered the race loop, then fail warm.
				<-coldStarted
				defer close(warmDone)
				return nil, errors.New("warm: session did not resume")
			}
			close(coldStarted)
			<-warmDone
			time.Sleep(10 * time.Millisecond)
			return nil, errors.New("cold: connection refused")
		}

		srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}
		a := p.routeWAN(context.Background(), srflx, stun.NATCone, info)
		if a.res.Status != StatusFailed {
			t.Fatalf("routeWAN = %+v; want failed", a.res)
		}
		if !strings.Contains(a.res.Detail, "cold: connection refused") {
			t.Fatalf("routeWAN detail = %q; want cold error", a.res.Detail)
		}
		if strings.Contains(a.res.Detail, "warm") {
			t.Fatalf("routeWAN detail = %q; warm error must not pollute lastErr", a.res.Detail)
		}
	})
}

// TestRouteWANWarmRaceClosesLoserBothOrders proves that no *liveDiag leaks in
// either win order: when cold wins while warm is still pending, the late warm
// *liveDiag is closed; when warm wins while cold is still pending, the late
// cold *liveDiag is drained and closed.
func TestRouteWANWarmRaceClosesLoserBothOrders(t *testing.T) {
	t.Parallel()

	t.Run("cold_wins_closes_late_warm", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		wanCand := link.Candidate{Type: "srflx", Host: "203.0.113.40", Port: 5000}

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{wanCand},
		}
		p := newTestPinger(t, tr)
		p.hasCachedTicketFn = func(string) bool { return true }
		p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p.unwatchPunchFn = func(string) {}

		releaseWarm := make(chan struct{})
		var warmClosed, coldClosed atomic.Int32
		p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
			if tg.TicketOnly {
				// Deliberately ignore ctx.Done() to simulate a warm dial that
				// completes its handshake right as cold wins and returns a liveDiag.
				<-releaseWarm
				return newCountedLiveDiag(detail, &warmClosed), nil
			}
			return newCountedLiveDiag(detail, &coldClosed), nil
		}

		srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}
		a := p.routeWAN(context.Background(), srflx, stun.NATCone, info)
		if a.live == nil {
			t.Fatalf("routeWAN = %+v; want cold winner", a.res)
		}

		// Now release the late warm result after routeWAN has already returned.
		close(releaseWarm)
		waitAtomicPos(t, &warmClosed, "late warm liveDiag close")
		if got := warmClosed.Load(); got != 1 {
			t.Fatalf("late warm liveDiag close count = %d; want 1", got)
		}
		if got := coldClosed.Load(); got != 0 {
			t.Fatalf("winning cold liveDiag close count = %d; want 0", got)
		}
		_ = a.live.close()
	})

	t.Run("warm_wins_closes_late_cold", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		wanCand := link.Candidate{Type: "srflx", Host: "203.0.113.41", Port: 5000}

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{wanCand},
		}
		p := newTestPinger(t, tr)
		p.hasCachedTicketFn = func(string) bool { return true }
		p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p.unwatchPunchFn = func(string) {}

		coldStarted := make(chan struct{})
		releaseCold := make(chan struct{})
		var warmClosed, coldClosed atomic.Int32
		p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
			if tg.TicketOnly {
				// Wait until the cold dial is in flight so warm wins in the race loop.
				<-coldStarted
				return newCountedLiveDiag(detail, &warmClosed), nil
			}
			close(coldStarted)
			// Deliberately ignore ctx.Done() to simulate a cold dial finishing
			// just after warm won.
			<-releaseCold
			return newCountedLiveDiag(detail, &coldClosed), nil
		}

		srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{wanCand}}
		a := p.routeWAN(context.Background(), srflx, stun.NATCone, info)
		if a.live == nil {
			t.Fatalf("routeWAN = %+v; want warm winner", a.res)
		}

		// Release the late cold dial after routeWAN has returned.
		close(releaseCold)
		waitAtomicPos(t, &coldClosed, "late cold liveDiag close")
		if got := coldClosed.Load(); got != 1 {
			t.Fatalf("late cold liveDiag close count = %d; want 1", got)
		}
		if got := warmClosed.Load(); got != 0 {
			t.Fatalf("winning warm liveDiag close count = %d; want 0", got)
		}
		_ = a.live.close()
	})
}

// TestRouteLANWarmLocalGatingParity covers Change 7: an off-LAN cached host
// candidate skips the sequential warm wait even with a cached ticket and goes
// straight to cold routeDirectReady, while a local cached host candidate still
// warms first bounded by dial.WarmLANTimeout.
func TestRouteLANWarmLocalGatingParity(t *testing.T) {
	t.Parallel()

	t.Run("off_lan_skips_warm_wait", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		tr := &blockingPunchTransport{hostKey: hostKey}
		p := newTestPinger(t, tr)
		offLan := pickOffLANCandidate(t, p)
		tr.punchCands = []link.Candidate{offLan}

		p.hasCachedTicketFn = func(string) bool { return true }
		p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p.unwatchPunchFn = func(string) {}

		var warmCalled atomic.Bool
		p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
			if tg.TicketOnly {
				warmCalled.Store(true)
				return nil, errors.New("should not warm off-LAN")
			}
			return newCountedLiveDiag(detail, nil), nil
		}

		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{offLan}}
		a := p.routeLAN(context.Background(), info)
		if a.live == nil {
			t.Fatalf("routeLAN = %+v; want cold connected session", a.res)
		}
		_ = a.live.close()
		if warmCalled.Load() {
			t.Fatal("routeLAN attempted sequential warm dial for off-LAN host candidate; want warm skipped")
		}
		if got := tr.punchCalls.Load(); got != 1 {
			t.Fatalf("punchCalls = %d; want 1 (went straight to cold routeDirectReady)", got)
		}
	})

	t.Run("on_lan_warms_first_bounded_by_WarmLANTimeout", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		localCand := link.Candidate{Type: "host", Host: "127.0.0.1", Port: 5000}
		if !dial.HasLocalLAN([]link.Candidate{localCand}) {
			t.Fatal("expected loopback candidate to satisfy dial.HasLocalLAN")
		}

		// Sub-case 1: local warm succeeds before any punch.
		tr := &blockingPunchTransport{hostKey: hostKey, punchCands: []link.Candidate{localCand}}
		p := newTestPinger(t, tr)
		p.hasCachedTicketFn = func(string) bool { return true }

		var gotTimeout atomic.Int64
		p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
			if !tg.TicketOnly {
				t.Errorf("unexpected cold dial when local warm should win first")
			}
			gotTimeout.Store(int64(tg.Timeout))
			return newCountedLiveDiag(detail, nil), nil
		}

		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{localCand}}
		a := p.routeLAN(context.Background(), info)
		if a.live == nil {
			t.Fatalf("routeLAN = %+v; want warm connected session", a.res)
		}
		_ = a.live.close()
		if tr.punchCalls.Load() != 0 {
			t.Fatalf("punchCalls = %d; want 0 on local warm hit", tr.punchCalls.Load())
		}
		if time.Duration(gotTimeout.Load()) != dial.WarmLANTimeout {
			t.Fatalf("warm LAN timeout = %s; want %s", time.Duration(gotTimeout.Load()), dial.WarmLANTimeout)
		}

		// Sub-case 2: local warm times out / misses, then falls back to cold punch.
		tr2 := &blockingPunchTransport{hostKey: hostKey, punchCands: []link.Candidate{localCand}}
		p2 := newTestPinger(t, tr2)
		p2.hasCachedTicketFn = func(string) bool { return true }
		p2.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p2.unwatchPunchFn = func(string) {}

		var warmTimeoutSeen atomic.Bool
		p2.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
			if tg.TicketOnly {
				if tg.Timeout != dial.WarmLANTimeout {
					t.Errorf("warm LAN timeout = %s; want %s", tg.Timeout, dial.WarmLANTimeout)
				}
				warmTimeoutSeen.Store(true)
				return nil, context.DeadlineExceeded
			}
			return newCountedLiveDiag(detail, nil), nil
		}

		a2 := p2.routeLAN(context.Background(), info)
		if a2.live == nil {
			t.Fatalf("routeLAN fallback = %+v; want cold connected session", a2.res)
		}
		_ = a2.live.close()
		if !warmTimeoutSeen.Load() {
			t.Fatal("local routeLAN did not attempt warm dial before cold fallback")
		}
		if tr2.punchCalls.Load() != 1 {
			t.Fatalf("punchCalls = %d; want 1 after local warm miss", tr2.punchCalls.Load())
		}
	})
}
