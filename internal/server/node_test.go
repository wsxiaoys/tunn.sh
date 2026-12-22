package server

import (
	"strings"
	"testing"

	"tunn.sh/internal/store"
)

func TestNodeHelpAndDispatch(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(sshKey); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	c := dialSSH(t, addr, sshSigner)
	cu := dialSSH(t, addr, unknownSigner)

	for _, cmd := range []string{"node", "node help", "node -h", "node --help"} {
		out, stderr, code := runSSH(t, c, cmd)
		if code != 0 || stderr != "" || !strings.Contains(out, "node <command>") || !strings.Contains(out, "set <name>") || !strings.Contains(out, "rm <name>") {
			t.Errorf("%q = (%d, %q, %q); want exit 0 with node usage", cmd, code, out, stderr)
		}
	}

	// Subcommand help works for both room members and unknown keys without mutating.
	for _, cl := range []*struct {
		name string
		run  func(string) (string, string, int)
	}{
		{"ssh", func(cmd string) (string, string, int) { return runSSH(t, c, cmd) }},
		{"unknown", func(cmd string) (string, string, int) { return runSSH(t, cu, cmd) }},
	} {
		for _, cmd := range []string{"node set -h", "node set --help", "node set box1 --help"} {
			out, stderr, code := cl.run(cmd)
			if code != 0 || stderr != "" || !strings.Contains(out, "node set <name>") || !strings.Contains(out, "--name") || !strings.Contains(out, "--note") {
				t.Errorf("%s %q = (%d, %q, %q); want exit 0 with node set usage", cl.name, cmd, code, out, stderr)
			}
			if strings.Contains(out, "--restricted") {
				t.Errorf("%s %q help should not mention --restricted: %q", cl.name, cmd, out)
			}
		}
		for _, cmd := range []string{"node rm -h", "node rm --help", "node rm box1 -h"} {
			out, stderr, code := cl.run(cmd)
			if code != 0 || stderr != "" || !strings.Contains(out, "node rm <name>") || !strings.Contains(out, "--force") {
				t.Errorf("%s %q = (%d, %q, %q); want exit 0 with node rm usage", cl.name, cmd, code, out, stderr)
			}
		}
	}

	// Top-level help mentions node.
	out, stderr, code := runSSH(t, c, "help")
	if code != 0 || stderr != "" || !strings.Contains(out, "node <set|rm>") {
		t.Errorf("help = (%d, %q, %q); want node <set|rm> in help", code, out, stderr)
	}

	// Unknown subcommand exits 2 with usage on stderr.
	out, stderr, code = runSSH(t, c, "node bogus")
	if code != 2 || out != "" || !strings.Contains(stderr, `unknown node subcommand "bogus"`) || !strings.Contains(stderr, "node <command>") {
		t.Errorf("node bogus = (%d, %q, %q); want exit 2 with usage", code, out, stderr)
	}
}

