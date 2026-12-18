package dial

import (
	"context"
	"net/netip"
	"testing"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/cand"
	"tunn.sh/internal/x/netiface"
)

func TestSynthesizeNAT64Candidates(t *testing.T) {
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
	}

	t.Run("ipv6-only with NAT64", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		got := cand.SynthesizeNAT64(context.Background(), input)
		if len(got) != len(input)+2 {
			t.Fatalf("len(got) = %d, want %d: %+v", len(got), len(input)+2, got)
		}
		s1 := got[len(input)]
		if s1.Type != "host" || s1.Host != "64:ff9b::c633:6409" || s1.Port != 41234 {
			t.Errorf("synth[0] = %+v, want host 64:ff9b::c633:6409:41234", s1)
		}
		s2 := got[len(input)+1]
		if s2.Type != "srflx" || s2.Host != "64:ff9b::cb00:7105" || s2.Port != 51234 {
			t.Errorf("synth[1] = %+v, want srflx 64:ff9b::cb00:7105:51234", s2)
		}

		// Verify wanDirectCandidates picks up both synthesized NAT64 candidates.
		wd := wanDirectCandidates(got)
		seen := map[string]bool{}
		for _, c := range wd {
			seen[c.Host] = true
		}
		if !seen["64:ff9b::c633:6409"] || !seen["64:ff9b::cb00:7105"] {
			t.Fatalf("wanDirectCandidates missing synthesized NAT64 candidates: %+v", wd)
		}
	})

	t.Run("dual-stack no-op", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(netiface.NAT64Prefix{})
		defer restore()

		got := cand.SynthesizeNAT64(context.Background(), input)
		if len(got) != len(input) {
			t.Fatalf("dual-stack len(got) = %d, want %d (no-op)", len(got), len(input))
		}
	})
}
