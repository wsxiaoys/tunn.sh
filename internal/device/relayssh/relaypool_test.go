package relayssh

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/linktest"
)

// TestRelayPoolSharesOneConnection: two RelayClients for different targets (and
// differently spelled but equivalent relay/user defaults) that key to the same
// (relay, user, caller key, host-key pin) share one pooled *ssh.Client — the
// embedded equivalent of the desktop ControlMaster's warm connection — so the
// second client opens no new TCP/SSH connection.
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
		return NewRelayClient(RelayClientConfig{
			Relay: relay, User: user, Target: target, Port: "22",
			Signer: signer, HostKey: ssh.FixedHostKey(fr.pub),
			HostKeyPin: ssh.FingerprintSHA256(fr.pub), Pool: pool,
		})
	}
	a := mk(proxy.addr, "", "gpu.tunn")             // bare host:port, default user
	b := mk("["+host+"]:"+port, "tunn", "cpu.tunn") // bracketed host, explicit default user, different target
	if a.key != b.key {
		t.Fatalf("equivalent configs keyed apart:\n %q\n %q", a.key, b.key)
	}

	pa, err := a.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch a: %v", err)
	}
	if _, err := pa.Exchange(link.PunchReq{Token: "a"}); err != nil {
		t.Fatalf("Exchange a: %v", err)
	}
	pb, err := b.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch b: %v", err)
	}
	if _, err := pb.Exchange(link.PunchReq{Token: "b"}); err != nil {
		t.Fatalf("Exchange b: %v", err)
	}

	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay TCP connections = %d, want 1 (the pool must share one)", got)
	}
	if pool.cached(a.key) == nil || pool.cached(a.key) != pool.cached(b.key) {
		t.Fatal("the two clients did not share one pooled connection")
	}
}

// TestRelayPoolSignalMultiplex: concurrent punch/resolve ops ride ONE `signal`
// session on the shared connection (the relay sees a single session), instead
// of one session per op.
func TestRelayPoolSignalMultiplex(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}, func(net.Conn) {})
	fr.answerRelay.Store(true)
	pool := newTestPool(t)
	c := NewRelayClient(RelayClientConfig{
		Relay: fr.addr, Target: "gpu.tunn", Port: "22",
		Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	errs := make([]error, 0, 6)
	var mu sync.Mutex
	record := func(err error) {
		mu.Lock()
		errs = append(errs, err)
		mu.Unlock()
	}
	for i := 0; i < 2; i++ {
		wg.Add(3)
		go func() {
			defer wg.Done()
			p, err := c.StartPunch(ctx)
			if err == nil {
				_, err = p.Exchange(link.PunchReq{Token: "t"})
			}
			record(err)
		}()
		go func() {
			defer wg.Done()
			_, err := c.Resolve(ctx)
			record(err)
		}()
		go func() {
			defer wg.Done()
			_, err := c.Relay(ctx, link.RelayReq{Version: 1})
			record(err)
		}()
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("op %d: %v", i, err)
		}
	}
	if got := fr.session.Load(); got != 1 {
		t.Fatalf("relay signal sessions = %d, want 1 (the ops must be multiplexed)", got)
	}
}

// TestRelayPoolKeyDiscriminatesIdentity: a different caller key (or relay) must
// not share a pooled connection.
func TestRelayPoolKeyDiscriminatesIdentity(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	pool := newTestPool(t)
	mk := func(s ssh.Signer, relay string) *RelayClient {
		return NewRelayClient(RelayClientConfig{
			Relay: relay, Target: "gpu.tunn", Port: "22",
			Signer: s, HostKey: ssh.FixedHostKey(fr.pub),
			HostKeyPin: ssh.FingerprintSHA256(fr.pub), Pool: pool,
		})
	}
	a := mk(testSigner(t), fr.addr)
	b := mk(testSigner(t), fr.addr)
	if a.key == b.key {
		t.Fatal("two different caller keys shared a pool key")
	}
	c := mk(a.cfg.Signer, fr.addr+"x")
	if a.key == c.key {
		t.Fatal("two different relays shared a pool key")
	}
}

// TestRelayPoolKeyNormalizesDefaults: the pool key must canonicalize the relay
// address (default port 22, bracketed host) and the username (default "tunn")
// exactly as RelayClient dials and authenticates, so the production pair — a
// room-info call naming the relay "host:22" and a terminal open naming it
// "host" — share one pooled connection instead of paying a second cold handshake.
func TestRelayPoolKeyNormalizesDefaults(t *testing.T) {
	t.Parallel()
	signer := testSigner(t)
	mk := func(relay, user string) string {
		return relayPoolKey(RelayClientConfig{Relay: relay, User: user, Signer: signer})
	}

	bare := mk("relay.example", "tunn")
	if got := mk("relay.example:22", "tunn"); got != bare {
		t.Fatalf("relay \"host:22\" and \"host\" keyed differently:\n %q\n %q", got, bare)
	}
	if got := mk("relay.example", ""); got != bare {
		t.Fatalf("user \"\" and \"tunn\" keyed differently:\n %q\n %q", got, bare)
	}
	// The production quartet — the two relay spellings crossed with the two user
	// spellings — plus bracketed hosts must all collapse to one key.
	if got := mk("relay.example:22", ""); got != bare {
		t.Fatalf("the default-port/default-user quartet did not collapse to one key: %q vs %q", got, bare)
	}
	if got := mk("[relay.example]:22", "tunn"); got != bare {
		t.Fatalf("bracketed host keyed differently: %q vs %q", got, bare)
	}

	// A non-default port or user must still be its own entry.
	if mk("relay.example:2222", "tunn") == bare {
		t.Fatal("a non-default port shared the default-port key")
	}
	if mk("relay.example", "alice") == bare {
		t.Fatal("a non-default user shared the default-user key")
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
	var dialed atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := NewRelayClient(RelayClientConfig{
				Relay: proxy.addr, Target: "gpu.tunn", Port: "22",
				Signer: signer, HostKey: ssh.FixedHostKey(fr.pub),
				HostKeyPin: ssh.FingerprintSHA256(fr.pub), Pool: pool,
			})
			if _, err := c.connect(context.Background()); err == nil {
				dialed.Add(1)
			}
		}()
	}
	wg.Wait()
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("concurrent connect dialed %d connections, want 1", got)
	}
}

