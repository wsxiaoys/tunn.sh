//go:build !windows

package integration

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/server"
)

type daemonProc struct {
	cmd     *exec.Cmd
	log     *syncBuf
	exited  chan struct{}
	waitErr error
}

// startDaemonSubprocess launches the real `tunn _daemon` binary as a child
// process authenticated as node "gpu" in m.holder's room, and waits until it
// reports online. Unlike directMesh.startNode (which runs node.Run in-process),
// this exercises cmd/tunn's OS signal registration (including SIGUSR1).
func (m *directMesh) startDaemonSubprocess(t *testing.T) *daemonProc {
	t.Helper()
	m.nodeCfg = filepath.Join(m.dir, "node-ssh-config")
	cfg := "Host *\n  IdentityFile " + m.nodeKey + "\n  IdentitiesOnly yes\n" +
		"  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n  LogLevel ERROR\n  BatchMode yes\n  ConnectTimeout 10\n"
	if err := os.WriteFile(m.nodeCfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(m.dir, "home-node")
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(m.dir, "data-node")
	np := prefs.Default()
	np.Relay = fmt.Sprintf("127.0.0.1:%d", m.holderPort)
	np.Node.Enabled = true
	if err := prefs.Save(dataDir, np); err != nil {
		t.Fatal(err)
	}
	log := &syncBuf{}
	stateDir := filepath.Join(m.dir, "state-node")
	stopTail := tailDaemonLog(t, stateDir, log)
	cmd := exec.Command(clientBin, "_daemon", "--no-panel")
	cmd.Env = append(os.Environ(),
		"TUNN_SSH=ssh -F "+m.nodeCfg,
		"TUNN_CACHE="+filepath.Join(m.dir, "cache-node"),
		"TUNN_STATE="+stateDir,
		"TUNN_DATA="+dataDir,
		"TUNN_CONFIG="+filepath.Join(homeDir, ".config", "tunn.sh"),
		"HOME="+homeDir,
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
		"TUNN_SSH_443=off",
	)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitGrace
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}

	p := &daemonProc{
		cmd:    cmd,
		log:    log,
		exited: make(chan struct{}),
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.exited)
	}()

	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-p.exited:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			<-p.exited
		}
		stopTail()
		if t.Failed() {
			t.Logf("daemon log:\n%s", log.String())
		}
	})

	m.waitOnline(true)
	return p
}

func (p *daemonProc) assertAlive(t *testing.T) {
	t.Helper()
	select {
	case <-p.exited:
		t.Fatalf("daemon exited unexpectedly (err=%v)\nlog:\n%s", p.waitErr, p.log.String())
	default:
	}
	if err := syscall.Kill(p.cmd.Process.Pid, 0); err != nil {
		t.Fatalf("daemon pid %d not alive: %v\nlog:\n%s", p.cmd.Process.Pid, err, p.log.String())
	}
}

