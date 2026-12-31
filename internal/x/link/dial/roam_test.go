package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/netiface"
)

type dummyAddr string

func (d dummyAddr) Network() string { return "udp" }
func (d dummyAddr) String() string  { return string(d) }

func makeLocalAddr(cidr string) netiface.Addr {
	p := netip.MustParsePrefix(cidr)
	return netiface.Addr{
		IP:     p.Addr(),
		Prefix: p.Masked(),
		Iface:  "eth0",
	}
}

// TestRemoteAddrReachableForMigrate covers the pure pre-flight reachability
// filter across RFC1918, ULA, IPv4/IPv6 link-local, loopback, public IPs,
// 4-in-6 mapped addresses, and nil/invalid inputs.
func TestRemoteAddrReachableForMigrate(t *testing.T) {
	t.Parallel()

	lan192 := []netiface.Addr{makeLocalAddr("192.168.1.10/24")}
	lan10 := []netiface.Addr{makeLocalAddr("10.0.0.5/24")}
	ulaA := []netiface.Addr{makeLocalAddr("fd12:3456:789a::1/64")}
	ulaB := []netiface.Addr{makeLocalAddr("fd99:1111:2222::1/64")}
	llV4 := []netiface.Addr{makeLocalAddr("169.254.1.1/16")}
	llV6 := []netiface.Addr{makeLocalAddr("fe80::1/64")}

	cases := []struct {
		name   string
		remote net.Addr
		local  []netiface.Addr
		want   bool
	}{
		// nil / invalid
		{"nil remote", nil, nil, true},
		{"invalid addr string", dummyAddr("not-an-addr"), lan10, true},

		// RFC1918
		{"rfc1918 same subnet", &net.UDPAddr{IP: net.ParseIP("192.168.1.50"), Port: 443}, lan192, true},
		{"rfc1918 different subnet", &net.UDPAddr{IP: net.ParseIP("192.168.1.50"), Port: 443}, lan10, false},
		{"rfc1918 empty local", &net.UDPAddr{IP: net.ParseIP("10.1.2.3"), Port: 443}, nil, false},
		{"rfc1918 fallback string parse", dummyAddr("192.168.1.99:443"), lan192, true},
		{"rfc1918 fallback string mismatch", dummyAddr("192.168.1.99:443"), lan10, false},

		// IPv6 ULA
		{"ula same subnet", &net.UDPAddr{IP: net.ParseIP("fd12:3456:789a::5"), Port: 443}, ulaA, true},
		{"ula different subnet", &net.UDPAddr{IP: net.ParseIP("fd12:3456:789a::5"), Port: 443}, ulaB, false},
		{"ula empty local", &net.UDPAddr{IP: net.ParseIP("fd12:3456:789a::5"), Port: 443}, nil, false},

		// IPv4 / IPv6 link-local
		{"ipv4 link-local same subnet", &net.UDPAddr{IP: net.ParseIP("169.254.2.3"), Port: 443}, llV4, true},
		{"ipv4 link-local no match", &net.UDPAddr{IP: net.ParseIP("169.254.2.3"), Port: 443}, lan192, false},
		{"ipv6 link-local same subnet", &net.UDPAddr{IP: net.ParseIP("fe80::2"), Port: 443}, llV6, true},
		{"ipv6 link-local with zone same subnet", dummyAddr("[fe80::2%eth0]:443"), llV6, true},
		{"ipv6 link-local no match", &net.UDPAddr{IP: net.ParseIP("fe80::2"), Port: 443}, ulaA, false},

		// Loopback
		{"ipv4 loopback empty local", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}, nil, true},
		{"ipv6 loopback empty local", &net.UDPAddr{IP: net.IPv6loopback, Port: 443}, nil, true},

		// Public IPv4 / IPv6 / TEST-NET
		{"public ipv4 empty local", &net.UDPAddr{IP: net.ParseIP("8.8.8.8"), Port: 443}, nil, true},
		{"testnet ipv4 empty local", &net.UDPAddr{IP: net.ParseIP("198.51.100.10"), Port: 443}, nil, true},
		{"public ipv6 empty local", &net.UDPAddr{IP: net.ParseIP("2606:4700:4700::1111"), Port: 443}, nil, true},
		{"doc ipv6 empty local", &net.UDPAddr{IP: net.ParseIP("2001:db8::1"), Port: 443}, nil, true},

		// 4-in-6 mapped
		{"4in6 rfc1918 same subnet", &net.UDPAddr{IP: net.ParseIP("::ffff:192.168.1.50"), Port: 443}, lan192, true},
		{"4in6 rfc1918 different subnet", &net.UDPAddr{IP: net.ParseIP("::ffff:192.168.1.50"), Port: 443}, lan10, false},
		{"4in6 loopback", &net.UDPAddr{IP: net.ParseIP("::ffff:127.0.0.1"), Port: 443}, nil, true},
		{"4in6 public", &net.UDPAddr{IP: net.ParseIP("::ffff:8.8.8.8"), Port: 443}, nil, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := remoteAddrReachableForMigrate(tc.remote, tc.local); got != tc.want {
				t.Fatalf("remoteAddrReachableForMigrate(%v, %v) = %v, want %v", tc.remote, tc.local, got, tc.want)
			}
		})
	}
}

// TestPreflightSkipUnreachableLANMigrate verifies that when the active direct
// QUIC connection's remote address is a private LAN IP outside the new
// network's local subnets, handleRoamEvent skips AddPath completely (0 extra
// sockets bound), sets rebindNeeded, and immediately triggers ProbeNow().
func TestPreflightSkipUnreachableLANMigrate(t *testing.T) {
	t.Parallel()
	var migrateCalled atomic.Int32
	hedgeStarted := make(chan struct{}, 4)
	h := startRoamRun(t, roamRunOpts{
		initialFP: "wifi-lan",
		subscribe: true,
		customize: func(cfg *Config, h *roamRunHarness) {
			cfg.ActiveMigrateTimeout = 5 * time.Second
			cfg.localAddrsFn = func() []netiface.Addr { return []netiface.Addr{makeLocalAddr("10.0.0.5/24")} }
			cfg.directRemoteAddrFn = func() net.Addr { return &net.UDPAddr{IP: net.ParseIP("192.168.1.50"), Port: 443} }
			cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
				select {
				case hedgeStarted <- struct{}{}:
				default:
				}
				c, s := net.Pipe()
				go func() { _ = h.mgr.Serve(s) }()
				ch <- &winner{kind: "relay", rw: pipeDuplex{c}}
			}
			cfg.onActiveMigrate = func(bool) { migrateCalled.Add(1) }
		},
	})

	h.writeAndWait(t, "init\n", 6*time.Second)
	h.waitSubscribed(t)

	// Blackhole the initial direct socket so ProbeNow's PING gets no PONG and
	// triggers hedged relay recovery immediately.
	if got := h.sockCount(); got != 1 {
		t.Fatalf("initial sockCount = %d, want 1", got)
	}
	h.socket(0).blackhole.Store(true)

	start := time.Now()
	h.fp.Store("cell-10")
	h.netChanges <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "cell-10"}

	select {
	case <-h.roamHandled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for roamHandled")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handleRoamEvent took %s, expected pre-flight skip well under 5s ActiveMigrateTimeout", elapsed)
	}
	if got := migrateCalled.Load(); got != 0 {
		t.Fatalf("onActiveMigrate called %d times, want 0 (pre-flight skip)", got)
	}
	if got := h.sockCount(); got != 1 {
		t.Fatalf("sockCount = %d after pre-flight skip, want 1 (0 extra sockets bound)", got)
	}

	// ProbeNow must have started immediately and recovered via hedged relay
	// well before the 5s ActiveMigrateTimeout.
	select {
	case <-hedgeStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("ProbeNow did not trigger hedged relay immediately after pre-flight skip")
	}
	h.writeAndWait(t, "after\n", 2*time.Second)
	h.stop()
}

