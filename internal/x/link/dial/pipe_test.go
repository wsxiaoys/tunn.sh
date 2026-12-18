package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
	"tunn.sh/internal/x/netiface"
)

type pipeDuplex struct{ net.Conn }

func (d pipeDuplex) CloseWrite() error { return nil }

type notifyWriter struct {
	mu   sync.Mutex
	buf  bytes.Buffer
	once sync.Once
	seen chan struct{}
}

func (w *notifyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	n, err := w.buf.Write(p)
	w.mu.Unlock()
	if n > 0 {
		w.once.Do(func() { close(w.seen) })
	}
	return n, err
}

func (w *notifyWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// TestPipeResumeNoGoroutineLeakOnEOF verifies that when a resume conn exits
// normally on remote EOF and is closed while the caller's setup context stays
// uncancelled, no background goroutine leaks waiting on ctx.Done().
//
// Inside testing/synctest.Test, any goroutine spawned in the bubble that is
// still blocked when the bubble returns fails the test immediately.
func TestPipeResumeNoGoroutineLeakOnEOF(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		// Keep parentCtx uncancelled across the entire synctest bubble so a
		// leaked goroutine waiting on parentCtx.Done() stays blocked and trips
		// synctest's goroutine-leak detector.
		parentCtx, parentCancel := context.WithCancel(context.Background())
		_ = parentCancel

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()

		cConn, sConn := net.Pipe()
		defer sConn.Close()

		out := &notifyWriter{seen: make(chan struct{})}

		go func() {
			_ = mgr.Serve(sConn)
		}()
		go func() {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			_, _ = io.WriteString(vc, "bye")
			<-out.seen
			_ = vc.Close()
		}()

		r := &runner{
			cfg: Config{
				Log: io.Discard,
				Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
					return nil, func() {}
				},
			},
			localAddrsFn: func() []netiface.Addr { return nil },
			upgradeKick:  make(chan struct{}, 1),
			degradeWake:  make(chan struct{}, 1),
		}

		w := &winner{
			kind: "direct",
			rw:   pipeDuplex{cConn},
		}
		conn, err := r.openResume(parentCtx, w, nil)
		if err != nil {
			t.Fatalf("openResume returned %v, want nil", err)
		}
		// CloseWrite on a resume conn must be a strict no-op returning nil
		// (never closing the session).
		cw, ok := conn.(interface{ CloseWrite() error })
		if !ok {
			t.Fatal("resume conn does not implement CloseWrite() error")
		}
		if err := cw.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite returned %v, want nil", err)
		}
		if _, err := io.Copy(out, conn); err != nil {
			t.Fatalf("Copy returned %v, want nil", err)
		}
		if err := conn.Close(); err != nil {
			t.Fatalf("Close returned %v, want nil", err)
		}
		if got := out.String(); got != "bye" {
			t.Fatalf("stdout = %q, want %q", got, "bye")
		}
		// Close mgr and sConn before the bubble returns so server-side
		// goroutines exit cleanly; parentCtx remains uncancelled.
		_ = mgr.Close()
		_ = sConn.Close()
		synctest.Wait()
	})
}

// TestOpenResumeSurvivesSetupCtxCancel verifies the two-context lifecycle:
// cancelling the setup ctx passed to openResume after it returns does NOT tear
// down the live session; conn.Close() tears down all background goroutines
// synchronously with zero leaks.
func TestOpenResumeSurvivesSetupCtxCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		setupCtx, setupCancel := context.WithCancel(context.Background())

		mgr := resume.NewManager(resume.ServerDefaults())
		defer mgr.Close()

		cConn, sConn := net.Pipe()
		defer sConn.Close()

		go func() { _ = mgr.Serve(sConn) }()
		go func() {
			vc, err := mgr.Accept()
			if err != nil {
				return
			}
			_, _ = io.Copy(vc, vc)
			_ = vc.Close()
		}()

		r := &runner{
			cfg: Config{
				Log: io.Discard,
				Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
					return nil, func() {}
				},
			},
			localAddrsFn: func() []netiface.Addr { return nil },
			upgradeKick:  make(chan struct{}, 1),
			degradeWake:  make(chan struct{}, 1),
		}

		w := &winner{kind: "direct", rw: pipeDuplex{cConn}}
		conn, err := r.openResume(setupCtx, w, nil)
		if err != nil {
			t.Fatalf("openResume: %v", err)
		}

		// Cancel setupCtx immediately after openResume returns.
		setupCancel()

		// Session must still echo bytes cleanly.
		if _, err := io.WriteString(conn, "still-alive"); err != nil {
			t.Fatalf("Write after setupCtx cancel: %v", err)
		}
		buf := make([]byte, len("still-alive"))
		if _, err := io.ReadFull(conn, buf); err != nil {
			t.Fatalf("ReadFull after setupCtx cancel: %v", err)
		}
		if string(buf) != "still-alive" {
			t.Fatalf("got %q, want %q", buf, "still-alive")
		}

		if err := conn.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		_ = mgr.Close()
		_ = sConn.Close()
		synctest.Wait()
	})
}

type closeTrackingPacketConn struct {
	net.PacketConn
	once   sync.Once
	closed chan struct{}
}

func (c *closeTrackingPacketConn) Close() error {
	err := c.PacketConn.Close()
	c.once.Do(func() { close(c.closed) })
	return err
}

