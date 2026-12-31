package relayssh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/linktest"
)

// ── transport unit tests ────────────────────────────────────────────────────

// TestRelayClientPunch: the in-process transport opens the punch session and
// round-trips one PunchReq/PunchResp over it.
func TestRelayClientPunch(t *testing.T) {
	t.Parallel()
	want := link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test", Candidates: []link.Candidate{{Type: "host", Host: "10.0.0.2", Port: 22}}}
	fr := startFakeRelay(t, want, func(net.Conn) {})

	pch, err := fr.client(t, nil).StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer pch.Close()
	got, err := pch.Exchange(link.PunchReq{Token: "tok", Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: 5000}}})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !got.OK || got.HostKey != want.HostKey || len(got.Candidates) != 1 || got.Candidates[0].Host != "10.0.0.2" {
		t.Fatalf("punch resp = %+v, want %+v", got, want)
	}
}

// TestRelayClientDialRelay: the in-process transport opens a direct-tcpip
// channel to the target and the stream is a byte pipe with a half-close.
func TestRelayClientDialRelay(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)

	rw, err := fr.client(t, nil).DialRelay(context.Background())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()
	if _, err := rw.Write([]byte("ping\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := rw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	got, err := io.ReadAll(rw)
	if err != nil && err != io.EOF {
		t.Fatalf("read: %v", err)
	}
	if !strings.Contains(string(got), "SSH-2.0-fake") || !strings.Contains(string(got), "ping\n") {
		t.Fatalf("relay stream = %q", got)
	}
	if fr.opened.Load() != 1 {
		t.Fatalf("direct-tcpip opens = %d, want 1", fr.opened.Load())
	}
}

// TestRelayClientRejectsWrongHostKey: a relay whose host key does not match the
// pinned callback is refused; the handshake failure surfaces from Exchange.
func TestRelayClientRejectsWrongHostKey(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	otherSigner, err := ssh.NewSignerFromKey(linktest.TestHostKey(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg := fr.cfg(t, nil)
	cfg.HostKey = ssh.FixedHostKey(otherSigner.PublicKey())
	cfg.HostKeyPin = ssh.FingerprintSHA256(otherSigner.PublicKey())
	pch, err := NewRelayClient(cfg).StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch must not wait for the handshake: %v", err)
	}
	defer pch.Close()
	if _, err := pch.Exchange(link.PunchReq{Token: "t"}); err == nil {
		t.Fatal("Exchange accepted a relay with the wrong host key")
	}
}

// ── async StartPunch (overlap the relay handshake with the STUN gather) ──────

// TestRelayClientStartPunchAsyncOverlap: StartPunch must return before the relay
// handshake finishes, dialing in the background while the proxy gate holds it.
func TestRelayClientStartPunchAsyncOverlap(t *testing.T) {
	t.Parallel()
	want := link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}
	fr := startFakeRelay(t, want, func(net.Conn) {})
	proxy := startGatedProxy(t, fr.addr)

	pch, err := fr.clientAt(t, proxy.addr, nil).StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer pch.Close()
	ap := pch.(*asyncPunch)
	select {
	case <-ap.ready:
		t.Fatal("StartPunch setup finished while proxy gate was still closed")
	default:
	}

	waitClosed(t, proxy.accepted, 3*time.Second, "StartPunch background dial")
	proxy.release()
	waitClosed(t, ap.ready, 5*time.Second, "background handshake completion after gate opened")

	got, err := pch.Exchange(link.PunchReq{Token: "tok"})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !got.OK || got.HostKey != want.HostKey {
		t.Fatalf("punch resp = %+v, want %+v", got, want)
	}
}

// TestRelayClientStartPunchAsyncErrorPropagation: a background setup failure
// surfaces from Exchange without deadlocking, and Close on the failed handle is clean.
func TestRelayClientStartPunchAsyncErrorPropagation(t *testing.T) {
	t.Parallel()
	c := NewRelayClient(RelayClientConfig{Relay: deadPort(t), Target: "gpu.tunn", Port: "22", Signer: testSigner(t), Pool: newTestPool(t)})
	pch, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch must not wait for the dial: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := pch.Exchange(link.PunchReq{Token: "t"})
		done <- err
	}()
	if err := waitChan(t, done, relaySetupTimeout+3*time.Second, "Exchange on failed setup"); err == nil {
		t.Fatal("Exchange succeeded against an unreachable relay")
	}
	if err := pch.Close(); err != nil {
		t.Fatalf("Close after a failed setup: %v", err)
	}
}

