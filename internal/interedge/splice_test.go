package interedge

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"
)

type deadlineOrderCloser struct {
	mu       sync.Mutex
	events   []string
	deadline time.Time
}

func (c *deadlineOrderCloser) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = t
	c.events = append(c.events, "set-deadline")
	return nil
}

func (c *deadlineOrderCloser) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, "close")
	return nil
}

type readDeadlineOnlyCloser struct {
	mu       sync.Mutex
	events   []string
	deadline time.Time
}

func (c *readDeadlineOnlyCloser) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = t
	c.events = append(c.events, "set-read-deadline")
	return nil
}

func (c *readDeadlineOnlyCloser) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, "close")
	return nil
}

func TestAbortStream(t *testing.T) {
	t.Parallel()

	t.Run("nil_noop", func(t *testing.T) {
		t.Parallel()
		AbortStream(nil)
	})

	t.Run("set_deadline_before_close", func(t *testing.T) {
		t.Parallel()
		c := &deadlineOrderCloser{}
		AbortStream(c)
		if len(c.events) != 2 || c.events[0] != "set-deadline" || c.events[1] != "close" {
			t.Fatalf("events = %v, want [set-deadline close]", c.events)
		}
		if c.deadline.IsZero() || !c.deadline.Before(time.Now()) {
			t.Fatalf("deadline = %v, want non-zero past time", c.deadline)
		}
	})

	t.Run("set_read_deadline_fallback_before_close", func(t *testing.T) {
		t.Parallel()
		c := &readDeadlineOnlyCloser{}
		AbortStream(c)
		if len(c.events) != 2 || c.events[0] != "set-read-deadline" || c.events[1] != "close" {
			t.Fatalf("events = %v, want [set-read-deadline close]", c.events)
		}
		if c.deadline.IsZero() || !c.deadline.Before(time.Now()) {
			t.Fatalf("deadline = %v, want non-zero past time", c.deadline)
		}
	})

	t.Run("wakes_blocked_read_when_write_stalled", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		release := make(chan struct{})
		var relOnce sync.Once
		unblock := func() { relOnce.Do(func() { close(release) }) }

		// Allow the 12-byte OpenStream SYN frame to pass, then stall subsequent
		// writes (such as yamux Stream.Close's sendClose FIN frame).
		stalled := &stallAfterNConn{
			Conn:       c1,
			allowBytes: 12,
			release:    release,
			stalled:    make(chan struct{}),
		}
		cfg := yamuxcfg.Config()
		cfg.EnableKeepAlive = false
		cliSess, err := yamux.Client(stalled, cfg)
		if err != nil {
			t.Fatalf("yamux.Client: %v", err)
		}
		srvSess, err := yamux.Server(c2, cfg)
		if err != nil {
			t.Fatalf("yamux.Server: %v", err)
		}
		defer func() {
			unblock()
			_ = srvSess.Close()
			_ = cliSess.Close()
		}()

		accepted := make(chan *yamux.Stream, 1)
		go func() {
			st, err := srvSess.AcceptStream()
			if err == nil {
				accepted <- st
			}
		}()

		st, err := cliSess.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream: %v", err)
		}
		far := <-accepted
		defer far.Close()

		readDone := make(chan error, 1)
		readStarted := make(chan struct{})
		go func() {
			close(readStarted)
			_, rerr := st.Read(make([]byte, 16))
			readDone <- rerr
		}()
		<-readStarted

		go AbortStream(st)

		select {
		case rerr := <-readDone:
			if !errors.Is(rerr, yamux.ErrTimeout) {
				t.Fatalf("Read after AbortStream = %v, want yamux.ErrTimeout", rerr)
			}
		case <-time.After(500 * time.Millisecond):
			t.Fatal("AbortStream did not wake blocked Read while transport write was stalled")
		}
	})
}

func listenWithHandler(t *testing.T, addr, edgeID string, h Handler) *Listener {
	t.Helper()
	ln, err := Listen(addr, edgeID, h)
	if err != nil {
		t.Fatalf("Listen(%s, %s): %v", addr, edgeID, err)
	}
	t.Cleanup(func() {
		ln.CloseSessions()
		_ = ln.Close()
	})
	return ln
}

