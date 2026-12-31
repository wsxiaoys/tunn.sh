package tun

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

type atomicRemoteIPExit struct {
	remoteIP atomic.Pointer[netip.Addr]
}

func (f *atomicRemoteIPExit) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, io.EOF
}

func (f *atomicRemoteIPExit) OpenUDP(context.Context) (exit.ExitUDPSession, error) {
	return nil, io.EOF
}

func (f *atomicRemoteIPExit) SetRemoteIP(ip netip.Addr) {
	addr := ip
	f.remoteIP.Store(&addr)
}

func (f *atomicRemoteIPExit) RemoteIP() netip.Addr {
	if p := f.remoteIP.Load(); p != nil {
		return *p
	}
	return netip.Addr{}
}

func TestBypassIPDirectHostsCIDRAndMapped(t *testing.T) {
	t.Parallel()

	engDev, _ := newPipeTUNPair(DefaultMTU)
	eng, err := Start(Config{
		Device: engDev,
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		DirectHosts: []string{
			"198.51.100.0/24",
			"2001:db8:42::/48",
			"::ffff:203.0.113.0/120",
			"[2001:db8:99::5]:443",
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	// DirectHosts IP and CIDR literals must be recorded synchronously before Start returns.
	wantBypass := []string{
		"198.51.100.1",
		"198.51.100.254",
		"::ffff:198.51.100.42",
		"2001:db8:42::1",
		"2001:db8:42:ffff::99",
		"203.0.113.7",
		"::ffff:203.0.113.7",
		"2001:db8:99::5",
	}
	for _, s := range wantBypass {
		ip := netip.MustParseAddr(s)
		if !eng.IsBypassIP(ip) {
			t.Errorf("IsBypassIP(%s) = false, want true", s)
		}
	}

	wantNoBypass := []string{
		"198.51.101.1",
		"2001:db8:43::1",
		"203.0.114.1",
		"1.1.1.1",
	}
	for _, s := range wantNoBypass {
		ip := netip.MustParseAddr(s)
		if eng.IsBypassIP(ip) {
			t.Errorf("IsBypassIP(%s) = true, want false", s)
		}
	}
}

func TestBypassIPRejectsZonedIPv6AndTracksDynamicExitRemoteIP(t *testing.T) {
	t.Parallel()

	dynExit := &atomicRemoteIPExit{}
	engDev, _ := newPipeTUNPair(DefaultMTU)
	eng, err := Start(Config{
		Device: engDev,
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
		Exit:   dynExit,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer eng.Close()

	zoned1 := netip.MustParseAddr("fe80::1%eth0")
	unzoned1 := netip.MustParseAddr("fe80::1")

	// AddBypassIP ignores zoned IPv6 addresses.
	eng.AddBypassIP(zoned1)
	if eng.IsBypassIP(zoned1) {
		t.Fatalf("IsBypassIP(%s) = true after AddBypassIP(zoned), want false", zoned1)
	}
	if eng.IsBypassIP(unzoned1) {
		t.Fatalf("IsBypassIP(%s) = true after AddBypassIP(zoned), want false", unzoned1)
	}

	// Unzoned AddBypassIP matches unzoned checks, but zoned queries are still rejected.
	eng.AddBypassIP(unzoned1)
	if !eng.IsBypassIP(unzoned1) {
		t.Fatalf("IsBypassIP(%s) = false after AddBypassIP(unzoned), want true", unzoned1)
	}
	if eng.IsBypassIP(zoned1) {
		t.Fatalf("IsBypassIP(%s) = true for zoned query, want false", zoned1)
	}

	// Zoned exit RemoteIP is ignored.
	zoned2 := netip.MustParseAddr("fe80::2%en0")
	unzoned2 := netip.MustParseAddr("fe80::2")
	dynExit.SetRemoteIP(zoned2)
	if eng.IsBypassIP(zoned2) {
		t.Fatalf("IsBypassIP(%s) = true for zoned exit RemoteIP, want false", zoned2)
	}
	if eng.IsBypassIP(unzoned2) {
		t.Fatalf("IsBypassIP(%s) = true when exit RemoteIP is zoned, want false", unzoned2)
	}

	// Unzoned exit RemoteIP matches dynamically without pinning old IPs on switch.
	dynExit.SetRemoteIP(unzoned2)
	if !eng.IsBypassIP(unzoned2) {
		t.Fatalf("IsBypassIP(%s) = false for active exit RemoteIP, want true", unzoned2)
	}
	if eng.IsBypassIP(zoned2) {
		t.Fatalf("IsBypassIP(%s) = true for zoned query against active exit RemoteIP, want false", zoned2)
	}

	nextExitIP := netip.MustParseAddr("203.0.113.55")
	dynExit.SetRemoteIP(nextExitIP)
	if eng.IsBypassIP(unzoned2) {
		t.Fatalf("IsBypassIP(%s) = true after exit RemoteIP switched away, want false", unzoned2)
	}
	if !eng.IsBypassIP(nextExitIP) {
		t.Fatalf("IsBypassIP(%s) = false for new exit RemoteIP, want true", nextExitIP)
	}
}

func startTestDirectDNSServer(t *testing.T, answerIP *atomic.Pointer[netip.Addr], onQuery func()) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })

	go func() {
		buf := make([]byte, 1500)
		for {
			n, peer, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			if onQuery != nil {
				onQuery()
			}
			var p dnsmessage.Parser
			hdr, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			if answerIP == nil {
				// Intentionally stall until caller cancels.
				continue
			}
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
				ID:                 hdr.ID,
				Response:           true,
				RecursionDesired:   hdr.RecursionDesired,
				RecursionAvailable: true,
				RCode:              dnsmessage.RCodeSuccess,
			})
			_ = b.StartQuestions()
			_ = b.Question(q)
			_ = b.StartAnswers()
			if q.Type == dnsmessage.TypeA {
				if cur := answerIP.Load(); cur != nil && cur.Is4() {
					_ = b.AResource(dnsmessage.ResourceHeader{
						Name:  q.Name,
						Type:  dnsmessage.TypeA,
						Class: dnsmessage.ClassINET,
						TTL:   60,
					}, dnsmessage.AResource{A: cur.As4()})
				}
			}
			resp, err := b.Finish()
			if err != nil {
				continue
			}
			_, _ = pc.WriteTo(resp, peer)
		}
	}()
	return pc.LocalAddr().String()
}

