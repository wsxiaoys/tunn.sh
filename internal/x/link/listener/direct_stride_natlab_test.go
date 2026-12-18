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
	"tunn.sh/internal/x/link/internal/natlab"
	"tunn.sh/internal/x/stun"
)

// TestServePunchSymmetricCallerStrideNatlab drives the real node servePunch →
// usableCandidates → startSpray path on a Port-Restricted Cone natlab endpoint
// against a Symmetric caller endpoint. The caller learns (p1, p2) via dual
// STUN and sends ("srflx", "srflx-alt") in PunchReq.Candidates; the node's
// predicted-window spray opens its cone pinhole for the caller's actual p3
// mapping toward the node so a real tunn-direct/3 QUIC handshake succeeds.
func TestServePunchSymmetricCallerStrideNatlab(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		w := natlab.New(7)
		primary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
		secondary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))

		callerEP := w.Add("caller", natlab.Symmetric)
		nodeEP := w.Add("node", natlab.Cone)
		defer callerEP.Close()
		defer nodeEP.Close()

		// Bind a real Listener directly onto the cone natlab endpoint so
		// HandlePunch runs the real usableCandidates + startSpray path.
		priv := hostKey(t)
		dl := &Listener{
			hostPriv:       priv,
			hostKeyLine:    formatSSHAuthorizedEd25519(priv),
			log:            io.Discard,
			pc:             nodeEP,
			port:           int(nodeEP.PrivateAddr().Port()),
			tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
			relays:         newRelayTable(relayBindLifetime, relaySteadyStateLifetime, relayMaxPairs),
			prefaceTimeout: directPrefaceTimeout,
			onStream:       echoStream,
			onDiagStream:   echoStream,
			closed:         make(chan struct{}),
		}
		dl.stun.init(StunConfig{Primary: "off"})
		dl.stun.subscribeNetmon = func(context.Context) (<-chan link.NetChange, func()) {
			return make(chan link.NetChange), func() {}
		}
		if err := dl.startQUIC(nodeEP); err != nil {
			t.Fatalf("startQUIC: %v", err)
		}
		dl.stun.pc = stun.NewChanConn(dl.quicTr.WriteTo, dl.quicTr.Conn.LocalAddr, dl.stun.ch, dl.closed)
		go dl.Start(ctx)
		t.Cleanup(func() { _ = dl.Close() })

		// Caller runs real dual-STUN on its symmetric endpoint to obtain (p1, p2).
		legs := []stun.Leg{
			{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
			{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
		}
		res, err := stun.DetectNATDual(ctx, callerEP, legs, nil, 0)
		if err != nil {
			t.Fatalf("DetectNATDual: %v", err)
		}
		if res.V4.Class != stun.NATSymmetric || !res.V4.Mapped.IsValid() || !res.V4.Mapped2.IsValid() {
			t.Fatalf("unexpected STUN result: %+v", res.V4)
		}

		const tok = "sym-stride-token"
		resp := dl.HandlePunch(ctx, link.PunchReq{
			Token: tok,
			Candidates: []link.Candidate{
				{Type: "srflx", Host: res.V4.Mapped.Addr().String(), Port: int(res.V4.Mapped.Port())},
				{Type: "srflx-alt", Host: res.V4.Mapped2.Addr().String(), Port: int(res.V4.Mapped2.Port())},
			},
		})
		if !resp.OK {
			t.Fatalf("servePunch refused: %+v", resp)
		}

		// Give the node's initial spray burst a moment to open its cone pinhole
		// for the predicted port window, then dial the node's public cone address
		// from callerEP (which allocates p3 on the symmetric NAT).
		time.Sleep(50 * time.Millisecond)

		callerTr := &quic.Transport{Conn: callerEP}
		t.Cleanup(func() { _ = callerTr.Close() })

		dialCtx, dialCancel := context.WithTimeout(ctx, 2*time.Second)
		defer dialCancel()
		qconn, err := callerTr.Dial(dialCtx, net.UDPAddrFromAddrPort(nodeEP.PublicAddr()), &tls.Config{
			InsecureSkipVerify: true,
			NextProtos:         []string{link.DirectALPN3},
			ServerName:         link.EncodeDirectSNI(tok, 0),
			MinVersion:         tls.VersionTLS13,
			VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
				c, err := x509.ParseCertificate(raw[0])
				if err != nil {
					return err
				}
				pub, ok := c.PublicKey.(ed25519.PublicKey)
				if !ok || !pub.Equal(priv.Public()) {
					return errors.New("node cert key mismatch")
				}
				return nil
			},
		}, &quic.Config{})
		if err != nil {
			t.Fatalf("QUIC dial from symmetric caller to cone node failed (cone pinhole not opened for predicted port): %v", err)
		}
		_ = qconn.CloseWithError(0, "done")
	})
}
