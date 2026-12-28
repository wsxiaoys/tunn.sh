package server

import (
	"fmt"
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
	room := mustCreateRoom(t, s, adminKey)
	return &connectHarness{t: t, s: s, addr: ln.Addr().String(), room: room, adminSigner: adminSigner, adminKey: adminKey}
}

func newConnectPS1Harness(t *testing.T) *connectHarness {
	t.Helper()
	dir := t.TempDir()
	clientsDir := writeFakeClients(t, map[string][]byte{
		"tunn-windows-amd64.exe": []byte("fake-tunn-windows-amd64.exe"),
		"tunn-windows-arm64.exe": []byte("fake-tunn-windows-arm64.exe"),
	})
	s := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ClientsDir:  clientsDir,
	})
	ln := listenSSHTest(t, s, false)
	adminSigner, adminKey := mintSigner(t)
	room := mustCreateRoom(t, s, adminKey)
	return &connectHarness{t: t, s: s, addr: ln.Addr().String(), room: room, adminSigner: adminSigner, adminKey: adminKey}
}

func waitPendingClaim(t *testing.T, link *pair.Link, desc string) pair.Claim {
	t.Helper()
	var claim pair.Claim
	waitForTimeout(t, desc, 5*time.Second, func() bool {
		c, ok := link.Pending()
		if ok {
			claim = c
		}
		return ok
	})
	return claim
}

func TestParseConnectArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw  string
		want connectOpts
	}{
		{`connect`, connectOpts{}},
		{`connect --foreground`, connectOpts{foreground: true}},
		{`connect --shell herdr --session default`, connectOpts{shell: "herdr --session default"}},
		{`connect --foreground --shell herdr`, connectOpts{foreground: true, shell: "herdr"}},
		{`connect --shell herdr --foreground`, connectOpts{foreground: true, shell: "herdr"}},
		{`connect --shell 'herdr --session "a b" $X'`, connectOpts{shell: `herdr --session "a b" $X`}},
		{`connect --shell=zellij`, connectOpts{shell: "zellij"}},
		{`connect --shell echo 'a b' "it's" $((1+1)) --foreground`, connectOpts{foreground: true, shell: `echo 'a b' "it's" $((1+1))`}},
		{`connect --shell echo CUSTOM $((20+1))`, connectOpts{shell: `echo CUSTOM $((20+1))`}},
		{`connect --code K7QW2-9XM4T`, connectOpts{code: "K7QW29XM4T"}},
		{`connect --code k7qw2-9xm4t --foreground`, connectOpts{foreground: true, code: "K7QW29XM4T"}},
		{`connect --code=K7QW2-9XM4T`, connectOpts{code: "K7QW29XM4T"}},
		{`connect --shell herdr --code K7QW2-9XM4T`, connectOpts{shell: "herdr", code: "K7QW29XM4T"}},
		{`connect --name foo`, connectOpts{name: "foo"}},
		{`connect --name=foo`, connectOpts{name: "foo"}},
		{`connect -name foo`, connectOpts{name: "foo"}},
		{`connect -name=foo`, connectOpts{name: "foo"}},
		{`connect --name rig-451b92 --ticket tk_abc`, connectOpts{ticket: "tk_abc", name: "rig-451b92"}},
		{`connect --ticket tk_abc --name=rig-451b92`, connectOpts{ticket: "tk_abc", name: "rig-451b92"}},
		{`connect --code K7QW2-9XM4T --name my-node`, connectOpts{code: "K7QW29XM4T", name: "my-node"}},
		{`connect --name my-node --code=K7QW2-9XM4T`, connectOpts{code: "K7QW29XM4T", name: "my-node"}},
		{`connect --shell herdr --session default --name rig-1`, connectOpts{shell: "herdr --session default", name: "rig-1"}},
		{`connect --shell echo hi --name=rig-1 --foreground`, connectOpts{foreground: true, shell: "echo hi", name: "rig-1"}},
		{`connect --name " rig-1 "`, connectOpts{name: "rig-1"}},
		{`connect --name ` + strings.Repeat("a", 32), connectOpts{name: strings.Repeat("a", 32)}},
		{`connect --ps1 --system --foreground --shell pwsh --name win-box`, connectOpts{ps1: true, system: true, foreground: true, shell: "pwsh", name: "win-box"}},
		{`connect --ps1 --session --shell 'pwsh -NoLogo'`, connectOpts{ps1: true, session: true, shell: "pwsh -NoLogo"}},
	} {
		o, err := parseConnectArgs(tc.raw)
		if err != nil || o != tc.want {
			t.Errorf("%s: got (%+v, %v), want %+v", tc.raw, o, err, tc.want)
		}
	}

	for _, bad := range []string{
		`connect --shell`, `connect --nope`, `connect --daemon`, `connect --no-daemon`,
		`connect --shell --no-daemon`, `connect --shell 'x`, `connect --code`,
		`connect --name`, `connect -name`, `connect --name=`, `connect -name=`,
		`connect --name ""`, `connect --name "   "`, `connect --name --ticket tk_abc`,
		`connect --name -foo`, `connect --name=-foo`, `connect --name bad_name`,
		`connect --name UpperCase`, `connect --name trailing-`,
		`connect --name ` + strings.Repeat("a", 33), `connect --name foo extra`,
		`connect --ps1 --system --session`,
	} {
		if o, err := parseConnectArgs(bad); err == nil {
			t.Errorf("%s: unexpectedly accepted as %+v", bad, o)
		}
	}
}

