package ping

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/device"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/stun"
)

type memPingCacheStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemPingCacheStore() *memPingCacheStore {
	return &memPingCacheStore{data: make(map[string][]byte)}
}

func (m *memPingCacheStore) Load(namespace string) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	b := m.data[namespace]
	if b == nil {
		return nil, nil
	}
	return append([]byte(nil), b...), nil
}

func (m *memPingCacheStore) Update(namespace string, fn func(cur []byte) ([]byte, error)) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var cur []byte
	if b := m.data[namespace]; b != nil {
		cur = append([]byte(nil), b...)
	}
	next, err := fn(cur)
	if err != nil {
		return err
	}
	if next != nil {
		m.data[namespace] = append([]byte(nil), next...)
	}
	return nil
}

type staticPingNetMonitor struct {
	fp string
}

func (m staticPingNetMonitor) Subscribe(context.Context) (<-chan link.NetChange, func()) {
	return nil, func() {}
}

func (m staticPingNetMonitor) Fingerprint() string {
	return m.fp
}

type diagPunchTransport struct {
	*blockingPunchTransport
}

func (d *diagPunchTransport) Resolve(context.Context) (proto.ResolveInfo, error) {
	return proto.ResolveInfo{}, errors.New("unused in routeWAN unit test")
}

func (d *diagPunchTransport) DialDiag(context.Context) (diag.Stream, error) {
	return nil, errors.New("unused in routeWAN unit test")
}

func seedPingNATCache(t *testing.T, store *memPingCacheStore, fp, primary, secondary string, noHairpin bool) {
	t.Helper()
	resolvedPrimary, resolvedSecondaries := stun.ResolveLegs(stun.LegsConfig{
		Primary:   primary,
		Secondary: secondary,
	})
	normSecParts := make([]string, 0, len(resolvedSecondaries))
	for _, s := range resolvedSecondaries {
		if trimmed := strings.ToLower(strings.TrimSpace(s)); trimmed != "" {
			normSecParts = append(normSecParts, trimmed)
		}
	}
	key := fp + "\x00" + strings.ToLower(strings.TrimSpace(resolvedPrimary)) + "\x00" + strings.Join(normSecParts, ",")
	payload := struct {
		Entries map[string]struct {
			Class     string `json:"class"`
			NoHairpin bool   `json:"no_hairpin,omitempty"`
			UpdatedAt int64  `json:"updated_at"`
		} `json:"entries"`
	}{
		Entries: map[string]struct {
			Class     string `json:"class"`
			NoHairpin bool   `json:"no_hairpin,omitempty"`
			UpdatedAt int64  `json:"updated_at"`
		}{
			key: {
				Class:     "cone",
				NoHairpin: noHairpin,
				UpdatedAt: time.Now().UnixNano(),
			},
		},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Update("nat", func([]byte) ([]byte, error) { return b, nil }); err != nil {
		t.Fatal(err)
	}
}

func newTestPingerWithCache(t *testing.T, tr *blockingPunchTransport, store link.CacheStore, netMon link.NetMonitor, stunPrimary, stunSecondary string) *pinger {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	p, err := newPinger(PingConfig{
		Count:         1,
		Cache:         store,
		StunPrimary:   stunPrimary,
		StunSecondary: stunSecondary,
		Transport:     &diagPunchTransport{blockingPunchTransport: tr},
		NewSocket:     func() (net.PacketConn, error) { return pc, nil },
		netMonitor:    netMon,
	})
	if err != nil {
		_ = pc.Close()
		t.Fatal(err)
	}
	if err := p.prober.Init(context.Background()); err != nil {
		_ = pc.Close()
		t.Fatal(err)
	}
	t.Cleanup(p.prober.Close)
	return p
}

// TestRouteWANHonorsCachedNoHairpin verifies that ping.Ping's ProberConfig
// wiring passes NetMonitor into dial.Prober and that routeWAN drops
// same-public-IP IPv4 srflx candidates when the shared NAT cache records
// NoHairpin=true under NetMonitor.Fingerprint(), dialing only non-hairpin WAN
// candidates (or skipping when none remain), and still dials the candidate when
// NoHairpin=false.
func TestRouteWANHonorsCachedNoHairpin(t *testing.T) {
	t.Parallel()

	const (
		stunPrimary   = "203.0.113.1:3478"
		stunSecondary = "off"
	)

	monitor := staticPingNetMonitor{fp: "eth0:172.16.0.6/30;def4=eth0/172.16.0.5;"}
	callerSrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	hairpinCand := link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 50001}
	otherCand := link.Candidate{Type: "srflx", Host: "198.51.100.9", Port: 50002}

	t.Run("drops_hairpin_and_dials_other_srflx", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		store := newMemPingCacheStore()
		seedPingNATCache(t, store, monitor.Fingerprint(), stunPrimary, stunSecondary, true)

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{hairpinCand, otherCand},
		}
		p := newTestPingerWithCache(t, tr, store, monitor, stunPrimary, stunSecondary)
		p.hasCachedTicketFn = func(string) bool { return false }
		p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p.unwatchPunchFn = func(string) {}

		var mu sync.Mutex
		var dialed []string
		p.dialCandidateFn = func(_ context.Context, tg dial.ProbeTarget, detail string) (*liveDiag, error) {
			mu.Lock()
			dialed = append(dialed, detail)
			mu.Unlock()
			return newCountedLiveDiag(detail, nil), nil
		}

		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{hairpinCand, otherCand}}
		a := p.routeWAN(context.Background(), callerSrflx, stun.NATCone, info)
		if a.live == nil {
			t.Fatalf("routeWAN = %+v; want connected session via non-hairpin candidate", a.res)
		}
		_ = a.live.close()
		if a.detail != "198.51.100.9:50002" {
			t.Fatalf("routeWAN detail = %q; want 198.51.100.9:50002", a.detail)
		}
		mu.Lock()
		defer mu.Unlock()
		for _, d := range dialed {
			if d == "203.0.113.7:50001" {
				t.Fatalf("routeWAN dialed hairpin candidate %q despite cached NoHairpin=true (dialed=%v)", d, dialed)
			}
		}
	})

	t.Run("skips_when_only_hairpin_candidate", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		store := newMemPingCacheStore()
		seedPingNATCache(t, store, monitor.Fingerprint(), stunPrimary, stunSecondary, true)

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{hairpinCand},
		}
		p := newTestPingerWithCache(t, tr, store, monitor, stunPrimary, stunSecondary)
		p.dialCandidateFn = func(_ context.Context, _ dial.ProbeTarget, detail string) (*liveDiag, error) {
			t.Errorf("unexpected dial of %s when only hairpin candidate exists", detail)
			return newCountedLiveDiag(detail, nil), nil
		}

		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{hairpinCand}}
		a := p.routeWAN(context.Background(), callerSrflx, stun.NATCone, info)
		if a.live != nil || a.res.Status != StatusSkipped {
			t.Fatalf("routeWAN = %+v; want skipped when only hairpin candidate exists", a.res)
		}
		if tr.punchCalls.Load() != 0 {
			t.Fatalf("punchCalls = %d; want 0 when all WAN candidates were filtered", tr.punchCalls.Load())
		}
	})

	t.Run("dials_hairpin_when_cache_no_hairpin_false", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		store := newMemPingCacheStore()
		seedPingNATCache(t, store, monitor.Fingerprint(), stunPrimary, stunSecondary, false)

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{hairpinCand},
		}
		p := newTestPingerWithCache(t, tr, store, monitor, stunPrimary, stunSecondary)
		p.hasCachedTicketFn = func(string) bool { return false }
		p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
		p.unwatchPunchFn = func(string) {}

		p.dialCandidateFn = func(_ context.Context, _ dial.ProbeTarget, detail string) (*liveDiag, error) {
			return newCountedLiveDiag(detail, nil), nil
		}

		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{hairpinCand}}
		a := p.routeWAN(context.Background(), callerSrflx, stun.NATCone, info)
		if a.live == nil {
			t.Fatalf("routeWAN = %+v; want connected session when NoHairpin=false", a.res)
		}
		_ = a.live.close()
		if a.detail != "203.0.113.7:50001" {
			t.Fatalf("routeWAN detail = %q; want 203.0.113.7:50001", a.detail)
		}
	})

	t.Run("default_device_netmonitor_wiring", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		store := newMemPingCacheStore()
		seedPingNATCache(t, store, device.NetMonitor().Fingerprint(), stunPrimary, stunSecondary, true)

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{hairpinCand},
		}
		// Pass nil netMon so newPinger exercises its production default: device.NetMonitor().
		p := newTestPingerWithCache(t, tr, store, nil, stunPrimary, stunSecondary)
		p.dialCandidateFn = func(_ context.Context, _ dial.ProbeTarget, detail string) (*liveDiag, error) {
			t.Errorf("unexpected dial of %s when device.NetMonitor() cache has NoHairpin=true", detail)
			return newCountedLiveDiag(detail, nil), nil
		}

		info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{hairpinCand}}
		a := p.routeWAN(context.Background(), callerSrflx, stun.NATCone, info)
		if a.live != nil || a.res.Status != StatusSkipped {
			t.Fatalf("routeWAN = %+v; want skipped under default device.NetMonitor() wiring", a.res)
		}
	})
}

