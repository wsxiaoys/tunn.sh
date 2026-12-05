// Direct (rung 1, LAN) caller end-to-end tests. These drive the real `tunn`
// client binary as OpenSSH's ProxyCommand against an in-process server, so the
// relay's byte counters are readable directly (the out-of-process harness in
// e2e_test.go cannot see tunnmesh.NodeInfo). They prove the caller's `ssh` reaches
// the node over the direct leg with zero relay bytes, and that it falls back to
// the relay when the direct leg cannot be used.
package e2e

import (
	"bytes"
	"context"
	"crypto/rand"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	tunnmesh "tunn.sh/internal/mesh"
	"tunn.sh/internal/netiface"
	"tunn.sh/internal/node"
	"tunn.sh/internal/server"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"

	"github.com/alicebob/miniredis/v2"
)

// directMesh is an in-process relay (so tunnmesh.NodeInfo is readable) plus a real
// node subprocess and a caller whose ssh config uses the `tunn dial`
// ProxyCommand. On the multi-edge variant the node dials into holder and the
// caller talks to caller.
type directMesh struct {
	t        *testing.T
	dir      string
	clients  string
	roomID   string
	adminKey string
	nodeKey  string
	nodeCfg  string

	holder     *server.Server // the edge the node dials into
	holderPort int
	caller     *server.Server // the edge the caller talks to (== holder on one edge)
	callerPort int

	nodeCancel context.CancelFunc
	nodeDone   chan struct{}
	nodeCache  string
	// nodeShell is the node's --shell command ("" = login shell). A herdr
	// test sets it to a stand-in herdr so the node runs that as the shell.
	nodeShell string

	// rt is the caller's isolated XDG_RUNTIME_DIR (see runtimeDir).
	rt string
}

// requireDirect skips when the host has no usable non-loopback address, since
// the node would then advertise no direct candidates.
func requireDirect(t *testing.T) {
	t.Helper()
	if len(netiface.List()) == 0 {
		t.Skip("no usable non-loopback interface: a node would advertise no direct candidates")
	}
}

func newDirectMesh(t *testing.T, cfg server.Config) *directMesh {
	t.Helper()
	requireDirect(t)
	m := &directMesh{t: t, dir: meshTempDir(t)}
	m.nodeDone = make(chan struct{})
	m.clients = m.writeClients(t)
	m.holder, m.holderPort = m.startEdge(t, cfg)
	m.caller, m.callerPort = m.holder, m.holderPort
	m.setupRoom(t)
	return m
}

// meshSweep* bound the teardown sweep (see sweepMeshDir): how long the tree must
// stay gone to count as quiescent, how often that is polled, and the total
// budget for a writer that is still running when the test body returns.
const (
	meshSweepSettle = 150 * time.Millisecond
	meshSweepPoll   = 10 * time.Millisecond
	meshSweepBudget = 10 * time.Second
)

// meshTempDir is the direct-mesh tests' temp tree. It is t.TempDir() plus a
// teardown guard: the cleanup below is registered AFTER t.TempDir()'s own, so
// by LIFO it runs immediately BEFORE testing's TempDir cleanup.
//
// testing's cleanup calls os.RemoveAll and reports an error if the tree is
// still non-empty when it walks it. The mesh's tree is written not only by the
// test body but by work that outlives it: `tunn dial` spawns a detached `tunn
// _sync` whose HOME is the caller HOME (it writes $HOME/.local/state/tunn.sh/
// sync.lock + sync.stamp and $HOME/.cache/tunn.sh), and the in-process node's
// status writer rewrites $state/daemon.json (temp file + rename) from its
// direct-link refresh goroutine. An entry that appears between RemoveAll's walk
// of a directory and its final rmdir reds the whole run with
// "TempDir RemoveAll cleanup: unlinkat …: directory not empty" — a failure no
// assertion caused. So remove the tree first and wait (bounded) for it to stay
// gone, instead of racing testing's cleanup with those writers.
func meshTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Cleanup(func() { sweepMeshDir(dir) })
	return dir
}

