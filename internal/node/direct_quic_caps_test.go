package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/time/rate"

	"tunn.sh/internal/proto"
)

func TestDeriveQUICKeysDeterministicAndDistinct(t *testing.T) {
	t.Parallel()
	k1 := hostKey(t)
	k2 := hostKey(t)

	rk1a, tk1a, err := deriveQUICKeys(k1)
	if err != nil {
		t.Fatalf("deriveQUICKeys(k1): %v", err)
	}
	rk1b, tk1b, err := deriveQUICKeys(k1)
	if err != nil {
		t.Fatalf("deriveQUICKeys(k1) second call: %v", err)
	}
	if rk1a != rk1b {
		t.Fatal("StatelessResetKey is not deterministic for same host key")
	}
	if tk1a != tk1b {
		t.Fatal("TokenGeneratorKey is not deterministic for same host key")
	}
	if bytes.Equal(rk1a[:], tk1a[:]) {
		t.Fatal("StatelessResetKey and TokenGeneratorKey must be distinct")
	}
	var zero [32]byte
	if bytes.Equal(rk1a[:], zero[:]) || bytes.Equal(tk1a[:], zero[:]) {
		t.Fatal("derived QUIC keys must not be all-zero")
	}

	rk2, tk2, err := deriveQUICKeys(k2)
	if err != nil {
		t.Fatalf("deriveQUICKeys(k2): %v", err)
	}
	if rk1a == rk2 {
		t.Fatal("different host keys produced identical StatelessResetKey")
	}
	if tk1a == tk2 {
		t.Fatal("different host keys produced identical TokenGeneratorKey")
	}

	// Verify listenDirect installs the derived keys on quicTr.
	srv := newInnerServer(k1, "")
	dl := listenDirect(srv, io.Discard, StunConfig{Primary: "off"})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
	}
	defer dl.Close()
	if dl.quicTr.StatelessResetKey == nil || *dl.quicTr.StatelessResetKey != rk1a {
		t.Fatal("quicTr.StatelessResetKey does not match derived key")
	}
	if dl.quicTr.TokenGeneratorKey == nil || *dl.quicTr.TokenGeneratorKey != tk1a {
		t.Fatal("quicTr.TokenGeneratorKey does not match derived key")
	}
}

// retrySniffConn wraps a net.PacketConn and counts incoming RFC 9000 QUIC v1
// Retry packets (long header form=1, fixed=1, type=3 -> b[0]&0xf0 == 0xf0).
type retrySniffConn struct {
	net.PacketConn
	retries atomic.Int32
}

func (c *retrySniffConn) ReadFrom(p []byte) (int, net.Addr, error) {
	n, addr, err := c.PacketConn.ReadFrom(p)
	if err == nil && n >= 5 && (p[0]&0xf0) == 0xf0 && binary.BigEndian.Uint32(p[1:5]) == 1 {
		c.retries.Add(1)
	}
	return n, addr, err
}

func TestVerifySourceAddressTriggersRetry(t *testing.T) {
	t.Parallel()
	key := hostKey(t)
	srv := newInnerServer(key, "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	// Rate limit of 0 with burst 0 forces VerifySourceAddress to return true
	// on every incoming handshake, triggering a QUIC Retry round-trip.
	dl.mu.Lock()
	dl.verifyLimiter = rate.NewLimiter(0, 0)
	dl.mu.Unlock()

	tok := "retry-test-tok"
	dl.tokens.add(tok)

	rawPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sniff := &retrySniffConn{PacketConn: rawPC}
	tr := &quic.Transport{Conn: sniff}
	defer func() {
		_ = tr.Close()
		_ = rawPC.Close()
	}()

	tlsConf := &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3},
		ServerName:         proto.EncodeDirectSNI(tok, 0),
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(key.Public()) {
				return errors.New("cert mismatch")
			}
			return nil
		},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, tlsConf, testQUICConfig())
	if err != nil {
		t.Fatalf("quic dial with Retry: %v", err)
	}
	defer conn.CloseWithError(0, "")

	if got := sniff.retries.Load(); got < 1 {
		t.Fatalf("observed %d QUIC Retry packets, want >= 1", got)
	}
}

func TestUnauthHandshakeCapRejectsExcessAndReleases(t *testing.T) {
	t.Parallel()
	key := hostKey(t)
	srv := newInnerServer(key, "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	dl.mu.Lock()
	dl.maxUnauthHandshakes = 2
	dl.mu.Unlock()

	tok1 := "cap-tok-1"
	tok2 := "cap-tok-2"
	tok3 := "cap-tok-3"
	dl.tokens.add(tok1)
	dl.tokens.add(tok2)
	dl.tokens.add(tok3)

	// Open 2 QUIC connections without opening a stream: both pass TLS and wait
	// in handleQUIC's AcceptStream, holding the 2 unauthenticated slots.
	c1 := quicDial(t, dl, key, tok1, proto.DirectFlagDiag)
	c2 := quicDial(t, dl, key, tok2, proto.DirectFlagDiag)

	deadline := time.Now().Add(2 * time.Second)
	for dl.unauthHandshakes.Load() != 2 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := dl.unauthHandshakes.Load(); got != 2 {
		t.Fatalf("unauthHandshakes = %d, want 2", got)
	}

	// A 3rd concurrent unauthenticated handshake must be rejected by ConnContext.
	pc3, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr3 := &quic.Transport{Conn: pc3}
	defer func() {
		_ = tr3.Close()
		_ = pc3.Close()
	}()
	tls3 := directClientTLS3(key.Public().(ed25519.PublicKey), tok3, proto.DirectFlagDiag, nil)
	ctx3, cancel3 := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel3()
	if c3, err := tr3.Dial(ctx3, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, tls3, testQUICConfig()); err == nil {
		_ = c3.CloseWithError(0, "")
		t.Fatal("3rd unauthenticated handshake succeeded, want rejection at cap=2")
	}

	// Open a stream on c1 and write a byte so handleQUIC completes auth and
	// releases c1's unauthenticated handshake slot while c1 stays open.
	st1, err := c1.OpenStreamSync(context.Background())
	if err != nil {
		t.Fatalf("c1.OpenStreamSync: %v", err)
	}
	if _, err := st1.Write([]byte("ping\n")); err != nil {
		t.Fatalf("st1.Write: %v", err)
	}

	deadline = time.Now().Add(2 * time.Second)
	for dl.unauthHandshakes.Load() != 1 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := dl.unauthHandshakes.Load(); got != 1 {
		t.Fatalf("unauthHandshakes after c1 auth = %d, want 1", got)
	}

	// Now a 3rd connection must be admitted because c1 released its slot.
	c3 := quicDial(t, dl, key, tok3, proto.DirectFlagDiag)
	defer c3.CloseWithError(0, "")

	// Close c2 and c3 without authenticating: AfterFunc must release their slots.
	_ = c2.CloseWithError(0, "")
	_ = c3.CloseWithError(0, "")
	_ = c1.CloseWithError(0, "")

	deadline = time.Now().Add(2 * time.Second)
	for dl.unauthHandshakes.Load() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if got := dl.unauthHandshakes.Load(); got != 0 {
		t.Fatalf("unauthHandshakes after closing all conns = %d, want 0", got)
	}
}
