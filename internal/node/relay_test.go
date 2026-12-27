package node

import (
	"context"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/listener"
)

// armViaRelay drives one RelayControl through srv.serveRelay over an in-memory
// pipe and returns the node's answer, exactly as the server's armRelay does.
func armViaRelay(t *testing.T, srv *innerServer, ctrl link.RelayControl) link.RelayControlResp {
	t.Helper()
	node, caller := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		srv.serveRelay(node)
	}()
	if err := proto.WriteRelayLine(caller, ctrl); err != nil {
		t.Fatal(err)
	}
	var resp link.RelayControlResp
	if err := proto.ReadRelayLine(caller, &resp); err != nil {
		t.Fatalf("read relay resp: %v", err)
	}
	_ = caller.Close()
	<-done
	return resp
}

func dialGeneveSSH(t *testing.T, dlR *listener.Listener, vni uint32, tokA string, b *innerServer, punchTok string, flags byte, key ssh.Signer) (*ssh.Client, error) {
	t.Helper()
	cl := newNodeGeneveTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	rAddr := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: dlR.Port()}
	conn, err := cl.dial(ctx, rAddr, vni, tokA, b.hostPriv, punchTok, flags, "")
	if err != nil {
		return nil, err
	}
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		_ = conn.CloseWithError(0, "")
		return nil, err
	}
	sc, chans, reqs, err := ssh.NewClientConn(&nodeQUICStreamConn{Stream: st, conn: conn}, "tunn.sh", &ssh.ClientConfig{
		User:            "x",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(key)},
		HostKeyCallback: ssh.FixedHostKey(b.hostKey.PublicKey()),
	})
	if err != nil {
		_ = st.Close()
		_ = conn.CloseWithError(0, "")
		return nil, err
	}
	sshCl := ssh.NewClient(sc, chans, reqs)
	t.Cleanup(func() { _ = sshCl.Close() })
	return sshCl, nil
}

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
