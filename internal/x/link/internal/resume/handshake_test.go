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

	var unknown SID
	if _, err := rand.Read(unknown[:]); err != nil {
		t.Fatal(err)
	}
	bad := make([]byte, HMACLen)
	for _, tc := range []struct {
		name string
		sid  SID
	}{
		{"wrong_hmac", cl.SID()},
		{"unknown_sid", unknown},
	} {
		if typ := attemptReattach(t, h.m, tc.sid, 0, bad); typ != frameInvalid {
			t.Fatalf("%s: got frame %d, want frameInvalid", tc.name, typ)
		}
	}

	assertDeliver(t, cl.Conn(), sc, "still alive")
}

// TestReattachRejectsReplayedEpoch verifies that replaying an already-used (or
// zero) reattach epoch with a valid HMAC is rejected with codeAuthFail and
// never disturbs the live session.
func TestReattachRejectsReplayedEpoch(t *testing.T) {
	t.Parallel()
	h, cl, sc, _ := connect(t, ServerDefaults(), ClientDefaults())
	cc := cl.Conn()
	sid := cl.SID()

	assertDeliver(t, sc, cc, "ready")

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

	if g := cl.s.genOf(); g != genAfterSwap {
		t.Fatalf("generation changed on replayed epoch: %d -> %d", genAfterSwap, g)
	}
	assertDeliver(t, cc, sc, "still-alive-after-replay")
}

// TestOpenRetryRotatesSIDAfterAmbiguousDrop proves that when the initial OPEN
// reaches the server (registering c.sid) but the transport drops before the
// client reads frameOK, the client rotates its SID before retrying OPEN.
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
	t.Cleanup(func() { _ = m.Close() })
	serveEchoAccept(m)

	var attempt atomic.Int32
	dial := func() (net.Conn, error) {
		n := attempt.Add(1)
		cConn, sConn := net.Pipe()
		if n == 1 {
			// Forward client's OPEN to the server, then drop the client side
			// before frameOK can be read — leaving the first SID registered on
			// the server while c.opened stays false.
			var dropOnce sync.Once
			go func() {
				_ = m.Serve(&hookConn{
					Conn: sConn,
					onWrite: func([]byte) (int, error, bool) {
						dropOnce.Do(func() { _ = cConn.Close() })
						return 0, nil, false
					},
				})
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
	done := make(chan struct{})
	go func() { _ = cl.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); _ = cl.Close(); <-done })

	select {
	case <-cl.Ready():
	case <-ctx.Done():
		t.Fatal("client never became ready after ambiguous OPEN drop (stuck retrying duplicate SID?)")
	}
	// With 0-RTT pipelined OPEN, Ready() closes as soon as frameOpen is written.
	// Send a probe payload and read its echo to verify that after attempt 1 drops
	// before frameOK, attempt 2 rotates the SID and succeeds.
	assertDeliver(t, cl.Conn(), cl.Conn(), "ping")
	if cl.SID() == firstSID {
		t.Fatal("client kept the same SID after failed OPEN; want rotated SID")
	}
}

