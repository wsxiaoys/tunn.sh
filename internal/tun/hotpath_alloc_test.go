package tun

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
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

// recordingTUN is a minimal tun.Device that records every written packet payload
// (after the wireguard-go offset) for byte-level verification.
type recordingTUN struct {
	mtu       int
	events    chan tun.Event
	closed    chan struct{}
	closeOnce sync.Once

	mu      sync.Mutex
	written [][]byte
}

func newRecordingTUN(mtu int) *recordingTUN {
	return &recordingTUN{
		mtu:    mtu,
		events: make(chan tun.Event, 1),
		closed: make(chan struct{}),
	}
}

func (r *recordingTUN) File() *os.File { return nil }

func (r *recordingTUN) Read(_ [][]byte, _ []int, _ int) (int, error) {
	<-r.closed
	return 0, os.ErrClosed
}

func (r *recordingTUN) Write(bufs [][]byte, offset int) (int, error) {
	r.mu.Lock()
	for _, b := range bufs {
		if offset <= len(b) {
			cp := append([]byte(nil), b[offset:]...)
			r.written = append(r.written, cp)
		}
	}
	r.mu.Unlock()
	return len(bufs), nil
}

func (r *recordingTUN) MTU() (int, error)        { return r.mtu, nil }
func (r *recordingTUN) Name() (string, error)    { return "recording-tun", nil }
func (r *recordingTUN) Events() <-chan tun.Event { return r.events }
func (r *recordingTUN) BatchSize() int           { return 1 }

func (r *recordingTUN) Close() error {
	r.closeOnce.Do(func() {
		close(r.closed)
		close(r.events)
	})
	return nil
}

func (r *recordingTUN) packets() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([][]byte, len(r.written))
	copy(out, r.written)
	return out
}

func buildMultiViewIPv4UDPPacket(srcIP netip.Addr, srcPort uint16, dstIP netip.Addr, dstPort uint16, parts ...[]byte) *stack.PacketBuffer {
	var totalPayload int
	for _, p := range parts {
		totalPayload += len(p)
	}
	// Reserve extra leading header bytes so pkt.AsViewList() returns skip > 0.
	const extraLeadingReserve = 24
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		ReserveHeaderBytes: extraLeadingReserve + header.IPv4MinimumSize + header.UDPMinimumSize,
	})
	for _, p := range parts {
		pkt.Data().AppendView(buffer.NewViewWithData(p))
	}

	udpHdr := header.UDP(pkt.TransportHeader().Push(header.UDPMinimumSize))
	udpHdr.Encode(&header.UDPFields{
		SrcPort: srcPort,
		DstPort: dstPort,
		Length:  uint16(header.UDPMinimumSize + totalPayload),
	})
	pkt.TransportProtocolNumber = udp.ProtocolNumber

	ipHdr := header.IPv4(pkt.NetworkHeader().Push(header.IPv4MinimumSize))
	ipHdr.Encode(&header.IPv4Fields{
		TotalLength: uint16(header.IPv4MinimumSize + header.UDPMinimumSize + totalPayload),
		TTL:         64,
		Protocol:    uint8(udp.ProtocolNumber),
		SrcAddr:     srcIP,
		DstAddr:     dstIP,
	})
	ipHdr.SetChecksum(^ipHdr.CalculateChecksum())
	pkt.NetworkProtocolNumber = header.IPv4ProtocolNumber
	pkt.RXChecksumValidated = true
	return pkt
}

