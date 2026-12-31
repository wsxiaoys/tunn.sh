package dial

import (
	"context"
	"crypto/ed25519"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/testing/natlab"
)

// TestRelayFirstEnabled pins the gate: the Relay-First race needs the resume
// engine and is disabled by TUNN_UPGRADE=false or TUNN_RELAY_FIRST=false.
func TestRelayFirstEnabled(t *testing.T) {
	cases := []struct {
		name              string
		resume            bool
		disableUpgrade    bool
		disableRelayFirst bool
		want              bool
	}{
		{"default-on", true, false, false, true},
		{"no-resume", false, false, false, false},
		{"upgrade-off", true, true, false, false},
		{"relay-first-off", true, false, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := &runner{
				cfg:        Config{DisableUpgrade: tc.disableUpgrade, DisableRelayFirst: tc.disableRelayFirst},
				resumeMode: tc.resume,
			}
			if got := r.relayFirstEnabled(); got != tc.want {
				t.Errorf("relayFirstEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRelayFirstInstantRelay is the PRD's "blackholed WAN → instant relay" case:
// with a blackholed WAN candidate and WanWindow = 700ms, the relay wins in well
// under 100ms — no 700ms + 600ms sequential stall — and a non-nil carry channel
// is handed back for the in-flight direct attempt.
func TestRelayFirstInstantRelay(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
		r, shutdown := newSynctestPeerRelayRunner(t, Config{
			Target: "x", HeadStart: 20 * time.Millisecond,
			WanWindow: 700 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond,
		}, tr)
		defer shutdown()
		r.cfg.Cache = newMemCacheStore()
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}

		// A blackholed WAN candidate: the direct track can never win, so the relay
		// must win the race on its own.
		p := peer{wan: true, cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()

		start := time.Now()
		w, carry, err := r.relayFirstRace(ctx, p)
		if err != nil {
			t.Fatalf("relayFirstRace: %v", err)
		}
		if d := time.Since(start); d > 300*time.Millisecond {
			t.Errorf("relay won after %s; Relay-First must not wait out the WAN (700ms) + peer-relay (600ms) windows", d)
		}
		if w == nil || w.kind != "relay" {
			t.Fatalf("winner = %+v, want the relay", w)
		}
		if carry == nil {
			t.Fatal("relayFirstRace returned a nil carry; the in-flight direct attempt must be handed to pipeResume")
		}
		synctest.Wait()
		if tr.calls.Load() < 1 {
			t.Fatal("peer-relay signaling was not launched concurrently")
		}
		// Cancel and drain the carryover tracker cleanly before the synctest bubble exits.
		cancel()
		for cw := range carry {
			cw.close()
		}
	})
}

// TestRelayFirstLanWinsWithoutRelay is the PRD's LAN head-start case: a
// reachable same-host (loopback) LAN candidate wins on direct, and the relay is
// never dialed.
func TestRelayFirstLanWinsWithoutRelay(t *testing.T) {
	t.Parallel()
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 200 * time.Millisecond}, tr)
	r.tlsx = pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0)

	var relayStarts atomic.Int32
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayStarts.Add(1) }

	p := peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.Port}}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	w, carry, err := r.relayFirstRace(ctx, p)
	if err != nil {
		t.Fatalf("relayFirstRace: %v", err)
	}
	if w == nil || w.kind != "direct" {
		t.Fatalf("winner = %+v, want direct (LAN)", w)
	}
	if carry != nil {
		t.Error("a LAN win handed back a carry channel; the relay was never touched so there is nothing to carry")
	}
	if n := relayStarts.Load(); n != 0 {
		t.Errorf("the relay was started %d time(s) on a LAN win; want 0", n)
	}
	defer w.rw.Close()
}

