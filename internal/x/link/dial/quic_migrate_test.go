package dial

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
)

// startEchoQUICServer starts a loopback QUIC server with datagrams enabled that
// echoes streams and datagrams back to the client.
func startEchoQUICServer(t *testing.T, wantToken string) (pub []byte, addr *net.UDPAddr, cleanup func()) {
	t.Helper()
	edPub, _, _, tlsConf := fakeExitCertAndTLS(t, wantToken)
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.Listen(tlsConf, &quic.Config{EnableDatagrams: true})
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for {
			c, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			// Echo streams.
			go func(c *quic.Conn) {
				for {
					st, err := c.AcceptStream(ctx)
					if err != nil {
						return
					}
					go func(st *quic.Stream) {
						defer st.Close()
						_, _ = io.Copy(st, st)
					}(st)
				}
			}(c)
			// Echo datagrams.
			go func(c *quic.Conn) {
				for {
					dg, err := c.ReceiveDatagram(ctx)
					if err != nil {
						return
					}
					_ = c.SendDatagram(dg)
				}
			}(c)
		}
	}()
	return edPub, pc.LocalAddr().(*net.UDPAddr), func() {
		cancel()
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	}
}

func assertQUICStreamEcho(t *testing.T, qconn *quic.Conn, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	if _, err := st.Write([]byte(msg)); err != nil {
		t.Fatalf("stream Write: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("stream Close: %v", err)
	}
	got, err := io.ReadAll(st)
	if err != nil {
		t.Fatalf("stream ReadAll: %v", err)
	}
	if !bytes.Equal(got, []byte(msg)) {
		t.Fatalf("stream echo = %q, want %q", got, msg)
	}
}

func assertQUICDatagramEcho(t *testing.T, qconn *quic.Conn, msg string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := qconn.SendDatagram([]byte(msg)); err != nil {
		t.Fatalf("SendDatagram: %v", err)
	}
	got, err := qconn.ReceiveDatagram(ctx)
	if err != nil {
		t.Fatalf("ReceiveDatagram: %v", err)
	}
	if !bytes.Equal(got, []byte(msg)) {
		t.Fatalf("datagram echo = %q, want %q", got, msg)
	}
}

func dialTestQUICClient(t *testing.T, tok string) (*quic.Conn, *trackingPacketConn, *quic.Transport, func()) {
	t.Helper()
	pub, addr, stopSrv := startEchoQUICServer(t, tok)
	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		stopSrv()
		t.Fatal(err)
	}
	pc := newTrackingPacketConn(rawPC, false)
	tr := &quic.Transport{Conn: pc}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	qconn, err := tr.Dial(ctx, addr, pinTLSExit(pub, tok), quicConfig())
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		stopSrv()
		t.Fatalf("tr.Dial: %v", err)
	}
	return qconn, pc, tr, func() {
		_ = qconn.CloseWithError(0, "")
		_ = tr.Close()
		_ = pc.Close()
		stopSrv()
	}
}

func TestProbeAndSwitchQUICPathSuccess(t *testing.T) {
	t.Parallel()
	qconn, origPC, _, cleanup := dialTestQUICClient(t, "prim-success-tok-123456")
	defer cleanup()

	assertQUICStreamEcho(t, qconn, "before-switch")

	var newPC *trackingPacketConn
	var retired int
	res := probeAndSwitchQUICPath(context.Background(), qconn, quicMigrateOpts{
		bind: func() (net.PacketConn, error) {
			raw, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			newPC = newTrackingPacketConn(raw, false)
			return newPC, nil
		},
		timeout: 2 * time.Second,
		retire: func(tr *quic.Transport, pc net.PacketConn) {
			retired++
		},
	})
	if res.status != quicMigrateSuccess {
		t.Fatalf("status = %v (err=%v), want quicMigrateSuccess", res.status, res.err)
	}
	defer func() {
		_ = qconn.CloseWithError(0, "")
		_ = res.newTR.Close()
		_ = res.newPC.Close()
	}()

	if res.probeRTT <= 0 {
		t.Fatalf("probeRTT = %v, want > 0", res.probeRTT)
	}
	if retired != 0 {
		t.Fatalf("retire called %d times on success, want 0", retired)
	}
	if origPC.isClosed() {
		t.Fatal("original socket closed while qconn is still alive")
	}
	if res.oldAddr == newPC.LocalAddr().String() {
		t.Fatalf("migrated to identical local addr %s", res.oldAddr)
	}

	assertQUICStreamEcho(t, qconn, "after-switch")
	assertQUICDatagramEcho(t, qconn, "dgram-after-switch")
	if newPC.writes.Load() == 0 || newPC.reads.Load() == 0 {
		t.Fatalf("new socket saw writes=%d reads=%d, want >0 both", newPC.writes.Load(), newPC.reads.Load())
	}
}

