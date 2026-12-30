package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/cand"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/netiface"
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

	callerSrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 50000}
	cands := []link.Candidate{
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
		got := u.preparePeerRelayCandidates(context.Background(), []link.Candidate{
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

func TestSynthesizeNAT64Candidates(t *testing.T) {
	pfx, ok := netiface.NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}

	input := []link.Candidate{
		{Type: "host", Host: "127.0.0.1", Port: 41234},          // loopback: skip
		{Type: "host", Host: "169.254.1.5", Port: 41234},        // link-local: skip
		{Type: "host", Host: "192.168.1.20", Port: 41234},       // RFC1918: skip
		{Type: "host", Host: "100.64.12.34", Port: 41234},       // CGNAT: skip
		{Type: "host", Host: "198.51.100.9", Port: 41234},       // public v4 host: synthesize
		{Type: "srflx", Host: "203.0.113.5", Port: 51234},       // public v4 srflx: synthesize
		{Type: "srflx", Host: "64:ff9b::c000:20a", Port: 55555}, // already synthesized v6
		{Type: "srflx", Host: "192.0.2.10", Port: 55555},        // maps to existing v6: no dup
		{Type: "srflx", Host: "2001:db8::1", Port: 41234},       // native v6: unchanged
	}

	t.Run("ipv6-only with NAT64", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		got := cand.SynthesizeNAT64(context.Background(), input)
		if len(got) != len(input)+2 {
			t.Fatalf("len(got) = %d, want %d: %+v", len(got), len(input)+2, got)
		}
		s1 := got[len(input)]
		if s1.Type != "host" || s1.Host != "64:ff9b::c633:6409" || s1.Port != 41234 {
			t.Errorf("synth[0] = %+v, want host 64:ff9b::c633:6409:41234", s1)
		}
		s2 := got[len(input)+1]
		if s2.Type != "srflx" || s2.Host != "64:ff9b::cb00:7105" || s2.Port != 51234 {
			t.Errorf("synth[1] = %+v, want srflx 64:ff9b::cb00:7105:51234", s2)
		}

		// Verify wanDirectCandidates picks up both synthesized NAT64 candidates.
		wd := wanDirectCandidates(got)
		seen := map[string]bool{}
		for _, c := range wd {
			seen[c.Host] = true
		}
		if !seen["64:ff9b::c633:6409"] || !seen["64:ff9b::cb00:7105"] {
			t.Fatalf("wanDirectCandidates missing synthesized NAT64 candidates: %+v", wd)
		}
	})

	t.Run("dual-stack no-op", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(netiface.NAT64Prefix{})
		defer restore()

		got := cand.SynthesizeNAT64(context.Background(), input)
		if len(got) != len(input) {
			t.Fatalf("dual-stack len(got) = %d, want %d (no-op)", len(got), len(input))
		}
	})
}