func TestPoolDialSplice(t *testing.T) {
	t.Parallel()

	t.Run("nil_pool", func(t *testing.T) {
		t.Parallel()
		var p *Pool
		st, edgeID, res, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: "127.0.0.1:1",
		})
		if err == nil || st != nil || edgeID != "" || res != "" {
			t.Fatalf("nil pool DialSplice = (%v, %q, %q, %v), want error", st, edgeID, res, err)
		}
	})

	t.Run("success_control_and_data_with_payload", func(t *testing.T) {
		t.Parallel()
		var (
			mu        sync.Mutex
			seenAddrs = map[string]bool{}
		)
		ln := listenWithHandler(t, freeAddr(t), "edge-b", func(st *yamux.Stream, peer string) {
			defer AbortStream(st)
			if peer != "edge-a" {
				return
			}
			open, err := ReadOpen(st)
			if err != nil {
				return
			}
			mu.Lock()
			seenAddrs[st.RemoteAddr().String()] = true
			mu.Unlock()
			if open.Room != "room-1" || open.Target != "node-1" {
				_ = WriteResult(st, ResultDenied)
				return
			}
			if err := WriteResult(st, ResultOK); err != nil {
				return
			}
			_, _ = io.Copy(st, st)
		})
		addr := ln.Addr().String()
		p := NewPool("edge-a")
		defer p.Close()

		ctrlSess, err := p.ControlSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("ControlSession: %v", err)
		}
		ctrlLocal := ctrlSess.LocalAddr().String()

		// 1. Control splice with pipelined payload.
		stCtrl, edgeID, res, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-b",
			Open:     Open{Room: "room-1", Target: "node-1", Kind: "punch", Caller: "caller-1"},
			Payload:  []byte("pipelined-hello\n"),
			Control:  true,
		})
		if err != nil {
			t.Fatalf("control DialSplice: %v", err)
		}
		defer AbortStream(stCtrl)
		if edgeID != "edge-b" || res != ResultOK {
			t.Fatalf("control DialSplice = (edge=%q, res=%q), want (edge-b, %q)", edgeID, res, ResultOK)
		}
		buf := make([]byte, len("pipelined-hello\n"))
		if _, err := io.ReadFull(stCtrl, buf); err != nil {
			t.Fatalf("read echoed payload: %v", err)
		}
		if string(buf) != "pipelined-hello\n" {
			t.Fatalf("echoed payload = %q, want %q", buf, "pipelined-hello\n")
		}
		mu.Lock()
		usedCtrl := seenAddrs[ctrlLocal]
		seenAddrs = map[string]bool{}
		mu.Unlock()
		if !usedCtrl {
			t.Fatal("Control: true splice did not use ControlSession")
		}

		// 2. Data splice without payload must use DataSession (not ControlSession)
		// and clear stream deadlines on ResultOK.
		stData, edgeID, res, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-b",
			Open:     Open{Room: "room-1", Target: "node-1", Kind: "ssh", Caller: "caller-1"},
			Control:  false,
			Timeout:  80 * time.Millisecond,
		})
		if err != nil {
			t.Fatalf("data DialSplice: %v", err)
		}
		defer AbortStream(stData)
		if edgeID != "edge-b" || res != ResultOK {
			t.Fatalf("data DialSplice = (edge=%q, res=%q), want (edge-b, %q)", edgeID, res, ResultOK)
		}
		mu.Lock()
		dataUsedCtrl := seenAddrs[ctrlLocal]
		mu.Unlock()
		if dataUsedCtrl {
			t.Fatal("Control: false splice unexpectedly used ControlSession")
		}
		// Wait past the short Open timeout to verify deadline was cleared.
		time.Sleep(110 * time.Millisecond)
		if _, err := io.WriteString(stData, "after-timeout"); err != nil {
			t.Fatalf("write after timeout: %v", err)
		}
		echo := make([]byte, len("after-timeout"))
		if _, err := io.ReadFull(stData, echo); err != nil {
			t.Fatalf("read after timeout (deadline not cleared?): %v", err)
		}
		if string(echo) != "after-timeout" {
			t.Fatalf("echo = %q, want %q", echo, "after-timeout")
		}
	})

	t.Run("peer_edge_id_mismatch_evict_and_retry", func(t *testing.T) {
		t.Parallel()
		addr := freeAddr(t)
		oldLn, err := Listen(addr, "edge-old", func(st *yamux.Stream, _ string) {
			defer AbortStream(st)
			_, _ = ReadOpen(st)
			_ = WriteResult(st, ResultOffline)
		})
		if err != nil {
			t.Fatalf("Listen old: %v", err)
		}
		defer func() {
			oldLn.CloseSessions()
			_ = oldLn.Close()
		}()

		p := NewPool("edge-a")
		defer p.Close()

		// Warm up the control session to edge-old.
		oldSess, err := p.ControlSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("ControlSession old: %v", err)
		}
		if oldSess.Edge != "edge-old" {
			t.Fatalf("oldSess.Edge = %q, want edge-old", oldSess.Edge)
		}

		// Stop accepting on oldLn (existing yamux session stays up, simulating a
		// draining edge) and bind edge-new on the same address.
		if err := oldLn.Close(); err != nil {
			t.Fatalf("oldLn.Close: %v", err)
		}
		listenWithHandler(t, addr, "edge-new", func(st *yamux.Stream, _ string) {
			defer AbortStream(st)
			if _, err := ReadOpen(st); err != nil {
				return
			}
			_ = WriteResult(st, ResultOK)
			_, _ = io.Copy(st, st)
		})

		st, edgeID, res, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-new",
			Open:     Open{Room: "r", Target: "n", Kind: "punch", Caller: "c"},
			Control:  true,
		})
		if err != nil {
			t.Fatalf("DialSplice after peer replacement: %v", err)
		}
		defer AbortStream(st)
		if edgeID != "edge-new" || res != ResultOK {
			t.Fatalf("DialSplice = (edge=%q, res=%q), want (edge-new, %q)", edgeID, res, ResultOK)
		}
		if !oldSess.IsClosed() {
			t.Fatal("stale edge-old session was not closed on mismatch")
		}

		// Persistent mismatch fails cleanly after 2 attempts.
		st2, _, _, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-never",
			Open:     Open{Room: "r", Target: "n", Kind: "punch", Caller: "c"},
			Control:  true,
		})
		if st2 != nil || err == nil || !strings.Contains(err.Error(), "peer mismatch") {
			t.Fatalf("persistent mismatch = (%v, %v), want nil stream and peer mismatch error", st2, err)
		}
	})

	t.Run("session_error_retry", func(t *testing.T) {
		t.Parallel()
		var (
			ln       *Listener
			attempts atomic.Int32
		)
		ln = listenWithHandler(t, freeAddr(t), "edge-b", func(st *yamux.Stream, _ string) {
			if _, err := ReadOpen(st); err != nil {
				AbortStream(st)
				return
			}
			if attempts.Add(1) == 1 {
				// Simulate a dead session mid-splice on attempt 0: close the
				// server yamux session without writing a Result while keeping
				// the listener open for attempt 1's redial.
				ln.mu.Lock()
				var toClose []*yamux.Session
				for s := range ln.sessions {
					toClose = append(toClose, s)
				}
				ln.mu.Unlock()
				for _, s := range toClose {
					_ = s.Close()
				}
				return
			}
			defer AbortStream(st)
			if err := WriteResult(st, ResultOK); err != nil {
				return
			}
			_, _ = io.Copy(st, st)
		})
		addr := ln.Addr().String()
		p := NewPool("edge-a")
		defer p.Close()

		firstSess, err := p.ControlSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("ControlSession: %v", err)
		}

		st, edgeID, res, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-b",
			Open:     Open{Room: "r", Target: "n", Kind: "punch", Caller: "c"},
			Control:  true,
		})
		if err != nil {
			t.Fatalf("DialSplice should retry session error, got err = %v", err)
		}
		defer AbortStream(st)
		if edgeID != "edge-b" || res != ResultOK {
			t.Fatalf("DialSplice = (edge=%q, res=%q), want (edge-b, %q)", edgeID, res, ResultOK)
		}
		if got := attempts.Load(); got != 2 {
			t.Fatalf("server saw %d attempts, want 2", got)
		}
		if !firstSess.IsClosed() {
			t.Fatal("first session should be closed after session error")
		}
		if n := ln.Accepted(); n != 2 {
			t.Fatalf("listener Accepted() = %d, want 2", n)
		}
	})

	t.Run("timeout_no_retry_and_preserves_session", func(t *testing.T) {
		t.Parallel()
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		var stallCount atomic.Int32

		ln := listenWithHandler(t, freeAddr(t), "edge-b", func(st *yamux.Stream, _ string) {
			defer AbortStream(st)
			open, err := ReadOpen(st)
			if err != nil {
				return
			}
			if open.Target == "stall" {
				stallCount.Add(1)
				<-release
				return
			}
			_ = WriteResult(st, ResultOK)
		})
		addr := ln.Addr().String()
		p := NewPool("edge-a")
		defer p.Close()

		sessBefore, err := p.ControlSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("ControlSession: %v", err)
		}

		start := time.Now()
		st, _, _, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-b",
			Open:     Open{Room: "r", Target: "stall", Kind: "punch", Caller: "c"},
			Control:  true,
			Timeout:  80 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if st != nil || !isTimeoutError(err) {
			t.Fatalf("timeout DialSplice = (%v, %v), want nil stream and timeout error", st, err)
		}
		if elapsed > time.Second {
			t.Fatalf("timeout DialSplice took %v, want ~80ms", elapsed)
		}
		if got := stallCount.Load(); got != 1 {
			t.Fatalf("timeout retried unexpectedly: server saw %d streams, want 1", got)
		}
		if sessBefore.IsClosed() {
			t.Fatal("timeout closed the shared pooled session")
		}
		sessAfter, err := p.ControlSession(context.Background(), addr)
		if err != nil || sessAfter != sessBefore {
			t.Fatalf("pooled session replaced after timeout: before=%p after=%p err=%v", sessBefore, sessAfter, err)
		}
	})

	t.Run("ctx_cancel_aborts_blocked_read_result_and_preserves_session", func(t *testing.T) {
		t.Parallel()
		openSeen := make(chan struct{}, 1)
		serverReadDone := make(chan error, 1)

		ln := listenWithHandler(t, freeAddr(t), "edge-b", func(st *yamux.Stream, _ string) {
			defer AbortStream(st)
			open, err := ReadOpen(st)
			if err != nil {
				return
			}
			if open.Target == "cancel-me" {
				openSeen <- struct{}{}
				_, rerr := st.Read(make([]byte, 1))
				serverReadDone <- rerr
				return
			}
			_ = WriteResult(st, ResultOK)
		})
		addr := ln.Addr().String()
		p := NewPool("edge-a")
		defer p.Close()

		sessBefore, err := p.ControlSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("ControlSession: %v", err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		errCh := make(chan error, 1)
		go func() {
			st, _, _, derr := p.DialSplice(ctx, SpliceRequest{
				EdgeAddr: addr,
				EdgeID:   "edge-b",
				Open:     Open{Room: "r", Target: "cancel-me", Kind: "punch", Caller: "c"},
				Control:  true,
			})
			if st != nil {
				AbortStream(st)
			}
			errCh <- derr
		}()

		select {
		case <-openSeen:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for server to read Open")
		}

		canceledAt := time.Now()
		cancel()

		select {
		case derr := <-errCh:
			if !errors.Is(derr, context.Canceled) {
				t.Fatalf("DialSplice after cancel err = %v, want context.Canceled", derr)
			}
			if elapsed := time.Since(canceledAt); elapsed > time.Second {
				t.Fatalf("DialSplice cancel took %v, want << OpenTimeout", elapsed)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DialSplice hung after ctx cancel")
		}

		select {
		case rerr := <-serverReadDone:
			if rerr == nil {
				t.Fatal("server Read unexpectedly succeeded after client aborted stream")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("server did not observe stream close after ctx cancel")
		}

		if sessBefore.IsClosed() {
			t.Fatal("ctx cancel closed the shared pooled session")
		}
		stOK, _, resOK, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-b",
			Open:     Open{Room: "r", Target: "healthy", Kind: "punch", Caller: "c"},
			Control:  true,
		})
		if err != nil || resOK != ResultOK || stOK == nil {
			t.Fatalf("subsequent DialSplice = (%v, %q, %v), want healthy ResultOK", stOK, resOK, err)
		}
		AbortStream(stOK)
	})

	t.Run("non_ok_result_aborts_stream_and_preserves_session", func(t *testing.T) {
		t.Parallel()
		for _, wantRes := range []string{ResultOffline, ResultDenied, ResultTooManyStreams} {
			t.Run(wantRes, func(t *testing.T) {
				t.Parallel()
				serverReadDone := make(chan error, 1)

				ln := listenWithHandler(t, freeAddr(t), "edge-b", func(st *yamux.Stream, _ string) {
					defer AbortStream(st)
					if _, err := ReadOpen(st); err != nil {
						return
					}
					if err := WriteResult(st, wantRes); err != nil {
						return
					}
					_, rerr := st.Read(make([]byte, 1))
					serverReadDone <- rerr
				})
				addr := ln.Addr().String()
				p := NewPool("edge-a")
				defer p.Close()

				sessBefore, err := p.ControlSession(context.Background(), addr)
				if err != nil {
					t.Fatalf("ControlSession: %v", err)
				}

				st, edgeID, res, err := p.DialSplice(context.Background(), SpliceRequest{
					EdgeAddr: addr,
					EdgeID:   "edge-b",
					Open:     Open{Room: "r", Target: "n", Kind: "punch", Caller: "c"},
					Control:  true,
				})
				if err != nil {
					t.Fatalf("DialSplice(%s) err = %v, want nil", wantRes, err)
				}
				if st != nil {
					AbortStream(st)
					t.Fatalf("DialSplice(%s) returned non-nil stream", wantRes)
				}
				if edgeID != "edge-b" || res != wantRes {
					t.Fatalf("DialSplice(%s) = (edge=%q, res=%q), want (edge-b, %q)", wantRes, edgeID, res, wantRes)
				}

				select {
				case rerr := <-serverReadDone:
					if rerr == nil {
						t.Fatalf("server Read unexpectedly succeeded after %s abort", wantRes)
					}
				case <-time.After(2 * time.Second):
					t.Fatalf("server did not observe aborted stream after %s", wantRes)
				}

				if sessBefore.IsClosed() {
					t.Fatalf("non-OK result %s closed the shared pooled session", wantRes)
				}
			})
		}
	})
}
