package dial

import (
	"bufio"
	"context"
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
)

// TestRelayPoolSharesOneConnection: two RelayClients for different targets that
// key to the same (relay, user, caller key, host-key pin) share one pooled
// *ssh.Client — the embedded equivalent of the desktop ControlMaster's warm
// connection — so the second client opens no new TCP/SSH connection.
func TestRelayPoolSharesOneConnection(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := newTestPool(t)
	signer := testSigner(t)

	mk := func(target string) *RelayClient {
		return NewRelayClient(RelayClientConfig{
			Relay: proxy.addr, User: "tunn", Target: target, Port: "22",
			Signer: signer, HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
		})
	}
	a, b := mk("gpu.tunn"), mk("cpu.tunn")

	pa, err := a.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch a: %v", err)
	}
	if _, err := pa.Exchange(proto.PunchReq{Token: "a"}); err != nil {
		t.Fatalf("Exchange a: %v", err)
	}
	pb, err := b.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch b: %v", err)
	}
	if _, err := pb.Exchange(proto.PunchReq{Token: "b"}); err != nil {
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
	fr := startFakeRelay(t, proto.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}, func(net.Conn) {})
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
				_, err = p.Exchange(proto.PunchReq{Token: "t"})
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
			_, err := c.Relay(ctx, proto.RelayReq{Version: 1})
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

// TestRelayPoolResetDropsConnections: Reset severs every pooled connection, so
// the next operation dials fresh (the foreground-resume / network-switch path).
func TestRelayPoolResetDropsConnections(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := newTestPool(t)
	c := NewRelayClient(RelayClientConfig{
		Relay: proxy.addr, Target: "gpu.tunn", Port: "22",
		Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
	})

	p, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	if _, err := p.Exchange(proto.PunchReq{Token: "1"}); err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("connections before Reset = %d, want 1", got)
	}

	pool.Reset()
	if pool.cached(c.key) != nil {
		t.Fatal("Reset left the connection cached")
	}

	p2, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch after Reset: %v", err)
	}
	if _, err := p2.Exchange(proto.PunchReq{Token: "2"}); err != nil {
		t.Fatalf("Exchange after Reset: %v", err)
	}
	if got := proxy.connTotal(); got != 2 {
		t.Fatalf("connections after Reset = %d, want 2 (a fresh dial)", got)
	}
}

// TestRelayPoolKeyDiscriminatesIdentity: a different caller key (or relay) must
// not share a pooled connection.
func TestRelayPoolKeyDiscriminatesIdentity(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	pool := newTestPool(t)
	mk := func(s ssh.Signer, relay string) *RelayClient {
		return NewRelayClient(RelayClientConfig{
			Relay: relay, Target: "gpu.tunn", Port: "22",
			Signer: s, HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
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
// address (default port 22) and the username (default "tunn") exactly as
// RelayClient dials and authenticates, so the production pair — a room-info call
// naming the relay "host:22" and a terminal open naming it "host" — share one
// pooled connection instead of missing the pool and paying a second cold
// handshake.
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
	// spellings — must all collapse to one key.
	if got := mk("relay.example:22", ""); got != bare {
		t.Fatalf("the default-port/default-user quartet did not collapse to one key: %q vs %q", got, bare)
	}

	// A non-default port or user must still be its own entry.
	if mk("relay.example:2222", "tunn") == bare {
		t.Fatal("a non-default port shared the default-port key")
	}
	if mk("relay.example", "alice") == bare {
		t.Fatal("a non-default user shared the default-user key")
	}
}

// TestRelayPoolNormalizedConfigsShareOneConnection: two clients whose relay/user
// spellings differ but normalize to the same key (an empty vs explicit default
// user; a bracketed vs bare host) actually share one pooled *ssh.Client, so the
// second opens no new TCP/SSH connection.
func TestRelayPoolNormalizedConfigsShareOneConnection(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := newTestPool(t)
	signer := testSigner(t)
	host, port, err := net.SplitHostPort(proxy.addr)
	if err != nil {
		t.Fatalf("split proxy addr %q: %v", proxy.addr, err)
	}

	mk := func(relay, user string) *RelayClient {
		return NewRelayClient(RelayClientConfig{
			Relay: relay, User: user, Target: "gpu.tunn", Port: "22",
			Signer: signer, HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
		})
	}
	a := mk(proxy.addr, "")             // bare host:port, default user
	b := mk("["+host+"]:"+port, "tunn") // bracketed host, explicit default user
	if a.key != b.key {
		t.Fatalf("differently-spelled but equivalent configs keyed apart:\n %q\n %q", a.key, b.key)
	}

	pa, err := a.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch a: %v", err)
	}
	if _, err := pa.Exchange(proto.PunchReq{Token: "a"}); err != nil {
		t.Fatalf("Exchange a: %v", err)
	}
	pb, err := b.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch b: %v", err)
	}
	if _, err := pb.Exchange(proto.PunchReq{Token: "b"}); err != nil {
		t.Fatalf("Exchange b: %v", err)
	}

	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay TCP connections = %d, want 1 (the pool must share one)", got)
	}
	if pool.cached(a.key) == nil || pool.cached(a.key) != pool.cached(b.key) {
		t.Fatal("the two equivalent clients did not share one pooled connection")
	}
}

