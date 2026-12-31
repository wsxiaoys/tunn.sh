package exitroute

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
	"math"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
)

func TestModeAllDoesNotLoadEmbedded(t *testing.T) {
	t.Parallel()

	data := makeTestData(t)
	var loads atomic.Int32
	r := newWithLoader(Policy{Mode: ModeAll}, func() (*RegionData, error) {
		loads.Add(1)
		return data, nil
	})

	cases := []struct {
		host string
		want Action
	}{
		{"example.com", ActionExit},
		{"8.8.8.8", ActionExit},
		{"2001:4860:4860::8888", ActionExit},
		{"192.168.1.1", ActionDirect},
		{"alice.tunn", ActionNode},
		{"tunn.sh", ActionExit},
		{"app.tunn.sh", ActionExit},
		{"stun.cloudflare.com", ActionDirect},
	}
	for _, tc := range cases {
		if got := r.Match(tc.host); got != tc.want {
			t.Errorf("Match(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
	if n := loads.Load(); n != 0 {
		t.Fatalf("ModeAll triggered lazy loader %d times, want 0", n)
	}

	// Switching to ModeBypass should trigger the lazy loader.
	r.SetPolicy(Policy{Mode: ModeBypass, Code: 0x56})
	if got := r.Match("example.com"); got != ActionDirect {
		t.Fatalf("ModeBypass Match(example.com) = %v, want ActionDirect", got)
	}
	if n := loads.Load(); n == 0 {
		t.Fatal("ModeBypass did not invoke lazy loader")
	}
}

func TestPolicyParseAndFormat(t *testing.T) {
	t.Parallel()

	good := []struct {
		raw      string
		want     Policy
		wantText string
	}{
		{"", Policy{Mode: ModeAll}, ""},
		{"   ", Policy{Mode: ModeAll}, ""},
		{"all", Policy{Mode: ModeAll}, ""},
		{" ALL ", Policy{Mode: ModeAll}, ""},
		{"bypass:86", Policy{Mode: ModeBypass, Code: 86}, "bypass:86"},
		{"bypass:010", Policy{Mode: ModeBypass, Code: 10}, "bypass:10"}, // decimal, not octal
		{"bypass:086", Policy{Mode: ModeBypass, Code: 86}, "bypass:86"},
		{"bypass:0x56", Policy{Mode: ModeBypass, Code: 86}, "bypass:86"},
		{"BYPASS:0X56", Policy{Mode: ModeBypass, Code: 86}, "bypass:86"},
		{"only:86", Policy{Mode: ModeOnly, Code: 86}, "only:86"},
		{"Only:0x56", Policy{Mode: ModeOnly, Code: 86}, "only:86"},
		{"only:65535", Policy{Mode: ModeOnly, Code: 65535}, "only:65535"},
	}
	for _, tc := range good {
		got, err := ParsePolicy(tc.raw)
		if err != nil {
			t.Errorf("ParsePolicy(%q) unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParsePolicy(%q) = %+v, want %+v", tc.raw, got, tc.want)
		}
		if s := got.String(); s != tc.wantText {
			t.Errorf("Policy(%+v).String() = %q, want %q", got, s, tc.wantText)
		}
	}

	bad := []string{
		"bypass",
		"bypass:",
		"bypass:0",
		"bypass:0x0",
		"bypass:0x",
		"bypass:0X",
		"bypass:-1",
		"bypass:+86",
		"bypass:65536",
		"bypass:abc",
		"bypass:86:",
		"bypass:8_6",
		"bypass:0x5_6",
		"bypass: 86",
		"bypass :86",
		"bypass : 86",
		"bypass:８６",
		"only:0",
		"only:xyz",
		"direct:86",
		"unknown:1",
		"all:86",
	}
	for _, raw := range bad {
		if got, err := ParsePolicy(raw); err == nil {
			t.Errorf("ParsePolicy(%q) = %+v, want error", raw, got)
		}
	}

	if ActionDirect.String() != "direct" || ActionExit.String() != "exit" || ActionNode.String() != "node" {
		t.Errorf("unexpected Action.String values: %q %q %q", ActionDirect, ActionExit, ActionNode)
	}
	if ModeAll.String() != "all" || ModeBypass.String() != "bypass" || ModeOnly.String() != "only" {
		t.Errorf("unexpected Mode.String values: %q %q %q", ModeAll, ModeBypass, ModeOnly)
	}
}

func TestMergeIPv4Ranges(t *testing.T) {
	t.Parallel()

	if got := MergeIPv4Ranges(nil); got != nil {
		t.Fatalf("MergeIPv4Ranges(nil) = %v, want nil", got)
	}

	in := []IPv4Range{
		{Start: 10, End: 20},
		{Start: 21, End: 30}, // adjacent
		{Start: 15, End: 25}, // overlapping
		{Start: 50, End: 40}, // inverted, should normalize to [40, 50]
		{Start: math.MaxUint32 - 1, End: math.MaxUint32},
		{Start: math.MaxUint32, End: math.MaxUint32}, // max uint32 overflow safety
	}
	got := MergeIPv4Ranges(in)
	want := []IPv4Range{
		{Start: 10, End: 30},
		{Start: 40, End: 50},
		{Start: math.MaxUint32 - 1, End: math.MaxUint32},
	}
	if len(got) != len(want) {
		t.Fatalf("MergeIPv4Ranges len = %d (%+v), want %d (%+v)", len(got), got, len(want), want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("MergeIPv4Ranges[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestMergeIPv6Ranges(t *testing.T) {
	t.Parallel()

	if got := MergeIPv6Ranges(nil); got != nil {
		t.Fatalf("MergeIPv6Ranges(nil) = %v, want nil", got)
	}

	ip6 := func(s string) [16]byte {
		return netip.MustParseAddr(s).As16()
	}
	allFF := [16]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff}
	allFFMinus1 := [16]byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xfe}

	in := []IPv6Range{
		{Start: ip6("2001:db8::10"), End: ip6("2001:db8::1f")},
		{Start: ip6("2001:db8::20"), End: ip6("2001:db8::2f")}, // adjacent across byte nibble
		{Start: ip6("2001:db8::18"), End: ip6("2001:db8::25")}, // overlapping
		{Start: ip6("2001:db8::ff"), End: ip6("2001:db8::ff")},
		{Start: ip6("2001:db8::100"), End: ip6("2001:db8::105")}, // carry across byte boundary
		{Start: allFFMinus1, End: allFF},
		{Start: allFF, End: allFF}, // max uint128 overflow safety
	}
	got := MergeIPv6Ranges(in)
	want := []IPv6Range{
		{Start: ip6("2001:db8::10"), End: ip6("2001:db8::2f")},
		{Start: ip6("2001:db8::ff"), End: ip6("2001:db8::105")},
		{Start: allFFMinus1, End: allFF},
	}
	if len(got) != len(want) {
		t.Fatalf("MergeIPv6Ranges len = %d, want %d", len(got), len(want))
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("MergeIPv6Ranges[%d] = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func makeTestData(t *testing.T) *RegionData {
	t.Helper()
	v4 := func(s string) uint32 {
		a := netip.MustParseAddr(s).As4()
		return binary.BigEndian.Uint32(a[:])
	}
	v6 := func(s string) [16]byte {
		return netip.MustParseAddr(s).As16()
	}

	buckets := []RegionBucket{
		{
			Code: 0x56,
			IPv4: []IPv4Range{
				{Start: v4("1.2.3.0"), End: v4("1.2.3.255")},
				{Start: v4("1.2.4.0"), End: v4("1.2.4.255")}, // merges with above
				{Start: v4("203.0.113.10"), End: v4("203.0.113.10")},
			},
			IPv6: []IPv6Range{
				{Start: v6("2400:3200::"), End: v6("2400:3200::ffff")},
			},
			Domains: []string{
				"example.com",
				"test.org",
				"tld",
			},
		},
	}
	var buf bytes.Buffer
	if err := EncodeRegionData(&buf, buckets); err != nil {
		t.Fatalf("EncodeRegionData: %v", err)
	}
	d, err := DecodeRegionData(&buf)
	if err != nil {
		t.Fatalf("DecodeRegionData: %v", err)
	}
	return d
}

func TestRegionDataMatchIPAndDomain(t *testing.T) {
	t.Parallel()
	d := makeTestData(t)

	ipCases := []struct {
		code uint16
		ip   string
		want bool
	}{
		{0x56, "1.2.2.255", false},
		{0x56, "1.2.3.0", true},
		{0x56, "1.2.3.255", true},
		{0x56, "1.2.4.0", true},
		{0x56, "1.2.4.255", true},
		{0x56, "1.2.5.0", false},
		{0x56, "203.0.113.9", false},
		{0x56, "203.0.113.10", true},
		{0x56, "203.0.113.11", false},
		{0x56, "::ffff:1.2.3.4", true}, // 4-in-6 unmapped
		{0x56, "2400:3200::", true},
		{0x56, "2400:3200::1234", true},
		{0x56, "2400:3200::ffff", true},
		{0x56, "2400:3200::1:0", false},
		{0x99, "1.2.3.4", false}, // unknown bucket
	}
	for _, tc := range ipCases {
		addr := netip.MustParseAddr(tc.ip)
		if got := d.MatchIP(tc.code, addr); got != tc.want {
			t.Errorf("MatchIP(0x%x, %s) = %v, want %v", tc.code, tc.ip, got, tc.want)
		}
	}

	domCases := []struct {
		code uint16
		host string
		want bool
	}{
		{0x56, "example.com", true},
		{0x56, "sub.example.com", true},
		{0x56, "a.b.c.example.com.", true},
		{0x56, "SUB.EXAMPLE.COM", true},
		{0x56, "notexample.com", false},
		{0x56, "example.com.other", false},
		{0x56, "foo.tld", true},
		{0x56, "a.b.tld", true},
		{0x56, "tld", true},
		{0x56, "other.org", false},
		{0x56, "", false},
		{0x56, ".", false},
		{0x56, "...", false},
		{0x56, ".example.com", false},
		{0x56, "a..example.com", false},
		{0x56, "example.com..", false},
		{0x99, "example.com", false},
	}
	for _, tc := range domCases {
		if got := d.MatchDomain(tc.code, tc.host); got != tc.want {
			t.Errorf("MatchDomain(0x%x, %q) = %v, want %v", tc.code, tc.host, got, tc.want)
		}
	}
}

func gzipBytes(t *testing.T, raw []byte) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write(raw); err != nil {
		t.Fatalf("gzip write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gzip close: %v", err)
	}
	return &buf
}

func TestEncodeDecodeRegionDataValidation(t *testing.T) {
	t.Parallel()

	// EncodeRegionData validation: zero code and duplicate codes.
	var tmp bytes.Buffer
	if err := EncodeRegionData(&tmp, []RegionBucket{{Code: 0}}); err == nil {
		t.Error("EncodeRegionData accepted Code == 0")
	}
	if err := EncodeRegionData(&tmp, []RegionBucket{{Code: 1}, {Code: 1}}); err == nil {
		t.Error("EncodeRegionData accepted duplicate bucket codes")
	}

	// Invalid gzip.
	if _, err := DecodeRegionData(bytes.NewReader([]byte("not-gzip"))); err == nil {
		t.Error("expected error for invalid gzip")
	}

	// Bad magic and unsupported version.
	if _, err := DecodeRegionData(gzipBytes(t, []byte("XXXX\x01\x00\x00"))); err == nil {
		t.Error("expected error for bad magic")
	}
	if _, err := DecodeRegionData(gzipBytes(t, []byte("TXRT\x02\x00\x00"))); err == nil {
		t.Error("expected error for unsupported version")
	}

	// Truncated header / body.
	if _, err := DecodeRegionData(gzipBytes(t, []byte("TXRT\x01"))); err == nil {
		t.Error("expected error for truncated header")
	}
	if _, err := DecodeRegionData(gzipBytes(t, []byte("TXRT\x01\x00\x01\x00"))); err == nil {
		t.Error("expected error for truncated bucket code")
	}

	// Bucket count over cap.
	overBuckets := []byte("TXRT\x01\x00\x00")
	binary.BigEndian.PutUint16(overBuckets[5:7], maxBuckets+1)
	if _, err := DecodeRegionData(gzipBytes(t, overBuckets)); err == nil {
		t.Error("expected error for bucket count over limit")
	}

	// Code == 0 in stream.
	zeroCode := []byte{
		'T', 'X', 'R', 'T', 1, 0, 1,
		0, 0, // code 0
		0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
	}
	if _, err := DecodeRegionData(gzipBytes(t, zeroCode)); err == nil {
		t.Error("expected error for bucket code 0")
	}

	// Duplicate bucket code in stream.
	dupCode := []byte{
		'T', 'X', 'R', 'T', 1, 0, 2,
		0, 0x56, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
		0, 0x56, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0,
	}
	if _, err := DecodeRegionData(gzipBytes(t, dupCode)); err == nil {
		t.Error("expected error for duplicate bucket code")
	}

	// Huge v4Count / v6Count / domLen over caps (must fail before allocating).
	hugeV4 := make([]byte, 7+2+4)
	copy(hugeV4, "TXRT\x01\x00\x01\x00\x56")
	binary.BigEndian.PutUint32(hugeV4[9:13], maxV4Ranges+1)
	if _, err := DecodeRegionData(gzipBytes(t, hugeV4)); err == nil {
		t.Error("expected error for v4Count over limit")
	}

	hugeV6 := make([]byte, 7+2+4+4)
	copy(hugeV6, "TXRT\x01\x00\x01\x00\x56")
	binary.BigEndian.PutUint32(hugeV6[13:17], maxV6Ranges+1)
	if _, err := DecodeRegionData(gzipBytes(t, hugeV6)); err == nil {
		t.Error("expected error for v6Count over limit")
	}

	hugeDom := make([]byte, 7+2+4+4+4)
	copy(hugeDom, "TXRT\x01\x00\x01\x00\x56")
	binary.BigEndian.PutUint32(hugeDom[17:21], maxDomainBytes+1)
	if _, err := DecodeRegionData(gzipBytes(t, hugeDom)); err == nil {
		t.Error("expected error for domain length over limit")
	}

	// Inverted IPv4 range (Start > End).
	invV4 := make([]byte, 7+2+4+8+4+4)
	copy(invV4, "TXRT\x01\x00\x01\x00\x56")
	binary.BigEndian.PutUint32(invV4[9:13], 1)
	binary.BigEndian.PutUint32(invV4[13:17], 20)
	binary.BigEndian.PutUint32(invV4[17:21], 10)
	if _, err := DecodeRegionData(gzipBytes(t, invV4)); err == nil {
		t.Error("expected error for inverted v4 range")
	}

	// Overlapping/unsorted IPv4 ranges.
	unsortedV4 := make([]byte, 7+2+4+16+4+4)
	copy(unsortedV4, "TXRT\x01\x00\x01\x00\x56")
	binary.BigEndian.PutUint32(unsortedV4[9:13], 2)
	binary.BigEndian.PutUint32(unsortedV4[13:17], 10)
	binary.BigEndian.PutUint32(unsortedV4[17:21], 20)
	binary.BigEndian.PutUint32(unsortedV4[21:25], 20) // overlaps previous end
	binary.BigEndian.PutUint32(unsortedV4[25:29], 30)
	if _, err := DecodeRegionData(gzipBytes(t, unsortedV4)); err == nil {
		t.Error("expected error for overlapping v4 ranges")
	}

	// Inverted IPv6 range (Start > End).
	invV6 := make([]byte, 7+2+4+4+32+4)
	copy(invV6, "TXRT\x01\x00\x01\x00\x56")
	binary.BigEndian.PutUint32(invV6[13:17], 1)
	invV6[17+15] = 2 // start = ::2
	invV6[33+15] = 1 // end   = ::1
	if _, err := DecodeRegionData(gzipBytes(t, invV6)); err == nil {
		t.Error("expected error for inverted v6 range")
	}

	// Unsorted IPv6 ranges.
	unsortedV6 := make([]byte, 7+2+4+4+64+4)
	copy(unsortedV6, "TXRT\x01\x00\x01\x00\x56")
	binary.BigEndian.PutUint32(unsortedV6[13:17], 2)
	unsortedV6[17+15] = 5 // start0 = ::5
	unsortedV6[33+15] = 8 // end0   = ::8
	unsortedV6[49+15] = 7 // start1 = ::7 (overlaps)
	unsortedV6[65+15] = 9 // end1   = ::9
	if _, err := DecodeRegionData(gzipBytes(t, unsortedV6)); err == nil {
		t.Error("expected error for overlapping v6 ranges")
	}

	// Non-canonical (unsorted + empty lines) domain blob still decodes and matches.
	nonCanon := make([]byte, 7+2+4+4+4)
	copy(nonCanon, "TXRT\x01\x00\x01\x00\x56")
	rawDoms := []byte("zeta.org\n\nalpha.com\nalpha.com\n")
	binary.BigEndian.PutUint32(nonCanon[17:21], uint32(len(rawDoms)))
	nonCanon = append(nonCanon, rawDoms...)
	d, err := DecodeRegionData(gzipBytes(t, nonCanon))
	if err != nil {
		t.Fatalf("DecodeRegionData non-canonical domains: %v", err)
	}
	if !d.MatchDomain(0x56, "sub.alpha.com") || !d.MatchDomain(0x56, "zeta.org") {
		t.Error("non-canonical domain index failed to match expected domains")
	}
}

func TestRouterMatchModesAndSpecialTargets(t *testing.T) {
	t.Parallel()
	data := makeTestData(t)

	// Targets that must always resolve identically regardless of policy mode.
	always := []struct {
		host string
		want Action
	}{
		{"", ActionDirect},
		{"   ", ActionDirect},
		{"alice.tunn", ActionNode},
		{"ALICE.TUNN.", ActionNode},
		{"stun.cloudflare.com", ActionDirect},
		{"stun.chat.bilibili.com", ActionDirect},
		{"stun.miwifi.com", ActionDirect},
		{"localhost", ActionDirect},
		{"api.localhost", ActionDirect},
		{"printer.local", ActionDirect},
		{"router.lan", ActionDirect},
		{"nas.home.arpa", ActionDirect},
		{"127.0.0.1", ActionDirect},
		{"::1", ActionDirect},
		{"[::1]", ActionDirect},
		{"10.0.0.1", ActionDirect},
		{"172.16.0.1", ActionDirect},
		{"192.168.1.1", ActionDirect},
		{"100.64.0.1", ActionDirect},         // CGNAT
		{"fc00::1", ActionDirect},            // ULA
		{"fd12:3456::1", ActionDirect},       // ULA
		{"fe80::1", ActionDirect},            // link-local
		{"fe80::1%en0", ActionDirect},        // zone ID
		{"[fe80::1%en0]", ActionDirect},      // bracketed zone ID
		{"::ffff:192.168.1.1", ActionDirect}, // 4-in-6 private
		{"::ffff:127.0.0.1", ActionDirect},   // 4-in-6 loopback
		{"169.254.1.1", ActionDirect},        // link-local v4
		{"198.18.0.1", ActionDirect},         // benchmarking
		{"0.0.0.1", ActionDirect},            // RFC 1122 "this network"
		{"192.0.0.1", ActionDirect},          // RFC 6890 IETF protocol assignments
		{"192.88.99.1", ActionDirect},        // RFC 7526 deprecated 6to4 relay
		{"240.0.0.1", ActionDirect},          // RFC 1112 reserved
		{"255.255.255.255", ActionDirect},    // limited broadcast
		{"2002::1", ActionDirect},            // 6to4
		{"2001::1", ActionDirect},            // Teredo
		{"2001:2::1", ActionDirect},          // IPv6 benchmarking
		{"2001:10::1", ActionDirect},         // ORCHID
		{"2001:20::1", ActionDirect},         // ORCHIDv2
		{"100::1", ActionDirect},             // outside 2000::/3
	}

	policies := []Policy{
		{Mode: ModeAll},
		{Mode: ModeBypass, Code: 0x56},
		{Mode: ModeOnly, Code: 0x56},
		{Mode: ModeBypass, Code: 0x99}, // unknown code
		{Mode: ModeOnly, Code: 0x99},   // unknown code
	}
	for _, p := range policies {
		r := NewWithData(p, data)
		for _, tc := range always {
			if got := r.Match(tc.host); got != tc.want {
				t.Errorf("policy=%v Match(%q) = %v, want %v", p, tc.host, got, tc.want)
			}
		}
	}

	// Bare suffixes without a leading label must not falsely match .tunn or local suffixes.
	rAll := NewWithData(Policy{Mode: ModeAll}, data)
	for _, bare := range []string{".tunn", "..tunn", ".local", ".lan", ".localhost", ".home.arpa", ".tunn.sh"} {
		if got := rAll.Match(bare); got != ActionExit {
			t.Errorf("ModeAll Match(%q) = %v, want ActionExit (not node/local suffix)", bare, got)
		}
	}

	// Mode-dependent public IP and domain targets.
	matrix := []struct {
		host      string
		all       Action
		bypass56  Action
		only56    Action
		bypassUnk Action
		onlyUnk   Action
	}{
		{"1.2.3.4", ActionExit, ActionDirect, ActionExit, ActionExit, ActionDirect},
		{"[::ffff:1.2.3.4]", ActionExit, ActionDirect, ActionExit, ActionExit, ActionDirect},
		{"8.8.8.8", ActionExit, ActionExit, ActionDirect, ActionExit, ActionDirect},
		{"[2400:3200::1]", ActionExit, ActionDirect, ActionExit, ActionExit, ActionDirect},
		{"2001:4860:4860::8888", ActionExit, ActionExit, ActionDirect, ActionExit, ActionDirect},
		{"sub.example.com", ActionExit, ActionDirect, ActionExit, ActionExit, ActionDirect},
		{"notexample.com", ActionExit, ActionExit, ActionDirect, ActionExit, ActionDirect},
		{"site.tld", ActionExit, ActionDirect, ActionExit, ActionExit, ActionDirect},
	}

	rBypass56 := NewWithData(Policy{Mode: ModeBypass, Code: 0x56}, data)
	rOnly56 := NewWithData(Policy{Mode: ModeOnly, Code: 0x56}, data)
	rBypassUnk := NewWithData(Policy{Mode: ModeBypass, Code: 0x99}, data)
	rOnlyUnk := NewWithData(Policy{Mode: ModeOnly, Code: 0x99}, data)

	for _, tc := range matrix {
		if got := rAll.Match(tc.host); got != tc.all {
			t.Errorf("ModeAll Match(%q) = %v, want %v", tc.host, got, tc.all)
		}
		if got := rBypass56.Match(tc.host); got != tc.bypass56 {
			t.Errorf("ModeBypass(0x56) Match(%q) = %v, want %v", tc.host, got, tc.bypass56)
		}
		if got := rOnly56.Match(tc.host); got != tc.only56 {
			t.Errorf("ModeOnly(0x56) Match(%q) = %v, want %v", tc.host, got, tc.only56)
		}
		if got := rBypassUnk.Match(tc.host); got != tc.bypassUnk {
			t.Errorf("ModeBypass(0x99) Match(%q) = %v, want %v", tc.host, got, tc.bypassUnk)
		}
		if got := rOnlyUnk.Match(tc.host); got != tc.onlyUnk {
			t.Errorf("ModeOnly(0x99) Match(%q) = %v, want %v", tc.host, got, tc.onlyUnk)
		}
	}
}

func TestRouterConcurrentSetPolicyAndMatch(t *testing.T) {
	t.Parallel()
	data := makeTestData(t)
	r := NewWithData(Policy{Mode: ModeAll}, data)

	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				switch (id + j) % 3 {
				case 0:
					r.SetPolicy(Policy{Mode: ModeAll})
				case 1:
					r.SetPolicy(Policy{Mode: ModeBypass, Code: 0x56})
				case 2:
					r.SetPolicy(Policy{Mode: ModeOnly, Code: 0x56})
				}
			}
		}(i)
	}
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = r.Policy()
				_ = r.Match("1.2.3.4")
				_ = r.Match("sub.example.com")
				_ = r.Match("8.8.8.8")
				_ = r.Match("alice.tunn")
			}
		}()
	}
	wg.Wait()
}