func TestConnectWithoutCode(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// 1. Room creator device self-enrolls as a node without a code.
	out := mustRunSSH(t, dialSSH(t, h.addr, h.adminSigner), "connect")
	if !strings.Contains(out, `exec "$bin" connect --relay`) || strings.Contains(out, "not authorized as a node") {
		t.Fatalf("admin connect unexpected:\n%s", out)
	}
	room, ok, err := h.s.Mesh.Store.Room(h.room.ID)
	if err != nil || !ok {
		t.Fatalf("Store.Room: (%v, %v)", ok, err)
	}
	if _, hasDev := room.DeviceByKey(h.adminKey); !hasDev {
		t.Fatal("admin lost device entry")
	}
	if _, hasNode := room.NodeByKey(h.adminKey); !hasNode {
		t.Fatal("admin not enrolled as node")
	}

	// 2. Enrolled device self-enrolls without a code.
	devSigner, devKey := mintSigner(t)
	mustEnrollDevice(t, h.s, h.room.ID, devKey, "app-ios")
	if out := mustRunSSH(t, dialSSH(t, h.addr, devSigner), "connect"); !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("enrolled device connect unexpected:\n%s", out)
	}

	// 3. Unknown key without a code is refused with denial script and stays unenrolled.
	unknown, unknownKey := mintSigner(t)
	out, _, code := runSSH(t, dialSSH(t, h.addr, unknown), "connect")
	if code != 0 || !strings.Contains(out, "not authorized as a node") || strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("unknown key connect = (%d, %q)", code, out)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(unknownKey); err != nil || ok {
		t.Fatalf("unknown key Lookup = (%v, %v), want false", ok, err)
	}
}