// TestRoomWatchSurvivesIdleReap verifies that an open RoomWatch pins its pooled
// relay connection against RelayPool.sweep even when the room is quiet for
// longer than idleTimeout, and that subsequent lines still arrive.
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

	pool := &RelayPool{
		idleTimeout: 5 * time.Minute,
		now:         clock.Now,
	}
	t.Cleanup(func() { _ = pool.Close() })

	cfg := srv.cfg(t, pool)
	poolKey := relayPoolKey(cfg)

	got := make(chan string, 4)
	done := make(chan error, 1)
	go func() {
		done <- RoomWatch(ctx, cfg, func(line []byte) {
			got <- string(line)
		})
	}()

	select {
	case l := <-got:
		if l != `{"room":"r1","self":"a","nodes":[]}` {
			t.Fatalf("first line = %q, want initial snapshot", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first line")
	}

	// Advance the fake clock well past idleTimeout, then trigger the idle reaper.
	clock.Advance(10 * time.Minute)
	pool.sweep()

	if rc := pool.cached(poolKey); rc == nil {
		t.Fatal("pooled connection was reaped while RoomWatch was open")
	}

	// Have the fake server send a second line and confirm the watch receives it.
	close(sendSecond)
	select {
	case l := <-got:
		if l != `{"room":"r1","self":"a","nodes":[{"name":"gpu","status":"online"}]}` {
			t.Fatalf("second line = %q, want updated snapshot", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second line after idle sweep")
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoomWatch did not stop on cancel")
	}

	// Once the watch ends, an idle sweep after idleTimeout reaps the connection normally.
	clock.Advance(6 * time.Minute)
	pool.sweep()
	if rc := pool.cached(poolKey); rc != nil {
		t.Fatal("pooled connection was not reaped after RoomWatch ended")
	}
}

// TestRoomWatchCleanServerCloseReturnsEOF verifies that a graceful server-side
// stream end (exit status 0) while ctx is still live returns io.ErrUnexpectedEOF
// so callers know to reconnect rather than treating it as a silent success.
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

	pool := newTestPool(t)
	var lines []string
	err := RoomWatch(t.Context(), srv.cfg(t, pool), func(line []byte) {
		lines = append(lines, string(line))
	})
	if len(lines) != 1 {
		t.Fatalf("lines = %v, want 1 line", lines)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("RoomWatch err = %v, want io.ErrUnexpectedEOF", err)
	}
}

// TestRoomWatchCancelDuringSetupKeepsSharedConnection verifies that cancelling
// a second RoomWatch while its NewSession is blocked does not close or drop the
// shared pooled *ssh.Client: a live DialRelay data stream and a first streaming
// RoomWatch on the same pool stay alive and keep transferring data, the
// late-arriving abandoned session is closed cleanly, and the pooled entry stays
// live.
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
			// Hold the second RoomWatch's channel-open until the test cancels
			// its context and releases it.
			close(secondChanOpened)
			go func(nc ssh.NewChannel) {
				select {
				case <-releaseSecond:
				case <-testDone:
					return
				}
				ch, creqs, err := nc.Accept()
				if err != nil {
					return
				}
				go ssh.DiscardRequests(creqs)
				_, _ = io.Copy(io.Discard, ch)
				_ = ch.Close()
				close(secondSessionClosed)
			}(nc)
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

	// Open a live DialRelay stream on the shared pool.
	client := NewRelayClient(cfg)
	stream, err := client.DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer stream.Close()
	assertStreamEcho(t, stream, "before\n")

	// Open a first streaming RoomWatch on the same pooled connection.
	ctx1, cancel1 := context.WithCancel(t.Context())
	defer cancel1()
	got1 := make(chan string, 4)
	done1 := make(chan error, 1)
	go func() {
		done1 <- RoomWatch(ctx1, cfg, func(line []byte) {
			got1 <- string(line)
		})
	}()
	select {
	case l := <-got1:
		if l != `{"room":"r1","self":"a","nodes":[]}` {
			t.Fatalf("watch1 first line = %q, want initial snapshot", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watch1 first line")
	}

	initialRC := pool.cached(key)
	if initialRC == nil {
		t.Fatal("expected pooled connection to be cached")
	}

	// Start a second RoomWatch whose channel-open is held by the server, then
	// cancel it once the server has received SSH_MSG_CHANNEL_OPEN.
	ctx2, cancel2 := context.WithCancel(t.Context())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() {
		done2 <- RoomWatch(ctx2, cfg, nil)
	}()
	select {
	case <-secondChanOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second RoomWatch channel-open")
	}

	cancel2()

	select {
	case err := <-done2:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("watch2 err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch2 did not return promptly after ctx cancel")
	}

	// Release the held channel-open and confirm openPooledSession closes the
	// late-arriving abandoned session cleanly.
	close(releaseSecond)
	select {
	case <-secondSessionClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("late-arriving abandoned watch2 session was not closed")
	}

	// The cached pool entry must still be the same live connection (never closed
	// or poisoned).
	afterRC := pool.cached(key)
	if afterRC != initialRC {
		t.Fatalf("pool.cached(key) = %p, want original live connection %p", afterRC, initialRC)
	}
	if _, _, err := afterRC.client.SendRequest("keepalive@test", true, nil); err != nil {
		t.Fatalf("shared pooled connection is not live after watch2 cancel: %v", err)
	}

	// The live DialRelay stream must still transfer data.
	assertStreamEcho(t, stream, "after\n")

	// The first RoomWatch must still be alive and receive subsequent lines.
	close(sendSecondLine)
	select {
	case l := <-got1:
		if l != `{"room":"r1","self":"a","nodes":[{"name":"gpu","status":"online"}]}` {
			t.Fatalf("watch1 second line = %q, want updated snapshot", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch1 did not receive second line after watch2 cancel")
	}

	cancel1()
	select {
	case err := <-done1:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("watch1 err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("watch1 did not stop on cancel")
	}
}

// TestRoomWatchSetupTimeoutRetiresAndKeepsActiveStream verifies that when
// RoomWatch's NewSession stalls past watchSetupTimeout with a live ctx on a
// pooled connection that also carries an active DialRelay stream
// (activeRefs > 0), the connection is retired from the pool rather than
// hard-dropped: the live DialRelay stream keeps echoing data on the retired
// connection until its pin releases, while the retry dials a fresh connection;
// and when both attempts stall with activeRefs == 0, RoomWatch returns
// context.DeadlineExceeded without leaving a stalled connection cached.
func TestRoomWatchSetupTimeoutRetiresAndKeepsActiveStream(t *testing.T) {
	t.Parallel()
	testDone := t.Context().Done()
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		echoDirectTCPIP: true,
		onSession: func(n int32, _ ssh.NewChannel) bool {
			// Connections 1, 3, 4 stall NewSession forever; connection 2 accepts normally.
			return n != 2
		},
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

	pool := &RelayPool{watchSetupTimeout: 80 * time.Millisecond}
	t.Cleanup(func() { _ = pool.Close() })
	cfg := srv.cfg(t, pool)
	key := relayPoolKey(cfg)

	// Open a live DialRelay stream on connection 1 (pins activeRefs == 1).
	client := NewRelayClient(cfg)
	stream, err := client.DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer stream.Close()
	assertStreamEcho(t, stream, "before\n")

	initialRC := pool.cached(key)
	if initialRC == nil {
		t.Fatal("expected pooled connection to be cached")
	}
	if srv.connNum.Load() != 1 {
		t.Fatalf("initial connections = %d, want 1", srv.connNum.Load())
	}

	// Start RoomWatch with a live ctx: attempt 1 hits watchSetupTimeout on
	// initialRC, retires it without closing it, and retries on connection 2.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- RoomWatch(ctx, cfg, func(line []byte) {
			got <- string(line)
		})
	}()
	// The fresh-connection retry path (retire + fresh dial + session open +
	// `info --json --watch` exec) can exceed 2s on a loaded shared Windows CI
	// runner; keep this budget deliberately generous and do not re-tighten it.
	start := time.Now()
	select {
	case l := <-got:
		if l != `{"room":"r1","self":"a","nodes":[]}` {
			t.Fatalf("watch line = %q, want snapshot", l)
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out after %s waiting for RoomWatch retry to succeed on fresh connection", time.Since(start).Round(time.Millisecond))
	}

	// The pooled entry must have been replaced with a freshly dialed connection.
	afterRC := pool.cached(key)
	if afterRC == nil || afterRC == initialRC {
		t.Fatalf("pool.cached(key) = %p, want fresh connection != %p", afterRC, initialRC)
	}
	if srv.connNum.Load() != 2 {
		t.Fatalf("connections = %d, want 2 (fresh connection dialed after retire)", srv.connNum.Load())
	}

	// The retired connection must stay open while the DialRelay pin holds.
	initialRC.mu.Lock()
	retired, refs, closed := initialRC.retired, initialRC.activeRefs, initialRC.closed
	initialRC.mu.Unlock()
	if !retired || refs != 1 || closed {
		t.Fatalf("initialRC state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
	}
	if _, _, err := initialRC.client.SendRequest("keepalive@test", true, nil); err != nil {
		t.Fatalf("retired connection with activeRefs>0 was closed prematurely: %v", err)
	}

	// The live DialRelay stream sharing initialRC must still echo data.
	assertStreamEcho(t, stream, "after\n")

	// Closing the last pinned stream must drain and close the retired connection.
	if err := stream.Close(); err != nil {
		t.Fatalf("stream.Close: %v", err)
	}
	initialRC.mu.Lock()
	refs, closed = initialRC.activeRefs, initialRC.closed
	initialRC.mu.Unlock()
	if refs != 0 || !closed {
		t.Fatalf("after stream.Close, initialRC state = (activeRefs=%d, closed=%v), want (0, true)", refs, closed)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoomWatch did not stop on cancel")
	}

	// Retire the good connection and stall both attempts (conns 3 & 4):
	// pool.cached(key) must be nil afterwards (no stalled connection left in
	// the pool).
	pool.Reset()
	if err := RoomWatch(t.Context(), cfg, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("RoomWatch err = %v, want context.DeadlineExceeded", err)
	}
	if rc := pool.cached(key); rc != nil {
		t.Fatalf("pool.cached(key) = %p after setup timeouts, want nil", rc)
	}
}

// TestRoomWatchCancelDuringStart verifies that cancelling ctx while
// sess.Start("info --json --watch") is in flight returns context.Canceled (not
// a raw SSH/EOF error) and keeps the shared pooled connection alive.
func TestRoomWatchCancelDuringStart(t *testing.T) {
	t.Parallel()
	execReceived := make(chan struct{})
	var execOnce sync.Once
	testDone := t.Context().Done()

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(_ int32, _ string, _ ssh.Channel, _ *ssh.Request) {
			execOnce.Do(func() { close(execReceived) })
			// Deliberately hold the exec reply until test ends.
			<-testDone
		},
	})

	pool := newTestPool(t)
	cfg := srv.cfg(t, pool)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RoomWatch(ctx, cfg, nil)
	}()

	select {
	case <-execReceived:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server to receive exec request")
	}

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoomWatch did not return promptly after ctx cancel during Start")
	}

	rc := pool.cached(relayPoolKey(cfg))
	if rc == nil {
		t.Fatal("pooled connection was dropped on caller cancel during Start")
	}
	if _, _, err := rc.client.SendRequest("keepalive@test", true, nil); err != nil {
		t.Fatalf("pooled connection is not live after cancel during Start: %v", err)
	}
}

// TestRelayPoolDialRelaySurvivesIdleReap verifies that an active DialRelay
// direct-tcpip stream pins its pooled relay connection against RelayPool.sweep
// even past idleTimeout, and that once the stream closes, sweep reaps it.
func TestRelayPoolDialRelaySurvivesIdleReap(t *testing.T) {
	t.Parallel()
	clock := linktest.NewFakeClock(time.Unix(1_700_000_000, 0))

	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(c, c)
	})
	pool := &RelayPool{
		idleTimeout: 5 * time.Minute,
		now:         clock.Now,
	}
	t.Cleanup(func() { _ = pool.Close() })

	c := NewRelayClient(RelayClientConfig{
		Relay:      fr.addr,
		User:       "tunn",
		Target:     "gpu.tunn",
		Port:       "22",
		Signer:     testSigner(t),
		HostKey:    ssh.FixedHostKey(fr.pub),
		HostKeyPin: ssh.FingerprintSHA256(fr.pub),
		Pool:       pool,
	})

	stream, err := c.DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}

	// Advance the fake clock well past idleTimeout and run sweep: the active
	// stream must keep the pooled connection alive.
	clock.Advance(10 * time.Minute)
	pool.sweep()
	if pool.cached(c.key) == nil {
		t.Fatal("pooled connection was reaped while DialRelay stream was active")
	}

	// Verify the stream still passes data after sweep.
	assertStreamEcho(t, stream, "ping")

	// Closing twice must be idempotent and release the pin exactly once.
	_ = stream.Close()
	_ = stream.Close()

	// Once the stream is closed and the idle window elapses, sweep reaps it.
	clock.Advance(6 * time.Minute)
	pool.sweep()
	if pool.cached(c.key) != nil {
		t.Fatal("pooled connection was not reaped after DialRelay stream closed")
	}
}

