package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/geneve"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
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
				got := u.canRouteCandidate(proto.Candidate{Type: "host", Host: chk.host, Port: 4433})
				if got != chk.want {
					t.Errorf("canRouteCandidate(%s) = %v, want %v", chk.host, got, chk.want)
				}
			}
		})
	}
}

type recordingPacketConn struct {
	net.PacketConn
	mu     sync.Mutex
	dialed map[string]bool
	onIP   func(ip string)
}

func (c *recordingPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if ua, ok := addr.(*net.UDPAddr); ok {
		ip := ua.IP.String()
		c.mu.Lock()
		c.dialed[ip] = true
		c.mu.Unlock()
		if c.onIP != nil {
			c.onIP(ip)
		}
		if !ua.IP.IsLoopback() {
			return len(p), nil
		}
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *recordingPacketConn) seen() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]bool, len(c.dialed))
	for k, v := range c.dialed {
		out[k] = v
	}
	return out
}

func newRecordingTestPinger(t *testing.T, tr RelayTransport, hasPublicV6, hasLocalV6 bool, onIP func(string)) (*pinger, *recordingPacketConn) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	rec := &recordingPacketConn{
		PacketConn: pc,
		dialed:     map[string]bool{},
		onIP:       onIP,
	}
	p := &pinger{
		cfg:          PingConfig{Target: "gpu", Count: 1, CacheDir: t.TempDir(), Log: io.Discard},
		transport:    tr,
		udpTransport: udpTransport{hasPublicV6: func() bool { return hasPublicV6 }, hasLocalV6: func() bool { return hasLocalV6 }},
	}
	if f, ok := tr.(*fakePingTransport); ok && f.hostKey == "" {
		f.hostKey = testHostKeyLine(t)
	}
	if dt, ok := tr.(DiagTransport); ok {
		p.diagTrans = dt
	}
	b := wireUDP(context.Background(), rec, nil)
	p.installLocked(b)
	go p.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &p.waiter)
	t.Cleanup(func() {
		p.shutdownUDP()
	})
	return p, rec
}

