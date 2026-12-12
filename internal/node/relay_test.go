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

// R forwards the full flags byte between the two legs: a caller leg that
// declared resume (and diag) makes R answer the target's leg with the same
// flags, so B routes the session with no sniff — the mechanism that lets a
// resumed or diagnostic caller use an in-room peer relay without a timer.
func TestRelaySpliceFlagsPassthrough(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	if _, ok := dlR.relays.install("resFlagA", "resFlagB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}

	aFlags := byte(proto.DirectFlagResume | proto.DirectFlagDiag)
	// Both legs are rung 3 (token + flags in the SNI). Open both streams first
	// so the pair attaches before either ack is read.
	aConn := quicDial(t, dlR, r.hostPriv, "resFlagA", aFlags)
	aSt := openLeg(t, aConn)
	bConn := quicDial(t, dlR, r.hostPriv, "resFlagB", 0)
	bSt := openLeg(t, bConn)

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
	t.Parallel()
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

	if _, err := quicSSH3(t, dlR, "badKeyA", 0, b.hostKey.PublicKey(), signer(t)); err == nil {
		t.Fatal("unauthorized key completed a relayed SSH session")
	}
}

// Revoking a caller key on B closes its inner SSH connection, which tears the
// QUIC stream down and, through R's splice, ends A's session.
func TestRelaySpliceRevocation(t *testing.T) {
	t.Parallel()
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

	cl, err := quicSSH3(t, dlR, "revA", 0, b.hostKey.PublicKey(), good)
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

// A relay leg carrying a token R never armed is refused during the TLS
// handshake (GetConfigForClient): no slot matches.
func TestRelayRejectsUnknownToken(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	if err := dialErr(t, dlR, r.hostPriv, "never-armed", 0); err == nil {
		t.Fatal("unknown relay token was accepted")
	}
}

// An unmatched single leg is abandoned at its TTL: the slice frees the slot and
// closes the waiting leg, so nothing leaks.
func TestRelaySlotExpiry(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	dlR.relays.ttl = 120 * time.Millisecond // shorten for the test (no readers yet)
	if _, ok := dlR.relays.install("expA", "expB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}
	if got := dlR.relays.activeCount(); got != 1 {
		t.Fatalf("active slots = %d, want 1", got)
	}

	conn := quicDial(t, dlR, r.hostPriv, "expA", 0)
	st := openLeg(t, conn)
	_ = st.SetDeadline(time.Now().Add(3 * time.Second))
	if _, err := proto.ReadDirectAck(st); err == nil {
		t.Fatal("a lone leg got an ack with no partner")
	}

	eventually(t, 2*time.Second, "relay slot to expire", func() bool {
		return dlR.relays.activeCount() == 0
	})
}

// The pairing table enforces its concurrent-pair cap and rejects malformed
// token pairs.
func TestRelayTableCapAndTokens(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if !slices.Contains(advertisedStreams(dl, false, false), proto.StreamRelay) {
		t.Error("the relay capability is not advertised by default")
	}
	if slices.Contains(advertisedStreams(dl, true, false), proto.StreamRelay) {
		t.Error("--peer-relay=false still advertised the relay capability")
	}
}

// Completed (actively spliced) pairs must still count toward relayTable.max
// until the splice exits and calls the returned release func.
func TestRelayTableActiveSpliceCap(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(time.Minute, 2)
	s1, ok := tt.install("a1", "a2", nil, nil)
	if !ok {
		t.Fatal("slot 1 refused")
	}
	s2, ok := tt.install("b1", "b2", nil, nil)
	if !ok {
		t.Fatal("slot 2 refused")
	}
	if tt.activeCount() != 2 {
		t.Fatalf("activeCount = %d, want 2", tt.activeCount())
	}

	// Completing s1 transitions it from armed to an active splice: tokens are
	// removed, but capacity remains occupied until release1() is called.
	release1 := tt.complete(s1)
	if tt.valid("a1") || tt.valid("a2") {
		t.Fatal("completed slot tokens should be removed from entries")
	}
	if tt.activeCount() != 2 {
		t.Fatalf("activeCount after complete = %d, want 2", tt.activeCount())
	}
	if _, ok := tt.install("c1", "c2", nil, nil); ok {
		t.Fatal("install succeeded while active splice + armed slot filled max")
	}

	// Completing s2 as well keeps both slots occupied as active splices.
	release2 := tt.complete(s2)
	if _, ok := tt.install("c1", "c2", nil, nil); ok {
		t.Fatal("install succeeded while two active splices filled max")
	}

	// Releasing s1 (idempotently) frees exactly one slot.
	release1()
	release1()
	if tt.activeCount() != 1 {
		t.Fatalf("activeCount after release1 = %d, want 1", tt.activeCount())
	}
	if _, ok := tt.install("c1", "c2", nil, nil); !ok {
		t.Fatal("install refused after active splice released")
	}
	release2()
	if tt.activeCount() != 1 {
		t.Fatalf("activeCount after release2 = %d, want 1", tt.activeCount())
	}
}

// relayTable.await wakes immediately when install arms the awaited token
// (without polling) and caps concurrent waiters at maxRelayWaiters so unknown
// SNIs cannot pin unbounded goroutines.
func TestRelayTableAwaitInstantWakeupAndCap(t *testing.T) {
	t.Parallel()
	tt := newRelayTable(time.Minute, 4)

	// 1. Event-driven instant wakeup on install.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	got := make(chan bool, 1)
	go func() {
		got <- tt.await(ctx, "raceA", 5*time.Second)
	}()
	eventually(t, time.Second, "await waiter registered", func() bool {
		tt.mu.Lock()
		defer tt.mu.Unlock()
		return tt.waiterCount == 1
	})
	start := time.Now()
	if _, ok := tt.install("raceA", "raceB", nil, nil); !ok {
		t.Fatal("install race slot")
	}
	select {
	case ok := <-got:
		if !ok {
			t.Fatal("await returned false after token was installed")
		}
		if d := time.Since(start); d > 100*time.Millisecond {
			t.Fatalf("await wakeup took %v, want instant", d)
		}
	case <-time.After(time.Second):
		t.Fatal("await did not wake after install")
	}

	// 2. Waiter cap: maxRelayWaiters unknown tokens block, the next returns
	// false immediately without blocking.
	wctx, wcancel := context.WithCancel(context.Background())
	done := make(chan bool, maxRelayWaiters)
	for i := range maxRelayWaiters {
		tok := "unknown-" + string(rune('a'+i))
		go func() {
			done <- tt.await(wctx, tok, 5*time.Second)
		}()
	}
	eventually(t, time.Second, "all waiter slots filled", func() bool {
		tt.mu.Lock()
		defer tt.mu.Unlock()
		return tt.waiterCount == maxRelayWaiters
	})

	overflowStart := time.Now()
	if tt.await(wctx, "overflow-tok", 5*time.Second) {
		t.Fatal("overflow await unexpectedly returned true")
	}
	if d := time.Since(overflowStart); d > 100*time.Millisecond {
		t.Fatalf("overflow await blocked for %v, want immediate false", d)
	}

	// Cancelling context releases all waiters cleanly.
	wcancel()
	for range maxRelayWaiters {
		select {
		case ok := <-done:
			if ok {
				t.Fatal("cancelled unknown await returned true")
			}
		case <-time.After(time.Second):
			t.Fatal("cancelled waiter did not exit")
		}
	}
	tt.mu.Lock()
	remaining := tt.waiterCount
	waiterKeys := len(tt.waiters)
	tt.mu.Unlock()
	if remaining != 0 || waiterKeys != 0 {
		t.Fatalf("waiters leaked: count=%d keys=%d", remaining, waiterKeys)
	}
}