// TestRelayPoolSlowDialDoesNotBlockOtherKeysOrReset verifies that a stalled
// network handshake on key A does not hold RelayPool.mu: a concurrent get on
// key B and Reset() both complete immediately, and a dial that finishes after
// Reset() is closed instead of being inserted into the pool.
func TestRelayPoolSlowDialDoesNotBlockOtherKeysOrReset(t *testing.T) {
	t.Parallel()
	// Stalling listener for key A: accepts TCP and never sends an SSH banner.
	stallLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stallLn.Close() })

	acceptedA := make(chan struct{})
	releaseA := make(chan struct{})
	t.Cleanup(func() { close(releaseA) })
	go func() {
		c, err := stallLn.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		close(acceptedA)
		<-releaseA
	}()

	// Fast fake relay for key B.
	frB := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	signer := testSigner(t)

	cA := NewRelayClient(RelayClientConfig{
		Relay:  stallLn.Addr().String(),
		Target: "a.tunn",
		Signer: signer,
		Pool:   pool,
	})
	cB := NewRelayClient(RelayClientConfig{
		Relay:      frB.addr,
		Target:     "b.tunn",
		Signer:     signer,
		HostKey:    ssh.FixedHostKey(frB.pub),
		HostKeyPin: ssh.FingerprintSHA256(frB.pub),
		Pool:       pool,
	})

	ctxA, cancelA := context.WithCancel(t.Context())
	defer cancelA()
	errA := make(chan error, 1)
	go func() {
		_, err := cA.connect(ctxA)
		errA <- err
	}()

	select {
	case <-acceptedA:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for slow dial on key A to connect")
	}

	// Key B must succeed immediately while key A is stalled in handshake.
	ctxB, cancelB := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancelB()
	if _, err := cB.connect(ctxB); err != nil {
		t.Fatalf("connect on key B blocked or failed while key A was dialing: %v", err)
	}

	// Reset must not block on key A's in-flight dial.
	resetDone := make(chan struct{})
	go func() {
		pool.Reset()
		close(resetDone)
	}()
	select {
	case <-resetDone:
	case <-time.After(1 * time.Second):
		t.Fatal("Reset blocked on in-flight dial for key A")
	}

	// Caller A's context cancellation must also return promptly.
	cancelA()
	select {
	case err := <-errA:
		if err == nil {
			t.Fatal("expected error from cancelled/reset dial on key A")
		}
	case <-time.After(1 * time.Second):
		t.Fatal("cancelled get on key A did not return promptly")
	}

	// Verify that a dial that actually completes SSH handshake AFTER Reset()
	// does NOT insert a stale connection into the pool.
	gateLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { gateLn.Close() })
	gateAccepted := make(chan struct{})
	gateRelease := make(chan struct{})
	go func() {
		in, err := gateLn.Accept()
		if err != nil {
			return
		}
		// Close the listener after accepting the single pre-Reset connection
		// so get()'s post-Reset retry fails immediately instead of stalling in
		// the listen backlog.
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

	cC := NewRelayClient(RelayClientConfig{
		Relay:      gateLn.Addr().String(),
		Target:     "c.tunn",
		Signer:     signer,
		HostKey:    ssh.FixedHostKey(frB.pub),
		HostKeyPin: ssh.FingerprintSHA256(frB.pub),
		Pool:       pool,
	})
	errC := make(chan error, 1)
	go func() {
		_, err := cC.connect(t.Context())
		errC <- err
	}()
	select {
	case <-gateAccepted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for gated dial on key C")
	}

	// Reset while key C is in SSH handshake, then let the proxy forward the
	// handshake to completion.
	pool.Reset()
	close(gateRelease)

	select {
	case err := <-errC:
		if err == nil {
			t.Fatal("expected error when Reset ran during in-flight dial")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("gated dial on key C did not finish")
	}
	if pool.cached(cC.key) != nil {
		t.Fatal("stale connection from pre-Reset dial was inserted into pool")
	}
}

// TestRelayPoolHostKeyPinPreventsCollision verifies that two configs with
// different HostKeyPin values for the same (relay, user, signer) do not collide
// in the pool, so a mismatched second pin is rejected rather than reusing the
// first connection.
func TestRelayPoolHostKeyPinPreventsCollision(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	wrongPub := testSigner(t).PublicKey()
	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	signer := testSigner(t)

	good := NewRelayClient(RelayClientConfig{
		Relay:      fr.addr,
		User:       "tunn",
		Target:     "gpu.tunn",
		Port:       "22",
		Signer:     signer,
		HostKey:    ssh.FixedHostKey(fr.pub),
		HostKeyPin: ssh.FingerprintSHA256(fr.pub),
		Pool:       pool,
	})
	bad := NewRelayClient(RelayClientConfig{
		Relay:      fr.addr,
		User:       "tunn",
		Target:     "gpu.tunn",
		Port:       "22",
		Signer:     signer,
		HostKey:    ssh.FixedHostKey(wrongPub),
		HostKeyPin: ssh.FingerprintSHA256(wrongPub),
		Pool:       pool,
	})

	if good.key == bad.key {
		t.Fatal("distinct HostKeyPin values collided in relayPoolKey")
	}

	if _, err := good.connect(t.Context()); err != nil {
		t.Fatalf("good pin connect: %v", err)
	}
	if _, err := bad.connect(t.Context()); err == nil {
		t.Fatal("mismatched HostKeyPin succeeded (reused pooled connection instead of verifying host key)")
	}
}

// TestRelayPoolUnkeyedHostKeyCallbackNeverCollides verifies that two callers
// supplying custom HostKey callbacks (such as ssh.FixedHostKey closures, which
// share the same Go function code pointer) without setting HostKeyPin never
// collide onto the same pool entry or bypass host-key verification, and that
// closing/completing such calls leaves no leaked connections or pool entries.
func TestRelayPoolUnkeyedHostKeyCallbackNeverCollides(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	wrongPub := testSigner(t).PublicKey()
	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	signer := testSigner(t)

	good := NewRelayClient(RelayClientConfig{
		Relay:   fr.addr,
		User:    "tunn",
		Target:  "gpu.tunn",
		Port:    "22",
		Signer:  signer,
		HostKey: ssh.FixedHostKey(fr.pub),
		Pool:    pool,
	})
	bad := NewRelayClient(RelayClientConfig{
		Relay:   fr.addr,
		User:    "tunn",
		Target:  "gpu.tunn",
		Port:    "22",
		Signer:  signer,
		HostKey: ssh.FixedHostKey(wrongPub),
		Pool:    pool,
	})

	if good.key == bad.key {
		t.Fatal("unkeyed custom HostKey callbacks collided in relayPoolKey")
	}

	rc, err := good.connect(t.Context())
	if err != nil {
		t.Fatalf("good unkeyed connect: %v", err)
	}
	if _, err := bad.connect(t.Context()); err == nil {
		t.Fatal("mismatched unkeyed HostKey callback succeeded (bypassed host-key verification via pool collision)")
	}

	// Closing an unkeyed RelayClient must retire and close its private entry.
	if err := good.Close(); err != nil {
		t.Fatalf("good.Close: %v", err)
	}
	if pool.cached(good.key) != nil {
		t.Fatal("unkeyed RelayClient entry remained cached after Close")
	}
	rc.mu.Lock()
	closed := rc.closed
	rc.mu.Unlock()
	if !closed {
		t.Fatal("unkeyed RelayClient connection was not closed on Close")
	}
}

// TestRoomInfoUnkeyedHostKeyNoCollisionNoLeak verifies that one-shot RoomInfo
// and RoomWatch calls with a custom HostKey callback and empty HostKeyPin do
// not share a pooled connection, enforce host-key verification on every call,
// and close their underlying SSH connection immediately on return without
// leaving entries in the pool.
func TestRoomInfoUnkeyedHostKeyNoCollisionNoLeak(t *testing.T) {
	t.Parallel()
	var activeConns atomic.Int32
	connClosed := make(chan struct{}, 4)

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onConnOpen: func(int32) { activeConns.Add(1) },
		onConnClose: func(int32) {
			activeConns.Add(-1)
			select {
			case connClosed <- struct{}{}:
			default:
			}
		},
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
	hostSigner := srv.hostSigner
	relayAddr := srv.addr

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	signer := testSigner(t)
	wrongPub := testSigner(t).PublicKey()

	// 1. RoomInfo with matching unkeyed FixedHostKey succeeds.
	out, err := RoomInfo(t.Context(), RelayClientConfig{
		Relay:   relayAddr,
		User:    "tunn",
		Signer:  signer,
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	})
	if err != nil {
		t.Fatalf("RoomInfo(good unkeyed): %v", err)
	}
	if string(out) != `{"room":"r"}` {
		t.Fatalf("RoomInfo output = %q, want %q", out, `{"room":"r"}`)
	}

	// 2. RoomInfo with a DIFFERENT unkeyed FixedHostKey must fail host-key check.
	if _, err := RoomInfo(t.Context(), RelayClientConfig{
		Relay:   relayAddr,
		User:    "tunn",
		Signer:  signer,
		HostKey: ssh.FixedHostKey(wrongPub),
		Pool:    pool,
	}); err == nil {
		t.Fatal("RoomInfo(wrong unkeyed) succeeded (bypassed host-key verification)")
	}

	// 3. RoomWatch with matching unkeyed FixedHostKey delivers a line and closes cleanly on cancel.
	wctx, wcancel := context.WithCancel(t.Context())
	gotLine := false
	err = RoomWatch(wctx, RelayClientConfig{
		Relay:   relayAddr,
		User:    "tunn",
		Signer:  signer,
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}, func(line []byte) {
		gotLine = true
		wcancel()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("RoomWatch(unkeyed) err = %v, want context.Canceled", err)
	}
	if !gotLine {
		t.Fatal("RoomWatch(unkeyed) did not deliver snapshot line")
	}

	// Pool must hold zero cached entries and zero idle reaper goroutines.
	pool.mu.Lock()
	nEntries := len(pool.entries)
	reaperStarted := pool.stopReaper != nil
	pool.mu.Unlock()
	if nEntries != 0 {
		t.Fatalf("pool.entries = %d after unkeyed calls, want 0", nEntries)
	}
	if reaperStarted {
		t.Fatal("pool started idle reaper for unpooled unkeyed calls")
	}

	// All 3 server-side connections must close promptly (no leaked SSH clients).
	deadline := time.After(2 * time.Second)
	for activeConns.Load() > 0 {
		select {
		case <-connClosed:
		case <-deadline:
			t.Fatalf("active server connections = %d after unkeyed calls completed, want 0", activeConns.Load())
		}
	}
}

// TestRelayPoolCloseStopsReaperAndClosesConns verifies that Close stops the
// idle reaper goroutine, closes all pooled connections, is idempotent, and
// rejects subsequent get calls.
func TestRelayPoolCloseStopsReaperAndClosesConns(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	pool := &RelayPool{}
	c := NewRelayClient(RelayClientConfig{
		Relay:      fr.addr,
		User:       "tunn",
		Target:     "gpu.tunn",
		Port:       "22",
		Signer:     testSigner(t),
		HostKey:    ssh.FixedHostKey(fr.pub),
		HostKeyPin: ssh.FingerprintSHA256(fr.pub),
		Pool:       pool,
	})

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
	// Reaper goroutine must have exited.
	select {
	case <-reaperDone:
	default:
		t.Fatal("reaper goroutine did not exit before Close returned")
	}
	if pool.cached(c.key) != nil {
		t.Fatal("Close left connection cached")
	}
	if _, _, err := rc.client.SendRequest("keepalive@test", true, nil); err == nil {
		t.Fatal("pooled ssh.Client is still open after Close")
	}

	// Close is idempotent.
	if err := pool.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	// Subsequent get fails cleanly.
	if _, err := c.connect(t.Context()); !errors.Is(err, errRelayPoolClosed) {
		t.Fatalf("connect after Close = %v, want errRelayPoolClosed", err)
	}
}

// TestRoomInfoWithHostKey verifies that RoomInfoWithHostKey captures the
// server's host key on both TOFU (nil HostKey) and pinned (FixedHostKey)
// connections, and rejects a mismatched host key.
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

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	caller := testSigner(t)

	// 1. TOFU (HostKey == nil): succeeds and reports the observed server host key.
	out, gotHostKey, err := RoomInfoWithHostKey(t.Context(), RelayClientConfig{
		Relay:  srv.addr,
		User:   "tunn",
		Signer: caller,
		Pool:   pool,
	})
	if err != nil {
		t.Fatalf("TOFU RoomInfoWithHostKey: %v", err)
	}
	if strings.TrimSpace(string(out)) != `{"room":"ab12","self":"me","nodes":[]}` {
		t.Fatalf("TOFU output = %q", out)
	}
	if gotHostKey != wantHostKey {
		t.Fatalf("TOFU hostKey = %q, want %q", gotHostKey, wantHostKey)
	}

	// 2. Pinned (matching key): succeeds and reports the verified server host key.
	out, gotHostKey, err = RoomInfoWithHostKey(t.Context(), RelayClientConfig{
		Relay:      srv.addr,
		User:       "tunn",
		Signer:     caller,
		HostKey:    ssh.FixedHostKey(srv.pub),
		HostKeyPin: ssh.FingerprintSHA256(srv.pub),
		Pool:       pool,
	})
	if err != nil {
		t.Fatalf("pinned RoomInfoWithHostKey: %v", err)
	}
	if strings.TrimSpace(string(out)) != `{"room":"ab12","self":"me","nodes":[]}` {
		t.Fatalf("pinned output = %q", out)
	}
	if gotHostKey != wantHostKey {
		t.Fatalf("pinned hostKey = %q, want %q", gotHostKey, wantHostKey)
	}

	// 3. Pinned (mismatched key): fails host-key verification.
	_, _, err = RoomInfoWithHostKey(t.Context(), RelayClientConfig{
		Relay:      srv.addr,
		User:       "tunn",
		Signer:     caller,
		HostKey:    ssh.FixedHostKey(wrongSigner.PublicKey()),
		HostKeyPin: ssh.FingerprintSHA256(wrongSigner.PublicKey()),
		Pool:       pool,
	})
	if err == nil {
		t.Fatal("mismatched host key succeeded, want verification error")
	}
}

// TestRelayPoolResetRetiresActiveStream (R4) proves that RelayPool.Reset()
// retires a pooled connection that still has active long-lived streams
// (activeRefs > 0, e.g. a live DialRelay Eternal Terminal stream) instead of
// force-closing it: the existing stream keeps exchanging data cleanly, new
// callers dial a fresh relay connection, and the retired connection closes as
// soon as its last active stream releases it. Also verifies Reset closes idle
// connections immediately and the next op dials fresh.
func TestRelayPoolResetRetiresActiveStream(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(c, c)
	})
	proxy := startKillableProxy(t, fr.addr)
	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	signer := testSigner(t)

	c := NewRelayClient(RelayClientConfig{
		Relay: proxy.addr, Target: "gpu.tunn", Port: "22",
		Signer: signer, HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// Open a live DialRelay stream on connection #1 (pins activeRefs == 1).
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

	// Reset must evict rc1 from the pool WITHOUT closing the live stream.
	pool.Reset()
	if pool.cached(c.key) != nil {
		t.Fatal("Reset left retired connection cached in pool")
	}

	// The live DialRelay stream must continue exchanging bytes uninterrupted.
	assertStreamEcho(t, rw, "after-reset\n")

	// A new operation on the pool must dial a fresh connection (#2).
	p, err := c.StartPunch(ctx)
	if err != nil {
		t.Fatalf("StartPunch after Reset: %v", err)
	}
	if _, err := p.Exchange(link.PunchReq{Token: "fresh"}); err != nil {
		t.Fatalf("Exchange after Reset: %v", err)
	}
	if got := proxy.connTotal(); got != 2 {
		t.Fatalf("relay connections after Reset + StartPunch = %d, want 2", got)
	}

	// Closing the live stream drops activeRefs to 0, closing retired rc1.
	if err := rw.Close(); err != nil {
		t.Fatalf("rw.Close: %v", err)
	}
	if _, _, err := rc1.client.SendRequest("keepalive@test", true, nil); err == nil {
		t.Fatal("retired relayConn was not closed after its last active stream released")
	}

	// Reset must immediately close an IDLE pooled connection (activeRefs == 0),
	// and the next operation must dial fresh (#3).
	rc2 := pool.cached(c.key)
	if rc2 == nil {
		t.Fatal("expected fresh pooled connection rc2 after StartPunch")
	}
	pool.Reset()
	if pool.cached(c.key) != nil {
		t.Fatal("Reset left idle connection rc2 cached")
	}
	if _, _, err := rc2.client.SendRequest("keepalive@test", true, nil); err == nil {
		t.Fatal("idle relayConn was not closed immediately by Reset")
	}
	p3, err := c.StartPunch(ctx)
	if err != nil {
		t.Fatalf("StartPunch after idle Reset: %v", err)
	}
	if _, err := p3.Exchange(link.PunchReq{Token: "after-idle-reset"}); err != nil {
		t.Fatalf("Exchange after idle Reset: %v", err)
	}
	if got := proxy.connTotal(); got != 3 {
		t.Fatalf("relay connections after idle Reset = %d, want 3", got)
	}
}

// TestEnsureMuxTimeoutAndDoesNotBlockReset verifies that relayConn.ensureMux
// never holds rc.mu across NewSession / Start("signal") (so RelayPool.Reset
// completes immediately while ensureMux is stalled on a half-open socket) and
// that a setup timeout drops the stalled connection so withRelay retries on a
// fresh connection.
func TestEnsureMuxTimeoutAndDoesNotBlockReset(t *testing.T) {
	t.Parallel()
	conn1ChanOpened := make(chan struct{})
	var conn1Once sync.Once

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onSession: func(n int32, _ ssh.NewChannel) bool {
			if n == 1 || n == 2 {
				// Stall NewSession forever (simulate half-open TCP).
				if n == 1 {
					conn1Once.Do(func() { close(conn1ChanOpened) })
				}
				return true
			}
			return false
		},
		onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
			_ = r.Reply(true, nil)
			fr := &fakeRelay{punch: link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA ok"}}
			fr.serveSignal(ch)
		},
	})

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	client := NewRelayClient(srv.cfg(t, pool))

	// Part 1: ensureMux stalled on connection #1 must NOT block RelayPool.Reset.
	rc1, err := client.connect(t.Context())
	if err != nil {
		t.Fatalf("connect #1: %v", err)
	}
	// Use a long muxSetupTimeout temporarily so Reset races with the in-flight NewSession.
	pool.setMuxSetupTimeout(5 * time.Second)
	muxErrCh := make(chan error, 1)
	go func() {
		_, err := rc1.ensureMux(t.Context())
		muxErrCh <- err
	}()
	select {
	case <-conn1ChanOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server to receive channel-open on conn #1")
	}

	resetDone := make(chan struct{})
	go func() {
		pool.Reset()
		close(resetDone)
	}()
	select {
	case <-resetDone:
	case <-time.After(1 * time.Second):
		t.Fatal("RelayPool.Reset blocked while ensureMux was stalled in NewSession")
	}
	select {
	case err := <-muxErrCh:
		if err == nil {
			t.Fatal("ensureMux succeeded after Reset closed conn #1")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ensureMux did not unblock after Reset")
	}

	// Part 2: ensureMux timeout on connection #2 drops the stalled conn and
	// withRelay retries on connection #3 and succeeds.
	pool.setMuxSetupTimeout(100 * time.Millisecond)
	p, err := client.StartPunch(t.Context())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer p.Close()
	resp, err := p.Exchange(link.PunchReq{Token: "tok"})
	if err != nil {
		t.Fatalf("Exchange after stalled ensureMux on conn #2: %v", err)
	}
	if !resp.OK || resp.HostKey != "ssh-ed25519 AAAA ok" {
		t.Fatalf("Exchange resp = %+v, want OK", resp)
	}
	if got := srv.connNum.Load(); got != 3 {
		t.Fatalf("connections = %d, want 3 (conn #1 reset, conn #2 timed out, conn #3 succeeded)", got)
	}
}

