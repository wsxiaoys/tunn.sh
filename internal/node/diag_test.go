package node

import (
	"context"
	"testing"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
)

// openDiagStream opens a direct QUIC stream to dl with tok and DirectFlagDiag
// in the TLS 1.3 ServerName and returns a diag.Conn for the stream.
func openDiagStream(t *testing.T, dl *directLink, tok string) *diag.Conn {
	t.Helper()
	conn := quicDial(t, dl, dl.srv.hostPriv, tok, proto.DirectFlagDiag)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	st, err := conn.OpenStreamSync(ctx)
	if err != nil {
		t.Fatalf("open stream: %v", err)
	}
	return diag.NewConn(&quicStreamConn{Stream: st, conn: conn})
}

// A direct QUIC diagnostic stream is served by the node's diagnostic handler:
// the caller pings and runs a bounded bandwidth phase, never an SSH session.
func TestDirectQUICDiag(t *testing.T) {
	t.Parallel()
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

// A diagnostic session survives the in-room peer relay: A declares
// DirectFlagDiag, R copies it into the ack it sends B, and B routes its leg to
// the diagnostic handler — so the echo pings come back through the splice.
func TestPeerRelayDiag(t *testing.T) {
	t.Parallel()
	r := newInnerServer(hostKey(t), "")
	dlR := startDirect2(t, r, StunConfig{Primary: "off"})
	b := newInnerServer(hostKey(t), "")
	dlB := startDirect2(t, b, StunConfig{Primary: "off"})

	if _, ok := dlR.relays.install("diagA", "diagB", nil, nil); !ok {
		t.Fatal("install relay slot")
	}
	relayTarget(dlB, r, dlR, "diagB")

	conn, st, flags := attachRelayLeg(t, dlR, r.hostPriv, "diagA", proto.DirectFlagDiag)
	if flags&proto.DirectFlagDiag == 0 {
		t.Fatalf("R forwarded flags = %d; want DirectFlagDiag to reach B", flags)
	}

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
