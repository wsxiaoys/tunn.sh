package dial

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/geneve"
	"tunn.sh/internal/x/stun"
)

// ── test node (a stand-in for the real node's QUIC direct listener) ─────────

// testHostKey generates an ed25519 host key for the test node.
func testHostKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

// authKeyLine renders priv's public key in authorized_keys form, the same value
// the node returns as host_key and the caller pins.
func authKeyLine(t *testing.T, priv ed25519.PrivateKey) string {
	t.Helper()
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

// echoBackend echoes whatever the caller sends, then half-closes its write
// side, so a direct link round-trips and the caller sees a clean EOF.
func echoBackend(c net.Conn) {
	_, _ = io.Copy(c, c)
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		_ = cw.CloseWrite()
		return
	}
	_ = c.Close()
}

// testNode is a node sim bound on loopback.
type testNode struct {
	hostKeyLine string
	port        int
	sim         *nodeSim
}

// startTestNode starts a plain (unfiltered) node sim answering the rung-2
// preface with token and running backend per stream.
func startTestNode(t *testing.T, key ed25519.PrivateKey, token string, backend func(net.Conn)) *testNode {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	sim := startSim(t, key, token, pc, nil, backend)
	return &testNode{hostKeyLine: authKeyLine(t, key), port: sim.port, sim: sim}
}

// nodeSim is a minimal node direct listener: a raw UDP socket handed to
// quic.Transport that answers the non-QUIC punch pings it reads back, optionally
// sprays probes at caller candidates, and serves the rung-2 QUIC preface into
// backend.
type nodeSim struct {
	port     int
	pc       net.PacketConn
	tr       *quic.Transport
	ln       *quic.Listener
	genevePC *geneve.PacketConn
	relayTr  *quic.Transport
	relayLn  *quic.Listener
	stop     chan struct{}
	once     sync.Once
}

func startSim(t *testing.T, key ed25519.PrivateKey, token string, pc net.PacketConn, sprayAt []*net.UDPAddr, backend func(net.Conn)) *nodeSim {
	t.Helper()
	cert, err := selfSignedCert(key)
	if err != nil {
		t.Fatal(err)
	}
	// The raw socket goes straight to the transport; punch pings and Geneve
	// datagrams arrive through ReadNonQUICPacket (answerProbes).
	tr := &quic.Transport{Conn: pc}
	v3 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	tlsConf := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if token != "" {
				tok, _, ok := proto.ParseDirectSNI(h.ServerName)
				if !ok || tok != token {
					return nil, errors.New("sim: bad token")
				}
			}
			return v3, nil
		},
	}
	ln, err := tr.Listen(tlsConf, &quic.Config{})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	genevePC := geneve.NewPacketConn(tr.WriteTo, pc.LocalAddr, stop)
	relayTr := &quic.Transport{Conn: genevePC}
	relayLn, err := relayTr.Listen(tlsConf, relayQUICConfig())
	if err != nil {
		_ = relayTr.Close()
		_ = genevePC.Close()
		_ = ln.Close()
		_ = tr.Close()
		t.Fatal(err)
	}
	sim := &nodeSim{
		port:     pc.LocalAddr().(*net.UDPAddr).Port,
		pc:       pc,
		tr:       tr,
		ln:       ln,
		genevePC: genevePC,
		relayTr:  relayTr,
		relayLn:  relayLn,
		stop:     stop,
	}
	t.Cleanup(func() {
		sim.close()
	})
	go sim.accept(ln, token, backend)
	go sim.accept(relayLn, token, backend)
	go sim.answerProbes(token)
	if len(sprayAt) > 0 {
		go sim.spray(sprayAt)
	}
	return sim
}

func (s *nodeSim) accept(ln *quic.Listener, token string, backend func(net.Conn)) {
	for {
		conn, err := ln.Accept(context.Background())
		if err != nil {
			return
		}
		go func(conn *quic.Conn) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			st, err := conn.AcceptStream(ctx)
			if err != nil {
				return
			}
			br := bufio.NewReader(st)
			backend(&simStream{Stream: st, r: br, conn: conn})
		}(conn)
	}
}

