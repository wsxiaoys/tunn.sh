package linktest

import (
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
)

func TestFakeClockTimersAndWait(t *testing.T) {
	t.Parallel()
	start := time.Unix(1_700_000_000, 0)
	clk := NewFakeClock(start)
	clk.WaitTimeout = 2 * time.Second

	if got := clk.Now(); !got.Equal(start) {
		t.Fatalf("Now = %v, want %v", got, start)
	}

	ch, stop := clk.NewTimer(100 * time.Millisecond)
	var afterFired atomic.Bool
	stopAF := clk.AfterFunc(200*time.Millisecond, func() { afterFired.Store(true) })
	defer stopAF()

	clk.Advance(99 * time.Millisecond)
	select {
	case <-ch:
		t.Fatal("timer fired early")
	default:
	}

	clk.Advance(1 * time.Millisecond)
	select {
	case ts := <-ch:
		if !ts.Equal(start.Add(100 * time.Millisecond)) {
			t.Fatalf("timer ts = %v, want %v", ts, start.Add(100*time.Millisecond))
		}
	default:
		t.Fatal("timer did not fire at deadline")
	}
	if stop() {
		t.Fatal("stop() on already-fired timer returned true")
	}

	clk.Advance(100 * time.Millisecond)
	if !afterFired.Load() {
		t.Fatal("AfterFunc did not fire at deadline")
	}

	// Async arming wakes WaitForDuration and WaitForDurationRange.
	go func() {
		time.Sleep(10 * time.Millisecond)
		_, s := clk.NewTimer(75 * time.Millisecond)
		t.Cleanup(func() { s() })
	}()
	clk.WaitForDuration(t, 75*time.Millisecond)
	clk.WaitForDurationRange(t, 50*time.Millisecond, 100*time.Millisecond)
}

func TestGenevePacketConnRoundTrip(t *testing.T) {
	t.Parallel()
	var written []byte
	var writtenAddr net.Addr
	local := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 12345}
	gpc := NewGenevePacketConn(func(b []byte, a net.Addr) (int, error) {
		written = append([]byte(nil), b...)
		writtenAddr = a
		return len(b), nil
	}, func() net.Addr { return local }, nil)
	defer gpc.Close()

	ap := netip.MustParseAddrPort("127.0.0.1:54321")
	gpc.Deliver(42, ap, []byte("hello"))

	buf := make([]byte, 64)
	n, addr, err := gpc.ReadFrom(buf)
	if err != nil {
		t.Fatalf("ReadFrom: %v", err)
	}
	if string(buf[:n]) != "hello" {
		t.Fatalf("payload = %q, want hello", buf[:n])
	}
	ga, ok := addr.(GeneveAddr)
	if !ok || ga.VNI != 42 || ga.AddrPort != ap {
		t.Fatalf("addr = %#v, want GeneveAddr{42, %v}", addr, ap)
	}

	if _, err := gpc.WriteTo([]byte("world"), ga); err != nil {
		t.Fatalf("WriteTo: %v", err)
	}
	et, vni, ok := link.ParseGeneveHeader(written)
	if !ok || et != link.GeneveProtoQUIC || vni != 42 {
		t.Fatalf("header = (%#x, %d, %v), want (QUIC, 42, true)", et, vni, ok)
	}
	if string(written[link.GeneveHeaderLen:]) != "world" {
		t.Fatalf("written payload = %q, want world", written[link.GeneveHeaderLen:])
	}
	if gotAP, ok := UDPAddrPort(writtenAddr); !ok || gotAP != ap {
		t.Fatalf("writtenAddr = %v, want %v", writtenAddr, ap)
	}
}

func TestStartTestNodeAndStubRelayTransport(t *testing.T) {
	t.Parallel()
	key := TestHostKey(t)
	node := StartTestNode(t, key, "tok-linktest", EchoBackend)

	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer pc.Close()
	tr := &quic.Transport{Conn: pc}
	defer tr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{link.DirectALPN3},
		ServerName:         link.EncodeDirectSNI("tok-linktest", 0),
		MinVersion:         tls.VersionTLS13,
	}, &quic.Config{})
	if err != nil {
		t.Fatalf("quic dial: %v", err)
	}
	defer conn.CloseWithError(0, "")

	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := st.Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	_ = st.Close()
	got, err := io.ReadAll(st)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "ping" {
		t.Fatalf("echo = %q, want ping", got)
	}

	// Verify StubRelayTransport defaults and overrides.
	var retireCalled atomic.Bool
	stub := &StubRelayTransport{
		DialRelayFn: func(context.Context) (link.Duplex, error) {
			return nil, errors.New("boom")
		},
		RetireStalePoolFn: func(time.Time) { retireCalled.Store(true) },
	}
	if _, err := stub.DialRelay(ctx); err == nil || err.Error() != "boom" {
		t.Fatalf("DialRelay err = %v, want boom", err)
	}
	stub.RetireStalePool(time.Now())
	if !retireCalled.Load() || stub.Retires.Load() != 1 {
		t.Fatalf("RetireStalePool state = (%v, %d), want (true, 1)", retireCalled.Load(), stub.Retires.Load())
	}

	// Verify StubRelayTransport.RelayStream default fallback to RelayFn and early stop.
	stub.RelayFn = func(context.Context, link.RelayReq) (link.RelayResp, error) {
		return link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{
				{Name: "r1"},
				{Name: "r2"},
			},
		}, nil
	}
	var gotNames []string
	term, err := stub.RelayStream(ctx, link.RelayReq{}, func(off link.RelayOffer) bool {
		gotNames = append(gotNames, off.Name)
		return true
	})
	if err != nil || !term.OK || len(gotNames) != 2 || gotNames[0] != "r1" || gotNames[1] != "r2" {
		t.Fatalf("RelayStream fallback = (%+v, %v, %v), want OK with [r1 r2]", term, err, gotNames)
	}
	gotNames = nil
	term, err = stub.RelayStream(ctx, link.RelayReq{}, func(off link.RelayOffer) bool {
		gotNames = append(gotNames, off.Name)
		return false
	})
	if err != nil || !term.OK || len(gotNames) != 1 || gotNames[0] != "r1" {
		t.Fatalf("RelayStream early stop = (%+v, %v, %v), want OK with [r1]", term, err, gotNames)
	}
}