// TestNonBlockingPreemptibleActiveMigrate verifies that epoch 1's active
// migrate on a blackholed socket with a long ActiveMigrateTimeout does not
// block probeOnNetworkChange, is immediately cancelled when epoch 2 arrives on
// a healthy socket, frees raceMu for epoch 2 to migrate in 1-RTT, and does not
// poison epoch 2's cooldown or rebindNeeded state.
func TestNonBlockingPreemptibleActiveMigrate(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	var nextBH atomic.Bool
	migrateResults := make(chan bool, 4)
	r, _, ctx := newDirectQUICRunner(t, Config{
		ActiveMigrateTimeout: 5 * time.Second,
		onActiveMigrate:      func(ok bool) { migrateResults <- ok },
	}, "tok-preempt", func() (net.PacketConn, error) {
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		return newTrackingPacketConn(pc, nextBH.Load()), nil
	})
	defer r.cancelActiveMigrate()
	r.pathCtrl.initFP("wifi-1")

	t0 := time.Now()

	// Epoch 1: bind a blackholed socket so path.Probe stalls for 5s unless preempted.
	nextBH.Store(true)
	start1 := time.Now()
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "dead-net",
		at:     t0,
	})
	if elapsed := time.Since(start1); elapsed > 2*time.Second {
		t.Fatalf("epoch 1 handleRoamEvent blocked for %s (want non-blocking, well under 5s timeout)", elapsed)
	}

	// Epoch 2 arrives shortly after on a healthy socket: must preempt epoch 1
	// immediately, release raceMu, and migrate in 1-RTT.
	nextBH.Store(false)
	start2 := time.Now()
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "good-net",
		at:     t0.Add(50 * time.Millisecond),
	})
	if elapsed := time.Since(start2); elapsed > 2*time.Second {
		t.Fatalf("epoch 2 handleRoamEvent took %s (preemption stalled)", elapsed)
	}

	// Collect both migrate results: epoch 1 (false, preempted) and epoch 2 (true).
	var gotFalse, gotTrue bool
	deadline := time.After(4 * time.Second)
	for !(gotFalse && gotTrue) {
		select {
		case ok := <-migrateResults:
			if ok {
				gotTrue = true
			} else {
				gotFalse = true
			}
		case <-deadline:
			t.Fatalf("timed out waiting for migrate results (gotFalse=%v, gotTrue=%v)", gotFalse, gotTrue)
		}
	}

	r.pathCtrl.mu.Lock()
	failStreak := r.pathCtrl.migrateCooldown.failStreak
	lastOutcome := r.pathCtrl.migrateCooldown.lastOutcome
	r.pathCtrl.mu.Unlock()
	if failStreak != 0 || lastOutcome != outcomeSuccess {
		t.Fatalf("migrateCooldown after epoch 2 = {failStreak:%d, lastOutcome:%v}, want {0, outcomeSuccess}", failStreak, lastOutcome)
	}
}

// TestNonBlockingProbeNowOnUDPBlackhole verifies that with a long
// ActiveMigrateTimeout (3s), a roam onto a UDP blackhole calls ProbeNow()
// immediately without waiting 3s, recovering via hedged relay well before
// ActiveMigrateTimeout.
func TestNonBlockingProbeNowOnUDPBlackhole(t *testing.T) {
	t.Parallel()
	h := startRoamRun(t, roamRunOpts{
		initialFP: "wifi-1",
		subscribe: true,
		customize: func(cfg *Config, h *roamRunHarness) {
			cfg.ActiveMigrateTimeout = 8 * time.Second
			cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
				c, s := net.Pipe()
				go func() { _ = h.mgr.Serve(s) }()
				ch <- &winner{kind: "relay", rw: pipeDuplex{c}}
			}
		},
	})

	h.writeAndWait(t, "init\n", 6*time.Second)
	h.waitSubscribed(t)

	// Blackhole both the existing socket and the upcoming migration socket.
	h.socket(0).blackhole.Store(true)
	h.nextBH.Store(true)

	start := time.Now()
	h.fp.Store("udp-blackhole")
	h.netChanges <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "udp-blackhole"}

	select {
	case <-h.roamHandled:
	case <-time.After(2 * time.Second):
		t.Fatal("handleRoamEvent blocked on ActiveMigrateTimeout")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("handleRoamEvent took %s, expected non-blocking", elapsed)
	}

	// Session must recover via hedged relay well before the 8s ActiveMigrateTimeout.
	h.writeAndWait(t, "hedged\n", 5*time.Second)
	if elapsed := time.Since(start); elapsed >= 5*time.Second {
		t.Fatalf("hedged recovery took %s, expected well under 8s ActiveMigrateTimeout", elapsed)
	}

	h.stop()
}

