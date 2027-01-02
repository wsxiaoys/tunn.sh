package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/charmbracelet/x/ansi"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var inviteCodeRe = regexp.MustCompile(`[0-9A-HJ-NP-TV-Z]{5}-[0-9A-HJ-NP-TV-Z]{5}`)

// waitForOutput polls out[off:] every 10ms until pred matches or d elapses.
func waitForOutput(out *syncBuffer, off int, d time.Duration, pred func(plain string) bool) bool {
	if pred(ansi.Strip(out.String()[off:])) {
		return true
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if pred(ansi.Strip(out.String()[off:])) {
				return true
			}
		case <-timer.C:
			return pred(ansi.Strip(out.String()[off:]))
		}
	}
}

// openLiveTUI dials the SSH server as signer with a PTY and brings the TUI to
// a settled modeNormal on the nodes tab, returning the SSH client, session,
// stdin pipe, output buffer, and a done channel closed when sess.Wait() returns.
func openLiveTUI(t *testing.T, addr string, signer gossh.Signer) (*gossh.Client, *gossh.Session, io.WriteCloser, *syncBuffer, <-chan error) {
	t.Helper()
	out := &syncBuffer{}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("TUI output:\n%s", ansi.Strip(out.String()))
		}
	})
	client := dialSSH(t, addr, signer)
	t.Cleanup(func() { _ = client.Close() })
	sess, err := client.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	if err := sess.RequestPty("xterm-256color", 40, 120, gossh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	sess.Stdout = out
	sess.Stderr = out
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- sess.Wait()
	}()

	// Wait for the TUI program to emit initial output, then actively skip the
	// splash and transition animations by sending "2" until the devices tab
	// ("last seen") renders. Waiting passively for "[1] nodes" forces all 32
	// splash+transition frames to play out in real time (which can exceed 5s
	// under heavy -race CI load), and toggling "?" can flip help on/off when a
	// render is delayed. By contrast, "2" skips splash -> transition -> main
	// and is idempotent once on the devices tab, and "last seen" can only
	// render once phaseMain is active.
	waitForTimeout(t, "TUI startup output", 10*time.Second, func() bool {
		return len(out.String()) > 0
	})
	devicesDeadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(ansi.Strip(out.String()), "last seen") {
		if time.Now().After(devicesDeadline) {
			t.Fatal("timed out waiting for TUI devices tab")
		}
		if _, err := stdin.Write([]byte("2")); err != nil {
			t.Fatal(err)
		}
		if waitForOutput(out, 0, 200*time.Millisecond, func(plain string) bool {
			return strings.Contains(plain, "last seen")
		}) {
			break
		}
	}

	// Switch from the devices tab to the nodes tab with "1" (processed strictly
	// after any in-flight "2" bytes on the FIFO stdin stream) and wait until
	// modeNormal on the nodes tab has rendered before returning.
	off := len(out.String())
	if _, err := stdin.Write([]byte("1")); err != nil {
		t.Fatal(err)
	}
	waitForTimeout(t, "TUI nodes tab normal mode", 10*time.Second, func() bool {
		return strings.Contains(ansi.Strip(out.String()[off:]), "invite")
	})
	return client, sess, stdin, out, done
}

// openInviteInTUI presses "i" in the live TUI and extracts the minted invite code.
func openInviteInTUI(t *testing.T, stdin io.Writer, out *syncBuffer) string {
	t.Helper()
	off := len(out.String())
	if _, err := stdin.Write([]byte("i")); err != nil {
		t.Fatal(err)
	}
	var code string
	waitForTimeout(t, "TUI invite dialog", 5*time.Second, func() bool {
		plain := ansi.Strip(out.String()[off:])
		if !strings.Contains(plain, "Invite a node") {
			return false
		}
		code = inviteCodeRe.FindString(plain)
		return code != ""
	})
	return code
}

