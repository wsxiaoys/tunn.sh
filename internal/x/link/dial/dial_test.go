package dial

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"github.com/quic-go/quic-go"
	"io"
	"log"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/netiface"
	"tunn.sh/internal/x/stun"
)

// TestRunDirect proves the direct leg wins over QUIC: with a candidate serving
// the rung-2 preface, the bytes are echoed back over the QUIC stream and the
// relay fallback is never invoked (zero relay bytes).
func TestRunDirect(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := punchRespJSON(node.HostKeyLine, "host", "127.0.0.1", node.Port)
	tr := newFakeRelayTransport(resp, true)

	var out bytes.Buffer
	start := time.Now()
	err := runDialSplice(context.Background(), Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		RelayTransport: tr,
	}, strings.NewReader("hello\n"), &out)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if out.String() != "hello\n" {
		t.Fatalf("echo = %q, want %q", out.String(), "hello\n")
	}
	if d := time.Since(start); d >= time.Second {
		t.Errorf("direct link took %s; it should not wait for the relay", d)
	}
	if tr.relayDialed.Load() != 0 {
		t.Errorf("the relay fallback ran %d time(s) on a direct link", tr.relayDialed.Load())
	}
}

// TestRunFallback proves an unreachable candidate falls back to the relay: the
// relay leg is used and the node's banner plus the echoed bytes come back.
func TestRunFallback(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := punchRespJSON(node.HostKeyLine, "host", "127.0.0.1", 1) // an unreachable port
	tr := newFakeRelayTransport(resp, true)

	var out bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      50 * time.Millisecond,
		RelayTransport: tr,
	}, strings.NewReader("hello\n"), &out)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if !strings.Contains(out.String(), "SSH-2.0-fake") || !strings.Contains(out.String(), "hello\n") {
		t.Fatalf("relay output = %q", out.String())
	}
	if tr.relayDialed.Load() == 0 {
		t.Errorf("the relay fallback did not run")
	}
}

// TestRunNoPath: a refused punch and a relay that dies makes Run return an
// error instead of hanging.
func TestRunNoPath(t *testing.T) {
	t.Parallel()
	tr := newFakeRelayTransport(`{"ok":false,"error":"no such node"}`, false)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := runDialSplice(ctx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      20 * time.Millisecond,
		RelayTransport: tr,
	}, strings.NewReader(""), io.Discard)
	if err == nil {
		t.Fatal("Dial with no path returned nil")
	}
}

// TestRunRequiresRelayTransport verifies that Dial rejects a nil RelayTransport.
func TestRunRequiresRelayTransport(t *testing.T) {
	t.Parallel()
	_, err := Dial(context.Background(), Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		Log: io.Discard,
	})
	if err == nil || !strings.Contains(err.Error(), "RelayTransport") {
		t.Fatalf("Dial(nil RelayTransport) = %v, want RelayTransport required error", err)
	}
}

// TestOrderCandidates: a candidate on a local subnet is ranked before a remote
// one, and an unparsable host last.
func TestOrderCandidates(t *testing.T) {
	t.Parallel()
	local := netiface.List()
	cands := []link.Candidate{
		{Type: "host", Host: "203.0.113.5", Port: 22},
		{Type: "host", Host: "not-an-ip", Port: 22},
	}
	if len(local) > 0 {
		cands = append(cands, link.Candidate{Type: "host", Host: local[0].IP.String(), Port: 22})
	}
	got := orderCandidates(cands)
	if len(got) != len(cands) {
		t.Fatalf("orderCandidates returned %d candidates, want %d", len(got), len(cands))
	}
	if got[len(got)-1].Host != "not-an-ip" {
		t.Errorf("unparsable host not last: %+v", got)
	}
	if len(local) > 0 && got[0].Host != local[0].IP.String() {
		t.Errorf("same-subnet candidate not first: %+v", got)
	}
}

