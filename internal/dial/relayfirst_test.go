package dial

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/natlab"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/resume"
)

// nopDuplex is a do-nothing duplex for a relay winner whose bytes a test never
// reads: it lets relayFirstRace hand back a relay path without a live endpoint.
type nopDuplex struct{}

func (nopDuplex) Read([]byte) (int, error)    { return 0, io.EOF }
func (nopDuplex) Write(b []byte) (int, error) { return len(b), nil }
func (nopDuplex) Close() error                { return nil }
func (nopDuplex) CloseWrite() error           { return nil }

// TestRelayFirstEnabled pins the gate: the Relay-First race needs the resume
// engine and is disabled by TUNN_UPGRADE=false or TUNN_RELAY_FIRST=false.
func TestRelayFirstEnabled(t *testing.T) {
	cases := []struct {
		name    string
		resume  bool
		upgrade string
		relay1  string
		want    bool
	}{
		{"default-on", true, "", "", true},
		{"no-resume", false, "", "", false},
		{"upgrade-off", true, "0", "", false},
		{"relay-first-off", true, "", "0", false},
		{"both-on", true, "1", "1", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TUNN_UPGRADE", tc.upgrade)
			t.Setenv("TUNN_RELAY_FIRST", tc.relay1)
			r := &runner{resumeMode: tc.resume}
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
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond,
		WanWindow: 700 * time.Millisecond, PeerRelayWindow: 600 * time.Millisecond,
	}, tr)
	r.cfg.TicketCachePath = filepath.Join(t.TempDir(), "ticket.json")
	r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
		ch <- &winner{kind: "relay", rw: nopDuplex{}}
	}

	// A blackholed WAN candidate: the direct track can never win, so the relay
	// must win the race on its own.
	p := peer{wan: true, cands: []proto.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	start := time.Now()
	w, carry, err := r.relayFirstRace(ctx, p)
	if err != nil {
		t.Fatalf("relayFirstRace: %v", err)
	}
	if d := time.Since(start); d > 100*time.Millisecond {
		t.Errorf("relay won after %s; Relay-First must not wait out the WAN (700ms) + peer-relay (600ms) windows", d)
	}
	if w == nil || w.kind != "relay" {
		t.Fatalf("winner = %+v, want the relay", w)
	}
	if carry == nil {
		t.Fatal("relayFirstRace returned a nil carry; the in-flight direct attempt must be handed to pipeResume")
	}
}

// TestRelayFirstLanWinsWithoutRelay is the PRD's LAN head-start case: a
// reachable same-host (loopback) LAN candidate wins on direct, and the relay is
// never dialed.
func TestRelayFirstLanWinsWithoutRelay(t *testing.T) {
	key := testHostKey(t)
	node := startTestNode(t, key, "", echoBackend)
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{Target: "x", HeadStart: 200 * time.Millisecond}, tr)
	r.tlsx = pinTLSDirect(key.Public().(ed25519.PublicKey), "", 0)

	var relayStarts atomic.Int32
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayStarts.Add(1) }

	p := peer{cands: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: node.port}}}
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

