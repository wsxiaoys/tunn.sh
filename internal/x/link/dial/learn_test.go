package dial

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/stun"
)

func TestAllowBlindWAN(t *testing.T) {
	t.Parallel()
	cases := []struct {
		class string
		want  bool
	}{
		{stun.NATSymmetric, true},
		{stun.NATStunTimeout, true},
		{stun.NATCone, false},
		{stun.NATSplitExit, false},
		{stun.NATUDPBlocked, false},
		{stun.NATDisabled, false},
		{stun.NATUnknown, false},
		{"", false},
	}
	for _, tc := range cases {
		if got := AllowBlindWAN(tc.class); got != tc.want {
			t.Errorf("AllowBlindWAN(%q) = %v, want %v", tc.class, got, tc.want)
		}
	}
}

// TestWanDirectUsable pins the session-race WAN gate (learnPeer's p.wan,
// computed by wanDirectUsable): a caller with its own srflx, or a blind caller
// (NATSymmetric / NATStunTimeout), may attempt direct-wan when the node
// advertises an IPv4 srflx candidate; explicit NATUDPBlocked, NATDisabled, and
// NATUnknown without srflx stay skipped, as do host-only or empty node
// candidate sets.
func TestWanDirectUsable(t *testing.T) {
	t.Parallel()
	srflx := link.Candidate{Type: "srflx", Host: "198.51.100.7", Port: 40000}
	host := link.Candidate{Type: "host", Host: "10.0.0.9", Port: 40000}
	mySrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 5000}

	cases := []struct {
		name        string
		nodeCands   []link.Candidate
		srflx       *link.Candidate
		callerClass string
		want        bool
	}{
		{"cone caller with srflx, cone node", []link.Candidate{host, srflx}, mySrflx, stun.NATCone, true},
		{"symmetric caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATSymmetric, true},
		{"stun-timeout caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATStunTimeout, true},
		{"udp-blocked caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATUDPBlocked, false},
		{"disabled caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATDisabled, false},
		{"unknown caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATUnknown, false},
		{"cone caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATCone, false},
		{"symmetric caller, host-only node (node symmetric)", []link.Candidate{host}, nil, stun.NATSymmetric, false},
		{"stun-timeout caller, host-only node", []link.Candidate{host}, nil, stun.NATStunTimeout, false},
		{"cone caller, host-only node", []link.Candidate{host}, mySrflx, stun.NATCone, false},
		{"no node candidates (old node)", nil, mySrflx, stun.NATCone, false},
		{"no node candidates, symmetric caller", nil, nil, stun.NATSymmetric, false},
		{"no node candidates, stun-timeout caller", nil, nil, stun.NATStunTimeout, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := wanDirectUsable(tc.nodeCands, tc.srflx, tc.callerClass); got != tc.want {
				t.Fatalf("wanDirectUsable(%v, %v, class=%q) = %v, want %v",
					tc.nodeCands, tc.srflx, tc.callerClass, got, tc.want)
			}
		})
	}
}

// TestGatherStunClass verifies gatherStunClass preserves caller NAT class
// across stun-timeout (silent STUN), stun-disabled, cached natCacheBlocked
// (udp-blocked), resolve failure, and canceled context.
func TestGatherStunClass(t *testing.T) {
	t.Parallel()

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		r := newCacheRunner(t, newMemCacheStore(), "off", "off")
		s4, s6, class := r.gatherStunClass(context.Background())
		if s4 != nil || s6 != nil || class != stun.NATDisabled {
			t.Fatalf("gatherStunClass = (%v, %v, %q), want (nil, nil, %q)", s4, s6, class, stun.NATDisabled)
		}
		if AllowBlindWAN(class) {
			t.Fatalf("AllowBlindWAN(%q) = true, want false", class)
		}
	})

	t.Run("cached_udp_blocked", func(t *testing.T) {
		t.Parallel()
		store := newMemCacheStore()
		silent := startSilentStun(t, 0)
		addr := silent.addr.String()
		r := newCacheRunner(t, store, addr, addr)
		r.cfg.NetMonitor = staticNetMonitor{fp: "test-fp-blocked"}
		key := natCacheKeyForLegs("test-fp-blocked", addr, []string{addr})
		(&natCache{store: store}).put(key, natCacheBlocked)

		s4, _, class := r.gatherStunClass(context.Background())
		if s4 != nil || class != stun.NATUDPBlocked {
			t.Fatalf("gatherStunClass = (%v, _, %q), want (nil, _, %q)", s4, class, stun.NATUDPBlocked)
		}
		if AllowBlindWAN(class) {
			t.Fatalf("AllowBlindWAN(%q) = true, want false", class)
		}
		if got := silent.reqs.Load(); got != 0 {
			t.Fatalf("silent STUN received %d requests on natCacheBlocked hit, want 0", got)
		}
	})

	t.Run("silent_stun_timeout", func(t *testing.T) {
		t.Parallel()
		store := newMemCacheStore()
		silent := startSilentStun(t, 0)
		addr := silent.addr.String()
		r := newCacheRunner(t, store, addr, addr)
		r.cfg.NetMonitor = staticNetMonitor{fp: "test-fp-timeout"}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s4, _, class := r.gatherStunClass(ctx)
		if s4 != nil || class != stun.NATStunTimeout {
			t.Fatalf("gatherStunClass = (%v, _, %q), want (nil, _, %q)", s4, class, stun.NATStunTimeout)
		}
		if !AllowBlindWAN(class) {
			t.Fatalf("AllowBlindWAN(%q) = false, want true", class)
		}
		key := natCacheKeyForLegs("test-fp-timeout", addr, []string{addr})
		if e, ok := (&natCache{store: store}).get(key, time.Now()); ok {
			t.Fatalf("natCache unexpectedly cached %+v on NATStunTimeout", e)
		}
	})

	t.Run("resolve_error_and_canceled_ctx", func(t *testing.T) {
		t.Parallel()
		r := newCacheRunner(t, newMemCacheStore(), "127.0.0.1:99999", "off")
		s4, s6, class := r.gatherStunClass(context.Background())
		if s4 != nil || s6 != nil || class != stun.NATUnknown {
			t.Fatalf("resolve err gatherStunClass = (%v, %v, %q), want (nil, nil, %q)", s4, s6, class, stun.NATUnknown)
		}

		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		silent := startSilentStun(t, 0)
		r2 := newCacheRunner(t, newMemCacheStore(), silent.addr.String(), "off")
		s4, s6, class = r2.gatherStunClass(cctx)
		if s4 != nil || s6 != nil || class != stun.NATUnknown {
			t.Fatalf("canceled ctx gatherStunClass = (%v, %v, %q), want (nil, nil, %q)", s4, s6, class, stun.NATUnknown)
		}
	})
}

// TestLookupColdEarlyPeerBlindWAN verifies lookupColdEarlyPeer admits cached
// IPv4 srflx candidates (and sets peer.wan=true) when AllowBlindWAN permits
// blind WAN probing (NATStunTimeout / NATSymmetric), while excluding them for
// NATUDPBlocked, NATDisabled, and NATUnknown without a caller srflx.
func TestLookupColdEarlyPeerBlindWAN(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	sshPub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	store := newMemCacheStore()
	cache := &peerCache{store: store}
	nodeSrflx := link.Candidate{Type: "srflx", Host: "198.51.100.42", Port: 20433}
	nodeHost := link.Candidate{Type: "host", Host: "10.0.0.2", Port: 20433}
	cache.put("relay\x00target", peerCacheEntry{
		Candidates: []link.Candidate{nodeHost, nodeSrflx},
		HostKey:    hostKeyLine,
	})

	r := &runner{}
	cases := []struct {
		class    string
		wantWAN  bool
		wantCand bool
	}{
		{stun.NATStunTimeout, true, true},
		{stun.NATSymmetric, true, true},
		{stun.NATUDPBlocked, false, false},
		{stun.NATDisabled, false, false},
		{stun.NATUnknown, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.class, func(t *testing.T) {
			t.Parallel()
			p, hit := r.lookupColdEarlyPeer(context.Background(), cache, "relay\x00target", nil, tc.class)
			if !hit {
				t.Fatalf("lookupColdEarlyPeer(%q) hit = false, want true", tc.class)
			}
			if p.wan != tc.wantWAN {
				t.Fatalf("lookupColdEarlyPeer(%q) peer.wan = %v, want %v", tc.class, p.wan, tc.wantWAN)
			}
			var sawSrflx bool
			for _, c := range p.cands {
				if c == nodeSrflx {
					sawSrflx = true
				}
			}
			if sawSrflx != tc.wantCand {
				t.Fatalf("lookupColdEarlyPeer(%q) cands=%+v sawSrflx=%v, want %v", tc.class, p.cands, sawSrflx, tc.wantCand)
			}
		})
	}
}

// TestRunPipesRelayWhenUDPInitFails verifies that when local UDP socket
// initialization fails, runner.run still pipes the winning relay connection
// instead of discarding it and returning nil immediately.
func TestRunPipesRelayWhenUDPInitFails(t *testing.T) {
	t.Parallel()
	tr := newFakeRelayTransport("", true)
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := runDialSplice(ctx, Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		RelayTransport: tr,
		newSocket: func() (net.PacketConn, error) {
			return nil, errors.New("udp unavailable")
		},
	}, strings.NewReader("hello-over-relay\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") || !strings.Contains(out.String(), "hello-over-relay\n") {
		t.Fatalf("stdout = %q, want relay banner and echoed payload", out.String())
	}
	if tr.relayDialed.Load() == 0 {
		t.Fatal("expected relay transport to be dialed when UDP init fails")
	}
}
