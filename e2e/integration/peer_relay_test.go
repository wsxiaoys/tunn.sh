// Peer-relay (rung 3) caller end-to-end tests. These drive the real `tunn`
// client binary as OpenSSH's ProxyCommand against an in-process server, a real
// target node subprocess and a real in-room relay node subprocess, so the whole
// race — LAN → WAN → in-room peer relay → central relay — runs with the real
// OpenSSH session.
//
// The caller's `punch` is shimmed to answer with an unreachable candidate (so
// the LAN/WAN stages cannot reach the target directly, the symmetric-NAT case)
// while `relay` and `ssh -W` delegate to the real ssh. That forces the
// peer-relay stage to be the only direct path; killing the relay node mid-session
// then proves the ET resume engine fails the live session over to the central
// relay with no dropped bytes and no SSH disconnect.
package integration

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/server"

	tunnmesh "tunn.sh/internal/mesh"
)

// roomNode is one extra node in the harness room, so the peer-relay tests can
// start and kill the in-room relay R independently of the target.
type roomNode struct {
	name   string
	key    string
	cache  string
	cfg    string
	cancel context.CancelFunc
	done   chan struct{}
}

// addRoomNode provisions an extra room member (its own SSH key) without
// starting a node for it yet.
func (m *directMesh) addRoomNode(t *testing.T, name string) *roomNode {
	t.Helper()
	key := m.newKey(name)
	pub, _ := os.ReadFile(key + ".pub")
	if _, err := m.holder.Mesh.AddNode(m.roomID, strings.TrimSpace(string(pub)), name); err != nil {
		t.Fatal(err)
	}
	return &roomNode{name: name, key: key}
}

// startRoomNode runs the real node client for rn against the holder edge and
// waits until it is online.
func (m *directMesh) startRoomNode(t *testing.T, rn *roomNode) {
	t.Helper()
	rn.cfg = filepath.Join(m.dir, rn.name+"-ssh-config")
	cfg := "Host *\n  IdentityFile " + rn.key + "\n  IdentitiesOnly yes\n" +
		"  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n  LogLevel ERROR\n  BatchMode yes\n  ConnectTimeout 10\n"
	if err := os.WriteFile(rn.cfg, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	rn.cache = filepath.Join(m.dir, "cache-"+rn.name)
	ctx, cancel := context.WithCancel(context.Background())
	rn.cancel = cancel
	rn.done = make(chan struct{})
	go func() {
		_ = node.Run(ctx, node.Config{
			Server:   fmt.Sprintf("127.0.0.1:%d", m.holderPort),
			SSH:      []string{"ssh", "-F", rn.cfg},
			CacheDir: rn.cache,
			StateDir: filepath.Join(m.dir, "state-"+rn.name),
			DataDir:  filepath.Join(m.dir, "data-"+rn.name),
			Log:      os.Stderr,
		})
		close(rn.done)
	}()
	done := rn.done
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
		}
	})
	m.waitNode(t, rn.name, true)
}

// stopRoomNode stops the node and waits until the edge sees it offline.
func (m *directMesh) stopRoomNode(t *testing.T, rn *roomNode) {
	t.Helper()
	if rn.cancel == nil {
		return
	}
	rn.cancel()
	select {
	case <-rn.done:
	case <-time.After(10 * time.Second):
		t.Fatal("in-room relay node did not stop")
	}
	rn.cancel = nil
	m.waitNode(t, rn.name, false)
}

// waitNode polls until the named room node is (online==true) or gone.
func (m *directMesh) waitNode(t *testing.T, name string, online bool) {
	t.Helper()
	waitCond(t, 20*time.Second, fmt.Sprintf("node %q online=%v", name, online), func() bool {
		_, ok := m.nodeNamed(name)
		return ok == online
	})
}

func (m *directMesh) nodeNamed(name string) (tunnmesh.NodeInfo, bool) {
	for _, n := range m.holder.Mesh.Online(m.roomID) {
		if n.Name == name {
			return n, true
		}
	}
	return tunnmesh.NodeInfo{}, false
}

// waitCond polls until cond holds or the deadline fires.
func waitCond(t *testing.T, d time.Duration, msg string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out waiting for %s", msg)
		}
	}
}

