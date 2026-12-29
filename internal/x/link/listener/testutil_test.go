package listener

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/stun"
	"tunn.sh/internal/x/testing/natlab"
)

type publishedSnap struct {
	cands []link.Candidate
	nat   string
}

func hostKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-deadline.C:
			if !cond() {
				t.Fatalf("timed out waiting for %s", desc)
			}
			return
		}
	}
}

func echoStream(_ context.Context, c net.Conn) {
	defer c.Close()
	_, _ = io.Copy(c, c)
}

func echoPing(st io.ReadWriter, payload []byte) error {
	if _, err := st.Write(payload); err != nil {
		return err
	}
	got := make([]byte, len(payload))
	_, err := io.ReadFull(st, got)
	return err
}

func roundTripEcho(t *testing.T, c io.ReadWriter, msg string) {
	t.Helper()
	if _, err := c.Write([]byte(msg)); err != nil {
		t.Fatalf("write %q: %v", msg, err)
	}
	got := make([]byte, len(msg))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read %q: %v", msg, err)
	}
	if string(got) != msg {
		t.Fatalf("echo = %q, want %q", got, msg)
	}
}

// loopbackPacketConn binds a loopback UDP socket for one end of a test link.
func loopbackPacketConn(t *testing.T) *net.UDPConn {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	return pc
}

// testQUICConfig returns a client QUIC config whose HandshakeIdleTimeout won't
// preempt the test's context deadline (quic-go defaults to 5s when unset, which
// can flake under -race + parallel package load on macOS CI runners).
func testQUICConfig() *quic.Config {
	return &quic.Config{HandshakeIdleTimeout: 15 * time.Second}
}

func pinHostKeyVerifier(hostPub ed25519.PublicKey) func([][]byte, [][]*x509.Certificate) error {
	return func(raw [][]byte, _ [][]*x509.Certificate) error {
		if len(raw) == 0 {
			return errors.New("no certificate")
		}
		c, err := x509.ParseCertificate(raw[0])
		if err != nil {
			return err
		}
		pub, ok := c.PublicKey.(ed25519.PublicKey)
		if !ok || !pub.Equal(hostPub) {
			return errors.New("cert mismatch")
		}
		return nil
	}
}

func directClientTLS3(hostPub ed25519.PublicKey, token string, flags byte, cache tls.ClientSessionCache) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify:    true,
		NextProtos:            []string{link.DirectALPN3},
		ServerName:            link.EncodeDirectSNI(token, flags),
		MinVersion:            tls.VersionTLS13,
		ClientSessionCache:    cache,
		VerifyPeerCertificate: pinHostKeyVerifier(hostPub),
	}
}

// ticketClientTLS builds a caller TLS config for a ticket-only dial: the SNI is
// link.EncodeDirectTicketSNI(flags) (no punch token), the node's host key is
// pinned, and tunn-direct/3 is offered.
func ticketClientTLS(hostPriv ed25519.PrivateKey, flags byte) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify:    true,
		NextProtos:            []string{link.DirectALPN3},
		MinVersion:            tls.VersionTLS13,
		ServerName:            link.EncodeDirectTicketSNI(flags),
		VerifyPeerCertificate: pinHostKeyVerifier(hostPriv.Public().(ed25519.PublicKey)),
	}
}

// constSessionCache mirrors dial.ticketCache's host-key binding: it keeps one
// ClientSessionState and ignores the session key, because the node's SNI carries
// a fresh one-time punch token on every dial, so a stdlib cache keyed by the
// ServerName would never resume.
type constSessionCache struct {
	mu sync.Mutex
	cs *tls.ClientSessionState
}

func (c *constSessionCache) Get(string) (*tls.ClientSessionState, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs, c.cs != nil
}

func (c *constSessionCache) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		return
	}
	c.mu.Lock()
	c.cs = cs
	c.mu.Unlock()
}

func (c *constSessionCache) loaded() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cs != nil
}