// TestRelaySignalMuxTimeoutDropsDeadConnAndRetries verifies that when a pooled
// relaySignalMux times out on a half-open TCP socket (context.DeadlineExceeded),
// withRelay drops the dead connection from the pool and retries once on a fresh
// connection instead of leaving the half-open connection poisoned.
func TestRelaySignalMuxTimeoutDropsDeadConnAndRetries(t *testing.T) {
	t.Parallel()
	var stallConn1 atomic.Bool
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(n int32, _ string, ch ssh.Channel, r *ssh.Request) {
			_ = r.Reply(true, nil)
			if n == 1 {
				// Answer requests until stallConn1 is flipped on, then
				// silently drop replies (half-open TCP socket).
				br := bufio.NewReader(ch)
				for {
					var req proto.SignalReq
					if err := proto.ReadSignalReq(br, &req); err != nil {
						return
					}
					if stallConn1.Load() {
						_, _ = io.Copy(io.Discard, br)
						return
					}
					resp := proto.SignalResp{ID: req.ID, OK: true, Payload: []byte(`{"ok":true,"host_key":"ssh-ed25519 AAAA warm"}`)}
					if err := proto.WriteSignalResp(ch, resp); err != nil {
						return
					}
				}
			}
			fr := &fakeRelay{punch: link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA fresh"}}
			fr.serveSignal(ch)
		},
	})

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	cfg := srv.cfg(t, pool)
	cfg.punchTimeout = 750 * time.Millisecond
	c := NewRelayClient(cfg)

	// Warm connection #1 and open its relaySignalMux.
	p1, err := c.StartPunch(t.Context())
	if err != nil {
		t.Fatalf("StartPunch #1: %v", err)
	}
	resp1, err := p1.Exchange(link.PunchReq{Token: "t1"})
	_ = p1.Close()
	if err != nil || !resp1.OK {
		t.Fatalf("Exchange #1 = %+v, %v", resp1, err)
	}
	rc1 := pool.cached(c.key)
	if rc1 == nil {
		t.Fatal("expected pooled connection rc1 after Exchange #1")
	}

	// Simulate connection #1 going half-open: the next punch must time out,
	// drop rc1, dial connection #2, and succeed.
	stallConn1.Store(true)
	p2, err := c.StartPunch(t.Context())
	if err != nil {
		t.Fatalf("StartPunch #2: %v", err)
	}
	resp2, err := p2.Exchange(link.PunchReq{Token: "t2"})
	_ = p2.Close()
	if err != nil {
		t.Fatalf("Exchange #2 after half-open mux timeout: %v", err)
	}
	if !resp2.OK || resp2.HostKey != "ssh-ed25519 AAAA fresh" {
		t.Fatalf("Exchange #2 resp = %+v, want fresh OK", resp2)
	}
	if got := srv.connNum.Load(); got != 2 {
		t.Fatalf("connections = %d, want 2 (stalled conn #1 dropped and retried on #2)", got)
	}
	if rc2 := pool.cached(c.key); rc2 == nil || rc2 == rc1 {
		t.Fatalf("pool.cached = %p, want fresh connection distinct from rc1 (%p)", rc2, rc1)
	}
}

// TestSignalTimeoutPreservesLiveDialRelayStream verifies two invariants for a
// pooled relayConn carrying an active DialRelay stream (activeRefs > 0):
//  1. A short caller context.WithTimeout expiring during ensureMux or a signal
//     RPC (e.g. probeUpgrade's 1.5s upgradeWindow) returns errSessionAbandoned
//     and leaves both the pooled rc and its live DialRelay stream intact.
//  2. An op timeout (e.g. punchTimeout) expiring while the caller context is
//     still live retires rc from the pool without killing the active DialRelay
//     stream, dials a fresh connection for the retry, and closes rc only once
//     the active stream itself closes.
func TestSignalTimeoutPreservesLiveDialRelayStream(t *testing.T) {
	t.Parallel()

	t.Run("caller-deadline-during-ensureMux-keeps-stream", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			echoDirectTCPIP: true,
			onSession:       func(int32, ssh.NewChannel) bool { return true }, // hold NewSession
		})

		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(srv.cfg(t, pool))

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()
		rc1 := pool.cached(c.key)
		assertStreamEcho(t, rw, "before-mux-deadline\n")

		// Short caller deadline (simulating probeUpgrade's upgradeWindow).
		probeCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		_, err = c.Resolve(probeCtx)
		if !errors.Is(err, errSessionAbandoned) {
			t.Fatalf("Resolve err = %v, want errSessionAbandoned", err)
		}
		if pool.cached(c.key) != rc1 {
			t.Fatal("caller deadline during ensureMux evicted/dropped pooled rc")
		}
		assertStreamEcho(t, rw, "after-mux-deadline\n")
	})

	t.Run("caller-deadline-during-rpc-keeps-stream", func(t *testing.T) {
		t.Parallel()
		fr := startFakeRelay(t, link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA ok"}, func(c net.Conn) {
			defer c.Close()
			_, _ = io.Copy(c, c)
		})
		proxy := startKillableProxy(t, fr.addr)
		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(RelayClientConfig{
			Relay:      proxy.addr,
			User:       "tunn",
			Target:     "gpu.tunn",
			Port:       "22",
			Signer:     testSigner(t),
			HostKey:    ssh.FixedHostKey(fr.pub),
			HostKeyPin: ssh.FingerprintSHA256(fr.pub),
			Pool:       pool,
		})

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()
		rc1 := pool.cached(c.key)
		assertStreamEcho(t, rw, "before-rpc-deadline\n")

		// Relay op is unanswered on fr (answerRelay == false), so probeCtx's
		// short deadline expires during m.do.
		probeCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		_, err = c.Relay(probeCtx, link.RelayReq{Version: 1})
		if !errors.Is(err, errSessionAbandoned) {
			t.Fatalf("Relay err = %v, want errSessionAbandoned", err)
		}
		if pool.cached(c.key) != rc1 {
			t.Fatal("caller deadline during signal RPC evicted/dropped pooled rc")
		}
		assertStreamEcho(t, rw, "after-rpc-deadline\n")

		// The shared mux and connection must still be healthy on the same TCP conn.
		p, err := c.StartPunch(t.Context())
		if err != nil {
			t.Fatalf("StartPunch: %v", err)
		}
		defer p.Close()
		if _, err := p.Exchange(link.PunchReq{Token: "still-healthy"}); err != nil {
			t.Fatalf("Exchange after caller deadline: %v", err)
		}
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

		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		cfg := srv.cfg(t, pool)
		cfg.punchTimeout = 100 * time.Millisecond
		c := NewRelayClient(cfg)

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		rc1 := pool.cached(c.key)
		assertStreamEcho(t, rw, "before-op-timeout\n")

		// Punch on conn #1 hits punchTimeout while caller ctx is live: rc1 is
		// retired (NOT closed, because activeRefs == 1), and withRelay retries
		// on fresh conn #2 and succeeds.
		p, err := c.StartPunch(t.Context())
		if err != nil {
			t.Fatalf("StartPunch: %v", err)
		}
		defer p.Close()
		resp, err := p.Exchange(link.PunchReq{Token: "retry-fresh"})
		if err != nil {
			t.Fatalf("Exchange after op timeout on active rc: %v", err)
		}
		if !resp.OK || resp.HostKey != "ssh-ed25519 AAAA fresh" {
			t.Fatalf("Exchange resp = %+v, want fresh OK", resp)
		}
		if got := srv.connNum.Load(); got != 2 {
			t.Fatalf("connections = %d, want 2", got)
		}
		if rc2 := pool.cached(c.key); rc2 == nil || rc2 == rc1 {
			t.Fatalf("pool.cached = %p, want fresh connection distinct from rc1 (%p)", rc2, rc1)
		}

		// The live DialRelay stream on retired rc1 must still be alive!
		assertStreamEcho(t, rw, "after-op-timeout\n")

		// Closing the last active stream on retired rc1 closes rc1 cleanly.
		if err := rw.Close(); err != nil {
			t.Fatalf("rw.Close: %v", err)
		}
		if _, _, err := rc1.client.SendRequest("keepalive@test", true, nil); err == nil {
			t.Fatal("retired rc1 was not closed after its last active stream closed")
		}
	})

	t.Run("concurrent-op-timeouts-preserve-active-stream", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHRelay(t, hangConn1Opts)

		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		cfg := srv.cfg(t, pool)
		cfg.punchTimeout = 120 * time.Millisecond
		c := NewRelayClient(cfg)

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()
		assertStreamEcho(t, rw, "before-concurrent-timeout\n")

		// Launch two concurrent signaling ops on rc1 while it carries a live
		// DialRelay stream. When one hits punchTimeout, m.stall() must deliver
		// errRelayConnStalled (not readLoop EOF) to the sibling waiter so both
		// retire rc1 without dropping it and killing the live stream.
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

		// The live DialRelay stream on retired rc1 must still be alive.
		assertStreamEcho(t, rw, "after-concurrent-timeout\n")
	})
}