// TestStunLegs: dial's relay splitting feeds stun.ResolveLegs so an explicit
// server wins, then (for the primary) the relay host or "off" for a loopback
// relay; secondaries fall back to DefaultSecondaries.
func TestStunLegs(t *testing.T) {
	t.Parallel()
	host, _ := link.SplitRelayHostPort("tunn.sh")
	p, secs := stun.ResolveLegs(stun.LegsConfig{RelayHost: host})
	if p != "tunn.sh:3478" {
		t.Errorf("relay-derived primary = %q", p)
	}
	if len(secs) != len(stun.DefaultSecondaries) || secs[0] != stun.DefaultSecondaries[0] {
		t.Errorf("secondary default = %v, want %v", secs, stun.DefaultSecondaries)
	}
	p, _ = stun.ResolveLegs(stun.LegsConfig{Primary: "1.2.3.4:3478", RelayHost: host})
	if p != "1.2.3.4:3478" {
		t.Errorf("explicit primary = %q", p)
	}
	loopHost, _ := link.SplitRelayHostPort("127.0.0.1:2222")
	p, _ = stun.ResolveLegs(stun.LegsConfig{RelayHost: loopHost})
	if p != "off" {
		t.Errorf("loopback primary = %q, want off", p)
	}
	p, _ = stun.ResolveLegs(stun.LegsConfig{Primary: "9.9.9.9:3478", RelayHost: loopHost})
	if p != "9.9.9.9:3478" {
		t.Errorf("explicit primary over loopback = %q", p)
	}
}

// TestRaceSkipsWanWhenNotPunchable: with no host candidates and WAN punching
// unavailable, the race goes straight to the relay (no extra wait) instead of
// probing the srflx.
func TestRaceSkipsWanWhenNotPunchable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := &runner{cfg: Config{Target: "x", HeadStart: 50 * time.Millisecond, WanWindow: 700 * time.Millisecond}}
		relayCh := make(chan struct{}, 1)
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

		p := peer{wan: false, cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		raceDone := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(raceDone)
			_, _ = r.race(ctx, p)
		}()
		defer func() {
			cancel()
			<-raceDone
		}()
		select {
		case <-relayCh:
			if d := time.Since(start); d > 400*time.Millisecond {
				t.Errorf("relay started after %s; a non-punchable node should skip the WAN window", d)
			}
		case <-time.After(1 * time.Second):
			t.Fatal("relay was not started; WAN window was not skipped")
		}
	})
}

// TestRaceUsesWanWindowWhenPunchable: with a punchable node and a srflx
// candidate, the relay is deferred until the WAN window elapses (so the punch
// gets its chance).
func TestRaceUsesWanWindowWhenPunchable(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := &runner{
			cfg:  Config{Target: "x", HeadStart: 30 * time.Millisecond, WanWindow: 300 * time.Millisecond},
			tlsx: &tls.Config{},
			dialFn: func(ctx context.Context, _ net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			},
		}
		relayCh := make(chan struct{}, 1)
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

		p := peer{wan: true, cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		raceDone := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(raceDone)
			_, _ = r.race(ctx, p)
		}()
		defer func() {
			cancel()
			<-raceDone
		}()
		select {
		case <-relayCh:
			d := time.Since(start)
			if d < 300*time.Millisecond {
				t.Errorf("relay started after %s; want the WAN window (300ms) to elapse first", d)
			}
		case <-time.After(time.Second):
			t.Fatal("relay was never started")
		}
	})
}

// TestRaceSkipsHeadStartWithoutLocalLan: a node on another network still
// advertises private host addresses, but none shares a subnet with the caller,
// so the race must not spend the head start before escalating to the relay.
func TestRaceSkipsHeadStartWithoutLocalLan(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		r := &runner{cfg: Config{Target: "x", HeadStart: 600 * time.Millisecond}}
		relayCh := make(chan struct{}, 1)
		r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

		// A private address that cannot share a subnet with any real interface.
		p := peer{cands: []link.Candidate{{Type: "host", Host: "fd00:db8::1", Port: 9}}}
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		raceDone := make(chan struct{})
		start := time.Now()
		go func() {
			defer close(raceDone)
			_, _ = r.race(ctx, p)
		}()
		defer func() {
			cancel()
			<-raceDone
		}()
		select {
		case <-relayCh:
			if d := time.Since(start); d > 300*time.Millisecond {
				t.Errorf("relay started after %s; a non-local LAN candidate must not get the 600ms head start", d)
			}
		case <-time.After(time.Second):
			t.Fatal("relay was never started")
		}
	})
}

