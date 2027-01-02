package node

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/listener"
)

func genTestKey(t *testing.T) (ed25519.PrivateKey, ssh.Signer, string, string) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("NewSignerFromKey: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("NewPublicKey: %v", err)
	}
	line := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
	return priv, signer, line, ssh.FingerprintSHA256(sshPub)
}

func TestSetKeysParsesPeerIdentityComments(t *testing.T) {
	t.Parallel()
	hostPriv, _, _, _ := genTestKey(t)
	srv := newInnerServer(hostPriv, "")

	_, _, nodeLine, nodeFP := genTestKey(t)
	_, _, devLine, devFP := genTestKey(t)
	_, _, bothLine, bothFP := genTestKey(t)
	_, _, legacyLine, legacyFP := genTestKey(t)

	srv.setKeys([]string{
		proto.FormatAuthorizedKey(nodeLine, proto.PeerIdentity{Node: "worker-a"}),
		proto.FormatAuthorizedKey(devLine, proto.PeerIdentity{Device: "tablet-1"}),
		proto.FormatAuthorizedKey(bothLine, proto.PeerIdentity{Node: "workstation-b", Device: "laptop-2"}),
		legacyLine + " legacy@host",
	})

	srv.mu.RLock()
	defer srv.mu.RUnlock()

	if got := srv.peerInfo[nodeFP]; got != (proto.PeerIdentity{Node: "worker-a"}) {
		t.Errorf("node peerInfo = %+v, want {Node: worker-a}", got)
	}
	if got := srv.peerInfo[devFP]; got != (proto.PeerIdentity{Device: "tablet-1"}) {
		t.Errorf("device peerInfo = %+v, want {Device: tablet-1}", got)
	}
	if got := srv.peerInfo[bothFP]; got != (proto.PeerIdentity{Node: "workstation-b", Device: "laptop-2"}) {
		t.Errorf("both peerInfo = %+v, want {Node: workstation-b, Device: laptop-2}", got)
	}
	if got := srv.peerInfo[legacyFP]; got != (proto.PeerIdentity{}) {
		t.Errorf("legacy peerInfo = %+v, want zero", got)
	}
}