// TestRelayClientStartPunchEarlyClose: Close before the handshake completes
// cancels setup cleanly with zero relay sessions, and the shared client survives.
func TestRelayClientStartPunchEarlyClose(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}, func(net.Conn) {})
	proxy := startGatedProxy(t, fr.addr)
	c := fr.clientAt(t, proxy.addr, nil)

	pch, err := c.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	if err := pch.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_, _ = pch.Exchange(link.PunchReq{Token: "t"})
		close(done)
	}()
	waitClosed(t, done, relaySetupTimeout+3*time.Second, "Exchange on early-closed punch")

	proxy.release()
	waitClosed(t, pch.(*asyncPunch).ready, 5*time.Second, "abandoned StartPunch background setup")
	if n := fr.session.Load(); n != 0 {
		t.Fatalf("an early-closed StartPunch opened %d relay session(s), want 0", n)
	}
	if got := mustPunch(t, c, "t2"); !got.OK {
		t.Fatalf("punch resp = %+v, want OK", got)
	}
}

// TestRelayClientAbandonedSignalingKeepsSharedStream: abandoning a signaling
// request must not take down the shared connection or its live fallback stream.
func TestRelayClientAbandonedSignalingKeepsSharedStream(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
	c := fr.client(t, nil)

	rw, err := c.DialRelay(context.Background())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()

	sctx, scancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := c.Relay(sctx, link.RelayReq{Version: 1})
		done <- err
	}()
	waitChan(t, fr.signalReqSeen, 5*time.Second, "signaling request to reach relay")
	scancel()
	if err := <-done; !errors.Is(err, errSessionAbandoned) {
		t.Fatalf("Relay on an abandoned session: err = %v, want %v", err, errSessionAbandoned)
	}

	if _, err := rw.Write([]byte("hello\n")); err != nil {
		t.Fatalf("write to the live stream after the abandonment: %v", err)
	}
	const want = "SSH-2.0-fake\r\n" + "hello\n"
	got := make(chan string, 1)
	go func() {
		b, _ := io.ReadAll(io.LimitReader(rw, int64(len(want))))
		got <- string(b)
	}()
	if s := waitChan(t, got, 5*time.Second, "live stream echo after abandonment"); s != want {
		t.Fatalf("live stream = %q, want %q", s, want)
	}
}

// TestSetupAbandonedStepKeepsSharedConnection: a setup step cut short by caller
// ctx cancellation is an abandoned request and must keep the shared connection.
func TestSetupAbandonedStepKeepsSharedConnection(t *testing.T) {
	t.Parallel()
	pool := newTestPool(t)
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
	c := fr.client(t, pool)
	rc, err := c.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	entered := make(chan struct{})
	release := make(chan struct{})
	go func() {
		<-entered
		cancel()
	}()
	_, err = setup(c, ctx, rc, func() (struct{}, error) {
		close(entered)
		<-release
		return struct{}{}, nil
	})
	close(release)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("setup on an abandoned step: err = %v, want context.Canceled", err)
	}
	if pool.cached(c.key) != rc {
		t.Fatal("an abandoned setup step dropped the shared connection")
	}
}