func TestEmbeddedRegionsValid(t *testing.T) {
	t.Parallel()
	r := New(Policy{Mode: ModeBypass, Code: 0x56})
	_ = r.Match("8.8.8.8")
	if !embeddedLoaded() {
		t.Fatal("expected embedded region data to be loaded after ModeBypass lookup")
	}

	d, err := loadEmbedded()
	if err != nil {
		t.Fatalf("loadEmbedded: %v", err)
	}
	v4, v6, doms, ok := d.BucketStats(0x56)
	if !ok {
		t.Fatal("embedded region data missing bucket 0x56")
	}
	if v4 == 0 || v6 == 0 || doms == 0 {
		t.Fatalf("bucket 0x56 has empty sections: v4=%d v6=%d domains=%d", v4, v6, doms)
	}
}

func TestSTUNAndCustomDirectHostsAlwaysDirect(t *testing.T) {
	t.Parallel()
	r := New(Policy{Mode: ModeAll})

	for _, host := range []string{
		"stun.cloudflare.com",
		"stun.chat.bilibili.com",
		"stun.miwifi.com",
	} {
		if got := r.Match(host); got != ActionDirect {
			t.Errorf("Match(%q) under ModeAll = %v, want ActionDirect", host, got)
		}
	}
	for _, host := range []string{
		"tunn.sh",
		"app.tunn.sh",
	} {
		if got := r.Match(host); got != ActionExit {
			t.Errorf("Match(%q) under ModeAll = %v, want ActionExit", host, got)
		}
	}

	if got := r.Match("relay.selfhosted.example"); got != ActionExit {
		t.Fatalf("before SetDirectHosts: Match = %v, want ActionExit", got)
	}
	r.SetDirectHosts([]string{"relay.selfhosted.example."})
	if got := r.Match("RELAY.SELFHOSTED.EXAMPLE"); got != ActionDirect {
		t.Fatalf("after SetDirectHosts: Match = %v, want ActionDirect", got)
	}
	r.SetDirectHosts(nil)
	if got := r.Match("relay.selfhosted.example"); got != ActionExit {
		t.Fatalf("after clearing SetDirectHosts: Match = %v, want ActionExit", got)
	}
}