func TestWritePacketsZeroAllocs(t *testing.T) {
	srcIP := netip.MustParseAddr("198.18.0.10")
	dstIP := netip.MustParseAddr("10.0.0.2")
	payload := make([]byte, 1200)
	for i := range payload {
		payload[i] = byte(i*31 + 7)
	}

	t.Run("Single1200B_ZeroAllocs", func(t *testing.T) {
		sinkDev := newBenchSinkTUN(DefaultMTU)
		var txBytes atomic.Uint64
		ep := newTUNLinkEndpoint(sinkDev, DefaultMTU, nil, &txBytes)
		defer func() {
			ep.Close()
			ep.Wait()
		}()

		var pkts stack.PacketBufferList
		pkts.PushBack(buildBenchIPv4UDPPacket(srcIP, 443, dstIP, 50000, payload))
		defer pkts.DecRef()

		// Warm up scratch slices and sync.Pool.
		if n, terr := ep.WritePackets(pkts); terr != nil || n != 1 {
			t.Fatalf("warmup WritePackets: n=%d err=%v", n, terr)
		}

		allocs := testing.AllocsPerRun(100, func() {
			n, terr := ep.WritePackets(pkts)
			if terr != nil || n != 1 {
				t.Fatalf("WritePackets: n=%d err=%v", n, terr)
			}
		})
		if !raceDetectorEnabled() && allocs != 0 {
			t.Fatalf("WritePackets(single 1200B) allocs/run = %.2f, want 0", allocs)
		}
	})

	t.Run("Batch8x1200B_ZeroAllocs", func(t *testing.T) {
		sinkDev := newBenchSinkTUN(DefaultMTU)
		var txBytes atomic.Uint64
		ep := newTUNLinkEndpoint(sinkDev, DefaultMTU, nil, &txBytes)
		defer func() {
			ep.Close()
			ep.Wait()
		}()

		var pkts stack.PacketBufferList
		for i := 0; i < 8; i++ {
			pkts.PushBack(buildBenchIPv4UDPPacket(srcIP, 443, dstIP, uint16(50000+i), payload))
		}
		defer pkts.DecRef()

		// Warm up scratch slices and sync.Pool (8 buffers).
		for i := 0; i < 2; i++ {
			if n, terr := ep.WritePackets(pkts); terr != nil || n != 8 {
				t.Fatalf("warmup WritePackets: n=%d err=%v", n, terr)
			}
		}

		allocs := testing.AllocsPerRun(100, func() {
			n, terr := ep.WritePackets(pkts)
			if terr != nil || n != 8 {
				t.Fatalf("WritePackets: n=%d err=%v", n, terr)
			}
		})
		if !raceDetectorEnabled() && allocs != 0 {
			t.Fatalf("WritePackets(batch 8x1200B) allocs/run = %.2f, want 0", allocs)
		}
	})

	t.Run("MultiViewSkipAndExactBytes", func(t *testing.T) {
		recDev := newRecordingTUN(DefaultMTU)
		var txBytes atomic.Uint64
		ep := newTUNLinkEndpoint(recDev, DefaultMTU, nil, &txBytes)
		defer func() {
			ep.Close()
			ep.Wait()
		}()

		pkt := buildMultiViewIPv4UDPPacket(
			srcIP, 443, dstIP, 51234,
			[]byte("alpha-part-1|"),
			[]byte{},
			[]byte("beta-part-2|"),
			bytes.Repeat([]byte{0xAB}, 300),
		)
		defer pkt.DecRef()

		var want []byte
		for _, s := range pkt.AsSlices() {
			want = append(want, s...)
		}

		var pkts stack.PacketBufferList
		pkts.PushBack(pkt)
		n, terr := ep.WritePackets(pkts)
		if terr != nil || n != 1 {
			t.Fatalf("WritePackets multi-view: n=%d err=%v", n, terr)
		}

		got := recDev.packets()
		if len(got) != 1 {
			t.Fatalf("recorded packets = %d, want 1", len(got))
		}
		if !bytes.Equal(got[0], want) {
			t.Fatalf("written bytes mismatch: len(got)=%d len(want)=%d", len(got[0]), len(want))
		}
		if txBytes.Load() != uint64(len(want)) {
			t.Fatalf("txBytes = %d, want %d", txBytes.Load(), len(want))
		}
	})

	t.Run("BurstReleasesScratchAndOversizedNotPooled", func(t *testing.T) {
		recDev := newRecordingTUN(8192)
		ep := newTUNLinkEndpoint(recDev, 8192, nil, nil)
		defer func() {
			ep.Close()
			ep.Wait()
		}()

		// Burst > maxRetainedWriteScratchCap (64) must release scratch backing arrays.
		var burst stack.PacketBufferList
		for i := 0; i < maxRetainedWriteScratchCap+6; i++ {
			burst.PushBack(buildBenchIPv4UDPPacket(srcIP, 443, dstIP, uint16(52000+i), []byte("burst")))
		}
		defer burst.DecRef()
		if n, terr := ep.WritePackets(burst); terr != nil || n != maxRetainedWriteScratchCap+6 {
			t.Fatalf("WritePackets burst: n=%d err=%v", n, terr)
		}
		ep.writeMu.Lock()
		bufCap := cap(ep.writeBufs)
		poolCap := cap(ep.writePooled)
		ep.writeMu.Unlock()
		if bufCap > maxRetainedWriteScratchCap || poolCap > maxRetainedWriteScratchCap {
			t.Fatalf("retained scratch cap exceeded bound: writeBufs=%d writePooled=%d (max %d)", bufCap, poolCap, maxRetainedWriteScratchCap)
		}

		// Oversized packet (> defaultWriteBufCap) must succeed without entering writeBufPool.
		bigPayload := bytes.Repeat([]byte{0x5C}, defaultWriteBufCap+128)
		bigPkt := buildBenchIPv4UDPPacket(srcIP, 443, dstIP, 53000, bigPayload)
		defer bigPkt.DecRef()
		var wantBig []byte
		for _, s := range bigPkt.AsSlices() {
			wantBig = append(wantBig, s...)
		}
		var bigList stack.PacketBufferList
		bigList.PushBack(bigPkt)
		if n, terr := ep.WritePackets(bigList); terr != nil || n != 1 {
			t.Fatalf("WritePackets oversized: n=%d err=%v", n, terr)
		}
		written := recDev.packets()
		last := written[len(written)-1]
		if !bytes.Equal(last, wantBig) {
			t.Fatalf("oversized packet mismatch: len(got)=%d len(want)=%d", len(last), len(wantBig))
		}
	})
}

