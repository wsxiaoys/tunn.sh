package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/testing/natlab"
)

// warmTicketCacheAt populates store with a real TLS session ticket from a
// warmSim reachable at cand over ep (a natlab endpoint).
func warmTicketCacheAt(t *testing.T, ep *natlab.Endpoint, cand link.Candidate, pub ed25519.PublicKey, store link.CacheStore) {
	t.Helper()
	r := &runner{
		cfg: Config{
			Log:   io.Discard,
			Cache: store,
		},
		udpTransport: udpTransport{
			bundle: newTransportBundle(&quic.Transport{Conn: ep}, nil),
		},
	}
	defer r.shutdownUDP()

	cache := r.ticketCacheFor(pub)
	if cache == nil {
		t.Fatal("no ticket cache for warm runner")
	}
	w, _, err := echoTrip(t, r, cand, "tok-warm-wan", pinTLSDirectCached(pub, "tok-warm-wan", 0, cache))
	if err != nil {
		t.Fatalf("warm WAN dial: %v", err)
	}
	waitTicket(t, cache)
	_ = w.rw.Close()
}

// TestDialWarmWANHit verifies that a cached public-unicast WAN candidate +
// warmed TLS session ticket wins in parallel with StartPunch without waiting
// for the relay PunchResp or consuming a punch token, and reports route kind
// "direct-wan".
func TestDialWarmWANHit(t *testing.T) {
	t.Parallel()
	w := natlab.New(301)
	callerEP := w.Add("caller-cone", natlab.Cone)
	nodeEP := w.Add("node-pub", natlab.Public)
	warmEP := w.Add("warm-pub", natlab.Public)
	defer callerEP.Close()
	defer nodeEP.Close()
	defer warmEP.Close()
	callerEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	nodeEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 61
	sim := startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)

	nodeCand := candOf("host", nodeEP.PublicAddr())
	cache := newMemCacheStore()
	warmTicketCacheAt(t, warmEP, nodeCand, pub, cache)
	sim.tokenConns.Store(0)

	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{nodeCand},
		HostKey:    authKeyLine(t, key),
	})

	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey:   authKeyLine(t, key),
			cands:     []link.Candidate{nodeCand},
			nodeTr:    sim.tr,
			respDelay: 1500 * time.Millisecond,
		}),
		startedAt: make(chan time.Time, 4),
	}

	var (
		mu    sync.Mutex
		route link.Route
		out   strings.Builder
	)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache)
	cfg.HeadStart = 3 * time.Second
	cfg.newSocket = func() (net.PacketConn, error) { return callerEP, nil }
	cfg.OnRoute = func(rt link.Route) {
		mu.Lock()
		route = rt
		mu.Unlock()
	}

	begin := time.Now()
	if err := runDialSplice(ctx, cfg, strings.NewReader("warm-wan\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "warm-wan\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "warm-wan\n")
	}
	if tr.respReturned.Load() {
		t.Fatal("relay PunchResp returned before Dial finished; warm WAN did not beat the relay punch")
	}
	if got := sim.ticketConns.Load(); got != 1 {
		t.Fatalf("ticketConns = %d; want 1", got)
	}
	if got := sim.tokenConns.Load(); got != 0 {
		t.Fatalf("tokenConns = %d; want 0 (ticket-only dial must not carry or consume a punch token)", got)
	}
	mu.Lock()
	gotRoute := route
	mu.Unlock()
	if gotRoute.Kind != "direct-wan" {
		t.Fatalf("route.Kind = %q; want %q", gotRoute.Kind, "direct-wan")
	}
	select {
	case first := <-tr.startedAt:
		if d := first.Sub(begin); d >= time.Second {
			t.Fatalf("StartPunch delayed by %s; WAN warm must not take HeadStart (%s)", d, cfg.HeadStart)
		}
	default:
		t.Fatal("StartPunch was not started in parallel with WAN warm")
	}
}