// TestReattachReleasesHandshakeSemaphore proves that Manager.serveReattach
// releases its m.sem slot right after the REATTACH handshake completes, rather
// than holding it for the entire lifetime of sess.serve.
func TestReattachReleasesHandshakeSemaphore(t *testing.T) {
	t.Parallel()
	scfg := ServerDefaults()
	scfg.MaxPendingHandshakes = 1
	h := newHarness(t, scfg)

	ccfg := ClientDefaults()
	ccfg.Backoff = []time.Duration{10 * time.Millisecond}

	s1 := openTrackedSession(t, h, ccfg)
	s2 := openTrackedSession(t, h, ccfg)

	reattachAndVerify := func(name string, s *trackedSession, msg string) {
		ev := make(chan bool, 8)
		s.cl.OnTransport(func(up bool) { ev <- up })
		defer s.cl.OnTransport(nil)
		if !nextTransportEvent(t, ev) {
			t.Fatalf("%s initial transport state = false, want true", name)
		}
		s.cut()
		if nextTransportEvent(t, ev) {
			t.Fatalf("%s expected detach event", name)
		}
		s.allowRedial(true)
		if !nextTransportEvent(t, ev) {
			t.Fatalf("%s expected reattach event", name)
		}
		assertDeliver(t, s.cl.Conn(), s.sc, msg)
	}

	// Reattach session 1 and keep it serving; session 2 must then also REATTACH
	// without hitting ErrSessionLimit / codeBusy.
	reattachAndVerify("session 1", s1, "ping1")
	reattachAndVerify("session 2", s2, "ping2")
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

			if _, err := cl.Conn().Write(payload); err != nil {
				t.Fatalf("pipelined write: %v", err)
			}

			synctest.Wait()
			snap := snapSession(cl.s)
			if snap.sent != uint64(ccfg.MaxBackup) {
				t.Fatalf("sentOffset on attempt 1 = %d, want %d", snap.sent, ccfg.MaxBackup)
			}
			if !snap.openPend {
				t.Fatal("expected openPending=true before frameOK")
			}
			if snap.outStart != 0 {
				t.Fatalf("out.start trimmed to %d before frameOK; want 0", snap.outStart)
			}

			_ = c1.Close()
			_ = s1.Close()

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

			assertDeliver(t, sc, cl.Conn(), "post-retry-ok")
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
			go func() { swapDone <- h.cl.SwapTransport(h.ctx, c2) }()

			sc := h.accept()
			if err := <-swapDone; err != nil {
				t.Fatalf("SwapTransport immediately after Ready: %v", err)
			}

			assertDeliver(t, h.cl.Conn(), sc, "after-serialized-swap")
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

		assertDeliver(t, h.cl.Conn(), h.sc, "ok")
		h.close()

		t.Logf("reattach elapsed from dial() return: %s (oneWay=%s, 1 RTT=%s)", elapsed, oneWay, 2*oneWay)
		if elapsed >= 150*time.Millisecond {
			t.Fatalf("reattach took %s, want < 150ms (~1 RTT = %s)", elapsed, 2*oneWay)
		}
	})
}

func TestInvalidFromCodeFullAndCodeBusy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name       string
		code       byte
		wantErr    error
		notErrs    []error
		wantSubstr string
		wantFatal  bool
	}{
		{
			name:       "codeFull",
			code:       codeFull,
			wantErr:    ErrSessionTableFull,
			notErrs:    []error{ErrInvalidSession, errBusyServer},
			wantSubstr: "session table",
			wantFatal:  true,
		},
		{
			name:      "codeBusy",
			code:      codeBusy,
			wantErr:   errBusyServer,
			notErrs:   []error{ErrSessionTableFull, ErrInvalidSession},
			wantFatal: false,
		},
	} {
		err := invalidFrom([]byte{tc.code})
		if !errors.Is(err, tc.wantErr) {
			t.Fatalf("%s: invalidFrom = %v, want %v", tc.name, err, tc.wantErr)
		}
		for _, ne := range tc.notErrs {
			if errors.Is(err, ne) {
				t.Fatalf("%s: invalidFrom = %v must not match %v", tc.name, err, ne)
			}
		}
		if tc.wantSubstr != "" && !strings.Contains(strings.ToLower(err.Error()), tc.wantSubstr) {
			t.Fatalf("%s: error = %q, want substring %q", tc.name, err.Error(), tc.wantSubstr)
		}
		if got := isFatal(err); got != tc.wantFatal {
			t.Fatalf("%s: isFatal = %v, want %v", tc.name, got, tc.wantFatal)
		}
	}
}

func TestClientRunFailsFastOnCodeFull(t *testing.T) {
	t.Parallel()

	var attempts atomic.Int32
	dial := func() (net.Conn, error) {
		attempts.Add(1)
		cConn, sConn := net.Pipe()
		respondInvalid(sConn, codeFull)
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
	t.Cleanup(func() { _ = m.Close() })
	serveEchoAccept(m)

	var (
		attempts     atomic.Int32
		cl           *Client
		secondDropCh = make(chan error, 1)
	)
	dial := func() (net.Conn, error) {
		n := attempts.Add(1)
		cConn, sConn := net.Pipe()
		if n == 1 {
			respondInvalid(sConn, codeBusy)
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
	done := make(chan struct{})
	go func() { _ = cl.Run(ctx); close(done) }()
	t.Cleanup(func() { cancel(); _ = cl.Close(); <-done })

	select {
	case dropErr := <-secondDropCh:
		if !errors.Is(dropErr, errBusyServer) {
			t.Fatalf("LastDropErr on retry after codeBusy = %v, want errBusyServer", dropErr)
		}
	case <-ctx.Done():
		t.Fatal("timed out waiting for second dial attempt after transient codeBusy")
	}
	assertDeliver(t, cl.Conn(), cl.Conn(), "hi")
}