// TestRelayFirstDisabledSequential proves the opt-out: with TUNN_RELAY_FIRST=0
// the relay is deferred until the WAN window elapses, exactly like the
// sequential race (contrast TestRelayFirstInstantRelay, where it starts at once).
func TestRelayFirstDisabledSequential(t *testing.T) {
	t.Parallel()
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	signaled := make(chan time.Duration, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	go func() {
		start := time.Now()
		_ = runDialSplice(ctx, Config{
			Relay: "relay", Target: "gpu.tunn", Port: "22",
			StunPrimary: "off", DisableRelayFirst: true,
			Log:       io.Discard,
			HeadStart: 20 * time.Millisecond, WanWindow: 300 * time.Millisecond,
			RelayTransport: tr,
			newSocket: func() (net.PacketConn, error) {
				pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
				if err != nil {
					return nil, err
				}
				return newTrackingPacketConn(pc, true), nil
			},
			learnPeer: func(context.Context) (peer, error) {
				return peer{resume: true, wan: true,
					hostPub: testHostKey(t).Public().(ed25519.PublicKey),
					cands:   []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) { signaled <- time.Since(start) },
		}, strings.NewReader(""), io.Discard)
	}()

	select {
	case d := <-signaled:
		if d < 250*time.Millisecond {
			t.Errorf("sequential race: relay started after %s; want the ~300ms WAN window to elapse first", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the relay was never started")
	}
}

// TestRelayFirstShortSessionNoLeak cancels the session context while the
// direct track is still dialing a blackholed candidate: relayFirstRace returns
// at once, the carry channel closes with no winner, and no goroutine is left
// behind (run under -race).
func TestRelayFirstShortSessionNoLeak(t *testing.T) {
	tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
	r := newPeerRelayRunner(t, Config{
		Target: "x", CarryoverTimeout: 5 * time.Second,
		WanWindow: 2 * time.Second,
	}, tr)
	r.cfg.Cache = newMemCacheStore()
	r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
		ch <- &winner{kind: "relay", rw: nopDuplex{}}
	}

	base := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	w, carry, err := r.relayFirstRace(ctx, peer{wan: true, cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}})
	if err != nil || w == nil {
		t.Fatalf("relayFirstRace: w=%+v err=%v", w, err)
	}

	// The session ends early: canceling the session ctx cancels directCtx and
	// closes the in-flight direct attempt.
	cancel()
	select {
	case _, ok := <-carry:
		if ok {
			t.Fatal("carry yielded a winner after the session was canceled")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("carry did not close after the session was canceled; the direct track leaked")
	}

	// The direct track's goroutines must wind down after the cancellation.
	eventually(t, 3*time.Second, "goroutines to settle after cancellation", func() bool {
		return runtime.NumGoroutine() <= base+2
	})
}

// TestRelayFirstPeerRelayWinsBeforeSlowCentralRelay verifies that in the
// purely concurrent A/B/C relayFirstRace, when a peer-relay/AMP offer arrives
// and settles before the central relay, it wins normally and aborts Track A.
func TestRelayFirstPeerRelayWinsBeforeSlowCentralRelay(t *testing.T) {
	t.Parallel()
	relay := startTestNode(t, testHostKey(t), "tokA", echoBackend)
	off := link.RelayOffer{
		Name:          "r1",
		VNI:           201,
		Token:         "bindA",
		TargetHostKey: relay.HostKeyLine,
		PunchToken:    "tokA",
		Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: relay.Port}},
	}
	relayStarted := make(chan struct{}, 1)
	relayCanceled := make(chan struct{}, 1)
	tr := &stubRelayTransport{
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			select {
			case relayStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			select {
			case relayCanceled <- struct{}{}:
			default:
			}
			return nil, ctx.Err()
		},
		RelayStreamFn: func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
			onOffer(off)
			return link.RelayResp{OK: true}, nil
		},
	}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 3 * time.Second,
	}, tr)

	// No WAN path: the peer relay is the only direct rung, so carry is nil.
	p := peer{cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	w, carry, err := r.relayFirstRace(ctx, p)
	if err != nil {
		t.Fatalf("relayFirstRace: %v", err)
	}
	defer w.rw.Close()
	if w == nil || w.kind != "peer-relay" {
		t.Fatalf("winner = %+v, want peer-relay", w)
	}
	if carry != nil {
		t.Error("a peer-relay win handed back a carry channel with no WAN path")
	}
	select {
	case <-relayStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("Track A (central relay) was not started concurrently at t=0")
	}
	select {
	case <-relayCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Track A (central relay) was not aborted after peer-relay won")
	}
}

// TestRelayFirstTrackAStartsAtT0WhileSignalingSlow proves 0ms edge-first
// startup: Track A (central relay) starts immediately at t=0 after the LAN
// head start with zero Track C gate, even when peer-relay/AMP signaling is
// slow or offers only unreachable relays.
func TestRelayFirstTrackAStartsAtT0WhileSignalingSlow(t *testing.T) {
	t.Parallel()

	t.Run("slow_signaling", func(t *testing.T) {
		t.Parallel()
		tr := newPRTransport(link.RelayResp{
			OK:     true,
			Relays: []link.RelayOffer{{Name: "slow-amp", Amp: true}},
		}, 800*time.Millisecond)
		r := newPeerRelayRunner(t, Config{
			Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond,
		}, tr)
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		start := time.Now()
		w, _, err := r.relayFirstRace(ctx, peer{})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("relayFirstRace: %v", err)
		}
		if w == nil || w.kind != "relay" {
			t.Fatalf("winner = %+v, want relay", w)
		}
		if elapsed > 200*time.Millisecond {
			t.Errorf("Track A won after %s; must start at t=0 without waiting on slow Track C signaling (800ms)", elapsed)
		}
	})

	t.Run("dead_offer_does_not_gate_track_a", func(t *testing.T) {
		t.Parallel()
		off := link.RelayOffer{
			Name:          "r1",
			VNI:           202,
			Token:         "tok",
			TargetHostKey: authKeyLine(t, testHostKey(t)),
			PunchToken:    "punch-tok",
			Candidates:    []link.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
		}
		tr := newPRTransport(link.RelayResp{OK: true, Relays: []link.RelayOffer{off}}, 0)
		r := newPeerRelayRunner(t, Config{
			Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond,
		}, tr)

		relayCh := make(chan time.Duration, 1)
		start := time.Now()
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			relayCh <- time.Since(start)
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}

		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, _, err := r.relayFirstRace(ctx, peer{})
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("relayFirstRace = (%+v, %v), want relay winner", w, err)
		}
		select {
		case d := <-relayCh:
			if d > 200*time.Millisecond {
				t.Errorf("Track A started after %s; dead Track C offer must not gate Track A", d)
			}
		case <-time.After(time.Second):
			t.Fatal("Track A never started")
		}
	})

	t.Run("track_a_fails_fast_while_amp_streams_late", func(t *testing.T) {
		t.Parallel()
		ampRelay := startTestNode(t, testHostKey(t), "tokAmpLate", echoBackend)
		ampOff := link.RelayOffer{
			Name:          "amp-late",
			Amp:           true,
			VNI:           209,
			Token:         "bindAmp",
			TargetHostKey: ampRelay.HostKeyLine,
			PunchToken:    "tokAmpLate",
			Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: ampRelay.Port}},
		}
		tr := &stubRelayTransport{
			DialRelayFn: func(context.Context) (duplex, error) {
				return nil, errors.New("central relay unavailable")
			},
			RelayStreamFn: func(ctx context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				select {
				case <-time.After(200 * time.Millisecond):
				case <-ctx.Done():
					return link.RelayResp{}, ctx.Err()
				}
				onOffer(ampOff)
				return link.RelayResp{OK: true}, nil
			},
		}
		r := newPeerRelayRunner(t, Config{
			Target: "x", HeadStart: 10 * time.Millisecond, PeerRelayWindow: 100 * time.Millisecond,
		}, tr)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, _, err := r.relayFirstRace(ctx, peer{})
		if err != nil {
			t.Fatalf("relayFirstRace failed prematurely before late AMP offer arrived: %v", err)
		}
		defer w.rw.Close()
		if w.kind != "peer-relay" || !w.amp || w.relayName != "amp-late" {
			t.Fatalf("winner = %+v, want amp-late peer-relay", w)
		}
	})
}

