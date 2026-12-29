package node

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/listener"
)

// R is a 100% blind UDP forwarder: an unauthorized caller key is refused by B's
// inner server, so R cannot be terminating (or authenticating) the SSH session.
func TestRelayGeneveUnauthorizedKeyRefused(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startNodeListener(t, r)
	b := newInnerServer(hostKey(t), "")
	good := signer(t)
	b.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	_ = startNodeListener(t, b)

	const vni = uint32(0x111111)
	if resp := armViaRelay(t, r, link.RelayControl{Role: "relay", VNI: vni, TokenA: "badKeyA", TokenB: "badKeyB"}); !resp.OK {
		t.Fatalf("arm relay slot: %+v", resp)
	}
	if resp := armViaRelay(t, b, link.RelayControl{
		Role:       "target",
		VNI:        vni,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
		Token:      "badKeyB",
		PunchToken: "punchBadKey",
	}); !resp.OK {
		t.Fatalf("arm target: %+v", resp)
	}

	if _, err := dialGeneveSSH(t, dlR, vni, "badKeyA", b, "punchBadKey", 0, signer(t)); err == nil {
		t.Fatal("unauthorized key completed a relayed SSH session")
	}
}

// Revoking a caller key on B closes its inner SSH connection, which tears the
// end-to-end QUIC connection down and ends A's session.
func TestRelayGeneveRevocation(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startNodeListener(t, r)
	b := newInnerServer(hostKey(t), "")
	good := signer(t)
	b.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	_ = startNodeListener(t, b)

	const vni = uint32(0x222222)
	if resp := armViaRelay(t, r, link.RelayControl{Role: "relay", VNI: vni, TokenA: "revA", TokenB: "revB"}); !resp.OK {
		t.Fatalf("arm relay slot: %+v", resp)
	}
	if resp := armViaRelay(t, b, link.RelayControl{
		Role:       "target",
		VNI:        vni,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
		Token:      "revB",
		PunchToken: "punchRev",
	}); !resp.OK {
		t.Fatalf("arm target: %+v", resp)
	}

	cl, err := dialGeneveSSH(t, dlR, vni, "revA", b, "punchRev", 0, good)
	if err != nil {
		t.Fatalf("relayed inner ssh: %v", err)
	}
	s, _ := cl.NewSession()
	if out, err := s.Output("echo live"); err != nil || strings.TrimSpace(string(out)) != "live" {
		t.Fatalf("live relayed session: %q %v", out, err)
	}
	done := make(chan error, 1)
	go func() { done <- cl.Wait() }()
	b.setKeys(nil) // revoke
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("revoked relayed session stayed open")
	}
}

// serveRelay dispatches both roles and rejects an unknown one.
func TestServeRelayRoles(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	_ = startNodeListener(t, srv)

	if resp := armViaRelay(t, srv, link.RelayControl{Role: "relay", VNI: 77, TokenA: "sa", TokenB: "sb"}); !resp.OK {
		t.Fatalf("relay arm refused: %+v", resp)
	}
	if resp := armViaRelay(t, srv, link.RelayControl{Role: "target", VNI: 0, Token: "t", PunchToken: "p"}); resp.OK {
		t.Fatalf("VNI=0 target request was accepted: %+v", resp)
	}
	if resp := armViaRelay(t, srv, link.RelayControl{Role: "target", VNI: 77, Token: "t"}); resp.OK {
		t.Fatalf("missing PunchToken target request was accepted: %+v", resp)
	}
	if resp := armViaRelay(t, srv, link.RelayControl{Role: "target", VNI: 77, Token: "t", PunchToken: "punch77"}); !resp.OK {
		t.Fatalf("a valid target request was refused: %+v", resp)
	}
	if resp := armViaRelay(t, srv, link.RelayControl{Role: "nope"}); resp.OK {
		t.Fatal("an unknown role was accepted")
	}
}

