package listener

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
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// quicDialErr opens a tunn-direct/3 QUIC connection to the listener's shared
// port, pinning the server certificate's ed25519 key against the host key and
// carrying token and flags in the TLS 1.3 ServerName.
func quicDialErr(t *testing.T, dl *Listener, hostPriv ed25519.PrivateKey, token string, flags byte) (*quic.Conn, error) {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	tr := &quic.Transport{Conn: pc}
	tlsConf := &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{link.DirectALPN3},
		ServerName:         link.EncodeDirectSNI(token, flags),
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPriv.Public()) {
				return errors.New("listener cert key does not match host key")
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

// Direct QUIC stream end-to-end: HandlePunch admits a token, caller pins the
// listener's cert, OnStream echoes bytes, and a 2nd stream on DirectALPN3 is
// rejected.
func TestDirectQUICStreamAndSecondStreamRejected(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListener(t, priv, StunConfig{Primary: "off"})

	resp := dl.HandlePunch(t.Context(), link.PunchReq{Token: "tok-good"})
	if !resp.OK || resp.HostKey != dl.hostKeyLine {
		t.Fatalf("HandlePunch resp: %+v (want host key %q)", resp, dl.hostKeyLine)
	}
	if len(resp.Candidates) == 0 {
		t.Fatal("HandlePunch resp carried no candidates")
	}

	conn := quicDial(t, dl, priv, "tok-good", 0)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}
	const payload = "hello-direct-quic"
	if _, err := st.Write([]byte(payload)); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(st, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != payload {
		t.Fatalf("echo = %q, want %q", got, payload)
	}

	// Opening a second stream on DirectALPN3 must cause the listener to close
	// the connection with an application error.
	if st2, err := conn.OpenStreamSync(ctx); err == nil {
		_, _ = st2.Write([]byte("extra"))
	}
	select {
	case <-conn.Context().Done():
	case <-time.After(2 * time.Second):
		t.Fatal("connection was not closed after opening a 2nd stream on DirectALPN3")
	}
}

// The QUIC server certificate carries the ed25519 host key, so a caller can
// pin it against the host_key learned over the relay.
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
		t.Fatal("QUIC certificate key does not match the host key")
	}
}

// HandlePunch records the token, answers with the host key and candidates, and
// sprays a UDP ping at the caller's candidate that the caller can answer.
func TestPunchReplyAndSpray(t *testing.T) {
	t.Parallel()
	priv := hostKey(t)
	dl := startListener(t, priv, StunConfig{Primary: "off"})

	caller, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cport := caller.LocalAddr().(*net.UDPAddr).Port

	resp := dl.HandlePunch(t.Context(), link.PunchReq{
		Token:      "spray-1",
		Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: cport}},
	})
	if !resp.OK {
		t.Fatalf("punch refused: %+v", resp)
	}
	if resp.HostKey != dl.hostKeyLine {
		t.Fatalf("host key = %q, want %q", resp.HostKey, dl.hostKeyLine)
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
	if !link.IsPunchProbe(buf[:n]) || link.PunchKind(buf[:n]) != link.PunchKindPing {
		t.Fatalf("probe is not a punch ping: %q", buf[:n])
	}
	if got := link.PunchToken(buf[:n]); got != "spray-1" {
		t.Fatalf("probe token = %q, want spray-1", got)
	}
	// Answer the ping: the listener signals the punch and stops spraying.
	if _, err := caller.WriteToUDP(link.EncodePunchProbe(link.PunchKindPong, "spray-1"), from); err != nil {
		t.Fatal(err)
	}
}

// The seen channel is registered synchronously by startSpray, before the spray
// goroutine runs, so a probe answered the instant after startSpray is honored
// and the spray stops cleanly instead of living out its full window.
func TestStartSprayEarlySignalStops(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	caller, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cport := caller.LocalAddr().(*net.UDPAddr).Port

	stop := dl.startSpray("early", []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: cport}})
	if !sprayRegistered(dl, "early") {
		t.Fatal("punchSeen was not registered synchronously by startSpray")
	}
	// Signal immediately: a buffered seen channel plus synchronous
	// registration means the wake-up cannot be lost to goroutine scheduling.
	dl.signalPunch("early")
	eventually(t, time.Second, "spray for token early to deregister", func() bool {
		return !sprayRegistered(dl, "early")
	})
	stop() // idempotent: safe after the spray already stopped
}