func TestRefreshDirectHostsAsyncSeedingAndCloseTracking(t *testing.T) {
	t.Parallel()

	t.Run("resolves_on_start_and_refresh", func(t *testing.T) {
		t.Parallel()
		ip1 := netip.MustParseAddr("198.51.100.11")
		ip2 := netip.MustParseAddr("198.51.100.22")
		var curIP atomic.Pointer[netip.Addr]
		curIP.Store(&ip1)

		dnsAddr := startTestDirectDNSServer(t, &curIP, nil)

		engDev, _ := newPipeTUNPair(DefaultMTU)
		eng, err := Start(Config{
			Device:      engDev,
			Router:      exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			UpstreamDNS: dnsAddr,
			DirectHosts: []string{"relay.test:443"},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer eng.Close()

		waitBypass := func(target netip.Addr) {
			t.Helper()
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if eng.IsBypassIP(target) {
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatalf("timed out waiting for IsBypassIP(%s) == true", target)
		}

		waitBypass(ip1)

		curIP.Store(&ip2)
		eng.RefreshDirectHosts()
		waitBypass(ip2)
	})

	t.Run("repeated_refresh_tracked_and_cancelled_by_close", func(t *testing.T) {
		t.Parallel()
		var queries atomic.Int32
		queryCh := make(chan struct{}, 16)
		dnsAddr := startTestDirectDNSServer(t, nil, func() {
			queries.Add(1)
			select {
			case queryCh <- struct{}{}:
			default:
			}
		})

		engDev, _ := newPipeTUNPair(DefaultMTU)
		eng, err := Start(Config{
			Device:      engDev,
			Router:      exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			UpstreamDNS: dnsAddr,
			DirectHosts: []string{"stalled.relay.test"},
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}

		// Trigger repeated RefreshDirectHosts calls while prior SeedHosts calls are still in flight.
		eng.RefreshDirectHosts()
		eng.RefreshDirectHosts()

		deadline := time.After(2 * time.Second)
		for queries.Load() < 3 {
			select {
			case <-queryCh:
			case <-deadline:
				_ = eng.Close()
				t.Fatalf("expected >= 3 in-flight DNS queries across Start + 2 refreshes, got %d", queries.Load())
			}
		}

		closeDone := make(chan error, 1)
		go func() {
			closeDone <- eng.Close()
		}()

		select {
		case err := <-closeDone:
			if err != nil {
				t.Fatalf("Close: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Engine.Close() timed out waiting for SeedHosts workers to exit")
		}

		// RefreshDirectHosts after Close must be a safe no-op.
		eng.RefreshDirectHosts()
	})
}