// sweepMeshDir removes dir and everything under it, retrying until the tree has
// stayed gone for meshSweepSettle, or meshSweepBudget elapses (a writer that is
// still running: give up rather than hang the suite — testing's cleanup then
// takes its chances, exactly as before). Errors are ignored: the tree is
// scratch, and the only thing that matters is that testing's RemoveAll finds
// nothing left to race.
func sweepMeshDir(dir string) {
	deadline := time.Now().Add(meshSweepBudget)
	for {
		_ = os.RemoveAll(dir)
		if absentFor(dir, meshSweepSettle) {
			return
		}
		if time.Now().After(deadline) {
			return
		}
	}
}

// absentFor reports whether path stayed absent for the whole window.
func absentFor(path string, window time.Duration) bool {
	deadline := time.Now().Add(window)
	for time.Now().Before(deadline) {
		if _, err := os.Lstat(path); err == nil {
			return false
		}
		time.Sleep(meshSweepPoll)
	}
	return true
}

// newDirectMeshTwoEdge is newDirectMesh with two edges on one Redis: the node
// dials into holder and the caller talks to caller, so a `resolve` on the
// caller's edge must read the node's candidates from the shared lease.
func newDirectMeshTwoEdge(t *testing.T, redisURL string) *directMesh {
	t.Helper()
	requireDirect(t)
	m := &directMesh{t: t, dir: meshTempDir(t)}
	m.nodeDone = make(chan struct{})
	m.clients = m.writeClients(t)
	edge := func() server.Config {
		return server.Config{RedisURL: redisURL, EdgeAddr: fmt.Sprintf("127.0.0.1:%d", freePort(t))}
	}
	m.holder, m.holderPort = m.startEdge(t, edge())
	m.caller, m.callerPort = m.startEdge(t, edge())
	m.setupRoom(t)
	return m
}

// writeClients lays down the --clients directory the server hands out.
func (m *directMesh) writeClients(t *testing.T) string {
	t.Helper()
	clients := filepath.Join(m.dir, "clients")
	if err := os.MkdirAll(clients, 0o700); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(clientBin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(clients, fmt.Sprintf("tunn-%s-%s", runtime.GOOS, runtime.GOARCH)), data, 0o755); err != nil {
		t.Fatal(err)
	}
	return clients
}

// startEdge starts one in-process edge and returns it with its SSH port.
func (m *directMesh) startEdge(t *testing.T, cfg server.Config) (*server.Server, int) {
	t.Helper()
	port := freePort(t)
	cfg.Addr = fmt.Sprintf("127.0.0.1:%d", port)
	cfg.HostKeyPath = filepath.Join(m.dir, fmt.Sprintf("host_%d", port))
	cfg.ClientsDir = m.clients
	if cfg.Public == "" {
		cfg.Public = "tunn.sh"
	}
	srv, err := server.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.SSH.ListenAndServe() }()
	t.Cleanup(func() { _ = srv.SSH.Close() })
	waitDial(t, "127.0.0.1", port)
	return srv, port
}

