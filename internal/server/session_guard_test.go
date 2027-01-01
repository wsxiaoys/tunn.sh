package server

import (
	"bufio"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"path/filepath"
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
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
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
			return s.activeSessions.Load() == 0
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
			return s.activeSessions.Load() == 0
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
			return s.activeSessions.Load() == maxKeylessSessionsPerConn-2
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
			return s.activeSessions.Load() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("unknown_key_cap_8_and_promotion_to_64", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
		signer, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "dev", signer)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before promotion = %d, want 1", got)
		}

		// Unpromoted unknown key is capped at maxKeylessSessionsPerConn (8).
		chans := make([]gossh.Channel, 0, maxKeyedSessionsPerConn)
		for i := 0; i < maxKeylessSessionsPerConn; i++ {
			ch, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				_ = cc.Close()
				t.Fatalf("unknown-key OpenChannel %d/%d: %v", i+1, maxKeylessSessionsPerConn, err)
			}
			go gossh.DiscardRequests(reqs)
			chans = append(chans, ch)
		}
		expectResourceShortage(t, cc)

		// Free 1 slot so we can run `room create` on this same connection,
		// promoting it to known and raising its session cap from 8 to 64.
		_ = chans[0].Close()
		chans = chans[1:]
		waitForTimeout(t, "unknown-key slot freed for room create", 3*time.Second, func() bool {
			return s.activeSessions.Load() == maxKeylessSessionsPerConn-1
		})
		if out, stderr, code := runSSH(t, cc, "room create"); code != 0 {
			_ = cc.Close()
			t.Fatalf("room create failed: code=%d out=%q stderr=%q", code, out, stderr)
		}
		waitForTimeout(t, "promoted connection released unauth slot", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0
		})

		// Now the promoted connection can fill all maxKeyedSessionsPerConn (64) slots.
		for len(chans) < maxKeyedSessionsPerConn {
			ch, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				_ = cc.Close()
				t.Fatalf("promoted OpenChannel %d/%d: %v", len(chans)+1, maxKeyedSessionsPerConn, err)
			}
			go gossh.DiscardRequests(reqs)
			chans = append(chans, ch)
		}
		expectResourceShortage(t, cc)

		for _, c := range chans {
			_ = c.Close()
		}
		_ = cc.Close()

		waitForTimeout(t, "unknown->known tracker drained", 3*time.Second, func() bool {
			return s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("keyed_cap_64_and_slot_release", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)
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
			return s.activeSessions.Load() == maxKeyedSessionsPerConn-1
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
			return s.activeSessions.Load() == 0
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
			return s.activeSessions.Load() == 1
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
			return s.activeSessions.Load() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("unresponsive_peer_ignoring_channel_close_cannot_bypass_cap", func(t *testing.T) {
		var timedOut atomic.Int32
		releaseCloseAck := make(chan struct{})
		var releaseOnce sync.Once
		release := func() { releaseOnce.Do(func() { close(releaseCloseAck) }) }
		defer release()

		s := newSSHTestServer(t, Config{
			sessionPreExecTimeout:  50 * time.Millisecond,
			sessionCloseAckTimeout: 80 * time.Millisecond,
			sessionPreExecTimeoutHook: func() {
				timedOut.Add(1)
				<-releaseCloseAck
			},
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

		// Wait deterministically for preExecTimeout to fire (and send
		// SSH_MSG_CHANNEL_CLOSE) on all 8 channels while closeAckTimer is
		// gated: server must STILL hold all 8 slots because rawReqs has not
		// closed.
		waitForTimeout(t, "all idle channels hit preExecTimeout", 3*time.Second, func() bool {
			return timedOut.Load() == maxKeylessSessionsPerConn
		})
		time.Sleep(20 * time.Millisecond)
		if got := s.activeSessions.Load(); got != maxKeylessSessionsPerConn {
			release()
			pconn.resumeReads()
			_ = cc.Close()
			t.Fatalf("activeSessions during close-ack grace = %d, want %d (slot released prematurely!)",
				got, maxKeylessSessionsPerConn)
		}

		// Unblock closeAckTimer: server closes underlying conn, freeing all
		// slots and goroutines even while client ignores channel close.
		release()
		waitForTimeout(t, "unresponsive conn torn down", 3*time.Second, func() bool {
			return s.activeSessions.Load() == 0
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
			return srv.activeSessions.Load() == 0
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
			return srv.activeSessions.Load() == 0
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

// Not t.Parallel(): asserts zero goroutine leaks on idle/lifetime/close-ack reaping.
func TestConnGuard_IdleLifetimePromotionAndPostExitCloseGrace(t *testing.T) {
	t.Run("keyless_zero_channel_idle_reaped", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  80 * time.Millisecond,
			sshKeylessMaxLifetime: 5 * time.Second,
		})
		cs := &countingStore{Store: s.Mesh.Store}
		s.Mesh.Store = cs
		addr := listenSSHTest(t, s, false).Addr().String()
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeylessSSH(t, addr, "tunn")
		assertClientClosedPromptly(t, cc, 2*time.Second)
		_ = cc.Close()

		waitForTimeout(t, "keyless unauth slot released", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0
		})
		if got := cs.lookups.Load(); got != 0 {
			t.Fatalf("keyless idle reap Store.Lookup calls = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("unknown_key_zero_channel_idle_reaped_zero_lookups", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout: 80 * time.Millisecond,
		})
		cs := &countingStore{Store: s.Mesh.Store}
		s.Mesh.Store = cs
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", signer)
		// Reset after VerifiedPublicKeyCallback's single lookup.
		cs.lookups.Store(0)

		assertClientClosedPromptly(t, cc, 2*time.Second)
		_ = cc.Close()

		waitForTimeout(t, "unknown-key unauth slot released", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0
		})
		if got := cs.lookups.Load(); got != 0 {
			t.Fatalf("0-channel unknown-key idle reap Store.Lookup calls = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("rearm_idle_after_session_exits", func(t *testing.T) {
		for _, keyless := range []bool{true, false} {
			name := "unknown_key"
			if keyless {
				name = "keyless"
			}
			t.Run(name, func(t *testing.T) {
				s := newSSHTestServer(t, Config{
					sshUnauthIdleTimeout:  100 * time.Millisecond,
					sshKeylessMaxLifetime: 5 * time.Second,
				})
				addr := listenSSHTest(t, s, false).Addr().String()
				settleGoroutines()
				base := runtime.NumGoroutine()

				var cc *gossh.Client
				if keyless {
					cc = dialWinchKeylessSSH(t, addr, "tunn")
				} else {
					signer, _ := mintSigner(t)
					cc = dialWinchKeyedSSH(t, addr, "tunn", signer)
				}

				// Run one short command so activeChannels goes 0 -> 1 -> 0.
				_, _, _ = runSSH(t, cc, "help")

				// Idle timer must re-arm when activeChannels drops back to 0.
				assertClientClosedPromptly(t, cc, 2*time.Second)
				_ = cc.Close()

				waitForTimeout(t, "re-armed unauth slot released", 2*time.Second, func() bool {
					return s.sshLimiter.unauthCount() == 0 && s.activeSessions.Load() == 0
				})
				assertNoSessionGoroutineLeak(t, base)
			})
		}
	})

	t.Run("keyless_hard_max_lifetime_closes_active_session", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  5 * time.Second,
			sshKeylessMaxLifetime: 120 * time.Millisecond,
		})
		started := make(chan struct{})
		s.SSH.Handler = func(sess ssh.Session) {
			close(started)
			<-sess.Context().Done()
		}
		addr := listenSSHTest(t, s, false).Addr().String()
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeylessSSH(t, addr, "tunn")
		sess, err := cc.NewSession()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("NewSession: %v", err)
		}
		if err := sess.Start("hold"); err != nil {
			_ = cc.Close()
			t.Fatalf("Start: %v", err)
		}
		<-started

		// Even with an active session channel (idle timer disarmed), the hard
		// keyless max-lifetime must terminate the connection.
		assertClientClosedPromptly(t, cc, 2*time.Second)
		_ = sess.Close()
		_ = cc.Close()

		waitForTimeout(t, "keyless max-lifetime drained", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0 && s.activeSessions.Load() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("unknown_key_long_lived_session_and_controlmaster_promotion", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout: 100 * time.Millisecond,
		})
		origHandler := s.SSH.Handler
		releaseHold := make(chan struct{})
		holdStarted := make(chan struct{})
		s.SSH.Handler = func(sess ssh.Session) {
			if len(sess.Command()) == 1 && sess.Command()[0] == "hold-and-create" {
				close(holdStarted)
				<-releaseHold
				_ = sess.Exit(0)
				return
			}
			origHandler(sess)
		}
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", signer)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before promotion = %d, want 1", got)
		}

		// 1. Open a session that stays active for 250ms (> 100ms idle timeout):
		// must NOT be prematurely cut (preserves TUI & connect --code flows).
		sess, err := cc.NewSession()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("NewSession: %v", err)
		}
		if err := sess.Start("hold-and-create"); err != nil {
			_ = cc.Close()
			t.Fatalf("Start: %v", err)
		}
		<-holdStarted
		time.Sleep(250 * time.Millisecond)

		// Create a room for this key during the session (simulating TUI/enroll).
		room := mustCreateRoom(t, s, key)
		close(releaseHold)
		if err := sess.Wait(); err != nil {
			_ = cc.Close()
			t.Fatalf("hold session Wait: %v", err)
		}
		_ = sess.Close()

		// 2. Now connection sits at 0 channels past sshUnauthIdleTimeout (100ms).
		// Idle timer fires, checks Store.Lookup(key) -> ok == true -> promotes
		// to known, releases unauth slot, and keeps ControlMaster alive!
		waitForTimeout(t, "promoted connection released unauth slot", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0
		})
		time.Sleep(150 * time.Millisecond)

		if out := mustRunSSH(t, cc, "info"); !strings.Contains(out, room.ID) {
			_ = cc.Close()
			t.Fatalf("ControlMaster info after promotion = %q, want room %s", out, room.ID)
		}

		_ = cc.Close()
		waitForTimeout(t, "session tracker drained", 2*time.Second, func() bool {
			return s.activeSessions.Load() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("known_key_zero_channel_idle_not_reaped", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout: 80 * time.Millisecond,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		room := mustCreateRoom(t, s, key)

		cc := dialWinchKeyedSSH(t, addr, "tunn", signer)
		defer cc.Close()
		if got := s.sshLimiter.unauthCount(); got != 0 {
			t.Fatalf("known-key unauthCount = %d, want 0", got)
		}
		time.Sleep(220 * time.Millisecond)
		if out := mustRunSSH(t, cc, "info"); !strings.Contains(out, room.ID) {
			t.Fatalf("known-key info after idle = %q, want room %s", out, room.ID)
		}
	})

	t.Run("post_exit_ignored_channel_close_reaped", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sessionCloseGrace:     100 * time.Millisecond,
			sshUnauthIdleTimeout:  5 * time.Second,
			sshKeylessMaxLifetime: 5 * time.Second,
		})
		exiting := make(chan struct{})
		s.SSH.Handler = func(sess ssh.Session) {
			close(exiting)
			_ = sess.Exit(0)
		}
		addr := listenSSHTest(t, s, false).Addr().String()
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc, pconn := dialPausedKeylessSSH(t, addr, "tunn")
		ch, reqs, err := cc.OpenChannel("session", nil)
		if err != nil {
			_ = cc.Close()
			t.Fatalf("OpenChannel: %v", err)
		}
		go gossh.DiscardRequests(reqs)

		// Pause reads right before sending exec (WantReply=false) so the client
		// never receives or acknowledges the server's SSH_MSG_CHANNEL_CLOSE
		// sent by sess.Exit(0).
		pconn.pauseReads()
		if _, err := ch.SendRequest("exec", false, gossh.Marshal(struct{ Value string }{"quick"})); err != nil {
			pconn.resumeReads()
			_ = cc.Close()
			t.Fatalf("SendRequest exec: %v", err)
		}
		<-exiting

		// Post-Exit close-ack grace timer must tear down the unresponsive
		// connection and release session + unauth slots cleanly.
		waitForTimeout(t, "post-Exit ignored channel close reaped", 3*time.Second, func() bool {
			return s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})

		pconn.resumeReads()
		_ = ch.Close()
		_ = cc.Close()
		assertNoSessionGoroutineLeak(t, base)
	})
}

