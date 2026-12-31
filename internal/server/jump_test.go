package server

import (
	"bytes"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

type countingStore struct {
	store.Store
	lookups atomic.Int32
	onLook  func(key string)
}

func (c *countingStore) Lookup(key string) (store.LookupResult, bool, error) {
	c.lookups.Add(1)
	if c.onLook != nil {
		c.onLook(key)
	}
	return c.Store.Lookup(key)
}

func TestDirectTCPIP_UnknownKeyFastRejectSingleLookupAndPromotion(t *testing.T) {
	t.Parallel()

	var wakeHits atomic.Int32
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		wakeHits.Add(1)
		w.WriteHeader(http.StatusOK)
	})
	s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	addr := listenSSHTest(t, s, false).Addr().String()

	room := mustCreateRoom(t, s, testKey(t))
	_, nodeKey := mintSigner(t)
	nd := mustAddNode(t, s, room.ID, nodeKey, "box")
	connectEchoNode(t, s, nodeKey)

	cs := &countingStore{Store: s.Mesh.Store}
	s.Mesh.Store = cs

	strangerSigner, strangerKey := mintSigner(t)
	cl := dialSSH(t, addr, strangerSigner)

	// Handshake (VerifiedPublicKeyCallback) performed 1 lookup and placed the
	// unknown-key connection in the unauth sub-cap.
	if got := s.sshLimiter.unauthCount(); got != 1 {
		t.Fatalf("unauthCount after unknown-key dial = %d, want 1", got)
	}
	cs.lookups.Store(0)

	// 1. direct-tcpip with an unknown key must fast-reject after exactly 1
	// Store.Lookup (no second lookup via openTarget -> wakeOffline -> Resolve),
	// returning Prohibited + mesh.ErrDenied and incrementing unauthorized metric.
	if ch, err := openDirectTCPIP(cl, nd.Name+".tunn"); err == nil {
		_ = ch.Close()
		t.Fatal("unknown-key direct-tcpip succeeded, want Prohibited")
	} else {
		oce := requireOpenChannelErr(t, err)
		if oce.Reason != gossh.Prohibited || oce.Message != mesh.ErrDenied.Error() {
			t.Fatalf("unknown-key reject = (%v, %q), want (Prohibited, %q)", oce.Reason, oce.Message, mesh.ErrDenied.Error())
		}
	}
	if got := cs.lookups.Load(); got != 1 {
		t.Fatalf("Store.Lookup calls for unknown direct-tcpip = %d, want 1", got)
	}
	if got := gatherMetricValue(t, s, "tunn_relay_stream_rejected_total", map[string]string{"reason": "unauthorized"}); got != 1 {
		t.Fatalf("unauthorized metric = %v, want 1", got)
	}

	// Verify unknown-key direct-tcpip against a wakeable node also hits 1 lookup and 0 wake POSTs.
	wakeCS := &countingStore{Store: f.s.Mesh.Store}
	f.s.Mesh.Store = wakeCS
	wakeStranger, _ := mintSigner(t)
	wakeCl := dialSSH(t, f.addr, wakeStranger)
	wakeCS.lookups.Store(0)
	if ch, err := openDirectTCPIP(wakeCl, f.nodeName+".tunn"); err == nil {
		_ = ch.Close()
		t.Fatal("unknown-key direct-tcpip to wakeable node succeeded")
	} else if oce := requireOpenChannelErr(t, err); oce.Reason != gossh.Prohibited || oce.Message != mesh.ErrDenied.Error() {
		t.Fatalf("wakeable unknown reject = (%v, %q), want (Prohibited, %q)", oce.Reason, oce.Message, mesh.ErrDenied.Error())
	}
	if got := wakeCS.lookups.Load(); got != 1 {
		t.Fatalf("wakeable unknown Store.Lookup calls = %d, want 1", got)
	}
	if wakeHits.Load() != 0 {
		t.Fatalf("unexpected wake hits = %d", wakeHits.Load())
	}

	// 2. !ok must NOT be permanently cached on the connection: once the key is
	// added to the room (e.g. ControlMaster after room creation/enrollment), a
	// subsequent direct-tcpip on the SAME connection succeeds and promotes the
	// connection out of the unauth sub-cap.
	mustEnrollDevice(t, s, room.ID, strangerKey, "promoted-dev")

	ch, err := openDirectTCPIP(cl, nd.Name+".tunn")
	if err != nil {
		t.Fatalf("direct-tcpip after enrollment on same ControlMaster conn: %v", err)
	}
	msg := []byte("hello promoted")
	if _, err := ch.Write(msg); err != nil {
		_ = ch.Close()
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(ch, buf); err != nil || !bytes.Equal(buf, msg) {
		_ = ch.Close()
		t.Fatalf("echo = (%q, %v), want %q", buf, err, msg)
	}
	_ = ch.Close()

	if got := s.sshLimiter.unauthCount(); got != 0 {
		t.Fatalf("unauthCount after direct-tcpip promotion = %d, want 0", got)
	}
}

