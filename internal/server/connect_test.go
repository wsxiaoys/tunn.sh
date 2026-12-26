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

// A device of a room may enroll itself as a node with `connect` and no
// invite code: stdout is the real bootstrapper and the room persists the key
// in both Devices and Nodes.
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
	_, hasDev := room.DeviceByKey(h.adminKey)
	_, hasNode := room.NodeByKey(h.adminKey)
	if !hasDev || !hasNode {
		t.Fatalf("room admin = (hasDev=%v, hasNode=%v); want device + node", hasDev, hasNode)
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

// An enrolled device running `connect` enrolls itself as a node without an
// invite code, just like any other device key.
func TestConnectEnrolledDeviceWithoutCode(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	devSigner, devKey := mintSigner(t)
	if _, err := h.s.Mesh.EnrollDevice(h.room.ID, devKey, "app-ios"); err != nil {
		t.Fatal(err)
	}
	c := dialSSH(t, h.addr, devSigner)
	out, stderr, code := runSSH(t, c, "connect")
	if code != 0 || !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("enrolled device connect = code %d, stderr %q, stdout:\n%s", code, stderr, out)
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
	claim := waitPendingClaim(t, link, "connect --code did not register a pending invite claim")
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
	nodeMem, err := h.s.Mesh.EnrollNode(roomB.ID, nodeKey, store.EnrollNodeOptions{})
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

// A device that is also enrolled as a node running `connect --code <room_A>`
// gets the same alreadyNodeScript refusal without claiming or burning room A's
// invite link.
func TestConnectSSHDeviceAlreadyNodeWithCodeRefused(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// Room B whose admin device is also enrolled as a node.
	adminB, adminBKey := mintSigner(t)
	roomB, err := h.s.Mesh.Store.CreateRoom(adminBKey)
	if err != nil {
		t.Fatal(err)
	}
	memB, err := h.s.Mesh.EnrollNode(roomB.ID, adminBKey, store.EnrollNodeOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(adminBKey); err != nil || !ok || !lr.IsNode() || !lr.IsDevice() {
		t.Fatalf("enrolled device = (%+v, %v, %v); want node + device", lr, ok, err)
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
		t.Fatalf("already-enrolled device with --code got bootstrapper:\n%s", out)
	}
	if _, pending := linkA.Pending(); pending {
		t.Fatalf("room A invite link should not be pending after refusal")
	}
	if linkA.Done() {
		t.Fatalf("room A invite link should not be done/burned after refusal")
	}
	gotRes, ok, err := h.s.Mesh.Store.Lookup(adminBKey)
	if err != nil || !ok || gotRes.Room.ID != roomB.ID || !gotRes.IsNode() || !gotRes.IsDevice() {
		t.Fatalf("device Lookup = (%+v, ok=%v, err=%v); want room %q with node + device", gotRes, ok, err, roomB.ID)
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

	_ = waitPendingClaim(t, link, "connect --code did not register a pending invite claim")

	// Simulate TUI approval (link.Approve calls Mesh.EnrollNode).
	link.Approve(func(cl pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, cl.Key, store.EnrollNodeOptions{})
		if err != nil {
			return "", err
		}
		return nd.Name, nil
	})

	res := <-done
	wantWait := "tunn.sh: waiting for approval in room " + h.room.ID + " (key " + gossh.FingerprintSHA256(nodeSigner.PublicKey()) + ")..."
	if res.code != 0 || !strings.Contains(res.stderr, wantWait) || !strings.Contains(res.out, `exec "$bin" connect --relay`) {
		t.Fatalf("approved invite = (%d, stderr=%q, stdout=%q), want bootstrapScript and stderr %q", res.code, res.stderr, res.out, wantWait)
	}
	lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || !lr.IsNode() {
		t.Fatalf("Lookup = (%+v, ok=%v, err=%v), want enrolled node", lr, ok, err)
	}
	if lr.Node.Restricted {
		t.Fatalf("invite-enrolled node Restricted = true, want false")
	}
}

func TestParseConnectArgsName(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		raw        string
		foreground bool
		shell      string
		code       string
		ticket     string
		name       string
	}{
		{`connect --name foo`, false, "", "", "", "foo"},
		{`connect --name=foo`, false, "", "", "", "foo"},
		{`connect -name foo`, false, "", "", "", "foo"},
		{`connect -name=foo`, false, "", "", "", "foo"},
		{`connect --name rig-451b92 --ticket tk_abc`, false, "", "", "tk_abc", "rig-451b92"},
		{`connect --ticket tk_abc --name=rig-451b92`, false, "", "", "tk_abc", "rig-451b92"},
		{`connect --code K7QW2-9XM4T --name my-node`, false, "", "K7QW29XM4T", "", "my-node"},
		{`connect --name my-node --code=K7QW2-9XM4T`, false, "", "K7QW29XM4T", "", "my-node"},
		{`connect --shell herdr --session default --name rig-1`, false, "herdr --session default", "", "", "rig-1"},
		{`connect --shell echo hi --name=rig-1 --foreground`, true, "echo hi", "", "", "rig-1"},
		{`connect --name " rig-1 "`, false, "", "", "", "rig-1"},
		{`connect --name ` + strings.Repeat("a", 32), false, "", "", "", strings.Repeat("a", 32)},
	} {
		o, err := parseConnectArgs(c.raw)
		if err != nil || o.foreground != c.foreground || o.shell != c.shell || o.code != c.code || o.ticket != c.ticket || o.name != c.name {
			t.Errorf("%s: got (%+v, %v), want foreground=%v shell=%q code=%q ticket=%q name=%q",
				c.raw, o, err, c.foreground, c.shell, c.code, c.ticket, c.name)
		}
	}

	for _, bad := range []string{
		`connect --name`,
		`connect -name`,
		`connect --name=`,
		`connect -name=`,
		`connect --name ""`,
		`connect --name "   "`,
		`connect --name --ticket tk_abc`,
		`connect --name -foo`,
		`connect --name=-foo`,
		`connect --name bad_name`,
		`connect --name UpperCase`,
		`connect --name trailing-`,
		`connect --name ` + strings.Repeat("a", 33),
		`connect --name foo extra`,
	} {
		if o, err := parseConnectArgs(bad); err == nil {
			t.Errorf("%s: unexpectedly accepted as %+v", bad, o)
		}
	}
}

func TestConnectInvalidNameDoesNotConsumeInviteOrTicket(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	ticket, err := h.s.mintTicketAt(h.room.ID, h.room.Rev, "", time.Now(), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	unknownSigner, unknownKey := mintSigner(t)
	c := dialSSH(t, h.addr, unknownSigner)

	// Invalid name + valid invite code: exit 2, error script, invite untouched.
	out, _, code := runSSH(t, c, "connect --name bad_name --code "+link.Secret)
	if code != 2 || !strings.Contains(out, "tunn.sh:") || !strings.HasSuffix(strings.TrimSpace(out), "exit 2") {
		t.Fatalf("invalid --name with --code = (code=%d, out=%q), want exit 2 error script", code, out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatalf("invite link was consumed on invalid --name: pending=%v done=%v", pending, link.Done())
	}

	// Invalid name + valid ticket: exit 2, error script, room rev and keys unchanged.
	out, _, code = runSSH(t, c, "connect --name BadUpper --ticket "+ticket)
	if code != 2 || !strings.Contains(out, "tunn.sh:") || !strings.HasSuffix(strings.TrimSpace(out), "exit 2") {
		t.Fatalf("invalid --name with --ticket = (code=%d, out=%q), want exit 2 error script", code, out)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(unknownKey); err != nil || ok {
		t.Fatalf("unknownKey Lookup = (ok=%v, err=%v), want not enrolled", ok, err)
	}
	roomNow, ok, err := h.s.Mesh.Store.Room(h.room.ID)
	if err != nil || !ok || roomNow.Rev != h.room.Rev || len(roomNow.Nodes) != 0 {
		t.Fatalf("room changed after invalid --name: rev=%d (want %d), nodes=%d", roomNow.Rev, h.room.Rev, len(roomNow.Nodes))
	}
}

func TestConnectTicketWithName(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// 1. Unknown key + --name rig-abc -> enrolled with exact name "rig-abc" and Restricted=true.
	reusableTicket, err := h.s.mintTicketAt(h.room.ID, 0, "", time.Now(), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	node1Signer, node1Key := mintSigner(t)
	c1 := dialSSH(t, h.addr, node1Signer)
	out, stderr, code := runSSH(t, c1, "connect --name rig-abc --ticket "+reusableTicket)
	if code != 0 || stderr != "" {
		t.Fatalf("connect --name rig-abc --ticket = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	if !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("expected bootstrapScript, got:\n%s", out)
	}
	if strings.Contains(out, "--name") {
		t.Fatalf("bootstrapScript must not forward --name:\n%s", out)
	}
	res, ok, err := h.s.Mesh.Store.Lookup(node1Key)
	if err != nil || !ok || !res.IsNode() || res.Node.Name != "rig-abc" || !res.Node.Restricted {
		t.Fatalf("node1 Lookup = (%+v, ok=%v, err=%v), want restricted node named rig-abc", res, ok, err)
	}

	// 2. Conflicting --name on the ticket door -> suffixed to rig-abc-1 and printed in bootstrapper.
	node2Signer, node2Key := mintSigner(t)
	c2 := dialSSH(t, h.addr, node2Signer)
	out, stderr, code = runSSH(t, c2, "connect --name rig-abc --ticket "+reusableTicket)
	if code != 0 || stderr != "" {
		t.Fatalf("conflicting --name with --ticket = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	if !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("expected bootstrapScript, got:\n%s", out)
	}
	if !strings.Contains(out, "# node name: rig-abc-1\n") {
		t.Fatalf("bootstrapScript missing assigned node name comment:\n%s", out)
	}
	res2, ok, err := h.s.Mesh.Store.Lookup(node2Key)
	if err != nil || !ok || !res2.IsNode() || res2.Node.Name != "rig-abc-1" || !res2.Node.Restricted {
		t.Fatalf("node2 Lookup = (%+v, ok=%v, err=%v), want restricted node named rig-abc-1", res2, ok, err)
	}

	// 3. No --name -> derived name (node-<hex>).
	node3Signer, node3Key := mintSigner(t)
	c3 := dialSSH(t, h.addr, node3Signer)
	out, stderr, code = runSSH(t, c3, "connect --ticket "+reusableTicket)
	if code != 0 || stderr != "" || !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("connect --ticket (no name) = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	res3, ok, err := h.s.Mesh.Store.Lookup(node3Key)
	if err != nil || !ok || !res3.IsNode() || !strings.HasPrefix(res3.Node.Name, "node-") {
		t.Fatalf("node3 Lookup = (%+v, ok=%v, err=%v), want node-<hex>", res3, ok, err)
	}
}

func TestConnectCodeWithName(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// 1. Invite code with --name sets claim.Label and enrolls with that name.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	nodeSigner, nodeKey := mintSigner(t)
	type result struct {
		out, stderr string
		code        int
	}
	done := make(chan result, 1)
	c := dialSSH(t, h.addr, nodeSigner)
	go func() {
		out, stderr, code := runSSH(t, c, "connect --code "+link.Secret+" --name rig-code")
		done <- result{out: out, stderr: stderr, code: code}
	}()

	claim := waitPendingClaim(t, link, "connect --code --name did not register pending claim")
	if claim.Label != "rig-code" || claim.Key != nodeKey {
		t.Fatalf("claim = %+v, want Label=rig-code Key=%q", claim, nodeKey)
	}

	// Mirror TUI approve callback.
	if err := link.Approve(func(c pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, c.Key, store.EnrollNodeOptions{Name: c.Label})
		return nd.Name, err
	}); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	res := <-done
	wantWait := "tunn.sh: waiting for approval in room " + h.room.ID + " (key " + gossh.FingerprintSHA256(nodeSigner.PublicKey()) + ")..."
	if res.code != 0 || !strings.Contains(res.stderr, wantWait) || !strings.Contains(res.out, `exec "$bin" connect --relay`) {
		t.Fatalf("approved connect --code --name = %+v, want stderr %q", res, wantWait)
	}
	lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || !lr.IsNode() || lr.Node.Name != "rig-code" {
		t.Fatalf("Lookup = (%+v, ok=%v, err=%v), want node named rig-code", lr, ok, err)
	}

	// 2. Conflicting name on invite approval returns readable error and does not enroll.
	link2 := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link2.Cancel)
	node2Signer, node2Key := mintSigner(t)
	done2 := make(chan result, 1)
	c2 := dialSSH(t, h.addr, node2Signer)
	go func() {
		out, stderr, code := runSSH(t, c2, "connect --code "+link2.Secret+" --name rig-code")
		done2 <- result{out: out, stderr: stderr, code: code}
	}()

	_ = waitPendingClaim(t, link2, "second connect --code --name did not register pending claim")
	if err := link2.Approve(func(c pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, c.Key, store.EnrollNodeOptions{Name: c.Label})
		return nd.Name, err
	}); err == nil {
		t.Fatal("Approve with conflicting name unexpectedly succeeded")
	}

	res2 := <-done2
	if res2.code != 0 || !strings.Contains(res2.out, "already used in this room") || !strings.HasSuffix(strings.TrimSpace(res2.out), "exit 1") {
		t.Fatalf("conflicting invite = %+v, want readable conflict script", res2)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(node2Key); err != nil || ok {
		t.Fatalf("node2 Lookup = (ok=%v, err=%v), want not enrolled", ok, err)
	}
}

func TestConnectAlreadyNodeRenameAndConflicts(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	nodeSigner, nodeKey := mintSigner(t)
	nd, err := h.s.Mesh.EnrollNode(h.room.ID, nodeKey, store.EnrollNodeOptions{Name: "rig-old"})
	if err != nil {
		t.Fatal(err)
	}
	if nd.Name != "rig-old" {
		t.Fatalf("enrolled name = %q, want rig-old", nd.Name)
	}
	// Another node to test name conflict.
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, testKey(t), store.EnrollNodeOptions{Name: "taken-name"}); err != nil {
		t.Fatal(err)
	}

	c := dialSSH(t, h.addr, nodeSigner)

	// 1. Different --name renames the node and returns bootstrapScript.
	out, stderr, code := runSSH(t, c, "connect --name rig-new")
	if code != 0 || stderr != "" || !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("rename connect = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	if strings.Contains(out, "--name") {
		t.Fatalf("bootstrapScript must not forward --name:\n%s", out)
	}
	lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || !lr.IsNode() || lr.Node.Name != "rig-new" {
		t.Fatalf("after rename Lookup = (%+v, ok=%v, err=%v), want rig-new", lr, ok, err)
	}
	revAfterRename := lr.Room.Rev

	// 2. Same --name is a no-op (name and rev unchanged, returns bootstrapScript).
	out, stderr, code = runSSH(t, c, "connect --name rig-new")
	if code != 0 || stderr != "" || !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("same-name connect = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	lr, ok, err = h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || lr.Node.Name != "rig-new" || lr.Room.Rev != revAfterRename {
		t.Fatalf("after same-name Lookup = (name=%q rev=%d), want (rig-new, rev=%d)", lr.Node.Name, lr.Room.Rev, revAfterRename)
	}

	// 3. Conflicting --name fails with exit 1, prints error, no bootstrapScript, name unchanged.
	out, _, code = runSSH(t, c, "connect --name taken-name")
	if code != 1 || !strings.Contains(out, "tunn.sh:") || strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("conflicting rename = (code=%d, out=%q), want exit 1 error without bootstrap", code, out)
	}
	lr, ok, err = h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || lr.Node.Name != "rig-new" {
		t.Fatalf("after conflict Lookup = (%+v, ok=%v, err=%v), want rig-new unchanged", lr, ok, err)
	}

	// 4. Already-node with --code / --ticket and --name is still refused without consuming or renaming.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	out, _, code = runSSH(t, c, "connect --code "+link.Secret+" --name rig-other")
	if code != 0 || !strings.Contains(out, h.room.ID) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-node --code --name = (code=%d, out=%q), want alreadyNodeScript", code, out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatalf("invite link consumed on already-node refusal: pending=%v done=%v", pending, link.Done())
	}
	ticket, err := h.s.mintTicketAt(h.room.ID, revAfterRename, "", time.Now(), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	out, _, code = runSSH(t, c, "connect --ticket "+ticket+" --name rig-other")
	if code != 0 || !strings.Contains(out, h.room.ID) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-node --ticket --name = (code=%d, out=%q), want alreadyNodeScript", code, out)
	}
	lr, ok, err = h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || lr.Node.Name != "rig-new" || lr.Room.Rev != revAfterRename {
		t.Fatalf("after already-node refusals Lookup = (name=%q rev=%d), want (rig-new, %d)", lr.Node.Name, lr.Room.Rev, revAfterRename)
	}

	// 5. Unknown key with --name and no join still gets plain denial.
	unknown, unknownKey := mintSigner(t)
	cu := dialSSH(t, h.addr, unknown)
	out, _, code = runSSH(t, cu, "connect --name rig-unknown")
	if code != 0 || !strings.Contains(out, "not authorized as a node") {
		t.Fatalf("unknown key --name = (code=%d, out=%q), want denial script", code, out)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(unknownKey); err != nil || ok {
		t.Fatalf("unknown key unexpectedly enrolled")
	}
}

func TestConnectSSHDeviceSelfEnrollWithName(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// Add another node to test conflict.
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, testKey(t), store.EnrollNodeOptions{Name: "other-box"}); err != nil {
		t.Fatal(err)
	}

	c := dialSSH(t, h.addr, h.adminSigner)

	// Conflicting name fails with exit 1 and does not enroll.
	out, _, code := runSSH(t, c, "connect --name other-box")
	if code != 1 || !strings.Contains(out, "tunn.sh:") || strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("device self-enroll conflict = (code=%d, out=%q), want exit 1 error", code, out)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || lr.IsNode() {
		t.Fatalf("after conflict admin Lookup = (%+v, ok=%v, err=%v), want IsNode=false", lr, ok, err)
	}

	// Free name enrolls with that exact node name.
	out, stderr, code := runSSH(t, c, "connect --name my-box")
	if code != 0 || stderr != "" || !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("device self-enroll --name = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey)
	if err != nil || !ok || !lr.IsNode() || lr.Node.Name != "my-box" {
		t.Fatalf("after self-enroll Lookup = (%+v, ok=%v, err=%v), want node named my-box", lr, ok, err)
	}
}

// A room-owner SSH device that self-enrolled as a node with --name <chosen>
// gets the chosen node name (not the stale device name) in the already-node
// refusal script when it later runs `connect --code`.
func TestConnectSSHDeviceAlreadyNodeRefusalShowsNodeName(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	before, ok, err := h.s.Mesh.Store.Lookup(h.adminKey)
	if err != nil || !ok || !before.IsDevice() {
		t.Fatalf("initial admin Lookup = (%+v, ok=%v, err=%v), want ssh device", before, ok, err)
	}
	devName := before.Device.Name
	chosenName := "custom-node"
	if devName == chosenName {
		t.Fatalf("unexpected collision with device default name %q", devName)
	}

	c := dialSSH(t, h.addr, h.adminSigner)

	// Self-enroll with an explicit node name different from the device name.
	out, stderr, code := runSSH(t, c, "connect --name "+chosenName)
	if code != 0 || stderr != "" || !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("device self-enroll --name = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey)
	if err != nil || !ok || !lr.IsNode() || lr.Node.Name != chosenName {
		t.Fatalf("after self-enroll Lookup = (%+v, ok=%v, err=%v), want node named %q", lr, ok, err, chosenName)
	}

	// Running `connect --code` must refuse and display the node name, not the device name.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	out, stderr, code = runSSH(t, c, "connect --code "+link.Secret)
	if code != 0 || stderr != "" {
		t.Fatalf("connect --code exit = %d, stderr %q, stdout:\n%s", code, stderr, out)
	}
	if !strings.Contains(out, h.room.ID) || !strings.Contains(out, chosenName) {
		t.Fatalf("alreadyNodeScript missing room %q or node name %q:\n%s", h.room.ID, chosenName, out)
	}
	if strings.Contains(out, devName) {
		t.Fatalf("alreadyNodeScript leaked stale device name %q instead of node name %q:\n%s", devName, chosenName, out)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("expected script ending with exit 1, got:\n%s", out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatalf("invite link should be untouched after refusal: pending=%v done=%v", pending, link.Done())
	}
}

func waitPendingClaim(t *testing.T, link *pair.Link, desc string) pair.Claim {
	t.Helper()
	if claim, ok := link.Pending(); ok {
		return claim
	}
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if claim, ok := link.Pending(); ok {
				return claim
			}
		case <-deadline.C:
			t.Fatal(desc)
		}
	}
}

func TestParseConnectArgsPS1AndPersist(t *testing.T) {
	t.Parallel()
	opts, err := parseConnectArgs("connect --ps1 --system --foreground --shell pwsh --name win-box")
	if err != nil {
		t.Fatalf("parseConnectArgs: %v", err)
	}
	if !opts.ps1 || !opts.system || opts.session || !opts.foreground || opts.shell != "pwsh" || opts.name != "win-box" {
		t.Fatalf("unexpected opts: %+v", opts)
	}

	opts, err = parseConnectArgs("connect --ps1 --session --shell 'pwsh -NoLogo'")
	if err != nil {
		t.Fatalf("parseConnectArgs session: %v", err)
	}
	if !opts.ps1 || opts.system || !opts.session || opts.shell != "pwsh -NoLogo" {
		t.Fatalf("unexpected session opts: %+v", opts)
	}

	if _, err := parseConnectArgs("connect --ps1 --system --session"); err == nil || !strings.Contains(err.Error(), "cannot be used together") {
		t.Fatalf("expected mutual-exclusion error, got %v", err)
	}
}

func newConnectPS1Harness(t *testing.T) *connectHarness {
	t.Helper()
	dir := t.TempDir()
	clientsDir := filepath.Join(dir, "clients")
	if err := os.MkdirAll(clientsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"tunn-windows-amd64.exe", "tunn-windows-arm64.exe"} {
		if err := os.WriteFile(filepath.Join(clientsDir, name), []byte("fake-"+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	s := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ClientsDir:  clientsDir,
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

func TestConnectPS1BootstrapAndFlags(t *testing.T) {
	t.Parallel()
	h := newConnectPS1Harness(t)
	c := dialSSH(t, h.addr, h.adminSigner)

	// Default connect --ps1 with --name and --system
	out, stderr, code := runSSH(t, c, "connect --ps1 --system --name win-dev --shell pwsh")
	if code != 0 || stderr != "" {
		t.Fatalf("connect --ps1: code=%d stderr=%q out=\n%s", code, stderr, out)
	}
	for _, want := range []string{
		"# tunn.sh bootstrapper (PowerShell)",
		"& {",
		"$ErrorActionPreference = 'Stop'",
		"Join-Path $env:USERPROFILE '.cache\\tunn.sh'",
		"windows/amd64",
		"windows/arm64",
		"& $bin connect --relay",
		"--shell 'pwsh'",
		"--system",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("PS1 bootstrapper missing %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "#!/bin/sh") || strings.Contains(out, "--name") || strings.Contains(out, "--session") {
		t.Errorf("PS1 bootstrapper contains unexpected text:\n%s", out)
	}
	lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey)
	if err != nil || !ok || !lr.IsNode() || lr.Node.Name != "win-dev" {
		t.Fatalf("Lookup = (%+v, ok=%v, err=%v), want node win-dev", lr, ok, err)
	}

	// Foreground + session forwarding
	out, stderr, code = runSSH(t, c, "connect --ps1 --foreground --session")
	if code != 0 || stderr != "" {
		t.Fatalf("connect --ps1 --foreground --session: code=%d stderr=%q", code, stderr)
	}
	if !strings.Contains(out, "--foreground") || !strings.Contains(out, "--session") {
		t.Errorf("expected --foreground and --session in output:\n%s", out)
	}

	// Mutually exclusive --system and --session returns exit 2 with PowerShell error line
	out, _, code = runSSH(t, c, "connect --ps1 --system --session")
	if code != 2 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "cannot be used together") {
		t.Fatalf("mutually exclusive flags = code %d, out=%q", code, out)
	}
}

func TestConnectPS1ErrorScriptsAndFlows(t *testing.T) {
	t.Parallel()
	h := newConnectPS1Harness(t)

	// Unknown key -> deniedScriptPS1
	unknown, _ := mintSigner(t)
	uc := dialSSH(t, h.addr, unknown)
	out, _, code := runSSH(t, uc, "connect --ps1")
	if code != 0 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "connect --ps1 --code") {
		t.Fatalf("denied PS1 = code %d, out:\n%s", code, out)
	}

	// Bad invite code -> inviteErrorScriptPS1
	out, _, code = runSSH(t, uc, "connect --ps1 --code BADCODE")
	if code != 0 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "connect --ps1 --code") {
		t.Fatalf("bad invite PS1 = code %d, out:\n%s", code, out)
	}

	// Bad ticket -> inviteErrorScriptPS1
	out, _, code = runSSH(t, uc, "connect --ps1 --ticket invalid-ticket")
	if code != 0 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "this ticket is invalid") {
		t.Fatalf("bad ticket PS1 = code %d, out:\n%s", code, out)
	}

	// Already-enrolled node passing --code -> alreadyNodeScriptPS1
	adminC := dialSSH(t, h.addr, h.adminSigner)
	if _, _, code := runSSH(t, adminC, "connect --ps1 --name box1"); code != 0 {
		t.Fatalf("enroll failed: code=%d", code)
	}
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	out, _, code = runSSH(t, adminC, "connect --ps1 --code "+link.Secret)
	if code != 0 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "box1") || !strings.Contains(out, "connect --ps1 | Out-String | iex") {
		t.Fatalf("alreadyNode PS1 = code %d, out:\n%s", code, out)
	}

	// Server with no Windows binaries -> noClientScriptPS1
	noWinDir := t.TempDir()
	noWinClients := filepath.Join(noWinDir, "clients")
	if err := os.MkdirAll(noWinClients, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(noWinClients, "tunn-linux-amd64"), []byte("fake-linux"), 0o755); err != nil {
		t.Fatal(err)
	}
	sNoWin := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(noWinDir, "host_ed25519"),
		RoomsDir:    filepath.Join(noWinDir, "rooms"),
		ClientsDir:  noWinClients,
	})
	lnNoWin := listenSSHTest(t, sNoWin, false)
	noWinSigner, noWinKey := mintSigner(t)
	if _, err := sNoWin.Mesh.Store.CreateRoom(noWinKey); err != nil {
		t.Fatal(err)
	}
	nc := dialSSH(t, lnNoWin.Addr().String(), noWinSigner)
	out, _, code = runSSH(t, nc, "connect --ps1")
	if code != 0 || !strings.Contains(out, "no Windows tunn client binary") {
		t.Fatalf("no Windows client PS1 = code %d, out:\n%s", code, out)
	}
}
