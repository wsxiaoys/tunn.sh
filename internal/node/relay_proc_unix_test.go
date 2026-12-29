//go:build unix

package node

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNewRelayCmdSetsWaitDelayAndProcGroup(t *testing.T) {
	t.Parallel()
	cmd := newRelayCmd(context.Background(), Config{
		Server: "tunn.sh",
		SSH:    []string{"ssh"},
	}, false)
	if cmd.WaitDelay != defaultRelayWaitDelay {
		t.Fatalf("WaitDelay = %v, want %v", cmd.WaitDelay, defaultRelayWaitDelay)
	}
	if cmd.SysProcAttr == nil || !cmd.SysProcAttr.Setpgid {
		t.Fatalf("SysProcAttr = %+v, want Setpgid=true", cmd.SysProcAttr)
	}
	if cmd.Cancel == nil {
		t.Fatal("cmd.Cancel = nil, want process-group cancel hook")
	}
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	var pid int
	eventually(t, timeout, "grandchild pid file "+path, func() bool {
		b, err := os.ReadFile(path)
		if err != nil {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || n <= 0 {
			return false
		}
		pid = n
		return true
	})
	return pid
}

func assertProcessGone(t *testing.T, pid int, timeout time.Duration) {
	t.Helper()
	eventually(t, timeout, "grandchild pid "+strconv.Itoa(pid)+" to be terminated", func() bool {
		err := syscall.Kill(pid, 0)
		return errors.Is(err, syscall.ESRCH)
	})
}

// TestRunOnceLingeringGrandchildHoldingStderr verifies both layers of defense
// against the relay Wait() deadlock when ssh exits while a grandchild keeps
// stderr open:
//  1. Process-group teardown (Setpgid + killRelayProcessGroup) immediately
//     reaps an orphaned ProxyCommand grandchild in ssh's process group.
//  2. cmd.WaitDelay bounds cmd.Wait() even if a grandchild escaped the process
//     group (setsid) and keeps holding stderr open after ssh exits.
func TestRunOnceLingeringGrandchildHoldingStderr(t *testing.T) {
	t.Parallel()

	t.Run("grandchild_in_pgrp_reaped", func(t *testing.T) {
		t.Parallel()

		dir := t.TempDir()
		pidFile := filepath.Join(dir, "grandchild.pid")
		scriptPath := filepath.Join(dir, "fake-ssh.sh")

		const wantDiag = "Timeout, server tunn.sh not responding."
		script := "#!/bin/sh\n" +
			"sleep 30 </dev/null >/dev/null &\n" +
			"gpid=$!\n" +
			"printf '%d\\n' \"$gpid\" > " + shQuote(pidFile+".tmp") + "\n" +
			"mv " + shQuote(pidFile+".tmp") + " " + shQuote(pidFile) + "\n" +
			"printf '%s\\n' " + shQuote(wantDiag) + " >&2\n" +
			"exit 255\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		srv := newInnerServer(hostKey(t), "")
		direct := startNodeListener(t, srv)
		cfg := Config{
			Server:        "tunn.sh",
			SSH:           []string{scriptPath},
			StateDir:      dir,
			DataDir:       dir,
			CacheDir:      dir,
			StunPrimary:   "off",
			StunSecondary: "off",
			Log:           &lockedBuf{},
			hooks: &nodeHooks{
				ssh443Mode:     func() string { return "off" },
				relayWaitDelay: 250 * time.Millisecond,
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		done := make(chan error, 1)
		var connected bool
		go func() {
			done <- runOnce(ctx, cfg, srv, direct, &connected, false)
		}()

		gpid := waitForPIDFile(t, pidFile, 3*time.Second)
		t.Cleanup(func() { _ = syscall.Kill(gpid, syscall.SIGKILL) })

		var err error
		select {
		case err = <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("runOnce deadlocked for >3s with grandchild pid %d holding stderr open", gpid)
		}
		if err == nil {
			t.Fatal("runOnce returned nil, want ssh exit error")
		}
		if !strings.Contains(err.Error(), wantDiag) {
			t.Fatalf("runOnce err = %q, want diagnostic %q", err.Error(), wantDiag)
		}
		assertProcessGone(t, gpid, 2*time.Second)
	})

	t.Run("escaped_grandchild_bounded_by_wait_delay", func(t *testing.T) {
		t.Parallel()
		setsidPath, err := exec.LookPath("setsid")
		if err != nil {
			t.Skip("setsid not available")
		}

		dir := t.TempDir()
		pidFile := filepath.Join(dir, "escaped.pid")
		readyFifo := filepath.Join(dir, "escaped.ready")
		if err := syscall.Mkfifo(readyFifo, 0o600); err != nil {
			t.Fatalf("mkfifo %s: %v", readyFifo, err)
		}
		scriptPath := filepath.Join(dir, "fake-ssh-setsid.sh")

		const wantDiag = "keepalive timeout on blackholed relay"
		// Place the grandchild in its own session (setsid) so process-group
		// kill cannot reach it: only cmd.WaitDelay can unblock cmd.Wait().
		// Synchronize via readyFifo from inside the setsid child so fake-ssh
		// cannot exit (triggering yamux EOF -> killRelayProcessGroup) before
		// setsid(2) has moved the grandchild into its new session/pgid.
		childCmd := `printf '%d\n' "$$" > "$1.tmp" && mv "$1.tmp" "$1" && printf 'ok\n' > "$2" && exec sleep 30`
		script := "#!/bin/sh\n" +
			"(" + shQuote(setsidPath) + " /bin/sh -c " + shQuote(childCmd) + " _ " + shQuote(pidFile) + " " + shQuote(readyFifo) + " || printf 'fail\\n' > " + shQuote(readyFifo) + ") </dev/null >/dev/null &\n" +
			"read -r _ < " + shQuote(readyFifo) + "\n" +
			"printf '%s\\n' " + shQuote(wantDiag) + " >&2\n" +
			"exit 255\n"
		if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}

		srv := newInnerServer(hostKey(t), "")
		direct := startNodeListener(t, srv)
		const waitDelay = 250 * time.Millisecond
		cfg := Config{
			Server:        "tunn.sh",
			SSH:           []string{scriptPath},
			StateDir:      dir,
			DataDir:       dir,
			CacheDir:      dir,
			StunPrimary:   "off",
			StunSecondary: "off",
			Log:           &lockedBuf{},
			hooks: &nodeHooks{
				ssh443Mode:     func() string { return "off" },
				relayWaitDelay: waitDelay,
			},
		}

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		done := make(chan error, 1)
		var connected bool
		start := time.Now()
		go func() {
			done <- runOnce(ctx, cfg, srv, direct, &connected, false)
		}()

		gpid := waitForPIDFile(t, pidFile, 3*time.Second)
		t.Cleanup(func() { _ = syscall.Kill(gpid, syscall.SIGKILL) })

		select {
		case err = <-done:
		case <-time.After(3 * time.Second):
			t.Fatalf("runOnce deadlocked for >3s with setsid grandchild pid %d holding stderr open", gpid)
		}
		elapsed := time.Since(start)
		if err == nil {
			t.Fatalf("runOnce returned nil, want ssh exit error (elapsed=%v)", elapsed)
		}
		if !strings.Contains(err.Error(), wantDiag) {
			t.Fatalf("runOnce err = %q, want diagnostic %q", err.Error(), wantDiag)
		}
		if elapsed < waitDelay*3/4 {
			t.Fatalf("elapsed = %v, expected WaitDelay (%v) to bound escaped grandchild", elapsed, waitDelay)
		}
	})
}
