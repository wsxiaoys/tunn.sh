package resume

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestAuthRejected checks that a bad HMAC and an unknown sid are both rejected
// and that neither disturbs the live session.
func TestAuthRejected(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()
	sid := cl.SID()

	bad := make([]byte, HMACLen)
	if typ := attemptReattach(t, h.m, sid, 0, bad); typ != frameInvalid {
		t.Fatalf("wrong HMAC: got frame %d, want frameInvalid", typ)
	}

	var unknown SID
	if _, err := rand.Read(unknown[:]); err != nil {
		t.Fatal(err)
	}
	if typ := attemptReattach(t, h.m, unknown, 0, bad); typ != frameInvalid {
		t.Fatalf("unknown sid: got frame %d, want frameInvalid", typ)
	}

	// The live session must be untouched.
	msg := []byte("still alive")
	if _, err := cc.Write(msg); err != nil {
		t.Fatal(err)
	}
	if got := readN(t, sc, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("live session disturbed: got %q", got)
	}
}

// TestReattachRejectsReplayedEpoch verifies that replaying an already-used (or
// zero) reattach epoch with a valid HMAC is rejected with codeAuthFail and
// never disturbs the live session.
func TestReattachRejectsReplayedEpoch(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()
	sid := cl.SID()

	// Confirm initial 0-RTT OPEN completed before swapping.
	if _, err := sc.Write([]byte("ready")); err != nil {
		t.Fatalf("server write: %v", err)
	}
	if got := string(readN(t, cc, 5)); got != "ready" {
		t.Fatalf("client read = %q, want %q", got, "ready")
	}

	// Perform a legitimate live swap so epoch 1 is consumed on the server.
	c2, s2 := net.Pipe()
	go func() { _ = h.m.Serve(s2) }()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := cl.SwapTransport(ctx, c2); err != nil {
		t.Fatalf("SwapTransport: %v", err)
	}
	genAfterSwap := cl.s.genOf()

	// Replay epoch 1 and epoch 0 with valid HMACs: both must be rejected with codeAuthFail.
	for _, replayEpoch := range []uint64{1, 0} {
		tag := reattachMAC(cl.secret, sid[:], replayEpoch, 0)
		typ, resp := attemptReattachRaw(t, h.m, sid, replayEpoch, 0, tag)
		if typ != frameInvalid || len(resp) != 1 || resp[0] != codeAuthFail {
			t.Fatalf("replayed epoch %d: got frame %d payload %x, want frameInvalid(codeAuthFail=%d)",
				replayEpoch, typ, resp, codeAuthFail)
		}
	}

	// Live session must be completely undisturbed.
	if g := cl.s.genOf(); g != genAfterSwap {
		t.Fatalf("generation changed on replayed epoch: %d -> %d", genAfterSwap, g)
	}
	msg := []byte("still-alive-after-replay")
	if _, err := cc.Write(msg); err != nil {
		t.Fatalf("write after replay: %v", err)
	}
	if got := readN(t, sc, len(msg)); !bytes.Equal(got, msg) {
		t.Fatalf("read after replay = %q, want %q", got, msg)
	}
}

