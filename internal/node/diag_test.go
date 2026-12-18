package node

import (
	"context"
	"crypto/ed25519"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/listener"
)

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
	if resp := armViaRelay(t, r, link.RelayControl{Role: "relay", VNI: vni, TokenA: "diagA", TokenB: "diagB"}); !resp.OK {
		t.Fatalf("arm relay slot: %+v", resp)
	}
	if resp := armViaRelay(t, b, link.RelayControl{
		Role:       "target",
		VNI:        vni,
		RelayCands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dlR.Port()}},
		Token:      "diagB",
		PunchToken: "diagPunch",
	}); !resp.OK {
		t.Fatalf("arm target: %+v", resp)
	}

	cl := newNodeGeneveTestClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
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
