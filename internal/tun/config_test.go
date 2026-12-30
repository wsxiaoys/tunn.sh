package tun

import (
	"encoding/binary"
	"net/netip"
	"slices"
	"testing"

	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
)

func TestTCPCopyBufferPoolSize(t *testing.T) {
	t.Parallel()

	t.Run("default", func(t *testing.T) {
		h := newTestHarness(t, Config{})
		bp := h.engine.tcpCopyBufPool.Get().(*[]byte)
		defer h.engine.tcpCopyBufPool.Put(bp)
		if got := len(*bp); got != DefaultTCPCopyBufferSize {
			t.Fatalf("default tcpCopyBufPool size = %d, want %d", got, DefaultTCPCopyBufferSize)
		}
	})

	t.Run("custom", func(t *testing.T) {
		const want = 16 << 10
		h := newTestHarness(t, Config{TCPCopyBufferSize: want})
		bp := h.engine.tcpCopyBufPool.Get().(*[]byte)
		defer h.engine.tcpCopyBufPool.Put(bp)
		if got := len(*bp); got != want {
			t.Fatalf("custom tcpCopyBufPool size = %d, want %d", got, want)
		}
	})
}

func TestTCPBufferMaxSizeRange(t *testing.T) {
	t.Parallel()

	t.Run("zero_uses_default_max", func(t *testing.T) {
		h := newTestHarness(t, Config{
			TCPReceiveBufferSize: 64 << 10,
			TCPSendBufferSize:    64 << 10,
		})
		var rcv tcpip.TCPReceiveBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &rcv); err != nil {
			t.Fatalf("get rcv range: %s", err)
		}
		if rcv.Default != 64<<10 || rcv.Max != 2<<20 {
			t.Fatalf("rcv range = %+v, want Default=%d Max=%d", rcv, 64<<10, 2<<20)
		}
		var snd tcpip.TCPSendBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &snd); err != nil {
			t.Fatalf("get snd range: %s", err)
		}
		if snd.Default != 64<<10 || snd.Max != 2<<20 {
			t.Fatalf("snd range = %+v, want Default=%d Max=%d", snd, 64<<10, 2<<20)
		}
	})

	t.Run("explicit_max", func(t *testing.T) {
		h := newTestHarness(t, Config{
			TCPReceiveBufferSize:    64 << 10,
			TCPReceiveBufferMaxSize: 512 << 10,
			TCPSendBufferSize:       64 << 10,
			TCPSendBufferMaxSize:    512 << 10,
		})
		var rcv tcpip.TCPReceiveBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &rcv); err != nil {
			t.Fatalf("get rcv range: %s", err)
		}
		if rcv.Default != 64<<10 || rcv.Max != 512<<10 {
			t.Fatalf("rcv range = %+v, want Default=%d Max=%d", rcv, 64<<10, 512<<10)
		}
		var snd tcpip.TCPSendBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &snd); err != nil {
			t.Fatalf("get snd range: %s", err)
		}
		if snd.Default != 64<<10 || snd.Max != 512<<10 {
			t.Fatalf("snd range = %+v, want Default=%d Max=%d", snd, 64<<10, 512<<10)
		}
	})

	t.Run("clamped_to_default", func(t *testing.T) {
		h := newTestHarness(t, Config{
			TCPReceiveBufferSize:    64 << 10,
			TCPReceiveBufferMaxSize: 16 << 10,
			TCPSendBufferSize:       64 << 10,
			TCPSendBufferMaxSize:    16 << 10,
		})
		var rcv tcpip.TCPReceiveBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &rcv); err != nil {
			t.Fatalf("get rcv range: %s", err)
		}
		if rcv.Default != 64<<10 || rcv.Max != 64<<10 {
			t.Fatalf("rcv range = %+v, want Default=%d Max=%d", rcv, 64<<10, 64<<10)
		}
		var snd tcpip.TCPSendBufferSizeRangeOption
		if err := h.engine.stack.TransportProtocolOption(tcp.ProtocolNumber, &snd); err != nil {
			t.Fatalf("get snd range: %s", err)
		}
		if snd.Default != 64<<10 || snd.Max != 64<<10 {
			t.Fatalf("snd range = %+v, want Default=%d Max=%d", snd, 64<<10, 64<<10)
		}
	})
}

