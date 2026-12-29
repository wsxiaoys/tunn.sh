package exit

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
)

func TestUDPFrameRoundTrip(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		target  TargetAddr
		payload []byte
	}{
		{
			name:    "ipv4",
			target:  TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("93.184.216.34"), Port: 5353},
			payload: []byte("hello ipv4 udp"),
		},
		{
			name:    "ipv6",
			target:  TargetAddr{ATYP: AtypIPv6, IP: netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"), Port: 443},
			payload: []byte("hello ipv6 udp"),
		},
		{
			name:    "domain",
			target:  TargetAddr{ATYP: AtypDomain, Domain: "dns.google", Port: 53},
			payload: []byte("hello domain udp"),
		},
		{
			name:    "empty_payload",
			target:  TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53},
			payload: []byte{},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			frags, err := FragmentUDP(0x1234, 0xabcd, tc.target, tc.payload, DefaultUDPMaxDatagramDirect)
			if err != nil {
				t.Fatalf("FragmentUDP: %v", err)
			}
			if len(frags) != 1 {
				t.Fatalf("len(frags) = %d, want 1", len(frags))
			}
			got, err := DecodeUDPFrame(frags[0])
			if err != nil {
				t.Fatalf("DecodeUDPFrame: %v", err)
			}
			if got.SessionID != 0x1234 || got.PacketID != 0xabcd || got.FragTotal != 1 || got.FragID != 0 {
				t.Fatalf("header mismatch: %+v", got)
			}
			if got.Target != tc.target {
				t.Fatalf("target = %+v, want %+v", got.Target, tc.target)
			}
			if !bytes.Equal(got.Payload, tc.payload) {
				t.Fatalf("payload = %q, want %q", got.Payload, tc.payload)
			}
		})
	}
}

func TestDecodeUDPFrameInvalid(t *testing.T) {
	t.Parallel()

	badFrames := [][]byte{
		nil,
		{0, 1, 2},
		// FragTotal = 0
		{0, 1, 0, 2, 0, 0, AtypIPv4, 1, 1, 1, 1, 0, 53},
		// FragTotal = 9 (> MaxUDPFragments)
		{0, 1, 0, 2, 9, 0, AtypIPv4, 1, 1, 1, 1, 0, 53},
		// FragID >= FragTotal
		{0, 1, 0, 2, 2, 2, AtypIPv4, 1, 1, 1, 1, 0, 53},
		// Truncated IPv4
		{0, 1, 0, 2, 1, 0, AtypIPv4, 1, 1, 1},
		// Empty domain
		{0, 1, 0, 2, 1, 0, AtypDomain, 0, 0, 53},
		// Unknown ATYP
		{0, 1, 0, 2, 1, 0, 0x99, 1, 2, 3, 4, 0, 53},
	}
	for i, raw := range badFrames {
		if _, err := DecodeUDPFrame(raw); err == nil {
			t.Errorf("case %d: DecodeUDPFrame(%x) succeeded, want error", i, raw)
		}
	}
	if _, _, err := parseSOCKS5UDPRequest([]byte{0, 0, 0, 0x99, 1, 2, 3, 4, 0, 53}); !errors.Is(err, ErrInvalidUDPFrame) {
		t.Fatalf("parseSOCKS5UDPRequest(bad ATYP) err = %v, want ErrInvalidUDPFrame", err)
	}
	if b, err := EncodeTCPRequest("::ffff:1.2.3.4", 443); err != nil || len(b) != 21 || b[2] != AtypIPv6 {
		t.Fatalf("EncodeTCPRequest(4in6) = (%x, %v), want 21-byte AtypIPv6", b, err)
	}
	if b, err := EncodeTCPRequest("fe80::1%eth0", 80); err != nil || b[2] != AtypDomain {
		t.Fatalf("EncodeTCPRequest(zoned v6) = (%x, %v), want AtypDomain", b, err)
	}
	for _, tc := range [][2]string{{"", "exit: invalid domain length 0"}, {string(bytes.Repeat([]byte("a"), maxDomainLen+1)), "exit: invalid domain length 256"}} {
		if _, err := EncodeTCPRequest(tc[0], 80); err == nil || err.Error() != tc[1] {
			t.Fatalf("EncodeTCPRequest(len=%d) err = %v, want %q", len(tc[0]), err, tc[1])
		}
	}
}

func TestFragmentReassembleRoundTripAndOutOfOrder(t *testing.T) {
	t.Parallel()

	target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("93.184.216.34"), Port: 9999}
	payload := bytes.Repeat([]byte("0123456789abcdef"), 250) // 4000 bytes

	frags, err := FragmentUDP(7, 42, target, payload, DefaultUDPMaxDatagramDirect)
	if err != nil {
		t.Fatalf("FragmentUDP: %v", err)
	}
	if len(frags) < 4 || len(frags) > MaxUDPFragments {
		t.Fatalf("len(frags) = %d, expected 4..%d", len(frags), MaxUDPFragments)
	}
	for i, f := range frags {
		if len(f) > DefaultUDPMaxDatagramDirect {
			t.Fatalf("frag %d len = %d > %d", i, len(f), DefaultUDPMaxDatagramDirect)
		}
	}

	// Deliver in reverse order plus a duplicate fragment.
	r := newUDPReassembler(nil)
	var gotTarget TargetAddr
	var gotPayload []byte
	var ok bool
	for i := len(frags) - 1; i >= 0; i-- {
		df, err := DecodeUDPFrame(frags[i])
		if err != nil {
			t.Fatalf("DecodeUDPFrame(%d): %v", i, err)
		}
		if i == len(frags)-1 {
			// Push twice to test duplicate fragment handling.
			if _, _, done := r.Push(df); done {
				t.Fatal("completed after 1st fragment")
			}
		}
		gotTarget, gotPayload, ok = r.Push(df)
		if i > 0 && ok {
			t.Fatalf("completed early at reverse index %d", i)
		}
	}
	if !ok {
		t.Fatal("reassembly did not complete after all fragments")
	}
	if gotTarget != target {
		t.Fatalf("target = %+v, want %+v", gotTarget, target)
	}
	if !bytes.Equal(gotPayload, payload) {
		t.Fatalf("reassembled payload mismatch (len %d vs %d)", len(gotPayload), len(payload))
	}
	if r.Len() != 0 {
		t.Fatalf("reassembler Len() = %d, want 0", r.Len())
	}

	// Payload requiring > 8 fragments must fail with ErrDatagramTooLarge.
	huge := make([]byte, DefaultUDPMaxDatagramDirect*MaxUDPFragments+1)
	if _, err := FragmentUDP(7, 43, target, huge, DefaultUDPMaxDatagramDirect); !errors.Is(err, ErrDatagramTooLarge) {
		t.Fatalf("FragmentUDP(huge) = %v, want ErrDatagramTooLarge", err)
	}
}

