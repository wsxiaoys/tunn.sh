package server

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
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
		{`connect --code K7QW2-9XM4T --name my-node`, connectOpts{code: "K7QW29XM4T", name: "my-node"}},
		{`connect --name my-node --code=K7QW2-9XM4T`, connectOpts{code: "K7QW29XM4T", name: "my-node"}},
		{`connect --shell herdr --session default --name rig-1`, connectOpts{shell: "herdr --session default", name: "rig-1"}},
		{`connect --shell echo hi --name=rig-1 --foreground`, connectOpts{foreground: true, shell: "echo hi", name: "rig-1"}},
		{`connect --name " rig-1 "`, connectOpts{name: "rig-1"}},
		{`connect --name ` + strings.Repeat("a", 32), connectOpts{name: strings.Repeat("a", 32)}},
		{`connect --ps1 --system --foreground --shell pwsh --name win-box`, connectOpts{ps1: true, system: true, foreground: true, shell: "pwsh", name: "win-box"}},
		{`connect --ps1 --session --shell 'pwsh -NoLogo'`, connectOpts{ps1: true, session: true, shell: "pwsh -NoLogo"}},
		{`connect --enroll-only --code K7QW2-9XM4T`, connectOpts{enrollOnly: true, code: "K7QW29XM4T"}},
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
		`connect --name ""`, `connect --name "   "`, `connect --name --code ABCD`, `connect --ticket tk_abc`,
		`connect --name -foo`, `connect --name=-foo`, `connect --name bad_name`,
		`connect --name UpperCase`, `connect --name trailing-`,
		`connect --name ` + strings.Repeat("a", 33), `connect --name foo extra`,
		`connect --ps1 --system --session`,
		`connect --enroll-only`, `connect --enroll-only --name foo`, `connect --code=`,
	} {
		if o, err := parseConnectArgs(bad); err == nil {
			t.Errorf("%s: unexpectedly accepted as %+v", bad, o)
		}
	}
}

func TestConnectWithoutCode(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// 1. Room creator device emits normal bootstrapper without enrolling the Device key as a Node.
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
	if _, hasNode := room.NodeByKey(h.adminKey); hasNode {
		t.Fatal("admin Device key must NOT be directly enrolled as a Node")
	}

	// 2. Enrolled device receives bootstrapper forwarding --foreground and --name without direct Node enrollment.
	devSigner, devKey := mintSigner(t)
	mustEnrollDevice(t, h.s, h.room.ID, devKey, "app-ios")
	devOut := mustRunSSH(t, dialSSH(t, h.addr, devSigner), "connect --foreground --name my-mac")
	assertContainsAll(t, "enrolled device connect", devOut,
		`exec "$bin" connect --relay`,
		"--foreground",
		"--name 'my-mac'",
	)
	if lr, ok, err := h.s.Mesh.Store.Lookup(devKey); err != nil || !ok || !lr.IsDevice() || lr.IsNode() {
		t.Fatalf("enrolled device Lookup = (%+v, %v, %v), want Device-only", lr, ok, err)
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

	// 4. Existing legacy node (even with Node.Key != Node.HostKey) still receives
	//    normal bootstrapper and completes TypeHello cleanly.
	legacySigner, legacyKey := mintSigner(t)
	_, legacyHostKey := mintSigner(t)
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, legacyKey, store.EnrollNodeOptions{Name: "legacy-box", HostKey: legacyHostKey}); err != nil {
		t.Fatal(err)
	}
	legacyOut := mustRunSSH(t, dialSSH(t, h.addr, legacySigner), "connect")
	if !strings.Contains(legacyOut, `exec "$bin" connect --relay`) {
		t.Fatalf("legacy node connect unexpected:\n%s", legacyOut)
	}
	connectFakeNode(t, h.s, legacyKey)
	if lr, ok, err := h.s.Mesh.Store.Lookup(legacyKey); err != nil || !ok || !lr.IsNode() || lr.Node.Key == lr.Node.HostKey {
		t.Fatalf("legacy node Lookup = (%+v, %v, %v), want Key != HostKey preserved", lr, ok, err)
	}
}

