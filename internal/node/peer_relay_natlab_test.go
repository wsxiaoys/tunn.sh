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
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/natlab"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/stun"
)

func newNatlabDirectLink(t *testing.T, ctx context.Context, srv *innerServer, ep *natlab.Endpoint) *directLink {
	t.Helper()
	dl := &directLink{
		srv:            srv,
		log:            io.Discard,
		pc:             ep,
		port:           int(ep.PrivateAddr().Port()),
		stunCh:         make(chan stun.Datagram, 32),
		tokens:         newTokenTable(punchTokenTTL, punchTokenMax),
		relays:         newRelayTable(relaySlotTTL, relayMaxPairs),
		relayIdle:      relayIdleTimeout,
		punchSeen:      map[string]chan struct{}{},
		punchPrflx:     map[string]proto.Candidate{},
		prefaceTimeout: directPrefaceTimeout,
		stun:           StunConfig{Primary: "off"},
		closed:         make(chan struct{}),
		subscribeNetmon: func(context.Context) (<-chan netmon.Change, func()) {
			return make(chan netmon.Change), func() {}
		},
	}
	if err := dl.startQUIC(ep); err != nil {
		t.Fatalf("startQUIC: %v", err)
	}
	dl.stunPC = stun.NewChanConn(dl.quicTr.WriteTo, dl.quicTr.Conn.LocalAddr, dl.stunCh, dl.closed)
	srv.direct = dl
	go dl.serve(ctx)
	t.Cleanup(func() { _ = dl.Close() })
	return dl
}

func peerRelayClientTLS(hostPub ed25519.PublicKey, tok string, flags byte) *tls.Config {
	return &tls.Config{
		InsecureSkipVerify: true,
		NextProtos:         []string{proto.DirectALPN3},
		ServerName:         proto.EncodeDirectSNI(tok, flags),
		MinVersion:         tls.VersionTLS13,
		VerifyPeerCertificate: func(raw [][]byte, _ [][]*x509.Certificate) error {
			if len(raw) == 0 {
				return errors.New("no cert")
			}
			c, err := x509.ParseCertificate(raw[0])
			if err != nil {
				return err
			}
			pub, ok := c.PublicKey.(ed25519.PublicKey)
			if !ok || !pub.Equal(hostPub) {
				return errors.New("host key mismatch")
			}
			return nil
		},
	}
}