// TestDialWarmWANRestrictedConeFallback verifies that when a cached WAN
// candidate sits behind a Restricted Cone NAT (silently dropping unsolicited
// QUIC Initials), StartPunch fires immediately with no warmHeadStart stall and
// the cold punch connects.
func TestDialWarmWANRestrictedConeFallback(t *testing.T) {
	t.Parallel()
	w := natlab.New(302)
	callerEP := w.Add("caller-cone", natlab.Cone)
	nodeEP := w.Add("node-cone", natlab.Cone)
	warmEP := w.Add("warm-pub", natlab.Public)
	defer callerEP.Close()
	defer nodeEP.Close()
	defer warmEP.Close()
	callerEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
	nodeEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 62
	sim := startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)

	// Open nodeEP's Cone pinhole for warmEP only (NOT callerEP), so we can mint
	// a real ticket while keeping callerEP's warm Initial silently dropped.
	_, _ = nodeEP.WriteTo([]byte("pinhole"), net.UDPAddrFromAddrPort(warmEP.PublicAddr()))
	nodeCand := candOf("host", nodeEP.PublicAddr())
	cache := newMemCacheStore()
	warmTicketCacheAt(t, warmEP, nodeCand, pub, cache)
	sim.tokenConns.Store(0)

	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{nodeCand},
		HostKey:    authKeyLine(t, key),
	})

	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey: authKeyLine(t, key),
			cands:   []link.Candidate{nodeCand},
			nodeTr:  sim.tr,
			// Delay both the node wake PunchPing and PunchResp well past the
			// warm handshake RTT (~40ms) so the unsolicited warm QUIC Initial
			// actually arrives at nodeEP while its Cone pinhole is still closed
			// to callerEP (and on a Public nodeEP the warm path would win
			// before wake/PunchResp ever fire).
			wakeDelay: 250 * time.Millisecond,
			wake: func() []*net.UDPAddr {
				return []*net.UDPAddr{net.UDPAddrFromAddrPort(callerEP.PublicAddr())}
			},
		}),
		startedAt: make(chan time.Time, 4),
	}

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache)
	cfg.HeadStart = 3 * time.Second
	cfg.newSocket = func() (net.PacketConn, error) { return callerEP, nil }

	begin := time.Now()
	if err := runDialSplice(ctx, cfg, strings.NewReader("restricted-cone\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "restricted-cone\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "restricted-cone\n")
	}
	select {
	case first := <-tr.startedAt:
		if d := first.Sub(begin); d >= time.Second {
			t.Fatalf("StartPunch delayed by %s; Restricted Cone WAN warm must not wait HeadStart (%s)", d, cfg.HeadStart)
		}
	default:
		t.Fatal("StartPunch was never called")
	}
	if got := sim.ticketConns.Load(); got != 0 {
		t.Fatalf("ticketConns = %d; want 0 (unsolicited warm Initial must be dropped by Restricted Cone NAT)", got)
	}
	if got := sim.tokenConns.Load(); got == 0 {
		t.Fatal("tokenConns = 0; expected cold punch connection after Restricted Cone warm drop")
	}
}

// TestDialWarmWANRotatedTicketFallback verifies that when the peer rotated its
// session-ticket key, the warm WAN dial misses cleanly and the cold punch
// connects.
func TestDialWarmWANRotatedTicketFallback(t *testing.T) {
	t.Parallel()
	w := natlab.New(303)
	callerEP := w.Add("caller-pub", natlab.Public)
	nodeEP := w.Add("node-pub", natlab.Public)
	warmEP := w.Add("warm-pub", natlab.Public)
	defer callerEP.Close()
	defer nodeEP.Close()
	defer warmEP.Close()

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk1, tk2 [32]byte
	tk1[0] = 63
	tk2[0] = 64
	sim := startWarmSimConfig(t, key, tk1, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)

	nodeCand := candOf("host", nodeEP.PublicAddr())
	cache := newMemCacheStore()
	warmTicketCacheAt(t, warmEP, nodeCand, pub, cache)
	sim.rotate(tk2)
	sim.tokenConns.Store(0)

	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{nodeCand},
		HostKey:    authKeyLine(t, key),
	})

	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey: authKeyLine(t, key),
			cands:   []link.Candidate{nodeCand},
			nodeTr:  sim.tr,
			wake: func() []*net.UDPAddr {
				return []*net.UDPAddr{net.UDPAddrFromAddrPort(callerEP.PublicAddr())}
			},
		}),
	}

	var out strings.Builder
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache)
	cfg.newSocket = func() (net.PacketConn, error) { return callerEP, nil }

	if err := runDialSplice(ctx, cfg, strings.NewReader("rotated-wan\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "rotated-wan\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "rotated-wan\n")
	}
	if got := tr.starts.Load(); got == 0 {
		t.Fatal("StartPunch was never called")
	}
	if got := sim.ticketConns.Load(); got != 0 {
		t.Fatalf("ticketConns = %d; want 0 on rotated ticket key", got)
	}
	if got := sim.tokenConns.Load(); got == 0 {
		t.Fatal("tokenConns = 0; expected cold punch fallback after rotated ticket")
	}
}