func TestRaceSkipsUnreachableIPv6Candidates(t *testing.T) {
	t.Parallel()

	cands := []link.Candidate{
		{Type: "host", Host: "10.255.254.1", Port: 4433},
		{Type: "host", Host: "::1", Port: 4433},
		{Type: "host", Host: "fd00:db8::1", Port: 4433},
		{Type: "host", Host: "fe80::1", Port: 4433},
		{Type: "host", Host: "2001:db8::1", Port: 4433},
		{Type: "srflx", Host: "2001:db8::2", Port: 4433},
		{Type: "host", Host: "198.51.100.1", Port: 4433},
	}

	cases := []struct {
		name        string
		hasPublicV6 bool
		hasLocalV6  bool
		wantDialed  []string
		wantSkipped []string
	}{
		{
			name:        "no-ipv6-skips-global-and-ula-keeps-loopback-and-v4",
			hasPublicV6: false,
			hasLocalV6:  false,
			wantDialed:  []string{"10.255.254.1", "::1", "198.51.100.1"},
			wantSkipped: []string{"fd00:db8::1", "fe80::1", "2001:db8::1", "2001:db8::2"},
		},
		{
			name:        "ula-only-skips-global-keeps-ula-and-loopback",
			hasPublicV6: false,
			hasLocalV6:  true,
			wantDialed:  []string{"10.255.254.1", "::1", "fd00:db8::1", "fe80::1", "198.51.100.1"},
			wantSkipped: []string{"2001:db8::1", "2001:db8::2"},
		},
		{
			name:        "public-ipv6-allows-all",
			hasPublicV6: true,
			hasLocalV6:  true,
			wantDialed:  []string{"10.255.254.1", "::1", "fd00:db8::1", "fe80::1", "2001:db8::1", "2001:db8::2", "198.51.100.1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			pub := key.Public().(ed25519.PublicKey)
			r := newProbeRunner(t, 0)
			r.cfg.HeadStart = 20 * time.Millisecond
			r.cfg.WanWindow = 20 * time.Millisecond
			r.token = "tok-v6-filter"
			r.tlsx = pinTLSDirect(pub, r.token, 0)
			r.hasPublicV6 = func() bool { return tc.hasPublicV6 }
			r.hasLocalV6 = func() bool { return tc.hasLocalV6 }

			var (
				mu     sync.Mutex
				dialed = map[string]bool{}
			)
			r.dialFn = func(ctx context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
				ua := addr.(*net.UDPAddr)
				mu.Lock()
				dialed[ua.IP.String()] = true
				mu.Unlock()
				return nil, errors.New("probe done")
			}

			// Generous hang-safety timeout: runRace exits via cnt.done as soon
			// as all probes finish (~20ms), avoiding premature ctx expiry under
			// heavy CI load (e.g. slow Windows netiface.List calls).
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, _, err := r.runRace(ctx, peer{cands: cands}, raceOpts{allowRelay: false, allowPeerRelay: false, eagerPeerRelay: false}); errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("runRace timed out before all probes completed: %v", err)
			}

			mu.Lock()
			defer mu.Unlock()
			for _, h := range tc.wantDialed {
				if !dialed[h] {
					t.Errorf("expected %s to be dialed, got dialed=%v", h, dialed)
				}
			}
			for _, h := range tc.wantSkipped {
				if dialed[h] {
					t.Errorf("expected unreachable IPv6 %s to be skipped, got dialed=%v", h, dialed)
				}
			}
		})
	}
}

func TestRelayFirstAndPeerRelaySkipUnreachableIPv6(t *testing.T) {
	t.Parallel()

	cands := []link.Candidate{
		{Type: "host", Host: "10.255.254.2", Port: 4433},
		{Type: "host", Host: "::1", Port: 4433},
		{Type: "host", Host: "fd00:db8::2", Port: 4433},
		{Type: "host", Host: "2001:db8::3", Port: 4433},
		{Type: "srflx", Host: "2001:db8::4", Port: 4433},
		{Type: "host", Host: "198.51.100.2", Port: 4433},
	}

	t.Run("relayFirstRace", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		r := newProbeRunner(t, 0)
		r.transport = newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
		r.cfg.HeadStart = 20 * time.Millisecond
		r.cfg.WanWindow = 20 * time.Millisecond
		r.cfg.CarryoverTimeout = 150 * time.Millisecond
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) {}
		r.token = "tok-rf-v6"
		r.tlsx = pinTLSDirect(pub, r.token, 0)
		r.hasPublicV6 = func() bool { return false }
		r.hasLocalV6 = func() bool { return false }

		var (
			mu     sync.Mutex
			dialed = map[string]bool{}
		)
		r.dialFn = func(ctx context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
			ua := addr.(*net.UDPAddr)
			mu.Lock()
			dialed[ua.IP.String()] = true
			mu.Unlock()
			return nil, errors.New("probe done")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		_, _, _ = r.relayFirstRace(ctx, peer{cands: cands})

		mu.Lock()
		defer mu.Unlock()
		for _, h := range []string{"10.255.254.2", "::1", "198.51.100.2"} {
			if !dialed[h] {
				t.Errorf("relayFirstRace: expected %s to be dialed, got %v", h, dialed)
			}
		}
		for _, h := range []string{"fd00:db8::2", "2001:db8::3", "2001:db8::4"} {
			if dialed[h] {
				t.Errorf("relayFirstRace: expected unreachable IPv6 %s to be skipped, got %v", h, dialed)
			}
		}
	})

	t.Run("launchPeerRelay", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		r := newProbeRunner(t, 0)
		r.cfg.PeerRelayWindow = 50 * time.Millisecond
		r.hasPublicV6 = func() bool { return false }
		r.hasLocalV6 = func() bool { return false }

		var (
			mu     sync.Mutex
			dialed = map[string]bool{}
		)
		r.dialFn = func(ctx context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
			var ip string
			switch a := addr.(type) {
			case *net.UDPAddr:
				ip = a.IP.String()
			case geneve.Addr:
				ip = a.Relay.Addr().String()
			}
			mu.Lock()
			dialed[ip] = true
			mu.Unlock()
			return nil, errors.New("probe done")
		}

		off := link.RelayOffer{
			Name:          "r1",
			VNI:           42,
			Token:         "pr-tok",
			TargetHostKey: authKeyLine(t, key),
			PunchToken:    "punch-tok",
			Candidates:    cands,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		run := r.newRace()
		cnt := newCounter()
		ch := make(chan *winner, 4)
		r.launchPeerRelayOpts(ctx, off, ch, cnt, run, nil, nil)
		cnt.relayStarted()
		<-cnt.done

		mu.Lock()
		defer mu.Unlock()
		for _, h := range []string{"10.255.254.2", "::1", "198.51.100.2"} {
			if !dialed[h] {
				t.Errorf("launchPeerRelay: expected %s to be dialed, got %v", h, dialed)
			}
		}
		for _, h := range []string{"fd00:db8::2", "2001:db8::3", "2001:db8::4"} {
			if dialed[h] {
				t.Errorf("launchPeerRelay: expected unreachable IPv6 %s to be skipped, got %v", h, dialed)
			}
		}
	})
}