// fixedPunch is a RelayPunch that answers every exchange with a fixed response.
type fixedPunch struct{ resp link.PunchResp }

func (p fixedPunch) Exchange(link.PunchReq) (link.PunchResp, error) { return p.resp, nil }
func (p fixedPunch) Close() error                                   { return nil }

// punchCountTransport is a RelayTransport that counts each punch signaling
// round (StartPunch) so a test can prove the carryover upgrade reuses the
// in-flight direct attempt instead of punching a second time.
type punchCountTransport struct {
	*stubRelayTransport
	punches atomic.Int32
}

func newPunchCountTransport(resp link.PunchResp, relay func() (duplex, error)) *punchCountTransport {
	t := &punchCountTransport{}
	t.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			t.punches.Add(1)
			return fixedPunch{resp}, nil
		},
		DialRelayFn: func(context.Context) (duplex, error) { return relay() },
	}
	return t
}

// TestRelayFirstCarryoverSinglePunch counts the actual punch signaling: the
// session lands on the relay first while the initial direct-wan probe is still
// in flight, and the carryover swap promotes it with exactly ONE punch round —
// no second PunchReq from the background upgrade.
func TestRelayFirstCarryoverSinglePunch(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		w := natlab.New(22)
		key := testHostKey(t)
		callerEP := w.Add("caller", natlab.Cone)
		nodeEP := w.Add("node", natlab.Public)
		defer callerEP.Close()
		defer nodeEP.Close()
		// 5ms one-way latency (10ms RTT): slow enough that the synchronous 0ms
		// in-process relay wins the initial race, while leaving wide headroom under
		// DirectRTTMargin (50ms) so the carryover swap onto direct-wan is admitted
		// even under -race and cross-package load. Matches the sibling
		// TestRelayFirstIPv6Carryover / TestNatlabRelayFirstCarryoverOverConeNAT.
		callerEP.SetImpairment(natlab.Impairment{Latency: 5 * time.Millisecond})
		nodeEP.SetImpairment(natlab.Impairment{Latency: 5 * time.Millisecond})
		primary, secondary := natStunServers(w)

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()
		echoAndOwn(mgr, "")
		_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

		tr := newPunchCountTransport(
			link.PunchResp{
				OK: true, HostKey: authKeyLine(t, key), Resume: true,
				Candidates: []link.Candidate{candOf("srflx", nodeEP.PublicAddr())},
			},
			func() (duplex, error) {
				c, srv := net.Pipe()
				go func() { _ = mgr.Serve(softClose{&slowConn{Conn: srv, d: 20 * time.Millisecond}}) }()
				return pipeDuplex{c}, nil
			},
		)

		var (
			mu         sync.Mutex
			routeKinds []string
			logBuf     bufWriter
		)
		routes := make(chan link.Route, 8)
		pr, pw := io.Pipe()
		defer pw.Close()
		out := &bufWriter{}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- runDialSplice(ctx, Config{
				Relay: "relay", Target: "gpu.tunn", Port: "22",
				StunPrimary: primary, StunSecondary: secondary,
				Debug:              true,
				Log:                &logBuf,
				HeadStart:          20 * time.Millisecond,
				WanWindow:          3 * time.Second,
				UpgradeDelay:       60 * time.Second,
				CarryoverTimeout:   5 * time.Second,
				CarryoverSwapDelay: -1,
				OnRoute: func(rt link.Route) {
					mu.Lock()
					routeKinds = append(routeKinds, rt.Kind)
					mu.Unlock()
					routes <- rt
				},
				RelayTransport: tr,
				newSocket:      func() (net.PacketConn, error) { return callerEP, nil },
			}, pr, out)
		}()

		dumpCarryoverDiag := func(reason string) string {
			mu.Lock()
			seen := append([]string(nil), routeKinds...)
			mu.Unlock()
			return fmt.Sprintf("%s; punches=%d; routes seen=%v\ndebug log:\n%s",
				reason, tr.punches.Load(), seen, logBuf.String())
		}

		if _, err := pw.Write([]byte("hi\n")); err != nil {
			t.Fatal(err)
		}
		if !out.waitFor(len("hi\n"), 10*time.Second) {
			t.Fatal(dumpCarryoverDiag(fmt.Sprintf("no echo on the initial relay path; got %q", out.String())))
		}
		// The session must have started on the relay so the carryover has a target.
		select {
		case rt := <-routes:
			if rt.Kind != "relay" {
				t.Fatal(dumpCarryoverDiag(fmt.Sprintf("initial route = %q, want relay", rt.Kind)))
			}
		case err := <-done:
			t.Fatal(dumpCarryoverDiag(fmt.Sprintf("runDialSplice exited before initial route: %v", err)))
		case <-time.After(5 * time.Second):
			t.Fatal(dumpCarryoverDiag("no initial route was reported"))
		}
		deadline := time.After(10 * time.Second)
		var upgraded bool
		for !upgraded {
			select {
			case rt := <-routes:
				if rt.Kind == "direct" || rt.Kind == "direct-wan" {
					upgraded = true
				}
			case err := <-done:
				t.Fatal(dumpCarryoverDiag(fmt.Sprintf("runDialSplice exited before carryover upgrade: %v", err)))
			case <-deadline:
				t.Fatal(dumpCarryoverDiag(fmt.Sprintf("no carryover upgrade; got %q", out.String())))
			}
		}
		if _, err := pw.Write([]byte("bye\n")); err != nil {
			t.Fatal(err)
		}
		if !out.waitFor(len("hi\nbye\n"), 10*time.Second) {
			t.Fatal(dumpCarryoverDiag(fmt.Sprintf("no echo after the carryover upgrade; got %q", out.String())))
		}
		if got := out.String(); got != "hi\nbye\n" {
			t.Fatal(dumpCarryoverDiag(fmt.Sprintf("echo = %q, want %q", got, "hi\nbye\n")))
		}
		if n := tr.punches.Load(); n != 1 {
			t.Error(dumpCarryoverDiag(fmt.Sprintf("punch signaling ran %d time(s); the carryover must reuse the in-flight attempt (1 punch)", n)))
		}
		if n := mgr.SessionCount(); n != 1 {
			t.Error(dumpCarryoverDiag(fmt.Sprintf("node holds %d sessions, want 1", n)))
		}
		cancel()
		<-done
	})
}

