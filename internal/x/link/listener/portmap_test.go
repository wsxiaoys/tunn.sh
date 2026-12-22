package listener

import (
	"context"
	"net/netip"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/portmap"
	"tunn.sh/internal/x/stun"
)

type fakePortMapper struct {
	mu          sync.Mutex
	cfg         portmap.Config
	started     bool
	startCtx    context.Context
	refreshN    int
	netChangedN int
	closed      bool
	closedCh    chan struct{}
}

func newFakePortMapper(cfg portmap.Config) *fakePortMapper {
	return &fakePortMapper{
		cfg:      cfg,
		closedCh: make(chan struct{}),
	}
}

func (f *fakePortMapper) Start(ctx context.Context) {
	f.mu.Lock()
	f.started = true
	f.startCtx = ctx
	f.mu.Unlock()
}

func (f *fakePortMapper) Refresh() {
	f.mu.Lock()
	f.refreshN++
	f.mu.Unlock()
}

func (f *fakePortMapper) NetworkChanged() {
	f.mu.Lock()
	f.netChangedN++
	f.mu.Unlock()
}

func (f *fakePortMapper) Close() error {
	f.mu.Lock()
	already := f.closed
	f.closed = true
	f.mu.Unlock()
	if !already {
		close(f.closedCh)
	}
	return nil
}

func (f *fakePortMapper) emit(m portmap.Mapping) {
	if f.cfg.OnChange != nil {
		f.cfg.OnChange(m)
	}
}

func srflxCandidates(cands []link.Candidate) []link.Candidate {
	var out []link.Candidate
	for _, c := range cands {
		if c.Type == "srflx" {
			out = append(out, c)
		}
	}
	return out
}

