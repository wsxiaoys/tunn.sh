package interedge

import (
	"context"
	"errors"
	"fmt"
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

	t.Run("data_stripes_peer_replacement_sweeps_old_edge", func(t *testing.T) {
		t.Parallel()
		addr := freeAddr(t)
		var oldHandled atomic.Int32
		oldLn, err := Listen(addr, "edge-old", func(st *yamux.Stream, _ string) {
			defer AbortStream(st)
			oldHandled.Add(1)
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

		// Pre-warm control session and all DefaultDataStripes data stripes on edge-old.
		ctrlOld, err := p.ControlSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("ControlSession old: %v", err)
		}
		oldStripes := make([]*Session, DefaultDataStripes)
		seenOld := map[*Session]bool{ctrlOld: true}
		for i := range DefaultDataStripes {
			s, err := p.DataSession(context.Background(), addr)
			if err != nil {
				t.Fatalf("DataSession old[%d]: %v", i, err)
			}
			if s.Edge != "edge-old" {
				t.Fatalf("old stripe[%d].Edge = %q, want edge-old", i, s.Edge)
			}
			if seenOld[s] {
				t.Fatalf("old stripe[%d] collided with another session", i)
			}
			seenOld[s] = true
			oldStripes[i] = s
		}

		// Stop accepting on oldLn (keeping existing yamux sessions alive to
		// simulate a draining edge) and start edge-new on the same address.
		if err := oldLn.Close(); err != nil {
			t.Fatalf("oldLn.Close: %v", err)
		}
		newLn := listenWithHandler(t, addr, "edge-new", func(st *yamux.Stream, _ string) {
			defer AbortStream(st)
			if _, err := ReadOpen(st); err != nil {
				return
			}
			if err := WriteResult(st, ResultOK); err != nil {
				return
			}
			_, _ = io.Copy(st, st)
		})

		// First Control: false splice hits stale stripe 0 on attempt 0, redials
		// pinned stripe 0 on attempt 1, confirms edge-new != edge-old, and
		// sweeps the remaining 3 edge-old stripes + control slot.
		st, edgeID, res, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-new",
			Open:     Open{Room: "r", Target: "n", Kind: "ssh", Caller: "c"},
			Payload:  []byte("hello-new\n"),
			Control:  false,
		})
		if err != nil {
			t.Fatalf("DialSplice(Control: false) after rollover: %v", err)
		}
		if edgeID != "edge-new" || res != ResultOK {
			AbortStream(st)
			t.Fatalf("DialSplice = (edge=%q, res=%q), want (edge-new, %q)", edgeID, res, ResultOK)
		}
		buf := make([]byte, len("hello-new\n"))
		if _, err := io.ReadFull(st, buf); err != nil {
			AbortStream(st)
			t.Fatalf("read echo: %v", err)
		}
		AbortStream(st)
		if string(buf) != "hello-new\n" {
			t.Fatalf("echo = %q, want %q", buf, "hello-new\n")
		}

		for i, s := range oldStripes {
			if !s.IsClosed() {
				t.Fatalf("stale edge-old data stripe[%d] was not evicted after confirmed rollover", i)
			}
		}
		if !ctrlOld.IsClosed() {
			t.Fatal("stale edge-old control session was not evicted after confirmed rollover")
		}

		// Subsequent data and control splices must all hit edge-new cleanly.
		for i := range DefaultDataStripes {
			st2, edge2, res2, err := p.DialSplice(context.Background(), SpliceRequest{
				EdgeAddr: addr,
				EdgeID:   "edge-new",
				Open:     Open{Room: "r", Target: "n", Kind: "ssh", Caller: "c"},
				Control:  false,
			})
			if err != nil || edge2 != "edge-new" || res2 != ResultOK {
				if st2 != nil {
					AbortStream(st2)
				}
				t.Fatalf("subsequent data DialSplice[%d] = (edge=%q, res=%q, err=%v), want (edge-new, %q, nil)", i, edge2, res2, err, ResultOK)
			}
			AbortStream(st2)
		}
		stCtrl, edgeCtrl, resCtrl, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-new",
			Open:     Open{Room: "r", Target: "n", Kind: "punch", Caller: "c"},
			Control:  true,
		})
		if err != nil || edgeCtrl != "edge-new" || resCtrl != ResultOK {
			if stCtrl != nil {
				AbortStream(stCtrl)
			}
			t.Fatalf("subsequent control DialSplice = (edge=%q, res=%q, err=%v), want (edge-new, %q, nil)", edgeCtrl, resCtrl, err, ResultOK)
		}
		AbortStream(stCtrl)

		if got := oldHandled.Load(); got != 0 {
			t.Fatalf("old listener handled %d splices, want 0", got)
		}
		if got := newLn.Accepted(); got != 1+DefaultDataStripes {
			t.Fatalf("new listener Accepted() = %d, want %d (1 control + %d data)", got, 1+DefaultDataStripes, DefaultDataStripes)
		}
	})

	t.Run("data_stripes_silent_dead_stripes_retry_pinned_stripe", func(t *testing.T) {
		t.Parallel()
		var (
			ln       *Listener
			deadMu   sync.Mutex
			deadAddr = map[string]bool{}
			deadHits atomic.Int32
			okHits   atomic.Int32
		)
		ln = listenWithHandler(t, freeAddr(t), "edge-b", func(st *yamux.Stream, _ string) {
			if _, err := ReadOpen(st); err != nil {
				AbortStream(st)
				return
			}
			remote := st.RemoteAddr().String()
			deadMu.Lock()
			isDead := deadAddr[remote]
			deadMu.Unlock()
			if isDead {
				deadHits.Add(1)
				// Kill only the matching initial stripe session (leaving the
				// other pre-warmed stripes still "silently dead") without
				// writing a Result, so attempt 1 must redial the SAME pinned
				// stripe instead of stepping onto another dead sibling stripe.
				ln.mu.Lock()
				var target *yamux.Session
				for s := range ln.sessions {
					if s.RemoteAddr().String() == remote {
						target = s
						break
					}
				}
				ln.mu.Unlock()
				if target != nil {
					_ = target.Close()
				}
				return
			}
			okHits.Add(1)
			defer AbortStream(st)
			if err := WriteResult(st, ResultOK); err != nil {
				return
			}
			_, _ = io.Copy(st, st)
		})
		addr := ln.Addr().String()
		p := NewPool("edge-a")
		defer p.Close()

		// Pre-warm all DefaultDataStripes data stripes and mark all 4 as
		// silently dead on first use.
		initialStripes := make([]*Session, DefaultDataStripes)
		for i := range DefaultDataStripes {
			s, err := p.DataSession(context.Background(), addr)
			if err != nil {
				t.Fatalf("DataSession initial[%d]: %v", i, err)
			}
			initialStripes[i] = s
			deadMu.Lock()
			deadAddr[s.LocalAddr().String()] = true
			deadMu.Unlock()
		}

		// Every Control: false request must succeed on attempt 1 by redialing
		// its pinned stripe, even while all remaining sibling stripes are dead.
		for i := range DefaultDataStripes {
			st, edgeID, res, err := p.DialSplice(context.Background(), SpliceRequest{
				EdgeAddr: addr,
				EdgeID:   "edge-b",
				Open:     Open{Room: "r", Target: "n", Kind: "ssh", Caller: "c"},
				Payload:  []byte("ping\n"),
				Control:  false,
			})
			if err != nil {
				t.Fatalf("DialSplice[%d] against silent dead stripes failed: %v", i, err)
			}
			if edgeID != "edge-b" || res != ResultOK {
				AbortStream(st)
				t.Fatalf("DialSplice[%d] = (edge=%q, res=%q), want (edge-b, %q)", i, edgeID, res, ResultOK)
			}
			buf := make([]byte, len("ping\n"))
			if _, err := io.ReadFull(st, buf); err != nil {
				AbortStream(st)
				t.Fatalf("DialSplice[%d] echo read: %v", i, err)
			}
			AbortStream(st)
			if string(buf) != "ping\n" {
				t.Fatalf("DialSplice[%d] echo = %q, want %q", i, buf, "ping\n")
			}
		}

		for i, s := range initialStripes {
			if !s.IsClosed() {
				t.Fatalf("initial dead stripe[%d] was not closed", i)
			}
		}
		if got := deadHits.Load(); got != DefaultDataStripes {
			t.Fatalf("deadHits = %d, want %d", got, DefaultDataStripes)
		}
		if got := okHits.Load(); got != DefaultDataStripes {
			t.Fatalf("okHits = %d, want %d", got, DefaultDataStripes)
		}
		if got := ln.Accepted(); got != 2*DefaultDataStripes {
			t.Fatalf("listener Accepted() = %d, want %d", got, 2*DefaultDataStripes)
		}
	})

	t.Run("data_stripes_stale_lease_does_not_evict_healthy_siblings", func(t *testing.T) {
		t.Parallel()
		ln := listenWithHandler(t, freeAddr(t), "edge-new", func(st *yamux.Stream, _ string) {
			defer AbortStream(st)
			if _, err := ReadOpen(st); err != nil {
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

		// Pre-warm control session and all DefaultDataStripes healthy on edge-new.
		ctrl, err := p.ControlSession(context.Background(), addr)
		if err != nil {
			t.Fatalf("ControlSession: %v", err)
		}
		stripes := make([]*Session, DefaultDataStripes)
		for i := range DefaultDataStripes {
			s, err := p.DataSession(context.Background(), addr)
			if err != nil {
				t.Fatalf("DataSession[%d]: %v", i, err)
			}
			stripes[i] = s
		}
		if got := ln.Accepted(); got != 1+DefaultDataStripes {
			t.Fatalf("warm Accepted() = %d, want %d", got, 1+DefaultDataStripes)
		}

		// A stale lease asks for edge-old while addr is already served by edge-new.
		// Attempt 0 closes only stripe 0; attempt 1 reconnects to edge-new
		// (newSess.Edge == oldEdge == "edge-new"), so sibling stripes 1..3 and
		// the control session MUST NOT be evicted.
		st, _, _, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-old",
			Open:     Open{Room: "r", Target: "n", Kind: "ssh", Caller: "c"},
			Control:  false,
		})
		if st != nil || err == nil || !strings.Contains(err.Error(), "peer mismatch") {
			if st != nil {
				AbortStream(st)
			}
			t.Fatalf("stale lease DialSplice = (%v, %v), want nil stream and peer mismatch error", st, err)
		}

		if ctrl.IsClosed() {
			t.Fatal("stale lease evicted healthy control session")
		}
		ctrlAfter, err := p.ControlSession(context.Background(), addr)
		if err != nil || ctrlAfter != ctrl {
			t.Fatalf("control session replaced after stale lease: before=%p after=%p err=%v", ctrl, ctrlAfter, err)
		}
		if !stripes[0].IsClosed() {
			t.Fatal("pinned stripe 0 was not closed to verify edge ownership on attempt 0")
		}
		for i := 1; i < DefaultDataStripes; i++ {
			if stripes[i].IsClosed() {
				t.Fatalf("stale lease evicted healthy sibling stripe[%d]", i)
			}
		}
		// Only the single pinned stripe should have redialed.
		if got := ln.Accepted(); got != 1+DefaultDataStripes+1 {
			t.Fatalf("Accepted() after stale lease = %d, want %d (only pinned stripe redialed)", got, 1+DefaultDataStripes+1)
		}

		// Subsequent round-robin DataSession calls must reuse stripes 1..3 and
		// the freshly redialed stripe 0 with zero additional dials.
		for i := 1; i <= DefaultDataStripes; i++ {
			slot := i % DefaultDataStripes
			s, err := p.DataSession(context.Background(), addr)
			if err != nil {
				t.Fatalf("DataSession post-stale slot %d: %v", slot, err)
			}
			if slot != 0 && s != stripes[slot] {
				t.Fatalf("sibling stripe[%d] replaced: before=%p after=%p", slot, stripes[slot], s)
			}
			if slot == 0 && (s == stripes[0] || s.Edge != "edge-new" || s.IsClosed()) {
				t.Fatalf("pinned stripe[0] = (%p, edge=%q, closed=%v), want fresh live edge-new session", s, s.Edge, s.IsClosed())
			}
		}
		if got := ln.Accepted(); got != 1+DefaultDataStripes+1 {
			t.Fatalf("Accepted() after reusing all stripes = %d, want %d", got, 1+DefaultDataStripes+1)
		}

		// Healthy edge-new splice succeeds immediately.
		stOK, edgeOK, resOK, err := p.DialSplice(context.Background(), SpliceRequest{
			EdgeAddr: addr,
			EdgeID:   "edge-new",
			Open:     Open{Room: "r", Target: "n", Kind: "ssh", Caller: "c"},
			Control:  false,
		})
		if err != nil || edgeOK != "edge-new" || resOK != ResultOK {
			if stOK != nil {
				AbortStream(stOK)
			}
			t.Fatalf("post-stale healthy DialSplice = (edge=%q, res=%q, err=%v), want (edge-new, %q, nil)", edgeOK, resOK, err, ResultOK)
		}
		AbortStream(stOK)
	})

	t.Run("ctx_cancel_racing_read_result_no_nil_panic_or_leak", func(t *testing.T) {
		t.Parallel()
		// Regression test for DialSplice capturing its named return variable st
		// in context.AfterFunc: when ctx cancels concurrently with ReadResult
		// finishing, returning (nil, ..., ctx.Err()) overwrote st with nil while
		// the AfterFunc goroutine read st and passed (*yamux.Stream)(nil) to
		// AbortStream, causing a data race, nil-pointer panic, and stream leak.
		const (
			workers    = 4
			iterations = 32
		)
		var (
			mu         sync.Mutex
			cancels    = map[string]context.CancelFunc{}
			serverDone = map[string]chan error{}
			nextTarget atomic.Int64
		)

		ln := listenWithHandler(t, freeAddr(t), "edge-b", func(st *yamux.Stream, _ string) {
			defer AbortStream(st)
			open, err := ReadOpen(st)
			if err != nil {
				return
			}
			mu.Lock()
			cancel := cancels[open.Target]
			doneCh := serverDone[open.Target]
			delete(cancels, open.Target)
			delete(serverDone, open.Target)
			mu.Unlock()
			if cancel == nil {
				_ = WriteResult(st, ResultOK)
				return
			}
			switch {
			case strings.HasPrefix(open.Target, "eof-"):
				go cancel()
				_ = st.Close()
			case strings.HasPrefix(open.Target, "ok-after-"):
				_ = WriteResult(st, ResultOK)
				cancel()
			default:
				go cancel()
				_ = WriteResult(st, ResultOK)
			}
			_, rerr := st.Read(make([]byte, 1))
			doneCh <- rerr
		})
		addr := ln.Addr().String()
		p := NewPool("edge-a")
		defer p.Close()

		if _, err := p.ControlSession(context.Background(), addr); err != nil {
			t.Fatalf("ControlSession: %v", err)
		}

		var wg sync.WaitGroup
		errCh := make(chan error, workers)
		for w := range workers {
			wg.Add(1)
			go func(workerID int) {
				defer wg.Done()
				for i := range iterations {
					id := nextTarget.Add(1)
					prefix := "ok-race-"
					switch i % 3 {
					case 1:
						prefix = "ok-after-"
					case 2:
						prefix = "eof-"
					}
					target := fmt.Sprintf("%s%d-%d", prefix, workerID, id)
					ctx, cancel := context.WithCancel(context.Background())
					doneCh := make(chan error, 1)
					mu.Lock()
					cancels[target] = cancel
					serverDone[target] = doneCh
					mu.Unlock()

					st, _, res, err := p.DialSplice(ctx, SpliceRequest{
						EdgeAddr: addr,
						EdgeID:   "edge-b",
						Open:     Open{Room: "r", Target: target, Kind: "punch", Caller: "c"},
						Control:  true,
					})
					cancel()

					if st != nil {
						if res != ResultOK || err != nil {
							AbortStream(st)
							errCh <- fmt.Errorf("worker %d iter %d: non-nil stream with res=%q err=%v", workerID, i, res, err)
							return
						}
						AbortStream(st)
					} else if err == nil || (prefix != "eof-" && !errors.Is(err, context.Canceled)) {
						errCh <- fmt.Errorf("worker %d iter %d: unexpected DialSplice result with nil stream: res=%q err=%v", workerID, i, res, err)
						return
					}

					select {
					case rerr := <-doneCh:
						if rerr == nil {
							errCh <- fmt.Errorf("worker %d iter %d: server Read unexpectedly succeeded", workerID, i)
							return
						}
					case <-time.After(2 * time.Second):
						errCh <- fmt.Errorf("worker %d iter %d: server did not observe stream close (leaked stream)", workerID, i)
						return
					}
				}
			}(w)
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatal(err)
		}
	})
}
