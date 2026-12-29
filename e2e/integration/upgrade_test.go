// Background path-upgrade end-to-end test. It drives real OpenSSH through the
// real `tunn dial` ProxyCommand against an in-process relay, a real target node
// and a real in-room relay node, so the whole flow runs with the real session:
// the session first lands on the central relay (the caller's punch answers with
// unreachable candidates, the symmetric-NAT case), then the dialer's background
// upgrade learns the node's real candidates and swaps the live session onto the
// direct (LAN) path via a tunnres! REATTACH — no disconnect, no dropped bytes.
//
// The switch from "unreachable" to "real" punch is controlled by a file the
// shim `ssh` watches (resumeCallerHome).
package integration

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/server"
)

// TestUpgradeRelayToDirect starts an OpenSSH session on the relay, lets the
// dialer learn the node's real candidates mid-session, and proves the background
// upgrade swaps the session to the direct path seamlessly: the dialer logs the
// upgrade, the session carries on over the direct leg, and the command runs to
// completion with intact output.
func TestUpgradeRelayToDirect(t *testing.T) {
	// Keep serial: this drives the real `tunn dial` binary against its fixed
	// production timers (DefaultUpgradeDelay=2s, DefaultUpgradeBackoff[0]=30s
	// ±25%) and pathscore.ShouldSwitch's 50ms direct-over-relay headroom.
	// Running in parallel with 20+ other -race OpenSSH/QUIC integration tests
	// on a loaded CI runner can starve the node/handshake past that headroom or
	// delay startup past the first probe, pushing the retry into the ~30s
	// backoff window.
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "relay-pids")
	switchFile := filepath.Join(dir, "use-real-punch")
	home := m.resumeCallerHome(t, switchFile, pidFile)

	run := m.startInteractiveSSH(home, "gpu.tunn", "sh -c 'echo A; cat'", []string{
		"TUNN_DEBUG=1",
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("ssh stdout:\n%s\nssh stderr:\n%s", run.out.String(), run.errb.String())
		}
	})

	// The session must open on the relay first: the punch answers with an
	// unreachable candidate, so a `ssh -W` relay child is spawned.
	waitPID(t, pidFile, 15*time.Second)

	// Once the `ssh -W` relay child exists, the initial fake punch has already
	// completed. Flip the shim before waiting for marker A so the first
	// background upgrade probe (at DefaultUpgradeDelay=2s) cannot race ahead of
	// switchFile under CI load and fall into DefaultUpgradeBackoff[0] (~30s).
	if err := os.WriteFile(switchFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Wait until the session is open (marker A arrived) and the background
	// upgrade swaps the live session onto the direct path. The 45s budget also
	// covers one DefaultUpgradeBackoff[0] retry (30s ± 25%) if a transient CI
	// scheduling pause ever causes the first probe to be rejected.
	waitCond(t, 15*time.Second, "session open on relay (marker A)", func() bool {
		return strings.Contains(run.out.String(), "A")
	})
	waitCond(t, 45*time.Second, "background upgrade relay → direct", func() bool {
		return strings.Contains(run.errb.String(), "upgraded relay → direct")
	})

	// Confirm the upgraded direct leg carries traffic cleanly, then close stdin.
	if _, err := run.stdin.WriteString("B\n"); err != nil {
		t.Fatalf("write marker B: %v", err)
	}
	waitCond(t, 15*time.Second, "marker B echoed over upgraded direct leg", func() bool {
		return strings.Contains(run.out.String(), "B\n")
	})
	_ = run.stdin.Close()

	res := run.wait(t)
	if res.code != 0 || !strings.Contains(res.stdout, "A") || !strings.Contains(res.stdout, "B") {
		t.Fatalf("session did not survive the background upgrade: %+v", res)
	}
}