// TestOpenRetryRotatesSIDAfterAmbiguousDrop proves that when the initial OPEN
// reaches the server (registering c.sid) but the transport drops before the
// client reads frameOK (e.g. a 0-RTT connection killed by the watchdog), the
// client rotates its SID before retrying OPEN instead of looping on duplicate
// SID rejections for the entire grace window.
func TestOpenRetryRotatesSIDAfterAmbiguousDrop(t *testing.T) {
	t.Parallel()
	cfg := Config{
		GraceTTL:         5 * time.Second,
		PingInterval:     time.Second,
		DeadTimeout:      3 * time.Second,
		HandshakeTimeout: 2 * time.Second,
		Backoff:          []time.Duration{10 * time.Millisecond},
	}
	m := NewManager(cfg)
	defer m.Close()

	// Drain accepted server sessions so serveOpen doesn't block on m.accept.
	go func() {
		for {
			vc, err := m.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()

	var attempt atomic.Int32
	dial := func() (net.Conn, error) {
		n := attempt.Add(1)
		cConn, sConn := net.Pipe()
		if n == 1 {
			// Forward client's OPEN to the server, then drop the client side
			// before frameOK can be read — leaving the first SID registered on
			// the server while c.opened stays false.
			var dropOnce sync.Once
			dropClient := func() { dropOnce.Do(func() { _ = cConn.Close() }) }
			go func() {
				_ = m.Serve(&dropAfterReadConn{Conn: sConn, onWrite: dropClient})
			}()
			return cConn, nil
		}
		go func() { _ = m.Serve(sConn) }()
		return cConn, nil
	}

	cl, err := NewClient(dial, cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	firstSID := cl.SID()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	go func() { _ = cl.Run(ctx) }()

	select {
	case <-cl.Ready():
	case <-ctx.Done():
		t.Fatal("client never became ready after ambiguous OPEN drop (stuck retrying duplicate SID?)")
	}
	// With 0-RTT pipelined OPEN, Ready() closes as soon as frameOpen is written.
	// Send a probe payload and read its echo to verify that after attempt 1 drops
	// before frameOK, attempt 2 rotates the SID and succeeds.
	if _, err := cl.Conn().Write([]byte("ping")); err != nil {
		t.Fatalf("write: %v", err)
	}
	got := readN(t, cl.Conn(), len("ping"))
	if string(got) != "ping" {
		t.Fatalf("echo = %q, want %q", got, "ping")
	}
	if cl.SID() == firstSID {
		t.Fatal("client kept the same SID after failed OPEN; want rotated SID")
	}
	_ = cl.Close()
}

type dropAfterReadConn struct {
	net.Conn
	onWrite func()
}

func (d *dropAfterReadConn) Write(p []byte) (int, error) {
	// Server is about to write frameOK after registering the SID: drop client.
	d.onWrite()
	return d.Conn.Write(p)
}

// TestReattachReleasesHandshakeSemaphore proves that Manager.serveReattach
// releases its m.sem slot right after the REATTACH handshake completes, rather
// than holding it for the entire lifetime of sess.serve. With
// MaxPendingHandshakes == 1, session 2 must still be able to REATTACH while
// session 1 is actively serving after its own REATTACH.
func TestReattachReleasesHandshakeSemaphore(t *testing.T) {
	t.Parallel()
	cfg := ServerDefaults()
	cfg.MaxPendingHandshakes = 1
	m := NewManager(cfg)
	defer m.Close()

	var serverConns []*VirtualConn
	connCh := make(chan *VirtualConn, 4)
	go func() {
		for {
			vc, err := m.Accept()
			if err != nil {
				return
			}
			connCh <- vc
		}
	}()

	makeClient := func() (*Client, func(), func()) {
		var mu sync.Mutex
		var last *cuttableConn
		dial := func() (net.Conn, error) {
			cc, sc := net.Pipe()
			cut := &cuttableConn{Conn: cc}
			mu.Lock()
			last = cut
			mu.Unlock()
			go m.Serve(sc)
			return cut, nil
		}
		ccfg := ClientDefaults()
		ccfg.Backoff = []time.Duration{10 * time.Millisecond}
		cl, err := NewClient(dial, ccfg)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- cl.Run(ctx) }()
		select {
		case <-cl.Ready():
		case err := <-done:
			t.Fatalf("client exited before ready: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("client never became ready")
		}
		cut := func() {
			mu.Lock()
			c := last
			mu.Unlock()
			if c != nil {
				c.cut()
			}
		}
		stop := func() {
			cancel()
			_ = cl.Close()
			<-done
		}
		return cl, cut, stop
	}

	cl1, cut1, stop1 := makeClient()
	defer stop1()
	select {
	case vc := <-connCh:
		serverConns = append(serverConns, vc)
	case <-time.After(5 * time.Second):
		t.Fatal("server never accepted session 1")
	}

	cl2, cut2, stop2 := makeClient()
	defer stop2()
	select {
	case vc := <-connCh:
		serverConns = append(serverConns, vc)
	case <-time.After(5 * time.Second):
		t.Fatal("server never accepted session 2")
	}

	// Reattach session 1 and verify it stays connected and serves traffic.
	ev1 := make(chan bool, 8)
	cl1.OnTransport(func(up bool) { ev1 <- up })
	if !nextTransportEvent(t, ev1) {
		t.Fatal("session 1 initial transport state = false, want true")
	}
	cut1()
	if nextTransportEvent(t, ev1) {
		t.Fatal("session 1 expected detach event")
	}
	if !nextTransportEvent(t, ev1) {
		t.Fatal("session 1 expected reattach event")
	}
	if _, err := cl1.Conn().Write([]byte("ping1")); err != nil {
		t.Fatalf("session 1 write after reattach: %v", err)
	}
	if got := string(readN(t, serverConns[0], 5)); got != "ping1" {
		t.Fatalf("session 1 server read = %q, want ping1", got)
	}

	// While session 1 is actively serving after REATTACH, session 2 must also
	// be able to REATTACH without hitting ErrSessionLimit / codeBusy.
	ev2 := make(chan bool, 8)
	cl2.OnTransport(func(up bool) { ev2 <- up })
	if !nextTransportEvent(t, ev2) {
		t.Fatal("session 2 initial transport state = false, want true")
	}
	cut2()
	if nextTransportEvent(t, ev2) {
		t.Fatal("session 2 expected detach event")
	}
	if !nextTransportEvent(t, ev2) {
		t.Fatal("session 2 expected reattach event while session 1 is serving")
	}
	if _, err := cl2.Conn().Write([]byte("ping2")); err != nil {
		t.Fatalf("session 2 write after reattach: %v", err)
	}
	if got := string(readN(t, serverConns[1], 5)); got != "ping2" {
		t.Fatalf("session 2 server read = %q, want ping2", got)
	}
}

func TestOpenSingleWriteAndZeroRTTPipeline(t *testing.T) {
	t.Parallel()

	t.Run("open-single-write", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const oneWay = 50 * time.Millisecond
			h := newSynctestHarness(t)
			c, s := newDelayedPipe(oneWay)
			h.track(c)
			h.serve(s)
			h.start(oneShotDial(c), ClientDefaults())

			writes := c.writesBeforeRead.Load()
			h.close()

			if writes != 1 {
				t.Fatalf("open() issued %d Write calls before first Read, want 1 (coalesced magic+frameOpen)", writes)
			}
		})
	})

	t.Run("zero-rtt-pipeline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const oneWay = 50 * time.Millisecond
			h := newSynctestHarness(t)
			c, s := newDelayedPipe(oneWay)
			h.track(c)
			h.serve(s)

			h.newClient(oneShotDial(c), ClientDefaults())
			t0 := time.Now()
			h.run()

			const payload = "hello-0rtt"
			writeErr := make(chan error, 1)
			go func() {
				select {
				case <-h.cl.Ready():
				case <-h.ctx.Done():
					writeErr <- h.ctx.Err()
					return
				}
				_, werr := h.cl.Conn().Write([]byte(payload))
				writeErr <- werr
			}()

			sc := h.accept()
			buf := make([]byte, len(payload))
			if _, err := io.ReadFull(sc, buf); err != nil {
				t.Fatalf("server read: %v", err)
			}
			elapsed := time.Since(t0)

			if werr := <-writeErr; werr != nil {
				t.Fatalf("client write: %v", werr)
			}
			if string(buf) != payload {
				t.Fatalf("server got %q, want %q", string(buf), payload)
			}

			h.close()

			t.Logf("0-RTT pipelined payload arrived at server in %s (oneWay=%s)", elapsed, oneWay)
			if elapsed >= 100*time.Millisecond {
				t.Fatalf("pipelined payload took %s to reach server, want < 100ms (~0.5 RTT = %s)", elapsed, oneWay)
			}
		})
	})

	t.Run("retry-replays-pipelined-bytes-from-zero", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const oneWay = 50 * time.Millisecond
			h := newSynctestHarness(t)

			// Payload deliberately exceeds MaxBackup so this also proves
			// sendBuf is NOT trimmed below offset 0 while awaiting frameOK.
			payload := pattern(77, 256)
			ccfg := ClientDefaults()
			ccfg.MaxBackup = 64
			ccfg.DisconnectBuf = 4096
			ccfg.Backoff = []time.Duration{10 * time.Millisecond}

			var attempt atomic.Int32
			c1, s1 := newDelayedPipe(oneWay)
			c2, s2 := newDelayedPipe(oneWay)
			h.track(c1, s1, c2)

			cl := h.newClient(func() (net.Conn, error) {
				switch attempt.Add(1) {
				case 1:
					// Never send frameOK on transport 1; we will close c1 once
					// the pipelined bytes have been written onto c1.
					return c1, nil
				case 2:
					h.serve(s2)
					return c2, nil
				default:
					return nil, errors.New("unexpected redial")
				}
			}, ccfg)
			firstSID := cl.SID()
			h.run()
			h.waitReady()

			// Pipeline payload right behind frameOpen before frameOK arrives.
			if _, err := cl.Conn().Write(payload); err != nil {
				t.Fatalf("pipelined write: %v", err)
			}

			// Wait until writeLoop has flushed up to the in-flight cap
			// (sentOffset == MaxBackup) onto c1 while openPending is still true.
			synctest.Wait()
			cl.s.mu.Lock()
			sent := cl.s.sentOffset
			pending := cl.s.openPending
			outStart := cl.s.out.start
			cl.s.mu.Unlock()
			if sent != uint64(ccfg.MaxBackup) {
				t.Fatalf("sentOffset on attempt 1 = %d, want %d", sent, ccfg.MaxBackup)
			}
			if !pending {
				t.Fatal("expected openPending=true before frameOK")
			}
			if outStart != 0 {
				t.Fatalf("out.start trimmed to %d before frameOK; want 0", outStart)
			}

			// Drop transport 1 before frameOK arrives.
			_ = c1.Close()
			_ = s1.Close()

			// Attempt 2 must rotate SID and replay all pipelined bytes from offset 0.
			sc := h.accept()
			got := make([]byte, len(payload))
			if _, err := io.ReadFull(sc, got); err != nil {
				t.Fatalf("server read: %v", err)
			}
			if !bytes.Equal(got, payload) {
				t.Fatalf("replayed payload mismatch (got %d bytes)", len(got))
			}
			if cl.SID() == firstSID {
				t.Fatal("SID was not rotated after unconfirmed OPEN drop")
			}

			// Verify steady-state bidirectional traffic after recovery.
			const tail = "post-retry-ok"
			if _, err := sc.Write([]byte(tail)); err != nil {
				t.Fatalf("server write: %v", err)
			}
			gotTail := make([]byte, len(tail))
			if _, err := io.ReadFull(cl.Conn(), gotTail); err != nil {
				t.Fatalf("client read: %v", err)
			}
			if string(gotTail) != tail {
				t.Fatalf("client got %q, want %q", gotTail, tail)
			}

			h.close()
		})
	})

	t.Run("swap-waits-for-open-confirmation", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const oneWay = 50 * time.Millisecond
			h := newSynctestHarness(t)

			c1, s1 := newDelayedPipe(oneWay)
			h.track(c1)
			h.serve(s1)
			h.newClient(oneShotDial(c1), ClientDefaults())
			h.run()
			h.waitReady()

			// Immediately invoke SwapTransport before frameOK has arrived:
			// it must wait for OPEN confirmation rather than sending REATTACH early.
			c2, s2 := newDelayedPipe(oneWay)
			h.track(c2)
			h.serve(s2)

			swapDone := make(chan error, 1)
			go func() {
				swapDone <- h.cl.SwapTransport(h.ctx, c2)
			}()

			sc := h.accept()
			if err := <-swapDone; err != nil {
				t.Fatalf("SwapTransport immediately after Ready: %v", err)
			}

			const msg = "after-serialized-swap"
			if _, err := h.cl.Conn().Write([]byte(msg)); err != nil {
				t.Fatalf("client write: %v", err)
			}
			buf := make([]byte, len(msg))
			if _, err := io.ReadFull(sc, buf); err != nil {
				t.Fatalf("server read: %v", err)
			}
			if string(buf) != msg {
				t.Fatalf("server got %q, want %q", buf, msg)
			}

			h.close()
		})
	})
}