// TestDialWarmWAN0RTTRejectedRecovers1RTT verifies that when the peer resumes
// the TLS session (DidResume == true) but rejects 0-RTT early data, the warm
// WAN race recovers onto the resumed 1-RTT connection as a warm hit with route
// kind "direct-wan".
func TestDialWarmWAN0RTTRejectedRecovers1RTT(t *testing.T) {
	t.Parallel()
	w := natlab.New(304)
	callerEP := w.Add("caller-pub", natlab.Public)
	nodeWarmEP := w.Add("node-warm", natlab.Public)
	nodeRejectEP := w.Add("node-reject", natlab.Public)
	warmEP := w.Add("warm-pub", natlab.Public)
	defer callerEP.Close()
	defer nodeWarmEP.Close()
	defer nodeRejectEP.Close()
	defer warmEP.Close()

	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 65
	_ = startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeWarmEP, allow0RTT: true}, echoBackend)
	simReject := startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeRejectEP, allow0RTT: false}, echoBackend)

	cache := newMemCacheStore()
	warmTicketCacheAt(t, warmEP, candOf("host", nodeWarmEP.PublicAddr()), pub, cache)

	rejectCand := candOf("host", nodeRejectEP.PublicAddr())
	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{rejectCand},
		HostKey:    authKeyLine(t, key),
	})

	tr := &countPunchTransport{
		runnerWakeTransport: newRunnerWakeTransport(&runnerWakeTransport{
			hostKey:   authKeyLine(t, key),
			cands:     []link.Candidate{rejectCand},
			nodeTr:    simReject.tr,
			respDelay: 1500 * time.Millisecond,
		}),
	}

	var (
		mu    sync.Mutex
		route link.Route
		out   strings.Builder
	)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cfg := dialConfigFor(t, tr, "off", cache)
	cfg.newSocket = func() (net.PacketConn, error) { return callerEP, nil }
	cfg.OnRoute = func(rt link.Route) {
		mu.Lock()
		route = rt
		mu.Unlock()
	}

	if err := runDialSplice(ctx, cfg, strings.NewReader("1rtt-wan\n"), &out); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "1rtt-wan\n" {
		t.Fatalf("echo = %q; want %q", out.String(), "1rtt-wan\n")
	}
	if tr.respReturned.Load() {
		t.Fatal("relay PunchResp returned before Dial finished; 1-RTT resumed warm WAN did not beat the relay punch")
	}
	if got := simReject.ticketConns.Load(); got != 1 {
		t.Fatalf("ticketConns = %d; want 1", got)
	}
	if got := simReject.tokenConns.Load(); got != 0 {
		t.Fatalf("tokenConns = %d; want 0", got)
	}
	mu.Lock()
	gotRoute := route
	mu.Unlock()
	if gotRoute.Kind != "direct-wan" {
		t.Fatalf("route.Kind = %q; want %q", gotRoute.Kind, "direct-wan")
	}
}

