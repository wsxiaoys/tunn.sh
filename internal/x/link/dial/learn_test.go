package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/mdns"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/stun"
	"tunn.sh/internal/x/testing/natlab"
)

func TestAllowBlindWAN(t *testing.T) {
	t.Parallel()
	cases := []struct {
		class string
		want  bool
	}{
		{stun.NATSymmetric, true},
		{stun.NATStunTimeout, true},
		{stun.NATCone, false},
		{stun.NATSplitExit, false},
		{stun.NATUDPBlocked, false},
		{stun.NATDisabled, false},
		{stun.NATUnknown, false},
		{"", false},
	}
	for _, tc := range cases {
		if got := AllowBlindWAN(tc.class); got != tc.want {
			t.Errorf("AllowBlindWAN(%q) = %v, want %v", tc.class, got, tc.want)
		}
	}
}

// TestWanDirectUsable pins the session-race WAN gate (learnPeer's p.wan,
// computed by wanDirectUsable): a caller with its own srflx, or a blind caller
// (NATSymmetric / NATStunTimeout), may attempt direct-wan when the node
// advertises an IPv4 srflx candidate; explicit NATUDPBlocked, NATDisabled, and
// NATUnknown without srflx stay skipped, as do host-only or empty node
// candidate sets.
func TestWanDirectUsable(t *testing.T) {
	t.Parallel()
	srflx := link.Candidate{Type: "srflx", Host: "198.51.100.7", Port: 40000}
	host := link.Candidate{Type: "host", Host: "10.0.0.9", Port: 40000}
	mySrflx := &link.Candidate{Type: "srflx", Host: "203.0.113.5", Port: 5000}

	cases := []struct {
		name        string
		nodeCands   []link.Candidate
		srflx       *link.Candidate
		callerClass string
		want        bool
	}{
		{"cone caller with srflx, cone node", []link.Candidate{host, srflx}, mySrflx, stun.NATCone, true},
		{"symmetric caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATSymmetric, true},
		{"stun-timeout caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATStunTimeout, true},
		{"udp-blocked caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATUDPBlocked, false},
		{"disabled caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATDisabled, false},
		{"unknown caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATUnknown, false},
		{"cone caller without srflx, cone node", []link.Candidate{srflx}, nil, stun.NATCone, false},
		{"symmetric caller, host-only node (node symmetric)", []link.Candidate{host}, nil, stun.NATSymmetric, false},
		{"stun-timeout caller, host-only node", []link.Candidate{host}, nil, stun.NATStunTimeout, false},
		{"cone caller, host-only node", []link.Candidate{host}, mySrflx, stun.NATCone, false},
		{"no node candidates (old node)", nil, mySrflx, stun.NATCone, false},
		{"no node candidates, symmetric caller", nil, nil, stun.NATSymmetric, false},
		{"no node candidates, stun-timeout caller", nil, nil, stun.NATStunTimeout, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := wanDirectUsable(tc.nodeCands, tc.srflx, tc.callerClass); got != tc.want {
				t.Fatalf("wanDirectUsable(%v, %v, class=%q) = %v, want %v",
					tc.nodeCands, tc.srflx, tc.callerClass, got, tc.want)
			}
		})
	}
}

// TestGatherStunClass verifies gatherStunClass preserves caller NAT class
// across stun-timeout (silent STUN), stun-disabled, cached natCacheBlocked
// (udp-blocked), resolve failure, and canceled context.
func TestGatherStunClass(t *testing.T) {
	t.Parallel()

	t.Run("disabled", func(t *testing.T) {
		t.Parallel()
		r := newCacheRunner(t, newMemCacheStore(), "off", "off")
		s4, s6, class := r.gatherStunClass(context.Background())
		if s4 != nil || s6 != nil || class != stun.NATDisabled {
			t.Fatalf("gatherStunClass = (%v, %v, %q), want (nil, nil, %q)", s4, s6, class, stun.NATDisabled)
		}
		if AllowBlindWAN(class) {
			t.Fatalf("AllowBlindWAN(%q) = true, want false", class)
		}
	})

	t.Run("cached_udp_blocked", func(t *testing.T) {
		t.Parallel()
		store := newMemCacheStore()
		silent := startSilentStun(t, 0)
		addr := silent.addr.String()
		r := newCacheRunner(t, store, addr, addr)
		r.cfg.NetMonitor = staticNetMonitor{fp: "test-fp-blocked"}
		key := natCacheKeyForLegs("test-fp-blocked", addr, []string{addr})
		(&natCache{store: store}).put(key, natCacheBlocked)

		s4, _, class := r.gatherStunClass(context.Background())
		if s4 != nil || class != stun.NATUDPBlocked {
			t.Fatalf("gatherStunClass = (%v, _, %q), want (nil, _, %q)", s4, class, stun.NATUDPBlocked)
		}
		if AllowBlindWAN(class) {
			t.Fatalf("AllowBlindWAN(%q) = true, want false", class)
		}
		if got := silent.reqs.Load(); got != 0 {
			t.Fatalf("silent STUN received %d requests on natCacheBlocked hit, want 0", got)
		}
	})

	t.Run("silent_stun_timeout", func(t *testing.T) {
		t.Parallel()
		store := newMemCacheStore()
		silent := startSilentStun(t, 0)
		addr := silent.addr.String()
		r := newCacheRunner(t, store, addr, addr)
		r.cfg.NetMonitor = staticNetMonitor{fp: "test-fp-timeout"}
		sent := countStunWrites(r)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		s4, _, class := r.gatherStunClass(ctx)
		if s4 != nil || class != stun.NATStunTimeout {
			t.Fatalf("gatherStunClass = (%v, _, %q), want (nil, _, %q)", s4, class, stun.NATStunTimeout)
		}
		if !AllowBlindWAN(class) {
			t.Fatalf("AllowBlindWAN(%q) = false, want true", class)
		}
		key := natCacheKeyForLegs("test-fp-timeout", addr, []string{addr})
		cache := &natCache{store: store}
		e, ok := cache.get(key, time.Now())
		if !ok || e.Class != natCacheStunTimeout {
			t.Fatalf("natCache.get = (%+v, %v), want Class=%q", e, ok, natCacheStunTimeout)
		}
		// Must expire after the short natCacheStunTimeoutTTL (30s < 60s).
		if _, ok := cache.get(key, time.Now().Add(natCacheStunTimeoutTTL)); ok {
			t.Fatal("natCacheStunTimeout did not expire at natCacheStunTimeoutTTL")
		}
		// A repeat gather within TTL skips IPv4 STUN and still returns NATStunTimeout.
		// Count synchronous outbound writes rather than silent.reqs so an in-flight
		// UDP retry datagram from the timed-out first gather cannot race the check.
		sentBefore := sent.Load()
		if sentBefore == 0 {
			t.Fatal("initial gatherStunClass sent 0 STUN requests, want >0")
		}
		s4, _, class = r.gatherStunClass(ctx)
		if s4 != nil || class != stun.NATStunTimeout || !AllowBlindWAN(class) {
			t.Fatalf("cached gatherStunClass = (%v, _, %q), want (nil, _, %q)", s4, class, stun.NATStunTimeout)
		}
		if got := sent.Load(); got != sentBefore {
			t.Fatalf("cached gatherStunClass sent %d extra STUN requests on natCacheStunTimeout hit, want 0", got-sentBefore)
		}
	})

	t.Run("resolve_error_and_canceled_ctx", func(t *testing.T) {
		t.Parallel()
		r := newCacheRunner(t, newMemCacheStore(), "127.0.0.1:99999", "off")
		s4, s6, class := r.gatherStunClass(context.Background())
		if s4 != nil || s6 != nil || class != stun.NATUnknown {
			t.Fatalf("resolve err gatherStunClass = (%v, %v, %q), want (nil, nil, %q)", s4, s6, class, stun.NATUnknown)
		}

		cctx, cancel := context.WithCancel(context.Background())
		cancel()
		silent := startSilentStun(t, 0)
		r2 := newCacheRunner(t, newMemCacheStore(), silent.addr.String(), "off")
		s4, s6, class = r2.gatherStunClass(cctx)
		if s4 != nil || s6 != nil || class != stun.NATUnknown {
			t.Fatalf("canceled ctx gatherStunClass = (%v, %v, %q), want (nil, nil, %q)", s4, s6, class, stun.NATUnknown)
		}
	})
}

// TestLookupColdEarlyPeerBlindWAN verifies lookupColdEarlyPeer admits cached
// IPv4 srflx candidates (and sets peer.wan=true) when AllowBlindWAN permits
// blind WAN probing (NATStunTimeout / NATSymmetric), while excluding them for
// NATUDPBlocked, NATDisabled, and NATUnknown without a caller srflx.
func TestLookupColdEarlyPeerBlindWAN(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	sshPub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	store := newMemCacheStore()
	cache := &peerCache{store: store}
	nodeSrflx := link.Candidate{Type: "srflx", Host: "198.51.100.42", Port: 20433}
	nodeHost := link.Candidate{Type: "host", Host: "10.0.0.2", Port: 20433}
	cache.put("relay\x00target", peerCacheEntry{
		Candidates: []link.Candidate{nodeHost, nodeSrflx},
		HostKey:    hostKeyLine,
	})

	r := &runner{}
	cases := []struct {
		class    string
		wantWAN  bool
		wantCand bool
	}{
		{stun.NATStunTimeout, true, true},
		{stun.NATSymmetric, true, true},
		{stun.NATUDPBlocked, false, false},
		{stun.NATDisabled, false, false},
		{stun.NATUnknown, false, false},
	}
	for _, tc := range cases {
		t.Run(tc.class, func(t *testing.T) {
			t.Parallel()
			p, hit := r.lookupColdEarlyPeer(context.Background(), cache, "relay\x00target", nil, tc.class)
			if !hit {
				t.Fatalf("lookupColdEarlyPeer(%q) hit = false, want true", tc.class)
			}
			if p.wan != tc.wantWAN {
				t.Fatalf("lookupColdEarlyPeer(%q) peer.wan = %v, want %v", tc.class, p.wan, tc.wantWAN)
			}
			var sawSrflx bool
			for _, c := range p.cands {
				if c == nodeSrflx {
					sawSrflx = true
				}
			}
			if sawSrflx != tc.wantCand {
				t.Fatalf("lookupColdEarlyPeer(%q) cands=%+v sawSrflx=%v, want %v", tc.class, p.cands, sawSrflx, tc.wantCand)
			}
		})
	}
}

// TestRunPipesRelayWhenUDPInitFails verifies that when local UDP socket
// initialization fails, runner.run still pipes the winning relay connection
// instead of discarding it and returning nil immediately.
func TestRunPipesRelayWhenUDPInitFails(t *testing.T) {
	t.Parallel()
	tr := newFakeRelayTransport("", true)
	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err := runDialSplice(ctx, Config{
		Relay:          "relay",
		Target:         "gpu.tunn",
		Port:           "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		RelayTransport: tr,
		newSocket: func() (net.PacketConn, error) {
			return nil, errors.New("udp unavailable")
		},
	}, strings.NewReader("hello-over-relay\n"), &out)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") || !strings.Contains(out.String(), "hello-over-relay\n") {
		t.Fatalf("stdout = %q, want relay banner and echoed payload", out.String())
	}
	if tr.relayDialed.Load() == 0 {
		t.Fatal("expected relay transport to be dialed when UDP init fails")
	}
}

// newSynctestLearnRunner wires a runner onto an in-memory natlab endpoint so
// learnPeerOpts timing tests run deterministically inside testing/synctest
// without real OS sockets or wall-clock scheduling jitter.
func newSynctestLearnRunner(t *testing.T, ep *natlab.Endpoint, store link.CacheStore, primary, secondary string) (*runner, func()) {
	t.Helper()
	r := &runner{
		cfg: Config{
			StunPrimary:   primary,
			StunSecondary: secondary,
			Cache:         store,
			Log:           io.Discard,
		},
	}
	b := wireUDP(context.Background(), ep, nil)
	r.installLocked(b)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		r.readNonQUIC(b.ctx, b.tr, b.stunCh, b.genevePC, b.geneveBinder, &r.waiter)
	}()
	synctest.Wait()
	cleanup := func() {
		r.shutdownUDP()
		_ = ep.Close()
		<-readDone
	}
	return r, cleanup
}

// TestLearnPeerOptsCapsStunWaitAheadOfPunchReq verifies that when UDP/3478 STUN
// is blackholed (700ms stunGatherTimeout), learnPeerOpts caps its STUN wait at
// stunPunchWait (~250ms) before sending PunchReq, allows blind WAN, and lets
// gatherStunClass finish in the background to cache natCacheStunTimeout so the
// next dial sends PunchReq immediately without stalling.
func TestLearnPeerOptsCapsStunWaitAheadOfPunchReq(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(400)
		callerEP := w.Add("caller-cone", natlab.Cone)
		stunEP := w.Add("stun-blackhole", natlab.Public)
		defer stunEP.Close()
		addr := stunEP.PublicAddr().String()

		store := newMemCacheStore()
		key := testHostKey(t)
		nodeSrflx := link.Candidate{Type: "srflx", Host: "198.51.100.77", Port: 41000}

		var exchangeAt atomic.Int64
		tr := &stubRelayTransport{
			StartPunchFn: func(context.Context) (link.RelayPunch, error) {
				return &linktest.PunchFunc{
					ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
						exchangeAt.Store(time.Now().UnixNano())
						return link.PunchResp{
							OK:         true,
							HostKey:    authKeyLine(t, key),
							Candidates: []link.Candidate{nodeSrflx},
						}, nil
					},
				}, nil
			},
		}

		r, cleanup := newSynctestLearnRunner(t, callerEP, store, addr, "off")
		defer cleanup()
		r.cfg.Relay = "relay"
		r.cfg.Target = "gpu.tunn"
		r.cfg.DisableMDNS = true
		r.cfg.NetMonitor = staticNetMonitor{fp: "fp-cap-stun"}
		r.transport = tr
		r.token = newToken()
		sent := countStunWrites(r)

		start := time.Now()
		p, err := r.learnPeerOpts(context.Background(), false)
		if err != nil {
			t.Fatalf("learnPeerOpts: %v", err)
		}
		if !p.wan {
			t.Fatal("learnPeerOpts p.wan = false, want true (AllowBlindWAN on STUN timeout)")
		}
		exWait := time.Unix(0, exchangeAt.Load()).Sub(start)
		if exWait >= 450*time.Millisecond {
			t.Fatalf("PunchReq delayed by %v on blackholed STUN, want capped near stunPunchWait (%v) not stunGatherTimeout (%v)",
				exWait, stunPunchWait, stunGatherTimeout)
		}

		// Background gatherStunClass finishes within stunGatherTimeout and caches
		// natCacheStunTimeout.
		r.stunMu.Lock()
		done1 := r.stunDone
		r.stunMu.Unlock()
		if done1 == nil {
			t.Fatal("expected detached background gatherStunClass after stunPunchWait cap")
		}
		<-done1

		cacheKey := natCacheKeyForLegs("fp-cap-stun", addr, nil)
		cache := &natCache{store: store}
		if e, ok := cache.get(cacheKey, time.Now()); !ok || e.Class != natCacheStunTimeout {
			t.Fatalf("natCache.get = (%+v, %v), want Class=%q", e, ok, natCacheStunTimeout)
		}

		// Next dial on the same network hits natCacheStunTimeout and sends PunchReq
		// immediately (<50ms synthetic time, 0ms expected) with zero additional STUN packets.
		sentBefore := sent.Load()
		if sentBefore == 0 {
			t.Fatal("initial learnPeerOpts sent 0 STUN requests, want >0")
		}
		start2 := time.Now()
		p2, err := r.learnPeerOpts(context.Background(), false)
		if err != nil {
			t.Fatalf("second learnPeerOpts: %v", err)
		}
		if !p2.wan {
			t.Fatal("second learnPeerOpts p.wan = false, want true")
		}
		exWait2 := time.Unix(0, exchangeAt.Load()).Sub(start2)
		if exWait2 > 50*time.Millisecond {
			t.Fatalf("cached learnPeerOpts delayed PunchReq by %v, want <50ms", exWait2)
		}
		if got := sent.Load(); got != sentBefore {
			t.Fatalf("cached learnPeerOpts sent %d STUN requests, want 0", got-sentBefore)
		}
	})
}

