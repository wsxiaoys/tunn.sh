package exit

import (
	"context"
	"errors"
	"net/netip"
	"testing"
)

func TestIsAllowedExitIP(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		ip   string
		want bool
	}{
		// Allowed public IPv4
		{"public_v4_cloudflare", "1.1.1.1", true},
		{"public_v4_google", "8.8.8.8", true},
		{"public_v4_example", "93.184.216.34", true},
		{"public_v4_4in6_mapped", "::ffff:93.184.216.34", true},

		// Allowed public IPv6 (inside 2000::/3, outside excluded ranges)
		{"public_v6_google", "2001:4860:4860::8888", true},
		{"public_v6_cloudflare", "2606:4700:4700::1111", true},
		{"public_v6_3fff", "3fff::1", true},

		// Rejected: zoned addresses (must be rejected BEFORE Unmap)
		{"zoned_v6_link_local", "fe80::1%eth0", false},
		{"zoned_v6_public", "2001:4860:4860::8888%eth0", false},
		{"zoned_4in6_public", "::ffff:8.8.8.8%eth0", false},

		// Rejected: loopback
		{"loopback_v4", "127.0.0.1", false},
		{"loopback_v4_other", "127.1.2.3", false},
		{"loopback_v6", "::1", false},
		{"loopback_4in6", "::ffff:127.0.0.1", false},

		// Rejected: RFC1918 & ULA
		{"rfc1918_10", "10.0.0.1", false},
		{"rfc1918_172", "172.16.0.1", false},
		{"rfc1918_192", "192.168.1.1", false},
		{"rfc1918_4in6", "::ffff:10.0.0.1", false},
		{"ula_fc00", "fc00::1", false},
		{"ula_fd00", "fd12:3456::1", false},

		// Rejected: link-local / cloud metadata
		{"metadata_v4", "169.254.169.254", false},
		{"link_local_v4", "169.254.0.1", false},
		{"link_local_v6", "fe80::1", false},

		// Rejected: CGNAT 100.64.0.0/10
		{"cgnat_start", "100.64.0.1", false},
		{"cgnat_end", "100.127.255.254", false},
		{"cgnat_4in6", "::ffff:100.64.0.1", false},

		// Rejected: RFC 2544 benchmarking 198.18.0.0/15
		{"benchmark_198_18", "198.18.0.1", false},
		{"benchmark_198_19", "198.19.255.254", false},

		// Rejected: multicast & broadcast & unspecified
		{"multicast_v4", "224.0.0.1", false},
		{"multicast_v4_all", "239.255.255.250", false},
		{"multicast_v6", "ff02::1", false},
		{"broadcast_v4", "255.255.255.255", false},
		{"unspecified_v4", "0.0.0.0", false},
		{"unspecified_v6", "::", false},

		// Rejected: extra IPv4 special-purpose ranges
		{"this_network_0_8", "0.1.2.3", false},
		{"ietf_proto_192_0_0", "192.0.0.1", false},
		{"6to4_anycast_192_88_99", "192.88.99.1", false},
		{"reserved_240_4", "240.0.0.1", false},
		{"reserved_250", "250.1.2.3", false},

		// Rejected: non-2000::/3 IPv6
		{"v6_outside_2000_3_low", "100::1", false},
		{"v6_outside_2000_3_high", "4000::1", false},

		// Rejected: excluded IPv6 ranges inside 2000::/3
		{"v6_6to4_2002", "2002:c000:0201::1", false},
		{"v6_teredo_2001_0", "2001:0:4136:e378::1", false},
		{"v6_benchmark_2001_2", "2001:2::1", false},
		{"v6_orchid_2001_10", "2001:10::1", false},
		{"v6_orchidv2_2001_20", "2001:20::1", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ip, err := netip.ParseAddr(tc.ip)
			if err != nil {
				t.Fatalf("ParseAddr(%q): %v", tc.ip, err)
			}
			if got := IsAllowedExitIP(ip); got != tc.want {
				t.Errorf("IsAllowedExitIP(%q) = %v, want %v", tc.ip, got, tc.want)
			}
		})
	}

	if IsAllowedExitIP(netip.Addr{}) {
		t.Error("IsAllowedExitIP(zero) = true, want false")
	}
}

