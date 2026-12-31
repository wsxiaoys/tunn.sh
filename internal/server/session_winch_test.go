package server

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	wishtea "charm.land/wish/v2/bubbletea"
	gossh "golang.org/x/crypto/ssh"
)

func marshalPtyReqPayload(term string, cols, rows, widthPx, heightPx uint32, modes []byte) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(term)))
	buf.WriteString(term)
	_ = binary.Write(&buf, binary.BigEndian, cols)
	_ = binary.Write(&buf, binary.BigEndian, rows)
	_ = binary.Write(&buf, binary.BigEndian, widthPx)
	_ = binary.Write(&buf, binary.BigEndian, heightPx)
	_ = binary.Write(&buf, binary.BigEndian, uint32(len(modes)))
	buf.Write(modes)
	return buf.Bytes()
}

func marshalWinchPayload(cols, rows, widthPx, heightPx uint32) []byte {
	var buf bytes.Buffer
	_ = binary.Write(&buf, binary.BigEndian, cols)
	_ = binary.Write(&buf, binary.BigEndian, rows)
	_ = binary.Write(&buf, binary.BigEndian, widthPx)
	_ = binary.Write(&buf, binary.BigEndian, heightPx)
	return buf.Bytes()
}

// leakedSessionStacks returns stack dumps of any goroutines still stuck in
// SSH session request handling, our request pump, or wish bubbletea resize
// watchers.
func leakedSessionStacks() []string {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, len(buf)*2)
	}
	needles := []string{
		"charm.land/ssh.(*session).handleRequests",
		"tunn.sh/internal/server.(*filteredSessionNewChannel).pumpRequests",
		"tunn.sh/internal/server.(*Server).handleSessionChannel",
		"charm.land/wish/v2/bubbletea.MiddlewareWithProgramHandler",
	}
	var leaked []string
	for _, block := range strings.Split(string(buf), "\n\n") {
		for _, needle := range needles {
			if strings.Contains(block, needle) {
				leaked = append(leaked, block)
				break
			}
		}
	}
	return leaked
}

func assertNoSessionGoroutineLeak(t *testing.T, base int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		leaked := leakedSessionStacks()
		cur := runtime.NumGoroutine()
		if len(leaked) == 0 && cur <= base {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("goroutine leak detected: count=%d (baseline=%d), leaked session stacks=%d:\n%s",
				cur, base, len(leaked), strings.Join(leaked, "\n\n"))
		}
		runtime.Gosched()
		time.Sleep(10 * time.Millisecond)
	}
}

func dialWinchKeylessSSH(t *testing.T, addr, user string) *gossh.Client {
	t.Helper()
	cc, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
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
		t.Fatalf("keyless gossh.Dial: %v", err)
	}
	return cc
}

func dialWinchKeyedSSH(t *testing.T, addr, user string, signer gossh.Signer) *gossh.Client {
	t.Helper()
	cc, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User:            user,
		Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("gossh.Dial(%s): %v", user, err)
	}
	return cc
}