func TestPeerRelaySymmetricNatlab(t *testing.T) {
	t.Run("baseline_realistic_latency", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()

			w := natlab.New(42)
			primary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
			secondary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))

			callerEP := w.Add("caller", natlab.Symmetric)
			relayEP := w.Add("relay", natlab.Cone)
			targetEP := w.Add("target", natlab.Cone)
			defer callerEP.Close()
			defer relayEP.Close()
			defer targetEP.Close()

			// Realistic WAN latencies: caller <-> relay ~190ms RTT, relay <-> target ~250ms RTT.
			callerEP.SetImpairment(natlab.Impairment{Latency: 45 * time.Millisecond})
			relayEP.SetImpairment(natlab.Impairment{Latency: 50 * time.Millisecond})
			targetEP.SetImpairment(natlab.Impairment{Latency: 75 * time.Millisecond})

			rSrv := newInnerServer(hostKey(t), "")
			dlR := newNatlabDirectLink(t, ctx, rSrv, relayEP)
			bSrv := newInnerServer(hostKey(t), "")
			dlB := newNatlabDirectLink(t, ctx, bSrv, targetEP)
			_ = dlR

			// Caller dual-STUN.
			legs := []stun.Leg{
				{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
				{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
			}
			res, err := stun.DetectNATDual(ctx, callerEP, legs, nil, 0)
			if err != nil {
				t.Fatalf("DetectNATDual: %v", err)
			}
			aCands := []proto.Candidate{
				{Type: "srflx", Host: res.V4.Mapped.Addr().String(), Port: int(res.V4.Mapped.Port())},
				{Type: "srflx-alt", Host: res.V4.Mapped2.Addr().String(), Port: int(res.V4.Mapped2.Port())},
			}
			bCands := []proto.Candidate{
				{Type: "srflx", Host: targetEP.PublicAddr().Addr().String(), Port: int(targetEP.PublicAddr().Port())},
			}
			rCands := []proto.Candidate{
				{Type: "srflx", Host: relayEP.PublicAddr().Addr().String(), Port: int(relayEP.PublicAddr().Port())},
			}

			// Server arms R and signals B in parallel.
			go dlB.dialRelay(proto.RelayControl{
				Role:         "target",
				RelayHostKey: rSrv.hostKeyString(),
				RelayCands:   rCands,
				Token:        "tokB1",
			})
			armResp := armViaRelay(t, rSrv, proto.RelayControl{
				Role:       "relay",
				TokenA:     "tokA1",
				TokenB:     "tokB1",
				PeerACands: aCands,
				PeerBCands: bCands,
			})
			if !armResp.OK {
				t.Fatalf("armViaRelay: %+v", armResp)
			}

			callerTr := &quic.Transport{Conn: callerEP}
			t.Cleanup(func() { _ = callerTr.Close() })

			// Caller sprays R and dials R.
			rAddr := net.UDPAddrFromAddrPort(relayEP.PublicAddr())
			_, _ = callerTr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPing, "tokA1"), rAddr)

			t0 := time.Now()
			dctx, dcancel := context.WithTimeout(ctx, 4*time.Second)
			defer dcancel()
			qconn, err := callerTr.Dial(dctx, rAddr, peerRelayClientTLS(rSrv.hostPriv.Public().(ed25519.PublicKey), "tokA1", proto.DirectFlagDiag), quicConfig())
			if err != nil {
				t.Fatalf("caller Dial R failed after %s: %v", time.Since(t0), err)
			}
			defer qconn.CloseWithError(0, "")
			tHandshake := time.Since(t0)

			st, err := qconn.OpenStreamSync(dctx)
			if err != nil {
				t.Fatalf("OpenStreamSync: %v", err)
			}
			if err := proto.WriteRelayLegOpen(st); err != nil {
				t.Fatalf("WriteRelayLegOpen: %v", err)
			}
			flags, err := proto.ReadDirectAck(st)
			if err != nil {
				t.Fatalf("ReadDirectAck failed after %s (handshake=%s): %v", time.Since(t0), tHandshake, err)
			}
			tAck := time.Since(t0)

			dc := diag.NewConn(st)
			rtt, err := dc.Ping([]byte("tunn-ping"))
			if err != nil {
				t.Fatalf("diag.Ping failed after %s (handshake=%s, ack=%s): %v", time.Since(t0), tHandshake, tAck, err)
			}
			t.Logf("baseline OK: handshake=%s ack=%s flags=%d ping_rtt=%s total=%s", tHandshake, tAck, flags, rtt, time.Since(t0))
		})
	})

	t.Run("stale_0rtt_ticket_on_B_after_R_rotates_key", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()

			w := natlab.New(43)
			primary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
			secondary := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))

			callerEP := w.Add("caller", natlab.Symmetric)
			relayEP := w.Add("relay", natlab.Cone)
			targetEP := w.Add("target", natlab.Cone)
			defer callerEP.Close()
			defer relayEP.Close()
			defer targetEP.Close()

			callerEP.SetImpairment(natlab.Impairment{Latency: 45 * time.Millisecond})
			relayEP.SetImpairment(natlab.Impairment{Latency: 50 * time.Millisecond})
			targetEP.SetImpairment(natlab.Impairment{Latency: 75 * time.Millisecond})

			rSrv := newInnerServer(hostKey(t), "")
			dlR := newNatlabDirectLink(t, ctx, rSrv, relayEP)
			bSrv := newInnerServer(hostKey(t), "")
			dlB := newNatlabDirectLink(t, ctx, bSrv, targetEP)

			legs := []stun.Leg{
				{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
				{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
			}
			res, err := stun.DetectNATDual(ctx, callerEP, legs, nil, 0)
			if err != nil {
				t.Fatalf("DetectNATDual: %v", err)
			}
			aCands := []proto.Candidate{
				{Type: "srflx", Host: res.V4.Mapped.Addr().String(), Port: int(res.V4.Mapped.Port())},
				{Type: "srflx-alt", Host: res.V4.Mapped2.Addr().String(), Port: int(res.V4.Mapped2.Port())},
			}
			bCands := []proto.Candidate{
				{Type: "srflx", Host: targetEP.PublicAddr().Addr().String(), Port: int(targetEP.PublicAddr().Port())},
			}
			rCands := []proto.Candidate{
				{Type: "srflx", Host: relayEP.PublicAddr().Addr().String(), Port: int(relayEP.PublicAddr().Port())},
			}

			callerTr := &quic.Transport{Conn: callerEP}
			t.Cleanup(func() { _ = callerTr.Close() })
			rAddr := net.UDPAddrFromAddrPort(relayEP.PublicAddr())

			runOnce := func(tokA, tokB string) error {
				go dlB.dialRelay(proto.RelayControl{
					Role:         "target",
					RelayHostKey: rSrv.hostKeyString(),
					RelayCands:   rCands,
					Token:        tokB,
				})
				armResp := armViaRelay(t, rSrv, proto.RelayControl{
					Role:       "relay",
					TokenA:     tokA,
					TokenB:     tokB,
					PeerACands: aCands,
					PeerBCands: bCands,
				})
				if !armResp.OK {
					return errors.New("armViaRelay failed")
				}
				_, _ = callerTr.WriteTo(proto.EncodePunchProbe(proto.PunchKindPing, tokA), rAddr)
				dctx, dcancel := context.WithTimeout(ctx, 4*time.Second)
				defer dcancel()
				qconn, err := callerTr.Dial(dctx, rAddr, peerRelayClientTLS(rSrv.hostPriv.Public().(ed25519.PublicKey), tokA, proto.DirectFlagDiag), quicConfig())
				if err != nil {
					return err
				}
				defer qconn.CloseWithError(0, "")
				st, err := qconn.OpenStreamSync(dctx)
				if err != nil {
					return err
				}
				stop := context.AfterFunc(dctx, func() { _ = qconn.CloseWithError(0, "") })
				defer stop()
				if err := proto.WriteRelayLegOpen(st); err != nil {
					return err
				}
				if _, err := proto.ReadDirectAck(st); err != nil {
					return err
				}
				dc := diag.NewConn(st)
				_, err = dc.Ping([]byte("tunn-ping"))
				return err
			}

			// First pairing warms B's in-memory relayTicketCache for R.
			if err := runOnce("tokA-warm", "tokB-warm"); err != nil {
				t.Fatalf("first pairing failed: %v", err)
			}
			// Give B a moment to receive the NewSessionTicket from R.
			time.Sleep(300 * time.Millisecond)

			// R rotates its ticket key (simulating R daemon restart/upgrade).
			dlR.rotateTicketKey()

			// Second pairing: B attempts 0-RTT with stale ticket and must recover via 1-RTT.
			if err := runOnce("tokA-2", "tokB-2"); err != nil {
				t.Fatalf("second pairing after R ticket key rotation failed: %v", err)
			}
			// Third pairing: B's refreshed ticket resumes cleanly on subsequent pairings.
			time.Sleep(300 * time.Millisecond)
			if err := runOnce("tokA-3", "tokB-3"); err != nil {
				t.Fatalf("third pairing after ticket refresh failed: %v", err)
			}
		})
	})
}
