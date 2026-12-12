package node

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"net/netip"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/netiface"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

// startDirect2 binds and serves a rung-2 direct listener over a cancellable
// context and wires it onto the inner server (so servePunch finds it).
func startDirect2(t *testing.T, srv *innerServer, sc StunConfig) *directLink {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	dl := listenDirect(srv, io.Discard, sc)
	if dl == nil {
		cancel()
		t.Fatal("listenDirect returned nil")
	}
	srv.direct = dl
	go dl.serve(ctx)
	t.Cleanup(func() {
		cancel()
		_ = dl.Close()
	})
	return dl
}

// punch runs one StreamPunch exchange against srv over an in-memory pipe and
// returns the node's answer.
func punch(t *testing.T, srv *innerServer, req proto.PunchReq) proto.PunchResp {
	t.Helper()
	node, caller := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.servePunch(node)
	}()
	if err := proto.WritePunchLine(caller, req); err != nil {
		t.Fatal(err)
	}
	var resp proto.PunchResp
	if err := proto.ReadPunchLine(caller, &resp); err != nil {
		t.Fatalf("read punch resp: %v", err)
	}
	_ = caller.Close()
	<-done
	return resp
}

// quicDialErr opens a tunn-direct/3 QUIC connection to the node's shared port,
// pinning the server certificate's ed25519 key against the node's host key and
// carrying token and flags in the TLS 1.3 ServerName.
func quicDialErr(t *testing.T, dl *directLink, hostPriv ed25519.PrivateKey, token string, flags byte) (*quic.Conn, error) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	tlsConf := &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3},
		ServerName:         proto.EncodeDirectSNI(token, flags),
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPriv.Public()) {
				return errors.New("node cert key does not match host key")
			}
			return nil
		},
	}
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

// quicDial opens a tunn-direct/3 QUIC connection to the node's shared port,
// failing the test if the dial fails.
func quicDial(t *testing.T, dl *directLink, hostPriv ed25519.PrivateKey, token string, flags byte) *quic.Conn {
	t.Helper()
	conn, err := quicDialErr(t, dl, hostPriv, token, flags)
	if err != nil {
		t.Fatalf("quic dial: %v", err)
	}
	if got := conn.ConnectionState().TLS.NegotiatedProtocol; got != proto.DirectALPN3 {
		t.Fatalf("negotiated ALPN = %q; want %q", got, proto.DirectALPN3)
	}
	return conn
}

// quicSSH opens conn's first stream and completes the inner SSH handshake with
// key.
func quicSSH(t *testing.T, conn *quic.Conn, hostPub ssh.PublicKey, key ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	sc, chans, reqs, err := ssh.NewClientConn(&quicStreamConn{Stream: st, conn: conn}, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(hostPub),
	})
	if err != nil {
		_ = st.Close()
		return nil, err
	}
	cl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { cl.Close() })
	return cl, nil
}

// A full direct SSH session over QUIC: the node admits a punched token, the
// caller pins the node's cert, an authorized key is served and a stranger is
// not.
func TestDirectQUICSSHSession(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), `printf ok`)
	good := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	// Unauthorized key: the punch admits the link, the inner SSH auth refuses.
	r1 := punch(t, srv, proto.PunchReq{Token: "tok-bad"})
	if !r1.OK {
		t.Fatalf("punch refused: %+v", r1)
	}
	if _, err := quicSSH(t, quicDial(t, dl, srv.hostPriv, "tok-bad", 0), srv.hostKey.PublicKey(), signer(t)); err == nil {
		t.Fatal("unauthorized key accepted over QUIC direct link")
	}

	// Authorized key: end to end.
	r2 := punch(t, srv, proto.PunchReq{Token: "tok-good"})
	if !r2.OK || r2.HostKey != srv.hostKeyString() {
		t.Fatalf("punch resp: %+v (want host key %q)", r2, srv.hostKeyString())
	}
	if len(r2.Candidates) == 0 {
		t.Fatal("punch resp carried no candidates")
	}
	cl, err := quicSSH(t, quicDial(t, dl, srv.hostPriv, "tok-good", 0), srv.hostKey.PublicKey(), good)
	if err != nil {
		t.Fatalf("authorized quic ssh: %v", err)
	}
	s, _ := cl.NewSession()
	out, err := s.Output("echo hi")
	if err != nil || string(out) != "hi\n" {
		t.Fatalf("direct exec over quic: %q %v", out, err)
	}
}