// TestLearnPeerOptsDoesNotBlockWarmBehindStun verifies that a warm ticket-only
// WAN winner (which runs in parallel with StartPunch and STUN) returns
// immediately without blocking behind a blackholed STUN server.
func TestLearnPeerOptsDoesNotBlockWarmBehindStun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(401)
		callerEP := w.Add("caller-cone", natlab.Cone)
		nodeEP := w.Add("node-pub", natlab.Public)
		warmEP := w.Add("warm-pub", natlab.Public)
		defer nodeEP.Close()
		defer warmEP.Close()

		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		var tk [32]byte
		tk[0] = 77
		sim := startWarmSimConfig(t, key, tk, warmSimConfig{pc: nodeEP, allow0RTT: true}, echoBackend)
		defer sim.close()

		nodeCand := candOf("host", nodeEP.PublicAddr())
		store := newMemCacheStore()
		warmTicketCacheAt(t, warmEP, nodeCand, pub, store)
		seedPeerCache(t, store, "relay", "gpu.tunn", peerCacheEntry{
			Candidates: []link.Candidate{nodeCand},
			HostKey:    authKeyLine(t, key),
		})

		// Blackholed STUN server in natlab (never answers).
		stunEP := w.Add("stun-blackhole", natlab.Public)
		defer stunEP.Close()
		stopPunch := make(chan struct{})
		defer close(stopPunch)

		r, cleanup := newSynctestLearnRunner(t, callerEP, store, stunEP.PublicAddr().String(), "off")
		defer cleanup()
		r.cfg.Relay = "relay"
		r.cfg.Target = "gpu.tunn"
		r.cfg.DisableMDNS = true
		r.transport = &stubRelayTransport{
			StartPunchFn: func(punchCtx context.Context) (link.RelayPunch, error) {
				// Return immediately so learnPeerOpts enters the STUN wait with warmCh active.
				return &linktest.PunchFunc{
					ExchangeFn: func(link.PunchReq) (link.PunchResp, error) {
						select {
						case <-punchCtx.Done():
							return link.PunchResp{}, punchCtx.Err()
						case <-stopPunch:
							return link.PunchResp{}, errors.New("slow punch")
						}
					},
				}, nil
			},
		}
		r.token = newToken()

		start := time.Now()
		_, err := r.learnPeerOpts(context.Background(), true)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("learnPeerOpts: %v", err)
		}
		if r.earlyW == nil {
			t.Fatal("expected warm early winner")
		}
		_ = r.earlyW.rw.Close()
		if elapsed >= stunPunchWait {
			t.Fatalf("learnPeerOpts took %v for warm hit with blackholed STUN, want <%v", elapsed, stunPunchWait)
		}
	})
}

