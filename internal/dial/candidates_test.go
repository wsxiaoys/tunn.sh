package dial

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// TestPrepareCandidates verifies the shared candidate preparation pipeline on
// udpTransport: stage partitioning, hairpin filtering before NAT64 synthesis,
// symmetric-node IPv4 srflx isolation from WANDirect, WAN deduplication, and
// peer-relay routability filtering.
func TestPrepareCandidates(t *testing.T) {
	pfx, ok := netiface.NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}

	callerSrflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 50000}
	cands := []proto.Candidate{
		{Type: "host", Host: "192.168.1.20", Port: 4433},
		{Type: "host", Host: "fd00:db8::1", Port: 4433},
		{Type: "host", Host: "198.51.100.9", Port: 4433},
		{Type: "host", Host: "2001:db8::1", Port: 4433},
		{Type: "srflx", Host: "203.0.113.5", Port: 51234}, // hairpin match with callerSrflx
		{Type: "srflx", Host: "198.51.100.20", Port: 51235},
		{Type: "srflx", Host: "198.51.100.9", Port: 4433}, // duplicates public v4 host endpoint
	}

	t.Run("nat64_and_hairpin_ordering", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		u := &udpTransport{
			hasPublicV6: func() bool { return true },
			hasLocalV6:  func() bool { return false },
		}
		dc := u.prepareDirectCandidates(context.Background(), cands, callerSrflx, true)

		// LAN keeps IPv4 private host and drops unroutable ULA.
		if len(dc.LAN) != 1 || dc.LAN[0].Host != "192.168.1.20" {
			t.Errorf("LAN = %+v, want only 192.168.1.20", dc.LAN)
		}

		// WANDirect contains public hosts + NAT64 synthesis of public IPv4 host,
		// never any IPv4 srflx or NAT64-synthesized IPv4 srflx.
		wdHosts := map[string]bool{}
		for _, c := range dc.WANDirect {
			wdHosts[c.Host] = true
		}
		for _, want := range []string{"198.51.100.9", "2001:db8::1", "64:ff9b::c633:6409"} {
			if !wdHosts[want] {
				t.Errorf("WANDirect missing %s: %+v", want, dc.WANDirect)
			}
		}
		for _, forbidden := range []string{"203.0.113.5", "64:ff9b::cb00:7105", "198.51.100.20", "64:ff9b::c633:6414"} {
			if wdHosts[forbidden] {
				t.Errorf("WANDirect leaked IPv4 srflx %s: %+v", forbidden, dc.WANDirect)
			}
		}

		// WANPunch drops hairpin 203.0.113.5 AND its NAT64 synthesis, while
		// keeping non-hairpin IPv4 srflx and their NAT64 syntheses.
		wpHosts := map[string]bool{}
		for _, c := range dc.WANPunch {
			wpHosts[c.Host] = true
		}
		for _, forbidden := range []string{"203.0.113.5", "64:ff9b::cb00:7105"} {
			if wpHosts[forbidden] {
				t.Errorf("WANPunch leaked hairpin %s: %+v", forbidden, dc.WANPunch)
			}
		}
		for _, want := range []string{"198.51.100.20", "64:ff9b::c633:6414", "198.51.100.9", "64:ff9b::c633:6409"} {
			if !wpHosts[want] {
				t.Errorf("WANPunch missing %s: %+v", want, dc.WANPunch)
			}
		}

		// prepareWANCandidates(ipv4PunchUsable=false) returns WANDirect only.
		if got := u.prepareWANCandidates(context.Background(), cands, false, callerSrflx, true); !reflect.DeepEqual(got, dc.WANDirect) {
			t.Errorf("prepareWANCandidates(false) = %+v, want %+v", got, dc.WANDirect)
		}

		// prepareWANCandidates(ipv4PunchUsable=true) deduplicates shared endpoints
		// with WANPunch (srflx) preferred over WANDirect (host).
		wanAll := u.prepareWANCandidates(context.Background(), cands, true, callerSrflx, true)
		seen := map[string]int{}
		for _, c := range wanAll {
			k := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
			seen[k]++
			if k == "198.51.100.9:4433" && c.Type != "srflx" {
				t.Errorf("duplicate endpoint 198.51.100.9:4433 kept type=%q, want srflx", c.Type)
			}
		}
		for k, n := range seen {
			if n != 1 {
				t.Errorf("prepareWANCandidates(true) duplicated %s (%d times)", k, n)
			}
		}
	})

	t.Run("peer_relay_filters_unroutable_v6_and_synthesizes_nat64", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		u := &udpTransport{
			hasPublicV6: func() bool { return false },
			hasLocalV6:  func() bool { return false },
		}
		got := u.preparePeerRelayCandidates(context.Background(), []proto.Candidate{
			{Type: "host", Host: "10.255.254.1", Port: 4433},
			{Type: "host", Host: "fd00:db8::1", Port: 4433},
			{Type: "host", Host: "2001:db8::1", Port: 4433},
			{Type: "srflx", Host: "198.51.100.1", Port: 4433},
		})
		hosts := map[string]bool{}
		for _, c := range got {
			hosts[c.Host] = true
		}
		if !hosts["10.255.254.1"] || !hosts["198.51.100.1"] {
			t.Errorf("preparePeerRelayCandidates missing IPv4 candidates: %+v", got)
		}
		for _, unroutable := range []string{"fd00:db8::1", "2001:db8::1", "64:ff9b::c633:6401"} {
			if hosts[unroutable] {
				t.Errorf("preparePeerRelayCandidates admitted unroutable IPv6 %s: %+v", unroutable, got)
			}
		}
	})
}

