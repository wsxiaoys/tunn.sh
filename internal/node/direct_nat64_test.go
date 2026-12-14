package node

import (
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/geneve"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/proto"
)

func TestUsableCandidatesSkipsUnroutableIPv6BeforeCap(t *testing.T) {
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

	// Put more than maxPunchCandidates unroutable IPv6 entries ahead of
	// routable candidates so we verify routability filtering runs before cap.
	in := make([]proto.Candidate, 0, maxPunchCandidates+4)
	for i := 1; i <= maxPunchCandidates; i++ {
		in = append(in, proto.Candidate{Type: "host", Host: "2001:db8::1", Port: 40000 + i})
	}
	in = append(in,
		proto.Candidate{Type: "host", Host: "fd00:2::99", Port: 41000},   // foreign ULA: drop
		proto.Candidate{Type: "host", Host: "fd00:1::99", Port: 41001},   // matching ULA: keep
		proto.Candidate{Type: "host", Host: "::1", Port: 41002},          // loopback v6: keep
		proto.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 41003}, // IPv4: keep
	)

	got := usableCandidates(in)
	if len(got) != 3 {
		t.Fatalf("usableCandidates len = %d, want 3: %+v", len(got), got)
	}
	wantHosts := []string{"fd00:1::99", "::1", "203.0.113.5"}
	for i, wh := range wantHosts {
		if got[i].Host != wh {
			t.Errorf("got[%d].Host = %q, want %q (all=%+v)", i, got[i].Host, wh, got)
		}
	}
}

type recordingUDPConn struct {
	net.PacketConn
	mu      sync.Mutex
	targets map[string]bool
	onWrite func(addr string)
}

func (c *recordingUDPConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if ua, ok := addr.(*net.UDPAddr); ok {
		s := ua.String()
		c.mu.Lock()
		c.targets[s] = true
		c.mu.Unlock()
		if c.onWrite != nil {
			c.onWrite(s)
		}
		return len(p), nil
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *recordingUDPConn) seen() map[string]bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]bool, len(c.targets))
	for k, v := range c.targets {
		out[k] = v
	}
	return out
}

func TestSpraySynthesizesNAT64AndSkipsUnroutableIPv6(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })

	pfx, ok := netiface.NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}

	t.Run("ipv6-only NAT64 synthesizes public IPv4 and skips foreign ULA", func(t *testing.T) {
		netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
			{
				Name:      "en0",
				IsDefault: true,
				IsUp:      true,
				Addrs:     []netip.Prefix{netip.MustParsePrefix("2001:db8::10/64")},
			},
		})
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		gotSynth := make(chan struct{}, 1)
		rec := &recordingUDPConn{
			PacketConn: pc,
			targets:    map[string]bool{},
			onWrite: func(addr string) {
				if addr == "[64:ff9b::cb00:7105]:51234" {
					select {
					case gotSynth <- struct{}{}:
					default:
					}
				}
			},
		}
		tr := &quic.Transport{Conn: rec}
		defer func() {
			_ = tr.Close()
			_ = pc.Close()
		}()
		dl := &directLink{
			quicTr:    tr,
			punchSeen: map[string]chan struct{}{},
			closed:    make(chan struct{}),
		}
		defer close(dl.closed)

		stop := dl.startSpray("tok-nat64", []proto.Candidate{
			{Type: "srflx", Host: "203.0.113.5", Port: 51234},
			{Type: "host", Host: "192.168.1.5", Port: 41234},
			{Type: "host", Host: "fd00:99::1", Port: 41234},
		})
		defer stop()

		select {
		case <-gotSynth:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for synthesized NAT64 punch ping; seen=%v", rec.seen())
		}
		stop()

		seen := rec.seen()
		if !seen["[64:ff9b::cb00:7105]:51234"] {
			t.Errorf("expected synthesized NAT64 target [64:ff9b::cb00:7105]:51234, got %v", seen)
		}
		if seen["[fd00:99::1]:41234"] {
			t.Errorf("expected unroutable ULA [fd00:99::1]:41234 to be skipped, got %v", seen)
		}
		if seen["[64:ff9b::c0a8:105]:41234"] {
			t.Errorf("expected RFC1918 IPv4 not to be NAT64-synthesized, got %v", seen)
		}
	})

	t.Run("ipv4-only host skips unroutable IPv6", func(t *testing.T) {
		netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
			{
				Name:      "en0",
				IsDefault: true,
				IsUp:      true,
				Addrs:     []netip.Prefix{netip.MustParsePrefix("192.168.1.20/24")},
			},
		})
		restore := netiface.SetNAT64ForTest(netiface.NAT64Prefix{})
		defer restore()

		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		gotV4 := make(chan struct{}, 1)
		rec := &recordingUDPConn{
			PacketConn: pc,
			targets:    map[string]bool{},
			onWrite: func(addr string) {
				if addr == "203.0.113.5:51234" {
					select {
					case gotV4 <- struct{}{}:
					default:
					}
				}
			},
		}
		tr := &quic.Transport{Conn: rec}
		defer func() {
			_ = tr.Close()
			_ = pc.Close()
		}()
		dl := &directLink{
			quicTr:    tr,
			punchSeen: map[string]chan struct{}{},
			closed:    make(chan struct{}),
		}
		defer close(dl.closed)

		stop := dl.startSpray("tok-v4only", []proto.Candidate{
			{Type: "srflx", Host: "2001:db8::99", Port: 4433},
			{Type: "host", Host: "fd00:99::1", Port: 4433},
			{Type: "srflx", Host: "203.0.113.5", Port: 51234},
		})
		defer stop()

		select {
		case <-gotV4:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for IPv4 punch ping; seen=%v", rec.seen())
		}
		stop()

		seen := rec.seen()
		if !seen["203.0.113.5:51234"] {
			t.Errorf("expected IPv4 target 203.0.113.5:51234, got %v", seen)
		}
		if seen["[2001:db8::99]:4433"] || seen["[fd00:99::1]:4433"] {
			t.Errorf("expected unroutable IPv6 targets to be skipped, got %v", seen)
		}
	})
}