// setupRoom makes the admin (the caller) and a node "gpu" in one room on the
// holder edge (shared via Redis on the multi-edge variant).
func (m *directMesh) setupRoom(t *testing.T) {
	t.Helper()
	m.adminKey = m.newKey("admin")
	m.nodeKey = m.newKey("gpu")
	adminPub, _ := os.ReadFile(m.adminKey + ".pub")
	nodePub, _ := os.ReadFile(m.nodeKey + ".pub")
	room, err := m.holder.Mesh.Store.CreateRoom(strings.TrimSpace(string(adminPub)))
	if err != nil {
		t.Fatal(err)
	}
	m.roomID = room.ID
	if _, err := m.holder.Mesh.AddMember(room.ID, strings.TrimSpace(string(nodePub)), "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
}

func (m *directMesh) newKey(name string) string {
	m.t.Helper()
	key := filepath.Join(m.dir, name)
	run(m.t, "ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", name+"@e2e", "-f", key)
	return key
}

// startNode runs the real node client against the in-process relay and waits
// until it is online.
func (m *directMesh) startNode() {
	m.t.Helper()
	m.nodeCfg = filepath.Join(m.dir, "node-ssh-config")
	cfg := "Host *\n  IdentityFile " + m.nodeKey + "\n  IdentitiesOnly yes\n" +
		"  StrictHostKeyChecking no\n  UserKnownHostsFile /dev/null\n  LogLevel ERROR\n  BatchMode yes\n  ConnectTimeout 10\n"
	if err := os.WriteFile(m.nodeCfg, []byte(cfg), 0o600); err != nil {
		m.t.Fatal(err)
	}
	m.nodeCache = filepath.Join(m.dir, "cache-node")
	ctx, cancel := context.WithCancel(context.Background())
	m.nodeCancel = cancel
	go func() {
		_ = node.Run(ctx, node.Config{
			Server:   fmt.Sprintf("127.0.0.1:%d", m.holderPort),
			SSH:      []string{"ssh", "-F", m.nodeCfg},
			CacheDir: m.nodeCache,
			StateDir: filepath.Join(m.dir, "state-node"),
			DataDir:  filepath.Join(m.dir, "data-node"),
			Shell:    m.nodeShell,
			Log:      os.Stderr,
		})
		close(m.nodeDone)
	}()
	m.waitOnline(true)
}

func (m *directMesh) stopNode() {
	m.t.Helper()
	if m.nodeCancel == nil {
		return
	}
	m.nodeCancel()
	select {
	case <-m.nodeDone:
	case <-time.After(10 * time.Second):
		m.t.Fatal("node did not stop")
	}
	m.nodeCancel = nil
	m.nodeDone = make(chan struct{})
	m.waitOnline(false)
}

// waitOnline polls until the node is (online==true) or gone.
func (m *directMesh) waitOnline(online bool) {
	m.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		if _, ok := m.node(); ok == online {
			return
		}
		if time.Now().After(deadline) {
			m.t.Fatalf("node online=%v not reached", online)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func (m *directMesh) node() (tunnmesh.NodeInfo, bool) {
	for _, n := range m.holder.Mesh.Online(m.roomID) {
		if n.Name == "gpu" {
			return n, true
		}
	}
	return tunnmesh.NodeInfo{}, false
}

// waitRelaySession polls the node's relay byte counters until the relay has
// carried the session, and fails if it never does before the deadline.
//
// It polls rather than reading once because the edge accrues a session's bytes
// only when its copy goroutine finishes (add() after io.Copy returns, in
// internal/mesh), while the caller's ssh exits as soon as it has the remote
// output and the channel closes — which can precede the edge finishing its
// copy. So a single immediate read races the accounting and sees zero even
// though the session really was relayed; that is a test synchronization gap,
// not a routing bug.
//
// The bar is directPunchBudget, not merely non-zero: a *direct* link carries
// only the small punch exchange through the relay (under the budget), whereas
// a relayed SSH session is multiple kilobytes — so crossing the budget is what
// proves the relay, not the punch, carried the session.
func (m *directMesh) waitRelaySession() {
	m.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		n, _ := m.node()
		if n.BytesIn > directPunchBudget || n.BytesOut > directPunchBudget {
			return
		}
		if time.Now().After(deadline) {
			m.t.Fatalf("the relay never carried the session (>%d bytes) before the deadline: in=%d out=%d",
				directPunchBudget, n.BytesIn, n.BytesOut)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// callerHome provisions a caller HOME: an ssh config whose `Host tunn.sh`
// reaches the relay and whose `Host tunn.sh+*` carries proxy (a ProxyCommand
// line, or "" for none), plus an ssh PATH wrapper so nested `ssh` calls (the
// dial agent's resolve / fallback) read the same config.
func (m *directMesh) callerHome(proxy string) (home string) {
	m.t.Helper()
	home = filepath.Join(m.dir, "caller-"+randSuffix())
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		m.t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, "bin"), 0o700); err != nil {
		m.t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ".ssh", "config")
	base := fmt.Sprintf(`Host tunn.sh
  HostName 127.0.0.1
  Port %d
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
Host tunn.sh+*
`, m.callerPort, m.adminKey)
	if proxy != "" {
		base += "  " + proxy + "\n"
	}
	base += fmt.Sprintf(`Host *
  IdentityFile %s
  IdentitiesOnly yes
  StrictHostKeyChecking no
  UserKnownHostsFile /dev/null
  LogLevel ERROR
  BatchMode yes
`, m.adminKey)
	if err := os.WriteFile(cfgPath, []byte(base), 0o600); err != nil {
		m.t.Fatal(err)
	}
	real, err := exec.LookPath("ssh")
	if err != nil {
		m.t.Fatal(err)
	}
	wrapper := "#!/bin/sh\nexec " + real + " -F '" + cfgPath + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "ssh"), []byte(wrapper), 0o755); err != nil {
		m.t.Fatal(err)
	}
	return home
}

// runtimeDir returns the caller's isolated XDG_RUNTIME_DIR, created once per
// mesh, and is the reason these tests are not at the mercy of the host's own
// tunn state.
//
// The real client names its warm signal socket by the relay *and* the caller's
// ssh identity ($XDG_RUNTIME_DIR/tunn.sh/signal-<identity-key>.sock), but that
// was not always so: it used to be the relay string alone, so a caller that
// inherited the host's runtime dir borrowed whatever warm `tunn _signal` proxy
// the host user already had — one connected to the host's own relay and
// authenticated with the host's own ssh key. The dial's punch signaling then
// went to that relay, was denied there, and the dial fell back to the relay: the
// in-process edge under test never saw the punch, and this suite read the silent
// fallback as "relay carried data on a direct link". An isolated runtime dir per
// mesh keeps every dial op on the edge the harness just started (signal_test.go's
// runClientEnv isolates for the same reason).
func (m *directMesh) runtimeDir() string {
	if m.rt == "" {
		// A fresh dir, minted SHORT on purpose: the client puts its ssh
		// ControlMaster socket at <rt>/tunn.sh/<40-hex>, and OpenSSH refuses a
		// ControlPath over 108 bytes — so it cannot live under t.TempDir(),
		// whose path is already deep. Removed when the test ends; the detached
		// `tunn _signal` proxy holding the socket exits on its own within
		// TUNN_SIGNAL_IDLE (60s, set in ssh below).
		rt, err := os.MkdirTemp("", "sigrt")
		if err != nil {
			m.t.Fatal(err)
		}
		m.t.Cleanup(func() { _ = os.RemoveAll(rt) })
		m.rt = rt
	}
	return m.rt
}

// ssh runs `ssh <target> <cmd>` as the caller, with the wrapper ssh on PATH.
func (m *directMesh) ssh(home, target, cmd string) result {
	m.t.Helper()
	return m.sshEnv(home, target, cmd, []string{
		// The relay is a loopback edge, so there is no STUN server; disable the
		// WAN gather so the dialer never tries the public default.
		"TUNN_STUN=off",
		"TUNN_STUN_SECONDARY=off",
	})
}

// sshEnv is ssh with caller-supplied environment overrides (e.g. a pair of
// local fake STUN servers to drive NAT classification).
func (m *directMesh) sshEnv(home, target, cmd string, extraEnv []string) result {
	m.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	c := boundedCmd(ctx, filepath.Join(home, "bin", "ssh"), target, cmd)
	env := append(os.Environ(),
		"HOME="+home,
		"PATH="+filepath.Join(home, "bin")+":"+os.Getenv("PATH"),
		"TUNN_CACHE=", // a clean cache: the dial binary is passed by absolute path
		// A private runtime dir (see runtimeDir), and a short idle timeout so
		// the detached `tunn _signal` proxy this home spawns exits during
		// cleanup instead of holding its socket for the default 4h.
		"XDG_RUNTIME_DIR="+m.runtimeDir(),
		"TUNN_SIGNAL_IDLE=60s",
	)
	env = append(env, extraEnv...)
	c.Env = append(env, signalEnv(home)...)
	var out, errb bytes.Buffer
	c.Stdout, c.Stderr = &out, &errb
	return finish(m.t, c, "ssh", []string{target, cmd}, &out, &errb)
}

func randSuffix() string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%x", b)
}

