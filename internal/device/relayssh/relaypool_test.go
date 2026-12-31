package relayssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
)

// TestRelayPoolSharesOneConnection: two RelayClients for different targets (and
// differently spelled but equivalent relay/user defaults) share one pooled conn.
func TestRelayPoolSharesOneConnection(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := newTestPool(t)
	signer := testSigner(t)
	host, port, err := net.SplitHostPort(proxy.addr)
	if err != nil {
		t.Fatalf("split proxy addr %q: %v", proxy.addr, err)
	}

	mk := func(relay, user, target string) *RelayClient {
		cfg := fr.cfg(t, pool)
		cfg.Relay, cfg.User, cfg.Target, cfg.Signer = relay, user, target, signer
		return NewRelayClient(cfg)
	}
	a := mk(proxy.addr, "", "gpu.tunn")
	b := mk("["+host+"]:"+port, "tunn", "cpu.tunn")
	if a.key != b.key {
		t.Fatalf("equivalent configs keyed apart:\n %q\n %q", a.key, b.key)
	}

	mustPunch(t, a, "a")
	mustPunch(t, b, "b")
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay TCP connections = %d, want 1", got)
	}
	if pool.cached(a.key) == nil || pool.cached(a.key) != pool.cached(b.key) {
		t.Fatal("the two clients did not share one pooled connection")
	}
}

// TestRelayPoolSignalMultiplex: concurrent punch/resolve/relay ops ride ONE
// `signal` session on the shared connection instead of one session per op.
func TestRelayPoolSignalMultiplex(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}, func(net.Conn) {})
	fr.answerRelay.Store(true)
	c := fr.client(t, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for range 2 {
		wg.Add(3)
		go func() {
			defer wg.Done()
			p, err := c.StartPunch(ctx)
			if err == nil {
				_, err = p.Exchange(link.PunchReq{Token: "t"})
			}
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := c.Resolve(ctx)
			errs <- err
		}()
		go func() {
			defer wg.Done()
			_, err := c.Relay(ctx, link.RelayReq{Version: 1})
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("multiplexed op: %v", err)
		}
	}
	if got := fr.session.Load(); got != 1 {
		t.Fatalf("relay signal sessions = %d, want 1", got)
	}
}

// TestRelayPoolKey verifies relayPoolKey canonicalizes default relay port (:22),
// bracketed host, and default user ("tunn") to one key, while discriminating
// distinct caller signers, relays, non-default ports, users, and host-key pins.
func TestRelayPoolKey(t *testing.T) {
	t.Parallel()
	signerA, signerB := testSigner(t), testSigner(t)
	base := relayPoolKey(RelayClientConfig{
		Relay: "relay.example", User: "tunn", Signer: signerA, HostKeyPin: "pin-a",
	})

	for _, tc := range []struct {
		name     string
		cfg      RelayClientConfig
		wantSame bool
	}{
		{"explicit_port_22", RelayClientConfig{Relay: "relay.example:22", User: "tunn", Signer: signerA, HostKeyPin: "pin-a"}, true},
		{"default_empty_user", RelayClientConfig{Relay: "relay.example", User: "", Signer: signerA, HostKeyPin: "pin-a"}, true},
		{"default_port_and_empty_user", RelayClientConfig{Relay: "relay.example:22", User: "", Signer: signerA, HostKeyPin: "pin-a"}, true},
		{"bracketed_host", RelayClientConfig{Relay: "[relay.example]:22", User: "tunn", Signer: signerA, HostKeyPin: "pin-a"}, true},
		{"non_default_port", RelayClientConfig{Relay: "relay.example:2222", User: "tunn", Signer: signerA, HostKeyPin: "pin-a"}, false},
		{"non_default_user", RelayClientConfig{Relay: "relay.example", User: "alice", Signer: signerA, HostKeyPin: "pin-a"}, false},
		{"different_signer", RelayClientConfig{Relay: "relay.example", User: "tunn", Signer: signerB, HostKeyPin: "pin-a"}, false},
		{"different_relay", RelayClientConfig{Relay: "other.example", User: "tunn", Signer: signerA, HostKeyPin: "pin-a"}, false},
		{"different_host_key_pin", RelayClientConfig{Relay: "relay.example", User: "tunn", Signer: signerA, HostKeyPin: "pin-b"}, false},
	} {
		if got := relayPoolKey(tc.cfg); (got == base) != tc.wantSame {
			t.Errorf("%s: same=%v, want %v (got=%q, base=%q)", tc.name, got == base, tc.wantSame, got, base)
		}
	}
}

// TestRelayPoolConcurrentGetIsSingleDial: many goroutines racing to connect the
// same key still dial exactly one connection.
func TestRelayPoolConcurrentGetIsSingleDial(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := newTestPool(t)
	signer := testSigner(t)

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cfg := fr.cfg(t, pool)
			cfg.Relay, cfg.Signer = proxy.addr, signer
			_, _ = NewRelayClient(cfg).connect(context.Background())
		}()
	}
	wg.Wait()
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("concurrent connect dialed %d connections, want 1", got)
	}
}

// TestRoomWatchSurvivesIdleReap verifies that an open RoomWatch pins its pooled
// relay connection against RelayPool.sweep past idleTimeout, and that once it
// ends, sweep reaps the connection normally.
func TestRoomWatchSurvivesIdleReap(t *testing.T) {
	t.Parallel()
	clock := linktest.NewFakeClock(time.Unix(1_700_000_000, 0))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sendSecond := make(chan struct{})
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			if cmd != "info --json --watch" {
				_ = r.Reply(false, nil)
				return
			}
			_ = r.Reply(true, nil)
			_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
			select {
			case <-sendSecond:
			case <-ctx.Done():
				return
			}
			_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[{\"name\":\"gpu\",\"status\":\"online\"}]}\n"))
			<-ctx.Done()
		},
	})

	pool := newTestPoolWith(t, func(p *RelayPool) {
		p.idleTimeout = 5 * time.Minute
		p.now = clock.Now
	})
	cfg := srv.cfg(t, pool)
	poolKey := relayPoolKey(cfg)

	got, done := startRoomWatch(ctx, cfg)
	if l := waitChan(t, got, 2*time.Second, "first RoomWatch line"); l != `{"room":"r1","self":"a","nodes":[]}` {
		t.Fatalf("first line = %q, want initial snapshot", l)
	}

	clock.Advance(10 * time.Minute)
	pool.sweep()
	if pool.cached(poolKey) == nil {
		t.Fatal("pooled connection was reaped while RoomWatch was open")
	}

	close(sendSecond)
	if l := waitChan(t, got, 2*time.Second, "second line after idle sweep"); l != `{"room":"r1","self":"a","nodes":[{"name":"gpu","status":"online"}]}` {
		t.Fatalf("second line = %q, want updated snapshot", l)
	}

	cancel()
	if err := waitChan(t, done, 2*time.Second, "RoomWatch stop on cancel"); !errors.Is(err, context.Canceled) {
		t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
	}

	clock.Advance(6 * time.Minute)
	pool.sweep()
	if pool.cached(poolKey) != nil {
		t.Fatal("pooled connection was not reaped after RoomWatch ended")
	}
}

// TestRoomWatchCleanServerCloseReturnsEOF verifies that a graceful server-side
// stream end (exit status 0) while ctx is still live returns io.ErrUnexpectedEOF.
func TestRoomWatchCleanServerCloseReturnsEOF(t *testing.T) {
	t.Parallel()
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			if cmd != "info --json --watch" {
				_ = r.Reply(false, nil)
				return
			}
			_ = r.Reply(true, nil)
			_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
			writeExitStatus0(ch)
		},
	})

	var lines []string
	err := RoomWatch(t.Context(), srv.cfg(t, nil), func(line []byte) {
		lines = append(lines, string(line))
	})
	if len(lines) != 1 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("RoomWatch = (lines=%v, err=%v), want 1 line + io.ErrUnexpectedEOF", lines, err)
	}
}

// TestRoomWatchCancelDuringSetupKeepsSharedConnection verifies that cancelling
// a second RoomWatch while its NewSession is blocked keeps a live DialRelay
// stream and first RoomWatch alive and closes the late abandoned session.
func TestRoomWatchCancelDuringSetupKeepsSharedConnection(t *testing.T) {
	t.Parallel()
	sendSecondLine := make(chan struct{})
	secondChanOpened := make(chan struct{})
	releaseSecond := make(chan struct{})
	secondSessionClosed := make(chan struct{})
	testDone := t.Context().Done()

	var sessionCount atomic.Int32
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		echoDirectTCPIP: true,
		onSession: func(_ int32, nc ssh.NewChannel) bool {
			if sessionCount.Add(1) != 2 {
				return false
			}
			holdSessionChannel(t, nc, secondChanOpened, releaseSecond, secondSessionClosed)
			return true
		},
		onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			if cmd != "info --json --watch" {
				_ = r.Reply(false, nil)
				return
			}
			_ = r.Reply(true, nil)
			_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
			select {
			case <-sendSecondLine:
			case <-testDone:
				return
			}
			_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[{\"name\":\"gpu\",\"status\":\"online\"}]}\n"))
			<-testDone
		},
	})

	pool := newTestPool(t)
	cfg := srv.cfg(t, pool)
	key := relayPoolKey(cfg)

	stream, err := NewRelayClient(cfg).DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer stream.Close()
	assertStreamEcho(t, stream, "before\n")

	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	got1, done1 := startRoomWatch(ctx1, cfg)
	if l := waitChan(t, got1, 2*time.Second, "watch1 first line"); l != `{"room":"r1","self":"a","nodes":[]}` {
		t.Fatalf("watch1 first line = %q, want initial snapshot", l)
	}

	initialRC := pool.cached(key)
	if initialRC == nil {
		t.Fatal("expected pooled connection to be cached")
	}

	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	_, done2 := startRoomWatch(ctx2, cfg)
	waitClosed(t, secondChanOpened, 2*time.Second, "second RoomWatch channel-open")
	cancel2()

	if err := waitChan(t, done2, 2*time.Second, "watch2 cancel return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("watch2 err = %v, want context.Canceled", err)
	}

	close(releaseSecond)
	waitClosed(t, secondSessionClosed, 2*time.Second, "late-arriving abandoned watch2 session close")

	if afterRC := pool.cached(key); afterRC != initialRC {
		t.Fatalf("pool.cached(key) = %p, want original live connection %p", afterRC, initialRC)
	}
	assertConnAlive(t, initialRC)
	assertStreamEcho(t, stream, "after\n")

	close(sendSecondLine)
	if l := waitChan(t, got1, 2*time.Second, "watch1 second line after watch2 cancel"); l != `{"room":"r1","self":"a","nodes":[{"name":"gpu","status":"online"}]}` {
		t.Fatalf("watch1 second line = %q, want updated snapshot", l)
	}

	cancel1()
	if err := waitChan(t, done1, 2*time.Second, "watch1 cancel return"); !errors.Is(err, context.Canceled) {
		t.Fatalf("watch1 err = %v, want context.Canceled", err)
	}
}

