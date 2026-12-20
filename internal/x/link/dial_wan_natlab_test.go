package link_test

import (
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/internal/natlab"
	"tunn.sh/internal/x/link/linktest"
)

type natlabMemCacheStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newNatlabMemCacheStore() *natlabMemCacheStore {
	return &natlabMemCacheStore{data: make(map[string][]byte)}
}

func (s *natlabMemCacheStore) Load(ns string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.data[ns]
	if !ok {
		return nil, nil
	}
	return append([]byte(nil), b...), nil
}

func (s *natlabMemCacheStore) Update(ns string, fn func([]byte) ([]byte, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var cur []byte
	if b, ok := s.data[ns]; ok {
		cur = append([]byte(nil), b...)
	}
	next, err := fn(cur)
	if err != nil {
		return err
	}
	if next == nil {
		return nil
	}
	s.data[ns] = append([]byte(nil), next...)
	return nil
}

func waitNatlabTicket(t *testing.T, cache *natlabMemCacheStore) {
	t.Helper()
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		b, _ := cache.Load("ticket")
		if len(b) > 2 {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			t.Fatal("timed out waiting for TLS session ticket to be cached")
		}
	}
}

type timedSignalTransport struct {
	*linktest.StubRelayTransport
	startedAt chan time.Time
	starts    atomic.Int32
}

func (t *timedSignalTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	t.starts.Add(1)
	if t.startedAt != nil {
		select {
		case t.startedAt <- time.Now():
		default:
		}
	}
	return t.StubRelayTransport.StartPunch(ctx)
}