// TestRelayPoolConcurrentGetIsSingleDial: many goroutines racing to connect the
// same key still dial exactly one connection.
func TestRelayPoolConcurrentGetIsSingleDial(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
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
				Signer: signer, HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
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

// TestRoomWatchStreamsLines verifies that RoomWatch opens `info --json --watch`
// over the pooled relay connection, delivers each newline-delimited JSON line,
// and exits cleanly when ctx is cancelled.
func TestRoomWatchStreamsLines(t *testing.T) {
	t.Parallel()
	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(r.Payload, &p)
							if p.Command != "info --json --watch" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
							_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[{\"name\":\"gpu\",\"online\":true}]}\n"))
							// Keep stream open until client cancels.
							<-ctx.Done()
							return
						}
					}()
				}
			}(c)
		}
	}()

	pool := newTestPool(t)

	got := make(chan string, 4)
	done := make(chan error, 1)
	go func() {
		done <- RoomWatch(ctx, RelayClientConfig{
			Relay:   ln.Addr().String(),
			User:    "tunn",
			Signer:  testSigner(t),
			HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
			Pool:    pool,
		}, func(line []byte) {
			got <- string(line)
		})
	}()

	var lines []string
	for i := 0; i < 2; i++ {
		select {
		case l := <-got:
			lines = append(lines, l)
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for line %d (got %v)", i+1, lines)
		}
	}
	if lines[0] != `{"room":"r1","self":"a","nodes":[]}` ||
		lines[1] != `{"room":"r1","self":"a","nodes":[{"name":"gpu","online":true}]}` {
		t.Fatalf("unexpected lines: %q", lines)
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
}

// TestRoomWatchSurvivesIdleReap verifies that an open RoomWatch pins its pooled
// relay connection against RelayPool.sweep even when the room is quiet for
// longer than idleTimeout, and that subsequent lines still arrive.
func TestRoomWatchSurvivesIdleReap(t *testing.T) {
	t.Parallel()
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	sendSecond := make(chan struct{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(r.Payload, &p)
							if p.Command != "info --json --watch" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
							select {
							case <-sendSecond:
							case <-ctx.Done():
								return
							}
							_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[{\"name\":\"gpu\",\"online\":true}]}\n"))
							// Keep stream open until client cancels.
							<-ctx.Done()
							return
						}
					}()
				}
			}(c)
		}
	}()

	pool := &RelayPool{
		idleTimeout: 5 * time.Minute,
		now:         clock.Now,
	}
	t.Cleanup(func() { _ = pool.Close() })

	cfg := RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}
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
		if l != `{"room":"r1","self":"a","nodes":[{"name":"gpu","online":true}]}` {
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
	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(r.Payload, &p)
							if p.Command != "info --json --watch" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}()
				}
			}(c)
		}
	}()

	pool := newTestPool(t)

	var lines []string
	err = RoomWatch(t.Context(), RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}, func(line []byte) {
		lines = append(lines, string(line))
	})
	if len(lines) != 1 {
		t.Fatalf("lines = %v, want 1 line", lines)
	}
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("RoomWatch err = %v, want io.ErrUnexpectedEOF", err)
	}
}

