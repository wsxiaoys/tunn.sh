package exit

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/quic-go/quic-go"
)

// raceDetectorEnabled reports whether the test binary was built with -race.
// Under -race, Go's sync.Pool deliberately drops 25% of Put items, which makes
// strict sync.Pool allocation counts non-deterministic; tests still execute the
// full code path under -race for race detection and enforce exact alloc bounds
// in non-race runs.
func raceDetectorEnabled() bool {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range info.Settings {
		if s.Key == "-race" && s.Value == "true" {
			return true
		}
	}
	return false
}

// Not parallel: calls testing.AllocsPerRun.
func TestDatagramSenderSendZeroAllocs(t *testing.T) {
	ipv4T, _, domT := benchUDPTargets()
	payload1200 := make([]byte, 1200)
	payload2400 := make([]byte, 2400)
	for i := range payload1200 {
		payload1200[i] = byte(i)
	}
	for i := range payload2400 {
		payload2400[i] = byte(i * 7)
	}

	cases := []struct {
		name    string
		target  TargetAddr
		payload []byte
	}{
		{name: "1200B_IPv4", target: ipv4T, payload: payload1200},
		{name: "1200B_Domain", target: domT, payload: payload1200},
		{name: "Fragmented2400B_IPv4", target: ipv4T, payload: payload2400},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sender := newDatagramSender(benchNoopDatagramConn{}, MaxUDPDatagramProbeSize)
			sender.SetMaxSize(MaxUDPDatagramProbeSize)
			var pktID uint16
			nextID := func() uint16 {
				pktID++
				return pktID
			}

			// Warm up pool before measuring steady-state allocations.
			for i := 0; i < 8; i++ {
				if err := sender.Send(1, nextID, tc.target, tc.payload); err != nil {
					t.Fatalf("warmup Send: %v", err)
				}
			}

			allocs := testing.AllocsPerRun(200, func() {
				if err := sender.Send(1, nextID, tc.target, tc.payload); err != nil {
					t.Fatalf("Send: %v", err)
				}
			})
			if !raceDetectorEnabled() && allocs != 0 {
				t.Fatalf("datagramSender.Send(%s) allocated %.2f allocs/op, want 0", tc.name, allocs)
			}
		})
	}
}

type scriptedDatagramConn struct {
	mu     sync.Mutex
	sent   [][]byte
	calls  int
	onSend func(callIdx int, p []byte) error
}

