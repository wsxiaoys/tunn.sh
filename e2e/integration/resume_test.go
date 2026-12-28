package integration

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/server"
)

// shQuote single-quotes s for POSIX sh.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// This file drives the resume (ET-style session-survival) path through real
// OpenSSH. The caller's ProxyCommand is the real `tunn dial` agent, which holds
// the SSH byte stream in a resume.Client; the node serves the resume engine. A
// transport is dropped mid-session and the session must survive it.
//
// The drop is made controllable by forcing the caller onto the relay leg: a
// shim `ssh` answers the dial agent's `punch` with an unreachable candidate (so
// no direct link wins) and records the pid of the `ssh -W` relay child, which
// the test then kills. Everything else (the relay, the node, the inner sshd,
// tunn dial itself) is real.

// waitPID waits until pidFile holds a pid and returns the first one.
func waitPID(t *testing.T, pidFile string, d time.Duration) int {
	t.Helper()
	var pid int
	waitCond(t, d, "relay child pid recorded in "+pidFile, func() bool {
		if b, err := os.ReadFile(pidFile); err == nil {
			for _, f := range strings.Fields(string(b)) {
				if p, err := strconv.Atoi(f); err == nil {
					pid = p
					return true
				}
			}
		}
		return false
	})
	return pid
}

// pidCount reports how many distinct `ssh -W` children the shim has recorded.
func pidCount(t *testing.T, pidFile string) int {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if err != nil {
		return 0
	}
	return len(strings.Fields(string(b)))
}

// resumeCallerHome provisions a caller HOME whose `ssh` is a shim that answers
// the dial agent's `punch` with fake (unreachable) candidates until switchFile
// exists (then it delegates to the real ssh, so the agent learns the node's
// real candidates), records every `ssh -W` child's pid in pidFile, and runs the
// real ssh for everything else. The fake response advertises resume support, so
// the agent holds the session in a resume.Client.
func (m *directMesh) resumeCallerHome(t *testing.T, switchFile, pidFile string) string {
	t.Helper()
	impostorPub, err := os.ReadFile(m.newKey("impostor") + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	resp := fmt.Sprintf(`{"ok":true,"host_key":%q,"candidates":[{"type":"host","host":"192.0.2.1","port":9}],"resume":true}`,
		strings.TrimSpace(string(impostorPub)))

	home := m.callerHome("")
	cfgPath := filepath.Join(home, ".ssh", "config")
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	b = append(b, []byte("Host *.tunn\n  ProxyCommand "+clientBin+" dial --relay tunn.sh %h %p\n")...)
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	writeSignalShimSSH(t, home, signalShimSpec{
		FakePunchResp:   resp,
		PunchSwitchFile: switchFile,
	}, pidFile)
	return home
}

// sshRun is a started `ssh` whose output the test can inspect once it ends.
type sshRun struct {
	cmd    *exec.Cmd
	stdin  *os.File
	out    *syncBuf
	errb   *syncBuf
	cancel func()
}

// startSSH starts `ssh <target> <cmd>` as the caller (wrapper ssh on PATH),
// without waiting for it, so the test can drop the transport mid-session.
func (m *directMesh) startSSH(home, target, cmd string) *sshRun {
	m.t.Helper()
	return m.startSSHEnv(home, target, cmd, nil, false)
}

// startInteractiveSSH is startSSH with extra per-child environment variables
// and an open stdin pipe so tests can drive stdin-controlled completion instead
// of wall-clock sleeps.
func (m *directMesh) startInteractiveSSH(home, target, cmd string, extraEnv []string) *sshRun {
	m.t.Helper()
	return m.startSSHEnv(home, target, cmd, extraEnv, true)
}

func (m *directMesh) startSSHEnv(home, target, cmd string, extraEnv []string, interactive bool) *sshRun {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	c := boundedCmd(ctx, filepath.Join(home, "bin", "ssh"), target, cmd)
	env := append(os.Environ(),
		"HOME="+home,
		"PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"),
		"TUNN_CACHE=",
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
		"XDG_RUNTIME_DIR="+m.runtimeDir(),
		"TUNN_SIGNAL_IDLE=60s",
		// Pin SSH-over-:443 off for the same reason sshEnv does: in auto mode
		// the signal proxy and `ssh -W` probe the *public* relay host at :22
		// (ignoring the config's HostName 127.0.0.1) and fall back to the real
		// wss://tunn.sh:443 whenever that probe loses its 250ms head start. On
		// a loaded CI runner the probe can lose at reattach time, sending the
		// resume reconnect at production instead of the edge under test and
		// failing every reattach with EOF until the 60s harness cap.
		"TUNN_SSH_443=off",
	)
	env = append(env, extraEnv...)
	c.Env = env
	var (
		pr, pw *os.File
		err    error
	)
	if interactive {
		pr, pw, err = os.Pipe()
		if err != nil {
			cancel()
			m.t.Fatal(err)
		}
		c.Stdin = pr
		m.t.Cleanup(func() { _ = pw.Close() })
	}
	var out, errb syncBuf
	c.Stdout, c.Stderr = &out, &errb
	if err := c.Start(); err != nil {
		if pr != nil {
			_ = pr.Close()
			_ = pw.Close()
		}
		cancel()
		m.t.Fatal(err)
	}
	if pr != nil {
		_ = pr.Close()
	}
	return &sshRun{cmd: c, stdin: pw, out: &out, errb: &errb, cancel: cancel}
}