func TestDirectTCPIP_ConcurrencyCapAndSlotRelease(t *testing.T) {
	t.Parallel()

	t.Run("known_key_cap_64_and_release", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
		addr := listenSSHTest(t, s, false).Addr().String()

		devSigner, devKey := mintSigner(t)
		room := mustCreateRoom(t, s, devKey)
		// Spread across 2 echo nodes (32 streams each) so we test the
		// per-connection direct-tcpip cap (64) rather than the per-node cap.
		_, nodeKey1 := mintSigner(t)
		nd1 := mustAddNode(t, s, room.ID, nodeKey1, "cap-node-1")
		connectEchoNode(t, s, nodeKey1)
		_, nodeKey2 := mintSigner(t)
		nd2 := mustAddNode(t, s, room.ID, nodeKey2, "cap-node-2")
		connectEchoNode(t, s, nodeKey2)
		dests := []string{nd1.Name + ".tunn", nd2.Name + ".tunn"}

		cl := dialSSH(t, addr, devSigner)
		chans := make([]gossh.Channel, 0, maxDirectTCPIPPerConn)
		for i := 0; i < maxDirectTCPIPPerConn; i++ {
			ch, err := openDirectTCPIP(cl, dests[i%len(dests)])
			if err != nil {
				t.Fatalf("openDirectTCPIP %d/%d: %v", i+1, maxDirectTCPIPPerConn, err)
			}
			chans = append(chans, ch)
		}

		// 65th concurrent direct-tcpip hits ResourceShortage + stream_cap metric.
		if ch, err := openDirectTCPIP(cl, dests[0]); err == nil {
			_ = ch.Close()
			t.Fatal("65th direct-tcpip succeeded, want ResourceShortage")
		} else if oce := requireOpenChannelErr(t, err); oce.Reason != gossh.ResourceShortage {
			t.Fatalf("65th direct-tcpip reason = %v, want ResourceShortage", oce.Reason)
		}
		if got := gatherMetricValue(t, s, "tunn_relay_stream_rejected_total", map[string]string{"reason": "stream_cap"}); got < 1 {
			t.Fatalf("stream_cap metric = %v, want >= 1", got)
		}

		// Closing 2 channels releases 2 slots.
		_ = chans[0].Close()
		_ = chans[1].Close()

		var reopened []gossh.Channel
		waitForTimeout(t, "reopen after direct-tcpip close", 3*time.Second, func() bool {
			ch, err := openDirectTCPIP(cl, dests[len(reopened)%len(dests)])
			if err != nil {
				return false
			}
			reopened = append(reopened, ch)
			return len(reopened) == 2
		})

		// Over cap again.
		if ch, err := openDirectTCPIP(cl, dests[0]); err == nil {
			_ = ch.Close()
			t.Fatal("over-cap direct-tcpip succeeded after refill")
		} else if oce := requireOpenChannelErr(t, err); oce.Reason != gossh.ResourceShortage {
			t.Fatalf("over-cap reason = %v, want ResourceShortage", oce.Reason)
		}

		for _, ch := range chans[2:] {
			_ = ch.Close()
		}
		for _, ch := range reopened {
			_ = ch.Close()
		}
	})

	t.Run("unknown_key_inflight_cap_8_limits_lookups", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
		addr := listenSSHTest(t, s, false).Addr().String()

		strangerSigner, _ := mintSigner(t)
		cl := dialSSH(t, addr, strangerSigner)

		gate := make(chan struct{})
		var entered atomic.Int32
		cs := &countingStore{
			Store: s.Mesh.Store,
			onLook: func(string) {
				entered.Add(1)
				<-gate
			},
		}
		s.Mesh.Store = cs

		const total = maxUnknownDirectTCPIPPerConn + 12
		errs := make(chan error, total)
		var wg sync.WaitGroup
		for range total {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ch, err := openDirectTCPIP(cl, "box.tunn")
				if err == nil {
					_ = ch.Close()
				}
				errs <- err
			}()
		}

		waitForTimeout(t, "unknown direct-tcpip lookup cap filled", 3*time.Second, func() bool {
			return entered.Load() == maxUnknownDirectTCPIPPerConn
		})
		// Wait for all 12 excess requests to be rejected with ResourceShortage
		// while the 8 in-flight lookups are still blocked on gate.
		var capRejects int
		deadline := time.After(3 * time.Second)
		for capRejects < total-maxUnknownDirectTCPIPPerConn {
			select {
			case err := <-errs:
				oce := requireOpenChannelErr(t, err)
				if oce.Reason != gossh.ResourceShortage {
					close(gate)
					t.Fatalf("excess request reason = %v, want ResourceShortage", oce.Reason)
				}
				capRejects++
			case <-deadline:
				close(gate)
				t.Fatalf("timed out waiting for excess cap rejects (got %d/%d)", capRejects, total-maxUnknownDirectTCPIPPerConn)
			}
		}

		if got := cs.lookups.Load(); got != maxUnknownDirectTCPIPPerConn {
			close(gate)
			t.Fatalf("Store.Lookup calls while blocked = %d, want %d", got, maxUnknownDirectTCPIPPerConn)
		}

		close(gate)
		wg.Wait()
		close(errs)
		for err := range errs {
			oce := requireOpenChannelErr(t, err)
			if oce.Reason != gossh.Prohibited {
				t.Fatalf("in-flight unknown request reason = %v, want Prohibited", oce.Reason)
			}
		}
	})
}

