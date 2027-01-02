package ssh443

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
)

// pipeListener is a one-shot net.Listener that hands a single net.Pipe server
// conn to http.Server and then exits Accept cleanly with net.ErrClosed.
type pipeListener struct {
	ch     chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener(srv net.Conn) *pipeListener {
	ch := make(chan net.Conn, 1)
	ch <- srv
	return &pipeListener{ch: ch, closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c, ok := <-l.ch:
		if !ok {
			return nil, net.ErrClosed
		}
		close(l.ch)
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *pipeListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 443}
}

// dialPipeWSConn establishes a real coder/websocket handshake over an
// in-memory net.Pipe (compatible with testing/synctest and deterministic
// backpressure tests). wrapClient, when non-nil, wraps the client pipe conn
// before HTTP upgrade. The returned cleanup closes the client conn and waits
// for the server handler goroutine to finish.
func dialPipeWSConn(
	t *testing.T,
	acceptOpts *websocket.AcceptOptions,
	serve func(ctx context.Context, srvWS *websocket.Conn),
	wrapClient func(net.Conn) net.Conn,
) (*wsConn, func()) {
	t.Helper()
	srvPipe, cliPipe := net.Pipe()
	clientTransportConn := cliPipe
	if wrapClient != nil {
		clientTransportConn = wrapClient(cliPipe)
	}

	ln := newPipeListener(srvPipe)
	srvDone := make(chan struct{})
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			opts := &websocket.AcceptOptions{InsecureSkipVerify: true}
			if acceptOpts != nil {
				cp := *acceptOpts
				cp.InsecureSkipVerify = true
				opts = &cp
			}
			ws, err := websocket.Accept(w, r, opts)
			if err != nil {
				return
			}
			defer ws.CloseNow()
			serve(r.Context(), ws)
		}),
	}
	go func() {
		defer close(srvDone)
		_ = srv.Serve(ln)
	}()

	tr := &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(context.Context, string, string) (net.Conn, error) {
			return clientTransportConn, nil
		},
	}
	ws, _, err := websocket.Dial(context.Background(), "ws://pipe.test/", &websocket.DialOptions{
		HTTPClient: &http.Client{Transport: tr},
	})
	if err != nil {
		_ = ln.Close()
		_ = srvPipe.Close()
		_ = cliPipe.Close()
		<-srvDone
		t.Fatalf("websocket.Dial over pipe: %v", err)
	}
	c := newWSConn(ws, clientTransportConn.LocalAddr(), clientTransportConn.RemoteAddr())
	cleanup := func() {
		_ = c.Close()
		_ = ln.Close()
		_ = srvPipe.Close()
		<-c.pingDone
		<-srvDone
	}
	return c, cleanup
}

// TestConnIdlePingKeepalive verifies:
//  1. An idle wsConn sends a WebSocket Ping after pingIdleInterval.
//  2. An active wsConn sending/receiving data does NOT send spurious Pings.
//  3. Both local Close() and remote StatusNormalClosure promptly terminate keepaliveLoop.
func TestConnIdlePingKeepalive(t *testing.T) {
	t.Run("idle_sends_ping_and_local_close_stops_loop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			pinged := make(chan struct{}, 1)
			c, cleanup := dialPipeWSConn(t, &websocket.AcceptOptions{
				OnPingReceived: func(context.Context, []byte) bool {
					select {
					case pinged <- struct{}{}:
					default:
					}
					return true
				},
			}, func(ctx context.Context, srvWS *websocket.Conn) {
				for {
					if _, _, err := srvWS.Read(ctx); err != nil {
						return
					}
				}
			}, nil)

			// Pump reads on the client side (as SSH/Splice does) so coder/websocket
			// processes the server's Pong reply.
			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				_, _ = io.Copy(io.Discard, c)
			}()

			<-pinged
			cleanup()
			<-readDone
		})
	})

	t.Run("active_conn_no_spurious_pings", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var pings atomic.Int32
			const writes = 6
			srvErr := make(chan error, 1)
			c, cleanup := dialPipeWSConn(t, &websocket.AcceptOptions{
				OnPingReceived: func(context.Context, []byte) bool {
					pings.Add(1)
					return true
				},
			}, func(ctx context.Context, srvWS *websocket.Conn) {
				for range writes {
					typ, data, err := srvWS.Read(ctx)
					if err != nil {
						srvErr <- err
						return
					}
					if typ != websocket.MessageBinary || string(data) != "hi" {
						srvErr <- errors.New("unexpected payload")
						return
					}
				}
				srvErr <- nil
				for {
					if _, _, err := srvWS.Read(ctx); err != nil {
						return
					}
				}
			}, nil)

			step := pingIdleInterval / 3
			for range writes {
				time.Sleep(step)
				if _, err := c.Write([]byte("hi")); err != nil {
					cleanup()
					t.Fatalf("write: %v", err)
				}
			}
			if err := <-srvErr; err != nil {
				cleanup()
				t.Fatalf("server read: %v", err)
			}
			if got := pings.Load(); got != 0 {
				cleanup()
				t.Fatalf("active conn sent %d pings, want 0", got)
			}
			cleanup()
		})
	})

	t.Run("remote_close_stops_loop", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, cleanup := dialPipeWSConn(t, nil, func(ctx context.Context, srvWS *websocket.Conn) {
				_ = srvWS.Close(websocket.StatusNormalClosure, "")
			}, nil)

			buf := make([]byte, 16)
			if _, err := c.Read(buf); err != io.EOF {
				cleanup()
				t.Fatalf("Read after remote close = %v, want io.EOF", err)
			}
			<-c.pingDone
			cleanup()
		})
	})
}