// ── Minimal RFC 4253/4252/4254 SSH client with configurable initial window ──
//
// golang.org/x/crypto/ssh hardcodes PeersWindow = 1<<20 on OpenChannel, so a
// small raw client speaking curve25519-sha256 + aes128-gcm@openssh.com lets us
// open a genuine RFC 4254 initial-window=0 "session" channel and reproduce the
// zero-window Channel.Write stall end-to-end.

type rawSSHGCM struct {
	aead cipher.AEAD
	iv   [12]byte
}

func newRawSSHGCM(key, iv []byte) (*rawSSHGCM, error) {
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	g := &rawSSHGCM{aead: aead}
	copy(g.iv[:], iv)
	return g, nil
}

func (g *rawSSHGCM) incIV() {
	for i := 11; i >= 4; i-- {
		g.iv[i]++
		if g.iv[i] != 0 {
			break
		}
	}
}

func (g *rawSSHGCM) writePacket(w io.Writer, pkt []byte) error {
	const blockSize = 16
	pad := byte(blockSize - (1+len(pkt))%blockSize)
	if pad < 4 {
		pad += blockSize
	}
	length := uint32(1 + len(pkt) + int(pad))
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], length)
	if _, err := w.Write(prefix[:]); err != nil {
		return err
	}
	plain := make([]byte, length)
	plain[0] = pad
	copy(plain[1:], pkt)
	sealed := g.aead.Seal(nil, g.iv[:], plain, prefix[:])
	g.incIV()
	_, err := w.Write(sealed)
	return err
}