// TestRoomWatchSetupTimeoutRetiresAndKeepsActiveStream verifies that when
// RoomWatch's NewSession stalls past watchSetupTimeout on a pooled connection
// carrying an active DialRelay stream (activeRefs > 0), the connection is
// retired rather than hard-dropped, retry dials fresh, and double-stall leaves
// no stalled connection cached.
func TestRoomWatchSetupTimeoutRetiresAndKeepsActiveStream(t *testing.T) {
	t.Parallel()
	testDone := t.Context().Done()
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		echoDirectTCPIP: true,
		onSession:       func(n int32, _ ssh.NewChannel) bool { return n != 2 },
		onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			if cmd != "info --json --watch" {
				_ = r.Reply(false, nil)
				return
			}
			_ = r.Reply(true, nil)
			_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
			<-testDone
		},
	})

	pool := newTestPoolWith(t, func(p *RelayPool) { p.watchSetupTimeout = 80 * time.Millisecond })
	cfg := srv.cfg(t, pool)
	key := relayPoolKey(cfg)

	stream, err := NewRelayClient(cfg).DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer stream.Close()
	assertStreamEcho(t, stream, "before\n")

	initialRC := pool.cached(key)
	if initialRC == nil || srv.connNum.Load() != 1 {
		t.Fatalf("initial state = (rc=%p, conns=%d), want non-nil + 1", initialRC, srv.connNum.Load())
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got, done := startRoomWatch(ctx, cfg)
	// The fresh-connection retry path (retire + fresh dial + session open +
	// `info --json --watch` exec) can exceed 2s on a loaded shared Windows CI
	// runner; keep this budget deliberately generous and do not re-tighten it.
	if l := waitChan(t, got, 10*time.Second, "RoomWatch retry to succeed on fresh connection"); l != `{"room":"r1","self":"a","nodes":[]}` {
		t.Fatalf("watch line = %q, want snapshot", l)
	}

	if afterRC := pool.cached(key); afterRC == nil || afterRC == initialRC {
		t.Fatalf("pool.cached(key) = %p, want fresh connection != %p", afterRC, initialRC)
	}
	if srv.connNum.Load() != 2 {
		t.Fatalf("connections = %d, want 2", srv.connNum.Load())
	}

	retired, refs, closed := rcState(initialRC)
	if !retired || refs != 1 || closed {
		t.Fatalf("initialRC state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
	}
	assertConnAlive(t, initialRC)
	assertStreamEcho(t, stream, "after\n")

	if err := stream.Close(); err != nil {
		t.Fatalf("stream.Close: %v", err)
	}
	if _, refs, closed := rcState(initialRC); refs != 0 || !closed {
		t.Fatalf("after stream.Close, initialRC state = (activeRefs=%d, closed=%v), want (0, true)", refs, closed)
	}

	cancel()
	if err := waitChan(t, done, 2*time.Second, "RoomWatch stop on cancel"); !errors.Is(err, context.Canceled) {
		t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
	}

	pool.Reset()
	if err := RoomWatch(t.Context(), cfg, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RoomWatch err = %v, want context.DeadlineExceeded", err)
	}
	if rc := pool.cached(key); rc != nil {
		t.Fatalf("pool.cached(key) = %p after setup timeouts, want nil", rc)
	}
}

// TestRoomWatchCancel verifies cancelling RoomWatch while sess.Start is in
// flight or while stdout is stalled returns context.Canceled promptly, keeps
// the shared pooled connection alive, and releases activeRefs back to 0.
func TestRoomWatchCancel(t *testing.T) {
	t.Parallel()

	t.Run("start", func(t *testing.T) {
		t.Parallel()
		execReceived := make(chan struct{})
		var execOnce sync.Once
		testDone := t.Context().Done()

		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(_ int32, _ string, _ ssh.Channel, _ *ssh.Request) {
				execOnce.Do(func() { close(execReceived) })
				<-testDone
			},
		})

		pool := newTestPool(t)
		cfg := srv.cfg(t, pool)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		_, done := startRoomWatch(ctx, cfg)

		waitClosed(t, execReceived, 2*time.Second, "server to receive exec request")
		cancel()

		if err := waitChan(t, done, 2*time.Second, "RoomWatch cancel during Start"); !errors.Is(err, context.Canceled) {
			t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
		}
		rc := pool.cached(relayPoolKey(cfg))
		if rc == nil {
			t.Fatal("pooled connection was dropped on caller cancel during Start")
		}
		assertConnAlive(t, rc)
	})

	t.Run("stalled_stdout", func(t *testing.T) {
		t.Parallel()
		testDone := t.Context().Done()
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
				if r.WantReply {
					_ = r.Reply(true, nil)
				}
				_, _ = io.WriteString(ch, "{\"room\":\"demo\"}\n")
				<-testDone
			},
		})

		pool := newTestPool(t)
		cfg := srv.cfg(t, pool)
		key := relayPoolKey(cfg)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		lines, errCh := startRoomWatch(ctx, cfg)

		waitChan(t, lines, 5*time.Second, "first RoomWatch snapshot line")
		rc := pool.cached(key)
		if rc == nil {
			t.Fatal("expected pooled relayConn while RoomWatch is active")
		}
		if _, refs, _ := rcState(rc); refs != 1 {
			t.Fatalf("activeRefs while watching = %d, want 1", refs)
		}

		cancel()
		if err := waitChan(t, errCh, 2*time.Second, "RoomWatch cancel on stalled stdout"); !errors.Is(err, context.Canceled) {
			t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
		}
		if _, refs, _ := rcState(rc); refs != 0 {
			t.Fatalf("activeRefs after RoomWatch cancel = %d, want 0", refs)
		}
	})
}

// TestRelayPoolDialRelaySurvivesIdleReap verifies that an active DialRelay
// stream pins its pooled relay connection against RelayPool.sweep past
// idleTimeout, and that once the stream closes, sweep reaps it.
func TestRelayPoolDialRelaySurvivesIdleReap(t *testing.T) {
	t.Parallel()
	clock := linktest.NewFakeClock(time.Unix(1_700_000_000, 0))
	fr := startFakeRelay(t, link.PunchResp{OK: true}, echoConn)
	pool := newTestPoolWith(t, func(p *RelayPool) {
		p.idleTimeout = 5 * time.Minute
		p.now = clock.Now
	})
	c := fr.client(t, pool)

	stream, err := c.DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}

	clock.Advance(10 * time.Minute)
	pool.sweep()
	if pool.cached(c.key) == nil {
		t.Fatal("pooled connection was reaped while DialRelay stream was active")
	}
	assertStreamEcho(t, stream, "ping")

	// Closing twice must be idempotent and release the pin exactly once.
	_ = stream.Close()
	_ = stream.Close()

	clock.Advance(6 * time.Minute)
	pool.sweep()
	if pool.cached(c.key) != nil {
		t.Fatal("pooled connection was not reaped after DialRelay stream closed")
	}
}

// TestRelayPoolSlowDialDoesNotBlockOtherKeysOrReset verifies that a stalled
// network handshake on key A does not hold RelayPool.mu: concurrent get on key
// B and Reset() complete immediately, and a dial finishing after Reset() is
// closed instead of being inserted into the pool.
func TestRelayPoolSlowDialDoesNotBlockOtherKeysOrReset(t *testing.T) {
	t.Parallel()
	stallAddr, acceptedA, _ := startStallListener(t)
	frB := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})

	pool := newTestPool(t)
	signer := testSigner(t)
	cA := NewRelayClient(RelayClientConfig{Relay: stallAddr, Target: "a.tunn", Signer: signer, Pool: pool})
	cfgB := frB.cfg(t, pool)
	cfgB.Target, cfgB.Signer = "b.tunn", signer
	cB := NewRelayClient(cfgB)

	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	errA := make(chan error, 1)
	go func() {
		_, err := cA.connect(ctxA)
		errA <- err
	}()
	waitClosed(t, acceptedA, 2*time.Second, "slow dial on key A")

	ctxB, cancelB := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelB()
	if _, err := cB.connect(ctxB); err != nil {
		t.Fatalf("connect on key B blocked or failed while key A was dialing: %v", err)
	}

	resetDone := make(chan struct{})
	go func() {
		pool.Reset()
		close(resetDone)
	}()
	waitClosed(t, resetDone, time.Second, "Reset during in-flight dial on key A")

	cancelA()
	if err := waitChan(t, errA, time.Second, "cancelled get on key A"); err == nil {
		t.Fatal("expected error from cancelled/reset dial on key A")
	}

	// Verify a dial completing SSH handshake AFTER Reset() is not inserted.
	gateLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = gateLn.Close() })
	gateAccepted := make(chan struct{})
	gateRelease := make(chan struct{})
	go func() {
		in, err := gateLn.Accept()
		if err != nil {
			return
		}
		_ = gateLn.Close()
		defer in.Close()
		close(gateAccepted)
		<-gateRelease
		out, err := net.Dial("tcp", frB.addr)
		if err != nil {
			return
		}
		defer out.Close()
		go io.Copy(out, in)
		_, _ = io.Copy(in, out)
	}()

	cfgC := frB.cfg(t, pool)
	cfgC.Relay, cfgC.Target, cfgC.Signer = gateLn.Addr().String(), "c.tunn", signer
	cC := NewRelayClient(cfgC)
	errC := make(chan error, 1)
	go func() {
		_, err := cC.connect(t.Context())
		errC <- err
	}()
	waitClosed(t, gateAccepted, 2*time.Second, "gated dial on key C")

	pool.Reset()
	close(gateRelease)
	if err := waitChan(t, errC, 2*time.Second, "gated dial on key C"); err == nil {
		t.Fatal("expected error when Reset ran during in-flight dial")
	}
	if pool.cached(cC.key) != nil {
		t.Fatal("stale connection from pre-Reset dial was inserted into pool")
	}
}

// TestRelayPoolHostKeyIsolation verifies that distinct host-key expectations —
// whether pinned via HostKeyPin or supplied as unkeyed custom HostKey closures
// — never collide in the pool or bypass host-key verification, and that closing
// an unkeyed RelayClient retires and closes its private connection.
func TestRelayPoolHostKeyIsolation(t *testing.T) {
	t.Parallel()
	for _, pinned := range []bool{true, false} {
		name := "unkeyed"
		if pinned {
			name = "pinned"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
			wrongPub := testSigner(t).PublicKey()
			pool := newTestPool(t)
			signer := testSigner(t)

			mk := func(pub ssh.PublicKey) *RelayClient {
				cfg := RelayClientConfig{
					Relay: fr.addr, User: "tunn", Target: "gpu.tunn", Port: "22",
					Signer: signer, HostKey: ssh.FixedHostKey(pub), Pool: pool,
				}
				if pinned {
					cfg.HostKeyPin = ssh.FingerprintSHA256(pub)
				}
				return NewRelayClient(cfg)
			}
			good, bad := mk(fr.pub), mk(wrongPub)
			if good.key == bad.key {
				t.Fatalf("%s host keys collided in relayPoolKey", name)
			}
			rc, err := good.connect(t.Context())
			if err != nil {
				t.Fatalf("good %s connect: %v", name, err)
			}
			if _, err := bad.connect(t.Context()); err == nil {
				t.Fatalf("mismatched %s host key succeeded (bypassed verification via pool collision)", name)
			}
			if !pinned {
				if err := good.Close(); err != nil {
					t.Fatalf("good.Close: %v", err)
				}
				if pool.cached(good.key) != nil {
					t.Fatal("unkeyed RelayClient entry remained cached after Close")
				}
				if _, _, closed := rcState(rc); !closed {
					t.Fatal("unkeyed RelayClient connection was not closed on Close")
				}
			}
		})
	}
}

// TestRoomInfoUnkeyedHostKeyNoCollisionNoLeak verifies that one-shot RoomInfo
// and RoomWatch calls with a custom HostKey callback and empty HostKeyPin do
// not share a pooled connection, enforce host-key verification, and close on return.
func TestRoomInfoUnkeyedHostKeyNoCollisionNoLeak(t *testing.T) {
	t.Parallel()
	var activeConns atomic.Int32
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onConnOpen:  func(int32) { activeConns.Add(1) },
		onConnClose: func(int32) { activeConns.Add(-1) },
		onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			_ = r.Reply(true, nil)
			if strings.Contains(cmd, "--watch") {
				_, _ = ch.Write([]byte("{\"room\":\"r\"}\n"))
				_, _ = io.Copy(io.Discard, ch)
				return
			}
			_, _ = ch.Write([]byte(`{"room":"r"}`))
			writeExitStatus0(ch)
		},
	})

	pool := newTestPool(t)
	signer := testSigner(t)
	mkCfg := func(pub ssh.PublicKey) RelayClientConfig {
		return RelayClientConfig{Relay: srv.addr, User: "tunn", Signer: signer, HostKey: ssh.FixedHostKey(pub), Pool: pool}
	}

	if out, err := RoomInfo(t.Context(), mkCfg(srv.pub)); err != nil || string(out) != `{"room":"r"}` {
		t.Fatalf("RoomInfo(good unkeyed) = (%q, %v), want {\"room\":\"r\"}", out, err)
	}
	if _, err := RoomInfo(t.Context(), mkCfg(testSigner(t).PublicKey())); err == nil {
		t.Fatal("RoomInfo(wrong unkeyed) succeeded (bypassed host-key verification)")
	}

	wctx, wcancel := context.WithCancel(t.Context())
	gotLine := false
	err := RoomWatch(wctx, mkCfg(srv.pub), func([]byte) {
		gotLine = true
		wcancel()
	})
	if !errors.Is(err, context.Canceled) || !gotLine {
		t.Fatalf("RoomWatch(unkeyed) = (gotLine=%v, err=%v), want true + context.Canceled", gotLine, err)
	}

	pool.mu.Lock()
	nEntries, reaperStarted := len(pool.entries), pool.stopReaper != nil
	pool.mu.Unlock()
	if nEntries != 0 || reaperStarted {
		t.Fatalf("pool state after unkeyed calls: entries=%d reaper=%v, want 0/false", nEntries, reaperStarted)
	}
	linktest.Eventually(t, 2*time.Second, "all unkeyed server connections closed", func() bool {
		return activeConns.Load() == 0
	})
}

// TestRelayPoolCloseStopsReaperAndClosesConns verifies that Close stops the
// idle reaper goroutine, closes all pooled connections, is idempotent, and
// rejects subsequent get calls.
func TestRelayPoolCloseStopsReaperAndClosesConns(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	pool := newTestPool(t)
	c := fr.client(t, pool)

	rc, err := c.connect(t.Context())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	if pool.cached(c.key) == nil {
		t.Fatal("expected pooled connection before Close")
	}
	pool.mu.Lock()
	reaperDone := pool.reaperDone
	pool.mu.Unlock()
	if reaperDone == nil {
		t.Fatal("expected reaper goroutine to be started")
	}

	if err := pool.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-reaperDone:
	default:
		t.Fatal("reaper goroutine did not exit before Close returned")
	}
	if pool.cached(c.key) != nil {
		t.Fatal("Close left connection cached")
	}
	assertConnDead(t, rc)

	if err := pool.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := c.connect(t.Context()); !errors.Is(err, errRelayPoolClosed) {
		t.Fatalf("connect after Close = %v, want errRelayPoolClosed", err)
	}
}