// wait blocks until the ssh process ends and classifies the outcome.
func (r *sshRun) wait(t *testing.T) result {
	t.Helper()
	defer r.cancel()
	code := 0
	switch err := r.cmd.Wait(); {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
	default:
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else {
			t.Fatalf("ssh wait: %v", err)
		}
	}
	return result{r.out.String(), r.errb.String(), code}
}

// TestResumeRelayDropSurvives drops the live relay transport mid-session and
// proves the real OpenSSH session survives it: the command keeps running on the
// node, tunn dial reattaches the resumed stream, and the caller sees both
// markers with a clean exit. Without resume the session would have died with
// the transport and the second marker would be lost.
func TestResumeRelayDropSurvives(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	pidFile := filepath.Join(t.TempDir(), "relay-pids")
	home := m.resumeCallerHome(t, "", pidFile)

	run := m.startSSH(home, "gpu.tunn", "sh -c 'echo A; sleep 3; echo B'")
	pid := waitPID(t, pidFile, 15*time.Second)
	waitCond(t, 15*time.Second, "session open and marker A arrived", func() bool {
		return strings.Contains(run.out.String(), "A")
	})
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill relay child: %v", err)
	}

	res := run.wait(t)
	if res.code != 0 || !strings.Contains(res.stdout, "A") || !strings.Contains(res.stdout, "B") {
		t.Fatalf("session did not survive the relay drop: %+v", res)
	}
	// A reconnect means at least a second relay child was spawned.
	if n := pidCount(t, pidFile); n < 2 {
		t.Fatalf("the relay child was not respawned after the drop (pids recorded: %d)", n)
	}
}

// TestResumeCrossTransport starts the session on the relay leg, drops it, and
// then lets the dial agent learn the node's real candidates: the reconnect wins
// over the direct (LAN) leg and reattaches the SAME resumed session, so the
// session migrates relay → direct without OpenSSH noticing.
func TestResumeCrossTransport(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "relay-pids")
	switchFile := filepath.Join(dir, "use-real-punch")
	home := m.resumeCallerHome(t, switchFile, pidFile)

	run := m.startSSH(home, "gpu.tunn", "sh -c 'echo A; sleep 3; echo B'")
	pid := waitPID(t, pidFile, 15*time.Second)
	waitCond(t, 15*time.Second, "session open and marker A arrived", func() bool {
		return strings.Contains(run.out.String(), "A")
	})
	// From now on the agent's punch is real, so its reconnect sees the node's
	// host candidate and the direct leg wins.
	if err := os.WriteFile(switchFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatalf("kill relay child: %v", err)
	}

	res := run.wait(t)
	if res.code != 0 || !strings.Contains(res.stdout, "A") || !strings.Contains(res.stdout, "B") {
		t.Fatalf("session did not survive the relay → direct migration: %+v", res)
	}
	// The first leg was relayed, so the relay carried data; the reconnect over
	// the direct leg carried none.
	n, _ := m.node()
	if n.BytesIn == 0 && n.BytesOut == 0 {
		t.Fatalf("the relay carried no data; the first leg should have been relayed")
	}
}
