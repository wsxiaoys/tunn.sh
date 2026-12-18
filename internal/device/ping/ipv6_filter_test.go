package ping

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/stun"
)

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

func newRecordingTestPinger(t *testing.T, tr link.RelayTransport, hasPublicV6, hasLocalV6 bool, onIP func(string)) (*pinger, *recordingPacketConn) {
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
	cacheDir := t.TempDir()
	prober := dial.NewProber(dial.ProberConfig{
		NewSocket:   func() (net.PacketConn, error) { return rec, nil },
		HasPublicV6: func() bool { return hasPublicV6 },
		HasLocalV6:  func() bool { return hasLocalV6 },
	})
	if err := prober.Init(context.Background()); err != nil {
		_ = pc.Close()
		t.Fatalf("prober.Init: %v", err)
	}
	t.Cleanup(prober.Close)
	p := &pinger{
		cfg:       PingConfig{Target: "gpu", Count: 1, CacheDir: cacheDir, Log: io.Discard},
		transport: tr,
		prober:    prober,
	}
	if f, ok := tr.(*fakePingTransport); ok && f.hostKey == "" {
		f.hostKey = testHostKeyLine(t)
	}
	if dt, ok := tr.(DiagTransport); ok {
		p.diagTrans = dt
	}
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
					Candidates: []link.Candidate{{Type: "host", Host: "fd00:db8::1", Port: 4433}},
				})
			},
			wantStatus:    StatusSkipped,
			wantDetail:    "no host candidates",
			wantZeroPunch: true,
		},
		{
			name: "routeLAN_classic_fallback_only_ULA_skipped",
			tr: func(*testing.T) *fakePingTransport {
				return &fakePingTransport{punchCands: []link.Candidate{{Type: "host", Host: "fd00:db8::1", Port: 4433}}}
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
				return &fakePingTransport{punchCands: []link.Candidate{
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
				return &fakePingTransport{punchCands: []link.Candidate{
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
				return &fakePingTransport{relays: link.RelayResp{
					OK: true,
					Relays: []link.RelayOffer{{
						Name: "r-v6-only", VNI: 78, Token: "bind-tok",
						TargetHostKey: testHostKeyLine(t), PunchToken: "punch-tok",
						Candidates: []link.Candidate{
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
				cands := []link.Candidate{
					{Type: "host", Host: "fd00:db8::1", Port: 4433},
					{Type: "host", Host: "127.0.0.1", Port: node.Port},
				}
				return &fakePingTransport{hostKey: node.HostKeyLine, punchCands: cands}, func(p *pinger) routeAttempt {
					return p.routeLAN(context.Background(), proto.ResolveInfo{HostKey: node.HostKeyLine, Candidates: cands})
				}
			},
			wantSkips: []string{"fd00:db8::1"},
		},
		{
			name: "routeWAN_ipv4_punch_usable_dials_only_ipv4_srflx",
			setup: func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt) {
				node, _ := diagNodeKey(t, "")
				cands := []link.Candidate{
					{Type: "srflx", Host: "127.0.0.1", Port: node.Port},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
					{Type: "srflx", Host: "2001:db8::2", Port: 4433},
				}
				callerSrflx := &link.Candidate{Type: "srflx", Host: "198.51.100.99", Port: 50000}
				return &fakePingTransport{hostKey: node.HostKeyLine, punchCands: cands}, func(p *pinger) routeAttempt {
					return p.routeWAN(context.Background(), callerSrflx, stun.NATCone, proto.ResolveInfo{
						NAT: stun.NATCone, HostKey: node.HostKeyLine, Candidates: cands,
					})
				}
			},
			wantSkips: []string{"2001:db8::1", "2001:db8::2"},
		},
		{
			name: "routePeer_skips_unroutable_v6_keeps_ipv4",
			setup: func(t *testing.T) (*fakePingTransport, func(p *pinger) routeAttempt) {
				key := linktest.TestHostKey(t)
				sshPub, err := ssh.NewPublicKey(key.Public())
				if err != nil {
					t.Fatal(err)
				}
				hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
				relayPort := linktest.StartFakeGeneveRelay(t, key, false, func(st *quic.Stream, _ *quic.Conn) {
					_ = diag.Serve(st)
				})
				off := link.RelayOffer{
					Name: "r1", VNI: 77, Token: "bind-tok",
					TargetHostKey: hostKeyLine, PunchToken: "punch-tok",
					Candidates: []link.Candidate{
						{Type: "host", Host: "fd00:db8::1", Port: 4433},
						{Type: "host", Host: "2001:db8::1", Port: 4433},
						{Type: "srflx", Host: "2001:db8::2", Port: 4433},
						{Type: "host", Host: "127.0.0.1", Port: relayPort},
					},
				}
				return &fakePingTransport{relays: link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}}, func(p *pinger) routeAttempt {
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
		cands := []link.Candidate{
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
				Candidates: []link.Candidate{
					{Type: "host", Host: "fd00:db8::1", Port: 4433},
					{Type: "host", Host: "2001:db8::1", Port: 4433},
					{Type: "srflx", Host: "198.51.100.1", Port: 4433},
				},
			},
			relays:  link.RelayResp{Error: "no peer relay available"},
			diagErr: errors.New("relay disabled for test"),
		}
		res, err := Ping(context.Background(), PingConfig{
			Target:      "gpu",
			Count:       1,
			CacheDir:    t.TempDir(),
			StunPrimary: "off",
			Transport:   tr,
			NewSocket: func() (net.PacketConn, error) {
				pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					return nil, err
				}
				rec = &recordingPacketConn{PacketConn: pc, dialed: map[string]bool{}}
				return rec, nil
			},
			HasPublicV6: func() bool { return false },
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