func TestReassemblerMissingFragmentAndTTLEviction(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	r := newUDPReassembler(func() time.Time { return now })

	target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53}
	payload := bytes.Repeat([]byte("A"), 2500)
	frags, err := FragmentUDP(1, 10, target, payload, 1140)
	if err != nil {
		t.Fatal(err)
	}
	if len(frags) != 3 {
		t.Fatalf("expected 3 fragments, got %d", len(frags))
	}

	// Push fragments 0 and 1 (missing fragment 2).
	for i := 0; i < 2; i++ {
		df, _ := DecodeUDPFrame(frags[i])
		if _, _, ok := r.Push(df); ok {
			t.Fatalf("unexpected completion on frag %d", i)
		}
	}
	if r.Len() != 1 {
		t.Fatalf("Len() = %d, want 1", r.Len())
	}

	// Advance past 1.5s TTL: fragment 2 arriving late must NOT complete the packet.
	now = now.Add(DefaultUDPReassemblyTTL + time.Millisecond)
	df2, _ := DecodeUDPFrame(frags[2])
	if _, _, ok := r.Push(df2); ok {
		t.Fatal("packet completed after TTL expiry")
	}
	// Only the lone late fragment is buffered now; prune after another TTL clears it.
	now = now.Add(DefaultUDPReassemblyTTL + time.Millisecond)
	r.Prune()
	if r.Len() != 0 {
		t.Fatalf("Len() after prune = %d, want 0", r.Len())
	}
}

func TestReassemblerPacketIDWrapAndInFlightCap(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	r := newUDPReassembler(func() time.Time { return now })

	target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("8.8.8.8"), Port: 53}
	payload := bytes.Repeat([]byte("B"), 1500) // 2 fragments at max=1140

	// Start MaxUDPReassemblyInFlight+1 incomplete packets across uint16
	// wraparound: 65534, 65535, 0, 1, ... so 65534 must be evicted when the
	// last packet arrives.
	ids := make([]uint16, MaxUDPReassemblyInFlight+1)
	for i := range ids {
		ids[i] = uint16(65534 + i)
	}
	allFrags := make(map[uint16][][]byte, len(ids))
	for _, id := range ids {
		frags, err := FragmentUDP(1, id, target, payload, 1140)
		if err != nil {
			t.Fatal(err)
		}
		allFrags[id] = frags
		df0, _ := DecodeUDPFrame(frags[0])
		if _, _, ok := r.Push(df0); ok {
			t.Fatalf("packet %d completed on frag 0", id)
		}
	}
	if r.Len() != MaxUDPReassemblyInFlight {
		t.Fatalf("Len() = %d, want %d", r.Len(), MaxUDPReassemblyInFlight)
	}

	// Completing evicted packet 65534 must NOT succeed (all-or-nothing).
	dfEvicted, _ := DecodeUDPFrame(allFrags[65534][1])
	if _, _, ok := r.Push(dfEvicted); ok {
		t.Fatal("evicted packet 65534 unexpectedly completed")
	}

	// Remaining packets (ids[2:] since pushing 65534's frag 1 evicted 65535) must complete.
	for _, id := range ids[2:] {
		df1, _ := DecodeUDPFrame(allFrags[id][1])
		_, got, ok := r.Push(df1)
		if !ok {
			t.Fatalf("packet %d failed to complete", id)
		}
		if !bytes.Equal(got, payload) {
			t.Fatalf("packet %d payload mismatch", id)
		}
	}
}

func TestReassemblerOutOfOrder32PacketsAndByteCap(t *testing.T) {
	t.Parallel()

	t.Run("32_out_of_order_no_domino_eviction", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(1_700_000_000, 0)
		r := newUDPReassembler(func() time.Time { return now })
		target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 443}

		const count = 32
		payloads := make([][]byte, count)
		allFrags := make([][][]byte, count)
		for i := 0; i < count; i++ {
			payloads[i] = bytes.Repeat([]byte{byte('a' + (i % 26))}, 2400)
			frags, err := FragmentUDP(1, uint16(i), target, payloads[i], 1140)
			if err != nil {
				t.Fatal(err)
			}
			if len(frags) < 3 {
				t.Fatalf("expected >= 3 frags, got %d", len(frags))
			}
			allFrags[i] = frags
		}

		// Deliver frag 0 of all 32 packets first, then frag 2, then frag 1 in reverse.
		for i := 0; i < count; i++ {
			df, _ := DecodeUDPFrame(allFrags[i][0])
			if _, _, ok := r.Push(df); ok {
				t.Fatalf("packet %d completed early on frag 0", i)
			}
		}
		if r.Len() != count {
			t.Fatalf("Len() = %d, want %d", r.Len(), count)
		}
		for i := count - 1; i >= 0; i-- {
			df, _ := DecodeUDPFrame(allFrags[i][2])
			if _, _, ok := r.Push(df); ok {
				t.Fatalf("packet %d completed early on frag 2", i)
			}
		}
		for i := count - 1; i >= 0; i-- {
			df, _ := DecodeUDPFrame(allFrags[i][1])
			_, got, ok := r.Push(df)
			if !ok {
				t.Fatalf("packet %d evicted under 32-packet reordering", i)
			}
			if !bytes.Equal(got, payloads[i]) {
				t.Fatalf("packet %d payload mismatch", i)
			}
		}
		if r.Len() != 0 || r.BufferedBytes() != 0 {
			t.Fatalf("after drain Len=%d BufferedBytes=%d, want 0, 0", r.Len(), r.BufferedBytes())
		}
	})

	t.Run("byte_cap_evicts_oldest", func(t *testing.T) {
		t.Parallel()
		now := time.Unix(1_700_000_000, 0)
		r := newUDPReassembler(func() time.Time { return now })
		r.maxBytes = 3000 // small cap for deterministic eviction test
		target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 443}
		payload := bytes.Repeat([]byte("Z"), 2000) // frag 0 is ~1127B

		for id := uint16(1); id <= 5; id++ {
			frags, err := FragmentUDP(1, id, target, payload, 1140)
			if err != nil {
				t.Fatal(err)
			}
			df0, _ := DecodeUDPFrame(frags[0])
			_, _, _ = r.Push(df0)
			if r.BufferedBytes() > r.maxBytes {
				t.Fatalf("BufferedBytes %d exceeded maxBytes %d", r.BufferedBytes(), r.maxBytes)
			}
		}
		if r.Len() >= 5 {
			t.Fatalf("expected byte cap eviction, got Len=%d", r.Len())
		}
	})
}