// TestRelayExecCancelDuringNewSessionKeepsPoolAlive verifies that cancelling ctx
// while NewSession is blocked inside RelayExec returns context.Canceled
// promptly, closes any late-arriving session, and keeps the shared pooled
// connection (and any concurrent DialRelay stream on it) alive.
func TestRelayExecCancelDuringNewSessionKeepsPoolAlive(t *testing.T) {
	t.Parallel()
	chanOpened := make(chan struct{})
	releaseSess := make(chan struct{})
	lateClosed := make(chan struct{})
	testDone := t.Context().Done()

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		echoDirectTCPIP: true,
		onSession: func(_ int32, nc ssh.NewChannel) bool {
			close(chanOpened)
			go func(nc ssh.NewChannel) {
				select {
				case <-releaseSess:
				case <-testDone:
					return
				}
				ch, creqs, err := nc.Accept()
				if err != nil {
					return
				}
				go ssh.DiscardRequests(creqs)
				_, _ = io.Copy(io.Discard, ch)
				_ = ch.Close()
				close(lateClosed)
			}(nc)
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

	select {
	case <-chanOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for channel-open")
	}
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RelayExec err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RelayExec did not return promptly after ctx cancel during NewSession")
	}

	close(releaseSess)
	select {
	case <-lateClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("late-arriving abandoned session was not closed")
	}

	if gotRC := pool.cached(key); gotRC != initialRC {
		t.Fatalf("pool.cached(key) = %p, want %p", gotRC, initialRC)
	}
	if _, _, err := initialRC.client.SendRequest("keepalive@test", true, nil); err != nil {
		t.Fatalf("shared pooled connection died after cancel: %v", err)
	}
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

			pool := newTestPool(t)
			gotPartial := make(chan struct{}, 1)
			pool.onExecStdout = func(int) {
				select {
				case gotPartial <- struct{}{}:
				default:
				}
			}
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

			select {
			case <-execSeen:
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for exec request")
			}
			if phase == "output" {
				// Wait until RelayExec has entered io.ReadAll(stdout) and read
				// the partial output after Start returns.
				select {
				case <-gotPartial:
				case <-time.After(2 * time.Second):
					t.Fatal("timed out waiting for RelayExec to read partial stdout")
				}
			}
			cancel()

			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("RelayExec err = %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("RelayExec did not return promptly after ctx cancel")
			}

			if n := execCount.Load(); n != 1 {
				t.Fatalf("execCount = %d, want 1 (must not retry after ctx cancel)", n)
			}
			if gotRC := pool.cached(key); gotRC != initialRC {
				t.Fatalf("pool.cached(key) = %p, want %p", gotRC, initialRC)
			}
			if _, _, err := initialRC.client.SendRequest("keepalive@test", true, nil); err != nil {
				t.Fatalf("shared pooled connection died after cancel: %v", err)
			}
			assertStreamEcho(t, rw, "after-exec-cancel\n")
		})
	}
}

// TestRelayExecSetupTimeoutDropsStalledConnAndRetries verifies that when
// NewSession or sess.Start stalls past watchSetupTimeout with a live ctx,
// relayExecWithHostKey drops the stalled connection, retries once on a fresh
// connection and succeeds (and leaves pool.cached(key) == nil if both stall).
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

			pool := &RelayPool{watchSetupTimeout: 80 * time.Millisecond}
			t.Cleanup(func() { _ = pool.Close() })
			cfg := srv.cfg(t, pool)
			key := relayPoolKey(cfg)

			// Conn 1 stalls -> dropped -> retry dials conn 2 and succeeds.
			out, _, err := RoomInfoWithHostKey(t.Context(), cfg)
			if err != nil {
				t.Fatalf("RoomInfoWithHostKey err = %v, want success after retry", err)
			}
			if strings.TrimSpace(string(out)) != `{"ok":true}` {
				t.Fatalf("RoomInfoWithHostKey out = %q", out)
			}
			if srv.connNum.Load() != 2 {
				t.Fatalf("connNum = %d, want 2", srv.connNum.Load())
			}

			// Drop good conn 2; conns 3 and 4 both stall -> error and no poisoned entry left.
			pool.Reset()
			_, _, err = RoomInfoWithHostKey(t.Context(), cfg)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("RoomInfoWithHostKey err = %v, want context.DeadlineExceeded", err)
			}
			if rc := pool.cached(key); rc != nil {
				t.Fatalf("pool.cached(key) = %p after double stall, want nil", rc)
			}
		})
	}
}

// TestRelayExecSurvivesIdleReap verifies that an in-flight RelayExec /
// RoomInfoWithHostKey pins its pooled relay connection so an idleTimeout
// shorter than the exec duration cannot reap or close rc mid-execution.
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
	pool := &RelayPool{
		idleTimeout:   20 * time.Millisecond,
		sweepInterval: 5 * time.Millisecond,
		now:           clock.Now,
		onReaperSweep: func() {
			reaperSweeps.Add(1)
			select {
			case reaperSwept <- struct{}{}:
			default:
			}
		},
	}
	t.Cleanup(func() { _ = pool.Close() })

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

	select {
	case <-execInFlight:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for exec to start")
	}

	// Advance past idleTimeout and run both explicit and periodic reaper sweeps
	// while RoomInfoWithHostKey is executing. Waiting for two reaper sweep
	// completions guarantees at least one full sweep started after Advance.
	clock.Advance(1 * time.Minute)
	pool.sweep()
	targetSweeps := reaperSweeps.Load() + 2
	for reaperSweeps.Load() < targetSweeps {
		select {
		case <-reaperSwept:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for reaper sweep")
		}
	}

	if rc := pool.cached(key); rc == nil {
		t.Fatal("pooled connection was reaped while RoomInfoWithHostKey was in flight")
	}

	close(releaseExec)
	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("RoomInfoWithHostKey err = %v", res.err)
		}
		if strings.TrimSpace(string(res.out)) != `{"room":"pinned"}` {
			t.Fatalf("RoomInfoWithHostKey out = %q", res.out)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for RoomInfoWithHostKey result")
	}

	// Once exec finishes and releases its pin, advancing past idleTimeout reaps it.
	clock.Advance(1 * time.Minute)
	pool.sweep()
	if rc := pool.cached(key); rc != nil {
		t.Fatal("pooled connection was not reaped after RoomInfoWithHostKey completed")
	}
}

// TestRelayExecCancelOnHalfOpenSocketUnblocksResetAndReturns proves that
// cancelling ctx while RelayExec is reading/waiting over a half-open socket
// returns context.Canceled immediately without blocking on SSH_MSG_CHANNEL_CLOSE
// or ch.pending, keeps the pooled entry on cancel, and releases activeRefs so
// RelayPool.Reset() can close the underlying connection promptly.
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
	pool := newTestPool(t)
	gotPartial := make(chan struct{}, 1)
	pool.onExecStdout = func(int) {
		select {
		case gotPartial <- struct{}{}:
		default:
		}
	}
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

	select {
	case <-execStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for exec to start")
	}
	// Wait until the exec reply + partial stdout have crossed the proxy into
	// io.ReadAll(stdout).
	select {
	case <-gotPartial:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for partial stdout across proxy")
	}

	initialRC := pool.cached(key)
	if initialRC == nil {
		t.Fatal("expected pooled connection before cancel")
	}

	// Blackhole all traffic (no TCP FIN/RST) so SSH_MSG_CHANNEL_CLOSE cannot
	// complete or receive a peer reply, then cancel ctx.
	proxy.blackhole()
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RelayExec err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RelayExec hung on ctx cancel over half-open socket")
	}

	if gotRC := pool.cached(key); gotRC != initialRC {
		t.Fatalf("pool.cached(key) = %p after caller cancel, want %p", gotRC, initialRC)
	}

	// Because rc.release() ran promptly, Reset() must retire and immediately
	// close initialRC instead of keeping it open with activeRefs > 0.
	pool.Reset()
	if got := pool.cached(key); got != nil {
		t.Fatalf("pool.cached(key) = %p after Reset, want nil", got)
	}
	initialRC.mu.Lock()
	closed := initialRC.closed
	initialRC.mu.Unlock()
	if !closed {
		t.Fatal("initialRC was not closed by Reset() (activeRefs leaked > 0)")
	}
	sendDone := make(chan error, 1)
	go func() {
		_, _, err := initialRC.client.SendRequest("keepalive@test", true, nil)
		sendDone <- err
	}()
	select {
	case err := <-sendDone:
		if err == nil {
			t.Fatal("SendRequest on Reset-closed client succeeded, want error")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("initialRC.client remained open after Reset()")
	}
}

// TestRelayPoolGetRetriesOnResetDuringDial verifies that when RelayPool.Reset
// interrupts an in-flight dial, get() transparently retries on the new
// generation and returns a healthy pooled connection.
func TestRelayPoolGetRetriesOnResetDuringDial(t *testing.T) {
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
	cfg := RelayClientConfig{
		Relay:      ln.Addr().String(),
		User:       "tunn",
		Target:     "gpu.tunn",
		Port:       "22",
		Signer:     testSigner(t),
		HostKey:    ssh.FixedHostKey(fr.pub),
		HostKeyPin: ssh.FingerprintSHA256(fr.pub),
		Pool:       pool,
	}
	key := relayPoolKey(cfg)

	type result struct {
		rc  *relayConn
		err error
	}
	resCh := make(chan result, 1)
	go func() {
		rc, err := pool.get(t.Context(), cfg, key)
		resCh <- result{rc: rc, err: err}
	}()

	select {
	case <-firstAccepted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first dial attempt")
	}

	pool.Reset()

	select {
	case res := <-resCh:
		if res.err != nil {
			t.Fatalf("pool.get after Reset failed: %v", res.err)
		}
		if res.rc == nil {
			t.Fatal("pool.get returned nil relayConn")
		}
		if got := pool.cached(key); got != res.rc {
			t.Fatalf("pool.cached(key) = %p, want %p", got, res.rc)
		}
		if _, _, err := res.rc.client.SendRequest("keepalive@test", true, nil); err != nil {
			t.Fatalf("retried relayConn is not healthy: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pool.get to retry after Reset")
	}
	if got := accepts.Load(); got != 2 {
		t.Fatalf("accepts = %d, want 2 (initial dial + 1 retry)", got)
	}
}

// TestRelayPoolGetNoRetryOnCancelOrClose verifies that get() returns ctx.Err()
// when the caller cancels ctx during dial, and returns errRelayPoolClosed when
// Close() interrupts an in-flight dial, without retrying.
func TestRelayPoolGetNoRetryOnCancelOrClose(t *testing.T) {
	t.Parallel()

	startStallListener := func(t *testing.T) (addr string, firstAccepted <-chan struct{}, accepts *atomic.Int32) {
		t.Helper()
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		accepted := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		var count atomic.Int32
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				if count.Add(1) == 1 {
					close(accepted)
				}
				go func(c net.Conn) {
					defer c.Close()
					<-release
				}(c)
			}
		}()
		return ln.Addr().String(), accepted, &count
	}

	t.Run("caller_cancel", func(t *testing.T) {
		t.Parallel()
		addr, accepted, accepts := startStallListener(t)
		pool := newTestPool(t)
		cfg := RelayClientConfig{
			Relay:  addr,
			User:   "tunn",
			Target: "gpu.tunn",
			Signer: testSigner(t),
			Pool:   pool,
		}
		key := relayPoolKey(cfg)

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		errCh := make(chan error, 1)
		go func() {
			_, err := pool.get(ctx, cfg, key)
			errCh <- err
		}()

		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dial")
		}
		cancel()

		select {
		case err := <-errCh:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("get err = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("get did not return promptly on caller cancel")
		}
		if got := accepts.Load(); got != 1 {
			t.Fatalf("accepts = %d, want 1 (no retry on caller cancel)", got)
		}
	})

	t.Run("pool_close", func(t *testing.T) {
		t.Parallel()
		addr, accepted, accepts := startStallListener(t)
		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		cfg := RelayClientConfig{
			Relay:  addr,
			User:   "tunn",
			Target: "gpu.tunn",
			Signer: testSigner(t),
			Pool:   pool,
		}
		key := relayPoolKey(cfg)

		errCh := make(chan error, 1)
		go func() {
			_, err := pool.get(t.Context(), cfg, key)
			errCh <- err
		}()

		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for dial")
		}
		if err := pool.Close(); err != nil {
			t.Fatalf("pool.Close: %v", err)
		}

		select {
		case err := <-errCh:
			if !errors.Is(err, errRelayPoolClosed) {
				t.Fatalf("get err = %v, want errRelayPoolClosed", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("get did not return promptly on pool.Close")
		}
		if got := accepts.Load(); got != 1 {
			t.Fatalf("accepts = %d, want 1 (no retry on pool close)", got)
		}
	})
}

