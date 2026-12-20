package dial

import (
	"context"
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/resume"
)

// TestResumeSequentialCloseDoesNotExhaustMaxSessions verifies that >64
// sequential short resume sessions against a single node Manager with
// ServerDefaults() (MaxSessions=64, DefaultGraceTTL=15m) each flush frameClose
// on Close() so the node drops the session promptly instead of leaving it
// detached until GraceTTL and rejecting the 65th OPEN with codeFull.
func TestResumeSequentialCloseDoesNotExhaustMaxSessions(t *testing.T) {
	t.Parallel()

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
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		conn, err := Dial(ctx, Config{
			Relay:        "relay",
			Target:       "gpu.tunn",
			Port:         "22",
			StunPrimary:  "off",
			Log:          io.Discard,
			HeadStart:    3 * time.Second,
			learnPeer:    resumePeerSeam(key, node.Port, true),
			startRelayFn: func(context.Context, chan<- *winner) {},
			Subscribe: func(context.Context) (<-chan link.NetChange, func()) {
				return nil, func() {}
			},
		})
		cancel()
		if err != nil {
			t.Fatalf("iter %d/%d: Dial failed (SessionCount=%d): %v", i+1, totalConns, mgr.SessionCount(), err)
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

// TestQuicPipeCloseFlushesBufferedData verifies that quicPipe.Close allows
// buffered stream bytes written immediately before Close to reach the peer
// before sending CONNECTION_CLOSE.
func TestQuicPipeCloseFlushesBufferedData(t *testing.T) {
	t.Parallel()

	type readResult struct {
		data string
		err  error
	}
	gotCh := make(chan readResult, 1)

	key := testHostKey(t)
	node := startTestNode(t, key, "tok-flush", func(c net.Conn) {
		defer c.Close()
		// Delay reading slightly so a Close() that immediately sends
		// CONNECTION_CLOSE without flushing would race and drop bytes.
		time.Sleep(30 * time.Millisecond)
		b, err := io.ReadAll(c)
		gotCh <- readResult{data: string(b), err: err}
	})

	r := newPeerRelayRunner(t, Config{Target: "x", Log: io.Discard}, &stubRelayTransport{})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := r.initUDP(ctx, &r.waiter); err != nil {
		t.Fatalf("initUDP: %v", err)
	}
	t.Cleanup(r.shutdownUDP)

	qconn, err := r.dialQUIC(ctx, &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: node.Port}, pinTLSDirect(key.Public().(ed25519.PublicKey), "tok-flush", 0), quicConfig(), false)
	if err != nil {
		t.Fatalf("dialQUIC: %v", err)
	}
	st, err := qconn.OpenStreamSync(ctx)
	if err != nil {
		_ = qconn.CloseWithError(0, "")
		t.Fatalf("OpenStreamSync: %v", err)
	}

	qp := &quicPipe{st: st, conn: qconn}
	const want = "final-close-frame"
	if _, err := io.WriteString(qp, want); err != nil {
		_ = qp.Close()
		t.Fatalf("Write: %v", err)
	}
	if err := qp.Close(); err != nil {
		t.Fatalf("quicPipe.Close: %v", err)
	}

	select {
	case res := <-gotCh:
		if res.err != nil {
			t.Fatalf("server ReadAll error = %v, want nil", res.err)
		}
		if res.data != want {
			t.Fatalf("server got %q, want %q", res.data, want)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for server to receive flushed data")
	}
}