func TestInboundSSHTrackingPersistenceAndStatus(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	cacheDir := t.TempDir()

	lock, err := lockDaemon(stateDir)
	if err != nil {
		t.Fatalf("lockDaemon: %v", err)
	}
	defer lock.release()

	sw := newStatusWriter(stateDir)
	sw.connected(liveStatus{
		Room:  "test-room",
		Node:  "local-node",
		Relay: "tunn.sh",
		Since: time.Now().UTC(),
	})

	hostPriv, _, _, _ := genTestKey(t)
	srv := newInnerServer(hostPriv, "")
	srv.status = sw

	_, clientSigner, clientKey, clientFP := genTestKey(t)
	srv.setKeys([]string{
		proto.FormatAuthorizedKey(clientKey, proto.PeerIdentity{
			Node:   "peer-alpha",
			Device: "laptop-alpha",
		}),
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	done := make(chan struct{})
	go func() {
		defer close(done)
		cServer, err := ln.Accept()
		if err != nil {
			return
		}
		srv.serveConn(listener.WithRouteKind(cServer, "direct-lan"))
	}()

	cClient, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	sshCfg := &ssh.ClientConfig{
		User:            "test",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	cc, chans, reqs, err := ssh.NewClientConn(cClient, ln.Addr().String(), sshCfg)
	if err != nil {
		t.Fatalf("NewClientConn: %v", err)
	}
	client := ssh.NewClient(cc, chans, reqs)

	// Wait for live in-memory status to reflect the active inbound SSH session,
	// while daemon.json stays free of inbound_sessions.
	var st DaemonStatus
	eventually(t, 2*time.Second, "BuildStatus().InboundSessions len == 1", func() bool {
		var ok bool
		st, ok = srv.selfLive.BuildStatus(Config{StateDir: stateDir, CacheDir: cacheDir})
		return ok && len(st.InboundSessions) == 1
	})
	if st.Stats == nil {
		t.Fatal("BuildStatus().Stats = nil, want non-nil *SysStats")
	}
	got := st.InboundSessions[0]
	if got.Service != "ssh" || got.Peer != "peer-alpha" || got.PeerKind != "node" || got.Device != "laptop-alpha" || got.FP != clientFP || got.Route != "direct-lan" {
		t.Fatalf("InboundSession = %+v", got)
	}
	if got.ID == "" || got.StartedAt == "" || got.UpdatedAt == "" {
		t.Fatalf("missing timestamps/id in %+v", got)
	}
	if raw, err := os.ReadFile(statusFilePath(stateDir)); err != nil {
		t.Fatalf("read daemon.json: %v", err)
	} else if strings.Contains(string(raw), "inbound_sessions") {
		t.Fatalf("daemon.json must not persist inbound_sessions: %s", raw)
	}

	// Simulate a peer rename via setKeys and verify in-memory status updates live.
	srv.setKeys([]string{
		proto.FormatAuthorizedKey(clientKey, proto.PeerIdentity{
			Node: "peer-renamed",
		}),
	})
	st, _ = srv.selfLive.BuildStatus(Config{StateDir: stateDir, CacheDir: cacheDir})
	if len(st.InboundSessions) != 1 || st.InboundSessions[0].Peer != "peer-renamed" || st.InboundSessions[0].Device != "" {
		t.Fatalf("after rename, InboundSessions = %+v", st.InboundSessions)
	}

	// Close the SSH client and verify cleanup from in-memory status.
	_ = client.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serveConn to exit")
	}

	st, _ = srv.selfLive.BuildStatus(Config{StateDir: stateDir, CacheDir: cacheDir})
	if len(st.InboundSessions) != 0 {
		t.Fatalf("after disconnect, InboundSessions = %+v, want empty", st.InboundSessions)
	}
}

func TestInboundExitTrackingCleanupAndRevocation(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sw := newStatusWriter(stateDir)
	sw.connected(liveStatus{
		Room:  "test-room",
		Node:  "local-node",
		Relay: "tunn.sh",
		Since: time.Now().UTC(),
	})

	hostPriv, _, _, _ := genTestKey(t)
	srv := newInnerServer(hostPriv, "")
	srv.status = sw
	clk := newTestClock()
	srv.now = clk.Now

	_, _, devKey, devFP := genTestKey(t)
	_, _, legacyKey, legacyFP := genTestKey(t)
	devPK, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(devKey))
	legacyPK, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(legacyKey))

	srv.setKeys([]string{
		proto.FormatAuthorizedKey(devKey, proto.PeerIdentity{Device: "mobile-device"}),
		legacyKey,
	})

	q1 := new(quic.Conn)
	q2 := new(quic.Conn)
	revokedCalled := false
	if !srv.authExitConnWithRoute(devPK.Marshal(), devFP, q1, "peer-relay", func() { revokedCalled = true }) {
		t.Fatal("authExitConnWithRoute(dev) returned false")
	}
	clk.Advance(time.Second)
	if !srv.authExitConnWithRoute(legacyPK.Marshal(), legacyFP, q2, "direct-wan", func() {}) {
		t.Fatal("authExitConnWithRoute(legacy) returned false")
	}

	st, ok := srv.selfLive.BuildStatus(Config{StateDir: stateDir})
	if !ok {
		t.Fatal("BuildStatus failed")
	}
	if len(st.InboundSessions) != 2 {
		t.Fatalf("InboundSessions len = %d, want 2: %+v", len(st.InboundSessions), st.InboundSessions)
	}
	// Sorted by StartedAt desc: q2 (legacy) first, then q1 (device).
	if st.InboundSessions[0].Service != "exit" || st.InboundSessions[0].PeerKind != "unknown" || st.InboundSessions[0].Route != "direct-wan" {
		t.Errorf("InboundSessions[0] = %+v", st.InboundSessions[0])
	}
	if st.InboundSessions[1].Service != "exit" || st.InboundSessions[1].Peer != "mobile-device" || st.InboundSessions[1].PeerKind != "device" || st.InboundSessions[1].Device != "" || st.InboundSessions[1].Route != "peer-relay" {
		t.Errorf("InboundSessions[1] = %+v", st.InboundSessions[1])
	}

	// Revoke devKey via setKeys: q1 must be revoked and removed from live status immediately.
	srv.setKeys([]string{legacyKey})
	if !revokedCalled {
		t.Fatal("expected onRevoke callback for revoked exit session")
	}
	st, ok = srv.selfLive.BuildStatus(Config{StateDir: stateDir})
	if !ok || len(st.InboundSessions) != 1 || st.InboundSessions[0].FP != legacyFP {
		t.Fatalf("after revocation, InboundSessions = %+v", st.InboundSessions)
	}

	// Normal unregister cleans up q2.
	srv.untrackExitConn(legacyFP, q2)
	st, ok = srv.selfLive.BuildStatus(Config{StateDir: stateDir})
	if !ok || len(st.InboundSessions) != 0 {
		t.Fatalf("after untrackExitConn, InboundSessions = %+v, want empty", st.InboundSessions)
	}
}