// TestDialDirectConnNetConnAndLifecycle verifies that Dial on a non-resume
// direct QUIC link returns a full net.Conn (LocalAddr, RemoteAddr, deadlines,
// CloseWrite, clean io.EOF on peer close), survives setup-ctx cancellation,
// and synchronously tears down its UDP socket on conn.Close().
func TestDialDirectConnNetConnAndLifecycle(t *testing.T) {
	t.Parallel()
	node := startTestNode(t, testHostKey(t), "", echoBackend)
	resp := punchRespJSON(node.hostKeyLine, "host", "127.0.0.1", node.port)
	tr := &fakeRelayTransport{punchResp: resp, relayBanner: false}

	sockClosed := make(chan struct{})
	setupCtx, setupCancel := context.WithTimeout(context.Background(), 10*time.Second)
	conn, err := Dial(setupCtx, Config{
		Relay: "relay", Target: "gpu.tunn", Port: "22",
		StunPrimary:    "off",
		Log:            io.Discard,
		HeadStart:      3 * time.Second,
		RelayTransport: tr,
		newSocket: func() (net.PacketConn, error) {
			pc, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			if err != nil {
				return nil, err
			}
			return &closeTrackingPacketConn{PacketConn: pc, closed: sockClosed}, nil
		},
	})
	if err != nil {
		setupCancel()
		t.Fatalf("Dial: %v", err)
	}
	// Cancel setupCtx immediately: conn must remain alive.
	setupCancel()

	if conn.LocalAddr() == nil || conn.RemoteAddr() == nil {
		t.Fatalf("LocalAddr=%v RemoteAddr=%v; want non-nil", conn.LocalAddr(), conn.RemoteAddr())
	}

	// SetReadDeadline must bound a read when nothing has been echoed yet.
	if err := conn.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	var one [1]byte
	if _, err := conn.Read(one[:]); err == nil {
		t.Fatal("Read with short deadline succeeded, want timeout")
	} else {
		var ne net.Error
		if !errors.As(err, &ne) || !ne.Timeout() {
			t.Fatalf("Read error = %v, want net.Error timeout", err)
		}
	}
	if err := conn.SetReadDeadline(time.Time{}); err != nil {
		t.Fatalf("clear SetReadDeadline: %v", err)
	}
	if err := conn.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}

	if _, err := io.WriteString(conn, "ping\n"); err != nil {
		t.Fatalf("Write: %v", err)
	}
	cw, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		t.Fatal("direct conn does not implement CloseWrite() error")
	}
	if err := cw.CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	got, err := io.ReadAll(conn)
	if err != nil {
		t.Fatalf("ReadAll (expecting clean io.EOF): %v", err)
	}
	if string(got) != "ping\n" {
		t.Fatalf("echo = %q, want %q", got, "ping\n")
	}

	if err := conn.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case <-sockClosed:
	default:
		t.Fatal("UDP socket was not synchronously closed by conn.Close()")
	}
}

// TestEarlyLinkPreservesSeparateDeadlinesAcross0RTTRejection verifies that
// earlyLink re-applies separate readDeadline and writeDeadline onto the
// recovered 1-RTT stream after a 0-RTT rejection.
func TestEarlyLinkPreservesSeparateDeadlinesAcross0RTTRejection(t *testing.T) {
	t.Parallel()
	const d = 20 * time.Millisecond
	key := testHostKey(t)
	pub := key.Public().(ed25519.PublicKey)
	var tk1, tk2 [32]byte
	tk1[0] = 31
	tk2[0] = 32

	simA := startEarlySim(t, key, tk1, true, d, echoBackend)
	cacheStore := newMemCacheStore()
	r := earlyRunner(t, d, cacheStore)
	cache := r.ticketCacheFor(pub)

	w1, _, err := echoTrip(t, r, link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: simA.port}, "tok-a", pinTLSDirectCached(pub, "tok-a", 0, cache))
	if err != nil {
		t.Fatalf("warm dial: %v", err)
	}
	_ = simA.awaitUsed(t)
	waitTicket(t, cache)
	_ = w1.rw.Close()
	simA.close()

	// Rotated ticket key forces 0-RTT rejection; backend drains without writing
	// so Read must hit the preserved readDeadline (not the far writeDeadline).
	simB := startEarlySim(t, key, tk2, true, d, func(c net.Conn) {
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
	})
	defer simB.close()

	cand := link.Candidate{Type: "srflx", Host: "127.0.0.1", Port: simB.port}
	tlsx := pinTLSDirectCached(pub, "tok-b", 0, cache)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	w2, err := r.dialWinner(ctx, cand, "direct", "tok-b", tlsx, nil, true)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	defer w2.rw.Close()
	qp, ok := w2.rw.(*quicPipe)
	if !ok || qp.early == nil {
		t.Fatalf("expected *quicPipe with earlyLink, got %T", w2.rw)
	}

	if err := qp.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatalf("SetWriteDeadline: %v", err)
	}
	if err := qp.SetReadDeadline(time.Now().Add(250 * time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline: %v", err)
	}
	if _, err := qp.Write([]byte("trigger")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	start := time.Now()
	var buf [8]byte
	_, err = qp.Read(buf[:])
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("Read succeeded, want readDeadline timeout")
	}
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("Read error = %v, want net.Error timeout", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("Read took %s; readDeadline was not preserved across 0-RTT recovery", elapsed)
	}
	if u := simB.awaitUsed(t); u {
		t.Fatal("expected 0-RTT rejection on rotated ticket key")
	}
}