// TestRaceKeepsHeadStartForLocalLan: a loopback (same-host) host candidate, and
// any candidate on a local subnet, keep the full head start so a reachable LAN
// path wins the race before the relay is ever started.
func TestRaceKeepsHeadStartForLocalLan(t *testing.T) {
	t.Parallel()
	hosts := []string{"127.0.0.1"}
	if local := netiface.List(); len(local) > 0 {
		hosts = append(hosts, local[0].IP.String())
	}
	for _, host := range hosts {
		t.Run(host, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				r := &runner{
					cfg:  Config{Target: "x", HeadStart: 300 * time.Millisecond},
					tlsx: &tls.Config{},
					dialFn: func(ctx context.Context, _ net.Addr, _ *tls.Config, _ *quic.Config) (*quic.Conn, error) {
						<-ctx.Done()
						return nil, ctx.Err()
					},
				}
				relayCh := make(chan struct{}, 1)
				r.cfg.startRelayFn = func(context.Context, chan<- *winner) { relayCh <- struct{}{} }

				p := peer{cands: []link.Candidate{{Type: "host", Host: host, Port: 9}}}
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
				raceDone := make(chan struct{})
				start := time.Now()
				go func() {
					defer close(raceDone)
					_, _ = r.race(ctx, p)
				}()
				defer func() {
					cancel()
					<-raceDone
				}()
				select {
				case <-relayCh:
					if d := time.Since(start); d < 300*time.Millisecond {
						t.Errorf("relay started after %s; a local LAN candidate should get the full 300ms head start", d)
					}
				case <-time.After(time.Second):
					t.Fatal("relay was never started")
				}
			})
		})
	}
}

