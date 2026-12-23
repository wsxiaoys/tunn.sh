//go:build unix

package node

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/sshconfig"
)

func TestManagedBlockWrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), ".ssh", "config")
	incPath := sshconfig.IncludePath(path)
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
	wantCfg := sshconfig.IncludeDirective(path) + "\n\n" + user
	if string(b) != wantCfg {
		t.Errorf("config mismatch:\ngot:\n%q\nwant:\n%q", string(b), wantCfg)
	}
	ib, err := os.ReadFile(incPath)
	if err != nil {
		t.Fatalf("read include file: %v", err)
	}
	gotInc := string(ib)
	for _, want := range []string{
		sshBlockStart,
		"Host tunn.sh\n",
		"  IdentityFile ~/.ssh/id_ed25519\n",
		"Host *.tunn\n",
		"  ProxyCommand",
		sshBlockEnd,
	} {
		if !strings.Contains(gotInc, want) {
			t.Errorf("missing %q in:\n%s", want, gotInc)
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
	if b2, _ := os.ReadFile(path); string(b2) != wantCfg {
		t.Fatalf("second write changed the config:\n%s", b2)
	}
	if ib2, _ := os.ReadFile(incPath); string(ib2) != gotInc {
		t.Fatalf("second write changed the include file:\n%s", ib2)
	}
	// A new identity replaces the include file in place: still one Include, user kept.
	changed, err = writeManagedBlock(path, "tunn.sh", "22", "~/.ssh/node")
	if err != nil || !changed {
		t.Fatalf("identity change: changed=%v err=%v", changed, err)
	}
	b3, _ := os.ReadFile(path)
	if string(b3) != wantCfg {
		t.Fatalf("config changed unexpectedly:\n%s", b3)
	}
	ib3, _ := os.ReadFile(incPath)
	if n := strings.Count(string(ib3), sshBlockStart); n != 1 {
		t.Fatalf("%d managed blocks:\n%s", n, ib3)
	}
	if !strings.Contains(string(ib3), "IdentityFile ~/.ssh/node") || strings.Contains(string(ib3), "id_ed25519") {
		t.Fatalf("identity not replaced:\n%s", ib3)
	}
}

// A node with no explicit key still gets both the `Host tunn.sh` and `*.tunn`
// dial entries, but pins no key.
func TestManagedBlockNoIdentity(t *testing.T) {
	t.Parallel()
	block := managedBlock("tunn.sh", "22", "")
	if strings.Contains(block, "IdentityFile") {
		t.Errorf("empty identity should not pin a key:\n%s", block)
	}
	if !strings.Contains(block, "Host tunn.sh\n  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n") {
		t.Errorf("Host tunn.sh should dial:\n%s", block)
	}
	if !strings.Contains(block, "Host *.tunn\n  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n  ServerAliveInterval 0\n  UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts\n") {
		t.Errorf("*.tunn should dial with managed UserKnownHostsFile:\n%s", block)
	}
}

func TestManagedBlockPort(t *testing.T) {
	t.Parallel()
	block := managedBlock("tunn.sh", "2222", "~/.ssh/id")
	if !strings.Contains(block, "Host tunn.sh\n  Port 2222\n  IdentityFile ~/.ssh/id\n") {
		t.Errorf("port not written:\n%s", block)
	}
}

// identityFile reads `ssh -G` output: the first IdentityFile that exists,
// else the first one listed.
func TestIdentityFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "ssh")
	writeFakeSSH(t, fake, "identityfile /nope/missing", "identityfile "+key)
	if got := identityFile([]string{"/bin/sh", fake}, "tunn.sh", "22"); got != key {
		t.Fatalf("identityFile = %q, want %q", got, key)
	}
	writeFakeSSH(t, fake, "identityfile /nope/missing")
	if got := identityFile([]string{"/bin/sh", fake}, "tunn.sh", "22"); got != "/nope/missing" {
		t.Fatalf("fallback identityFile = %q", got)
	}
	if got := identityFile(nil, "tunn.sh", "22"); got != "" {
		t.Fatalf("no ssh command should give no identity, got %q", got)
	}
}

func TestIdentityFilePreservesTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(home, "ssh")
	writeFakeSSH(t, fake, "identityfile ~/.ssh/id_missing", "identityfile ~/.ssh/id_ed25519")
	if got := identityFile([]string{"/bin/sh", fake}, "tunn.sh", "22"); got != "~/.ssh/id_ed25519" {
		t.Fatalf("identityFile = %q, want %q (unexpanded ~ token)", got, "~/.ssh/id_ed25519")
	}
}

func writeFakeSSH(t *testing.T, path string, lines ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	for _, l := range lines {
		b.WriteString("echo '" + l + "'\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}
