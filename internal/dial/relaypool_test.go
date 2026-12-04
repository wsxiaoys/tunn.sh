package dial

import (
	"context"
	"errors"
	"io"
	"net"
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
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := &RelayPool{}
	signer := testSigner(t)

	mk := func(target string) *RelayClient {
		return NewRelayClient(RelayClientConfig{
			Relay: proxy.addr, User: "tunn", Target: target, Port: "22",
			Signer: signer, HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
		})
	}
	a, b := mk("tunn.sh+gpu"), mk("tunn.sh+cpu")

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
	fr := startFakeRelay(t, proto.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}, func(net.Conn) {})
	fr.answerRelay.Store(true)
	pool := &RelayPool{}
	c := NewRelayClient(RelayClientConfig{
		Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22",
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

// TestRelayPoolSignalFallback: a relay that rejects the `signal` exec is
// remembered, and resolve/punch fall back to the single-shot sessions
// transparently.
func TestRelayPoolSignalFallback(t *testing.T) {
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	fr.noSignal.Store(true)
	pool := &RelayPool{}
	c := NewRelayClient(RelayClientConfig{
		Relay: fr.addr, Target: "tunn.sh+gpu", Port: "22",
		Signer: testSigner(t), HostKey: ssh.FixedHostKey(fr.pub), Pool: pool,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Resolve(ctx); err != nil {
		t.Fatalf("Resolve on a non-signal relay: %v", err)
	}
	p, err := c.StartPunch(ctx)
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	if _, err := p.Exchange(proto.PunchReq{Token: "t"}); err != nil {
		t.Fatalf("Exchange on a non-signal relay: %v", err)
	}
	// resolve + punch each opened a single-shot session (2 total).
	if got := fr.session.Load(); got < 2 {
		t.Fatalf("single-shot sessions = %d, want >= 2 (fallback did not run)", got)
	}
}

// TestRelayPoolResetDropsConnections: Reset severs every pooled connection, so
// the next operation dials fresh (the foreground-resume / network-switch path).
func TestRelayPoolResetDropsConnections(t *testing.T) {
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := &RelayPool{}
	c := NewRelayClient(RelayClientConfig{
		Relay: proxy.addr, Target: "tunn.sh+gpu", Port: "22",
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
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	pool := &RelayPool{}
	mk := func(s ssh.Signer, relay string) *RelayClient {
		return NewRelayClient(RelayClientConfig{
			Relay: relay, Target: "tunn.sh+gpu", Port: "22",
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
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := &RelayPool{}
	signer := testSigner(t)
	host, port, err := net.SplitHostPort(proxy.addr)
	if err != nil {
		t.Fatalf("split proxy addr %q: %v", proxy.addr, err)
	}

	mk := func(relay, user string) *RelayClient {
		return NewRelayClient(RelayClientConfig{
			Relay: relay, User: user, Target: "tunn.sh+gpu", Port: "22",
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
	fr := startFakeRelay(t, proto.PunchResp{OK: true}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := &RelayPool{}
	signer := testSigner(t)

	var wg sync.WaitGroup
	var dialed atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			c := NewRelayClient(RelayClientConfig{
				Relay: proxy.addr, Target: "tunn.sh+gpu", Port: "22",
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
							_, _ = ch.Write([]byte("{\"room\":\"r1\",\"self\":\"a\",\"nodes\":[{\"name\":\"gpu\",\"online\":true}]}\n"))
							// Keep stream open until client cancels.
							_, _ = io.Copy(io.Discard, ch)
							return
						}
					}()
				}
			}(c)
		}
	}()

	pool := &RelayPool{}
	t.Cleanup(pool.Reset)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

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
// longer than relayPoolIdle, and that subsequent lines still arrive.
func TestRoomWatchSurvivesIdleReap(t *testing.T) {
	orig := relayPoolIdle
	relayPoolIdle = 40 * time.Millisecond
	t.Cleanup(func() { relayPoolIdle = orig })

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

	pool := &RelayPool{}
	t.Cleanup(pool.Reset)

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

	// Stay quiet well past relayPoolIdle, then trigger the idle reaper.
	time.Sleep(160 * time.Millisecond)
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

	// Once the watch ends, an idle sweep reaps the connection normally.
	time.Sleep(60 * time.Millisecond)
	pool.sweep()
	if rc := pool.cached(poolKey); rc != nil {
		t.Fatal("pooled connection was not reaped after RoomWatch ended")
	}
}

// TestRoomWatchCleanServerCloseReturnsEOF verifies that a graceful server-side
// stream end (exit status 0) while ctx is still live returns io.ErrUnexpectedEOF
// so callers know to reconnect rather than treating it as a silent success.
func TestRoomWatchCleanServerCloseReturnsEOF(t *testing.T) {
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

	pool := &RelayPool{}
	t.Cleanup(pool.Reset)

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
// the transport timeout.
func TestRoomWatchCancelDuringSessionSetup(t *testing.T) {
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
				// Deliberately never Accept/Reject incoming channels so the
				// client's NewSession blocks until the connection is closed.
				for range chans {
				}
			}(c)
		}
	}()

	pool := &RelayPool{}
	t.Cleanup(pool.Reset)

	cfg := RelayClientConfig{
		Relay:   ln.Addr().String(),
		User:    "tunn",
		Signer:  testSigner(t),
		HostKey: ssh.FixedHostKey(hostSigner.PublicKey()),
		Pool:    pool,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		done <- RoomWatch(ctx, cfg, nil)
	}()

	// Wait until the pooled SSH connection exists, proving dialRelayClient
	// finished and RoomWatch has reached NewSession.
	key := relayPoolKey(cfg)
	deadline := time.Now().Add(2 * time.Second)
	for pool.cached(key) == nil {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for pooled connection")
		}
		time.Sleep(5 * time.Millisecond)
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
}