func TestDefaultNetworkConfig(t *testing.T) {
	t.Parallel()

	def := DefaultNetworkConfig(0)
	if def.MTU != DefaultMTU {
		t.Fatalf("default MTU = %d, want %d", def.MTU, DefaultMTU)
	}
	if def.LocalAddress != netip.MustParseAddr("198.18.0.2") {
		t.Fatalf("LocalAddress = %v, want 198.18.0.2", def.LocalAddress)
	}
	if def.PrefixLength != 15 {
		t.Fatalf("PrefixLength = %d, want 15", def.PrefixLength)
	}
	if def.SubnetMask != netip.MustParseAddr("255.254.0.0") {
		t.Fatalf("SubnetMask = %v, want 255.254.0.0", def.SubnetMask)
	}
	if def.DNSAddress != netip.MustParseAddr("198.18.0.1") {
		t.Fatalf("DNSAddress = %v, want 198.18.0.1", def.DNSAddress)
	}

	wantExcluded := []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"127.0.0.0/8",
		"169.254.0.0/16",
	}
	gotExcluded := make([]string, len(def.ExcludedIPv4CIDRs))
	for i, p := range def.ExcludedIPv4CIDRs {
		gotExcluded[i] = p.String()
	}
	if !slices.Equal(gotExcluded, wantExcluded) {
		t.Fatalf("ExcludedIPv4CIDRs = %v, want %v", gotExcluded, wantExcluded)
	}

	// Exact byte-for-byte match against Android TunnVpnService.computeIncludedIpv4Routes.
	wantIncluded := []string{
		"0.0.0.0/5",
		"8.0.0.0/7",
		"11.0.0.0/8",
		"12.0.0.0/6",
		"16.0.0.0/4",
		"32.0.0.0/3",
		"64.0.0.0/3",
		"96.0.0.0/4",
		"112.0.0.0/5",
		"120.0.0.0/6",
		"124.0.0.0/7",
		"126.0.0.0/8",
		"128.0.0.0/3",
		"160.0.0.0/5",
		"168.0.0.0/8",
		"169.0.0.0/9",
		"169.128.0.0/10",
		"169.192.0.0/11",
		"169.224.0.0/12",
		"169.240.0.0/13",
		"169.248.0.0/14",
		"169.252.0.0/15",
		"169.255.0.0/16",
		"170.0.0.0/7",
		"172.0.0.0/12",
		"172.32.0.0/11",
		"172.64.0.0/10",
		"172.128.0.0/9",
		"173.0.0.0/8",
		"174.0.0.0/7",
		"176.0.0.0/4",
		"192.0.0.0/9",
		"192.128.0.0/11",
		"192.160.0.0/13",
		"192.169.0.0/16",
		"192.170.0.0/15",
		"192.172.0.0/14",
		"192.176.0.0/12",
		"192.192.0.0/10",
		"193.0.0.0/8",
		"194.0.0.0/7",
		"196.0.0.0/6",
		"200.0.0.0/5",
		"208.0.0.0/4",
		"224.0.0.0/3",
	}
	gotIncluded := make([]string, len(def.IncludedIPv4CIDRs))
	for i, p := range def.IncludedIPv4CIDRs {
		gotIncluded[i] = p.String()
	}
	if !slices.Equal(gotIncluded, wantIncluded) {
		t.Fatalf("IncludedIPv4CIDRs mismatch:\n got: %v\nwant: %v", gotIncluded, wantIncluded)
	}

	iosCfg := DefaultNetworkConfig(4064)
	if iosCfg.MTU != 4064 {
		t.Fatalf("iosCfg.MTU = %d, want 4064", iosCfg.MTU)
	}
	// Verify returned ExcludedIPv4CIDRs slice is defensive copy (mutating does not affect future calls).
	def.ExcludedIPv4CIDRs[0] = netip.MustParsePrefix("1.2.3.4/32")
	if DefaultNetworkConfig(0).ExcludedIPv4CIDRs[0].String() != "10.0.0.0/8" {
		t.Fatal("DefaultNetworkConfig returned aliased ExcludedIPv4CIDRs slice")
	}
}