// answerProbes reads the datagrams quic.Transport classifies as non-QUIC,
// answering punch pings with pongs and serving Geneve Bind + QUIC forwarding
// into the sim's virtual Geneve listener.
func (s *nodeSim) answerProbes(token string) {
	buf := make([]byte, 65535)
	var nonce [proto.GeneveNonceLen]byte
	for i := range nonce {
		nonce[i] = byte(i + 1)
	}
	for {
		n, addr, err := s.tr.ReadNonQUICPacket(context.Background(), buf)
		if err != nil {
			return
		}
		b := buf[:n]
		if et, vni, ok := proto.ParseGeneveHeader(b); ok {
			switch et {
			case proto.GeneveProtoControl:
				payload := b[proto.GeneveHeaderLen:]
				if len(payload) > 0 {
					switch payload[0] {
					case proto.GeneveBindReq:
						if _, ok := proto.DecodeGeneveBindReq(payload); ok {
							_, _ = s.tr.WriteTo(proto.EncodeGeneveBindChallenge(vni, nonce), addr)
						}
					case proto.GeneveBindAnswer:
						if got, ok := proto.DecodeGeneveBindAnswer(payload); ok && got == nonce {
							_, _ = s.tr.WriteTo(proto.EncodeGeneveBindAck(vni), addr)
						}
					}
				}
			case proto.GeneveProtoQUIC:
				if ap, ok := geneve.UDPAddrPort(addr); ok {
					s.genevePC.Deliver(vni, ap, b[proto.GeneveHeaderLen:])
				}
			}
			continue
		}
		if !proto.IsPunchProbe(b) {
			continue
		}
		if (token == "" || proto.PunchToken(b) == token) && proto.PunchKind(b) == proto.PunchKindPing {
			_, _ = s.tr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPong, proto.PunchToken(b)), addr)
		}
	}
}

// spray sends punch pings at the caller's candidates periodically, opening the
// node's NAT pinhole (the restricted-cone case).
func (s *nodeSim) spray(addrs []*net.UDPAddr) {
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, "spray")
	for {
		for _, a := range addrs {
			_, _ = s.tr.WriteTo(pkt, a)
		}
		select {
		case <-s.stop:
			return
		case <-time.After(80 * time.Millisecond):
		}
	}
}

func (s *nodeSim) close() {
	s.once.Do(func() {
		close(s.stop)
		if s.relayLn != nil {
			_ = s.relayLn.Close()
		}
		if s.relayTr != nil {
			_ = s.relayTr.Close()
		}
		if s.genevePC != nil {
			_ = s.genevePC.Close()
		}
		_ = s.ln.Close()
		_ = s.tr.Close()
		_ = s.pc.Close()
	})
}

// simStream adapts a QUIC stream to net.Conn for the backend.
type simStream struct {
	*quic.Stream
	r    io.Reader
	conn *quic.Conn
}

func (s *simStream) Read(p []byte) (int, error) {
	if s.r != nil {
		return s.r.Read(p)
	}
	return s.Stream.Read(p)
}

func (s *simStream) LocalAddr() net.Addr  { return s.conn.LocalAddr() }
func (s *simStream) RemoteAddr() net.Addr { return s.conn.RemoteAddr() }
func (s *simStream) CloseWrite() error    { return s.Stream.Close() }
func (s *simStream) Close() error {
	s.Stream.CancelRead(0)
	err := s.Stream.Close()
	_ = s.conn.CloseWithError(0, "")
	return err
}

// selfSignedCert builds a TLS cert whose key is priv (ed25519), the same shape
// the node mints for its QUIC listener.
func selfSignedCert(priv ed25519.PrivateKey) (tls.Certificate, error) {
	pub := priv.Public().(ed25519.PublicKey)
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "tunn.sh test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, pub, priv)
	if err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv}, nil
}

// ── restricted-cone NAT simulator ───────────────────────────────────────────

// filteredConn is a UDP socket that drops inbound datagrams from a source the
// local app has not sent to — the restricted-cone NAT rule. Translation is
// identity (the app's own socket is the "external" address), which is all a
// same-host simulation needs: the pinhole semantics are what matter.
type filteredConn struct {
	u *net.UDPConn

	mu      sync.Mutex
	allowed map[string]bool
}

func newFiltered(t *testing.T) *filteredConn {
	t.Helper()
	u, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	f := &filteredConn{u: u, allowed: map[string]bool{}}
	t.Cleanup(func() { _ = u.Close() })
	return f
}

func (f *filteredConn) port() int { return f.u.LocalAddr().(*net.UDPAddr).Port }

func (f *filteredConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	f.mu.Lock()
	f.allowed[addr.String()] = true
	f.mu.Unlock()
	return f.u.WriteTo(p, addr)
}

// ReadFrom drops any datagram whose source the app has not sent to, looping
// until one is admitted or the deadline fires.
func (f *filteredConn) ReadFrom(p []byte) (int, net.Addr, error) {
	for {
		n, addr, err := f.u.ReadFrom(p)
		if err != nil {
			return 0, nil, err
		}
		f.mu.Lock()
		ok := f.allowed[addr.String()]
		f.mu.Unlock()
		if ok {
			return n, addr, nil
		}
	}
}