func TestConnectSSHDeviceWithCodeUsesInvite(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	type result struct {
		out, stderr string
		code        int
	}
	done := make(chan result, 1)
	c := dialSSH(t, h.addr, h.adminSigner)
	go func() {
		out, stderr, code := runSSH(t, c, "connect --code "+link.Secret)
		done <- result{out, stderr, code}
	}()

	claim := waitPendingClaim(t, link, "connect --code did not register pending claim")
	if claim.Key != h.adminKey {
		t.Fatalf("claim key = %q, want %q", claim.Key, h.adminKey)
	}
	if res, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || res.IsNode() {
		t.Fatalf("while pending, Lookup = (%+v, %v, %v); want IsNode=false", res, ok, err)
	}

	link.Deny()
	res := <-done
	if res.code != 0 || !strings.Contains(res.out, "the invite was denied") {
		t.Fatalf("denied invite = %+v", res)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || lr.IsNode() {
		t.Fatalf("after deny, Lookup = (%+v, %v, %v); want IsNode=false", lr, ok, err)
	}
}

func TestConnectAlreadyNodeWithCodeRefused(t *testing.T) {
	t.Parallel()
	for _, dualKey := range []bool{false, true} {
		name := "node_only"
		if dualKey {
			name = "device_and_node"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newConnectHarness(t)
			memberSigner, memberKey := mintSigner(t)
			var roomB store.Room
			if dualKey {
				roomB = mustCreateRoom(t, h.s, memberKey)
			} else {
				roomB = mustCreateRoom(t, h.s, testKey(t))
			}
			memB, err := h.s.Mesh.EnrollNode(roomB.ID, memberKey, store.EnrollNodeOptions{})
			if err != nil {
				t.Fatal(err)
			}
			if lr, ok, err := h.s.Mesh.Store.Lookup(memberKey); err != nil || !ok || !lr.IsNode() || lr.IsDevice() != dualKey {
				t.Fatalf("enrolled lookup = (%+v, %v, %v)", lr, ok, err)
			}

			linkA := h.s.Pair.Create(h.room.ID, pair.KindNode)
			t.Cleanup(linkA.Cancel)
			c := dialSSH(t, h.addr, memberSigner)
			out, stderr, code := runSSH(t, c, "connect --code "+linkA.Secret)
			if code != 0 || !strings.Contains(out, roomB.ID) || !strings.Contains(out, memB.Name) ||
				!strings.HasSuffix(strings.TrimSpace(out), "exit 1") || strings.Contains(out, `exec "$bin" connect --relay`) {
				t.Fatalf("connect --code = (%d, stderr=%q, out=%q)", code, stderr, out)
			}
			if _, pending := linkA.Pending(); pending || linkA.Done() {
				t.Fatalf("invite link should be untouched: pending=%v done=%v", pending, linkA.Done())
			}
			if gotRes, ok, err := h.s.Mesh.Store.Lookup(memberKey); err != nil || !ok || gotRes.Room.ID != roomB.ID || !gotRes.IsNode() || gotRes.IsDevice() != dualKey {
				t.Fatalf("member Lookup changed: (%+v, %v, %v)", gotRes, ok, err)
			}

			// Without --code, already-enrolled node still gets bootstrapper.
			if out := mustRunSSH(t, c, "connect"); !strings.Contains(out, `exec "$bin" connect --relay`) {
				t.Fatalf("connect (no code) = %q, want bootstrapper", out)
			}
		})
	}
}