// TestRelayFirstRaceCancelAbortsDetachedRelay verifies that cancelling ctx
// while relayFirstRace has a detached DialRelay in flight aborts that relay
// transport instead of leaking it.
func TestRelayFirstRaceCancelAbortsDetachedRelay(t *testing.T) {
	t.Parallel()
	tr := newBlockingRelayTransport()
	r := &runner{
		cfg:        Config{Target: "gpu.tunn", Log: io.Discard, HeadStart: 10 * time.Millisecond, DisablePeerRelay: true},
		transport:  tr,
		resumeMode: true,
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, _, err := r.relayFirstRace(ctx, peer{})
		errCh <- err
	}()

	select {
	case <-tr.started:
	case <-time.After(2 * time.Second):
		t.Fatal("DialRelay never started")
	}
	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("relayFirstRace err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relayFirstRace did not return after cancel")
	}
	select {
	case <-tr.ctxDone:
	case <-time.After(2 * time.Second):
		t.Fatal("detached DialRelay context was not cancelled when relayFirstRace context ended")
	}
}

// TestRelayFirstPerRaceCounterAndSeqIsolation verifies that a delayed goroutine
// from an earlier relayFirstRace finishing after a new race starts does not
// close the new race's counter prematurely or claim its chosen winner.
func TestRelayFirstPerRaceCounterAndSeqIsolation(t *testing.T) {
	t.Parallel()

	call1 := &gatedRelayCall{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		exited:  make(chan struct{}),
		err:     errors.New("late dial error"),
	}
	winC1, winC2 := net.Pipe()
	defer winC1.Close()
	defer winC2.Close()
	win2 := pipeDuplex{winC1}
	call2 := &gatedRelayCall{
		entered: make(chan struct{}),
		release: make(chan struct{}),
		exited:  make(chan struct{}),
		rw:      win2,
	}

	tr := newGatedRelayTransport([]*gatedRelayCall{call1, call2})
	r := &runner{
		cfg:        Config{Target: "gpu.tunn", Log: io.Discard, HeadStart: 10 * time.Millisecond, DisablePeerRelay: true},
		transport:  tr,
		resumeMode: true,
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	err1Ch := make(chan error, 1)
	go func() {
		_, _, err := r.relayFirstRace(ctx1, peer{})
		err1Ch <- err
	}()
	select {
	case <-call1.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("race 1 DialRelay never started")
	}
	cancel1()
	select {
	case err := <-err1Ch:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("race 1 err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("race 1 did not exit on cancel")
	}

	type rfRes struct {
		w   *winner
		err error
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel2()
	res2Ch := make(chan rfRes, 1)
	go func() {
		w, _, err := r.relayFirstRace(ctx2, peer{})
		res2Ch <- rfRes{w: w, err: err}
	}()
	select {
	case <-call2.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("race 2 DialRelay never started")
	}

	close(call1.release)
	select {
	case <-call1.exited:
	case <-time.After(2 * time.Second):
		t.Fatal("race 1 DialRelay did not exit")
	}

	select {
	case res := <-res2Ch:
		t.Fatalf("relayFirstRace 2 exited prematurely after late finish: w=%+v err=%v", res.w, res.err)
	case <-time.After(50 * time.Millisecond):
	}

	close(call2.release)
	select {
	case res := <-res2Ch:
		if res.err != nil {
			t.Fatalf("relayFirstRace 2 err = %v, want nil", res.err)
		}
		if res.w == nil || res.w.rw != win2 {
			t.Fatalf("relayFirstRace 2 winner = %+v, want race 2's own winner", res.w)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("relayFirstRace 2 did not return its winner")
	}
}

// TestDirectTrackAbortedOrLANWinnerClosesCarryover verifies that directTrack
// closes its settled direct-wan winner rather than claiming run.chosen or
// queuing onto carry when the race was aborted without a winner, already won
// by a direct LAN path, superseded by a later race after a relay win, or when
// ctx ended.
func TestDirectTrackAbortedOrLANWinnerClosesCarryover(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		prep func(r *runner, run *raceRun, cancel context.CancelFunc)
	}{
		{
			name: "aborted_without_winner",
			prep: func(_ *runner, run *raceRun, _ context.CancelFunc) {
				run.mu.Lock()
				run.aborted = true
				run.mu.Unlock()
			},
		},
		{
			name: "lan_winner_does_not_drain_carry",
			prep: func(_ *runner, run *raceRun, _ context.CancelFunc) {
				run.chosen.Store(&winner{kind: "direct"})
			},
		},
		{
			name: "ended_ctx_after_relay_win",
			prep: func(_ *runner, run *raceRun, cancel context.CancelFunc) {
				run.chosen.Store(&winner{kind: "relay"})
				cancel()
			},
		},
		{
			name: "relay_won_then_later_race",
			prep: func(r *runner, run *raceRun, _ context.CancelFunc) {
				run.mu.Lock()
				run.chosen.Store(&winner{kind: "relay"})
				run.aborted = true
				run.mu.Unlock()
				_ = r.newRace()
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			key := testHostKey(t)
			pub := key.Public().(ed25519.PublicKey)
			sim := startSimV3(t, key, "tok-dt", true, 0, 5*time.Second, echoBackend, nil)
			r := newProbeRunner(t, 0)
			run := r.newRace()

			dialReady := make(chan *quic.Conn, 1)
			releaseDial := make(chan struct{})
			r.dialFn = func(ctx context.Context, addr net.Addr, tlsx *tls.Config, qc *quic.Config) (*quic.Conn, error) {
				qcConn, err := r.quicTransport().Dial(ctx, addr, tlsx, qc)
				if err != nil {
					return nil, err
				}
				dialReady <- qcConn
				<-releaseDial
				return qcConn, nil
			}

			ch := make(chan *winner, 1)
			carry := make(chan *winner, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			done := make(chan struct{})
			go func() {
				defer close(done)
				r.directTrack(
					ctx,
					[]link.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: sim.Port}},
					"tok-dt",
					pinTLSDirect(pub, "tok-dt", 0),
					run,
					ch,
					carry,
					nil,
				)
			}()

			var qcConn *quic.Conn
			select {
			case qcConn = <-dialReady:
			case <-time.After(3 * time.Second):
				t.Fatal("directTrack never dialed candidate")
			}

			tc.prep(r, run, cancel)
			close(releaseDial)

			select {
			case <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("directTrack did not finish")
			}
			select {
			case <-qcConn.Context().Done():
			case <-time.After(2 * time.Second):
				t.Fatal("settled direct-wan connection was not closed")
			}
			if len(ch) != 0 {
				t.Fatalf("ch unexpectedly received %d winner(s)", len(ch))
			}
			if len(carry) != 0 {
				t.Fatalf("carry unexpectedly received %d winner(s)", len(carry))
			}
			if tc.name == "aborted_without_winner" && run.chosen.Load() != nil {
				t.Fatalf("aborted race claimed run.chosen = %+v, want nil", run.chosen.Load())
			}
		})
	}
}

// TestRelayFirstCarryoverConeCallerSymmetricNode drives the Relay-First race
// with p.wan == false (a symmetric node that advertises no WAN srflx), a caller
// srflx present (cone caller), and a reverse PunchPing delivered AFTER the
// relay winner has settled. The carryover watcher must stay alive and deliver
// the direct-wan winner on carry; when no reverse PunchPing arrives, carry must
// still close cleanly once CarryoverTimeout elapses.
func TestRelayFirstCarryoverConeCallerSymmetricNode(t *testing.T) {
	t.Parallel()

	t.Run("reverse_punch_after_relay_win", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		key := testHostKey(t)
		tok := "prflx-cone-caller-sym-node-tok"
		node := startTestNode(t, key, tok, echoBackend)
		defer node.Sim.Close()

		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:           "node.tunn",
			HeadStart:        10 * time.Millisecond,
			WanWindow:        300 * time.Millisecond,
			CarryoverTimeout: 2 * time.Second,
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				ch <- &winner{kind: "relay", rw: nopDuplex{}}
			},
		}, tr)
		r.token = tok
		r.resumeMode = true

		pub, err := link.ParseEd25519HostKey(node.HostKeyLine)
		if err != nil {
			t.Fatal(err)
		}
		r.tlsx = pinTLSDirect(pub, tok, 0)

		callerAddr := r.packetConn().LocalAddr().(*net.UDPAddr)
		r.srflx = &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}

		// Symmetric node: p.wan == false and no WAN candidates advertised.
		p := peer{
			hostPub: pub,
			wan:     false,
			resume:  true,
		}

		w, carry, err := r.relayFirstRace(ctx, p)
		if err != nil {
			t.Fatalf("relayFirstRace: %v", err)
		}
		defer w.rw.Close()
		if w.kind != "relay" {
			t.Fatalf("initial winner = %q, want relay", w.kind)
		}
		if carry == nil {
			t.Fatal("carry channel is nil; cone caller with srflx must keep carryover alive for reverse PunchPing")
		}

		// Deliver the node's reverse PunchPing AFTER the relay winner settled.
		pingTarget := &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: callerAddr.Port}
		sendPingAndWaitPong(t, node.Sim, pingTarget, tok)

		select {
		case cw, ok := <-carry:
			if !ok || cw == nil {
				t.Fatalf("carry closed without reverse-punch winner (ok=%v)", ok)
			}
			defer cw.rw.Close()
			if cw.kind != "direct-wan" {
				t.Fatalf("carry winner kind = %q, want direct-wan", cw.kind)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for reverse-punch carryover winner")
		}
	})

	t.Run("no_reverse_punch_closes_on_timeout", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		key := testHostKey(t)
		pub := key.Public().(ed25519.PublicKey)
		tok := "prflx-cone-caller-timeout-tok"

		tr := newPRTransport(link.RelayResp{Error: "no peer relay"}, 0)
		r := newPeerRelayRunner(t, Config{
			Target:           "node.tunn",
			HeadStart:        10 * time.Millisecond,
			CarryoverTimeout: 100 * time.Millisecond,
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				ch <- &winner{kind: "relay", rw: nopDuplex{}}
			},
		}, tr)
		r.token = tok
		r.resumeMode = true
		r.tlsx = pinTLSDirect(pub, tok, 0)

		callerAddr := r.packetConn().LocalAddr().(*net.UDPAddr)
		r.srflx = &link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: callerAddr.Port}

		w, carry, err := r.relayFirstRace(ctx, peer{hostPub: pub, wan: false, resume: true})
		if err != nil {
			t.Fatalf("relayFirstRace: %v", err)
		}
		defer w.rw.Close()
		if carry == nil {
			t.Fatal("carry channel is nil")
		}

		select {
		case cw, ok := <-carry:
			if ok || cw != nil {
				t.Fatalf("carry yielded (%+v, ok=%v), want closed channel after timeout", cw, ok)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("carry did not close after CarryoverTimeout when no reverse PunchPing arrived")
		}
	})
}