func TestDatagramSenderUpwardMTUProbing(t *testing.T) {
	t.Parallel()

	target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("93.184.216.34"), Port: 443}
	var seq atomic.Uint32
	nextID := func() uint16 { return uint16(seq.Add(1) - 1) }

	t.Run("single_unfragmented_datagram_for_1280_to_1350_on_1500b_path", func(t *testing.T) {
		t.Parallel()
		mc := &mockDatagramConn{maxSize: 1410}
		sender := newDatagramSender(mc, DefaultUDPMaxDatagramDirect)

		for _, sz := range []int{1280, 1350} {
			mc.mu.Lock()
			mc.sent = nil
			mc.mu.Unlock()

			payload := bytes.Repeat([]byte("Q"), sz)
			if err := sender.Send(1, nextID, target, payload); err != nil {
				t.Fatalf("Send(%dB): %v", sz, err)
			}
			mc.mu.Lock()
			sent := append([][]byte(nil), mc.sent...)
			mc.mu.Unlock()
			if len(sent) != 1 {
				t.Fatalf("Send(%dB) emitted %d datagrams, want 1 unfragmented datagram", sz, len(sent))
			}
			df, err := DecodeUDPFrame(sent[0])
			if err != nil {
				t.Fatal(err)
			}
			if df.FragTotal != 1 || !bytes.Equal(df.Payload, payload) {
				t.Fatalf("Send(%dB) frame FragTotal=%d len=%d", sz, df.FragTotal, len(df.Payload))
			}
		}
		if sender.MaxSize() < 1350+udpFramePrefixLen+7 {
			t.Fatalf("MaxSize() = %d, expected >= %d", sender.MaxSize(), 1350+udpFramePrefixLen+7)
		}
	})

	t.Run("backoff_on_capped_pmtu_then_grows_after_dplpmtud", func(t *testing.T) {
		t.Parallel()
		var nowMu sync.Mutex
		curNow := time.Unix(1_700_000_000, 0)
		nowFn := func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return curNow
		}
		advance := func(d time.Duration) {
			nowMu.Lock()
			curNow = curNow.Add(d)
			nowMu.Unlock()
		}

		// Initial path supports 1230B (before DPLPMTUD raises to 1410B).
		mc := &mockDatagramConn{maxSize: 1230}
		sender := newDatagramSenderWithClock(mc, DefaultUDPMaxDatagramDirect, nowFn)
		payload := bytes.Repeat([]byte("H"), 1350)

		// 1st send probes 1363B -> DatagramTooLargeError{1230} -> raises maxSize
		// from 1140 to 1230 and retries in 2 fragments.
		if err := sender.Send(1, nextID, target, payload); err != nil {
			t.Fatalf("1st Send: %v", err)
		}
		if sender.MaxSize() != 1230 {
			t.Fatalf("MaxSize after partial probe = %d, want 1230", sender.MaxSize())
		}
		if len(mc.sent) != 2 {
			t.Fatalf("1st Send emitted %d frags, want 2", len(mc.sent))
		}
		callsAfter1 := mc.calls

		// 2nd send immediately (within cooldown) must NOT re-probe (no extra failed call).
		mc.sent = nil
		if err := sender.Send(1, nextID, target, payload); err != nil {
			t.Fatalf("2nd Send: %v", err)
		}
		if len(mc.sent) != 2 || mc.calls-callsAfter1 != 2 {
			t.Fatalf("2nd Send during cooldown: sent=%d calls=%d, want 2, 2", len(mc.sent), mc.calls-callsAfter1)
		}

		// DPLPMTUD raises path MTU to 1410B; advance past backoff cooldown.
		mc.maxSize = 1410
		advance(defaultUDPProbeInitialBackoff + time.Millisecond)
		mc.sent = nil
		if err := sender.Send(1, nextID, target, payload); err != nil {
			t.Fatalf("3rd Send after DPLPMTUD: %v", err)
		}
		if len(mc.sent) != 1 {
			t.Fatalf("3rd Send emitted %d datagrams, want 1 unfragmented", len(mc.sent))
		}
		if sender.MaxSize() != 1350+udpFramePrefixLen+7 {
			t.Fatalf("MaxSize after DPLPMTUD = %d, want %d", sender.MaxSize(), 1350+udpFramePrefixLen+7)
		}

		// Path MTU shrinks later -> shrinks safely without breaking delivery.
		mc.maxSize = 900
		mc.sent = nil
		if err := sender.Send(1, nextID, target, payload); err != nil {
			t.Fatalf("4th Send after shrink: %v", err)
		}
		if sender.MaxSize() != 900 {
			t.Fatalf("MaxSize after shrink = %d, want 900", sender.MaxSize())
		}
		if len(mc.sent) != 2 {
			t.Fatalf("4th Send emitted %d frags, want 2", len(mc.sent))
		}
	})
}