// TestRelayFirstCarryover is the PRD's "carryover upgrade without second punch"
// case, driven through Run: the relay wins first while the direct-wan probe is
// still in flight, and the settled direct winner is swapped in with
// resume.Client.SwapTransport — one punch cycle only (learnPeer called once), one
// node session, and byte-for-byte integrity across a mid-stream swap.
func TestRelayFirstCarryover(t *testing.T) {
	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	node := startTestNode(t, key, "", func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

	var learns atomic.Int32
	routes := make(chan Route, 8)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "tunn.sh+gpu", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart: 50 * time.Millisecond,
			// No background upgrade within the test: a single learn proves the
			// carryover swap ran without a second punch cycle.
			UpgradeDelay:       60 * time.Second,
			CarryoverTimeout:   5 * time.Second,
			CarryoverSwapDelay: -1,
			OnRoute:          func(rt Route) { routes <- rt },
			learnPeer: func(context.Context) (peer, error) {
				learns.Add(1)
				return peer{
					resume:  true,
					wan:     true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []proto.Candidate{{Type: "srflx", Host: "127.0.0.1", Port: node.port}},
				}, nil
			},
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				c, srv := net.Pipe()
				go func() { _ = mgr.Serve(softClose{srv}) }()
				ch <- &winner{kind: "relay", rw: pipeDuplex{c}}
			},
		})
	}()

	if _, err := pw.Write([]byte("first\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("first\n"), 10*time.Second) {
		t.Fatalf("no echo on the initial relay path; got %q", out.String())
	}
	// The session must have started on the relay so the carryover has a target.
	select {
	case rt := <-routes:
		if rt.Kind != "relay" {
			t.Fatalf("initial route = %q, want relay", rt.Kind)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no initial route was reported")
	}

	// Wait for the carryover swap to promote the session to the direct path.
	deadline := time.After(10 * time.Second)
	var upgraded bool
	for !upgraded {
		select {
		case rt := <-routes:
			if rt.Kind == "direct" || rt.Kind == "direct-wan" {
				upgraded = true
			}
		case <-deadline:
			t.Fatalf("no carryover upgrade to a direct path; got %q", out.String())
		}
	}

	// Keep streaming across the swap and assert exact byte integrity.
	if _, err := pw.Write([]byte("second\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("first\nsecond\n"), 10*time.Second) {
		t.Fatalf("no echo after the carryover upgrade; got %q", out.String())
	}
	if got := out.String(); got != "first\nsecond\n" {
		t.Fatalf("carryover echo = %q, want %q", got, "first\nsecond\n")
	}
	if n := learns.Load(); n != 1 {
		t.Errorf("learnPeer (punch) ran %d time(s); the carryover must reuse the in-flight attempt, not punch again", n)
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Errorf("node holds %d sessions, want 1 (the swap must reattach, not start a new session)", n)
	}
	cancel()
	<-done
}

// TestRelayFirstDisabledSequential proves the opt-out: with TUNN_RELAY_FIRST=0
// the relay is deferred until the WAN window elapses, exactly like the
// sequential race (contrast TestRelayFirstInstantRelay, where it starts at once).
func TestRelayFirstDisabledSequential(t *testing.T) {
	t.Setenv("TUNN_RELAY_FIRST", "0")
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	signaled := make(chan time.Duration, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()

	go func() {
		start := time.Now()
		_ = Run(ctx, Config{
			Relay: "relay", Target: "tunn.sh+gpu", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: strings.NewReader(""), Stdout: io.Discard, Log: io.Discard,
			HeadStart: 20 * time.Millisecond, WanWindow: 300 * time.Millisecond,
			RelayTransport: tr,
			learnPeer: func(context.Context) (peer, error) {
				return peer{resume: true, wan: true,
					cands: []proto.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}, nil
			},
			startRelayFn: func(context.Context, chan<- *winner) { signaled <- time.Since(start) },
		})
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
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", CarryoverTimeout: 5 * time.Second,
		WanWindow: 2 * time.Second,
	}, tr)
	r.cfg.TicketCachePath = filepath.Join(t.TempDir(), "ticket.json")
	r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
		ch <- &winner{kind: "relay", rw: nopDuplex{}}
	}

	base := runtime.NumGoroutine()
	ctx, cancel := context.WithCancel(context.Background())
	w, carry, err := r.relayFirstRace(ctx, peer{wan: true, cands: []proto.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}})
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
	deadline := time.Now().Add(3 * time.Second)
	for {
		if runtime.NumGoroutine() <= base+2 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutines did not settle after cancellation: base=%d now=%d", base, runtime.NumGoroutine())
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// TestRelayFirstCarryoverOverWAN drives the same carryover path over the
// in-process virtual WAN with a 15ms one-way RTT: the relay wins instantly and
// the in-flight direct-wan attempt carries the live session over while a
// bidirectional transfer is in flight, with zero dropped or corrupted bytes.
func TestRelayFirstCarryoverOverWAN(t *testing.T) {
	w := natlab.New(21)
	key := testHostKey(t)
	callerEP := w.Add("caller", natlab.Public)
	nodeEP := w.Add("node", natlab.Public)
	defer callerEP.Close()
	defer nodeEP.Close()
	const oneWay = 15 * time.Millisecond
	callerEP.SetImpairment(natlab.Impairment{Latency: oneWay})
	nodeEP.SetImpairment(natlab.Impairment{Latency: oneWay})

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

	var learns atomic.Int32
	routes := make(chan Route, 8)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "tunn.sh+gpu", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: "off",
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart:        20 * time.Millisecond,
			UpgradeDelay:       60 * time.Second,
			CarryoverTimeout:   5 * time.Second,
			CarryoverSwapDelay: -1,
			OnRoute:          func(rt Route) { routes <- rt },
			newSocket:        func() (net.PacketConn, error) { return callerEP, nil },
			learnPeer: func(context.Context) (peer, error) {
				learns.Add(1)
				return peer{resume: true, wan: true, hostPub: key.Public().(ed25519.PublicKey),
					cands: []proto.Candidate{candOf("srflx", nodeEP.PublicAddr())}}, nil
			},
			startRelayFn: func(_ context.Context, ch chan<- *winner) {
				c, srv := net.Pipe()
				go func() { _ = mgr.Serve(softClose{srv}) }()
				ch <- &winner{kind: "relay", rw: pipeDuplex{c}}
			},
		})
	}()

	if _, err := pw.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("hello\n"), 10*time.Second) {
		t.Fatalf("no echo on the initial relay path; got %q", out.String())
	}
	deadline := time.After(10 * time.Second)
	var upgraded bool
	for !upgraded {
		select {
		case rt := <-routes:
			if rt.Kind == "direct" || rt.Kind == "direct-wan" {
				upgraded = true
			}
		case <-deadline:
			t.Fatalf("no carryover upgrade over the impaired WAN; got %q", out.String())
		}
	}
	if _, err := pw.Write([]byte("world\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("hello\nworld\n"), 10*time.Second) {
		t.Fatalf("no echo after the carryover upgrade over the impaired WAN; got %q", out.String())
	}
	if got := out.String(); got != "hello\nworld\n" {
		t.Fatalf("carryover echo = %q, want %q", got, "hello\nworld\n")
	}
	if n := learns.Load(); n != 1 {
		t.Errorf("learnPeer (punch) ran %d time(s); want 1 (carryover, no second punch)", n)
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Errorf("node holds %d sessions, want 1", n)
	}
	cancel()
	<-done
}