func TestRelayFirstTrackCCarryoverAndNoDoubleUpgradeWait(t *testing.T) {
	t.Parallel()

	t.Run("track_c_carries_over_after_fast_central_relay_win", func(t *testing.T) {
		t.Parallel()
		cl, mgr := loopbackResumeClientDelayed(t, 150*time.Millisecond)
		ampNode := startTestNode(t, testHostKey(t), "tok-amp-carry", func(c net.Conn) {
			_ = mgr.Serve(softClose{c})
		})

		var streamCalls atomic.Int32
		releaseAMP := make(chan struct{})
		tr := &stubRelayTransport{
			RelayStreamFn: func(ctx context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				streamCalls.Add(1)
				select {
				case <-releaseAMP:
				case <-ctx.Done():
					return link.RelayResp{}, ctx.Err()
				}
				onOffer(link.RelayOffer{
					Name:          "amp-carry",
					Amp:           true,
					VNI:           530,
					Token:         "bind-carry",
					TargetHostKey: ampNode.HostKeyLine,
					PunchToken:    "tok-amp-carry",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: ampNode.Port}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}
		routes := make(chan link.Route, 8)
		r := newPeerRelayRunner(t, Config{
			Target:             "x",
			HeadStart:          10 * time.Millisecond,
			CarryoverTimeout:   3 * time.Second,
			CarryoverSwapDelay: -1,
			UpgradeDelay:       30 * time.Second,
			OnRoute:            func(rt link.Route) { routes <- rt },
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				ch <- &winner{kind: "relay", rw: nopDuplex{}}
			},
		}, tr)
		r.resumeMode = true

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		w, carry, err := r.relayFirstRace(ctx, peer{})
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("relayFirstRace = (%+v, %v), want relay winner", w, err)
		}
		if carry == nil {
			t.Fatal("carry = nil, want non-nil carry for Track C peer-relay carryover")
		}
		r.setPathTier(pathRelay)
		r.setRouteKind("relay")

		// Release AMP offer AFTER Track A already won: Track C must stay alive
		// under dt.ctx and deliver onto carry without a second RelayStream.
		close(releaseAMP)
		r.carryoverSwap(ctx, cl, carry)

		if r.currentTier() != pathPeerRelay {
			t.Fatalf("tier = %v, want pathPeerRelay (Track C carryover)", r.currentTier())
		}
		if got := r.pathCtrl.activePeerRelayName(); got != "amp-carry" {
			t.Fatalf("activePeerRelayName = %q, want amp-carry", got)
		}
		if got := streamCalls.Load(); got != 1 {
			t.Fatalf("RelayStream calls = %d, want 1 (no duplicate signaling)", got)
		}
	})

	t.Run("upgrade_delay_subtracts_carryover_elapsed_no_4s_stacking", func(t *testing.T) {
		t.Parallel()
		cl, _ := loopbackResumeClient(t)
		clock := newFakeClock(time.Unix(1_700_000_000, 0))
		probed := make(chan struct{}, 2)
		r := newPeerRelayRunner(t, Config{
			Target:           "x",
			DisablePeerRelay: true,
			UpgradeDelay:     2 * time.Second,
			UpgradeWindow:    500 * time.Millisecond,
			learnPeer: func(context.Context) (peer, error) {
				select {
				case probed <- struct{}{}:
				default:
				}
				return peer{}, errors.New("no direct")
			},
		}, newPRTransport(link.RelayResp{Error: "no peer relay"}, 0))
		r.now = clock.Now
		r.newTimer = clock.NewTimer
		r.setPathTier(pathRelay)

		carry := make(chan *winner)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := r.startUpgradeWithCarry(ctx, cl, carry)

		// Simulate carryover running for 2s (DefaultCarryoverTimeout) and closing empty.
		clock.Advance(2 * time.Second)
		close(carry)

		// upgradeLoop must subtract the 2s elapsed during carryover from its
		// 2s UpgradeDelay (delay == 0) and probe immediately without advancing
		// the clock another 2s (= 4s total).
		select {
		case <-probed:
		case <-time.After(3 * time.Second):
			t.Fatal("upgradeLoop did not probe immediately after 2s carryover elapsed")
		}
		cancel()
		<-done
	})
}

