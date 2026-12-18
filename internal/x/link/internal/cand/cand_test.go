package cand

import (
	"context"
	"net/netip"
	"reflect"
	"testing"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
)

func TestSRFLXCandidate(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name   string
		mapped netip.AddrPort
		want   *link.Candidate
	}{
		{name: "invalid", mapped: netip.AddrPort{}, want: nil},
		{name: "zero port", mapped: netip.MustParseAddrPort("203.0.113.5:0"), want: nil},
		{name: "loopback v4", mapped: netip.MustParseAddrPort("127.0.0.1:40000"), want: nil},
		{name: "private rfc1918", mapped: netip.MustParseAddrPort("192.168.1.5:40000"), want: nil},
		{name: "cgnat", mapped: netip.MustParseAddrPort("100.64.1.5:40000"), want: nil},
		{name: "ula v6", mapped: netip.MustParseAddrPort("[fd00::1]:40000"), want: nil},
		{
			name:   "public v4",
			mapped: netip.MustParseAddrPort("203.0.113.5:40000"),
			want:   &link.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 40000},
		},
		{
			name:   "ipv4-mapped public v6 unmapped",
			mapped: netip.MustParseAddrPort("[::ffff:203.0.113.5]:40000"),
			want:   &link.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 40000},
		},
		{
			name:   "public v6",
			mapped: netip.MustParseAddrPort("[2001:db8::7]:40000"),
			want:   &link.Candidate{Type: "srflx", Host: "2001:db8::7", Port: 40000},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SRFLXCandidate(tc.mapped)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("SRFLXCandidate(%v) = %+v, want %+v", tc.mapped, got, tc.want)
			}
		})
	}
}

func TestSynthesizeNAT64WithPrefix(t *testing.T) {
	t.Parallel()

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
		{Type: "host", Host: "not-an-ip.example", Port: 41234},  // hostname: skip
	}

	got := SynthesizeNAT64WithPrefix(input, pfx)
	if len(got) != len(input)+2 {
		t.Fatalf("len(got) = %d, want %d: %+v", len(got), len(input)+2, got)
	}
	want1 := link.Candidate{Type: "host", Host: "64:ff9b::c633:6409", Port: 41234}
	want2 := link.Candidate{Type: "srflx", Host: "64:ff9b::cb00:7105", Port: 51234}
	if got[len(input)] != want1 {
		t.Errorf("synth[0] = %+v, want %+v", got[len(input)], want1)
	}
	if got[len(input)+1] != want2 {
		t.Errorf("synth[1] = %+v, want %+v", got[len(input)+1], want2)
	}

	// Invalid prefix or empty input returns input unchanged.
	if same := SynthesizeNAT64WithPrefix(input, netiface.NAT64Prefix{}); len(same) != len(input) {
		t.Errorf("invalid prefix changed len: got %d, want %d", len(same), len(input))
	}
	if same := SynthesizeNAT64WithPrefix(nil, pfx); same != nil {
		t.Errorf("nil input = %+v, want nil", same)
	}

	// Duplicate public IPv4 entries do not emit duplicate synthesized IPv6 entries.
	dups := []link.Candidate{
		{Type: "srflx", Host: "203.0.113.5", Port: 51234},
		{Type: "host", Host: "::ffff:203.0.113.5", Port: 51234},
	}
	gotDups := SynthesizeNAT64WithPrefix(dups, pfx)
	if len(gotDups) != 3 {
		t.Fatalf("len(gotDups) = %d, want 3: %+v", len(gotDups), gotDups)
	}
}

func TestSynthesizeNAT64(t *testing.T) {
	pfx, ok := netiface.NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}
	in := []link.Candidate{{Type: "srflx", Host: "203.0.113.5", Port: 51234}}

	t.Run("active prefix", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		got := SynthesizeNAT64(context.Background(), in)
		want := []link.Candidate{
			{Type: "srflx", Host: "203.0.113.5", Port: 51234},
			{Type: "srflx", Host: "64:ff9b::cb00:7105", Port: 51234},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("SynthesizeNAT64 = %+v, want %+v", got, want)
		}
	})

	t.Run("no prefix", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(netiface.NAT64Prefix{})
		defer restore()

		got := SynthesizeNAT64(context.Background(), in)
		if !reflect.DeepEqual(got, in) {
			t.Fatalf("SynthesizeNAT64 = %+v, want %+v", got, in)
		}
	})
}

func TestFilterRoutable(t *testing.T) {
	t.Parallel()

	cands := []link.Candidate{
		{Type: "host", Host: "10.0.0.1", Port: 4433},
		{Type: "host", Host: "::1", Port: 4433},
		{Type: "host", Host: "fd00:1::1", Port: 4433},
		{Type: "host", Host: "fd00:2::1", Port: 4433},
		{Type: "host", Host: "fe80::1", Port: 4433},
		{Type: "srflx", Host: "2001:db8::1", Port: 4433},
		{Type: "host", Host: "example.invalid", Port: 4433},
	}

	t.Run("predicate keeps all returns original slice", func(t *testing.T) {
		t.Parallel()
		got := FilterRoutable(cands, func(link.Candidate) bool { return true })
		if !reflect.DeepEqual(got, cands) {
			t.Fatalf("got %+v, want %+v", got, cands)
		}
	})

	t.Run("predicate filters preserving order", func(t *testing.T) {
		t.Parallel()
		got := FilterRoutable(cands, func(c link.Candidate) bool {
			return c.Host == "10.0.0.1" || c.Host == "2001:db8::1"
		})
		want := []link.Candidate{
			{Type: "host", Host: "10.0.0.1", Port: 4433},
			{Type: "srflx", Host: "2001:db8::1", Port: 4433},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("FilterRoutableAddrs v4-only host", func(t *testing.T) {
		t.Parallel()
		local := []netiface.Addr{
			{IP: netip.MustParseAddr("192.168.1.20"), Prefix: netip.MustParsePrefix("192.168.1.0/24"), Iface: "en0", Priority: 0},
		}
		got := FilterRoutableAddrs(cands, local)
		want := []link.Candidate{
			{Type: "host", Host: "10.0.0.1", Port: 4433},
			{Type: "host", Host: "::1", Port: 4433},
			{Type: "host", Host: "example.invalid", Port: 4433},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})

	t.Run("FilterRoutableAddrs ula + routed public v6", func(t *testing.T) {
		t.Parallel()
		local := []netiface.Addr{
			{IP: netip.MustParseAddr("2001:db8::20"), Prefix: netip.MustParsePrefix("2001:db8::/64"), Iface: "en0", Priority: 0},
			{IP: netip.MustParseAddr("fd00:1::20"), Prefix: netip.MustParsePrefix("fd00:1::/64"), Iface: "en0", Priority: 0},
		}
		got := FilterRoutableAddrs(cands, local)
		want := []link.Candidate{
			{Type: "host", Host: "10.0.0.1", Port: 4433},
			{Type: "host", Host: "::1", Port: 4433},
			{Type: "host", Host: "fd00:1::1", Port: 4433},
			{Type: "host", Host: "fe80::1", Port: 4433},
			{Type: "srflx", Host: "2001:db8::1", Port: 4433},
			{Type: "host", Host: "example.invalid", Port: 4433},
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
	})
}
