package dial

import (
	"context"
	"net"
	"net/netip"
	"reflect"
	"strconv"
	"testing"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/netiface"
)

// TestPrepareCandidates verifies the shared candidate preparation pipeline on
// udpTransport: stage partitioning, hairpin filtering before NAT64 synthesis,
// symmetric-node IPv4 srflx isolation from WANDirect, WAN deduplication, and
// peer-relay routability filtering.
func TestPrepareCandidates(t *testing.T) {
	pfx, ok := netiface.NewNAT64Prefix(netip.MustParsePrefix("64:ff9b::/96"))
	if !ok {
		t.Fatal("NewNAT64Prefix failed")
	}

	callerSrflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 50000}
	cands := []proto.Candidate{
		{Type: "host", Host: "192.168.1.20", Port: 4433},
		{Type: "host", Host: "fd00:db8::1", Port: 4433},
		{Type: "host", Host: "198.51.100.9", Port: 4433},
		{Type: "host", Host: "2001:db8::1", Port: 4433},
		{Type: "srflx", Host: "203.0.113.5", Port: 51234}, // hairpin match with callerSrflx
		{Type: "srflx", Host: "198.51.100.20", Port: 51235},
		{Type: "srflx", Host: "198.51.100.9", Port: 4433}, // duplicates public v4 host endpoint
	}

	t.Run("nat64_and_hairpin_ordering", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		u := &udpTransport{
			hasPublicV6: func() bool { return true },
			hasLocalV6:  func() bool { return false },
		}
		dc := u.prepareDirectCandidates(context.Background(), cands, callerSrflx, true)

		// LAN keeps IPv4 private host and drops unroutable ULA.
		if len(dc.LAN) != 1 || dc.LAN[0].Host != "192.168.1.20" {
			t.Errorf("LAN = %+v, want only 192.168.1.20", dc.LAN)
		}

		// WANDirect contains public hosts + NAT64 synthesis of public IPv4 host,
		// never any IPv4 srflx or NAT64-synthesized IPv4 srflx.
		wdHosts := map[string]bool{}
		for _, c := range dc.WANDirect {
			wdHosts[c.Host] = true
		}
		for _, want := range []string{"198.51.100.9", "2001:db8::1", "64:ff9b::c633:6409"} {
			if !wdHosts[want] {
				t.Errorf("WANDirect missing %s: %+v", want, dc.WANDirect)
			}
		}
		for _, forbidden := range []string{"203.0.113.5", "64:ff9b::cb00:7105", "198.51.100.20", "64:ff9b::c633:6414"} {
			if wdHosts[forbidden] {
				t.Errorf("WANDirect leaked IPv4 srflx %s: %+v", forbidden, dc.WANDirect)
			}
		}

		// WANPunch drops hairpin 203.0.113.5 AND its NAT64 synthesis, while
		// keeping non-hairpin IPv4 srflx and their NAT64 syntheses.
		wpHosts := map[string]bool{}
		for _, c := range dc.WANPunch {
			wpHosts[c.Host] = true
		}
		for _, forbidden := range []string{"203.0.113.5", "64:ff9b::cb00:7105"} {
			if wpHosts[forbidden] {
				t.Errorf("WANPunch leaked hairpin %s: %+v", forbidden, dc.WANPunch)
			}
		}
		for _, want := range []string{"198.51.100.20", "64:ff9b::c633:6414", "198.51.100.9", "64:ff9b::c633:6409"} {
			if !wpHosts[want] {
				t.Errorf("WANPunch missing %s: %+v", want, dc.WANPunch)
			}
		}

		// prepareWANCandidates(ipv4PunchUsable=false) returns WANDirect only.
		if got := u.prepareWANCandidates(context.Background(), cands, false, callerSrflx, true); !reflect.DeepEqual(got, dc.WANDirect) {
			t.Errorf("prepareWANCandidates(false) = %+v, want %+v", got, dc.WANDirect)
		}

		// prepareWANCandidates(ipv4PunchUsable=true) deduplicates shared endpoints
		// with WANPunch (srflx) preferred over WANDirect (host).
		wanAll := u.prepareWANCandidates(context.Background(), cands, true, callerSrflx, true)
		seen := map[string]int{}
		for _, c := range wanAll {
			k := net.JoinHostPort(c.Host, strconv.Itoa(c.Port))
			seen[k]++
			if k == "198.51.100.9:4433" && c.Type != "srflx" {
				t.Errorf("duplicate endpoint 198.51.100.9:4433 kept type=%q, want srflx", c.Type)
			}
		}
		for k, n := range seen {
			if n != 1 {
				t.Errorf("prepareWANCandidates(true) duplicated %s (%d times)", k, n)
			}
		}
	})

	t.Run("peer_relay_filters_unroutable_v6_and_synthesizes_nat64", func(t *testing.T) {
		restore := netiface.SetNAT64ForTest(pfx)
		defer restore()

		u := &udpTransport{
			hasPublicV6: func() bool { return false },
			hasLocalV6:  func() bool { return false },
		}
		got := u.preparePeerRelayCandidates(context.Background(), []proto.Candidate{
			{Type: "host", Host: "10.255.254.1", Port: 4433},
			{Type: "host", Host: "fd00:db8::1", Port: 4433},
			{Type: "host", Host: "2001:db8::1", Port: 4433},
			{Type: "srflx", Host: "198.51.100.1", Port: 4433},
		})
		hosts := map[string]bool{}
		for _, c := range got {
			hosts[c.Host] = true
		}
		if !hosts["10.255.254.1"] || !hosts["198.51.100.1"] {
			t.Errorf("preparePeerRelayCandidates missing IPv4 candidates: %+v", got)
		}
		for _, unroutable := range []string{"fd00:db8::1", "2001:db8::1", "64:ff9b::c633:6401"} {
			if hosts[unroutable] {
				t.Errorf("preparePeerRelayCandidates admitted unroutable IPv6 %s: %+v", unroutable, got)
			}
		}
	})
}
