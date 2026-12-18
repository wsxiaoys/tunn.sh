package listener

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

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/link/internal/natlab"
	"tunn.sh/internal/x/stun"
)

func echoPing(st io.ReadWriter, payload []byte) error {
	if _, err := st.Write(payload); err != nil {
		return err
	}
	got := make([]byte, len(payload))
	_, err := io.ReadFull(st, got)
	return err
}

func newNatlabDirectLink(t *testing.T, ctx context.Context, priv ed25519.PrivateKey, ep *natlab.Endpoint) *Listener {
	t.Helper()
	dl := &Listener{
		hostPriv:       priv,
		hostKeyLine:    formatSSHAuthorizedEd25519(priv),
		log:            io.Discard,
		pc:             ep,
		port:           int(ep.PrivateAddr().Port()),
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
	if err := dl.startQUIC(ep); err != nil {
		t.Fatalf("startQUIC: %v", err)
	}
	dl.stun.pc = stun.NewChanConn(dl.quicTr.WriteTo, dl.quicTr.Conn.LocalAddr, dl.stun.ch, dl.closed)
	go dl.Start(ctx)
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
			et, vni, ok := link.ParseGeneveHeader(raw)
			if !ok {
				continue
			}
			switch et {
			case link.GeneveProtoControl:
				binder.HandleControl(vni, addr, raw[link.GeneveHeaderLen:])
			case link.GeneveProtoQUIC:
				if ap, ok := geneve.UDPAddrPort(addr); ok {
					gpc.Deliver(vni, ap, raw[link.GeneveHeaderLen:])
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

			dlR := newNatlabDirectLink(t, ctx, hostKey(t), relayEP)
			bPriv := hostKey(t)
			dlB := newNatlabDirectLink(t, ctx, bPriv, targetEP)

			// Caller dual-STUN.
			legs := []stun.Leg{
				{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
				{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
			}
			res, err := stun.DetectNATDual(ctx, callerEP, legs, nil, 0)
			if err != nil {
				t.Fatalf("DetectNATDual: %v", err)
			}
			aCands := []link.Candidate{
				{Type: "srflx", Host: res.V4.Mapped.Addr().String(), Port: int(res.V4.Mapped.Port())},
				{Type: "srflx-alt", Host: res.V4.Mapped2.Addr().String(), Port: int(res.V4.Mapped2.Port())},
			}
			bCands := []link.Candidate{
				{Type: "srflx", Host: targetEP.PublicAddr().Addr().String(), Port: int(targetEP.PublicAddr().Port())},
			}
			rCands := []link.Candidate{
				{Type: "srflx", Host: relayEP.PublicAddr().Addr().String(), Port: int(relayEP.PublicAddr().Port())},
			}

			const vni = uint32(0x102030)
			// Server arms R and signals B in parallel.
			armResp, _, _ := dlR.HandleRelay(ctx, link.RelayControl{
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
				t.Fatalf("HandleRelay: %+v", armResp)
			}
			dlB.tokens.add("punch1")
			go dlB.bindRelay(link.RelayControl{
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
			bPub := bPriv.Public().(ed25519.PublicKey)
			gaddr := geneve.NewAddr(relayEP.PublicAddr(), vni)
			qconn, err := relayTr.Dial(dctx, gaddr, directClientTLS3(bPub, "punch1", link.DirectFlagDiag, nil), relayQUICListenerConfig())
			if err != nil {
				t.Fatalf("caller end-to-end Dial B via R failed after %s: %v", time.Since(t0), err)
			}
			defer qconn.CloseWithError(0, "")
			tHandshake := time.Since(t0)

			st, err := qconn.OpenStreamSync(dctx)
			if err != nil {
				t.Fatalf("OpenStreamSync: %v", err)
			}
			tPing := time.Now()
			if err := echoPing(st, []byte("tunn-ping")); err != nil {
				t.Fatalf("echoPing failed after %s (bind=%s, hs=%s): %v", time.Since(t0), tBind, tHandshake, err)
			}
			t.Logf("baseline OK: bind=%s hs=%s ping_rtt=%s total=%s", tBind, tHandshake, time.Since(tPing), time.Since(t0))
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

			dlR := newNatlabDirectLink(t, ctx, hostKey(t), relayEP)
			bPriv := hostKey(t)
			dlB := newNatlabDirectLink(t, ctx, bPriv, targetEP)
			bPub := bPriv.Public().(ed25519.PublicKey)

			legs := []stun.Leg{
				{Server: primary.String(), Addr: net.UDPAddrFromAddrPort(primary)},
				{Server: secondary.String(), Addr: net.UDPAddrFromAddrPort(secondary)},
			}
			res, err := stun.DetectNATDual(ctx, callerEP, legs, nil, 0)
			if err != nil {
				t.Fatalf("DetectNATDual: %v", err)
			}
			aCands := []link.Candidate{
				{Type: "srflx", Host: res.V4.Mapped.Addr().String(), Port: int(res.V4.Mapped.Port())},
				{Type: "srflx-alt", Host: res.V4.Mapped2.Addr().String(), Port: int(res.V4.Mapped2.Port())},
			}
			bCands := []link.Candidate{
				{Type: "srflx", Host: targetEP.PublicAddr().Addr().String(), Port: int(targetEP.PublicAddr().Port())},
			}
			rCands := []link.Candidate{
				{Type: "srflx", Host: relayEP.PublicAddr().Addr().String(), Port: int(relayEP.PublicAddr().Port())},
			}
			rAddr := net.UDPAddrFromAddrPort(relayEP.PublicAddr())

			_, _, binder, relayTr, cleanup := newNatlabGeneveCaller(ctx, callerEP)
			defer cleanup()
			cache := &constSessionCache{}

			// 1. Warm session on VNI 201 to receive B's 0-RTT session ticket.
			const vni1 = uint32(201)
			if resp, _, _ := dlR.HandleRelay(ctx, link.RelayControl{
				Role: "relay", VNI: vni1, TokenA: "warmA", TokenB: "warmB",
				PeerACands: aCands, PeerBCands: bCands,
			}); !resp.OK {
				t.Fatalf("arm vni1: %+v", resp)
			}
			dlB.tokens.add("warmPunch")
			go dlB.bindRelay(link.RelayControl{Role: "target", VNI: vni1, RelayCands: rCands, Token: "warmB", PunchToken: "warmPunch"})

			dctx, dcancel := context.WithTimeout(ctx, 5*time.Second)
			defer dcancel()
			if err := binder.Bind(dctx, rAddr, vni1, "warmA", false); err != nil {
				t.Fatalf("bind vni1: %v", err)
			}
			q1, err := relayTr.Dial(dctx, geneve.NewAddr(relayEP.PublicAddr(), vni1), directClientTLS3(bPub, "warmPunch", link.DirectFlagDiag, cache), relayQUICListenerConfig())
			if err != nil {
				t.Fatalf("dial vni1: %v", err)
			}
			st1, err := q1.OpenStreamSync(dctx)
			if err != nil {
				t.Fatalf("open stream vni1: %v", err)
			}
			if err := echoPing(st1, []byte("warm")); err != nil {
				t.Fatalf("ping vni1: %v", err)
			}
			// Wait for B's NewSessionTicket to arrive.
			for !cache.loaded() {
				time.Sleep(10 * time.Millisecond)
			}
			_ = q1.CloseWithError(0, "")

			// 2. Second session on VNI 202 resumes in 0-RTT directly with B.
			const vni2 = uint32(202)
			if resp, _, _ := dlR.HandleRelay(ctx, link.RelayControl{
				Role: "relay", VNI: vni2, TokenA: "fastA", TokenB: "fastB",
				PeerACands: aCands, PeerBCands: bCands,
			}); !resp.OK {
				t.Fatalf("arm vni2: %+v", resp)
			}
			dlB.tokens.add("fastPunch")
			go dlB.bindRelay(link.RelayControl{Role: "target", VNI: vni2, RelayCands: rCands, Token: "fastB", PunchToken: "fastPunch"})

			if err := binder.Bind(dctx, rAddr, vni2, "fastA", false); err != nil {
				t.Fatalf("bind vni2: %v", err)
			}
			q2, err := relayTr.DialEarly(dctx, geneve.NewAddr(relayEP.PublicAddr(), vni2), directClientTLS3(bPub, "fastPunch", link.DirectFlagDiag, cache), relayQUICListenerConfig())
			if err != nil {
				t.Fatalf("dialEarly vni2: %v", err)
			}
			defer q2.CloseWithError(0, "")
			st2, err := q2.OpenStreamSync(dctx)
			if err != nil {
				t.Fatalf("open stream vni2: %v", err)
			}
			if err := echoPing(st2, []byte("0rtt")); err != nil {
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