// quicDialErr opens a tunn-direct/3 QUIC connection to the listener's shared
// port, pinning the server certificate's ed25519 key against the host key and
// carrying token and flags in the TLS 1.3 ServerName.
func quicDialErr(t *testing.T, dl *Listener, hostPriv ed25519.PrivateKey, token string, flags byte) (*quic.Conn, error) {
	t.Helper()
	pc := loopbackPacketConn(t)
	tr := &quic.Transport{Conn: pc}
	tlsConf := directClientTLS3(hostPriv.Public().(ed25519.PublicKey), token, flags, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dl.port}, tlsConf, testQUICConfig())
	if err != nil {
		_ = tr.Close()
		_ = pc.Close()
		return nil, err
	}
	t.Cleanup(func() {
		_ = conn.CloseWithError(0, "")
		_ = tr.Close()
		_ = pc.Close()
	})
	return conn, nil
}

// quicDial opens a tunn-direct/3 QUIC connection to the listener's shared port,
// failing the test if the dial fails.
func quicDial(t *testing.T, dl *Listener, hostPriv ed25519.PrivateKey, token string, flags byte) *quic.Conn {
	t.Helper()
	conn, err := quicDialErr(t, dl, hostPriv, token, flags)
	if err != nil {
		t.Fatalf("quic dial: %v", err)
	}
	if got := conn.ConnectionState().TLS.NegotiatedProtocol; got != link.DirectALPN3 {
		t.Fatalf("negotiated ALPN = %q; want %q", got, link.DirectALPN3)
	}
	return conn
}

func startListener(t *testing.T, key ed25519.PrivateKey, sc StunConfig) *Listener {
	t.Helper()
	return startListenerCfg(t, Config{
		HostKey:      key,
		Stun:         sc,
		DisableMDNS:  true,
		OnStream:     echoStream,
		OnDiagStream: echoStream,
	})
}

func startListenerCfg(t *testing.T, cfg Config) *Listener {
	t.Helper()
	if cfg.HostKey == nil {
		cfg.HostKey = hostKey(t)
	}
	if cfg.OnStream == nil {
		cfg.OnStream = echoStream
	}
	if cfg.OnDiagStream == nil {
		cfg.OnDiagStream = echoStream
	}
	l, err := New(cfg)
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go l.Start(ctx)
	t.Cleanup(func() {
		cancel()
		_ = l.Close()
	})
	return l
}

// startListenerOn builds a Listener directly on a caller-supplied PacketConn
// (e.g. a delayConn or loopback socket) and starts its loops.
func startListenerOn(t *testing.T, key ed25519.PrivateKey, pc net.PacketConn) *Listener {
	t.Helper()
	l := &Listener{
		hostPriv:       key,
		hostKeyLine:    formatSSHAuthorizedEd25519(key),
		log:            io.Discard,
		pc:             pc,
		port:           pc.LocalAddr().(*net.UDPAddr).Port,
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relayBindLifetime, relaySteadyStateLifetime, relayMaxPairs),
		prefaceTimeout: directPrefaceTimeout,
		exitEnabled:    true,
		onStream:       echoStream,
		onDiagStream:   echoStream,
		closed:         make(chan struct{}),
	}
	l.stun.init(StunConfig{Primary: "off"})
	if err := l.startQUIC(pc); err != nil {
		t.Fatalf("startQUIC: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go l.Start(ctx)
	t.Cleanup(func() {
		cancel()
		_ = l.Close()
	})
	return l
}

// newNatlabDirectLink binds a real Listener onto a natlab.Endpoint so tests
// exercise HandlePunch/startSpray/HandleRelay/QUIC over simulated NATs.
func newNatlabDirectLink(t *testing.T, ctx context.Context, priv ed25519.PrivateKey, ep *natlab.Endpoint) *Listener {
	t.Helper()
	dl := &Listener{
		hostPriv:       priv,
		hostKeyLine:    formatSSHAuthorizedEd25519(priv),
		log:            io.Discard,
		pc:             ep,
		port:           int(ep.PrivateAddr().Port()),
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relayBindLifetime, relaySteadyStateLifetime, relayMaxPairs),
		prefaceTimeout: directPrefaceTimeout,
		onStream:       echoStream,
		onDiagStream:   echoStream,
		closed:         make(chan struct{}),
	}
	dl.stun.init(StunConfig{Primary: "off"})
	dl.stun.subscribeNetmon = func(context.Context) (<-chan link.NetChange, func()) {
		return make(chan link.NetChange), func() {}
	}
	if err := dl.startQUIC(ep); err != nil {
		t.Fatalf("startQUIC: %v", err)
	}
	dl.stun.pc = stun.NewChanConn(dl.quicTr.WriteTo, dl.quicTr.Conn.LocalAddr, dl.stun.ch, dl.closed)
	go dl.Start(ctx)
	t.Cleanup(func() { _ = dl.Close() })
	return dl
}