// Not t.Parallel(): asserts process-wide goroutine count and stacks return to
// baseline with zero leaked session/pump goroutines.
func TestSessionWinch_UnauthenticatedFloodNoLeak(t *testing.T) {
	t.Run("keyless_pty_winch_flood", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeylessSSH(t, addr, "dev")
		ptyPayload := marshalPtyReqPayload("xterm-256color", 80, 24, 640, 480, []byte{0})

		for i := 0; i < 25; i++ {
			ch, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				_ = cc.Close()
				t.Fatalf("iter %d OpenChannel: %v", i, err)
			}
			go gossh.DiscardRequests(reqs)

			ok, err := ch.SendRequest("pty-req", true, ptyPayload)
			if err != nil || !ok {
				_ = ch.Close()
				_ = cc.Close()
				t.Fatalf("iter %d pty-req: ok=%v err=%v", i, ok, err)
			}
			// Second pty-req on the same channel must be rejected.
			if ok, err := ch.SendRequest("pty-req", true, marshalPtyReqPayload("vt100", 10, 10, 0, 0, []byte{0})); err != nil || ok {
				_ = ch.Close()
				_ = cc.Close()
				t.Fatalf("iter %d duplicate pty-req: ok=%v err=%v, want false/nil", i, ok, err)
			}
			for j := 0; j < 50; j++ {
				wantReply := j%10 == 0
				ok, err := ch.SendRequest("window-change", wantReply, marshalWinchPayload(uint32(80+j), uint32(24+j), 0, 0))
				if err != nil || (wantReply && !ok) {
					_ = ch.Close()
					_ = cc.Close()
					t.Fatalf("iter %d winch %d: ok=%v err=%v", i, j, ok, err)
				}
			}
			// Malformed window-change must be rejected without wedging.
			if ok, err := ch.SendRequest("window-change", true, []byte{1, 2, 3}); err != nil || ok {
				_ = ch.Close()
				_ = cc.Close()
				t.Fatalf("iter %d malformed window-change: ok=%v err=%v, want false/nil", i, ok, err)
			}
			// Close without ever sending shell/exec.
			_ = ch.Close()
		}
		_ = cc.Close()

		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("publickey_pty_winch_flood", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
		signer, _ := mintSigner(t) // unknown key (no room)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "dev", signer)
		ptyPayload := marshalPtyReqPayload("xterm", 80, 24, 0, 0, []byte{0})

		for i := 0; i < 25; i++ {
			ch, reqs, err := cc.OpenChannel("session", nil)
			if err != nil {
				_ = cc.Close()
				t.Fatalf("iter %d OpenChannel: %v", i, err)
			}
			go gossh.DiscardRequests(reqs)

			ok, err := ch.SendRequest("pty-req", true, ptyPayload)
			if err != nil || !ok {
				_ = ch.Close()
				_ = cc.Close()
				t.Fatalf("iter %d pty-req: ok=%v err=%v", i, ok, err)
			}
			for j := 0; j < 50; j++ {
				if _, err := ch.SendRequest("window-change", false, marshalWinchPayload(uint32(100+j), uint32(30+j), 0, 0)); err != nil {
					_ = ch.Close()
					_ = cc.Close()
					t.Fatalf("iter %d winch %d: %v", i, j, err)
				}
			}
			_ = ch.Close()
		}
		_ = cc.Close()

		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("winch_ordering_and_malformed_pty", func(t *testing.T) {
		_, addr := startSSHTestServer(t)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeylessSSH(t, addr, "dev")

		// Channel 1: window-change before pty-req, malformed pty-req, and
		// rejected unknown subsystem must not mark handled.
		ch, reqs, err := cc.OpenChannel("session", nil)
		if err != nil {
			_ = cc.Close()
			t.Fatalf("OpenChannel 1: %v", err)
		}
		go gossh.DiscardRequests(reqs)

		if ok, err := ch.SendRequest("window-change", true, marshalWinchPayload(100, 40, 0, 0)); err != nil || ok {
			t.Fatalf("window-change before pty-req: ok=%v err=%v, want false/nil", ok, err)
		}
		if ok, err := ch.SendRequest("pty-req", true, []byte{0, 0, 0, 5, 'x'}); err != nil || ok {
			t.Fatalf("malformed pty-req: ok=%v err=%v, want false/nil", ok, err)
		}
		if ok, err := ch.SendRequest("window-change", true, marshalWinchPayload(100, 40, 0, 0)); err != nil || ok {
			t.Fatalf("window-change after malformed pty-req: ok=%v err=%v, want false/nil", ok, err)
		}
		// Unknown subsystem is rejected and must leave handled=false so a
		// subsequent valid pty-req + window-change still works.
		if ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Value string }{"bogus"})); err != nil || ok {
			t.Fatalf("bogus subsystem: ok=%v err=%v, want false/nil", ok, err)
		}
		if ok, err := ch.SendRequest("pty-req", true, marshalPtyReqPayload("xterm", 80, 24, 0, 0, []byte{0})); err != nil || !ok {
			t.Fatalf("pty-req after rejected subsystem: ok=%v err=%v, want true/nil", ok, err)
		}
		if ok, err := ch.SendRequest("window-change", true, marshalWinchPayload(100, 40, 0, 0)); err != nil || !ok {
			t.Fatalf("window-change after valid pty-req: ok=%v err=%v, want true/nil", ok, err)
		}
		_ = ch.Close()

		// Channel 2: pty-req after shell must be rejected and must NOT enable window-change.
		ch2, reqs2, err := cc.OpenChannel("session", nil)
		if err != nil {
			_ = cc.Close()
			t.Fatalf("OpenChannel 2: %v", err)
		}
		go gossh.DiscardRequests(reqs2)
		if ok, err := ch2.SendRequest("shell", true, nil); err != nil || !ok {
			t.Fatalf("shell: ok=%v err=%v, want true/nil", ok, err)
		}
		// pty-req after shell is rejected (ignore channel-closed errors if shell exited quickly).
		if ok, err := ch2.SendRequest("pty-req", true, marshalPtyReqPayload("xterm", 80, 24, 0, 0, []byte{0})); err == nil && ok {
			t.Fatal("pty-req after shell unexpectedly succeeded")
		}
		if ok, err := ch2.SendRequest("window-change", true, marshalWinchPayload(100, 40, 0, 0)); err == nil && ok {
			t.Fatal("window-change without pty after shell unexpectedly succeeded")
		}
		_ = ch2.Close()
		_ = cc.Close()

		assertNoSessionGoroutineLeak(t, base)
	})
}

