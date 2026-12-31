// The persistent multiplexed signal stream end-to-end: the real `tunn` client
// spawns the detached `tunn _signal` proxy and consecutive `tunn ping` / `ssh`
// calls reuse the same warm s-<12hex> socket instead of forking a fresh ssh per
// resolve/punch/relay call.
package integration

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/server"
)

// signalRuntimeDir creates a short isolated XDG_RUNTIME_DIR for signal tests.
// On Unix it prefers /tmp (falling back to os.TempDir) so long $TMPDIR paths
// such as macOS's /var/folders/.../T cannot push <rt>/tunn.sh/%C (40-hex
// ControlMaster) or <rt>/tunn.sh/s-<12hex> sockets past macOS's 104-byte
// sockaddr_un.sun_path limit (matching directMesh.runtimeDir).
func signalRuntimeDir(t *testing.T) string {
	t.Helper()
	base := ""
	if runtime.GOOS != "windows" {
		base = "/tmp"
	}
	rt, err := os.MkdirTemp(base, "sigrt")
	if err != nil && base != "" {
		rt, err = os.MkdirTemp("", "sigrt")
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rt) })
	return rt
}

// signalSock finds the warm signal proxy's socket a client left in its runtime
// dir rt. The socket is named s-<12hex>, where the key is a 48-bit hash of the
// relay plus the caller's ssh identity ($HOME, ssh command prefix, agent). The
// harness must NOT re-derive that key — it locates the socket the client
// actually made, so it does not encode an assumption about the naming.
func signalSock(t *testing.T, rt, stderr string) string {
	t.Helper()
	sub := filepath.Join(rt, "tunn.sh")
	matches, err := filepath.Glob(filepath.Join(sub, "s-????????????"))
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 1 {
		entries, rerr := os.ReadDir(sub)
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("want exactly one warm signal socket under %s, found %v (dir entries=%v readErr=%v)\nstderr:\n%s",
			sub, matches, names, rerr, stderr)
	}
	return matches[0]
}

// runClientEnv runs the client binary (or ssh) with a caller HOME, an isolated
// XDG_RUNTIME_DIR and the direct-mesh test env.
func (m *directMesh) runClientEnv(ctx context.Context, rt, home, name string, args ...string) result {
	c := boundedCmd(ctx, name, args...)
	c.Env = append(os.Environ(),
		"HOME="+home,
		"PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"),
		"TUNN_CACHE=",
		"XDG_CACHE_HOME=",
		"TUNN_RUNTIME=",
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
		// Keep the loopback relay mapping isolated from public tunn.sh:22/:443
		// probing (matching direct_test.go's sshEnv) and disable local mDNS
		// and peer-cache warm starts so same-host discovery or a cached entry
		// from round 0 cannot pre-empt StartPunch and bypass the warm
		// `tunn _signal` proxy under test.
		"TUNN_SSH_443=off",
		"TUNN_MDNS=0",
		"TUNN_PEER_CACHE=0",
		"XDG_RUNTIME_DIR="+rt,
		"TUNN_SIGNAL_IDLE=60s",
	)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	return finish(m.t, c, name, args, &out, &errb)
}

// TestSignalStreamReuse proves the warm signal socket is created and reused:
// two consecutive `tunn ping` calls (relay addressed directly) and two
// consecutive `ssh gpu.tunn` calls (the dial ProxyCommand) each keep one
// proxy alive, identified by the socket file's identity (dev+inode) staying the
// same across the second call.
func TestSignalStreamReuse(t *testing.T) {
	t.Parallel()
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	rt := signalRuntimeDir(t)

	home := m.callerHome(dialProxy())

	// ── two consecutive `tunn ping` calls over the signal path ─────────────
	pingRelay := fmt.Sprintf("127.0.0.1:%d", m.callerPort)
	runPing := func() result {
		ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
		defer cancel()
		return m.runClientEnv(ctx, rt, home, clientBin, "ping", "--relay", pingRelay, "--json", "gpu")
	}
	first := runPing()
	if first.code != 0 || !strings.Contains(first.stdout, `"target"`) {
		t.Fatalf("first tunn ping: %+v", first)
	}
	pingSock := signalSock(t, rt, first.stderr)
	fi1, err := os.Stat(pingSock)
	if err != nil {
		t.Fatalf("warm signal socket %s missing after the first ping: %v", pingSock, err)
	}
	if second := runPing(); second.code != 0 {
		t.Fatalf("second tunn ping: %+v", second)
	}
	fi2, err := os.Stat(pingSock)
	if err != nil {
		t.Fatalf("signal socket gone after the second ping: %v", err)
	}
	if !os.SameFile(fi1, fi2) {
		t.Fatal("the signal socket was recreated between pings; the warm stream was not reused")
	}

	// ── two consecutive dial-ProxyCommand ssh calls ────────────────────────
	sshBin := filepath.Join(home, "bin", "ssh")
	// A separate runtime dir for the dial half, so it holds exactly one warm
	// socket (the ping half's proxy is still alive in rt).
	rtDial := signalRuntimeDir(t)
	var firstDial, fiDial os.FileInfo
	var dialSock string
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		res := m.runClientEnv(ctx, rtDial, home, sshBin, "gpu.tunn", "echo signal-dial-ok")
		cancel()
		if res.code != 0 || !strings.Contains(res.stdout, "signal-dial-ok") {
			t.Fatalf("dial ssh (round %d): %+v", i, res)
		}
		sock := signalSock(t, rtDial, res.stderr)
		if i == 0 {
			dialSock = sock
		} else if sock != dialSock {
			t.Fatalf("the dial signal socket changed between rounds: %s -> %s", dialSock, sock)
		}
		fiDial, err = os.Stat(sock)
		if err != nil {
			t.Fatalf("dial signal socket %s missing (round %d): %v", sock, i, err)
		}
		if i == 0 {
			firstDial = fiDial
		}
	}
	if !os.SameFile(firstDial, fiDial) {
		t.Fatalf("the dial signal socket %s was recreated; the warm stream was not reused", dialSock)
	}
}