// A direct session is revoked on the node: setKeys closes an active QUIC SSH
// connection whose caller key is no longer authorized.
func TestDirectQUICRevocation(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	punch(t, srv, proto.PunchReq{Token: "revoke"})
	cl, err := quicSSH(t, quicDial(t, dl, srv.hostPriv, "revoke", 0), srv.hostKey.PublicKey(), k)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := cl.NewSession()
	if out, err := s.Output("echo live"); err != nil || string(out) != "live\n" {
		t.Fatalf("live session: %q %v", out, err)
	}
	done := make(chan error, 1)
	go func() { done <- cl.Wait() }()
	srv.setKeys(nil) // revoke
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("revoked QUIC direct session stayed open")
	}
}

// The QUIC server certificate carries the node's ed25519 host key, so a caller
// can pin it against the host_key learned over the relay.
func TestSelfSignedCertMatchesHostKey(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	cert, err := selfSignedCert(priv)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	pub, ok := leaf.PublicKey.(ed25519.PublicKey)
	if !ok || !pub.Equal(priv.Public()) {
		t.Fatal("QUIC certificate key does not match the node host key")
	}
}

// servePunch records the token, answers with the host key and candidates, and
// sprays a UDP ping at the caller's candidate that the caller can answer.
func TestPunchReplyAndSpray(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	caller, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cport := caller.LocalAddr().(*net.UDPAddr).Port

	resp := punch(t, srv, proto.PunchReq{
		Token:      "spray-1",
		Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: cport}},
	})
	if !resp.OK {
		t.Fatalf("punch refused: %+v", resp)
	}
	if resp.HostKey != srv.hostKeyString() {
		t.Fatalf("host key = %q, want %q", resp.HostKey, srv.hostKeyString())
	}
	if len(resp.Candidates) == 0 {
		t.Fatal("punch resp carried no candidates")
	}
	if !dl.tokens.valid("spray-1") {
		t.Fatal("punch token was not recorded")
	}

	buf := make([]byte, 1024)
	_ = caller.SetReadDeadline(time.Now().Add(2 * time.Second))
	n, from, err := caller.ReadFromUDP(buf)
	if err != nil {
		t.Fatalf("no punch probe arrived: %v", err)
	}
	if !proto.IsPunchProbe(buf[:n]) || proto.PunchKind(buf[:n]) != proto.PunchKindPing {
		t.Fatalf("probe is not a punch ping: %q", buf[:n])
	}
	if got := proto.PunchToken(buf[:n]); got != "spray-1" {
		t.Fatalf("probe token = %q, want spray-1", got)
	}
	// Answer the ping: the node signals the punch and stops spraying.
	if _, err := caller.WriteToUDP(proto.EncodePunchProbe(proto.PunchKindPong, "spray-1"), from); err != nil {
		t.Fatal(err)
	}
}

// The seen channel is registered synchronously by startSpray, before the spray
// goroutine runs, so a probe answered the instant after startSpray is honored
// and the spray stops cleanly instead of living out its full window.
func TestStartSprayEarlySignalStops(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	caller, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cport := caller.LocalAddr().(*net.UDPAddr).Port

	stop := dl.startSpray("early", []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: cport}})
	if !sprayRegistered(dl, "early") {
		t.Fatal("punchSeen was not registered synchronously by startSpray")
	}
	// Signal immediately: a buffered seen channel plus synchronous
	// registration means the wake-up cannot be lost to goroutine scheduling.
	dl.signalPunch("early")
	waitSprayGone(t, dl, "early", time.Second)
	stop() // idempotent: safe after the spray already stopped
}