type mockDatagramConn struct {
	mu      sync.Mutex
	maxSize int64 // <= 0 simulates DatagramTooLargeError{MaxDatagramPayloadSize: maxSize}
	sent    [][]byte
	calls   int
	failAll bool // if true, always return DatagramTooLargeError with decreasing maxSize
	failErr error
}

func (m *mockDatagramConn) SendDatagram(p []byte) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.failErr != nil {
		return m.failErr
	}
	if m.failAll {
		return &quic.DatagramTooLargeError{MaxDatagramPayloadSize: int64(len(p) - 10)}
	}
	if int64(len(p)) > m.maxSize {
		return &quic.DatagramTooLargeError{MaxDatagramPayloadSize: m.maxSize}
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	m.sent = append(m.sent, cp)
	return nil
}

func TestDatagramSenderAdaptiveMTU(t *testing.T) {
	t.Parallel()

	if got := InitialMaxDatagramSize("direct"); got != DefaultUDPMaxDatagramDirect {
		t.Fatalf("InitialMaxDatagramSize(direct) = %d, want %d", got, DefaultUDPMaxDatagramDirect)
	}
	if got := InitialMaxDatagramSize("direct-wan"); got != DefaultUDPMaxDatagramDirect {
		t.Fatalf("InitialMaxDatagramSize(direct-wan) = %d, want %d", got, DefaultUDPMaxDatagramDirect)
	}

	target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("93.184.216.34"), Port: 8080}
	var seq atomic.Uint32
	nextID := func() uint16 { return uint16(seq.Add(1) - 1) }

	t.Run("shrink_and_retry_once", func(t *testing.T) {
		t.Parallel()
		mc := &mockDatagramConn{maxSize: 600}
		sender := newDatagramSender(mc, DefaultUDPMaxDatagramDirect)
		payload := bytes.Repeat([]byte("X"), 1000)

		if err := sender.Send(1, nextID, target, payload); err != nil {
			t.Fatalf("Send: %v", err)
		}
		if sender.MaxSize() != 600 {
			t.Fatalf("MaxSize() = %d, want 600", sender.MaxSize())
		}
		if len(mc.sent) != 2 {
			t.Fatalf("sent %d frags, want 2", len(mc.sent))
		}
		// Reassemble sent fragments to verify payload integrity.
		r := newUDPReassembler(nil)
		var out []byte
		var ok bool
		for _, raw := range mc.sent {
			df, err := DecodeUDPFrame(raw)
			if err != nil {
				t.Fatal(err)
			}
			_, out, ok = r.Push(df)
		}
		if !ok || !bytes.Equal(out, payload) {
			t.Fatalf("reassembled mismatch: ok=%v len=%d", ok, len(out))
		}
	})

	t.Run("zero_max_unsupported_no_loop", func(t *testing.T) {
		t.Parallel()
		mc := &mockDatagramConn{maxSize: 0}
		sender := newDatagramSender(mc, DefaultUDPMaxDatagramDirect)

		if err := sender.Send(1, nextID, target, []byte("hi")); !errors.Is(err, ErrDatagramsUnsupported) {
			t.Fatalf("Send(max=0) = %v, want ErrDatagramsUnsupported", err)
		}
		if mc.calls != 1 {
			t.Fatalf("SendDatagram called %d times, want 1 (no loop)", mc.calls)
		}
		if !sender.Unsupported() {
			t.Fatal("sender.Unsupported() = false, want true")
		}
		// Subsequent call must fail fast without touching SendDatagram.
		if err := sender.Send(1, nextID, target, []byte("hi2")); !errors.Is(err, ErrDatagramsUnsupported) {
			t.Fatalf("2nd Send = %v, want ErrDatagramsUnsupported", err)
		}
		if mc.calls != 1 {
			t.Fatalf("SendDatagram called %d times on 2nd send, want 1", mc.calls)
		}
	})

	t.Run("floor_guard_and_single_retry_cap", func(t *testing.T) {
		t.Parallel()
		mc := &mockDatagramConn{failAll: true}
		sender := newDatagramSender(mc, DefaultUDPMaxDatagramDirect)
		payload := bytes.Repeat([]byte("Y"), 1000)

		var tooLarge *quic.DatagramTooLargeError
		err := sender.Send(1, nextID, target, payload)
		if !errors.As(err, &tooLarge) || !errors.Is(err, ErrDatagramTooLarge) {
			t.Fatalf("Send(failAll) = %v, want ErrDatagramTooLarge wrapping *quic.DatagramTooLargeError", err)
		}
		// Initial attempt + at most 1 adaptation retry = 2 SendDatagram calls.
		if mc.calls != 2 {
			t.Fatalf("SendDatagram calls = %d, want 2 (at most one retry)", mc.calls)
		}
	})
}

// redirectUDPPacketConn wraps a real loopback UDPConn so tests can pass a
// strictly public IP through the real production guard and still talk to a
// local UDP echo server.
type redirectUDPPacketConn struct {
	*net.UDPConn
	echoAddr   *net.UDPAddr
	reportAddr *net.UDPAddr // optional: rewrite ReadFrom source addr
	onWrite    func(dst *net.UDPAddr)
}

func (c *redirectUDPPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	if c.onWrite != nil {
		if ua, ok := addr.(*net.UDPAddr); ok {
			c.onWrite(ua)
		}
	}
	return c.UDPConn.WriteTo(p, c.echoAddr)
}

func (c *redirectUDPPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.UDPConn.ReadFrom(p)
	if err == nil && c.reportAddr != nil {
		return n, c.reportAddr, nil
	}
	return n, addr, err
}

func newRedirectListenUDP(echoAddr, reportAddr *net.UDPAddr, onWrite func(*net.UDPAddr), onListen func()) func() (net.PacketConn, error) {
	return func() (net.PacketConn, error) {
		if onListen != nil {
			onListen()
		}
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		return &redirectUDPPacketConn{
			UDPConn:    pc,
			echoAddr:   echoAddr,
			reportAddr: reportAddr,
			onWrite:    onWrite,
		}, nil
	}
}