func (c *scriptedDatagramConn) SendDatagram(p []byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	idx := c.calls
	c.calls++
	if c.onSend != nil {
		if err := c.onSend(idx, p); err != nil {
			return err
		}
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	c.sent = append(c.sent, cp)
	return nil
}

func TestDatagramSenderEdgeCases(t *testing.T) {
	t.Parallel()

	ipv4T, ipv6T, domT := benchUDPTargets()

	t.Run("oversized_max_size_non_pooled_fallback", func(t *testing.T) {
		t.Parallel()
		for _, payloadLen := range []int{3000, 5000} {
			payload := make([]byte, payloadLen)
			for i := range payload {
				payload[i] = byte(i*13 + 3)
			}
			conn := &scriptedDatagramConn{}
			sender := newDatagramSender(conn, 4096)
			sender.SetMaxSize(4096)
			var seq atomic.Uint32
			nextID := func() uint16 { return uint16(seq.Add(1)) }

			if err := sender.Send(7, nextID, ipv4T, payload); err != nil {
				t.Fatalf("Send(len=%d): %v", payloadLen, err)
			}
			wantFrags := 1
			if payloadLen > 4096-(udpFramePrefixLen+targetAddrEncodedLen(ipv4T)) {
				wantFrags = 2
			}
			if len(conn.sent) != wantFrags {
				t.Fatalf("Send(len=%d) sent %d frames, want %d", payloadLen, len(conn.sent), wantFrags)
			}
			r := newUDPReassembler(nil)
			var gotTarget TargetAddr
			var gotPayload []byte
			var complete bool
			for _, raw := range conn.sent {
				df, err := DecodeUDPFrame(raw)
				if err != nil {
					t.Fatalf("DecodeUDPFrame: %v", err)
				}
				if df.SessionID != 7 {
					t.Fatalf("SessionID = %d, want 7", df.SessionID)
				}
				gotTarget, gotPayload, complete = r.Push(df)
			}
			if !complete || gotTarget != ipv4T || !bytes.Equal(gotPayload, payload) {
				t.Fatalf("reassembly mismatch for len=%d: complete=%v target=%+v payloadLen=%d", payloadLen, complete, gotTarget, len(gotPayload))
			}
		}

		// Verify pooled buffers remain strictly capped at udpSendPoolBufSize.
		bp := udpSendBufPool.Get().(*[]byte)
		if cap(*bp) != udpSendPoolBufSize {
			t.Fatalf("pooled buffer cap = %d, want %d", cap(*bp), udpSendPoolBufSize)
		}
		putUDPSendBuf(bp)
	})

	t.Run("shrink_and_retry_failedIdx_gt_0_fresh_packet_id", func(t *testing.T) {
		t.Parallel()
		payload := make([]byte, 2000)
		for i := range payload {
			payload[i] = byte(i*5 + 11)
		}
		// Initial maxSize=1200 splits 2000B into 2 fragments (1187B + 813B).
		// Let fragment 0 succeed, then fail fragment 1 with MaxDatagramPayloadSize=700
		// so retry must acquire a fresh PacketID and re-fragment into 3 frames.
		conn := &scriptedDatagramConn{
			onSend: func(callIdx int, _ []byte) error {
				if callIdx == 1 {
					return &quic.DatagramTooLargeError{MaxDatagramPayloadSize: 700}
				}
				return nil
			},
		}
		sender := newDatagramSender(conn, 1200)
		sender.SetMaxSize(1200)
		var seq atomic.Uint32
		nextID := func() uint16 { return uint16(seq.Add(1)) }

		if err := sender.Send(9, nextID, ipv4T, payload); err != nil {
			t.Fatalf("Send: %v", err)
		}
		if sender.MaxSize() != 700 {
			t.Fatalf("MaxSize() = %d, want 700", sender.MaxSize())
		}
		// conn.sent has 1 partial fragment from attempt 0 + 3 retry fragments from attempt 1.
		if len(conn.sent) != 4 {
			t.Fatalf("sent %d frames, want 4 (1 partial + 3 retry)", len(conn.sent))
		}
		firstFrame, err := DecodeUDPFrame(conn.sent[0])
		if err != nil {
			t.Fatalf("DecodeUDPFrame(0): %v", err)
		}
		if firstFrame.PacketID != 1 || firstFrame.FragTotal != 2 || firstFrame.FragID != 0 {
			t.Fatalf("attempt 0 frame = %+v, want PacketID=1 FragTotal=2 FragID=0", firstFrame)
		}

		r := newUDPReassembler(nil)
		var out []byte
		var ok bool
		for i, raw := range conn.sent[1:] {
			df, err := DecodeUDPFrame(raw)
			if err != nil {
				t.Fatalf("DecodeUDPFrame(retry %d): %v", i, err)
			}
			if df.PacketID != 2 {
				t.Fatalf("retry frame %d PacketID = %d, want 2 (fresh after failedIdx > 0)", i, df.PacketID)
			}
			if df.FragTotal != 3 || df.FragID != uint8(i) {
				t.Fatalf("retry frame %d header = FragTotal:%d FragID:%d, want 3/%d", i, df.FragTotal, df.FragID, i)
			}
			_, out, ok = r.Push(df)
		}
		if !ok || !bytes.Equal(out, payload) {
			t.Fatalf("retry reassembly mismatch: ok=%v len=%d", ok, len(out))
		}
	})

	t.Run("max_datagram_payload_le_header_marks_unsupported", func(t *testing.T) {
		t.Parallel()
		for _, reportedMax := range []int64{0, maxUDPHeaderLen} {
			conn := &scriptedDatagramConn{
				onSend: func(_ int, _ []byte) error {
					return &quic.DatagramTooLargeError{MaxDatagramPayloadSize: reportedMax}
				},
			}
			sender := newDatagramSender(conn, DefaultUDPMaxDatagramDirect)
			var seq atomic.Uint32
			nextID := func() uint16 { return uint16(seq.Add(1)) }

			err := sender.Send(1, nextID, ipv4T, []byte("ping"))
			if !errors.Is(err, ErrDatagramsUnsupported) {
				t.Fatalf("reportedMax=%d: Send err = %v, want ErrDatagramsUnsupported", reportedMax, err)
			}
			if !sender.Unsupported() {
				t.Fatalf("reportedMax=%d: Unsupported() = false, want true", reportedMax)
			}
			if conn.calls != 1 {
				t.Fatalf("reportedMax=%d: calls = %d, want 1", reportedMax, conn.calls)
			}
			// Subsequent Send must fail fast without invoking conn.
			if err := sender.Send(1, nextID, ipv4T, []byte("ping2")); !errors.Is(err, ErrDatagramsUnsupported) {
				t.Fatalf("reportedMax=%d: 2nd Send err = %v, want ErrDatagramsUnsupported", reportedMax, err)
			}
			if conn.calls != 1 {
				t.Fatalf("reportedMax=%d: 2nd Send calls = %d, want 1", reportedMax, conn.calls)
			}
		}
	})

	t.Run("invalid_target_fails_before_packet_id", func(t *testing.T) {
		t.Parallel()
		conn := &scriptedDatagramConn{}
		sender := newDatagramSender(conn, DefaultUDPMaxDatagramDirect)
		var idCalls atomic.Int32
		nextID := func() uint16 {
			idCalls.Add(1)
			return 1
		}
		badTargets := []TargetAddr{
			{ATYP: AtypIPv4, Port: 53}, // invalid IP
			{ATYP: AtypIPv6, IP: netip.MustParseAddr("1.2.3.4"), Port: 53},
			{ATYP: AtypDomain, Domain: "", Port: 53},
			{ATYP: AtypDomain, Domain: strings.Repeat("a", maxDomainLen+1), Port: 53},
			{ATYP: 0xFF, Port: 53},
		}
		for _, bad := range badTargets {
			if err := sender.Send(1, nextID, bad, []byte("x")); err == nil {
				t.Fatalf("Send(%+v) unexpectedly succeeded", bad)
			}
		}
		if idCalls.Load() != 0 {
			t.Fatalf("nextPacketID called %d times on invalid targets, want 0", idCalls.Load())
		}
		if conn.calls != 0 {
			t.Fatalf("SendDatagram called %d times on invalid targets, want 0", conn.calls)
		}
	})

	t.Run("concurrent_send_race_and_aliasing", func(t *testing.T) {
		t.Parallel()
		targets := []TargetAddr{ipv4T, ipv6T, domT}
		// Copy payload synchronously like production *quic.Conn.SendDatagram
		// and validate every wire frame decodes cleanly under concurrency.
		var totalFrames atomic.Int64
		var verifyErr atomic.Value
		conn := &scriptedDatagramConn{
			onSend: func(_ int, p []byte) error {
				cp := make([]byte, len(p))
				copy(cp, p)
				df, err := DecodeUDPFrame(cp)
				if err != nil {
					verifyErr.CompareAndSwap(nil, err)
					return err
				}
				if df.FragTotal < 1 || df.FragTotal > MaxUDPFragments || df.FragID >= df.FragTotal {
					err := errors.New("corrupt fragment header")
					verifyErr.CompareAndSwap(nil, err)
					return err
				}
				// Verify payload byte pattern matches the sessionID tag.
				tag := byte(df.SessionID)
				for _, b := range df.Payload {
					if b != tag {
						err := errors.New("payload aliasing corruption detected")
						verifyErr.CompareAndSwap(nil, err)
						return err
					}
				}
				totalFrames.Add(1)
				return nil
			},
		}
		// Do not retain all frames in memory across thousands of concurrent sends.
		noopCheckingConn := funcDatagramConn(conn.onSend)
		sender := newDatagramSender(noopCheckingConn, MaxUDPDatagramProbeSize)
		sender.SetMaxSize(MaxUDPDatagramProbeSize)

		var seq atomic.Uint32
		nextID := func() uint16 { return uint16(seq.Add(1)) }

		const workers = 16
		const iters = 100
		var wg sync.WaitGroup
		wg.Add(workers)
		for w := 0; w < workers; w++ {
			sessID := uint16(w + 1)
			go func() {
				defer wg.Done()
				pSmall := bytes.Repeat([]byte{byte(sessID)}, 512)
				pFrag := bytes.Repeat([]byte{byte(sessID)}, 2400)
				for i := 0; i < iters; i++ {
					tgt := targets[(int(sessID)+i)%len(targets)]
					payload := pSmall
					if i%2 == 1 {
						payload = pFrag
					}
					if err := sender.Send(sessID, nextID, tgt, payload); err != nil {
						verifyErr.CompareAndSwap(nil, err)
						return
					}
				}
			}()
		}
		wg.Wait()
		if v := verifyErr.Load(); v != nil {
			t.Fatalf("concurrent Send verification failed: %v", v)
		}
		if totalFrames.Load() < workers*iters {
			t.Fatalf("totalFrames = %d, want >= %d", totalFrames.Load(), workers*iters)
		}
	})
}

type funcDatagramConn func(callIdx int, p []byte) error

func (f funcDatagramConn) SendDatagram(p []byte) error { return f(0, p) }

// Not parallel: calls testing.AllocsPerRun.
func TestTargetAddrAndSOCKS5ResponseAllocs(t *testing.T) {
	ipv4T, ipv6T, domT := benchUDPTargets()
	payload := make([]byte, 1200)
	for i := range payload {
		payload[i] = byte(i)
	}

	cases := []struct {
		name   string
		target TargetAddr
	}{
		{name: "IPv4", target: ipv4T},
		{name: "IPv6", target: ipv6T},
		{name: "Domain", target: domT},
	}

	for _, tc := range cases {
		t.Run("appendTargetAddr_"+tc.name, func(t *testing.T) {
			want, err := encodeTargetAddr(tc.target)
			if err != nil {
				t.Fatalf("encodeTargetAddr: %v", err)
			}
			dst := make([]byte, 0, maxUDPHeaderLen)
			got, err := appendTargetAddr(dst[:0], tc.target)
			if err != nil {
				t.Fatalf("appendTargetAddr: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("appendTargetAddr parity mismatch: got %x, want %x", got, want)
			}

			allocs := testing.AllocsPerRun(200, func() {
				var aerr error
				dst, aerr = appendTargetAddr(dst[:0], tc.target)
				if aerr != nil {
					t.Fatalf("appendTargetAddr: %v", aerr)
				}
			})
			if allocs != 0 {
				t.Fatalf("appendTargetAddr(%s) allocated %.2f allocs/op, want 0", tc.name, allocs)
			}
		})

		t.Run("appendSOCKS5UDPResponse_"+tc.name, func(t *testing.T) {
			addrBytes, err := encodeTargetAddr(tc.target)
			if err != nil {
				t.Fatalf("encodeTargetAddr: %v", err)
			}
			want := append(append([]byte{0x00, 0x00, 0x00}, addrBytes...), payload...)
			dst := make([]byte, 0, 2048)
			got, err := appendSOCKS5UDPResponse(dst[:0], tc.target, payload)
			if err != nil {
				t.Fatalf("appendSOCKS5UDPResponse: %v", err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("appendSOCKS5UDPResponse parity mismatch")
			}
			parsedTarget, parsedPayload, err := parseSOCKS5UDPRequest(got)
			if err != nil {
				t.Fatalf("parseSOCKS5UDPRequest: %v", err)
			}
			if parsedTarget != tc.target || !bytes.Equal(parsedPayload, payload) {
				t.Fatalf("appendSOCKS5UDPResponse round-trip mismatch: got (%+v, len=%d), want (%+v, len=%d)", parsedTarget, len(parsedPayload), tc.target, len(payload))
			}

			allocs := testing.AllocsPerRun(200, func() {
				var aerr error
				dst, aerr = appendSOCKS5UDPResponse(dst[:0], tc.target, payload)
				if aerr != nil {
					t.Fatalf("appendSOCKS5UDPResponse: %v", aerr)
				}
			})
			if allocs != 0 {
				t.Fatalf("appendSOCKS5UDPResponse(%s) allocated %.2f allocs/op, want 0", tc.name, allocs)
			}
		})

		t.Run("appendSOCKS5UDPResponse_presized_"+tc.name, func(t *testing.T) {
			var out []byte
			allocs := testing.AllocsPerRun(200, func() {
				var aerr error
				buf := make([]byte, 0, 3+targetAddrEncodedLen(tc.target)+len(payload))
				out, aerr = appendSOCKS5UDPResponse(buf, tc.target, payload)
				if aerr != nil {
					t.Fatalf("appendSOCKS5UDPResponse: %v", aerr)
				}
			})
			if len(out) == 0 {
				t.Fatal("empty response")
			}
			if allocs > 1 {
				t.Fatalf("appendSOCKS5UDPResponse(presized %s) allocated %.2f allocs/op, want <= 1", tc.name, allocs)
			}
		})
	}

	t.Run("FragmentUDP_Single1200B_IPv4", func(t *testing.T) {
		var frags [][]byte
		allocs := testing.AllocsPerRun(200, func() {
			var ferr error
			frags, ferr = FragmentUDP(1, 1, ipv4T, payload, MaxUDPDatagramProbeSize)
			if ferr != nil {
				t.Fatalf("FragmentUDP: %v", ferr)
			}
		})
		if len(frags) != 1 {
			t.Fatalf("FragmentUDP returned %d frags, want 1", len(frags))
		}
		if allocs > 2 {
			t.Fatalf("FragmentUDP(Single1200B_IPv4) allocated %.2f allocs/op, want <= 2", allocs)
		}
	})

	t.Run("invalid_target_error_parity", func(t *testing.T) {
		badTargets := []struct {
			name    string
			target  TargetAddr
			wantErr error
		}{
			{name: "invalid_ipv4", target: TargetAddr{ATYP: AtypIPv4, Port: 443}, wantErr: ErrInvalidUDPFrame},
			{name: "ipv6_as_ipv4", target: TargetAddr{ATYP: AtypIPv4, IP: ipv6T.IP, Port: 443}, wantErr: ErrInvalidUDPFrame},
			{name: "ipv4_as_ipv6", target: TargetAddr{ATYP: AtypIPv6, IP: ipv4T.IP, Port: 443}, wantErr: ErrInvalidUDPFrame},
			{name: "empty_domain", target: TargetAddr{ATYP: AtypDomain, Domain: "", Port: 443}},
			{name: "long_domain", target: TargetAddr{ATYP: AtypDomain, Domain: strings.Repeat("x", maxDomainLen+1), Port: 443}},
			{name: "bad_atyp", target: TargetAddr{ATYP: 0x99, Port: 443}, wantErr: ErrUnsupported},
		}
		dst := make([]byte, 0, 512)
		for _, tc := range badTargets {
			_, err1 := appendTargetAddr(dst[:0], tc.target)
			_, err2 := encodeTargetAddr(tc.target)
			_, err3 := appendSOCKS5UDPResponse(dst[:0], tc.target, payload)
			for label, err := range map[string]error{
				"appendTargetAddr":        err1,
				"encodeTargetAddr":        err2,
				"appendSOCKS5UDPResponse": err3,
			} {
				if err == nil {
					t.Fatalf("%s(%s) unexpectedly succeeded", label, tc.name)
				}
				if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
					t.Fatalf("%s(%s) err = %v, want %v", label, tc.name, err, tc.wantErr)
				}
			}
		}
	})
}

// Not parallel: calls testing.AllocsPerRun.
func TestUDPAssocDirectInPlaceHeaderParity(t *testing.T) {
	addrCases := []struct {
		name string
		ap   netip.AddrPort
	}{
		{name: "IPv4_public", ap: netip.MustParseAddrPort("93.184.216.34:443")},
		{name: "IPv4_port0", ap: netip.MustParseAddrPort("1.1.1.1:0")},
		{name: "IPv4_port65535", ap: netip.MustParseAddrPort("8.8.8.8:65535")},
		{name: "IPv6_public", ap: netip.MustParseAddrPort("[2606:2800:220:1:248:1893:25c8:1946]:443")},
		{name: "IPv6_loopback", ap: netip.MustParseAddrPort("[::1]:5353")},
		{name: "4in6_unmapped", ap: netip.AddrPortFrom(netip.MustParseAddr("::ffff:93.184.216.34"), 8080)},
		{name: "4in6_loopback", ap: netip.AddrPortFrom(netip.MustParseAddr("::ffff:127.0.0.1"), 53)},
	}
	payloads := [][]byte{
		{},
		[]byte("hello-socks5-udp"),
		bytes.Repeat([]byte{0x5A}, 1200),
	}

	buf := make([]byte, socks5MaxIPHeaderLen+maxSOCKS5UDPPacket)
	for _, ac := range addrCases {
		for _, payload := range payloads {
			copy(buf[socks5MaxIPHeaderLen:], payload)
			got, ok := prependSOCKS5UDPHeaderInPlace(buf, socks5MaxIPHeaderLen, len(payload), ac.ap)
			if !ok {
				t.Fatalf("prependSOCKS5UDPHeaderInPlace(%s, len=%d) returned ok=false", ac.name, len(payload))
			}
			want, err := appendSOCKS5UDPResponse(nil, targetAddrFromAddrPort(ac.ap), payload)
			if err != nil {
				t.Fatalf("appendSOCKS5UDPResponse(%s): %v", ac.name, err)
			}
			if !bytes.Equal(got, want) {
				t.Fatalf("in-place parity mismatch for %s (len=%d): got %x, want %x", ac.name, len(payload), got[:min(len(got), 32)], want[:min(len(want), 32)])
			}
			// Verify round-trip parse matches unmapped TargetAddr and payload.
			parsedTarget, parsedPayload, err := parseSOCKS5UDPRequest(got)
			if err != nil {
				t.Fatalf("parseSOCKS5UDPRequest(%s): %v", ac.name, err)
			}
			if parsedTarget != targetAddrFromAddrPort(ac.ap) || !bytes.Equal(parsedPayload, payload) {
				t.Fatalf("round-trip mismatch for %s: target=%+v payloadLen=%d", ac.name, parsedTarget, len(parsedPayload))
			}

			// Verify writeSOCKS5ReplyAddr parity too.
			var replyBuf bytes.Buffer
			if err := writeSOCKS5ReplyAddr(&replyBuf, socks5RepSuccess, ac.ap); err != nil {
				t.Fatalf("writeSOCKS5ReplyAddr(%s): %v", ac.name, err)
			}
			wantAddr, err := encodeTargetAddr(targetAddrFromAddrPort(ac.ap))
			if err != nil {
				t.Fatalf("encodeTargetAddr(%s): %v", ac.name, err)
			}
			wantReply := append([]byte{socks5Ver, socks5RepSuccess, 0x00}, wantAddr...)
			if !bytes.Equal(replyBuf.Bytes(), wantReply) {
				t.Fatalf("writeSOCKS5ReplyAddr(%s) mismatch: got %x, want %x", ac.name, replyBuf.Bytes(), wantReply)
			}
		}

		// Verify 0 allocs/run for in-place header prepending.
		copy(buf[socks5MaxIPHeaderLen:], payloads[2])
		var pkt []byte
		allocs := testing.AllocsPerRun(200, func() {
			var ok bool
			pkt, ok = prependSOCKS5UDPHeaderInPlace(buf, socks5MaxIPHeaderLen, len(payloads[2]), ac.ap)
			if !ok {
				t.Fatalf("prependSOCKS5UDPHeaderInPlace(%s) failed", ac.name)
			}
		})
		if len(pkt) == 0 {
			t.Fatal("empty pkt")
		}
		if allocs != 0 {
			t.Fatalf("prependSOCKS5UDPHeaderInPlace(%s) allocated %.2f allocs/op, want 0", ac.name, allocs)
		}
	}

	// Guard invalid arguments cleanly.
	if _, ok := prependSOCKS5UDPHeaderInPlace(buf, socks5MaxIPHeaderLen, 10, netip.AddrPort{}); ok {
		t.Fatal("expected ok=false for invalid AddrPort")
	}
	if _, ok := prependSOCKS5UDPHeaderInPlace(buf, socks5MaxIPHeaderLen-1, 10, addrCases[0].ap); ok {
		t.Fatal("expected ok=false for insufficient headroom")
	}
	if _, ok := prependSOCKS5UDPHeaderInPlace(buf, socks5MaxIPHeaderLen, len(buf), addrCases[0].ap); ok {
		t.Fatal("expected ok=false for out-of-bounds payloadLen")
	}
}

// TestUDPAssocRecvLoopOversizedAndSteadyState verifies udpAssocRecvLoop relays
// both steady-state (<= 4096 B) and oversized (> 4096 B) packets cleanly.
func TestUDPAssocRecvLoopOversizedAndSteadyState(t *testing.T) {
	t.Parallel()

	clientPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = clientPC.Close() }()

	relayPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = relayPC.Close() }()

	srv, err := NewMixedServer(MixedConfig{Addr: "127.0.0.1:0", DirectWhenNoExit: true})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = srv.Close() }()

	srcIPv4 := TargetAddr{ATYP: AtypIPv4, IP: netip.MustParseAddr("93.184.216.34"), Port: 443}
	packets := [][]byte{
		bytes.Repeat([]byte("A"), 1200),
		bytes.Repeat([]byte("B"), 8192), // exceeds socks5UDPRecvBufMaxKeepCap (4096)
		bytes.Repeat([]byte("C"), 1200), // steady-state after oversized drop
	}

	stubSess := &stubRecvUDPSession{
		src:     srcIPv4,
		packets: packets,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	clientAP := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.1"), uint16(clientPC.LocalAddr().(*net.UDPAddr).Port))
	c1, c2 := net.Pipe()
	defer func() { _ = c1.Close(); _ = c2.Close() }()
	assoc := &socks5UDPAssoc{
		server:     srv,
		tcpConn:    c1,
		udpSess:    stubSess,
		clientAddr: clientAP,
		ctx:        ctx,
		cancel:     cancel,
		closedCh:   make(chan struct{}),
		recvDone:   make(chan struct{}),
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.udpAssocRecvLoop(assoc, relayPC)
	}()

	readBuf := make([]byte, 16384)
	for i, wantPayload := range packets {
		n, _, err := clientPC.ReadFromUDP(readBuf)
		if err != nil {
			t.Fatalf("ReadFromUDP[%d]: %v", i, err)
		}
		gotTarget, gotPayload, err := parseSOCKS5UDPRequest(readBuf[:n])
		if err != nil {
			t.Fatalf("parseSOCKS5UDPRequest[%d]: %v", i, err)
		}
		if gotTarget != srcIPv4 || !bytes.Equal(gotPayload, wantPayload) {
			t.Fatalf("packet[%d] mismatch: target=%+v len=%d wantLen=%d", i, gotTarget, len(gotPayload), len(wantPayload))
		}
	}
	<-done
}

