package proxyutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"sync"
	"testing"
	"time"
)

func TestIsSelfTarget(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		host      string
		port      int
		boundHost string
		boundPort int
		want      bool
	}{
		{"loopback v4 same port", "127.0.0.1", 8080, "127.0.0.1", 8080, true},
		{"other loopback v4 same port", "127.0.0.2", 8080, "127.0.0.1", 8080, true},
		{"loopback v6 same port", "::1", 8080, "127.0.0.1", 8080, true},
		{"bracketed loopback v6", "[::1]", 8080, "127.0.0.1", 8080, true},
		{"v4-mapped loopback", "::ffff:127.0.0.1", 8080, "127.0.0.1", 8080, true},
		{"localhost", "localhost", 8080, "127.0.0.1", 8080, true},
		{"localhost trailing dot upper", "LOCALHOST.", 8080, "127.0.0.1", 8080, true},
		{"subdomain localhost", "sub.localhost", 8080, "127.0.0.1", 8080, true},
		{"nested subdomain localhost trailing dot", "a.b.LOCALHOST.", 8080, "127.0.0.1", 8080, true},
		{"bound host match", "proxy.local", 8080, "proxy.local", 8080, true},
		{"bound host case-insensitive", "PROXY.LOCAL.", 8080, "proxy.local", 8080, true},
		{"different port", "127.0.0.1", 8081, "127.0.0.1", 8080, false},
		{"zero target port", "127.0.0.1", 0, "127.0.0.1", 8080, false},
		{"zero bound port", "127.0.0.1", 8080, "127.0.0.1", 0, false},
		{"empty host", "", 8080, "127.0.0.1", 8080, false},
		{"public host same port", "example.com", 8080, "127.0.0.1", 8080, false},
		{"not localhost suffix", "evil-localhost", 8080, "127.0.0.1", 8080, false},
		{"public ip same port", "1.1.1.1", 8080, "127.0.0.1", 8080, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSelfTarget(tc.host, tc.port, tc.boundHost, tc.boundPort); got != tc.want {
				t.Errorf("IsSelfTarget(%q, %d, %q, %d) = %v, want %v", tc.host, tc.port, tc.boundHost, tc.boundPort, got, tc.want)
			}
		})
	}
}

func TestIsSelfTargetAddr(t *testing.T) {
	t.Parallel()

	if !IsSelfTargetAddr("127.0.0.1", "08080", "127.0.0.1:8080") {
		t.Error("expected leading-zero port to match numerically")
	}
	if !IsSelfTargetAddr("foo.localhost.", "8080", "127.0.0.1:8080") {
		t.Error("expected *.localhost to match")
	}
	if !IsSelfTargetAddr("[::1]", "8080", "127.0.0.1:8080") {
		t.Error("expected [::1] to match")
	}
	if IsSelfTargetAddr("127.0.0.1", "8081", "127.0.0.1:8080") {
		t.Error("expected mismatched port to return false")
	}
	if IsSelfTargetAddr("127.0.0.1", "0", "127.0.0.1:8080") {
		t.Error("expected port 0 to return false")
	}
	if IsSelfTargetAddr("127.0.0.1", "8080", "not-an-addr") {
		t.Error("expected malformed boundAddr to return false")
	}
}