func TestTUISessionRegistrationRevocationAndLinkCleanup(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	adminSigner, adminKey := mintSigner(t)
	dualSigner, dualKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddDevice(room.ID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}

	// 1. Opening a TUI registers in s.callers; quitting with q unregisters cleanly.
	t.Run("register_and_quit", func(t *testing.T) {
		_, _, stdin, _, done := openLiveTUI(t, addr, adminSigner)
		waitFor(t, "tui registered in s.callers", func() bool { return s.callers.Count() == 1 })
		if _, err := stdin.Write([]byte("q")); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("TUI session did not exit after q")
		}
		waitFor(t, "tui unregistered after q", func() bool { return s.callers.Count() == 0 })
	})

	// 2. Abrupt SSH disconnect while an invite dialog is open cancels the
	// invite link and unregisters the caller session.
	t.Run("abrupt_disconnect_cancels_link", func(t *testing.T) {
		client, _, stdin, out, done := openLiveTUI(t, addr, adminSigner)
		waitFor(t, "tui registered", func() bool { return s.callers.Count() == 1 })
		code := openInviteInTUI(t, stdin, out)

		// Start a claimer waiting on the invite code.
		claimErrCh := make(chan error, 1)
		pending := make(chan struct{})
		go func() {
			_, _, err := s.Pair.Claim(context.Background(), code, pair.Claim{
				Kind:        pair.KindNode,
				Key:         testKey(t),
				Fingerprint: "SHA256:joiner",
				Label:       "joiner",
			}, func(string) { close(pending) })
			claimErrCh <- err
		}()
		select {
		case <-pending:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for pending claim")
		}

		// Abruptly sever the SSH TCP connection.
		_ = client.Close()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("TUI Wait did not return after client close")
		}
		select {
		case err := <-claimErrCh:
			if !errors.Is(err, pair.ErrCanceled) {
				t.Fatalf("claimer err after abrupt disconnect = %v, want pair.ErrCanceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("invite link was not canceled on abrupt SSH disconnect")
		}
		waitFor(t, "tui unregistered after disconnect", func() bool { return s.callers.Count() == 0 })
	})

	// 3. Demoting a dual-role key via RemoveDevice immediately kicks its live
	// TUI session AND cancels its open invite link.
	t.Run("dual_role_demotion_kicks_tui_and_cancels_link", func(t *testing.T) {
		_, _, stdin, out, done := openLiveTUI(t, addr, dualSigner)
		waitFor(t, "dual tui registered", func() bool { return s.callers.Count() == 1 })
		code := openInviteInTUI(t, stdin, out)

		claimErrCh := make(chan error, 1)
		pending := make(chan struct{})
		go func() {
			_, _, err := s.Pair.Claim(context.Background(), code, pair.Claim{
				Kind:        pair.KindNode,
				Key:         testKey(t),
				Fingerprint: "SHA256:joiner2",
				Label:       "joiner2",
			}, func(string) { close(pending) })
			claimErrCh <- err
		}()
		select {
		case <-pending:
		case <-time.After(5 * time.Second):
			t.Fatal("timed out waiting for pending claim")
		}

		// Demote dual from device to node-only.
		if err := s.Mesh.RemoveDevice(room.ID, "dual"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("dual-role TUI was not kicked immediately on RemoveDevice")
		}
		select {
		case err := <-claimErrCh:
			if !errors.Is(err, pair.ErrCanceled) {
				t.Fatalf("claimer err after TUI kick = %v, want pair.ErrCanceled", err)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("invite link was not canceled when TUI was kicked")
		}
		waitFor(t, "dual tui unregistered after kick", func() bool { return s.callers.Count() == 0 })
	})
}

// TestTeaMiddlewareFailsClosed verifies s.tea fails closed when the
// authoritative lookup fails (store outage), returns !ok (revoked between door
// and TUI startup), or returns a node-only key.
func TestTeaMiddlewareFailsClosed(t *testing.T) {
	t.Parallel()

	t.Run("store_unavailable", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{})
		s.Mesh.Store = unavailableStore{s.Mesh.Store}
		pk, _ := sessionKeyPair(t)
		sess := &testSSHSession{
			ctx: newTestSSHContext(t.Context(), "", pk, nil),
			pk:  pk,
			pty: true,
		}
		s.tea(sess)
		if !sess.exited || sess.exitCode != 1 {
			t.Fatalf("exited=%v code=%d, want true, 1", sess.exited, sess.exitCode)
		}
		if !strings.Contains(sess.err.String(), store.ErrUnavailable.Error()) {
			t.Fatalf("stderr = %q, want ErrUnavailable", sess.err.String())
		}
	})

	t.Run("revoked_key", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{})
		pk, _ := sessionKeyPair(t)
		sess := &testSSHSession{
			ctx: newTestSSHContext(t.Context(), "", pk, nil),
			pk:  pk,
			pty: true,
		}
		s.tea(sess)
		if !sess.exited || sess.exitCode != 1 {
			t.Fatalf("exited=%v code=%d, want true, 1", sess.exited, sess.exitCode)
		}
		if !strings.Contains(sess.err.String(), "not in a room") {
			t.Fatalf("stderr = %q, want not in a room", sess.err.String())
		}
	})

	t.Run("node_only_key", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{})
		adminKey := testKey(t)
		room, err := s.Mesh.Store.CreateRoom(adminKey)
		if err != nil {
			t.Fatal(err)
		}
		nodePK, nodeKey := sessionKeyPair(t)
		if _, err := s.Mesh.AddNode(room.ID, nodeKey, "worker"); err != nil {
			t.Fatal(err)
		}
		sess := &testSSHSession{
			ctx: newTestSSHContext(t.Context(), "", nodePK, nil),
			pk:  nodePK,
			pty: true,
		}
		s.tea(sess)
		if !sess.exited || sess.exitCode != 1 {
			t.Fatalf("exited=%v code=%d, want true, 1", sess.exited, sess.exitCode)
		}
		if !strings.Contains(sess.err.String(), "not a device") {
			t.Fatalf("stderr = %q, want not a device", sess.err.String())
		}
	})
}

var _ ssh.Session = (*testSSHSession)(nil)