// TestFastRedialWarmWANNoHeadStart verifies that detached-resume fastRedial
// with only WAN cached candidates warms WAN without delaying the central-relay
// dial: when WAN answers faster it wins as "direct-wan", and when WAN is
// silently dropped the central relay wins immediately with no warmHeadStart
// stall.
func TestFastRedialWarmWANNoHeadStart(t *testing.T) {
	t.Parallel()

	t.Run("warm_wan_wins_alongside_slow_relay", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(305)
		nodeEP := w.Add("node-pub", natlab.Public)
		warmEP := w.Add("warm-pub", natlab.Public)
		defer nodeEP.Close()
		defer warmEP.Close()
		nodeEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})

		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		var tk [32]byte
		tk[0] = 66
		sim := startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)

		nodeCand := candOf("host", nodeEP.PublicAddr())
		cache := newMemCacheStore()
		warmTicketCacheAt(t, warmEP, nodeCand, pub, cache)
		sim.tokenConns.Store(0)

		relayStarted := make(chan time.Time, 1)
		tr := &stubRelayTransport{
			DialRelayFn: func(ctx context.Context) (duplex, error) {
				select {
				case relayStarted <- time.Now():
				default:
				}
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		newSock := func() (net.PacketConn, error) {
			ep := w.Add("caller-pub", natlab.Public)
			ep.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})
			t.Cleanup(func() { _ = ep.Close() })
			return ep, nil
		}
		r := &runner{
			cfg: Config{
				Target:    "warm-wan-redial",
				Log:       io.Discard,
				HeadStart: 3 * time.Second,
				Cache:     cache,
				newSocket: newSock,
			},
			udpTransport: udpTransport{newSocket: newSock},
			transport:    tr,
			upgradeKick:  make(chan struct{}, 1),
			resumeMode:   true,
			lastPeer: peer{
				hostPub: pub,
				resume:  true,
				cands:   []link.Candidate{nodeCand},
			},
		}
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		begin := time.Now()
		conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
		if err != nil {
			t.Fatalf("redialWithReason: %v", err)
		}
		defer conn.Close()

		select {
		case at := <-relayStarted:
			if d := at.Sub(begin); d >= time.Second {
				t.Fatalf("central relay dial delayed by %s; WAN warm must not wait HeadStart (%s)", d, r.cfg.HeadStart)
			}
		case <-time.After(time.Second):
			t.Fatal("central relay dial was not started in parallel with WAN warm")
		}
		if kind := r.currentRouteKind(); kind != "direct-wan" {
			t.Fatalf("currentRouteKind = %q; want %q", kind, "direct-wan")
		}
		// 0-RTT DialEarly returns on the client before the 10ms one-way packet
		// reaches the server accept loop, so wait briefly for server accounting.
		dl := time.NewTimer(2 * time.Second)
		tick := time.NewTicker(5 * time.Millisecond)
		for sim.ticketConns.Load() != 1 {
			select {
			case <-tick.C:
			case <-dl.C:
				tick.Stop()
				dl.Stop()
				t.Fatalf("ticketConns = %d; want 1", sim.ticketConns.Load())
			}
		}
		tick.Stop()
		dl.Stop()
		if got := sim.tokenConns.Load(); got != 0 {
			t.Fatalf("tokenConns = %d; want 0", got)
		}
	})

	t.Run("dropped_wan_does_not_delay_fast_relay", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(306)
		nodeEP := w.Add("node-cone", natlab.Cone)
		warmEP := w.Add("warm-pub", natlab.Public)
		defer nodeEP.Close()
		defer warmEP.Close()

		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		var tk [32]byte
		tk[0] = 67
		_ = startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)

		// Mint a ticket via warmEP only so callerEP's warm Initial is silently
		// dropped by nodeEP's Restricted Cone NAT.
		_, _ = nodeEP.WriteTo([]byte("pinhole"), net.UDPAddrFromAddrPort(warmEP.PublicAddr()))
		nodeCand := candOf("host", nodeEP.PublicAddr())
		cache := newMemCacheStore()
		warmTicketCacheAt(t, warmEP, nodeCand, pub, cache)

		relayStarted := make(chan time.Time, 1)
		tr := &stubRelayTransport{
			DialRelayFn: func(ctx context.Context) (duplex, error) {
				select {
				case relayStarted <- time.Now():
				default:
				}
				c1, c2 := net.Pipe()
				t.Cleanup(func() { _ = c2.Close() })
				return pipeDuplexResume{c1}, nil
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		newSock := func() (net.PacketConn, error) {
			ep := w.Add("caller-cone", natlab.Cone)
			t.Cleanup(func() { _ = ep.Close() })
			return ep, nil
		}
		r := &runner{
			cfg: Config{
				Target:    "warm-wan-redial-drop",
				Log:       io.Discard,
				HeadStart: 3 * time.Second,
				Cache:     cache,
				newSocket: newSock,
			},
			udpTransport: udpTransport{newSocket: newSock},
			transport:    tr,
			upgradeKick:  make(chan struct{}, 1),
			resumeMode:   true,
			lastPeer: peer{
				hostPub: pub,
				resume:  true,
				cands:   []link.Candidate{nodeCand},
			},
		}
		if err := r.initUDP(ctx, &r.waiter); err != nil {
			t.Fatalf("initUDP: %v", err)
		}
		defer r.shutdownUDP()

		begin := time.Now()
		conn, err := r.redialWithReason(ctx, errors.New("probe timeout"))
		if err != nil {
			t.Fatalf("redialWithReason: %v", err)
		}
		defer conn.Close()

		select {
		case at := <-relayStarted:
			// Keep this clearly under the 1s lanDialTimeout bound on the warm
			// race, so a stalled head-start regression misses by a wide margin.
			if d := at.Sub(begin); d >= 500*time.Millisecond {
				t.Fatalf("central relay dial delayed by %s; WAN warm must not wait HeadStart (%s)", d, r.cfg.HeadStart)
			}
		default:
			t.Fatal("central relay dial was never started")
		}
		if kind := r.currentRouteKind(); kind != "relay" {
			t.Fatalf("currentRouteKind = %q; want %q", kind, "relay")
		}
	})
}

// TestDialWarmWANExcludesIPv4Srflx verifies that IPv4 srflx (WANPunch)
// candidates are never included in the pre-STUN warm race.
func TestDialWarmWANExcludesIPv4Srflx(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk [32]byte
	tk[0] = 68
	sim := startWarmSim(t, key, tk, echoBackend)

	cache := newMemCacheStore()
	warmTicketCache(t, sim, key, pub, cache)
	seedPeerCache(t, cache, "relay", "gpu.tunn", peerCacheEntry{
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 44333}},
		HostKey:    authKeyLine(t, key),
	})

	r := earlyRunner(t, 0, cache)
	warm := r.startWarmLAN(context.Background(), r.peerCache(), peerCacheKey("relay", "gpu.tunn"))
	if warm.cancel != nil {
		defer warm.cancel()
	}
	if warm.ch != nil {
		t.Fatalf("expected no warm start for IPv4 srflx-only cache entry, got cands=%+v", warm.peer.cands)
	}
}