// TestSetupTimeoutRetiresSharedConnection: when setup()'s own bound expires
// while caller ctx is live, setup wraps the error with errRelayConnStalled (so
// relayConnDead is true) and retires a pinned rc without hard-dropping it.
func TestSetupTimeoutRetiresSharedConnection(t *testing.T) {
	t.Parallel()
	pool := newTestPoolWith(t, func(p *RelayPool) { p.setupTimeout = 80 * time.Millisecond })
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
	c := fr.client(t, pool)
	rc, err := c.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	rc.acquire()
	defer rc.release()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	assertStalledTimeout := func(label string, err error) {
		t.Helper()
		if !errors.Is(err, errRelayConnStalled) || !errors.Is(err, context.DeadlineExceeded) || !relayConnDead(err) {
			t.Fatalf("%s err = %v, want stalled + deadline exceeded + relayConnDead", label, err)
		}
	}

	_, err = setup(c, context.Background(), rc, func() (struct{}, error) {
		<-release
		return struct{}{}, nil
	})
	assertStalledTimeout("setup(rc)", err)

	retired, refs, closed := rcState(rc)
	if !retired || refs != 1 || closed {
		t.Fatalf("rc state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
	}
	if pool.cached(c.key) == rc {
		t.Fatal("setup timeout left the retired connection cached in the pool")
	}

	_, nilErr := setup(c, context.Background(), nil, func() (struct{}, error) {
		<-release
		return struct{}{}, nil
	})
	assertStalledTimeout("setup(nil)", nilErr)
}

// TestSetupCanceledCtxRaceClosesAsyncAndPreservesConn verifies that when fn
// completes simultaneously with caller ctx cancellation, setup returns
// context.Canceled without leaking or blocking on Close(), and never retires or
// drops the shared pooled connection even when fn returned a dead-conn error.
func TestSetupCanceledCtxRaceClosesAsyncAndPreservesConn(t *testing.T) {
	t.Parallel()

	t.Run("closes_closer_async_on_cancel", func(t *testing.T) {
		t.Parallel()
		pool := newTestPool(t)
		fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
		c := fr.client(t, pool)
		rc, err := c.connect(context.Background())
		if err != nil {
			t.Fatalf("connect: %v", err)
		}
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })

		for range 20 {
			ctx, cancel := context.WithCancel(context.Background())
			cl := &blockingTestCloser{started: make(chan struct{}), release: release}
			done := make(chan error, 1)
			go func() {
				v, err := setup(c, ctx, rc, func() (*blockingTestCloser, error) {
					cancel()
					return cl, nil
				})
				if v != nil {
					done <- fmt.Errorf("unexpected non-nil closer returned on canceled ctx")
					return
				}
				done <- err
			}()
			err := waitChan(t, done, 2*time.Second, "setup canceled race past blocking Close")
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("setup err = %v, want context.Canceled", err)
			}
			waitClosed(t, cl.started, 2*time.Second, "async closeIfCloser invocation")
		}
		if pool.cached(c.key) != rc {
			t.Fatal("canceled setup race evicted the shared connection")
		}
		if retired, _, closed := rcState(rc); retired || closed {
			t.Fatalf("rc state = (retired=%v, closed=%v), want (false, false)", retired, closed)
		}
	})

	t.Run("dead_conn_err_on_canceled_ctx_preserves_conn", func(t *testing.T) {
		t.Parallel()
		pool := newTestPool(t)
		fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
		c := fr.client(t, pool)
		rc, err := c.connect(context.Background())
		if err != nil {
			t.Fatalf("connect: %v", err)
		}

		for range 20 {
			ctx, cancel := context.WithCancel(context.Background())
			_, err := setup(c, ctx, rc, func() (struct{}, error) {
				cancel()
				return struct{}{}, io.EOF
			})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("setup err = %v, want context.Canceled", err)
			}
		}
		if pool.cached(c.key) != rc {
			t.Fatal("dead-conn error racing with canceled ctx evicted the shared connection")
		}
		if retired, _, closed := rcState(rc); retired || closed {
			t.Fatalf("rc state = (retired=%v, closed=%v), want (false, false)", retired, closed)
		}
	})
}

// TestSetupConnErrorRetiresWithoutDroppingActiveSibling verifies that a
// connection-level setup error retires rc (activeRefs-aware) rather than
// hard-dropping an active sibling stream pinned on the same pooled connection.
func TestSetupConnErrorRetiresWithoutDroppingActiveSibling(t *testing.T) {
	t.Parallel()
	pool := newTestPool(t)
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
	c := fr.client(t, pool)
	rc, err := c.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	rc.acquire()
	_, err = setup(c, context.Background(), rc, func() (struct{}, error) {
		return struct{}{}, io.EOF
	})
	if !errors.Is(err, io.EOF) {
		t.Fatalf("setup err = %v, want io.EOF", err)
	}
	if pool.cached(c.key) == rc {
		t.Fatal("setup connection error left rc cached in pool")
	}
	if retired, refs, closed := rcState(rc); !retired || refs != 1 || closed {
		t.Fatalf("rc state after setup conn error = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
	}

	rc.release()
	if retired, refs, closed := rcState(rc); !retired || refs != 0 || !closed {
		t.Fatalf("rc state after sibling release = (retired=%v, activeRefs=%d, closed=%v), want (true, 0, true)", retired, refs, closed)
	}
}

// TestPooledWatchSetupTimeoutWrapsStalledAndUsesWatchBudget verifies that
// pooledWatchSetup uses effectiveWatchSetupTimeout (distinct from
// effectiveSetupTimeout), wraps timeout in errRelayConnStalled +
// context.DeadlineExceeded, and retires a pinned rc without hard-dropping it.
func TestPooledWatchSetupTimeoutWrapsStalledAndUsesWatchBudget(t *testing.T) {
	t.Parallel()
	pool := newTestPoolWith(t, func(p *RelayPool) {
		p.setupTimeout = 5 * time.Second
		p.watchSetupTimeout = 60 * time.Millisecond
	})
	fr := startFakeRelay(t, link.PunchResp{}, relayBannerBackend)
	c := fr.client(t, pool)
	rc, err := c.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	rc.acquire()
	defer rc.release()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })

	start := time.Now()
	_, err = pooledWatchSetup(context.Background(), pool, rc, func() (struct{}, error) {
		<-release
		return struct{}{}, nil
	})
	elapsed := time.Since(start)
	if !errors.Is(err, errRelayConnStalled) || !errors.Is(err, context.DeadlineExceeded) || !relayConnDead(err) {
		t.Fatalf("pooledWatchSetup err = %v, want stalled + deadline exceeded + relayConnDead", err)
	}
	if elapsed > 2*time.Second {
		t.Fatalf("pooledWatchSetup took %v, want ~60ms watchSetupTimeout (not 5s setupTimeout)", elapsed)
	}
	if retired, refs, closed := rcState(rc); !retired || refs != 1 || closed {
		t.Fatalf("rc state = (retired=%v, activeRefs=%d, closed=%v), want (true, 1, false)", retired, refs, closed)
	}
	if pool.cached(c.key) == rc {
		t.Fatal("pooledWatchSetup timeout left retired rc cached in pool")
	}
}