// TestRoomWatchCancelDuringSessionSetup verifies that cancelling ctx while
// NewSession is blocked waiting for a channel-open reply (e.g. a half-open
// pooled connection) interrupts RoomWatch immediately instead of lingering for
// the transport timeout, without closing or poisoning the cached connection.
func TestRoomWatchCancelDuringSessionSetup(t *testing.T) {
	t.Parallel()
	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	chanOpened := make(chan struct{})
	var openedOnce sync.Once
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				// Deliberately never Accept/Reject incoming channels so the
				// client's NewSession blocks waiting for a reply.
				for range chans {
					openedOnce.Do(func() { close(chanOpened) })
				}
			}(c)
		}
	}()

	pool := newTestPool(t)

	cfg := RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- RoomWatch(ctx, cfg, nil)
	}()

	// Deterministically wait until the fake server receives SSH_MSG_CHANNEL_OPEN,
	// proving RoomWatch is inside NewSession waiting for the reply.
	select {
	case <-chanOpened:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for server to receive channel-open")
	}

	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("RoomWatch did not return promptly after ctx cancel during NewSession")
	}

	// The pooled entry must not be a closed/poisoned connection: after a caller
	// cancel it must remain live (or be absent).
	if rc := pool.cached(relayPoolKey(cfg)); rc != nil {
		if _, _, err := rc.client.SendRequest("keepalive@test", true, nil); err != nil {
			t.Fatalf("pooled connection left closed/poisoned after cancel: %v", err)
		}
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
	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	sendSecondLine := make(chan struct{})
	secondChanOpened := make(chan struct{})
	releaseSecond := make(chan struct{})
	secondSessionClosed := make(chan struct{})
	testDone := make(chan struct{})
	t.Cleanup(func() { close(testDone) })

	var sessionCount atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					switch nc.ChannelType() {
					case "direct-tcpip":
						ch, dreqs, err := nc.Accept()
						if err != nil {
							return
						}
						go ssh.DiscardRequests(dreqs)
						go func() {
							defer ch.Close()
							_, _ = io.Copy(ch, ch)
						}()
					case "session":
						n := sessionCount.Add(1)
						if n == 2 {
							// Hold the second RoomWatch's channel-open until the
							// test cancels its context and releases it.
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
							continue
						}
						ch, creqs, err := nc.Accept()
						if err != nil {
							return
						}
						go func() {
							defer ch.Close()
							for r := range creqs {
								if r.Type != "exec" {
									_ = r.Reply(false, nil)
									continue
								}
								var p struct{ Command string }
								_ = ssh.Unmarshal(r.Payload, &p)
								if p.Command != "info --json --watch" {
									_ = r.Reply(false, nil)
									continue
								}
								_ = r.Reply(true, nil)
								_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
								select {
								case <-sendSecondLine:
								case <-testDone:
									return
								}
								_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[{\"name\":\"gpu\",\"online\":true}]}\n"))
								<-testDone
								return
							}
						}()
					default:
						_ = nc.Reject(ssh.UnknownChannelType, "")
					}
				}
			}(c)
		}
	}()

	pool := newTestPool(t)
	signer := testSigner(t)
	cfg := RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Target:  "gpu.tunn",
		Port:    "22",
		Signer:  signer,
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}
	key := relayPoolKey(cfg)

	// Open a live DialRelay stream on the shared pool.
	client := NewRelayClient(cfg)
	stream, err := client.DialRelay(t.Context())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer stream.Close()

	checkStream := func(msg string) {
		t.Helper()
		if _, err := stream.Write([]byte(msg)); err != nil {
			t.Fatalf("stream.Write(%q): %v", msg, err)
		}
		buf := make([]byte, len(msg))
		gotCh := make(chan error, 1)
		go func() {
			_, err := io.ReadFull(stream, buf)
			gotCh <- err
		}()
		select {
		case err := <-gotCh:
			if err != nil {
				t.Fatalf("stream.Read(%q): %v", msg, err)
			}
			if string(buf) != msg {
				t.Fatalf("stream echoed %q, want %q", string(buf), msg)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out reading echo for %q", msg)
		}
	}
	checkStream("before\n")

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
	checkStream("after\n")

	// The first RoomWatch must still be alive and receive subsequent lines.
	close(sendSecondLine)
	select {
	case l := <-got1:
		if l != `{"room":"r1","self":"a","nodes":[{"name":"gpu","online":true}]}` {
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

// TestRoomWatchSetupTimeoutDropsStalledConn verifies that when NewSession
// stalls past watchSetupTimeout with a live ctx, RoomWatch drops the
// stalled connection via pool.drop (never leaving a closed entry poisoned in
// pool.entries) and retries once on a fresh connection.
func TestRoomWatchSetupTimeoutDropsStalledConn(t *testing.T) {
	t.Parallel()

	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	testDone := make(chan struct{})
	t.Cleanup(func() { close(testDone) })

	var connNum atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := connNum.Add(1)
			go func(c net.Conn, n int32) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if n != 2 {
						// Connections 1, 3, 4 stall NewSession forever.
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[]}\n"))
							<-testDone
							return
						}
					}()
				}
			}(c, n)
		}
	}()

	pool := &RelayPool{watchSetupTimeout: 80 * time.Millisecond}
	t.Cleanup(func() { _ = pool.Close() })
	cfg := RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}
	key := relayPoolKey(cfg)

	// Sub-case 1: connection 1 stalls, drops via pool.drop, retry dials
	// connection 2 and succeeds.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	got := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		done <- RoomWatch(ctx, cfg, func(line []byte) {
			got <- string(line)
		})
	}()
	select {
	case l := <-got:
		if l != `{"room":"r1","self":"a","nodes":[]}` {
			t.Fatalf("line = %q, want snapshot", l)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for retry to succeed after stalled setup")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("RoomWatch err = %v, want context.Canceled", err)
	}
	if connNum.Load() != 2 {
		t.Fatalf("connections = %d, want 2 (stalled conn dropped and retried)", connNum.Load())
	}

	// Sub-case 2: drop the good connection and stall both attempts (conns 3 & 4):
	// pool.cached(key) must be nil afterwards (no closed connection poisoned in
	// the pool).
	pool.Reset()
	err = RoomWatch(t.Context(), cfg, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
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
	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	execReceived := make(chan struct{})
	var execOnce sync.Once
	testDone := make(chan struct{})
	t.Cleanup(func() { close(testDone) })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type == "exec" {
								execOnce.Do(func() { close(execReceived) })
								// Deliberately hold the exec reply until test ends.
								<-testDone
								return
							}
							_ = r.Reply(false, nil)
						}
					}()
				}
			}(c)
		}
	}()

	pool := newTestPool(t)
	cfg := RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}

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
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(c net.Conn) {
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
	if _, err := stream.Write([]byte("ping")); err != nil {
		t.Fatalf("stream write after sweep: %v", err)
	}
	buf := make([]byte, 4)
	if _, err := io.ReadFull(stream, buf); err != nil {
		t.Fatalf("stream read after sweep: %v", err)
	}
	if string(buf) != "ping" {
		t.Fatalf("echo = %q, want %q", buf, "ping")
	}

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
	frB := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})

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
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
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

