package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/geneve"
)

// startFakeGeneveRelay spins up a loopback UDP socket that answers Geneve
// 3-way Bind handshakes. When targetKey is non-nil it also runs a virtual
// Geneve QUIC listener (modeling target B) and hands accepted streams to
// handle; when targetKey is nil it drops GeneveProtoQUIC packets (modeling a
// target B that never bound to R).
func startFakeGeneveRelay(t *testing.T, targetKey ed25519.PrivateKey, rejectTLS bool, handle func(*quic.Stream, *quic.Conn)) int {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var (
		gpc     *geneve.PacketConn
		relayTr *quic.Transport
		ln      *quic.EarlyListener
	)
	if targetKey != nil {
		cert, err := selfSignedCert(targetKey)
		if err != nil {
			_ = pc.Close()
			t.Fatal(err)
		}
		gpc = geneve.NewPacketConn(pc.WriteTo, pc.LocalAddr, stop)
		relayTr = &quic.Transport{Conn: gpc}
		tlsConf := &tls.Config{
			Certificates: []tls.Certificate{cert},
			NextProtos:   []string{proto.DirectALPN3},
			MinVersion:   tls.VersionTLS13,
		}
		if rejectTLS {
			tlsConf.GetConfigForClient = func(*tls.ClientHelloInfo) (*tls.Config, error) {
				return nil, errors.New("rejected")
			}
		}
		ln, err = relayTr.ListenEarly(tlsConf, &quic.Config{Allow0RTT: true, DisablePathMTUDiscovery: true, InitialPacketSize: 1200})
		if err != nil {
			_ = relayTr.Close()
			_ = gpc.Close()
			_ = pc.Close()
			t.Fatal(err)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		cancel()
		close(stop)
		if ln != nil {
			_ = ln.Close()
		}
		if relayTr != nil {
			_ = relayTr.Close()
		}
		if gpc != nil {
			_ = gpc.Close()
		}
		_ = pc.Close()
	})

	go func() {
		buf := make([]byte, 65535)
		var nonce [proto.GeneveNonceLen]byte
		for i := range nonce {
			nonce[i] = byte(i + 1)
		}
		for {
			n, addr, err := pc.ReadFrom(buf)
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
				payload := raw[proto.GeneveHeaderLen:]
				if len(payload) == 0 {
					continue
				}
				switch payload[0] {
				case proto.GeneveBindReq:
					if _, ok := proto.DecodeGeneveBindReq(payload); ok {
						_, _ = pc.WriteTo(proto.EncodeGeneveBindChallenge(vni, nonce), addr)
					}
				case proto.GeneveBindAnswer:
					if got, ok := proto.DecodeGeneveBindAnswer(payload); ok && got == nonce {
						_, _ = pc.WriteTo(proto.EncodeGeneveBindAck(vni), addr)
					}
				}
			case proto.GeneveProtoQUIC:
				if gpc != nil {
					if ap, ok := geneve.UDPAddrPort(addr); ok {
						gpc.Deliver(vni, ap, raw[proto.GeneveHeaderLen:])
					}
				}
			}
		}
	}()

	if ln != nil {
		go func() {
			for {
				conn, err := ln.Accept(ctx)
				if err != nil {
					return
				}
				go func(c *quic.Conn) {
					defer c.CloseWithError(0, "")
					st, err := c.AcceptStream(ctx)
					if err != nil {
						return
					}
					if handle != nil {
						handle(st, c)
					}
				}(conn)
			}
		}()
	}

	return pc.LocalAddr().(*net.UDPAddr).Port
}

// prTransport is a scripted RelayTransport for the peer-relay race tests: it
// answers the signaling with a fixed RelayResp (optionally after a delay),
// counts the calls, and never wins through punch or the relay itself.
type prTransport struct {
	resp  proto.RelayResp
	delay time.Duration
	calls atomic.Int32
}

func (t *prTransport) StartPunch(context.Context) (RelayPunch, error) { return prPunch{}, nil }

