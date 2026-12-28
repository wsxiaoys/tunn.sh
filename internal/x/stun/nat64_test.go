package stun

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/x/netiface"
)

func TestResolveDualNAT64(t *testing.T) {
	pfx, ok := netiface.NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}
	t.Cleanup(netiface.SetNAT64ForTest(pfx))

	r := resolver{resolveUDPAddr: func(ctx context.Context, network, address string) (*net.UDPAddr, error) {
		switch {
		case network == "udp4" && address == "stun-a.example:3478":
			return &net.UDPAddr{IP: net.IPv4(198, 51, 100, 11), Port: 3478}, nil
		case network == "udp4" && address == "stun-dns64.example:3478":
			return nil, errors.New("no A record on DNS64-only resolver")
		case network == "udp6" && address == "stun-dns64.example:3478":
			return &net.UDPAddr{IP: net.ParseIP("64:ff9b::203.0.113.5"), Port: 3478}, nil
		case network == "udp4" && address == "stun-native-v6.example:3478":
			return nil, errors.New("no A record")
		case network == "udp6" && address == "stun-native-v6.example:3478":
			// Native IPv6 AAAA outside the discovered NAT64 prefix must NOT be
			// accepted as a v4 leg.
			return &net.UDPAddr{IP: net.ParseIP("2001:4860:4860::8888"), Port: 3478}, nil
		case network == "udp6" && address == "192.0.2.10:3478":
			return nil, errors.New("no AAAA")
		default:
			return resolveUDPAddrCtx(ctx, network, address)
		}
	}}

	v4, _, err := r.resolveDual(t.Context(), "192.0.2.10:3478", []string{
		"stun-a.example:3478",
		"stun-dns64.example:3478",
		"stun-native-v6.example:3478",
	}, false)
	if err != nil {
		t.Fatalf("ResolveDual: %v", err)
	}
	if len(v4) != 4 {
		t.Fatalf("len(v4) = %d, want 4: %+v", len(v4), v4)
	}
	want := []string{
		"[64:ff9b::c000:20a]:3478",
		"[64:ff9b::c633:640b]:3478",
		"[64:ff9b::cb00:7105]:3478",
	}
	for i, w := range want {
		if v4[i].Addr == nil || v4[i].Addr.String() != w {
			t.Errorf("v4[%d].Addr = %v, want %s (err=%v)", i, v4[i].Addr, w, v4[i].ResolveErr)
		}
	}
	if v4[3].Addr != nil || !errors.Is(v4[3].ResolveErr, ErrResolve) {
		t.Errorf("native-v6 AAAA outside NAT64 prefix should be rejected as v4 leg: got Addr=%v ResolveErr=%v", v4[3].Addr, v4[3].ResolveErr)
	}
}

// fakeNAT64Conn is an in-process PacketConn that simulates a NAT64 gateway: it
// records destination addresses written by the client, only accepts IPv6
// destinations in the configured NAT64 prefix, and replies with a STUN Binding
// Success Response carrying the simulated NAT64 gateway's public IPv4 mapping.
type fakeNAT64Conn struct {
	mu       sync.Mutex
	seenDest []string
	mapped   netip.AddrPort
	replies  chan []byte
}

func newFakeNAT64Conn(mapped netip.AddrPort) *fakeNAT64Conn {
	return &fakeNAT64Conn{
		mapped:  mapped,
		replies: make(chan []byte, 8),
	}
}

func (f *fakeNAT64Conn) WriteTo(p []byte, addr net.Addr) (int, error) {
	ua, ok := addr.(*net.UDPAddr)
	if !ok || ua.IP == nil {
		return 0, errors.New("not UDPAddr")
	}
	ip, ok := netip.AddrFromSlice(ua.IP)
	if !ok || !ip.Unmap().Is6() {
		return 0, errors.New("ipv4 unreachable on ipv6-only socket")
	}
	f.mu.Lock()
	f.seenDest = append(f.seenDest, ua.String())
	f.mu.Unlock()

	msg, err := Decode(p)
	if err == nil && msg.Type == BindingRequest {
		resp := EncodeBindingResponse(msg.TransactionID, f.mapped)
		select {
		case f.replies <- resp:
		default:
		}
	}
	return len(p), nil
}

func (f *fakeNAT64Conn) ReadFrom(p []byte) (int, net.Addr, error) {
	select {
	case b := <-f.replies:
		n := copy(p, b)
		return n, &net.UDPAddr{IP: net.ParseIP("64:ff9b::c000:20a"), Port: 3478}, nil
	case <-time.After(100 * time.Millisecond):
		return 0, nil, &timeoutErr{}
	}
}

func (f *fakeNAT64Conn) SetReadDeadline(time.Time) error { return nil }

type timeoutErr struct{}

func (*timeoutErr) Error() string   { return "i/o timeout" }
func (*timeoutErr) Timeout() bool   { return true }
func (*timeoutErr) Temporary() bool { return true }