func TestConnectInviteCodeStaysUnrestrictedAndWaitFeedback(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// Invalid code must NOT emit "waiting for approval".
	unknownSigner, _ := mintSigner(t)
	if out, stderr, code := runSSH(t, dialSSH(t, h.addr, unknownSigner), "connect --code 00000-00000"); code != 0 || !strings.Contains(out, "invalid, expired or already used") || strings.Contains(stderr, "waiting for approval") {
		t.Fatalf("invalid invite = (%d, stderr=%q, out=%q)", code, stderr, out)
	}

	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	nodeSigner, nodeKey := mintSigner(t)
	c := dialSSH(t, h.addr, nodeSigner)
	type result struct {
		out, stderr string
		code        int
	}
	done := make(chan result, 1)
	go func() {
		out, stderr, code := runSSH(t, c, "connect --code "+pair.GroupCode(link.Secret))
		done <- result{out, stderr, code}
	}()

	_ = waitPendingClaim(t, link, "connect --code did not register pending claim")
	if err := link.Approve(func(cl pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, cl.Key, store.EnrollNodeOptions{})
		return nd.Name, err
	}); err != nil {
		t.Fatal(err)
	}

	res := <-done
	wantWait := fmt.Sprintf("tunn.sh: waiting for approval in room %s (key %s)...\n", h.room.ID, gossh.FingerprintSHA256(nodeSigner.PublicKey()))
	if res.code != 0 || res.stderr != wantWait || !strings.HasPrefix(res.out, "#!/bin/sh\n") || !strings.Contains(res.out, `exec "$bin" connect --relay`) {
		t.Fatalf("approved invite = (%d, stderr=%q, out=%q), want stderr=%q", res.code, res.stderr, res.out, wantWait)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey); err != nil || !ok || !lr.IsNode() || lr.Node.Restricted {
		t.Fatalf("Lookup = (%+v, %v, %v), want unrestricted node", lr, ok, err)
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

	if out, _, code := runSSH(t, c, "connect --name bad_name --code "+link.Secret); code != 2 || !strings.Contains(out, "tunn.sh:") || !strings.HasSuffix(strings.TrimSpace(out), "exit 2") {
		t.Fatalf("invalid --name --code = (%d, %q)", code, out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatalf("invite consumed on invalid --name")
	}
	if out, _, code := runSSH(t, c, "connect --name BadUpper --ticket "+ticket); code != 2 || !strings.Contains(out, "tunn.sh:") || !strings.HasSuffix(strings.TrimSpace(out), "exit 2") {
		t.Fatalf("invalid --name --ticket = (%d, %q)", code, out)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(unknownKey); err != nil || ok {
		t.Fatalf("unknownKey unexpectedly enrolled")
	}
	if roomNow, ok, err := h.s.Mesh.Store.Room(h.room.ID); err != nil || !ok || roomNow.Rev != h.room.Rev || len(roomNow.Nodes) != 0 {
		t.Fatalf("room changed after invalid --name: rev=%d nodes=%d", roomNow.Rev, len(roomNow.Nodes))
	}
}

func TestConnectTicketWithName(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)
	reusableTicket, err := h.s.mintTicketAt(h.room.ID, 0, "", time.Now(), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Exact --name -> restricted rig-abc.
	n1, k1 := mintSigner(t)
	out := mustRunSSH(t, dialSSH(t, h.addr, n1), "connect --name rig-abc --ticket "+reusableTicket)
	if !strings.Contains(out, `exec "$bin" connect --relay`) || strings.Contains(out, "--name") {
		t.Fatalf("node1 bootstrap unexpected:\n%s", out)
	}
	if res, ok, err := h.s.Mesh.Store.Lookup(k1); err != nil || !ok || !res.IsNode() || res.Node.Name != "rig-abc" || !res.Node.Restricted {
		t.Fatalf("node1 Lookup = (%+v, %v, %v)", res, ok, err)
	}

	// 2. Conflicting --name -> suffixed rig-abc-1 and printed in bootstrapper.
	n2, k2 := mintSigner(t)
	out = mustRunSSH(t, dialSSH(t, h.addr, n2), "connect --name rig-abc --ticket "+reusableTicket)
	assertContainsAll(t, "node2 bootstrap", out, `exec "$bin" connect --relay`, "# node name: rig-abc-1\n")
	if res, ok, err := h.s.Mesh.Store.Lookup(k2); err != nil || !ok || !res.IsNode() || res.Node.Name != "rig-abc-1" || !res.Node.Restricted {
		t.Fatalf("node2 Lookup = (%+v, %v, %v)", res, ok, err)
	}

	// 3. No --name -> derived node-<hex>.
	n3, k3 := mintSigner(t)
	out = mustRunSSH(t, dialSSH(t, h.addr, n3), "connect --ticket "+reusableTicket)
	if !strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("node3 bootstrap missing exec")
	}
	if res, ok, err := h.s.Mesh.Store.Lookup(k3); err != nil || !ok || !res.IsNode() || !strings.HasPrefix(res.Node.Name, "node-") {
		t.Fatalf("node3 Lookup = (%+v, %v, %v)", res, ok, err)
	}
}

func TestConnectCodeWithName(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)
	type result struct {
		out, stderr string
		code        int
	}
	enrollFn := func(c pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, c.Key, store.EnrollNodeOptions{Name: c.Label})
		return nd.Name, err
	}

	// 1. Free name succeeds.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	nodeSigner, nodeKey := mintSigner(t)
	done := make(chan result, 1)
	go func() {
		o, e, cd := runSSH(t, dialSSH(t, h.addr, nodeSigner), "connect --code "+link.Secret+" --name rig-code")
		done <- result{o, e, cd}
	}()
	claim := waitPendingClaim(t, link, "connect --code --name pending claim")
	if claim.Label != "rig-code" || claim.Key != nodeKey {
		t.Fatalf("claim = %+v", claim)
	}
	if err := link.Approve(enrollFn); err != nil {
		t.Fatal(err)
	}
	res := <-done
	wantWait := "tunn.sh: waiting for approval in room " + h.room.ID + " (key " + gossh.FingerprintSHA256(nodeSigner.PublicKey()) + ")..."
	if res.code != 0 || !strings.Contains(res.stderr, wantWait) || !strings.Contains(res.out, `exec "$bin" connect --relay`) {
		t.Fatalf("approved = %+v", res)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey); err != nil || !ok || !lr.IsNode() || lr.Node.Name != "rig-code" {
		t.Fatalf("Lookup = (%+v, %v, %v)", lr, ok, err)
	}

	// 2. Conflicting name returns readable error and does not enroll.
	link2 := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link2.Cancel)
	node2Signer, node2Key := mintSigner(t)
	done2 := make(chan result, 1)
	go func() {
		o, e, cd := runSSH(t, dialSSH(t, h.addr, node2Signer), "connect --code "+link2.Secret+" --name rig-code")
		done2 <- result{o, e, cd}
	}()
	_ = waitPendingClaim(t, link2, "second connect --code --name pending claim")
	if err := link2.Approve(enrollFn); err == nil {
		t.Fatal("Approve with conflicting name succeeded")
	}
	if res2 := <-done2; res2.code != 0 || !strings.Contains(res2.out, "already used in this room") || !strings.HasSuffix(strings.TrimSpace(res2.out), "exit 1") {
		t.Fatalf("conflicting invite = %+v", res2)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(node2Key); err != nil || ok {
		t.Fatalf("node2 unexpectedly enrolled")
	}
}