func TestNodeSetHappyPaths(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, testKey(t), "box1"); err != nil {
		t.Fatal(err)
	}
	c := dialSSH(t, addr, sshSigner)

	mustNode := func(name string) store.Node {
		t.Helper()
		r, ok, err := s.Mesh.Store.Room(room.ID)
		if err != nil || !ok {
			t.Fatalf("Room(%s) = (%v, %v)", room.ID, ok, err)
		}
		nd, ok := r.Node(name)
		if !ok {
			t.Fatalf("node %q not found in room (nodes: %+v)", name, r.Nodes)
		}
		return nd
	}

	// Rename with --name <new>.
	out, stderr, code := runSSH(t, c, "node set box1 --name box2")
	if code != 0 || stderr != "" || out != "renamed box1 -> box2\n" {
		t.Fatalf("rename = (%d, %q, %q)", code, out, stderr)
	}
	mustNode("box2")

	// Rename with --name=<new>.
	out, stderr, code = runSSH(t, c, "node set box2 --name=box3")
	if code != 0 || stderr != "" || out != "renamed box2 -> box3\n" {
		t.Fatalf("rename= = (%d, %q, %q)", code, out, stderr)
	}
	mustNode("box3")

	// Same-name --name skips UpdateNode but verifies existence and reports updated.
	out, stderr, code = runSSH(t, c, "node set box3 --name box3")
	if code != 0 || stderr != "" || out != "updated box3\n" {
		t.Fatalf("same-name = (%d, %q, %q)", code, out, stderr)
	}

	// Single-word note.
	out, stderr, code = runSSH(t, c, "node set box3 --note staging")
	if code != 0 || stderr != "" || out != "updated box3\n" {
		t.Fatalf("note single = (%d, %q, %q)", code, out, stderr)
	}
	if got := mustNode("box3").Note; got != "staging" {
		t.Fatalf("note = %q; want %q", got, "staging")
	}

	// Multi-word note as OpenSSH joins argv with spaces.
	out, stderr, code = runSSH(t, c, "node set box3 --note gpu box in rack 3")
	if code != 0 || stderr != "" || out != "updated box3\n" {
		t.Fatalf("note multi = (%d, %q, %q)", code, out, stderr)
	}
	if got := mustNode("box3").Note; got != "gpu box in rack 3" {
		t.Fatalf("note = %q; want %q", got, "gpu box in rack 3")
	}

	// Multi-word note with --note= as OpenSSH joins argv with spaces.
	out, stderr, code = runSSH(t, c, "node set box3 --note=dev box 2")
	if code != 0 || stderr != "" || out != "updated box3\n" {
		t.Fatalf("note= multi = (%d, %q, %q)", code, out, stderr)
	}
	if got := mustNode("box3").Note; got != "dev box 2" {
		t.Fatalf("note = %q; want %q", got, "dev box 2")
	}

	// Multi-word note followed by --name.
	out, stderr, code = runSSH(t, c, "node set box3 --note primary gpu --name gpu1")
	if code != 0 || stderr != "" || out != "renamed box3 -> gpu1\n" {
		t.Fatalf("note+name = (%d, %q, %q)", code, out, stderr)
	}
	if got := mustNode("gpu1").Note; got != "primary gpu" {
		t.Fatalf("note = %q; want %q", got, "primary gpu")
	}

	// Flags before <name>: --note takes a single word so trailing <name> is preserved.
	out, stderr, code = runSSH(t, c, "node set --note singleword --name gpu2 gpu1")
	if code != 0 || stderr != "" || out != "renamed gpu1 -> gpu2\n" {
		t.Fatalf("flags before name = (%d, %q, %q)", code, out, stderr)
	}
	if got := mustNode("gpu2").Note; got != "singleword" {
		t.Fatalf("note = %q; want %q", got, "singleword")
	}

	// Clear note with --note=.
	out, stderr, code = runSSH(t, c, "node set gpu2 --note=")
	if code != 0 || stderr != "" || out != "updated gpu2\n" {
		t.Fatalf("clear note= = (%d, %q, %q)", code, out, stderr)
	}
	if got := mustNode("gpu2").Note; got != "" {
		t.Fatalf("note after --note= = %q; want empty", got)
	}

	// Multi-word note containing single-dash punctuation.
	out, stderr, code = runSSH(t, c, "node set gpu2 --note rack 3 - main")
	if code != 0 || stderr != "" || out != "updated gpu2\n" {
		t.Fatalf("note with dash = (%d, %q, %q)", code, out, stderr)
	}
	if got := mustNode("gpu2").Note; got != "rack 3 - main" {
		t.Fatalf("note = %q; want %q", got, "rack 3 - main")
	}

	// Clear note with --note="".
	out, stderr, code = runSSH(t, c, `node set gpu2 --note=""`)
	if code != 0 || stderr != "" || out != "updated gpu2\n" {
		t.Fatalf(`clear note="" = (%d, %q, %q)`, code, out, stderr)
	}
	if got := mustNode("gpu2").Note; got != "" {
		t.Fatalf(`note after --note="" = %q; want empty`, got)
	}

	// Set again and clear with --note "".
	if _, _, code := runSSH(t, c, "node set gpu2 --note temporary"); code != 0 {
		t.Fatalf("re-set note failed: %d", code)
	}
	out, stderr, code = runSSH(t, c, `node set gpu2 --note ""`)
	if code != 0 || stderr != "" || out != "updated gpu2\n" {
		t.Fatalf(`clear note "" = (%d, %q, %q)`, code, out, stderr)
	}
	if got := mustNode("gpu2").Note; got != "" {
		t.Fatalf(`note after --note "" = %q; want empty`, got)
	}

	// Dual-key rename updates both node and device entries.
	dualKey := testKey(t)
	if _, err := s.Mesh.AddDevice(room.ID, dualKey, "dual", store.KindSSH); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}
	out, stderr, code = runSSH(t, c, "node set dual --name dual2")
	if code != 0 || stderr != "" || out != "renamed dual -> dual2\n" {
		t.Fatalf("dual rename = (%d, %q, %q)", code, out, stderr)
	}
	r, ok, err := s.Mesh.Store.Room(room.ID)
	if err != nil || !ok {
		t.Fatalf("Room(%s) = (%v, %v)", room.ID, ok, err)
	}
	if nd, ok := r.Node("dual2"); !ok || nd.Key != dualKey {
		t.Fatalf("dual node after rename = (%+v, %v); want dual2", nd, ok)
	}
	if dev, ok := r.Device("dual2"); !ok || dev.Key != dualKey {
		t.Fatalf("dual device after rename = (%+v, %v); want dual2", dev, ok)
	}
}