// TestRelayClientAbandonedPunchKeepsSharedConnection: canceling a punch while
// waiting for the response unblocks promptly and keeps the shared connection.
func TestRelayClientAbandonedPunchKeepsSharedConnection(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, relayBannerBackend)
	fr.hangPunch.Store(true)
	pool := newTestPool(t)
	c := fr.client(t, pool)

	rc, err := c.connect(context.Background())
	if err != nil {
		t.Fatalf("connect: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		p, err := c.StartPunch(ctx)
		if err != nil {
			done <- err
			return
		}
		_, err = p.Exchange(link.PunchReq{Token: "t"})
		done <- err
	}()

	waitChan(t, fr.signalReqSeen, 5*time.Second, "punch request to reach relay")
	cancel()
	if err := waitChan(t, done, 5*time.Second, "canceled punchSession unblock"); !errors.Is(err, errSessionAbandoned) {
		t.Fatalf("punch on an abandoned session: err = %v, want %v", err, errSessionAbandoned)
	}
	if pool.cached(c.key) != rc {
		t.Fatal("an abandoned punch session dropped the shared connection")
	}
}

// ── end-to-end Run tests through the in-process transport ────────────────────

// TestRunInProcess exercises dial.Dial with the embedded in-process
// RelayClient: when the node candidate is reachable, the direct QUIC link wins
// with zero relay channels opened (pinned by HeadStart behaviour rather than
// wall clock so host CPU contention cannot flake the test); when the candidate
// is unreachable, the relay fallback opens a channel and delivers the banner
// plus echoed bytes.
func TestRunInProcess(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		directWin bool
		headStart time.Duration
	}{
		{"direct_wins", true, 3 * time.Second},
		{"relay_fallback", false, 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			node := linktest.StartTestNode(t, linktest.TestHostKey(t), "", linktest.EchoBackend)
			candPort := 1
			if tc.directWin {
				candPort = node.Port
			}
			resp := link.PunchResp{
				OK:         true,
				HostKey:    node.HostKeyLine,
				Candidates: []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: candPort}},
			}
			fr := startFakeRelay(t, resp, relayBannerBackend)

			ctx := context.Background()
			if !tc.directWin {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
			}
			conn, err := dial.Dial(ctx, dial.Config{
				Relay: fr.addr, Target: "gpu.tunn", Port: "22", StunPrimary: "off",
				Log: io.Discard, HeadStart: tc.headStart, RelayTransport: fr.client(t, nil),
			})
			if err != nil {
				t.Fatalf("Dial: %v", err)
			}
			defer conn.Close()
			go func() {
				_, _ = io.WriteString(conn, "hello\n")
				if cw, ok := conn.(interface{ CloseWrite() error }); ok {
					_ = cw.CloseWrite()
				}
			}()
			var out strings.Builder
			if _, err := io.Copy(&out, conn); err != nil {
				t.Fatalf("Copy: %v", err)
			}
			if tc.directWin {
				if out.String() != "hello\n" {
					t.Fatalf("echo = %q, want %q", out.String(), "hello\n")
				}
				if n := fr.opened.Load(); n != 0 {
					t.Errorf("the relay fallback opened %d channel(s) on a direct link", n)
				}
			} else {
				if !strings.Contains(out.String(), "SSH-2.0-fake") || !strings.Contains(out.String(), "hello\n") {
					t.Fatalf("relay output = %q", out.String())
				}
				if fr.opened.Load() < 1 {
					t.Error("the relay fallback did not open a channel")
				}
			}
		})
	}
}

// ── connection-rebuild tests (the network-change recovery the GUI needs) ─────