// TestConnPeerCloseWithoutCloseFrameReturnsEOF verifies that when the peer
// closes the underlying transport at a frame boundary without sending a
// WebSocket Close frame (e.g. CloseNow or a server NetConn.Close that cancels
// its readCtx before writing a Close frame), wsConn.Read returns bare io.EOF
// (not coder/websocket's wrapped EOF error), io.Copy finishes cleanly, and
// keepaliveLoop exits promptly.
func TestConnPeerCloseWithoutCloseFrameReturnsEOF(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c, cleanup := dialPipeWSConn(t, nil, func(ctx context.Context, srvWS *websocket.Conn) {
			_ = srvWS.Write(ctx, websocket.MessageBinary, []byte("hello-before-eof\n"))
			_ = srvWS.CloseNow()
		}, nil)
		defer cleanup()

		var out bytes.Buffer
		if _, err := io.Copy(&out, c); err != nil {
			t.Fatalf("io.Copy after peer CloseNow = %v, want nil (bare io.EOF)", err)
		}
		if out.String() != "hello-before-eof\n" {
			t.Fatalf("io.Copy output = %q, want %q", out.String(), "hello-before-eof\n")
		}
		if _, err := c.Read(make([]byte, 16)); err != io.EOF {
			t.Fatalf("post-EOF Read = %v, want bare io.EOF", err)
		}
		<-c.pingDone
	})
}

// blockingWriteConn wraps a net.Conn and, once armed, blocks Write until Close
// is called (modeling a half-open :443 socket with a full OS TCP send buffer).
type blockingWriteConn struct {
	net.Conn
	armed        atomic.Bool
	enteredWrite chan struct{}
	closed       chan struct{}
	enterOnce    sync.Once
	closeOnce    sync.Once
}

func (b *blockingWriteConn) Write(p []byte) (int, error) {
	if !b.armed.Load() {
		return b.Conn.Write(p)
	}
	b.enterOnce.Do(func() { close(b.enteredWrite) })
	<-b.closed
	return 0, net.ErrClosed
}

func (b *blockingWriteConn) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return b.Conn.Close()
}

// TestConnCloseUnblocksBlockedWritePromptly verifies that wsConn.Close() does
// not stall behind a goroutine stuck inside Write() on a backpressured conn,
// returns in <100ms, and immediately unblocks the stalled writer.
func TestConnCloseUnblocksBlockedWritePromptly(t *testing.T) {
	orig := pingIdleInterval
	pingIdleInterval = 0
	t.Cleanup(func() { pingIdleInterval = orig })

	var bw *blockingWriteConn
	c, cleanup := dialPipeWSConn(t, nil, func(ctx context.Context, srvWS *websocket.Conn) {
		for {
			if _, _, err := srvWS.Read(ctx); err != nil {
				return
			}
		}
	}, func(raw net.Conn) net.Conn {
		bw = &blockingWriteConn{
			Conn:         raw,
			enteredWrite: make(chan struct{}),
			closed:       make(chan struct{}),
		}
		return bw
	})
	defer cleanup()

	bw.armed.Store(true)

	writeErr := make(chan error, 1)
	go func() {
		_, err := c.Write([]byte("stuck payload"))
		writeErr <- err
	}()

	select {
	case <-bw.enteredWrite:
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not reach underlying conn")
	}

	start := time.Now()
	_ = c.Close()
	if closeElapsed := time.Since(start); closeElapsed >= 100*time.Millisecond {
		t.Fatalf("Close() blocked for %v while Write() was stuck, want <100ms", closeElapsed)
	}

	select {
	case err := <-writeErr:
		if err == nil {
			t.Fatal("blocked Write() returned nil after Close(), want error")
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("blocked Write() did not unblock within 100ms after Close()")
	}
}

// TestConnCloseUnDrainedPipeBounded verifies that Close() uses CloseNow()
// rather than a blocking close handshake, returning in <100ms even when the
// peer stops draining an unbuffered net.Pipe().
func TestConnCloseUnDrainedPipeBounded(t *testing.T) {
	orig := pingIdleInterval
	pingIdleInterval = 0
	t.Cleanup(func() { pingIdleInterval = orig })

	releaseSrv := make(chan struct{})
	c, cleanup := dialPipeWSConn(t, nil, func(ctx context.Context, srvWS *websocket.Conn) {
		// Deliberately do not read from srvWS so the pipe is un-drained.
		<-releaseSrv
	}, nil)
	defer func() {
		close(releaseSrv)
		cleanup()
	}()

	start := time.Now()
	_ = c.Close()
	if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
		t.Fatalf("Close() on un-drained pipe took %v, want <100ms", elapsed)
	}
}