func TestProbeAndSwitchQUICPathGateRejectRetiresWithoutKillingConn(t *testing.T) {
	t.Parallel()
	qconn, _, _, cleanup := dialTestQUICClient(t, "prim-gate-tok-12345678")
	defer cleanup()

	var (
		mu      sync.Mutex
		retTR   *quic.Transport
		retPC   net.PacketConn
		retCnt  int
		gateRTT time.Duration
	)
	res := probeAndSwitchQUICPath(context.Background(), qconn, quicMigrateOpts{
		bind: func() (net.PacketConn, error) {
			raw, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			return newTrackingPacketConn(raw, false), nil
		},
		timeout: 2 * time.Second,
		gate: func(rtt time.Duration) bool {
			gateRTT = rtt
			return false
		},
		retire: func(tr *quic.Transport, pc net.PacketConn) {
			mu.Lock()
			retCnt++
			retTR = tr
			retPC = pc
			mu.Unlock()
		},
	})
	defer func() {
		_ = qconn.CloseWithError(0, "")
		if retTR != nil {
			_ = retTR.Close()
		}
		if retPC != nil {
			_ = retPC.Close()
		}
	}()

	if res.status != quicMigrateGateRejected {
		t.Fatalf("status = %v (err=%v), want quicMigrateGateRejected", res.status, res.err)
	}
	if gateRTT <= 0 || res.probeRTT != gateRTT {
		t.Fatalf("probeRTT = %v, gateRTT = %v, want equal > 0", res.probeRTT, gateRTT)
	}
	if retCnt != 1 || retTR == nil || retPC == nil {
		t.Fatalf("retire called %d times (tr=%v pc=%v), want 1 non-nil", retCnt, retTR, retPC)
	}
	if retPC.(*trackingPacketConn).isClosed() {
		t.Fatal("retired socket was closed immediately while qconn is alive")
	}
	if qconn.Context().Err() != nil {
		t.Fatalf("qconn died after gate rejection: %v", qconn.Context().Err())
	}
	// Connection must remain healthy and continue carrying traffic.
	assertQUICStreamEcho(t, qconn, "alive-after-gate-reject")
}

func TestProbeAndSwitchQUICPathProbeFailRetiresWithoutKillingConn(t *testing.T) {
	t.Parallel()
	qconn, _, _, cleanup := dialTestQUICClient(t, "prim-fail-tok-12345678")
	defer cleanup()

	var (
		retTR  *quic.Transport
		retPC  net.PacketConn
		retCnt int
	)
	res := probeAndSwitchQUICPath(context.Background(), qconn, quicMigrateOpts{
		bind: func() (net.PacketConn, error) {
			raw, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			// Blackhole all packets so path.Probe times out.
			return newTrackingPacketConn(raw, true), nil
		},
		timeout: 150 * time.Millisecond,
		retire: func(tr *quic.Transport, pc net.PacketConn) {
			retCnt++
			retTR = tr
			retPC = pc
		},
	})
	defer func() {
		_ = qconn.CloseWithError(0, "")
		if retTR != nil {
			_ = retTR.Close()
		}
		if retPC != nil {
			_ = retPC.Close()
		}
	}()

	if res.status != quicMigrateProbeFailed {
		t.Fatalf("status = %v (err=%v), want quicMigrateProbeFailed", res.status, res.err)
	}
	if res.err == nil {
		t.Fatal("expected non-nil probe error")
	}
	if retCnt != 1 || retTR == nil || retPC == nil {
		t.Fatalf("retire called %d times (tr=%v pc=%v), want 1 non-nil", retCnt, retTR, retPC)
	}
	if retPC.(*trackingPacketConn).isClosed() {
		t.Fatal("failed probe socket was closed immediately while qconn is alive")
	}
	if qconn.Context().Err() != nil {
		t.Fatalf("qconn died after probe timeout: %v", qconn.Context().Err())
	}
	assertQUICStreamEcho(t, qconn, "alive-after-probe-timeout")
}

func TestProbeAndSwitchQUICPathSameLocalAddrSkip(t *testing.T) {
	t.Parallel()
	qconn, origPC, _, cleanup := dialTestQUICClient(t, "prim-same-tok-12345678")
	defer cleanup()

	var retCnt int
	res := probeAndSwitchQUICPath(context.Background(), qconn, quicMigrateOpts{
		bind: func() (net.PacketConn, error) {
			// Simulate test seam returning the already-active socket.
			return origPC, nil
		},
		timeout: 2 * time.Second,
		retire: func(tr *quic.Transport, pc net.PacketConn) {
			retCnt++
		},
	})

	if res.status != quicMigrateSameLocalAddr {
		t.Fatalf("status = %v (err=%v), want quicMigrateSameLocalAddr", res.status, res.err)
	}
	if !errors.Is(res.err, errSameLocalAddr) {
		t.Fatalf("err = %v, want errSameLocalAddr", res.err)
	}
	if retCnt != 0 {
		t.Fatalf("retire called %d times on same-addr skip, want 0", retCnt)
	}
	if origPC.isClosed() {
		t.Fatal("same-addr skip closed the active socket!")
	}
	assertQUICStreamEcho(t, qconn, "alive-after-same-addr")
}