func (f *filteredConn) Close() error                       { return f.u.Close() }
func (f *filteredConn) LocalAddr() net.Addr                { return f.u.LocalAddr() }
func (f *filteredConn) SetDeadline(t time.Time) error      { return f.u.SetDeadline(t) }
func (f *filteredConn) SetReadDeadline(t time.Time) error  { return f.u.SetReadDeadline(t) }
func (f *filteredConn) SetWriteDeadline(t time.Time) error { return f.u.SetWriteDeadline(t) }

// ── scenarios ───────────────────────────────────────────────────────────────

// TestWANPunchThroughRestrictedConeNAT drives the caller's WAN stage against a
// node behind a second restricted-cone NAT sim: the caller's spray opens its own
// pinhole toward the node, the node's spray opens its pinhole toward the caller,
// and the QUIC direct link completes end to end with bytes echoed back.
func TestWANPunchThroughRestrictedConeNAT(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)

	callerPC := newFiltered(t)
	nodePC := newFiltered(t)
	// The node learns the caller's candidate over punch signalling (exercised
	// elsewhere); here the harness hands it over directly.
	callerCandidate := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerPC.port()}
	node := startSim(t, key, "", nodePC, []*net.UDPAddr{callerCandidate}, echoBackend)

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		Stdin: strings.NewReader("wan\n"), Stdout: &out, Log: io.Discard,
		newSocket: func() (net.PacketConn, error) { return callerPC, nil },
		learnPeer: func(context.Context) (peer, error) {
			return peer{
				wan:     true,
				hostPub: pub,
				cands:   []proto.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.port}},
			}, nil
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "wan\n" {
		t.Fatalf("WAN echo = %q, want %q", out.String(), "wan\n")
	}
}

// TestHostKeyPinRejectsImpostor proves the caller never completes a QUIC link to
// a node whose certificate does not match the host key learned over the relay:
// the direct leg is rejected and the relay fallback is used.
func TestHostKeyPinRejectsImpostor(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	impostorKey := testHostKey(t) // a key the node does NOT have
	resp := punchRespJSON(authKeyLine(t, impostorKey), "host", "127.0.0.1", node.port)
	tr := &fakeRelayTransport{punchResp: resp, relayBanner: true}

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		CacheDir: t.TempDir(), StunPrimary: "off",
		Stdin: strings.NewReader("hi\n"), Stdout: &out, Log: io.Discard,
		HeadStart:      50 * time.Millisecond,
		RelayTransport: tr,
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") {
		t.Fatalf("expected the relay fallback, got %q", out.String())
	}
	if tr.relayDialed.Load() == 0 {
		t.Errorf("the relay fallback did not run")
	}
}

// ── symmetric-NAT detection (STUN) ──────────────────────────────────────────

// TestGatherStunSymmetric: two STUN servers reporting different ports on the
// same IP (a per-destination NAT) yields symmetric=true and advertises both
// mappings ("srflx" + "srflx-alt") via callerCandidates for port-stride
// prediction; agreeing servers yield a single srflx with no alt.
func TestGatherStunSymmetric(t *testing.T) {
	t.Parallel()
	a := startLyingStun(t)
	b := startLyingStun(t)

	r := newStunRunner(t, a.String(), b.String())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	srflx, symmetric := r.gatherStun(ctx)
	if !symmetric {
		t.Fatalf("expected symmetric NAT, got srflx=%+v symmetric=%v", srflx, symmetric)
	}
	if srflx == nil || srflx.Type != "srflx" {
		t.Fatalf("expected primary srflx candidate for symmetric stride pair, got %+v", srflx)
	}
	var sawAlt bool
	for _, c := range r.callerCandidates(srflx, nil) {
		if c.Type == proto.CandidateSRFLXAlt && c.Host == srflx.Host && c.Port != srflx.Port {
			sawAlt = true
		}
	}
	if !sawAlt {
		t.Fatalf("expected %q companion in callerCandidates(%+v), got %+v",
			proto.CandidateSRFLXAlt, srflx, r.callerCandidates(srflx, nil))
	}

	// The same server twice: non-symmetric, with a single srflx and no alt.
	r2 := newStunRunner(t, a.String(), a.String())
	ctx2, cancel2 := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel2()
	srflx2, symmetric2 := r2.gatherStun(ctx2)
	if symmetric2 {
		t.Fatal("one server cannot be symmetric")
	}
	if srflx2 == nil || srflx2.Type != "srflx" {
		t.Fatalf("expected a srflx candidate, got %+v", srflx2)
	}
	for _, c := range r2.callerCandidates(srflx2, nil) {
		if c.Type == proto.CandidateSRFLXAlt {
			t.Fatalf("non-symmetric NAT unexpectedly advertised %+v", c)
		}
	}
}