// advertisedStreams advertises the relay capability only with a direct listener
// that has a bound UDP port and without --peer-relay=false, the resume kind
// only when resume is enabled, and always advertises the base kinds.
func TestAdvertisedStreams(t *testing.T) {
	t.Parallel()
	for _, k := range []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag} {
		if !slices.Contains(advertisedStreams(nil, false, false), k) {
			t.Errorf("base kind %q missing from the hello", k)
		}
	}
	if slices.Contains(advertisedStreams(nil, false, false), proto.StreamSSHResume) {
		t.Error("resume kind advertised while resume is disabled")
	}
	if !slices.Contains(advertisedStreams(nil, false, true), proto.StreamSSHResume) {
		t.Error("resume kind missing while resume is enabled")
	}
	if slices.Contains(advertisedStreams(nil, false, false), proto.StreamRelay) {
		t.Error("a node without a direct listener advertised the relay capability")
	}

	srv := newInnerServer(hostKey(t), "")
	dl := startNodeListener(t, srv)
	if !slices.Contains(advertisedStreams(dl, false, false), proto.StreamRelay) {
		t.Error("the relay capability is not advertised by default")
	}
	if slices.Contains(advertisedStreams(dl, true, false), proto.StreamRelay) {
		t.Error("--peer-relay=false still advertised the relay capability")
	}
}

// TestNoRelayAcceptsTargetAndRejectsRelay verifies that a node configured with
// NoRelay: true (DisablePeerRelay: true, DisableExit: true) omits StreamRelay
// from advertisedStreams, rejects Role "relay" with "relay disabled", and still
// handles Role "target" (both control ack and end-to-end Geneve SSH).
func TestNoRelayAcceptsTargetAndRejectsRelay(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startNodeListener(t, r)

	b := newInnerServer(hostKey(t), "")
	good := signer(t)
	b.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dlB := startNodeListener(t, b, func(c *listener.Config) {
		c.DisablePeerRelay = true
		c.DisableExit = true
	})

	streams := advertisedStreams(dlB, true, false)
	if !slices.Contains(streams, proto.StreamPunch) {
		t.Fatalf("advertisedStreams(noRelay=true) missing StreamPunch: %v", streams)
	}
	if slices.Contains(streams, proto.StreamRelay) {
		t.Fatalf("advertisedStreams(noRelay=true) unexpectedly included StreamRelay: %v", streams)
	}

	if resp := armViaRelay(t, b, link.RelayControl{Role: "relay", VNI: 77, TokenA: "sa", TokenB: "sb"}); resp.OK || resp.Error != "relay disabled" {
		t.Fatalf("Role=relay on NoRelay node = %+v; want {OK:false Error:relay disabled}", resp)
	}

	const vni = uint32(0x333333)
	if resp := armViaRelay(t, r, link.RelayControl{Role: "relay", VNI: vni, TokenA: "noRelA", TokenB: "noRelB"}); !resp.OK {
		t.Fatalf("arm relay slot on R: %+v", resp)
	}
	if resp := armViaRelay(t, b, link.RelayControl{
		Role:       "target",
		VNI:        vni,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
		Token:      "noRelB",
		PunchToken: "punchNoRel",
	}); !resp.OK {
		t.Fatalf("Role=target on NoRelay node refused: %+v", resp)
	}

	cl, err := dialGeneveSSH(t, dlR, vni, "noRelA", b, "punchNoRel", 0, good)
	if err != nil {
		t.Fatalf("relayed SSH to NoRelay target failed: %v", err)
	}
	s, err := cl.NewSession()
	if err != nil {
		t.Fatalf("NewSession: %v", err)
	}
	if out, err := s.Output("echo ok"); err != nil || strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("relayed session output = %q, %v; want ok", out, err)
	}
}