// Calling the stop func returned by startSpray cancels the spray promptly so
// no spray goroutine lingers.
func TestStartSprayStopCancelsSpray(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	stop := dl.startSpray("werr", []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}})
	stop()
	eventually(t, 750*time.Millisecond, "spray for token werr to deregister", func() bool {
		return !sprayRegistered(dl, "werr")
	})
}

// StopSpray cancels the spray started by HandlePunch when the node's PunchResp
// write fails, so a caller that hangs up does not leave probes running.
func TestStopSprayCancelsHandlePunchSpray(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	resp := dl.HandlePunch(t.Context(), link.PunchReq{
		Token:      "werr",
		Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}},
	})
	if !resp.OK {
		t.Fatalf("HandlePunch: %+v", resp)
	}
	if !sprayRegistered(dl, "werr") {
		t.Fatal("HandlePunch did not register a spray")
	}
	dl.StopSpray("werr")
	eventually(t, 750*time.Millisecond, "spray for token werr to deregister", func() bool {
		return !sprayRegistered(dl, "werr")
	})
	dl.StopSpray("werr") // idempotent
	dl.StopSpray("")
	var nilL *Listener
	nilL.StopSpray("werr")
}

// The first spray retry follows at ~25ms rather than the old fixed 100ms: three
// probes land well within 150ms, which the previous 100ms ticker could not do
// (its third probe would not arrive until ~200ms).
func TestSprayBackoffFirstRetryFasterThanInterval(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	caller, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	defer caller.Close()
	cport := caller.LocalAddr().(*net.UDPAddr).Port

	stop := dl.startSpray("backoff", []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: cport}})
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
func sprayRegistered(d *Listener, token string) bool {
	return d.punch.hasSpray(token)
}

// An empty token gets an explicit refusal rather than a link.
func TestPunchEmptyTokenRefused(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	resp := dl.HandlePunch(t.Context(), link.PunchReq{Token: ""})
	if resp.OK || resp.Error == "" {
		t.Fatalf("empty token: %+v, want refusal", resp)
	}
}

// A change to the srflx candidate triggers OnUpdate, and an unchanged one does
// not.
func TestCandidatesRefresh(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	updates := make(chan publishedSnap, 4)
	dl.onUpdate = func() {
		updates <- publishedSnap{cands: dl.Candidates(), nat: dl.NATClass()}
	}

	srflx := &link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}
	if _, changed := dl.stun.commitRefresh(dl.stun.currentGen(), "", srflx, nil); !changed {
		t.Fatal("first srflx should count as a change")
	}
	if _, changed := dl.stun.commitRefresh(dl.stun.currentGen(), "", &link.Candidate{Type: "srflx", Host: "203.0.113.7", Port: 40000}, nil); changed {
		t.Fatal("an identical srflx should not count as a change")
	}
	if !containsCandidate(dl.Candidates(), *srflx) {
		t.Fatal("Candidates() does not include the srflx")
	}

	dl.publish()
	select {
	case m := <-updates:
		if !containsCandidate(m.cands, *srflx) {
			t.Fatalf("refresh carried no srflx: %+v", m.cands)
		}
		var host int
		for _, c := range m.cands {
			if c.Type == "host" {
				host++
			}
		}
		if host == 0 {
			t.Fatalf("refresh carried no host candidates: %+v", m.cands)
		}
		// STUN is off in this listener, so the refresh names the disabled class.
		if m.nat != stun.NATDisabled {
			t.Fatalf("refresh NAT = %q, want %q", m.nat, stun.NATDisabled)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for OnUpdate")
	}
}

