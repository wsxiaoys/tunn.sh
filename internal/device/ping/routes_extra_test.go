package ping

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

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

// controlledPunchTransport delivers a PunchPing (via onExchange) and holds the
// PunchResp behind respGate so tests can deterministically order known-candidate
// dials relative to PunchResp arrival.
type controlledPunchTransport struct {
	hostKey    string
	cands      []link.Candidate
	respGate   <-chan struct{}
	onExchange func(tok string)
}

func (t *controlledPunchTransport) StartPunch(context.Context) (link.RelayPunch, error) {
	return controlledPunch{t: t}, nil
}
func (t *controlledPunchTransport) DialRelay(context.Context) (link.Duplex, error) {
	return nil, errors.New("unused")
}
func (t *controlledPunchTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	return link.RelayResp{Error: "unused"}, nil
}

type controlledPunch struct{ t *controlledPunchTransport }

func (p controlledPunch) Exchange(req link.PunchReq) (link.PunchResp, error) {
	if p.t.onExchange != nil {
		p.t.onExchange(req.Token)
	}
	if p.t.respGate != nil {
		<-p.t.respGate
	}
	return link.PunchResp{
		OK:         true,
		HostKey:    p.t.hostKey,
		Candidates: p.t.cands,
	}, nil
}
func (p controlledPunch) Close() error { return nil }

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

		tr := &controlledPunchTransport{
			hostKey:  hostKey,
			cands:    []link.Candidate{cand},
			respGate: respGate,
			onExchange: func(string) {
				punchCh <- &net.UDPAddr{IP: net.ParseIP("198.51.100.5"), Port: 4433}
			},
		}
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

		tr := &controlledPunchTransport{
			hostKey:  hostKey,
			cands:    []link.Candidate{cand},
			respGate: respGate,
			onExchange: func(string) {
				punchCh <- &net.UDPAddr{IP: net.ParseIP("198.51.100.6"), Port: 4433}
			},
		}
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