// A WritePunchLine error (the caller hung up after sending its PunchReq)
// cancels the spray that servePunch started before the answer: the token's seen
// channel is deregistered far sooner than punchSprayDuration (1.5s), so no
// spray goroutine lingers.
func TestServePunchWriteErrorCancelsSpray(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	node, caller := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.servePunch(node)
	}()
	if err := proto.WritePunchLine(caller, proto.PunchReq{
		Token:      "werr",
		Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}},
	}); err != nil {
		t.Fatal(err)
	}
	// Never read the answer; close so the node's WritePunchLine fails.
	_ = caller.Close()
	<-done
	waitSprayGone(t, dl, "werr", 750*time.Millisecond)
}

// The first spray retry follows at ~25ms rather than the old fixed 100ms: three
// probes land well within 150ms, which the previous 100ms ticker could not do
// (its third probe would not arrive until ~200ms).
func TestSprayBackoffFirstRetryFasterThanInterval(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	caller, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cport := caller.LocalAddr().(*net.UDPAddr).Port

	stop := dl.startSpray("backoff", []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: cport}})
	defer stop()

	buf := make([]byte, 1024)
	readProbe := func() time.Time {
		if err := caller.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
			t.Fatal(err)
		}
		if _, _, err := caller.ReadFromUDP(buf); err != nil {
			t.Fatalf("expected a spray probe: %v", err)
		}
		return time.Now()
	}
	first := readProbe()
	readProbe()
	third := readProbe()
	if elapsed := third.Sub(first); elapsed >= 150*time.Millisecond {
		t.Fatalf("third probe arrived %v after the first; want < 150ms (25ms+50ms backoff)", elapsed)
	}
}

// sprayRegistered reports whether a spray for token is currently registered.
func sprayRegistered(d *directLink, token string) bool {
	d.punchMu.Lock()
	defer d.punchMu.Unlock()
	_, ok := d.punchSeen[token]
	return ok
}

// waitSprayGone polls until the token's spray has deregistered its seen
// channel, failing if it is still registered after within.
func waitSprayGone(t *testing.T, d *directLink, token string, within time.Duration) {
	t.Helper()
	eventually(t, within, "spray for token "+token+" to deregister", func() bool {
		return !sprayRegistered(d, token)
	})
}

// An empty token gets an explicit refusal rather than a link.
func TestPunchEmptyTokenRefused(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	startDirect2(t, srv, StunConfig{Primary: "off"})
	resp := punch(t, srv, proto.PunchReq{Token: ""})
	if resp.OK || resp.Error == "" {
		t.Fatalf("empty token: %+v, want refusal", resp)
	}
}

// A change to the srflx candidate pushes a "candidates" control message over
// the active control stream, and an unchanged one does not.
func TestCandidatesRefresh(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	nodeSide, peerSide := net.Pipe()
	dl.setControl(proto.NewConn(nodeSide))
	defer dl.setControl(nil)

	srflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	if !dl.setSrflx(srflx) {
		t.Fatal("first srflx should count as a change")
	}
	if dl.setSrflx(&proto.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}) {
		t.Fatal("an identical srflx should not count as a change")
	}
	if !containsCandidate(dl.candidates(), *srflx) {
		t.Fatal("candidates() does not include the srflx")
	}

	go dl.publish()
	_ = peerSide.SetReadDeadline(time.Now().Add(2 * time.Second))
	m, err := proto.NewConn(peerSide).Recv()
	if err != nil {
		t.Fatal(err)
	}
	if m.Type != proto.TypeCandidates {
		t.Fatalf("message type = %q, want %q", m.Type, proto.TypeCandidates)
	}
	if !containsCandidate(m.Candidates, *srflx) {
		t.Fatalf("refresh carried no srflx: %+v", m.Candidates)
	}
	var host int
	for _, c := range m.Candidates {
		if c.Type == "host" {
			host++
		}
	}
	if host == 0 {
		t.Fatalf("refresh carried no host candidates: %+v", m.Candidates)
	}
	// STUN is off in this listener, so the refresh names the disabled class.
	if m.NAT != stun.NATDisabled {
		t.Fatalf("refresh NAT = %q, want %q", m.NAT, stun.NATDisabled)
	}
}