// Not t.Parallel(): asserts zero leaked goroutines after resizing non-draining
// PTY sessions (expose, skills, sftp, info --watch, ssh -t <cmd>, and keyless).
func TestSessionWinch_NonDrainingSessionsNoLeak(t *testing.T) {
	t.Run("expose", func(t *testing.T) {
		s := newSSHTestServer(t, Config{ExposeDomain: "expose.example.com"})
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, exposeUser, signer)
		for i := 0; i < 5; i++ {
			sess, err := cc.NewSession()
			if err != nil {
				t.Fatalf("iter %d NewSession: %v", i, err)
			}
			if err := sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d RequestPty: %v", i, err)
			}
			if err := sess.Start("--help"); err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d Start: %v", i, err)
			}
			for j := 0; j < 20; j++ {
				_ = sess.WindowChange(30+j, 100+j)
			}
			_ = sess.Wait()
			_ = sess.Close()
		}
		_ = cc.Close()

		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("skills_and_sftp", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, skillsUser, signer)
		for i := 0; i < 5; i++ {
			sess, err := cc.NewSession()
			if err != nil {
				t.Fatalf("iter %d NewSession: %v", i, err)
			}
			if err := sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d RequestPty: %v", i, err)
			}
			if err := sess.Shell(); err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d Shell: %v", i, err)
			}
			for j := 0; j < 20; j++ {
				_ = sess.WindowChange(30+j, 100+j)
			}
			_ = sess.Wait()
			_ = sess.Close()
		}
		_ = cc.Close()

		// Unauthorized SFTP subsystem with PTY + repeated window-change.
		unauthSigner, _ := mintSigner(t)
		ucc := dialWinchKeyedSSH(t, addr, skillsUser, unauthSigner)
		for i := 0; i < 5; i++ {
			sess, err := ucc.NewSession()
			if err != nil {
				t.Fatalf("sftp iter %d NewSession: %v", i, err)
			}
			if err := sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
				_ = sess.Close()
				t.Fatalf("sftp iter %d RequestPty: %v", i, err)
			}
			stderr, err := sess.StderrPipe()
			if err != nil {
				_ = sess.Close()
				t.Fatalf("sftp iter %d StderrPipe: %v", i, err)
			}
			if err := sess.RequestSubsystem("sftp"); err != nil {
				_ = sess.Close()
				t.Fatalf("sftp iter %d RequestSubsystem: %v", i, err)
			}
			for j := 0; j < 10; j++ {
				_ = sess.WindowChange(30+j, 90+j)
			}
			_, _ = io.ReadAll(stderr)
			_ = sess.Close()
		}
		_ = ucc.Close()

		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("info_watch", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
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
		if err := sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("RequestPty: %v", err)
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("StdoutPipe: %v", err)
		}
		if err := sess.Start("info --watch"); err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("Start(info --watch): %v", err)
		}
		// Wait for the initial JSON snapshot line so watchInfo is actively streaming.
		lineCh := make(chan string, 1)
		errCh := make(chan error, 1)
		go func() {
			r := bufio.NewReader(stdout)
			line, err := r.ReadString('\n')
			if err != nil {
				errCh <- err
				return
			}
			lineCh <- line
		}()
		select {
		case line := <-lineCh:
			if !strings.Contains(line, "{") {
				t.Fatalf("unexpected info --watch line: %q", line)
			}
		case err := <-errCh:
			t.Fatalf("read info --watch: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for info --watch initial line")
		}

		// Flood window-change while info --watch is active and non-draining.
		for j := 0; j < 25; j++ {
			if err := sess.WindowChange(25+j, 90+j); err != nil {
				t.Fatalf("WindowChange %d: %v", j, err)
			}
		}
		_ = sess.Close()
		_ = cc.Close()

		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("ssh_t_cmd_and_keyless", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)
		settleGoroutines()
		base := runtime.NumGoroutine()

		// Keyed `ssh -t tunn.sh info`
		cc := dialWinchKeyedSSH(t, addr, "dev", signer)
		for i := 0; i < 5; i++ {
			sess, err := cc.NewSession()
			if err != nil {
				t.Fatalf("iter %d NewSession: %v", i, err)
			}
			if err := sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d RequestPty: %v", i, err)
			}
			if err := sess.Start("info"); err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d Start(info): %v", i, err)
			}
			for j := 0; j < 20; j++ {
				_ = sess.WindowChange(30+j, 100+j)
			}
			_ = sess.Wait()
			_ = sess.Close()
		}
		_ = cc.Close()

		// Keyless `ssh -t tunn.sh`
		kcc := dialWinchKeylessSSH(t, addr, "dev")
		for i := 0; i < 5; i++ {
			sess, err := kcc.NewSession()
			if err != nil {
				t.Fatalf("keyless iter %d NewSession: %v", i, err)
			}
			if err := sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
				_ = sess.Close()
				t.Fatalf("keyless iter %d RequestPty: %v", i, err)
			}
			if err := sess.Shell(); err != nil {
				_ = sess.Close()
				t.Fatalf("keyless iter %d Shell: %v", i, err)
			}
			for j := 0; j < 20; j++ {
				_ = sess.WindowChange(30+j, 100+j)
			}
			_ = sess.Wait()
			_ = sess.Close()
		}
		_ = kcc.Close()

		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})
}