func TestComputeIncludedIPv4CIDRsPartitionAndEdgeCases(t *testing.T) {
	t.Parallel()

	excluded := DefaultExcludedIPv4CIDRs()
	included := ComputeIncludedIPv4CIDRs(excluded)

	containsAny := func(prefixes []netip.Prefix, ipStr string) bool {
		ip := netip.MustParseAddr(ipStr)
		for _, p := range prefixes {
			if p.Contains(ip) {
				return true
			}
		}
		return false
	}

	for _, ip := range []string{
		"10.0.0.0", "10.0.0.1", "10.255.255.255",
		"127.0.0.0", "127.0.0.1", "127.255.255.255",
		"169.254.0.0", "169.254.1.1", "169.254.255.255",
		"172.16.0.0", "172.20.1.5", "172.31.255.255",
		"192.168.0.0", "192.168.1.1", "192.168.255.255",
	} {
		if containsAny(included, ip) {
			t.Errorf("expected %s to be excluded", ip)
		}
	}

	for _, ip := range []string{
		"0.0.0.0", "1.1.1.1", "8.8.8.8",
		"9.255.255.255", "11.0.0.0",
		"126.255.255.255", "128.0.0.0",
		"169.253.255.255", "169.255.0.0",
		"172.15.255.255", "172.32.0.0",
		"192.167.255.255", "192.169.0.0",
		"198.18.0.1", "198.18.0.2", "198.19.255.254",
		"255.255.255.255",
	} {
		if !containsAny(included, ip) {
			t.Errorf("expected %s to be included", ip)
		}
	}

	// Union of included + excluded must partition [0, 0xFFFFFFFF] with zero gaps/overlaps.
	type iv struct{ start, end uint64 }
	all := make([]iv, 0, len(included)+len(excluded))
	for _, p := range append(slices.Clone(included), excluded...) {
		if p != p.Masked() {
			t.Fatalf("non-canonical CIDR %v", p)
		}
		b := p.Addr().As4()
		base := uint64(binary.BigEndian.Uint32(b[:]))
		size := uint64(1) << uint(32-p.Bits())
		if base%size != 0 {
			t.Fatalf("unaligned CIDR %v", p)
		}
		all = append(all, iv{base, base + size - 1})
	}
	slices.SortFunc(all, func(a, b iv) int {
		if a.start < b.start {
			return -1
		}
		if a.start > b.start {
			return 1
		}
		return 0
	})
	var cursor uint64
	for _, r := range all {
		if r.start != cursor {
			t.Fatalf("gap or overlap at %d: got start %d", cursor, r.start)
		}
		cursor = r.end + 1
	}
	if cursor != 1<<32 {
		t.Fatalf("union ended at %d, want %d", cursor, uint64(1)<<32)
	}

	// Edge cases.
	if got := ComputeIncludedIPv4CIDRs(nil); len(got) != 1 || got[0].String() != "0.0.0.0/0" {
		t.Fatalf("ComputeIncludedIPv4CIDRs(nil) = %v, want [0.0.0.0/0]", got)
	}
	if got := ComputeIncludedIPv4CIDRs([]netip.Prefix{netip.MustParsePrefix("0.0.0.0/0")}); got == nil || len(got) != 0 {
		t.Fatalf("ComputeIncludedIPv4CIDRs(0.0.0.0/0) = %#v, want non-nil empty slice", got)
	}
	// Overlapping, adjacent, unmasked, and non-IPv4 inputs.
	merged := ComputeIncludedIPv4CIDRs([]netip.Prefix{
		netip.MustParsePrefix("fe80::/10"),
		{},
		netip.MustParsePrefix("128.0.0.5/1"),
		netip.MustParsePrefix("0.0.0.1/2"),
		netip.MustParsePrefix("64.0.0.0/2"),
	})
	if len(merged) != 0 {
		t.Fatalf("ComputeIncludedIPv4CIDRs(full cover via overlapping pieces) = %v, want []", merged)
	}
}

func TestIPv4SubnetMask(t *testing.T) {
	t.Parallel()
	cases := []struct {
		bits int
		want string
	}{
		{-1, "0.0.0.0"},
		{0, "0.0.0.0"},
		{8, "255.0.0.0"},
		{12, "255.240.0.0"},
		{15, "255.254.0.0"},
		{16, "255.255.0.0"},
		{24, "255.255.255.0"},
		{32, "255.255.255.255"},
		{33, "255.255.255.255"},
	}
	for _, tc := range cases {
		if got := IPv4SubnetMask(tc.bits).String(); got != tc.want {
			t.Errorf("IPv4SubnetMask(%d) = %q, want %q", tc.bits, got, tc.want)
		}
	}
}