// A STUN-disabled listener reports NATDisabled from the start (before any
// gather), and a STUN-driven NAT change counts as a publish-worthy change.
func TestNATClass(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if got := dl.natClass(); got != stun.NATDisabled {
		t.Fatalf("disabled listener natClass = %q, want %q", got, stun.NATDisabled)
	}
	if dl.setNAT(stun.NATDisabled) {
		t.Fatal("setting the same class should not count as a change")
	}
	if !dl.setNAT(stun.NATCone) {
		t.Fatal("changing the class should count as a change")
	}
	if got := dl.natClass(); got != stun.NATCone {
		t.Fatalf("natClass = %q, want %q", got, stun.NATCone)
	}
}

// The STUN client view of the shared socket gets its Binding responses: a Bind
// through the demux learns the socket's own mapped address.
func TestStunBindThroughDemux(t *testing.T) {
	t.Parallel()
	stunPC, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	sctx, scancel := context.WithCancel(context.Background())
	defer scancel()
	go func() { _ = stun.Serve(sctx, stunPC) }()
	defer stunPC.Close()

	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	mapped, err := stun.Bind(ctx, dl.stunPC, stunPC.LocalAddr().(*net.UDPAddr))
	if err != nil {
		t.Fatalf("stun bind through demux: %v", err)
	}
	if int(mapped.Port()) != dl.port {
		t.Fatalf("mapped port = %d, want the shared socket port %d", mapped.Port(), dl.port)
	}
}

// srflxCandidate drops a symmetric NAT and a non-public mapping, and keeps a
// public one.
func TestSrflxCandidate(t *testing.T) {
	t.Parallel()
	public := netip.MustParseAddrPort("203.0.113.7:40000")
	private := netip.MustParseAddrPort("192.168.1.5:40000")

	if c := srflxCandidate(public, true); c != nil {
		t.Errorf("symmetric NAT must omit srflx, got %+v", c)
	}
	if c := srflxCandidate(private, false); c != nil {
		t.Errorf("a private mapping must be omitted, got %+v", c)
	}
	c := srflxCandidate(public, false)
	if c == nil || c.Type != "srflx" || c.Host != "203.0.113.7" || c.Port != 40000 {
		t.Errorf("public mapping = %+v, want srflx 203.0.113.7:40000", c)
	}
	v6 := netip.MustParseAddrPort("[2001:db8::7]:40000")
	c6 := srflxCandidate(v6, false)
	if c6 == nil || c6.Type != "srflx" || c6.Host != "2001:db8::7" || c6.Port != 40000 {
		t.Errorf("public IPv6 mapping = %+v, want srflx 2001:db8::7:40000", c6)
	}
	ula := netip.MustParseAddrPort("[fd00::1]:40000")
	if c := srflxCandidate(ula, false); c != nil {
		t.Errorf("ULA IPv6 mapping must be omitted, got %+v", c)
	}
}

func TestBuildCandidatesDedupsSrflx6(t *testing.T) {
	t.Parallel()
	addrs := []netiface.Addr{
		{IP: netip.MustParseAddr("192.168.1.20")},
		{IP: netip.MustParseAddr("2001:db8::20")},
		{IP: netip.MustParseAddr("2001:db8::21")},
	}
	srflx4 := &proto.Candidate{Type: "srflx", Host: "203.0.113.20", Port: 41000}
	srflx6 := &proto.Candidate{Type: "srflx", Host: "2001:db8::20", Port: 55000}

	got := buildCandidates(addrs, 55000, srflx4, srflx6)
	// 2001:db8::20:55000 matches srflx6 so it must be emitted once as srflx,
	// not duplicated as host.
	want := []proto.Candidate{
		{Type: "host", Host: "192.168.1.20", Port: 55000},
		{Type: "host", Host: "2001:db8::21", Port: 55000},
		*srflx4,
		*srflx6,
	}
	if len(got) != len(want) {
		t.Fatalf("buildCandidates = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("buildCandidates[%d] = %+v, want %+v (all=%+v)", i, got[i], want[i], got)
		}
	}
}

