package ping

import (
	"context"
	"encoding/json"
	"net"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/netiface"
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

func testIfaceFingerprint() string {
	addrs := netiface.ListMonitor()
	parts := make([]string, 0, len(addrs))
	for _, a := range addrs {
		parts = append(parts, a.IP.String()+"/"+a.Prefix.String())
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func seedPingNATCache(t *testing.T, store *memPingCacheStore, primary, secondary string, noHairpin bool) {
	t.Helper()
	normSec := secondary
	if normSec == "off" {
		normSec = ""
	}
	key := testIfaceFingerprint() + "\x00" + strings.ToLower(strings.TrimSpace(primary)) + "\x00" + strings.ToLower(strings.TrimSpace(normSec))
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

func newTestPingerWithCache(t *testing.T, tr link.RelayTransport, store link.CacheStore, stunPrimary, stunSecondary string) *pinger {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	prober := dial.NewProber(dial.ProberConfig{
		StunPrimary:   stunPrimary,
		StunSecondary: stunSecondary,
		Cache:         store,
		NewSocket:     func() (net.PacketConn, error) { return pc, nil },
	})
	if err := prober.Init(context.Background()); err != nil {
		_ = pc.Close()
		t.Fatal(err)
	}
	t.Cleanup(prober.Close)
	return &pinger{
		cfg:       PingConfig{Count: 1, Cache: store, StunPrimary: stunPrimary, StunSecondary: stunSecondary},
		transport: tr,
		prober:    prober,
	}
}

// TestRouteWANHonorsCachedNoHairpin verifies that routeWAN drops same-public-IP
// IPv4 srflx candidates when the shared NAT cache records NoHairpin=true,
// dialing only non-hairpin WAN candidates (or skipping when none remain), and
// still dials the candidate when NoHairpin=false.
func TestRouteWANHonorsCachedNoHairpin(t *testing.T) {
	t.Parallel()

	const (
		stunPrimary   = "203.0.113.1:3478"
		stunSecondary = "off"
	)

	callerSrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	hairpinCand := link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 50001}
	otherCand := link.Candidate{Type: "srflx", Host: "198.51.100.9", Port: 50002}

	t.Run("drops_hairpin_and_dials_other_srflx", func(t *testing.T) {
		t.Parallel()
		hostKey := testHostKeyLine(t)
		store := newMemPingCacheStore()
		seedPingNATCache(t, store, stunPrimary, stunSecondary, true)

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{hairpinCand, otherCand},
		}
		p := newTestPingerWithCache(t, tr, store, stunPrimary, stunSecondary)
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
		seedPingNATCache(t, store, stunPrimary, stunSecondary, true)

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{hairpinCand},
		}
		p := newTestPingerWithCache(t, tr, store, stunPrimary, stunSecondary)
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
		seedPingNATCache(t, store, stunPrimary, stunSecondary, false)

		tr := &blockingPunchTransport{
			hostKey:    hostKey,
			punchCands: []link.Candidate{hairpinCand},
		}
		p := newTestPingerWithCache(t, tr, store, stunPrimary, stunSecondary)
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
}