func TestReattachCompletesInOneRTT(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		const oneWay = 50 * time.Millisecond
		h := newSynctestHarness(t)

		var (
			dialN        atomic.Int32
			mu           sync.Mutex
			firstClient  *delayedPipeConn
			dialReturnAt time.Time
		)

		reattachedAt := make(chan time.Time, 1)
		cfg := ClientDefaults()
		cfg.Backoff = []time.Duration{5 * time.Millisecond}
		cfg.OnReconnect = func(st ReconnectState) {
			if st.Phase == "" {
				select {
				case reattachedAt <- time.Now():
				default:
				}
			}
		}

		h.start(func() (net.Conn, error) {
			n := dialN.Add(1)
			c, s := newDelayedPipe(oneWay)
			h.track(c)
			mu.Lock()
			if n == 1 {
				firstClient = c
			}
			if n == 2 {
				dialReturnAt = time.Now()
			}
			mu.Unlock()
			h.serve(s)
			return c, nil
		}, cfg)
		h.confirmOpen()

		// Sever the first transport to trigger a reattach over a 50ms one-way pipe.
		mu.Lock()
		c1 := firstClient
		mu.Unlock()
		_ = c1.Close()

		var doneAt time.Time
		select {
		case doneAt = <-reattachedAt:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for reattach completion")
		}

		mu.Lock()
		startAt := dialReturnAt
		mu.Unlock()
		elapsed := doneAt.Sub(startAt)

		// Verify the reattached session carries data cleanly.
		if _, err := h.cl.Conn().Write([]byte("ok")); err != nil {
			t.Fatalf("write after reattach: %v", err)
		}
		if got := string(readN(t, h.sc, 2)); got != "ok" {
			t.Fatalf("read after reattach = %q, want %q", got, "ok")
		}

		h.close()

		t.Logf("reattach elapsed from dial() return: %s (oneWay=%s, 1 RTT=%s)", elapsed, oneWay, 2*oneWay)
		if elapsed >= 150*time.Millisecond {
			t.Fatalf("reattach took %s, want < 150ms (~1 RTT = %s)", elapsed, 2*oneWay)
		}
	})
}