// TestCanRouteCandidateIPv6PlatformInterfaces verifies canRouteCandidate's
// platform-interface checks: ULA requires a local ULA on the same subnet, and
// public unicast IPv6 requires public IPv6 on the default interface.
func TestCanRouteCandidateIPv6PlatformInterfaces(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })

	cases := []struct {
		name   string
		ifaces []netiface.PlatformInterface
		checks []struct {
			host string
			want bool
		}
	}{
		{
			name: "global-v6-without-local-ULA",
			ifaces: []netiface.PlatformInterface{{
				Name: "en0", IsDefault: true, IsUp: true,
				Addrs: []netip.Prefix{
					netip.MustParsePrefix("192.168.1.20/24"),
					netip.MustParsePrefix("2001:db8::20/64"),
				},
			}},
			checks: []struct {
				host string
				want bool
			}{
				{"2001:db8::99", true},
				{"fd00:db8::1", false},
				{"fc00::1", false},
			},
		},
		{
			name: "local-ULA-admits-same-subnet-skips-foreign",
			ifaces: []netiface.PlatformInterface{{
				Name: "en0", IsDefault: true, IsUp: true,
				Addrs: []netip.Prefix{
					netip.MustParsePrefix("192.168.1.20/24"),
					netip.MustParsePrefix("2001:db8::20/64"),
					netip.MustParsePrefix("fd00:1::20/64"),
				},
			}},
			checks: []struct {
				host string
				want bool
			}{
				{"fd00:1::99", true},
				{"fd00:2::1", false},
			},
		},
		{
			name: "public-v6-only-on-non-default-interface-filtered",
			ifaces: []netiface.PlatformInterface{
				{
					Name: "en0", IsDefault: true, IsUp: true,
					Addrs: []netip.Prefix{netip.MustParsePrefix("192.168.1.20/24")},
				},
				{
					Name: "en1", IsDefault: false, IsUp: true,
					Addrs: []netip.Prefix{netip.MustParsePrefix("2001:db8::20/64")},
				},
			},
			checks: []struct {
				host string
				want bool
			}{
				{"2001:db8::99", false},
			},
		},
	}

	var u udpTransport
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			netiface.SetPlatformInterfaces(tc.ifaces)
			for _, chk := range tc.checks {
				got := u.canRouteCandidate(link.Candidate{Type: "host", Host: chk.host, Port: 4433})
				if got != chk.want {
					t.Errorf("canRouteCandidate(%s) = %v, want %v", chk.host, got, chk.want)
				}
			}
		})
	}
}