// TestCancelStaleRedialOnNewRoamEpoch verifies O2: when redialWithReason is
// stuck on a dead network (in fastRedial(dctx), learn(dctx), or
// raceRedial(dctx, p)), an offline transition (ev.fp == "") does NOT cancel
// it, whereas a new non-empty roamEpoch immediately cancels dctx so
// resume.Client.Run wakes without waiting for backoff and succeeds on the new
// network with a fresh UDP socket.
func TestCancelStaleRedialOnNewRoamEpoch(t *testing.T) {
	t.Parallel()

	for _, stuckIn := range []string{"fastRedial", "learn", "raceRedial"} {
		t.Run(stuckIn, func(t *testing.T) {
			t.Parallel()
			var (
				learnCalls      atomic.Int32
				redialArmed     atomic.Bool
				stuckCtx        atomic.Pointer[context.Context]
				enteredStuck    = make(chan struct{}, 2)
				stuckCancelled  = make(chan struct{})
				stuckCancelOnce sync.Once
				allowGood       atomic.Bool
			)

			h := startRoamRun(t, roamRunOpts{
				initialFP: "wifi-1",
				subscribe: true,
				customize: func(cfg *Config, h *roamRunHarness) {
					cfg.HeadStart = 50 * time.Millisecond
					baseLearn := resumePeerSeam(h.key, h.node.Port, true)
					cfg.learnPeer = func(ctx context.Context) (peer, error) {
						n := learnCalls.Add(1)
						if n == 1 || allowGood.Load() {
							return baseLearn(ctx)
						}
						if stuckIn == "learn" {
							c := ctx
							stuckCtx.Store(&c)
							select {
							case enteredStuck <- struct{}{}:
							default:
							}
							<-ctx.Done()
							stuckCancelOnce.Do(func() { close(stuckCancelled) })
							return peer{}, ctx.Err()
						}
						// stuckIn == "raceRedial": return an unreachable candidate so
						// raceRedial enters startRelayFn and blocks there until dctx is cancelled.
						return peer{
							cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 1}},
							hostPub: h.key.Public().(ed25519.PublicKey),
							resume:  true,
						}, nil
					}
					cfg.startRelayFn = func(ctx context.Context, _ chan<- *winner) {
						// Check redialArmed before ctx.Err(): the initial Dial's raceCtx is
						// cancelled before Dial returns (and therefore before redialArmed is
						// set), so any initial-Dial escalation goroutine that fired past
						// HeadStart under load sees !redialArmed or ctx.Err() != nil and
						// exits without latching stuckCtx / enteredStuck.
						if !redialArmed.Load() || ctx.Err() != nil || allowGood.Load() {
							return
						}
						if stuckIn == "fastRedial" || (stuckIn == "raceRedial" && learnCalls.Load() >= 2) {
							c := ctx
							stuckCtx.Store(&c)
							select {
							case enteredStuck <- struct{}{}:
							default:
							}
							<-ctx.Done()
							stuckCancelOnce.Do(func() { close(stuckCancelled) })
							return
						}
					}
				},
			})

			h.writeAndWait(t, "init\n", 6*time.Second)
			h.waitSubscribed(t)

			// Arm the stuck hooks only after the initial connection is live, then
			// drop the direct connection so resume.Client enters redialWithReason
			// and blocks on the dead network.
			redialArmed.Store(true)
			h.closeNodeConns()

			select {
			case <-enteredStuck:
			case <-time.After(4 * time.Second):
				t.Fatalf("timed out waiting for redialWithReason to enter stuck %s", stuckIn)
			}
			wantLearns := int32(2)
			if stuckIn == "fastRedial" {
				wantLearns = 1
			}
			if got := learnCalls.Load(); got != wantLearns {
				t.Fatalf("learnCalls on entering stuck %s = %d, want %d", stuckIn, got, wantLearns)
			}

			socksBeforeRoam := h.sockNum.Load()

			// Offline transition (fp == "") must NOT cancel the in-flight redial.
			h.fp.Store("")
			h.netChanges <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: ""}
			select {
			case <-h.roamHandled:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for offline roamHandled")
			}
			// handleRoamEvent cancels redial synchronously before signaling roamHandled,
			// so checking the stuck redial context directly is deterministic.
			if pctx := stuckCtx.Load(); pctx == nil || (*pctx).Err() != nil {
				var err error
				if pctx != nil {
					err = (*pctx).Err()
				}
				t.Fatalf("offline transition (fp == \"\") unexpectedly cancelled redial context in %s: %v", stuckIn, err)
			}
			select {
			case <-stuckCancelled:
				t.Fatalf("offline transition (fp == \"\") unexpectedly cancelled redial in %s", stuckIn)
			default:
			}

			// New non-empty roamEpoch must immediately cancel the stale redial,
			// wake resume.Client without backoff, rebind a fresh UDP socket, and recover.
			allowGood.Store(true)
			startRecover := time.Now()
			h.fp.Store("cell-1")
			h.netChanges <- link.NetChange{Reason: link.NetChangeIface, Fingerprint: "cell-1"}
			select {
			case <-h.roamHandled:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for online roamHandled")
			}

			h.writeAndWait(t, "recovered\n", 4*time.Second)
			select {
			case <-stuckCancelled:
			case <-time.After(2 * time.Second):
				t.Fatalf("stale redial in %s was not cancelled by new roamEpoch", stuckIn)
			}
			if got := h.sockNum.Load(); got <= socksBeforeRoam {
				t.Fatalf("sockCount = %d after new roamEpoch, want > %d (fresh UDP socket)", got, socksBeforeRoam)
			}
			if elapsed := time.Since(startRecover); elapsed > 4*time.Second {
				t.Fatalf("recovery after new roamEpoch took %s (expected wakeup without backoff)", elapsed)
			}

			h.stop()
		})
	}
}

// TestActiveMigrateAbortsWhenHedgeFallbackCommitsMidProbe verifies that if
// commitHedgeFallback transitions the session from pathDirect to pathRelay and
// clears activeDirect while startActiveMigrate's path.Probe is in flight (and
// before the old qconn is closed), the migration goroutine aborts cleanly
// without calling path.Switch, without overwriting r.health.conn, without
// setting lastDirectAt/migrateCooldown on pathRelay, and reports ok=false.
func TestActiveMigrateAbortsWhenHedgeFallbackCommitsMidProbe(t *testing.T) {
	t.Parallel()
	gate := make(chan struct{})
	probeSent := make(chan struct{}, 1)
	var sockNum atomic.Int32
	migrateDone := make(chan bool, 2)
	r, _, ctx := newDirectQUICRunner(t, Config{
		ActiveMigrateTimeout:  3 * time.Second,
		ActiveMigrateCooldown: 5 * time.Second,
		onActiveMigrate:       func(ok bool) { migrateDone <- ok },
	}, "tok-hedge-race", func() (net.PacketConn, error) {
		n := sockNum.Add(1)
		pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			return nil, err
		}
		if n == 2 {
			return &gatedPacketConn{PacketConn: pc, gate: gate, onWrite: probeSent}, nil
		}
		return pc, nil
	})
	r.pathCtrl.initFP("wifi-1")

	cl, _ := loopbackResumeClient(t)
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-1",
		at:     time.Now(),
	})

	// Wait until socket #2 has sent its PATH_CHALLENGE and is waiting on gate.
	select {
	case <-probeSent:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for active migrate probe packet on socket #2")
	}

	// Simulate commitHedgeFallback committing a relay transport BEFORE qconn is closed.
	r.commitHedgeFallback(&winner{kind: "relay", rw: nopDuplex{}})

	// Now unblock socket #2 so path.Probe completes with err == nil.
	close(gate)

	select {
	case ok := <-migrateDone:
		if ok {
			t.Fatal("startActiveMigrate reported ok=true after commitHedgeFallback superseded direct path")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for startActiveMigrate to finish")
	}

	if got := r.currentTier(); got != pathRelay {
		t.Fatalf("tier = %s, want pathRelay", got)
	}
	r.health.mu.Lock()
	hconn := r.health.qconn
	r.health.mu.Unlock()
	if hconn != nil {
		t.Fatal("r.health.qconn was overwritten with superseded qconn while on pathRelay")
	}
	if !r.pathCtrl.directSince().IsZero() {
		t.Fatalf("lastDirectAt = %v, want zero while on pathRelay", r.pathCtrl.directSince())
	}
	if r.inActiveMigrateCooldown() {
		t.Fatal("migrateCooldown was activated on pathRelay by superseded migration")
	}
}