// TestRelayClientRebuildsDeadConn: a network blip kills the cached relay
// connection, and the next StartPunch must drop the dead client, re-dial and succeed.
func TestRelayClientRebuildsDeadConn(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA test"}, func(net.Conn) {})
	proxy := startKillableProxy(t, fr.addr)
	pool := newTestPool(t)
	c := fr.clientAt(t, proxy.addr, pool)

	mustPunch(t, c, "t1")
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay connections after the first punch = %d, want 1", got)
	}

	rc := pool.cached(c.key)
	if rc == nil {
		t.Fatal("expected cached relayConn after first punch")
	}
	clientDead := make(chan struct{})
	go func() {
		_ = rc.client.Wait()
		close(clientDead)
	}()
	proxy.killAll()
	waitClosed(t, clientDead, 5*time.Second, "cached ssh.Client to observe killed proxy connection")

	done := make(chan error, 1)
	go func() {
		p2, err := c.StartPunch(context.Background())
		if err == nil {
			_, err = p2.Exchange(link.PunchReq{Token: "t2"})
			if p2 != nil {
				_ = p2.Close()
			}
		}
		done <- err
	}()
	if err := waitChan(t, done, 10*time.Second, "StartPunch after dead relay connection"); err != nil {
		t.Fatalf("StartPunch after the relay connection died: %v (relay connections opened = %d)", err, proxy.connTotal())
	}
	if got := proxy.connTotal(); got < 2 {
		t.Fatalf("relay connections opened = %d, want a fresh re-dial", got)
	}
}

// TestRelayClientRefusalKeepsConn: a relay-level refusal (*ssh.OpenChannelError)
// is not a dead connection, so it must leave the shared connection in place.
func TestRelayClientRefusalKeepsConn(t *testing.T) {
	t.Parallel()
	fr := startFakeRelay(t, link.PunchResp{OK: true}, func(net.Conn) {})
	fr.refuseDirect.Store(true)
	proxy := startKillableProxy(t, fr.addr)
	c := fr.clientAt(t, proxy.addr, nil)

	mustPunch(t, c, "t1")
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay connections after the punch = %d, want 1", got)
	}

	for range 3 {
		_, err := c.DialRelay(context.Background())
		if err == nil {
			t.Fatal("DialRelay accepted a channel the relay refused")
		}
		var oce *ssh.OpenChannelError
		if !errors.As(err, &oce) {
			t.Fatalf("DialRelay error = %v (%T), want *ssh.OpenChannelError", err, err)
		}
	}
	if got := proxy.connTotal(); got != 1 {
		t.Fatalf("relay connections opened = %d, want 1 (a relay-level refusal must not invalidate)", got)
	}
}

type trackingCloser struct {
	closed chan struct{}
	once   sync.Once
}

func (c *trackingCloser) Close() error {
	c.once.Do(func() { close(c.closed) })
	return nil
}

// TestSetupClosesLateCloser verifies that if fn completes with a valid
// io.Closer after the caller's context is cancelled or times out, setup closes it.
func TestSetupClosesLateCloser(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		wantErr error
	}{
		{"cancel", 0, context.Canceled},
		{"timeout", 20 * time.Millisecond, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := NewRelayClient(RelayClientConfig{Relay: "127.0.0.1:1", Target: "gpu.tunn", Port: "22", Pool: newTestPool(t)})

			var (
				ctx    context.Context
				cancel context.CancelFunc
			)
			entered := make(chan struct{})
			if tc.timeout == 0 {
				ctx, cancel = context.WithCancel(context.Background())
				go func() {
					<-entered
					cancel()
				}()
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), tc.timeout)
			}
			defer cancel()

			release := make(chan struct{})
			closer := &trackingCloser{closed: make(chan struct{})}
			v, err := setup(c, ctx, nil, func() (*trackingCloser, error) {
				close(entered)
				<-release
				return closer, nil
			})
			if !errors.Is(err, tc.wantErr) || v != nil {
				t.Fatalf("setup = (%v, %v), want (nil, %v)", v, err, tc.wantErr)
			}
			close(release)
			waitClosed(t, closer.closed, 2*time.Second, "late-completing closer after setup "+tc.name)
		})
	}
}