func TestBypassIPSetAndSeedHosts(t *testing.T) {
	t.Parallel()

	resolvedV4 := netip.MustParseAddr("198.51.100.10")
	resolvedV6 := netip.MustParseAddr("2001:db8::10")
	literalV4 := netip.MustParseAddr("198.51.100.99")
	cidrIP := netip.MustParseAddr("203.0.113.42")
	v4MappedCIDRIP := netip.MustParseAddr("203.0.114.5")
	v4Mapped := netip.MustParseAddr("::ffff:198.51.100.99")
	zoned := netip.MustParseAddr("fe80::1%eth0")

	var mu sync.Mutex
	var lookups []string
	set := NewBypassIPSet(func(ctx context.Context, host string) ([]netip.Addr, error) {
		mu.Lock()
		lookups = append(lookups, host)
		mu.Unlock()
		if host == "relay.tunn.test" {
			return []netip.Addr{resolvedV4, resolvedV6}, nil
		}
		return nil, errors.New("not found")
	})

	done := set.SeedHosts(context.Background(), []string{
		"RELAY.TUNN.TEST.:2222",
		"relay.tunn.test", // duplicate should only resolve once
		"198.51.100.99:443",
		"203.0.113.0/24",
		"::ffff:203.0.114.0/120",
		"fe80::1%eth0",
		"   ",
	})

	// Literal IPs, CIDRs, and direct hostnames are available synchronously.
	if !set.Contains(literalV4) {
		t.Fatalf("expected literal IP %s to be present synchronously", literalV4)
	}
	if !set.Contains(v4Mapped) {
		t.Fatalf("expected IPv4-mapped %s to match literal %s", v4Mapped, literalV4)
	}
	if !set.Contains(cidrIP) {
		t.Fatalf("expected CIDR member %s to be present synchronously", cidrIP)
	}
	if !set.Contains(v4MappedCIDRIP) {
		t.Fatalf("expected IPv4-mapped CIDR member %s to be present synchronously", v4MappedCIDRIP)
	}
	if !set.ContainsHost("relay.tunn.test") || !set.ContainsHost("RELAY.TUNN.TEST.") {
		t.Fatal("expected relay.tunn.test to match ContainsHost")
	}
	if set.Contains(zoned) {
		t.Fatal("expected zoned IP to be ignored")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for SeedHosts")
	}

	if !set.Contains(resolvedV4) || !set.Contains(resolvedV6) {
		t.Fatalf("expected resolved IPs %s and %s in set", resolvedV4, resolvedV6)
	}
	if !set.Contains(netip.MustParseAddr("::ffff:198.51.100.10")) {
		t.Fatal("expected IPv4-mapped resolved IP to match")
	}
	if set.Contains(netip.MustParseAddr("1.1.1.1")) {
		t.Fatal("unexpected bypass match for 1.1.1.1")
	}

	mu.Lock()
	defer mu.Unlock()
	if len(lookups) != 1 || lookups[0] != "relay.tunn.test" {
		t.Fatalf("lookups = %v, want [relay.tunn.test]", lookups)
	}
}

func TestReadSOCKS5Addr(t *testing.T) {
	t.Parallel()

	t.Run("ipv4", func(t *testing.T) {
		host, err := ReadSOCKS5Addr(bytes.NewReader([]byte{127, 0, 0, 1}), SOCKS5AtypIPv4)
		if err != nil || host != "127.0.0.1" {
			t.Fatalf("ReadSOCKS5Addr(IPv4) = (%q, %v), want (127.0.0.1, nil)", host, err)
		}
	})

	t.Run("ipv6", func(t *testing.T) {
		var b [16]byte
		b[15] = 1
		host, err := ReadSOCKS5Addr(bytes.NewReader(b[:]), SOCKS5AtypIPv6)
		if err != nil || host != "::1" {
			t.Fatalf("ReadSOCKS5Addr(IPv6) = (%q, %v), want (::1, nil)", host, err)
		}
	})

	t.Run("domain", func(t *testing.T) {
		buf := append([]byte{byte(len("example.com"))}, "example.com"...)
		host, err := ReadSOCKS5Addr(bytes.NewReader(buf), SOCKS5AtypDomain)
		if err != nil || host != "example.com" {
			t.Fatalf("ReadSOCKS5Addr(Domain) = (%q, %v), want (example.com, nil)", host, err)
		}
	})

	t.Run("empty domain", func(t *testing.T) {
		_, err := ReadSOCKS5Addr(bytes.NewReader([]byte{0x00}), SOCKS5AtypDomain)
		if !errors.Is(err, ErrEmptyDomain) {
			t.Fatalf("ReadSOCKS5Addr(empty domain) err = %v, want ErrEmptyDomain", err)
		}
	})

	t.Run("unsupported atyp", func(t *testing.T) {
		_, err := ReadSOCKS5Addr(bytes.NewReader(nil), 0x09)
		if !errors.Is(err, ErrUnsupportedAddrType) {
			t.Fatalf("ReadSOCKS5Addr(0x09) err = %v, want ErrUnsupportedAddrType", err)
		}
	})

	t.Run("truncated io error is not protocol error", func(t *testing.T) {
		_, err := ReadSOCKS5Addr(bytes.NewReader([]byte{5, 'a', 'b'}), SOCKS5AtypDomain)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("ReadSOCKS5Addr(truncated) err = %v, want io.ErrUnexpectedEOF", err)
		}
		if errors.Is(err, ErrEmptyDomain) || errors.Is(err, ErrUnsupportedAddrType) {
			t.Fatalf("truncated read should not wrap protocol error: %v", err)
		}
	})
}