// TestRouteWANHonorsDisableNATCacheEnv verifies that TUNN_NAT_CACHE=0 disables
// NAT cache lookups in ping's Prober, keeping same-public-IP srflx candidates
// even when the cache holds NoHairpin=true.
func TestRouteWANHonorsDisableNATCacheEnv(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "0")

	const (
		stunPrimary   = "203.0.113.1:3478"
		stunSecondary = "off"
	)

	monitor := staticPingNetMonitor{fp: "eth0:172.16.0.6/30;def4=eth0/172.16.0.5;"}
	callerSrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	hairpinCand := link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 50001}

	hostKey := testHostKeyLine(t)
	store := newMemPingCacheStore()
	seedPingNATCache(t, store, monitor.Fingerprint(), stunPrimary, stunSecondary, true)

	tr := &blockingPunchTransport{
		hostKey:    hostKey,
		punchCands: []link.Candidate{hairpinCand},
	}
	p := newTestPingerWithCache(t, tr, store, monitor, stunPrimary, stunSecondary)
	p.hasCachedTicketFn = func(string) bool { return false }
	p.watchPunchFn = func(string) <-chan net.Addr { return make(chan net.Addr) }
	p.unwatchPunchFn = func(string) {}
	p.dialCandidateFn = func(_ context.Context, _ dial.ProbeTarget, detail string) (*liveDiag, error) {
		return newCountedLiveDiag(detail, nil), nil
	}

	info := proto.ResolveInfo{HostKey: hostKey, Candidates: []link.Candidate{hairpinCand}}
	a := p.routeWAN(context.Background(), callerSrflx, stun.NATCone, info)
	if a.live == nil {
		t.Fatalf("routeWAN = %+v; want connected session when TUNN_NAT_CACHE=0", a.res)
	}
	_ = a.live.close()
	if a.detail != "203.0.113.7:50001" {
		t.Fatalf("routeWAN detail = %q; want 203.0.113.7:50001", a.detail)
	}
}