func (t *prTransport) DialRelay(ctx context.Context) (duplex, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (t *prTransport) Relay(ctx context.Context, _ proto.RelayReq) (proto.RelayResp, error) {
	t.calls.Add(1)
	if t.delay > 0 {
		select {
		case <-time.After(t.delay):
		case <-ctx.Done():
			return proto.RelayResp{}, ctx.Err()
		}
	}
	return t.resp, nil
}

type prPunch struct{}

func (prPunch) Exchange(proto.PunchReq) (proto.PunchResp, error) {
	return proto.PunchResp{OK: false, Error: "no direct link"}, nil
}
func (prPunch) Close() error { return nil }

// newPeerRelayRunner builds a runner with a bound UDP socket handed to a
// quic.Transport, so the peer-relay stage has a real direct path.
func newPeerRelayRunner(t *testing.T, cfg Config, tr RelayTransport) *runner {
	t.Helper()
	pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	r := &runner{
		cfg:         cfg,
		transport:   tr,
		port:        "22",
		upgradeKick: make(chan struct{}, 1),
		degradeWake: make(chan struct{}, 1),
	}
	// Hermetic session-ticket cache: a peer-relay probe may attach one (0-RTT),
	// and without an override it would resolve to the user's real
	// $TUNN_CACHE/ticket.json, letting one test's ticket affect another (and
	// touching the operator's cache).
	if r.cfg.TicketCachePath == "" {
		r.cfg.TicketCachePath = filepath.Join(t.TempDir(), "ticket.json")
	}
	b := wireUDP(context.Background(), pc, nil)
	r.installLocked(b)
	go r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
	t.Cleanup(func() {
		r.shutdownUDP()
	})
	return r
}

// TestRaceFallsToRelayWithoutPeerRelays: a room that offers no in-room relay
// (the signaling answers !OK) must not spend the peer-relay window — the
// central relay starts at once (the 1-RTT fast-fail).
func TestRaceFallsToRelayWithoutPeerRelays(t *testing.T) {
	t.Parallel()
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay available"}}
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond}, tr)
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	start := time.Now()
	go func() { _, _ = r.race(context.Background(), peer{}) }()
	select {
	case <-relayCh:
		if d := time.Since(start); d > 300*time.Millisecond {
			t.Errorf("relay started after %s; a no-offer room should skip the peer-relay window", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was never started")
	}
	if tr.calls.Load() != 1 {
		t.Errorf("peer-relay signaling calls = %d, want 1", tr.calls.Load())
	}
}

// TestRaceSkipsPeerRelayWhenDisabled: TUNN_PEER_RELAY skips the stage
// entirely — the signaling never runs.
func TestRaceSkipsPeerRelayWhenDisabled(t *testing.T) {
	t.Setenv("TUNN_PEER_RELAY", "0")
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{{Name: "r", Token: "t"}}}}
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond}, tr)
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	start := time.Now()
	go func() { _, _ = r.race(context.Background(), peer{}) }()
	select {
	case <-relayCh:
		if d := time.Since(start); d > 200*time.Millisecond {
			t.Errorf("relay started after %s; the disabled stage should not wait", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was never started")
	}
	if tr.calls.Load() != 0 {
		t.Errorf("peer-relay signaling ran with TUNN_PEER_RELAY set (%d calls)", tr.calls.Load())
	}
}

// TestRaceHoldsWindowWhenRelayOffered: when the signaling names a relay whose
// leg never answers (an unreachable candidate), the central relay waits out the
// peer-relay window first.
func TestRaceHoldsWindowWhenRelayOffered(t *testing.T) {
	t.Parallel()
	off := proto.RelayOffer{
		Name:          "r1",
		VNI:           101,
		Token:         "tok",
		TargetHostKey: authKeyLine(t, testHostKey(t)),
		PunchToken:    "punch-tok",
		Candidates:    []proto.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
	}
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{off}}}
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 400 * time.Millisecond}, tr)
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	start := time.Now()
	go func() { _, _ = r.race(context.Background(), peer{}) }()
	select {
	case <-relayCh:
		if d := time.Since(start); d < 350*time.Millisecond {
			t.Errorf("relay started after %s; the peer-relay window (~400ms) should elapse first", d)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was never started")
	}
}

// TestRaceDelaysSignalingAnswerStillFalls: when the signaling is slower than the
// window, the stage gives up and the central relay starts.
func TestRaceDelaysSignalingAnswerStillFalls(t *testing.T) {
	t.Parallel()
	tr := &prTransport{delay: time.Second, resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{{Name: "r", Token: "t"}}}}
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 10 * time.Millisecond, PeerRelayWindow: 200 * time.Millisecond}, tr)
	relayCh := make(chan struct{}, 1)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

	go func() { _, _ = r.race(context.Background(), peer{}) }()
	select {
	case <-relayCh:
	case <-time.After(2 * time.Second):
		t.Fatal("the relay was never started")
	}
}

// TestRunPeerRelayWins: an in-room relay that answers the caller's leg wins the
// race over the central relay, and the bytes flow through it (echo end to end).
func TestRunPeerRelayWins(t *testing.T) {
	t.Parallel()
	relay := startTestNode(t, testHostKey(t), "tokA", echoBackend)
	off := proto.RelayOffer{
		Name:          "r1",
		VNI:           102,
		Token:         "bindA",
		TargetHostKey: relay.hostKeyLine,
		PunchToken:    "tokA",
		Candidates:    []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: relay.port}},
	}
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{off}}}

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		CacheDir: t.TempDir(), StunPrimary: "off", Stdin: strings.NewReader("hi\n"), Stdout: &out, Log: io.Discard,
		HeadStart: 20 * time.Millisecond, PeerRelayWindow: 3 * time.Second,
		RelayTransport: tr,
		learnPeer:      func(context.Context) (peer, error) { return peer{}, nil },
		startRelayFn:   func(context.Context, chan<- *winner) {},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "hi\n" {
		t.Fatalf("peer-relay echo = %q, want %q", out.String(), "hi\n")
	}
}