// TestIsLocalCandidate: loopback counts as local even though netiface.List omits
// it, a same-subnet address counts, and an off-subnet private address does not.
func TestIsLocalCandidate(t *testing.T) {
	t.Parallel()
	local := []netiface.Addr{{
		IP:     netip.MustParseAddr("192.168.1.10"),
		Prefix: netip.MustParsePrefix("192.168.1.0/24"),
	}}
	cases := []struct {
		host string
		want bool
	}{
		{"127.0.0.1", true},
		{"::1", true},
		{"192.168.1.50", true},
		{"192.0.2.1", false},
		{"10.9.9.9", false},
		{"not-an-ip", false},
	}
	for _, tc := range cases {
		got := isLocalCandidate(local, link.Candidate{Type: "host", Host: tc.host, Port: 9})
		if got != tc.want {
			t.Errorf("isLocalCandidate(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
	if !hasLocalLan(local, []link.Candidate{{Type: "host", Host: "192.0.2.1"}, {Type: "host", Host: "::1"}}) {
		t.Error("hasLocalLan missed a loopback candidate in the set")
	}
	if hasLocalLan(local, []link.Candidate{{Type: "host", Host: "192.0.2.1"}}) {
		t.Error("hasLocalLan reported a local match for an off-subnet address")
	}
}

// punchRespJSON marshals a node PunchResp embedding a host key and one candidate.
func punchRespJSON(hostKeyLine, typ, host string, port int) string {
	return fmt.Sprintf(`{"ok":true,"host_key":%q,"candidates":[{"type":%q,"host":%q,"port":%d}]}`,
		hostKeyLine, typ, host, port)
}

// blockingRelayTransport records when DialRelay starts and blocks until its
// detached context is cancelled.
type blockingRelayTransport struct {
	*stubRelayTransport
	started   chan struct{}
	ctxDone   chan struct{}
	startOnce sync.Once
	doneOnce  sync.Once
}

func newBlockingRelayTransport() *blockingRelayTransport {
	b := &blockingRelayTransport{
		started: make(chan struct{}),
		ctxDone: make(chan struct{}),
	}
	b.stubRelayTransport = &stubRelayTransport{
		StartPunchFn: func(context.Context) (link.RelayPunch, error) {
			return nil, errors.New("unused")
		},
		DialRelayFn: func(ctx context.Context) (duplex, error) {
			b.startOnce.Do(func() { close(b.started) })
			<-ctx.Done()
			b.doneOnce.Do(func() { close(b.ctxDone) })
			return nil, ctx.Err()
		},
	}
	return b
}

// TestRaceModeCancelAbortsDetachedRelay verifies that cancelling the race
// context aborts an in-flight detached DialRelay transport rather than leaking
// it.
func TestRaceModeCancelAbortsDetachedRelay(t *testing.T) {
	t.Parallel()
	tr := newBlockingRelayTransport()
	r := &runner{
		cfg:       Config{Target: "gpu.tunn", Log: io.Discard, HeadStart: 10 * time.Millisecond, DisablePeerRelay: true},
		transport: tr,
	}
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		_, err := r.race(ctx, peer{})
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
			t.Fatalf("race err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("race did not return after cancel")
	}
	select {
	case <-tr.ctxDone:
	case <-time.After(2 * time.Second):
		t.Fatal("detached DialRelay context was not cancelled when race context ended")
	}
}

func TestOrderCandidatesRankAndDedupe(t *testing.T) {
	t.Parallel()
	in := []link.Candidate{
		{Type: "host", Host: "not-an-ip", Port: 5000},
		{Type: "host", Host: "10.255.254.1", Port: 5000},
		{Type: "host", Host: "2001:db8::1", Port: 5000},
		{Type: "srflx", Host: "2001:db8::1", Port: 5000}, // duplicate (Host, Port)
		{Type: "host", Host: "127.0.0.1", Port: 5000},
	}
	got := orderCandidates(in)
	want := []string{"127.0.0.1", "2001:db8::1", "10.255.254.1", "not-an-ip"}
	if len(got) != len(want) {
		t.Fatalf("orderCandidates len = %d (%v), want %d (%v)", len(got), got, len(want), want)
	}
	for i, w := range want {
		if got[i].Host != w {
			t.Fatalf("orderCandidates[%d] = %q, want %q (all=%v)", i, got[i].Host, w, got)
		}
	}
}

func TestCandidatePartitionPublicHostAndV6Srflx(t *testing.T) {
	t.Parallel()
	cands := []link.Candidate{
		{Type: "host", Host: "10.255.254.2", Port: 5000},
		{Type: "host", Host: "fd00::1", Port: 5000},
		{Type: "host", Host: "2001:db8::2", Port: 5000},
		{Type: "srflx", Host: "2001:db8::2", Port: 5000},
		{Type: "srflx", Host: "198.51.100.2", Port: 40000},
	}
	lan := lanHostCandidates(cands)
	if len(lan) != 2 || lan[0].Host != "10.255.254.2" || lan[1].Host != "fd00::1" {
		t.Fatalf("lanHostCandidates = %+v, want private v4 + ULA only", lan)
	}
	wd := wanDirectCandidates(cands)
	if len(wd) != 1 || wd[0].Host != "2001:db8::2" || wd[0].Type != "srflx" {
		t.Fatalf("wanDirectCandidates = %+v, want deduped 2001:db8::2 srflx", wd)
	}
	wp := wanPunchCandidates(cands)
	if len(wp) != 1 || wp[0].Host != "198.51.100.2" {
		t.Fatalf("wanPunchCandidates = %+v, want 198.51.100.2 srflx", wp)
	}
}

func TestStageWindowsExitImmediatelyWhenAllProbesFail(t *testing.T) {
	t.Parallel()

	t.Run("headStart_exits_on_all_lan_fail", func(t *testing.T) {
		t.Parallel()
		r := &runner{
			cfg:  Config{Target: "x", Log: io.Discard, HeadStart: 5 * time.Second, DisablePeerRelay: true},
			tlsx: &tls.Config{},
			dialFn: func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
				return nil, errors.New("fast fail")
			},
		}
		relayStarted := make(chan time.Duration, 1)
		start := time.Now()
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			relayStarted <- time.Since(start)
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}
		p := peer{cands: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}}}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, err := r.race(ctx, p)
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("race = (%+v, %v), want relay", w, err)
		}
		if d := <-relayStarted; d >= 500*time.Millisecond {
			t.Fatalf("relay started after %s; headStart (5s) should exit immediately when all LAN probes fail", d)
		}
	})

	t.Run("wanWindow_exits_on_all_wan_fail", func(t *testing.T) {
		t.Parallel()
		r := &runner{
			cfg:  Config{Target: "x", Log: io.Discard, HeadStart: 10 * time.Millisecond, WanWindow: 5 * time.Second, DisablePeerRelay: true},
			tlsx: &tls.Config{},
			dialFn: func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
				return nil, errors.New("fast fail")
			},
		}
		relayStarted := make(chan time.Duration, 1)
		start := time.Now()
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			relayStarted <- time.Since(start)
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}
		p := peer{wan: true, cands: []link.Candidate{{Type: "srflx", Host: "203.0.113.9", Port: 9}}}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, err := r.race(ctx, p)
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("race = (%+v, %v), want relay", w, err)
		}
		if d := <-relayStarted; d >= 500*time.Millisecond {
			t.Fatalf("relay started after %s; wanWindow (5s) should exit immediately when all WAN probes fail", d)
		}
	})

	t.Run("holdPeerRelay_exits_on_all_peer_relay_fail", func(t *testing.T) {
		t.Parallel()
		key := testHostKey(t)
		tr := &stubRelayTransport{
			RelayStreamFn: func(_ context.Context, _ link.RelayReq, onOffer func(link.RelayOffer) bool) (link.RelayResp, error) {
				onOffer(link.RelayOffer{
					Name:          "r-fail",
					VNI:           520,
					Token:         "bind-fail",
					TargetHostKey: authKeyLine(t, key),
					PunchToken:    "tok-fail",
					Candidates:    []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 9}},
				})
				return link.RelayResp{OK: true}, nil
			},
		}
		r := newPeerRelayRunner(t, Config{
			Target:          "x",
			HeadStart:       10 * time.Millisecond,
			PeerRelayWindow: 5 * time.Second,
		}, tr)
		r.dialFn = func(context.Context, net.Addr, *tls.Config, *quic.Config) (*quic.Conn, error) {
			return nil, errors.New("fast peer-relay fail")
		}
		relayStarted := make(chan time.Duration, 1)
		start := time.Now()
		r.cfg.startRelayFn = func(_ context.Context, ch chan<- *winner) {
			relayStarted <- time.Since(start)
			ch <- &winner{kind: "relay", rw: nopDuplex{}}
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		w, err := r.race(ctx, peer{})
		if err != nil || w == nil || w.kind != "relay" {
			t.Fatalf("race = (%+v, %v), want relay", w, err)
		}
		if d := <-relayStarted; d >= 500*time.Millisecond {
			t.Fatalf("relay started after %s; holdPeerRelay (5s) should exit immediately when all peer-relay probes fail", d)
		}
	})
}