// TestPeerRelaySymmetricNAT proves a caller that cannot reach the target
// directly (its punch answers with an unreachable candidate, the symmetric-NAT
// case) reaches it through an in-room peer relay: the session succeeds, the
// central relay's `ssh -W` leg is never opened, and the relay data plane carries
// no session bytes.
// startSubprocNode launches the real `tunn _daemon` binary (built without
// -race in TestMain) as a subprocess authenticated as name using keyPath, and
// waits until the edge sees it online. Running the target and relay nodes at
// the same native speed as the `tunn dial` caller eliminates the 5-10x -race
// slowdown asymmetry that otherwise starved target B's Geneve bind + QUIC
// 1-RTT handshake past `tunn dial`'s fixed 600ms DefaultPeerRelayWindow when
// `go test -race ./...` saturates a 4-vCPU CI runner across packages.
func (m *directMesh) startSubprocNode(t *testing.T, name, keyPath string) (stop func()) {
	t.Helper()
	cfgPath := filepath.Join(m.dir, name+"-ssh-config")
	cfg := "Host *\n  IdentityFile " + keyPath + "\n  IdentitiesOnly yes\n" +
		"  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n  LogLevel ERROR\n  BatchMode yes\n  ConnectTimeout 10\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	homeDir := filepath.Join(m.dir, "home-"+name)
	if err := os.MkdirAll(homeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(m.dir, "data-"+name)
	relayAddr := fmt.Sprintf("127.0.0.1:%d", m.holderPort)
	p := prefs.Default()
	p.Relay = relayAddr
	p.Node.Enabled = true
	p.Node.MDNS = false
	if err := prefs.Save(dataDir, p); err != nil {
		t.Fatal(err)
	}
	log := &syncBuf{}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := boundedCmd(ctx, clientBin, "_daemon", "--no-panel")
	cmd.Env = append(os.Environ(),
		"HOME="+homeDir,
		"TUNN_SSH=ssh -F "+cfgPath,
		"TUNN_CACHE="+filepath.Join(m.dir, "cache-"+name),
		"TUNN_STATE="+filepath.Join(m.dir, "state-"+name),
		"TUNN_DATA="+dataDir,
		"TUNN_CONFIG="+filepath.Join(homeDir, ".config", "tunn.sh"),
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
		"TUNN_SSH_443=off",
	)
	cmd.Stdout, cmd.Stderr = log, log
	if err := cmd.Start(); err != nil {
		cancel()
		t.Fatalf("start %s subprocess: %v", name, err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	var stopOnce sync.Once
	stopProc := func() {
		stopOnce.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
			}
		})
	}
	t.Cleanup(func() {
		stopProc()
		if t.Failed() {
			t.Logf("%s subprocess log:\n%s", name, log.String())
		}
	})
	m.waitNode(t, name, true)
	return func() {
		stopProc()
		m.waitNode(t, name, false)
	}
}

func TestPeerRelaySymmetricNAT(t *testing.T) {
	// Keep serial: this drives the real `tunn dial` binary in sequential
	// TUNN_RELAY_FIRST=0 mode against its fixed 600ms DefaultPeerRelayWindow.
	// Both the target ("gpu") and in-room relay ("relay1") run as real
	// `tunn _daemon` subprocesses (same non-race binary as the caller) so
	// -race instrumentation in the test process cannot starve their Geneve
	// bind / QUIC handshake past the 600ms window under multi-package CI load.
	m := newDirectMesh(t, server.Config{})
	rn := m.addRoomNode(t, "relay1")
	m.startSubprocNode(t, "gpu", m.nodeKey) // the target B ("gpu")
	m.startSubprocNode(t, rn.name, rn.key)  // the in-room relay R

	// The caller's ProxyCommand stderr (captured below) carries the dial agent's
	// TUNN_DEBUG diagnostics, so the test can prove the winning path.
	// Disable relay-first so the sequential LAN -> WAN -> peer-relay -> relay
	// escalation runs deterministically on localhost (where 0ms edge-first
	// relayFirstRace starts central TCP relay concurrently at t=0).
	pidFile := filepath.Join(t.TempDir(), "relay-pids")
	home := m.resumeCallerHome(t, "", pidFile)

	r := m.sshEnv(home, "gpu.tunn", "echo peer-relay-ok", []string{
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
		"TUNN_DEBUG=1",
		"TUNN_RELAY_FIRST=0",
	})
	if r.code != 0 || !strings.Contains(r.stdout, "peer-relay-ok") {
		t.Fatalf("peer-relay ssh: %+v", r)
	}
	if !strings.Contains(r.stderr, "peer-relay link") {
		t.Fatalf("the session did not win over the in-room relay; dial stderr:\n%s", r.stderr)
	}
	if n := pidCount(t, pidFile); n != 0 {
		t.Fatalf("the central relay fallback ran (%d ssh -W child(ren)); the session should have gone over the in-room relay", n)
	}
	n, _ := m.node()
	if n.BytesIn != 0 || n.BytesOut != 0 {
		t.Fatalf("the central relay carried session data on a peer-relay link: in=%d out=%d", n.BytesIn, n.BytesOut)
	}
}

