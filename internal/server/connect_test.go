package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

type connectHarness struct {
	t           *testing.T
	s           *Server
	addr        string
	room        store.Room
	adminSigner gossh.Signer
	adminKey    string
}

func newConnectHarness(t *testing.T) *connectHarness {
	t.Helper()
	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ClientPath:  clientBin,
	})
	ln := listenSSHTest(t, s, false)

	adminSigner, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	return &connectHarness{
		t:           t,
		s:           s,
		addr:        ln.Addr().String(),
		room:        room,
		adminSigner: adminSigner,
		adminKey:    adminKey,
	}
}

// An ssh device of a room may enroll itself as a node with `connect` and no
// invite code: stdout is the real bootstrapper and the room persists the key
// with Node=true and Kind=KindSSH.
func TestConnectSSHDeviceWithoutCode(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	c := dialSSH(t, h.addr, h.adminSigner)
	out, stderr, code := runSSH(t, c, "connect")
	if code != 0 {
		t.Fatalf("connect exit = %d, stderr %q, stdout:\n%s", code, stderr, out)
	}
	if !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("expected bootstrapper in stdout, got:\n%s", out)
	}
	if strings.Contains(out, "not authorized as a node") {
		t.Fatalf("unexpected denial in stdout:\n%s", out)
	}

	room, ok, err := h.s.Mesh.Store.Room(h.room.ID)
	if err != nil || !ok {
		t.Fatalf("Store.Room: ok=%v err=%v", ok, err)
	}
	dev, hasDev := room.DeviceByKey(h.adminKey)
	_, hasNode := room.NodeByKey(h.adminKey)
	if !hasDev || !hasNode || dev.Kind != store.KindSSH {
		t.Fatalf("room admin = (hasDev=%v, hasNode=%v, kind=%q); want device(ssh) + node", hasDev, hasNode, dev.Kind)
	}
}

// An unknown key running `connect` without a code is still refused with the
// denial script and stays in no room.
func TestConnectUnknownKeyWithoutCode(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	unknown, unknownKey := mintSigner(t)
	c := dialSSH(t, h.addr, unknown)
	out, _, code := runSSH(t, c, "connect")
	if code != 0 {
		t.Fatalf("connect exit = %d, stdout:\n%s", code, out)
	}
	if !strings.Contains(out, "not authorized as a node") {
		t.Fatalf("expected denial script, got:\n%s", out)
	}
	if strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("unknown key got bootstrapper:\n%s", out)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(unknownKey); err != nil || ok {
		t.Fatalf("unknown key Lookup = ok=%v err=%v; want not in any room", ok, err)
	}
}

// A paired app (KindApp) running `connect` is still refused at the door by
// refusedApp (exit 1).
func TestConnectPairedAppRefused(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	appSigner, appKey := mintSigner(t)
	if _, err := h.s.Mesh.AddDevice(h.room.ID, appKey, "app-ios", store.KindApp); err != nil {
		t.Fatal(err)
	}
	c := dialSSH(t, h.addr, appSigner)
	out, stderr, code := runSSH(t, c, "connect")
	if code != 1 || out != "" || !strings.Contains(stderr, `may not run "connect"`) {
		t.Fatalf("app connect = code %d, stdout %q, stderr %q; want exit 1 with refusedApp", code, out, stderr)
	}
}