// TestRelayPoolCloseStopsReaperAndClosesConns verifies that Close stops the
// idle reaper goroutine, closes all pooled connections, is idempotent, and
// rejects subsequent get calls.
func TestRelayPoolCloseStopsReaperAndClosesConns(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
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
	hostSigner := testSigner(t)
	wantHostKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostSigner.PublicKey())))
	wrongSigner := testSigner(t)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							var p struct{ Command string }
							_ = ssh.Unmarshal(r.Payload, &p)
							if p.Command != "info --json" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							_, _ = ch.Write([]byte(`{"room":"ab12","self":"me","nodes":[]}` + "\n"))
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}()
				}
			}(c)
		}
	}()

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	caller := testSigner(t)

	// 1. TOFU (HostKey == nil): succeeds and reports the observed server host key.
	out, gotHostKey, err := RoomInfoWithHostKey(t.Context(), RelayClientConfig{
		Relay:  ln.Addr().String(),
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
		Relay:      ln.Addr().String(),
		User:       "tunn",
		Signer:     caller,
		HostKey:    ssh.FixedHostKey(hostSigner.PublicKey()),
		HostKeyPin: ssh.FingerprintSHA256(hostSigner.PublicKey()),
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
		Relay:      ln.Addr().String(),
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
// soon as its last active stream releases it.
func TestRelayPoolResetRetiresActiveStream(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(c net.Conn) {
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
	if _, err := rw.Write([]byte("before-reset\n")); err != nil {
		t.Fatalf("Write before Reset: %v", err)
	}
	buf := make([]byte, len("before-reset\n"))
	if _, err := io.ReadFull(rw, buf); err != nil {
		t.Fatalf("Read before Reset: %v", err)
	}
	if string(buf) != "before-reset\n" {
		t.Fatalf("echo before Reset = %q", buf)
	}
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay connections before Reset = %d, want 1", got)
	}

	// Reset must evict rc1 from the pool WITHOUT closing the live stream.
	pool.Reset()
	if pool.cached(c.key) != nil {
		t.Fatal("Reset left retired connection cached in pool")
	}

	// The live DialRelay stream must continue exchanging bytes uninterrupted.
	if _, err := rw.Write([]byte("after-reset\n")); err != nil {
		t.Fatalf("Write on active stream after Reset failed: %v", err)
	}
	buf2 := make([]byte, len("after-reset\n"))
	if _, err := io.ReadFull(rw, buf2); err != nil {
		t.Fatalf("Read on active stream after Reset failed: %v", err)
	}
	if string(buf2) != "after-reset\n" {
		t.Fatalf("echo after Reset = %q, want %q", buf2, "after-reset\n")
	}

	// A new operation on the pool must dial a fresh connection (#2).
	p, err := c.StartPunch(ctx)
	if err != nil {
		t.Fatalf("StartPunch after Reset: %v", err)
	}
	if _, err := p.Exchange(proto.PunchReq{Token: "fresh"}); err != nil {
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

	// Reset must still immediately close an IDLE pooled connection (activeRefs == 0).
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
}

// TestEnsureMuxTimeoutAndDoesNotBlockReset verifies that relayConn.ensureMux
// never holds rc.mu across NewSession / Start("signal") (so RelayPool.Reset
// completes immediately while ensureMux is stalled on a half-open socket) and
// that a setup timeout drops the stalled connection so withRelay retries on a
// fresh connection.
func TestEnsureMuxTimeoutAndDoesNotBlockReset(t *testing.T) {
	t.Parallel()

	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	var connNum atomic.Int32
	conn1ChanOpened := make(chan struct{})
	var conn1Once sync.Once
	testDone := make(chan struct{})
	t.Cleanup(func() { close(testDone) })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := connNum.Add(1)
			go func(c net.Conn, n int32) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if n == 1 || n == 2 {
						// Stall NewSession forever (simulate half-open TCP).
						if n == 1 {
							conn1Once.Do(func() { close(conn1ChanOpened) })
						}
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							fr := &fakeRelay{punch: proto.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA ok"}}
							fr.serveSignal(ch)
							return
						}
					}()
				}
			}(c, n)
		}
	}()

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	cfg := RelayClientConfig{
		Relay:      ln.Addr().String(),
		User:       "tunn",
		Target:     "gpu.tunn",
		Port:       "22",
		Signer:     testSigner(t),
		HostKey:    ssh.FixedHostKey(hostSigner.PublicKey()),
		HostKeyPin: ssh.FingerprintSHA256(hostSigner.PublicKey()),
		Pool:       pool,
	}
	client := NewRelayClient(cfg)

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
	resp, err := p.Exchange(proto.PunchReq{Token: "tok"})
	if err != nil {
		t.Fatalf("Exchange after stalled ensureMux on conn #2: %v", err)
	}
	if !resp.OK || resp.HostKey != "ssh-ed25519 AAAA ok" {
		t.Fatalf("Exchange resp = %+v, want OK", resp)
	}
	if got := connNum.Load(); got != 3 {
		t.Fatalf("connections = %d, want 3 (conn #1 reset, conn #2 timed out, conn #3 succeeded)", got)
	}
}