func TestConnectSSHDeviceWithCodeUsesInvite(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	c := dialSSH(t, h.addr, h.adminSigner)
	// Without --enroll-only, connect --code immediately forwards --code to bootstrapper
	// without blocking or claiming the invite.
	bootOut := mustRunSSH(t, c, "connect --code "+link.Secret)
	assertContainsAll(t, "device connect --code bootstrap", bootOut,
		`exec "$bin" connect --relay`,
		"--code '"+pair.GroupCode(link.Secret)+"'",
	)
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatalf("bootstrap connect --code prematurely claimed link")
	}

	// With --enroll-only, connect --enroll-only --code claims the invite and waits for decision.
	type result struct {
		out, stderr string
		code        int
	}
	done := make(chan result, 1)
	go func() {
		out, stderr, code := runSSH(t, c, "connect --enroll-only --code "+link.Secret)
		done <- result{out, stderr, code}
	}()

	claim := waitPendingClaim(t, link, "connect --enroll-only --code did not register pending claim")
	if claim.Key != h.adminKey {
		t.Fatalf("claim key = %q, want %q", claim.Key, h.adminKey)
	}
	if res, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || res.IsNode() {
		t.Fatalf("while pending, Lookup = (%+v, %v, %v); want IsNode=false", res, ok, err)
	}

	link.Deny()
	res := <-done
	if res.code != 1 || res.out != "" || !strings.Contains(res.stderr, "the invite was denied") {
		t.Fatalf("denied --enroll-only invite = %+v", res)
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

	// Malformed code without --enroll-only returns invite error script without waiting.
	unknownSigner, _ := mintSigner(t)
	if out, stderr, code := runSSH(t, dialSSH(t, h.addr, unknownSigner), "connect --code BADCODE"); code != 0 || !strings.Contains(out, "invalid, expired or already used") || strings.Contains(stderr, "waiting for approval") {
		t.Fatalf("malformed invite = (%d, stderr=%q, out=%q)", code, stderr, out)
	}

	// Unknown valid-format code with --enroll-only returns exit 1 and MUST NOT emit "waiting for approval".
	if out, stderr, code := runSSH(t, dialSSH(t, h.addr, unknownSigner), "connect --enroll-only --code 00000-00000"); code != 1 || out != "" || !strings.Contains(stderr, "invalid, expired or already used") || strings.Contains(stderr, "waiting for approval") {
		t.Fatalf("invalid --enroll-only invite = (%d, stderr=%q, out=%q)", code, stderr, out)
	}

	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	nodeSigner, nodeKey := mintSigner(t)
	c := dialSSH(t, h.addr, nodeSigner)

	// Without --enroll-only, valid-format code returns bootstrapper forwarding --code immediately.
	bootOut := mustRunSSH(t, c, "connect --code "+pair.GroupCode(link.Secret))
	assertContainsAll(t, "bootstrap --code", bootOut,
		"#!/bin/sh\n",
		`exec "$bin" connect --relay`,
		"--code '"+pair.GroupCode(link.Secret)+"'",
	)

	// With --enroll-only, blocks for approval, prints wait line on stderr, populates HostKey, and returns JSON.
	type result struct {
		out, stderr string
		code        int
	}
	done := make(chan result, 1)
	go func() {
		out, stderr, code := runSSH(t, c, "connect --enroll-only --code "+pair.GroupCode(link.Secret))
		done <- result{out, stderr, code}
	}()

	_ = waitPendingClaim(t, link, "connect --enroll-only --code did not register pending claim")
	if err := link.Approve(func(cl pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, cl.Key, store.EnrollNodeOptions{})
		return nd.Name, err
	}); err != nil {
		t.Fatal(err)
	}

	res := <-done
	wantWait := fmt.Sprintf("tunn.sh: waiting for approval in room %s (key %s)...\n", h.room.ID, gossh.FingerprintSHA256(nodeSigner.PublicKey()))
	if res.code != 0 || res.stderr != wantWait {
		t.Fatalf("approved --enroll-only invite = (%d, stderr=%q, out=%q), want stderr=%q", res.code, res.stderr, res.out, wantWait)
	}
	var got enrollResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.out)), &got); err != nil {
		t.Fatalf("unmarshal enrollResult(%q): %v", res.out, err)
	}
	if got.Room != h.room.ID || got.Name == "" || got.Restricted {
		t.Fatalf("enrollResult = %+v, want room=%s unrestricted", got, h.room.ID)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey); err != nil || !ok || !lr.IsNode() || lr.Node.Restricted || lr.Node.HostKey != nodeKey {
		t.Fatalf("Lookup = (%+v, %v, %v), want unrestricted node with HostKey == nodeKey", lr, ok, err)
	}
}

