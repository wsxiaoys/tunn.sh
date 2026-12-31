package server

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	wishtea "charm.land/wish/v2/bubbletea"
	gossh "golang.org/x/crypto/ssh"
)

func marshalEnvPayload(k, v string) []byte {
	return gossh.Marshal(struct{ Key, Value string }{k, v})
}

func marshalSignalPayload(sig string) []byte {
	return gossh.Marshal(struct{ Signal string }{sig})
}

// pauseReadConn wraps a net.Conn so tests can freeze server->client reads
// (preventing gossh.Client from receiving or acknowledging SSH_MSG_CHANNEL_CLOSE)
// while keeping client->server writes open.
type pauseReadConn struct {
	net.Conn
	mu     sync.Mutex
	paused bool
	resume chan struct{}
}

func newPauseReadConn(c net.Conn) *pauseReadConn {
	return &pauseReadConn{Conn: c}
}

func (c *pauseReadConn) pauseReads() {
	c.mu.Lock()
	if !c.paused {
		c.paused = true
		c.resume = make(chan struct{})
	}
	c.mu.Unlock()
}

func (c *pauseReadConn) resumeReads() {
	c.mu.Lock()
	if c.paused {
		c.paused = false
		close(c.resume)
	}
	c.mu.Unlock()
}

func (c *pauseReadConn) waitIfPaused() {
	c.mu.Lock()
	paused := c.paused
	ch := c.resume
	c.mu.Unlock()
	if paused {
		<-ch
	}
}

func (c *pauseReadConn) Read(p []byte) (int, error) {
	c.waitIfPaused()
	n, err := c.Conn.Read(p)
	c.waitIfPaused()
	return n, err
}

func (c *pauseReadConn) Close() error {
	c.resumeReads()
	return c.Conn.Close()
}

func dialPausedKeylessSSH(t *testing.T, addr, user string) (*gossh.Client, *pauseReadConn) {
	t.Helper()
	raw, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	pconn := newPauseReadConn(raw)
	cc, chans, reqs, err := gossh.NewClientConn(pconn, addr, &gossh.ClientConfig{
		User: user,
		Auth: []gossh.AuthMethod{
			gossh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
				return make([]string, len(questions)), nil
			}),
		},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		_ = pconn.Close()
		t.Fatalf("gossh.NewClientConn: %v", err)
	}
	return gossh.NewClient(cc, chans, reqs), pconn
}