// TestRelayConnDead verifies relayConnDead classifies dead connections via
// typed errors rather than English substring matching.
func TestRelayConnDead(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"eof", io.EOF, true},
		{"wrapped_eof", fmt.Errorf("read: %w", io.EOF), true},
		{"unexpected_eof", io.ErrUnexpectedEOF, true},
		{"net_closed", net.ErrClosed, true},
		{"wrapped_net_closed", fmt.Errorf("write: %w", net.ErrClosed), true},
		{"epipe", syscall.EPIPE, true},
		{"wrapped_epipe", fmt.Errorf("write: %w", syscall.EPIPE), true},
		{"econnreset", syscall.ECONNRESET, true},
		{"wrapped_econnreset", fmt.Errorf("read: %w", syscall.ECONNRESET), true},
		{"econnaborted", syscall.ECONNABORTED, true},
		{"enotconn", syscall.ENOTCONN, true},
		{"wrapped_enotconn", fmt.Errorf("read: %w", syscall.ENOTCONN), true},
		{"net_op_error", &net.OpError{Op: "read", Net: "tcp", Err: syscall.ECONNRESET}, true},
		{"abandoned_session", errSessionAbandoned, false},
		{"abandoned_wrapping_closed", fmt.Errorf("%w: %v", errSessionAbandoned, net.ErrClosed), false},
		{"stalled_conn", errRelayConnStalled, true},
		{"stalled_wrapping_deadline", fmt.Errorf("%w: %w", errRelayConnStalled, context.DeadlineExceeded), true},
		{"open_channel_refusal", &ssh.OpenChannelError{Reason: ssh.Prohibited, Message: "offline"}, false},
		{"signal_refusal", link.NewSignalError(link.ErrCodeOffline, "gpu is offline"), false},
		{"plain_string_broken_pipe", errors.New("broken pipe"), false},
		{"plain_string_conn_reset", errors.New("connection reset by peer"), false},
		{"plain_string_closed_conn", errors.New("use of closed network connection"), false},
	} {
		if got := relayConnDead(tc.err); got != tc.want {
			t.Errorf("relayConnDead(%s: %v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

// TestChannelPipeSetDeadline verifies that channelPipe (via transportConn)
// enforces SetDeadline on a stalled ssh.Channel Read and disarms cleanly on zero.
func TestChannelPipeSetDeadline(t *testing.T) {
	t.Parallel()
	dialWithClock := func(t *testing.T, direct func(net.Conn)) (*transportConn, *linktest.FakeClock) {
		t.Helper()
		fr := startFakeRelay(t, link.PunchResp{}, direct)
		rw, err := fr.client(t, nil).DialRelay(t.Context())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		t.Cleanup(func() { _ = rw.Close() })
		clock := linktest.NewFakeClock(time.Unix(1_700_000_000, 0))
		cp := rw.(*channelPipe)
		cp.now = clock.Now
		cp.afterFunc = clock.AfterFunc
		return newTransportConn(rw), clock
	}

	t.Run("unblocks-stalled-read", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		tc, clock := dialWithClock(t, func(c net.Conn) {
			defer c.Close()
			<-release
		})
		if err := tc.SetDeadline(clock.Now().Add(60 * time.Millisecond)); err != nil {
			t.Fatalf("SetDeadline: %v", err)
		}
		done := make(chan error, 1)
		go func() {
			_, err := tc.Read(make([]byte, 16))
			done <- err
		}()
		clock.Advance(59 * time.Millisecond)
		select {
		case err := <-done:
			t.Fatalf("Read unblocked before 60ms deadline elapsed: %v", err)
		default:
		}
		clock.Advance(1 * time.Millisecond)
		if err := waitChan(t, done, 2*time.Second, "stalled channelPipe Read deadline"); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded", err)
		}
	})

	t.Run("zero-disarms-deadline", func(t *testing.T) {
		t.Parallel()
		sendData := make(chan struct{})
		tc, clock := dialWithClock(t, func(c net.Conn) {
			defer c.Close()
			<-sendData
			_, _ = c.Write([]byte("hello\n"))
		})
		if err := tc.SetDeadline(clock.Now().Add(60 * time.Millisecond)); err != nil {
			t.Fatalf("SetDeadline(arm): %v", err)
		}
		if err := tc.SetDeadline(time.Time{}); err != nil {
			t.Fatalf("SetDeadline(zero): %v", err)
		}
		clock.Advance(150 * time.Millisecond)
		close(sendData)

		buf := make([]byte, len("hello\n"))
		if _, err := io.ReadFull(tc, buf); err != nil {
			t.Fatalf("Read after disarmed deadline: %v", err)
		}
		if string(buf) != "hello\n" {
			t.Fatalf("Read = %q, want %q", buf, "hello\n")
		}
	})
}

// blackholeSSHChannel stands in for an ssh.Channel riding a blackholed TCP
// socket: Read, Write, and Close all block until test cleanup closes release.
type blackholeSSHChannel struct {
	readEntered, writeEntered, closeEntered, release chan struct{}
	readOnce, writeOnce, closeOnce                   sync.Once
}

func newBlackholeSSHChannel(t *testing.T) *blackholeSSHChannel {
	t.Helper()
	ch := &blackholeSSHChannel{
		readEntered:  make(chan struct{}),
		writeEntered: make(chan struct{}),
		closeEntered: make(chan struct{}),
		release:      make(chan struct{}),
	}
	t.Cleanup(func() { close(ch.release) })
	return ch
}

func (c *blackholeSSHChannel) Read([]byte) (int, error) {
	c.readOnce.Do(func() { close(c.readEntered) })
	<-c.release
	return 0, io.EOF
}
func (c *blackholeSSHChannel) Write([]byte) (int, error) {
	c.writeOnce.Do(func() { close(c.writeEntered) })
	<-c.release
	return 0, io.EOF
}
func (c *blackholeSSHChannel) Close() error {
	c.closeOnce.Do(func() { close(c.closeEntered) })
	<-c.release
	return nil
}
func (c *blackholeSSHChannel) CloseWrite() error                              { return nil }
func (c *blackholeSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return false, nil }
func (c *blackholeSSHChannel) Stderr() io.ReadWriter                          { return nil }

func startBlockedPipeRW(t *testing.T, p *channelPipe, ch *blackholeSSHChannel, writeBuf []byte) (<-chan error, <-chan error) {
	t.Helper()
	readErrCh := make(chan error, 1)
	go func() {
		_, err := p.Read(make([]byte, 16))
		readErrCh <- err
	}()
	writeErrCh := make(chan error, 1)
	go func() {
		_, err := p.Write(writeBuf)
		writeErrCh <- err
	}()
	waitClosed(t, ch.readEntered, 2*time.Second, "channel Read entered")
	waitClosed(t, ch.writeEntered, 2*time.Second, "channel Write entered")
	return readErrCh, writeErrCh
}

// TestChannelPipeBlackholeCloseUnblocksReadWrite verifies that Close on a
// channelPipe wrapping a blackholed ssh.Channel returns immediately, invokes
// onClose once, and unblocks concurrent Read/Write with net.ErrClosed.
func TestChannelPipeBlackholeCloseUnblocksReadWrite(t *testing.T) {
	t.Parallel()
	ch := newBlackholeSSHChannel(t)
	var onCloseCalls atomic.Int32
	p := newChannelPipe(ch, func() { onCloseCalls.Add(1) })

	writeBuf := []byte("hello-blackhole")
	readErrCh, writeErrCh := startBlockedPipeRW(t, p, ch, writeBuf)

	closeDone := make(chan error, 1)
	go func() { closeDone <- p.Close() }()
	if err := waitChan(t, closeDone, 2*time.Second, "Close on blackholed ssh.Channel"); err != nil {
		t.Fatalf("Close err = %v, want nil", err)
	}
	if err := p.Close(); err != nil {
		t.Fatalf("second Close err = %v, want nil", err)
	}
	if got := onCloseCalls.Load(); got != 1 {
		t.Fatalf("onClose calls = %d, want 1", got)
	}

	if err := waitChan(t, readErrCh, 2*time.Second, "Read unblock after Close"); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Read err = %v, want net.ErrClosed", err)
	}
	if err := waitChan(t, writeErrCh, 2*time.Second, "Write unblock after Close"); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("Write err = %v, want net.ErrClosed", err)
	}
	// Mutate caller's write buffer immediately after Write returns to verify
	// no data race with the still-blocked p.ch.Write goroutine under -race.
	writeBuf[0] = 'X'

	waitClosed(t, ch.closeEntered, 2*time.Second, "underlying channel Close async invocation")
	if err := p.CloseWrite(); !errors.Is(err, net.ErrClosed) {
		t.Fatalf("CloseWrite after Close = %v, want net.ErrClosed", err)
	}
}