// Not parallel: calls testing.AllocsPerRun.
func TestRouterMatchDomainZeroAllocs(t *testing.T) {
	r := New(Policy{Mode: ModeAll})
	r.SetDirectHosts([]string{"relay.example.com"})

	// Warmup
	if got := r.Match("api.example.com"); got != ActionExit {
		t.Fatalf(`warmup Match("api.example.com") = %v, want ActionExit`, got)
	}

	var sink Action
	allocs := testing.AllocsPerRun(200, func() {
		sink = r.Match("api.example.com")
	})
	if sink != ActionExit {
		t.Fatalf(`Match("api.example.com") = %v, want ActionExit`, sink)
	}
	if allocs != 0 {
		t.Fatalf(`Router.Match("api.example.com") allocs/run = %.2f, want 0`, allocs)
	}
}

func TestIPv4OnlyArpaAlwaysDirect(t *testing.T) {
	t.Parallel()

	policies := []Policy{
		{Mode: ModeAll},
		{Mode: ModeBypass, Code: 86},
		{Mode: ModeOnly, Code: 86},
	}
	for _, pol := range policies {
		r := NewWithData(pol, makeTestData(t))
		for _, host := range []string{"ipv4only.arpa", "ipv4only.arpa.", "IPV4ONLY.ARPA", "  Ipv4Only.Arpa. "} {
			if got := r.Match(host); got != ActionDirect {
				t.Errorf("policy=%s Match(%q) = %v, want ActionDirect", pol, host, got)
			}
		}
	}
}
