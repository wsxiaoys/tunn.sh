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
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "relay-pids")
	switchFile := filepath.Join(dir, "use-real-punch")
	home := m.resumeCallerHome(t, switchFile, pidFile)

	run := m.startInteractiveSSH(home, "gpu.tunn", "sh -c 'echo A; cat'", []string{
		"TUNN_DEBUG=1",
	})

	// The session must open on the relay first: the punch answers with an
	// unreachable candidate, so a `ssh -W` relay child is spawned.
	waitPID(t, pidFile, 15*time.Second)

	// Wait until the session is open on the relay (marker A arrived), then let
	// the dialer's punch become real so the background upgrade can find the
	// direct path.
	waitCond(t, 15*time.Second, "session open on relay (marker A)", func() bool {
		return strings.Contains(run.out.String(), "A")
	})
	if err := os.WriteFile(switchFile, []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}

	waitCond(t, 25*time.Second, "background upgrade relay → direct", func() bool {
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
