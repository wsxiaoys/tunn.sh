package node

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
)

// armViaRelay drives one RelayControl through srv.serveRelay over an in-memory
// pipe and returns the node's answer, exactly as the server's armRelay does.
func armViaRelay(t *testing.T, srv *innerServer, ctrl proto.RelayControl) proto.RelayControlResp {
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
	var resp proto.RelayControlResp
	if err := proto.ReadRelayLine(caller, &resp); err != nil {
		t.Fatalf("read relay resp: %v", err)
	}
	_ = caller.Close()
	<-done
	return resp
}

// relayTarget starts B's real dial path toward R (as serveRelay's "target" role
// does), in its own goroutine; the caller then dials R as A.
func relayTarget(dlB *directLink, r *innerServer, dlR *directLink, token string) {
	go dlB.dialRelay(proto.RelayControl{
		Role:         "target",
		RelayHostKey: r.hostKeyString(),
		RelayCands:   []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.port}},
		Token:        token,
	})
}

// A full rung-3 splice: R pairs an A leg and a B leg over QUIC and forwards the
// bytes between them, so a real inner SSH session (exec) runs end to end through
// R while R holds no session state.
func TestRelaySpliceEndToEnd(t *testing.T) {
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	good := signer(t)
	b.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	if _, ok := dlR.relays.install("spliceA", "spliceB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}
	relayTarget(dlB, r, dlR, "spliceB")

	// A dials R, presents its token, and completes the inner SSH handshake with
	// B's host key — over the splice R forwards blindly.
	cl, err := quicSSH(t, quicDial(t, dlR, r.hostPriv), "spliceA", b.hostKey.PublicKey(), good)
	if err != nil {
		t.Fatalf("relayed inner ssh: %v", err)
	}
	s, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.Output("echo hi")
	if err != nil || string(out) != "hi\n" {
		t.Fatalf("exec over relay = %q, %v; want hi", out, err)
	}
}

// R forwards the full flags byte between the two legs: a caller leg that
// declared resume (and diag) makes R answer the target's leg with the same
// flags, so B routes the session with no sniff — the mechanism that lets a
// resumed or diagnostic caller use an in-room peer relay without a timer.
func TestRelaySpliceFlagsPassthrough(t *testing.T) {
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	if _, ok := dlR.relays.install("resFlagA", "resFlagB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}

	aConn := quicDial(t, dlR, r.hostPriv)
	aCtx, acancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer acancel()
	aSt, err := aConn.OpenStreamSync(aCtx)
	if err != nil {
		t.Fatal(err)
	}
	aFlags := byte(proto.DirectFlagResume | proto.DirectFlagDiag)
	if err := proto.WriteDirectHello(aSt, "resFlagA", aFlags); err != nil {
		t.Fatal(err)
	}

	bConn := quicDial(t, dlR, r.hostPriv)
	bCtx, bcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer bcancel()
	bSt, err := bConn.OpenStreamSync(bCtx)
	if err != nil {
		t.Fatal(err)
	}
	if err := proto.WriteDirectHello(bSt, "resFlagB", 0); err != nil {
		t.Fatal(err)
	}

	// Each ack carries the OTHER leg's flags.
	_ = aSt.SetReadDeadline(time.Now().Add(3 * time.Second))
	if aFlagsGot, err := proto.ReadDirectAck(aSt); err != nil || aFlagsGot != 0 {
		t.Fatalf("A ack = flags %d, err %v; want 0, nil (B declared nothing)", aFlagsGot, err)
	}
	_ = bSt.SetReadDeadline(time.Now().Add(3 * time.Second))
	if bFlagsGot, err := proto.ReadDirectAck(bSt); err != nil || bFlagsGot != aFlags {
		t.Fatalf("B ack = flags %d, err %v; want %d (A declared resume+diag)", bFlagsGot, err, aFlags)
	}
}

// R is a 100% blind forwarder: an unauthorized caller key is refused by B's
// inner server, so R cannot be terminating (or authenticating) the SSH session.
func TestRelaySpliceUnauthorizedKeyRefused(t *testing.T) {
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	good := signer(t)
	b.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	if _, ok := dlR.relays.install("badKeyA", "badKeyB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}
	relayTarget(dlB, r, dlR, "badKeyB")

	if _, err := quicSSH(t, quicDial(t, dlR, r.hostPriv), "badKeyA", b.hostKey.PublicKey(), signer(t)); err == nil {
		t.Fatal("unauthorized key completed a relayed SSH session")
	}
}

// Revoking a caller key on B closes its inner SSH connection, which tears the
// QUIC stream down and, through R's splice, ends A's session.
func TestRelaySpliceRevocation(t *testing.T) {
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	good := signer(t)
	b.setKeys([]string{string(ssh.MarshalAuthorizedKey(good.PublicKey()))})
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	if _, ok := dlR.relays.install("revA", "revB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}
	relayTarget(dlB, r, dlR, "revB")

	cl, err := quicSSH(t, quicDial(t, dlR, r.hostPriv), "revA", b.hostKey.PublicKey(), good)
	if err != nil {
		t.Fatalf("relayed inner ssh: %v", err)
	}
	s, _ := cl.NewSession()
	if out, err := s.Output("echo live"); err != nil || string(out) != "live\n" {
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

// A relay leg carrying a token R never armed is refused at the preface.
func TestRelayRejectsUnknownToken(t *testing.T) {
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	if _, err := quicSSH(t, quicDial(t, dlR, r.hostPriv), "never-armed", r.hostKey.PublicKey(), signer(t)); err == nil {
		t.Fatal("unknown relay token was accepted")
	}
}

// An unmatched single leg is abandoned at its TTL: the slice frees the slot and
// closes the waiting leg, so nothing leaks.
func TestRelaySlotExpiry(t *testing.T) {
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	dlR.relays.ttl = 120 * time.Millisecond // shorten for the test (no readers yet)
	if _, ok := dlR.relays.install("expA", "expB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}
	if got := dlR.relays.activeCount(); got != 1 {
		t.Fatalf("active slots = %d, want 1", got)
	}

	conn := quicDial(t, dlR, r.hostPriv)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if err := proto.WriteDirectHello(st, "expA", 0); err != nil {
		t.Fatal(err)
	}
	_ = st.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := proto.ReadDirectAck(st); err == nil {
		t.Fatal("a lone leg got an ack with no partner")
	}

	deadline := time.Now().Add(2 * time.Second)
	for dlR.relays.activeCount() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := dlR.relays.activeCount(); got != 0 {
		t.Fatalf("slot leaked after TTL: active = %d", got)
	}
}

// The pairing table enforces its concurrent-pair cap and rejects malformed
// token pairs.
func TestRelayTableCapAndTokens(t *testing.T) {
	tt := newRelayTable(time.Minute, 2)
	if _, ok := tt.install("a1", "a2", nil, nil); !ok {
		t.Fatal("slot 1 refused")
	}
	if _, ok := tt.install("b1", "b2", nil, nil); !ok {
		t.Fatal("slot 2 refused")
	}
	if _, ok := tt.install("c1", "c2", nil, nil); ok {
		t.Fatal("cap not enforced")
	}
	if _, ok := tt.install("a1", "z2", nil, nil); ok {
		t.Fatal("a duplicate token was accepted")
	}
	if _, ok := tt.install("", "x", nil, nil); ok {
		t.Fatal("an empty token was accepted")
	}
	if _, ok := tt.install("y", "y", nil, nil); ok {
		t.Fatal("equal tokens were accepted")
	}
	if _, _, ok := tt.match("a1"); !ok {
		t.Fatal("an armed token did not match")
	}
}

// R answers the server "relay busy" when its slot table is full.
func TestServeRelayBusy(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	dl.relays.max = 2 // shrink the cap for the test (no readers yet)

	for _, toks := range [][2]string{{"p1", "p2"}, {"q1", "q2"}} {
		if resp := armViaRelay(t, srv, proto.RelayControl{Role: "relay", TokenA: toks[0], TokenB: toks[1]}); !resp.OK {
			t.Fatalf("arm %v refused: %+v", toks, resp)
		}
	}
	resp := armViaRelay(t, srv, proto.RelayControl{Role: "relay", TokenA: "r1", TokenB: "r2"})
	if resp.OK || resp.Error != "relay busy" {
		t.Fatalf("full table resp = %+v, want relay busy", resp)
	}
}

// serveRelay dispatches both roles and rejects an unknown one: "relay" arms a
// slot, "target" validates the relay host key, anything else is refused.
func TestServeRelayRoles(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "relay", TokenA: "sa", TokenB: "sb"}); !resp.OK {
		t.Fatalf("relay arm refused: %+v", resp)
	}
	if !dl.relays.valid("sa") || !dl.relays.valid("sb") {
		t.Fatal("relay tokens were not armed")
	}
	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "target", Token: "t", RelayHostKey: "not-a-key"}); resp.OK {
		t.Fatalf("a bad relay host key was accepted: %+v", resp)
	}
	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "target", Token: "t", RelayHostKey: srv.hostKeyString()}); !resp.OK {
		t.Fatalf("a valid target request was refused: %+v", resp)
	}
	if resp := armViaRelay(t, srv, proto.RelayControl{Role: "nope"}); resp.OK {
		t.Fatal("an unknown role was accepted")
	}
}

// advertisedStreams advertises the relay capability only with a direct listener
// and without --peer-relay=false, the resume kind only when resume is enabled, and
// always advertises the base kinds.
func TestAdvertisedStreams(t *testing.T) {
	for _, k := range []string{proto.StreamSSH, proto.StreamWeb, proto.StreamPunch} {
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
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if !slices.Contains(advertisedStreams(dl, false, false), proto.StreamRelay) {
		t.Error("the relay capability is not advertised by default")
	}
	if slices.Contains(advertisedStreams(dl, true, false), proto.StreamRelay) {
		t.Error("--peer-relay=false still advertised the relay capability")
	}
}
