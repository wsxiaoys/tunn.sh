package listener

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
	"tunn.sh/internal/x/link"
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

	// Verify New installs the derived keys on quicTr.
	dl, err := New(Config{HostKey: k1, Stun: StunConfig{Primary: "off"}, DisableMDNS: true, Log: io.Discard})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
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
	dl := startListener(t, key, StunConfig{Primary: "off"})

	// Rate limit of 0 with burst 0 forces VerifySourceAddress to return true
	// on every incoming handshake, triggering a QUIC Retry round-trip.
	dl.admission.setVerifyLimiter(newTokenBucket(0, 0))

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
		NextProtos:         []string{link.DirectALPN3},
		ServerName:         link.EncodeDirectSNI(tok, 0),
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
	dl := startListener(t, key, StunConfig{Primary: "off"})

	dl.admission.setMaxUnauth(2)

	tok1 := "cap-tok-1"
	tok2 := "cap-tok-2"
	tok3 := "cap-tok-3"
	tokExcess := "cap-tok-excess"
	dl.tokens.add(tok1)
	dl.tokens.add(tok2)
	dl.tokens.add(tok3)
	dl.tokens.add(tokExcess)

	// Open 2 QUIC connections without opening a stream: both pass TLS and wait
	// in handleQUIC's AcceptStream, holding the 2 unauthenticated slots.
	c1 := quicDial(t, dl, key, tok1, link.DirectFlagDiag)
	c2 := quicDial(t, dl, key, tok2, link.DirectFlagDiag)

	eventually(t, 2*time.Second, "unauthHandshakes == 2", func() bool {
		return dl.admission.unauth.Load() == 2
	})

	// A 3rd concurrent unauthenticated handshake must be rejected by ConnContext.
	// Force X25519 so the TLS ClientHello fits in a single QUIC Initial packet:
	// Go's default X25519MLKEM768 key share splits the ClientHello across two
	// back-to-back Initial packets, and if packet 1 gets CONNECTION_REFUSED
	// before the server dequeues packet 2, packet 2 can land right after c1
	// frees its slot below and occupy a half-open unauth slot until
	// HandshakeIdleTimeout (5s).
	pc3, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr3 := &quic.Transport{Conn: pc3}
	tls3 := directClientTLS3(key.Public().(ed25519.PublicKey), tokExcess, link.DirectFlagDiag, nil)
	tls3.CurvePreferences = []tls.CurveID{tls.X25519}
	ctx3, cancel3 := context.WithTimeout(context.Background(), 2*time.Second)
	c3Rej, err := tr3.Dial(ctx3, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, tls3, testQUICConfig())
	cancel3()
	_ = tr3.Close()
	_ = pc3.Close()
	if err == nil {
		_ = c3Rej.CloseWithError(0, "")
		t.Fatal("3rd unauthenticated handshake succeeded, want rejection at cap=2")
	}
	var te *quic.TransportError
	if !errors.As(err, &te) || te.ErrorCode != quic.ConnectionRefused {
		t.Fatalf("3rd unauthenticated handshake err = %v, want ConnectionRefused", err)
	}
	// Consume tokExcess now that tr3 is closed so even a delayed PTO retransmit
	// from tr3 fails TLS immediately rather than holding an unauth slot.
	dl.tokens.use(tokExcess)

	// Open a stream on c1 and write a byte so handleQUIC completes auth and
	// releases c1's unauthenticated handshake slot while c1 stays open.
	st1, err := c1.OpenStreamSync(context.Background())
	if err != nil {
		t.Fatalf("c1.OpenStreamSync: %v", err)
	}
	if _, err := st1.Write([]byte("ping\n")); err != nil {
		t.Fatalf("st1.Write: %v", err)
	}

	eventually(t, 2*time.Second, "unauthHandshakes == 1 after c1 auth", func() bool {
		return dl.admission.unauth.Load() == 1
	})

	// Now a 3rd connection must be admitted because c1 released its slot.
	c3 := quicDial(t, dl, key, tok3, link.DirectFlagDiag)
	defer c3.CloseWithError(0, "")

	// Close c2 and c3 without authenticating: AfterFunc must release their slots.
	_ = c2.CloseWithError(0, "")
	_ = c3.CloseWithError(0, "")
	_ = c1.CloseWithError(0, "")

	eventually(t, 2*time.Second, "unauthHandshakes == 0 after closing all conns", func() bool {
		return dl.admission.unauth.Load() == 0
	})
}
