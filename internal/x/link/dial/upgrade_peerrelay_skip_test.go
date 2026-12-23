package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/geneve"
	"tunn.sh/internal/x/link/internal/resume"
)

func TestUpgradeSkipsActivePeerRelay(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	hostKeyLine := authKeyLine(t, key)

	t.Run("OnlyActiveOffered", func(t *testing.T) {
		t.Parallel()
		sim := startSimV3(t, key, "tok-r1", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)
		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{{
				Name:          "r1",
				Token:         "bind-r1",
				VNI:           101,
				PunchToken:    "tok-r1",
				TargetHostKey: hostKeyLine,
				Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim.Port}},
			}},
		}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 800 * time.Millisecond,
			UpgradeWindow:   200 * time.Millisecond,
			learnPeer: func(context.Context) (peer, error) {
				return peer{hostPub: key.Public().(ed25519.PublicKey), resume: true}, nil
			},
		}, tr)
		var dialCalls atomic.Int32
		r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			dialCalls.Add(1)
			return r.tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim.Port}, tlsCfg, qc)
		}
		r.setPathTier(pathPeerRelay)
		r.pathCtrl.setActivePeerRelay("r1")

		start := time.Now()
		w, err := r.probeUpgradeOpts(context.Background(), true, nil)
		elapsed := time.Since(start)
		if w != nil {
			_ = w.rw.Close()
			t.Fatalf("probeUpgradeOpts unexpectedly returned winner %+v", w)
		}
		if err == nil {
			t.Fatal("probeUpgradeOpts returned nil error with nil winner")
		}
		if got := dialCalls.Load(); got != 0 {
			t.Fatalf("peer-relay dial calls = %d, want 0 (active relay r1 must be skipped)", got)
		}
		if elapsed >= 600*time.Millisecond {
			t.Fatalf("probeUpgradeOpts took %s; should return without waiting full peerRelayWindow (800ms)", elapsed)
		}
	})

	t.Run("ActiveAndAlternativeOffered", func(t *testing.T) {
		t.Parallel()
		sim1 := startSimV3(t, key, "tok-r1", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)
		sim2 := startSimV3(t, key, "tok-r2", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)
		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{
				{
					Name:          "r1",
					Token:         "bind-r1",
					VNI:           101,
					PunchToken:    "tok-r1",
					TargetHostKey: hostKeyLine,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim1.Port}},
				},
				{
					Name:          "r2",
					Token:         "bind-r2",
					VNI:           102,
					PunchToken:    "tok-r2",
					TargetHostKey: hostKeyLine,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim2.Port}},
				},
			},
		}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 800 * time.Millisecond,
			UpgradeWindow:   2 * time.Second,
			learnPeer: func(context.Context) (peer, error) {
				return peer{hostPub: key.Public().(ed25519.PublicKey), resume: true}, nil
			},
		}, tr)
		var (
			dialMu   sync.Mutex
			dialVNIs []uint32
		)
		r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			ga, ok := addr.(geneve.Addr)
			if !ok {
				t.Errorf("unexpected addr type %T", addr)
				return nil, context.Canceled
			}
			dialMu.Lock()
			dialVNIs = append(dialVNIs, ga.VNI)
			dialMu.Unlock()
			port := sim1.Port
			if ga.VNI == 102 {
				port = sim2.Port
			}
			return r.tr.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: port}, tlsCfg, qc)
		}
		r.setPathTier(pathPeerRelay)
		r.pathCtrl.setActivePeerRelay("r1")

		w, err := r.probeUpgradeOpts(context.Background(), true, nil)
		if err != nil || w == nil {
			t.Fatalf("probeUpgradeOpts = (%v, %v), want r2 winner", w, err)
		}
		defer func() { _ = w.rw.Close() }()

		if w.kind != "peer-relay" || w.relayName != "r2" {
			t.Fatalf("winner = {kind:%q relayName:%q}, want peer-relay/r2", w.kind, w.relayName)
		}
		dialMu.Lock()
		gotVNIs := append([]uint32(nil), dialVNIs...)
		dialMu.Unlock()
		if len(gotVNIs) != 1 || gotVNIs[0] != 102 {
			t.Fatalf("dialed VNIs = %v, want [102] (r1 VNI 101 must be skipped)", gotVNIs)
		}

		r.pathCtrl.commitSwap(w, time.Now())
		if got := r.pathCtrl.activePeerRelayName(); got != "r2" {
			t.Fatalf("activePeerRelayName after lateral swap = %q, want r2", got)
		}
	})

	t.Run("FreshBundleAllowsActiveAfterRoam", func(t *testing.T) {
		t.Parallel()
		sim1 := startSimV3(t, key, "tok-r1", true, 5*time.Millisecond, 5*time.Second, echoBackend, nil)

		tr := newPRTransport(link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{
				{
					Name:          "r1",
					Token:         "bind-r1",
					VNI:           201,
					PunchToken:    "tok-r1",
					TargetHostKey: hostKeyLine,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim1.Port}},
				},
			},
		}, 0)
		var (
			sockMu sync.Mutex
			socks  []*trackingPacketConn
		)
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			PeerRelayWindow: 800 * time.Millisecond,
			UpgradeWindow:   2 * time.Second,
			newSocket: func() (net.PacketConn, error) {
				pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					return nil, err
				}
				tc := newTrackingPacketConn(pc, false)
				sockMu.Lock()
				socks = append(socks, tc)
				sockMu.Unlock()
				return tc, nil
			},
			learnPeer: func(context.Context) (peer, error) {
				return peer{hostPub: key.Public().(ed25519.PublicKey), resume: true}, nil
			},
		}, tr)
		var (
			dialMu   sync.Mutex
			dialVNIs []uint32
		)
		mockPC, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		mockTR := &quic.Transport{Conn: mockPC}
		t.Cleanup(func() {
			_ = mockTR.Close()
			_ = mockPC.Close()
		})
		r.dialFn = func(ctx context.Context, addr net.Addr, tlsCfg *tls.Config, qc *quic.Config) (*quic.Conn, error) {
			ga, ok := addr.(geneve.Addr)
			if !ok {
				t.Errorf("unexpected addr type %T", addr)
				return nil, context.Canceled
			}
			dialMu.Lock()
			dialVNIs = append(dialVNIs, ga.VNI)
			dialMu.Unlock()
			return mockTR.Dial(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: sim1.Port}, tlsCfg, qc)
		}
		initialPC := r.packetConn()
		r.setPathTier(pathPeerRelay)
		r.pathCtrl.setActivePeerRelay("r1")
		r.pathCtrl.initFP("wifi-1")
		r.pathCtrl.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   link.NetChangeIface,
			fp:     "cell-1",
			at:     time.Unix(1_700_000_000, 0),
		}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})

		w, err := r.probeUpgradeOpts(context.Background(), true, nil)
		if err != nil || w == nil {
			t.Fatalf("probeUpgradeOpts = (%v, %v), want r1 winner after roam", w, err)
		}

		if w.kind != "peer-relay" || w.relayName != "r1" {
			_ = w.rw.Close()
			t.Fatalf("winner = {kind:%q relayName:%q}, want peer-relay/r1", w.kind, w.relayName)
		}
		dialMu.Lock()
		gotVNIs := append([]uint32(nil), dialVNIs...)
		dialMu.Unlock()
		if len(gotVNIs) != 1 || gotVNIs[0] != 201 {
			_ = w.rw.Close()
			t.Fatalf("dialed VNIs = %v, want [201] (active relay r1 must be allowed after roam)", gotVNIs)
		}
		// Winning probe must not touch r.udpTransport or accumulate r.retired.
		if r.packetConn() != initialPC {
			_ = w.rw.Close()
			t.Fatal("r.packetConn() changed during probeUpgradeOpts")
		}
		r.udpMu.RLock()
		retiredN := len(r.retired)
		r.udpMu.RUnlock()
		if retiredN != 0 {
			_ = w.rw.Close()
			t.Fatalf("r.retired len = %d, want 0", retiredN)
		}

		sockMu.Lock()
		if len(socks) != 1 {
			sockMu.Unlock()
			_ = w.rw.Close()
			t.Fatalf("probe sockets bound = %d, want 1", len(socks))
		}
		probeSock1 := socks[0]
		sockMu.Unlock()
		if probeSock1.isClosed() {
			_ = w.rw.Close()
			t.Fatal("winning probe socket closed while quicPipe is still open")
		}

		// Commit swap: peerRelayBoundEpoch catches up so r1 is skipped again.
		r.pathCtrl.commitSwap(w, time.Unix(1_700_000_001, 0))
		if r.pathCtrl.isPeerRelayRoamStale() {
			_ = w.rw.Close()
			t.Fatal("isPeerRelayRoamStale = true after commitSwap, want false")
		}

		// Closing w.rw must automatically tear down its owned *udpBundle.
		_ = w.rw.Close()
		if !probeSock1.isClosed() {
			t.Fatal("winning probe socket was not closed when quicPipe.Close ran")
		}

		// A subsequent non-roam probe binds a fresh bundle and dials r2.
		tr.resp = link.RelayResp{
			OK: true,
			Relays: []link.RelayOffer{
				{
					Name:          "r2",
					Token:         "bind-r2",
					VNI:           202,
					PunchToken:    "tok-r1",
					TargetHostKey: hostKeyLine,
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: sim1.Port}},
				},
			},
		}
		w2, err := r.probeUpgradeOpts(context.Background(), true, nil)
		if err != nil || w2 == nil {
			t.Fatalf("subsequent non-roam probe = (%v, %v), want r2 winner", w2, err)
		}
		_ = w2.rw.Close()
		sockMu.Lock()
		if len(socks) != 2 || !socks[1].isClosed() {
			sockMu.Unlock()
			t.Fatalf("second probe socket count=%d closed=%v, want 2/true", len(socks), len(socks) >= 2 && socks[1].isClosed())
		}
		sockMu.Unlock()
	})

	t.Run("BindFailureKeepsRoamStaleWithoutTouchingRunnerUDP", func(t *testing.T) {
		t.Parallel()
		r := newPeerRelayRunner(t, Config{Target: "x"}, newPRTransport(link.RelayResp{}, 0))
		r.udpTransport.listenUDP = func(network, address string) (net.PacketConn, error) {
			return nil, errors.New("injected bind failure")
		}
		initialPC := r.packetConn()
		r.setPathTier(pathPeerRelay)
		r.pathCtrl.setActivePeerRelay("r1")
		r.pathCtrl.initFP("wifi-1")
		r.pathCtrl.onRoamEvent(roamEvent{
			source: roamSourceNetmon,
			kind:   link.NetChangeIface,
			fp:     "cell-1",
			at:     time.Unix(1_700_000_000, 0),
		}, roamPolicyCfg{migrateCooldown: DefaultActiveMigrateCooldown, upgradeCooldown: DefaultUpgradeCooldown})

		w, err := r.probeUpgradeOpts(context.Background(), true, nil)
		if err == nil || w != nil {
			t.Fatalf("probeUpgradeOpts = (%v, %v), want bind error", w, err)
		}
		if !r.pathCtrl.isPeerRelayRoamStale() {
			t.Fatal("isPeerRelayRoamStale = false after failed probe bind, want true")
		}
		if r.packetConn() != initialPC {
			t.Fatal("r.packetConn() changed on failed probe bind")
		}
	})
}

// stallConn wraps a net.Conn and can be switched into a silent blackhole where
// reads block until Close and writes are silently dropped.
type stallConn struct {
	net.Conn
	stalled atomic.Bool
	closed  chan struct{}
	once    sync.Once
}

func newStallConn(c net.Conn) *stallConn {
	return &stallConn{Conn: c, closed: make(chan struct{})}
}

func (s *stallConn) stall() { s.stalled.Store(true) }

func (s *stallConn) Read(b []byte) (int, error) {
	if s.stalled.Load() {
		<-s.closed
		return 0, net.ErrClosed
	}
	return s.Conn.Read(b)
}

func (s *stallConn) Write(b []byte) (int, error) {
	if s.stalled.Load() {
		select {
		case <-s.closed:
			return 0, net.ErrClosed
		default:
			return len(b), nil
		}
	}
	return s.Conn.Write(b)
}

func (s *stallConn) Close() error {
	s.once.Do(func() { close(s.closed) })
	return s.Conn.Close()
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
					firstTr  *stallConn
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
					sc := newStallConn(c)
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
				firstTr.stall()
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
