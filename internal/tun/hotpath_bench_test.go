package tun

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/stack"

	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
)

// benchSinkTUN is a zero-allocation wireguard-go tun.Device sink used by
// hot-path benchmarks so measurements reflect production code rather than
// test-harness packet copies.
type benchSinkTUN struct {
	mtu       int
	events    chan tun.Event
	closed    chan struct{}
	closeOnce sync.Once
}

func newBenchSinkTUN(mtu int) *benchSinkTUN {
	return &benchSinkTUN{
		mtu:    mtu,
		events: make(chan tun.Event, 1),
		closed: make(chan struct{}),
	}
}

func (s *benchSinkTUN) File() *os.File { return nil }

func (s *benchSinkTUN) Read(_ [][]byte, _ []int, _ int) (int, error) {
	<-s.closed
	return 0, os.ErrClosed
}

func (s *benchSinkTUN) Write(bufs [][]byte, _ int) (int, error) {
	return len(bufs), nil
}

func (s *benchSinkTUN) MTU() (int, error)        { return s.mtu, nil }
func (s *benchSinkTUN) Name() (string, error)    { return "bench-sink-tun", nil }
func (s *benchSinkTUN) Events() <-chan tun.Event { return s.events }
func (s *benchSinkTUN) BatchSize() int           { return 1 }

func (s *benchSinkTUN) Close() error {
	s.closeOnce.Do(func() {
		close(s.closed)
		close(s.events)
	})
	return nil
}

// benchExitDialer satisfies ExitDialer so Engine.exitActive() returns true
// without performing any network I/O.
type benchExitDialer struct{}

func (benchExitDialer) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, io.EOF
}

func (benchExitDialer) OpenUDP(context.Context) (exit.ExitUDPSession, error) {
	return nil, io.EOF
}

// benchMemConn is a reusable zero-allocation in-memory net.Conn for splice
// benchmarks. It intentionally omits io.ReaderFrom and io.WriterTo so
// io.CopyBuffer exercises the real pooled buffer copy loop.
type benchMemConn struct {
	readData []byte
	readOff  int
}

func (c *benchMemConn) Reset() {
	c.readOff = 0
}

func (c *benchMemConn) Read(p []byte) (int, error) {
	if c.readOff >= len(c.readData) {
		return 0, io.EOF
	}
	n := copy(p, c.readData[c.readOff:])
	c.readOff += n
	return n, nil
}

func (c *benchMemConn) Write(p []byte) (int, error) {
	return len(p), nil
}

func (c *benchMemConn) Close() error                     { return nil }
func (c *benchMemConn) CloseWrite() error                { return nil }
func (c *benchMemConn) LocalAddr() net.Addr              { return benchDummyAddr{} }
func (c *benchMemConn) RemoteAddr() net.Addr             { return benchDummyAddr{} }
func (c *benchMemConn) SetDeadline(time.Time) error      { return nil }
func (c *benchMemConn) SetReadDeadline(time.Time) error  { return nil }
func (c *benchMemConn) SetWriteDeadline(time.Time) error { return nil }

type benchDummyAddr struct{}

func (benchDummyAddr) Network() string { return "tcp" }
func (benchDummyAddr) String() string  { return "127.0.0.1:0" }

func buildBenchDNSQuery(b *testing.B, domain string, qtype dnsmessage.Type) []byte {
	b.Helper()
	name := domain
	if len(name) == 0 || name[len(name)-1] != '.' {
		name += "."
	}
	mustName, err := dnsmessage.NewName(name)
	if err != nil {
		b.Fatalf("dnsmessage.NewName(%q): %v", name, err)
	}
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:               0x4242,
		RecursionDesired: true,
	})
	if err := builder.StartQuestions(); err != nil {
		b.Fatal(err)
	}
	if err := builder.Question(dnsmessage.Question{
		Name:  mustName,
		Type:  qtype,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		b.Fatal(err)
	}
	raw, err := builder.Finish()
	if err != nil {
		b.Fatal(err)
	}
	return raw
}