// TestRoomInfoWithHostKey verifies that RoomInfoWithHostKey captures the
// server's host key on both TOFU (nil HostKey) and pinned connections, and
// rejects a mismatched host key.
func TestRoomInfoWithHostKey(t *testing.T) {
	t.Parallel()
	wrongSigner := testSigner(t)
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			if cmd != "info --json" {
				_ = r.Reply(false, nil)
				return
			}
			_ = r.Reply(true, nil)
			_, _ = ch.Write([]byte(`{"room":"ab12","self":"me","nodes":[]}` + "\n"))
			writeExitStatus0(ch)
		},
	})
	wantHostKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(srv.pub)))
	pool := newTestPool(t)
	caller := testSigner(t)

	out, gotHostKey, err := RoomInfoWithHostKey(t.Context(), RelayClientConfig{
		Relay: srv.addr, User: "tunn", Signer: caller, Pool: pool,
	})
	if err != nil || strings.TrimSpace(string(out)) != `{"room":"ab12","self":"me","nodes":[]}` || gotHostKey != wantHostKey {
		t.Fatalf("TOFU = (%q, %q, %v), want json + %q", out, gotHostKey, err, wantHostKey)
	}

	cfg := srv.cfg(t, pool)
	cfg.Signer = caller
	out, gotHostKey, err = RoomInfoWithHostKey(t.Context(), cfg)
	if err != nil || strings.TrimSpace(string(out)) != `{"room":"ab12","self":"me","nodes":[]}` || gotHostKey != wantHostKey {
		t.Fatalf("pinned = (%q, %q, %v), want json + %q", out, gotHostKey, err, wantHostKey)
	}

	cfg.HostKey = ssh.FixedHostKey(wrongSigner.PublicKey())
	cfg.HostKeyPin = ssh.FingerprintSHA256(wrongSigner.PublicKey())
	if _, _, err = RoomInfoWithHostKey(t.Context(), cfg); err == nil {
		t.Fatal("mismatched host key succeeded, want verification error")
	}
}

// TestRelayPoolResetRetiresActiveStream (R4) proves that RelayPool.Reset()
// retires a pooled connection with activeRefs > 0 without killing its live
// stream, dials fresh for new callers, closes the retired conn on stream close,
// and immediately closes idle connections.
func TestRelayPoolResetRetiresActiveStream(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, echoConn)
	proxy := startKillableProxy(t, fr.addr)
	pool := newTestPool(t)
	c := fr.clientAt(t, proxy.addr, pool)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rw, err := c.DialRelay(ctx)
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	rc1 := pool.cached(c.key)
	if rc1 == nil {
		t.Fatal("pooled connection missing after DialRelay")
	}
	assertStreamEcho(t, rw, "before-reset\n")
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay connections before Reset = %d, want 1", got)
	}

	pool.Reset()
	if pool.cached(c.key) != nil {
		t.Fatal("Reset left retired connection cached in pool")
	}
	assertStreamEcho(t, rw, "after-reset\n")

	mustPunch(t, c, "fresh")
	if got := proxy.connTotal(); got != 2 {
		t.Fatalf("relay connections after Reset + StartPunch = %d, want 2", got)
	}

	if err := rw.Close(); err != nil {
		t.Fatalf("rw.Close: %v", err)
	}
	assertConnDead(t, rc1)

	rc2 := pool.cached(c.key)
	if rc2 == nil {
		t.Fatal("expected fresh pooled connection rc2 after StartPunch")
	}
	pool.Reset()
	if pool.cached(c.key) != nil {
		t.Fatal("Reset left idle connection rc2 cached")
	}
	assertConnDead(t, rc2)
	mustPunch(t, c, "after-idle-reset")
	if got := proxy.connTotal(); got != 3 {
		t.Fatalf("relay connections after idle Reset = %d, want 3", got)
	}
}

// TestEnsureMuxTimeoutAndDoesNotBlockReset verifies that ensureMux never holds
// rc.mu across NewSession (so Reset completes immediately) and that a setup
// timeout drops the stalled conn so withRelay retries on a fresh connection.
func TestEnsureMuxTimeoutAndDoesNotBlockReset(t *testing.T) {
	t.Parallel()
	conn1ChanOpened := make(chan struct{})
	var conn1Once sync.Once

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onSession: func(n int32, _ ssh.NewChannel) bool {
			if n == 1 || n == 2 {
				if n == 1 {
					conn1Once.Do(func() { close(conn1ChanOpened) })
				}
				return true
			}
			return false
		},
		onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
			_ = r.Reply(true, nil)
			(&fakeRelay{punch: link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA ok"}}).serveSignal(ch)
		},
	})

	pool := newTestPool(t)
	client := NewRelayClient(srv.cfg(t, pool))

	rc1, err := client.connect(t.Context())
	if err != nil {
		t.Fatalf("connect #1: %v", err)
	}
	pool.setMuxSetupTimeout(5 * time.Second)
	muxErrCh := make(chan error, 1)
	go func() {
		_, err := rc1.ensureMux(t.Context())
		muxErrCh <- err
	}()
	waitClosed(t, conn1ChanOpened, 2*time.Second, "channel-open on conn #1")

	resetDone := make(chan struct{})
	go func() {
		pool.Reset()
		close(resetDone)
	}()
	waitClosed(t, resetDone, time.Second, "Reset while ensureMux stalled")
	if err := waitChan(t, muxErrCh, 2*time.Second, "ensureMux unblock after Reset"); err == nil {
		t.Fatal("ensureMux succeeded after Reset closed conn #1")
	}

	pool.setMuxSetupTimeout(100 * time.Millisecond)
	if resp := mustPunch(t, client, "tok"); !resp.OK || resp.HostKey != "ssh-ed25519 AAAA ok" {
		t.Fatalf("Exchange resp = %+v, want OK", resp)
	}
	if got := srv.connNum.Load(); got != 3 {
		t.Fatalf("connections = %d, want 3", got)
	}
}

// TestRelaySignalMuxTimeoutDropsDeadConnAndRetries verifies that when a pooled
// relaySignalMux times out on a half-open socket, withRelay drops the dead conn
// and retries once on a fresh connection.
func TestRelaySignalMuxTimeoutDropsDeadConnAndRetries(t *testing.T) {
	t.Parallel()
	var stallConn1 atomic.Bool
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(n int32, _ string, ch ssh.Channel, r *ssh.Request) {
			_ = r.Reply(true, nil)
			if n == 1 {
				serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
					if !stallConn1.Load() {
						write(proto.SignalResp{ID: req.ID, OK: true, Payload: []byte(`{"ok":true,"host_key":"ssh-ed25519 AAAA warm"}`)})
					}
					return true
				})
				return
			}
			(&fakeRelay{punch: link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA fresh"}}).serveSignal(ch)
		},
	})

	pool := newTestPool(t)
	cfg := srv.cfg(t, pool)
	cfg.punchTimeout = 750 * time.Millisecond
	c := NewRelayClient(cfg)

	if resp1 := mustPunch(t, c, "t1"); !resp1.OK {
		t.Fatalf("Exchange #1 = %+v", resp1)
	}
	rc1 := pool.cached(c.key)
	if rc1 == nil {
		t.Fatal("expected pooled connection rc1 after Exchange #1")
	}

	stallConn1.Store(true)
	if resp2 := mustPunch(t, c, "t2"); !resp2.OK || resp2.HostKey != "ssh-ed25519 AAAA fresh" {
		t.Fatalf("Exchange #2 resp = %+v, want fresh OK", resp2)
	}
	if got := srv.connNum.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2", got)
	}
	if rc2 := pool.cached(c.key); rc2 == nil || rc2 == rc1 {
		t.Fatalf("pool.cached = %p, want fresh connection distinct from rc1 (%p)", rc2, rc1)
	}
}

// TestSignalTimeoutPreservesLiveDialRelayStream verifies that on a pooled
// relayConn carrying an active DialRelay stream (activeRefs > 0):
//  1. A short caller context.WithTimeout expiring during ensureMux or a signal
//     RPC returns errSessionAbandoned and leaves both rc and its stream intact.
//  2. An op timeout expiring while caller ctx is live retires rc without
//     killing the active stream, retries on a fresh connection, and closes rc
//     only once the active stream closes (including under concurrent ops).
func TestSignalTimeoutPreservesLiveDialRelayStream(t *testing.T) {
	t.Parallel()

	t.Run("caller-deadline-during-ensureMux-keeps-stream", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			echoDirectTCPIP: true,
			onSession:       func(int32, ssh.NewChannel) bool { return true },
		})

		pool := newTestPool(t)
		c := NewRelayClient(srv.cfg(t, pool))
		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()
		rc1 := pool.cached(c.key)
		assertStreamEcho(t, rw, "before-mux-deadline\n")

		probeCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		if _, err := c.Resolve(probeCtx); !errors.Is(err, errSessionAbandoned) {
			t.Fatalf("Resolve err = %v, want errSessionAbandoned", err)
		}
		if pool.cached(c.key) != rc1 {
			t.Fatal("caller deadline during ensureMux evicted/dropped pooled rc")
		}
		assertStreamEcho(t, rw, "after-mux-deadline\n")
	})

	t.Run("caller-deadline-during-rpc-keeps-stream", func(t *testing.T) {
		t.Parallel()
		fr := startFakeRelay(t, link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA ok"}, echoConn)
		proxy := startKillableProxy(t, fr.addr)
		pool := newTestPool(t)
		c := fr.clientAt(t, proxy.addr, pool)

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()
		rc1 := pool.cached(c.key)
		assertStreamEcho(t, rw, "before-rpc-deadline\n")

		probeCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		if _, err := c.Relay(probeCtx, link.RelayReq{Version: 1}); !errors.Is(err, errSessionAbandoned) {
			t.Fatalf("Relay err = %v, want errSessionAbandoned", err)
		}
		if pool.cached(c.key) != rc1 {
			t.Fatal("caller deadline during signal RPC evicted/dropped pooled rc")
		}
		assertStreamEcho(t, rw, "after-rpc-deadline\n")

		mustPunch(t, c, "still-healthy")
		if got := proxy.connTotal(); got != 1 {
			t.Fatalf("relay connections = %d, want 1", got)
		}
	})

	hangConn1Opts := testSSHRelayOpts{
		echoDirectTCPIP: true,
		onExec: func(n int32, _ string, ch ssh.Channel, r *ssh.Request) {
			_ = r.Reply(true, nil)
			fr := &fakeRelay{punch: link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA fresh"}}
			if n == 1 {
				fr.hangPunch.Store(true)
			}
			fr.serveSignal(ch)
		},
	}

	t.Run("op-timeout-retires-active-rc-without-killing-stream", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHRelay(t, hangConn1Opts)
		pool := newTestPool(t)
		cfg := srv.cfg(t, pool)
		cfg.punchTimeout = 100 * time.Millisecond
		c := NewRelayClient(cfg)

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		rc1 := pool.cached(c.key)
		assertStreamEcho(t, rw, "before-op-timeout\n")

		if resp := mustPunch(t, c, "retry-fresh"); !resp.OK || resp.HostKey != "ssh-ed25519 AAAA fresh" {
			t.Fatalf("Exchange resp = %+v, want fresh OK", resp)
		}
		if got := srv.connNum.Load(); got != 2 {
			t.Fatalf("connections = %d, want 2", got)
		}
		if rc2 := pool.cached(c.key); rc2 == nil || rc2 == rc1 {
			t.Fatalf("pool.cached = %p, want fresh connection distinct from rc1 (%p)", rc2, rc1)
		}

		assertStreamEcho(t, rw, "after-op-timeout\n")
		if err := rw.Close(); err != nil {
			t.Fatalf("rw.Close: %v", err)
		}
		assertConnDead(t, rc1)
	})

	t.Run("concurrent-op-timeouts-preserve-active-stream", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHRelay(t, hangConn1Opts)
		cfg := srv.cfg(t, nil)
		cfg.punchTimeout = 120 * time.Millisecond
		c := NewRelayClient(cfg)

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()
		assertStreamEcho(t, rw, "before-concurrent-timeout\n")

		var wg sync.WaitGroup
		errs := make(chan error, 2)
		for i := range 2 {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				p, err := c.StartPunch(t.Context())
				if err != nil {
					errs <- err
					return
				}
				defer p.Close()
				resp, err := p.Exchange(link.PunchReq{Token: fmt.Sprintf("concurrent-%d", idx)})
				if err != nil {
					errs <- err
					return
				}
				if !resp.OK || resp.HostKey != "ssh-ed25519 AAAA fresh" {
					errs <- fmt.Errorf("unexpected resp: %+v", resp)
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatalf("concurrent Exchange failed: %v", err)
		}
		assertStreamEcho(t, rw, "after-concurrent-timeout\n")
	})
}