// TestChannelPipeBlackholeSetDeadlineUnblocksReadWrite verifies SetDeadline
// immediately unblocks concurrent Read and Write with os.ErrDeadlineExceeded
// even when ch.Read, ch.Write, and ch.Close are all blocked.
func TestChannelPipeBlackholeSetDeadlineUnblocksReadWrite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		deadline func() time.Time
	}{
		{"timer-expiry", func() time.Time { return time.Now().Add(30 * time.Millisecond) }},
		{"past-deadline", func() time.Time { return time.Now().Add(-time.Second) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ch := newBlackholeSSHChannel(t)
			p := newChannelPipe(ch, nil)
			readErrCh, writeErrCh := startBlockedPipeRW(t, p, ch, []byte("hello"))

			if err := p.SetDeadline(tc.deadline()); err != nil {
				t.Fatalf("SetDeadline: %v", err)
			}
			if err := waitChan(t, readErrCh, 2*time.Second, "Read unblock on SetDeadline"); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded", err)
			}
			if err := waitChan(t, writeErrCh, 2*time.Second, "Write unblock on SetDeadline"); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Write err = %v, want os.ErrDeadlineExceeded", err)
			}
			if err := p.CloseWrite(); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("CloseWrite after deadline = %v, want os.ErrDeadlineExceeded", err)
			}
		})
	}
}

type blackholeCloseWriteSSHChannel struct {
	*blackholeSSHChannel
	closeWriteEntered chan struct{}
	closeWriteOnce    sync.Once
}

func newBlackholeCloseWriteSSHChannel(t *testing.T) *blackholeCloseWriteSSHChannel {
	t.Helper()
	return &blackholeCloseWriteSSHChannel{
		blackholeSSHChannel: newBlackholeSSHChannel(t),
		closeWriteEntered:   make(chan struct{}),
	}
}