// newStunRunner builds a runner with a bound UDP socket handed to a
// quic.Transport and the non-QUIC reader running, so gatherStun can STUN against
// the given servers.
func newStunRunner(t *testing.T, primary, secondary string) *runner {
	t.Helper()
	// Keep this real-STUN test off the user's NAT cache without mutating env:
	// an isolated temp path ensures gatherStun never touches or reads
	// $XDG_CACHE_HOME/tunn.sh/nat.json.
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	closed := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	r := &runner{cfg: Config{
		StunPrimary:   primary,
		StunSecondary: secondary,
		NATCachePath:  filepath.Join(t.TempDir(), "nat.json"),
	}}
	r.pc = pc
	r.tr = &quic.Transport{Conn: pc}
	r.stunCh = make(chan stun.Datagram, 32)
	r.stunPC = stun.NewChanConn(r.tr.WriteTo, r.tr.Conn.LocalAddr, r.stunCh, closed)
	go r.readNonQUIC(ctx, r.tr, r.stunCh, nil, nil, &r.waiter)
	t.Cleanup(func() {
		cancel()
		close(closed)
		_ = r.tr.Close()
		_ = pc.Close()
	})
	return r
}

// startLyingStun starts a STUN endpoint on an ephemeral 127.0.0.1 port that
// reports every request's source as that same 127.0.0.1:port (a fixed forged
// mapping), so two of them disagree and simulate a symmetric NAT.
func startLyingStun(t *testing.T) *net.UDPAddr {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	port := pc.LocalAddr().(*net.UDPAddr).Port
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := pc.ReadFromUDP(buf)
			if err != nil {
				return
			}
			msg, err := stun.Decode(buf[:n])
			if err != nil || msg.Type != stun.BindingRequest {
				continue
			}
			mapped := netip.AddrPortFrom(netip.AddrFrom4([4]byte{127, 0, 0, 1}), uint16(port))
			_, _ = pc.WriteToUDP(stun.EncodeBindingResponse(msg.TransactionID, mapped), from)
		}
	}()
	return pc.LocalAddr().(*net.UDPAddr)
}

// ── local peer cache (early WAN dial) ────────────────────────────────────────

// runnerWakeTransport answers the punch like a real node: on PunchReq it sprays a
// direct PunchPing at the caller's candidates from the node's own socket, then
// (after respDelay) returns the PunchResp. DialRelay and Relay fail, so a test
// proves the session landed on the direct path, not the relay.
type runnerWakeTransport struct {
	hostKey   string
	cands     []proto.Candidate
	nodeTr    *quic.Transport
	respDelay time.Duration
	// wake, when set, yields extra addresses the synthetic PunchPing is sprayed
	// at, in addition to req.Candidates. The caller's own host candidates are
	// real interfaces (netiface.List omits loopback), which a loopback node sim
	// cannot reach, so a test that needs the direct PunchPing to arrive on a
	// srflx-less caller supplies its socket address here.
	wake         func() []*net.UDPAddr
	respReturned atomic.Bool
}

func (t *runnerWakeTransport) StartPunch(context.Context) (RelayPunch, error) {
	return &runnerWakePunch{t: t}, nil
}
func (t *runnerWakeTransport) DialRelay(context.Context) (duplex, error) {
	return nil, errors.New("no relay")
}
func (t *runnerWakeTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{}, errors.New("no relay")
}

type runnerWakePunch struct{ t *runnerWakeTransport }

func (p *runnerWakePunch) Exchange(req proto.PunchReq) (proto.PunchResp, error) {
	pkt := proto.EncodePunchProbe(proto.PunchKindPing, req.Token)
	for _, c := range req.Candidates {
		if a, err := net.ResolveUDPAddr("udp", net.JoinHostPort(c.Host, fmt.Sprint(c.Port))); err == nil {
			_, _ = p.t.nodeTr.WriteTo(pkt, a)
		}
	}
	if p.t.wake != nil {
		for _, a := range p.t.wake() {
			_, _ = p.t.nodeTr.WriteTo(pkt, a)
		}
	}
	if p.t.respDelay > 0 {
		timer := time.NewTimer(p.t.respDelay)
		defer timer.Stop()
		<-timer.C
	}
	p.t.respReturned.Store(true)
	return proto.PunchResp{OK: true, HostKey: p.t.hostKey, Candidates: p.t.cands}, nil
}
func (p *runnerWakePunch) Close() error { return nil }