func TestConnectInvalidNameDoesNotConsumeInvite(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	unknownSigner, unknownKey := mintSigner(t)
	c := dialSSH(t, h.addr, unknownSigner)

	if out, _, code := runSSH(t, c, "connect --name bad_name --code "+link.Secret); code != 2 || !strings.Contains(out, "tunn.sh:") || !strings.HasSuffix(strings.TrimSpace(out), "exit 2") {
		t.Fatalf("invalid --name --code = (%d, %q)", code, out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatal("invite was consumed despite invalid --name")
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(unknownKey); err != nil || ok {
		t.Fatalf("unknown key enrolled despite invalid --name: ok=%v err=%v", ok, err)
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

	// 1. Without --enroll-only, connect --code --name emits bootstrapper forwarding both flags.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	nodeSigner, nodeKey := mintSigner(t)
	bootOut := mustRunSSH(t, dialSSH(t, h.addr, nodeSigner), "connect --code "+link.Secret+" --name rig-code")
	assertContainsAll(t, "bootstrap --code --name", bootOut,
		`exec "$bin" connect --relay`,
		"--code '"+pair.GroupCode(link.Secret)+"'",
		"--name 'rig-code'",
	)

	// 2. With --enroll-only, free name succeeds with JSON output and HostKey populated.
	done := make(chan result, 1)
	go func() {
		o, e, cd := runSSH(t, dialSSH(t, h.addr, nodeSigner), "connect --enroll-only --code "+link.Secret+" --name rig-code")
		done <- result{o, e, cd}
	}()
	claim := waitPendingClaim(t, link, "connect --enroll-only --code --name pending claim")
	if claim.Label != "rig-code" || claim.Key != nodeKey {
		t.Fatalf("claim = %+v", claim)
	}
	if err := link.Approve(enrollFn); err != nil {
		t.Fatal(err)
	}
	res := <-done
	wantWait := "tunn.sh: waiting for approval in room " + h.room.ID + " (key " + gossh.FingerprintSHA256(nodeSigner.PublicKey()) + ")..."
	if res.code != 0 || !strings.Contains(res.stderr, wantWait) {
		t.Fatalf("approved = %+v", res)
	}
	var got enrollResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(res.out)), &got); err != nil || got.Name != "rig-code" || got.Room != h.room.ID || got.Restricted {
		t.Fatalf("approved JSON = (%+v, %v, raw=%q)", got, err, res.out)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(nodeKey); err != nil || !ok || !lr.IsNode() || lr.Node.Name != "rig-code" || lr.Node.HostKey != nodeKey {
		t.Fatalf("Lookup = (%+v, %v, %v)", lr, ok, err)
	}

	// 3. Conflicting name returns store.ErrNameTaken, does not enroll, and
	// leaves the invite pending so the admin can retry with a free name.
	link2 := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link2.Cancel)
	node2Signer, node2Key := mintSigner(t)
	done2 := make(chan result, 1)
	go func() {
		o, e, cd := runSSH(t, dialSSH(t, h.addr, node2Signer), "connect --enroll-only --code "+link2.Secret+" --name rig-code")
		done2 <- result{o, e, cd}
	}()
	_ = waitPendingClaim(t, link2, "second connect --enroll-only --code --name pending claim")
	if err := link2.Approve(enrollFn); !errors.Is(err, store.ErrNameTaken) {
		t.Fatalf("Approve with conflicting name err = %v, want store.ErrNameTaken", err)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(node2Key); err != nil || ok {
		t.Fatalf("node2 unexpectedly enrolled after ErrNameTaken")
	}
	if link2.Done() {
		t.Fatal("link2 finalized after recoverable ErrNameTaken")
	}
	if err := link2.Approve(func(c pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, c.Key, store.EnrollNodeOptions{Name: "rig-code-2"})
		return nd.Name, err
	}); err != nil {
		t.Fatalf("retry Approve with free name: %v", err)
	}
	res2 := <-done2
	if res2.code != 0 {
		t.Fatalf("retry approved = %+v", res2)
	}
	var got2 enrollResult
	if err := json.Unmarshal([]byte(strings.TrimSpace(res2.out)), &got2); err != nil || got2.Name != "rig-code-2" {
		t.Fatalf("retry approved JSON = (%+v, %v, raw=%q)", got2, err, res2.out)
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

	// 4. Already-node with --code and --name refused without consuming or renaming.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	if out, _, code := runSSH(t, c, "connect --code "+link.Secret+" --name rig-other"); code != 0 || !strings.Contains(out, h.room.ID) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("already-node --code --name = (%d, %q)", code, out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatal("invite consumed on already-node refusal")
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

	// 6. Device self-enroll emits bootstrapper with --name without enrolling Device key;
	//    local `tunn connect` enrolls host_ed25519 via `node add --restricted=false`.
	adminC := dialSSH(t, h.addr, h.adminSigner)
	selfOut := mustRunSSH(t, adminC, "connect --name custom-node")
	assertContainsAll(t, "device self-enroll --name", selfOut,
		`exec "$bin" connect --relay`,
		"--name 'custom-node'",
	)
	if lr, _, _ := h.s.Mesh.Store.Lookup(h.adminKey); lr.IsNode() {
		t.Fatal("admin Device key unexpectedly enrolled as Node")
	}
	_, hostKey := mintSigner(t)
	enrollOut, enrollErr, enrollCode := runSSHInput(t, adminC, "node add --restricted=false --name custom-node --json", strings.NewReader(hostKey+"\n"))
	if enrollCode != 0 || enrollErr != "" {
		t.Fatalf("self-enroll node add = (%d, err=%q, out=%q)", enrollCode, enrollErr, enrollOut)
	}
	var er nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(enrollOut)), &er); err != nil || er.Name != "custom-node" || er.Room != h.room.ID || er.Restricted {
		t.Fatalf("nodeJSON = (%+v, %v, raw=%q)", er, err, enrollOut)
	}
	if lr, ok, _ := h.s.Mesh.Store.Lookup(hostKey); !ok || !lr.IsNode() || lr.Node.Name != "custom-node" || lr.Node.Restricted || lr.Node.HostKey != hostKey {
		t.Fatalf("enrolled host key Lookup = (%+v, %v)", lr, ok)
	}
	// Already-enrolled dual Device+Node still reports node name (not device name) in alreadyNodeScript.
	before, _, _ := h.s.Mesh.Store.Lookup(h.adminKey)
	devName := before.Device.Name
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, h.adminKey, store.EnrollNodeOptions{Name: "dual-node"}); err != nil {
		t.Fatal(err)
	}
	out = mustRunSSH(t, adminC, "connect --code "+link.Secret)
	if !strings.Contains(out, h.room.ID) || !strings.Contains(out, "dual-node") || strings.Contains(out, devName) || !strings.HasSuffix(strings.TrimSpace(out), "exit 1") {
		t.Fatalf("alreadyNodeScript should show dual-node (not %q):\n%s", devName, out)
	}
}

