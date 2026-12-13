package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/geneve"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

func TestRaceSkipsUnreachableIPv6Candidates(t *testing.T) {
	t.Parallel()

	cands := []proto.Candidate{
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

			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			_, _ = r.raceMode(ctx, peer{cands: cands}, false, false, false)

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

	cands := []proto.Candidate{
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
		r.transport = &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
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
		sshPub, err := ssh.NewPublicKey(key.Public())
		if err != nil {
			t.Fatal(err)
		}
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

		off := proto.RelayOffer{
			Name:          "r1",
			VNI:           42,
			Token:         "pr-tok",
			TargetHostKey: string(ssh.MarshalAuthorizedKey(sshPub)),
			PunchToken:    "punch-tok",
			Candidates:    cands,
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		run := r.newRace()
		cnt := newCounter()
		ch := make(chan *winner, 4)
		r.launchPeerRelay(ctx, off, ch, cnt, run)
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

// TestCanRouteCandidateSkipsULAWithoutLocalULA verifies that when the local
// host has global unicast IPv6 (e.g. cellular/WiFi) but no local ULA (fc00::/7),
// remote ULA candidates are skipped while global IPv6 and IPv4 candidates are
// still routed.
func TestCanRouteCandidateSkipsULAWithoutLocalULA(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })

	// Local host has IPv4 + global IPv6, but NO ULA.
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("192.168.1.20/24"),
				netip.MustParsePrefix("2001:db8::20/64"),
			},
		},
	})

	var u udpTransport
	if !u.canRouteCandidate(proto.Candidate{Type: "host", Host: "2001:db8::99", Port: 4433}) {
		t.Error("expected global IPv6 candidate to be routable")
	}
	if u.canRouteCandidate(proto.Candidate{Type: "host", Host: "fd00:db8::1", Port: 4433}) {
		t.Error("expected remote ULA candidate to be skipped when local host has no ULA")
	}
	if u.canRouteCandidate(proto.Candidate{Type: "host", Host: "fc00::1", Port: 4433}) {
		t.Error("expected remote fc00::/7 ULA candidate to be skipped when local host has no ULA")
	}

	// Once the local host gains a ULA address covering the candidate's subnet,
	// that remote ULA candidate becomes routable.
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("192.168.1.20/24"),
				netip.MustParsePrefix("2001:db8::20/64"),
				netip.MustParsePrefix("fd00:db8::20/64"),
			},
		},
	})
	if !u.canRouteCandidate(proto.Candidate{Type: "host", Host: "fd00:db8::1", Port: 4433}) {
		t.Error("expected remote ULA candidate to be routable when local host has a ULA")
	}
}

// TestCanRouteCandidateULAUsesSameSubnet verifies that a ULA candidate is only
// admitted when it falls within a subnet the local host is actually on, and a
// ULA candidate on a foreign subnet is filtered even when the host has another ULA.
func TestCanRouteCandidateULAUsesSameSubnet(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })

	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("192.168.1.20/24"),
				netip.MustParsePrefix("fd00:1::20/64"),
			},
		},
	})

	var u udpTransport
	if u.canRouteCandidate(proto.Candidate{Type: "host", Host: "fd00:2::1", Port: 4433}) {
		t.Error("expected ULA candidate on foreign subnet fd00:2::1 to be filtered")
	}
	if !u.canRouteCandidate(proto.Candidate{Type: "host", Host: "fd00:1::99", Port: 4433}) {
		t.Error("expected ULA candidate on local subnet fd00:1::99 to be admitted")
	}
}

// TestCanRouteCandidatePublicIPv6RequiresDefaultRoute verifies that a public
// unicast IPv6 candidate is filtered when the default interface carries only
// IPv4 and only a non-default interface has public IPv6, and is admitted once
// the default interface carries public IPv6.
func TestCanRouteCandidatePublicIPv6RequiresDefaultRoute(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })

	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("192.168.1.20/24"),
			},
		},
		{
			Name:      "en1",
			IsDefault: false,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("2001:db8::20/64"),
			},
		},
	})

	var u udpTransport
	cand := proto.Candidate{Type: "host", Host: "2001:db8::99", Port: 4433}
	if u.canRouteCandidate(cand) {
		t.Error("expected public IPv6 candidate to be filtered when default interface is IPv4-only")
	}

	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "en0",
			IsDefault: true,
			IsUp:      true,
			Addrs: []netip.Prefix{
				netip.MustParsePrefix("192.168.1.20/24"),
				netip.MustParsePrefix("2001:db8::20/64"),
			},
		},
	})
	if !u.canRouteCandidate(cand) {
		t.Error("expected public IPv6 candidate to be admitted when default interface carries public IPv6")
	}
}