// TestRelayPoolRetireStaleInflight verifies B15:
//  1. retireStale cancels and evicts an in-flight dialCall started before
//     `before`, so waiting callers retry cleanly and post-roam callers start a
//     fresh dial instead of coalescing onto the stale in-flight dial.
//  2. retireStale does NOT cancel an in-flight dialCall started at/after
//     `before`, and does NOT affect other keys.
//  3. A dialCall started before `before` that finishes after `before` records
//     startedAt as createdAt and is still retired by a subsequent retireStale.
func TestRelayPoolRetireStaleInflight(t *testing.T) {
	t.Run("cancels_stale_inflight_and_retries", func(t *testing.T) {
		t.Parallel()
		firstAccepted := make(chan struct{})
		releaseFirst := make(chan struct{})
		t.Cleanup(func() { close(releaseFirst) })

		srv := startTestSSHRelay(t, testSSHRelayOpts{
			preHandshake: func(n int32, _ net.Conn) {
				if n == 1 {
					close(firstAccepted)
					<-releaseFirst
				}
			},
		})
		addr, accepts := srv.addr, &srv.connNum

		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var clockNs atomic.Int64
		clockNs.Store(base.UnixNano())
		pool := &RelayPool{now: func() time.Time { return time.Unix(0, clockNs.Load()) }}
		t.Cleanup(func() { _ = pool.Close() })

		cfg := RelayClientConfig{
			Relay:  addr,
			User:   "tunn",
			Target: "gpu.tunn",
			Signer: testSigner(t),
			Pool:   pool,
		}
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

		select {
		case <-firstAccepted:
		case <-time.After(2 * time.Second):
			t.Fatal("first dial was not accepted")
		}

		// Roam happens after the first dial started.
		roamAt := base.Add(10 * time.Millisecond)
		clockNs.Store(roamAt.UnixNano())
		pool.retireStale(key, roamAt)

		// A post-roam caller must dial fresh (or coalesce onto the fresh retry)
		// and succeed without waiting on the stalled first dial.
		postRC, err := pool.get(ctx, cfg, key)
		if err != nil {
			t.Fatalf("post-roam get: %v", err)
		}
		select {
		case r := <-waiterCh:
			if r.err != nil {
				t.Fatalf("waiting caller get after retireStale: %v", r.err)
			}
			if r.rc != postRC {
				t.Fatalf("waiting caller got %p, post-roam caller got %p; want shared fresh conn", r.rc, postRC)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waiting caller did not retry and complete after retireStale")
		}
		if got := accepts.Load(); got < 2 {
			t.Fatalf("accepts = %d, want >= 2 (fresh dial after stale inflight canceled)", got)
		}
	})

	t.Run("preserves_fresh_inflight_and_other_keys", func(t *testing.T) {
		t.Parallel()
		k1Accepted := make(chan struct{})
		k2Accepted := make(chan struct{})
		release := make(chan struct{})
		var releaseOnce sync.Once
		doRelease := func() { releaseOnce.Do(func() { close(release) }) }
		defer doRelease()

		srv1 := startTestSSHRelay(t, testSSHRelayOpts{
			preHandshake: func(n int32, _ net.Conn) {
				if n == 1 {
					close(k1Accepted)
					<-release
				}
			},
		})
		srv2 := startTestSSHRelay(t, testSSHRelayOpts{
			preHandshake: func(n int32, _ net.Conn) {
				if n == 1 {
					close(k2Accepted)
					<-release
				}
			},
		})
		addr1, accepts1 := srv1.addr, &srv1.connNum
		addr2, accepts2 := srv2.addr, &srv2.connNum

		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var clockNs atomic.Int64
		clockNs.Store(base.UnixNano())
		pool := &RelayPool{now: func() time.Time { return time.Unix(0, clockNs.Load()) }}
		t.Cleanup(func() { _ = pool.Close() })

		signer := testSigner(t)
		cfg1 := RelayClientConfig{Relay: addr1, User: "tunn", Target: "a.tunn", Signer: signer, Pool: pool}
		cfg2 := RelayClientConfig{Relay: addr2, User: "tunn", Target: "b.tunn", Signer: signer, Pool: pool}
		key1, key2 := relayPoolKey(cfg1), relayPoolKey(cfg2)

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		// Start key2 at t0 (before roamAt).
		err2Ch := make(chan error, 1)
		go func() {
			_, err := pool.get(ctx, cfg2, key2)
			err2Ch <- err
		}()
		select {
		case <-k2Accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("key2 dial was not accepted")
		}

		// Advance clock to t1 = roamAt and start key1 at t1.
		roamAt := base.Add(10 * time.Millisecond)
		clockNs.Store(roamAt.UnixNano())
		err1Ch := make(chan error, 1)
		go func() {
			_, err := pool.get(ctx, cfg1, key1)
			err1Ch <- err
		}()
		select {
		case <-k1Accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("key1 dial was not accepted")
		}

		// retireStale(key1, roamAt) must NOT cancel key1 (startedAt == roamAt)
		// and must NOT touch key2 (different key).
		pool.retireStale(key1, roamAt)

		// Unblock both handshakes: both must complete on their original dial.
		doRelease()

		for name, ch := range map[string]chan error{"key1": err1Ch, "key2": err2Ch} {
			select {
			case err := <-ch:
				if err != nil {
					t.Fatalf("%s get failed: %v", name, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("%s get did not complete", name)
			}
		}
		if got := accepts1.Load(); got != 1 {
			t.Fatalf("key1 accepts = %d, want 1 (fresh inflight preserved)", got)
		}
		if got := accepts2.Load(); got != 1 {
			t.Fatalf("key2 accepts = %d, want 1 (other key untouched)", got)
		}
	})

	t.Run("started_before_finished_after_is_still_retired", func(t *testing.T) {
		t.Parallel()
		accepted := make(chan struct{})
		proceed := make(chan struct{})
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			preHandshake: func(n int32, _ net.Conn) {
				if n == 1 {
					close(accepted)
					<-proceed
				}
			},
		})
		addr := srv.addr

		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		var clockNs atomic.Int64
		clockNs.Store(base.UnixNano())
		pool := &RelayPool{now: func() time.Time { return time.Unix(0, clockNs.Load()) }}
		t.Cleanup(func() { _ = pool.Close() })

		cfg := RelayClientConfig{
			Relay:  addr,
			User:   "tunn",
			Target: "gpu.tunn",
			Signer: testSigner(t),
			Pool:   pool,
		}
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

		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("dial was not accepted")
		}

		// Advance clock past roamAt BEFORE the handshake completes.
		roamAt := base.Add(5 * time.Millisecond)
		clockNs.Store(base.Add(20 * time.Millisecond).UnixNano())
		close(proceed)

		rc := <-doneCh
		if rc == nil {
			t.Fatal("expected non-nil relayConn")
		}
		if !rc.createdAt.Equal(base) {
			t.Fatalf("rc.createdAt = %v, want startedAt %v", rc.createdAt, base)
		}

		// Subsequent retireStale(key, roamAt) must retire rc because it started
		// before roamAt even though it finished after roamAt.
		pool.retireStale(key, roamAt)
		if got := pool.cached(key); got != nil {
			t.Fatalf("pool.cached(key) = %p after retireStale, want nil", got)
		}
	})
}

// TestRelayClientSetupTimeoutRetiresInsteadOfDrop verifies B25: when setup()
// times out on a pooled connection carrying an active pinned stream
// (activeRefs > 0), setup wraps the error with errRelayConnStalled so withRelay
// retires (instead of dropping) the connection and retries on a fresh dial
// without killing the sibling live stream.
func TestRelayClientSetupTimeoutRetiresInsteadOfDrop(t *testing.T) {
	t.Parallel()
	unblockStall := make(chan struct{})
	t.Cleanup(func() { close(unblockStall) })

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		echoDirectTCPIP: true,
		onSession: func(connNum int32, nc ssh.NewChannel) bool {
			if connNum == 1 {
				// Stall session open on conn 1 so setup() hits setupTimeout.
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
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		},
	})

	pool := &RelayPool{setupTimeout: 80 * time.Millisecond}
	t.Cleanup(func() { _ = pool.Close() })

	client := NewRelayClient(RelayClientConfig{
		Relay:  srv.addr,
		User:   "tunn",
		Target: "gpu.tunn",
		Port:   "22",
		Signer: testSigner(t),
		Pool:   pool,
	})
	client.SetResumeFallback(true)

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	// 1. Open a pinned DialRelay stream on conn 1 (activeRefs == 1).
	liveStream, err := client.DialRelay(ctx)
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer liveStream.Close()

	if _, err := liveStream.Write([]byte("ping1\n")); err != nil {
		t.Fatalf("liveStream.Write(ping1): %v", err)
	}
	br := bufio.NewReader(liveStream)
	line, err := br.ReadString('\n')
	if err != nil || line != "ping1\n" {
		t.Fatalf("liveStream read1 = (%q, %v), want (%q, nil)", line, err, "ping1\n")
	}

	// 2. Directly verify setup() returns an error matching both
	// errRelayConnStalled and context.DeadlineExceeded, and relayConnDead is true.
	_, directErr := setup(client, ctx, nil, func() (struct{}, error) {
		<-unblockStall
		return struct{}{}, nil
	})
	if !errors.Is(directErr, errRelayConnStalled) {
		t.Fatalf("setup timeout err = %v, want errors.Is(_, errRelayConnStalled)", directErr)
	}
	if !errors.Is(directErr, context.DeadlineExceeded) {
		t.Fatalf("setup timeout err = %v, want errors.Is(_, context.DeadlineExceeded)", directErr)
	}
	if !relayConnDead(directErr) {
		t.Fatalf("relayConnDead(%v) = false, want true", directErr)
	}

	// 3. Call DialDiag on the same pooled RelayClient: setup(NewSession) times
	// out on conn 1, withRelay must retire conn 1 (preserving liveStream) and
	// retry on a fresh conn 2.
	ds, err := client.DialDiag(ctx)
	if err != nil {
		t.Fatalf("DialDiag: %v", err)
	}
	diagOut, err := io.ReadAll(ds)
	_ = ds.Close()
	if err != nil {
		t.Fatalf("ReadAll(DialDiag): %v", err)
	}
	if !strings.Contains(string(diagOut), "diag-ok:") {
		t.Fatalf("DialDiag output = %q, want diag-ok:", string(diagOut))
	}
	if got := srv.connNum.Load(); got < 2 {
		t.Fatalf("server conn count = %d, want >= 2 (fresh retry after retire)", got)
	}

	// 4. Verify the sibling live DialRelay stream on conn 1 was NOT dropped!
	if _, err := liveStream.Write([]byte("ping2\n")); err != nil {
		t.Fatalf("liveStream.Write(ping2) after sibling setup timeout: %v (conn 1 was dropped!)", err)
	}
	line, err = br.ReadString('\n')
	if err != nil || line != "ping2\n" {
		t.Fatalf("liveStream read2 = (%q, %v), want (%q, nil)", line, err, "ping2\n")
	}
}