type mockRouteChangeConn struct {
	net.Conn
	mu      sync.Mutex
	route   string
	onRoute func(string)
}

func (c *mockRouteChangeConn) RouteKind() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.route
}

func (c *mockRouteChangeConn) OnRouteChange(f func(string)) {
	c.mu.Lock()
	c.onRoute = f
	c.mu.Unlock()
}

func (c *mockRouteChangeConn) switchRoute(newRoute string) {
	c.mu.Lock()
	c.route = newRoute
	cb := c.onRoute
	c.mu.Unlock()
	if cb != nil {
		cb(newRoute)
	}
}

func TestInboundSSHRouteChangeUpdatesInMemoryStatusWithoutDiskWrite(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sw := newStatusWriter(stateDir)
	sw.connected(liveStatus{
		Room:  "test-room",
		Node:  "local-node",
		Relay: "tunn.sh",
		Since: time.Now().UTC(),
	})

	hostPriv, _, _, _ := genTestKey(t)
	srv := newInnerServer(hostPriv, "")
	srv.status = sw
	clk := newTestClock()
	srv.now = clk.Now

	_, clientSigner, clientKey, _ := genTestKey(t)
	srv.setKeys([]string{
		proto.FormatAuthorizedKey(clientKey, proto.PeerIdentity{Node: "peer-roam"}),
	})

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	wrappedCh := make(chan *mockRouteChangeConn, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		cServer, err := ln.Accept()
		if err != nil {
			return
		}
		mc := &mockRouteChangeConn{Conn: cServer, route: "relay"}
		wrappedCh <- mc
		srv.serveConn(mc)
	}()

	cClient, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	sshCfg := &ssh.ClientConfig{
		User:            "test",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
	cc, chans, reqs, err := ssh.NewClientConn(cClient, ln.Addr().String(), sshCfg)
	if err != nil {
		t.Fatalf("NewClientConn: %v", err)
	}
	client := ssh.NewClient(cc, chans, reqs)

	statusPath := statusFilePath(stateDir)
	stBefore, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("Stat before: %v", err)
	}
	past := stBefore.ModTime().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(statusPath, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	mc := <-wrappedCh
	var initial InboundSession
	eventually(t, 2*time.Second, "initial inbound session tracked in memory", func() bool {
		if st, ok := srv.selfLive.BuildStatus(Config{StateDir: stateDir}); ok && len(st.InboundSessions) == 1 {
			initial = st.InboundSessions[0]
			return true
		}
		return false
	})
	if initial.Route != "relay" {
		t.Fatalf("initial route = %q, want %q", initial.Route, "relay")
	}

	clk.Advance(time.Second)
	mc.switchRoute("direct-lan")

	var updated InboundSession
	eventually(t, 2*time.Second, "inbound session route updated to direct-lan", func() bool {
		if st, ok := srv.selfLive.BuildStatus(Config{StateDir: stateDir}); ok && len(st.InboundSessions) == 1 && st.InboundSessions[0].Route == "direct-lan" {
			updated = st.InboundSessions[0]
			return true
		}
		return false
	})
	if updated.Route != "direct-lan" {
		t.Fatalf("updated route = %q, want %q", updated.Route, "direct-lan")
	}
	if updated.UpdatedAt == initial.UpdatedAt {
		t.Fatalf("expected UpdatedAt to advance on route change, still %q", updated.UpdatedAt)
	}
	// Confirm daemon.json was NEVER rewritten by connect or route change.
	stAfter, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("Stat after: %v", err)
	}
	if !stAfter.ModTime().Equal(past) {
		t.Fatalf("daemon.json was unexpectedly rewritten on inbound connect/route change (%v -> %v)", past, stAfter.ModTime())
	}

	_ = client.Close()
	<-done
}