func sendAndExpectUDPEcho(t *testing.T, ctx context.Context, u *UDPSession, host string, port uint16, payload string) (TargetAddr, []byte) {
	t.Helper()
	if err := u.SendTo(host, port, []byte(payload)); err != nil {
		t.Fatalf("SendTo(%s:%d, %q): %v", host, port, payload, err)
	}
	src, got, err := u.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive(%q): %v", payload, err)
	}
	return src, got
}

func startLocalUDPEcho(t *testing.T) (*net.UDPAddr, func()) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		buf := make([]byte, 65536)
		for {
			n, raddr, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, _ = pc.WriteToUDP(buf[:n], raddr)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr), func() { _ = pc.Close() }
}

func waitActiveUDPSessions(t *testing.T, srv *Server, want int) {
	t.Helper()
	eventually(t, 2*time.Second, "ActiveUDPSessions", func() bool {
		return srv.ActiveUDPSessions() == want
	})
}

func TestUDPNATEchoFragmentationCtrlCloseAndGuard(t *testing.T) {
	t.Parallel()

	echoAddr, stopEcho := startLocalUDPEcho(t)
	defer stopEcho()

	publicAddr := &net.UDPAddr{IP: net.IPv4(93, 184, 216, 34), Port: 5353}
	var lastDst atomic.Pointer[net.UDPAddr]
	var listenCalls atomic.Int32
	rejectedTargets := make(chan error, 16)

	srv := &Server{
		ListenUDP: newRedirectListenUDP(echoAddr, publicAddr, func(dst *net.UDPAddr) { lastDst.Store(dst) }, func() { listenCalls.Add(1) }),
		onUDPTargetRejected: func(_ TargetAddr, err error) {
			select {
			case rejectedTargets <- err:
			default:
			}
		},
	}

	key := newTestSigner(t)
	cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
				return true
			},
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := DialSession(ctx, cc, hostPub, staticSigners(key))
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()

	// 1. Disallowed destinations must be dropped silently BEFORE creating any NAT socket.
	uGuard, err := sess.OpenUDP()
	if err != nil {
		t.Fatalf("OpenUDP: %v", err)
	}
	badTargets := []struct {
		host string
		port uint16
	}{
		{"127.0.0.1", 53},
		{"::1", 53},
		{"10.0.0.1", 53},
		{"192.168.1.1", 53},
		{"169.254.169.254", 80},
		{"100.64.0.1", 53},
		{"198.18.0.1", 53},
		{"224.0.0.1", 5353},
		{"fe80::1%lo", 53},
		{"93.184.216.34", 0}, // port 0 rejected
	}
	for _, bad := range badTargets {
		if err := uGuard.SendTo(bad.host, bad.port, []byte("blocked")); err != nil {
			t.Fatalf("SendTo(%s:%d): %v", bad.host, bad.port, err)
		}
	}
	for i := range badTargets {
		select {
		case err := <-rejectedTargets:
			if !errors.Is(err, ErrAddrNotAllowed) {
				t.Fatalf("blocked target %d rejected with %v, want ErrAddrNotAllowed", i, err)
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for blocked target %d/%d rejection", i+1, len(badTargets))
		}
	}
	if got := srv.ActiveUDPSessions(); got != 0 {
		t.Fatalf("ActiveUDPSessions() after blocked targets = %d, want 0", got)
	}
	if got := listenCalls.Load(); got != 0 {
		t.Fatalf("ListenUDP calls after blocked targets = %d, want 0", got)
	}
	_ = uGuard.Close()

	// 2. Small fast-path UDP echo + source address routing.
	u, err := sess.OpenUDP()
	if err != nil {
		t.Fatalf("OpenUDP: %v", err)
	}
	msg := []byte("hello exit udp fast path")
	if err := u.SendTo("93.184.216.34", 5353, msg); err != nil {
		t.Fatalf("SendTo: %v", err)
	}
	src, got, err := u.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive: %v", err)
	}
	if !bytes.Equal(got, msg) {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
	if src.ATYP != AtypIPv4 || src.IP != netip.MustParseAddr("93.184.216.34") || src.Port != 5353 {
		t.Fatalf("src = %+v, want 93.184.216.34:5353", src)
	}
	if srv.ActiveUDPSessions() != 1 {
		t.Fatalf("ActiveUDPSessions() = %d, want 1", srv.ActiveUDPSessions())
	}

	// 3. Large fragmented payload (3500B -> 4 fragments in both directions).
	large := bytes.Repeat([]byte("FRAGMENTED-UDP-PAYLOAD-"), 150) // 3450 bytes
	if err := u.SendTo("93.184.216.34", 5353, large); err != nil {
		t.Fatalf("SendTo(large): %v", err)
	}
	_, gotLarge, err := u.Receive(ctx)
	if err != nil {
		t.Fatalf("Receive(large): %v", err)
	}
	if !bytes.Equal(gotLarge, large) {
		t.Fatalf("large echo mismatch: len %d vs %d", len(gotLarge), len(large))
	}

	// 4. CtrlCloseUDP immediately reclaims the node UDP NAT socket.
	if err := u.Close(); err != nil {
		t.Fatalf("u.Close(): %v", err)
	}
	waitActiveUDPSessions(t, srv, 0)
}