// TestRelayExecCancelDuringNewSessionKeepsPoolAlive verifies that cancelling ctx
// while NewSession is blocked inside RelayExec returns context.Canceled promptly,
// closes any late-arriving session, and keeps the shared pool + stream alive.
func TestRelayExecCancelDuringNewSessionKeepsPoolAlive(t *testing.T) {
	t.Parallel()
	chanOpened := make(chan struct{})
	releaseSess := make(chan struct{})
	lateClosed := make(chan struct{})

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		echoDirectTCPIP: true,
		onSession: func(_ int32, nc ssh.NewChannel) bool {
			holdSessionChannel(t, nc, chanOpened, releaseSess, lateClosed)
			return true
		},
	})

	pool := newTestPool(t)
	cfg := srv.cfg(t, pool)
	key := relayPoolKey(cfg)

	rw, err := NewRelayClient(cfg).DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()
	assertStreamEcho(t, rw, "before-cancel\n")
	initialRC := pool.cached(key)
	if initialRC == nil {
		t.Fatal("expected pooled connection")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := RelayExec(ctx, cfg, "info --json")
		done <- err
	}()

	waitClosed(t, chanOpened, 2*time.Second, "channel-open")
	cancel()
	if err := waitChan(t, done, 2*time.Second, "RelayExec cancel during NewSession"); !errors.Is(err, context.Canceled) {
		t.Fatalf("RelayExec err = %v, want context.Canceled", err)
	}

	close(releaseSess)
	waitClosed(t, lateClosed, 2*time.Second, "late-arriving abandoned session close")

	if gotRC := pool.cached(key); gotRC != initialRC {
		t.Fatalf("pool.cached(key) = %p, want %p", gotRC, initialRC)
	}
	assertConnAlive(t, initialRC)
	assertStreamEcho(t, rw, "after-cancel\n")
}

// TestRelayExecCancelDuringExecKeepsPoolAlive verifies that cancelling ctx while
// sess.Start or output reading is blocked returns context.Canceled promptly
// without retrying or dropping the shared pooled connection.
func TestRelayExecCancelDuringExecKeepsPoolAlive(t *testing.T) {
	t.Parallel()

	for _, phase := range []string{"start", "output"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			execSeen := make(chan struct{})
			var execCount atomic.Int32
			testDone := t.Context().Done()

			srv := startTestSSHRelay(t, testSSHRelayOpts{
				echoDirectTCPIP: true,
				onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
					if execCount.Add(1) == 1 {
						close(execSeen)
					}
					if phase == "start" {
						<-testDone
						return
					}
					_ = r.Reply(true, nil)
					_, _ = ch.Write([]byte(`{"partial":`))
					<-testDone
				},
			})

			gotPartial := make(chan struct{}, 1)
			pool := newTestPoolWith(t, func(p *RelayPool) {
				p.onExecStdout = func(int) {
					select {
					case gotPartial <- struct{}{}:
					default:
					}
				}
			})
			cfg := srv.cfg(t, pool)
			key := relayPoolKey(cfg)

			rw, err := NewRelayClient(cfg).DialRelay(t.Context())
			if err != nil {
				t.Fatalf("DialRelay: %v", err)
			}
			defer rw.Close()
			assertStreamEcho(t, rw, "before-exec-cancel\n")
			initialRC := pool.cached(key)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() {
				_, err := RelayExec(ctx, cfg, "info --json")
				done <- err
			}()

			waitClosed(t, execSeen, 2*time.Second, "exec request")
			if phase == "output" {
				waitClosed(t, gotPartial, 2*time.Second, "RelayExec partial stdout")
			}
			cancel()

			if err := waitChan(t, done, 2*time.Second, "RelayExec cancel return"); !errors.Is(err, context.Canceled) {
				t.Fatalf("RelayExec err = %v, want context.Canceled", err)
			}
			if n := execCount.Load(); n != 1 {
				t.Fatalf("execCount = %d, want 1", n)
			}
			if gotRC := pool.cached(key); gotRC != initialRC {
				t.Fatalf("pool.cached(key) = %p, want %p", gotRC, initialRC)
			}
			assertConnAlive(t, initialRC)
			assertStreamEcho(t, rw, "after-exec-cancel\n")
		})
	}
}

// TestRelayExecSetupTimeoutDropsStalledConnAndRetries verifies that when
// NewSession or sess.Start stalls past watchSetupTimeout, relayExecWithHostKey
// drops the stalled connection, retries once on a fresh connection, and leaves
// no poisoned entry if both attempts stall.
func TestRelayExecSetupTimeoutDropsStalledConnAndRetries(t *testing.T) {
	t.Parallel()

	for _, stallAt := range []string{"new_session", "start"} {
		t.Run(stallAt, func(t *testing.T) {
			t.Parallel()
			testDone := t.Context().Done()
			srv := startTestSSHRelay(t, testSSHRelayOpts{
				onSession: func(n int32, _ ssh.NewChannel) bool {
					return n != 2 && stallAt == "new_session"
				},
				onExec: func(n int32, _ string, ch ssh.Channel, r *ssh.Request) {
					if n != 2 && stallAt == "start" {
						<-testDone
						return
					}
					_ = r.Reply(true, nil)
					_, _ = ch.Write([]byte(`{"ok":true}` + "\n"))
					writeExitStatus0(ch)
				},
			})

			pool := newTestPoolWith(t, func(p *RelayPool) { p.watchSetupTimeout = 80 * time.Millisecond })
			cfg := srv.cfg(t, pool)
			key := relayPoolKey(cfg)

			out, _, err := RoomInfoWithHostKey(t.Context(), cfg)
			if err != nil || strings.TrimSpace(string(out)) != `{"ok":true}` || srv.connNum.Load() != 2 {
				t.Fatalf("RoomInfoWithHostKey = (%q, %v, conns=%d), want ok + 2 conns", out, err, srv.connNum.Load())
			}

			pool.Reset()
			if _, _, err = RoomInfoWithHostKey(t.Context(), cfg); !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("RoomInfoWithHostKey err = %v, want context.DeadlineExceeded", err)
			}
			if rc := pool.cached(key); rc != nil {
				t.Fatalf("pool.cached(key) = %p after double stall, want nil", rc)
			}
		})
	}
}

type blackholeWriteConn struct {
	net.Conn
	block   atomic.Bool
	blocked chan struct{}
	once    sync.Once
	release chan struct{}
	relOnce sync.Once
}

func (c *blackholeWriteConn) Write(p []byte) (int, error) {
	if c.block.Load() {
		c.once.Do(func() { close(c.blocked) })
		<-c.release
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *blackholeWriteConn) Close() error {
	c.relOnce.Do(func() { close(c.release) })
	return c.Conn.Close()
}

// TestRelayExecStartTimeoutBlackholeWithActiveSiblingDoesNotStall proves that
// when startPooledCmd hits watchSetupTimeout on a blackholed pooled connection
// kept open by an active sibling stream (activeRefs > 0, ctx.Err() == nil),
// relayExecWithHostKey closes sess asynchronously instead of stalling
// synchronously on sess.Close(), retires the stalled connection without
// dropping the sibling stream, and retries cleanly on a fresh connection.
func TestRelayExecStartTimeoutBlackholeWithActiveSiblingDoesNotStall(t *testing.T) {
	t.Parallel()

	var conn1 atomic.Pointer[blackholeWriteConn]
	var dialCount atomic.Int32
	testDone := t.Context().Done()

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		echoDirectTCPIP: true,
		onExec: func(n int32, _ string, ch ssh.Channel, r *ssh.Request) {
			if n == 1 {
				if bw := conn1.Load(); bw != nil {
					bw.block.Store(true)
				}
				<-testDone
				return
			}
			_ = r.Reply(true, nil)
			_, _ = ch.Write([]byte(`{"ok":true}` + "\n"))
			writeExitStatus0(ch)
		},
	})

	pool := newTestPoolWith(t, func(p *RelayPool) { p.watchSetupTimeout = 100 * time.Millisecond })
	cfg := srv.cfg(t, pool)
	cfg.dialTCP = func(ctx context.Context, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		if dialCount.Add(1) == 1 {
			bw := &blackholeWriteConn{
				Conn:    c,
				blocked: make(chan struct{}),
				release: make(chan struct{}),
			}
			t.Cleanup(func() { bw.relOnce.Do(func() { close(bw.release) }) })
			conn1.Store(bw)
			return bw, nil
		}
		return c, nil
	}
	key := relayPoolKey(cfg)

	stream, err := NewRelayClient(cfg).DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer stream.Close()
	assertStreamEcho(t, stream, "sibling-before\n")

	initialRC := pool.cached(key)
	if initialRC == nil || srv.connNum.Load() != 1 {
		t.Fatalf("initial state = (rc=%p, conns=%d), want non-nil + 1", initialRC, srv.connNum.Load())
	}

	type execRes struct {
		out []byte
		err error
	}
	resCh := make(chan execRes, 1)
	go func() {
		out, _, err := RoomInfoWithHostKey(t.Context(), cfg)
		resCh <- execRes{out: out, err: err}
	}()

	res := waitChan(t, resCh, 3*time.Second, "RoomInfoWithHostKey retry past blackholed sess.Close")
	if res.err != nil || strings.TrimSpace(string(res.out)) != `{"ok":true}` {
		t.Fatalf("RoomInfoWithHostKey = (%q, %v), want ok", res.out, res.err)
	}
	if got := srv.connNum.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2", got)
	}
	if afterRC := pool.cached(key); afterRC == nil || afterRC == initialRC {
		t.Fatalf("pool.cached(key) = %p, want fresh connection != %p", afterRC, initialRC)
	}

	bw := conn1.Load()
	if bw == nil {
		t.Fatal("expected blackholeWriteConn on conn 1")
	}
	waitClosed(t, bw.blocked, 2*time.Second, "async sess.Close hitting blocked Write on conn 1")

	retired, refs, closed := rcState(initialRC)
	if !retired || refs != 1 || closed {
		t.Fatalf("initialRC state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
	}

	if err := stream.Close(); err != nil {
		t.Fatalf("stream.Close: %v", err)
	}
	if _, refs, closed := rcState(initialRC); refs != 0 || !closed {
		t.Fatalf("after stream.Close, initialRC state = (activeRefs=%d, closed=%v), want (0, true)", refs, closed)
	}
}

func wrapFirstConnBlackhole(t *testing.T, cfg *RelayClientConfig) *atomic.Pointer[blackholeWriteConn] {
	t.Helper()
	var conn1 atomic.Pointer[blackholeWriteConn]
	var dialCount atomic.Int32
	cfg.dialTCP = func(ctx context.Context, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, err
		}
		if dialCount.Add(1) == 1 {
			bw := &blackholeWriteConn{
				Conn:    c,
				blocked: make(chan struct{}),
				release: make(chan struct{}),
			}
			t.Cleanup(func() { bw.relOnce.Do(func() { close(bw.release) }) })
			conn1.Store(bw)
			return bw, nil
		}
		return c, nil
	}
	return &conn1
}

type blockingTestCloser struct {
	started chan struct{}
	start1  sync.Once
	release <-chan struct{}
}

func (c *blockingTestCloser) Close() error {
	c.start1.Do(func() { close(c.started) })
	<-c.release
	return nil
}