// TestConnPostCloseReadReturnsEOF verifies both post-Close Read and an
// in-flight blocked Read return io.EOF cleanly when the conn is closed locally.
func TestConnPostCloseReadReturnsEOF(t *testing.T) {
	orig := pingIdleInterval
	pingIdleInterval = 0
	t.Cleanup(func() { pingIdleInterval = orig })

	synctest.Test(t, func(t *testing.T) {
		c, cleanup := dialPipeWSConn(t, nil, func(ctx context.Context, srvWS *websocket.Conn) {
			for {
				if _, _, err := srvWS.Read(ctx); err != nil {
					return
				}
			}
		}, nil)
		defer cleanup()

		readErr := make(chan error, 1)
		go func() {
			buf := make([]byte, 16)
			_, err := c.Read(buf)
			readErr <- err
		}()

		synctest.Wait()
		_ = c.Close()

		select {
		case err := <-readErr:
			if err != io.EOF {
				t.Fatalf("in-flight Read after Close = %v, want io.EOF", err)
			}
		case <-time.After(time.Second):
			t.Fatal("in-flight Read did not unblock after Close()")
		}

		if _, err := c.Read(make([]byte, 16)); err != io.EOF {
			t.Fatalf("post-Close Read = %v, want io.EOF", err)
		}
	})
}

// TestConnLargeWriteAndReadLimit verifies wsConn accepts messages well above
// coder/websocket's 32 KiB default (e.g. 96 KiB) while rejecting messages
// larger than maxFramePayload (1 MiB).
func TestConnLargeWriteAndReadLimit(t *testing.T) {
	orig := pingIdleInterval
	pingIdleInterval = 0
	t.Cleanup(func() { pingIdleInterval = orig })

	c, cleanup := dialPipeWSConn(t, nil, func(ctx context.Context, srvWS *websocket.Conn) {
		srvWS.SetReadLimit(maxFramePayload * 2)
		for {
			typ, data, err := srvWS.Read(ctx)
			if err != nil {
				return
			}
			if string(data) == "send-oversized" {
				_ = srvWS.Write(ctx, websocket.MessageBinary, make([]byte, maxFramePayload+1))
				return
			}
			if err := srvWS.Write(ctx, typ, data); err != nil {
				return
			}
		}
	}, nil)
	defer cleanup()

	payload := bytes.Repeat([]byte{0x5A}, 96<<10) // 96 KiB (> 32 KiB default)
	if n, err := c.Write(payload); err != nil || n != len(payload) {
		t.Fatalf("Write(96 KiB) = (%d, %v), want (%d, nil)", n, err, len(payload))
	}
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("ReadFull(96 KiB): %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("96 KiB round-trip mismatch")
	}

	if _, err := c.Write([]byte("send-oversized")); err != nil {
		t.Fatalf("Write(trigger): %v", err)
	}
	_, err := io.Copy(io.Discard, c)
	if err == nil || errors.Is(err, io.EOF) {
		t.Fatalf("oversized (>1 MiB) message read err = %v, want non-EOF read-limit error", err)
	}
}

// TestDialPreservesRealLocalAndRemoteAddr verifies DialWS surfaces the real
// underlying TCP LocalAddr and RemoteAddr rather than coder/websocket's
// synthetic "websocket/unknown-addr".
func TestDialPreservesRealLocalAndRemoteAddr(t *testing.T) {
	t.Parallel()
	key := testSigner(t)
	addr, _ := startRelay(t, key)

	conn, err := DialWS(context.Background(), addr, key)
	if err != nil {
		t.Fatalf("DialWS: %v", err)
	}
	defer conn.Close()

	if got := conn.LocalAddr(); got == nil || got.Network() != "tcp" || got.String() == "websocket/unknown-addr" {
		t.Fatalf("LocalAddr = %v (%s), want real tcp addr", got, got.Network())
	}
	if got := conn.RemoteAddr(); got == nil || got.Network() != "tcp" || got.String() != addr {
		t.Fatalf("RemoteAddr = %v (%s), want tcp %s", got, got.Network(), addr)
	}
}

type stubNetConn struct{}

func (stubNetConn) Read([]byte) (int, error)         { return 0, io.EOF }
func (stubNetConn) Write(p []byte) (int, error)      { return len(p), nil }
func (stubNetConn) Close() error                     { return nil }
func (stubNetConn) LocalAddr() net.Addr              { return &net.TCPAddr{} }
func (stubNetConn) RemoteAddr() net.Addr             { return &net.TCPAddr{} }
func (stubNetConn) SetDeadline(time.Time) error      { return nil }
func (stubNetConn) SetReadDeadline(time.Time) error  { return nil }
func (stubNetConn) SetWriteDeadline(time.Time) error { return nil }