func TestConnectRenameSelfEnrollAndNodeNameRefusal(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	nodeSigner, nodeKey := mintSigner(t)
	if nd, err := h.s.Mesh.EnrollNode(h.room.ID, nodeKey, store.EnrollNodeOptions{Name: "rig-old"}); err != nil || nd.Name != "rig-old" {
		t.Fatalf("EnrollNode = (%+v, %v)", nd, err)
	}
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, testKey(t), store.EnrollNodeOptions{Name: "taken-name"}); err != nil {
		t.Fatal(err)
	}
	c := dialSSH(t, h.addr, nodeSigner)

	// 1. Rename -> rig-new.
	out := mustRunSSH(t, c, "connect --name rig-new")
	if !strings.Contains(out, `exec "$bin" connect --relay`) || strings.Contains(out, "--name") {
		t.Fatalf("rename connect unexpected:\n%s", out)
	}
	lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey)
	if err != nil || !ok || lr.Node.Name != "rig-new" {
		t.Fatalf("after rename Lookup = (%+v, %v, %v)", lr, ok, err)
	}
	rev := lr.Room.Rev

	// 2. Same --name is a no-op (rev unchanged).
	mustRunSSH(t, c, "connect --name rig-new")
	if lr, _, _ = h.s.Mesh.Store.Lookup(nodeKey); lr.Node.Name != "rig-new" || lr.Room.Rev != rev {
		t.Fatalf("same-name changed node/rev: %s %d != %d", lr.Node.Name, lr.Room.Rev, rev)
	}

	// 3. Conflicting --name fails exit 1 without bootstrapper.
	if out, _, code := runSSH(t, c, "connect --name taken-name"); code != 1 || !strings.Contains(out, "tunn.sh:") || strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("conflict rename = (%d, %q)", code, out)
	}

	// 4. Already-node with --code/--ticket and --name refused without consuming or renaming.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	if out, _, code := runSSH(t, c, "connect --code "+link.Secret+" --name rig-other"); code != 0 || !strings.Contains(out, h.room.ID) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-node --code --name = (%d, %q)", code, out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatal("invite consumed on already-node refusal")
	}
	ticket, err := h.s.mintTicketAt(h.room.ID, rev, "", time.Now(), 5*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if out, _, code := runSSH(t, c, "connect --ticket "+ticket+" --name rig-other"); code != 0 || !strings.Contains(out, h.room.ID) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-node --ticket --name = (%d, %q)", code, out)
	}
	if lr, _, _ = h.s.Mesh.Store.Lookup(nodeKey); lr.Node.Name != "rig-new" || lr.Room.Rev != rev {
		t.Fatalf("already-node refusals mutated node/rev")
	}

	// 5. Unknown key with --name gets plain denial.
	unknown, unknownKey := mintSigner(t)
	if out, _, code := runSSH(t, dialSSH(t, h.addr, unknown), "connect --name rig-unknown"); code != 0 || !strings.Contains(out, "not authorized as a node") {
		t.Fatalf("unknown --name = (%d, %q)", code, out)
	}
	if _, ok, _ := h.s.Mesh.Store.Lookup(unknownKey); ok {
		t.Fatal("unknown key enrolled")
	}

	// 6. Device self-enroll with conflicting name fails; free name enrolls and shows chosen node name (not device name) in already-node refusal.
	before, _, _ := h.s.Mesh.Store.Lookup(h.adminKey)
	devName := before.Device.Name
	adminC := dialSSH(t, h.addr, h.adminSigner)
	if out, _, code := runSSH(t, adminC, "connect --name taken-name"); code != 1 || !strings.Contains(out, "tunn.sh:") || strings.Contains(out, `exec "$bin" connect --relay`) {
		t.Fatalf("device self-enroll conflict = (%d, %q)", code, out)
	}
	if lr, _, _ := h.s.Mesh.Store.Lookup(h.adminKey); lr.IsNode() {
		t.Fatal("admin enrolled despite conflict")
	}
	mustRunSSH(t, adminC, "connect --name custom-node")
	if lr, ok, _ := h.s.Mesh.Store.Lookup(h.adminKey); !ok || !lr.IsNode() || lr.Node.Name != "custom-node" {
		t.Fatalf("admin self-enroll = (%+v, %v)", lr, ok)
	}
	out = mustRunSSH(t, adminC, "connect --code "+link.Secret)
	if !strings.Contains(out, h.room.ID) || !strings.Contains(out, "custom-node") || strings.Contains(out, devName) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("alreadyNodeScript should show custom-node (not %q):\n%s", devName, out)
	}
}