type gatedPacketConn struct {
	net.PacketConn
	gate    <-chan struct{}
	onWrite chan<- struct{}
}

func (c *gatedPacketConn) WriteTo(p []byte, addr net.Addr) (int, error) {
	select {
	case c.onWrite <- struct{}{}:
	default:
	}
	return c.PacketConn.WriteTo(p, addr)
}

func (c *gatedPacketConn) ReadFrom(p []byte) (int, net.Addr, error) {
	<-c.gate
	return c.PacketConn.ReadFrom(p)
}

type roamPoolEvent struct {
	kind string
	at   time.Time
}

type roamPoolRecordingTransport struct {
	*stubRelayTransport
	now    func() time.Time
	probed chan struct{}
	mu     sync.Mutex
	events []roamPoolEvent
}

func newRoamPoolRecordingTransport(now func() time.Time, probed chan struct{}) *roamPoolRecordingTransport {
	t := &roamPoolRecordingTransport{now: now, probed: probed}
	t.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return prPunch{}, nil
		},
		RetireStalePoolFn: func(before time.Time) {
			t.mu.Lock()
			t.events = append(t.events, roamPoolEvent{kind: "retire", at: before})
			t.mu.Unlock()
		},
		DialRelayFn: func(context.Context) (duplex, error) {
			t.mu.Lock()
			t.events = append(t.events, roamPoolEvent{kind: "dial", at: t.now()})
			t.mu.Unlock()
			return nopDuplex{}, nil
		},
	}
	return t
}

func (t *roamPoolRecordingTransport) recordProbe() {
	t.mu.Lock()
	t.events = append(t.events, roamPoolEvent{kind: "probe", at: t.now()})
	t.mu.Unlock()
	select {
	case t.probed <- struct{}{}:
	default:
	}
}

func (t *roamPoolRecordingTransport) snapshot() []roamPoolEvent {
	t.mu.Lock()
	defer t.mu.Unlock()
	out := make([]roamPoolEvent, len(t.events))
	copy(out, t.events)
	return out
}

// TestReasonIfaceRoamRetiresRelayPoolBeforeHedgeDial verifies that an
// interface roam (link.NetChangeIface) retires the cached relay pool strictly
// before calling ProbeNow (and therefore before ProbeNow's hedged dial dials),
// while a same-network Probe trigger fires ProbeNow without retiring the pool.
func TestReasonIfaceRoamRetiresRelayPoolBeforeHedgeDial(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var fp atomic.Value
	fp.Store("pre-roam")
	subscribed := make(chan struct{})
	var subOnce sync.Once
	// seeded closes on probeOnNetworkChange's first startup fingerprint read
	// (resume_runner.go:31), so waiting on it before fp.Store("post-roam")
	// guarantees initFP latches "pre-roam" regardless of goroutine scheduling.
	seeded := make(chan struct{})
	var seededOnce sync.Once
	netChanges := make(chan link.NetChange)
	netProbe := make(chan struct{})
	tr := newRoamPoolRecordingTransport(clock.Now, make(chan struct{}, 8))
	cl, _ := loopbackResumeClientWithConfig(t, 0, func(cfg *resume.Config) {
		cfg.OnProbe = tr.recordProbe
	})
	handled := make(chan struct{}, 8)
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Probe:  netProbe,
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			subOnce.Do(func() { close(subscribed) })
			return netChanges, func() {}
		},
		onRoamHandled: func() { handled <- struct{}{} },
	}, tr)
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.snapshotFn = func() string {
		v := fp.Load().(string)
		seededOnce.Do(func() { close(seeded) })
		return v
	}
	r.setPathTier(pathRelay)

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()
	done1 := make(chan struct{})
	go func() {
		defer close(done1)
		r.probeOnNetworkChange(ctx1, cl)
	}()
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}
	select {
	case <-seeded:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to snapshot initial fingerprint")
	}

	roamAt := clock.Now()
	fp.Store("post-roam")
	select {
	case netChanges <- link.NetChange{Reason: link.NetChangeIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface")
	}
	select {
	case <-tr.probed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ProbeNow after ReasonIface")
	}
	select {
	case <-r.upgradeKick:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReasonIface handleChange to finish")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ReasonIface onRoamHandled")
	}
	cancel1()
	select {
	case <-done1:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out stopping probeOnNetworkChange after ReasonIface")
	}

	got := tr.snapshot()
	if len(got) != 2 || got[0].kind != "retire" || got[1].kind != "probe" {
		t.Fatalf("events after ReasonIface = %+v, want [retire, probe]", got)
	}
	if got[0].at.IsZero() || got[0].at.Before(roamAt) {
		t.Fatalf("RetireStalePool cutoff = %v, want non-zero and >= %v", got[0].at, roamAt)
	}

	// A following hedged dial must see the pool already retired.
	conn, _, err := r.hedgeDial(context.Background())
	if err != nil {
		t.Fatalf("hedgeDial: %v", err)
	}
	defer conn.Close()

	got = tr.snapshot()
	if len(got) != 3 || got[0].kind != "retire" || got[1].kind != "probe" || got[2].kind != "dial" {
		t.Fatalf("events after hedgeDial = %+v, want [retire, probe, dial]", got)
	}

	// A same-network Probe trigger (after the debounce window) must fire
	// ProbeNow without retiring the pool and without repeating kickUpgrade.
	clock.Advance(probeDebounceWindow + 50*time.Millisecond)
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		r.probeOnNetworkChange(ctx2, cl)
	}()

	select {
	case netProbe <- struct{}{}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending same-network probe")
	}
	select {
	case <-tr.probed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ProbeNow after same-network probe")
	}
	select {
	case <-handled:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for same-network probe handleRoamEvent to finish")
	}
	select {
	case <-r.upgradeKick:
		t.Fatal("same-network probe unexpectedly re-fired upgradeKick in the same epoch")
	default:
	}
	cancel2()
	select {
	case <-done2:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out stopping probeOnNetworkChange after same-network probe")
	}

	got = tr.snapshot()
	if len(got) != 4 || got[0].kind != "retire" || got[1].kind != "probe" || got[2].kind != "dial" || got[3].kind != "probe" {
		t.Fatalf("events after same-network probe = %+v, want [retire, probe, dial, probe] (no extra retire)", got)
	}
}