// Not t.Parallel(): asserts zero goroutine leaks and bounded session env state.
func TestSessionGuard_EnvFloodAndBubbleTeaEnv(t *testing.T) {
	t.Run("keyless_env_flood_10k_and_oversized", func(t *testing.T) {
		s := newSSHTestServer(t, Config{})
		envCh := make(chan []string, 2)
		postExecDone := make(chan struct{})
		s.SSH.Handler = func(sess ssh.Session) {
			sess = s.wrapSessionPty(sess)
			envCh <- sess.Environ()
			<-postExecDone
			_ = sess.Exit(0)
		}
		addr := listenSSHTest(t, s, false).Addr().String()
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeylessSSH(t, addr, "dev")

		// 1. Stream 10,000+ "env" requests without ever sending shell/exec.
		ch, reqs, err := cc.OpenChannel("session", nil)
		if err != nil {
			_ = cc.Close()
			t.Fatalf("OpenChannel 1: %v", err)
		}
		go gossh.DiscardRequests(reqs)

		// Oversized single env (>16 KiB) must be rejected immediately and not
		// consume any of the 64-var budget.
		oversized := marshalEnvPayload("HUGE", strings.Repeat("x", maxSessionEnvBytes+128))
		if ok, err := ch.SendRequest("env", true, oversized); err != nil || ok {
			t.Fatalf("oversized env: ok=%v err=%v, want false/nil", ok, err)
		}
		// Malformed env payload must be rejected.
		if ok, err := ch.SendRequest("env", true, []byte{0, 0, 0, 99, 'a'}); err != nil || ok {
			t.Fatalf("malformed env: ok=%v err=%v, want false/nil", ok, err)
		}

		// Send 10,050 env requests: first maxSessionEnvVars succeed, rest rejected.
		for i := 0; i < 10050; i++ {
			wantReply := i < maxSessionEnvVars+5 || i%1000 == 0
			ok, err := ch.SendRequest("env", wantReply, marshalEnvPayload(fmt.Sprintf("K%05d", i), "v"))
			if err != nil {
				t.Fatalf("env %d: %v", i, err)
			}
			if wantReply {
				wantOK := i < maxSessionEnvVars
				if ok != wantOK {
					t.Fatalf("env %d: ok=%v, want %v", i, ok, wantOK)
				}
			}
		}
		_ = ch.Close()

		// 2. Verify byte cap bounds sess.Environ() and post-handled env is rejected.
		ch2, reqs2, err := cc.OpenChannel("session", nil)
		if err != nil {
			_ = cc.Close()
			t.Fatalf("OpenChannel 2: %v", err)
		}
		go gossh.DiscardRequests(reqs2)

		chunk := strings.Repeat("a", 4000) // "B0=" + 4000 = 4003 bytes; 4 fit in 16384, 5th exceeds
		accepted := 0
		for i := 0; i < 8; i++ {
			ok, err := ch2.SendRequest("env", true, marshalEnvPayload(fmt.Sprintf("B%d", i), chunk))
			if err != nil {
				t.Fatalf("byte-cap env %d: %v", i, err)
			}
			if ok {
				accepted++
			}
		}
		if accepted != 4 {
			t.Fatalf("byte-cap accepted %d entries of 4003 bytes, want 4", accepted)
		}
		if ok, err := ch2.SendRequest("exec", true, gossh.Marshal(struct{ Value string }{"check"})); err != nil || !ok {
			t.Fatalf("exec: ok=%v err=%v", ok, err)
		}
		// Post-handled env must be rejected directly without forwarding.
		if ok, err := ch2.SendRequest("env", true, marshalEnvPayload("LATE", "1")); err != nil || ok {
			t.Fatalf("post-exec env: ok=%v err=%v, want false/nil", ok, err)
		}

		select {
		case gotEnv := <-envCh:
			if len(gotEnv) != 4 {
				t.Fatalf("sess.Environ() len = %d, want 4", len(gotEnv))
			}
			totalBytes := 0
			for _, e := range gotEnv {
				totalBytes += len(e)
			}
			if totalBytes > maxSessionEnvBytes {
				t.Fatalf("sess.Environ() total bytes = %d > %d", totalBytes, maxSessionEnvBytes)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for env snapshot")
		}
		close(postExecDone)
		_ = ch2.Close()
		_ = cc.Close()

		waitForTimeout(t, "session tracker drained", 3*time.Second, func() bool {
			return s.sessionTracker.total() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("legitimate_env_reaches_bubbletea", func(t *testing.T) {
		s := newSSHTestServer(t, Config{})
		gotEnvCh := make(chan []string, 1)
		s.tea = wishtea.Middleware(func(sess ssh.Session) (tea.Model, []tea.ProgramOption) {
			gotEnvCh <- sess.Environ()
			rec := &resizeRecorderModel{updated: make(chan tea.WindowSizeMsg, 16)}
			return rec, []tea.ProgramOption{tea.WithoutSignalHandler()}
		})(func(ssh.Session) {})

		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "dev", signer)
		sess, err := cc.NewSession()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("NewSession: %v", err)
		}
		wantEnvs := []struct{ k, v string }{
			{"COLORTERM", "truecolor"},
			{"TERM_PROGRAM", "iTerm.app"},
			{"LC_ALL", "en_US.UTF-8"},
			{"LANG", "en_US.UTF-8"},
			{"NO_COLOR", "1"},
		}
		for _, kv := range wantEnvs {
			if err := sess.Setenv(kv.k, kv.v); err != nil {
				t.Fatalf("Setenv(%s=%s): %v", kv.k, kv.v, err)
			}
		}
		if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe: %v", err)
		}
		stdin, err := sess.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		go func() { _, _ = io.Copy(io.Discard, stdout) }()
		if err := sess.Shell(); err != nil {
			t.Fatalf("Shell: %v", err)
		}

		select {
		case got := <-gotEnvCh:
			for _, kv := range wantEnvs {
				want := kv.k + "=" + kv.v
				if !slices.Contains(got, want) {
					t.Fatalf("Bubble Tea sess.Environ() missing %q; got %v", want, got)
				}
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for Bubble Tea env")
		}

		_, _ = stdin.Write([]byte("q"))
		_ = sess.Wait()
		_ = sess.Close()
		_ = cc.Close()

		waitForTimeout(t, "session tracker drained", 3*time.Second, func() bool {
			return s.sessionTracker.total() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})
}

// Not t.Parallel(): asserts zero goroutine leaks and exact per-connection caps.
func TestSessionGuard_ConcurrentSessionChannelCaps(t *testing.T) {
	expectResourceShortage := func(t *testing.T, cc *gossh.Client) {
		t.Helper()
		ch, reqs, err := cc.OpenChannel("session", nil)
		if err == nil {
			go gossh.DiscardRequests(reqs)
			_ = ch.Close()
			t.Fatal("expected OpenChannel to be rejected with ResourceShortage, but succeeded")
		}
		var openErr *gossh.OpenChannelError
		if !errors.As(err, &openErr) || openErr.Reason != gossh.ResourceShortage {
			t.Fatalf("OpenChannel error = %T (%v), want *gossh.OpenChannelError{Reason: ResourceShortage}", err, err)
		}
	}

	t.Run("keyless_cap_8_and_slot_release", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeylessSSH(t, addr, "dev")
		chans := make([]gossh.Channel, 0, maxKeylessSessionsPerConn)
		for i := 0; i < maxKeylessSessionsPerConn; i++ {
			ch, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				t.Fatalf("keyless OpenChannel %d/%d: %v", i+1, maxKeylessSessionsPerConn, err)
			}
			go gossh.DiscardRequests(reqs)
			chans = append(chans, ch)
		}

		expectResourceShortage(t, cc)
		expectResourceShortage(t, cc)

		// Close 2 channels and wait for rawReqs to finish releasing their slots.
		_ = chans[0].Close()
		_ = chans[1].Close()
		waitForTimeout(t, "keyless slots released", 3*time.Second, func() bool {
			return s.sessionTracker.total() == maxKeylessSessionsPerConn-2
		})

		// Opening 2 more succeeds; a 3rd hits ResourceShortage again.
		for i := 0; i < 2; i++ {
			ch, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				t.Fatalf("re-open keyless channel %d: %v", i, err)
			}
			go gossh.DiscardRequests(reqs)
			chans[i] = ch
		}
		expectResourceShortage(t, cc)

		for _, ch := range chans {
			_ = ch.Close()
		}
		_ = cc.Close()

		waitForTimeout(t, "keyless tracker drained", 3*time.Second, func() bool {
			return s.sessionTracker.total() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("keyed_cap_64_and_slot_release", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
		signer, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "dev", signer)
		chans := make([]gossh.Channel, 0, maxKeyedSessionsPerConn)
		for i := 0; i < maxKeyedSessionsPerConn; i++ {
			ch, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				t.Fatalf("keyed OpenChannel %d/%d: %v", i+1, maxKeyedSessionsPerConn, err)
			}
			go gossh.DiscardRequests(reqs)
			chans = append(chans, ch)
		}

		expectResourceShortage(t, cc)

		// Close 1 channel -> 1 slot freed.
		_ = chans[0].Close()
		waitForTimeout(t, "keyed slot released", 3*time.Second, func() bool {
			return s.sessionTracker.total() == maxKeyedSessionsPerConn-1
		})

		ch, reqs, err := cc.OpenChannel("session", nil)
		if err != nil {
			t.Fatalf("re-open keyed channel: %v", err)
		}
		go gossh.DiscardRequests(reqs)
		chans[0] = ch
		expectResourceShortage(t, cc)

		for _, c := range chans {
			_ = c.Close()
		}
		_ = cc.Close()

		waitForTimeout(t, "keyed tracker drained", 3*time.Second, func() bool {
			return s.sessionTracker.total() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})
}

// Not t.Parallel(): asserts zero goroutine leaks on pre-exec timeout paths.
func TestSessionGuard_PreExecTimeout(t *testing.T) {
	t.Run("responsive_peer_idle_channel_closes_sibling_survives", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sessionPreExecTimeout:  80 * time.Millisecond,
			sessionCloseAckTimeout: 200 * time.Millisecond,
		})
		releaseActive := make(chan struct{})
		activeStarted := make(chan struct{})
		s.SSH.Handler = func(sess ssh.Session) {
			sess = s.wrapSessionPty(sess)
			close(activeStarted)
			<-releaseActive
			_, _ = io.WriteString(sess, "alive\n")
			_ = sess.Exit(0)
		}
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "dev", signer)

		// 1. Start a legitimate active session channel that outlives preExecTimeout.
		activeSess, err := cc.NewSession()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("NewSession active: %v", err)
		}
		stdout, err := activeSess.StdoutPipe()
		if err != nil {
			t.Fatalf("StdoutPipe: %v", err)
		}
		if err := activeSess.Start("long-lived"); err != nil {
			t.Fatalf("Start active: %v", err)
		}
		<-activeStarted

		// 2. Open an idle session channel and send non-exec requests (pty-req,
		// env, window-change, signal, bogus subsystem) — none may defeat the
		// pre-exec timer.
		idleCh, idleReqs, err := cc.OpenChannel("session", nil)
		if err != nil {
			t.Fatalf("OpenChannel idle: %v", err)
		}
		go gossh.DiscardRequests(idleReqs)
		_, _ = idleCh.SendRequest("pty-req", true, marshalPtyReqPayload("xterm", 80, 24, 0, 0, []byte{0}))
		_, _ = idleCh.SendRequest("env", true, marshalEnvPayload("FOO", "bar"))
		_, _ = idleCh.SendRequest("window-change", true, marshalWinchPayload(90, 30, 0, 0))
		_, _ = idleCh.SendRequest("signal", false, marshalSignalPayload("USR1"))
		_, _ = idleCh.SendRequest("subsystem", true, gossh.Marshal(struct{ Value string }{"bogus"}))

		// Idle channel must time out and release its slot while activeSess stays open.
		waitForTimeout(t, "idle channel timed out", 2*time.Second, func() bool {
			return s.sessionTracker.total() == 1
		})

		// Active sibling channel must remain completely unaffected past preExecTimeout.
		time.Sleep(120 * time.Millisecond)
		close(releaseActive)
		out, err := io.ReadAll(stdout)
		if err != nil {
			t.Fatalf("read active stdout: %v", err)
		}
		if string(out) != "alive\n" {
			t.Fatalf("active stdout = %q, want %q", out, "alive\n")
		}
		if err := activeSess.Wait(); err != nil {
			t.Fatalf("active Wait: %v", err)
		}
		_ = activeSess.Close()
		_ = idleCh.Close()
		_ = cc.Close()

		waitForTimeout(t, "all slots released", 2*time.Second, func() bool {
			return s.sessionTracker.total() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("unresponsive_peer_ignoring_channel_close_cannot_bypass_cap", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sessionPreExecTimeout:  60 * time.Millisecond,
			sessionCloseAckTimeout: 250 * time.Millisecond,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc, pconn := dialPausedKeylessSSH(t, addr, "dev")

		// Fill all 8 keyless slots with idle channels.
		for i := 0; i < maxKeylessSessionsPerConn; i++ {
			_, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				_ = cc.Close()
				t.Fatalf("OpenChannel %d: %v", i, err)
			}
			go gossh.DiscardRequests(reqs)
		}

		// Freeze client reads so gossh.Client never sees or replies to
		// server's SSH_MSG_CHANNEL_CLOSE when preExecTimeout fires.
		pconn.pauseReads()

		// Past preExecTimeout (60ms) but well before closeAckTimeout (60+250ms):
		// server must STILL hold all 8 slots because rawReqs has not closed!
		time.Sleep(130 * time.Millisecond)
		if got := s.sessionTracker.total(); got != maxKeylessSessionsPerConn {
			pconn.resumeReads()
			_ = cc.Close()
			t.Fatalf("sessionTracker.total() during close-ack grace = %d, want %d (slot released prematurely!)",
				got, maxKeylessSessionsPerConn)
		}

		// Past closeAckTimeout: server closes underlying conn, freeing all slots
		// and goroutines even while client ignores channel close.
		waitForTimeout(t, "unresponsive conn torn down", 3*time.Second, func() bool {
			return s.sessionTracker.total() == 0
		})

		pconn.resumeReads()
		_ = cc.Close()
		assertNoSessionGoroutineLeak(t, base)
	})
}

type fakeCloser struct {
	closed atomic.Bool
	ch     chan struct{}
}

func newFakeCloser() *fakeCloser {
	return &fakeCloser{ch: make(chan struct{})}
}

func (c *fakeCloser) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		close(c.ch)
	}
	return nil
}