func TestPortMapPublishesCandidateAndDeduplicatesSTUN(t *testing.T) {
	t.Parallel()

	var (
		mu      sync.Mutex
		fake    *fakePortMapper
		updates atomic.Int32
	)
	l, err := New(Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "127.0.0.1:1"},
		DisableMDNS: true,
		OnUpdate:    func() { updates.Add(1) },
		newPortMapper: func(cfg portmap.Config) portMapper {
			mu.Lock()
			defer mu.Unlock()
			fake = newFakePortMapper(cfg)
			return fake
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer l.Close()

	mu.Lock()
	fm := fake
	mu.Unlock()
	if fm == nil {
		t.Fatal("portMapper factory was not called")
	}
	if fm.cfg.Port != uint16(l.Port()) {
		t.Fatalf("portmap Port = %d, want listener port %d", fm.cfg.Port, l.Port())
	}

	// Emit a public portmap mapping -> published as srflx and triggers OnUpdate.
	pub1 := netip.MustParseAddrPort("198.51.100.10:42000")
	fm.emit(portmap.Mapping{
		External: pub1,
		Internal: uint16(l.Port()),
		Lifetime: 20 * time.Minute,
		Protocol: portmap.ProtocolPCP,
	})
	if updates.Load() != 1 {
		t.Fatalf("updates = %d, want 1", updates.Load())
	}
	srflx := srflxCandidates(l.Candidates())
	if len(srflx) != 1 || srflx[0].Host != "198.51.100.10" || srflx[0].Port != 42000 {
		t.Fatalf("srflx = %+v, want [198.51.100.10:42000]", srflx)
	}

	// Same IP:port learned via STUN must be deduplicated (emitted only once).
	l.setSrflx(&link.Candidate{Type: "srflx", Host: "198.51.100.10", Port: 42000})
	srflx = srflxCandidates(l.Candidates())
	if len(srflx) != 1 {
		t.Fatalf("deduped srflx = %+v, want length 1", srflx)
	}

	// Different external port on portmap vs STUN emits both.
	l.setSrflx(&link.Candidate{Type: "srflx", Host: "198.51.100.10", Port: 43000})
	srflx = srflxCandidates(l.Candidates())
	if len(srflx) != 2 {
		t.Fatalf("distinct srflx = %+v, want length 2", srflx)
	}
}

func TestPortMapSymmetricNATStillPublishesSrflxAndElevatesNATClass(t *testing.T) {
	t.Parallel()

	var (
		fake    *fakePortMapper
		updates atomic.Int32
	)
	l, err := New(Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "127.0.0.1:1"},
		DisableMDNS: true,
		OnUpdate:    func() { updates.Add(1) },
		newPortMapper: func(cfg portmap.Config) portMapper {
			fake = newFakePortMapper(cfg)
			return fake
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	defer l.Close()

	// Simulate STUN detecting symmetric NAT and clearing stun.srflx.
	l.setNAT(stun.NATSymmetric)
	l.setSrflx(nil)
	if got := l.NATClass(); got != stun.NATSymmetric {
		t.Fatalf("NATClass before portmap = %q, want %q", got, stun.NATSymmetric)
	}
	if len(srflxCandidates(l.Candidates())) != 0 {
		t.Fatalf("expected no srflx before portmap")
	}

	// Active public portmap publishes srflx, triggers OnUpdate, and elevates
	// NATClass to stun.NATCone.
	fake.emit(portmap.Mapping{
		External: netip.MustParseAddrPort("203.0.113.55:51000"),
		Internal: uint16(l.Port()),
		Lifetime: 20 * time.Minute,
		Protocol: portmap.ProtocolUPnP,
	})
	if updates.Load() != 1 {
		t.Fatalf("updates = %d, want 1", updates.Load())
	}
	if got := l.NATClass(); got != stun.NATCone {
		t.Fatalf("NATClass with active portmap = %q, want %q", got, stun.NATCone)
	}
	srflx := srflxCandidates(l.Candidates())
	if len(srflx) != 1 || srflx[0].Host != "203.0.113.55" || srflx[0].Port != 51000 {
		t.Fatalf("srflx = %+v, want [203.0.113.55:51000]", srflx)
	}

	// Clearing the portmap drops the srflx, reverts NATClass to symmetric, and
	// fires OnUpdate again.
	fake.emit(portmap.Mapping{})
	if updates.Load() != 2 {
		t.Fatalf("updates after clear = %d, want 2", updates.Load())
	}
	if got := l.NATClass(); got != stun.NATSymmetric {
		t.Fatalf("NATClass after portmap clear = %q, want %q", got, stun.NATSymmetric)
	}
	if len(srflxCandidates(l.Candidates())) != 0 {
		t.Fatalf("expected no srflx after portmap clear")
	}
}

func TestPortMapDisabledByConfigStunOffOrAdvertise(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		cfg  Config
	}{
		{
			name: "DisablePortMap",
			cfg: Config{
				Stun:           StunConfig{Primary: "127.0.0.1:1"},
				DisablePortMap: true,
				DisableMDNS:    true,
			},
		},
		{
			name: "StunPrimaryOff",
			cfg: Config{
				StunPrimary: "off",
				DisableMDNS: true,
			},
		},
		{
			name: "AdvertiseSet",
			cfg: Config{
				Stun:        StunConfig{Primary: "127.0.0.1:1"},
				Advertise:   "srflx:198.51.100.1:4444",
				DisableMDNS: true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var called atomic.Int32
			cfg := tc.cfg
			cfg.HostKey = hostKey(t)
			cfg.newPortMapper = func(pcfg portmap.Config) portMapper {
				called.Add(1)
				return newFakePortMapper(pcfg)
			}
			l, err := New(cfg)
			if err != nil {
				t.Fatalf("New: %v", err)
			}
			defer l.Close()
			if called.Load() != 0 {
				t.Fatalf("portMapper factory called %d times, want 0", called.Load())
			}
		})
	}
}

func TestPortMapNetworkChangeAndCloseCleanup(t *testing.T) {
	t.Parallel()

	var fake *fakePortMapper
	l, err := New(Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "127.0.0.1:1"},
		DisableMDNS: true,
		newPortMapper: func(cfg portmap.Config) portMapper {
			fake = newFakePortMapper(cfg)
			return fake
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	fake.emit(portmap.Mapping{
		External: netip.MustParseAddrPort("198.51.100.20:52000"),
		Internal: uint16(l.Port()),
		Lifetime: 10 * time.Minute,
		Protocol: portmap.ProtocolNATPMP,
	})
	if len(srflxCandidates(l.Candidates())) != 1 {
		t.Fatal("expected srflx before networkChanged")
	}

	// networkChanged immediately clears the stale portmap candidate and signals
	// the mapper.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.networkChanged(ctx)
	if len(srflxCandidates(l.Candidates())) != 0 {
		t.Fatal("expected stale portmap srflx cleared on networkChanged")
	}
	fake.mu.Lock()
	nc := fake.netChangedN
	fake.mu.Unlock()
	if nc != 1 {
		t.Fatalf("mapper.NetworkChanged count = %d, want 1", nc)
	}

	// Close stops the portmap context and calls mapper.Close().
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-fake.closedCh:
	case <-time.After(time.Second):
		t.Fatal("expected mapper.Close to be called on Listener.Close")
	}
	if fake.startCtx.Err() == nil {
		t.Fatal("expected portmap start context to be cancelled on Close")
	}
}

func TestPortMapRealClientCloseNoGoroutineLeak(t *testing.T) {
	// Not parallel so goroutine count is stable.
	before := runtime.NumGoroutine()

	l, err := New(Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "127.0.0.1:1"},
		DisableMDNS: true,
		newPortMapper: func(cfg portmap.Config) portMapper {
			cfg.ProbeTimeout = 100 * time.Millisecond
			cfg.LookupGateway = func() (netip.Addr, netip.Addr, bool) {
				return netip.Addr{}, netip.Addr{}, false
			}
			return portmap.New(cfg)
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	eventually(t, 2*time.Second, "goroutines to settle after Close", func() bool {
		return runtime.NumGoroutine() <= before+2
	})
}

func TestBuildCandidatesWithPortMapDedupesHostAndSrflx4(t *testing.T) {
	t.Parallel()
	addrs := []netiface.Addr{
		{IP: netip.MustParseAddr("192.168.1.10")},
		{IP: netip.MustParseAddr("198.51.100.1")},
	}
	s4 := &link.Candidate{Type: "srflx", Host: "198.51.100.2", Port: 50000}
	pmSame := &link.Candidate{Type: "srflx", Host: "198.51.100.2", Port: 50000}
	got := buildCandidatesWithPortMap(addrs, 50000, s4, nil, pmSame)
	if len(srflxCandidates(got)) != 1 {
		t.Fatalf("expected 1 srflx when pm matches srflx4, got %+v", got)
	}

	pmMatchesHost := &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 50000}
	got2 := buildCandidatesWithPortMap(addrs, 50000, nil, nil, pmMatchesHost)
	for _, c := range got2 {
		if c.Type == "host" && c.Host == "198.51.100.1" {
			t.Fatalf("host candidate duplicating pmSrflx should be suppressed: %+v", got2)
		}
	}
	if len(srflxCandidates(got2)) != 1 {
		t.Fatalf("expected 1 srflx for pmMatchesHost, got %+v", got2)
	}
}

func TestPortMapStateSetCandidateAfterClose(t *testing.T) {
	t.Parallel()

	var (
		fake    *fakePortMapper
		updates atomic.Int32
	)
	l, err := New(Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "127.0.0.1:1"},
		DisableMDNS: true,
		OnUpdate:    func() { updates.Add(1) },
		newPortMapper: func(cfg portmap.Config) portMapper {
			fake = newFakePortMapper(cfg)
			return fake
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := l.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Direct setCandidate after close must return false and keep cand nil.
	c := &link.Candidate{Type: "srflx", Host: "198.51.100.30", Port: 53000}
	if l.pm.setCandidate(c) {
		t.Fatal("setCandidate after close = true, want false")
	}
	if got := l.pm.candidate(); got != nil {
		t.Fatalf("candidate after close = %+v, want nil", got)
	}

	// Late OnChange callback after Close must not populate cand or fire OnUpdate.
	fake.emit(portmap.Mapping{
		External: netip.MustParseAddrPort("198.51.100.30:53000"),
		Internal: uint16(l.Port()),
		Lifetime: 10 * time.Minute,
		Protocol: portmap.ProtocolPCP,
	})
	if got := l.pm.candidate(); got != nil {
		t.Fatalf("candidate after late emit = %+v, want nil", got)
	}
	if updates.Load() != 0 {
		t.Fatalf("OnUpdate called %d times after Close, want 0", updates.Load())
	}
}
