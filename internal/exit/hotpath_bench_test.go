package exit

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"
)

var (
	benchExitTarget TargetAddr
	benchExitBytes  []byte
	benchExitFrags  [][]byte
	benchExitFrame  UDPFrame
	benchExitBool   bool
)

// benchNoopDatagramConn is a zero-allocation datagramConn sink.
type benchNoopDatagramConn struct{}

func (benchNoopDatagramConn) SendDatagram([]byte) error { return nil }

// benchExitMemConn is a reusable zero-allocation in-memory net.Conn for splice
// benchmarks. It intentionally omits io.ReaderFrom and io.WriterTo.
type benchExitMemConn struct {
	readData []byte
	readOff  int
}

func (c *benchExitMemConn) Reset() {
	c.readOff = 0
}

func (c *benchExitMemConn) Read(p []byte) (int, error) {
	if c.readOff >= len(c.readData) {
		return 0, io.EOF
	}
	n := copy(p, c.readData[c.readOff:])
	c.readOff += n
	return n, nil
}

func (c *benchExitMemConn) Write(p []byte) (int, error)      { return len(p), nil }
func (c *benchExitMemConn) Close() error                     { return nil }
func (c *benchExitMemConn) CloseWrite() error                { return nil }
func (c *benchExitMemConn) LocalAddr() net.Addr              { return benchExitDummyAddr{} }
func (c *benchExitMemConn) RemoteAddr() net.Addr             { return benchExitDummyAddr{} }
func (c *benchExitMemConn) SetDeadline(time.Time) error      { return nil }
func (c *benchExitMemConn) SetReadDeadline(time.Time) error  { return nil }
func (c *benchExitMemConn) SetWriteDeadline(time.Time) error { return nil }

type benchExitDummyAddr struct{}

func (benchExitDummyAddr) Network() string { return "tcp" }
func (benchExitDummyAddr) String() string  { return "127.0.0.1:0" }

func benchUDPTargets() (ipv4Target, ipv6Target, domainTarget TargetAddr) {
	ipv4Target = TargetAddr{
		ATYP: AtypIPv4,
		IP:   netip.MustParseAddr("93.184.216.34"),
		Port: 443,
	}
	ipv6Target = TargetAddr{
		ATYP: AtypIPv6,
		IP:   netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
		Port: 443,
	}
	domainTarget = TargetAddr{
		ATYP:   AtypDomain,
		Domain: "api.example.com",
		Port:   443,
	}
	return ipv4Target, ipv6Target, domainTarget
}

func BenchmarkParseSOCKS5UDPRequest(b *testing.B) {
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
		b.Run(tc.name, func(b *testing.B) {
			pkt, err := appendSOCKS5UDPResponse(nil, tc.target, payload)
			if err != nil {
				b.Fatal(err)
			}
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				target, data, err := parseSOCKS5UDPRequest(pkt)
				if err != nil {
					b.Fatal(err)
				}
				benchExitTarget = target
				benchExitBytes = data
			}
		})
	}
}

func BenchmarkAppendSOCKS5UDPResponse(b *testing.B) {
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
		b.Run(tc.name, func(b *testing.B) {
			dst := make([]byte, 0, 2048)
			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				out, err := appendSOCKS5UDPResponse(dst[:0], tc.target, payload)
				if err != nil {
					b.Fatal(err)
				}
				benchExitBytes = out
			}
		})
	}
}

func BenchmarkFragmentUDP(b *testing.B) {
	ipv4T, _, domT := benchUDPTargets()
	payload1200 := make([]byte, 1200)
	payload3000 := make([]byte, 3000)

	cases := []struct {
		name    string
		target  TargetAddr
		payload []byte
		maxSize int
	}{
		{name: "Single1200B_IPv4", target: ipv4T, payload: payload1200, maxSize: MaxUDPDatagramProbeSize},
		{name: "Single1200B_Domain", target: domT, payload: payload1200, maxSize: MaxUDPDatagramProbeSize},
		{name: "Multi3000B_IPv4", target: ipv4T, payload: payload3000, maxSize: DefaultUDPMaxDatagramDirect},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.SetBytes(int64(len(tc.payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				frags, err := FragmentUDP(1, uint16(i), tc.target, tc.payload, tc.maxSize)
				if err != nil {
					b.Fatal(err)
				}
				benchExitFrags = frags
			}
		})
	}
}

func BenchmarkDecodeUDPFrame(b *testing.B) {
	ipv4T, ipv6T, domT := benchUDPTargets()
	payload := make([]byte, 1200)

	cases := []struct {
		name   string
		target TargetAddr
	}{
		{name: "IPv4", target: ipv4T},
		{name: "IPv6", target: ipv6T},
		{name: "Domain", target: domT},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			frags, err := FragmentUDP(7, 42, tc.target, payload, MaxUDPDatagramProbeSize)
			if err != nil || len(frags) != 1 {
				b.Fatalf("FragmentUDP: len=%d err=%v", len(frags), err)
			}
			wire := frags[0]

			b.SetBytes(int64(len(payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				f, err := DecodeUDPFrame(wire)
				if err != nil {
					b.Fatal(err)
				}
				benchExitFrame = f
			}
		})
	}
}