func TestQuietStdLog(t *testing.T) {
	prev := log.Writer()
	t.Cleanup(func() { log.SetOutput(prev) })

	var buf bytes.Buffer
	log.SetOutput(&buf)
	var debugOnce sync.Once
	quietStdLog(&debugOnce, true)
	if log.Writer() != &buf {
		t.Fatalf("debug=true overwrote log.Writer()")
	}

	var quietOnce sync.Once
	quietStdLog(&quietOnce, false)
	if log.Writer() != io.Discard {
		t.Fatalf("debug=false log.Writer() = %v, want io.Discard", log.Writer())
	}

	// Second call on the same sync.Once does not clobber a later SetOutput.
	log.SetOutput(&buf)
	quietStdLog(&quietOnce, false)
	if log.Writer() != &buf {
		t.Fatalf("second quietStdLog call overwrote log.Writer()")
	}
}

func TestSocketControlInvokedAndNilNoOp(t *testing.T) {
	t.Parallel()

	t.Run("nil is no-op", func(t *testing.T) {
		var u udpTransport
		pc, err := u.bind()
		if err != nil {
			t.Fatalf("bind with nil SocketControl: %v", err)
		}
		_ = pc.Close()

		e := &ExitConn{}
		pc2, err := e.bindSocket()
		if err != nil {
			t.Fatalf("ExitConn.bindSocket with nil SocketControl: %v", err)
		}
		_ = pc2.Close()
	})

	t.Run("invoked on udpTransport and ExitConn and Prober", func(t *testing.T) {
		var calls atomic.Int32
		ctrl := func(network, address string, c syscall.RawConn) error {
			calls.Add(1)
			if c == nil {
				return errors.New("nil RawConn")
			}
			return nil
		}

		u := udpTransport{socketControl: ctrl}
		pc, err := u.bind()
		if err != nil {
			t.Fatalf("udpTransport.bind: %v", err)
		}
		_ = pc.Close()

		e := &ExitConn{socketControl: ctrl}
		pc2, err := e.bindSocket()
		if err != nil {
			t.Fatalf("ExitConn.bindSocket: %v", err)
		}
		_ = pc2.Close()

		p := NewProber(ProberConfig{SocketControl: ctrl})
		if err := p.Init(context.Background()); err != nil {
			t.Fatalf("Prober.Init: %v", err)
		}
		p.Close()

		if got := calls.Load(); got != 3 {
			t.Fatalf("SocketControl calls = %d, want 3", got)
		}
	})

	t.Run("error propagates", func(t *testing.T) {
		wantErr := errors.New("protect failed")
		u := udpTransport{
			socketControl: func(network, address string, c syscall.RawConn) error {
				return wantErr
			},
		}
		pc, err := u.bind()
		if err == nil {
			_ = pc.Close()
			t.Fatal("expected error from SocketControl, got nil")
		}
		if !errors.Is(err, wantErr) {
			t.Fatalf("got error %v, want %v", err, wantErr)
		}
	})
}