// TestResumeSIGUSR1GracefulClose proves that sending SIGUSR1 to a live
// `tunn _daemon` subprocess gracefully closes its active resume session (the
// `tunn dial` client exits 0 with clean EOF and does NOT redial), while the
// daemon process and its relay tunnel stay alive and usable.
func TestResumeSIGUSR1GracefulClose(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	daemon := m.startDaemonSubprocess(t)

	pidFile := filepath.Join(t.TempDir(), "relay-pids")
	home := m.resumeCallerHome(t, "", pidFile)

	// Start the desktop `tunn dial` path with stdin held open.
	dialCmd := exec.Command(clientBin, "dial", "--relay", "tunn.sh", "gpu", "22")
	dialCmd.Env = append(os.Environ(),
		"HOME="+home,
		"PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"),
		"TUNN_CACHE=",
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
		"XDG_RUNTIME_DIR="+m.runtimeDir(),
		"TUNN_SIGNAL_IDLE=60s",
		"TUNN_SSH_443=off",
	)
	stdinPipe, err := dialCmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = stdinPipe.Close() })

	var dialOut, dialErr syncBuf
	dialCmd.Stdout = &dialOut
	dialCmd.Stderr = &dialErr
	dialCmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	dialCmd.WaitDelay = waitGrace
	if err := dialCmd.Start(); err != nil {
		t.Fatal(err)
	}
	dialDone := make(chan struct{})
	var dialWaitErr error
	go func() {
		dialWaitErr = dialCmd.Wait()
		close(dialDone)
	}()
	t.Cleanup(func() {
		select {
		case <-dialDone:
		default:
			_ = syscall.Kill(-dialCmd.Process.Pid, syscall.SIGKILL)
			<-dialDone
		}
		if t.Failed() {
			t.Logf("dial stdout:\n%s\ndial stderr:\n%s", dialOut.String(), dialErr.String())
		}
	})

	// Wait for the relay child to start and the node's inner sshd banner to
	// arrive over the resumed session (confirming the session is open and live).
	waitPID(t, pidFile, 15*time.Second)
	waitCond(t, 15*time.Second, "SSH banner received over resumed session", func() bool {
		return strings.Contains(dialOut.String(), "SSH-2.0-")
	})
	preCount := pidCount(t, pidFile)
	if preCount < 1 {
		t.Fatalf("expected at least 1 relay child pid before SIGUSR1, got %d", preCount)
	}

	// Send SIGUSR1 to the node daemon.
	if err := syscall.Kill(daemon.cmd.Process.Pid, syscall.SIGUSR1); err != nil {
		t.Fatalf("send SIGUSR1 to daemon: %v", err)
	}

	// `tunn dial` must exit 0 cleanly (EOF from frameClose, no redial).
	select {
	case <-dialDone:
		if dialWaitErr != nil {
			t.Fatalf("tunn dial exited with error after SIGUSR1: %v\nstdout: %s\nstderr: %s",
				dialWaitErr, dialOut.String(), dialErr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatalf("tunn dial did not exit within 10s after SIGUSR1 (pidCount=%d)\nstdout: %s\nstderr: %s",
			pidCount(t, pidFile), dialOut.String(), dialErr.String())
	}

	if got := pidCount(t, pidFile); got != preCount {
		t.Fatalf("tunn dial redialed after SIGUSR1: relay child count=%d, want %d", got, preCount)
	}

	// Daemon must have logged the graceful close, stayed alive, and kept its
	// relay connection up and usable.
	waitCond(t, 5*time.Second, "daemon logged SIGUSR1 close count", func() bool {
		return strings.Contains(daemon.log.String(), "SIGUSR1: closed 1 resume session(s)")
	})
	daemon.assertAlive(t)
	if _, ok := m.node(); !ok {
		t.Fatalf("node gpu went offline after SIGUSR1\nlog:\n%s", daemon.log.String())
	}

	// Prove the relay tunnel is still functional with a fresh SSH command.
	res := m.startSSH(home, "gpu.tunn", "echo still-alive").wait(t)
	if res.code != 0 || !strings.Contains(res.stdout, "still-alive") {
		t.Fatalf("fresh SSH after SIGUSR1 failed: %+v", res)
	}
}

// TestResumeSIGUSR1NoSessionsNoOp proves that SIGUSR1 on a live `tunn _daemon`
// with zero resume sessions is a harmless no-op: the daemon stays alive and
// remains online on its relay tunnel.
func TestResumeSIGUSR1NoSessionsNoOp(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	daemon := m.startDaemonSubprocess(t)

	if err := syscall.Kill(daemon.cmd.Process.Pid, syscall.SIGUSR1); err != nil {
		t.Fatalf("send SIGUSR1 to daemon: %v", err)
	}

	waitCond(t, 5*time.Second, "daemon logged SIGUSR1 zero-session no-op", func() bool {
		return strings.Contains(daemon.log.String(), "SIGUSR1: closed 0 resume session(s)")
	})
	daemon.assertAlive(t)
	if _, ok := m.node(); !ok {
		t.Fatalf("node gpu went offline after zero-session SIGUSR1\nlog:\n%s", daemon.log.String())
	}
}
