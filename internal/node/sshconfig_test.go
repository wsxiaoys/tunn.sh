package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedBlockWrite(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".ssh", "config")
	user := "Host myserver\n  HostName example.com\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := writeManagedBlock(path, "tunn.sh", "22", "~/.ssh/id_ed25519")
	if err != nil || !changed {
		t.Fatalf("first write: changed=%v err=%v", changed, err)
	}
	b, _ := os.ReadFile(path)
	got := string(b)
	for _, want := range []string{
		user,
		sshBlockStart,
		"Host tunn.sh\n",
		"  IdentityFile ~/.ssh/id_ed25519\n",
		"Host tunn.sh+*\n",
		"  ProxyJump tunn.sh\n",
		sshBlockEnd,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in:\n%s", want, got)
		}
	}
	// Backed up once, to the pre-managed content.
	bak, err := os.ReadFile(path + ".tunn.bak")
	if err != nil || string(bak) != user {
		t.Fatalf("backup = %q %v", bak, err)
	}
	// Idempotent: the same block writes nothing.
	changed, err = writeManagedBlock(path, "tunn.sh", "22", "~/.ssh/id_ed25519")
	if err != nil || changed {
		t.Fatalf("second write: changed=%v err=%v", changed, err)
	}
	if b2, _ := os.ReadFile(path); string(b2) != got {
		t.Fatalf("second write changed the file:\n%s", b2)
	}
	// A new identity replaces the block in place: still one block, user kept.
	changed, err = writeManagedBlock(path, "tunn.sh", "22", "~/.ssh/node")
	if err != nil || !changed {
		t.Fatalf("identity change: changed=%v err=%v", changed, err)
	}
	b3, _ := os.ReadFile(path)
	if n := strings.Count(string(b3), sshBlockStart); n != 1 {
		t.Fatalf("%d managed blocks:\n%s", n, b3)
	}
	if !strings.Contains(string(b3), "IdentityFile ~/.ssh/node") || strings.Contains(string(b3), "id_ed25519") {
		t.Fatalf("identity not replaced:\n%s", b3)
	}
	if !strings.Contains(string(b3), user) {
		t.Fatalf("user config lost:\n%s", b3)
	}
}

// A node with no explicit key still gets the `tunn.sh+*` jump, but pins no key.
func TestManagedBlockNoIdentity(t *testing.T) {
	block := managedBlock("tunn.sh", "22", "")
	if strings.Contains(block, "IdentityFile") {
		t.Errorf("empty identity should not pin a key:\n%s", block)
	}
	if !strings.Contains(block, "ProxyJump tunn.sh") {
		t.Errorf("tunn.sh+* should still jump:\n%s", block)
	}
	// The wildcard `Host tunn.sh+*` matches `Host tunn.sh` as a prefix, so the
	// outer entry is asserted by its whole line.
	if strings.Contains(block, "Host tunn.sh\n") {
		t.Errorf("no outer block when there is nothing to pin:\n%s", block)
	}
}

func TestManagedBlockPort(t *testing.T) {
	block := managedBlock("tunn.sh", "2222", "~/.ssh/id")
	if !strings.Contains(block, "Host tunn.sh\n  Port 2222\n  IdentityFile ~/.ssh/id\n") {
		t.Errorf("port not written:\n%s", block)
	}
}

// identityFile reads `ssh -G` output: the first IdentityFile that exists,
// else the first one listed.
func TestIdentityFile(t *testing.T) {
	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "ssh")
	writeFakeSSH(t, fake, "identityfile /nope/missing", "identityfile "+key)
	if got := identityFile([]string{fake}, "tunn.sh", "22"); got != key {
		t.Fatalf("identityFile = %q, want %q", got, key)
	}
	writeFakeSSH(t, fake, "identityfile /nope/missing")
	if got := identityFile([]string{fake}, "tunn.sh", "22"); got != "/nope/missing" {
		t.Fatalf("fallback identityFile = %q", got)
	}
	if got := identityFile(nil, "tunn.sh", "22"); got != "" {
		t.Fatalf("no ssh command should give no identity, got %q", got)
	}
}

func writeFakeSSH(t *testing.T, path string, lines ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	for _, l := range lines {
		b.WriteString("echo '" + l + "'\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestSkillMarkdown(t *testing.T) {
	md := SkillMarkdown("hazy-gecko-59")
	for _, want := range []string{
		"name: tunn",
		"managed-by: tunn connect",
		"(hazy-gecko-59)",
		"ssh tunn.sh info",
		"ssh tunn.sh+<name> '<cmd>'",
		"scp ./file tunn.sh+<name>:~/work/",
		"ssh -N -L <port>:127.0.0.1:<port> tunn.sh+<name>",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("skill missing %q", want)
		}
	}
	if strings.Contains(md, "{{room}}") {
		t.Error("room placeholder left in the skill")
	}
	// The documented target is the short form only: neither the -J form nor
	// its node+ prefix appears anywhere in the skill.
	for _, banned := range []string{"node+", "-J"} {
		if strings.Contains(md, banned) {
			t.Errorf("skill must not mention %q", banned)
		}
	}
}