// TestRoomWatchCancelOnStalledStdoutReleasesRef verifies that cancelling ctx
// while RoomWatch's SSH stdout is stalled/blackholed returns promptly with
// context.Canceled and drops rc's active refcount back to 0.
func TestRoomWatchCancelOnStalledStdoutReleasesRef(t *testing.T) {
	t.Parallel()
	releaseExec := make(chan struct{})
	t.Cleanup(func() { close(releaseExec) })

	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onExec: func(_ int32, cmd string, ch ssh.Channel, r *ssh.Request) {
			if r.WantReply {
				_ = r.Reply(true, nil)
			}
			_, _ = io.WriteString(ch, "{\"room\":\"demo\"}\n")
			<-releaseExec
		},
	})

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })

	cfg := RelayClientConfig{
		Relay:  srv.addr,
		User:   "tunn",
		Target: "gpu.tunn",
		Port:   "22",
		Signer: testSigner(t),
		Pool:   pool,
	}
	key := relayPoolKey(cfg)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	gotFirst := make(chan struct{}, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- RoomWatch(ctx, cfg, func(line []byte) {
			select {
			case gotFirst <- struct{}{}:
			default:
			}
		})
	}()

	select {
	case <-gotFirst:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first RoomWatch snapshot line")
	}

	rc := pool.cached(key)
	if rc == nil {
		t.Fatal("expected pooled relayConn while RoomWatch is active")
	}
	rc.mu.Lock()
	refs := rc.activeRefs
	rc.mu.Unlock()
	if refs != 1 {
		t.Fatalf("activeRefs while watching = %d, want 1", refs)
	}

	cancel()

	select {
	case err := <-errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoomWatch hung after ctx cancellation on stalled stdout")
	}

	rc.mu.Lock()
	refs = rc.activeRefs
	rc.mu.Unlock()
	if refs != 0 {
		t.Fatalf("activeRefs after RoomWatch cancel = %d, want 0", refs)
	}
}

// TestRelayPoolRetireStalePoolCutoff proves that RelayClient.RetireStalePool:
//  1. Retires a stale pooled relay connection for this client's key (created
//     before the cutoff), closing it when idle.
//  2. Leaves other pool keys untouched.
//  3. Does NOT cancel in-flight relay dials started after the cutoff (so
//     concurrent tabs coalesce onto one fresh dial).
//  4. Does NOT retire a freshly dialed connection created after the cutoff on
//     subsequent backoff retries in the same detach cycle.
func TestRelayPoolRetireStalePoolCutoff(t *testing.T) {
	t.Parallel()
	pool := &RelayPool{}
	defer pool.Close()

	rcTransport := NewRelayClient(RelayClientConfig{
		Relay:  "relay.example:22",
		Target: "gpu.tunn",
		Pool:   pool,
	})
	cutoff := time.Now()
	staleCreated := cutoff.Add(-time.Minute)
	staleRC := &relayConn{pool: pool, key: rcTransport.key, createdAt: staleCreated}
	otherRC := &relayConn{pool: pool, key: "other-key", createdAt: staleCreated}
	inflightCtx, inflightCancel := context.WithCancel(context.Background())
	defer inflightCancel()
	inflightCall := &dialCall{
		done:      make(chan struct{}),
		cancel:    inflightCancel,
		startedAt: cutoff.Add(time.Second),
	}
	pool.mu.Lock()
	pool.conns()[staleRC.key] = staleRC
	pool.conns()[otherRC.key] = otherRC
	pool.inflights()[rcTransport.key] = inflightCall
	pool.mu.Unlock()

	rcTransport.RetireStalePool(cutoff)

	if pool.cached(staleRC.key) != nil {
		t.Fatal("expected stale pooled conn for this key to be retired")
	}
	staleRC.mu.Lock()
	staleRetired, staleClosed := staleRC.retired, staleRC.closed
	staleRC.mu.Unlock()
	if !staleRetired || !staleClosed {
		t.Fatalf("stale idle pooled conn state: retired=%v closed=%v, want true/true", staleRetired, staleClosed)
	}

	// Other pool keys must remain untouched.
	if pool.cached(otherRC.key) != otherRC {
		t.Fatal("RetireStalePool unexpectedly retired another pool key's connection")
	}
	otherRC.mu.Lock()
	otherRetired, otherClosed := otherRC.retired, otherRC.closed
	otherRC.mu.Unlock()
	if otherRetired || otherClosed {
		t.Fatalf("other key pooled conn state: retired=%v closed=%v, want false/false", otherRetired, otherClosed)
	}

	// Fresh concurrent in-flight dial (started after cutoff) must NOT be cancelled.
	if err := inflightCtx.Err(); err != nil {
		t.Fatalf("RetireStalePool cancelled fresh concurrent in-flight relay dial: %v", err)
	}

	// A freshly dialed conn created after cutoff must survive subsequent
	// RetireStalePool calls with the same cutoff.
	freshRC := &relayConn{pool: pool, key: rcTransport.key, createdAt: cutoff.Add(time.Millisecond)}
	pool.mu.Lock()
	pool.conns()[freshRC.key] = freshRC
	pool.mu.Unlock()

	rcTransport.RetireStalePool(cutoff)

	if pool.cached(freshRC.key) != freshRC {
		t.Fatal("backoff retry retired a freshly dialed relay conn created after cutoff")
	}
	freshRC.mu.Lock()
	freshRetired, freshClosed := freshRC.retired, freshRC.closed
	freshRC.mu.Unlock()
	if freshRetired || freshClosed {
		t.Fatalf("fresh pooled conn state: retired=%v closed=%v, want false/false", freshRetired, freshClosed)
	}
}

// TestRelayPoolKeepAliveSendsGlobalRequests verifies that a pooled relay
// connection periodically sends "keepalive@openssh.com" global requests and
// stays healthy in the pool when the server replies.
func TestRelayPoolKeepAliveSendsGlobalRequests(t *testing.T) {
	t.Parallel()
	kaSeen := make(chan struct{}, 8)
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onGlobalRequest: func(_ int32, req *ssh.Request) {
			if req.Type == "keepalive@openssh.com" {
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				select {
				case kaSeen <- struct{}{}:
				default:
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		},
	})

	pool := &RelayPool{
		keepAliveInterval: 20 * time.Millisecond,
		keepAliveTimeout:  200 * time.Millisecond,
	}
	t.Cleanup(func() { _ = pool.Close() })

	cfg := srv.cfg(t, pool)
	key := relayPoolKey(cfg)
	rc, err := pool.get(context.Background(), cfg, key)
	if err != nil {
		t.Fatalf("pool.get: %v", err)
	}

	for i := 0; i < 2; i++ {
		select {
		case <-kaSeen:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for keepalive@openssh.com #%d", i+1)
		}
	}
	if pool.cached(key) != rc {
		t.Fatal("healthy pooled conn was unexpectedly evicted during keepalive")
	}
}

// TestRelayPoolKeepAliveDetectsDeadIdleConnAndRedials verifies that when an
// idle pooled connection is severed, keepalive detects the dead connection,
// drops it from the pool, and a subsequent operation dials a fresh connection.
func TestRelayPoolKeepAliveDetectsDeadIdleConnAndRedials(t *testing.T) {
	t.Parallel()
	kaSeen := make(chan struct{}, 16)
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onGlobalRequest: func(_ int32, req *ssh.Request) {
			if req.Type == "keepalive@openssh.com" {
				if req.WantReply {
					_ = req.Reply(true, nil)
				}
				select {
				case kaSeen <- struct{}{}:
				default:
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		},
	})
	proxy := startKillableProxy(t, srv.addr)

	pool := &RelayPool{
		keepAliveInterval: 20 * time.Millisecond,
		keepAliveTimeout:  200 * time.Millisecond,
	}
	t.Cleanup(func() { _ = pool.Close() })

	cfg := srv.cfg(t, pool)
	cfg.Relay = proxy.addr
	key := relayPoolKey(cfg)

	rc1, err := pool.get(context.Background(), cfg, key)
	if err != nil {
		t.Fatalf("initial pool.get: %v", err)
	}

	select {
	case <-kaSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for initial keepalive traffic")
	}

	// Sever the idle TCP connection and verify keepalive drops the pooled entry.
	proxy.killAll()
	eventually(t, 2*time.Second, "dead pooled conn to be dropped", func() bool {
		return pool.cached(key) == nil
	})

	// Subsequent get must re-dial a fresh connection and succeed.
	rc2, err := pool.get(context.Background(), cfg, key)
	if err != nil {
		t.Fatalf("post-drop pool.get: %v", err)
	}
	if rc2 == rc1 {
		t.Fatal("post-drop pool.get returned the dead connection")
	}
	if got := proxy.connTotal(); got < 2 {
		t.Fatalf("proxy.connTotal() = %d, want >= 2", got)
	}
}