// TestRelaySignalMuxBlackholeStallResetAndClose proves that relaySignalMux.stall,
// RelayPool.Reset, and RelayPool.Close complete promptly instead of deadlocking
// on synchronous m.sess.Close() when the underlying socket write is blackholed.
func TestRelaySignalMuxBlackholeStallResetAndClose(t *testing.T) {
	t.Parallel()

	startSignalRelay := func(t *testing.T) *testSSHRelay {
		t.Helper()
		return startTestSSHRelay(t, testSSHRelayOpts{
			echoDirectTCPIP: true,
			onExec: func(n int32, cmd string, ch ssh.Channel, r *ssh.Request) {
				if cmd != "signal" {
					_ = r.Reply(false, nil)
					_ = ch.Close()
					return
				}
				_ = r.Reply(true, nil)
				serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
					switch req.Op {
					case proto.SignalOpPing:
						write(signalRespOK(req.ID, false, nil))
					case proto.SignalOpResolve:
						name := "warm"
						if n > 1 {
							name = "fresh"
						}
						write(signalRespOK(req.ID, false, proto.ResolveInfo{Name: name, Candidates: []link.Candidate{}}))
					}
					return true
				})
			},
		})
	}

	t.Run("stall_completes_and_retires_with_active_sibling", func(t *testing.T) {
		t.Parallel()
		srv := startSignalRelay(t)
		pool := newTestPool(t)
		cfg := srv.cfg(t, pool)
		conn1 := wrapFirstConnBlackhole(t, &cfg)
		key := relayPoolKey(cfg)
		c := NewRelayClient(cfg)

		stream, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer stream.Close()
		assertStreamEcho(t, stream, "sibling-before\n")

		info1, err := c.Resolve(t.Context())
		if err != nil || info1.Name != "warm" {
			t.Fatalf("Resolve #1 = (%+v, %v), want warm", info1, err)
		}

		initialRC := pool.cached(key)
		if initialRC == nil {
			t.Fatal("expected cached relayConn")
		}
		initialRC.mu.Lock()
		mux := initialRC.mux
		initialRC.mu.Unlock()
		if mux == nil {
			t.Fatal("expected active signal mux on initialRC")
		}

		bw := conn1.Load()
		if bw == nil {
			t.Fatal("expected blackholeWriteConn on conn 1")
		}
		bw.block.Store(true)

		stallDone := make(chan struct{})
		go func() {
			mux.stall(errRelayConnStalled)
			close(stallDone)
		}()

		waitClosed(t, stallDone, 2*time.Second, "relaySignalMux.stall over blackholed socket")
		waitClosed(t, bw.blocked, 2*time.Second, "async signalMux sess.Close hitting blocked Write")

		retired, refs, closed := rcState(initialRC)
		if !retired || refs != 1 || closed {
			t.Fatalf("initialRC state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
		}
		if got := pool.cached(key); got != nil {
			t.Fatalf("pool.cached(key) = %p after stall, want nil", got)
		}

		info2, err := c.Resolve(t.Context())
		if err != nil || info2.Name != "fresh" {
			t.Fatalf("Resolve #2 = (%+v, %v), want fresh", info2, err)
		}
		if got := srv.connNum.Load(); got != 2 {
			t.Fatalf("connNum = %d, want 2", got)
		}

		if err := stream.Close(); err != nil {
			t.Fatalf("stream.Close: %v", err)
		}
		if _, refs, closed := rcState(initialRC); refs != 0 || !closed {
			t.Fatalf("after stream.Close, initialRC state = (activeRefs=%d, closed=%v), want (0, true)", refs, closed)
		}
	})

	t.Run("reset_completes_with_active_mux_on_blackholed_socket", func(t *testing.T) {
		t.Parallel()
		srv := startSignalRelay(t)
		pool := newTestPool(t)
		cfg := srv.cfg(t, pool)
		conn1 := wrapFirstConnBlackhole(t, &cfg)
		key := relayPoolKey(cfg)
		c := NewRelayClient(cfg)

		info, err := c.Resolve(t.Context())
		if err != nil || info.Name != "warm" {
			t.Fatalf("Resolve = (%+v, %v), want warm", info, err)
		}
		initialRC := pool.cached(key)
		if initialRC == nil {
			t.Fatal("expected cached relayConn")
		}
		bw := conn1.Load()
		if bw == nil {
			t.Fatal("expected blackholeWriteConn on conn 1")
		}
		bw.block.Store(true)

		resetDone := make(chan struct{})
		go func() {
			pool.Reset()
			close(resetDone)
		}()
		waitClosed(t, resetDone, 2*time.Second, "RelayPool.Reset with blackholed signalMux")

		if got := pool.cached(key); got != nil {
			t.Fatalf("pool.cached(key) = %p after Reset, want nil", got)
		}
		if _, refs, closed := rcState(initialRC); refs != 0 || !closed {
			t.Fatalf("initialRC state after Reset = (activeRefs=%d, closed=%v), want (0, true)", refs, closed)
		}
	})

	t.Run("close_completes_with_active_mux_on_blackholed_socket", func(t *testing.T) {
		t.Parallel()
		srv := startSignalRelay(t)
		pool := newTestPool(t)
		cfg := srv.cfg(t, pool)
		conn1 := wrapFirstConnBlackhole(t, &cfg)
		key := relayPoolKey(cfg)
		c := NewRelayClient(cfg)

		info, err := c.Resolve(t.Context())
		if err != nil || info.Name != "warm" {
			t.Fatalf("Resolve = (%+v, %v), want warm", info, err)
		}
		initialRC := pool.cached(key)
		if initialRC == nil {
			t.Fatal("expected cached relayConn")
		}
		bw := conn1.Load()
		if bw == nil {
			t.Fatal("expected blackholeWriteConn on conn 1")
		}
		bw.block.Store(true)

		closeDone := make(chan struct{})
		go func() {
			pool.Close()
			close(closeDone)
		}()
		waitClosed(t, closeDone, 2*time.Second, "RelayPool.Close with blackholed signalMux")

		if _, refs, closed := rcState(initialRC); refs != 0 || !closed {
			t.Fatalf("initialRC state after Close = (activeRefs=%d, closed=%v), want (0, true)", refs, closed)
		}
	})
}

// TestDialDiagBlackholeSetupTimeoutAndClose proves that DialDiag setup timeout
// and sessionDiag.Close complete promptly and release the pooled relayConn when
// the underlying socket write is blackholed.
func TestDialDiagBlackholeSetupTimeoutAndClose(t *testing.T) {
	t.Parallel()

	t.Run("setup_timeout_retires_releases_and_retries_past_blackholed_sess_close", func(t *testing.T) {
		t.Parallel()
		var conn1 *atomic.Pointer[blackholeWriteConn]
		testDone := t.Context().Done()

		srv := startTestSSHRelay(t, testSSHRelayOpts{
			echoDirectTCPIP: true,
			onExec: func(n int32, cmd string, ch ssh.Channel, r *ssh.Request) {
				if !strings.HasPrefix(cmd, "diag ") {
					_ = r.Reply(false, nil)
					_ = ch.Close()
					return
				}
				if n == 1 {
					if bw := conn1.Load(); bw != nil {
						bw.block.Store(true)
					}
					<-testDone
					return
				}
				_ = r.Reply(true, nil)
				_, _ = ch.Write([]byte("diag-ok\n"))
				<-testDone
			},
		})

		pool := newTestPoolWith(t, func(p *RelayPool) { p.setupTimeout = 100 * time.Millisecond })
		cfg := srv.cfg(t, pool)
		conn1 = wrapFirstConnBlackhole(t, &cfg)
		key := relayPoolKey(cfg)
		c := NewRelayClient(cfg)

		stream, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer stream.Close()
		assertStreamEcho(t, stream, "sibling-before\n")

		initialRC := pool.cached(key)
		if initialRC == nil || srv.connNum.Load() != 1 {
			t.Fatalf("initial state = (rc=%p, conns=%d), want non-nil + 1", initialRC, srv.connNum.Load())
		}

		type diagRes struct {
			s   diag.Stream
			err error
		}
		resCh := make(chan diagRes, 1)
		go func() {
			s, err := c.DialDiag(t.Context())
			resCh <- diagRes{s: s, err: err}
		}()

		res := waitChan(t, resCh, 3*time.Second, "DialDiag retry past blackholed sess.Close")
		if res.err != nil {
			t.Fatalf("DialDiag: %v", res.err)
		}
		defer res.s.Close()

		if got := srv.connNum.Load(); got != 2 {
			t.Fatalf("connections = %d, want 2", got)
		}
		if afterRC := pool.cached(key); afterRC == nil || afterRC == initialRC {
			t.Fatalf("pool.cached(key) = %p, want fresh connection != %p", afterRC, initialRC)
		}

		bw := conn1.Load()
		if bw == nil {
			t.Fatal("expected blackholeWriteConn on conn 1")
		}
		waitClosed(t, bw.blocked, 2*time.Second, "async DialDiag sess.Close hitting blocked Write")

		retired, refs, closed := rcState(initialRC)
		if !retired || refs != 1 || closed {
			t.Fatalf("initialRC state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
		}

		buf := make([]byte, len("diag-ok\n"))
		if _, err := io.ReadFull(res.s, buf); err != nil || string(buf) != "diag-ok\n" {
			t.Fatalf("diag read = (%q, %v), want diag-ok\n", buf, err)
		}

		if err := stream.Close(); err != nil {
			t.Fatalf("stream.Close: %v", err)
		}
		if _, refs, closed := rcState(initialRC); refs != 0 || !closed {
			t.Fatalf("after stream.Close, initialRC state = (activeRefs=%d, closed=%v), want (0, true)", refs, closed)
		}
	})

	t.Run("session_diag_close_releases_conn_past_blackholed_write", func(t *testing.T) {
		t.Parallel()
		testDone := t.Context().Done()

		srv := startTestSSHRelay(t, testSSHRelayOpts{
			echoDirectTCPIP: true,
			onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
				if !strings.HasPrefix(cmd, "diag ") {
					_ = r.Reply(false, nil)
					_ = ch.Close()
					return
				}
				_ = r.Reply(true, nil)
				<-testDone
			},
		})

		pool := newTestPool(t)
		cfg := srv.cfg(t, pool)
		conn1 := wrapFirstConnBlackhole(t, &cfg)
		key := relayPoolKey(cfg)
		c := NewRelayClient(cfg)

		stream, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer stream.Close()

		diagStream, err := c.DialDiag(t.Context())
		if err != nil {
			t.Fatalf("DialDiag: %v", err)
		}
		initialRC := pool.cached(key)
		if initialRC == nil {
			t.Fatal("expected cached relayConn")
		}
		if _, refs, closed := rcState(initialRC); refs != 2 || closed {
			t.Fatalf("before Close, initialRC state = (activeRefs=%d, closed=%v), want (2, false)", refs, closed)
		}

		bw := conn1.Load()
		if bw == nil {
			t.Fatal("expected blackholeWriteConn on conn 1")
		}
		bw.block.Store(true)

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- diagStream.Close()
		}()
		if err := waitChan(t, closeErrCh, 2*time.Second, "sessionDiag.Close over blackholed socket"); err != nil {
			t.Fatalf("sessionDiag.Close: %v", err)
		}
		waitClosed(t, bw.blocked, 2*time.Second, "async sessionDiag sess.Close hitting blocked Write")

		if retired, refs, closed := rcState(initialRC); retired || refs != 1 || closed {
			t.Fatalf("after diag Close, initialRC state = (retired=%v, activeRefs=%d, closed=%v), want (false, 1, false)", retired, refs, closed)
		}
		// Second Close must be idempotent and non-blocking.
		if err := diagStream.Close(); err != nil {
			t.Fatalf("second sessionDiag.Close: %v", err)
		}
		if _, refs, _ := rcState(initialRC); refs != 1 {
			t.Fatalf("after second diag Close, activeRefs = %d, want 1", refs)
		}

		pool.Reset()
		if err := stream.Close(); err != nil {
			t.Fatalf("stream.Close: %v", err)
		}
		if _, refs, closed := rcState(initialRC); refs != 0 || !closed {
			t.Fatalf("after stream.Close, initialRC state = (activeRefs=%d, closed=%v), want (0, true)", refs, closed)
		}
	})

	t.Run("session_diag_close_sole_retired_ref_closes_blackholed_conn", func(t *testing.T) {
		t.Parallel()
		testDone := t.Context().Done()

		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
				if !strings.HasPrefix(cmd, "diag ") {
					_ = r.Reply(false, nil)
					_ = ch.Close()
					return
				}
				_ = r.Reply(true, nil)
				<-testDone
			},
		})

		pool := newTestPool(t)
		cfg := srv.cfg(t, pool)
		conn1 := wrapFirstConnBlackhole(t, &cfg)
		key := relayPoolKey(cfg)
		c := NewRelayClient(cfg)

		diagStream, err := c.DialDiag(t.Context())
		if err != nil {
			t.Fatalf("DialDiag: %v", err)
		}
		initialRC := pool.cached(key)
		if initialRC == nil {
			t.Fatal("expected cached relayConn")
		}
		pool.Reset()
		if retired, refs, closed := rcState(initialRC); !retired || refs != 1 || closed {
			t.Fatalf("after Reset, initialRC state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
		}

		bw := conn1.Load()
		if bw == nil {
			t.Fatal("expected blackholeWriteConn on conn 1")
		}
		bw.block.Store(true)

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- diagStream.Close()
		}()
		if err := waitChan(t, closeErrCh, 2*time.Second, "sessionDiag.Close retiring sole ref on blackholed socket"); err != nil {
			t.Fatalf("sessionDiag.Close: %v", err)
		}
		if retired, refs, closed := rcState(initialRC); !retired || refs != 0 || !closed {
			t.Fatalf("after sole diag Close, initialRC state = (retired=%v, activeRefs=%d, closed=%v), want (true, 0, true)", retired, refs, closed)
		}
	})
}

// TestPooledWatchSetupAndRelayExecBlackholeCloseDoesNotStall proves that
// pooledWatchSetups cancelled-ctx race branch and relayExecWithHostKeys
// completion branch close their closer/session asynchronously without stalling
// the caller on a blackholed socket.
func TestPooledWatchSetupAndRelayExecBlackholeCloseDoesNotStall(t *testing.T) {
	t.Parallel()

	t.Run("pooled_watch_setup_cancelled_race_closes_async", func(t *testing.T) {
		t.Parallel()
		pool := newTestPool(t)
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })

		for range 20 {
			ctx, cancel := context.WithCancel(t.Context())
			cl := &blockingTestCloser{started: make(chan struct{}), release: release}
			done := make(chan error, 1)
			go func() {
				_, err := pooledWatchSetup(ctx, pool, nil, func() (*blockingTestCloser, error) {
					cancel()
					return cl, nil
				})
				done <- err
			}()
			err := waitChan(t, done, 2*time.Second, "pooledWatchSetup cancelled race past blocking Close")
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("pooledWatchSetup err = %v, want context.Canceled", err)
			}
			waitClosed(t, cl.started, 2*time.Second, "async closeIfCloser invocation")
		}
	})

	t.Run("relay_exec_done_blackhole_does_not_stall", func(t *testing.T) {
		t.Parallel()
		testDone := t.Context().Done()
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			echoDirectTCPIP: true,
			onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
				_ = r.Reply(true, nil)
				// Wait for the client session's automatic stdin EOF so sess.Wait()
				// cannot block on CloseWrite() once onExecStdout blackholes writes.
				_, _ = io.Copy(io.Discard, ch)
				_, _ = ch.Write([]byte(`{"ok":true}` + "\n"))
				_ = ch.CloseWrite()
				// Send a malformed exit-status without closing the channel so
				// sess.Wait() returns early while the client's sess.Close() still
				// has to transmit SSH_MSG_CHANNEL_CLOSE into the blackholed socket.
				_, _ = ch.SendRequest("exit-status", false, nil)
				<-testDone
			},
		})

		var conn1 *atomic.Pointer[blackholeWriteConn]
		pool := newTestPoolWith(t, func(p *RelayPool) {
			p.onExecStdout = func(int) {
				if conn1 != nil {
					if bw := conn1.Load(); bw != nil {
						bw.block.Store(true)
					}
				}
			}
		})
		cfg := srv.cfg(t, pool)
		conn1 = wrapFirstConnBlackhole(t, &cfg)

		stream, err := NewRelayClient(cfg).DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer stream.Close()

		type execRes struct {
			out []byte
			err error
		}
		resCh := make(chan execRes, 1)
		go func() {
			out, _, err := RoomInfoWithHostKey(t.Context(), cfg)
			resCh <- execRes{out: out, err: err}
		}()

		res := waitChan(t, resCh, 2*time.Second, "RoomInfoWithHostKey completion past blackholed sess.Close")
		if res.err == nil || !strings.Contains(res.err.Error(), "malformed exit-status") {
			t.Fatalf("RoomInfoWithHostKey = (%q, %v), want malformed exit-status error", res.out, res.err)
		}
		bw := conn1.Load()
		if bw == nil {
			t.Fatal("expected blackholeWriteConn on conn 1")
		}
		waitClosed(t, bw.blocked, 2*time.Second, "async relayExec sess.Close hitting blocked Write")
	})
}