// signalOffMark is the marker file a shim home carries when it fakes the
// per-call `ssh punch`. The persistent signal stream multiplexes every op over
// one `ssh signal`, which would bypass such a shim, so a home with this marker
// runs with TUNN_SIGNAL=0 and stays on the legacy per-call path.
const signalOffMark = ".tunn-signal-off"

// markSignalOff writes the marker into a shim home.
func markSignalOff(t *testing.T, home string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(home, signalOffMark), nil, 0o600); err != nil {
		t.Fatal(err)
	}
}

// signalEnv returns the env override that keeps a shim home on the legacy
// per-call ssh path (empty for a normal home).
func signalEnv(home string) []string {
	if _, err := os.Stat(filepath.Join(home, signalOffMark)); err == nil {
		return []string{"TUNN_SIGNAL=0"}
	}
	return nil
}

// dialBlockProxy returns the ProxyCommand line of the dial managed block, so
// the guard scenario exercises the shipped block text.
func dialBlockProxy(t *testing.T) string {
	t.Helper()
	for _, line := range strings.Split(sshconfig.DialBlock("tunn.sh", "22", ""), "\n") {
		if s, ok := strings.CutPrefix(line, "  ProxyCommand "); ok {
			return "ProxyCommand " + s
		}
	}
	t.Fatal("DialBlock has no ProxyCommand")
	return ""
}