func TestReconnectPreservesInMemoryInboundSessionsWithoutDiskWrite(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	sw := newStatusWriter(stateDir)
	sw.connected(liveStatus{
		Room:  "test-room",
		Node:  "local-node",
		Relay: "tunn.sh",
		Since: time.Now().UTC(),
	})

	hostPriv, _, _, _ := genTestKey(t)
	srv := newInnerServer(hostPriv, "")
	srv.status = sw

	_, _, devKey, devFP := genTestKey(t)
	devPK, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(devKey))
	srv.setKeys([]string{
		proto.FormatAuthorizedKey(devKey, proto.PeerIdentity{Device: "tablet-1"}),
	})

	statusPath := statusFilePath(stateDir)
	stBefore, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("Stat before: %v", err)
	}
	past := stBefore.ModTime().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(statusPath, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}

	q := new(quic.Conn)
	if !srv.authExitConnWithRoute(devPK.Marshal(), devFP, q, "direct-lan", func() {}) {
		t.Fatal("authExitConnWithRoute returned false")
	}
	// Tracking an inbound exit session must NOT rewrite daemon.json.
	stAfter, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("Stat after: %v", err)
	}
	if !stAfter.ModTime().Equal(past) {
		t.Fatalf("authExitConnWithRoute rewrote daemon.json (%v -> %v)", past, stAfter.ModTime())
	}

	// Simulate relay reconnect: reconnecting clears live fields, then
	// markConnected restores connected state while live in-memory inbound
	// sessions survive seamlessly without touching daemon.json's schema.
	sw.reconnecting(liveStatus{LastError: "eof", RetryIn: "1s"})
	srv.markConnected(liveStatus{
		Room:  "test-room",
		Node:  "local-node",
		Relay: "tunn.sh",
		Since: time.Now().UTC(),
	})
	st, ok := srv.selfLive.BuildStatus(Config{StateDir: stateDir})
	if !ok || len(st.InboundSessions) != 1 || st.InboundSessions[0].Peer != "tablet-1" {
		t.Fatalf("after markConnected, InboundSessions = %+v, want surviving tablet-1 session", st.InboundSessions)
	}
	if raw, err := os.ReadFile(statusPath); err != nil {
		t.Fatalf("read daemon.json: %v", err)
	} else if strings.Contains(string(raw), "inbound_sessions") {
		t.Fatalf("daemon.json must not contain inbound_sessions: %s", raw)
	}

	srv.untrackExitConn(devFP, q)
}

// The daemon's state-dir file set shares one prefix — daemon.pid, daemon.log,
// daemon.json — so the runtime status file is $state/daemon.json.
func TestStatusFilePathName(t *testing.T) {
	t.Parallel()
	if got, want := statusFilePath("/state"), filepath.Join("/state", "daemon.json"); got != want {
		t.Fatalf("statusFilePath = %q, want %q", got, want)
	}
}

// A write lands on daemon.json itself, and nothing else is left in the state
// dir beside it.
func TestStatusWriterFileName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)
	w.connected(liveStatus{Node: "n"})

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name()
	}
	sort.Strings(names)
	if len(names) != 1 || names[0] != "daemon.json" {
		t.Fatalf("state dir entries = %v, want [daemon.json]", names)
	}
	w.remove()
}

// readStatusFile decodes $state/daemon.json for assertions.
func readStatusFile(t *testing.T, dir string) liveStatus {
	t.Helper()
	b, err := os.ReadFile(statusFilePath(dir))
	if err != nil {
		t.Fatalf("read daemon.json: %v", err)
	}
	var ls liveStatus
	if err := json.Unmarshal(b, &ls); err != nil {
		t.Fatalf("daemon.json is not valid JSON: %v\n%s", err, b)
	}
	return ls
}