func TestUDPIdleReclaimAndRevocationAndCap(t *testing.T) {
	t.Parallel()

	echoAddr, stopEcho := startLocalUDPEcho(t)
	defer stopEcho()

	clk := newTestClock(time.Unix(1_700_000_000, 0))
	nowFn := clk.Now
	advance := clk.Advance

	reg := NewRegistry()
	srv := &Server{
		MaxUDPSessions: 2,
		UDPIdleTimeout: 50 * time.Millisecond,
		Now:            nowFn,
		ListenUDP:      newRedirectListenUDP(echoAddr, nil, nil, nil),
	}

	key := newTestSigner(t)
	goodFP := ssh.FingerprintSHA256(key.PublicKey())

	cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func(_ []byte, fp string, conn *quic.Conn, onRevoke func()) bool {
				reg.Register(fp, conn, onRevoke)
				return true
			},
			Unregister: reg.Unregister,
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := DialSession(ctx, cc, hostPub, staticSigners(key))
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()

	// Open 2 sessions (at MaxUDPSessions=2) and verify 3rd is dropped.
	u1, _ := sess.OpenUDP()
	u2, _ := sess.OpenUDP()
	u3, _ := sess.OpenUDP()
	_ = u1.SendTo("93.184.216.34", 53, []byte("s1"))
	if _, _, err := u1.Receive(ctx); err != nil {
		t.Fatalf("u1.Receive: %v", err)
	}
	_ = u2.SendTo("93.184.216.34", 53, []byte("s2"))
	if _, _, err := u2.Receive(ctx); err != nil {
		t.Fatalf("u2.Receive: %v", err)
	}
	_ = u3.SendTo("93.184.216.34", 53, []byte("s3-over-cap"))
	shortCtx, shortCancel := context.WithTimeout(ctx, 100*time.Millisecond)
	if _, _, err := u3.Receive(shortCtx); err == nil {
		t.Fatal("u3 received reply despite exceeding MaxUDPSessions=2")
	}
	shortCancel()
	if srv.ActiveUDPSessions() != 2 {
		t.Fatalf("ActiveUDPSessions() = %d, want 2", srv.ActiveUDPSessions())
	}

	// Advance injected clock past idle timeout -> both sockets reclaimed.
	advance(100 * time.Millisecond)
	waitActiveUDPSessions(t, srv, 0)

	// Re-open one session, then revoke via Registry -> socket reclaimed immediately.
	_ = u1.SendTo("93.184.216.34", 53, []byte("before-revoke"))
	if _, _, err := u1.Receive(ctx); err != nil {
		t.Fatalf("u1.Receive before revoke: %v", err)
	}
	if srv.ActiveUDPSessions() != 1 {
		t.Fatalf("ActiveUDPSessions() = %d, want 1", srv.ActiveUDPSessions())
	}
	reg.CloseByOwner(goodFP)
	waitActiveUDPSessions(t, srv, 0)
}

func TestUDPDNSCacheAndIPv4Preference(t *testing.T) {
	t.Parallel()

	echoAddr, stopEcho := startLocalUDPEcho(t)
	defer stopEcho()

	clk := newTestClock(time.Unix(1_700_000_000, 0))
	nowFn := clk.Now

	var lookups atomic.Int32
	var lastDst atomic.Pointer[net.UDPAddr]
	var privateDstWrites atomic.Int32
	privateRejected := make(chan error, 1)
	srv := &Server{
		UDPDNSCacheTTL: 30 * time.Second,
		Now:            nowFn,
		LookupIP: func(_ context.Context, host string) ([]netip.Addr, error) {
			lookups.Add(1)
			if host == "private.example" {
				return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
			}
			// Return IPv6 first, IPv4 second — UDP resolver must prefer IPv4.
			return []netip.Addr{
				netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
				netip.MustParseAddr("93.184.216.34"),
			}, nil
		},
		ListenUDP: newRedirectListenUDP(echoAddr, nil, func(dst *net.UDPAddr) {
			if dst != nil && dst.IP.String() == "10.0.0.5" {
				privateDstWrites.Add(1)
			}
			lastDst.Store(dst)
		}, nil),
		onUDPTargetRejected: func(target TargetAddr, err error) {
			if target.ATYP == AtypDomain && target.Domain == "private.example" {
				select {
				case privateRejected <- err:
				default:
				}
			}
		},
	}

	key := newTestSigner(t)
	cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
				return true
			},
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := DialSession(ctx, cc, hostPub, staticSigners(key))
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	u, _ := sess.OpenUDP()
	defer u.Close()

	// Domain resolving to private IP must be dropped silently (0 sockets).
	_ = u.SendTo("private.example", 53, []byte("nope"))
	select {
	case err := <-privateRejected:
		if !errors.Is(err, ErrAddrNotAllowed) {
			t.Fatalf("private.example rejection err = %v, want ErrAddrNotAllowed", err)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for private.example async rejection")
	}
	if lookups.Load() < 1 {
		t.Fatalf("lookups = %d, want >= 1", lookups.Load())
	}
	if srv.ActiveUDPSessions() != 0 {
		t.Fatalf("ActiveUDPSessions() after private domain = %d, want 0", srv.ActiveUDPSessions())
	}
	if privateDstWrites.Load() != 0 {
		t.Fatalf("private IP writes = %d, want 0", privateDstWrites.Load())
	}

	// Domain resolving to [IPv6, IPv4] must pick IPv4 and cache for 30s.
	lookups.Store(0)
	_ = u.SendTo("example.com", 53, []byte("q1"))
	if _, _, err := u.Receive(ctx); err != nil {
		t.Fatalf("Receive q1: %v", err)
	}
	if dst := lastDst.Load(); dst == nil || dst.IP.String() != "93.184.216.34" {
		t.Fatalf("chosen IP = %v, want 93.184.216.34 (IPv4 preferred)", dst)
	}
	if lookups.Load() != 1 {
		t.Fatalf("lookups = %d, want 1", lookups.Load())
	}

	// Second send within 30s hits cache.
	_ = u.SendTo("example.com", 53, []byte("q2"))
	if _, _, err := u.Receive(ctx); err != nil {
		t.Fatalf("Receive q2: %v", err)
	}
	if lookups.Load() != 1 {
		t.Fatalf("lookups after cached send = %d, want 1", lookups.Load())
	}

	// After 31s, cache expires and LookupIP is called again.
	clk.Advance(31 * time.Second)
	_ = u.SendTo("example.com", 53, []byte("q3"))
	if _, _, err := u.Receive(ctx); err != nil {
		t.Fatalf("Receive q3: %v", err)
	}
	if lookups.Load() != 2 {
		t.Fatalf("lookups after TTL expiry = %d, want 2", lookups.Load())
	}
}