func referenceBuildAResponse(reqHdr dnsmessage.Header, q dnsmessage.Question, ip [4]byte, ttl uint32) ([]byte, error) {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 reqHdr.ID,
		Response:           true,
		OpCode:             reqHdr.OpCode,
		Authoritative:      true,
		RecursionDesired:   reqHdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              dnsmessage.RCodeSuccess,
	})
	b.EnableCompression()
	if err := b.StartQuestions(); err != nil {
		return nil, err
	}
	if err := b.Question(q); err != nil {
		return nil, err
	}
	if err := b.StartAnswers(); err != nil {
		return nil, err
	}
	if err := b.AResource(dnsmessage.ResourceHeader{
		Name:  q.Name,
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
		TTL:   ttl,
	}, dnsmessage.AResource{A: ip}); err != nil {
		return nil, err
	}
	return b.Finish()
}

func referenceBuildEmptyDNSResponse(reqHdr dnsmessage.Header, q dnsmessage.Question, hasQuestion bool, rcode dnsmessage.RCode) ([]byte, error) {
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 reqHdr.ID,
		Response:           true,
		OpCode:             reqHdr.OpCode,
		Authoritative:      true,
		RecursionDesired:   reqHdr.RecursionDesired,
		RecursionAvailable: true,
		RCode:              rcode,
	})
	b.EnableCompression()
	if hasQuestion {
		if err := b.StartQuestions(); err != nil {
			return nil, err
		}
		if err := b.Question(q); err != nil {
			return nil, err
		}
	}
	return b.Finish()
}