func TestBindRelaySynthesizesNAT64AndSkipsUnroutableIPv6(t *testing.T) {
	t.Cleanup(func() { netiface.SetPlatformInterfaces(nil) })

	pfx, ok := netiface.NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}

	t.Run("ipv6-only NAT64 synthesizes public IPv4 relay candidate", func(t *testing.T) {
		netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
			{
				Name:      "en0",
				IsDefault: true,
				IsUp:      true,
				Addrs:     []netip.Prefix{netip.MustParsePrefix("2001:db8::10/64")},
			},
		})
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		closed := make(chan struct{})
		var closeOnce sync.Once
		stopLink := func() { closeOnce.Do(func() { close(closed) }) }
		defer stopLink()

		var (
			mu   sync.Mutex
			seen = map[string]bool{}
		)
		binder := geneve.NewBinder(func(p []byte, addr net.Addr) (int, error) {
			s := addr.String()
			mu.Lock()
			seen[s] = true
			mu.Unlock()
			if s == "[64:ff9b::cb00:7105]:51234" {
				stopLink()
			}
			return len(p), nil
		}, closed)

		dl := &directLink{
			geneveBinder: binder,
			closed:       closed,
		}
		dl.bindRelay(proto.RelayControl{
			Role:           "target",
			VNI:            42,
			Token:          "bind-tok-nat64",
			BindLifetimeMs: 2000,
			RelayCands: []proto.Candidate{
				{Type: "srflx", Host: "203.0.113.5", Port: 51234},
				{Type: "host", Host: "192.168.1.5", Port: 41234},
				{Type: "host", Host: "fd00:99::1", Port: 41234},
			},
		})

		mu.Lock()
		defer mu.Unlock()
		if !seen["[64:ff9b::cb00:7105]:51234"] {
			t.Errorf("expected bindRelay to send BindReq to [64:ff9b::cb00:7105]:51234, got %v", seen)
		}
		if seen["[fd00:99::1]:41234"] {
			t.Errorf("expected unroutable ULA [fd00:99::1]:41234 to be skipped, got %v", seen)
		}
		if seen["[64:ff9b::c0a8:105]:41234"] {
			t.Errorf("expected RFC1918 IPv4 not to be NAT64-synthesized, got %v", seen)
		}
	})

	t.Run("ipv4-only host skips unroutable IPv6 relay candidates", func(t *testing.T) {
		netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
			{
				Name:      "en0",
				IsDefault: true,
				IsUp:      true,
				Addrs:     []netip.Prefix{netip.MustParsePrefix("192.168.1.20/24")},
			},
		})
		restore := netiface.SetNAT64ForTest(netiface.NAT64Prefix{})
		defer restore()

		closed := make(chan struct{})
		var closeOnce sync.Once
		stopLink := func() { closeOnce.Do(func() { close(closed) }) }
		defer stopLink()

		var (
			mu   sync.Mutex
			seen = map[string]bool{}
		)
		binder := geneve.NewBinder(func(p []byte, addr net.Addr) (int, error) {
			s := addr.String()
			mu.Lock()
			seen[s] = true
			mu.Unlock()
			if s == "203.0.113.5:51234" {
				stopLink()
			}
			return len(p), nil
		}, closed)

		dl := &directLink{
			geneveBinder: binder,
			closed:       closed,
		}
		dl.bindRelay(proto.RelayControl{
			Role:           "target",
			VNI:            43,
			Token:          "bind-tok-v4only",
			BindLifetimeMs: 2000,
			RelayCands: []proto.Candidate{
				{Type: "srflx", Host: "2001:db8::99", Port: 4433},
				{Type: "host", Host: "fd00:99::1", Port: 4433},
				{Type: "srflx", Host: "203.0.113.5", Port: 51234},
			},
		})

		mu.Lock()
		defer mu.Unlock()
		if !seen["203.0.113.5:51234"] {
			t.Errorf("expected bindRelay to send BindReq to 203.0.113.5:51234, got %v", seen)
		}
		if seen["[2001:db8::99]:4433"] || seen["[fd00:99::1]:4433"] {
			t.Errorf("expected unroutable IPv6 relay candidates to be skipped, got %v", seen)
		}
	})
}