type fakeSessionChannel struct {
	gossh.Channel
	closed atomic.Bool
	ch     chan struct{}
}

func newFakeSessionChannel() *fakeSessionChannel {
	return &fakeSessionChannel{ch: make(chan struct{})}
}

func (c *fakeSessionChannel) Close() error {
	if c.closed.CompareAndSwap(false, true) {
		close(c.ch)
	}
	return nil
}

type fakeSessionNewChannel struct {
	ch   gossh.Channel
	reqs <-chan *gossh.Request
}

func (f *fakeSessionNewChannel) Accept() (gossh.Channel, <-chan *gossh.Request, error) {
	return f.ch, f.reqs, nil
}
func (f *fakeSessionNewChannel) Reject(gossh.RejectionReason, string) error { return nil }
func (f *fakeSessionNewChannel) ChannelType() string                        { return "session" }
func (f *fakeSessionNewChannel) ExtraData() []byte                          { return nil }

func TestSessionGuard_PreExecTimeoutUnit(t *testing.T) {
	t.Parallel()

	rawReqs := make(chan *gossh.Request)
	done := make(chan struct{})
	fakeCh := newFakeSessionChannel()
	fakeConn := newFakeCloser()

	wrapped := &filteredSessionNewChannel{
		NewChannel:      &fakeSessionNewChannel{ch: fakeCh, reqs: rawReqs},
		srv:             &ssh.Server{Handler: func(ssh.Session) {}},
		conn:            fakeConn,
		state:           newSessionChannelState(),
		done:            done,
		preExecTimeout:  40 * time.Millisecond,
		closeAckTimeout: 80 * time.Millisecond,
	}

	_, filteredReqs, err := wrapped.Accept()
	if err != nil {
		t.Fatalf("Accept: %v", err)
	}

	// Wait for preExecTimeout to call ch.Close().
	select {
	case <-fakeCh.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for ch.Close() on pre-exec timeout")
	}

	// After timeout, filteredReqs must STILL stay open while rawReqs is open
	// (holding the per-conn slot), and subsequent requests must NOT be forwarded.
	rawReqs <- &gossh.Request{Type: "shell"}
	rawReqs <- &gossh.Request{Type: "env", Payload: marshalEnvPayload("A", "1")}
	select {
	case req, ok := <-filteredReqs:
		t.Fatalf("unexpected filteredReqs event after timeout: req=%v ok=%v", req, ok)
	case <-time.After(20 * time.Millisecond):
	}

	// Wait for closeAckTimeout to call conn.Close() because rawReqs stayed open.
	select {
	case <-fakeConn.ch:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for conn.Close() after close-ack grace")
	}

	// Now simulate x/crypto/ssh closing rawReqs once conn closes.
	close(rawReqs)
	select {
	case _, ok := <-filteredReqs:
		if ok {
			t.Fatal("expected filteredReqs to close")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("filteredReqs did not close after rawReqs closed")
	}
	close(done)
	wrapped.waitPump()
}

// Not t.Parallel(): asserts zero goroutine leaks and no deadlock on expose signals.
func TestSessionGuard_ExposeSignalFloodAndSIGINT(t *testing.T) {
	t.Run("50_non_sigint_then_legitimate_sigint", func(t *testing.T) {
		srv, sshAddr, webAddr := startExposeE2EServer(t, Config{})
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, srv, key)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, sshAddr, exposeUser, signer)
		ln, err := cc.Listen("tcp", "sigtest:80")
		if err != nil {
			_ = cc.Close()
			t.Fatalf("Listen: %v", err)
		}
		startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "expose-ok")
		}))

		ch, reqs, err := cc.OpenChannel("session", nil)
		if err != nil {
			_ = ln.Close()
			_ = cc.Close()
			t.Fatalf("OpenChannel: %v", err)
		}
		exitCh := make(chan uint32, 1)
		go func() {
			for req := range reqs {
				if req.Type == "exit-status" && len(req.Payload) >= 4 {
					var payload struct{ Status uint32 }
					if err := gossh.Unmarshal(req.Payload, &payload); err == nil {
						select {
						case exitCh <- payload.Status:
						default:
						}
					}
				}
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
			}
		}()

		if ok, err := ch.SendRequest("shell", true, nil); err != nil || !ok {
			t.Fatalf("shell: ok=%v err=%v", ok, err)
		}

		// Wait for banner so handleExposeSession is actively serving.
		bannerDone := make(chan struct{})
		go func() {
			defer close(bannerDone)
			r := bufio.NewReader(ch)
			for {
				line, rerr := r.ReadString('\n')
				if strings.Contains(line, "Press Ctrl-C to stop") || rerr != nil {
					return
				}
			}
		}()
		select {
		case <-bannerDone:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for expose banner")
		}
		go func() { _, _ = io.Copy(io.Discard, ch) }()

		label := mustExposeLabel(t, srv, room.ID, "sigtest")
		waitForRouteActive(t, srv, label)

		// Flood 50 non-SIGINT signals (plus malformed and WantReply=true signals).
		for i := 0; i < 50; i++ {
			sig := "USR1"
			if i%2 == 1 {
				sig = "WINCH"
			}
			wantReply := i%10 == 0
			ok, err := ch.SendRequest("signal", wantReply, marshalSignalPayload(sig))
			if err != nil || (wantReply && !ok) {
				t.Fatalf("signal %d (%s): ok=%v err=%v", i, sig, ok, err)
			}
		}
		// Malformed signal must be rejected cleanly.
		if ok, err := ch.SendRequest("signal", true, []byte{0, 0, 0, 99}); err != nil || ok {
			t.Fatalf("malformed signal: ok=%v err=%v, want false/nil", ok, err)
		}
		// Unknown request types ("break", "auth-agent-req@openssh.com") must be rejected.
		if ok, err := ch.SendRequest("break", true, nil); err != nil || ok {
			t.Fatalf("break request: ok=%v err=%v, want false/nil", ok, err)
		}
		if ok, err := ch.SendRequest("auth-agent-req@openssh.com", true, nil); err != nil || ok {
			t.Fatalf("auth-agent-req: ok=%v err=%v, want false/nil", ok, err)
		}

		// Expose route must still be alive and serving HTTP requests.
		httpClient := &http.Client{
			Timeout:   10 * time.Second,
			Transport: &http.Transport{DisableKeepAlives: true},
		}
		resp, body := doExposeReq(t, httpClient, webAddr, label+"."+testExposeDomain, http.MethodGet, "/", nil, nil, "", "")
		if resp.StatusCode != http.StatusOK || body != "expose-ok" {
			t.Fatalf("GET expose = (%d, %q), want (200, %q)", resp.StatusCode, body, "expose-ok")
		}

		// Now send legitimate SIGINT — must terminate expose cleanly with exit 0.
		if _, err := ch.SendRequest("signal", false, marshalSignalPayload("INT")); err != nil {
			t.Fatalf("send SIGINT: %v", err)
		}

		select {
		case code := <-exitCh:
			if code != 0 {
				t.Fatalf("expose exit status = %d, want 0", code)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for expose exit-status after SIGINT")
		}

		waitForTimeout(t, "expose route cleaned up", 3*time.Second, func() bool {
			_, ok := srv.Expose.LookupLocal(label)
			return !ok
		})

		_ = ch.Close()
		_ = ln.Close()
		_ = cc.Close()

		waitForTimeout(t, "expose session slots drained", 3*time.Second, func() bool {
			return srv.sessionTracker.total() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("50_sigint_burst_no_deadlock_with_exit", func(t *testing.T) {
		srv, sshAddr, _ := startExposeE2EServer(t, Config{})
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, srv, key)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, sshAddr, exposeUser, signer)
		ln, err := cc.Listen("tcp", "sigburst:80")
		if err != nil {
			_ = cc.Close()
			t.Fatalf("Listen: %v", err)
		}
		startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.WriteString(w, "ok")
		}))

		ch, reqs, err := cc.OpenChannel("session", nil)
		if err != nil {
			_ = ln.Close()
			_ = cc.Close()
			t.Fatalf("OpenChannel: %v", err)
		}
		go gossh.DiscardRequests(reqs)

		if ok, err := ch.SendRequest("shell", true, nil); err != nil || !ok {
			t.Fatalf("shell: ok=%v err=%v", ok, err)
		}
		go func() { _, _ = io.Copy(io.Discard, ch) }()

		label := mustExposeLabel(t, srv, room.ID, "sigburst")
		waitForRouteActive(t, srv, label)

		// Burst 50 mixed SIGUSR1 + SIGINT signals without waiting. Previously
		// >4 signals deadlocked charm.land/ssh's handleRequests (blocking send
		// under sess.Lock()) against sess.Exit(0).
		for i := 0; i < 50; i++ {
			sig := "INT"
			if i%3 == 0 {
				sig = "USR1"
			}
			_, _ = ch.SendRequest("signal", false, marshalSignalPayload(sig))
		}

		waitForTimeout(t, "expose route torn down after signal burst", 5*time.Second, func() bool {
			_, ok := srv.Expose.LookupLocal(label)
			return !ok
		})

		_ = ch.Close()
		_ = ln.Close()
		_ = cc.Close()

		waitForTimeout(t, "burst session slots drained", 3*time.Second, func() bool {
			return srv.sessionTracker.total() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})
}