func TestInvalidFromCodeFullAndCodeBusy(t *testing.T) {
	t.Parallel()

	fullErr := invalidFrom([]byte{codeFull})
	if !errors.Is(fullErr, ErrSessionTableFull) {
		t.Fatalf("invalidFrom(codeFull) = %v, want ErrSessionTableFull", fullErr)
	}
	if errors.Is(fullErr, ErrInvalidSession) {
		t.Fatalf("invalidFrom(codeFull) must not match ErrInvalidSession")
	}
	if errors.Is(fullErr, errBusyServer) {
		t.Fatalf("invalidFrom(codeFull) must not match errBusyServer")
	}
	if !strings.Contains(strings.ToLower(fullErr.Error()), "session table") {
		t.Fatalf("ErrSessionTableFull message = %q, want it to name the session table", fullErr.Error())
	}
	if !isFatal(fullErr) {
		t.Fatalf("isFatal(ErrSessionTableFull) = false, want true")
	}

	busyErr := invalidFrom([]byte{codeBusy})
	if !errors.Is(busyErr, errBusyServer) {
		t.Fatalf("invalidFrom(codeBusy) = %v, want errBusyServer", busyErr)
	}
	if errors.Is(busyErr, ErrSessionTableFull) || errors.Is(busyErr, ErrInvalidSession) {
		t.Fatalf("invalidFrom(codeBusy) = %v, must be distinct from fatal errors", busyErr)
	}
	if isFatal(busyErr) {
		t.Fatalf("isFatal(errBusyServer) = true, want false (transient)")
	}
}