// TestRelaySignalMuxTimeoutDropsDeadConnAndRetries verifies that when a pooled
// relaySignalMux times out on a half-open TCP socket (context.DeadlineExceeded),
// withRelay drops the dead connection from the pool and retries once on a fresh
// connection instead of leaving the half-open connection poisoned.
func TestRelaySignalMuxTimeoutDropsDeadConnAndRetries(t *testing.T) {
	t.Parallel()

	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	var connNum atomic.Int32
	var stallConn1 atomic.Bool
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			n := connNum.Add(1)
			go func(c net.Conn, n int32) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							fr := &fakeRelay{punch: proto.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA fresh"}}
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
										// Block forever until client drops the conn.
										_, _ = io.Copy(io.Discard, br)
										return
									}
									resp := proto.SignalResp{ID: req.ID, OK: true, Payload: []byte(`{"ok":true,"host_key":"ssh-ed25519 AAAA warm"}`)}
									if err := proto.WriteSignalResp(ch, resp); err != nil {
										return
									}
								}
							}
							fr.serveSignal(ch)
							return
						}
					}()
				}
			}(c, n)
		}
	}()

	pool := &RelayPool{}
	t.Cleanup(func() { _ = pool.Close() })
	c := NewRelayClient(RelayClientConfig{
		Relay:        ln.Addr().String(),
		User:         "tunn",
		Target:       "gpu.tunn",
		Port:         "22",
		Signer:       testSigner(t),
		HostKey:      ssh.FixedHostKey(hostSigner.PublicKey()),
		HostKeyPin:   ssh.FingerprintSHA256(hostSigner.PublicKey()),
		Pool:         pool,
		punchTimeout: 120 * time.Millisecond,
	})

	// Warm connection #1 and open its relaySignalMux.
	p1, err := c.StartPunch(t.Context())
	if err != nil {
		t.Fatalf("StartPunch #1: %v", err)
	}
	resp1, err := p1.Exchange(proto.PunchReq{Token: "t1"})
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
	resp2, err := p2.Exchange(proto.PunchReq{Token: "t2"})
	_ = p2.Close()
	if err != nil {
		t.Fatalf("Exchange #2 after half-open mux timeout: %v", err)
	}
	if !resp2.OK || resp2.HostKey != "ssh-ed25519 AAAA fresh" {
		t.Fatalf("Exchange #2 resp = %+v, want fresh OK", resp2)
	}
	if got := connNum.Load(); got != 2 {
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
func assertStreamEcho(t *testing.T, rw duplex, msg string) {
	t.Helper()
	if _, err := rw.Write([]byte(msg)); err != nil {
		t.Fatalf("stream.Write(%q): %v", msg, err)
	}
	buf := make([]byte, len(msg))
	done := make(chan error, 1)
	go func() {
		_, err := io.ReadFull(rw, buf)
		done <- err
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("stream.Read(%q): %v", msg, err)
		}
		if string(buf) != msg {
			t.Fatalf("stream echoed %q, want %q", buf, msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out reading echo for %q", msg)
	}
}

func TestSignalTimeoutPreservesLiveDialRelayStream(t *testing.T) {
	t.Parallel()
	echoCheck := assertStreamEcho

	t.Run("caller-deadline-during-ensureMux-keeps-stream", func(t *testing.T) {
		t.Parallel()
		hostSigner := testSigner(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		srvCfg := &ssh.ServerConfig{NoClientAuth: true}
		srvCfg.AddHostKey(hostSigner)

		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go ssh.DiscardRequests(reqs)
					for nc := range chans {
						switch nc.ChannelType() {
						case "direct-tcpip":
							ch, dreqs, err := nc.Accept()
							if err != nil {
								return
							}
							go ssh.DiscardRequests(dreqs)
							go func() {
								defer ch.Close()
								_, _ = io.Copy(ch, ch)
							}()
						case "session":
							// Hold NewSession so ensureMux waits past the caller's deadline.
							continue
						default:
							_ = nc.Reject(ssh.UnknownChannelType, "")
						}
					}
				}(c)
			}
		}()

		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(RelayClientConfig{
			Relay:      ln.Addr().String(),
			User:       "tunn",
			Target:     "gpu.tunn",
			Port:       "22",
			Signer:     testSigner(t),
			HostKey:    ssh.FixedHostKey(hostSigner.PublicKey()),
			HostKeyPin: ssh.FingerprintSHA256(hostSigner.PublicKey()),
			Pool:       pool,
		})

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()
		rc1 := pool.cached(c.key)
		echoCheck(t, rw, "before-mux-deadline\n")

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
		echoCheck(t, rw, "after-mux-deadline\n")
	})

	t.Run("caller-deadline-during-rpc-keeps-stream", func(t *testing.T) {
		t.Parallel()
		fr := startFakeRelay(t, proto.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA ok"}, func(c net.Conn) {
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
		echoCheck(t, rw, "before-rpc-deadline\n")

		// Relay op is unanswered on fr (answerRelay == false), so probeCtx's
		// short deadline expires during m.do.
		probeCtx, cancel := context.WithTimeout(t.Context(), 60*time.Millisecond)
		defer cancel()
		_, err = c.Relay(probeCtx, proto.RelayReq{Version: 1})
		if !errors.Is(err, errSessionAbandoned) {
			t.Fatalf("Relay err = %v, want errSessionAbandoned", err)
		}
		if pool.cached(c.key) != rc1 {
			t.Fatal("caller deadline during signal RPC evicted/dropped pooled rc")
		}
		echoCheck(t, rw, "after-rpc-deadline\n")

		// The shared mux and connection must still be healthy on the same TCP conn.
		p, err := c.StartPunch(t.Context())
		if err != nil {
			t.Fatalf("StartPunch: %v", err)
		}
		defer p.Close()
		if _, err := p.Exchange(proto.PunchReq{Token: "still-healthy"}); err != nil {
			t.Fatalf("Exchange after caller deadline: %v", err)
		}
		if got := proxy.connTotal(); got != 1 {
			t.Fatalf("relay connections = %d, want 1", got)
		}
	})

	t.Run("op-timeout-retires-active-rc-without-killing-stream", func(t *testing.T) {
		t.Parallel()

		hostSigner := testSigner(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		srvCfg := &ssh.ServerConfig{NoClientAuth: true}
		srvCfg.AddHostKey(hostSigner)

		var connNum atomic.Int32
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				n := connNum.Add(1)
				go func(c net.Conn, n int32) {
					defer c.Close()
					sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go ssh.DiscardRequests(reqs)
					for nc := range chans {
						switch nc.ChannelType() {
						case "direct-tcpip":
							ch, dreqs, err := nc.Accept()
							if err != nil {
								return
							}
							go ssh.DiscardRequests(dreqs)
							go func() {
								defer ch.Close()
								_, _ = io.Copy(ch, ch)
							}()
						case "session":
							ch, creqs, err := nc.Accept()
							if err != nil {
								return
							}
							go func() {
								defer ch.Close()
								for r := range creqs {
									if r.Type != "exec" {
										_ = r.Reply(false, nil)
										continue
									}
									_ = r.Reply(true, nil)
									fr := &fakeRelay{punch: proto.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA fresh"}}
									if n == 1 {
										fr.hangPunch.Store(true)
									}
									fr.serveSignal(ch)
									return
								}
							}()
						default:
							_ = nc.Reject(ssh.UnknownChannelType, "")
						}
					}
				}(c, n)
			}
		}()

		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(RelayClientConfig{
			Relay:        ln.Addr().String(),
			User:         "tunn",
			Target:       "gpu.tunn",
			Port:         "22",
			Signer:       testSigner(t),
			HostKey:      ssh.FixedHostKey(hostSigner.PublicKey()),
			HostKeyPin:   ssh.FingerprintSHA256(hostSigner.PublicKey()),
			Pool:         pool,
			punchTimeout: 100 * time.Millisecond,
		})

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		rc1 := pool.cached(c.key)
		echoCheck(t, rw, "before-op-timeout\n")

		// Punch on conn #1 hits punchTimeout while caller ctx is live: rc1 is
		// retired (NOT closed, because activeRefs == 1), and withRelay retries
		// on fresh conn #2 and succeeds.
		p, err := c.StartPunch(t.Context())
		if err != nil {
			t.Fatalf("StartPunch: %v", err)
		}
		defer p.Close()
		resp, err := p.Exchange(proto.PunchReq{Token: "retry-fresh"})
		if err != nil {
			t.Fatalf("Exchange after op timeout on active rc: %v", err)
		}
		if !resp.OK || resp.HostKey != "ssh-ed25519 AAAA fresh" {
			t.Fatalf("Exchange resp = %+v, want fresh OK", resp)
		}
		if got := connNum.Load(); got != 2 {
			t.Fatalf("connections = %d, want 2", got)
		}
		if rc2 := pool.cached(c.key); rc2 == nil || rc2 == rc1 {
			t.Fatalf("pool.cached = %p, want fresh connection distinct from rc1 (%p)", rc2, rc1)
		}

		// The live DialRelay stream on retired rc1 must still be alive!
		echoCheck(t, rw, "after-op-timeout\n")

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

		hostSigner := testSigner(t)
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })

		srvCfg := &ssh.ServerConfig{NoClientAuth: true}
		srvCfg.AddHostKey(hostSigner)

		var connNum atomic.Int32
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				n := connNum.Add(1)
				go func(c net.Conn, n int32) {
					defer c.Close()
					sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
					if err != nil {
						return
					}
					defer sc.Close()
					go ssh.DiscardRequests(reqs)
					for nc := range chans {
						switch nc.ChannelType() {
						case "direct-tcpip":
							ch, creqs, err := nc.Accept()
							if err != nil {
								return
							}
							go ssh.DiscardRequests(creqs)
							go func() {
								defer ch.Close()
								_, _ = io.Copy(ch, ch)
							}()
						case "session":
							ch, creqs, err := nc.Accept()
							if err != nil {
								return
							}
							go func() {
								defer ch.Close()
								for r := range creqs {
									if r.Type != "exec" {
										_ = r.Reply(false, nil)
										continue
									}
									_ = r.Reply(true, nil)
									fr := &fakeRelay{punch: proto.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA fresh"}}
									if n == 1 {
										fr.hangPunch.Store(true)
									}
									fr.serveSignal(ch)
									return
								}
							}()
						default:
							_ = nc.Reject(ssh.UnknownChannelType, "")
						}
					}
				}(c, n)
			}
		}()

		pool := &RelayPool{}
		t.Cleanup(func() { _ = pool.Close() })
		c := NewRelayClient(RelayClientConfig{
			Relay:        ln.Addr().String(),
			User:         "tunn",
			Target:       "gpu.tunn",
			Port:         "22",
			Signer:       testSigner(t),
			HostKey:      ssh.FixedHostKey(hostSigner.PublicKey()),
			HostKeyPin:   ssh.FingerprintSHA256(hostSigner.PublicKey()),
			Pool:         pool,
			punchTimeout: 120 * time.Millisecond,
		})

		rw, err := c.DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()
		echoCheck(t, rw, "before-concurrent-timeout\n")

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
				resp, err := p.Exchange(proto.PunchReq{Token: fmt.Sprintf("concurrent-%d", idx)})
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
		echoCheck(t, rw, "after-concurrent-timeout\n")
	})
}