// A full direct SSH session over QUIC: the node admits a punched token, the
// caller pins the node's cert, an authorized key is served and a stranger is
// not.
func TestDirectQUICSSHSession(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), `printf ok`)
	good := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dl := startNodeListener(t, srv)

	// Unauthorized key: the punch admits the link, the inner SSH auth refuses.
	r1 := punch(t, srv, link.PunchReq{Token: "tok-bad"})
	if !r1.OK {
		t.Fatalf("punch refused: %+v", r1)
	}
	if _, err := quicSSH(t, quicDial(t, dl, srv.hostPriv, "tok-bad", 0), srv.hostKey.PublicKey(), signer(t)); err == nil {
		t.Fatal("unauthorized key accepted over QUIC direct link")
	}

	// Authorized key: end to end.
	r2 := punch(t, srv, link.PunchReq{Token: "tok-good"})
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
	if err != nil || strings.TrimSpace(string(out)) != "hi" {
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
	dl := startNodeListener(t, srv)

	punch(t, srv, link.PunchReq{Token: "revoke"})
	cl, err := quicSSH(t, quicDial(t, dl, srv.hostPriv, "revoke", 0), srv.hostKey.PublicKey(), k)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := cl.NewSession()
	if out, err := s.Output("echo live"); err != nil || strings.TrimSpace(string(out)) != "live" {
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

// TestServeStreamBareSSHResumeEnabled proves an ordinary relayed SSH stream (no
// resume preface) is served unchanged when resume is enabled.
func TestServeStreamBareSSHResumeEnabled(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), `printf ok`)
	startNodeListener(t, srv)
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		if a, err := l.Accept(); err == nil {
			srv.serveStream(a)
		}
	}()
	b, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteStreamHeader(b, proto.StreamSSH); err != nil {
		t.Fatal(err)
	}
	sc, chans, reqs, err := ssh.NewClientConn(b, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(k)},
		HostKeyCallback: ssh.FixedHostKey(srv.hostKey.PublicKey()),
	})
	if err != nil {
		t.Fatalf("bare ssh with resume enabled: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	defer cl.Close()
	s, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	out, err := s.Output("echo plain")
	if err != nil || !strings.Contains(string(out), "plain") {
		t.Fatalf("bare ssh output = %q %v", out, err)
	}
}

// TestServeStreamSilentClientServed guards the legacy server-speaks-first path.
func TestServeStreamSilentClientServed(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	startNodeListener(t, srv)
	a, b := net.Pipe()
	go srv.serveStream(b)
	if err := proto.WriteStreamHeader(a, proto.StreamSSH); err != nil {
		t.Fatal(err)
	}
	_ = a.SetReadDeadline(time.Now().Add(3 * time.Second))
	line, err := bufio.NewReader(a).ReadString('\n')
	if err != nil {
		t.Fatalf("node sent no banner to a silent legacy client: %v", err)
	}
	if !strings.HasPrefix(line, "SSH-2.0-") {
		t.Fatalf("first server bytes = %q, want an SSH banner", line)
	}
}

// openDiagStream opens a direct QUIC stream to dl with tok and DirectFlagDiag
// in the TLS 1.3 ServerName and returns a diag.Conn for the stream.
func openDiagStream(t *testing.T, dl *listener.Listener, hostPriv ed25519.PrivateKey, tok string) *diag.Conn {
	t.Helper()
	conn := quicDial(t, dl, hostPriv, tok, link.DirectFlagDiag)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	return diag.NewConn(&nodeQUICStreamConn{Stream: st, conn: conn})
}

// A direct QUIC diagnostic stream is served by the node's diagnostic handler:
// the caller pings and runs a bounded bandwidth phase, never an SSH session.
func TestDirectQUICDiag(t *testing.T) {
	t.Parallel()
	srv := newInnerServer(hostKey(t), "")
	dl := startNodeListener(t, srv)

	if r := punch(t, srv, link.PunchReq{Token: "diag-tok"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}
	c := openDiagStream(t, dl, srv.hostPriv, "diag-tok")
	for i := 0; i < 3; i++ {
		if _, err := c.Ping([]byte("hello-diag")); err != nil {
			t.Fatalf("ping %d: %v", i, err)
		}
	}
	res, err := c.BwDown(60 * time.Millisecond)
	if err != nil {
		t.Fatalf("bw-down: %v", err)
	}
	if res.Bytes <= 0 {
		t.Fatalf("bw-down Bytes = %d, want > 0", res.Bytes)
	}
}

// A diagnostic session survives the in-room Geneve peer relay: A binds with R,
// dials B end-to-end over Geneve with DirectFlagDiag, and B routes the stream
// to its diagnostic handler — so the echo pings and bandwidth test run through
// R's stateless UDP forwarder.
func TestPeerRelayDiag(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startNodeListener(t, r)
	b := newInnerServer(hostKey(t), "")
	_ = startNodeListener(t, b)

	const vni = uint32(0x102030)
	armPeerRelayPair(t, r, dlR, b, vni, "diagA", "diagB", "diagPunch")

	cl := newNodeGeneveTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), quicDialAttemptTimeout)
	defer cancel()
	rAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.Port()}
	conn, err := cl.dial(ctx, rAddr, vni, "diagA", b.hostPriv, "diagPunch", link.DirectFlagDiag, "")
	if err != nil {
		t.Fatalf("geneve relay dial: %v", err)
	}
	defer conn.CloseWithError(0, "")
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("OpenStreamSync: %v", err)
	}

	c := diag.NewConn(&nodeQUICStreamConn{Stream: st, conn: conn})
	for i := 0; i < 3; i++ {
		if _, err := c.Ping([]byte("peer-relay-diag")); err != nil {
			t.Fatalf("ping %d through peer relay: %v", i, err)
		}
	}
	res, err := c.BwUp(60 * time.Millisecond)
	if err != nil {
		t.Fatalf("bw-up through peer relay: %v", err)
	}
	if res.Bytes <= 0 {
		t.Fatalf("bw-up Bytes = %d, want > 0", res.Bytes)
	}
}