func TestConnectPS1BootstrapFlagsAndErrorScripts(t *testing.T) {
	t.Parallel()
	h := newConnectPS1Harness(t)
	c := dialSSH(t, h.addr, h.adminSigner)

	// Device self-enroll on PS1 forwards --name without enrolling Device key.
	out := mustRunSSH(t, c, "connect --ps1 --system --name win-dev --shell pwsh")
	assertContainsAll(t, "PS1 device bootstrapper", out,
		"# tunn.sh bootstrapper (PowerShell)", "& {", "$ErrorActionPreference = 'Stop'",
		"Join-Path $env:USERPROFILE '.cache\\tunn.sh'", "windows/amd64", "windows/arm64",
		"& $runBin connect --relay", "--name 'win-dev'", "--shell 'pwsh'", "--system",
	)
	if strings.Contains(out, "#!/bin/sh") || strings.Contains(out, "--session") {
		t.Errorf("PS1 bootstrapper contains unexpected text:\n%s", out)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || !lr.IsDevice() || lr.IsNode() {
		t.Fatalf("Device Lookup = (%+v, %v, %v), want Device-only", lr, ok, err)
	}

	// Existing node on PS1 gets foreground+session without --name.
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, nodeKey, store.EnrollNodeOptions{Name: "win-dev"}); err != nil {
		t.Fatal(err)
	}
	nc := dialSSH(t, h.addr, nodeSigner)
	out = mustRunSSH(t, nc, "connect --ps1 --foreground --session")
	assertContainsAll(t, "PS1 foreground+session", out, "--foreground", "--session")
	if strings.Contains(out, "--name") {
		t.Errorf("existing node PS1 bootstrapper unexpected:\n%s", out)
	}

	if out, _, code := runSSH(t, c, "connect --ps1 --system --session"); code != 2 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "cannot be used together") {
		t.Fatalf("mutually exclusive flags = (%d, %q)", code, out)
	}

	// Unknown key with valid --code on PS1 forwards --code and --name to tunn.exe connect.
	unknown, _ := mintSigner(t)
	uc := dialSSH(t, h.addr, unknown)
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	codePS1 := mustRunSSH(t, uc, "connect --ps1 --code "+link.Secret+" --name win-remote")
	assertContainsAll(t, "PS1 --code bootstrapper", codePS1,
		"& $runBin connect --relay",
		"--code '"+pair.GroupCode(link.Secret)+"'",
		"--name 'win-remote'",
	)

	// Error scripts for unknown key, bad code, and already-enrolled node.
	for _, tc := range []struct {
		name, cmd, wantSub string
	}{
		{"denied", "connect --ps1", "connect --ps1 --code"},
		{"bad_invite", "connect --ps1 --code BADCODE", "connect --ps1 --code"},
	} {
		if out, _, code := runSSH(t, uc, tc.cmd); code != 0 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, tc.wantSub) {
			t.Fatalf("%s PS1 = (%d, %q)", tc.name, code, out)
		}
	}

	if out, _, code := runSSH(t, nc, "connect --ps1 --code "+link.Secret); code != 0 || !strings.Contains(out, "[Console]::Error.WriteLine") || !strings.Contains(out, "win-dev") || !strings.Contains(out, "connect --ps1 | Out-String | iex") {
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

func TestConnectEnrollOnlyEdgeCases(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// 1. Missing --code/--oidc returns exit 2 on stderr (empty stdout).
	unkSigner, _ := mintSigner(t)
	uc := dialSSH(t, h.addr, unkSigner)
	if out, stderr, code := runSSH(t, uc, "connect --enroll-only"); code != 2 || out != "" || !strings.Contains(stderr, "--enroll-only requires --code or --oidc") {
		t.Fatalf("enroll-only without join = (%d, out=%q, err=%q)", code, out, stderr)
	}

	// 2. Non-Ed25519 (ECDSA) key via `node add` enrolls with HostKey == "".
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecSigner, err := gossh.NewSignerFromKey(ecPriv)
	if err != nil {
		t.Fatal(err)
	}
	ecKey := store.KeyString(ecSigner.PublicKey())
	adminClient := dialSSH(t, h.addr, h.adminSigner)
	out, stderr, code := runSSHInput(t, adminClient, "node add --name ecdsa-node --json", strings.NewReader(ecKey+"\n"))
	if code != 0 || stderr != "" {
		t.Fatalf("ecdsa node add = (%d, err=%q, out=%q)", code, stderr, out)
	}
	var er nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &er); err != nil || er.Name != "ecdsa-node" || er.Room != h.room.ID || !er.Restricted {
		t.Fatalf("ecdsa nodeJSON = (%+v, %v, raw=%q)", er, err, out)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(ecKey); err != nil || !ok || !lr.IsNode() || lr.Node.HostKey != "" {
		t.Fatalf("ecdsa Lookup = (%+v, %v, %v), want empty HostKey", lr, ok, err)
	}

	// 3. Already-enrolled node passing --enroll-only --code fails cleanly
	//    without consuming the invite.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	if out, stderr, code := runSSH(t, dialSSH(t, h.addr, ecSigner), "connect --enroll-only --code "+link.Secret); code != 1 || out != "" || !strings.Contains(stderr, "already enrolled") {
		t.Fatalf("already-node enroll-only --code = (%d, out=%q, err=%q)", code, out, stderr)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatal("already-node enroll-only consumed invite")
	}

	// 4. Same-room `node add` on an already-enrolled node is idempotent, preserves
	//    Restricted, supports --name rename, and backfills empty HostKey for Ed25519 keys.
	curRoom, ok, err := h.s.Mesh.Store.Room(h.room.ID)
	if err != nil || !ok {
		t.Fatalf("Room = (%+v, %v, %v)", curRoom, ok, err)
	}
	out, stderr, code = runSSHInput(t, adminClient, "node add --restricted=false --json", strings.NewReader(ecKey+"\n"))
	if code != 0 || stderr != "" {
		t.Fatalf("same-room idempotent node add = (%d, err=%q, out=%q)", code, stderr, out)
	}
	var erSame nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &erSame); err != nil || erSame.Name != "ecdsa-node" || erSame.Room != h.room.ID || !erSame.Restricted {
		t.Fatalf("same-room nodeJSON = (%+v, %v, raw=%q), want Restricted=true preserved", erSame, err, out)
	}
	afterRoom, ok, err := h.s.Mesh.Store.Room(h.room.ID)
	if err != nil || !ok || afterRoom.Rev != curRoom.Rev {
		t.Fatalf("same-room idempotent node add bumped rev: before=%d after=%d (ok=%v err=%v)", curRoom.Rev, afterRoom.Rev, ok, err)
	}

	// Same-room `node add` with --name renames the existing node while preserving Restricted.
	out, stderr, code = runSSHInput(t, adminClient, "node add --restricted=false --name ecdsa-renamed --json", strings.NewReader(ecKey+"\n"))
	if code != 0 || stderr != "" {
		t.Fatalf("same-room node add --name = (%d, err=%q, out=%q)", code, stderr, out)
	}
	var erRenamed nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &erRenamed); err != nil || erRenamed.Name != "ecdsa-renamed" || erRenamed.Room != h.room.ID || !erRenamed.Restricted {
		t.Fatalf("renamed nodeJSON = (%+v, %v, raw=%q)", erRenamed, err, out)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(ecKey); err != nil || !ok || !lr.IsNode() || lr.Node.Name != "ecdsa-renamed" || !lr.Node.Restricted {
		t.Fatalf("renamed Lookup = (%+v, %v, %v), want ecdsa-renamed Restricted=true", lr, ok, err)
	}

	// Same-room `node add` with an existing Ed25519 node whose HostKey is empty backfills HostKey.
	_, edKey := mintSigner(t)
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, edKey, store.EnrollNodeOptions{Name: "ed-legacy", Restricted: true}); err != nil {
		t.Fatal(err)
	}
	out, stderr, code = runSSHInput(t, adminClient, "node add --restricted=false --json", strings.NewReader(edKey+"\n"))
	if code != 0 || stderr != "" {
		t.Fatalf("ed-legacy node add = (%d, err=%q, out=%q)", code, stderr, out)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(edKey); err != nil || !ok || !lr.IsNode() || lr.Node.HostKey != edKey || !lr.Node.Restricted {
		t.Fatalf("ed-legacy HostKey backfill = (%+v, %v, %v), want HostKey=%q Restricted=true", lr, ok, err, edKey)
	}
	// Same-room rename to a name already used by another node fails cleanly.
	out, stderr, code = runSSHInput(t, adminClient, "node add --name ed-legacy --json", strings.NewReader(ecKey+"\n"))
	if code != 1 || out != "" || !strings.Contains(stderr, store.ErrNameTaken.Error()) {
		t.Fatalf("same-room rename clash = (%d, out=%q, err=%q)", code, out, stderr)
	}

	// 5. Cross-room `node add` on an already-enrolled node is rejected with ErrKeyTaken.
	otherAdminSigner, otherAdminKey := mintSigner(t)
	_, err = h.s.Mesh.Store.CreateRoom(otherAdminKey)
	if err != nil {
		t.Fatal(err)
	}
	if out, stderr, code := runSSHInput(t, dialSSH(t, h.addr, otherAdminSigner), "node add --restricted=false --json", strings.NewReader(ecKey+"\n")); code != 1 || out != "" || !strings.Contains(stderr, store.ErrKeyTaken.Error()) {
		t.Fatalf("cross-room already-node node add = (%d, out=%q, err=%q)", code, out, stderr)
	}

	// 6. Keyless --enroll-only fails closed with exit 1 on stderr.
	kc := dialKeylessSSH(t, h.addr)
	if out, stderr, code := runSSH(t, kc, "connect --enroll-only --code "+link.Secret); code != 1 || out != "" || !strings.Contains(stderr, "SSH public key") {
		t.Fatalf("keyless enroll-only = (%d, out=%q, err=%q)", code, out, stderr)
	}

	// 7. Unknown SSH key can download local binaries over SSH when DownloadBaseURL == "",
	//    while keyless download remains refused.
	dir := writeFakeClients(t, map[string][]byte{"tunn-linux-amd64": []byte("ssh-dl-binary\n")})
	cs := newClientSet()
	cs.add("linux/amd64", filepath.Join(dir, "tunn-linux-amd64"))
	h.s.clients = cs
	if out, stderr, code := runSSH(t, uc, "download linux/amd64"); code != 0 || stderr != "" || out != "ssh-dl-binary\n" {
		t.Fatalf("unknown-key ssh download (local) = (%d, out=%q, err=%q)", code, out, stderr)
	}
	if out, stderr, code := runSSH(t, kc, "download linux/amd64"); code != 1 || out != "" || !strings.Contains(stderr, "no SSH key") {
		t.Fatalf("keyless ssh download = (%d, out=%q, err=%q)", code, out, stderr)
	}
}

