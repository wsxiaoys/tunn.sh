package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/link/listener"
)

// syncLogBuffer is a thread-safe io.Writer for capturing dialer debug logs in tests.
type syncLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestResumeSequentialCloseDoesNotExhaustMaxSessions verifies that >64
// sequential short resume sessions against a single node Manager with
// ServerDefaults() (MaxSessions=64, DefaultGraceTTL=15m) each flush frameClose
// on Close() so the node drops the session promptly instead of leaving it
// detached until GraceTTL and rejecting the 65th OPEN with codeFull.
func TestResumeSequentialCloseDoesNotExhaustMaxSessions(t *testing.T) {
	// Not t.Parallel(): 70 sequential QUIC handshakes under -race should not
	// contend with the sister 70-conn test or other parallel QUIC tests.

	key := testHostKey(t)
	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })

	go func() {
		for {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			go func(c *resume.VirtualConn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()

	node := startTestNode(t, key, "", func(c net.Conn) {
		_ = mgr.Serve(c)
	})

	const totalConns = 70
	for i := range totalConns {
		logBuf := &syncLogBuffer{}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		conn, err := Dial(ctx, Config{
			Relay:          "relay",
			Target:         "gpu.tunn",
			Port:           "22",
			StunPrimary:    "off",
			Log:            logBuf,
			Debug:          true,
			HeadStart:      3 * time.Second,
			LANDialTimeout: 5 * time.Second,
			learnPeer:      resumePeerSeam(key, node.Port, true),
			RelayTransport: newFailingRelayTransport(),
			Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
				return nil, func() {}
			},
		})
		cancel()
		if err != nil {
			t.Fatalf("iter %d/%d: Dial failed (SessionCount=%d): %v\nlog:\n%s", i+1, totalConns, mgr.SessionCount(), err, logBuf.String())
		}

		msg := fmt.Sprintf("ping-%02d", i)
		if _, err := io.WriteString(conn, msg); err != nil {
			_ = conn.Close()
			t.Fatalf("iter %d: Write: %v", i+1, err)
		}
		buf := make([]byte, len(msg))
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(conn, buf); err != nil {
			_ = conn.Close()
			t.Fatalf("iter %d: ReadFull: %v", i+1, err)
		}
		if string(buf) != msg {
			_ = conn.Close()
			t.Fatalf("iter %d: echo = %q, want %q", i+1, buf, msg)
		}

		if err := conn.Close(); err != nil {
			t.Fatalf("iter %d: Close: %v", i+1, err)
		}

		eventually(t, time.Second, fmt.Sprintf("iter %d/%d: node SessionCount == 0 after Close", i+1, totalConns), func() bool {
			return mgr.SessionCount() == 0
		})
	}
}

// TestQuicPipeCloseUnblocksFlowControlBlockedWriterPromptly verifies that
// quicPipe.Close is a prompt abort path: it does not wait 250ms for the peer
// to close the connection, and it wakes a goroutine blocked in Write on QUIC
// flow control via SetWriteDeadline(time.Now()).
func TestQuicPipeCloseUnblocksFlowControlBlockedWriterPromptly(t *testing.T) {
	t.Parallel()

	key := testHostKey(t)
	releaseServer := make(chan struct{})
	t.Cleanup(func() { close(releaseServer) })

	node := startTestNode(t, key, "tok-abort", func(c net.Conn) {
		defer c.Close()
		// Never read so the client exhausts the stream flow-control window.
		<-releaseServer
	})

	r := newPeerRelayRunner(t, Config{Target: "x", Log: io.Discard}, &stubRelayTransport{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	t.Cleanup(r.shutdownUDP)

	qconn, err := r.dialQUIC(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-abort", 0), quicConfig(), false)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	st, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		t.Fatalf("OpenStreamSync: %v", err)
	}

	qp := &quicPipe{st: st, conn: qconn}
	// Safety deadline so a regression that forgets SetWriteDeadline cannot hang
	// the test indefinitely.
	_ = qp.SetWriteDeadline(time.Now().Add(5 * time.Second))

	var (
		writesDone     atomic.Int64
		writeEnteredAt atomic.Int64
		inWrite        atomic.Bool
		writeErrCh     = make(chan error, 1)
	)
	go func() {
		chunk := make([]byte, 64<<10)
		for {
			writeEnteredAt.Store(time.Now().UnixNano())
			inWrite.Store(true)
			_, werr := qp.Write(chunk)
			inWrite.Store(false)
			if werr != nil {
				writeErrCh <- werr
				return
			}
			writesDone.Add(1)
		}
	}()

	// Wait until the writer goroutine has remained inside a single qp.Write call
	// for >= 100ms (stalled on QUIC flow control, not transiently preempted).
	deadline := time.NewTimer(4 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	blocked := false
	for !blocked {
		select {
		case werr := <-writeErrCh:
			_ = qp.Close()
			t.Fatalf("writer exited unexpectedly before blocking on flow control: %v", werr)
		case <-deadline.C:
			_ = qp.Close()
			t.Fatalf("writer never blocked on flow control (writesDone=%d)", writesDone.Load())
		case <-ticker.C:
			n := writesDone.Load()
			entered := writeEnteredAt.Load()
			if n > 0 && inWrite.Load() && entered > 0 &&
				time.Since(time.Unix(0, entered)) >= 100*time.Millisecond &&
				writesDone.Load() == n {
				blocked = true
			}
		}
	}

	closeStart := time.Now()
	if err := qp.Close(); err != nil {
		t.Fatalf("quicPipe.Close: %v", err)
	}
	// 500ms / 1s give generous -race CI headroom while still staying far below
	// the 5s safety write deadline if SetWriteDeadline were omitted.
	closeElapsed := time.Since(closeStart)
	if closeElapsed >= 500*time.Millisecond {
		t.Fatalf("quicPipe.Close took %v, want < 500ms (no unconditional flush wait)", closeElapsed)
	}

	select {
	case werr := <-writeErrCh:
		if werr == nil {
			t.Fatal("blocked Write returned nil error after Close")
		}
		if unblocked := time.Since(closeStart); unblocked >= time.Second {
			t.Fatalf("blocked Write took %v to unblock after Close, want < 1s", unblocked)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("blocked Write did not unblock after quicPipe.Close")
	}
}

// TestResumeCloseFlushesFrameCloseAgainstRealListener exercises the real
// listener.Listener + handleQUIC path to verify that closing a direct-QUIC
// resume connection delivers frameClose and tears down both sides in ~1 RTT
// without a 250ms mutual standoff, and that 70 sequential connections do not
// exhaust MaxSessions (64).
func TestResumeCloseFlushesFrameCloseAgainstRealListener(t *testing.T) {
	// Not t.Parallel(): 70 sequential QUIC handshakes under -race should not
	// contend with the sister 70-conn test or other parallel QUIC tests.

	key := testHostKey(t)
	handlerDone := make(chan time.Time, 8)
	dl, err := listener.New(listener.Config{
		HostKey:     key,
		Stun:        listener.StunConfig{Primary: "off"},
		DisableMDNS: true,
		Log:         io.Discard,
		OnStream: func(_ context.Context, c net.Conn) {
			defer c.Close()
			_, _ = io.Copy(c, c)
			handlerDone <- time.Now()
		},
	})
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	dlCtx, dlCancel := context.WithCancel(context.Background())
	go dl.Start(dlCtx)
	t.Cleanup(func() {
		dlCancel()
		_ = dl.Close()
	})

	dialReal := func(tok string) net.Conn {
		t.Helper()
		dl.HandlePunch(dlCtx, link.PunchReq{Token: tok})
		logBuf := &syncLogBuffer{}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		conn, err := Dial(ctx, Config{
			Relay:          "relay",
			Target:         "gpu.tunn",
			Port:           "22",
			StunPrimary:    "off",
			Log:            logBuf,
			Debug:          true,
			HeadStart:      3 * time.Second,
			LANDialTimeout: 5 * time.Second,
			learnPeer: func(context.Context) (peer, error) {
				return peer{
					resume:  true,
					hostPub: key.Public().(ed25519.PublicKey),
					cands:   []link.Candidate{{Type: "host", Host: "127.0.0.1", Port: dl.Port()}},
					token:   tok,
				}, nil
			},
			RelayTransport: newFailingRelayTransport(),
			Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
				return nil, func() {}
			},
		})
		if err != nil {
			busy, _ := dl.BusyResumeSessions(time.Minute)
			t.Fatalf("Dial(%s) failed (busy=%d): %v\nlog:\n%s", tok, busy, err, logBuf.String())
		}
		return conn
	}

	// Single-connection latency check: must complete well below the 250ms
	// standoff bound on both client Close() and server OnStream handler exit.
	{
		conn := dialReal("tok-real-latency")
		const msg = "hello-real-listener"
		if _, err := io.WriteString(conn, msg); err != nil {
			_ = conn.Close()
			t.Fatalf("Write: %v", err)
		}
		buf := make([]byte, len(msg))
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(conn, buf); err != nil {
			_ = conn.Close()
			t.Fatalf("ReadFull: %v", err)
		}
		if string(buf) != msg {
			_ = conn.Close()
			t.Fatalf("echo = %q, want %q", buf, msg)
		}

		closeStart := time.Now()
		if err := conn.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		// Generous 1s CI/-race budget still catches hung closes and 15m GraceTTL leaks.
		closeElapsed := time.Since(closeStart)
		if closeElapsed >= time.Second {
			t.Fatalf("conn.Close() took %v, want < 1s", closeElapsed)
		}

		select {
		case doneAt := <-handlerDone:
			if handlerElapsed := doneAt.Sub(closeStart); handlerElapsed >= time.Second {
				t.Fatalf("OnStream handler exited %v after Close, want < 1s", handlerElapsed)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for OnStream handler to exit after Close")
		}

		eventually(t, 2*time.Second, "listener BusyResumeSessions == 0 after Close", func() bool {
			n, _ := dl.BusyResumeSessions(time.Minute)
			return n == 0
		})
	}

	// Sequential 70-connection check against the same real Listener
	// (ServerDefaults MaxSessions=64, DefaultGraceTTL=15m).
	const totalConns = 70
	for i := range totalConns {
		conn := dialReal(fmt.Sprintf("tok-real-seq-%02d", i))
		msg := fmt.Sprintf("seq-%02d", i)
		if _, err := io.WriteString(conn, msg); err != nil {
			_ = conn.Close()
			t.Fatalf("iter %d: Write: %v", i+1, err)
		}
		buf := make([]byte, len(msg))
		_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
		if _, err := io.ReadFull(conn, buf); err != nil {
			_ = conn.Close()
			t.Fatalf("iter %d: ReadFull: %v", i+1, err)
		}
		if string(buf) != msg {
			_ = conn.Close()
			t.Fatalf("iter %d: echo = %q, want %q", i+1, buf, msg)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("iter %d: Close: %v", i+1, err)
		}
		select {
		case <-handlerDone:
		case <-time.After(time.Second):
			t.Fatalf("iter %d: OnStream handler did not exit after Close", i+1)
		}
		eventually(t, time.Second, fmt.Sprintf("iter %d/%d: BusyResumeSessions == 0", i+1, totalConns), func() bool {
			n, _ := dl.BusyResumeSessions(time.Minute)
			return n == 0
		})
	}
}

// TestResumeConnCloseFlushesBeforeCancel pins the ordering in resumeConn.Close:
// CloseWithFlush must run before cancel(). The underlying transport closes as
// soon as the session context is cancelled, so inverting the order would tear
// down the pipe before frameClose is delivered and leave the server session
// detached for DefaultGraceTTL (15m).
func TestResumeConnCloseFlushesBeforeCancel(t *testing.T) {
	t.Parallel()

	mgr := resume.NewManager(resume.ServerDefaults())
	t.Cleanup(func() { _ = mgr.Close() })

	go func() {
		for {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			go func(c *resume.VirtualConn) {
				defer c.Close()
				_, _ = io.Copy(c, c)
			}(vc)
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)

	var dialCount atomic.Int32
	cl, err := resume.NewClient(func() (net.Conn, error) {
		if dialCount.Add(1) > 1 {
			return nil, net.ErrClosed
		}
		c, s := net.Pipe()
		go func() { _ = mgr.Serve(s) }()
		// Tie the client transport lifetime directly to ctx so cancelling ctx
		// before CloseWithFlush immediately drops the pipe.
		go func() {
			<-ctx.Done()
			_ = c.Close()
		}()
		return c, nil
	}, resume.ClientDefaults())
	if err != nil {
		t.Fatalf("resume.NewClient: %v", err)
	}

	runDone := make(chan error, 1)
	go func() { runDone <- cl.Run(ctx) }()

	select {
	case <-cl.Ready():
	case err := <-runDone:
		t.Fatalf("cl.Run exited before Ready: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for cl.Ready")
	}

	// Echo one byte to ensure OPEN/OK has completed on both sides.
	if _, err := cl.Conn().Write([]byte("x")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	var b [1]byte
	_ = cl.Conn().SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := io.ReadFull(cl.Conn(), b[:]); err != nil {
		t.Fatalf("ReadFull: %v", err)
	}
	if mgr.SessionCount() != 1 {
		t.Fatalf("SessionCount = %d, want 1", mgr.SessionCount())
	}

	closedUpgrade := make(chan struct{})
	close(closedUpgrade)
	rc := &resumeConn{
		Conn:        cl.Conn(),
		cl:          cl,
		r:           &runner{cfg: Config{Log: io.Discard}},
		cancel:      cancel,
		runDone:     runDone,
		upgradeDone: closedUpgrade,
		bgWG:        &sync.WaitGroup{},
		closed:      make(chan struct{}),
	}

	if err := rc.Close(); err != nil {
		t.Fatalf("resumeConn.Close: %v", err)
	}

	eventually(t, 2*time.Second, "mgr.SessionCount() == 0 after resumeConn.Close", func() bool {
		return mgr.SessionCount() == 0
	})
}