func (g *rawSSHGCM) readPacket(r io.Reader) ([]byte, error) {
	var prefix [4]byte
	if _, err := io.ReadFull(r, prefix[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(prefix[:])
	ct := make([]byte, int(length)+g.aead.Overhead())
	if _, err := io.ReadFull(r, ct); err != nil {
		return nil, err
	}
	plain, err := g.aead.Open(nil, g.iv[:], ct, prefix[:])
	if err != nil {
		return nil, err
	}
	g.incIV()
	pad := int(plain[0])
	if pad < 4 || 1+pad > len(plain) {
		return nil, fmt.Errorf("bad SSH padding %d", pad)
	}
	return plain[1 : len(plain)-pad], nil
}

func writePlainSSHPacket(w io.Writer, pkt []byte) error {
	const blockSize = 8
	pad := byte(blockSize - (5+len(pkt))%blockSize)
	if pad < 4 {
		pad += blockSize
	}
	length := uint32(1 + len(pkt) + int(pad))
	buf := make([]byte, 4+length)
	binary.BigEndian.PutUint32(buf[:4], length)
	buf[4] = pad
	copy(buf[5:], pkt)
	_, err := w.Write(buf)
	return err
}

func readPlainSSHPacket(r io.Reader) ([]byte, error) {
	var hdr [5]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	length := binary.BigEndian.Uint32(hdr[:4])
	pad := int(hdr[4])
	body := make([]byte, int(length)-1)
	if _, err := io.ReadFull(r, body); err != nil {
		return nil, err
	}
	if pad < 4 || pad > len(body) {
		return nil, fmt.Errorf("bad plain SSH padding %d", pad)
	}
	return body[:len(body)-pad], nil
}

func marshalSSHString(b []byte) []byte {
	out := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(out[:4], uint32(len(b)))
	copy(out[4:], b)
	return out
}

func marshalSSHMPInt(secret []byte) []byte {
	z := new(big.Int).SetBytes(secret)
	b := z.Bytes()
	if len(b) > 0 && b[0]&0x80 != 0 {
		b = append([]byte{0}, b...)
	}
	return marshalSSHString(b)
}

func deriveSSHKey(kMPInt, h []byte, letter byte, sessionID []byte, n int) []byte {
	d := sha256.New()
	d.Write(kMPInt)
	d.Write(h)
	d.Write([]byte{letter})
	d.Write(sessionID)
	sum := d.Sum(nil)
	return sum[:n]
}

// openZeroWindowExecSession authenticates as signer over a raw SSH2 connection,
// opens a "session" channel with RFC 4254 initial window size = 0, and sends
// an "exec" request for cmd. It returns the live underlying TCP conn once the
// server replies SSH_MSG_CHANNEL_SUCCESS.
func openZeroWindowExecSession(t *testing.T, addr string, signer gossh.Signer, cmd string) net.Conn {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("net.Dial: %v", err)
	}
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	br := bufio.NewReader(conn)
	clientVer := "SSH-2.0-tunn-zw-test"
	if _, err := io.WriteString(conn, clientVer+"\r\n"); err != nil {
		_ = conn.Close()
		t.Fatalf("write banner: %v", err)
	}
	serverVerLine, err := br.ReadString('\n')
	if err != nil {
		_ = conn.Close()
		t.Fatalf("read server banner: %v", err)
	}
	serverVer := strings.TrimRight(serverVerLine, "\r\n")

	type kexInit struct {
		Cookie                  [16]byte
		KexAlgos                []string
		ServerHostKeyAlgos      []string
		CiphersClientServer     []string
		CiphersServerClient     []string
		MACsClientServer        []string
		MACsServerClient        []string
		CompressionClientServer []string
		CompressionServerClient []string
		LanguagesClientServer   []string
		LanguagesServerClient   []string
		FirstKexFollows         bool
		Reserved                uint32
	}
	var ki kexInit
	_, _ = rand.Read(ki.Cookie[:])
	ki.KexAlgos = []string{"curve25519-sha256"}
	ki.ServerHostKeyAlgos = []string{"ssh-ed25519"}
	ki.CiphersClientServer = []string{"aes128-gcm@openssh.com"}
	ki.CiphersServerClient = []string{"aes128-gcm@openssh.com"}
	ki.MACsClientServer = []string{"hmac-sha2-256"}
	ki.MACsServerClient = []string{"hmac-sha2-256"}
	ki.CompressionClientServer = []string{"none"}
	ki.CompressionServerClient = []string{"none"}
	ic := append([]byte{20}, gossh.Marshal(ki)...)
	if err := writePlainSSHPacket(conn, ic); err != nil {
		_ = conn.Close()
		t.Fatalf("write KEXINIT: %v", err)
	}
	is, err := readPlainSSHPacket(br)
	if err != nil || len(is) == 0 || is[0] != 20 {
		_ = conn.Close()
		t.Fatalf("read server KEXINIT: err=%v pkt=%v", err, is)
	}

	priv, err := ecdh.X25519().GenerateKey(rand.Reader)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("X25519 GenerateKey: %v", err)
	}
	qc := priv.PublicKey().Bytes()
	if err := writePlainSSHPacket(conn, append([]byte{30}, marshalSSHString(qc)...)); err != nil {
		_ = conn.Close()
		t.Fatalf("write KEX_ECDH_INIT: %v", err)
	}
	reply, err := readPlainSSHPacket(br)
	if err != nil || len(reply) == 0 || reply[0] != 31 {
		_ = conn.Close()
		t.Fatalf("read KEX_ECDH_REPLY: err=%v msg=%d", err, func() byte {
			if len(reply) > 0 {
				return reply[0]
			}
			return 0
		}())
	}
	var ecdhReply struct {
		HostKey []byte
		ServerQ []byte
		Sig     []byte
	}
	if err := gossh.Unmarshal(reply[1:], &ecdhReply); err != nil {
		_ = conn.Close()
		t.Fatalf("unmarshal KEX_ECDH_REPLY: %v", err)
	}
	peerPub, err := ecdh.X25519().NewPublicKey(ecdhReply.ServerQ)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("NewPublicKey: %v", err)
	}
	shared, err := priv.ECDH(peerPub)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("ECDH: %v", err)
	}
	kMPInt := marshalSSHMPInt(shared)

	hash := sha256.New()
	hash.Write(marshalSSHString([]byte(clientVer)))
	hash.Write(marshalSSHString([]byte(serverVer)))
	hash.Write(marshalSSHString(ic))
	hash.Write(marshalSSHString(is))
	hash.Write(marshalSSHString(ecdhReply.HostKey))
	hash.Write(marshalSSHString(qc))
	hash.Write(marshalSSHString(ecdhReply.ServerQ))
	hash.Write(kMPInt)
	H := hash.Sum(nil)

	if err := writePlainSSHPacket(conn, []byte{21}); err != nil {
		_ = conn.Close()
		t.Fatalf("write NEWKEYS: %v", err)
	}
	for {
		pkt, err := readPlainSSHPacket(br)
		if err != nil {
			_ = conn.Close()
			t.Fatalf("read NEWKEYS: %v", err)
		}
		if len(pkt) > 0 && pkt[0] == 21 {
			break
		}
	}

	wGCM, err := newRawSSHGCM(deriveSSHKey(kMPInt, H, 'C', H, 16), deriveSSHKey(kMPInt, H, 'A', H, 12))
	if err != nil {
		_ = conn.Close()
		t.Fatalf("newRawSSHGCM write: %v", err)
	}
	rGCM, err := newRawSSHGCM(deriveSSHKey(kMPInt, H, 'D', H, 16), deriveSSHKey(kMPInt, H, 'B', H, 12))
	if err != nil {
		_ = conn.Close()
		t.Fatalf("newRawSSHGCM read: %v", err)
	}

	readNext := func() []byte {
		for {
			pkt, err := rGCM.readPacket(br)
			if err != nil {
				_ = conn.Close()
				t.Fatalf("readPacket: %v", err)
			}
			if len(pkt) == 0 {
				continue
			}
			// Ignore SSH_MSG_IGNORE (2), SSH_MSG_DEBUG (4), SSH_MSG_EXT_INFO (7),
			// SSH_MSG_GLOBAL_REQUEST (80).
			if pkt[0] == 2 || pkt[0] == 4 || pkt[0] == 7 || pkt[0] == 80 {
				continue
			}
			return pkt
		}
	}

	// SSH_MSG_SERVICE_REQUEST "ssh-userauth"
	if err := wGCM.writePacket(conn, append([]byte{5}, marshalSSHString([]byte("ssh-userauth"))...)); err != nil {
		_ = conn.Close()
		t.Fatalf("write SERVICE_REQUEST: %v", err)
	}
	if pkt := readNext(); pkt[0] != 6 {
		_ = conn.Close()
		t.Fatalf("expected SERVICE_ACCEPT (6), got %d", pkt[0])
	}

	// SSH_MSG_USERAUTH_REQUEST publickey
	pubBlob := signer.PublicKey().Marshal()
	algo := signer.PublicKey().Type()
	var authPrefix []byte
	authPrefix = append(authPrefix, 50)
	authPrefix = append(authPrefix, marshalSSHString([]byte("tunn"))...)
	authPrefix = append(authPrefix, marshalSSHString([]byte("ssh-connection"))...)
	authPrefix = append(authPrefix, marshalSSHString([]byte("publickey"))...)
	authPrefix = append(authPrefix, 1)
	authPrefix = append(authPrefix, marshalSSHString([]byte(algo))...)
	authPrefix = append(authPrefix, marshalSSHString(pubBlob)...)
	signedData := append(marshalSSHString(H), authPrefix...)
	sig, err := signer.Sign(rand.Reader, signedData)
	if err != nil {
		_ = conn.Close()
		t.Fatalf("signer.Sign: %v", err)
	}
	authPkt := append(authPrefix, marshalSSHString(gossh.Marshal(sig))...)
	if err := wGCM.writePacket(conn, authPkt); err != nil {
		_ = conn.Close()
		t.Fatalf("write USERAUTH_REQUEST: %v", err)
	}
	if pkt := readNext(); pkt[0] != 52 {
		_ = conn.Close()
		t.Fatalf("expected USERAUTH_SUCCESS (52), got %d", pkt[0])
	}

	// SSH_MSG_CHANNEL_OPEN "session" with PeersWindow = 0 (zero window!)
	chanOpen := struct {
		ChanType      string
		PeersID       uint32
		PeersWindow   uint32
		MaxPacketSize uint32
	}{
		ChanType:      "session",
		PeersID:       0,
		PeersWindow:   0,
		MaxPacketSize: 32768,
	}
	if err := wGCM.writePacket(conn, append([]byte{90}, gossh.Marshal(chanOpen)...)); err != nil {
		_ = conn.Close()
		t.Fatalf("write CHANNEL_OPEN: %v", err)
	}
	pkt := readNext()
	if pkt[0] != 91 {
		_ = conn.Close()
		t.Fatalf("expected CHANNEL_OPEN_CONFIRMATION (91), got %d", pkt[0])
	}
	var openConf struct {
		RecipientID uint32
		SenderID    uint32
		Window      uint32
		MaxPacket   uint32
	}
	if err := gossh.Unmarshal(pkt[1:], &openConf); err != nil {
		_ = conn.Close()
		t.Fatalf("unmarshal CHANNEL_OPEN_CONFIRMATION: %v", err)
	}

	// SSH_MSG_CHANNEL_REQUEST "exec" cmd (WantReply = true)
	execReq := struct {
		RecipientID uint32
		ReqType     string
		WantReply   bool
		Command     string
	}{
		RecipientID: openConf.SenderID,
		ReqType:     "exec",
		WantReply:   true,
		Command:     cmd,
	}
	if err := wGCM.writePacket(conn, append([]byte{98}, gossh.Marshal(execReq)...)); err != nil {
		_ = conn.Close()
		t.Fatalf("write CHANNEL_REQUEST exec: %v", err)
	}
	if pkt := readNext(); pkt[0] != 99 {
		_ = conn.Close()
		t.Fatalf("expected CHANNEL_SUCCESS (99), got %d", pkt[0])
	}

	_ = conn.SetDeadline(time.Time{})
	return conn
}