// TestNodeGeneveTestClientBindHandlesSupersededChallenge verifies that
// nodeGeneveTestClient.bind recovers both when a retransmitted BindReq causes
// the relay to supersede its pending challenge nonce (matching
// listener.relayTable.handleControl) and when a challenge is dropped so Phase 2
// must refresh BindReq.
func TestNodeGeneveTestClientBindHandlesSupersededChallenge(t *testing.T) {
	t.Parallel()
	const (
		vni = uint32(0x444444)
		tok = "superseded-tok"
	)
	var nonce1, nonce2 [link.GeneveNonceLen]byte
	nonce1[0] = 1
	nonce2[0] = 2

	cases := []struct {
		name           string
		dropSecondChal bool
	}{
		{name: "superseded_challenge", dropSecondChal: false},
		{name: "dropped_challenge_refreshes_req", dropSecondChal: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = pc.Close() })

			go func() {
				buf := make([]byte, 2048)
				var reqCount int
				activeNonce := nonce1
				for {
					n, addr, err := pc.ReadFrom(buf)
					if err != nil {
						return
					}
					et, gotVNI, ok := link.ParseGeneveHeader(buf[:n])
					if !ok || et != link.GeneveProtoControl || gotVNI != vni {
						continue
					}
					payload := buf[link.GeneveHeaderLen:n]
					if len(payload) == 0 {
						continue
					}
					switch payload[0] {
					case link.GeneveBindReq:
						reqCount++
						activeNonce = nonce2
						if reqCount == 1 {
							_, _ = pc.WriteTo(link.EncodeGeneveBindChallenge(vni, nonce1), addr)
							if !tc.dropSecondChal {
								_, _ = pc.WriteTo(link.EncodeGeneveBindChallenge(vni, nonce2), addr)
							}
						} else {
							_, _ = pc.WriteTo(link.EncodeGeneveBindChallenge(vni, nonce2), addr)
						}
					case link.GeneveBindAnswer:
						gotNonce, gotTok, ok := link.DecodeGeneveBindAnswer(payload)
						if ok && gotTok == tok && gotNonce == activeNonce {
							_, _ = pc.WriteTo(link.EncodeGeneveBindAck(vni), addr)
						}
					}
				}
			}()

			cl := newNodeGeneveTestClient(t)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if err := cl.bind(ctx, pc.LocalAddr().(*net.UDPAddr), vni, tok); err != nil {
				t.Fatalf("bind did not recover: %v", err)
			}
		})
	}
}