// TestReasonIfaceRoamBeatsMigrateCooldown verifies that a genuine interface
// change (link.NetChangeIface) bypasses DefaultActiveMigrateCooldown and triggers
// active QUIC connection migration even when lastDirectChange is within the 5s
// cooldown window.
func TestReasonIfaceRoamBeatsMigrateCooldown(t *testing.T) {
	t.Parallel()
	h := startRoamRun(t, roamRunOpts{useFakeClock: true, subscribe: true})

	h.writeAndWait(t, "init\n", 6*time.Second)
	h.waitSubscribed(t)

	// Well within DefaultActiveMigrateCooldown (5s): a genuine ReasonIface roam
	// must still reach tryActiveMigrate and migrate onto a fresh UDP socket.
	h.clock.Advance(1 * time.Second)
	h.fp.Store("post-roam")
	select {
	case h.netChanges <- link.NetChange{Reason: link.NetChangeIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface change")
	}

	select {
	case ok := <-h.migrateDone:
		if !ok {
			t.Fatal("active migrate on ReasonIface returned ok=false, want true")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for active migrate on ReasonIface during cooldown")
	}
	if got := h.sockCount(); got != 2 {
		t.Fatalf("socket count = %d after ReasonIface migrate, want 2", got)
	}

	h.writeAndWait(t, "after\n", 6*time.Second)
	h.stop()
}

// TestRoamOnBothSourcesMigratesOnce verifies that when netmon delivers a
// ReasonIface roam and the caller's Probe channel fires immediately after for
// the same roam, coalescing drops the duplicate Probe so only one active
// migration runs (with ActiveMigrateCooldown disabled so cooldown cannot mask
// duplication).
func TestRoamOnBothSourcesMigratesOnce(t *testing.T) {
	t.Parallel()
	h := startRoamRun(t, roamRunOpts{
		useFakeClock: true,
		subscribe:    true,
		customize: func(cfg *Config, h *roamRunHarness) {
			cfg.ActiveMigrateCooldown = -1
			cfg.onActiveMigrate = func(ok bool) {
				// A handling pass outlives activeChangeCoalesceWindow: advancing
				// the clock here verifies the coalesce window is measured from
				// completion rather than start of handling.
				h.clock.Advance(200 * time.Millisecond)
				h.migrateDone <- ok
			}
		},
	})

	h.writeAndWait(t, "init\n", 6*time.Second)
	h.waitSubscribed(t)

	h.clock.Advance(1 * time.Second)
	h.fp.Store("post-roam")
	select {
	case h.netChanges <- link.NetChange{Reason: link.NetChangeIface}:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out sending ReasonIface change")
	}
	select {
	case ok := <-h.migrateDone:
		if !ok {
			t.Fatal("first active migrate returned ok=false, want true")
		}
	case <-time.After(4 * time.Second):
		t.Fatal("timed out waiting for first active migrate")
	}

	// Same roam reported on Probe while/just after that slow netmon handling:
	// even though handling took 200ms (> activeChangeCoalesceWindow), the
	// paired Probe must still be coalesced. Send a second Probe on the
	// unbuffered channel to prove the first Probe was consumed and returned
	// from handle before we assert.
	h.clock.Advance(2 * time.Millisecond)
	for i := 0; i < 2; i++ {
		select {
		case h.probeCh <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending coalesced probe %d", i+1)
		}
	}

	select {
	case ok := <-h.migrateDone:
		t.Fatalf("unexpected second active migrate from coalesced Probe (ok=%v)", ok)
	default:
	}
	if got := h.sockCount(); got != 2 {
		t.Fatalf("socket count = %d, want 2 (exactly one migration)", got)
	}

	h.writeAndWait(t, "after\n", 6*time.Second)
	h.stop()
}

// TestReasonIfaceRoamClearsHedgeHoldAcrossRoams verifies that a genuine
// interface change (link.NetChangeIface) resets hedgeStreak and hedgeHoldUntil
// so a hedged fallback caused by one roam is not counted against a subsequent
// roam ~30s later.
func TestReasonIfaceRoamClearsHedgeHoldAcrossRoams(t *testing.T) {
	t.Parallel()
	cl, _ := loopbackResumeClient(t)

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	netChanges := make(chan link.NetChange)
	netProbe := make(chan struct{})
	subscribed := make(chan struct{})
	var subOnce sync.Once
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Probe:  netProbe,
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			subOnce.Do(func() { close(subscribed) })
			return netChanges, func() {}
		},
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		},
	}, &stubRelayTransport{})
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	var curFP atomic.Value
	curFP.Store("pre-roam")
	r.snapshotFn = func() string { return curFP.Load().(string) }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go r.probeOnNetworkChange(ctx, cl)
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}

	for i := 0; i < 2; i++ {
		if i > 0 {
			clock.Advance(30 * time.Second)
		}
		curFP.Store(fmt.Sprintf("roam-%d", i+1))
		r.setPathTier(pathDirect)
		r.pathCtrl.setDirectSince(clock.Now())

		select {
		case netChanges <- link.NetChange{Reason: link.NetChangeIface}:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: timed out sending ReasonIface", i+1)
		}
		// Synchronize on the unbuffered Probe channel so ReasonIface is
		// guaranteed to have completed handleChange before we advance the clock.
		select {
		case netProbe <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatalf("iteration %d: timed out synchronizing probe", i+1)
		}

		clock.Advance(2 * time.Second)
		conn, commit, err := r.hedgeDial(ctx)
		if err != nil {
			t.Fatalf("iteration %d: hedgeDial: %v", i+1, err)
		}
		defer conn.Close()
		commit()
	}

	if rem := r.hedgeHoldRemaining(); rem != 0 {
		t.Fatalf("hedgeHoldRemaining after second roam fallback = %s, want 0", rem)
	}
}