func TestSessionWinch_ConcurrentChannelsIsolated(t *testing.T) {
	t.Parallel()

	s := newSSHTestServer(t, Config{})

	type observedSession struct {
		name  string
		pty   ssh.Pty
		winch <-chan ssh.Window
		isPty bool
		stop  chan struct{}
	}
	sessionsCh := make(chan observedSession, 3)

	s.SSH.Handler = func(sess ssh.Session) {
		sess = s.wrapSessionPty(sess)
		pty, winch, isPty := sess.Pty()
		stop := make(chan struct{})
		name := strings.Join(sess.Command(), " ")
		sessionsCh <- observedSession{
			name:  name,
			pty:   pty,
			winch: winch,
			isPty: isPty,
			stop:  stop,
		}
		<-stop
		_ = sess.Exit(0)
	}

	addr := listenSSHTest(t, s, false).Addr().String()
	signer, _ := mintSigner(t)
	cc := dialWinchKeyedSSH(t, addr, "dev", signer)
	defer cc.Close()

	// Open 3 concurrent session channels on the SAME SSH connection:
	// chanA (PTY 80x24), chanB (PTY 100x30), chanC (no PTY).
	sessA, err := cc.NewSession()
	if err != nil {
		t.Fatalf("NewSession A: %v", err)
	}
	defer sessA.Close()
	if err := sessA.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
		t.Fatalf("RequestPty A: %v", err)
	}
	if err := sessA.Start("A"); err != nil {
		t.Fatalf("Start A: %v", err)
	}

	sessB, err := cc.NewSession()
	if err != nil {
		t.Fatalf("NewSession B: %v", err)
	}
	defer sessB.Close()
	if err := sessB.RequestPty("vt100", 30, 100, gossh.TerminalModes{}); err != nil {
		t.Fatalf("RequestPty B: %v", err)
	}
	if err := sessB.Start("B"); err != nil {
		t.Fatalf("Start B: %v", err)
	}

	sessC, err := cc.NewSession()
	if err != nil {
		t.Fatalf("NewSession C: %v", err)
	}
	defer sessC.Close()
	if err := sessC.Start("C"); err != nil {
		t.Fatalf("Start C: %v", err)
	}

	obs := make(map[string]observedSession, 3)
	for i := 0; i < 3; i++ {
		select {
		case o := <-sessionsCh:
			obs[o.name] = o
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for session %d/3", i+1)
		}
	}
	defer func() {
		for _, o := range obs {
			select {
			case <-o.stop:
			default:
				close(o.stop)
			}
		}
	}()

	obsA, obsB, obsC := obs["A"], obs["B"], obs["C"]
	if !obsA.isPty || obsA.pty.Term != "xterm-256color" || obsA.pty.Window.Width != 80 || obsA.pty.Window.Height != 24 {
		t.Fatalf("chanA initial pty = (%+v, isPty=%v), want xterm-256color 80x24", obsA.pty, obsA.isPty)
	}
	if !obsB.isPty || obsB.pty.Term != "vt100" || obsB.pty.Window.Width != 100 || obsB.pty.Window.Height != 30 {
		t.Fatalf("chanB initial pty = (%+v, isPty=%v), want vt100 100x30", obsB.pty, obsB.isPty)
	}
	if obsC.isPty {
		t.Fatalf("chanC unexpectedly reported isPty=true: %+v", obsC.pty)
	}

	// Drain initial pre-buffered windows from both PTY channels.
	expectWin := func(label string, ch <-chan ssh.Window, wantW, wantH int) {
		t.Helper()
		select {
		case w := <-ch:
			if w.Width != wantW || w.Height != wantH {
				t.Fatalf("%s got window %dx%d, want %dx%d", label, w.Width, w.Height, wantW, wantH)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s timed out waiting for window %dx%d", label, wantW, wantH)
		}
	}
	expectNoWin := func(label string, ch <-chan ssh.Window) {
		t.Helper()
		select {
		case w := <-ch:
			t.Fatalf("%s unexpectedly received cross-channel window %+v", label, w)
		case <-time.After(50 * time.Millisecond):
		}
	}

	expectWin("chanA initial", obsA.winch, 80, 24)
	expectWin("chanB initial", obsB.winch, 100, 30)

	// Resize A only -> B must receive nothing.
	if err := sessA.WindowChange(40, 120); err != nil {
		t.Fatalf("WindowChange A: %v", err)
	}
	expectWin("chanA resize", obsA.winch, 120, 40)
	expectNoWin("chanB after A resize", obsB.winch)

	// Resize B only -> A must receive nothing.
	if err := sessB.WindowChange(50, 140); err != nil {
		t.Fatalf("WindowChange B: %v", err)
	}
	expectWin("chanB resize", obsB.winch, 140, 50)
	expectNoWin("chanA after B resize", obsA.winch)

	// Close A -> B must remain fully functional and unaffected.
	close(obsA.stop)
	_ = sessA.Wait()
	_ = sessA.Close()

	if err := sessB.WindowChange(60, 160); err != nil {
		t.Fatalf("WindowChange B after A close: %v", err)
	}
	expectWin("chanB resize after A close", obsB.winch, 160, 60)

	close(obsB.stop)
	close(obsC.stop)
	_ = sessB.Wait()
	_ = sessC.Wait()

	if got := s.ptySnapshotCount.Load(); got != 0 {
		t.Fatalf("ptySnapshotCount = %d, want 0", got)
	}
}