// stallableWriteConn wraps a server-side TCP net.Conn so tests can simulate a
// zero-window TCP peer after the SSH handshake completes: once stallWrites() is
// called, server Write() calls block until Close() runs (just like a full TCP
// send buffer), while Read() keeps delivering incoming client channel opens.
type stallableWriteConn struct {
	net.Conn
	stalled atomic.Bool
	closed  chan struct{}
	once    sync.Once
}

func newStallableWriteConn(c net.Conn) *stallableWriteConn {
	return &stallableWriteConn{Conn: c, closed: make(chan struct{})}
}

func (c *stallableWriteConn) stallWrites() {
	c.stalled.Store(true)
}

func (c *stallableWriteConn) Write(p []byte) (int, error) {
	if c.stalled.Load() {
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *stallableWriteConn) Close() error {
	c.once.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

func dialStallableSSH(t *testing.T, s *Server, cfg *gossh.ClientConfig) (*gossh.Client, *stallableWriteConn, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	srvConnCh := make(chan *stallableWriteConn, 1)
	handleDone := make(chan struct{})
	go func() {
		defer close(handleDone)
		raw, err := ln.Accept()
		if err != nil {
			close(srvConnCh)
			return
		}
		sc := newStallableWriteConn(raw)
		srvConnCh <- sc
		s.HandleConn(sc)
	}()

	cc, err := gossh.Dial("tcp", ln.Addr().String(), cfg)
	if err != nil {
		_ = ln.Close()
		<-handleDone
		t.Fatalf("gossh.Dial: %v", err)
	}
	sc := <-srvConnCh
	if sc == nil {
		_ = cc.Close()
		t.Fatal("missing server stallableWriteConn")
	}
	return cc, sc, handleDone
}

// Not t.Parallel(): asserts zero leaked goroutines when a stalled zero-window
// peer floods rejected channel opens.
func TestRejectCircuitBreaker_StalledZeroWindowReader(t *testing.T) {
	largeExtra := bytes.Repeat([]byte("A"), 128*1024)

	t.Run("direct_tcpip_flood_unknown_key", func(t *testing.T) {
		s := newSSHTestServer(t, Config{})
		signer, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc, sc, handleDone := dialStallableSSH(t, s, sshClientConfig(signer))
		// Simulate a zero-window TCP peer so server nc.Reject() blocks in
		// net.Conn.Write() while holding x/crypto/ssh handshakeTransport.mu.
		sc.stallWrites()

		const flood = maxInFlightRejectsPerConn + 16
		var wg sync.WaitGroup
		for range flood {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ch, reqs, err := cc.OpenChannel("direct-tcpip", largeExtra)
				if err == nil {
					go gossh.DiscardRequests(reqs)
					_ = ch.Close()
				}
			}()
		}

		// Server MUST tear down the connection via inFlightRejects circuit
		// breaker even while every write is stalled.
		select {
		case <-handleDone:
		case <-time.After(3 * time.Second):
			_ = sc.Close()
			_ = cc.Close()
			t.Fatal("stalled direct-tcpip flood did not trip inFlightRejects circuit breaker")
		}

		_ = cc.Close()
		wg.Wait()

		waitForTimeout(t, "unauth count drained", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("over_cap_session_flood_keyless", func(t *testing.T) {
		s := newSSHTestServer(t, Config{})
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc, sc, handleDone := dialStallableSSH(t, s, keylessClientConfig("tunn", nil))
		// Fill all maxKeylessSessionsPerConn (8) slots while writes work normally.
		for i := 0; i < maxKeylessSessionsPerConn; i++ {
			ch, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				_ = cc.Close()
				t.Fatalf("fill session %d: %v", i, err)
			}
			go gossh.DiscardRequests(reqs)
			_ = ch
		}

		// Now stall server writes and flood over-cap "session" opens.
		sc.stallWrites()

		const flood = maxInFlightRejectsPerConn + 16
		var wg sync.WaitGroup
		for range flood {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ch, reqs, err := cc.OpenChannel("session", largeExtra)
				if err == nil {
					go gossh.DiscardRequests(reqs)
					_ = ch.Close()
				}
			}()
		}

		select {
		case <-handleDone:
		case <-time.After(3 * time.Second):
			_ = sc.Close()
			_ = cc.Close()
			t.Fatal("stalled over-cap session flood did not trip inFlightRejects circuit breaker")
		}

		_ = cc.Close()
		wg.Wait()

		waitForTimeout(t, "session tracker & unauth drained", 2*time.Second, func() bool {
			return s.sessionTracker.total() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("unknown_channel_type_flood", func(t *testing.T) {
		s := newSSHTestServer(t, Config{})
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc, sc, handleDone := dialStallableSSH(t, s, keylessClientConfig("tunn", nil))
		sc.stallWrites()

		const flood = maxInFlightRejectsPerConn + 16
		var wg sync.WaitGroup
		for range flood {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ch, reqs, err := cc.OpenChannel("bogus-chan", largeExtra)
				if err == nil {
					go gossh.DiscardRequests(reqs)
					_ = ch.Close()
				}
			}()
		}

		select {
		case <-handleDone:
		case <-time.After(3 * time.Second):
			_ = sc.Close()
			_ = cc.Close()
			t.Fatal("stalled unknown-channel flood did not trip inFlightRejects circuit breaker")
		}

		_ = cc.Close()
		wg.Wait()

		waitForTimeout(t, "unauth count drained", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})
}

func assertClientClosedPromptly(t *testing.T, cc *gossh.Client, timeout time.Duration) {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cc.Wait() }()
	select {
	case <-done:
	case <-time.After(timeout):
		_ = cc.Close()
		t.Fatalf("SSH connection was not closed within %v", timeout)
	}
}