// TestLearnPeerOptsDoesNotBlockMDNSBehindStun verifies that an mDNS LAN winner
// arriving while learnPeerOpts is waiting on a blackholed STUN server returns
// immediately instead of stalling behind STUN.
func TestLearnPeerOptsDoesNotBlockMDNSBehindStun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(402)
		callerEP := w.Add("caller-cone", natlab.Cone)
		nodeEP := w.Add("node-lan", natlab.Public)
		stunEP := w.Add("stun-blackhole", natlab.Public)
		defer stunEP.Close()

		hub := mdns.NewHub()
		room := "stun-nonblock-room"

		r, cleanup := newSynctestLearnRunner(t, callerEP, nil, stunEP.PublicAddr().String(), "off")
		defer cleanup()
		r.cfg.Relay = "relay"
		r.cfg.Target = "workstation-a.tunn"
		r.cfg.Room = room
		r.cfg.mdnsTransports = []mdns.Transport{hub.Join()}
		stopPunch := make(chan struct{})
		punchStarted := make(chan struct{}, 1)
		r.transport = &stubRelayTransport{
			StartPunchFn: func(punchCtx context.Context) (link.RelayPunch, error) {
				select {
				case punchStarted <- struct{}{}:
				default:
				}
				// Return immediately so learnPeerOpts enters the STUN wait with mdnsCh active.
				return &linktest.PunchFunc{
					ExchangeFn: func(link.PunchReq) (link.PunchResp, error) {
						select {
						case <-punchCtx.Done():
							return link.PunchResp{}, punchCtx.Err()
						case <-stopPunch:
							return link.PunchResp{}, errors.New("slow punch")
						}
					},
				}, nil
			},
		}
		r.token = newToken()

		// Start advertising the mDNS peer once learnPeerOpts enters the STUN wait.
		simStopCh := make(chan func(), 1)
		go func() {
			select {
			case <-punchStarted:
				simStopCh <- startMDNSNodeSimOn(t, hub, room, "workstation-a", nodeEP, nodeEP.PublicAddr().Addr())
			case <-stopPunch:
				_ = nodeEP.Close()
				simStopCh <- func() {}
			}
		}()
		defer func() {
			stopSim := <-simStopCh
			stopSim()
		}()
		defer close(stopPunch)

		start := time.Now()
		_, err := r.learnPeerOpts(context.Background(), true)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("learnPeerOpts: %v", err)
		}
		if r.earlyW == nil {
			t.Fatal("expected mDNS early winner")
		}
		_ = r.earlyW.rw.Close()
		if elapsed >= stunPunchWait {
			t.Fatalf("learnPeerOpts took %v for mDNS hit with blackholed STUN, want <%v", elapsed, stunPunchWait)
		}
	})
}

