//go:build linux && !android

package dial

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"io"
	"math/big"
	"net"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/sys/unix"
)

type gsoSpyUDPConn struct {
	*net.UDPConn
	writeMsgCalls atomic.Int64
	gsoCalls      atomic.Int64
}

func (c *gsoSpyUDPConn) WriteMsgUDP(b, oob []byte, addr *net.UDPAddr) (int, int, error) {
	c.writeMsgCalls.Add(1)
	if len(oob) > 0 {
		if msgs, err := syscall.ParseSocketControlMessage(oob); err == nil {
			for _, m := range msgs {
				if m.Header.Level == syscall.IPPROTO_UDP && m.Header.Type == unix.UDP_SEGMENT {
					c.gsoCalls.Add(1)
					break
				}
			}
		}
	}
	return c.UDPConn.WriteMsgUDP(b, oob, addr)
}

func kernelSupportsUDPGSO(t *testing.T) bool {
	t.Helper()
	pc, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP: %v", err)
	}
	defer pc.Close()
	raw, err := pc.SyscallConn()
	if err != nil {
		return false
	}
	var serr error
	if err := raw.Control(func(fd uintptr) {
		_, serr = unix.GetsockoptInt(int(fd), unix.IPPROTO_UDP, unix.UDP_SEGMENT)
	}); err != nil {
		return false
	}
	return serr == nil
}

func testSelfSignedQUICTLS(t *testing.T) (serverTLS, clientTLS *tls.Config) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("CreateCertificate: %v", err)
	}
	cert := tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{"tunn-gso-test"},
	}, &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{"tunn-gso-test"},
	}
}

func runQUICGSOBurst(t *testing.T) (writeMsgCalls, gsoCalls int64) {
	t.Helper()
	srvTLS, cliTLS := testSelfSignedQUICTLS(t)

	srvPC, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP server: %v", err)
	}
	defer srvPC.Close()
	srvTr := &quic.Transport{Conn: srvPC}
	defer srvTr.Close()
	ln, err := srvTr.Listen(srvTLS, nil)
	if err != nil {
		t.Fatalf("quic Listen: %v", err)
	}
	defer ln.Close()

	cliPC, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatalf("ListenUDP client: %v", err)
	}
	defer cliPC.Close()
	spy := &gsoSpyUDPConn{UDPConn: cliPC}
	cliTr := &quic.Transport{Conn: spy}
	defer cliTr.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	const payloadBytes = 512 << 10
	srvDone := make(chan error, 1)
	go func() {
		sc, err := ln.Accept(ctx)
		if err != nil {
			srvDone <- err
			return
		}
		defer sc.CloseWithError(0, "")
		st, err := sc.AcceptStream(ctx)
		if err != nil {
			srvDone <- err
			return
		}
		n, err := io.Copy(io.Discard, st)
		if err == nil && n != payloadBytes {
			err = io.ErrUnexpectedEOF
		}
		srvDone <- err
	}()

	cc, err := cliTr.Dial(ctx, srvPC.LocalAddr(), cliTLS, nil)
	if err != nil {
		t.Fatalf("quic Dial: %v", err)
	}
	defer cc.CloseWithError(0, "")

	st, err := cc.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	buf := make([]byte, payloadBytes)
	if _, err := st.Write(buf); err != nil {
		t.Fatalf("stream Write: %v", err)
	}
	if err := st.Close(); err != nil {
		t.Fatalf("stream Close: %v", err)
	}
	if err := <-srvDone; err != nil {
		t.Fatalf("server drain: %v", err)
	}
	return spy.writeMsgCalls.Load(), spy.gsoCalls.Load()
}

// TestLinuxQUICGSODefaultEnabledAndLazyDisable verifies two invariants against
// the live quic-go Transport:
//  1. On non-Android Linux, quic-go keeps its native UDP_SEGMENT GSO fast path
//     intact when QUIC_GO_DISABLE_GSO is unset.
//  2. Calling applyAndroidGSOGuard AFTER quic-go package init() has already run
//     still disables UDP_SEGMENT GSO on newly initialized quic.Transports
//     while preserving the oobConn WriteMsgUDP fast path (recvmmsg, ECN, DF).
//     If a future quic-go upgrade caches QUIC_GO_DISABLE_GSO in its own init(),
//     subtest 2 will fail loudly in Linux CI.
func TestLinuxQUICGSODefaultEnabledAndLazyDisable(t *testing.T) {
	if platformDisableQUICGSO {
		t.Fatal("platformDisableQUICGSO = true on non-Android Linux, want false")
	}

	t.Run("linux-default-keeps-gso", func(t *testing.T) {
		if !kernelSupportsUDPGSO(t) {
			t.Skip("kernel does not support UDP_SEGMENT GSO")
		}
		t.Setenv(quicGoDisableGSOEnv, "")
		if err := os.Unsetenv(quicGoDisableGSOEnv); err != nil {
			t.Fatalf("Unsetenv: %v", err)
		}
		writeMsgs, gso := runQUICGSOBurst(t)
		if writeMsgs == 0 {
			t.Fatal("expected quic-go oobConn WriteMsgUDP calls > 0")
		}
		if gso == 0 {
			t.Fatalf("expected non-Android Linux quic.Transport to emit UDP_SEGMENT GSO cmsgs (writeMsgCalls=%d, gsoCalls=0)", writeMsgs)
		}
	})

	t.Run("android-guard-disables-gso-lazily-after-quic-go-init", func(t *testing.T) {
		t.Setenv(quicGoDisableGSOEnv, "")
		if err := os.Unsetenv(quicGoDisableGSOEnv); err != nil {
			t.Fatalf("Unsetenv: %v", err)
		}
		changed := applyAndroidGSOGuard(os.LookupEnv, func(k, v string) error {
			t.Setenv(k, v)
			return nil
		})
		if !changed {
			t.Fatal("applyAndroidGSOGuard() = false, want true when unset")
		}
		writeMsgs, gso := runQUICGSOBurst(t)
		if writeMsgs == 0 {
			t.Fatal("expected quic-go oobConn WriteMsgUDP calls > 0 (OOB/ECN/DF/batching preserved)")
		}
		if gso != 0 {
			t.Fatalf("expected 0 UDP_SEGMENT GSO cmsgs with QUIC_GO_DISABLE_GSO=true, got %d (quic-go may have started caching QUIC_GO_DISABLE_GSO in init())", gso)
		}
	})
}