// runHappyEyeballs exercises Happy Eyeballs candidate scheduling across both
// launchWANDirect and directTrack with a custom dialFn.
func runHappyEyeballs(t *testing.T, mode, tok string, cands []link.Candidate, dialFn func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error)) (context.Context, context.CancelFunc) {
	t.Helper()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	r := newProbeRunner(t, 0)
	r.dialFn = dialFn
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	t.Cleanup(cancel)
	tlsx := pinTLSDirect(pub, tok, 0)
	run := r.newRace()
	ch := make(chan *winner, 2)
	if mode == "launchWANDirect" {
		r.launchWANDirect(ctx, cands, ch, tok, tlsx, newCounter(), run)
	} else {
		go r.directTrack(ctx, cands, tok, tlsx, run, ch, make(chan *winner, 1), nil)
	}
	return ctx, cancel
}

func TestHappyEyeballs_MixedFamilyStaggersIPv4(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"launchWANDirect", "directTrack"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			starts := map[string]time.Time{}
			v6Called, v4Called := make(chan struct{}), make(chan struct{})
			_, cancel := runHappyEyeballs(t, mode, "tok-he", []link.Candidate{
				{Type: "host", Host: "2001:db8::1", Port: 4433},
				{Type: "host", Host: "198.51.100.1", Port: 4433},
			}, func(ctx context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
				ua := addr.(*net.UDPAddr)
				mu.Lock()
				starts[ua.IP.String()] = time.Now()
				mu.Unlock()
				if ua.IP.To4() == nil {
					close(v6Called)
					<-ctx.Done()
					return nil, ctx.Err()
				}
				close(v4Called)
				return nil, errors.New("probe done")
			})
			for name, ch := range map[string]chan struct{}{"IPv6": v6Called, "IPv4": v4Called} {
				select {
				case <-ch:
				case <-time.After(500 * time.Millisecond):
					t.Fatalf("%s probe did not start", name)
				}
			}
			cancel()
			mu.Lock()
			diff := starts["198.51.100.1"].Sub(starts["2001:db8::1"])
			mu.Unlock()
			if diff < happyEyeballsDelay-15*time.Millisecond {
				t.Fatalf("IPv4 started too early after IPv6: diff=%v (want ~%v)", diff, happyEyeballsDelay)
			}
		})
	}
}

func TestHappyEyeballs_FastIPv6FailureCancelsStagger(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"launchWANDirect", "directTrack"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			starts := map[string]time.Time{}
			v4Called := make(chan struct{})
			_, cancel := runHappyEyeballs(t, mode, "tok-he-fast", []link.Candidate{
				{Type: "host", Host: "2001:db8::2", Port: 4433},
				{Type: "host", Host: "198.51.100.2", Port: 4433},
			}, func(_ context.Context, addr net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
				ua := addr.(*net.UDPAddr)
				mu.Lock()
				starts[ua.IP.String()] = time.Now()
				mu.Unlock()
				if ua.IP.To4() == nil {
					return nil, syscall.ENETUNREACH
				}
				close(v4Called)
				return nil, errors.New("probe done")
			})
			select {
			case <-v4Called:
			case <-time.After(500 * time.Millisecond):
				t.Fatal("IPv4 probe did not start after fast IPv6 failure")
			}
			cancel()
			mu.Lock()
			diff := starts["198.51.100.2"].Sub(starts["2001:db8::2"])
			mu.Unlock()
			if diff >= happyEyeballsDelay-10*time.Millisecond {
				t.Fatalf("IPv4 waited for stagger despite immediate IPv6 failure: diff=%v (stagger=%v)", diff, happyEyeballsDelay)
			}
		})
	}
}

func TestHappyEyeballs_IPv4OnlyZeroStagger(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"launchWANDirect", "directTrack"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			v4Called := make(chan time.Time, 1)
			start := time.Now()
			runHappyEyeballs(t, mode, "tok-he-v4", []link.Candidate{
				{Type: "host", Host: "198.51.100.3", Port: 4433},
			}, func(_ context.Context, _ net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
				v4Called <- time.Now()
				return nil, errors.New("probe done")
			})
			select {
			case t4 := <-v4Called:
				if elapsed := t4.Sub(start); elapsed >= happyEyeballsDelay-10*time.Millisecond {
					t.Fatalf("IPv4-only list was staggered: elapsed=%v", elapsed)
				}
			case <-time.After(500 * time.Millisecond):
				t.Fatal("IPv4 probe did not start")
			}
		})
	}
}