// connected() records a full live status and clears the reconnect error fields.
func TestStatusWriterConnected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)
	since := time.Now().Add(-2 * time.Hour)
	w.connected(liveStatus{
		Room:       "amber-fox-42",
		Node:       "macbook",
		Relay:      "tunn.sh",
		Transport:  ":22",
		NAT:        "cone",
		DirectPort: 54321,
		Candidates: 3,
		Shell:      "herdr",
		Since:      since,
		// A stale error from a previous reconnect must be cleared.
		LastError: "boom",
		RetryIn:   "8s",
	})

	ls := readStatusFile(t, dir)
	if ls.State != stateConnected {
		t.Errorf("state = %q, want %q", ls.State, stateConnected)
	}
	if ls.Room != "amber-fox-42" || ls.Node != "macbook" {
		t.Errorf("identity = %+v", ls)
	}
	if ls.Relay != "tunn.sh" || ls.Transport != ":22" {
		t.Errorf("relay = %q / %q", ls.Relay, ls.Transport)
	}
	if ls.NAT != "cone" || ls.DirectPort != 54321 || ls.Candidates != 3 {
		t.Errorf("direct = %+v", ls)
	}
	if ls.Shell != "herdr" {
		t.Errorf("shell = %q", ls.Shell)
	}
	if !ls.Since.Equal(since) {
		t.Errorf("since = %v, want %v", ls.Since, since)
	}
	if ls.LastError != "" || ls.RetryIn != "" {
		t.Errorf("reconnect error fields not cleared: %+v", ls)
	}
}

// reconnecting() records the failure and, being built from a fresh struct,
// clears the previous connection's identity and direct fields.
func TestStatusWriterReconnecting(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)
	w.connected(liveStatus{Room: "r", Node: "n", Relay: "tunn.sh", Transport: ":22", NAT: "cone", DirectPort: 1})
	w.reconnecting(liveStatus{
		Relay:     "tunn.sh",
		Transport: ":443 fallback",
		LastError: "ssh: exit status 255 (connection timed out)",
		RetryIn:   "8s",
	})

	ls := readStatusFile(t, dir)
	if ls.State != stateReconnecting {
		t.Errorf("state = %q, want %q", ls.State, stateReconnecting)
	}
	if ls.Room != "" || ls.Node != "" || ls.NAT != "" || ls.DirectPort != 0 {
		t.Errorf("stale identity/direct fields survived a reconnect: %+v", ls)
	}
	if ls.LastError == "" || ls.RetryIn != "8s" {
		t.Errorf("error fields = %+v", ls)
	}
}

// updateDirect only refreshes the direct fields while a connection is recorded,
// and only when something actually changed.
func TestStatusWriterUpdateDirect(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)

	// No connection recorded yet: a STUN gather must not create a status file.
	w.updateDirect("cone", 5000, 2)
	if _, err := os.Stat(statusFilePath(dir)); !os.IsNotExist(err) {
		t.Fatalf("updateDirect wrote a status file before any connection (stat err = %v)", err)
	}

	w.connected(liveStatus{Node: "n", Relay: "tunn.sh", Transport: ":22", DirectPort: 5000, Candidates: 2})
	w.updateDirect("cone", 5000, 3)
	ls := readStatusFile(t, dir)
	if ls.NAT != "cone" || ls.DirectPort != 5000 || ls.Candidates != 3 {
		t.Errorf("direct fields not refreshed: %+v", ls)
	}

	// A reconnecting state must ignore a late direct refresh.
	w.reconnecting(liveStatus{Relay: "tunn.sh", Transport: ":22", LastError: "x", RetryIn: "1s"})
	w.updateDirect("symmetric", 9999, 9)
	ls = readStatusFile(t, dir)
	if ls.NAT != "" || ls.DirectPort != 0 || ls.Candidates != 0 {
		t.Errorf("updateDirect ran while reconnecting: %+v", ls)
	}
}

// remove() deletes the file, and readLiveStatus reports absence cleanly.
func TestStatusWriterRemove(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	w := newStatusWriter(dir)
	w.connected(liveStatus{Node: "n"})
	if _, ok := readLiveStatus(dir); !ok {
		t.Fatal("readLiveStatus = not ok right after a connected write")
	}
	w.remove()
	if _, ok := readLiveStatus(dir); ok {
		t.Fatal("readLiveStatus = ok after remove()")
	}
}