type resizeRecorderModel struct {
	mu      sync.Mutex
	sizes   []tea.WindowSizeMsg
	updated chan tea.WindowSizeMsg
}

func (m *resizeRecorderModel) Init() tea.Cmd { return nil }

func (m *resizeRecorderModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.mu.Lock()
		m.sizes = append(m.sizes, msg)
		m.mu.Unlock()
		select {
		case m.updated <- msg:
		default:
		}
	case tea.KeyPressMsg:
		if msg.String() == "q" {
			return m, tea.Quit
		}
	}
	return m, nil
}

func (m *resizeRecorderModel) View() tea.View {
	return tea.NewView("ok")
}

// Not t.Parallel(): asserts zero leaked goroutines on live Bubble Tea sessions
// and verifies wish/v2/bubbletea never spins when a session ends while the SSH
// connection stays open.
func TestSessionWinch_BubbleTeaLiveResizeAndNoSpin(t *testing.T) {
	t.Run("wishtea_initial_coalesce_and_no_spin", func(t *testing.T) {
		s := newSSHTestServer(t, Config{})
		rec := &resizeRecorderModel{updated: make(chan tea.WindowSizeMsg, 64)}
		s.tea = wishtea.Middleware(func(sess ssh.Session) (tea.Model, []tea.ProgramOption) {
			return rec, []tea.ProgramOption{tea.WithoutSignalHandler()}
		})(func(ssh.Session) {})

		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)
		settleGoroutines()
		base := runtime.NumGoroutine()

		cc := dialWinchKeyedSSH(t, addr, "dev", signer)

		waitForSize := func(wantW, wantH int) {
			t.Helper()
			deadline := time.After(5 * time.Second)
			for {
				select {
				case sz := <-rec.updated:
					if sz.Width == wantW && sz.Height == wantH {
						return
					}
				case <-deadline:
					rec.mu.Lock()
					got := append([]tea.WindowSizeMsg(nil), rec.sizes...)
					rec.mu.Unlock()
					t.Fatalf("timed out waiting for WindowSizeMsg{%d,%d}; got %+v", wantW, wantH, got)
				}
			}
		}

		// Session 1: initial PTY size + burst resizes + channel close while conn stays open.
		sess, err := cc.NewSession()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("NewSession: %v", err)
		}
		if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("RequestPty: %v", err)
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("StdoutPipe: %v", err)
		}
		go func() { _, _ = io.Copy(io.Discard, stdout) }()

		if err := sess.Shell(); err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("Shell: %v", err)
		}

		// Initial dimensions pre-buffered in ownWinch must reach Bubble Tea.
		waitForSize(80, 24)

		// Burst 25 rapid resizes ending at 140x50; coalescing must deliver 140x50
		// without blocking.
		for j := 0; j < 24; j++ {
			if err := sess.WindowChange(25+j, 85+j); err != nil {
				t.Fatalf("WindowChange %d: %v", j, err)
			}
		}
		if err := sess.WindowChange(50, 140); err != nil {
			t.Fatalf("final WindowChange: %v", err)
		}
		waitForSize(140, 50)

		// End the session by closing the channel while keeping the underlying
		// SSH connection open. Because ownWinch is never closed, wish/v2/bubbletea
		// must NOT spin sending zero-sized WindowSizeMsg{0, 0}.
		_ = sess.Close()
		time.Sleep(150 * time.Millisecond)

		// Session 2 on the SAME open connection: pre-shell resize before Shell().
		sess2, err := cc.NewSession()
		if err != nil {
			_ = cc.Close()
			t.Fatalf("NewSession 2: %v", err)
		}
		if err := sess2.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			_ = sess2.Close()
			_ = cc.Close()
			t.Fatalf("RequestPty 2: %v", err)
		}
		if err := sess2.WindowChange(32, 112); err != nil {
			_ = sess2.Close()
			_ = cc.Close()
			t.Fatalf("pre-shell WindowChange 2: %v", err)
		}
		stdout2, err := sess2.StdoutPipe()
		if err != nil {
			_ = sess2.Close()
			_ = cc.Close()
			t.Fatalf("StdoutPipe 2: %v", err)
		}
		stdin2, err := sess2.StdinPipe()
		if err != nil {
			_ = sess2.Close()
			_ = cc.Close()
			t.Fatalf("StdinPipe 2: %v", err)
		}
		go func() { _, _ = io.Copy(io.Discard, stdout2) }()
		if err := sess2.Shell(); err != nil {
			_ = sess2.Close()
			_ = cc.Close()
			t.Fatalf("Shell 2: %v", err)
		}
		// Must receive the pre-shell coalesced 112x32 size.
		waitForSize(112, 32)
		_, _ = stdin2.Write([]byte("q"))
		_ = sess2.WindowChange(35, 118) // resize arriving around program.Run() exit
		_ = sess2.Wait()
		_ = sess2.Close()
		time.Sleep(100 * time.Millisecond)

		rec.mu.Lock()
		for _, sz := range rec.sizes {
			if sz.Width == 0 && sz.Height == 0 {
				rec.mu.Unlock()
				t.Fatalf("observed zero-sized WindowSizeMsg (ownWinch was closed / tea spun): %+v", rec.sizes)
			}
		}
		rec.mu.Unlock()

		// Now close the underlying SSH connection and verify zero leaked goroutines.
		_ = cc.Close()
		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})

	t.Run("real_room_tui_pre_shell_and_live_resizes", func(t *testing.T) {
		s, addr := startSSHTestServer(t)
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
		if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("RequestPty: %v", err)
		}
		// Pre-shell resize (previously deadlocked charm.land/ssh immediately).
		if err := sess.WindowChange(28, 96); err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("pre-shell WindowChange: %v", err)
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("StdoutPipe: %v", err)
		}
		stdin, err := sess.StdinPipe()
		if err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("StdinPipe: %v", err)
		}
		if err := sess.Shell(); err != nil {
			_ = sess.Close()
			_ = cc.Close()
			t.Fatalf("Shell: %v", err)
		}

		// Burst live resizes, then quit TUI cleanly.
		for j := 0; j < 20; j++ {
			_ = sess.WindowChange(30+j, 100+j)
		}
		_, _ = stdin.Write([]byte("q"))
		_, _ = io.Copy(io.Discard, stdout)
		_ = sess.Wait()
		_ = sess.Close()

		// Keep connection alive briefly after session ends, then close.
		time.Sleep(50 * time.Millisecond)
		_ = cc.Close()

		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d, want 0", got)
		}
		assertNoSessionGoroutineLeak(t, base)
	})
}