// dialProxy is the ProxyCommand line that runs the real dial agent.
func dialProxy() string {
	return "ProxyCommand " + clientBin + " dial --relay tunn.sh %h %p"
}

// ── scenarios ────────────────────────────────────────────────────────────────

// Scenario 1: two nodes on one host (LAN direct) — `ssh tunn.sh+gpu` succeeds
// with the relay carrying no data, across a node restart.
func TestDirectLAN(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	for i := 0; i < 2; i++ { // before and after a restart
		home := m.callerHome(dialProxy())
		r := m.ssh(home, "tunn.sh+gpu", "echo direct-ok")
		if r.code != 0 || !strings.Contains(r.stdout, "direct-ok") {
			t.Fatalf("direct ssh (round %d): %+v", i, r)
		}
		n, _ := m.node()
		if n.BytesIn != 0 || n.BytesOut != 0 {
			t.Fatalf("relay carried data on a direct link (round %d): in=%d out=%d\nssh stderr:\n%s", i, n.BytesIn, n.BytesOut, r.stderr)
		}
		if i == 0 {
			m.stopNode()
			m.startNode()
		}
	}
}

// Scenario 3: the punch answer names an unreachable candidate; the real dial
// agent falls back to the relay and `ssh` still succeeds.
func TestDirectFallbackUnreachable(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	// Shim `ssh` on PATH: answer `punch` with an unreachable (TEST-NET-1)
	// candidate and a valid host key; every other invocation is the real ssh.
	home := m.callerHome(dialProxy())
	real, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ".ssh", "config")
	impostorPub, err := os.ReadFile(m.newKey("impostor") + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	resp := fmt.Sprintf(`{"ok":true,"host_key":%q,"candidates":[{"type":"host","host":"192.0.2.1","port":9}]}`,
		strings.TrimSpace(string(impostorPub)))
	shim := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = punch ]; then printf '%s\\n' '" + resp + "'; exit 0; fi\n" +
		"done\n" +
		"exec " + real + " -F '" + cfgPath + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "ssh"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	markSignalOff(t, home)

	r := m.ssh(home, "tunn.sh+gpu", "echo fallback-ok")
	if r.code != 0 || !strings.Contains(r.stdout, "fallback-ok") {
		t.Fatalf("fallback ssh: %+v", r)
	}
	// The relay must carry a full session (multi-KB), not just the punch
	// exchange; wait for the counters to catch up to the session rather than
	// reading once and racing the edge's accounting (see waitRelaySession).
	m.waitRelaySession()
}