// TestRunPeerRelayTop2Racing: the top relays are dialed in parallel and the
// first reachable one wins even when an earlier offer is dead.
func TestRunPeerRelayTop2Racing(t *testing.T) {
	t.Parallel()
	relay := startTestNode(t, testHostKey(t), "tokB", echoBackend)
	dead := proto.RelayOffer{
		Name:          "dead",
		VNI:           103,
		Token:         "tokDead",
		TargetHostKey: authKeyLine(t, testHostKey(t)),
		PunchToken:    "punchDead",
		Candidates:    []proto.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
	}
	live := proto.RelayOffer{
		Name:          "live",
		VNI:           104,
		Token:         "bindB",
		TargetHostKey: relay.hostKeyLine,
		PunchToken:    "tokB",
		Candidates:    []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: relay.port}},
	}
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{dead, live}}}

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		CacheDir: t.TempDir(), StunPrimary: "off", Stdin: strings.NewReader("two\n"), Stdout: &out, Log: io.Discard,
		HeadStart: 20 * time.Millisecond, PeerRelayWindow: 3 * time.Second,
		RelayTransport: tr,
		learnPeer:      func(context.Context) (peer, error) { return peer{}, nil },
		startRelayFn:   func(context.Context, chan<- *winner) {},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "two\n" {
		t.Fatalf("top-2 peer-relay echo = %q, want %q", out.String(), "two\n")
	}
}

// TestRaceSignalsPeerRelayImmediately: the peer-relay signaling fires at once —
// before the LAN head start and the WAN window — so its round trip overlaps the
// direct stages instead of adding to the path's critical time (PRD #351 P3). A
// peer with no LAN candidate and no srflx (the symmetric-NAT case) skips both
// waits, but the signaling must already be in flight either way.
func TestRaceSignalsPeerRelayImmediately(t *testing.T) {
	t.Parallel()
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay available"}}
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 2 * time.Second, WanWindow: 2 * time.Second}, tr)
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) {}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := time.Now()
	go func() { _, _ = r.race(ctx, peer{}) }()

	eventually(t, time.Second, "peer-relay signaling to fire", func() bool {
		return tr.calls.Load() > 0
	})
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Errorf("peer-relay signaling fired after %s; want it immediate, before the 2s head start/window", d)
	}
}

// TestPeerRelayTargetTimeoutFastFail pins the per-candidate dial policy: a host
// candidate gets the short LAN timeout, and a blind srflx dial is skipped when
// it cannot plausibly land (the caller has no srflx, is not on R's subnet, and R
// advertises no public IP) — so an unreachable cone-NAT relay fails fast rather
// than stalling ~4.4s.
func TestPeerRelayTargetTimeoutFastFail(t *testing.T) {
	t.Parallel()
	far := proto.Candidate{Type: "srflx", Host: "198.51.100.7", Port: 9}
	coneR := []proto.Candidate{far} // R advertises no host candidate
	callerSrflx := &proto.Candidate{Type: "srflx", Host: "203.0.113.1", Port: 1}
	pubR := []proto.Candidate{far, {Type: "host", Host: "198.51.100.7", Port: 9}}

	if d, ok := peerRelayTargetTimeout(nil, coneR, proto.Candidate{Type: "host", Host: "10.0.0.9", Port: 22}); !ok || d != lanDialTimeout {
		t.Fatalf("host target timeout = %v ok=%v; want %v, true", d, ok, lanDialTimeout)
	}
	if _, ok := peerRelayTargetTimeout(nil, coneR, far); ok {
		t.Fatal("a blind srflx dial to a non-public cone-NAT R was attempted; want it skipped")
	}
	if d, ok := peerRelayTargetTimeout(callerSrflx, coneR, far); !ok || d != candidateDialTimeout {
		t.Fatalf("srflx target with a caller srflx = %v ok=%v; want %v, true", d, ok, candidateDialTimeout)
	}
	if d, ok := peerRelayTargetTimeout(nil, pubR, far); !ok || d != candidateDialTimeout {
		t.Fatalf("srflx target to a R with a public IP = %v ok=%v; want %v, true", d, ok, candidateDialTimeout)
	}
	if !relayHasPublicIP(pubR) {
		t.Fatal("relayHasPublicIP(pubR) = false; want true (a host IP equals the srflx IP)")
	}
	if relayHasPublicIP(coneR) {
		t.Fatal("relayHasPublicIP(coneR) = true; want false (no host candidate)")
	}
}