// A non-QUIC datagram is told apart by leading bytes: a STUN message goes to
// the STUN client view, a punch probe to the probe handler, and anything else
// (which quic.Transport would itself have decoded as QUIC) is ignored.
func TestClassifyNonQUIC(t *testing.T) {
	t.Parallel()
	stunReq := stun.EncodeBindingRequest([12]byte{1, 2, 3})
	if got := classifyNonQUIC(stunReq); got != packetSTUN {
		t.Errorf("STUN request classified as %d, want packetSTUN", got)
	}
	probe := proto.EncodePunchProbe(proto.PunchKindPing, "tok")
	if got := classifyNonQUIC(probe); got != packetPunch {
		t.Errorf("punch probe classified as %d, want packetPunch", got)
	}
	// A QUIC-looking packet never reaches this demux (the transport consumes
	// it), but must not be misrouted if it did.
	for _, b := range [][]byte{{0x80, 0, 0, 0, 0, 0, 0, 0}, []byte("hello")} {
		if got := classifyNonQUIC(b); got != packetOther {
			t.Errorf("%q classified as %d, want packetOther", b, got)
		}
	}
}

// TestNetmonPublishesCandidates proves a netmon change (an interface switch or
// a wake) republishes the node's candidates immediately, without waiting for the
// stunKeepalive tick (25s): the LAN host candidates are what a subnet move
// changes, and they must reach the caller at once.
func TestNetmonPublishesCandidates(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{Primary: "off"})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
	}
	defer dl.Close()

	changes := make(chan netmon.Change, 1)
	dl.subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
		return changes, func() {}
	}

	nodeSide, peerSide := net.Pipe()
	dl.setControl(proto.NewConn(nodeSide))
	defer dl.setControl(nil)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.keepaliveLoop(ctx)

	changes <- netmon.Change{Reason: netmon.ReasonIface}

	// The refresh must arrive promptly (a 2s deadline is far below the 25s
	// keepalive tick, so a passing read can only come from the netmon path).
	if err := peerSide.SetReadDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	m, err := proto.NewConn(peerSide).Recv()
	if err != nil {
		t.Fatalf("no candidates refresh after a netmon event: %v", err)
	}
	if m.Type != proto.TypeCandidates {
		t.Fatalf("message type = %q, want %q", m.Type, proto.TypeCandidates)
	}
	var host int
	for _, c := range m.Candidates {
		if c.Type == "host" {
			host++
		}
	}
	if host == 0 {
		t.Fatalf("refresh carried no host candidates: %+v", m.Candidates)
	}
}

// TestKeepaliveLoopDisabledStunNeverRefreshes verifies that when STUN is
// disabled, keepaliveLoop does not start the periodic STUN ticker or invoke
// refreshStun (even across multiple keepalive intervals and netmon events).
func TestKeepaliveLoopDisabledStunNeverRefreshes(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := listenDirect(srv, io.Discard, StunConfig{Primary: "off"})
	if dl == nil {
		t.Fatal("listenDirect returned nil")
	}
	defer dl.Close()

	dl.keepaliveInterval = 10 * time.Millisecond
	changes := make(chan netmon.Change, 1)
	dl.subscribeNetmon = func(context.Context) (<-chan netmon.Change, func()) {
		return changes, func() {}
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		dl.keepaliveLoop(ctx)
	}()

	changes <- netmon.Change{Reason: netmon.ReasonIface}
	time.Sleep(60 * time.Millisecond)
	cancel()
	<-done

	if got := dl.stunRefreshCount.Load(); got != 0 {
		t.Fatalf("stunRefreshCount = %d with STUN disabled, want 0", got)
	}
}