// TestRelayFirstPeerRelayWins: an in-room relay the signaling offers and that
// answers the caller's leg wins the initial Relay-First race with kind
// peer-relay, and the central relay is NEVER started — the peer relay must win
// the initial race deterministically, not just the later background upgrade.
func TestRelayFirstPeerRelayWins(t *testing.T) {
	relay := startTestNode(t, testHostKey(t), "tokA", echoBackend)
	off := proto.RelayOffer{
		Name:       "r1",
		HostKey:    relay.hostKeyLine,
		Candidates: []proto.Candidate{{Type: "host", Host: "127.0.0.1", Port: relay.port}},
		Token:      "tokA",
	}
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{off}}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 3 * time.Second,
	}, tr)

	var relayStarts atomic.Int32
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayStarts.Add(1) }

	// No WAN path: the peer relay is the only direct rung, so a win cannot be
	// masked by the direct track and the carry is closed.
	p := peer{cands: []proto.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	w, carry, err := r.relayFirstRace(ctx, p)
	if err != nil {
		t.Fatalf("relayFirstRace: %v", err)
	}
	if w == nil || w.kind != "peer-relay" {
		t.Fatalf("winner = %+v, want the in-room peer relay", w)
	}
	if carry != nil {
		t.Error("a peer-relay win handed back a carry channel with no WAN path")
	}
	if n := relayStarts.Load(); n != 0 {
		t.Errorf("the central relay was started %d time(s) on a peer-relay win; want 0", n)
	}
	defer w.rw.Close()
}

