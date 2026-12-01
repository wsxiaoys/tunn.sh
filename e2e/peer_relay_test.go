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
package e2e

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/node"
	"tunn.sh/internal/server"
	"tunn.sh/internal/store"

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
	if _, err := m.holder.Mesh.AddMember(m.roomID, strings.TrimSpace(string(pub)), name, store.Access{Node: true}); err != nil {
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
	m.waitNode(t, rn.name, true)
	t.Cleanup(func() {
		if rn.cancel == nil {
			return
		}
		rn.cancel()
		select {
		case <-rn.done:
		case <-time.After(5 * time.Second):
		}
	})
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
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, ok := m.nodeNamed(name); ok == online {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("node %q online=%v not reached", name, online)
		}
		time.Sleep(50 * time.Millisecond)
	}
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
	deadline := time.Now().Add(d)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", msg)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// TestPeerRelaySymmetricNAT proves a caller that cannot reach the target
// directly (its punch answers with an unreachable candidate, the symmetric-NAT
// case) reaches it through an in-room peer relay: the session succeeds, the
// central relay's `ssh -W` leg is never opened, and the relay data plane carries
// no session bytes.
func TestPeerRelaySymmetricNAT(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	rn := m.addRoomNode(t, "relay1")
	m.startNode()          // the target B ("gpu")
	m.startRoomNode(t, rn) // the in-room relay R

	// The caller's ProxyCommand stderr (captured below) carries the dial agent's
	// TUNN_DEBUG diagnostics, so the test can prove the winning path.
	t.Setenv("TUNN_DEBUG", "1")
	pidFile := filepath.Join(t.TempDir(), "relay-pids")
	home := m.resumeCallerHome(t, "", pidFile)

	r := m.ssh(home, "tunn.sh+gpu", "echo peer-relay-ok")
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
	m := newDirectMesh(t, server.Config{})
	rn := m.addRoomNode(t, "relay1")
	m.startNode()
	m.startRoomNode(t, rn)

	t.Setenv("TUNN_DEBUG", "1")
	pidFile := filepath.Join(t.TempDir(), "relay-pids")
	home := m.resumeCallerHome(t, "", pidFile)

	run := m.startSSH(home, "tunn.sh+gpu", "sh -c 'echo A; sleep 30; echo B'")
	// Confirm the session opened over the in-room relay (no central relay leg)
	// and its first marker arrived before the relay is killed.
	waitCond(t, 15*time.Second, "session to open over the peer relay", func() bool {
		return strings.Contains(run.out.String(), "A") && strings.Contains(run.errb.String(), "peer-relay link")
	})
	waitCond(t, 15*time.Second, "no central relay leg before the kill", func() bool {
		return pidCount(t, pidFile) == 0
	})

	m.stopRoomNode(t, rn)

	res := run.wait(t)
	if res.code != 0 || !strings.Contains(res.stdout, "A") || !strings.Contains(res.stdout, "B") {
		t.Fatalf("session did not survive the relay kill: %+v", res)
	}
	if n := pidCount(t, pidFile); n < 1 {
		t.Fatalf("the session did not fail over to the central relay (no ssh -W child recorded)")
	}
	if !strings.Contains(res.stderr, "reattached over relay") {
		t.Fatalf("the session did not reattach over the central relay; dial stderr:\n%s", res.stderr)
	}
}

// TestPeerRelayNoRelayFallback proves a room with no eligible in-room relay
// still reaches the target: the peer-relay signaling answers with no relay and
// the caller falls back to the central relay.
func TestPeerRelayNoRelayFallback(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode() // only the target; no in-room relay exists

	pidFile := filepath.Join(t.TempDir(), "relay-pids")
	home := m.resumeCallerHome(t, "", pidFile)

	r := m.ssh(home, "tunn.sh+gpu", "echo fallback-ok")
	if r.code != 0 || !strings.Contains(r.stdout, "fallback-ok") {
		t.Fatalf("peer-relay=false fallback ssh: %+v", r)
	}
	if n := pidCount(t, pidFile); n < 1 {
		t.Fatalf("the central relay leg did not run in a room with no in-room relay")
	}
}