func TestSessionGuard_SignalQueueAndFallbackUnit(t *testing.T) {
	t.Parallel()

	t.Run("trailing_sigint_not_starved_by_usr1_flood", func(t *testing.T) {
		st := newSessionChannelState()
		for i := 0; i < 100; i++ {
			st.sendSignal(ssh.SIGUSR1)
		}
		st.sendSignal(ssh.SIGINT)

		found := false
		for i := 0; i < maxSessionSignalQueue; i++ {
			select {
			case sig := <-st.signals:
				if sig == ssh.SIGINT {
					found = true
				}
			default:
				t.Fatalf("expected %d buffered signals, ran out at %d", maxSessionSignalQueue, i)
			}
		}
		if !found {
			t.Fatal("trailing SIGINT was lost after USR1 flood")
		}
	})

	t.Run("queued_sigint_not_evicted_by_trailing_usr1_flood", func(t *testing.T) {
		st := newSessionChannelState()
		st.sendSignal(ssh.SIGINT)
		for i := 0; i < 100; i++ {
			st.sendSignal(ssh.SIGUSR1)
		}

		found := false
		for i := 0; i < maxSessionSignalQueue; i++ {
			select {
			case sig := <-st.signals:
				if sig == ssh.SIGINT {
					found = true
				}
			default:
				t.Fatalf("expected %d buffered signals, ran out at %d", maxSessionSignalQueue, i)
			}
		}
		if !found {
			t.Fatal("queued SIGINT was evicted by trailing USR1 flood")
		}
	})

	t.Run("fallback_to_sess_signals_for_mock_session", func(t *testing.T) {
		var got chan<- ssh.Signal
		sess := &signalCaptureSession{
			testSSHSession: testSSHSession{ctx: newTestSSHContext(context.Background(), "expose", nil, nil)},
			onSignals:      func(c chan<- ssh.Signal) { got = c },
		}
		ch := sessionSignals(sess)
		if ch == nil || got == nil {
			t.Fatal("expected fallback to call sess.Signals and return non-nil channel")
		}
		got <- ssh.SIGINT
		select {
		case sig := <-ch:
			if sig != ssh.SIGINT {
				t.Fatalf("got %q, want %q", sig, ssh.SIGINT)
			}
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for fallback signal")
		}
	})

	t.Run("parseSignalRequest", func(t *testing.T) {
		if sig, ok := parseSignalRequest(marshalSignalPayload("INT")); !ok || sig != ssh.SIGINT {
			t.Fatalf("INT: got (%q, %v), want (%q, true)", sig, ok, ssh.SIGINT)
		}
		if _, ok := parseSignalRequest(marshalSignalPayload("")); ok {
			t.Fatal("empty signal should fail")
		}
		if _, ok := parseSignalRequest(marshalSignalPayload(strings.Repeat("A", 33))); ok {
			t.Fatal("oversized signal name should fail")
		}
		if _, ok := parseSignalRequest([]byte{0, 0, 0, 10, 'I'}); ok {
			t.Fatal("truncated signal payload should fail")
		}
	})
}

type signalCaptureSession struct {
	testSSHSession
	onSignals func(chan<- ssh.Signal)
}

func (s *signalCaptureSession) Signals(c chan<- ssh.Signal) {
	if s.onSignals != nil {
		s.onSignals(c)
	}
}