func TestNodeSetValidationAndBusinessErrors(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, testKey(t), "box1"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, testKey(t), "box2"); err != nil {
		t.Fatal(err)
	}
	c := dialSSH(t, addr, sshSigner)

	// Validation errors -> exit 2 + usage on stderr.
	for _, tc := range []struct {
		cmd        string
		wantStderr string
	}{
		{"node set", "missing node name"},
		{"node set box1", "at least one of --name or --note is required"},
		{"node set box1 extra --name box3", `unexpected argument "extra"`},
		{"node set box1 --bogus", "unknown flag --bogus"},
		{"node set box1 --restricted", "unknown flag --restricted"},
		{"node set box1 --restricted=true", "unknown flag --restricted=true"},
		{"node set box1 --name", "--name requires a value"},
		{"node set box1 --name=", "--name requires a value"},
		{`node set box1 --name ""`, "--name requires a value"},
		{"node set box1 --name --note hi", "--name requires a value"},
		{"node set box1 --note", "use --note= to clear"},
		{"node set box1 --note --name box3", "use --note= to clear"},
		{"node set --note --name box3 box1", "use --note= to clear"},
		{"node set box1 --note --restricted", "use --note= to clear"},
		{"node set --note --restricted box1", "use --note= to clear"},
		{"node set box1 --note gpu --restricted", "unknown flag --restricted"},
		{"node set box1 --note=gpu --restricted", "unknown flag --restricted"},
		{"node set box1 --note= extra", `unexpected argument "extra"`},
	} {
		out, stderr, code := runSSH(t, c, tc.cmd)
		if code != 2 || out != "" || !strings.Contains(stderr, tc.wantStderr) || !strings.Contains(stderr, "node set <name>") {
			t.Errorf("%q = (%d, %q, %q); want exit 2 containing %q and usage", tc.cmd, code, out, stderr, tc.wantStderr)
		}
	}

	// Business errors -> exit 1.
	for _, tc := range []struct {
		cmd        string
		wantStderr string
	}{
		{"node set nope --note hi", store.ErrNoMember.Error()},
		{"node set nope --name nope", store.ErrNoMember.Error()},
		{"node set box1 --name box2", store.ErrNameTaken.Error()},
		{"node set box1 --name BAD_NAME", store.ErrBadName.Error()},
	} {
		out, stderr, code := runSSH(t, c, tc.cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, tc.wantStderr) {
			t.Errorf("%q = (%d, %q, %q); want exit 1 containing %q", tc.cmd, code, out, stderr, tc.wantStderr)
		}
	}

	// Combined --name + --note: failed rename must NOT apply --note.
	out, stderr, code := runSSH(t, c, "node set box1 --name box2 --note should-not-apply")
	if code != 1 || out != "" || !strings.Contains(stderr, store.ErrNameTaken.Error()) {
		t.Fatalf("combined conflict = (%d, %q, %q); want exit 1", code, out, stderr)
	}
	r, _, _ := s.Mesh.Store.Room(room.ID)
	if nd, ok := r.Node("box1"); !ok || nd.Note != "" {
		t.Fatalf("box1 after failed combined set = (%+v, %v); want note unchanged", nd, ok)
	}
}