func BenchmarkUDPReassemblerPush(b *testing.B) {
	ipv4T, _, _ := benchUDPTargets()

	b.Run("SingleFastPath", func(b *testing.B) {
		r := newUDPReassembler(nil)
		payload := make([]byte, 1200)
		frame := UDPFrame{
			SessionID: 1,
			PacketID:  1,
			FragTotal: 1,
			FragID:    0,
			Target:    ipv4T,
			Payload:   payload,
		}

		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			target, data, ok := r.Push(frame)
			if !ok {
				b.Fatal("Push returned false on single-fragment fast path")
			}
			benchExitTarget = target
			benchExitBytes = data
			benchExitBool = ok
		}
	})

	b.Run("Fragmented3x1000B", func(b *testing.B) {
		now := time.Unix(1700000000, 0)
		r := newUDPReassembler(func() time.Time { return now })
		chunks := [3][]byte{
			make([]byte, 1000),
			make([]byte, 1000),
			make([]byte, 1000),
		}
		frames := [3]UDPFrame{
			{SessionID: 1, FragTotal: 3, FragID: 0, Target: ipv4T, Payload: chunks[0]},
			{SessionID: 1, FragTotal: 3, FragID: 1, Target: ipv4T, Payload: chunks[1]},
			{SessionID: 1, FragTotal: 3, FragID: 2, Target: ipv4T, Payload: chunks[2]},
		}

		b.SetBytes(3000)
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			pktID := uint16(i)
			frames[0].PacketID = pktID
			frames[1].PacketID = pktID
			frames[2].PacketID = pktID
			if _, _, ok := r.Push(frames[0]); ok {
				b.Fatal("unexpected completion after frag 0")
			}
			if _, _, ok := r.Push(frames[1]); ok {
				b.Fatal("unexpected completion after frag 1")
			}
			target, data, ok := r.Push(frames[2])
			if !ok || len(data) != 3000 {
				b.Fatalf("reassembly failed: ok=%v len=%d", ok, len(data))
			}
			benchExitTarget = target
			benchExitBytes = data
			benchExitBool = ok
		}
	})
}

func BenchmarkDatagramSenderSend(b *testing.B) {
	ipv4T, _, domT := benchUDPTargets()
	payload1200 := make([]byte, 1200)
	payload2400 := make([]byte, 2400)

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
		b.Run(tc.name, func(b *testing.B) {
			sender := newDatagramSender(benchNoopDatagramConn{}, MaxUDPDatagramProbeSize)
			sender.SetMaxSize(MaxUDPDatagramProbeSize)
			var pktID uint16
			nextID := func() uint16 {
				pktID++
				return pktID
			}

			b.SetBytes(int64(len(tc.payload)))
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if err := sender.Send(1, nextID, tc.target, tc.payload); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

func BenchmarkMixedServerShouldRouteDirect(b *testing.B) {
	srv, err := NewMixedServer(MixedConfig{
		Addr:             "127.0.0.1:0",
		DirectWhenNoExit: true,
		DirectHosts:      []string{"relay.example.com"},
		ResolveDirect: func(_ context.Context, _ string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		},
	})
	if err != nil {
		b.Fatalf("NewMixedServer: %v", err)
	}
	if srv.seedDone != nil {
		<-srv.seedDone
	}
	srv.AddBypassIP(netip.MustParseAddr("203.0.113.10"))

	cases := []struct {
		name string
		host string
		want bool
	}{
		{name: "PublicIPv4", host: "93.184.216.34", want: false},
		{name: "BypassIPv4", host: "203.0.113.10", want: true},
		{name: "PublicDomain", host: "api.example.com", want: false},
		{name: "TunnDomain", host: "workstation-a.tunn", want: false},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			if got := srv.ShouldRouteDirect(tc.host); got != tc.want {
				b.Fatalf("ShouldRouteDirect(%q) = %v, want %v", tc.host, got, tc.want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchExitBool = srv.ShouldRouteDirect(tc.host)
			}
		})
	}

	b.StopTimer()
	_ = srv.Close()
}

func BenchmarkHasTunnSuffix(b *testing.B) {
	cases := []struct {
		name string
		host string
		want bool
	}{
		{name: "Match", host: "workstation-a.tunn", want: true},
		{name: "NoMatch", host: "api.example.com", want: false},
		{name: "UpperWithDot", host: "WORKSTATION-A.TUNN.", want: true},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			if got := hasTunnSuffix(tc.host); got != tc.want {
				b.Fatalf("hasTunnSuffix(%q) = %v, want %v", tc.host, got, tc.want)
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				benchExitBool = hasTunnSuffix(tc.host)
			}
		})
	}
}

func BenchmarkMixedSpliceTunnel(b *testing.B) {
	srv, err := NewMixedServer(MixedConfig{
		Addr:             "127.0.0.1:0",
		DirectWhenNoExit: true,
	})
	if err != nil {
		b.Fatalf("NewMixedServer: %v", err)
	}

	const totalBytes = 64 << 10
	const halfBytes = totalBytes / 2
	clientData := make([]byte, halfBytes)
	upstreamData := make([]byte, halfBytes)
	for i := range clientData {
		clientData[i] = byte(i)
		upstreamData[i] = byte(i ^ 0xA5)
	}
	clientConn := &benchExitMemConn{readData: clientData}
	upstreamConn := &benchExitMemConn{readData: upstreamData}
	br := bufio.NewReaderSize(clientConn, 4096)

	b.SetBytes(totalBytes)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		clientConn.Reset()
		upstreamConn.Reset()
		br.Reset(clientConn)
		srv.spliceTunnel(clientConn, br, upstreamConn, "example.com", 443)
	}
	b.StopTimer()
	_ = srv.Close()
}