// An ssh device that passes --code still goes down the cmdInvite path (explicit
// code wins and requires TUI approval) rather than auto-enrolling.
func TestConnectSSHDeviceWithCodeUsesInvite(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	type result struct {
		out    string
		stderr string
		code   int
	}
	done := make(chan result, 1)
	c := dialSSH(t, h.addr, h.adminSigner)
	go func() {
		out, stderr, code := runSSH(t, c, "connect --code "+link.Secret)
		done <- result{out: out, stderr: stderr, code: code}
	}()

	// Wait for the claim to land on the invite link, proving it reached cmdInvite
	// instead of being answered immediately by the no-code ssh-device branch.
	deadline := time.Now().Add(5 * time.Second)
	var claim pair.Claim
	for {
		var ok bool
		if claim, ok = link.Pending(); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("connect --code did not register a pending invite claim")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if claim.Key != h.adminKey {
		t.Fatalf("pending claim key = %q, want %q", claim.Key, h.adminKey)
	}

	// While waiting for approval, the device key must not have been enrolled yet.
	if res, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || res.IsNode() {
		t.Fatalf("while invite pending, Lookup = (%+v, ok=%v, err=%v); want IsNode=false", res, ok, err)
	}

	// Denying the invite refuses the join and leaves the device key non-node.
	link.Deny()
	res := <-done
	if res.code != 0 || !strings.Contains(res.out, "the invite was denied") {
		t.Fatalf("denied invite = code %d, stderr %q, stdout:\n%s", res.code, res.stderr, res.out)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || lr.IsNode() {
		t.Fatalf("after denied invite, Lookup = (%+v, ok=%v, err=%v); want IsNode=false", lr, ok, err)
	}
}

// A node-only key already enrolled in room B running `connect --code <room_A>`
// is refused with alreadyNodeScript (exiting 1 when piped to sh), does not
// claim or burn room A's invite link, and stays in room B. Running `connect`
// without --code still returns the bootstrapper.
func TestConnectAlreadyNodeWithCodeRefused(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// Room B with its own admin and an enrolled node-only key.
	roomB, err := h.s.Mesh.Store.CreateRoom(testKey(t))
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	nodeMem, err := h.s.Mesh.Enroll(roomB.ID, nodeKey)
	if err != nil {
		t.Fatal(err)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey); err != nil || !ok || !lr.IsNode() || lr.IsDevice() {
		t.Fatalf("enrolled lookup = (%+v, %v, %v); want node-only", lr, ok, err)
	}

	// Room A (h.room) mints an invite code.
	linkA := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(linkA.Cancel)

	c := dialSSH(t, h.addr, nodeSigner)
	out, stderr, code := runSSH(t, c, "connect --code "+linkA.Secret)
	if code != 0 {
		t.Fatalf("connect --code exit = %d, stderr %q, stdout:\n%s", code, stderr, out)
	}
	if !strings.Contains(out, roomB.ID) || !strings.Contains(out, nodeMem.Name) {
		t.Fatalf("expected alreadyNodeScript mentioning room %q and node %q, got:\n%s", roomB.ID, nodeMem.Name, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("expected script ending with exit 1, got:\n%s", out)
	}
	if strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("already-enrolled node with --code got bootstrapper:\n%s", out)
	}
	if _, pending := linkA.Pending(); pending {
		t.Fatalf("room A invite link should not be pending after refusal")
	}
	if linkA.Done() {
		t.Fatalf("room A invite link should not be done/burned after refusal")
	}
	gotRes, ok, err := h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || gotRes.Room.ID != roomB.ID || !gotRes.IsNode() {
		t.Fatalf("node Lookup = (%+v, ok=%v, err=%v); want room %q with IsNode=true", gotRes, ok, err, roomB.ID)
	}

	// Without --code, the already-enrolled node still gets the bootstrapper.
	out, stderr, code = runSSH(t, c, "connect")
	if code != 0 {
		t.Fatalf("connect (no code) exit = %d, stderr %q, stdout:\n%s", code, stderr, out)
	}
	if !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("already-enrolled node without --code should get bootstrapper, got:\n%s", out)
	}
}

// An ssh device that is also enrolled as a node (KindSSH with Node=true)
// running `connect --code <room_A>` gets the same alreadyNodeScript refusal
// without claiming or burning room A's invite link.
func TestConnectSSHDeviceAlreadyNodeWithCodeRefused(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// Room B whose admin ssh device is also enrolled as a node.
	adminB, adminBKey := mintSigner(t)
	roomB, err := h.s.Mesh.Store.CreateRoom(adminBKey)
	if err != nil {
		t.Fatal(err)
	}
	memB, err := h.s.Mesh.Enroll(roomB.ID, adminBKey)
	if err != nil {
		t.Fatal(err)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(adminBKey); err != nil || !ok || !lr.IsNode() || !lr.IsDevice() || lr.Device.Kind != store.KindSSH {
		t.Fatalf("enrolled ssh device = (%+v, %v, %v); want node + ssh device", lr, ok, err)
	}

	// Room A (h.room) mints an invite code.
	linkA := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(linkA.Cancel)

	c := dialSSH(t, h.addr, adminB)
	out, stderr, code := runSSH(t, c, "connect --code "+linkA.Secret)
	if code != 0 {
		t.Fatalf("connect --code exit = %d, stderr %q, stdout:\n%s", code, stderr, out)
	}
	if !strings.Contains(out, roomB.ID) || !strings.Contains(out, memB.Name) {
		t.Fatalf("expected alreadyNodeScript mentioning room %q and node %q, got:\n%s", roomB.ID, memB.Name, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("expected script ending with exit 1, got:\n%s", out)
	}
	if strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("already-enrolled ssh device with --code got bootstrapper:\n%s", out)
	}
	if _, pending := linkA.Pending(); pending {
		t.Fatalf("room A invite link should not be pending after refusal")
	}
	if linkA.Done() {
		t.Fatalf("room A invite link should not be done/burned after refusal")
	}
	gotRes, ok, err := h.s.Mesh.Store.Lookup(adminBKey)
	if err != nil || !ok || gotRes.Room.ID != roomB.ID || !gotRes.IsNode() || !gotRes.IsDevice() || gotRes.Device.Kind != store.KindSSH {
		t.Fatalf("ssh device Lookup = (%+v, ok=%v, err=%v); want room %q with node + ssh device", gotRes, ok, err, roomB.ID)
	}
}

// An unknown key approved through `connect --code` (invite flow) is enrolled
// with Restricted=false (regression test: only --ticket defaults to restricted).
func TestConnectInviteCodeStaysUnrestricted(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	nodeSigner, nodeKey := mintSigner(t)
	c := dialSSH(t, h.addr, nodeSigner)
	type result struct {
		out    string
		stderr string
		code   int
	}
	done := make(chan result, 1)
	go func() {
		out, stderr, code := runSSH(t, c, "connect --code "+link.Secret)
		done <- result{out: out, stderr: stderr, code: code}
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := link.Pending(); ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("connect --code did not register a pending invite claim")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Simulate TUI approval (link.Approve calls Mesh.Enroll).
	link.Approve(func(cl pair.Claim) (string, error) {
		nd, err := h.s.Mesh.Enroll(h.room.ID, cl.Key)
		if err != nil {
			return "", err
		}
		return nd.Name, nil
	})

	res := <-done
	if res.code != 0 || res.stderr != "" || !strings.Contains(res.out, `exec "$bin" connect --relay`) {
		t.Fatalf("approved invite = (%d, stderr=%q, stdout=%q), want bootstrapScript", res.code, res.stderr, res.out)
	}
	lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || !lr.IsNode() {
		t.Fatalf("Lookup = (%+v, ok=%v, err=%v), want enrolled node", lr, ok, err)
	}
	if lr.Node.Restricted {
		t.Fatalf("invite-enrolled node Restricted = true, want false")
	}
}