// TestRelayExecSurvivesIdleReap verifies that an in-flight RelayExec pins its
// pooled relay connection against both explicit and periodic reaper sweeps.
func TestRelayExecSurvivesIdleReap(t *testing.T) {
	t.Parallel()
	clock := linktest.NewFakeClock(time.Unix(1_700_000_000, 0))
	execInFlight := make(chan struct{})
	releaseExec := make(chan struct{})

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
			_ = r.Reply(true, nil)
			close(execInFlight)
			<-releaseExec
			_, _ = ch.Write([]byte(`{"room":"pinned"}` + "\n"))
			writeExitStatus0(ch)
		},
	})

	var reaperSweeps atomic.Int64
	reaperSwept := make(chan struct{}, 1)
	pool := newTestPoolWith(t, func(p *RelayPool) {
		p.idleTimeout = 20 * time.Millisecond
		p.sweepInterval = 5 * time.Millisecond
		p.now = clock.Now
		p.onReaperSweep = func() {
			reaperSweeps.Add(1)
			select {
			case reaperSwept <- struct{}{}:
			default:
			}
		}
	})
	cfg := srv.cfg(t, pool)
	key := relayPoolKey(cfg)

	type execRes struct {
		out []byte
		err error
	}
	resCh := make(chan execRes, 1)
	go func() {
		out, _, err := RoomInfoWithHostKey(t.Context(), cfg)
		resCh <- execRes{out: out, err: err}
	}()
	waitClosed(t, execInFlight, 2*time.Second, "exec to start")

	clock.Advance(1 * time.Minute)
	pool.sweep()
	targetSweeps := reaperSweeps.Load() + 2
	for reaperSweeps.Load() < targetSweeps {
		waitClosed(t, reaperSwept, 2*time.Second, "reaper sweep")
	}
	if pool.cached(key) == nil {
		t.Fatal("pooled connection was reaped while RoomInfoWithHostKey was in flight")
	}

	close(releaseExec)
	if res := waitChan(t, resCh, 2*time.Second, "RoomInfoWithHostKey result"); res.err != nil || strings.TrimSpace(string(res.out)) != `{"room":"pinned"}` {
		t.Fatalf("RoomInfoWithHostKey = (%q, %v)", res.out, res.err)
	}

	clock.Advance(1 * time.Minute)
	pool.sweep()
	if pool.cached(key) != nil {
		t.Fatal("pooled connection was not reaped after RoomInfoWithHostKey completed")
	}
}

// TestRelayExecCancelOnHalfOpenSocketUnblocksResetAndReturns proves that
// cancelling ctx while RelayExec reads over a half-open socket returns
// context.Canceled immediately, keeps the pooled entry, and releases activeRefs
// so Reset() closes the underlying connection promptly.
func TestRelayExecCancelOnHalfOpenSocketUnblocksResetAndReturns(t *testing.T) {
	t.Parallel()
	execStarted := make(chan struct{})
	var startOnce sync.Once
	testDone := t.Context().Done()

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
			_ = r.Reply(true, nil)
			_, _ = ch.Write([]byte(`{"partial":`))
			startOnce.Do(func() { close(execStarted) })
			<-testDone
		},
	})

	proxy := startHalfOpenProxy(t, srv.addr)
	gotPartial := make(chan struct{}, 1)
	pool := newTestPoolWith(t, func(p *RelayPool) {
		p.onExecStdout = func(int) {
			select {
			case gotPartial <- struct{}{}:
			default:
			}
		}
	})
	cfg := srv.cfg(t, pool)
	cfg.Relay = proxy.addr
	key := relayPoolKey(cfg)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := RelayExec(ctx, cfg, "info --json")
		done <- err
	}()

	waitClosed(t, execStarted, 2*time.Second, "exec to start")
	waitClosed(t, gotPartial, 2*time.Second, "partial stdout across proxy")

	initialRC := pool.cached(key)
	if initialRC == nil {
		t.Fatal("expected pooled connection before cancel")
	}

	proxy.blackhole()
	cancel()

	if err := waitChan(t, done, 2*time.Second, "RelayExec cancel over half-open socket"); !errors.Is(err, context.Canceled) {
		t.Fatalf("RelayExec err = %v, want context.Canceled", err)
	}
	if gotRC := pool.cached(key); gotRC != initialRC {
		t.Fatalf("pool.cached(key) = %p after caller cancel, want %p", gotRC, initialRC)
	}

	pool.Reset()
	if got := pool.cached(key); got != nil {
		t.Fatalf("pool.cached(key) = %p after Reset, want nil", got)
	}
	if _, _, closed := rcState(initialRC); !closed {
		t.Fatal("initialRC was not closed by Reset() (activeRefs leaked > 0)")
	}
	sendDone := make(chan error, 1)
	go func() {
		_, _, err := initialRC.client.SendRequest("keepalive@test", true, nil)
		sendDone <- err
	}()
	if err := waitChan(t, sendDone, 2*time.Second, "SendRequest on Reset-closed client"); err == nil {
		t.Fatal("SendRequest on Reset-closed client succeeded, want error")
	}
}

// TestRelayPoolGetInterrupts verifies how RelayPool.get reacts to Reset,
// caller cancel, pool Close, and retireStale during an in-flight dial — both
// for normal stalled TCP dials and dials that ignore ctx cancellation.
func TestRelayPoolGetInterrupts(t *testing.T) {
	t.Parallel()

	t.Run("reset_retries", func(t *testing.T) {
		t.Parallel()
		fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		firstAccepted := make(chan struct{})
		releaseFirst := make(chan struct{})
		t.Cleanup(func() { close(releaseFirst) })
		var accepts atomic.Int32
		go func() {
			for {
				in, err := ln.Accept()
				if err != nil {
					return
				}
				n := accepts.Add(1)
				go func(in net.Conn, n int32) {
					defer in.Close()
					if n == 1 {
						close(firstAccepted)
						<-releaseFirst
						return
					}
					out, err := net.Dial("tcp", fr.addr)
					if err != nil {
						return
					}
					defer out.Close()
					go io.Copy(out, in)
					_, _ = io.Copy(in, out)
				}(in, n)
			}
		}()

		pool := newTestPool(t)
		cfg := fr.cfg(t, pool)
		cfg.Relay = ln.Addr().String()
		key := relayPoolKey(cfg)

		type result struct {
			rc  *relayConn
			err error
		}
		resCh := make(chan result, 1)
		go func() {
			rc, err := pool.get(t.Context(), cfg, key)
			resCh <- result{rc, err}
		}()

		waitClosed(t, firstAccepted, 2*time.Second, "first dial attempt")
		pool.Reset()

		res := waitChan(t, resCh, 3*time.Second, "pool.get retry after Reset")
		if res.err != nil || res.rc == nil || pool.cached(key) != res.rc {
			t.Fatalf("pool.get after Reset = (%p, %v), cached=%p", res.rc, res.err, pool.cached(key))
		}
		assertConnAlive(t, res.rc)
		if got := accepts.Load(); got != 2 {
			t.Fatalf("accepts = %d, want 2 (initial dial + 1 retry)", got)
		}
	})

	for _, mode := range []string{"caller_cancel", "pool_close"} {
		t.Run(mode+"_no_retry", func(t *testing.T) {
			t.Parallel()
			addr, accepted, accepts := startStallListener(t)
			pool := newTestPool(t)
			cfg := RelayClientConfig{Relay: addr, User: "tunn", Target: "gpu.tunn", Signer: testSigner(t), Pool: pool}
			key := relayPoolKey(cfg)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			errCh := make(chan error, 1)
			go func() {
				_, err := pool.get(ctx, cfg, key)
				errCh <- err
			}()

			waitClosed(t, accepted, 2*time.Second, "dial accepted")
			wantErr := context.Canceled
			if mode == "caller_cancel" {
				cancel()
			} else {
				wantErr = errRelayPoolClosed
				if err := pool.Close(); err != nil {
					t.Fatalf("pool.Close: %v", err)
				}
			}

			if err := waitChan(t, errCh, 2*time.Second, "get return on "+mode); !errors.Is(err, wantErr) {
				t.Fatalf("get err = %v, want %v", err, wantErr)
			}
			if got := accepts.Load(); got != 1 {
				t.Fatalf("accepts = %d, want 1 (no retry on %s)", got, mode)
			}
		})
	}

	for _, tc := range []struct {
		mode      string
		wantErr   error
		maxWake   time.Duration
		retryDial bool
	}{
		{"reset", nil, 500 * time.Millisecond, true},
		{"retireStale", nil, 500 * time.Millisecond, true},
		{"close", errRelayPoolClosed, 100 * time.Millisecond, false},
	} {
		t.Run("stalled_dial_"+tc.mode+"_wakes_promptly", func(t *testing.T) {
			t.Parallel()
			srv := startTestSSHRelay(t, testSSHRelayOpts{})
			firstStarted := make(chan struct{})
			unblockFirst := make(chan struct{})
			t.Cleanup(func() { close(unblockFirst) })

			var dialNum atomic.Int32
			pool := newTestPool(t)
			cfg := srv.cfg(t, pool)
			cfg.dialTCP = func(ctx context.Context, addr string) (net.Conn, error) {
				if dialNum.Add(1) == 1 || !tc.retryDial {
					close(firstStarted)
					<-unblockFirst
					return nil, errors.New("stalled first dial finished late")
				}
				var d net.Dialer
				return d.DialContext(ctx, "tcp", addr)
			}
			key := relayPoolKey(cfg)

			errCh := make(chan error, 1)
			go func() {
				_, err := pool.get(context.Background(), cfg, key)
				errCh <- err
			}()

			waitClosed(t, firstStarted, 2*time.Second, "first dial start")
			start := time.Now()
			switch tc.mode {
			case "reset":
				pool.Reset()
			case "retireStale":
				pool.retireStale(key, time.Time{})
			case "close":
				_ = pool.Close()
			}

			err := waitChan(t, errCh, 2*time.Second, "get wake after "+tc.mode)
			if tc.wantErr == nil && err != nil {
				t.Fatalf("get after %s failed: %v", tc.mode, err)
			}
			if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
				t.Fatalf("get err after %s = %v, want %v", tc.mode, err, tc.wantErr)
			}
			if elapsed := time.Since(start); elapsed >= tc.maxWake {
				t.Fatalf("get after %s took %v, want < %v", tc.mode, elapsed, tc.maxWake)
			}
		})
	}
}