func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()

	cases := []struct {
		host string
		want bool
	}{
		{"localhost", true},
		{"LOCALHOST.", true},
		{"  sub.localhost.  ", true},
		{"a.b.LOCALHOST", true},
		{"127.0.0.1", true},
		{"127.0.0.2", true},
		{"::1", true},
		{"[::1]", true},
		{"::ffff:127.0.0.1", true},
		{"[::ffff:127.0.0.1]", true},
		{"::1%lo0", false},
		{"[::1%lo0]", false},
		{"evil-localhost", false},
		{"localhost.example.com", false},
		{"127.0.0.1:8080", false},
		{"1.1.1.1", false},
		{"example.com", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := IsLoopbackHost(tc.host); got != tc.want {
			t.Errorf("IsLoopbackHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
}

func TestParseAddrFastParity(t *testing.T) {
	t.Parallel()

	cases := []string{
		// Valid IPv4
		"0.0.0.0",
		"127.0.0.1",
		"255.255.255.255",
		"10.0.0.1",
		// Valid IPv6 (including v4-mapped and zoned)
		"::",
		"::1",
		"::ffff:1.2.3.4",
		"fe80::1%eth0",
		"2001:db8::1",
		// Invalid IPs
		"1.2.3",
		"999.1.1.1",
		"1.2.3.4.5",
		"[::1]",
		"1.2.3.4%eth0",
		"01.2.3.4",
		"1.2.3.4:80",
		":",
		":::",
		"fe80::1%",
		// Numeric hostnames
		"123.example.com",
		"1.2.3.com",
		"1234567",
		"1234567890123456",
		// Normal domains & edge strings
		"api.example.com",
		"localhost",
		"",
		"a",
		"1",
	}

	for _, in := range cases {
		want, err := netip.ParseAddr(in)
		wantOK := err == nil
		got, gotOK := ParseAddrFast(in)
		if gotOK != wantOK || got != want {
			t.Errorf("ParseAddrFast(%q) = (%v, %v), want (%v, %v)", in, got, gotOK, want, wantOK)
		}
	}

	for _, host := range []string{
		"api.example.com",
		"localhost",
		"",
		"123.example.com",
		"1.2.3.com",
		"1234567",
		"1234567890123456",
	} {
		if maybeIPLiteral(host) {
			t.Errorf("maybeIPLiteral(%q) = true, want false", host)
		}
	}
}

// Not parallel: calls testing.AllocsPerRun.
func TestParseAddrFastAndBypassZeroAllocs(t *testing.T) {
	set := NewBypassIPSet(nil)
	set.AddHost("relay.example.com")
	set.AddHost("203.0.113.10")
	set.AddHost("203.0.113.0/24")

	// Warmup
	_, _ = ParseAddrFast("api.example.com")
	_, _ = ParseAddrFast("123.example.com")
	_, _ = ParseAddrFast("1234567")
	_ = set.ContainsHost("api.example.com")

	for _, host := range []string{"api.example.com", "123.example.com", "1234567"} {
		var sinkOK bool
		allocs := testing.AllocsPerRun(200, func() {
			_, sinkOK = ParseAddrFast(host)
		})
		if sinkOK {
			t.Fatalf("ParseAddrFast(%q) = true, want false", host)
		}
		if allocs != 0 {
			t.Fatalf("ParseAddrFast(%q) allocs/run = %.2f, want 0", host, allocs)
		}
	}

	var containsSink bool
	allocs := testing.AllocsPerRun(200, func() {
		containsSink = set.ContainsHost("api.example.com")
	})
	if containsSink {
		t.Fatal(`ContainsHost("api.example.com") = true, want false`)
	}
	if allocs != 0 {
		t.Fatalf(`BypassIPSet.ContainsHost("api.example.com") allocs/run = %.2f, want 0`, allocs)
	}
}
