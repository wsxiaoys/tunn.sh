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
		"Host *.tunn\n",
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
	if !strings.Contains(plain, "Host *.tunn\n  ProxyJump tunn.sh\n") {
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
	for _, want := range []string{"Host *.tunn", "ProxyJump tunn.sh", "IdentityFile ~/.ssh/id"} {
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
		"Host *.tunn\n",
		"  ProxyCommand sh -c ",
		`dial --relay tunn.sh -- "$1" "$2"`,
		`ssh -W "$1:$2" tunn.sh`,
		"  ServerAliveInterval 0\n",
		"  IdentityFile ~/.ssh/id\n",
		BlockEnd,
	} {
		if !strings.Contains(block, want) {
			t.Errorf("dial block missing %q:\n%s", want, block)
		}
	}
	if strings.Contains(Block("tunn.sh", "22", ""), "ServerAliveInterval") {
		t.Errorf("the ProxyJump block must not disable OpenSSH keepalive:\n%s", Block("tunn.sh", "22", ""))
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

// Refresh rewrites the managed block in place with the dial block, keeping
// any IdentityFile/Port the old block pinned. It is a no-op when the block is
// absent and idempotent once current.
func TestRefresh(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")

	// No managed block: a no-op that leaves the file untouched.
	user := "Host myserver\n  HostName example.com\n"
	if err := os.WriteFile(cfg, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := Refresh(cfg, "tunn.sh"); err != nil || changed {
		t.Fatalf("absent block: changed=%v err=%v, want false nil", changed, err)
	}
	if b, _ := os.ReadFile(cfg); string(b) != user {
		t.Fatalf("absent-block refresh rewrote the file:\n%s", b)
	}

	// A pinned ProxyJump block (no identity): refresh to the dial block,
	// flipped with no IdentityFile carried over.
	pinned := user + "\n" + Block("tunn.sh", "22", "")
	if err := os.WriteFile(cfg, []byte(pinned), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := Refresh(cfg, "tunn.sh")
	if err != nil || !changed {
		t.Fatalf("refresh: changed=%v err=%v, want true nil", changed, err)
	}
	b, _ := os.ReadFile(cfg)
	got := string(b)
	for _, want := range []string{user, BlockStart, "  ProxyCommand sh -c ", `dial --relay tunn.sh`, "  ProxyJump"} {
		if want == "  ProxyJump" {
			if strings.Contains(got, want) {
				t.Errorf("refresh left the ProxyJump block in place:\n%s", got)
			}
			continue
		}
		if !strings.Contains(got, want) {
			t.Errorf("refreshed config missing %q:\n%s", want, got)
		}
	}
	if n := strings.Count(got, BlockStart); n != 1 {
		t.Errorf("%d managed blocks:\n%s", n, got)
	}

	// Idempotent: a second refresh changes nothing.
	if changed, err := Refresh(cfg, "tunn.sh"); err != nil || changed {
		t.Fatalf("second refresh: changed=%v err=%v, want false nil", changed, err)
	}
}

// Refresh carries an existing IdentityFile and Port from the old managed
// block into the fresh dial block (a dual-role node/caller machine).
func TestRefreshPreservesIdentityAndPort(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	old := Block("tunn.sh", "2222", "~/.ssh/id")
	if err := os.WriteFile(cfg, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := Refresh(cfg, "tunn.sh"); err != nil || !changed {
		t.Fatalf("refresh: changed=%v err=%v, want true nil", changed, err)
	}
	b, _ := os.ReadFile(cfg)
	got := string(b)
	for _, want := range []string{"  Port 2222\n", "  IdentityFile ~/.ssh/id\n", "  ProxyCommand sh -c "} {
		if !strings.Contains(got, want) {
			t.Errorf("refreshed config missing %q:\n%s", want, got)
		}
	}
	if fi, err := os.Stat(cfg); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode = %v (err %v); want 0600", fi.Mode(), err)
	}
}

// Refresh upgrades a pre-migration managed block (`Host tunn.sh+*`) in place
// to `Host *.tunn` while preserving its pinned Port and IdentityFile.
func TestRefreshUpgradesLegacyPlusBlock(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	legacy := strings.Join([]string{
		"Host mybox",
		"  HostName example.com",
		"",
		BlockStart,
		"Host tunn.sh",
		"  Port 2222",
		"  IdentityFile ~/.ssh/id_tunn",
		"Host tunn.sh+*",
		"  ProxyCommand sh -c 'exec tunn dial --relay tunn.sh \"$1\" \"$2\"' sh %h %p",
		"  ServerAliveInterval 0",
		"  IdentityFile ~/.ssh/id_tunn",
		BlockEnd,
		"",
	}, "\n")
	if err := os.WriteFile(cfg, []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := Refresh(cfg, "tunn.sh")
	if err != nil || !changed {
		t.Fatalf("refresh legacy: changed=%v err=%v, want true nil", changed, err)
	}
	b, _ := os.ReadFile(cfg)
	got := string(b)
	for _, want := range []string{
		"Host mybox\n  HostName example.com\n",
		"Host tunn.sh\n",
		"  Port 2222\n",
		"  IdentityFile ~/.ssh/id_tunn\n",
		"Host *.tunn\n",
		`dial --relay tunn.sh -- "$1" "$2"`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("upgraded config missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Host tunn.sh+*") {
		t.Errorf("upgraded config still contains legacy Host tunn.sh+*:\n%s", got)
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