// TestB6InvalidateNAT64OnNewEpoch verifies that handleRoamEvent calls
// netiface.InvalidateNAT64 on dec.newEpoch == true and does NOT call it on
// same-epoch events.
func TestB6InvalidateNAT64OnNewEpoch(t *testing.T) {
	t.Parallel()
	t0 := time.Unix(1_700_000_000, 0)
	cl, _ := loopbackResumeClient(t)

	var invalidations atomic.Int32
	r := newPeerRelayRunner(t, Config{Target: "x"}, &stubRelayTransport{})
	r.invalidateNAT64 = func() { invalidations.Add(1) }
	r.setPathTier(pathRelay)
	r.pathCtrl.initFP("wifi-1")

	ctx := context.Background()
	// Same-epoch event: must NOT invalidate NAT64.
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceProbe,
		fp:     "wifi-1",
		at:     t0,
	})
	if got := invalidations.Load(); got != 0 {
		t.Fatalf("NAT64 invalidations on same-epoch = %d, want 0", got)
	}

	// New-epoch roam: MUST invalidate NAT64.
	r.handleRoamEvent(ctx, cl, roamEvent{
		source: roamSourceNetmon,
		kind:   link.NetChangeIface,
		fp:     "cell-1",
		at:     t0.Add(time.Second),
	})
	if got := invalidations.Load(); got != 1 {
		t.Fatalf("NAT64 invalidations on new-epoch = %d, want 1", got)
	}
}

// TestB7ColdStartWindowRoamDetection verifies that initFP detects a fingerprint
// change occurring between startup (before initUDP) and probeOnNetworkChange,
// and that probeOnNetworkChange immediately dispatches a roamEvent after
// subscribing to netmon.
func TestB7ColdStartWindowRoamDetection(t *testing.T) {
	t.Parallel()

	// Unit check on pathController.initFP.
	var pc pathController
	if pc.initFP("wifi-1") {
		t.Fatal("first initFP returned true, want false")
	}
	if pc.initFP("wifi-1") {
		t.Fatal("same-FP initFP returned true, want false")
	}
	if !pc.initFP("cell-1") {
		t.Fatal("changed-FP initFP returned false, want true")
	}

	// Runner-level check: seed baseline FP as run() does, roam before
	// probeOnNetworkChange starts, and verify subscribe runs BEFORE
	// handleRoamEvent fires for the cold-start roam.
	cl, _ := loopbackResumeClient(t)
	tr := &stubRelayTransport{}
	var fp atomic.Value
	fp.Store("wifi-1")

	var subscribed atomic.Bool
	handled := make(chan bool, 2)
	r := newPeerRelayRunner(t, Config{
		Target: "x",
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			subscribed.Store(true)
			return make(chan link.NetChange), func() {}
		},
		onRoamHandled: func() {
			handled <- subscribed.Load()
		},
	}, tr)
	r.snapshotFn = func() string { return fp.Load().(string) }
	r.setPathTier(pathRelay)

	// Cold-start baseline seeded before initUDP.
	if r.pathCtrl.initFP(r.snapshotFP()) {
		t.Fatal("initial initFP unexpectedly reported change")
	}
	// Roam occurs during cold start before probeOnNetworkChange starts.
	fp.Store("cell-1")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.probeOnNetworkChange(ctx, cl)
	}()

	select {
	case wasSubscribed := <-handled:
		if !wasSubscribed {
			t.Fatal("handleRoamEvent fired before netmon Subscribe")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("probeOnNetworkChange did not detect cold-start roam")
	}
	if got := tr.Retires.Load(); got != 1 {
		t.Fatalf("stalePoolRetires = %d, want 1", got)
	}
	if ep := r.pathCtrl.currentRoamEpoch(); ep != 1 {
		t.Fatalf("roamEpoch = %d, want 1", ep)
	}

	cancel()
	<-done
}

type roamArrivalOrder string

const (
	orderNetmonFirst roamArrivalOrder = "netmon-first"
	orderProbeFirst  roamArrivalOrder = "probe-first"
)

type roamScenario string

const (
	scenarioSingleRoam      roamScenario = "single-roam"
	scenarioSecondRoam1800  roamScenario = "second-roam-1.8s"
	scenarioSameNetworkWake roamScenario = "same-network-wake"
)

type roamMatrixCounts struct {
	migrateCalls       int32
	stalePoolRetires   int32
	hedgeHoldCleared   bool
	degradeHoldCleared bool
	freshSockets       int32
}

