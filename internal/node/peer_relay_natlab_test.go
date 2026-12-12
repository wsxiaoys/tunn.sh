package node

import (
	"context"
	"crypto/ed25519"
	"io"
	"net"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/geneve"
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
		relays:         newRelayTable(relayBindLifetime, relaySteadyStateLifetime, relayMaxPairs),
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

func newNatlabGeneveCaller(ctx context.Context, ep *natlab.Endpoint) (*quic.Transport, *geneve.PacketConn, *geneve.Binder, *quic.Transport, func()) {
	closed := make(chan struct{})
	tr := &quic.Transport{Conn: ep}
	gpc := geneve.NewPacketConn(tr.WriteTo, ep.LocalAddr, closed)
	binder := geneve.NewBinder(tr.WriteTo, closed)
	relayTr := &quic.Transport{Conn: gpc}
	rctx, rcancel := context.WithCancel(ctx)
	go func() {
		buf := make([]byte, 65535)
		for {
			n, addr, err := tr.ReadNonQUICPacket(rctx, buf)
			if err != nil {
				return
			}
			raw := buf[:n]
			et, vni, ok := proto.ParseGeneveHeader(raw)
			if !ok {
				continue
			}
			switch et {
			case proto.GeneveProtoControl:
				binder.HandleControl(vni, addr, raw[proto.GeneveHeaderLen:])
			case proto.GeneveProtoQUIC:
				if ap, ok := geneve.UDPAddrPort(addr); ok {
					gpc.Deliver(vni, ap, raw[proto.GeneveHeaderLen:])
				}
			}
		}
	}()
	cleanup := func() {
		rcancel()
		close(closed)
		_ = relayTr.Close()
		_ = gpc.Close()
		_ = tr.Close()
	}
	return tr, gpc, binder, relayTr, cleanup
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
			_ = newNatlabDirectLink(t, ctx, rSrv, relayEP)
			bSrv := newInnerServer(hostKey(t), "")
			dlB := newNatlabDirectLink(t, ctx, bSrv, targetEP)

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

			const vni = uint32(0x102030)
			// Server arms R and signals B in parallel.
			armResp := armViaRelay(t, rSrv, proto.RelayControl{
				Role:                  "relay",
				VNI:                   vni,
				TokenA:                "tokA1",
				TokenB:                "tokB1",
				PeerACands:            aCands,
				PeerBCands:            bCands,
				BindLifetimeMs:        15000,
				SteadyStateLifetimeMs: 600000,
			})
			if !armResp.OK {
				t.Fatalf("armViaRelay: %+v", armResp)
			}
			dlB.tokens.add("punch1")
			go dlB.bindRelay(proto.RelayControl{
				Role:           "target",
				VNI:            vni,
				RelayCands:     rCands,
				Token:          "tokB1",
				PunchToken:     "punch1",
				BindLifetimeMs: 15000,
			})

			_, _, binder, relayTr, cleanup := newNatlabGeneveCaller(ctx, callerEP)
			defer cleanup()

			rAddr := net.UDPAddrFromAddrPort(relayEP.PublicAddr())
			t0 := time.Now()
			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			defer dcancel()

			if err := binder.Bind(dctx, rAddr, vni, "tokA1", false); err != nil {
				t.Fatalf("caller Bind failed after %s: %v", time.Since(t0), err)
			}
			tBind := time.Since(t0)

			// Caller handshakes tunn-direct/3 end-to-end pinning B's host key!
			bPub := bSrv.hostPriv.Public().(ed25519.PublicKey)
			gaddr := geneve.NewAddr(relayEP.PublicAddr(), vni)
			qconn, err := relayTr.Dial(dctx, gaddr, directClientTLS3(bPub, "punch1", proto.DirectFlagDiag, nil), relayQUICListenerConfig())
			if err != nil {
				t.Fatalf("caller end-to-end Dial B via R failed after %s: %v", time.Since(t0), err)
			}
			defer qconn.CloseWithError(0, "")
			tHandshake := time.Since(t0)

			st, err := qconn.OpenStreamSync(dctx)
			if err != nil {
				t.Fatalf("OpenStreamSync: %v", err)
			}
			dc := diag.NewConn(st)
			rtt, err := dc.Ping([]byte("tunn-ping"))
			if err != nil {
				t.Fatalf("diag.Ping failed after %s (bind=%s, hs=%s): %v", time.Since(t0), tBind, tHandshake, err)
			}
			t.Logf("baseline OK: bind=%s hs=%s ping_rtt=%s total=%s", tBind, tHandshake, rtt, time.Since(t0))
		})
	})

	t.Run("end_to_end_0rtt_resumption_and_roam_rebind", func(t *testing.T) {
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

			callerEP.SetImpairment(natlab.Impairment{Latency: 30 * time.Millisecond})
			relayEP.SetImpairment(natlab.Impairment{Latency: 30 * time.Millisecond})
			targetEP.SetImpairment(natlab.Impairment{Latency: 30 * time.Millisecond})

			rSrv := newInnerServer(hostKey(t), "")
			_ = newNatlabDirectLink(t, ctx, rSrv, relayEP)
			bSrv := newInnerServer(hostKey(t), "")
			dlB := newNatlabDirectLink(t, ctx, bSrv, targetEP)
			bPub := bSrv.hostPriv.Public().(ed25519.PublicKey)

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
			rAddr := net.UDPAddrFromAddrPort(relayEP.PublicAddr())

			_, _, binder, relayTr, cleanup := newNatlabGeneveCaller(ctx, callerEP)
			defer cleanup()
			cache := &constSessionCache{}

			// 1. Warm session on VNI 201 to receive B's 0-RTT session ticket.
			const vni1 = uint32(201)
			if resp := armViaRelay(t, rSrv, proto.RelayControl{
				Role: "relay", VNI: vni1, TokenA: "warmA", TokenB: "warmB",
				PeerACands: aCands, PeerBCands: bCands,
			}); !resp.OK {
				t.Fatalf("arm vni1: %+v", resp)
			}
			dlB.tokens.add("warmPunch")
			go dlB.bindRelay(proto.RelayControl{Role: "target", VNI: vni1, RelayCands: rCands, Token: "warmB", PunchToken: "warmPunch"})

			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			defer dcancel()
			if err := binder.Bind(dctx, rAddr, vni1, "warmA", false); err != nil {
				t.Fatalf("bind vni1: %v", err)
			}
			q1, err := relayTr.Dial(dctx, geneve.NewAddr(relayEP.PublicAddr(), vni1), directClientTLS3(bPub, "warmPunch", proto.DirectFlagDiag, cache), relayQUICListenerConfig())
			if err != nil {
				t.Fatalf("dial vni1: %v", err)
			}
			st1, err := q1.OpenStreamSync(dctx)
			if err != nil {
				t.Fatalf("open stream vni1: %v", err)
			}
			if _, err := diag.NewConn(st1).Ping([]byte("warm")); err != nil {
				t.Fatalf("ping vni1: %v", err)
			}
			// Wait for B's NewSessionTicket to arrive.
			for !cache.loaded() {
				time.Sleep(10 * time.Millisecond)
			}
			_ = q1.CloseWithError(0, "")

			// 2. Second session on VNI 202 resumes in 0-RTT directly with B.
			const vni2 = uint32(202)
			if resp := armViaRelay(t, rSrv, proto.RelayControl{
				Role: "relay", VNI: vni2, TokenA: "fastA", TokenB: "fastB",
				PeerACands: aCands, PeerBCands: bCands,
			}); !resp.OK {
				t.Fatalf("arm vni2: %+v", resp)
			}
			dlB.tokens.add("fastPunch")
			go dlB.bindRelay(proto.RelayControl{Role: "target", VNI: vni2, RelayCands: rCands, Token: "fastB", PunchToken: "fastPunch"})

			if err := binder.Bind(dctx, rAddr, vni2, "fastA", false); err != nil {
				t.Fatalf("bind vni2: %v", err)
			}
			q2, err := relayTr.DialEarly(dctx, geneve.NewAddr(relayEP.PublicAddr(), vni2), directClientTLS3(bPub, "fastPunch", proto.DirectFlagDiag, cache), relayQUICListenerConfig())
			if err != nil {
				t.Fatalf("dialEarly vni2: %v", err)
			}
			defer q2.CloseWithError(0, "")
			st2, err := q2.OpenStreamSync(dctx)
			if err != nil {
				t.Fatalf("open stream vni2: %v", err)
			}
			if _, err := diag.NewConn(st2).Ping([]byte("0rtt")); err != nil {
				t.Fatalf("ping vni2: %v", err)
			}
			<-q2.HandshakeComplete()
			if !q2.ConnectionState().TLS.DidResume || !q2.ConnectionState().Used0RTT {
				t.Fatalf("vni2 did not use 0-RTT: DidResume=%v Used0RTT=%v",
					q2.ConnectionState().TLS.DidResume, q2.ConnectionState().Used0RTT)
			}

			// 3. Simulate caller NAT port change / roam: new endpoint re-binds same VNI 202.
			roamEP := w.Add("caller-roam", natlab.Cone)
			defer roamEP.Close()
			roamEP.SetImpairment(natlab.Impairment{Latency: 30 * time.Millisecond})
			// Open R's cone pinhole toward roamEP's IP (as a public R or pinhole spray would).
			_, _ = relayEP.WriteTo([]byte{0}, net.UDPAddrFromAddrPort(roamEP.PublicAddr()))
			_, _, roamBinder, _, roamCleanup := newNatlabGeneveCaller(ctx, roamEP)
			defer roamCleanup()
			if err := roamBinder.Bind(dctx, rAddr, vni2, "fastA", true); err != nil {
				t.Fatalf("roam re-bind on vni2 failed: %v", err)
			}
		})
	})
}
