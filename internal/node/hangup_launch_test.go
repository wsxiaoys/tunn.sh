package node

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
)

// TestHangupDuringLaunchKillsCommand pins the one window hangup could miss: a
// client that closes its session channel while the command is still being
// launched. hangup runs on the request loop — the same goroutine that spawned
// the command — so a close delivered right after Start can reach it before
// runPipes has recorded the command (s.cmd still nil), and the signal is then
// never sent: the command runs on with nobody attached, and stays in the
// process-global child table for a later reap. Without the recordCmd handshake
// the early close leaks the process; with it, the group is signalled the
// moment the command is recorded.
func TestHangupDuringLaunchKillsCommand(t *testing.T) {
	t.Setenv("SHELL", "/bin/sh")
	srv := newInnerServer(hostKey(t), "")
	k := signer(t)
	srv.setKeys([]string{string(ssh.MarshalAuthorizedKey(k.PublicKey()))})

	// pidOf polls path for the pid the command wrote, giving it up to d to
	// appear; 0 means the command never got as far as writing it.
	pidOf := func(path string, d time.Duration) int {
		deadline := time.Now().Add(d)
		for {
			if b, err := os.ReadFile(path); err == nil {
				if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
					return p
				}
			}
			if time.Now().After(deadline) {
				return 0
			}
			time.Sleep(5 * time.Millisecond)
		}
	}

	// The window is a race, so try more than once: each attempt closes during
	// launch, and a single surviving process is the bug.
	const attempts = 10
	for i := 0; i < attempts; i++ {
		cl, err := dial(t, srv, k)
		if err != nil {
			t.Fatal(err)
		}
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		pf := filepath.Join(t.TempDir(), "pid")
		// Write the group leader's pid, then stay alive: SIGHUP ends it, but a
		// missed hangup leaves it sleeping for the full 30s.
		if err := sess.Start("echo $$ > " + pf + "; exec sleep 30"); err != nil {
			t.Fatal(err)
		}
		// The caller goes away while the command is still being launched.
		_ = sess.Close()
		_ = cl.Close()

		pid := pidOf(pf, 500*time.Millisecond)
		if pid == 0 {
			continue // killed before it could start, or never launched: no leak
		}
		// A hung-up command dies at once; give the signal a moment to land.
		deadline := time.Now().Add(2 * time.Second)
		for {
			if err := syscall.Kill(pid, 0); err != nil {
				break // gone: it was hung up
			}
			if time.Now().After(deadline) {
				_ = syscall.Kill(-pid, syscall.SIGKILL)
				t.Fatalf("attempt %d: command pid %d outlived the caller that started it", i, pid)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
}