func runRoamMatrixCase(t *testing.T, tier pathTier, scenario roamScenario, order roamArrivalOrder) roamMatrixCounts {
	t.Helper()

	clock := newFakeClock(time.Unix(1_700_000_000, 0))
	var fp atomic.Value
	fp.Store("net-0")
	snapshotFn := func() string { return fp.Load().(string) }

	var (
		migrateCalls atomic.Int32
		freshSockets atomic.Int32
	)
	newSocket := func() (net.PacketConn, error) {
		freshSockets.Add(1)
		return net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	}

	netChanges := make(chan link.NetChange)
	netProbe := make(chan struct{})
	subscribed := make(chan struct{})
	var subOnce sync.Once
	handled := make(chan struct{}, 16)
	probeRan := make(chan struct{}, 16)

	tr := &stubRelayTransport{}
	cl, _ := loopbackResumeClient(t)

	r := newPeerRelayRunner(t, Config{
		Target:           "x",
		DisablePeerRelay: tier == pathRelay,
		HeadStart:        10 * time.Millisecond,
		PeerRelayWindow:  30 * time.Millisecond,
		UpgradeDelay:     10 * time.Millisecond,
		UpgradeWindow:    150 * time.Millisecond,
		UpgradeCooldown:  30 * time.Second,
		Probe:            netProbe,
		Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
			subOnce.Do(func() { close(subscribed) })
			return netChanges, func() {}
		},
		newSocket:  newSocket,
		snapshotFn: snapshotFn,
		startRelayFn: func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		},
		onActiveMigrate: func(bool) { migrateCalls.Add(1) },
		onRoamHandled:   func() { handled <- struct{}{} },
	}, tr)
	r.udpTransport.newSocket = newSocket
	r.now = clock.Now
	r.newTimer = clock.NewTimer
	r.snapshotFn = snapshotFn
	// Seed the baseline fingerprint synchronously before starting
	// probeOnNetworkChange: subscribed closes inside Subscribe before initFP
	// runs, so without this the test can mutate fp to "net-1" first, causing
	// initFP to seed "net-1", classify the first roam as same-FP, and leave
	// directDegradeHold uncleared.
	r.pathCtrl.initFP(r.snapshotFP())
	r.cfg.learnPeer = func(context.Context) (peer, error) {
		select {
		case probeRan <- struct{}{}:
		default:
		}
		return peer{}, errors.New("no direct")
	}

	// Arm a 30s hedge hold (streak 2) so every cell can observe whether the
	// scenario decays/preserves or clears the hold.
	for i := 0; i < 2; i++ {
		r.setPathTier(pathDirect)
		r.pathCtrl.setDirectSince(clock.Now())
		clock.Advance(2 * time.Second)
		conn, commit, err := r.hedgeDial(context.Background())
		if err != nil {
			t.Fatalf("hedgeDial %d: %v", i+1, err)
		}
		defer conn.Close()
		commit()
	}
	if rem := r.hedgeHoldRemaining(); rem != 30*time.Second {
		t.Fatalf("initial hedgeHoldRemaining = %s, want 30s", rem)
	}
	select {
	case <-r.upgradeKick:
	default:
	}

	r.setPathTier(tier)
	if tier == pathDirect {
		r.pathCtrl.setDirectSince(clock.Now())
	} else {
		// Also arm a 30s direct-degrade hold so every non-direct cell verifies
		// that a genuine roam clears directDegradeHoldRemaining while a
		// same-network wake preserves it.
		r.markDirectDegraded(directDegradeInfo{rtt: 600 * time.Millisecond})
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var upgradeDone chan struct{}
	if tier != pathDirect {
		upgradeDone = make(chan struct{})
		go func() {
			defer close(upgradeDone)
			r.upgradeLoop(ctx, cl)
		}()
		// Advance past UpgradeDelay so upgradeLoop parks on the 30s hedge hold.
		clock.WaitForDuration(t, 10*time.Millisecond)
		clock.Advance(10 * time.Millisecond)
		clock.WaitForDuration(t, 30*time.Second-10*time.Millisecond)
	}

	probeDone := make(chan struct{})
	go func() {
		defer close(probeDone)
		r.probeOnNetworkChange(ctx, cl)
	}()
	select {
	case <-subscribed:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to subscribe")
	}

	waitHandled := func() {
		select {
		case <-handled:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for handleRoamEvent to finish")
		}
	}
	sendNetmon := func(reason link.NetChangeReason, curFP string) {
		select {
		case netChanges <- link.NetChange{Reason: reason, Fingerprint: curFP}:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out sending netmon %q", reason)
		}
		waitHandled()
	}
	sendProbe := func() {
		select {
		case netProbe <- struct{}{}:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out sending Probe")
		}
		waitHandled()
	}
	deliverPair := func(reason link.NetChangeReason, curFP string) {
		switch order {
		case orderNetmonFirst:
			sendNetmon(reason, curFP)
			clock.Advance(20 * time.Millisecond)
			sendProbe()
		case orderProbeFirst:
			sendProbe()
			clock.Advance(20 * time.Millisecond)
			sendNetmon(reason, curFP)
		default:
			t.Fatalf("unknown order %q", order)
		}
	}
	waitUpgradeProbe := func() {
		if tier == pathDirect {
			return
		}
		select {
		case <-probeRan:
		case <-time.After(3 * time.Second):
			t.Fatalf("upgradeLoop did not run probe on tier %s", tier)
		}
	}

	finishFirstRoamHold := func() {
		if tier != pathDirect {
			if rem := r.directDegradeHoldRemaining(30 * time.Second); rem != 0 {
				t.Fatalf("tier %s order %s: directDegradeHoldRemaining after roam = %s, want 0", tier, order, rem)
			}
			select {
			case <-probeRan:
				t.Fatalf("tier %s order %s: upgradeLoop probed immediately despite preserved hedge hold", tier, order)
			default:
			}
		}
		wantRem := 15*time.Second - 20*time.Millisecond
		if rem := r.hedgeHoldRemaining(); rem != wantRem {
			t.Fatalf("tier %s order %s: hedgeHoldRemaining after 10s roam = %s, want %s", tier, order, rem, wantRem)
		}
		if tier != pathDirect {
			clock.WaitForDurationRange(t, 14*time.Second, 15*time.Second)
		}
		clock.Advance(15 * time.Second)
		waitUpgradeProbe()
	}

	switch scenario {
	case scenarioSingleRoam:
		// Advance past DefaultActiveMigrateCooldown (5s) while staying inside
		// the 30s hedge hold. A newEpoch decays the remaining ~20s hold down
		// to upgradeCooldown/2 (15s) instead of blindly wiping short-cycle
		// protection; once those 15s elapse, upgradeLoop probes cleanly.
		clock.Advance(10 * time.Second)
		fp.Store("net-1")
		deliverPair(link.NetChangeIface, "net-1")
		finishFirstRoamHold()

	case scenarioSecondRoam1800:
		clock.Advance(10 * time.Second)
		fp.Store("net-1")
		deliverPair(link.NetChangeIface, "net-1")
		finishFirstRoamHold()

		// A second genuine roam 1.8s later (inside DefaultActiveMigrateCooldown
		// if a migration just happened, and after the decayed hold elapsed):
		// must bump a second epoch and run a second action immediately.
		clock.Advance(1800 * time.Millisecond)
		fp.Store("net-2")
		deliverPair(link.NetChangeIface, "net-2")
		waitUpgradeProbe()

	case scenarioSameNetworkWake:
		// Within DefaultActiveMigrateCooldown (5s) and same fingerprint ("net-0"):
		// no epoch bump, no invalidation, no migration, no temp-socket probe,
		// and full ~29s hedge + direct-degrade holds preserved.
		clock.Advance(1 * time.Second)
		deliverPair(link.NetChangeWake, "net-0")
		if tier != pathDirect {
			if rem := r.directDegradeHoldRemaining(30 * time.Second); rem <= 0 {
				t.Fatalf("tier %s order %s: directDegradeHoldRemaining after same-network wake = %s, want > 0", tier, order, rem)
			}
		}

	default:
		t.Fatalf("unknown scenario %q", scenario)
	}

	cancel()
	select {
	case <-probeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probeOnNetworkChange to exit")
	}
	if upgradeDone != nil {
		select {
		case <-upgradeDone:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for upgradeLoop to exit")
		}
	}

	return roamMatrixCounts{
		migrateCalls:       migrateCalls.Load(),
		stalePoolRetires:   tr.Retires.Load(),
		hedgeHoldCleared:   r.hedgeHoldRemaining() == 0,
		degradeHoldCleared: r.directDegradeHoldRemaining(30*time.Second) == 0,
		freshSockets:       freshSockets.Load(),
	}
}