func buildBenchDirectDNSResponse(b *testing.B, domain string) []byte {
	b.Helper()
	mustName, err := dnsmessage.NewName(domain + ".")
	if err != nil {
		b.Fatalf("dnsmessage.NewName(%q): %v", domain, err)
	}
	builder := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID:                 0x4242,
		Response:           true,
		RecursionDesired:   true,
		RecursionAvailable: true,
		RCode:              dnsmessage.RCodeSuccess,
	})
	builder.EnableCompression()
	if err := builder.StartQuestions(); err != nil {
		b.Fatal(err)
	}
	if err := builder.Question(dnsmessage.Question{
		Name:  mustName,
		Type:  dnsmessage.TypeA,
		Class: dnsmessage.ClassINET,
	}); err != nil {
		b.Fatal(err)
	}
	if err := builder.StartAnswers(); err != nil {
		b.Fatal(err)
	}
	for _, ip := range [][4]byte{{93, 184, 216, 34}, {93, 184, 216, 35}} {
		if err := builder.AResource(dnsmessage.ResourceHeader{
			Name:  mustName,
			Type:  dnsmessage.TypeA,
			Class: dnsmessage.ClassINET,
			TTL:   60,
		}, dnsmessage.AResource{A: ip}); err != nil {
			b.Fatal(err)
		}
	}
	for _, ipStr := range []string{"2606:2800:220:1:248:1893:25c8:1946", "2606:2800:220:1:248:1893:25c8:1947"} {
		ip16 := netip.MustParseAddr(ipStr).As16()
		if err := builder.AAAAResource(dnsmessage.ResourceHeader{
			Name:  mustName,
			Type:  dnsmessage.TypeAAAA,
			Class: dnsmessage.ClassINET,
			TTL:   60,
		}, dnsmessage.AAAAResource{AAAA: ip16}); err != nil {
			b.Fatal(err)
		}
	}
	raw, err := builder.Finish()
	if err != nil {
		b.Fatal(err)
	}
	return raw
}

func buildBenchIPv4UDPPacket(srcIP netip.Addr, srcPort uint16, dstIP netip.Addr, dstPort uint16, payload []byte) *stack.PacketBuffer {
	pkt := stack.NewPacketBuffer(stack.PacketBufferOptions{
		ReserveHeaderBytes: header.IPv4MinimumSize + header.UDPMinimumSize,
		Payload:            buffer.MakeWithData(payload),
	})
	pkt.NetworkProtocolNumber = header.IPv4ProtocolNumber
	pkt.TransportProtocolNumber = header.UDPProtocolNumber
	pkt.RXChecksumValidated = true

	udpHdr := header.UDP(pkt.TransportHeader().Push(header.UDPMinimumSize))
	udpHdr.Encode(&header.UDPFields{
		SrcPort: srcPort,
		DstPort: dstPort,
		Length:  uint16(header.UDPMinimumSize + len(payload)),
	})

	ipHdr := header.IPv4(pkt.NetworkHeader().Push(header.IPv4MinimumSize))
	ipHdr.Encode(&header.IPv4Fields{
		TotalLength: uint16(header.IPv4MinimumSize + header.UDPMinimumSize + len(payload)),
		TTL:         64,
		Protocol:    uint8(header.UDPProtocolNumber),
		SrcAddr:     srcIP,
		DstAddr:     dstIP,
	})
	return pkt
}

var (
	benchTUNRespSink   []byte
	benchTUNParsedSink *parsedDNSQuery
	benchTUNBoolSink   bool
	benchTUNAddrSink   netip.Addr
	benchTUNPortSink   uint16
)

func BenchmarkDNSHandleLocalFakeIP(b *testing.B) {
	router := exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll})
	router.SetDirectHosts([]string{"direct.example.com"})

	newHandler := func(capacity int) *dnsHandler {
		pool, err := newFakeIPPool(DefaultFakeIPPrefix, DefaultDNSAddr, DefaultLocalAddr, capacity)
		if err != nil {
			b.Fatalf("newFakeIPPool: %v", err)
		}
		return &dnsHandler{
			router:     router,
			fakeIPs:    pool,
			realIPs:    newRealIPCache(realIPCacheLimit, realIPCacheTTL),
			dnsAddr:    DefaultDNSAddr,
			localAddr:  DefaultLocalAddr,
			exitActive: func() bool { return true },
		}
	}

	b.Run("TypeA_CacheHit", func(b *testing.B) {
		h := newHandler(DefaultFakeIPPoolSize)
		rawQuery := buildBenchDNSQuery(b, "api.example.com", dnsmessage.TypeA)
		// Warm the mapping so every measured iteration hits the LRU fast path.
		if _, _, handled, err := h.handleLocal(rawQuery); !handled || err != nil {
			b.Fatalf("warmup handleLocal: handled=%v err=%v", handled, err)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			resp, _, handled, err := h.handleLocal(rawQuery)
			if !handled || err != nil {
				b.Fatalf("handleLocal: handled=%v err=%v", handled, err)
			}
			benchTUNRespSink = resp
		}
	})

	b.Run("TypeA_Evict", func(b *testing.B) {
		const poolCap = 64
		const numDomains = 128
		h := newHandler(poolCap)
		queries := make([][]byte, numDomains)
		for i := range queries {
			queries[i] = buildBenchDNSQuery(b, fmt.Sprintf("host-%03d.example.com", i), dnsmessage.TypeA)
		}
		// Fill the pool to capacity before timing so every measured call evicts.
		for i := 0; i < poolCap; i++ {
			if _, _, handled, err := h.handleLocal(queries[i]); !handled || err != nil {
				b.Fatalf("warmup handleLocal[%d]: handled=%v err=%v", i, handled, err)
			}
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			q := queries[(poolCap+i)%numDomains]
			resp, _, handled, err := h.handleLocal(q)
			if !handled || err != nil {
				b.Fatalf("handleLocal: handled=%v err=%v", handled, err)
			}
			benchTUNRespSink = resp
		}
	})

	b.Run("TypeAAAA", func(b *testing.B) {
		h := newHandler(DefaultFakeIPPoolSize)
		rawQuery := buildBenchDNSQuery(b, "api.example.com", dnsmessage.TypeAAAA)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			resp, _, handled, err := h.handleLocal(rawQuery)
			if !handled || err != nil {
				b.Fatalf("handleLocal: handled=%v err=%v", handled, err)
			}
			benchTUNRespSink = resp
		}
	})

	b.Run("ActionDirect_Parse", func(b *testing.B) {
		h := newHandler(DefaultFakeIPPoolSize)
		rawQuery := buildBenchDNSQuery(b, "direct.example.com", dnsmessage.TypeA)

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			_, direct, handled, err := h.handleLocal(rawQuery)
			if handled || err != nil || direct == nil {
				b.Fatalf("handleLocal direct: handled=%v err=%v direct=%v", handled, err, direct)
			}
			benchTUNParsedSink = direct
		}
	})
}