func TestPingRoutesSkipUnreachableIPv6(t *testing.T) {
	t.Parallel()

	// Fast-skip / fail-fast cases where no UDP packet should be sent at all.
	noDialCases := []struct {
		name          string
		tr            func(t *testing.T) *fakePingTransport
		run           func(p *pinger, tr *fakePingTransport) routeAttempt
		wantStatus    string
		wantDetail    string
		wantZeroPunch bool
	}{
		{
			name: "routeLAN_only_ULA_skipped",
			tr:   func(*testing.T) *fakePingTransport { return &fakePingTransport{} },
			run: func(p *pinger, tr *fakePingTransport) routeAttempt {
				return p.routeLAN(context.Background(), proto.ResolveInfo{
					HostKey:    tr.hostKey,
					Candidates: []proto.Candidate{{Type: "host", Host: "fd00:db8::1", Port: 4433}},
				})
			},
			wantStatus:    StatusSkipped,
			wantDetail:    "no host candidates",
			wantZeroPunch: true,
		},
		{
			name: "routeLAN_classic_fallback_only_ULA_skipped",
			tr: func(*testing.T) *fakePingTransport {
				return &fakePingTransport{punchCands: []proto.Candidate{{Type: "host", Host: "fd00:db8::1", Port: 4433}}}
			},
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routeLAN(context.Background(), proto.ResolveInfo{})
			},
			wantStatus: StatusSkipped,
			wantDetail: "no host candidates",
		},
		{
			name: "routeWAN_no_caller_srflx_skips_unroutable_global_v6",
			tr: func(*testing.T) *fakePingTransport {
				return &fakePingTransport{punchCands: []proto.Candidate{
					{Type: "srflx", Host: "198.51.100.1", Port: 4433},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
					{Type: "srflx", Host: "2001:db8::2", Port: 4433},
				}}
			},
			run: func(p *pinger, tr *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, stun.NATUnknown, proto.ResolveInfo{
					NAT: stun.NATCone, HostKey: tr.hostKey, Candidates: tr.punchCands,
				})
			},
			wantStatus:    StatusSkipped,
			wantDetail:    "no caller srflx",
			wantZeroPunch: true,
		},
		{
			name: "routeWAN_symmetric_node_skips_unroutable_global_v6",
			tr: func(*testing.T) *fakePingTransport {
				return &fakePingTransport{punchCands: []proto.Candidate{
					{Type: "srflx", Host: "198.51.100.1", Port: 4433},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
				}}
			},
			run: func(p *pinger, tr *fakePingTransport) routeAttempt {
				return p.routeWAN(context.Background(), nil, stun.NATUnknown, proto.ResolveInfo{
					NAT: stun.NATSymmetric, HostKey: tr.hostKey, Candidates: tr.punchCands,
				})
			},
			wantStatus: StatusSkipped,
			wantDetail: "node symmetric NAT",
		},
		{
			name: "routePeer_only_unroutable_v6_fails_fast",
			tr: func(t *testing.T) *fakePingTransport {
				return &fakePingTransport{relays: proto.RelayResp{
					OK: true,
					Relays: []proto.RelayOffer{{
						Name: "r-v6-only", VNI: 78, Token: "bind-tok",
						TargetHostKey: testHostKeyLine(t), PunchToken: "punch-tok",
						Candidates: []proto.Candidate{
							{Type: "host", Host: "fd00:db8::1", Port: 4433},
							{Type: "host", Host: "2001:db8::1", Port: 4433},
						},
					}},
				}}
			},
			run: func(p *pinger, _ *fakePingTransport) routeAttempt {
				return p.routePeer(context.Background(), nil)
			},
			wantStatus: StatusFailed,
		},
	}

	for _, tc := range noDialCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := tc.tr(t)
			p, rec := newRecordingTestPinger(t, tr, false, false, nil)
			a := tc.run(p, tr)
			if a.live != nil {
				_ = a.live.close()
				t.Fatalf("%s connected unexpectedly", tc.name)
			}
			if a.res.Status != tc.wantStatus || (tc.wantDetail != "" && a.res.Detail != tc.wantDetail) {
				t.Fatalf("%s = %+v; want status=%s detail=%q", tc.name, a.res, tc.wantStatus, tc.wantDetail)
			}
			if tc.wantZeroPunch && tr.punchCalls.Load() != 0 {
				t.Fatalf("expected 0 punch calls, got %d", tr.punchCalls.Load())
			}
			if got := rec.seen(); len(got) != 0 {
				t.Fatalf("expected no dialed addresses, got %v", got)
			}
		})
	}

	// Mixed IPv4 + unroutable IPv6 cases that must connect on IPv4 only.
	ipv4OnlyCases := []struct {
		name      string
		setup     func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt)
		wantSkips []string
	}{
		{
			name: "routeLAN_mixed_ULA_and_IPv4_dials_only_IPv4",
			setup: func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt) {
				node, _ := diagNodeKey(t, "")
				cands := []proto.Candidate{
					{Type: "host", Host: "fd00:db8::1", Port: 4433},
					{Type: "host", Host: "127.0.0.1", Port: node.port},
				}
				return &fakePingTransport{hostKey: node.hostKeyLine, punchCands: cands}, func(p *pinger) routeAttempt {
					return p.routeLAN(context.Background(), proto.ResolveInfo{HostKey: node.hostKeyLine, Candidates: cands})
				}
			},
			wantSkips: []string{"fd00:db8::1"},
		},
		{
			name: "routeWAN_ipv4_punch_usable_dials_only_ipv4_srflx",
			setup: func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt) {
				node, _ := diagNodeKey(t, "")
				cands := []proto.Candidate{
					{Type: "srflx", Host: "127.0.0.1", Port: node.port},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
					{Type: "srflx", Host: "2001:db8::2", Port: 4433},
				}
				callerSrflx := &proto.Candidate{Type: "srflx", Host: "198.51.100.99", Port: 50000}
				return &fakePingTransport{hostKey: node.hostKeyLine, punchCands: cands}, func(p *pinger) routeAttempt {
					return p.routeWAN(context.Background(), callerSrflx, stun.NATCone, proto.ResolveInfo{
						NAT: stun.NATCone, HostKey: node.hostKeyLine, Candidates: cands,
					})
				}
			},
			wantSkips: []string{"2001:db8::1", "2001:db8::2"},
		},
		{
			name: "routePeer_skips_unroutable_v6_keeps_ipv4",
			setup: func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt) {
				key := testHostKey(t)
				sshPub, err := ssh.NewPublicKey(key.Public())
				if err != nil {
					t.Fatal(err)
				}
				hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
				relayPort := startFakeGeneveRelay(t, key, false, func(st *quic.Stream, _ *quic.Conn) {
					_ = diag.Serve(st)
				})
				off := proto.RelayOffer{
					Name: "r1", VNI: 77, Token: "bind-tok",
					TargetHostKey: hostKeyLine, PunchToken: "punch-tok",
					Candidates: []proto.Candidate{
						{Type: "host", Host: "fd00:db8::1", Port: 4433},
						{Type: "host", Host: "2001:db8::1", Port: 4433},
						{Type: "srflx", Host: "2001:db8::2", Port: 4433},
						{Type: "host", Host: "127.0.0.1", Port: relayPort},
					},
				}
				return &fakePingTransport{relays: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{off}}}, func(p *pinger) routeAttempt {
					return p.routePeer(context.Background(), nil)
				}
			},
			wantSkips: []string{"fd00:db8::1", "2001:db8::1", "2001:db8::2"},
		},
	}

	for _, tc := range ipv4OnlyCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr, run := tc.setup(t)
			p, rec := newRecordingTestPinger(t, tr, false, false, nil)
			a := run(p)
			if a.live == nil {
				t.Fatalf("%s = %+v; want connected IPv4 session", tc.name, a.res)
			}
			got := p.measure(context.Background(), a)
			if got.Status != StatusOK || got.Count != 1 {
				t.Fatalf("measure = %+v; want status=%s count=1", got, StatusOK)
			}
			seen := rec.seen()
			if !seen["127.0.0.1"] {
				t.Errorf("expected 127.0.0.1 to be dialed, got %v", seen)
			}
			for _, h := range tc.wantSkips {
				if seen[h] {
					t.Errorf("expected unroutable IPv6 %s to be skipped, got %v", h, seen)
				}
			}
		})
	}

	t.Run("routeWAN_with_public_v6_dials_global_v6", func(t *testing.T) {
		t.Parallel()
		cands := []proto.Candidate{
			{Type: "srflx", Host: "198.51.100.1", Port: 4433},
			{Type: "host", Host: "2001:db8::1", Port: 4433},
		}
		tr := &fakePingTransport{punchCands: cands}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		p, rec := newRecordingTestPinger(t, tr, true, true, func(ip string) {
			if ip == "2001:db8::1" {
				cancel()
			}
		})
		info := proto.ResolveInfo{NAT: stun.NATCone, HostKey: tr.hostKey, Candidates: cands}
		a := p.routeWAN(ctx, nil, stun.NATUnknown, info)
		if a.live != nil {
			_ = a.live.close()
		}
		seen := rec.seen()
		if !seen["2001:db8::1"] {
			t.Errorf("expected global IPv6 2001:db8::1 to be dialed when hasPublicV6=true, got %v", seen)
		}
		if seen["198.51.100.1"] {
			t.Errorf("expected IPv4 srflx 198.51.100.1 not to be dialed without caller srflx, got %v", seen)
		}
	})

	t.Run("Ping_wires_hasLocalV6_and_hasPublicV6_seams", func(t *testing.T) {
		t.Parallel()
		var rec *recordingPacketConn
		tr := &fakePingTransport{
			resolve: proto.ResolveInfo{
				NAT:     stun.NATCone,
				Streams: []string{proto.StreamDiag},
				HostKey: testHostKeyLine(t),
				Candidates: []proto.Candidate{
					{Type: "host", Host: "fd00:db8::1", Port: 4433},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
					{Type: "srflx", Host: "198.51.100.1", Port: 4433},
				},
			},
			relays:  proto.RelayResp{Error: "no peer relay available"},
			diagErr: errors.New("relay disabled for test"),
		}
		res, err := Ping(context.Background(), PingConfig{
			Target:      "gpu",
			Count:       1,
			CacheDir:    t.TempDir(),
			StunPrimary: "off",
			Transport:   tr,
			newSocket: func() (net.PacketConn, error) {
				pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					return nil, err
				}
				rec = &recordingPacketConn{PacketConn: pc, dialed: map[string]bool{}}
				return rec, nil
			},
			hasPublicV6: func() bool { return false },
			hasLocalV6:  func() bool { return false },
		})
		if err != nil {
			t.Fatalf("Ping error: %v", err)
		}
		byRoute := map[string]RouteResult{}
		for _, rt := range res.Routes {
			byRoute[rt.Route] = rt
		}
		if rt := byRoute[RouteLAN]; rt.Status != StatusSkipped || rt.Detail != "no host candidates" {
			t.Errorf("direct-lan = %+v; want skipped (no host candidates)", rt)
		}
		if rt := byRoute[RouteWAN]; rt.Status != StatusSkipped || rt.Detail != "no caller srflx" {
			t.Errorf("direct-wan = %+v; want skipped (no caller srflx)", rt)
		}
		if rec != nil {
			if got := rec.seen(); len(got) != 0 {
				t.Errorf("expected no UDP writes on IPv4-only caller, got %v", got)
			}
		}
	})
}