func TestPreAuthDatagramsNotProcessed(t *testing.T) {
	t.Parallel()

	echoAddr, stopEcho := startLocalUDPEcho(t)
	defer stopEcho()

	var writes atomic.Int32
	var listenCalls atomic.Int32
	srv := &Server{
		ListenUDP: newRedirectListenUDP(echoAddr, nil, func(*net.UDPAddr) { writes.Add(1) }, func() { listenCalls.Add(1) }),
	}

	authReached := make(chan struct{})
	releaseAuth := make(chan struct{})
	var authOnce, releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(releaseAuth) }) }

	cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
				authOnce.Do(func() { close(authReached) })
				<-releaseAuth
				return false // auth will fail
			},
		}
	})
	defer cleanup()
	defer release()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Open Stream 0 and write header only (auth not complete yet).
	st0, err := cc.OpenStreamSync(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st0.Write([]byte{ProtoVersion, HelloFlagNone}); err != nil {
		t.Fatal(err)
	}

	// Send a valid UDP datagram BEFORE Stream 0 auth completes.
	target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("93.184.216.34"), Port: 53}
	frags, err := FragmentUDP(1, 0, target, []byte("pre-auth-udp"), DefaultUDPMaxDatagramDirect)
	if err != nil {
		t.Fatal(err)
	}
	if err := cc.SendDatagram(frags[0]); err != nil {
		t.Fatalf("SendDatagram(pre-auth): %v", err)
	}

	// Follow with an unauthorized Stream 0 EKM auth proof as a deterministic
	// QUIC barrier: once AuthAndRegister runs on the server, the preceding
	// datagram has flushed while Stream 0 is still unauthenticated.
	chal, err := ExportAuthChallenge(cc.ConnectionState().TLS)
	if err != nil {
		t.Fatal(err)
	}
	unauthKey := newTestSigner(t)
	payload := BuildAuthPayload(hostPub, chal)
	sig, err := unauthKey.Sign(rand.Reader, payload)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeAuthProofs(st0, []authProof{{
		PubKey: unauthKey.PublicKey().Marshal(),
		Sig:    ssh.Marshal(sig),
	}}); err != nil {
		t.Fatal(err)
	}

	select {
	case <-authReached:
	case <-ctx.Done():
		t.Fatal("timed out waiting for server to reach AuthAndRegister")
	}
	if srv.ActiveUDPSessions() != 0 || writes.Load() != 0 || listenCalls.Load() != 0 {
		t.Fatalf("pre-auth datagram was processed: active=%d writes=%d listens=%d", srv.ActiveUDPSessions(), writes.Load(), listenCalls.Load())
	}

	// Release auth to fail and verify connection closes without ever processing the datagram.
	release()
	var status [1]byte
	if _, err := io.ReadFull(st0, status[:]); err != nil {
		t.Fatalf("read auth failure status: %v", err)
	}
	if status[0] != StatusErrAuth {
		t.Fatalf("auth status = 0x%02x, want StatusErrAuth (0x%02x)", status[0], StatusErrAuth)
	}
	select {
	case <-cc.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("conn did not close after failed auth")
	}
	if srv.ActiveUDPSessions() != 0 || writes.Load() != 0 || listenCalls.Load() != 0 {
		t.Fatalf("pre-auth datagram was processed on close: active=%d writes=%d listens=%d", srv.ActiveUDPSessions(), writes.Load(), listenCalls.Load())
	}
}

func TestDatagramSenderSetPathKindResetsSizeAndUnsupported(t *testing.T) {
	t.Parallel()

	fc := &mockDatagramConn{
		maxSize: 65536,
		failErr: &quic.DatagramTooLargeError{MaxDatagramPayloadSize: 0},
	}
	s := newDatagramSender(fc, DefaultUDPMaxDatagramDirect)
	s.SetMaxSize(512)
	if got := s.MaxSize(); got != 512 {
		t.Fatalf("MaxSize = %d, want 512", got)
	}

	target := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("1.1.1.1"), Port: 53}
	var pkt uint16
	nextID := func() uint16 { pkt++; return pkt }

	if err := s.Send(1, nextID, target, []byte("hello")); !errors.Is(err, ErrDatagramsUnsupported) {
		t.Fatalf("Send = %v, want ErrDatagramsUnsupported", err)
	}
	if !s.Unsupported() {
		t.Fatal("Unsupported() = false, want true")
	}

	// Simulate migration onto a new direct path that supports datagrams:
	// SetPathKind must reset maxSize back to InitialMaxDatagramSize AND clear
	// unsupported so subsequent sends succeed.
	fc.mu.Lock()
	fc.failErr = nil
	fc.mu.Unlock()

	s.SetPathKind("direct")
	if s.Unsupported() {
		t.Fatal("Unsupported() = true after SetPathKind, want false")
	}
	if got := s.MaxSize(); got != DefaultUDPMaxDatagramDirect {
		t.Fatalf("MaxSize after SetPathKind(direct) = %d, want %d", got, DefaultUDPMaxDatagramDirect)
	}
	if err := s.Send(1, nextID, target, []byte("after-migrate")); err != nil {
		t.Fatalf("Send after SetPathKind: %v", err)
	}
	fc.mu.Lock()
	sentCount := len(fc.sent)
	fc.mu.Unlock()
	if sentCount != 1 {
		t.Fatalf("sentCount = %d, want 1", sentCount)
	}

	// Verify direct-wan also resets to DefaultUDPMaxDatagramDirect.
	s.SetPathKind("direct-wan")
	if got := s.MaxSize(); got != DefaultUDPMaxDatagramDirect {
		t.Fatalf("MaxSize after SetPathKind(direct-wan) = %d, want %d", got, DefaultUDPMaxDatagramDirect)
	}
}