func TestResolveAndFilter(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Domain resolving solely to private/loopback (DNS rebinding) -> ErrAddrNotAllowed.
	rebindLookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{
			netip.MustParseAddr("127.0.0.1"),
			netip.MustParseAddr("10.0.0.1"),
			netip.MustParseAddr("169.254.169.254"),
		}, nil
	}
	_, err := resolveAndFilter(ctx, TargetAddr{ATYP: AtypDomain, Domain: "rebind.example", Port: 80}, rebindLookup)
	if !errors.Is(err, ErrAddrNotAllowed) {
		t.Errorf("rebind domain err = %v, want ErrAddrNotAllowed", err)
	}

	// Mixed public + private resolution filters down to public only.
	mixedLookup := func(_ context.Context, host string) ([]netip.Addr, error) {
		return []netip.Addr{
			netip.MustParseAddr("10.0.0.5"),
			netip.MustParseAddr("93.184.216.34"),
			netip.MustParseAddr("192.168.1.1"),
		}, nil
	}
	got, err := resolveAndFilter(ctx, TargetAddr{ATYP: AtypDomain, Domain: "mixed.example", Port: 443}, mixedLookup)
	if err != nil {
		t.Fatalf("mixed domain err = %v", err)
	}
	if len(got) != 1 || got[0] != netip.MustParseAddr("93.184.216.34") {
		t.Errorf("mixed domain ips = %v, want [93.184.216.34]", got)
	}

	// Zoned IP literal passed as ATYP=Domain is rejected without DNS lookup.
	_, err = resolveAndFilter(ctx, TargetAddr{ATYP: AtypDomain, Domain: "::ffff:8.8.8.8%eth0", Port: 80}, func(context.Context, string) ([]netip.Addr, error) {
		t.Fatal("DNS lookup must not run for IP literals")
		return nil, nil
	})
	if !errors.Is(err, ErrAddrNotAllowed) {
		t.Errorf("zoned domain literal err = %v, want ErrAddrNotAllowed", err)
	}

	// Port 0 rejected.
	_, err = resolveAndFilter(ctx, TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("8.8.8.8"), Port: 0}, nil)
	if !errors.Is(err, ErrAddrNotAllowed) {
		t.Errorf("port 0 err = %v, want ErrAddrNotAllowed", err)
	}
}

func TestResolveAndFilterSecurityGuards(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// M-GUARD-1: empty and whitespace-only domains must fail closed without DNS lookup.
	for _, tc := range []struct {
		name   string
		domain string
	}{
		{"empty_domain", ""},
		{"whitespace_domain", "   \t "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lookupCalled := 0
			spy := func(context.Context, string) ([]netip.Addr, error) {
				lookupCalled++
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			}
			_, err := resolveAndFilter(ctx, TargetAddr{ATYP: AtypDomain, Domain: tc.domain, Port: 80}, spy)
			if !errors.Is(err, ErrAddrNotAllowed) {
				t.Fatalf("resolveAndFilter(domain=%q) err = %v, want ErrAddrNotAllowed", tc.domain, err)
			}
			if lookupCalled != 0 {
				t.Fatalf("resolveAndFilter(domain=%q) invoked lookup %d times, want 0", tc.domain, lookupCalled)
			}
		})
	}

	// M-GUARD-2: bracketed IPv6 literals sent as ATYP=Domain must be parsed & rejected without DNS lookup.
	for _, domain := range []string{"[::1]", "[fe80::1%eth0]"} {
		t.Run("bracketed_"+domain, func(t *testing.T) {
			lookupCalled := 0
			spy := func(context.Context, string) ([]netip.Addr, error) {
				lookupCalled++
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			}
			_, err := resolveAndFilter(ctx, TargetAddr{ATYP: AtypDomain, Domain: domain, Port: 443}, spy)
			if !errors.Is(err, ErrAddrNotAllowed) {
				t.Fatalf("resolveAndFilter(domain=%q) err = %v, want ErrAddrNotAllowed", domain, err)
			}
			if lookupCalled != 0 {
				t.Fatalf("resolveAndFilter(domain=%q) invoked lookup %d times, want 0", domain, lookupCalled)
			}
		})
	}

	// M-GUARD-3: unknown ATYP must return ErrUnsupported.
	t.Run("unknown_atyp", func(t *testing.T) {
		_, err := resolveAndFilter(ctx, TargetAddr{ATYP: 0x99, Port: 80}, nil)
		if !errors.Is(err, ErrUnsupported) {
			t.Fatalf("resolveAndFilter(ATYP=0x99) err = %v, want ErrUnsupported", err)
		}
	})

	// M-GUARD-4: 4-in-6 IPv4-mapped IPv6 addresses returned by DNS lookup must be unmapped to pure IPv4.
	t.Run("ipv4_mapped_ipv6_unmapped", func(t *testing.T) {
		lookup := func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("::ffff:93.184.216.34")}, nil
		}
		got, err := resolveAndFilter(ctx, TargetAddr{ATYP: AtypDomain, Domain: "v4in6.example", Port: 443}, lookup)
		if err != nil {
			t.Fatalf("resolveAndFilter(4in6) unexpected err: %v", err)
		}
		want := netip.MustParseAddr("93.184.216.34")
		if len(got) != 1 || !got[0].Is4() || got[0].Is4In6() || got[0] != want {
			t.Fatalf("resolveAndFilter(4in6) = %v (is4=%v, is4in6=%v), want unmapped IPv4 [%v]",
				got, len(got) > 0 && got[0].Is4(), len(got) > 0 && got[0].Is4In6(), want)
		}
	})
}