func TestNodeRm(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, testKey(t), "offbox"); err != nil {
		t.Fatal(err)
	}
	live1Key := testKey(t)
	if _, err := s.Mesh.AddNode(room.ID, live1Key, "live1"); err != nil {
		t.Fatal(err)
	}
	live2Key := testKey(t)
	if _, err := s.Mesh.AddNode(room.ID, live2Key, "live2"); err != nil {
		t.Fatal(err)
	}
	dualKey := testKey(t)
	if _, err := s.Mesh.AddDevice(room.ID, dualKey, "dual", store.KindSSH); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}

	connectFakeNode(t, s, live1Key)
	connectFakeNode(t, s, live2Key)
	waitFor(t, "live1 and live2 online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })

	c := dialSSH(t, addr, sshSigner)

	// Offline node rm succeeds without --force.
	out, stderr, code := runSSH(t, c, "node rm offbox")
	if code != 0 || stderr != "" || out != "removed offbox\n" {
		t.Fatalf("rm offbox = (%d, %q, %q)", code, out, stderr)
	}
	r, _, _ := s.Mesh.Store.Room(room.ID)
	if _, ok := r.Node("offbox"); ok {
		t.Fatal("offbox still present after rm")
	}

	// Online node rm without --force is refused with exit 1.
	out, stderr, code = runSSH(t, c, "node rm live1")
	wantRefusal := `tunn.sh: node "live1" is online; pass --force to disconnect and remove it`
	if code != 1 || out != "" || !strings.Contains(stderr, wantRefusal) {
		t.Fatalf("rm live1 = (%d, %q, %q); want exit 1 containing %q", code, out, stderr, wantRefusal)
	}
	r, _, _ = s.Mesh.Store.Room(room.ID)
	if _, ok := r.Node("live1"); !ok {
		t.Fatal("live1 was removed without --force")
	}

	// Online node rm with -f disconnects and removes live1.
	out, stderr, code = runSSH(t, c, "node rm -f live1")
	if code != 0 || stderr != "" || out != "removed live1\n" {
		t.Fatalf("rm -f live1 = (%d, %q, %q)", code, out, stderr)
	}
	waitFor(t, "live1 disconnected", func() bool {
		for _, on := range s.Mesh.Online(room.ID) {
			if on.Key == live1Key {
				return false
			}
		}
		return true
	})

	// Online node rm with --force after <name> disconnects and removes live2.
	out, stderr, code = runSSH(t, c, "node rm live2 --force")
	if code != 0 || stderr != "" || out != "removed live2\n" {
		t.Fatalf("rm live2 --force = (%d, %q, %q)", code, out, stderr)
	}
	waitFor(t, "live2 disconnected", func() bool { return len(s.Mesh.Online(room.ID)) == 0 })

	// Dual-key rm reports "(keeps ssh access)" and retains the device.
	out, stderr, code = runSSH(t, c, "node rm dual")
	if code != 0 || stderr != "" || out != "removed dual (keeps ssh access)\n" {
		t.Fatalf("rm dual = (%d, %q, %q)", code, out, stderr)
	}
	r, _, _ = s.Mesh.Store.Room(room.ID)
	if _, ok := r.Node("dual"); ok {
		t.Fatal("dual node still present after rm")
	}
	if _, ok := r.DeviceByKey(dualKey); !ok {
		t.Fatal("dual ssh device was lost after node rm")
	}

	// Validation errors -> exit 2 + usage.
	for _, tc := range []struct {
		cmd        string
		wantStderr string
	}{
		{"node rm", "missing node name"},
		{"node rm a b", `unexpected argument "b"`},
		{"node rm a --bogus", "unknown flag --bogus"},
	} {
		out, stderr, code := runSSH(t, c, tc.cmd)
		if code != 2 || out != "" || !strings.Contains(stderr, tc.wantStderr) || !strings.Contains(stderr, "node rm <name>") {
			t.Errorf("%q = (%d, %q, %q); want exit 2 containing %q and usage", tc.cmd, code, out, stderr, tc.wantStderr)
		}
	}

	// Business error: node not found -> exit 1.
	out, stderr, code = runSSH(t, c, "node rm ghost")
	if code != 1 || out != "" || !strings.Contains(stderr, store.ErrNoMember.Error()) {
		t.Errorf("rm ghost = (%d, %q, %q); want exit 1 containing %q", code, out, stderr, store.ErrNoMember.Error())
	}
}