func (c *blackholeCloseWriteSSHChannel) CloseWrite() error {
	c.closeWriteOnce.Do(func() { close(c.closeWriteEntered) })
	<-c.release
	return nil
}

// TestChannelPipeBlackholeCloseWriteBounded verifies that CloseWrite() on a
// blackholed ssh.Channel never hangs indefinitely (neither standalone nor when
// raced with Close(), as happens during bridge.Session.Close()).
func TestChannelPipeBlackholeCloseWriteBounded(t *testing.T) {
	t.Parallel()

	t.Run("close_unblocks_blocked_close_write", func(t *testing.T) {
		t.Parallel()
		ch := newBlackholeCloseWriteSSHChannel(t)
		p := newChannelPipe(ch, nil)

		cwErr := make(chan error, 1)
		go func() { cwErr <- p.CloseWrite() }()
		waitClosed(t, ch.closeWriteEntered, 2*time.Second, "channel CloseWrite entered")

		closeDone := make(chan error, 1)
		go func() { closeDone <- p.Close() }()
		if err := waitChan(t, closeDone, 500*time.Millisecond, "Close while CloseWrite blocked"); err != nil {
			t.Fatalf("Close err = %v, want nil", err)
		}
		if err := waitChan(t, cwErr, 500*time.Millisecond, "CloseWrite unblock after Close"); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("CloseWrite err = %v, want net.ErrClosed", err)
		}
	})

	t.Run("standalone_close_write_bounded_on_blackhole", func(t *testing.T) {
		t.Parallel()
		ch := newBlackholeCloseWriteSSHChannel(t)
		p := newChannelPipe(ch, nil)

		cwErr := make(chan error, 1)
		go func() { cwErr <- p.CloseWrite() }()

		err := waitChan(t, cwErr, 1*time.Second, "standalone CloseWrite on blackholed ssh.Channel")
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("standalone CloseWrite err = %v, want os.ErrDeadlineExceeded", err)
		}
	})

	t.Run("close_write_after_blocked_write_unblocks_on_close", func(t *testing.T) {
		t.Parallel()
		ch := newBlackholeCloseWriteSSHChannel(t)
		p := newChannelPipe(ch, nil)

		writeErr := make(chan error, 1)
		go func() {
			_, err := p.Write([]byte("blocked-write"))
			writeErr <- err
		}()
		waitClosed(t, ch.writeEntered, 2*time.Second, "channel Write entered")

		cwErr := make(chan error, 1)
		go func() { cwErr <- p.CloseWrite() }()

		if err := p.Close(); err != nil {
			t.Fatalf("Close err = %v", err)
		}
		if err := waitChan(t, writeErr, 500*time.Millisecond, "Write unblock after Close"); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("Write err = %v, want net.ErrClosed", err)
		}
		if err := waitChan(t, cwErr, 500*time.Millisecond, "CloseWrite unblock after Close"); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("CloseWrite err = %v, want net.ErrClosed", err)
		}
	})
}

// TestChannelPipeClosedFastPath verifies that CloseWrite on an already-closed
// or deadline-exceeded pipe returns immediately without arming a timer, and
// Write returns without dispatching to the underlying channel.
func TestChannelPipeClosedFastPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		closeFn func(*channelPipe)
		wantErr error
	}{
		{
			name:    "closed",
			closeFn: func(p *channelPipe) { _ = p.Close() },
			wantErr: net.ErrClosed,
		},
		{
			name:    "deadline_exceeded",
			closeFn: func(p *channelPipe) { _ = p.SetDeadline(time.Now().Add(-time.Second)) },
			wantErr: os.ErrDeadlineExceeded,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ch := newBlackholeCloseWriteSSHChannel(t)
			p := newChannelPipe(ch, nil)
			tc.closeFn(p)

			var afterFuncCalled atomic.Int32
			p.afterFunc = func(time.Duration, func()) func() bool {
				afterFuncCalled.Add(1)
				return func() bool { return false }
			}

			if err := p.CloseWrite(); !errors.Is(err, tc.wantErr) {
				t.Fatalf("CloseWrite err = %v, want %v", err, tc.wantErr)
			}
			if got := afterFuncCalled.Load(); got != 0 {
				t.Fatalf("CloseWrite armed afterFunc %d times on closed pipe, want 0", got)
			}
			if n, err := p.Write([]byte("after-close")); n != 0 || !errors.Is(err, tc.wantErr) {
				t.Fatalf("Write = (%d, %v), want (0, %v)", n, err, tc.wantErr)
			}
			select {
			case <-ch.writeEntered:
				t.Fatal("Write unexpectedly dispatched to underlying channel after close")
			default:
			}
		})
	}
}