// Not t.Parallel(): asserts zero goroutine leaks and exact unauth slot release.
func TestConnGuard_UnknownKeyMaxLifetimePromotionAndInviteExtension(t *testing.T) {
	t.Run("zero_window_exec_help_reaped_on_max_lifetime", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  5 * time.Second,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
			sessionPreExecTimeout: 5 * time.Second,
			sessionCloseGrace:     5 * time.Second,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		// Open a zero-window "session" channel and exec "help". handleSession
		// disarms idleTimer + preExecTimer and stalls inside Channel.Write
		// waiting for SSH_MSG_CHANNEL_WINDOW_ADJUST that never arrives.
		conn := openZeroWindowExecSession(t, addr, signer, "help")
		defer conn.Close()

		if got := s.sshLimiter.unauthCount(); got != 1 {
			t.Fatalf("unauthCount during zero-window stall = %d, want 1", got)
		}
		if got := s.activeSessions.Load(); got != 1 {
			t.Fatalf("activeSessions.Load() during zero-window stall = %d, want 1", got)
		}

		// Server must forcibly close the stalled connection after sshUnknownMaxLifetime.
		_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
		buf := make([]byte, 256)
		for {
			_, err := conn.Read(buf)
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					t.Fatalf("zero-window stalled connection was not closed after sshUnknownMaxLifetime: %v", err)
				}
				break
			}
		}
		_ = conn.Close()

		waitForTimeout(t, "zero-window unauth slot and session released", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0 && s.activeSessions.Load() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("unknown_key_max_lifetime_zero_channel_reaped_zero_lookups", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  5 * time.Second,
			sshUnknownMaxLifetime: 100 * time.Millisecond,
		})
		cs := &countingStore{Store: s.Mesh.Store}
		s.Mesh.Store = cs
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", signer)
		// Reset after VerifiedPublicKeyCallback's single lookup.
		cs.lookups.Store(0)

		assertClientClosedPromptly(t, cc, 2*time.Second)
		_ = cc.Close()

		waitForTimeout(t, "unknown-key 0-channel maxLifetime released", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0
		})
		if got := cs.lookups.Load(); got != 0 {
			t.Fatalf("0-channel unknown-key maxLifetime Store.Lookup calls = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("unknown_key_max_lifetime_promotes_on_out_of_band_enrollment", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  5 * time.Second,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
		})
		origHandler := s.SSH.Handler
		holdStarted := make(chan struct{})
		releaseHold := make(chan struct{})
		s.SSH.Handler = func(sess ssh.Session) {
			if len(sess.Command()) == 1 && sess.Command()[0] == "hold" {
				close(holdStarted)
				<-releaseHold
				_ = sess.Exit(0)
				return
			}
			origHandler(sess)
		}
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", signer)
		sess, err := cc.NewSession()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("NewSession: %v", err)
		}
		if err := sess.Start("hold"); err != nil {
			_ = cc.Close()
			t.Fatalf("Start: %v", err)
		}
		<-holdStarted

		// Enroll out-of-band before maxLifetimeTimer fires.
		room := mustCreateRoom(t, s, key)

		// When maxLifetimeTimer fires (150ms), onMaxLifetime sees hadChannel==true,
		// runs a single Store.Lookup(key) -> ok==true, promotes to known, and keeps
		// both the active session and connection alive.
		waitForTimeout(t, "onMaxLifetime promoted out-of-band enrolled key", 2*time.Second, func() bool {
			return s.sshLimiter.unauthCount() == 0
		})
		time.Sleep(100 * time.Millisecond)

		close(releaseHold)
		if err := sess.Wait(); err != nil {
			_ = cc.Close()
			t.Fatalf("hold session Wait after maxLifetime promotion: %v", err)
		}
		_ = sess.Close()

		if out := mustRunSSH(t, cc, "info"); !strings.Contains(out, room.ID) {
			_ = cc.Close()
			t.Fatalf("info after out-of-band promotion = %q, want room %s", out, room.ID)
		}
		_ = cc.Close()

		waitForTimeout(t, "out-of-band session drained", 2*time.Second, func() bool {
			return s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("shell_tui_new_key_promotes_immediately_and_survives_max_lifetime", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  100 * time.Millisecond,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
		})
		tuiStarted := make(chan struct{}, 1)
		s.tea = wishtea.Middleware(func(sess ssh.Session) (tea.Model, []tea.ProgramOption) {
			select {
			case tuiStarted <- struct{}{}:
			default:
			}
			rec := &resizeRecorderModel{updated: make(chan tea.WindowSizeMsg, 16)}
			return rec, []tea.ProgramOption{tea.WithoutSignalHandler()}
		})(func(ssh.Session) {})

		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", signer)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before TUI room create = %d, want 1", got)
		}

		sess, err := cc.NewSession()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("NewSession: %v", err)
		}
		if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			_ = cc.Close()
			t.Fatalf("RequestPty: %v", err)
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("StdoutPipe: %v", err)
		}
		stdin, err := sess.StdinPipe()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("StdinPipe: %v", err)
		}
		go func() { _, _ = io.Copy(io.Discard, stdout) }()
		if err := sess.Shell(); err != nil {
			_ = cc.Close()
			t.Fatalf("Shell: %v", err)
		}

		select {
		case <-tuiStarted:
		case <-time.After(5 * time.Second):
			_ = cc.Close()
			t.Fatal("timed out waiting for TUI to start")
		}

		// shellWithLookup must promote immediately after CreateRoom(key),
		// BEFORE s.tea starts.
		if got := s.sshLimiter.unauthCount(); got != 0 {
			_ = cc.Close()
			t.Fatalf("unauthCount once TUI started = %d, want 0", got)
		}

		// Stay open well past sshUnknownMaxLifetime (150ms) and sshUnauthIdleTimeout (100ms).
		time.Sleep(300 * time.Millisecond)

		if _, err := stdin.Write([]byte("q")); err != nil {
			_ = cc.Close()
			t.Fatalf("write quit to TUI after maxLifetime: %v", err)
		}
		if err := sess.Wait(); err != nil {
			_ = cc.Close()
			t.Fatalf("TUI Wait: %v", err)
		}
		_ = sess.Close()

		res, ok, err := s.Mesh.Store.Lookup(key)
		if err != nil || !ok {
			_ = cc.Close()
			t.Fatalf("Lookup(new key) = (%+v, %v, %v)", res, ok, err)
		}
		if out := mustRunSSH(t, cc, "info"); !strings.Contains(out, res.Room.ID) {
			_ = cc.Close()
			t.Fatalf("info after TUI exit = %q, want room %s", out, res.Room.ID)
		}
		_ = cc.Close()

		waitForTimeout(t, "TUI session drained", 2*time.Second, func() bool {
			return s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("room_create_promotes_immediately_and_survives_max_lifetime", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  100 * time.Millisecond,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", signer)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before room create = %d, want 1", got)
		}

		out, stderr, code := runSSH(t, cc, "room create --name alpha")
		if code != 0 {
			_ = cc.Close()
			t.Fatalf("room create: code=%d out=%q stderr=%q", code, out, stderr)
		}
		if got := s.sshLimiter.unauthCount(); got != 0 {
			_ = cc.Close()
			t.Fatalf("unauthCount right after room create = %d, want 0", got)
		}

		// Sit idle past both sshUnauthIdleTimeout and sshUnknownMaxLifetime.
		time.Sleep(300 * time.Millisecond)

		res, ok, err := s.Mesh.Store.Lookup(key)
		if err != nil || !ok {
			_ = cc.Close()
			t.Fatalf("Lookup: (%+v, %v, %v)", res, ok, err)
		}
		if infoOut := mustRunSSH(t, cc, "info"); !strings.Contains(infoOut, res.Room.ID) {
			_ = cc.Close()
			t.Fatalf("info after room create promotion = %q, want room %s", infoOut, res.Room.ID)
		}
		_ = cc.Close()

		waitForTimeout(t, "room create session drained", 2*time.Second, func() bool {
			return s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("oidc_enroll_promotes_immediately_and_survives_max_lifetime", func(t *testing.T) {
		edKey := newTestEd25519OIDCKey(t, "guard-k1")
		upstream, _, _, _, _ := newMockOIDCUpstream(t, "now", []testOIDCKey{edKey}, "max-age=600")
		dir := t.TempDir()
		s := newSSHTestServer(t, Config{
			HostKeyPath:           filepath.Join(dir, "host_ed25519"),
			Public:                "tunn.sh",
			sshUnauthIdleTimeout:  100 * time.Millisecond,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
			ExecUpstreams: map[string]ExecUpstreamSpec{
				"now": {URL: upstream.URL, Caps: []string{ExecCapOIDC}},
			},
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		_, devKey := mintSigner(t)
		room := mustCreateRoom(t, s, devKey)
		if err := s.Mesh.Store.EnsureOIDCRule(room.ID, store.OIDCRule{
			Name:   "now",
			Issuer: "https://now.tunn.sh",
		}); err != nil {
			t.Fatalf("EnsureOIDCRule: %v", err)
		}

		jwt := signTestJWT(t, map[string]any{"alg": "EdDSA", "kid": "guard-k1"}, map[string]any{
			"iss": "https://now.tunn.sh",
			"aud": "https://tunn.sh/rooms/" + room.ID,
			"sub": "sb-guard",
			"jti": "jti-guard-promote",
			"exp": time.Now().Add(5 * time.Minute).Unix(),
		}, edKey)

		nodeSigner, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", nodeSigner)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before OIDC enroll = %d, want 1", got)
		}

		out, stderr, code := runSSH(t, cc, "connect --enroll-only --oidc "+jwt+" --name oidc-node")
		if code != 0 {
			_ = cc.Close()
			t.Fatalf("OIDC enroll failed: code=%d out=%q stderr=%q", code, out, stderr)
		}
		var er enrollResult
		if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &er); err != nil || er.Room != room.ID || er.Name != "oidc-node" {
			_ = cc.Close()
			t.Fatalf("OIDC enroll JSON = (%+v, %v, raw=%q)", er, err, out)
		}
		if got := s.sshLimiter.unauthCount(); got != 0 {
			_ = cc.Close()
			t.Fatalf("unauthCount right after OIDC enroll = %d, want 0", got)
		}

		// Sit idle past both sshUnauthIdleTimeout and sshUnknownMaxLifetime.
		time.Sleep(300 * time.Millisecond)

		if infoOut := mustRunSSH(t, cc, "info"); !strings.Contains(infoOut, room.ID) {
			_ = cc.Close()
			t.Fatalf("info after OIDC promotion = %q, want room %s", infoOut, room.ID)
		}
		_ = cc.Close()

		waitForTimeout(t, "OIDC session drained", 2*time.Second, func() bool {
			return s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		if s.execClient != nil {
			s.execClient.CloseIdleConnections()
		}
		upstream.CloseClientConnections()
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("invite_valid_code_extends_lifetime_and_promotes_on_approval", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  100 * time.Millisecond,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		_, devKey := mintSigner(t)
		room := mustCreateRoom(t, s, devKey)
		link := s.Pair.Create(room.ID, pair.KindNode)

		nodeSigner, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", nodeSigner)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before invite = %d, want 1", got)
		}

		type cmdRes struct {
			out, stderr string
			code        int
		}
		done := make(chan cmdRes, 1)
		go func() {
			out, stderr, code := runSSH(t, cc, "connect --enroll-only --code "+link.Secret+" --name inv-node")
			done <- cmdRes{out, stderr, code}
		}()

		_ = waitPendingClaim(t, link, "invite claim did not become pending")

		// Wait well past sshUnknownMaxLifetime (150ms): onPending must have
		// extended maxLifetimeTimer to pair.NodeTTL + 30s so the pending wait
		// is NOT cut off.
		time.Sleep(350 * time.Millisecond)
		select {
		case r := <-done:
			_ = cc.Close()
			t.Fatalf("pending invite ended prematurely after sshUnknownMaxLifetime: %+v", r)
		default:
		}
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount while invite still pending = %d, want 1", got)
		}

		// Approve the invite.
		if err := link.Approve(func(cl pair.Claim) (string, error) {
			nd, err := s.Mesh.EnrollNode(room.ID, cl.Key, store.EnrollNodeOptions{
				Name:    cl.Label,
				HostKey: cl.HostKey,
			})
			return nd.Name, err
		}); err != nil {
			_ = cc.Close()
			t.Fatalf("link.Approve: %v", err)
		}

		res := <-done
		if res.code != 0 {
			_ = cc.Close()
			t.Fatalf("invite enroll failed: %+v", res)
		}
		var er enrollResult
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.out)), &er); err != nil || er.Room != room.ID || er.Name != "inv-node" {
			_ = cc.Close()
			t.Fatalf("invite enroll JSON = (%+v, %v, raw=%q)", er, err, res.out)
		}

		// Promotion on enrollment must immediately release unauth slot.
		if got := s.sshLimiter.unauthCount(); got != 0 {
			_ = cc.Close()
			t.Fatalf("unauthCount right after invite approval = %d, want 0", got)
		}

		// Sit idle past both sshUnauthIdleTimeout and sshUnknownMaxLifetime.
		time.Sleep(300 * time.Millisecond)
		if infoOut := mustRunSSH(t, cc, "info"); !strings.Contains(infoOut, room.ID) {
			_ = cc.Close()
			t.Fatalf("info after invite promotion = %q, want room %s", infoOut, room.ID)
		}
		_ = cc.Close()

		waitForTimeout(t, "invite session drained", 2*time.Second, func() bool {
			return s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("invite_invalid_code_does_not_extend_lifetime", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  5 * time.Second,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
			sessionPreExecTimeout: 5 * time.Second,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", signer)
		out, stderr, code := runSSH(t, cc, "connect --enroll-only --code 00000-00000")
		if code != 1 || out != "" || !strings.Contains(stderr, "invalid, expired or already used") {
			_ = cc.Close()
			t.Fatalf("invalid invite = (code=%d out=%q stderr=%q)", code, out, stderr)
		}

		// Hold a session channel open (disarming idleTimer): invalid invite must
		// NOT have extended maxLifetimeTimer, so the connection closes promptly.
		ch, reqs, err := cc.OpenChannel("session", nil)
		if err != nil {
			_ = cc.Close()
			t.Fatalf("OpenChannel: %v", err)
		}
		go gossh.DiscardRequests(reqs)

		assertClientClosedPromptly(t, cc, 2*time.Second)
		_ = ch.Close()
		_ = cc.Close()

		waitForTimeout(t, "invalid invite conn drained", 2*time.Second, func() bool {
			return s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})
}

// Not t.Parallel(): asserts zero goroutine leaks and exact unauth slot release.
func TestConnGuard_ExposeAndNodePromotion(t *testing.T) {
	t.Run("expose_zero_channel_enrolled_promotes_and_survives_timeouts", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			ExposeDomain:          "expose.example.com",
			exposeGraceWindow:     50 * time.Millisecond,
			sshUnauthIdleTimeout:  100 * time.Millisecond,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		// Connect as an initially-unknown key to expose@ with zero SSH channels
		// (simulating `ssh -N -R`).
		cc := dialWinchKeyedSSH(t, addr, exposeUser, signer)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before expose enrollment = %d, want 1", got)
		}

		// Enroll key out-of-band before sending tcpip-forward.
		room := mustCreateRoom(t, s, key)
		label := mustExposeLabel(t, s, room.ID, "app")

		ln, err := cc.Listen("tcp", "app:80")
		if err != nil {
			_ = cc.Close()
			t.Fatalf("Listen(tcp, app:80) after enrollment: %v", err)
		}
		startForwardedHTTPServer(t, ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte("expose-survived"))
		}))

		// handleExposeTCPIPForward must promote immediately on Store.Lookup ok==true,
		// releasing the unauth slot even with zero SSH channels (hadChannel == false).
		if got := s.sshLimiter.unauthCount(); got != 0 {
			_ = ln.Close()
			_ = cc.Close()
			t.Fatalf("unauthCount right after enrolled tcpip-forward = %d, want 0", got)
		}

		// Stay connected past both sshUnauthIdleTimeout (100ms) and
		// sshUnknownMaxLifetime (150ms) with zero SSH channels opened.
		time.Sleep(350 * time.Millisecond)

		route := mustExposeRouteGet(t, s, label, "/", http.StatusOK, "expose-survived")
		if tr, ok := route.Transport.(*http.Transport); ok {
			tr.CloseIdleConnections()
		}

		_ = ln.Close()
		_ = cc.Close()

		waitForTimeout(t, "expose route and slots drained", 2*time.Second, func() bool {
			return s.Expose.Count() == 0 && s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("expose_unauthenticated_tcpip_forward_does_not_promote", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			idleTimeout time.Duration
			maxLifetime time.Duration
		}{
			{
				name:        "hits_unauth_idle_timeout",
				idleTimeout: 100 * time.Millisecond,
				maxLifetime: 5 * time.Second,
			},
			{
				name:        "hits_unknown_key_max_lifetime",
				idleTimeout: 5 * time.Second,
				maxLifetime: 120 * time.Millisecond,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s := newSSHTestServer(t, Config{
					ExposeDomain:          "expose.example.com",
					sshUnauthIdleTimeout:  tc.idleTimeout,
					sshUnknownMaxLifetime: tc.maxLifetime,
				})
				addr := listenSSHTest(t, s, false).Addr().String()
				unknownSigner, _ := mintSigner(t)
				settleGoroutines()
				base := runtime.NumGoroutine()

				cc := dialWinchKeyedSSH(t, addr, exposeUser, unknownSigner)
				if got := s.sshLimiter.unauthCount(); got != 1 {
					_ = cc.Close()
					t.Fatalf("unauthCount before rejected tcpip-forward = %d, want 1", got)
				}

				if _, err := cc.Listen("tcp", "app:80"); err == nil {
					_ = cc.Close()
					t.Fatal("expected unauthenticated tcpip-forward to be rejected")
				}
				if got := s.sshLimiter.unauthCount(); got != 1 {
					_ = cc.Close()
					t.Fatalf("unauthCount after rejected tcpip-forward = %d, want 1 (must not promote)", got)
				}

				assertClientClosedPromptly(t, cc, 2*time.Second)
				_ = cc.Close()

				waitForTimeout(t, "rejected expose unauth slot released", 2*time.Second, func() bool {
					return s.Expose.Count() == 0 && s.sshLimiter.unauthCount() == 0
				})
				assertNoSessionGoroutineLeak(t, base)
			})
		}
	})

	t.Run("handle_node_enrolled_promotes_immediately", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  100 * time.Millisecond,
			sshUnknownMaxLifetime: 150 * time.Millisecond,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		_, devKey := mintSigner(t)
		room := mustCreateRoom(t, s, devKey)
		nodeSigner, nodeKey := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		// Connect before nodeKey is enrolled so the connection starts unknown.
		cc := dialWinchKeyedSSH(t, addr, "tunn", nodeSigner)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before handleNode enrollment = %d, want 1", got)
		}

		// Enroll nodeKey out-of-band, then open the tunn.sh node subsystem.
		mustAddNode(t, s, room.ID, nodeKey, "late-node")
		ys, _ := connectSSHNodeTunnel(t, cc, proto.Msg{
			Type:     proto.TypeHello,
			Version:  proto.Version,
			Platform: "linux/amd64",
			HostKey:  fakeNodeHostKey,
			Streams:  []string{proto.StreamSSH},
		})

		// handleNode must promote immediately via refusedAtDoor -> lookupMemberAndPromote,
		// releasing the unauth slot right away rather than pinning it until maxLifetime.
		if got := s.sshLimiter.unauthCount(); got != 0 {
			_ = ys.Close()
			_ = cc.Close()
			t.Fatalf("unauthCount right after enrolled handleNode = %d, want 0", got)
		}
		if got := s.activeNodeSubsystems.Load(); got != 1 {
			_ = ys.Close()
			_ = cc.Close()
			t.Fatalf("activeNodeSubsystems = %d, want 1", got)
		}

		// Stay connected past both sshUnauthIdleTimeout and sshUnknownMaxLifetime.
		time.Sleep(350 * time.Millisecond)
		if got := s.Mesh.HeldNodes(); got != 1 {
			_ = ys.Close()
			_ = cc.Close()
			t.Fatalf("HeldNodes after timeouts = %d, want 1", got)
		}
		if out := mustRunSSH(t, cc, "info"); !strings.Contains(out, room.ID) {
			_ = ys.Close()
			_ = cc.Close()
			t.Fatalf("info after handleNode promotion = %q, want room %s", out, room.ID)
		}

		_ = ys.Close()
		_ = cc.Close()

		waitForTimeout(t, "handleNode slots drained", 2*time.Second, func() bool {
			return s.activeNodeSubsystems.Load() == 0 && s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("handle_node_unknown_key_does_not_promote", func(t *testing.T) {
		s := newSSHTestServer(t, Config{
			sshUnauthIdleTimeout:  100 * time.Millisecond,
			sshUnknownMaxLifetime: 5 * time.Second,
		})
		addr := listenSSHTest(t, s, false).Addr().String()
		strangerSigner, _ := mintSigner(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "tunn", strangerSigner)
		if got := s.sshLimiter.unauthCount(); got != 1 {
			_ = cc.Close()
			t.Fatalf("unauthCount before unknown handleNode = %d, want 1", got)
		}

		ch, reqs := openNodeSubsystemChannel(t, cc)
		go gossh.DiscardRequests(reqs)
		cfg := yamux.DefaultConfig()
		cfg.LogOutput = io.Discard
		ys, err := yamux.Client(ch, cfg)
		if err != nil {
			_ = ch.Close()
			_ = cc.Close()
			t.Fatalf("yamux.Client: %v", err)
		}
		st, err := ys.OpenStream()
		if err != nil {
			_ = ys.Close()
			_ = ch.Close()
			_ = cc.Close()
			t.Fatalf("OpenStream: %v", err)
		}
		ctrl := proto.NewConn(st)
		if err := ctrl.Send(proto.Msg{
			Type:     proto.TypeHello,
			Version:  proto.Version,
			Platform: "linux/amd64",
			Streams:  []string{proto.StreamSSH},
		}); err != nil {
			_ = ys.Close()
			_ = ch.Close()
			_ = cc.Close()
			t.Fatalf("Send hello: %v", err)
		}
		msg, err := ctrl.Recv()
		if err != nil {
			_ = ys.Close()
			_ = ch.Close()
			_ = cc.Close()
			t.Fatalf("Recv: %v", err)
		}
		if msg.Type != proto.TypeError || msg.Error != mesh.ErrNotNodeKey.Error() {
			_ = ys.Close()
			_ = ch.Close()
			_ = cc.Close()
			t.Fatalf("unknown handleNode msg = %+v, want TypeError(%q)", msg, mesh.ErrNotNodeKey.Error())
		}
		_ = ys.Close()
		_ = ch.Close()

		// Unknown key must remain unpromoted and get reaped by unauthIdleTimeout.
		assertClientClosedPromptly(t, cc, 2*time.Second)
		_ = cc.Close()

		waitForTimeout(t, "unknown handleNode drained", 2*time.Second, func() bool {
			return s.activeNodeSubsystems.Load() == 0 && s.activeSessions.Load() == 0 && s.sshLimiter.unauthCount() == 0
		})
		assertNoSessionGoroutineLeak(t, base)
	})
}