// Scenario 4: the installed dial block on a machine whose $cache/tunn is
// absent degrades to `ssh -W` (the relay leg) and still connects.
func TestDirectMissingBinaryGuard(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	// Install the block itself (no ProxyCommand override here): the guard must
	// fall back because no client is in $cache.
	home := m.callerHome("")
	cfgPath := filepath.Join(home, ".ssh", "config")
	guard := dialBlockProxy(t)
	b, _ := os.ReadFile(cfgPath)
	b = append(b, []byte("Host tunn.sh+*\n  "+guard+"\n")...)
	if err := os.WriteFile(cfgPath, b, 0o600); err != nil {
		t.Fatal(err)
	}

	r := m.ssh(home, "tunn.sh+gpu", "echo guard-ok")
	if r.code != 0 || !strings.Contains(r.stdout, "guard-ok") {
		t.Fatalf("guard ssh: %+v", r)
	}
	// Same accounting race as TestDirectFallbackUnreachable: wait for the
	// relay to carry the session instead of reading the counters once.
	m.waitRelaySession()
}

// directPunchBudget bounds the bytes the relay may carry for a *direct* link:
// the punch signalling is one small JSON exchange each way (a few hundred
// bytes), whereas a relayed SSH session is multiple kilobytes. So a direct link
// keeps the node's relay byte counters well under this, and a relayed one blows
// past it.
const directPunchBudget = 1024

// Scenario 2: the node is held by one edge and the caller talks to another; the
// caller's `punch` crosses the relay to read the node's candidates from the
// shared Redis lease, so the direct link still fires and the relay carries only
// the small punch exchange, not the session. The caller's edge splices nothing
// by the time the session is over.
func TestDirectMultiEdge(t *testing.T) {
	mr := miniredis.RunT(t)
	m := newDirectMeshTwoEdge(t, "redis://"+mr.Addr())
	m.startNode()

	home := m.callerHome(dialProxy())
	r := m.ssh(home, "tunn.sh+gpu", "echo multiedge-ok")
	if r.code != 0 || !strings.Contains(r.stdout, "multiedge-ok") {
		t.Fatalf("multi-edge direct ssh: %+v", r)
	}
	n, _ := m.node()
	if n.BytesIn > directPunchBudget || n.BytesOut > directPunchBudget {
		t.Fatalf("the relay carried more than the punch exchange across edges: in=%d out=%d\nssh stderr:\n%s", n.BytesIn, n.BytesOut, r.stderr)
	}
	if s := m.caller.Mesh.LiveStreams(); s.SplicedOut != 0 {
		t.Fatalf("the caller's edge spliced %d stream(s); the direct link should not touch it", s.SplicedOut)
	}
}