// TestRelayPoolRetireStaleInflight verifies B15:
//  1. retireStale cancels and evicts an in-flight dialCall started before `before`.
//  2. retireStale preserves in-flight dialCalls started at/after `before` and other keys.
//  3. A dialCall started before `before` that finishes after `before` records
//     startedAt as createdAt and is still retired by a subsequent retireStale.
func TestRelayPoolRetireStaleInflight(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	gateFirstHandshake := func(t *testing.T, release <-chan struct{}) (*testSSHRelay, <-chan struct{}) {
		t.Helper()
		accepted := make(chan struct{})
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			preHandshake: func(n int32, _ net.Conn) {
				if n == 1 {
					close(accepted)
					<-release
				}
			},
		})
		return srv, accepted
	}

	t.Run("cancels_stale_inflight_and_retries", func(t *testing.T) {
		t.Parallel()
		releaseFirst := make(chan struct{})
		t.Cleanup(func() { close(releaseFirst) })
		srv, firstAccepted := gateFirstHandshake(t, releaseFirst)

		pool, setNow := newManualClockPool(t, base)
		cfg := srv.cfg(t, pool)
		key := relayPoolKey(cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		type res struct {
			rc  *relayConn
			err error
		}
		waiterCh := make(chan res, 1)
		go func() {
			rc, err := pool.get(ctx, cfg, key)
			waiterCh <- res{rc, err}
		}()
		waitClosed(t, firstAccepted, 2*time.Second, "first dial accepted")

		roamAt := base.Add(10 * time.Millisecond)
		setNow(roamAt)
		pool.retireStale(key, roamAt)

		postRC, err := pool.get(ctx, cfg, key)
		if err != nil {
			t.Fatalf("post-roam get: %v", err)
		}
		r := waitChan(t, waiterCh, 2*time.Second, "waiting caller retry after retireStale")
		if r.err != nil || r.rc != postRC {
			t.Fatalf("waiting caller = (%p, %v), want shared fresh conn %p", r.rc, r.err, postRC)
		}
		if got := srv.connNum.Load(); got < 2 {
			t.Fatalf("accepts = %d, want >= 2", got)
		}
	})

	t.Run("preserves_fresh_inflight_and_other_keys", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		var releaseOnce sync.Once
		doRelease := func() { releaseOnce.Do(func() { close(release) }) }
		defer doRelease()

		srv1, k1Accepted := gateFirstHandshake(t, release)
		srv2, k2Accepted := gateFirstHandshake(t, release)

		pool, setNow := newManualClockPool(t, base)
		signer := testSigner(t)
		cfg1 := RelayClientConfig{Relay: srv1.addr, User: "tunn", Target: "a.tunn", Signer: signer, Pool: pool}
		cfg2 := RelayClientConfig{Relay: srv2.addr, User: "tunn", Target: "b.tunn", Signer: signer, Pool: pool}
		key1, key2 := relayPoolKey(cfg1), relayPoolKey(cfg2)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		err2Ch := make(chan error, 1)
		go func() {
			_, err := pool.get(ctx, cfg2, key2)
			err2Ch <- err
		}()
		waitClosed(t, k2Accepted, 2*time.Second, "key2 dial accepted")

		roamAt := base.Add(10 * time.Millisecond)
		setNow(roamAt)
		err1Ch := make(chan error, 1)
		go func() {
			_, err := pool.get(ctx, cfg1, key1)
			err1Ch <- err
		}()
		waitClosed(t, k1Accepted, 2*time.Second, "key1 dial accepted")

		pool.retireStale(key1, roamAt)
		doRelease()

		for name, ch := range map[string]chan error{"key1": err1Ch, "key2": err2Ch} {
			if err := waitChan(t, ch, 2*time.Second, name+" get"); err != nil {
				t.Fatalf("%s get failed: %v", name, err)
			}
		}
		if srv1.connNum.Load() != 1 || srv2.connNum.Load() != 1 {
			t.Fatalf("accepts = (%d, %d), want (1, 1)", srv1.connNum.Load(), srv2.connNum.Load())
		}
	})

	t.Run("started_before_finished_after_is_still_retired", func(t *testing.T) {
		t.Parallel()
		proceed := make(chan struct{})
		srv, accepted := gateFirstHandshake(t, proceed)

		pool, setNow := newManualClockPool(t, base)
		cfg := srv.cfg(t, pool)
		key := relayPoolKey(cfg)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		doneCh := make(chan *relayConn, 1)
		go func() {
			rc, err := pool.get(ctx, cfg, key)
			if err != nil {
				t.Errorf("get: %v", err)
			}
			doneCh <- rc
		}()
		waitClosed(t, accepted, 2*time.Second, "dial accepted")

		roamAt := base.Add(5 * time.Millisecond)
		setNow(base.Add(20 * time.Millisecond))
		close(proceed)

		rc := <-doneCh
		if rc == nil || !rc.createdAt.Equal(base) {
			t.Fatalf("rc = %v, createdAt want %v", rc, base)
		}
		pool.retireStale(key, roamAt)
		if got := pool.cached(key); got != nil {
			t.Fatalf("pool.cached(key) = %p after retireStale, want nil", got)
		}
	})
}

// TestRelayClientSetupTimeoutRetiresInsteadOfDrop verifies B25 end-to-end:
// when setup() times out on a pooled connection carrying an active pinned
// DialRelay stream, withRelay retires conn 1 and retries DialDiag on conn 2
// without killing the sibling live stream.
func TestRelayClientSetupTimeoutRetiresInsteadOfDrop(t *testing.T) {
	t.Parallel()
	unblockStall := make(chan struct{})
	t.Cleanup(func() { close(unblockStall) })

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		echoDirectTCPIP: true,
		onSession: func(connNum int32, nc ssh.NewChannel) bool {
			if connNum == 1 {
				<-unblockStall
				_ = nc.Reject(ssh.Prohibited, "stalled")
				return true
			}
			return false
		},
		onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			if r.WantReply {
				_ = r.Reply(true, nil)
			}
			_, _ = io.WriteString(ch, "diag-ok:"+cmd+"\n")
			writeExitStatus0(ch)
		},
	})

	pool := newTestPoolWith(t, func(p *RelayPool) { p.setupTimeout = 80 * time.Millisecond })
	client := NewRelayClient(srv.cfg(t, pool))
	client.SetResumeFallback(true)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	liveStream, err := client.DialRelay(ctx)
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer liveStream.Close()
	assertStreamEcho(t, liveStream, "ping1\n")

	ds, err := client.DialDiag(ctx)
	if err != nil {
		t.Fatalf("DialDiag: %v", err)
	}
	diagOut, err := io.ReadAll(ds)
	_ = ds.Close()
	if err != nil || !strings.Contains(string(diagOut), "diag-ok:") {
		t.Fatalf("DialDiag = (%q, %v), want diag-ok:", diagOut, err)
	}
	if got := srv.connNum.Load(); got < 2 {
		t.Fatalf("server conn count = %d, want >= 2", got)
	}

	// Verify the sibling live DialRelay stream on conn 1 was NOT dropped!
	assertStreamEcho(t, liveStream, "ping2\n")
}

// TestRelayPoolRetireStalePoolCutoff proves RelayClient.RetireStalePool retires
// stale entries for its key only, preserves other keys, preserves fresh
// in-flight dials, and preserves freshly dialed connections created after cutoff.
func TestRelayPoolRetireStalePoolCutoff(t *testing.T) {
	t.Parallel()
	pool := newTestPool(t)
	rcTransport := NewRelayClient(RelayClientConfig{Relay: "relay.example:22", Target: "gpu.tunn", Pool: pool})

	cutoff := time.Now()
	staleCreated := cutoff.Add(-time.Minute)
	staleRC := &relayConn{pool: pool, key: rcTransport.key, createdAt: staleCreated}
	otherRC := &relayConn{pool: pool, key: "other-key", createdAt: staleCreated}
	inflightCtx, inflightCancel := context.WithCancel(context.Background())
	defer inflightCancel()
	inflightCall := &dialCall{done: make(chan struct{}), cancel: inflightCancel, startedAt: cutoff.Add(time.Second)}

	pool.mu.Lock()
	pool.conns()[staleRC.key] = staleRC
	pool.conns()[otherRC.key] = otherRC
	pool.inflights()[rcTransport.key] = inflightCall
	pool.mu.Unlock()

	rcTransport.RetireStalePool(cutoff)

	if pool.cached(staleRC.key) != nil {
		t.Fatal("expected stale pooled conn for this key to be retired")
	}
	if retired, _, closed := rcState(staleRC); !retired || !closed {
		t.Fatalf("stale conn state: retired=%v closed=%v, want true/true", retired, closed)
	}
	if pool.cached(otherRC.key) != otherRC {
		t.Fatal("RetireStalePool unexpectedly retired another pool key's connection")
	}
	if retired, _, closed := rcState(otherRC); retired || closed {
		t.Fatalf("other conn state: retired=%v closed=%v, want false/false", retired, closed)
	}
	if err := inflightCtx.Err(); err != nil {
		t.Fatalf("RetireStalePool cancelled fresh concurrent in-flight relay dial: %v", err)
	}

	freshRC := &relayConn{pool: pool, key: rcTransport.key, createdAt: cutoff.Add(time.Millisecond)}
	pool.mu.Lock()
	pool.conns()[freshRC.key] = freshRC
	pool.mu.Unlock()

	rcTransport.RetireStalePool(cutoff)
	if pool.cached(freshRC.key) != freshRC {
		t.Fatal("backoff retry retired a freshly dialed relay conn created after cutoff")
	}
	if retired, _, closed := rcState(freshRC); retired || closed {
		t.Fatalf("fresh conn state: retired=%v closed=%v, want false/false", retired, closed)
	}
}

// TestRelayPoolKeepAlive verifies periodic "keepalive@openssh.com" global
// requests keep healthy connections cached, detect severed idle connections
// and trigger a fresh redial, and drop hung connections on keepAliveTimeout.
func TestRelayPoolKeepAlive(t *testing.T) {
	t.Parallel()

	t.Run("sends_global_requests", func(t *testing.T) {
		t.Parallel()
		srv, kaSeen := startKeepAliveRelay(t, true)
		pool := newTestPoolWith(t, func(p *RelayPool) {
			p.keepAliveInterval = 20 * time.Millisecond
			p.keepAliveTimeout = 200 * time.Millisecond
		})
		cfg := srv.cfg(t, pool)
		key := relayPoolKey(cfg)
		rc, err := pool.get(context.Background(), cfg, key)
		if err != nil {
			t.Fatalf("pool.get: %v", err)
		}
		for i := range 2 {
			waitClosed(t, kaSeen, 2*time.Second, fmt.Sprintf("keepalive@openssh.com #%d", i+1))
		}
		if pool.cached(key) != rc {
			t.Fatal("healthy pooled conn was unexpectedly evicted during keepalive")
		}
	})

	t.Run("dead_idle_conn_redials", func(t *testing.T) {
		t.Parallel()
		srv, kaSeen := startKeepAliveRelay(t, true)
		proxy := startKillableProxy(t, srv.addr)
		pool := newTestPoolWith(t, func(p *RelayPool) {
			p.keepAliveInterval = 20 * time.Millisecond
			p.keepAliveTimeout = 200 * time.Millisecond
		})
		cfg := srv.cfg(t, pool)
		cfg.Relay = proxy.addr
		key := relayPoolKey(cfg)

		rc1, err := pool.get(context.Background(), cfg, key)
		if err != nil {
			t.Fatalf("initial pool.get: %v", err)
		}
		waitClosed(t, kaSeen, 2*time.Second, "initial keepalive traffic")

		proxy.killAll()
		linktest.Eventually(t, 2*time.Second, "dead pooled conn to be dropped", func() bool {
			return pool.cached(key) == nil
		})

		rc2, err := pool.get(context.Background(), cfg, key)
		if err != nil || rc2 == rc1 || proxy.connTotal() < 2 {
			t.Fatalf("post-drop get = (%p, %v, conns=%d), want fresh conn != %p", rc2, err, proxy.connTotal(), rc1)
		}
	})

	t.Run("timeout_drops_hung_conn", func(t *testing.T) {
		t.Parallel()
		srv, kaSeen := startKeepAliveRelay(t, false)
		pool := newTestPoolWith(t, func(p *RelayPool) {
			p.keepAliveInterval = 20 * time.Millisecond
			p.keepAliveTimeout = 50 * time.Millisecond
		})
		cfg := srv.cfg(t, pool)
		key := relayPoolKey(cfg)
		if _, err := pool.get(context.Background(), cfg, key); err != nil {
			t.Fatalf("pool.get: %v", err)
		}
		waitClosed(t, kaSeen, 2*time.Second, "keepalive@openssh.com")
		linktest.Eventually(t, 2*time.Second, "hung pooled conn to be dropped on keepalive timeout", func() bool {
			return pool.cached(key) == nil
		})
	})
}