func TestBindAndDetectNATOverNAT64(t *testing.T) {
	pfx, ok := netiface.NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}
	t.Cleanup(netiface.SetNAT64ForTest(pfx))

	wantMapped := netip.MustParseAddrPort("203.0.113.42:54321")
	pc := newFakeNAT64Conn(wantMapped)

	// Direct Bind with an IPv4 server address synthesizes to NAT64 IPv6.
	c := client{timeout: 150 * time.Millisecond, retries: 1}
	got, err := c.bind(context.Background(), pc, &net.UDPAddr{IP: net.IPv4(192, 0, 2, 10), Port: 3478})
	if err != nil {
		t.Fatalf("Bind over NAT64: %v", err)
	}
	if got != wantMapped {
		t.Fatalf("Bind mapped = %s, want %s", got, wantMapped)
	}

	// DetectNATDual with two IPv4 legs resolves and sends over NAT64 IPv6.
	legs, _, err := ResolveDual(t.Context(), "192.0.2.10:3478", []string{"198.51.100.11:3478"}, false)
	if err != nil {
		t.Fatalf("ResolveDual: %v", err)
	}
	dual, err := c.detectNATDual(context.Background(), pc, legs, nil, 0)
	if err != nil {
		t.Fatalf("DetectNATDual: %v", err)
	}
	if dual.V4.Class != NATCone || dual.V4.Mapped != wantMapped {
		t.Fatalf("DetectNATDual V4 = %+v, want cone %s", dual.V4, wantMapped)
	}

	pc.mu.Lock()
	dests := append([]string(nil), pc.seenDest...)
	pc.mu.Unlock()
	if len(dests) < 3 {
		t.Fatalf("expected >=3 NAT64 IPv6 writes, got %v", dests)
	}
	for _, d := range dests {
		ap, err := netip.ParseAddrPort(d)
		if err != nil || !ap.Addr().Is6() || !pfx.Prefix().Contains(ap.Addr()) {
			t.Errorf("destination %q is not in NAT64 prefix %s", d, pfx)
		}
	}
}

func TestBindLegsDoesNotDelayIPv6BehindUncachedNAT64(t *testing.T) {
	releaseNAT64 := make(chan struct{})
	var releaseOnce sync.Once
	closeRelease := func() { releaseOnce.Do(func() { close(releaseNAT64) }) }
	t.Cleanup(closeRelease)

	t.Cleanup(netiface.SetNAT64DiscoveryForTest(
		func() bool { return false }, // IPv6-only host
		func(ctx context.Context, network, host string) ([]netip.Addr, error) {
			select {
			case <-releaseNAT64:
				return []netip.Addr{netip.MustParseAddr("64:ff9b::192.0.0.170")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
	))

	v6Sent := make(chan struct{}, 1)
	wantV6Mapped := netip.MustParseAddrPort("[2001:db8::99]:51234")
	pc := &fakeNAT64Conn{
		mapped:  wantV6Mapped,
		replies: make(chan []byte, 4),
	}
	// Wrap fakeNAT64Conn so we can observe the exact instant IPv6 STUN fires.
	spy := &v6SpyConn{fakeNAT64Conn: pc, onV6Write: func() {
		select {
		case v6Sent <- struct{}{}:
		default:
		}
	}}

	v6Server := &net.UDPAddr{IP: net.ParseIP("2001:db8::53"), Port: 3478}
	c := client{
		timeout: 150 * time.Millisecond,
		retries: 1,
		res: resolver{
			resolveUDPAddr: func(ctx context.Context, network, addr string) (*net.UDPAddr, error) {
				if network == "udp6" {
					return v6Server, nil
				}
				return nil, errors.New("no v4")
			},
		},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, v6Res, _ := c.bindLegs(
			context.Background(),
			spy,
			[]Leg{{Server: "v4.stun.example:3478"}},
			v6Server,
			nil,
			0,
			false,
		)
		if v6Res.outcome.mapped != wantV6Mapped {
			t.Errorf("v6 mapped = %v, want %v (err=%v)", v6Res.outcome.mapped, wantV6Mapped, v6Res.outcome.err)
		}
	}()

	// IPv6 STUN must fire immediately while ipv4only.arpa is still blocked!
	select {
	case <-v6Sent:
	case <-time.After(300 * time.Millisecond):
		t.Fatal("IPv6 STUN probe was delayed behind blocked uncached NAT64 lookup")
	}
	closeRelease()
	<-done
}

type v6SpyConn struct {
	*fakeNAT64Conn
	onV6Write func()
}

func (s *v6SpyConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if ua, ok := addr.(*net.UDPAddr); ok && ua.IP != nil && ua.IP.To4() == nil {
		if s.onV6Write != nil {
			s.onV6Write()
		}
	}
	return s.fakeNAT64Conn.WriteTo(p, addr)
}