func TestUDPNATManagerNonBlockingDNS(t *testing.T) {
	t.Parallel()

	echoAddr, stopEcho := startLocalUDPEcho(t)
	defer stopEcho()

	slowStarted := make(chan struct{})
	slowRelease := make(chan struct{})
	stuckStarted := make(chan struct{})
	var slowOnce, stuckOnce sync.Once

	srv := &Server{
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "slow.example":
				slowOnce.Do(func() { close(slowStarted) })
				select {
				case <-slowRelease:
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case "stuck.example":
				stuckOnce.Do(func() { close(stuckStarted) })
				<-ctx.Done()
				return nil, ctx.Err()
			case "cached.example":
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			default:
				return nil, errors.New("unexpected host: " + host)
			}
		},
		ListenUDP: newRedirectListenUDP(echoAddr, nil, nil, nil),
	}

	key := newTestSigner(t)
	cc, hostPub, cleanup := testQUICPair(t, srv, func(ed25519.PublicKey) ServeOptions {
		return ServeOptions{
			PrefaceTimeout: 5 * time.Second,
			AuthAndRegister: func([]byte, string, *quic.Conn, func()) bool {
				return true
			},
		}
	})
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	sess, err := DialSession(ctx, cc, hostPub, staticSigners(key))
	if err != nil {
		t.Fatalf("DialSession: %v", err)
	}
	defer sess.Close()

	// Warm the DNS cache for cached.example before starting the blocked lookup.
	uCached, err := sess.OpenUDP()
	if err != nil {
		t.Fatalf("OpenUDP(cached): %v", err)
	}
	defer uCached.Close()
	if err := uCached.SendTo("cached.example", 53, []byte("warm")); err != nil {
		t.Fatalf("SendTo(cached warm): %v", err)
	}
	if _, got, err := uCached.Receive(ctx); err != nil || string(got) != "warm" {
		t.Fatalf("Receive(cached warm) = (%q, %v), want (warm, nil)", got, err)
	}

	// Trigger a blocking DNS lookup on uSlow.
	uSlow, err := sess.OpenUDP()
	if err != nil {
		t.Fatalf("OpenUDP(slow): %v", err)
	}
	defer uSlow.Close()
	if err := uSlow.SendTo("slow.example", 53, []byte("slow-msg")); err != nil {
		t.Fatalf("SendTo(slow): %v", err)
	}
	select {
	case <-slowStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("slow.example LookupIP did not start")
	}

	// While slow.example is blocked in DNS, an IPv4 literal target and an
	// already-cached domain must both forward immediately with no HOL blocking.
	uFast, err := sess.OpenUDP()
	if err != nil {
		t.Fatalf("OpenUDP(fast): %v", err)
	}
	defer uFast.Close()

	fastCtx, fastCancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer fastCancel()
	if err := uFast.SendTo("93.184.216.34", 5353, []byte("fast-ip")); err != nil {
		t.Fatalf("SendTo(fast-ip): %v", err)
	}
	if _, got, err := uFast.Receive(fastCtx); err != nil || string(got) != "fast-ip" {
		t.Fatalf("Receive(fast-ip) while DNS blocked = (%q, %v), want (fast-ip, nil)", got, err)
	}

	if err := uCached.SendTo("cached.example", 53, []byte("fast-cached")); err != nil {
		t.Fatalf("SendTo(fast-cached): %v", err)
	}
	if _, got, err := uCached.Receive(fastCtx); err != nil || string(got) != "fast-cached" {
		t.Fatalf("Receive(fast-cached) while DNS blocked = (%q, %v), want (fast-cached, nil)", got, err)
	}

	// Unblocking slow.example delivers its reply cleanly.
	close(slowRelease)
	if _, got, err := uSlow.Receive(ctx); err != nil || string(got) != "slow-msg" {
		t.Fatalf("Receive(slow) after release = (%q, %v), want (slow-msg, nil)", got, err)
	}

	// Start a permanently stuck DNS lookup and verify connection close cancels
	// it promptly rather than hanging for udpDNSResolveTimeout (5s).
	uStuck, err := sess.OpenUDP()
	if err != nil {
		t.Fatalf("OpenUDP(stuck): %v", err)
	}
	if err := uStuck.SendTo("stuck.example", 53, []byte("stuck-msg")); err != nil {
		t.Fatalf("SendTo(stuck): %v", err)
	}
	select {
	case <-stuckStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("stuck.example LookupIP did not start")
	}

	closeDone := make(chan struct{})
	go func() {
		defer close(closeDone)
		cleanup()
	}()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("cleanup hung waiting for stuck async UDP DNS lookup")
	}
}

func TestUDPAsyncResolveClonesPayload(t *testing.T) {
	t.Parallel()

	started := make(chan struct{})
	release := make(chan struct{})
	written := make(chan []byte, 1)

	srv := &Server{
		LookupIP: func(ctx context.Context, host string) ([]netip.Addr, error) {
			close(started)
			select {
			case <-release:
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		},
		ListenUDP: func() (net.PacketConn, error) {
			pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			return &captureWritePacketConn{UDPConn: pc, written: written}, nil
		},
	}

	mgr := newUDPNATManager(srv, nil, ServeOptions{})
	defer mgr.CloseAll()

	origPayload := []byte("immutable-payload")
	target := TargetAddr{ATYP: AtypDomain, Domain: "clone.example", Port: 53}
	frags, err := FragmentUDP(1, 1, target, origPayload, DefaultUDPMaxDatagramDirect)
	if err != nil || len(frags) != 1 {
		t.Fatalf("FragmentUDP = (%d frags, %v), want (1, nil)", len(frags), err)
	}
	raw := frags[0]

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	mgr.handleDatagram(ctx, raw)

	<-started
	// Mutate caller's raw frame buffer while async DNS is still in flight.
	for i := range raw {
		raw[i] = 'X'
	}
	close(release)

	select {
	case got := <-written:
		if !bytes.Equal(got, origPayload) {
			t.Fatalf("forwarded payload = %q, want %q", got, origPayload)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for async UDP write")
	}
}

type captureWritePacketConn struct {
	*net.UDPConn
	written chan []byte
}

func (c *captureWritePacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	cp := bytes.Clone(p)
	select {
	case c.written <- cp:
	default:
	}
	return len(p), nil
}