// A STUN-disabled listener reports NATDisabled from the start (before any
// gather), and a STUN-driven NAT change counts as a publish-worthy change.
func TestNATClass(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	if got := dl.NATClass(); got != stun.NATDisabled {
		t.Fatalf("disabled listener NATClass = %q, want %q", got, stun.NATDisabled)
	}
	if _, changed := dl.stun.commitRefresh(dl.stun.currentGen(), stun.NATDisabled, nil, nil); changed {
		t.Fatal("setting the same class should not count as a change")
	}
	if _, changed := dl.stun.commitRefresh(dl.stun.currentGen(), stun.NATCone, nil, nil); !changed {
		t.Fatal("changing the class should count as a change")
	}
	if got := dl.NATClass(); got != stun.NATCone {
		t.Fatalf("NATClass = %q, want %q", got, stun.NATCone)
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

	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	mapped, err := stun.Bind(ctx, dl.stun.pc, stunPC.LocalAddr().(*net.UDPAddr))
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
	srflx4 := &link.Candidate{Type: "srflx", Host: "203.0.113.20", Port: 41000}
	srflx6 := &link.Candidate{Type: "srflx", Host: "2001:db8::20", Port: 55000}

	got := buildCandidates(addrs, 55000, srflx4, srflx6)
	// 2001:db8::20:55000 matches srflx6 so it must be emitted once as srflx,
	// not duplicated as host.
	want := []link.Candidate{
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
	probe := link.EncodePunchProbe(link.PunchKindPing, "tok")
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
// a wake) republishes the listener's candidates immediately, without waiting
// for the stunKeepalive tick (25s).
func TestNetmonPublishesCandidates(t *testing.T) {
	t.Parallel()
	changes := make(chan link.NetChange, 1)
	updates := make(chan publishedSnap, 4)

	var dl *Listener
	dl, err := New(Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "off"},
		DisableMDNS: true,
		NetMonitor:  chanNetMonitor{ch: changes},
		Log:         io.Discard,
		OnUpdate: func() {
			updates <- publishedSnap{cands: dl.Candidates(), nat: dl.NATClass()}
		},
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go dl.keepaliveLoop(ctx)

	changes <- link.NetChange{Reason: link.NetChangeIface}

	select {
	case m := <-updates:
		var host int
		for _, c := range m.cands {
			if c.Type == "host" {
				host++
			}
		}
		if host == 0 {
			t.Fatalf("refresh carried no host candidates: %+v", m.cands)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no candidates refresh after a netmon event")
	}
}

// TestKeepaliveLoopDisabledStunNeverRefreshes verifies that when STUN is
// disabled, keepaliveLoop does not start the periodic STUN ticker or invoke
// refreshStun (even across multiple keepalive intervals and netmon events).
func TestKeepaliveLoopDisabledStunNeverRefreshes(t *testing.T) {
	t.Parallel()
	dl, err := New(Config{
		HostKey:     hostKey(t),
		Stun:        StunConfig{Primary: "off"},
		DisableMDNS: true,
		Log:         io.Discard,
	})
	if err != nil || dl == nil {
		t.Fatalf("New returned (%v, %v)", dl, err)
	}
	defer dl.Close()

	dl.stun.keepaliveInterval = 10 * time.Millisecond

	synctest.Test(t, func(t *testing.T) {
		changes := make(chan link.NetChange, 1)
		dl.stun.subscribeNetmon = func(context.Context) (<-chan link.NetChange, func()) {
			return changes, func() {}
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan struct{})
		go func() {
			defer close(done)
			dl.keepaliveLoop(ctx)
		}()

		changes <- link.NetChange{Reason: link.NetChangeIface}
		time.Sleep(60 * time.Millisecond)
		cancel()
		<-done
	})

	if got := dl.stun.refreshCount.Load(); got != 0 {
		t.Fatalf("stunRefreshCount = %d with STUN disabled, want 0", got)
	}
}

// The punch token table admits a token once, expires it, and stays bounded.
func TestTokenTable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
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
		time.Sleep(81 * time.Millisecond)
		if tt.valid("exp") {
			t.Fatal("token did not expire after TTL")
		}
	})
}

func containsCandidate(list []link.Candidate, want link.Candidate) bool {
	for _, c := range list {
		if c == want {
			return true
		}
	}
	return false
}

// Candidates carry the listener's port and only addresses a peer could dial,
// re-enumerated from the host's interfaces; a nil listener reports none.
func TestDirectCandidates(t *testing.T) {
	t.Parallel()
	dl := startListener(t, hostKey(t), StunConfig{Primary: "off"})
	for _, c := range dl.Candidates() {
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
	var nilLink *Listener
	if nilLink.Candidates() != nil {
		t.Error("a missing listener must report no candidates")
	}
}

func TestDirectCandidatesAdvertiseOverride(t *testing.T) {
	t.Parallel()
	srflx := &link.Candidate{Type: "srflx", Host: "198.51.100.10", Port: 44444}

	t.Run("valid IPv4 override", func(t *testing.T) {
		dl := startListenerCfg(t, Config{
			HostKey:     hostKey(t),
			Stun:        StunConfig{Primary: "off"},
			Advertise:   " 127.0.0.1:41234 ",
			DisableMDNS: true,
		})
		dl.stun.commitRefresh(dl.stun.currentGen(), "", srflx, nil)
		got := dl.Candidates()
		want := []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 41234}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("Candidates() = %+v, want %+v", got, want)
		}
		var nilLink *Listener
		if nilLink.Candidates() != nil {
			t.Fatal("nil Listener must still return nil")
		}
	})

	t.Run("valid IPv4-mapped IPv6 unmaps", func(t *testing.T) {
		dl := startListenerCfg(t, Config{
			HostKey:     hostKey(t),
			Stun:        StunConfig{Primary: "off"},
			Advertise:   "[::ffff:127.0.0.1]:41235",
			DisableMDNS: true,
		})
		got := dl.Candidates()
		want := []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 41235}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("Candidates() = %+v, want %+v", got, want)
		}
	})

	t.Run("valid IPv6 override", func(t *testing.T) {
		dl := startListenerCfg(t, Config{
			HostKey:     hostKey(t),
			Stun:        StunConfig{Primary: "off"},
			Advertise:   "[::1]:41236",
			DisableMDNS: true,
		})
		got := dl.Candidates()
		want := []link.Candidate{{Type: "host", Host: "::1", Port: 41236}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("Candidates() = %+v, want %+v", got, want)
		}
	})

	t.Run("valid srflx prefix override", func(t *testing.T) {
		dl := startListenerCfg(t, Config{
			HostKey:     hostKey(t),
			Stun:        StunConfig{Primary: "off"},
			Advertise:   "srflx:127.0.0.1:41237",
			DisableMDNS: true,
		})
		got := dl.Candidates()
		want := []link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: 41237}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("Candidates() = %+v, want %+v", got, want)
		}
	})

	t.Run("valid host prefix override", func(t *testing.T) {
		dl := startListenerCfg(t, Config{
			HostKey:     hostKey(t),
			Stun:        StunConfig{Primary: "off"},
			Advertise:   "host:127.0.0.1:41238",
			DisableMDNS: true,
		})
		got := dl.Candidates()
		want := []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 41238}}
		if len(got) != 1 || got[0] != want[0] {
			t.Fatalf("Candidates() = %+v, want %+v", got, want)
		}
	})

	for _, bad := range []string{"not-an-addr", "127.0.0.1:0", "127.0.0.1"} {
		t.Run("invalid_"+bad, func(t *testing.T) {
			dl := startListenerCfg(t, Config{
				HostKey:     hostKey(t),
				Stun:        StunConfig{Primary: "off"},
				Advertise:   bad,
				DisableMDNS: true,
			})
			dl.stun.commitRefresh(dl.stun.currentGen(), "", srflx, nil)
			got := dl.Candidates()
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
