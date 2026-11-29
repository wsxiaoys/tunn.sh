package sshconfig

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestBlockVariants(t *testing.T) {
	full := Block("tunn.sh", "2222", "~/.ssh/id")
	for _, want := range []string{
		BlockStart,
		"Host tunn.sh\n",
		"  Port 2222\n",
		"  IdentityFile ~/.ssh/id\n",
		"Host tunn.sh+*\n",
		"  ProxyJump tunn.sh\n",
		BlockEnd,
	} {
		if !strings.Contains(full, want) {
			t.Errorf("full block missing %q:\n%s", want, full)
		}
	}

	// Port 22 and no identity: the wildcard alone is the whole block.
	plain := Block("tunn.sh", "22", "")
	if strings.Contains(plain, "Port") || strings.Contains(plain, "IdentityFile") {
		t.Errorf("port 22 / no identity should not pin anything:\n%s", plain)
	}
	if !strings.Contains(plain, "Host tunn.sh+*\n  ProxyJump tunn.sh\n") {
		t.Errorf("plain block should jump:\n%s", plain)
	}
	if strings.Contains(plain, "Host tunn.sh\n") {
		t.Errorf("no outer Host entry when there is nothing to pin:\n%s", plain)
	}

	// An identity pins the outer host even on the default port.
	ident := Block("tunn.sh", "22", "~/.ssh/id")
	if strings.Contains(ident, "Port") {
		t.Errorf("port 22 should be omitted:\n%s", ident)
	}
	if !strings.Contains(ident, "Host tunn.sh\n  IdentityFile ~/.ssh/id\n") {
		t.Errorf("identity should pin the outer host:\n%s", ident)
	}
}

func TestReplace(t *testing.T) {
	user := "Host myserver\n  HostName example.com\n"
	block := Block("tunn.sh", "22", "~/.ssh/id")
	got := Replace(user, block)
	if !strings.Contains(got, user) || !strings.Contains(got, block) {
		t.Fatalf("Replace dropped content:\n%s", got)
	}
	// Idempotent: replacing the block with itself changes nothing.
	if again := Replace(got, block); again != got {
		t.Fatalf("Replace not idempotent:\n%q\n%q", got, again)
	}
	// A new block replaces the old in place; the rest is preserved.
	next := Block("tunn.sh", "2222", "~/.ssh/node")
	got2 := Replace(got, next)
	if n := strings.Count(got2, BlockStart); n != 1 {
		t.Fatalf("%d blocks:\n%s", n, got2)
	}
	if !strings.Contains(got2, user) || !strings.Contains(got2, next) {
		t.Fatalf("Replace lost content:\n%s", got2)
	}
}

// The served snippet installs the block and is idempotent: running it twice
// leaves exactly one managed block.
func TestSnippetIdempotent(t *testing.T) {
	home := t.TempDir()
	script := Snippet("tunn.sh", "22", "~/.ssh/id")
	runSnippet(t, home, script)
	runSnippet(t, home, script)

	cfg := filepath.Join(home, ".ssh", "config")
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{BlockStart, BlockEnd} {
		if n := strings.Count(string(b), marker); n != 1 {
			t.Fatalf("%d %q markers after two runs:\n%s", n, marker, b)
		}
	}
	for _, want := range []string{"Host tunn.sh+*", "ProxyJump tunn.sh", "IdentityFile ~/.ssh/id"} {
		if !strings.Contains(string(b), want) {
			t.Errorf("snippet output missing %q:\n%s", want, b)
		}
	}
	if fi, err := os.Stat(cfg); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %v (err %v); want 0600", fi.Mode(), err)
	}
}

// The snippet strips an old block and preserves the rest of the file.
func TestSnippetPreservesUserConfig(t *testing.T) {
	home := t.TempDir()
	cfg := filepath.Join(home, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	user := "Host myserver\n  HostName example.com\n"
	os.WriteFile(cfg, []byte(user+Block("tunn.sh", "22", "")), 0o600)

	runSnippet(t, home, Snippet("tunn.sh", "22", "~/.ssh/id"))
	b, _ := os.ReadFile(cfg)
	if !strings.Contains(string(b), user) {
		t.Errorf("user config lost:\n%s", b)
	}
	if n := strings.Count(string(b), BlockStart); n != 1 {
		t.Errorf("%d blocks:\n%s", n, b)
	}
	if !strings.Contains(string(b), "IdentityFile ~/.ssh/id") {
		t.Errorf("new block not written:\n%s", b)
	}
}

// DialBlock writes the ProxyCommand mode, whose guard falls back to `ssh -W`
// when the tunn client is missing, and whose installer is idempotent.
func TestDialBlock(t *testing.T) {
	block := DialBlock("tunn.sh", "22", "~/.ssh/id")
	for _, want := range []string{
		BlockStart,
		"Host tunn.sh+*\n",
		"  ProxyCommand sh -c ",
		`dial --relay tunn.sh "$1" "$2"`,
		`ssh -W "$1:$2" tunn.sh`,
		"  IdentityFile ~/.ssh/id\n",
		BlockEnd,
	} {
		if !strings.Contains(block, want) {
			t.Errorf("dial block missing %q:\n%s", want, block)
		}
	}
	home := t.TempDir()
	script := InstallScript("tunn.sh", block)
	runSnippet(t, home, script)
	runSnippet(t, home, script)
	b, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), BlockStart); n != 1 {
		t.Fatalf("%d blocks after two installs:\n%s", n, b)
	}
	if !strings.Contains(string(b), "ProxyCommand") {
		t.Errorf("installer did not write the dial block:\n%s", b)
	}
}

func runSnippet(t *testing.T, home, script string) {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Env = append(os.Environ(), "HOME="+home)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("snippet: %v\n%s", err, out)
	}
}
