package node

import (
	"crypto/ed25519"
	"crypto/rand"
	"net"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/listener"
)

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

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

	// Wait for daemon.json to reflect the active inbound SSH session.
	var st DaemonStatus
	eventually(t, 2*time.Second, "Status().InboundSessions len == 1", func() bool {
		st = Status(Config{StateDir: stateDir, CacheDir: cacheDir})
		return len(st.InboundSessions) == 1
	})
	if len(st.InboundSessions) != 1 {
		t.Fatalf("Status().InboundSessions len = %d, want 1", len(st.InboundSessions))
	}
	got := st.InboundSessions[0]
	if got.Service != "ssh" || got.Peer != "peer-alpha" || got.PeerKind != "node" || got.Device != "laptop-alpha" || got.FP != clientFP || got.Route != "direct-lan" {
		t.Fatalf("InboundSession = %+v", got)
	}
	if got.ID == "" || got.StartedAt == "" || got.UpdatedAt == "" {
		t.Fatalf("missing timestamps/id in %+v", got)
	}

	// Simulate a peer rename via setKeys and verify daemon.json updates live.
	srv.setKeys([]string{
		proto.FormatAuthorizedKey(clientKey, proto.PeerIdentity{
			Node: "peer-renamed",
		}),
	})
	st = Status(Config{StateDir: stateDir, CacheDir: cacheDir})
	if len(st.InboundSessions) != 1 || st.InboundSessions[0].Peer != "peer-renamed" || st.InboundSessions[0].Device != "" {
		t.Fatalf("after rename, InboundSessions = %+v", st.InboundSessions)
	}

	// Close the SSH client and verify cleanup from daemon.json.
	_ = client.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serveConn to exit")
	}

	st = Status(Config{StateDir: stateDir, CacheDir: cacheDir})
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

	ls, ok := readLiveStatus(stateDir)
	if !ok {
		t.Fatal("readLiveStatus failed")
	}
	if len(ls.InboundSessions) != 2 {
		t.Fatalf("InboundSessions len = %d, want 2: %+v", len(ls.InboundSessions), ls.InboundSessions)
	}
	// Sorted by StartedAt desc: q2 (legacy) first, then q1 (device).
	if ls.InboundSessions[0].Service != "exit" || ls.InboundSessions[0].PeerKind != "unknown" || ls.InboundSessions[0].Route != "direct-wan" {
		t.Errorf("InboundSessions[0] = %+v", ls.InboundSessions[0])
	}
	if ls.InboundSessions[1].Service != "exit" || ls.InboundSessions[1].Peer != "mobile-device" || ls.InboundSessions[1].PeerKind != "device" || ls.InboundSessions[1].Device != "" || ls.InboundSessions[1].Route != "peer-relay" {
		t.Errorf("InboundSessions[1] = %+v", ls.InboundSessions[1])
	}

	// Revoke devKey via setKeys: q1 must be revoked and removed from daemon.json immediately.
	srv.setKeys([]string{legacyKey})
	if !revokedCalled {
		t.Fatal("expected onRevoke callback for revoked exit session")
	}
	ls, ok = readLiveStatus(stateDir)
	if !ok || len(ls.InboundSessions) != 1 || ls.InboundSessions[0].FP != legacyFP {
		t.Fatalf("after revocation, InboundSessions = %+v", ls.InboundSessions)
	}

	// Normal unregister cleans up q2.
	srv.untrackExitConn(legacyFP, q2)
	ls, ok = readLiveStatus(stateDir)
	if !ok || len(ls.InboundSessions) != 0 {
		t.Fatalf("after untrackExitConn, InboundSessions = %+v, want empty", ls.InboundSessions)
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

func TestInboundSSHRouteChangeUpdatesDaemonJSON(t *testing.T) {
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

	mc := <-wrappedCh
	var initial InboundSession
	eventually(t, 2*time.Second, "initial inbound session persisted", func() bool {
		if ls, ok := readLiveStatus(stateDir); ok && len(ls.InboundSessions) == 1 {
			initial = ls.InboundSessions[0]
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
		if ls, ok := readLiveStatus(stateDir); ok && len(ls.InboundSessions) == 1 && ls.InboundSessions[0].Route == "direct-lan" {
			updated = ls.InboundSessions[0]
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

	_ = client.Close()
	<-done
}

func TestStatusWriterUpdateInboundNoOpAndReconnectPreservesSessions(t *testing.T) {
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

	q := new(quic.Conn)
	if !srv.authExitConnWithRoute(devPK.Marshal(), devFP, q, "direct-lan", func() {}) {
		t.Fatal("authExitConnWithRoute returned false")
	}

	// Unchanged updateInboundSessions must be a no-op (no file rewrite).
	// Backdate mtime deterministically so any rewrite is detected without sleeping.
	statusPath := statusFilePath(stateDir)
	stBefore, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("Stat before: %v", err)
	}
	past := stBefore.ModTime().Add(-10 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(statusPath, past, past); err != nil {
		t.Fatalf("Chtimes: %v", err)
	}
	snap := srv.inboundSessionsSnapshot()
	sw.updateInboundSessions(snap)
	stAfter, err := os.Stat(statusPath)
	if err != nil {
		t.Fatalf("Stat after: %v", err)
	}
	if !stAfter.ModTime().Equal(past) {
		t.Fatalf("updateInboundSessions rewrote daemon.json on unchanged snapshot (%v -> %v)", past, stAfter.ModTime())
	}

	// Simulate relay reconnect: reconnecting clears live fields, then
	// markConnected restores the surviving inbound exit session atomically.
	sw.reconnecting(liveStatus{LastError: "eof", RetryIn: "1s"})
	srv.markConnected(liveStatus{
		Room:  "test-room",
		Node:  "local-node",
		Relay: "tunn.sh",
		Since: time.Now().UTC(),
	})
	ls, ok := readLiveStatus(stateDir)
	if !ok || len(ls.InboundSessions) != 1 || ls.InboundSessions[0].Peer != "tablet-1" {
		t.Fatalf("after markConnected, InboundSessions = %+v, want surviving tablet-1 session", ls.InboundSessions)
	}

	srv.untrackExitConn(devFP, q)
}