// geneveTestClient is a lightweight caller A endpoint with a UDP PacketConn,
// Geneve Binder, virtual geneve.PacketConn, and relay quic.Transport.
type geneveTestClient struct {
	pc      net.PacketConn
	tr      *quic.Transport
	gpc     *geneve.PacketConn
	binder  *geneve.Binder
	relayTr *quic.Transport
	closed  chan struct{}
}

// newGeneveTestClient constructs a Geneve caller stack over pc (binding a fresh
// loopback UDP socket when pc is nil) and returns a cleanup func that stops the
// demux goroutine and closes the transports (and pc when allocated here).
func newGeneveTestClient(t *testing.T, ctx context.Context, pc net.PacketConn) (*geneveTestClient, func()) {
	t.Helper()
	ownsPC := false
	if pc == nil {
		pc = loopbackPacketConn(t)
		ownsPC = true
	}
	closed := make(chan struct{})
	tr := &quic.Transport{Conn: pc}
	gpc := geneve.NewPacketConn(tr.WriteTo, pc.LocalAddr, closed)
	binder := geneve.NewBinder(tr.WriteTo, closed)
	relayTr := &quic.Transport{Conn: gpc}
	rctx, rcancel := context.WithCancel(ctx)
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := tr.ReadNonQUICPacket(rctx, buf)
			if err != nil {
				return
			}
			raw := buf[:n]
			et, vni, ok := link.ParseGeneveHeader(raw)
			if !ok {
				continue
			}
			switch et {
			case link.GeneveProtoControl:
				binder.HandleControl(vni, addr, raw[link.GeneveHeaderLen:])
			case link.GeneveProtoQUIC:
				if ap, ok := geneve.UDPAddrPort(addr); ok {
					gpc.Deliver(vni, ap, raw[link.GeneveHeaderLen:])
				}
			}
		}
	}()
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			rcancel()
			close(closed)
			_ = relayTr.Close()
			_ = gpc.Close()
			_ = tr.Close()
			if ownsPC {
				_ = pc.Close()
			}
		})
	}
	return &geneveTestClient{
		pc:      pc,
		tr:      tr,
		gpc:     gpc,
		binder:  binder,
		relayTr: relayTr,
		closed:  closed,
	}, cleanup
}

// dial binds caller A with R on (vni, tokA) and dials target B end-to-end over
// Geneve with B's host key, punchTok, and flags.
func (c *geneveTestClient) dial(ctx context.Context, rAddr *net.UDPAddr, vni uint32, tokA string, targetPriv ed25519.PrivateKey, punchTok string, flags byte, cache tls.ClientSessionCache, early bool) (*quic.Conn, error) {
	if err := c.binder.Bind(ctx, rAddr, vni, tokA, false); err != nil {
		return nil, err
	}
	ap, _ := geneve.UDPAddrPort(rAddr)
	gaddr := geneve.NewAddr(ap, vni)
	tlsx := directClientTLS3(targetPriv.Public().(ed25519.PublicKey), punchTok, flags, cache)
	qconf := relayQUICListenerConfig()
	if early && cache != nil {
		return c.relayTr.DialEarly(ctx, gaddr, tlsx, qconf)
	}
	return c.relayTr.Dial(ctx, gaddr, tlsx, qconf)
}

// sprayRegistered reports whether a spray for token is currently registered.
func sprayRegistered(d *Listener, token string) bool {
	return d.punch.hasSpray(token)
}

type chanNetMonitor struct {
	ch <-chan link.NetChange
}

func (m chanNetMonitor) Subscribe(context.Context) (<-chan link.NetChange, func()) {
	return m.ch, func() {}
}

func (m chanNetMonitor) Fingerprint() string { return "" }