// TestRoamEpochMatrix verifies that one roam produces identical decisions and
// counters regardless of whether netmon or the caller's Probe arrives first,
// across all three path tiers (direct, peer-relay, relay) and three scenarios
// (single roam, second roam 1.8s later, same-network wake).
func TestRoamEpochMatrix(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		tier     pathTier
		scenario roamScenario
		want     roamMatrixCounts
	}{
		{
			name:     "direct/single-roam",
			tier:     pathDirect,
			scenario: scenarioSingleRoam,
			want: roamMatrixCounts{
				migrateCalls:       1,
				stalePoolRetires:   1,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				freshSockets:       0,
			},
		},
		{
			name:     "direct/second-roam-1.8s",
			tier:     pathDirect,
			scenario: scenarioSecondRoam1800,
			want: roamMatrixCounts{
				migrateCalls:       2,
				stalePoolRetires:   2,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				freshSockets:       0,
			},
		},
		{
			name:     "direct/same-network-wake",
			tier:     pathDirect,
			scenario: scenarioSameNetworkWake,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   1,
				hedgeHoldCleared:   false,
				degradeHoldCleared: true,
				freshSockets:       0,
			},
		},
		{
			name:     "peer-relay/single-roam",
			tier:     pathPeerRelay,
			scenario: scenarioSingleRoam,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   1,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				freshSockets:       1,
			},
		},
		{
			name:     "peer-relay/second-roam-1.8s",
			tier:     pathPeerRelay,
			scenario: scenarioSecondRoam1800,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   2,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				freshSockets:       2,
			},
		},
		{
			name:     "peer-relay/same-network-wake",
			tier:     pathPeerRelay,
			scenario: scenarioSameNetworkWake,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   1,
				hedgeHoldCleared:   false,
				degradeHoldCleared: false,
				freshSockets:       0,
			},
		},
		{
			name:     "relay/single-roam",
			tier:     pathRelay,
			scenario: scenarioSingleRoam,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   1,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				freshSockets:       1,
			},
		},
		{
			name:     "relay/second-roam-1.8s",
			tier:     pathRelay,
			scenario: scenarioSecondRoam1800,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   2,
				hedgeHoldCleared:   true,
				degradeHoldCleared: true,
				freshSockets:       2,
			},
		},
		{
			name:     "relay/same-network-wake",
			tier:     pathRelay,
			scenario: scenarioSameNetworkWake,
			want: roamMatrixCounts{
				migrateCalls:       0,
				stalePoolRetires:   1,
				hedgeHoldCleared:   false,
				degradeHoldCleared: false,
				freshSockets:       0,
			},
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gotNetmonFirst := runRoamMatrixCase(t, tc.tier, tc.scenario, orderNetmonFirst)
			gotProbeFirst := runRoamMatrixCase(t, tc.tier, tc.scenario, orderProbeFirst)

			if gotNetmonFirst != tc.want {
				t.Errorf("netmon-first = %+v, want %+v", gotNetmonFirst, tc.want)
			}
			if gotProbeFirst != tc.want {
				t.Errorf("probe-first  = %+v, want %+v", gotProbeFirst, tc.want)
			}
			if gotNetmonFirst != gotProbeFirst {
				t.Errorf("order-dependence detected: netmon-first=%+v != probe-first=%+v", gotNetmonFirst, gotProbeFirst)
			}
		})
	}
}

func TestRoamNonDirectDefersKickUpgradeUntilProbeAlive(t *testing.T) {
	t.Parallel()

	for _, tier := range []pathTier{pathRelay, pathPeerRelay} {
		t.Run(tier.String(), func(t *testing.T) {
			t.Parallel()

			t.Run("BlackholedLinkDoesNotKickUpgrade", func(t *testing.T) {
				t.Parallel()
				mgr := resume.NewManager(resume.ServerDefaults())
				t.Cleanup(func() { _ = mgr.Close() })
				echoAndOwn(mgr, "")

				var (
					mu       sync.Mutex
					firstTr  *blackholeDuplex
					dialN    atomic.Int32
					detached = make(chan struct{}, 1)
				)
				cfg := resume.ClientDefaults()
				cfg.PingInterval = time.Hour
				cfg.DeadTimeout = time.Hour
				cfg.ProbeTimeout = 150 * time.Millisecond
				cfg.HedgeDelay = -1
				cfg.Backoff = []time.Duration{5 * time.Second}

				cl, err := resume.NewClient(func() (net.Conn, error) {
					if dialN.Add(1) > 1 {
						return nil, context.DeadlineExceeded
					}
					c, s := net.Pipe()
					sc := newBlackholeDuplex(pipeDuplex{c})
					mu.Lock()
					firstTr = sc
					mu.Unlock()
					go func() { _ = mgr.Serve(s) }()
					return sc, nil
				}, cfg)
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				go func() { _ = cl.Run(ctx) }()
				<-cl.Ready()
				t.Cleanup(func() { _ = cl.Close() })

				// Confirm OPEN/OK by writing/reading a byte before blackholing.
				if _, err := cl.Conn().Write([]byte("x")); err != nil {
					t.Fatal(err)
				}
				buf := make([]byte, 1)
				if _, err := cl.Conn().Read(buf); err != nil {
					t.Fatal(err)
				}

				r := newPeerRelayRunner(t, Config{Target: "x"}, &stubRelayTransport{})
				r.setPathTier(tier)
				r.pathCtrl.initFP("net-1")

				cl.OnTransport(func(up bool) {
					if !up {
						r.pathCtrl.onLinkDown()
						select {
						case detached <- struct{}{}:
						default:
						}
					}
				})
				defer cl.OnTransport(nil)

				// Blackhole the transport and trigger a newEpoch roam.
				mu.Lock()
				firstTr.blackhole()
				mu.Unlock()

				r.handleRoamEvent(ctx, cl, roamEvent{
					source: roamSourceNetmon,
					kind:   link.NetChangeIface,
					fp:     "net-2",
					at:     time.Now(),
				})

				// Wait for ProbeTimeout to sever the blackholed transport.
				select {
				case <-detached:
				case <-time.After(3 * time.Second):
					t.Fatal("timed out waiting for blackholed link to detach")
				}

				select {
				case <-r.upgradeKick:
					t.Fatal("upgradeKick unexpectedly fired on blackholed non-direct roam")
				default:
				}
			})

			t.Run("LiveLinkKicksUpgradeAfterPong", func(t *testing.T) {
				t.Parallel()
				cl, _ := loopbackResumeClientWithConfig(t, 0, func(cfg *resume.Config) {
					cfg.PingInterval = time.Hour
					cfg.DeadTimeout = time.Hour
					cfg.ProbeTimeout = 500 * time.Millisecond
					cfg.HedgeDelay = -1
				})

				r := newPeerRelayRunner(t, Config{Target: "x"}, &stubRelayTransport{})
				r.setPathTier(tier)
				r.pathCtrl.initFP("net-1")

				r.handleRoamEvent(context.Background(), cl, roamEvent{
					source: roamSourceNetmon,
					kind:   link.NetChangeIface,
					fp:     "net-2",
					at:     time.Now(),
				})

				select {
				case <-r.upgradeKick:
				case <-time.After(3 * time.Second):
					t.Fatal("upgradeKick did not fire after live PONG on non-direct roam")
				}
			})
		})
	}
}