// TestPeerRelayFailoverToRelay starts a live OpenSSH session over the in-room
// relay, kills that relay mid-session, and proves the resume engine reattaches
// the SAME session over the central relay: the command runs to completion with
// both markers and a clean exit, and a relay `ssh -W` leg was opened.
func TestPeerRelayFailoverToRelay(t *testing.T) {
	// Keep serial and use real `tunn _daemon` subprocesses for the same reason
	// as TestPeerRelaySymmetricNAT: initial session establishment relies on
	// winning within the real binary's fixed 600ms DefaultPeerRelayWindow under
	// TUNN_RELAY_FIRST=0.
	m := newDirectMesh(t, server.Config{})
	rn := m.addRoomNode(t, "relay1")
	m.startSubprocNode(t, "gpu", m.nodeKey)
	stopRelay := m.startSubprocNode(t, rn.name, rn.key)

	pidFile := filepath.Join(t.TempDir(), "relay-pids")
	home := m.resumeCallerHome(t, "", pidFile)

	run := m.startInteractiveSSH(home, "gpu.tunn", "sh -c 'echo A; cat'", []string{
		"TUNN_DEBUG=1",
		"TUNN_RELAY_FIRST=0",
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("ssh stdout:\n%s\nssh stderr:\n%s", run.out.String(), run.errb.String())
		}
	})
	// Confirm the session opened over the in-room relay (no central relay leg)
	// and its first marker arrived before the relay is killed.
	waitCond(t, 15*time.Second, "session to open over the peer relay", func() bool {
		return strings.Contains(run.out.String(), "A") && strings.Contains(run.errb.String(), "peer-relay link")
	})
	if n := pidCount(t, pidFile); n != 0 {
		t.Fatalf("expected no central relay leg before the kill, got %d ssh -W child(ren); dial stderr:\n%s", n, run.errb.String())
	}

	stopRelay()

	// Send marker B over stdin now that the peer relay is stopped; writing
	// triggers failover to the central relay and echoes B back once reattached.
	if _, err := run.stdin.WriteString("B\n"); err != nil {
		t.Fatalf("write marker B: %v", err)
	}
	waitCond(t, 25*time.Second, "marker B echoed after central relay failover", func() bool {
		return strings.Contains(run.out.String(), "B\n")
	})
	_ = run.stdin.Close()

	res := run.wait(t)
	if res.code != 0 || !strings.Contains(res.stdout, "A") || !strings.Contains(res.stdout, "B") {
		t.Fatalf("session did not survive the relay kill: %+v", res)
	}
	if n := pidCount(t, pidFile); n < 1 {
		t.Fatalf("the session did not fail over to the central relay (no ssh -W child recorded)")
	}
	// Killing the peer relay can trigger a proactive live degrade swap
	// ("degraded peer-relay (...) → relay"), a write-triggered hedged reattach
	// ("hedged reattach over relay"), or a post-drop reconnect
	// ("reattached over relay"); all three preserve the same resume session
	// over the central relay.
	reattached := strings.Contains(res.stderr, "reattached over relay")
	hedgedReattach := strings.Contains(res.stderr, "hedged reattach over relay")
	degradedToRelay := strings.Contains(res.stderr, "degraded peer-relay") && strings.Contains(res.stderr, "→ relay")
	if !reattached && !hedgedReattach && !degradedToRelay {
		t.Fatalf("the session did not fail over to the central relay; dial stderr:\n%s", res.stderr)
	}
}
