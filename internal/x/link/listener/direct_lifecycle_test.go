package listener

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/testport"
	"tunn.sh/internal/x/link"
)

func TestNewFixedPort(t *testing.T) {
	t.Parallel()
	key := hostKey(t)
	var freePort int
	l := testport.RetryBind(t, 8, func() (*Listener, error) {
		freePort = testport.FreeUDPPort(t)
		return New(Config{
			HostKey:     key,
			Port:        freePort,
			StunPrimary: "off",
			DisableMDNS: true,
			Log:         io.Discard,
		})
	})
	defer l.Close()

	if l.Port() != freePort {
		t.Fatalf("l.Port() = %d, want %d", l.Port(), freePort)
	}
	if got := l.pc.LocalAddr().(*net.UDPAddr).Port; got != freePort {
		t.Fatalf("bound UDP socket port = %d, want %d", got, freePort)
	}
	for _, c := range l.Candidates() {
		if c.Type == "host" && c.Port != freePort {
			t.Errorf("host candidate port = %d, want %d (candidate %+v)", c.Port, freePort, c)
		}
	}
}

func TestNewFixedPortOccupiedFails(t *testing.T) {
	t.Parallel()
	holder, err := net.ListenPacket("udp", ":0")
	if err != nil {
		t.Fatalf("holder udp :0: %v", err)
	}
	defer holder.Close()
	busyPort := holder.LocalAddr().(*net.UDPAddr).Port

	l, err := New(Config{
		HostKey:     hostKey(t),
		Port:        busyPort,
		StunPrimary: "off",
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err == nil {
		if l != nil {
			_ = l.Close()
		}
		t.Fatalf("New(occupied port=%d) succeeded, want error", busyPort)
	}
	if l != nil {
		_ = l.Close()
		t.Fatalf("New(occupied port=%d) returned non-nil Listener alongside error %v", busyPort, err)
	}
}

func TestNewDefaultPortRandom(t *testing.T) {
	t.Parallel()
	l, err := New(Config{
		HostKey:     hostKey(t),
		StunPrimary: "off",
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil {
		t.Fatalf("New(port=0): %v", err)
	}
	if l == nil {
		t.Fatal("New(port=0) returned nil")
	}
	defer l.Close()

	if l.Port() <= 0 || l.Port() > 65535 {
		t.Fatalf("ephemeral l.Port() = %d, want 1..65535", l.Port())
	}
}

func TestNewInvalidPort(t *testing.T) {
	t.Parallel()
	for _, bad := range []int{-1, 65536} {
		l, err := New(Config{
			HostKey:     hostKey(t),
			Port:        bad,
			StunPrimary: "off",
			DisableMDNS: true,
			Log:         io.Discard,
		})
		if err == nil {
			if l != nil {
				_ = l.Close()
			}
			t.Errorf("New(port=%d) succeeded, want error", bad)
		}
		if l != nil {
			_ = l.Close()
			t.Errorf("New(port=%d) returned non-nil Listener", bad)
		}
	}
}

// When Port == 0 and UDP bind fails (e.g. UDP-restricted host), New returns a
// non-nil relay-only Listener (Port() == 0, Candidates() == nil) whose resume
// manager and revocation still operate.
func TestNewPortZeroBindFailureReturnsRelayOnlyListener(t *testing.T) {
	t.Parallel()
	l, err := New(Config{
		HostKey:     hostKey(t),
		Port:        0,
		StunPrimary: "off",
		DisableMDNS: true,
		ListenUDP: func(string, string) (net.PacketConn, error) {
			return nil, errors.New("udp restricted")
		},
		OnStream: echoStream,
		Log:      io.Discard,
	})
	if err != nil {
		t.Fatalf("New(port=0, bind failure) returned err = %v, want nil", err)
	}
	if l == nil {
		t.Fatal("New(port=0, bind failure) returned nil Listener, want relay-only Listener")
	}
	defer l.Close()

	if l.Port() != 0 {
		t.Fatalf("l.Port() = %d, want 0", l.Port())
	}
	if cands := l.Candidates(); cands != nil {
		t.Fatalf("l.Candidates() = %v, want nil", cands)
	}
	if !l.ResumeEnabled() {
		t.Fatal("l.ResumeEnabled() = false, want true in relay-only mode")
	}
	// Control-plane calls are safe and report direct links unavailable.
	if resp := l.HandlePunch(t.Context(), link.PunchReq{Token: "tok"}); resp.OK {
		t.Fatalf("HandlePunch on relay-only listener returned OK=true")
	}
	if resp, _ := l.HandleRelay(t.Context(), link.RelayControl{Role: "relay"}); resp.OK {
		t.Fatalf("HandleRelay on relay-only listener returned OK=true")
	}
	l.RotateTicketKey()
	l.CloseResumeByOwner("ssh:test")
}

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

	rawPC := loopbackPacketConn(t)
	sniff := &retrySniffConn{PacketConn: rawPC}
	tr := &quic.Transport{Conn: sniff}
	defer func() {
		_ = tr.Close()
		_ = rawPC.Close()
	}()

	tlsConf := directClientTLS3(key.Public().(ed25519.PublicKey), tok, 0, nil)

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
	pc3 := loopbackPacketConn(t)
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

// TestNewArmsNonQUICReaderBeforeStart proves listener.New (via startQUIC)
// synchronously arms l.quicTr.ReadNonQUICPacket before returning. Without
// synchronous arming, ListenEarly starts the UDP read loop before Start()
// schedules readNonQUIC, so early STUN replies, PunchPings, or Geneve BindReqs
// arriving right after New() are silently dropped by quic-go.
func TestNewArmsNonQUICReaderBeforeStart(t *testing.T) {
	t.Parallel()

	t.Run("queued_before_start", func(t *testing.T) {
		t.Parallel()
		l, err := New(Config{
			HostKey:       hostKey(t),
			Stun:          StunConfig{Primary: "off"},
			DisableMDNS:   true,
			DisableResume: true,
			Log:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer l.Close()

		peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("listen peer: %v", err)
		}
		defer peer.Close()

		want := link.EncodePunchProbe(link.PunchKindPing, "arm-direct-read")
		target := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: l.Port()}
		if _, err := peer.WriteToUDP(want, target); err != nil {
			t.Fatalf("WriteToUDP: %v", err)
		}
		// Give quic-go's ListenEarly receive loop time to ingest the datagram
		// while neither Start() nor any caller ReadNonQUICPacket is running.
		time.Sleep(25 * time.Millisecond)

		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		defer cancel()
		buf := make([]byte, 256)
		n, addr, err := l.quicTr.ReadNonQUICPacket(ctx, buf)
		if err != nil {
			t.Fatalf("ReadNonQUICPacket missed early non-QUIC datagram: %v", err)
		}
		if !bytes.Equal(buf[:n], want) {
			t.Fatalf("ReadNonQUICPacket payload = %x, want %x", buf[:n], want)
		}
		if ua, ok := addr.(*net.UDPAddr); !ok || ua.Port != peer.LocalAddr().(*net.UDPAddr).Port {
			t.Fatalf("ReadNonQUICPacket addr = %v, want peer %v", addr, peer.LocalAddr())
		}
	})

	t.Run("pong_after_deferred_start", func(t *testing.T) {
		t.Parallel()
		l, err := New(Config{
			HostKey:       hostKey(t),
			Stun:          StunConfig{Primary: "off"},
			DisableMDNS:   true,
			DisableResume: true,
			Log:           io.Discard,
		})
		if err != nil {
			t.Fatalf("New: %v", err)
		}
		defer l.Close()

		const tok = "arm-before-start-tok"
		l.tokens.add(tok)

		peer, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatalf("listen peer: %v", err)
		}
		defer peer.Close()

		pkt := link.EncodePunchProbe(link.PunchKindPing, tok)
		target := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: l.Port()}
		if _, err := peer.WriteToUDP(pkt, target); err != nil {
			t.Fatalf("WriteToUDP: %v", err)
		}
		// Let quic-go receive and queue the PunchPing before Start() runs.
		time.Sleep(25 * time.Millisecond)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go l.Start(ctx)

		deadline := time.Now().Add(2 * time.Second)
		buf := make([]byte, 256)
		for {
			if err := peer.SetReadDeadline(deadline); err != nil {
				t.Fatal(err)
			}
			n, _, err := peer.ReadFrom(buf)
			if err != nil {
				t.Fatalf("expected Pong for pre-Start PunchPing: %v", err)
			}
			got := buf[:n]
			if !link.IsPunchProbe(got) || link.PunchToken(got) != tok {
				continue
			}
			if link.PunchKind(got) == link.PunchKindPing {
				continue // handleProbe may also fire a prflx spray Ping
			}
			if link.PunchKind(got) == link.PunchKindPong {
				break
			}
		}
	})
}

func TestFormatSSHAuthorizedEd25519Guard(t *testing.T) {
	t.Parallel()
	if got := formatSSHAuthorizedEd25519(nil); got != "" {
		t.Fatalf("formatSSHAuthorizedEd25519(nil) = %q, want empty", got)
	}
	if got := formatSSHAuthorizedEd25519(ed25519.PrivateKey{1, 2, 3}); got != "" {
		t.Fatalf("formatSSHAuthorizedEd25519(short) = %q, want empty", got)
	}
	priv := hostKey(t)
	got := formatSSHAuthorizedEd25519(priv)
	pub, err := link.ParseEd25519HostKey(got)
	if err != nil {
		t.Fatalf("ParseEd25519HostKey(%q): %v", got, err)
	}
	if !pub.Equal(priv.Public()) {
		t.Fatalf("round-trip key mismatch")
	}
}

type fakeBufTrackingPacketConn struct {
	addr          *net.UDPAddr
	setReadCalls  int
	setWriteCalls int
}

func (f *fakeBufTrackingPacketConn) ReadFrom([]byte) (int, net.Addr, error) { return 0, nil, io.EOF }
func (f *fakeBufTrackingPacketConn) WriteTo(p []byte, _ net.Addr) (int, error) {
	return len(p), nil
}
func (f *fakeBufTrackingPacketConn) Close() error                     { return nil }
func (f *fakeBufTrackingPacketConn) LocalAddr() net.Addr              { return f.addr }
func (f *fakeBufTrackingPacketConn) SetDeadline(time.Time) error      { return nil }
func (f *fakeBufTrackingPacketConn) SetReadDeadline(time.Time) error  { return nil }
func (f *fakeBufTrackingPacketConn) SetWriteDeadline(time.Time) error { return nil }
func (f *fakeBufTrackingPacketConn) SetReadBuffer(int) error          { f.setReadCalls++; return nil }
func (f *fakeBufTrackingPacketConn) SetWriteBuffer(int) error         { f.setWriteCalls++; return nil }

func TestBindUDPPortTuning(t *testing.T) {
	t.Parallel()

	t.Run("default nil ListenUDP tunes socket", func(t *testing.T) {
		t.Parallel()
		var tunedPC net.PacketConn
		var tuneCalls int
		pc, port, err := bindUDPPortWith(0, nil, func(c net.PacketConn) (int, int) {
			tunedPC = c
			tuneCalls++
			return 1, 1
		})
		if err != nil {
			t.Fatalf("bindUDPPortWith(0, nil): %v", err)
		}
		defer pc.Close()
		if port <= 0 {
			t.Fatalf("port = %d, want > 0", port)
		}
		if tuneCalls != 1 || tunedPC != pc {
			t.Fatalf("tune called %d times with %v, want 1 call with bound conn %v", tuneCalls, tunedPC, pc)
		}
	})

	t.Run("custom ListenUDP is left untouched", func(t *testing.T) {
		t.Parallel()
		fake := &fakeBufTrackingPacketConn{addr: &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 4242}}
		pc, port, err := bindUDPPort(0, func(network, address string) (net.PacketConn, error) {
			return fake, nil
		})
		if err != nil {
			t.Fatalf("bindUDPPort(0, custom): %v", err)
		}
		if pc != fake || port != 4242 {
			t.Fatalf("got (%v, %d), want (%v, 4242)", pc, port, fake)
		}
		if fake.setReadCalls != 0 || fake.setWriteCalls != 0 {
			t.Fatalf("custom ListenUDP socket was tuned: SetReadBuffer=%d SetWriteBuffer=%d, want 0/0", fake.setReadCalls, fake.setWriteCalls)
		}
	})
}