// TestPeerRelayWarmTicketFailsOverWhenR1TargetUnbound verifies that even when
// caller A has a pre-warmed 0-RTT session ticket for target B, an offer R1
// where A ↔ R1 Geneve Bind succeeds but R1 → B is unbound/dead cannot
// false-win runRace via DialEarly: A fails over cleanly to R2 and completes
// the end-to-end session.
func TestPeerRelayWarmTicketFailsOverWhenR1TargetUnbound(t *testing.T) {
	t.Parallel()
	bKey := testHostKey(t)
	bPub := bKey.Public().(ed25519.PublicKey)

	// R2 forwards transparently to target B (echoBackend).
	r2 := startTestNode(t, bKey, "tokB", echoBackend)
	// R1 answers Geneve 3-way Bind (A ↔ R1 succeeds) but drops QUIC packets
	// (modeling R1 → B unbound/dead).
	r1Port := startFakeGeneveRelay(t, nil, false, nil)

	// Pre-warm A's session-ticket cache for target B via a real 1-RTT dial.
	cacheDir := t.TempDir()
	ticketPath := filepath.Join(cacheDir, "ticket.json")
	warmRunner := newPeerRelayRunner(t, Config{Target: "gpu.tunn", TicketCachePath: ticketPath}, nil)
	cache := warmRunner.ticketCacheFor(bPub)
	warmTLS := pinTLSDirectCached(bPub, "tokB", 0, cache)
	wctx, wcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer wcancel()
	wc, err := warmRunner.dialQUIC(wctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: r2.port}, warmTLS, quicConfig(), false)
	if err != nil {
		t.Fatalf("warm dial B: %v", err)
	}
	eventually(t, 2*time.Second, "B session ticket to populate cache", cache.hasTicket)
	_ = wc.CloseWithError(0, "")

	off1 := proto.RelayOffer{
		Name:          "r1-unbound-b",
		VNI:           801,
		Token:         "bind-r1",
		TargetHostKey: r2.hostKeyLine,
		PunchToken:    "tokB",
		Candidates:    []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: r1Port}},
	}
	off2 := proto.RelayOffer{
		Name:          "r2-live",
		VNI:           802,
		Token:         "bind-r2",
		TargetHostKey: r2.hostKeyLine,
		PunchToken:    "tokB",
		Candidates:    []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: r2.port}},
	}
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{off1, off2}}}

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = Run(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		CacheDir: cacheDir, TicketCachePath: ticketPath, StunPrimary: "off",
		Stdin: strings.NewReader("failover-ok\n"), Stdout: &out, Log: io.Discard,
		HeadStart: 20 * time.Millisecond, PeerRelayWindow: 3 * time.Second,
		RelayTransport: tr,
		learnPeer:      func(context.Context) (peer, error) { return peer{}, nil },
		startRelayFn:   func(context.Context, chan<- *winner) {},
	})
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if out.String() != "failover-ok\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "failover-ok\n")
	}
}

// TestResolvePeerRelayGrantsFullWindowAfterSignaling verifies that
// resolvePeerRelay computes the hold deadline after signaling returns with
// offers, so holdPeerRelay grants dialPeerRelays the full peerRelayWindow
// rather than peerRelayWindow minus the signaling RTT.
func TestResolvePeerRelayGrantsFullWindowAfterSignaling(t *testing.T) {
	t.Parallel()
	const (
		window      = 200 * time.Millisecond
		signalDelay = 100 * time.Millisecond
	)
	r := &runner{cfg: Config{Target: "x", PeerRelayWindow: window, Log: io.Discard}}
	prCh := make(chan peerRelayResp, 1)
	go func() {
		time.Sleep(signalDelay)
		prCh <- peerRelayResp{
			resp: proto.RelayResp{
				OK:     true,
				Relays: []proto.RelayOffer{{Name: "r1", VNI: 1, Token: "t"}},
			},
		}
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	offers, deadline, ok := r.resolvePeerRelay(ctx, prCh)
	if !ok || len(offers) != 1 {
		t.Fatalf("resolvePeerRelay = (%d offers, ok=%v), want (1, true)", len(offers), ok)
	}
	holdStart := time.Now()
	r.holdPeerRelay(ctx, deadline)
	held := time.Since(holdStart)
	// Without the fix, held would be ~window - signalDelay (~100ms).
	if held < 170*time.Millisecond {
		t.Fatalf("holdPeerRelay waited %s after signaling, want full peerRelayWindow (~%s)", held, window)
	}
}