func TestNodeAddDeviceSelfEnrollRotatesMatchingHostKey(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// Add a pure Device key (e.g. hardware key) that runs `node add --restricted=false`.
	devSigner, devKey := mintSigner(t)
	mustEnrollDevice(t, h.s, h.room.ID, devKey, "workstation-a-key")
	devClient := dialSSH(t, h.addr, devSigner)

	// 1. Existing legacy node (node-only, Unrestricted, HostKey == hostKeyA) with a Note.
	_, legacyKey := mintSigner(t)
	_, hostKeyA := mintSigner(t)
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, legacyKey, store.EnrollNodeOptions{
		Name:       "workstation-a",
		HostKey:    hostKeyA,
		Restricted: false,
	}); err != nil {
		t.Fatal(err)
	}
	// Connect once with a Note and disconnect so LastNotes caches it.
	legacySess, _ := connectNodeTunnel(t, h.s, legacyKey, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Shell:    "herdr",
		Note:     "primary dev workstation",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch},
	})
	_ = legacySess.Close()

	// Device runs `node add --restricted=false --json` with hostKeyA on stdin -> rotates workstation-a in-place!
	out, stderr, code := runSSHInput(t, devClient, "node add --restricted=false --json", strings.NewReader(hostKeyA+"\n"))
	if code != 0 || stderr != "" {
		t.Fatalf("self-enroll rotate = (%d, err=%q, out=%q)", code, stderr, out)
	}
	var er1 nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &er1); err != nil {
		t.Fatalf("unmarshal nodeJSON(%q): %v", out, err)
	}
	if er1.Name != "workstation-a" || er1.Room != h.room.ID || er1.Restricted {
		t.Fatalf("nodeJSON = %+v, want Name=workstation-a Room=%s Restricted=false", er1, h.room.ID)
	}
	// Exactly 1 node in the room (no duplicate node-xxxx), old key released, Note & HostKey preserved.
	roomAfter1, _, _ := h.s.Mesh.Store.Room(h.room.ID)
	if len(roomAfter1.Nodes) != 1 || roomAfter1.Nodes[0].Name != "workstation-a" || roomAfter1.Nodes[0].Key != hostKeyA || roomAfter1.Nodes[0].HostKey != hostKeyA || roomAfter1.Nodes[0].Restricted {
		t.Fatalf("room nodes after rotate = %+v", roomAfter1.Nodes)
	}
	if _, ok, err := h.s.Mesh.Store.Lookup(legacyKey); err != nil || ok {
		t.Fatalf("legacyKey still indexed after node-only rotation: ok=%v err=%v", ok, err)
	}
	_, infoByName := decodeInfoByName(t, []byte(mustRunSSH(t, devClient, "info --json")))
	if ndInfo, ok := infoByName["workstation-a"]; !ok || ndInfo.Note != "primary dev workstation" || ndInfo.HostKey != hostKeyA || ndInfo.Restricted {
		t.Fatalf("info --json after rotate = (%+v, ok=%v)", ndInfo, ok)
	}

	// 2. Dual Device+Node legacy node + optional --name rename (and rename clash rejection).
	_, hostKeyB := mintSigner(t)
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, h.adminKey, store.EnrollNodeOptions{
		Name:       "workstation-b",
		HostKey:    hostKeyB,
		Restricted: true,
	}); err != nil {
		t.Fatal(err)
	}
	// Clashing --name fails cleanly without rotating.
	if outC, errC, codeC := runSSHInput(t, devClient, "node add --restricted=false --name workstation-a --json", strings.NewReader(hostKeyB+"\n")); codeC != 1 || outC != "" || !strings.Contains(errC, store.ErrNameTaken.Error()) {
		t.Fatalf("clashing rename during rotate = (%d, out=%q, err=%q)", codeC, outC, errC)
	}
	if _, ok, _ := h.s.Mesh.Store.Lookup(hostKeyB); ok {
		t.Fatal("hostKeyB unexpectedly rotated on clashing --name")
	}
	// Valid --name rotates and renames atomically while preserving adminKey as Device-only and Restricted=true.
	outB, errB, codeB := runSSHInput(t, devClient, "node add --restricted=false --name workstation-b-new --json", strings.NewReader(hostKeyB+"\n"))
	if codeB != 0 || errB != "" {
		t.Fatalf("dual rotate + rename = (%d, err=%q, out=%q)", codeB, errB, outB)
	}
	var erB nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(outB)), &erB); err != nil || erB.Name != "workstation-b-new" || erB.Room != h.room.ID || !erB.Restricted {
		t.Fatalf("dual rotate nodeJSON = (%+v, %v)", erB, err)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(h.adminKey); err != nil || !ok || !lr.IsDevice() || lr.IsNode() {
		t.Fatalf("adminKey Lookup after dual rotate = (%+v, %v, %v), want Device-only", lr, ok, err)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(hostKeyB); err != nil || !ok || lr.IsDevice() || !lr.IsNode() || lr.Node.Name != "workstation-b-new" || !lr.Node.Restricted {
		t.Fatalf("hostKeyB Lookup after dual rotate = (%+v, %v, %v)", lr, ok, err)
	}

	// 3. Multiple historical nodes sharing the same HostKey -> deterministic refusal, no duplicate created.
	_, ambKey := mintSigner(t)
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, testKey(t), store.EnrollNodeOptions{Name: "dup-a", HostKey: ambKey}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, testKey(t), store.EnrollNodeOptions{Name: "dup-b", HostKey: ambKey}); err != nil {
		t.Fatal(err)
	}
	roomBeforeAmb, _, _ := h.s.Mesh.Store.Room(h.room.ID)
	if outA, errA, codeA := runSSHInput(t, devClient, "node add --restricted=false --json", strings.NewReader(ambKey+"\n")); codeA != 1 || outA != "" || !strings.Contains(errA, store.ErrAmbiguousHostKey.Error()) {
		t.Fatalf("ambiguous HostKey = (%d, out=%q, err=%q)", codeA, outA, errA)
	}
	if roomAfterAmb, _, _ := h.s.Mesh.Store.Room(h.room.ID); roomAfterAmb.Rev != roomBeforeAmb.Rev || len(roomAfterAmb.Nodes) != len(roomBeforeAmb.Nodes) {
		t.Fatalf("ambiguous HostKey mutated room: rev %d->%d nodes %d->%d", roomBeforeAmb.Rev, roomAfterAmb.Rev, len(roomBeforeAmb.Nodes), len(roomAfterAmb.Nodes))
	}

	// 4. Genuinely new machine (HostKey matches no node in room) enrolled via `node add --restricted=false` creates an unrestricted node with HostKey pre-populated.
	_, freshKey := mintSigner(t)
	outF, errF, codeF := runSSHInput(t, devClient, "node add --restricted=false --name fresh-workstation --json", strings.NewReader(freshKey+"\n"))
	if codeF != 0 || errF != "" {
		t.Fatalf("fresh enroll = (%d, err=%q, out=%q)", codeF, errF, outF)
	}
	var erFresh nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(outF)), &erFresh); err != nil || erFresh.Name != "fresh-workstation" || erFresh.Room != h.room.ID || erFresh.Restricted {
		t.Fatalf("fresh nodeJSON = (%+v, %v)", erFresh, err)
	}
	if lr, ok, _ := h.s.Mesh.Store.Lookup(freshKey); !ok || !lr.IsNode() || lr.Node.Restricted || lr.Node.HostKey != freshKey {
		t.Fatalf("fresh Lookup = (%+v, %v)", lr, ok)
	}

	// 5. Cross-room isolation & ErrKeyTaken:
	//    Room B has a node with HostKey == crossKey, Room A does not -> Room A enrolls crossKey fresh without touching Room B.
	_, otherAdminKey := mintSigner(t)
	otherRoom, err := h.s.Mesh.Store.CreateRoom(otherAdminKey)
	if err != nil {
		t.Fatal(err)
	}
	_, crossKey := mintSigner(t)
	otherLegacyKey := testKey(t)
	if _, err := h.s.Mesh.EnrollNode(otherRoom.ID, otherLegacyKey, store.EnrollNodeOptions{Name: "other-workstation", HostKey: crossKey}); err != nil {
		t.Fatal(err)
	}
	if outX, errX, codeX := runSSHInput(t, devClient, "node add --restricted=false --name room-a-box --json", strings.NewReader(crossKey+"\n")); codeX != 0 || errX != "" {
		t.Fatalf("cross-room fresh enroll = (%d, err=%q, out=%q)", codeX, errX, outX)
	}
	if lr, ok, _ := h.s.Mesh.Store.Lookup(otherLegacyKey); !ok || lr.Room.ID != otherRoom.ID || lr.Node.Name != "other-workstation" {
		t.Fatalf("otherRoom node unexpectedly mutated: (%+v, %v)", lr, ok)
	}

	//    Key already enrolled in otherRoom is rejected with ErrKeyTaken even if h.room has a node with matching HostKey.
	_, takenKey := mintSigner(t)
	if _, err := h.s.Mesh.EnrollNode(otherRoom.ID, takenKey, store.EnrollNodeOptions{Name: "taken-box"}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, testKey(t), store.EnrollNodeOptions{Name: "matching-hk-local", HostKey: takenKey}); err != nil {
		t.Fatal(err)
	}
	if outT, errT, codeT := runSSHInput(t, devClient, "node add --restricted=false --json", strings.NewReader(takenKey+"\n")); codeT != 1 || outT != "" || !strings.Contains(errT, store.ErrKeyTaken.Error()) {
		t.Fatalf("ErrKeyTaken with matching HostKey = (%d, out=%q, err=%q)", codeT, outT, errT)
	}
}