// dialConfigFor builds a Config that drives a real tunnel Run against a node sim
// over the given transport and a counting STUN server (so the caller has a
// non-symmetric srflx and WAN punching is eligible).
func dialConfigFor(t *testing.T, tr RelayTransport, stunAddr, peerCachePath string, in string, out *strings.Builder) Config {
	t.Helper()
	return Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary: stunAddr, StunSecondary: "off",
		PeerCachePath: peerCachePath,
		Stdin:         strings.NewReader(in), Stdout: out, Log: io.Discard,
		HeadStart: 50 * time.Millisecond, WanWindow: 3 * time.Second,
		RelayTransport: tr,
		newSocket: func() (net.PacketConn, error) {
			return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		},
		startRelayFn: func(context.Context, chan<- *winner) {},
	}
}

// TestDialStalePeerCacheFallsBackToPunchResp proves a stale peer-cache entry
// degrades cleanly to the fresh PunchResp: with a cached srflx that cannot be
// dialed, or a cached host key the node does not present, the session still comes
// up over the fresh candidates with no failure.
func TestDialStalePeerCacheFallsBackToPunchResp(t *testing.T) {
	cases := []struct {
		name  string
		entry func(node *testNode, impostor string) peerCacheEntry
	}{
		{
			name: "wrong port",
			entry: func(node *testNode, _ string) peerCacheEntry {
				return peerCacheEntry{
					Candidates: []proto.Candidate{{Type: "srflx", Host: "192.0.2.9", Port: 9}},
					HostKey:    node.hostKeyLine,
				}
			},
		},
		{
			name: "rotated host key",
			entry: func(node *testNode, impostor string) peerCacheEntry {
				return peerCacheEntry{
					Candidates: []proto.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.port}},
					HostKey:    impostor,
				}
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TUNN_NAT_CACHE", "0")
			t.Setenv("TUNN_PEER_CACHE", "1")
			key := testHostKey(t)
			node := startTestNode(t, key, "", echoBackend)
			stunSrv := startCountingStun(t, 0)
			tr := &runnerWakeTransport{
				hostKey: node.hostKeyLine,
				cands: []proto.Candidate{
					{Type: "host", Host: "127.0.0.1", Port: node.port},
					{Type: "srflx", Host: "127.0.0.1", Port: node.port},
				},
				nodeTr: node.sim.tr,
			}
			path := filepath.Join(t.TempDir(), "peers.json")
			seedPeerCache(t, path, "relay", "gpu.tunn", tc.entry(node, authKeyLine(t, testHostKey(t))))

			var out strings.Builder
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			if err := Run(ctx, dialConfigFor(t, tr, stunSrv.addr.String(), path, "stale\n", &out)); err != nil {
				t.Fatalf("Run: %v", err)
			}
			if out.String() != "stale\n" {
				t.Fatalf("echo = %q; want %q (the fresh PunchResp candidate)", out.String(), "stale\n")
			}
		})
	}
}

// TestDialPeerCacheEarlyPunchPingBeatsDelayedPunchResp proves the runner's early
// wake: with the relay's PunchResp delayed 400ms, a warm peer cache lets the dial
// land on the node's direct PunchPing well before the relay answers.
func TestDialPeerCacheEarlyPunchPingBeatsDelayedPunchResp(t *testing.T) {
	t.Setenv("TUNN_NAT_CACHE", "0")
	t.Setenv("TUNN_PEER_CACHE", "1")
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	stunSrv := startCountingStun(t, 0)
	tr := &runnerWakeTransport{
		hostKey: node.hostKeyLine,
		cands: []proto.Candidate{
			{Type: "host", Host: "127.0.0.1", Port: node.port},
			{Type: "srflx", Host: "127.0.0.1", Port: node.port},
		},
		nodeTr:    node.sim.tr,
		respDelay: 1500 * time.Millisecond,
	}
	path := filepath.Join(t.TempDir(), "peers.json")
	seedPeerCache(t, path, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []proto.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.port}},
		HostKey:    node.hostKeyLine,
	})

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := Run(ctx, dialConfigFor(t, tr, stunSrv.addr.String(), path, "early\n", &out)); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "early\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "early\n")
	}
	if tr.respReturned.Load() {
		t.Fatal("Exchange already returned PunchResp before Run finished; the peer-cache PunchPing wakeup should beat the delayed PunchResp")
	}
}