func TestNodeAuthGates(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
		t.Fatal(err)
	}
	dualSigner, dualKey := mintSigner(t)
	if _, err := s.Mesh.AddDevice(room.ID, dualKey, "laptop", store.KindSSH); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, dualKey, "laptop"); err != nil {
		t.Fatal(err)
	}
	appSigner, appKey := mintSigner(t)
	appDev, err := s.Mesh.AddDevice(room.ID, appKey, "iphone", store.KindApp)
	if err != nil {
		t.Fatal(err)
	}
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	// Dual-key (KindSSH + node) is allowed to manage nodes.
	cDual := dialSSH(t, addr, dualSigner)
	out, stderr, code := runSSH(t, cDual, "node set gpu --note managed-by-dual")
	if code != 0 || stderr != "" || out != "updated gpu\n" {
		t.Fatalf("dual node set = (%d, %q, %q)", code, out, stderr)
	}

	// KindApp is refused at the front door by refusedApp.
	cApp := dialSSH(t, addr, appSigner)
	for _, cmd := range []string{"node", "node set gpu --note x", "node rm gpu"} {
		out, stderr, code := runSSH(t, cApp, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, "this key is a paired app") || !strings.Contains(stderr, `may not run "node"`) {
			t.Errorf("app %q = (%d, %q, %q); want refusedApp exit 1", cmd, code, out, stderr)
		}
	}

	// Defense-in-depth: direct cmdNode call with KindApp is refused with exit 1.
	{
		sess := &nodeTestSession{
			shellTestSession: shellTestSession{pk: appSigner.PublicKey()},
			raw:              "node set gpu --note x",
		}
		code := s.cmdNode(sess, []string{"set", "gpu", "--note", "x"}, store.LookupResult{Room: room, Device: &appDev}, true)
		if code != 1 || sess.out.Len() != 0 || !strings.Contains(sess.err.String(), "access-only") {
			t.Errorf("direct cmdNode(KindApp) = (%d, %q, %q); want exit 1 with access-only", code, sess.out.String(), sess.err.String())
		}
	}

	// Node-only key is refused with exit 1.
	cNode := dialSSH(t, addr, nodeSigner)
	for _, cmd := range []string{"node set gpu --note x", "node rm gpu"} {
		out, stderr, code := runSSH(t, cNode, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, "this key is node gpu, not a device; only an ssh device key may manage nodes") {
			t.Errorf("node-only %q = (%d, %q, %q); want exit 1", cmd, code, out, stderr)
		}
	}

	// Unknown key (not in a room) is refused with exit 1.
	cUnk := dialSSH(t, addr, unknownSigner)
	for _, cmd := range []string{"node set gpu --note x", "node rm gpu"} {
		out, stderr, code := runSSH(t, cUnk, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, "permission denied (this key is not in a room)") {
			t.Errorf("unknown %q = (%d, %q, %q); want exit 1", cmd, code, out, stderr)
		}
	}

	// Verify sshSigner still works and gpu was not mutated by refused callers.
	r, _, _ := s.Mesh.Store.Room(room.ID)
	if nd, ok := r.Node("gpu"); !ok || nd.Note != "managed-by-dual" {
		t.Fatalf("gpu after refused callers = (%+v, %v); want note %q", nd, ok, "managed-by-dual")
	}
	cSSH := dialSSH(t, addr, sshSigner)
	if out, stderr, code := runSSH(t, cSSH, "node rm gpu"); code != 0 || stderr != "" || out != "removed gpu\n" {
		t.Fatalf("ssh rm gpu = (%d, %q, %q)", code, out, stderr)
	}
}

type nodeTestSession struct {
	shellTestSession
	raw string
}

func (s *nodeTestSession) RawCommand() string { return s.raw }