// TestLearnPeerOptsBackToBackCancelsPriorDetachedStun verifies that a second
// learnPeerOpts call (e.g. a cold-start retry on the same udpBundle) cancels
// and awaits any prior detached gatherStunClass before launching a new one, so
// two stunReaders never overlap on the same stunPC, and that shutdownUDP also
// cancels and awaits an in-flight detached gather.
func TestLearnPeerOptsBackToBackCancelsPriorDetachedStun(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(403)
		primary, secondary := natStunServers(w)
		callerEP := w.Add("caller-cone", natlab.Cone)
		callerEP.Blackhole(true)

		key := testHostKey(t)
		nodeSrflx := link.Candidate{Type: "srflx", Host: "198.51.100.88", Port: 41001}

		tr := &stubRelayTransport{
			StartPunchFn: func(context.Context) (link.RelayPunch, error) {
				return &linktest.PunchFunc{
					ExchangeFn: func(link.PunchReq) (link.PunchResp, error) {
						return link.PunchResp{
							OK:         true,
							HostKey:    authKeyLine(t, key),
							Candidates: []link.Candidate{nodeSrflx},
						}, nil
					},
				}, nil
			},
		}

		r, cleanup := newSynctestLearnRunner(t, callerEP, nil, primary, secondary)
		defer cleanup()
		r.cfg.Relay = "relay"
		r.cfg.Target = "gpu.tunn"
		r.cfg.DisableMDNS = true
		r.transport = tr
		r.token = newToken()

		var (
			gatherCalls atomic.Int32
			ctx1Ch      = make(chan context.Context, 1)
			prevDone    atomic.Pointer[chan struct{}]
			overlapErr  atomic.Pointer[string]
		)
		r.onStunGather = func(ctx context.Context) {
			n := gatherCalls.Add(1)
			if n == 1 {
				ctx1Ch <- ctx
				return
			}
			if n == 2 {
				if p := prevDone.Load(); p != nil {
					select {
					case <-*p:
					default:
						msg := "attempt 1 detached gatherStunClass was still running when attempt 2 started"
						overlapErr.Store(&msg)
					}
				}
			}
		}

		// Attempt 1: STUN drops packets -> learnPeerOpts returns after stunPunchWait
		// (~250ms) while gatherStunClass remains detached in the background.
		p1, err := r.learnPeerOpts(context.Background(), false)
		if err != nil {
			t.Fatalf("attempt 1 learnPeerOpts: %v", err)
		}
		if !p1.wan {
			t.Fatal("attempt 1 p.wan = false, want true")
		}
		var ctx1 context.Context
		select {
		case ctx1 = <-ctx1Ch:
		case <-time.After(time.Second):
			t.Fatal("attempt 1 did not invoke gatherStunClass")
		}
		if ctx1.Err() != nil {
			t.Fatalf("attempt 1 stunCtx already canceled (%v); expected detached gather still running", ctx1.Err())
		}
		r.stunMu.Lock()
		done1 := r.stunDone
		r.stunMu.Unlock()
		if done1 == nil {
			t.Fatal("attempt 1 r.stunDone is nil; expected tracked detached gather")
		}
		select {
		case <-done1:
			t.Fatal("attempt 1 detached gather already exited before attempt 2")
		default:
		}
		prevDone.Store(&done1)

		// Enable STUN replies and immediately run attempt 2 on the exact same runner
		// and udpBundle (simulating a cold-start retry).
		callerEP.Blackhole(false)
		start2 := time.Now()
		p2, err := r.learnPeerOpts(context.Background(), false)
		elapsed2 := time.Since(start2)
		if err != nil {
			t.Fatalf("attempt 2 learnPeerOpts: %v", err)
		}
		if msg := overlapErr.Load(); msg != nil {
			t.Fatal(*msg)
		}
		if ctx1.Err() == nil {
			t.Fatal("attempt 1 stunCtx was not canceled by attempt 2")
		}
		if !p2.wan || r.srflx == nil {
			t.Fatalf("attempt 2 did not learn srflx on shared udpBundle (wan=%v, srflx=%v)", p2.wan, r.srflx)
		}
		if elapsed2 >= stunPunchWait {
			t.Fatalf("attempt 2 took %v, want fast STUN completion (<%v)", elapsed2, stunPunchWait)
		}

		// Attempt 3: drop packets again to detach, then verify shutdownUDP cancels
		// and awaits the detached gather before returning.
		callerEP.Blackhole(true)
		if _, err := r.learnPeerOpts(context.Background(), false); err != nil {
			t.Fatalf("attempt 3 learnPeerOpts: %v", err)
		}
		r.stunMu.Lock()
		done3 := r.stunDone
		r.stunMu.Unlock()
		if done3 == nil {
			t.Fatal("attempt 3 r.stunDone is nil; expected tracked detached gather")
		}
		r.shutdownUDP()
		select {
		case <-done3:
		default:
			t.Fatal("shutdownUDP returned while detached gatherStunClass was still running")
		}
	})
}