// TestRelayExecCancelDuringNewSessionKeepsPoolAlive verifies that cancelling ctx
// while NewSession is blocked inside RelayExec returns context.Canceled
// promptly, closes any late-arriving session, and keeps the shared pooled
// connection (and any concurrent DialRelay stream on it) alive.
func TestRelayExecCancelDuringNewSessionKeepsPoolAlive(t *testing.T) {
	t.Parallel()
	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	chanOpened := make(chan struct{})
	releaseSess := make(chan struct{})
	lateClosed := make(chan struct{})
	testDone := make(chan struct{})
	t.Cleanup(func() { close(testDone) })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					switch nc.ChannelType() {
					case "direct-tcpip":
						ch, creqs, err := nc.Accept()
						if err != nil {
							return
						}
						go ssh.DiscardRequests(creqs)
						go func() {
							defer ch.Close()
							_, _ = io.Copy(ch, ch)
						}()
					case "session":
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
					default:
						_ = nc.Reject(ssh.UnknownChannelType, "")
					}
				}
			}(c)
		}
	}()

	pool := newTestPool(t)
	cfg := RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Target:  "gpu.tunn",
		Port:    "22",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}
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
			hostSigner := testSigner(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })

			srvCfg := &ssh.ServerConfig{NoClientAuth: true}
			srvCfg.AddHostKey(hostSigner)

			execSeen := make(chan struct{})
			var execCount atomic.Int32
			testDone := make(chan struct{})
			t.Cleanup(func() { close(testDone) })

			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go func(c net.Conn) {
						defer c.Close()
						sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
						if err != nil {
							return
						}
						defer sc.Close()
						go ssh.DiscardRequests(reqs)
						for nc := range chans {
							switch nc.ChannelType() {
							case "direct-tcpip":
								ch, creqs, err := nc.Accept()
								if err != nil {
									return
								}
								go ssh.DiscardRequests(creqs)
								go func() {
									defer ch.Close()
									_, _ = io.Copy(ch, ch)
								}()
							case "session":
								ch, creqs, err := nc.Accept()
								if err != nil {
									return
								}
								go func() {
									defer ch.Close()
									for r := range creqs {
										if r.Type != "exec" {
											_ = r.Reply(false, nil)
											continue
										}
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
										return
									}
								}()
							default:
								_ = nc.Reject(ssh.UnknownChannelType, "")
							}
						}
					}(c)
				}
			}()

			pool := newTestPool(t)
			cfg := RelayClientConfig{
				Relay:   ln.Addr().String(),
				User:    "tunn",
				Target:  "gpu.tunn",
				Port:    "22",
				Signer:  testSigner(t),
				HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
				Pool:    pool,
			}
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
				// Let RelayExec enter io.ReadAll(stdout) after Start returns.
				time.Sleep(30 * time.Millisecond)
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
			hostSigner := testSigner(t)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { ln.Close() })

			srvCfg := &ssh.ServerConfig{NoClientAuth: true}
			srvCfg.AddHostKey(hostSigner)

			testDone := make(chan struct{})
			t.Cleanup(func() { close(testDone) })

			var connNum atomic.Int32
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					n := connNum.Add(1)
					go func(c net.Conn, n int32) {
						defer c.Close()
						sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
						if err != nil {
							return
						}
						defer sc.Close()
						go ssh.DiscardRequests(reqs)
						for nc := range chans {
							if n != 2 && stallAt == "new_session" {
								// Stall NewSession forever on connections 1, 3, 4.
								continue
							}
							ch, creqs, err := nc.Accept()
							if err != nil {
								return
							}
							go func() {
								defer ch.Close()
								for r := range creqs {
									if r.Type != "exec" {
										_ = r.Reply(false, nil)
										continue
									}
									if n != 2 && stallAt == "start" {
										// Stall sess.Start forever on connections 1, 3, 4.
										<-testDone
										return
									}
									_ = r.Reply(true, nil)
									_, _ = ch.Write([]byte(`{"ok":true}` + "\n"))
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
									return
								}
							}()
						}
					}(c, n)
				}
			}()

			pool := &RelayPool{watchSetupTimeout: 80 * time.Millisecond}
			t.Cleanup(func() { _ = pool.Close() })
			cfg := RelayClientConfig{
				Relay:   ln.Addr().String(),
				User:    "tunn",
				Signer:  testSigner(t),
				HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
				Pool:    pool,
			}
			key := relayPoolKey(cfg)

			// Conn 1 stalls -> dropped -> retry dials conn 2 and succeeds.
			out, _, err := RoomInfoWithHostKey(t.Context(), cfg)
			if err != nil {
				t.Fatalf("RoomInfoWithHostKey err = %v, want success after retry", err)
			}
			if strings.TrimSpace(string(out)) != `{"ok":true}` {
				t.Fatalf("RoomInfoWithHostKey out = %q", out)
			}
			if connNum.Load() != 2 {
				t.Fatalf("connNum = %d, want 2", connNum.Load())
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
	clock := newFakeClock(time.Unix(1_700_000_000, 0))

	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	execInFlight := make(chan struct{})
	releaseExec := make(chan struct{})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							close(execInFlight)
							<-releaseExec
							_, _ = ch.Write([]byte(`{"room":"pinned"}` + "\n"))
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							return
						}
					}()
				}
			}(c)
		}
	}()

	pool := &RelayPool{
		idleTimeout:   20 * time.Millisecond,
		sweepInterval: 5 * time.Millisecond,
		now:           clock.Now,
	}
	t.Cleanup(func() { _ = pool.Close() })

	cfg := RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}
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

	// Advance past idleTimeout and run both periodic and explicit sweeps while
	// RoomInfoWithHostKey is executing.
	clock.Advance(1 * time.Minute)
	pool.sweep()
	time.Sleep(25 * time.Millisecond)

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