func TestClientRunFailsFastOnCodeFull(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	dial := func() (net.Conn, error) {
		attempts.Add(1)
		cConn, sConn := net.Pipe()
		go func() {
			defer sConn.Close()
			if err := readMagic(sConn); err != nil {
				return
			}
			if _, _, err := readFrame(sConn); err != nil {
				return
			}
			_ = writeFrame(sConn, frameInvalid, []byte{codeFull})
		}()
		return cConn, nil
	}

	cfg := ClientDefaults()
	cfg.GraceTTL = 30 * time.Second
	cfg.Backoff = []time.Duration{5 * time.Millisecond}

	cl, err := NewClient(dial, cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	runErr := cl.Run(ctx)
	if !errors.Is(runErr, ErrSessionTableFull) {
		t.Fatalf("Client.Run = %v, want ErrSessionTableFull", runErr)
	}
	if errors.Is(runErr, ErrInvalidSession) || errors.Is(runErr, errBusyServer) {
		t.Fatalf("Client.Run = %v, must not match ErrInvalidSession or errBusyServer", runErr)
	}
	if !strings.Contains(strings.ToLower(runErr.Error()), "session table") {
		t.Fatalf("Client.Run error = %q, want message naming the session table", runErr.Error())
	}
	if got := attempts.Load(); got != 1 {
		t.Fatalf("dial attempts = %d, want 1 (must fail fast without retrying)", got)
	}
	if got := cl.LastDropErr(); !errors.Is(got, ErrSessionTableFull) {
		t.Fatalf("LastDropErr() = %v, want ErrSessionTableFull", got)
	}
}

func TestClientRunRetriesCodeBusyAndRecordsDropReason(t *testing.T) {
	t.Parallel()

	cfg := ClientDefaults()
	cfg.GraceTTL = 5 * time.Second
	cfg.Backoff = []time.Duration{5 * time.Millisecond}

	m := NewManager(ServerDefaults())
	defer m.Close()
	go func() {
		for {
			vc, err := m.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()

	var (
		attempts     atomic.Int32
		cl           *Client
		secondDropCh = make(chan error, 1)
	)
	dial := func() (net.Conn, error) {
		n := attempts.Add(1)
		cConn, sConn := net.Pipe()
		if n == 1 {
			go func() {
				defer sConn.Close()
				if err := readMagic(sConn); err != nil {
					return
				}
				if _, _, err := readFrame(sConn); err != nil {
					return
				}
				_ = writeFrame(sConn, frameInvalid, []byte{codeBusy})
			}()
			return cConn, nil
		}
		if n == 2 && cl != nil {
			secondDropCh <- cl.LastDropErr()
		}
		go func() { _ = m.Serve(sConn) }()
		return cConn, nil
	}

	var err error
	cl, err = NewClient(dial, cfg)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- cl.Run(ctx) }()

	select {
	case dropErr := <-secondDropCh:
		if !errors.Is(dropErr, errBusyServer) {
			t.Fatalf("LastDropErr on retry after codeBusy = %v, want errBusyServer", dropErr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for second dial attempt after transient codeBusy")
	}
	if _, err := cl.Conn().Write([]byte("hi")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got := string(readN(t, cl.Conn(), 2)); got != "hi" {
		t.Fatalf("echo = %q, want %q", got, "hi")
	}
	_ = cl.Close()
	<-done
}