type stubRecvUDPSession struct {
	src     TargetAddr
	packets [][]byte
	idx     int
}

func (s *stubRecvUDPSession) ID() uint16                          { return 1 }
func (s *stubRecvUDPSession) SendTo(string, uint16, []byte) error { return nil }
func (s *stubRecvUDPSession) SendTarget(TargetAddr, []byte) error { return nil }
func (s *stubRecvUDPSession) Close() error                        { return nil }
func (s *stubRecvUDPSession) Receive(context.Context) (TargetAddr, []byte, error) {
	if s.idx >= len(s.packets) {
		return TargetAddr{}, nil, ErrSessionClosed
	}
	p := s.packets[s.idx]
	s.idx++
	return s.src, p, nil
}

// Not parallel: calls testing.AllocsPerRun.
func TestMixedServerShouldRouteDirectDomainZeroAllocs(t *testing.T) {
	srv, err := NewMixedServer(MixedConfig{
		Addr:             "127.0.0.1:0",
		DirectWhenNoExit: true,
		DirectHosts:      []string{"relay.example.com"},
		ResolveDirect: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		},
	})
	if err != nil {
		t.Fatalf("NewMixedServer: %v", err)
	}
	defer func() { _ = srv.Close() }()
	if srv.seedDone != nil {
		<-srv.seedDone
	}
	srv.AddBypassIP(netip.MustParseAddr("203.0.113.10"))

	for _, host := range []string{"api.example.com", "workstation-a.tunn"} {
		// Warmup
		if got := srv.ShouldRouteDirect(host); got {
			t.Fatalf("warmup ShouldRouteDirect(%q) = true, want false", host)
		}
		var sink bool
		allocs := testing.AllocsPerRun(200, func() {
			sink = srv.ShouldRouteDirect(host)
		})
		if sink {
			t.Fatalf("ShouldRouteDirect(%q) = true, want false", host)
		}
		if allocs != 0 {
			t.Fatalf("MixedServer.ShouldRouteDirect(%q) allocs/run = %.2f, want 0", host, allocs)
		}
	}
}