// controlledPunchTransport delivers a PunchPing (via onExchange) and holds the
// PunchResp behind respGate so tests can deterministically order known-candidate
// dials relative to PunchResp arrival.
type controlledPunchTransport struct {
	hostKey    string
	cands      []proto.Candidate
	respGate   <-chan struct{}
	onExchange func(tok string)
}

func (t *controlledPunchTransport) StartPunch(context.Context) (RelayPunch, error) {
	return controlledPunch{t: t}, nil
}
func (t *controlledPunchTransport) DialRelay(context.Context) (duplex, error) {
	return nil, errors.New("unused")
}
func (t *controlledPunchTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "unused"}, nil
}

type controlledPunch struct{ t *controlledPunchTransport }

func (p controlledPunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	if p.t.onExchange != nil {
		p.t.onExchange(req.Token)
	}
	if p.t.respGate != nil {
		<-p.t.respGate
	}
	return proto.PunchResp{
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
		cand := proto.Candidate{Type: "srflx", Host: "198.51.100.5", Port: 4433}
		candKey := net.JoinHostPort(cand.Host, strconv.Itoa(cand.Port))

		respGate := make(chan struct{})
		dialStarted := make(chan struct{}, 4)
		releaseDial := make(chan struct{})

		var p *pinger
		tr := &controlledPunchTransport{
			hostKey:  hostKey,
			cands:    []proto.Candidate{cand},
			respGate: respGate,
			onExchange: func(tok string) {
				p.waiter.signalPunch(tok, &net.UDPAddr{IP: net.ParseIP("198.51.100.5"), Port: 4433})
			},
		}
		p, _ = newRecordingTestPinger(t, tr, false, false, nil)

		var (
			mu        sync.Mutex
			dialCount = map[string]int{}
		)
		p.dialCandidateFn = func(ctx context.Context, tg dialTarget, _ string) (*liveDiag, error) {
			k := net.JoinHostPort(tg.cand.Host, strconv.Itoa(tg.cand.Port))
			mu.Lock()
			dialCount[k]++
			mu.Unlock()
			dialStarted <- struct{}{}
			<-releaseDial
			return nil, errors.New("dial failed")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
		info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: hostKey, Candidates: []proto.Candidate{cand}}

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
		cand := proto.Candidate{Type: "srflx", Host: "198.51.100.6", Port: 4433}
		candKey := net.JoinHostPort(cand.Host, strconv.Itoa(cand.Port))

		respGate := make(chan struct{})
		knownFailed := make(chan struct{}, 4)

		var p *pinger
		tr := &controlledPunchTransport{
			hostKey:  hostKey,
			cands:    []proto.Candidate{cand},
			respGate: respGate,
			onExchange: func(tok string) {
				p.waiter.signalPunch(tok, &net.UDPAddr{IP: net.ParseIP("198.51.100.6"), Port: 4433})
			},
		}
		p, _ = newRecordingTestPinger(t, tr, false, false, nil)

		var (
			mu        sync.Mutex
			dialCount = map[string]int{}
		)
		p.dialCandidateFn = func(ctx context.Context, tg dialTarget, _ string) (*liveDiag, error) {
			k := net.JoinHostPort(tg.cand.Host, strconv.Itoa(tg.cand.Port))
			mu.Lock()
			dialCount[k]++
			mu.Unlock()
			knownFailed <- struct{}{}
			return nil, errors.New("known failed early")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.10", Port: 50000}
		info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: hostKey, Candidates: []proto.Candidate{cand}}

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