type halfOpenProxy struct {
	addr   string
	ln     net.Listener
	bh     atomic.Bool
	closed chan struct{}
	mu     sync.Mutex
	conns  []net.Conn
}

func startHalfOpenProxy(t *testing.T, upstream string) *halfOpenProxy {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &halfOpenProxy{
		addr:   ln.Addr().String(),
		ln:     ln,
		closed: make(chan struct{}),
	}
	t.Cleanup(func() {
		close(p.closed)
		_ = ln.Close()
		p.mu.Lock()
		for _, c := range p.conns {
			_ = c.Close()
		}
		p.mu.Unlock()
	})
	pump := func(dst, src net.Conn) {
		buf := make([]byte, 4096)
		for {
			n, err := src.Read(buf)
			if err != nil {
				return
			}
			if p.bh.Load() {
				// Stall without closing TCP (simulating a half-open / blackholed socket).
				<-p.closed
				return
			}
			if _, err := dst.Write(buf[:n]); err != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", upstream)
			if err != nil {
				_ = c.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, c, u)
			p.mu.Unlock()
			go pump(u, c)
			go pump(c, u)
		}
	}()
	return p
}

func (p *halfOpenProxy) blackhole() { p.bh.Store(true) }

// TestRelayExecCancelOnHalfOpenSocketUnblocksResetAndReturns proves that
// cancelling ctx while RelayExec is reading/waiting over a half-open socket
// returns context.Canceled immediately without blocking on SSH_MSG_CHANNEL_CLOSE
// or ch.pending, keeps the pooled entry on cancel, and releases activeRefs so
// RelayPool.Reset() can close the underlying connection promptly.
func TestRelayExecCancelOnHalfOpenSocketUnblocksResetAndReturns(t *testing.T) {
	t.Parallel()
	hostSigner := testSigner(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })

	srvCfg := &ssh.ServerConfig{NoClientAuth: true}
	srvCfg.AddHostKey(hostSigner)

	execStarted := make(chan struct{})
	var startOnce sync.Once
	testDone := make(chan struct{})
	t.Cleanup(func() { close(testDone) })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				sc, chans, reqs, err := ssh.NewServerConn(c, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					ch, creqs, err := nc.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range creqs {
							if r.Type != "exec" {
								_ = r.Reply(false, nil)
								continue
							}
							_ = r.Reply(true, nil)
							_, _ = ch.Write([]byte(`{"partial":`))
							startOnce.Do(func() { close(execStarted) })
							<-testDone
							return
						}
					}()
				}
			}(c)
		}
	}()

	proxy := startHalfOpenProxy(t, ln.Addr().String())
	pool := newTestPool(t)
	cfg := RelayClientConfig{
		Relay:   proxy.addr,
		User:    "tunn",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}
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
	// Let the exec reply + partial stdout cross the proxy into io.ReadAll(stdout).
	time.Sleep(30 * time.Millisecond)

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