func TestConnectPS1BootstrapFlagsAndErrorScripts(t *testing.T) {
	t.Parallel()
	h := newConnectPS1Harness(t)
	c := dialSSH(t, h.addr, h.adminSigner)

	out := mustRunSSH(t, c, "connect --ps1 --system --name win-dev --shell pwsh")
	assertContainsAll(t, "PS1 bootstrapper", out,
		"# tunn.sh bootstrapper (PowerShell)", "& {", "$ErrorActionPreference = 'Stop'",
		"Join-Path $env:USERPROFILE '.cache\\tunn.sh'", "windows/amd64", "windows/arm64",
		"& $bin connect --relay", "--shell 'pwsh'", "--system",
	)
	if strings.Contains(out, "#!/bin/sh") || strings.Contains(out, "--name") || strings.Contains(out, "--session") {
		t.Errorf("PS1 bootstrapper contains unexpected text:\n%s", out)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || !lr.IsNode() || lr.Node.Name != "win-dev" {
		t.Fatalf("Lookup = (%+v, %v, %v)", lr, ok, err)
	}

	out = mustRunSSH(t, c, "connect --ps1 --foreground --session")
	assertContainsAll(t, "PS1 foreground+session", out, "--foreground", "--session")

	if out, _, code := runSSH(t, c, "connect --ps1 --system --session"); code != 2 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "cannot be used together") {
		t.Fatalf("mutually exclusive flags = (%d, %q)", code, out)
	}

	// Error scripts for unknown key, bad code, bad ticket, and already-enrolled node.
	unknown, _ := mintSigner(t)
	uc := dialSSH(t, h.addr, unknown)
	for _, tc := range []struct {
		name, cmd, wantSub string
	}{
		{"denied", "connect --ps1", "connect --ps1 --code"},
		{"bad_invite", "connect --ps1 --code BADCODE", "connect --ps1 --code"},
		{"bad_ticket", "connect --ps1 --ticket invalid-ticket", "this ticket is invalid"},
	} {
		if out, _, code := runSSH(t, uc, tc.cmd); code != 0 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, tc.wantSub) {
			t.Fatalf("%s PS1 = (%d, %q)", tc.name, code, out)
		}
	}

	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	if out, _, code := runSSH(t, c, "connect --ps1 --code "+link.Secret); code != 0 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "win-dev") || !strings.Contains(out, "connect --ps1 | Out-String | iex") {
		t.Fatalf("alreadyNode PS1 = (%d, %q)", code, out)
	}

	// Server with no Windows binaries -> noClientScriptPS1.
	noWinClients := writeFakeClients(t, map[string][]byte{"tunn-linux-amd64": []byte("fake-linux")})
	sNoWin := newSSHTestServer(t, Config{RoomsDir: t.TempDir(), ClientsDir: noWinClients})
	lnNoWin := listenSSHTest(t, sNoWin, false)
	noWinSigner, noWinKey := mintSigner(t)
	mustCreateRoom(t, sNoWin, noWinKey)
	if out, _, code := runSSH(t, dialSSH(t, lnNoWin.Addr().String(), noWinSigner), "connect --ps1"); code != 0 || !strings.Contains(out, "no Windows tunn client binary") {
		t.Fatalf("no Windows client PS1 = (%d, %q)", code, out)
	}
}