// TestRelayPoolKeepAliveTimeoutDropsHungConn verifies that a keepalive request
// that receives no reply within keepAliveTimeout declares the connection dead
// and drops it from the pool.
func TestRelayPoolKeepAliveTimeoutDropsHungConn(t *testing.T) {
	t.Parallel()
	kaSeen := make(chan struct{}, 8)
	srv := startTestSSHRelay(t, testSSHRelayOpts{
		onGlobalRequest: func(_ int32, req *ssh.Request) {
			if req.Type == "keepalive@openssh.com" {
				// Intentionally never reply to simulate a blackholed peer.
				select {
				case kaSeen <- struct{}{}:
				default:
				}
				return
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		},
	})

	pool := &RelayPool{
		keepAliveInterval: 20 * time.Millisecond,
		keepAliveTimeout:  50 * time.Millisecond,
	}
	t.Cleanup(func() { _ = pool.Close() })

	cfg := srv.cfg(t, pool)
	key := relayPoolKey(cfg)
	if _, err := pool.get(context.Background(), cfg, key); err != nil {
		t.Fatalf("pool.get: %v", err)
	}

	select {
	case <-kaSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for keepalive@openssh.com")
	}

	eventually(t, 2*time.Second, "hung pooled conn to be dropped on keepalive timeout", func() bool {
		return pool.cached(key) == nil
	})
}

// TestRelayPoolGetWakesPromptlyWhenDialIgnoresCancel verifies that Reset(),
// retireStale(), and Close() wake RelayPool.get() immediately (<100ms) even
// when an in-flight dial is stalled and has not yet unwound <-call.done.
func TestRelayPoolGetWakesPromptlyWhenDialIgnoresCancel(t *testing.T) {
	t.Parallel()

	t.Run("reset_and_retireStale_retry_immediately", func(t *testing.T) {
		t.Parallel()
		for _, mode := range []string{"reset", "retireStale"} {
			t.Run(mode, func(t *testing.T) {
				t.Parallel()
				srv := startTestSSHRelay(t, testSSHRelayOpts{})
				firstStarted := make(chan struct{})
				unblockFirst := make(chan struct{})
				t.Cleanup(func() { close(unblockFirst) })

				var dialNum atomic.Int32
				pool := newTestPool(t)
				cfg := srv.cfg(t, pool)
				cfg.dialTCP = func(ctx context.Context, addr string) (net.Conn, error) {
					if dialNum.Add(1) == 1 {
						close(firstStarted)
						// Intentionally ignore ctx.Done() to simulate a stalled dial.
						<-unblockFirst
						return nil, errors.New("stalled first dial finished late")
					}
					var d net.Dialer
					return d.DialContext(ctx, "tcp", addr)
				}
				key := relayPoolKey(cfg)

				type res struct {
					rc  *relayConn
					err error
				}
				resCh := make(chan res, 1)
				go func() {
					rc, err := pool.get(context.Background(), cfg, key)
					resCh <- res{rc, err}
				}()

				select {
				case <-firstStarted:
				case <-time.After(2 * time.Second):
					t.Fatal("first dial did not start")
				}

				start := time.Now()
				if mode == "reset" {
					pool.Reset()
				} else {
					pool.retireStale(key, time.Time{})
				}

				select {
				case r := <-resCh:
					if r.err != nil {
						t.Fatalf("get after %s failed: %v", mode, r.err)
					}
					if elapsed := time.Since(start); elapsed >= 500*time.Millisecond {
						t.Fatalf("get retry after %s took %v, want prompt wake", mode, elapsed)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("get remained blocked on stalled <-call.done after %s", mode)
				}
			})
		}
	})

	t.Run("close_returns_immediately", func(t *testing.T) {
		t.Parallel()
		srv := startTestSSHRelay(t, testSSHRelayOpts{})
		firstStarted := make(chan struct{})
		unblockFirst := make(chan struct{})
		t.Cleanup(func() { close(unblockFirst) })

		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		cfg := srv.cfg(t, pool)
		cfg.dialTCP = func(_ context.Context, _ string) (net.Conn, error) {
			close(firstStarted)
			<-unblockFirst
			return nil, errors.New("stalled")
		}
		key := relayPoolKey(cfg)

		errCh := make(chan error, 1)
		go func() {
			_, err := pool.get(context.Background(), cfg, key)
			errCh <- err
		}()

		select {
		case <-firstStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("first dial did not start")
		}

		start := time.Now()
		_ = pool.Close()
		select {
		case err := <-errCh:
			if !errors.Is(err, errRelayPoolClosed) {
				t.Fatalf("get err after Close = %v, want errRelayPoolClosed", err)
			}
			if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
				t.Fatalf("get after Close took %v, want <100ms", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("get remained blocked on stalled <-call.done after Close()")
		}
	})
}

// TestRelaySignalMuxPingBlackholeIdleAndColdWake verifies SignalOpPing
// liveness probing on the embedded relayssh path:
//  1. A blackholed idle stream (idle > signalIdlePingThreshold) is detected in
//     ~signalPingTimeout (not 25s), retired, and retried on a fresh connection.
//  2. A healthy relay slowly cold-waking a node (longer than
//     signalPingThreshold + signalPingTimeout) stays alive via SignalOpPing
//     replies and completes cleanly.
//  3. A dead-transport timeout under a tighter caller parentCtx retires the
//     dead pooled connection promptly instead of leaving it poisoned as benign
//     errSessionAbandoned.
//  4. Cancelling a caller context sends SignalOpCancel to the relay.
func TestRelaySignalMuxPingBlackholeIdleAndColdWake(t *testing.T) {
	t.Parallel()

	t.Run("blackholed_idle_stream_retires_and_retries_fast", func(t *testing.T) {
		t.Parallel()
		var blackholeConn1 atomic.Bool
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(n int32, _ string, ch ssh.Channel, r *ssh.Request) {
				_ = r.Reply(true, nil)
				br := bufio.NewReader(ch)
				for {
					var req proto.SignalReq
					if err := proto.ReadSignalReq(br, &req); err != nil {
						return
					}
					if n == 1 && blackholeConn1.Load() {
						continue // drop RPCs and pings alike
					}
					switch req.Op {
					case proto.SignalOpPing:
						_ = proto.WriteSignalResp(ch, proto.SignalResp{ID: req.ID, OK: true})
					case proto.SignalOpResolve:
						name := "warm"
						if n > 1 {
							name = "fresh"
						}
						b, _ := json.Marshal(proto.ResolveInfo{Name: name, Candidates: []link.Candidate{}})
						_ = proto.WriteSignalResp(ch, proto.SignalResp{ID: req.ID, OK: true, Payload: b})
					}
				}
			},
		})

		pool := &RelayPool{
			signalPingThreshold:     120 * time.Millisecond,
			signalIdlePingThreshold: 40 * time.Millisecond,
			signalPingTimeout:       80 * time.Millisecond,
		}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(srv.cfg(t, pool))

		info1, err := c.Resolve(t.Context())
		if err != nil || info1.Name != "warm" {
			t.Fatalf("Resolve #1 = (%+v, %v), want warm", info1, err)
		}

		// Exceed idle threshold, then blackhole conn #1.
		time.Sleep(60 * time.Millisecond)
		blackholeConn1.Store(true)

		start := time.Now()
		info2, err := c.Resolve(t.Context())
		elapsed := time.Since(start)
		if err != nil || info2.Name != "fresh" {
			t.Fatalf("Resolve #2 = (%+v, %v), want fresh", info2, err)
		}
		if elapsed > 2*time.Second {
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
				br := bufio.NewReader(ch)
				var wmu sync.Mutex
				write := func(resp proto.SignalResp) {
					wmu.Lock()
					defer wmu.Unlock()
					_ = proto.WriteSignalResp(ch, resp)
				}
				for {
					var req proto.SignalReq
					if err := proto.ReadSignalReq(br, &req); err != nil {
						return
					}
					switch req.Op {
					case proto.SignalOpPing:
						pings.Add(1)
						write(proto.SignalResp{ID: req.ID, OK: true})
						pingOnce.Do(func() { close(pingReplied) })
					case proto.SignalOpResolve:
						go func(id uint64) {
							// Hold cold wake until after at least one liveness ping round-trip.
							select {
							case <-pingReplied:
							case <-t.Context().Done():
								return
							}
							b, _ := json.Marshal(proto.ResolveInfo{Name: "cold-node", Candidates: []link.Candidate{}})
							write(proto.SignalResp{ID: id, OK: true, Payload: b})
						}(req.ID)
					}
				}
			},
		})

		pool := &RelayPool{
			signalPingThreshold:     60 * time.Millisecond,
			signalIdlePingThreshold: 120 * time.Millisecond,
			signalPingTimeout:       60 * time.Millisecond,
		}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(srv.cfg(t, pool))

		info, err := c.Resolve(t.Context())
		if err != nil || info.Name != "cold-node" {
			t.Fatalf("cold-wake Resolve = (%+v, %v), want cold-node", info, err)
		}
		if pings.Load() < 1 {
			t.Fatalf("pings = %d, want >= 1", pings.Load())
		}
		if got := srv.connNum.Load(); got != 1 {
			t.Fatalf("connNum = %d, want 1 (healthy conn must not be retired)", got)
		}
	})

	t.Run("tighter_parent_ctx_on_blackhole_retires_dead_conn", func(t *testing.T) {
		t.Parallel()
		var blackholeConn1 atomic.Bool
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(n int32, _ string, ch ssh.Channel, r *ssh.Request) {
				_ = r.Reply(true, nil)
				br := bufio.NewReader(ch)
				for {
					var req proto.SignalReq
					if err := proto.ReadSignalReq(br, &req); err != nil {
						return
					}
					if n == 1 && blackholeConn1.Load() {
						continue
					}
					switch req.Op {
					case proto.SignalOpPing:
						_ = proto.WriteSignalResp(ch, proto.SignalResp{ID: req.ID, OK: true})
					case proto.SignalOpResolve:
						b, _ := json.Marshal(proto.ResolveInfo{Name: "ok", Candidates: []link.Candidate{}})
						_ = proto.WriteSignalResp(ch, proto.SignalResp{ID: req.ID, OK: true, Payload: b})
					}
				}
			},
		})

		pool := &RelayPool{
			signalPingThreshold:     50 * time.Millisecond,
			signalIdlePingThreshold: 100 * time.Millisecond,
			signalPingTimeout:       60 * time.Millisecond,
		}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(srv.cfg(t, pool))

		if _, err := c.Resolve(t.Context()); err != nil {
			t.Fatalf("warm Resolve: %v", err)
		}
		rc1 := pool.cached(c.key)
		if rc1 == nil {
			t.Fatal("expected cached rc1")
		}

		// Blackhole conn #1 and issue Resolve with a tight parentCtx (40ms,
		// shorter than pingThreshold). The async liveness probe triggered on
		// DeadlineExceeded must retire rc1 promptly instead of leaving it poisoned.
		blackholeConn1.Store(true)
		tightCtx, cancel := context.WithTimeout(t.Context(), 40*time.Millisecond)
		_, err := c.Resolve(tightCtx)
		cancel()
		if err == nil {
			t.Fatal("expected error under tightCtx on blackholed conn")
		}

		deadline := time.NewTimer(2 * time.Second)
		ticker := time.NewTicker(2 * time.Millisecond)
		for pool.cached(c.key) == rc1 {
			select {
			case <-ticker.C:
			case <-deadline.C:
				ticker.Stop()
				deadline.Stop()
				t.Fatal("dead pooled rc1 was not retired after liveness probe failed under tighter parentCtx")
			}
		}
		ticker.Stop()
		deadline.Stop()
		if pool.cached(c.key) == rc1 {
			t.Fatal("dead pooled rc1 was not retired after liveness probe failed under tighter parentCtx")
		}
	})

	t.Run("client_cancel_sends_signal_op_cancel", func(t *testing.T) {
		t.Parallel()
		reqSeen := make(chan uint64, 1)
		cancelSeen := make(chan uint64, 1)
		srv := startTestSSHRelay(t, testSSHRelayOpts{
			onExec: func(_ int32, _ string, ch ssh.Channel, r *ssh.Request) {
				_ = r.Reply(true, nil)
				br := bufio.NewReader(ch)
				for {
					var req proto.SignalReq
					if err := proto.ReadSignalReq(br, &req); err != nil {
						return
					}
					switch req.Op {
					case proto.SignalOpResolve:
						reqSeen <- req.ID
					case proto.SignalOpCancel:
						cancelSeen <- req.ID
					case proto.SignalOpPing:
						_ = proto.WriteSignalResp(ch, proto.SignalResp{ID: req.ID, OK: true})
					}
				}
			},
		})

		pool := &RelayPool{signalPingThreshold: -1}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(srv.cfg(t, pool))

		reqCtx, reqCancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := c.Resolve(reqCtx)
			done <- err
		}()

		var reqID uint64
		select {
		case reqID = <-reqSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("relay never received Resolve")
		}
		reqCancel()
		select {
		case err := <-done:
			if !errors.Is(err, errSessionAbandoned) {
				t.Fatalf("canceled Resolve err = %v, want errSessionAbandoned", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("canceled Resolve did not return")
		}
		select {
		case got := <-cancelSeen:
			if got != reqID {
				t.Fatalf("relay received cancel for ID %d, want %d", got, reqID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("relay did not receive SignalOpCancel")
		}
	})

	t.Run("client_cancel_during_write_phase_sends_signal_op_cancel", func(t *testing.T) {
		t.Parallel()
		// Deterministically exercise the write-phase cancel race in doStream:
		// WriteSignalReq writes the request to stdin and the caller cancels
		// parentCtx BEFORE WriteSignalReq returns, guaranteeing that doStream
		// takes case <-opCtx.Done() in the write-phase select. SignalOpCancel
		// must still be sent once the in-flight request write finishes.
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
				// Write returns and closes writeDone; returning then releases
				// writeMu so sendCancelIf can emit SignalOpCancel.
				time.Sleep(15 * time.Millisecond)
			},
		}

		reqSeen := make(chan uint64, 1)
		cancelSeen := make(chan uint64, 1)
		go func() {
			br := bufio.NewReader(r)
			for {
				var req proto.SignalReq
				if err := proto.ReadSignalReq(br, &req); err != nil {
					return
				}
				switch req.Op {
				case proto.SignalOpResolve:
					reqSeen <- req.ID
				case proto.SignalOpCancel:
					cancelSeen <- req.ID
				}
			}
		}()

		m := &relaySignalMux{
			stdin:   wrap,
			pending: map[uint64]*signalWaiter{},
		}

		go func() {
			opCtx, opCancel := context.WithTimeout(reqCtx, 5*time.Second)
			defer opCancel()
			_, err := m.do(reqCtx, opCtx, proto.SignalOpResolve, "gpu", nil)
			doReturned <- err
		}()

		var reqID uint64
		select {
		case reqID = <-reqSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("reader never received Resolve")
		}
		select {
		case err := <-doReturned:
			if !errors.Is(err, errSessionAbandoned) {
				t.Fatalf("do err = %v, want errSessionAbandoned", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("canceled do did not return")
		}
		select {
		case got := <-cancelSeen:
			if got != reqID {
				t.Fatalf("received cancel for ID %d, want %d", got, reqID)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("relay did not receive SignalOpCancel after write-phase cancel")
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
