// SSH-over-:443 (M-ssh-443) client fallback end-to-end tests: they prove the
// real `tunn` client binary reaches the relay over HTTPS :443 when outbound
// TCP :22 is blocked, for both the node (`tunn _daemon`) and the caller
// (`tunn dial`), using the hidden `tunn _ssh443` ProxyCommand bridge.
package integration

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/prefs"
)

// startNodeOver443 starts the real client as `tunn _daemon`, pointed at a dead
// :22 and told to use the relay's :443 endpoint, and returns its log.
func startNodeOver443(t *testing.T, m *mesh, id string, mode, wsURL string) *syncBuf {
	t.Helper()
	dead := freePort(t)
	key := filepath.Join(m.dir, id)
	log := &syncBuf{}
	stateDir := filepath.Join(m.dir, "cache-"+id)
	dataDir := filepath.Join(m.dir, "data-"+id)
	p := prefs.Default()
	p.Relay = fmt.Sprintf("127.0.0.1:%d", dead)
	p.Node.Enabled = true
	if err := prefs.Save(dataDir, p); err != nil {
		t.Fatal(err)
	}
	stopTail := tailDaemonLog(t, stateDir, log)
	cmd := exec.Command(clientBin, "_daemon", "--no-panel")
	cmd.Env = append(os.Environ(),
		"TUNN_SSH=ssh -F "+m.cfg[id]+" -i "+key,
		"TUNN_CACHE="+stateDir,
		"TUNN_STATE="+stateDir,
		"TUNN_DATA="+dataDir,
		"HOME="+filepath.Join(m.dir, "home-"+id),
		"TUNN_SSH_443="+mode,
		"TUNN_SSH_443_URL="+wsURL,
	)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitGrace
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		_ = cmd.Wait()
		stopTail()
		if t.Failed() {
			t.Logf("%s log:\n%s", id, log.String())
		}
	})
	return log
}

// TestNodeFallsBackToSSH443: `tunn node` cannot reach the relay on :22 (a dead
// port) but comes online over :443, and is visible to a caller as online. Both
// the forced policy ("always") and the default ("auto", which tries :22 first)
// are covered.
func TestNodeFallsBackToSSH443(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"always", "auto"} {
		t.Run(mode, func(t *testing.T) {
			m := newMesh(t)
			wsURL := "ws://127.0.0.1:" + strconv.Itoa(m.web)
			log := startNodeOver443(t, m, "mac", mode, wsURL)

			waitLog(t, log, "✔", 20*time.Second)

			// The node is genuinely online in the room, not merely handshaken.
			r := m.run("admin", "ssh", "", host, "info", "--json")
			if r.code != 0 {
				t.Fatalf("info --json: %+v", r)
			}
			var info infoJSON
			if err := json.Unmarshal([]byte(r.stdout), &info); err != nil {
				t.Fatalf("decode info: %v\n%s", err, r.stdout)
			}
			found := false
			for _, n := range info.Nodes {
				if n.Name == "mac" {
					found = n.Status == "online"
				}
			}
			if !found {
				t.Fatalf("node mac is not online in the room: %s", r.stdout)
			}
		})
	}
}

// TestNodeNoFallbackWhenOff is the mutation guard for the test above: the
// success is the :443 fallback, not the harness. With the fallback disabled the
// same node cannot reach the dead :22. It must NOT come online — and, because a
// transient failure before the first handshake is now retried (in detached
// mode there is no supervisor to restart the node), it must also NOT exit: it
// stays up logging its retry line. A node that came online here would mean the
// fallback test above passed for the wrong reason.
func TestNodeNoFallbackWhenOff(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	dead := freePort(t)
	key := filepath.Join(m.dir, "mac")
	log := &syncBuf{}
	stateDir := filepath.Join(m.dir, "cache-mac")
	dataDir := filepath.Join(m.dir, "data-mac")
	p := prefs.Default()
	p.Relay = fmt.Sprintf("127.0.0.1:%d", dead)
	p.Node.Enabled = true
	if err := prefs.Save(dataDir, p); err != nil {
		t.Fatal(err)
	}
	stopTail := tailDaemonLog(t, stateDir, log)
	cmd := exec.Command(clientBin, "_daemon", "--no-panel")
	cmd.Env = append(os.Environ(),
		"TUNN_SSH=ssh -F "+m.cfg["mac"]+" -i "+key,
		"TUNN_CACHE="+stateDir,
		"TUNN_STATE="+stateDir,
		"TUNN_DATA="+dataDir,
		"HOME="+filepath.Join(m.dir, "home-mac"),
		"TUNN_SSH_443=off",
	)
	cmd.Stdout, cmd.Stderr = log, log
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.WaitDelay = waitGrace
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	var waitErr error
	go func() { waitErr = cmd.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
		}
		stopTail()
		if t.Failed() {
			t.Logf("mac log:\n%s", log.String())
		}
	})

	// It must reach the retry path (the dead :22 attempt failed and the node
	// kept going rather than exiting) and stay alive there.
	if !strings.Contains(log.String(), "retrying in") {
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		timer := time.NewTimer(20 * time.Second)
		defer timer.Stop()
	waitRetry:
		for {
			select {
			case <-exited:
				t.Fatalf("node exited instead of retrying the transient initial failure (err %v):\n%s", waitErr, log.String())
			case <-ticker.C:
				if strings.Contains(log.String(), "retrying in") {
					break waitRetry
				}
			case <-timer.C:
				if !strings.Contains(log.String(), "retrying in") {
					t.Fatalf("node never logged its initial-retry line:\n%s", log.String())
				}
				break waitRetry
			}
		}
	}
	if strings.Contains(log.String(), "✔") {
		t.Fatalf("node came online with the fallback off (dead :22):\n%s", log.String())
	}
}

// TestDialFallsBackToSSH443: the caller's `tunn dial` reaches a node through
// the relay's :443 endpoint when :22 is dead, driven end to end by stock ssh
// with `tunn dial` as its ProxyCommand.
func TestDialFallsBackToSSH443(t *testing.T) {
	t.Parallel()
	m := newMesh(t)
	m.connect("gpu")

	dead := freePort(t)
	wsURL := "ws://127.0.0.1:" + strconv.Itoa(m.web)
	proxy := clientBin + " dial --relay 127.0.0.1:" + strconv.Itoa(dead) + " %h %p"

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	target := "gpu.tunn"
	cmd := boundedCmd(ctx, "ssh", "-F", m.cfg["admin"],
		"-o", "ProxyCommand="+proxy,
		"-o", "StrictHostKeyChecking no",
		"-o", "UserKnownHostsFile /dev/null",
		"-o", "LogLevel ERROR",
		target, "echo", "via-443")
	cmd.Env = append(os.Environ(),
		"TUNN_SSH=ssh -F "+m.cfg["admin"]+" -i "+filepath.Join(m.dir, "admin"),
		"TUNN_CACHE="+filepath.Join(m.dir, "cache-admin"),
		"TUNN_STATE="+filepath.Join(m.dir, "cache-admin"),
		"HOME="+filepath.Join(m.dir, "home-admin"),
		"TUNN_SSH_443=always",
		"TUNN_SSH_443_URL="+wsURL,
	)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "via-443") {
		t.Fatalf("dial over :443: %v\n%s", err, out)
	}
}