func BenchmarkDNSRecordDirectAnswers(b *testing.B) {
	pool, err := newFakeIPPool(DefaultFakeIPPrefix, DefaultDNSAddr, DefaultLocalAddr, DefaultFakeIPPoolSize)
	if err != nil {
		b.Fatalf("newFakeIPPool: %v", err)
	}
	h := &dnsHandler{
		fakeIPs: pool,
		realIPs: newRealIPCache(realIPCacheLimit, realIPCacheTTL),
	}
	rawResp := buildBenchDirectDNSResponse(b, "cdn.example.com")

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		h.recordDirectAnswers("cdn.example.com", rawResp)
	}
}

func BenchmarkTUNLinkEndpointWritePackets(b *testing.B) {
	srcIP := netip.MustParseAddr("198.18.0.10")
	dstIP := netip.MustParseAddr("10.0.0.2")
	payload := make([]byte, 1200)
	for i := range payload {
		payload[i] = byte(i)
	}

	run := func(b *testing.B, batchCount int) {
		sinkDev := newBenchSinkTUN(DefaultMTU)
		ep := newTUNLinkEndpoint(sinkDev, DefaultMTU, nil, nil)

		var pkts stack.PacketBufferList
		for i := 0; i < batchCount; i++ {
			pkts.PushBack(buildBenchIPv4UDPPacket(srcIP, 443, dstIP, uint16(50000+i), payload))
		}

		b.SetBytes(int64(batchCount * len(payload)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			n, terr := ep.WritePackets(pkts)
			if terr != nil || n != batchCount {
				b.Fatalf("WritePackets: n=%d err=%v", n, terr)
			}
		}
		b.StopTimer()
		pkts.DecRef()
		ep.Close()
		ep.Wait()
	}

	b.Run("Single1200B", func(b *testing.B) { run(b, 1) })
	b.Run("Batch8x1200B", func(b *testing.B) { run(b, 8) })
}

func BenchmarkTUNWriteUDPReply(b *testing.B) {
	sinkDev := newBenchSinkTUN(DefaultMTU)
	eng, err := Start(Config{
		Device: sinkDev,
		MTU:    DefaultMTU,
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
	})
	if err != nil {
		b.Fatalf("Engine.Start: %v", err)
	}

	srcIP := netip.MustParseAddr("198.18.0.10")
	dstIP := netip.MustParseAddr("10.0.0.2")
	payload := make([]byte, 1200)
	for i := range payload {
		payload[i] = byte(i)
	}

	b.SetBytes(int64(len(payload)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if err := eng.writeUDPReply(srcIP, 443, dstIP, 54321, payload); err != nil {
			b.Fatalf("writeUDPReply: %v", err)
		}
	}
	b.StopTimer()
	_ = eng.Close()
}

func BenchmarkTUNHandleUDPPacket(b *testing.B) {
	srcIP := netip.MustParseAddr("10.0.0.2")
	const (
		srcPort uint16 = 54321
		dstPort uint16 = 443
	)
	payload := make([]byte, 1200)
	for i := range payload {
		payload[i] = byte(i)
	}

	b.Run("ExitSteadyState", func(b *testing.B) {
		sinkDev := newBenchSinkTUN(DefaultMTU)
		eng, err := Start(Config{
			Device: sinkDev,
			MTU:    DefaultMTU,
			Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
			Exit:   benchExitDialer{},
		})
		if err != nil {
			b.Fatalf("Engine.Start: %v", err)
		}

		fakeIP, ok := eng.fakeIPs.Allocate("api.example.com")
		if !ok {
			_ = eng.Close()
			b.Fatal("fakeIPs.Allocate failed")
		}

		key := exitUDPKey{srcIP: srcIP, srcPort: srcPort}
		sess := &exitUDPSession{
			key:               key,
			sendCh:            make(chan udpOutboundPkt, udpSessionSendQueueSize),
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

		stopDrain := make(chan struct{})
		var drainWG sync.WaitGroup
		drainWG.Add(1)
		go func() {
			defer drainWG.Done()
			for {
				select {
				case pkt := <-sess.sendCh:
					pkt.release()
				case <-stopDrain:
					return
				}
			}
		}()

		pkt := buildBenchIPv4UDPPacket(srcIP, srcPort, fakeIP, dstPort, payload)
		id := stack.TransportEndpointID{
			Local:  netip.AddrPortFrom(fakeIP, dstPort),
			Remote: netip.AddrPortFrom(srcIP, srcPort),
		}

		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			if !eng.handleUDPPacket(id, pkt) {
				b.Fatal("handleUDPPacket returned false")
			}
		}
		b.StopTimer()

		eng.udpMu.Lock()
		delete(eng.exitUDPSessions, key)
		eng.udpMu.Unlock()
		close(stopDrain)
		drainWG.Wait()
		pkt.DecRef()
		_ = eng.Close()
	})

	b.Run("SessionRecordAndResolve", func(b *testing.B) {
		pool, err := newFakeIPPool(DefaultFakeIPPrefix, DefaultDNSAddr, DefaultLocalAddr, DefaultFakeIPPoolSize)
		if err != nil {
			b.Fatalf("newFakeIPPool: %v", err)
		}
		fakeIP, ok := pool.Allocate("api.example.com")
		if !ok {
			b.Fatal("pool.Allocate failed")
		}
		realIP := netip.MustParseAddr("93.184.216.34")
		sess := &exitUDPSession{
			key:               exitUDPKey{srcIP: srcIP, srcPort: srcPort},
			domainToFake:      make(map[string]netip.Addr),
			fakeToDomain:      make(map[netip.Addr]string),
			pendingFakeByPort: make(map[uint16][]netip.Addr),
			fakeBound:         make(map[netip.AddrPort]struct{}),
			realSent:          make(map[netip.AddrPort]struct{}),
			realToFake:        make(map[netip.AddrPort]netip.Addr),
		}
		outPkt := udpOutboundPkt{
			dstIP:    fakeIP,
			dstPort:  dstPort,
			target:   "api.example.com",
			isFakeIP: true,
			payload:  payload,
		}
		replyTarget := exit.TargetAddr{
			ATYP: exit.AtypIPv4,
			IP:   realIP,
			Port: dstPort,
		}
		// Seed initial outbound + reply binding so steady-state lookups hit realToFake.
		sess.recordOutbound(outPkt)
		if gotIP, gotPort, ok := sess.resolveReplySourceWithLookup(replyTarget, pool.LookupIP); !ok || gotIP != fakeIP || gotPort != dstPort {
			b.Fatalf("warmup resolveReplySourceWithLookup = (%v, %d, %v)", gotIP, gotPort, ok)
		}

		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			sess.recordOutbound(outPkt)
			ip, port, ok := sess.resolveReplySourceWithLookup(replyTarget, pool.LookupIP)
			if !ok {
				b.Fatal("resolveReplySourceWithLookup returned false")
			}
			benchTUNAddrSink = ip
			benchTUNPortSink = port
			benchTUNBoolSink = ok
		}
	})
}

func BenchmarkTUNSpliceTCP(b *testing.B) {
	sinkDev := newBenchSinkTUN(DefaultMTU)
	eng, err := Start(Config{
		Device: sinkDev,
		MTU:    DefaultMTU,
		Router: exitroute.New(exitroute.Policy{Mode: exitroute.ModeAll}),
	})
	if err != nil {
		b.Fatalf("Engine.Start: %v", err)
	}

	const totalBytes = 64 << 10
	const halfBytes = totalBytes / 2
	clientData := make([]byte, halfBytes)
	upstreamData := make([]byte, halfBytes)
	for i := range clientData {
		clientData[i] = byte(i)
		upstreamData[i] = byte(i ^ 0x5A)
	}
	clientConn := &benchMemConn{readData: clientData}
	upstreamConn := &benchMemConn{readData: upstreamData}

	// Warm both sync.Pool buffers before timing.
	eng.spliceTCP(clientConn, upstreamConn, nil)

	b.SetBytes(totalBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clientConn.Reset()
		upstreamConn.Reset()
		eng.spliceTCP(clientConn, upstreamConn, nil)
	}
	b.StopTimer()
	_ = eng.Close()
}