// TestRelayFirstNoOfferStartsRelayImmediately: when the signaling answers "no
// peer relay" the central relay starts at once — the peer-relay window must not
// be spent (the instant-relay property behind TestRelayFirstInstantRelay).
func TestRelayFirstNoOfferStartsRelayImmediately(t *testing.T) {
	tr := &prTransport{resp: proto.RelayResp{Error: "no peer relay"}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 2 * time.Second,
	}, tr)

	relayCh := make(chan time.Duration, 1)
	start := time.Now()
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- time.Since(start) }

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { _, _, _ = r.relayFirstRace(ctx, peer{}) }()

	select {
	case d := <-relayCh:
		if d > 500*time.Millisecond {
			t.Errorf("relay started after %s; a no-offer room must skip the peer-relay window", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the relay was never started")
	}
	if tr.calls.Load() != 1 {
		t.Errorf("peer-relay signaling calls = %d, want 1", tr.calls.Load())
	}
}

// TestRelayFirstOfferedButDeadWaitsWindow: a relay the signaling offers whose
// leg never answers (an unreachable candidate) still gets its full window; the
// central relay starts only after it.
func TestRelayFirstOfferedButDeadWaitsWindow(t *testing.T) {
	off := proto.RelayOffer{
		Name:       "r1",
		HostKey:    authKeyLine(t, testHostKey(t)),
		Candidates: []proto.Candidate{{Type: "host", Host: "192.0.2.1", Port: 9}},
		Token:      "tok",
	}
	tr := &prTransport{resp: proto.RelayResp{OK: true, Relays: []proto.RelayOffer{off}}}
	r := newPeerRelayRunner(t, Config{
		Target: "x", HeadStart: 20 * time.Millisecond, PeerRelayWindow: 400 * time.Millisecond,
	}, tr)

	relayCh := make(chan time.Duration, 1)
	start := time.Now()
	r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- time.Since(start) }

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { _, _, _ = r.relayFirstRace(ctx, peer{}) }()

	select {
	case d := <-relayCh:
		if d < 350*time.Millisecond {
			t.Errorf("relay started after %s; the peer-relay window (~400ms) should elapse first", d)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the relay was never started")
	}
}

// fixedPunch is a RelayPunch that answers every exchange with a fixed response.
type fixedPunch struct{ resp proto.PunchResp }

func (p fixedPunch) Exchange(proto.PunchReq) (proto.PunchResp, error) { return p.resp, nil }
func (p fixedPunch) Close() error                                     { return nil }

// punchCountTransport is a RelayTransport that counts each punch signaling
// round (StartPunch) so a test can prove the carryover upgrade reuses the
// in-flight direct attempt instead of punching a second time.
type punchCountTransport struct {
	punches atomic.Int32
	resp    proto.PunchResp
	relay   func() (duplex, error)
}

func (t *punchCountTransport) StartPunch(context.Context) (RelayPunch, error) {
	t.punches.Add(1)
	return fixedPunch{t.resp}, nil
}

func (t *punchCountTransport) DialRelay(context.Context) (duplex, error) { return t.relay() }

func (t *punchCountTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay"}, nil
}

// TestRelayFirstCarryoverSinglePunch counts the actual punch signaling: the
// session lands on the relay first while the initial direct-wan probe is still
// in flight, and the carryover swap promotes it with exactly ONE punch round —
// no second PunchReq from the background upgrade.
func TestRelayFirstCarryoverSinglePunch(t *testing.T) {
	t.Setenv("TUNN_PEER_RELAY", "0")
	w := natlab.New(22)
	key := testHostKey(t)
	callerEP := w.Add("caller", natlab.Cone)
	nodeEP := w.Add("node", natlab.Public)
	defer callerEP.Close()
	defer nodeEP.Close()
	callerEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
	nodeEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
	primary, secondary := natStunServers(w)

	mgr := resume.NewManager(resume.ServerDefaults())
	defer mgr.Close()
	echoAndOwn(mgr, "")
	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) { _ = mgr.Serve(softClose{c}) })

	tr := &punchCountTransport{
		resp: proto.PunchResp{
			OK: true, HostKey: authKeyLine(t, key), Resume: true,
			Candidates: []proto.Candidate{candOf("srflx", nodeEP.PublicAddr())},
		},
		relay: func() (duplex, error) {
			c, srv := net.Pipe()
			go func() { _ = mgr.Serve(softClose{srv}) }()
			return pipeDuplex{c}, nil
		},
	}

	routes := make(chan Route, 8)
	pr, pw := io.Pipe()
	out := &bufWriter{}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- Run(ctx, Config{
			Relay: "relay", Target: "tunn.sh+gpu", Port: "22", SSH: []string{"false"},
			CacheDir: t.TempDir(), StunPrimary: primary, StunSecondary: secondary,
			Stdin: pr, Stdout: out, Log: io.Discard,
			HeadStart: 20 * time.Millisecond, WanWindow: 3 * time.Second,
			UpgradeDelay:       60 * time.Second,
			CarryoverTimeout:   5 * time.Second,
			CarryoverSwapDelay: -1,
			OnRoute:          func(rt Route) { routes <- rt },
			RelayTransport:   tr,
			newSocket:        func() (net.PacketConn, error) { return callerEP, nil },
		})
	}()

	if _, err := pw.Write([]byte("hi\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("hi\n"), 10*time.Second) {
		t.Fatalf("no echo on the initial relay path; got %q", out.String())
	}
	deadline := time.After(10 * time.Second)
	var upgraded bool
	for !upgraded {
		select {
		case rt := <-routes:
			if rt.Kind == "direct" || rt.Kind == "direct-wan" {
				upgraded = true
			}
		case <-deadline:
			t.Fatalf("no carryover upgrade; got %q", out.String())
		}
	}
	if _, err := pw.Write([]byte("bye\n")); err != nil {
		t.Fatal(err)
	}
	if !out.waitFor(len("hi\nbye\n"), 10*time.Second) {
		t.Fatalf("no echo after the carryover upgrade; got %q", out.String())
	}
	if got := out.String(); got != "hi\nbye\n" {
		t.Fatalf("echo = %q, want %q", got, "hi\nbye\n")
	}
	if n := tr.punches.Load(); n != 1 {
		t.Errorf("punch signaling ran %d time(s); the carryover must reuse the in-flight attempt (1 punch)", n)
	}
	if n := mgr.SessionCount(); n != 1 {
		t.Errorf("node holds %d sessions, want 1", n)
	}
	cancel()
	<-done
}

// TestRelayFirstRaceCancelAbortsDetachedRelay verifies that cancelling ctx
// while relayFirstRace has a detached DialRelay in flight aborts that relay
// transport instead of leaking it.
func TestRelayFirstRaceCancelAbortsDetachedRelay(t *testing.T) {
	t.Setenv("TUNN_PEER_RELAY", "0")
	tr := &blockingRelayTransport{
		started: make(chan struct{}),
		ctxDone: make(chan struct{}),
	}
	r := &runner{
		cfg:        Config{Target: "tunn.sh+gpu", Log: io.Discard, HeadStart: 10 * time.Millisecond},
		transport:  tr,
		count:      newCounter(),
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
