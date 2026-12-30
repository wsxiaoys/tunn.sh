package server

import (
	"io"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"
)

// TestPtyWindowChangeRace_ShellAndCommands is a regression test for
// charmbracelet/ssh#58 against tunn.sh's real SSH server call paths
// (session.go shellWithLookup + wish/v2/bubbletea, skill.go sessionNewline /
// handleSFTP, expose.go handleExposeSession).
//
// In charm.land/ssh v0.4.3, handleRequests writes sess.pty.Window on
// window-change without synchronization while sess.Pty() copies *sess.pty on
// the session handler goroutine. Server.snapshotSessionPty + wrapSessionPty
// capture Pty() synchronously inside SessionRequestCallback before the handler
// goroutine starts, eliminating the race while preserving live window updates.
func TestPtyWindowChangeRace_ShellAndCommands(t *testing.T) {
	t.Parallel()

	t.Run("shell_tui", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)

		cc, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
			User:            "dev",
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("gossh.Dial: %v", err)
		}
		defer cc.Close()

		for i := 0; i < 10; i++ {
			sess, err := cc.NewSession()
			if err != nil {
				t.Fatalf("iter %d NewSession: %v", i, err)
			}
			if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d RequestPty: %v", i, err)
			}
			stdout, err := sess.StdoutPipe()
			if err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d StdoutPipe: %v", i, err)
			}
			stdin, err := sess.StdinPipe()
			if err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d StdinPipe: %v", i, err)
			}
			if err := sess.Shell(); err != nil {
				_ = sess.Close()
				t.Fatalf("iter %d Shell: %v", i, err)
			}
			for j := 0; j < 4; j++ {
				_ = sess.WindowChange(30+j, 100+j)
			}
			_, _ = stdin.Write([]byte("q"))
			_, _ = io.Copy(io.Discard, stdout)
			_ = sess.Wait()
			_ = sess.Close()
		}
		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d after shell_tui sessions, want 0", got)
		}
	})

	t.Run("skills_pty", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)

		cc, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
			User:            skillsUser,
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("gossh.Dial: %v", err)
		}
		defer cc.Close()

		for i := 0; i < 20; i++ {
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
			_ = sess.WindowChange(40+i, 120+i)
			_ = sess.Wait()
			_ = sess.Close()
		}
		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d after skills_pty sessions, want 0", got)
		}
	})

	t.Run("expose_pty", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{ExposeDomain: "expose.example.com"})
		addr := listenSSHTest(t, s, false).Addr().String()
		signer, key := mintSigner(t)
		mustCreateRoom(t, s, key)

		cc, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
			User:            exposeUser,
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("gossh.Dial: %v", err)
		}
		defer cc.Close()

		for i := 0; i < 20; i++ {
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
			_ = sess.WindowChange(40+i, 120+i)
			_ = sess.Wait()
			_ = sess.Close()
		}
		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d after expose_pty sessions, want 0", got)
		}
	})

	t.Run("sftp_and_unknown_subsystem", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		signer, _ := mintSigner(t)

		cc, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
			User:            skillsUser,
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(signer)},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("gossh.Dial: %v", err)
		}
		defer cc.Close()

		// Unknown subsystem must be rejected cleanly without leaking ptySnapshots.
		for i := 0; i < 5; i++ {
			sess, err := cc.NewSession()
			if err != nil {
				t.Fatalf("unknown subsystem NewSession: %v", err)
			}
			if err := sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
				_ = sess.Close()
				t.Fatalf("unknown subsystem RequestPty: %v", err)
			}
			if err := sess.RequestSubsystem("bogus-subsystem"); err == nil {
				_ = sess.Close()
				t.Fatal("bogus-subsystem unexpectedly succeeded")
			}
			_ = sess.Close()
		}

		// SFTP subsystem with PTY + immediate window-change (unauthorized key
		// hits handleSFTP -> checkSkillsAccess -> sessionNewline -> sess.Pty()).
		// Note: x/crypto/ssh RequestSubsystem does not mark the session started,
		// so sess.Wait() returns "ssh: session not started" immediately without
		// waiting for handleSFTP. Draining StderrPipe to EOF waits for handleSFTP
		// to pop the PTY snapshot, write the rejection, and call sess.Exit(1).
		for i := 0; i < 10; i++ {
			sess, err := cc.NewSession()
			if err != nil {
				t.Fatalf("sftp NewSession: %v", err)
			}
			if err := sess.RequestPty("xterm", 24, 80, gossh.TerminalModes{}); err != nil {
				_ = sess.Close()
				t.Fatalf("sftp RequestPty: %v", err)
			}
			stderr, err := sess.StderrPipe()
			if err != nil {
				_ = sess.Close()
				t.Fatalf("sftp StderrPipe: %v", err)
			}
			if err := sess.RequestSubsystem("sftp"); err != nil {
				_ = sess.Close()
				t.Fatalf("RequestSubsystem(sftp): %v", err)
			}
			_ = sess.WindowChange(35+i, 90+i)
			out, err := io.ReadAll(stderr)
			if err != nil {
				_ = sess.Close()
				t.Fatalf("sftp stderr read: %v", err)
			}
			if !strings.Contains(string(out), "permission denied") || !strings.HasSuffix(string(out), "\r\n") {
				_ = sess.Close()
				t.Fatalf("sftp stderr = %q, want permission denied with CRLF", out)
			}
			_ = sess.Close()
		}

		if got := s.ptySnapshotCount.Load(); got != 0 {
			t.Fatalf("ptySnapshotCount = %d after subsystem tests, want 0", got)
		}
	})
}
