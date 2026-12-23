package server

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/store"
)

func runSSHWithStdin(t *testing.T, c *gossh.Client, cmd, stdin string) (stdout, stderr string, code int) {
	t.Helper()
	sess, err := c.NewSession()
	if err != nil {
		t.Fatalf("NewSession(%q): %v", cmd, err)
	}
	defer sess.Close()
	sess.Stdin = strings.NewReader(stdin)
	var outBuf, errBuf bytes.Buffer
	sess.Stdout = &outBuf
	sess.Stderr = &errBuf
	err = sess.Run(cmd)
	if err != nil {
		var exitErr *gossh.ExitError
		if ok := asExitError(err, &exitErr); ok {
			return outBuf.String(), errBuf.String(), exitErr.ExitStatus()
		}
		t.Fatalf("Run(%q): %v", cmd, err)
	}
	return outBuf.String(), errBuf.String(), 0
}

func asExitError(err error, target **gossh.ExitError) bool {
	if ee, ok := err.(*gossh.ExitError); ok {
		*target = ee
		return true
	}
	return false
}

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
		if code != 0 || stderr != "" || !strings.Contains(out, "node <command>") || !strings.Contains(out, "add ") || !strings.Contains(out, "edit ") || !strings.Contains(out, "revoke ") {
			t.Errorf("%q = (%d, %q, %q); want exit 0 with node usage", cmd, code, out, stderr)
		}
	}

	// Subcommand help works for both room members and unknown keys without mutating.
	for _, cl := range []struct {
		name string
		run  func(string) (string, string, int)
	}{
		{"device", func(cmd string) (string, string, int) { return runSSH(t, c, cmd) }},
		{"unknown", func(cmd string) (string, string, int) { return runSSH(t, cu, cmd) }},
	} {
		for _, tc := range []struct {
			cmd  string
			want []string
		}{
			{"node add --help", []string{"node add", "--key", "--name", "--note", "--restricted", "--json"}},
			{"node add -h", []string{"node add"}},
			{"node edit --help", []string{"node edit <name>", "--name", "--note", "--restricted", "device entry"}},
			{"node edit box1 -h", []string{"node edit <name>"}},
			{"node revoke --help", []string{"node revoke <name>", "--json"}},
			{"node revoke box1 -h", []string{"node revoke <name>"}},
		} {
			out, stderr, code := cl.run(tc.cmd)
			if code != 0 || stderr != "" {
				t.Errorf("%s %q = (%d, %q, %q); want exit 0", cl.name, tc.cmd, code, out, stderr)
				continue
			}
			for _, w := range tc.want {
				if !strings.Contains(out, w) {
					t.Errorf("%s %q output missing %q: %q", cl.name, tc.cmd, w, out)
				}
			}
		}
	}

	// Hard break: node set and node rm are gone (unknown subcommand -> exit 2).
	for _, cmd := range []string{"node set box1 --note hi", "node rm box1", "node bogus"} {
		out, stderr, code := runSSH(t, c, cmd)
		if code != 2 || out != "" || !strings.Contains(stderr, "unknown node subcommand") || !strings.Contains(stderr, "node <command>") {
			t.Errorf("%q = (%d, %q, %q); want exit 2 with usage", cmd, code, out, stderr)
		}
	}
}