// TestRelaySignalMuxPingBlackholeIdleAndColdWake verifies SignalOpPing
// liveness probing on the embedded relayssh path.
func TestRelaySignalMuxPingBlackholeIdleAndColdWake(t *testing.T) {
	t.Parallel()

	startBlackholeSignalRelay := func(t *testing.T) (*testSSHRelay, *atomic.Bool) {
		t.Helper()
		var blackholeConn1 atomic.Bool
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(n int32, _ string, ch ssh.Channel, r *ssh.Request) {
				_ = r.Reply(true, nil)
				serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
					if n == 1 && blackholeConn1.Load() {
						return true
					}
					switch req.Op {
					case proto.SignalOpPing:
						write(signalRespOK(req.ID, false, nil))
					case proto.SignalOpResolve:
						name := "warm"
						if n > 1 {
							name = "fresh"
						}
						write(signalRespOK(req.ID, false, proto.ResolveInfo{Name: name, Candidates: []link.Candidate{}}))
					}
					return true
				})
			},
		})
		return srv, &blackholeConn1
	}

	t.Run("blackholed_idle_stream_retires_and_retries_fast", func(t *testing.T) {
		t.Parallel()
		srv, blackholeConn1 := startBlackholeSignalRelay(t)
		pool := newTestPoolWith(t, func(p *RelayPool) {
			p.signalPingThreshold = 120 * time.Millisecond
			p.signalIdlePingThreshold = 40 * time.Millisecond
			p.signalPingTimeout = 80 * time.Millisecond
		})
		c := NewRelayClient(srv.cfg(t, pool))

		if info1, err := c.Resolve(t.Context()); err != nil || info1.Name != "warm" {
			t.Fatalf("Resolve #1 = (%+v, %v), want warm", info1, err)
		}
		time.Sleep(60 * time.Millisecond)
		blackholeConn1.Store(true)

		start := time.Now()
		info2, err := c.Resolve(t.Context())
		if err != nil || info2.Name != "fresh" {
			t.Fatalf("Resolve #2 = (%+v, %v), want fresh", info2, err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("Resolve #2 took %v, want fast ping-driven recovery (< 2s)", elapsed)
		}
		if got := srv.connNum.Load(); got != 2 {
			t.Fatalf("connNum = %d, want 2", got)
		}
	})

	t.Run("healthy_cold_wake_kept_alive_by_ping", func(t *testing.T) {
		t.Parallel()
		var pings atomic.Int32
		pingReplied := make(chan struct{})
		var pingOnce sync.Once
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
				_ = r.Reply(true, nil)
				serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
					switch req.Op {
					case proto.SignalOpPing:
						pings.Add(1)
						write(signalRespOK(req.ID, false, nil))
						pingOnce.Do(func() { close(pingReplied) })
					case proto.SignalOpResolve:
						go func(id uint64) {
							select {
							case <-pingReplied:
							case <-t.Context().Done():
								return
							}
							write(signalRespOK(id, false, proto.ResolveInfo{Name: "cold-node", Candidates: []link.Candidate{}}))
						}(req.ID)
					}
					return true
				})
			},
		})

		pool := newTestPoolWith(t, func(p *RelayPool) {
			p.signalPingThreshold = 60 * time.Millisecond
			p.signalIdlePingThreshold = 120 * time.Millisecond
			p.signalPingTimeout = 60 * time.Millisecond
		})
		c := NewRelayClient(srv.cfg(t, pool))

		if info, err := c.Resolve(t.Context()); err != nil || info.Name != "cold-node" {
			t.Fatalf("cold-wake Resolve = (%+v, %v), want cold-node", info, err)
		}
		if pings.Load() < 1 || srv.connNum.Load() != 1 {
			t.Fatalf("pings=%d conns=%d, want >=1 and 1", pings.Load(), srv.connNum.Load())
		}
	})

	t.Run("tighter_parent_ctx_on_blackhole_retires_dead_conn", func(t *testing.T) {
		t.Parallel()
		srv, blackholeConn1 := startBlackholeSignalRelay(t)
		pool := newTestPoolWith(t, func(p *RelayPool) {
			p.signalPingThreshold = 50 * time.Millisecond
			p.signalIdlePingThreshold = 100 * time.Millisecond
			p.signalPingTimeout = 60 * time.Millisecond
		})
		c := NewRelayClient(srv.cfg(t, pool))

		if _, err := c.Resolve(t.Context()); err != nil {
			t.Fatalf("warm Resolve: %v", err)
		}
		rc1 := pool.cached(c.key)
		if rc1 == nil {
			t.Fatal("expected cached rc1")
		}

		blackholeConn1.Store(true)
		tightCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		_, err := c.Resolve(tightCtx)
		cancel()
		if err == nil {
			t.Fatal("expected error under tightCtx on blackholed conn")
		}
		linktest.Eventually(t, 2*time.Second, "dead pooled rc1 retired after liveness probe failed", func() bool {
			return pool.cached(c.key) != rc1
		})
	})

	t.Run("client_cancel_sends_signal_op_cancel", func(t *testing.T) {
		t.Parallel()
		reqSeen := make(chan uint64, 1)
		cancelSeen := make(chan uint64, 1)
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
				_ = r.Reply(true, nil)
				serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
					switch req.Op {
					case proto.SignalOpResolve:
						reqSeen <- req.ID
					case proto.SignalOpCancel:
						cancelSeen <- req.ID
					case proto.SignalOpPing:
						write(signalRespOK(req.ID, false, nil))
					}
					return true
				})
			},
		})

		pool := newTestPoolWith(t, func(p *RelayPool) { p.signalPingThreshold = -1 })
		c := NewRelayClient(srv.cfg(t, pool))

		reqCtx, reqCancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := c.Resolve(reqCtx)
			done <- err
		}()

		reqID := waitChan(t, reqSeen, 2*time.Second, "relay to receive Resolve")
		reqCancel()
		if err := waitChan(t, done, 2*time.Second, "canceled Resolve return"); !errors.Is(err, errSessionAbandoned) {
			t.Fatalf("canceled Resolve err = %v, want errSessionAbandoned", err)
		}
		if got := waitChan(t, cancelSeen, 2*time.Second, "relay to receive SignalOpCancel"); got != reqID {
			t.Fatalf("relay received cancel for ID %d, want %d", got, reqID)
		}
	})

	t.Run("client_cancel_during_write_phase_sends_signal_op_cancel", func(t *testing.T) {
		t.Parallel()
		r, w := io.Pipe()
		defer r.Close()
		defer w.Close()

		reqCtx, reqCancel := context.WithCancel(t.Context())
		defer reqCancel()

		doReturned := make(chan error, 1)
		wrap := &cancelOnFirstWrite{
			w: w,
			onFirstWritten: func() {
				reqCancel()
				// Hold writeMu briefly (well under sendCancelIf's 50ms budget)
				// so doStream's write-phase select observes opCtx.Done() before
				// Write returns; returning then releases writeMu for sendCancelIf.
				time.Sleep(15 * time.Millisecond)
			},
		}

		reqSeen := make(chan uint64, 1)
		cancelSeen := make(chan uint64, 1)
		go serveSignalLoop(struct {
			io.Reader
			io.Writer
		}{r, io.Discard}, func(req proto.SignalReq, _ func(proto.SignalResp)) bool {
			switch req.Op {
			case proto.SignalOpResolve:
				reqSeen <- req.ID
			case proto.SignalOpCancel:
				cancelSeen <- req.ID
			}
			return true
		})

		m := &relaySignalMux{stdin: wrap, pending: map[uint64]*signalWaiter{}}
		go func() {
			opCtx, opCancel := context.WithTimeout(reqCtx, 5*time.Second)
			defer opCancel()
			_, err := m.do(reqCtx, opCtx, proto.SignalOpResolve, "gpu", nil)
			doReturned <- err
		}()

		reqID := waitChan(t, reqSeen, 2*time.Second, "reader to receive Resolve")
		if err := waitChan(t, doReturned, 2*time.Second, "canceled do return"); !errors.Is(err, errSessionAbandoned) {
			t.Fatalf("do err = %v, want errSessionAbandoned", err)
		}
		if got := waitChan(t, cancelSeen, 2*time.Second, "SignalOpCancel after write-phase cancel"); got != reqID {
			t.Fatalf("received cancel for ID %d, want %d", got, reqID)
		}
	})
}

type cancelOnFirstWrite struct {
	w              io.WriteCloser
	first          atomic.Bool
	onFirstWritten func()
}

func (c *cancelOnFirstWrite) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	if err == nil && c.first.CompareAndSwap(false, true) && c.onFirstWritten != nil {
		c.onFirstWritten()
	}
	return n, err
}

func (c *cancelOnFirstWrite) Close() error { return c.w.Close() }

// TestRelaySignalMuxDeadUnbindsAndPreservesSiblingDialRelay verifies that when
// a pooled relaySignalMux dies (signal session EOF/error), it unbinds promptly
// from its pool entry without poisoning subsequent signaling or tearing down
// healthy sibling DialRelay terminal streams sharing that SSH connection.
func TestRelaySignalMuxDeadUnbindsAndPreservesSiblingDialRelay(t *testing.T) {
	t.Parallel()

	t.Run("idle_signal_eof_unbinds_without_killing_sibling_or_poisoning", func(t *testing.T) {
		t.Parallel()
		var sigCount atomic.Int32
		killFirstSig := make(chan struct{})
		firstSigClosed := make(chan struct{})

		srv := startTestSSHRelay(t, testSSHRelayOpts{
			echoDirectTCPIP: true,
			onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
				if cmd != "signal" {
					_ = r.Reply(false, nil)
					_ = ch.Close()
					return
				}
				_ = r.Reply(true, nil)
				seq := sigCount.Add(1)
				if seq == 1 {
					go func() {
						<-killFirstSig
						_ = ch.Close()
						close(firstSigClosed)
					}()
				}
				serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
					switch req.Op {
					case proto.SignalOpPing:
						write(signalRespOK(req.ID, false, nil))
					case proto.SignalOpResolve:
						write(signalRespOK(req.ID, false, proto.ResolveInfo{
							Name:       fmt.Sprintf("sig-%d", seq),
							Candidates: []link.Candidate{},
						}))
					}
					return true
				})
			},
		})

		pool := newTestPool(t)
		client := NewRelayClient(srv.cfg(t, pool))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		liveStream, err := client.DialRelay(ctx)
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer liveStream.Close()
		assertStreamEcho(t, liveStream, "before-eof\n")

		info1, err := client.Resolve(ctx)
		if err != nil || info1.Name != "sig-1" {
			t.Fatalf("Resolve #1 = (%+v, %v), want sig-1", info1, err)
		}
		rc := pool.cached(client.key)
		if rc == nil {
			t.Fatal("expected cached relayConn")
		}

		close(killFirstSig)
		waitClosed(t, firstSigClosed, 2*time.Second, "first signal session closed")

		linktest.Eventually(t, 2*time.Second, "dead signal mux unbound from relayConn", func() bool {
			rc.mu.Lock()
			m := rc.mux
			rc.mu.Unlock()
			return m == nil
		})

		assertStreamEcho(t, liveStream, "after-eof\n")

		info2, err := client.Resolve(ctx)
		if err != nil || info2.Name != "sig-2" {
			t.Fatalf("Resolve #2 = (%+v, %v), want sig-2", info2, err)
		}
		assertStreamEcho(t, liveStream, "after-resolve2\n")
	})

	t.Run("inflight_signal_eof_retires_without_killing_sibling", func(t *testing.T) {
		t.Parallel()
		var sigCount atomic.Int32
		req1Seen := make(chan struct{})

		srv := startTestSSHRelay(t, testSSHRelayOpts{
			echoDirectTCPIP: true,
			onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
				if cmd != "signal" {
					_ = r.Reply(false, nil)
					_ = ch.Close()
					return
				}
				_ = r.Reply(true, nil)
				seq := sigCount.Add(1)
				serveSignalLoop(ch, func(req proto.SignalReq, write func(proto.SignalResp)) bool {
					switch req.Op {
					case proto.SignalOpPing:
						write(signalRespOK(req.ID, false, nil))
					case proto.SignalOpResolve:
						if seq == 1 {
							close(req1Seen)
							_ = ch.Close()
							return false
						}
						write(signalRespOK(req.ID, false, proto.ResolveInfo{
							Name:       fmt.Sprintf("recovered-%d", seq),
							Candidates: []link.Candidate{},
						}))
					}
					return true
				})
			},
		})

		pool := newTestPool(t)
		client := NewRelayClient(srv.cfg(t, pool))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		liveStream, err := client.DialRelay(ctx)
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer liveStream.Close()
		assertStreamEcho(t, liveStream, "before-inflight\n")

		info, err := client.Resolve(ctx)
		if err != nil || !strings.HasPrefix(info.Name, "recovered-") {
			t.Fatalf("Resolve after mid-RPC signal EOF = (%+v, %v), want recovered-*", info, err)
		}
		assertStreamEcho(t, liveStream, "after-inflight\n")
	})
}

// TestSessionDiagEOFDrainsStderr pins that sessionDiag.Read waits for the
// stderr copier goroutine before returning io.EOF so Reason() immediately sees
// the remote diagnostic message after a relay refusal or channel close.
func TestSessionDiagEOFDrainsStderr(t *testing.T) {
	t.Parallel()

	t.Run("eof_waits_for_stderr_drain", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			errb := &syncBuffer{}
			stderrDone := make(chan struct{})
			ds := &sessionDiag{
				stdout:     strings.NewReader(""),
				errb:       errb,
				stderrDone: stderrDone,
			}
			readErrCh := make(chan error, 1)
			go func() {
				_, err := ds.Read(make([]byte, 16))
				readErrCh <- err
			}()
			synctest.Wait()
			select {
			case err := <-readErrCh:
				t.Fatalf("Read returned %v before stderr drain completed", err)
			default:
			}
			_, _ = errb.Write([]byte("tunn.sh: node too old\n"))
			close(stderrDone)
			synctest.Wait()
			select {
			case err := <-readErrCh:
				if err != io.EOF {
					t.Fatalf("Read error = %v, want io.EOF", err)
				}
			default:
				t.Fatal("Read remained blocked after stderr drain completed")
			}
			if r := ds.Reason(); r != "tunn.sh: node too old" {
				t.Fatalf("Reason() = %q, want %q", r, "tunn.sh: node too old")
			}
		})
	})

	t.Run("immediate_stderr_refusal_reason", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
				if r.WantReply {
					_ = r.Reply(true, nil)
				}
				_, _ = io.WriteString(ch.Stderr(), "tunn.sh: node offline\n")
				writeExitStatus0(ch)
			},
		})
		pool := newTestPool(t)
		client := NewRelayClient(srv.cfg(t, pool))
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		ds, err := client.DialDiag(ctx)
		if err != nil {
			t.Fatalf("DialDiag: %v", err)
		}
		defer ds.Close()

		got, err := io.ReadAll(ds)
		if err != nil || len(got) != 0 {
			t.Fatalf("ReadAll = (%q, %v), want empty EOF", got, err)
		}
		if r := ds.Reason(); r != "tunn.sh: node offline" {
			t.Fatalf("Reason() = %q, want %q", r, "tunn.sh: node offline")
		}
	})
}