type fakeNewChannel struct {
	acceptErr error
	reqs      <-chan *gossh.Request
}

func (f *fakeNewChannel) Accept() (gossh.Channel, <-chan *gossh.Request, error) {
	if f.acceptErr != nil {
		return nil, nil, f.acceptErr
	}
	return nil, f.reqs, nil
}
func (f *fakeNewChannel) Reject(gossh.RejectionReason, string) error { return nil }
func (f *fakeNewChannel) ChannelType() string                        { return "session" }
func (f *fakeNewChannel) ExtraData() []byte                          { return nil }

func TestSessionWinch_ParseAndPumpUnit(t *testing.T) {
	t.Parallel()

	t.Run("parsePtyRequestWindow", func(t *testing.T) {
		validCases := []struct {
			name    string
			payload []byte
			want    ssh.Window
		}{
			{
				name:    "empty_modes",
				payload: marshalPtyReqPayload("xterm", 80, 24, 640, 480, nil),
				want:    ssh.Window{Width: 80, Height: 24, WidthPixels: 640, HeightPixels: 480},
			},
			{
				name:    "tty_op_end",
				payload: marshalPtyReqPayload("xterm-256color", 120, 40, 0, 0, []byte{0}),
				want:    ssh.Window{Width: 120, Height: 40},
			},
			{
				name:    "opcode_pair_and_end",
				payload: marshalPtyReqPayload("vt100", 100, 30, 10, 20, []byte{53, 0, 0, 0, 1, 0}),
				want:    ssh.Window{Width: 100, Height: 30, WidthPixels: 10, HeightPixels: 20},
			},
			{
				name:    "opcode_above_160_stops",
				payload: marshalPtyReqPayload("vt100", 90, 25, 0, 0, []byte{161, 0xff}),
				want:    ssh.Window{Width: 90, Height: 25},
			},
		}
		for _, tc := range validCases {
			got, ok := parsePtyRequestWindow(tc.payload)
			if !ok || got != tc.want {
				t.Errorf("%s: got (%+v, %v), want (%+v, true)", tc.name, got, ok, tc.want)
			}
		}

		invalidCases := []struct {
			name    string
			payload []byte
		}{
			{name: "empty", payload: nil},
			{name: "short_term_len", payload: []byte{0, 0}},
			{name: "term_len_overflow", payload: []byte{0, 0, 0, 10, 'a', 'b'}},
			{name: "short_window", payload: []byte{0, 0, 0, 1, 'x', 0, 0, 0, 80}},
			{name: "missing_modes_len", payload: []byte{
				0, 0, 0, 1, 'x',
				0, 0, 0, 80, 0, 0, 0, 24, 0, 0, 0, 0, 0, 0, 0, 0,
			}},
			{name: "truncated_mode_arg", payload: marshalPtyReqPayload("xterm", 80, 24, 0, 0, []byte{53, 0, 1})},
		}
		for _, tc := range invalidCases {
			if _, ok := parsePtyRequestWindow(tc.payload); ok {
				t.Errorf("%s: expected ok=false", tc.name)
			}
		}
	})

	t.Run("accept_error_no_pump", func(t *testing.T) {
		done := make(chan struct{})
		defer close(done)
		wrapped := &filteredSessionNewChannel{
			NewChannel: &fakeNewChannel{acceptErr: errors.New("boom")},
			state:      newSessionChannelState(),
			done:       done,
		}
		if _, _, err := wrapped.Accept(); err == nil {
			t.Fatal("expected error from Accept")
		}
	})

	t.Run("pump_exits_when_done_closed", func(t *testing.T) {
		rawReqs := make(chan *gossh.Request)
		done := make(chan struct{})
		wrapped := &filteredSessionNewChannel{
			NewChannel: &fakeNewChannel{reqs: rawReqs},
			state:      newSessionChannelState(),
			done:       done,
		}
		_, filteredReqs, err := wrapped.Accept()
		if err != nil {
			t.Fatalf("Accept: %v", err)
		}
		// Send a request that blocks on unbuffered filteredReqs (no reader),
		// then close done and confirm filteredReqs closes promptly.
		go func() {
			rawReqs <- &gossh.Request{
				Type:    "env",
				Payload: gossh.Marshal(struct{ Key, Value string }{"COLORTERM", "truecolor"}),
			}
		}()
		time.Sleep(10 * time.Millisecond)
		close(done)
		select {
		case _, ok := <-filteredReqs:
			if ok {
				t.Fatal("expected filteredReqs to be closed")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("pumpRequests did not exit after done closed")
		}
	})
}