// The punch token table admits a token once, expires it, and stays bounded.
func TestTokenTable(t *testing.T) {
	t.Parallel()
	tt := newTokenTable(80*time.Millisecond, 2)
	tt.add("a")
	if !tt.valid("a") {
		t.Fatal("a recorded token should be valid")
	}
	if !tt.use("a") {
		t.Fatal("first use should succeed")
	}
	if tt.use("a") {
		t.Fatal("a token is one-time")
	}
	if tt.valid("") {
		t.Fatal("the empty token is never valid")
	}
	tt.add("b")
	tt.add("c")
	tt.add("d") // over the cap: evicts one
	live := 0
	for _, tok := range []string{"a", "b", "c", "d"} {
		if tt.valid(tok) {
			live++
		}
	}
	if live > 2 {
		t.Fatalf("token table holds %d live tokens, want <= 2", live)
	}

	tt.add("exp")
	if !tt.valid("exp") {
		t.Fatal("freshly added token should be valid")
	}
	eventually(t, 2*time.Second, "token to expire", func() bool {
		return !tt.valid("exp")
	})
}

func containsCandidate(list []proto.Candidate, want proto.Candidate) bool {
	for _, c := range list {
		if c == want {
			return true
		}
	}
	return false
}

// candidates carry the listener's port and only addresses a peer could dial,
// re-enumerated from the host's interfaces; a nil listener reports none.
func TestDirectCandidates(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	for _, c := range dl.candidates() {
		if c.Type != "host" {
			t.Errorf("candidate type = %q, want host", c.Type)
		}
		if c.Port != dl.port {
			t.Errorf("candidate port = %d, want %d", c.Port, dl.port)
		}
		ip, err := netip.ParseAddr(c.Host)
		if err != nil || !netiface.Usable(ip) {
			t.Errorf("candidate host %q is not a usable address (%v)", c.Host, err)
		}
	}
	var nilLink *directLink
	if nilLink.candidates() != nil {
		t.Error("a missing listener must report no candidates")
	}
}

func TestDirectCandidatesAdvertiseOverride(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	srflx := &proto.Candidate{Type: "srflx", Host: "198.51.100.10", Port: 44444}
	dl.setSrflx(srflx)

	t.Run("valid IPv4 override", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_ADVERTISE", " 127.0.0.1:41234 ")
		got := dl.candidates()
		want := []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: 41234}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("candidates() = %+v, want %+v", got, want)
		}
		var nilLink *directLink
		if nilLink.candidates() != nil {
			t.Fatal("nil directLink must still return nil when TUNN_DIRECT_ADVERTISE is set")
		}
	})

	t.Run("valid IPv4-mapped IPv6 unmaps", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_ADVERTISE", "[::ffff:127.0.0.1]:41235")
		got := dl.candidates()
		want := []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: 41235}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("candidates() = %+v, want %+v", got, want)
		}
	})

	t.Run("valid IPv6 override", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_ADVERTISE", "[::1]:41236")
		got := dl.candidates()
		want := []proto.Candidate{{Type: "host", Host: "::1", Port: 41236}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("candidates() = %+v, want %+v", got, want)
		}
	})

	t.Run("valid srflx prefix override", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_ADVERTISE", "srflx:127.0.0.1:41237")
		got := dl.candidates()
		want := []proto.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: 41237}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("candidates() = %+v, want %+v", got, want)
		}
	})

	t.Run("valid host prefix override", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_ADVERTISE", "host:127.0.0.1:41238")
		got := dl.candidates()
		want := []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: 41238}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("candidates() = %+v, want %+v", got, want)
		}
	})

	for _, bad := range []string{"not-an-addr", "127.0.0.1:0", "127.0.0.1"} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			t.Setenv("TUNN_DIRECT_ADVERTISE", bad)
			got := dl.candidates()
			if !containsCandidate(got, *srflx) {
				t.Fatalf("invalid override %q did not fall back to normal candidates: %+v", bad, got)
			}
			for _, c := range got {
				if c.Type == "host" && c.Port != dl.port {
					t.Errorf("fallback host candidate port = %d, want %d", c.Port, dl.port)
				}
			}
		})
	}
}