func TestDNSResponseParityAndAllocs(t *testing.T) {
	maxLabel := strings.Repeat("a", 63)
	longDomain := maxLabel + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + ".example.com."

	domains := []struct {
		name   string
		domain string
	}{
		{"normal", "api.example.com."},
		{"mixed_case", "API.Sub.Example.COM."},
		{"single_label", "localhost."},
		{"max_label_63", maxLabel + ".example.com."},
		{"long_multilabel", longDomain},
		{"root", "."},
	}

	headers := []dnsmessage.Header{
		{ID: 0x1234, OpCode: 0, RecursionDesired: true},
		{ID: 0xBEEF, OpCode: 0, RecursionDesired: false},
	}

	ip := [4]byte{198, 18, 0, 42}
	ttls := []uint32{0, fakeIPTTL, 0x01020304}

	for _, dc := range domains {
		name, err := dnsmessage.NewName(dc.domain)
		if err != nil {
			t.Fatalf("NewName(%q): %v", dc.domain, err)
		}
		qA := dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
		qAAAA := dnsmessage.Question{Name: name, Type: dnsmessage.TypeAAAA, Class: dnsmessage.ClassINET}

		for _, hdr := range headers {
			for _, ttl := range ttls {
				got, err := buildAResponse(hdr, qA, ip, ttl)
				if err != nil {
					t.Fatalf("buildAResponse(%s): %v", dc.name, err)
				}
				want, err := referenceBuildAResponse(hdr, qA, ip, ttl)
				if err != nil {
					t.Fatalf("referenceBuildAResponse(%s): %v", dc.name, err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("buildAResponse(%s, ttl=%d) wire mismatch:\n got=%x\nwant=%x", dc.name, ttl, got, want)
				}
			}

			for _, rcode := range []dnsmessage.RCode{dnsmessage.RCodeSuccess, dnsmessage.RCodeServerFailure, dnsmessage.RCodeFormatError} {
				got, err := buildEmptyDNSResponse(hdr, qAAAA, true, rcode)
				if err != nil {
					t.Fatalf("buildEmptyDNSResponse(%s, hasQ=true): %v", dc.name, err)
				}
				want, err := referenceBuildEmptyDNSResponse(hdr, qAAAA, true, rcode)
				if err != nil {
					t.Fatalf("referenceBuildEmptyDNSResponse(%s, hasQ=true): %v", dc.name, err)
				}
				if !bytes.Equal(got, want) {
					t.Fatalf("buildEmptyDNSResponse(%s, hasQ=true, rcode=%v) wire mismatch:\n got=%x\nwant=%x", dc.name, rcode, got, want)
				}
			}
		}
	}

	// hasQuestion = false parity
	for _, rcode := range []dnsmessage.RCode{dnsmessage.RCodeFormatError, dnsmessage.RCodeServerFailure} {
		hdr := dnsmessage.Header{ID: 0x7777, RecursionDesired: true}
		got, err := buildEmptyDNSResponse(hdr, dnsmessage.Question{}, false, rcode)
		if err != nil {
			t.Fatalf("buildEmptyDNSResponse(hasQ=false): %v", err)
		}
		want, err := referenceBuildEmptyDNSResponse(hdr, dnsmessage.Question{}, false, rcode)
		if err != nil {
			t.Fatalf("referenceBuildEmptyDNSResponse(hasQ=false): %v", err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("buildEmptyDNSResponse(hasQ=false, rcode=%v) wire mismatch:\n got=%x\nwant=%x", rcode, got, want)
		}
	}

	// Invalid non-canonical name must still return an error.
	var badName dnsmessage.Name
	copy(badName.Data[:], "no-trailing-dot")
	badName.Length = uint8(len("no-trailing-dot"))
	if _, err := buildAResponse(dnsmessage.Header{ID: 1}, dnsmessage.Question{Name: badName, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}, ip, 5); err == nil {
		t.Fatal("buildAResponse(non-canonical name) expected error, got nil")
	}

	// normalizeDNSName parity with normalizeDomain(n.String()).
	normCases := []string{
		"api.example.com.",
		"  API.Example.COM. ",
		"\tFoo.Bar.Baz...\r\n",
		".",
		"...",
		"   ",
		"",
		"Über.Example.COM.",
	}
	for _, raw := range normCases {
		var n dnsmessage.Name
		copy(n.Data[:], raw)
		n.Length = uint8(len(raw))
		got := normalizeDNSName(n)
		want := normalizeDomain(n.String())
		if got != want {
			t.Fatalf("normalizeDNSName(%q) = %q, want %q", raw, got, want)
		}
	}

	// Deterministic allocation regression assertions.
	hdr := dnsmessage.Header{ID: 0x4242, RecursionDesired: true}
	normalName := dnsmessage.MustNewName("api.example.com.")
	rootName := dnsmessage.MustNewName(".")
	qNormal := dnsmessage.Question{Name: normalName, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}
	qRoot := dnsmessage.Question{Name: rootName, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET}

	// Warmup
	_, _ = buildAResponse(hdr, qNormal, ip, fakeIPTTL)
	_, _ = buildAResponse(hdr, qRoot, ip, fakeIPTTL)
	_, _ = buildEmptyDNSResponse(hdr, qNormal, true, dnsmessage.RCodeSuccess)
	_, _ = buildEmptyDNSResponse(hdr, dnsmessage.Question{}, false, dnsmessage.RCodeFormatError)

	if allocs := testing.AllocsPerRun(100, func() {
		resp, err := buildAResponse(hdr, qNormal, ip, fakeIPTTL)
		if err != nil || len(resp) == 0 {
			t.Fatal(err)
		}
		benchTUNRespSink = resp
	}); allocs > 1 {
		t.Fatalf("buildAResponse(normal) allocs/run = %.2f, want <= 1", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		resp, err := buildAResponse(hdr, qRoot, ip, fakeIPTTL)
		if err != nil || len(resp) == 0 {
			t.Fatal(err)
		}
		benchTUNRespSink = resp
	}); allocs > 1 {
		t.Fatalf("buildAResponse(root) allocs/run = %.2f, want <= 1", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		resp, err := buildEmptyDNSResponse(hdr, qNormal, true, dnsmessage.RCodeSuccess)
		if err != nil || len(resp) == 0 {
			t.Fatal(err)
		}
		benchTUNRespSink = resp
	}); allocs > 1 {
		t.Fatalf("buildEmptyDNSResponse(hasQ=true) allocs/run = %.2f, want <= 1", allocs)
	}

	if allocs := testing.AllocsPerRun(100, func() {
		resp, err := buildEmptyDNSResponse(hdr, dnsmessage.Question{}, false, dnsmessage.RCodeFormatError)
		if err != nil || len(resp) == 0 {
			t.Fatal(err)
		}
		benchTUNRespSink = resp
	}); allocs > 1 {
		t.Fatalf("buildEmptyDNSResponse(hasQ=false) allocs/run = %.2f, want <= 1", allocs)
	}

	var mixedName dnsmessage.Name
	copy(mixedName.Data[:], "  API.Example.COM. ")
	mixedName.Length = uint8(len("  API.Example.COM. "))
	var normSink string
	if allocs := testing.AllocsPerRun(100, func() {
		normSink = normalizeDNSName(mixedName)
	}); allocs > 1 {
		t.Fatalf("normalizeDNSName(mixed+dot) allocs/run = %.2f, want <= 1", allocs)
	}
	if normSink != "api.example.com" {
		t.Fatalf("normalizeDNSName(mixed+dot) = %q, want %q", normSink, "api.example.com")
	}
}

type gatedErrExitDialer struct {
	gate   <-chan struct{}
	err    error
	called chan struct{}
	once   sync.Once
}

func (d *gatedErrExitDialer) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, io.EOF
}

func (d *gatedErrExitDialer) OpenUDP(ctx context.Context) (exit.ExitUDPSession, error) {
	d.once.Do(func() {
		if d.called != nil {
			close(d.called)
		}
	})
	select {
	case <-d.gate:
		return nil, d.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type capturePacket struct {
	dst     netip.AddrPort
	payload []byte
}

type captureDirectPacketConn struct {
	sent   chan capturePacket
	closed chan struct{}
	once   sync.Once
}

func newCaptureDirectPacketConn() *captureDirectPacketConn {
	return &captureDirectPacketConn{
		sent:   make(chan capturePacket, 16),
		closed: make(chan struct{}),
	}
}

func (c *captureDirectPacketConn) ReadFrom([]byte) (int, net.Addr, error) {
	<-c.closed
	return 0, nil, net.ErrClosed
}

func (c *captureDirectPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	cp := append([]byte(nil), p...)
	var ap netip.AddrPort
	if ua, ok := addr.(*net.UDPAddr); ok {
		ap = ua.AddrPort()
	}
	select {
	case c.sent <- capturePacket{dst: ap, payload: cp}:
	default:
	}
	return len(p), nil
}

func (c *captureDirectPacketConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

func (c *captureDirectPacketConn) LocalAddr() net.Addr {
	return &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 40000}
}
func (c *captureDirectPacketConn) SetDeadline(time.Time) error      { return nil }
func (c *captureDirectPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (c *captureDirectPacketConn) SetWriteDeadline(time.Time) error { return nil }

func TestHandleUDPPacketAllocsAndPoolLifecycle(t *testing.T) {
	srcIP := netip.MustParseAddr("10.0.0.2")
	const (
		srcPort uint16 = 54321
		dstPort uint16 = 443
	)
	payload := make([]byte, 1200)
	for i := range payload {
		payload[i] = byte(i*17 + 3)
	}

	t.Run("ExitSteadyState_Max1Alloc", func(t *testing.T) {
		sinkDev := newBenchSinkTUN(DefaultMTU)
		eng, err := Start(Config{
			Device: sinkDev,
			MTU:    DefaultMTU,
			Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:   benchExitDialer{},
		})
		if err != nil {
			t.Fatalf("Engine.Start: %v", err)
		}
		defer func() { _ = eng.Close() }()

		fakeIP, ok := eng.fakeIPs.Allocate("api.example.com")
		if !ok {
			t.Fatal("fakeIPs.Allocate failed")
		}
		key := exitUDPKey{srcIP: srcIP, srcPort: srcPort}
		sess := &exitUDPSession{
			key:               key,
			sendCh:            make(chan udpOutboundPkt, 1),
			domainToFake:      make(map[string]netip.Addr),
			fakeToDomain:      make(map[netip.Addr]string),
			pendingFakeByPort: make(map[uint16][]netip.Addr),
			fakeBound:         make(map[netip.AddrPort]struct{}),
			realSent:          make(map[netip.AddrPort]struct{}),
			realToFake:        make(map[netip.AddrPort]netip.Addr),
		}
		eng.udpMu.Lock()
		eng.exitUDPSessions[key] = sess
		eng.udpMu.Unlock()
		defer func() {
			eng.udpMu.Lock()
			delete(eng.exitUDPSessions, key)
			eng.udpMu.Unlock()
		}()

		pkt := buildBenchIPv4UDPPacket(srcIP, srcPort, fakeIP, dstPort, payload)
		defer pkt.DecRef()
		id := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(fakeIP, dstPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort),
		}

		// Warm up pool and verify payload fidelity.
		if !eng.handleUDPPacket(id, pkt) {
			t.Fatal("warmup handleUDPPacket returned false")
		}
		out := <-sess.sendCh
		if out.poolBuf == nil {
			t.Fatal("expected pooled buffer for 1200B payload")
		}
		if !bytes.Equal(out.payload, payload) {
			t.Fatal("payload mismatch")
		}
		out.release()

		allocs := testing.AllocsPerRun(100, func() {
			if !eng.handleUDPPacket(id, pkt) {
				t.Fatal("handleUDPPacket returned false")
			}
			p := <-sess.sendCh
			p.release()
		})
		if !raceDetectorEnabled() && allocs > 1 {
			t.Fatalf("handleUDPPacket steady-state allocs/run = %.2f, want <= 1", allocs)
		}
	})

	t.Run("MultiViewAndOversizedAndIdempotentRelease", func(t *testing.T) {
		sinkDev := newBenchSinkTUN(DefaultMTU)
		eng, err := Start(Config{
			Device: sinkDev,
			MTU:    DefaultMTU,
			Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:   benchExitDialer{},
		})
		if err != nil {
			t.Fatalf("Engine.Start: %v", err)
		}
		defer func() { _ = eng.Close() }()

		fakeIP, ok := eng.fakeIPs.Allocate("multi.example.com")
		if !ok {
			t.Fatal("fakeIPs.Allocate failed")
		}
		key := exitUDPKey{srcIP: srcIP, srcPort: srcPort}
		sess := &exitUDPSession{
			key:    key,
			sendCh: make(chan udpOutboundPkt, 4),
		}
		eng.udpMu.Lock()
		eng.exitUDPSessions[key] = sess
		eng.udpMu.Unlock()
		defer func() {
			eng.udpMu.Lock()
			delete(eng.exitUDPSessions, key)
			eng.udpMu.Unlock()
		}()

		id := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(fakeIP, dstPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort),
		}

		// Multi-view <= 2048B payload uses pooled buffer and copies all views.
		p1 := []byte("part-one-")
		p2 := []byte("part-two-")
		p3 := bytes.Repeat([]byte{0xEE}, 500)
		wantMulti := append(append(append([]byte(nil), p1...), p2...), p3...)
		mvPkt := buildMultiViewIPv4UDPPacket(srcIP, srcPort, fakeIP, dstPort, p1, p2, p3)
		defer mvPkt.DecRef()
		if !eng.handleUDPPacket(id, mvPkt) {
			t.Fatal("multi-view handleUDPPacket returned false")
		}
		out := <-sess.sendCh
		if out.poolBuf == nil || cap(*out.poolBuf) != udpOutboundPoolBufSize {
			t.Fatalf("expected pooled 2048B buf, got %v", out.poolBuf)
		}
		if !bytes.Equal(out.payload, wantMulti) {
			t.Fatalf("multi-view payload mismatch: len(got)=%d len(want)=%d", len(out.payload), len(wantMulti))
		}
		// Release twice to verify idempotency.
		out.release()
		if out.poolBuf != nil || out.payload != nil {
			t.Fatal("release() did not clear poolBuf/payload")
		}
		out.release()

		// Oversized (> 2048B) payload must NOT be pooled.
		bigPayload := bytes.Repeat([]byte{0x7A}, udpOutboundPoolBufSize+256)
		bigPkt := buildBenchIPv4UDPPacket(srcIP, srcPort, fakeIP, dstPort, bigPayload)
		defer bigPkt.DecRef()
		if !eng.handleUDPPacket(id, bigPkt) {
			t.Fatal("oversized handleUDPPacket returned false")
		}
		bigOut := <-sess.sendCh
		if bigOut.poolBuf != nil {
			t.Fatalf("expected nil poolBuf for %dB payload (> %d)", len(bigPayload), udpOutboundPoolBufSize)
		}
		if !bytes.Equal(bigOut.payload, bigPayload) {
			t.Fatalf("oversized payload mismatch: len(got)=%d len(want)=%d", len(bigOut.payload), len(bigPayload))
		}
		bigOut.release()

		// Guard: release() ignores wrong-sized poolBuf.
		wrong := make([]byte, udpOutboundPoolBufSize+64)
		wrongPkt := udpOutboundPkt{payload: wrong, poolBuf: &wrong}
		wrongPkt.release()
		if wrongPkt.poolBuf != nil || wrongPkt.payload != nil {
			t.Fatal("release() should still clear fields for wrong-sized buffer")
		}
	})

	t.Run("SendChFullDrop", func(t *testing.T) {
		sinkDev := newBenchSinkTUN(DefaultMTU)
		eng, err := Start(Config{
			Device: sinkDev,
			MTU:    DefaultMTU,
			Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:   benchExitDialer{},
		})
		if err != nil {
			t.Fatalf("Engine.Start: %v", err)
		}
		defer func() { _ = eng.Close() }()

		fakeIP, ok := eng.fakeIPs.Allocate("full.example.com")
		if !ok {
			t.Fatal("fakeIPs.Allocate failed")
		}
		exitKey := exitUDPKey{srcIP: srcIP, srcPort: srcPort}
		exitSess := &exitUDPSession{
			key:    exitKey,
			sendCh: make(chan udpOutboundPkt, 2),
		}
		directDst := netip.MustParseAddr("93.184.216.34")
		directKey := directUDPKey{srcIP: srcIP, srcPort: srcPort + 1, isV6: false}
		directSess := &directUDPSession{
			key:    directKey,
			sendCh: make(chan udpOutboundPkt, 2),
		}
		eng.udpMu.Lock()
		eng.exitUDPSessions[exitKey] = exitSess
		eng.directUDPSessions[directKey] = directSess
		eng.udpMu.Unlock()
		defer func() {
			eng.udpMu.Lock()
			delete(eng.exitUDPSessions, exitKey)
			delete(eng.directUDPSessions, directKey)
			eng.udpMu.Unlock()
		}()

		exitPkt := buildBenchIPv4UDPPacket(srcIP, srcPort, fakeIP, dstPort, payload)
		defer exitPkt.DecRef()
		exitID := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(fakeIP, dstPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort),
		}
		// Fill exit sendCh (cap 2) + 2 drops.
		for i := 0; i < 4; i++ {
			if !eng.handleUDPPacket(exitID, exitPkt) {
				t.Fatalf("exit handleUDPPacket[%d] returned false", i)
			}
		}
		if len(exitSess.sendCh) != 2 {
			t.Fatalf("exit sendCh len = %d, want 2", len(exitSess.sendCh))
		}
		drainUDPSendCh(exitSess.sendCh)

		// Direct STUN path (always direct even in ModeAll): fill cap 2 + 2 drops.
		directPkt := buildBenchIPv4UDPPacket(srcIP, srcPort+1, directDst, stunUDPPort, payload)
		defer directPkt.DecRef()
		directID := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(directDst, stunUDPPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort+1),
		}
		for i := 0; i < 4; i++ {
			if !eng.handleUDPPacket(directID, directPkt) {
				t.Fatalf("direct handleUDPPacket[%d] returned false", i)
			}
		}
		if len(directSess.sendCh) != 2 {
			t.Fatalf("direct sendCh len = %d, want 2", len(directSess.sendCh))
		}
		drainUDPSendCh(directSess.sendCh)
	})

	t.Run("UDPSemFullDrop", func(t *testing.T) {
		sinkDev := newBenchSinkTUN(DefaultMTU)
		eng, err := Start(Config{
			Device:         sinkDev,
			MTU:            DefaultMTU,
			MaxInFlightUDP: 1,
			Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:           benchExitDialer{},
		})
		if err != nil {
			t.Fatalf("Engine.Start: %v", err)
		}
		defer func() { _ = eng.Close() }()

		// Occupy the single udpSem slot.
		eng.udpSem <- struct{}{}
		defer func() { <-eng.udpSem }()

		fakeIP, ok := eng.fakeIPs.Allocate("semfull.example.com")
		if !ok {
			t.Fatal("fakeIPs.Allocate failed")
		}
		exitPkt := buildBenchIPv4UDPPacket(srcIP, srcPort, fakeIP, dstPort, payload)
		defer exitPkt.DecRef()
		exitID := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(fakeIP, dstPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort),
		}
		if !eng.handleUDPPacket(exitID, exitPkt) {
			t.Fatal("exit udpSem-full handleUDPPacket should consume/drop silently (true)")
		}

		directDst := netip.MustParseAddr("93.184.216.34")
		directPkt := buildBenchIPv4UDPPacket(srcIP, srcPort+2, directDst, stunUDPPort, payload)
		defer directPkt.DecRef()
		directID := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(directDst, stunUDPPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort+2),
		}
		if !eng.handleUDPPacket(directID, directPkt) {
			t.Fatal("direct udpSem-full handleUDPPacket should consume/drop silently (true)")
		}
	})

	t.Run("ErrNoExitNodeRedispatchAndFakeIPDrop", func(t *testing.T) {
		gate := make(chan struct{})
		called := make(chan struct{})
		dialer := &gatedErrExitDialer{
			gate:   gate,
			err:    exit.ErrNoExitNode,
			called: called,
		}
		capConn := newCaptureDirectPacketConn()

		sinkDev := newBenchSinkTUN(DefaultMTU)
		eng, err := Start(Config{
			Device:         sinkDev,
			MTU:            DefaultMTU,
			UDPIdleTimeout: 2 * time.Second,
			Router:         exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:           dialer,
		})
		if err != nil {
			t.Fatalf("Engine.Start: %v", err)
		}
		eng.listenDirectUDPFn = func(context.Context, string, func(int) error) (net.PacketConn, error) {
			return capConn, nil
		}
		defer func() { _ = eng.Close() }()

		realDst := netip.MustParseAddr("93.184.216.34")
		fakeDst, ok := eng.fakeIPs.Allocate("drop-fake.example.com")
		if !ok {
			t.Fatal("fakeIPs.Allocate failed")
		}

		realPayload := []byte("real-ip-survives-redispatch-0123456789")
		fakePayload := []byte("fake-ip-must-be-dropped-and-released")

		realPkt := buildBenchIPv4UDPPacket(srcIP, srcPort, realDst, dstPort, realPayload)
		defer realPkt.DecRef()
		realID := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(realDst, dstPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort),
		}
		if !eng.handleUDPPacket(realID, realPkt) {
			t.Fatal("handleUDPPacket(real) returned false")
		}

		// Wait until OpenUDP has been entered, then enqueue a Fake-IP packet on the same session.
		select {
		case <-called:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for OpenUDP call")
		}

		fakePkt := buildBenchIPv4UDPPacket(srcIP, srcPort, fakeDst, dstPort, fakePayload)
		defer fakePkt.DecRef()
		fakeID := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(fakeDst, dstPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort),
		}
		if !eng.handleUDPPacket(fakeID, fakePkt) {
			t.Fatal("handleUDPPacket(fake) returned false")
		}

		// Unblock OpenUDP -> returns exit.ErrNoExitNode.
		close(gate)

		select {
		case got := <-capConn.sent:
			if got.dst != netip.AddrPortFrom(realDst, dstPort) {
				t.Fatalf("re-dispatched dst = %v, want %v", got.dst, netip.AddrPortFrom(realDst, dstPort))
			}
			if !bytes.Equal(got.payload, realPayload) {
				t.Fatalf("re-dispatched payload = %q, want %q", got.payload, realPayload)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for re-dispatched direct UDP packet")
		}

		// Fake-IP packet must NOT be sent directly.
		select {
		case extra := <-capConn.sent:
			t.Fatalf("unexpected second direct UDP packet: dst=%v payload=%q", extra.dst, extra.payload)
		case <-time.After(50 * time.Millisecond):
		}
	})

	t.Run("SessionCloseDrainsQueuedPackets", func(t *testing.T) {
		gate := make(chan struct{})
		called := make(chan struct{})
		dialer := &gatedErrExitDialer{
			gate:   gate,
			err:    errors.New("unreachable"),
			called: called,
		}
		sinkDev := newBenchSinkTUN(DefaultMTU)
		eng, err := Start(Config{
			Device: sinkDev,
			MTU:    DefaultMTU,
			Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:   dialer,
		})
		if err != nil {
			t.Fatalf("Engine.Start: %v", err)
		}

		fakeDst, ok := eng.fakeIPs.Allocate("close-drain.example.com")
		if !ok {
			_ = eng.Close()
			t.Fatal("fakeIPs.Allocate failed")
		}
		pkt := buildBenchIPv4UDPPacket(srcIP, srcPort, fakeDst, dstPort, payload)
		defer pkt.DecRef()
		id := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(fakeDst, dstPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort),
		}

		if !eng.handleUDPPacket(id, pkt) {
			_ = eng.Close()
			t.Fatal("handleUDPPacket[0] returned false")
		}
		select {
		case <-called:
		case <-time.After(2 * time.Second):
			_ = eng.Close()
			t.Fatal("timed out waiting for OpenUDP call")
		}
		// Queue additional pooled packets while OpenUDP is blocked.
		for i := 0; i < 4; i++ {
			if !eng.handleUDPPacket(id, pkt) {
				_ = eng.Close()
				t.Fatalf("handleUDPPacket[%d] returned false", i+1)
			}
		}

		eng.udpMu.Lock()
		sess := eng.exitUDPSessions[exitUDPKey{srcIP: srcIP, srcPort: srcPort}]
		eng.udpMu.Unlock()
		if sess == nil {
			_ = eng.Close()
			t.Fatal("expected active exitUDPSession")
		}

		// Close cancels sessCtx -> OpenUDP returns ctx.Err() -> defer drains sess.sendCh.
		if err := eng.Close(); err != nil {
			t.Fatalf("eng.Close: %v", err)
		}
		if rem := len(sess.sendCh); rem != 0 {
			t.Fatalf("sess.sendCh still holds %d undrained packets after Close", rem)
		}
	})
}