// directCallerSymmetricShimHome returns a caller HOME configured with
// dialProxy() whose ssh shim forwards punch to the real server+node, rewriting:
//   - caller's candidates -> an unusable TEST-NET-1 host candidate (so the
//     node's own servePunch spray cannot reach the caller)
//   - node's returned host candidates -> "srflx" (so no LAN/host candidate
//     exists and the session can only go direct over direct-wan).
func (m *directMesh) directCallerSymmetricShimHome(t *testing.T) string {
	t.Helper()
	home := m.callerHome(dialProxy())
	cfgPath := filepath.Join(home, ".ssh", "config")
	real, err := exec.LookPath("ssh")
	if err != nil {
		t.Fatal(err)
	}
	realSSH := shQuote(real) + " -F " + shQuote(cfgPath)
	shim := "#!/bin/sh\n" +
		"for a in \"$@\"; do\n" +
		"  if [ \"$a\" = punch ]; then\n" +
		"    sed 's/\"candidates\":\\[[^]]*\\]/\"candidates\":[{\"type\":\"host\",\"host\":\"192.0.2.1\",\"port\":9}]/' | " + realSSH + " \"$@\" | sed 's/\"type\":\"host\"/\"type\":\"srflx\"/g'\n" +
		"    exit $?\n" +
		"  fi\n" +
		"done\n" +
		"exec " + realSSH + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(home, "bin", "ssh"), []byte(shim), 0o755); err != nil {
		t.Fatal(err)
	}
	markSignalOff(t, home)
	return home
}

// TestDirectWANCallerSymmetricNodeCone proves end-to-end that a caller behind a
// symmetric NAT (no advertised srflx, unusable caller candidates) reaches a
// cone node over the session race's direct-wan path: `ssh tunn.sh+gpu` driven
// through the real `tunn dial` ProxyCommand succeeds with zero relay bytes.
// Under the old gate (p.wan = !symmetric && srflx != nil && ...), the shim
// leaves no usable direct candidate and the session falls back to the relay.
func TestDirectWANCallerSymmetricNodeCone(t *testing.T) {
	m := newDirectMesh(t, server.Config{})
	m.startNode()

	stun1 := fixedSTUNServer(t, netip.AddrPortFrom(netip.MustParseAddr("198.51.100.1"), 40001))
	stun2 := fixedSTUNServer(t, netip.AddrPortFrom(netip.MustParseAddr("198.51.100.1"), 40002))

	home := m.directCallerSymmetricShimHome(t)
	r := m.sshEnv(home, "tunn.sh+gpu", "echo direct-wan-ok", []string{
		"TUNN_STUN=" + stun1,
		"TUNN_STUN_SECONDARY=" + stun2,
		// Exercise the sequential session race (race.go) so direct-wan gets its
		// window ahead of the relay rather than racing a loopback relay in
		// relayFirstRace.
		"TUNN_RELAY_FIRST=0",
	})
	if r.code != 0 || !strings.Contains(r.stdout, "direct-wan-ok") {
		t.Fatalf("direct-wan ssh: %+v", r)
	}
	m.assertRelayIdle(r.stderr)
}

// assertRelayIdle proves a session did NOT ride the central relay: the node's
// relay byte counters must stay within directPunchBudget (the small punch
// exchange a direct leg still carries through the relay). A single immediate
// read is not enough — the edge accrues a relayed session's bytes only when its
// copy goroutine finishes (see waitRelaySession), so a relayed session can read
// as zero at the instant ssh returns and a dial that fell back to the relay
// would pass. The node must also be found in the mesh: an empty lookup returns
// a zero NodeInfo whose bytes would likewise read as idle.
func (m *directMesh) assertRelayIdle(stderr string) {
	m.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	seen := false
	for {
		if n, ok := m.node(); ok {
			seen = true
			if n.BytesIn > directPunchBudget || n.BytesOut > directPunchBudget {
				m.t.Fatalf("the relay carried the session, not just the punch (in=%d out=%d)\nssh stderr:\n%s",
					n.BytesIn, n.BytesOut, stderr)
			}
		}
		if time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !seen {
		m.t.Fatal("node not found in the mesh; cannot read the relay counters")
	}
}

func waitDial(t *testing.T, host string, port int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		c, err := net.Dial("tcp", net.JoinHostPort(host, fmt.Sprint(port)))
		if err == nil {
			_ = c.Close()
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("relay did not start: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
