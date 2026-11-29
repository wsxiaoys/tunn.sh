package node

import (
	"context"
	"testing"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
)

// openDiagStream opens a direct QUIC stream to dl with tok and a diagnostic
// DirectHello, asserts the ack echoes DirectFlagDiag, and returns a diag.Conn
// for the stream. A non-diag flag set must not be echoed, which is how a caller
// detects an unsupported peer.
func openDiagStream(t *testing.T, dl *directLink, tok string) *diag.Conn {
	t.Helper()
	conn := quicDial(t, dl, dl.srv.hostPriv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if err := proto.WriteDirectHello(st, tok, proto.DirectFlagDiag); err != nil {
		t.Fatalf("hello: %v", err)
	}
	_ = st.SetReadDeadline(time.Now().Add(5 * time.Second))
	flags, err := proto.ReadDirectAck(st)
	if err != nil {
		t.Fatalf("ack: %v", err)
	}
	if flags&proto.DirectFlagDiag == 0 {
		t.Fatalf("ack flags = %d; want DirectFlagDiag echoed", flags)
	}
	_ = st.SetReadDeadline(time.Time{})
	return diag.NewConn(&quicStreamConn{Stream: st, conn: conn})
}

// A direct QUIC diagnostic stream is served by the node's diagnostic handler:
// the caller pings and runs a bounded bandwidth phase, never an SSH session.
func TestDirectQUICDiag(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})

	if r := punch(t, srv, proto.PunchReq{Token: "diag-tok"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}
	c := openDiagStream(t, dl, "diag-tok")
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

// A caller that does not set DirectFlagDiag is not offered it in the ack, so it
// learns the peer speaks the plain inner session (the backward-compatibility
// negotiation) rather than feeding diag bytes into the sshd.
func TestDirectQUICDiagNegotiation(t *testing.T) {
	srv := newInnerServer(hostKey(t), "")
	dl := startDirect2(t, srv, StunConfig{Primary: "off"})
	if r := punch(t, srv, proto.PunchReq{Token: "plain-tok"}); !r.OK {
		t.Fatalf("punch refused: %+v", r)
	}

	conn := quicDial(t, dl, srv.hostPriv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if err := proto.WriteDirectHello(st, "plain-tok", 0); err != nil {
		t.Fatalf("hello: %v", err)
	}
	_ = st.SetReadDeadline(time.Now().Add(5 * time.Second))
	flags, err := proto.ReadDirectAck(st)
	if err != nil {
		t.Fatalf("ack: %v", err)
	}
	if flags&proto.DirectFlagDiag != 0 {
		t.Fatalf("ack flags = %d; a plain hello must not be offered diag", flags)
	}
}

// A diagnostic session survives the in-room peer relay: A declares
// DirectFlagDiag, R copies it into the ack it sends B, and B routes its leg to
// the diagnostic handler — so the echo pings come back through the splice.
func TestPeerRelayDiag(t *testing.T) {
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	if _, ok := dlR.relays.install("diagA", "diagB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}
	relayTarget(dlB, r, dlR, "diagB")

	conn := quicDial(t, dlR, r.hostPriv)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	if err := proto.WriteDirectHello(st, "diagA", proto.DirectFlagDiag); err != nil {
		t.Fatalf("hello: %v", err)
	}
	_ = st.SetReadDeadline(time.Now().Add(8 * time.Second))
	flags, err := proto.ReadDirectAck(st)
	if err != nil {
		t.Fatalf("ack: %v", err)
	}
	if flags&proto.DirectFlagDiag == 0 {
		t.Fatalf("R forwarded flags = %d; want DirectFlagDiag to reach B", flags)
	}
	_ = st.SetReadDeadline(time.Time{})

	c := diag.NewConn(&quicStreamConn{Stream: st, conn: conn})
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