type logHookWriter struct {
	onWrite func(string)
}

func (w *logHookWriter) Write(p []byte) (int, error) {
	if w.onWrite != nil {
		w.onWrite(string(p))
	}
	return len(p), nil
}

// TestRelayFirstCarryoverRedialCancelsAndNoSrflxRace verifies two invariants
// when a Relay-First session drops and enters redialWithReason while Track C
// peer-relay carryover is still active:
//  1. redialWithReason cancels the obsolete carryover context promptly without
//     blocking on a slow or hanging Track C signaling stream.
//  2. Track C offer delivery (launchPeerRelayOpts) reads its immutable
//     raceRun.callerSrflx snapshot instead of runner.srflx, so overlapping
//     redialWithReason -> learnPeerOpts mutating runner.srflx produces zero
//     data races and still evaluates srflx reachability against the race's
//     snapshotted callerSrflx.
func TestRelayFirstCarryoverRedialCancelsAndNoSrflxRace(t *testing.T) {
	t.Parallel()

	t.Run("redial_cancels_carryover_promptly_and_nonblocking", func(t *testing.T) {
		t.Parallel()
		streamStarted := make(chan struct{})
		streamCanceled := make(chan struct{})
		unblockStream := make(chan struct{})
		var streamCalls atomic.Int32
		tr := &stubRelayTransport{
			DialRelayFn: func(context.Context) (link.Duplex, error) {
				return nopDuplex{}, nil
			},
			RelayStreamFn: func(ctx context.Context, _ link.RelayReq, _ func(link.RelayOffer) bool) (link.RelayResp, error) {
				if streamCalls.Add(1) == 1 {
					close(streamStarted)
					<-ctx.Done()
					close(streamCanceled)
					// Stay blocked after cancellation to prove redialWithReason
					// does not wait for a slow signaling transport to unwind.
					<-unblockStream
					return link.RelayResp{}, ctx.Err()
				}
				return link.RelayResp{Error: "no peer relay"}, nil
			},
		}
		r := newPeerRelayRunner(t, Config{
			Target:           "x",
			HeadStart:        10 * time.Millisecond,
			CarryoverTimeout: 5 * time.Second,
		}, tr)
		r.resumeMode = true

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		w, carry, err := r.relayFirstRace(ctx, peer{})
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("relayFirstRace = (%+v, %v), want relay winner", w, err)
		}
		defer w.rw.Close()
		if carry == nil {
			t.Fatal("carry = nil, want non-nil carryover channel")
		}

		select {
		case <-streamStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("Track C RelayStream did not start")
		}
		select {
		case <-streamCanceled:
			t.Fatal("carryover context canceled prematurely before redial")
		default:
		}

		// Trigger redial while Track C is still active and pinned behind unblockStream.
		conn, err := r.redialWithReason(ctx, errors.New("transport drop"))
		if err != nil {
			t.Fatalf("redialWithReason: %v", err)
		}
		_ = conn.Close()

		// Carryover context must have been canceled promptly (well under 5s timeout).
		select {
		case <-streamCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("redialWithReason did not cancel obsolete carryover context promptly")
		}

		// Unblock the stream goroutine and confirm carryover drains cleanly and
		// clears carryoverCancel.
		close(unblockStream)
		select {
		case cw, ok := <-carry:
			if ok && cw != nil {
				cw.close()
			}
		case <-time.After(2 * time.Second):
			t.Fatal("carry channel did not close after carryover cancellation")
		}
		r.carryoverMu.Lock()
		stillSet := r.carryoverCancel != nil
		r.carryoverMu.Unlock()
		if stillSet {
			t.Fatal("carryoverCancel was not cleared after directTracker finished")
		}
	})

	t.Run("concurrent_track_c_launch_peer_relay_and_redial_learn_no_srflx_race", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		hostKeyLine := authKeyLine(t, key)

		releaseOffer := make(chan struct{})
		dialingPeerRelay := make(chan struct{}, 1)
		var dialRelayCalls atomic.Int32
		var peerRelayDialed atomic.Int32
		var punchCalls atomic.Int32

		tr := &stubRelayTransport{
			StartPunchFn: func(context.Context) (link.RelayPunch, error) {
				punchCalls.Add(1)
				return &linktest.PunchFunc{
					ExchangeFn: func(link.PunchReq) (link.PunchResp, error) {
						return link.PunchResp{
							OK:      true,
							HostKey: hostKeyLine,
							Resume:  true,
						}, nil
					},
				}, nil
			},
			DialRelayFn: func(context.Context) (link.Duplex, error) {
				switch dialRelayCalls.Add(1) {
				case 1:
					// Track A initial central-relay win.
					return nopDuplex{}, nil
				case 2:
					// Transient non-fail-fast error inside fastRedial so
					// redialWithReason falls through to learn() -> learnPeerOpts
					// and mutates r.srflx / r.srflx6.
					return nil, errors.New("transient relay hiccup")
				default:
					// Fallback raceRedial central-relay recovery.
					return nopDuplex{}, nil
				}
			},
			RelayStreamFn: func(ctx context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				select {
				case <-releaseOffer:
				case <-ctx.Done():
					return link.RelayResp{}, ctx.Err()
				}
				onOffer(link.RelayOffer{
					Name:          "pr-carry-race",
					Amp:           false,
					VNI:           612,
					Token:         "bind-carry-race",
					TargetHostKey: hostKeyLine,
					PunchToken:    "tok-carry-race",
					// Non-AMP srflx-only offer: peerRelayTargetTimeoutOpts requires
					// a non-nil callerSrflx to dial it, proving launchPeerRelayOpts
					// observed the race's snapshotted callerSrflx even while redial's
					// learnPeerOpts concurrently resets r.srflx to nil.
					Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.2", Port: 41000}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}

		r := newPeerRelayRunner(t, Config{
			Target:           "x",
			Debug:            true,
			HeadStart:        10 * time.Millisecond,
			WanWindow:        20 * time.Millisecond,
			PeerRelayWindow:  20 * time.Millisecond,
			CarryoverTimeout: 3 * time.Second,
			// Disable STUN so learnPeerOpts writes r.srflx = nil immediately.
			StunPrimary:   "off",
			StunSecondary: "off",
			Log: &logHookWriter{onWrite: func(line string) {
				if strings.Contains(line, "peer-relay: dialing pr-carry-race") {
					select {
					case dialingPeerRelay <- struct{}{}:
					default:
					}
				}
			}},
		}, tr)
		r.resumeMode = true
		r.srflx = &link.Candidate{Type: "srflx", Host: "198.51.100.1", Port: 40000}
		r.dialFn = func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
			peerRelayDialed.Add(1)
			return nil, errors.New("probe done")
		}

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		w, carry, err := r.relayFirstRace(ctx, peer{})
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("relayFirstRace = (%+v, %v), want relay winner", w, err)
		}
		defer w.rw.Close()
		if carry == nil {
			t.Fatal("carry = nil, want non-nil carryover channel")
		}

		// Trigger Track C offer delivery; as soon as launchPeerRelayOpts logs its
		// entry (strictly before peerRelayTargetTimeoutOpts reads callerSrflx),
		// run redialWithReason -> learnPeerOpts concurrently with zero happens-before
		// edge between launchPeerRelayOpts's read and learnPeerOpts's write of r.srflx.
		close(releaseOffer)
		select {
		case <-dialingPeerRelay:
		case <-time.After(2 * time.Second):
			t.Fatal("Track C did not reach launchPeerRelayOpts")
		}

		conn, err := r.redialWithReason(ctx, errors.New("transport drop"))
		if err != nil {
			t.Fatalf("redialWithReason: %v", err)
		}
		_ = conn.Close()

		select {
		case cw, ok := <-carry:
			if ok && cw != nil {
				cw.close()
			}
		case <-time.After(2 * time.Second):
			t.Fatal("carry channel did not close")
		}

		if punchCalls.Load() == 0 {
			t.Fatal("expected redialWithReason to fall through fastRedial into learnPeerOpts")
		}
		if peerRelayDialed.Load() == 0 {
			t.Fatal("expected Track C launchPeerRelayOpts to dial srflx candidate using snapshotted callerSrflx")
		}
	})
}