func TestConnectInviteAtomicHostKey(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)
	adminClient := dialSSH(t, h.addr, h.adminSigner)

	type result struct {
		out, stderr string
		code        int
	}

	// 1. Ed25519 key via `connect --enroll-only --code` + `invite approve`:
	//    Claim carries HostKey and approval sets Node.HostKey atomically in a single Room.Rev bump.
	link1 := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link1.Cancel)
	edSigner, edKey := mintSigner(t)
	roomBefore1, _, _ := h.s.Mesh.Store.Room(h.room.ID)
	done1 := make(chan result, 1)
	go func() {
		o, e, cd := runSSH(t, dialSSH(t, h.addr, edSigner), "connect --enroll-only --code "+link1.Secret+" --name atomic-box")
		done1 <- result{o, e, cd}
	}()
	claim1 := waitPendingClaim(t, link1, "atomic Ed25519 pending claim")
	if claim1.HostKey != edKey {
		t.Fatalf("Ed25519 Claim.HostKey = %q, want %q", claim1.HostKey, edKey)
	}
	if _, stderr, code := runSSH(t, adminClient, "invite approve "+link1.Secret+" --json"); code != 0 {
		t.Fatalf("invite approve Ed25519 = (%d, %q)", code, stderr)
	}
	res1 := <-done1
	if res1.code != 0 {
		t.Fatalf("connect --enroll-only Ed25519 = %+v", res1)
	}
	roomAfter1, _, _ := h.s.Mesh.Store.Room(h.room.ID)
	if roomAfter1.Rev != roomBefore1.Rev+1 {
		t.Fatalf("Ed25519 atomic invite bumped Room.Rev %d -> %d, want single bump (+1)", roomBefore1.Rev, roomAfter1.Rev)
	}
	if nd, ok := roomAfter1.Node("atomic-box"); !ok || nd.HostKey != edKey || !nd.Restricted {
		t.Fatalf("enrolled Ed25519 node = (%+v, %v), want HostKey=%q Restricted=true", nd, ok, edKey)
	}

	// 2. Non-Ed25519 (ECDSA P-256) key leaves Claim.HostKey and Node.HostKey empty.
	link2 := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link2.Cancel)
	ecPriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ecSigner, err := gossh.NewSignerFromKey(ecPriv)
	if err != nil {
		t.Fatal(err)
	}
	ecKey := store.KeyString(ecSigner.PublicKey())
	done2 := make(chan result, 1)
	go func() {
		o, e, cd := runSSH(t, dialSSH(t, h.addr, ecSigner), "connect --enroll-only --code "+link2.Secret+" --name ecdsa-box")
		done2 <- result{o, e, cd}
	}()
	claim2 := waitPendingClaim(t, link2, "ECDSA pending claim")
	if claim2.HostKey != "" {
		t.Fatalf("ECDSA Claim.HostKey = %q, want empty", claim2.HostKey)
	}
	if _, stderr, code := runSSH(t, adminClient, "invite approve "+link2.Secret+" --json"); code != 0 {
		t.Fatalf("invite approve ECDSA = (%d, %q)", code, stderr)
	}
	res2 := <-done2
	if res2.code != 0 {
		t.Fatalf("connect --enroll-only ECDSA = %+v", res2)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(ecKey); err != nil || !ok || !lr.IsNode() || lr.Node.HostKey != "" {
		t.Fatalf("ECDSA Lookup = (%+v, %v, %v), want empty HostKey", lr, ok, err)
	}

	// 3. Invite approval MUST NOT turn on RotateMatchingHostKey: an existing node
	//    sharing the same HostKey remains intact rather than being silently rotated.
	dupSigner, dupKey := mintSigner(t)
	legacyKey := testKey(t)
	if _, err := h.s.Mesh.EnrollNode(h.room.ID, legacyKey, store.EnrollNodeOptions{
		Name:    "legacy-same-hk",
		HostKey: dupKey,
	}); err != nil {
		t.Fatal(err)
	}
	link3 := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link3.Cancel)
	done3 := make(chan result, 1)
	go func() {
		o, e, cd := runSSH(t, dialSSH(t, h.addr, dupSigner), "connect --enroll-only --code "+link3.Secret+" --name invite-same-hk")
		done3 <- result{o, e, cd}
	}()
	_ = waitPendingClaim(t, link3, "same-hostkey pending claim")
	if _, stderr, code := runSSH(t, adminClient, "invite approve "+link3.Secret+" --json"); code != 0 {
		t.Fatalf("invite approve same-hostkey = (%d, %q)", code, stderr)
	}
	if res3 := <-done3; res3.code != 0 {
		t.Fatalf("connect --enroll-only same-hostkey = %+v", res3)
	}
	if lr, ok, _ := h.s.Mesh.Store.Lookup(legacyKey); !ok || !lr.IsNode() || lr.Node.Name != "legacy-same-hk" {
		t.Fatalf("legacy node was unexpectedly rotated by invite approve: (%+v, %v)", lr, ok)
	}
	if lr, ok, _ := h.s.Mesh.Store.Lookup(dupKey); !ok || !lr.IsNode() || lr.Node.Name != "invite-same-hk" || lr.Node.HostKey != dupKey {
		t.Fatalf("new invite node = (%+v, %v), want invite-same-hk with HostKey", lr, ok)
	}

	// 4. Rolling-upgrade fallback: an older edge approving without reading Claim.HostKey
	//    still gets HostKey backfilled by cmdInvite.
	link4 := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link4.Cancel)
	fbSigner, fbKey := mintSigner(t)
	done4 := make(chan result, 1)
	go func() {
		o, e, cd := runSSH(t, dialSSH(t, h.addr, fbSigner), "connect --enroll-only --code "+link4.Secret+" --name fallback-box")
		done4 <- result{o, e, cd}
	}()
	_ = waitPendingClaim(t, link4, "rolling-upgrade fallback pending claim")
	if err := link4.Approve(func(c pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, c.Key, store.EnrollNodeOptions{Name: c.Label})
		return nd.Name, err
	}); err != nil {
		t.Fatal(err)
	}
	if res4 := <-done4; res4.code != 0 {
		t.Fatalf("connect --enroll-only fallback = %+v", res4)
	}
	if lr, ok, err := h.s.Mesh.Store.Lookup(fbKey); err != nil || !ok || !lr.IsNode() || lr.Node.HostKey != fbKey {
		t.Fatalf("rolling-upgrade fallback Lookup = (%+v, %v, %v), want HostKey=%q", lr, ok, err, fbKey)
	}
}