func TestNodeAddEditRevoke(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	sshSigner, sshKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(sshKey)
	if err != nil {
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

	// node add from --key with multi-word --note, --restricted, --json.
	k1 := testKey(t)
	out, stderr, code := runSSH(t, c, "node add --key "+k1+" --name gpu1 --note rack 3 gpu box --restricted --json")
	if code != 0 || stderr != "" {
		t.Fatalf("node add --key = (%d, %q, %q)", code, out, stderr)
	}
	var added nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &added); err != nil {
		t.Fatalf("unmarshal node add json: %v (%q)", err, out)
	}
	if added.Name != "gpu1" || added.Note != "rack 3 gpu box" || !added.Restricted || added.Fingerprint == "" {
		t.Fatalf("node add json = %+v", added)
	}
	nd1 := mustNode("gpu1")
	if nd1.Note != "rack 3 gpu box" || !nd1.Restricted {
		t.Fatalf("stored node gpu1 = %+v", nd1)
	}

	// node add from stdin (one line) when --key is omitted.
	k2 := testKey(t)
	out, stderr, code = runSSHWithStdin(t, c, "node add --name stdinbox --note from stdin --json", k2+" extra-comment\nsecond-line-ignored\n")
	if code != 0 || stderr != "" {
		t.Fatalf("node add stdin = (%d, %q, %q)", code, out, stderr)
	}
	var added2 nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &added2); err != nil {
		t.Fatalf("unmarshal stdin node json: %v (%q)", err, out)
	}
	if added2.Name != "stdinbox" || added2.Note != "from stdin" || added2.Restricted {
		t.Fatalf("stdin node json = %+v", added2)
	}

	// node edit: rename, update note, set restricted=false, --json.
	out, stderr, code = runSSH(t, c, "node edit gpu1 --name gpu2 --note primary box --restricted=false --json")
	if code != 0 || stderr != "" {
		t.Fatalf("node edit = (%d, %q, %q)", code, out, stderr)
	}
	var edited nodeJSON
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &edited); err != nil {
		t.Fatalf("unmarshal node edit json: %v (%q)", err, out)
	}
	if edited.Name != "gpu2" || edited.Note != "primary box" || edited.Restricted {
		t.Fatalf("node edit json = %+v", edited)
	}

	// Clear note with --note "" and --note=.
	out, stderr, code = runSSH(t, c, `node edit gpu2 --note ""`)
	if code != 0 || stderr != "" || out != "updated gpu2\n" {
		t.Fatalf(`node edit --note "" = (%d, %q, %q)`, code, out, stderr)
	}
	if got := mustNode("gpu2").Note; got != "" {
		t.Fatalf("note after clear = %q, want empty", got)
	}

	if _, _, code := runSSH(t, c, "node edit gpu2 --note temp --restricted=true"); code != 0 {
		t.Fatalf("re-set note+restricted failed: %d", code)
	}
	if !mustNode("gpu2").Restricted || mustNode("gpu2").Note != "temp" {
		t.Fatalf("gpu2 after re-set = %+v", mustNode("gpu2"))
	}
	out, stderr, code = runSSH(t, c, "node edit gpu2 --note=")
	if code != 0 || stderr != "" || out != "updated gpu2\n" {
		t.Fatalf("node edit --note= = (%d, %q, %q)", code, out, stderr)
	}
	if got := mustNode("gpu2").Note; got != "" {
		t.Fatalf("note after --note= = %q, want empty", got)
	}

	// Dual-key rename updates both node and device entries.
	dualKey := testKey(t)
	if _, err := s.Mesh.AddDevice(room.ID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Mesh.AddNode(room.ID, dualKey, "dual"); err != nil {
		t.Fatal(err)
	}
	out, stderr, code = runSSH(t, c, "node edit dual --name dual2")
	if code != 0 || stderr != "" || out != "renamed dual -> dual2\n" {
		t.Fatalf("dual rename = (%d, %q, %q)", code, out, stderr)
	}
	r, _, _ := s.Mesh.Store.Room(room.ID)
	if nd, ok := r.Node("dual2"); !ok || nd.Key != dualKey {
		t.Fatalf("dual node after rename = (%+v, %v)", nd, ok)
	}
	if dev, ok := r.Device("dual2"); !ok || dev.Key != dualKey {
		t.Fatalf("dual device after rename = (%+v, %v)", dev, ok)
	}

	// node revoke on dual key keeps device access.
	out, stderr, code = runSSH(t, c, "node revoke dual2 --json")
	if code != 0 || stderr != "" {
		t.Fatalf("node revoke dual2 = (%d, %q, %q)", code, out, stderr)
	}
	var rev struct {
		Name    string `json:"name"`
		Revoked bool   `json:"revoked"`
	}
	if err := json.Unmarshal([]byte(strings.TrimSpace(out)), &rev); err != nil {
		t.Fatalf("unmarshal revoke json: %v (%q)", err, out)
	}
	if rev.Name != "dual2" || !rev.Revoked {
		t.Fatalf("revoke json = %+v", rev)
	}
	r, _, _ = s.Mesh.Store.Room(room.ID)
	if _, ok := r.Node("dual2"); ok {
		t.Fatal("dual2 node still present after revoke")
	}
	if _, ok := r.DeviceByKey(dualKey); !ok {
		t.Fatal("dual2 device lost after node revoke")
	}

	// node revoke on online node always revokes and disconnects without --force.
	connectFakeNode(t, s, k1)
	waitFor(t, "gpu2 online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })
	out, stderr, code = runSSH(t, c, "node revoke gpu2")
	if code != 0 || stderr != "" || out != "revoked node gpu2\n" {
		t.Fatalf("revoke online gpu2 = (%d, %q, %q)", code, out, stderr)
	}
	waitFor(t, "gpu2 disconnected", func() bool { return len(s.Mesh.Online(room.ID)) == 0 })
}

func TestNodeValidationAndAuthGates(t *testing.T) {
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
	nodeSigner, nodeKey := mintSigner(t)
	if _, err := s.Mesh.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	unknownSigner, _ := mintSigner(t)

	c := dialSSH(t, addr, sshSigner)

	// Usage / flag errors -> exit 2.
	for _, tc := range []struct {
		cmd        string
		wantStderr string
	}{
		{"node add --bogus", "unknown flag --bogus"},
		{"node add --key", "--key requires a value"},
		{"node edit", "missing node name"},
		{"node edit box1", "at least one of --name, --note, or --restricted is required"},
		{"node edit box1 --restricted=maybe", "boolean"},
		{"node edit box1 --bogus", "unknown flag --bogus"},
		{"node revoke", "missing node name"},
		{"node revoke box1 --force", "unknown flag --force"},
		{"node revoke box1 -f", "unknown flag -f"},
		{"node revoke box1 extra", `unexpected argument "extra"`},
	} {
		out, stderr, code := runSSH(t, c, tc.cmd)
		if code != 2 || out != "" || !strings.Contains(stderr, tc.wantStderr) {
			t.Errorf("%q = (%d, %q, %q); want exit 2 containing %q", tc.cmd, code, out, stderr, tc.wantStderr)
		}
	}

	// Store / business errors -> exit 1.
	for _, tc := range []struct {
		cmd        string
		wantStderr string
	}{
		{"node edit nope --note hi", store.ErrNoMember.Error()},
		{"node edit box1 --name box2", store.ErrNameTaken.Error()},
		{"node edit box1 --name BAD_NAME", store.ErrBadName.Error()},
		{"node revoke ghost", store.ErrNoMember.Error()},
	} {
		out, stderr, code := runSSH(t, c, tc.cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, tc.wantStderr) {
			t.Errorf("%q = (%d, %q, %q); want exit 1 containing %q", tc.cmd, code, out, stderr, tc.wantStderr)
		}
	}

	// Auth gates: node-only key and unknown key -> exit 1.
	cNode := dialSSH(t, addr, nodeSigner)
	for _, cmd := range []string{
		"node add --key " + testKey(t) + " --name x",
		"node edit gpu --note x",
		"node revoke gpu",
	} {
		out, stderr, code := runSSH(t, cNode, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, "not a device") {
			t.Errorf("node-only %q = (%d, %q, %q); want exit 1", cmd, code, out, stderr)
		}
	}

	cUnk := dialSSH(t, addr, unknownSigner)
	for _, cmd := range []string{
		"node add --key " + testKey(t) + " --name x",
		"node edit gpu --note x",
		"node revoke gpu",
	} {
		out, stderr, code := runSSH(t, cUnk, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, "not in a room") {
			t.Errorf("unknown %q = (%d, %q, %q); want exit 1", cmd, code, out, stderr)
		}
	}
}

func TestAtomicSSHMutationsSingleRev(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	adminSigner, _ := mintSigner(t)
	c := dialSSH(t, addr, adminSigner)

	// 1. room create --name must commit at Rev == 1.
	out, stderr, code := runSSH(t, c, "room create --name my-laptop --json")
	if code != 0 || stderr != "" {
		t.Fatalf("room create = (%d, %q, %q)", code, out, stderr)
	}
	var created struct {
		Room string `json:"room"`
		Self string `json:"self"`
		Rev  uint64 `json:"rev"`
	}
	if err := json.Unmarshal([]byte(out), &created); err != nil {
		t.Fatalf("unmarshal room create: %v (%q)", err, out)
	}
	if created.Self != "my-laptop" || created.Rev != 1 {
		t.Fatalf("room create = %+v, want self=my-laptop rev=1", created)
	}

	// 2. node add with --name, --note, --restricted must bump Rev exactly once (1 -> 2).
	nodeKey := testKey(t)
	out, stderr, code = runSSH(t, c, "node add --key "+nodeKey+" --name box1 --note initial --restricted --json")
	if code != 0 || stderr != "" {
		t.Fatalf("node add = (%d, %q, %q)", code, out, stderr)
	}
	room, ok, err := s.Mesh.Store.Room(created.Room)
	if err != nil || !ok {
		t.Fatalf("Room: ok=%v err=%v", ok, err)
	}
	if room.Rev != 2 {
		t.Fatalf("Rev after node add --name --note --restricted = %d, want 2", room.Rev)
	}
	nd, exists := room.Node("box1")
	if !exists || nd.Note != "initial" || !nd.Restricted {
		t.Fatalf("added node = (%+v, %v), want box1/initial/restricted", nd, exists)
	}

	// 3. node edit with --name, --note, --restricted must bump Rev exactly once (2 -> 3).
	out, stderr, code = runSSH(t, c, "node edit box1 --name box2 --note updated --restricted=false --json")
	if code != 0 || stderr != "" {
		t.Fatalf("node edit = (%d, %q, %q)", code, out, stderr)
	}
	room, _, _ = s.Mesh.Store.Room(created.Room)
	if room.Rev != 3 {
		t.Fatalf("Rev after combined node edit = %d, want 3", room.Rev)
	}
	nd, exists = room.Node("box2")
	if !exists || nd.Note != "updated" || nd.Restricted {
		t.Fatalf("edited node = (%+v, %v), want box2/updated/unrestricted", nd, exists)
	}

	// 4. True no-op node edit must not bump Rev (stays 3).
	out, stderr, code = runSSH(t, c, "node edit box2 --name box2 --note updated --restricted=false --json")
	if code != 0 || stderr != "" {
		t.Fatalf("no-op node edit = (%d, %q, %q)", code, out, stderr)
	}
	room, _, _ = s.Mesh.Store.Room(created.Room)
	if room.Rev != 3 {
		t.Fatalf("Rev after no-op node edit = %d, want 3", room.Rev)
	}
}