// TestDialWarmWANNatlab exercises internal/x/link/dial's warm ticket-only WAN
// race end-to-end against internal/x/link/listener over natlab:
//  1. Public endpoint: warm WAN hit connects with no relay punch and reports
//     route kind "direct-wan".
//  2. Port-Restricted Cone: unsolicited warm WAN Initial is silently dropped,
//     StartPunch fires immediately without a warmHeadStart stall, and the cold
//     punch connects over "direct-wan".
func TestDialWarmWANNatlab(t *testing.T) {
	t.Parallel()

	t.Run("public_endpoint_warm_hit_no_punch", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(201)
		primary, secondary := natStunServers(w)

		warmCallerEP := w.Add("caller-warm", natlab.Cone)
		callerEP := w.Add("caller-cone", natlab.Cone)
		calleeEP := w.Add("callee-pub", natlab.Public)
		defer warmCallerEP.Close()
		defer callerEP.Close()
		defer calleeEP.Close()
		warmCallerEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
		callerEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
		calleeEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})

		ln, _ := startNatlabListener(t, calleeEP)
		cache := newNatlabMemCacheStore()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Step 1: cold dial to populate peers + TLS ticket cache.
		coldTR := newInProcessSignalTransport(
			func(req link.PunchReq) (link.PunchResp, error) {
				resp := ln.HandlePunch(ctx, req)
				resp.Candidates = []link.Candidate{candOf("host", calleeEP.PublicAddr())}
				return resp, nil
			},
			nil,
		)
		conn1, err := dial.Dial(ctx, dial.Config{
			Relay:          "relay",
			Target:         "callee.tunn",
			StunPrimary:    primary,
			StunSecondary:  secondary,
			DisableMDNS:    true,
			Log:            io.Discard,
			Cache:          cache,
			ListenUDP:      func(string, string) (net.PacketConn, error) { return warmCallerEP, nil },
			RelayTransport: coldTR,
		})
		if err != nil {
			t.Fatalf("cold warmup dial: %v", err)
		}
		const warmPayload = "warmup-wan"
		if _, err := conn1.Write([]byte(warmPayload)); err != nil {
			t.Fatalf("warmup write: %v", err)
		}
		got := make([]byte, len(warmPayload))
		if _, err := io.ReadFull(conn1, got); err != nil {
			t.Fatalf("warmup read: %v", err)
		}
		waitNatlabTicket(t, cache)
		_ = conn1.Close()

		// Step 2: warm WAN dial from a fresh caller endpoint. The punch
		// transport never calls ln.HandlePunch and stalls on Exchange, proving
		// the listener accepted the session purely via warm ticket-only WAN
		// with no relay punch.
		var punchReturned atomic.Bool
		warmTR := &timedSignalTransport{
			StubRelayTransport: newInProcessSignalTransport(
				func(req link.PunchReq) (link.PunchResp, error) {
					select {
					case <-time.After(1500 * time.Millisecond):
						punchReturned.Store(true)
						return link.PunchResp{}, errors.New("relay punch disabled")
					case <-ctx.Done():
						return link.PunchResp{}, ctx.Err()
					}
				},
				nil,
			),
			startedAt: make(chan time.Time, 4),
		}

		var (
			mu    sync.Mutex
			route link.Route
		)
		conn2, err := dial.Dial(ctx, dial.Config{
			Relay:          "relay",
			Target:         "callee.tunn",
			StunPrimary:    primary,
			StunSecondary:  secondary,
			DisableMDNS:    true,
			Log:            io.Discard,
			Cache:          cache,
			ListenUDP:      func(string, string) (net.PacketConn, error) { return callerEP, nil },
			RelayTransport: warmTR,
			OnRoute: func(rt link.Route) {
				mu.Lock()
				route = rt
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("warm WAN dial: %v", err)
		}
		defer conn2.Close()

		const payload = "hello-warm-wan-natlab"
		if _, err := conn2.Write([]byte(payload)); err != nil {
			t.Fatalf("warm write: %v", err)
		}
		got2 := make([]byte, len(payload))
		if _, err := io.ReadFull(conn2, got2); err != nil {
			t.Fatalf("warm read: %v", err)
		}
		if string(got2) != payload {
			t.Fatalf("echo = %q, want %q", got2, payload)
		}
		if punchReturned.Load() {
			t.Fatal("relay PunchResp returned before warm WAN dial finished")
		}
		mu.Lock()
		gotRoute := route
		mu.Unlock()
		if gotRoute.Kind != "direct-wan" {
			t.Fatalf("route.Kind = %q, want %q", gotRoute.Kind, "direct-wan")
		}
	})

	t.Run("port_restricted_cone_fallback", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(202)
		primary, secondary := natStunServers(w)

		warmCallerEP := w.Add("caller-warm", natlab.Cone)
		callerEP := w.Add("caller-cone", natlab.Cone)
		calleeEP := w.Add("callee-cone", natlab.Cone)
		defer warmCallerEP.Close()
		defer callerEP.Close()
		defer calleeEP.Close()
		warmCallerEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
		callerEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
		calleeEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})

		ln, _ := startNatlabListener(t, calleeEP)
		cache := newNatlabMemCacheStore()

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		// Step 1: cold dial to warm the ticket + peer cache (with a cached
		// WAN-direct host candidate pointing at calleeEP's Cone external addr).
		coldTR := newInProcessSignalTransport(
			func(req link.PunchReq) (link.PunchResp, error) {
				resp := ln.HandlePunch(ctx, req)
				resp.Candidates = []link.Candidate{
					candOf("host", calleeEP.PublicAddr()),
					candOf("srflx", calleeEP.PublicAddr()),
				}
				return resp, nil
			},
			nil,
		)
		conn1, err := dial.Dial(ctx, dial.Config{
			Relay:          "relay",
			Target:         "callee.tunn",
			StunPrimary:    primary,
			StunSecondary:  secondary,
			DisableMDNS:    true,
			Log:            io.Discard,
			Cache:          cache,
			ListenUDP:      func(string, string) (net.PacketConn, error) { return warmCallerEP, nil },
			RelayTransport: coldTR,
		})
		if err != nil {
			t.Fatalf("cold warmup dial: %v", err)
		}
		const warmPayload = "warmup-cone"
		if _, err := conn1.Write([]byte(warmPayload)); err != nil {
			t.Fatalf("warmup write: %v", err)
		}
		got := make([]byte, len(warmPayload))
		if _, err := io.ReadFull(conn1, got); err != nil {
			t.Fatalf("warmup read: %v", err)
		}
		waitNatlabTicket(t, cache)
		_ = conn1.Close()

		// Step 2: fresh callerEP has no pinhole on calleeEP's Port-Restricted
		// Cone NAT, so the warm WAN QUIC Initial is silently dropped. StartPunch
		// must fire immediately (no warmHeadStart stall) and the cold punch
		// opens the pinhole and connects.
		var punchExchanges atomic.Int32
		fallbackTR := &timedSignalTransport{
			StubRelayTransport: newInProcessSignalTransport(
				func(req link.PunchReq) (link.PunchResp, error) {
					punchExchanges.Add(1)
					resp := ln.HandlePunch(ctx, req)
					resp.Candidates = []link.Candidate{candOf("srflx", calleeEP.PublicAddr())}
					return resp, nil
				},
				nil,
			),
			startedAt: make(chan time.Time, 4),
		}

		var (
			mu    sync.Mutex
			route link.Route
		)
		begin := time.Now()
		conn2, err := dial.Dial(ctx, dial.Config{
			Relay:          "relay",
			Target:         "callee.tunn",
			StunPrimary:    primary,
			StunSecondary:  secondary,
			DisableMDNS:    true,
			Log:            io.Discard,
			HeadStart:      3 * time.Second,
			Cache:          cache,
			ListenUDP:      func(string, string) (net.PacketConn, error) { return callerEP, nil },
			RelayTransport: fallbackTR,
			OnRoute: func(rt link.Route) {
				mu.Lock()
				route = rt
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("Port-Restricted Cone fallback dial: %v", err)
		}
		defer conn2.Close()

		const payload = "hello-cone-fallback-natlab"
		if _, err := conn2.Write([]byte(payload)); err != nil {
			t.Fatalf("fallback write: %v", err)
		}
		got2 := make([]byte, len(payload))
		if _, err := io.ReadFull(conn2, got2); err != nil {
			t.Fatalf("fallback read: %v", err)
		}
		if string(got2) != payload {
			t.Fatalf("echo = %q, want %q", got2, payload)
		}
		select {
		case first := <-fallbackTR.startedAt:
			if d := first.Sub(begin); d >= time.Second {
				t.Fatalf("StartPunch delayed by %s; WAN warm must not wait HeadStart (%s)", d, 3*time.Second)
			}
		default:
			t.Fatal("StartPunch was never called")
		}
		if got := punchExchanges.Load(); got == 0 {
			t.Fatal("expected cold punch exchange after Port-Restricted Cone drop")
		}
		mu.Lock()
		gotRoute := route
		mu.Unlock()
		if gotRoute.Kind != "direct-wan" {
			t.Fatalf("route.Kind = %q, want %q", gotRoute.Kind, "direct-wan")
		}
	})
}
