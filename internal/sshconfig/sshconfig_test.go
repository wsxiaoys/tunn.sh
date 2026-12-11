package sshconfig

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestBlockVariants(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(cfg); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("config mode = %v (err %v); want 0600", fi.Mode(), err)
		}
	}
}

// The snippet strips an old block and preserves the rest of the file.
func TestSnippetPreservesUserConfig(t *testing.T) {
	t.Parallel()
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

// DialBlock writes the direct ProxyCommand mode, omitting --relay for the
// default relay and including it for custom relays, and its installer is
// idempotent.
func TestDialBlock(t *testing.T) {
	t.Parallel()
	block := DialBlock("tunn.sh", "22", "~/.ssh/id")
	wantFull := BlockStart + "\n" +
		"Host tunn.sh\n" +
		"  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n" +
		"  IdentityFile ~/.ssh/id\n" +
		"Host *.tunn\n" +
		"  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n" +
		"  ServerAliveInterval 0\n" +
		"  IdentityFile ~/.ssh/id\n" +
		BlockEnd + "\n"
	if block != wantFull {
		t.Errorf("dial block mismatch:\ngot:\n%s\nwant:\n%s", block, wantFull)
	}
	for _, forbid := range []string{"sh -c", "ssh -W", "--relay"} {
		if strings.Contains(block, forbid) {
			t.Errorf("default dial block must not contain %q:\n%s", forbid, block)
		}
	}
	// Default relay without identity still emits Host tunn.sh with ProxyCommand
	// (and ServerAliveInterval 0 only on Host *.tunn).
	plain := DialBlock("tunn.sh", "22", "")
	wantPlain := BlockStart + "\n" +
		"Host tunn.sh\n" +
		"  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n" +
		"Host *.tunn\n" +
		"  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n" +
		"  ServerAliveInterval 0\n" +
		BlockEnd + "\n"
	if plain != wantPlain {
		t.Errorf("plain dial block mismatch:\ngot:\n%s\nwant:\n%s", plain, wantPlain)
	}
	// Custom relay on default port emits Host <relay> with ProxyCommand --relay.
	customDefault := DialBlock("relay.example.com", "22", "")
	wantCustomDefault := BlockStart + "\n" +
		"Host relay.example.com\n" +
		"  ProxyCommand ~/.local/bin/tunn dial --relay relay.example.com -- %h %p\n" +
		"Host *.tunn\n" +
		"  ProxyCommand ~/.local/bin/tunn dial --relay relay.example.com -- %h %p\n" +
		"  ServerAliveInterval 0\n" +
		BlockEnd + "\n"
	if customDefault != wantCustomDefault {
		t.Errorf("custom default-port dial block mismatch:\ngot:\n%s\nwant:\n%s", customDefault, wantCustomDefault)
	}
	if emptyRelay := DialBlock("", "22", ""); !strings.Contains(emptyRelay, "  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n") || strings.Contains(emptyRelay, "Host \n") {
		t.Errorf("empty relay dial block unexpected:\n%s", emptyRelay)
	}
	// Custom non-22 port: Host <relay> gets Port 2222 and NO ProxyCommand.
	custom := DialBlock("relay.example.com", "2222", "")
	wantCustom := BlockStart + "\n" +
		"Host relay.example.com\n" +
		"  Port 2222\n" +
		"Host *.tunn\n" +
		"  ProxyCommand ~/.local/bin/tunn dial --relay relay.example.com -- %h %p\n" +
		"  ServerAliveInterval 0\n" +
		BlockEnd + "\n"
	if custom != wantCustom {
		t.Errorf("custom non-22 dial block mismatch:\ngot:\n%s\nwant:\n%s", custom, wantCustom)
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
	t.Parallel()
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
	wantPC := "  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n"
	if runtime.GOOS == "windows" {
		wantPC = `tunn.exe" dial -- %h %p`
	}
	for _, want := range []string{user, BlockStart, wantPC, "  ProxyJump"} {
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
	t.Parallel()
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
	wantPC := "  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n"
	if runtime.GOOS == "windows" {
		wantPC = `tunn.exe" dial -- %h %p`
	}
	for _, want := range []string{"  Port 2222\n", "  IdentityFile ~/.ssh/id\n", wantPC} {
		if !strings.Contains(got, want) {
			t.Errorf("refreshed config missing %q:\n%s", want, got)
		}
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(cfg); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("config mode = %v (err %v); want 0600", fi.Mode(), err)
		}
	}
}

// Refresh upgrades a pre-migration managed block (`Host tunn.sh+*`) in place
// to `Host *.tunn` while preserving its pinned Port and IdentityFile.
func TestRefreshUpgradesLegacyPlusBlock(t *testing.T) {
	t.Parallel()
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
	wantPC := "  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n"
	if runtime.GOOS == "windows" {
		wantPC = `tunn.exe" dial -- %h %p`
	}
	for _, want := range []string{
		"Host mybox\n  HostName example.com\n",
		"Host tunn.sh\n",
		"  Port 2222\n",
		"  IdentityFile ~/.ssh/id_tunn\n",
		"Host *.tunn\n",
		wantPC,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("upgraded config missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Host tunn.sh+*") || strings.Contains(got, "sh -c") {
		t.Errorf("upgraded config still contains legacy block:\n%s", got)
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

func TestDialBlockForWindows(t *testing.T) {
	t.Parallel()
	blk := DialBlockFor("windows", "tunn.sh", "2222", "~/.ssh/id", `C:\Users\dev user\.cache\tunn.sh\tunn.exe`)
	for _, want := range []string{
		BlockStart,
		"Host tunn.sh\n",
		"  Port 2222\n",
		"  IdentityFile ~/.ssh/id\n",
		"Host *.tunn\n",
		`  ProxyCommand "C:/Users/dev user/.cache/tunn.sh/tunn.exe" dial -- %h %p` + "\n",
		"  ServerAliveInterval 0\n",
		BlockEnd,
	} {
		if !strings.Contains(blk, want) {
			t.Errorf("windows DialBlockFor missing %q:\n%s", want, blk)
		}
	}
	if strings.Contains(blk, "sh -c") || strings.Contains(blk, `\`) || strings.Contains(blk, "--relay") {
		t.Errorf("windows DialBlockFor must not contain sh -c, backslashes, or --relay:\n%s", blk)
	}
	custom := DialBlockFor("windows", "127.0.0.1", "2222", "", `C:\Users\dev user\.cache\tunn.sh\tunn.exe`)
	wantCustom := `  ProxyCommand "C:/Users/dev user/.cache/tunn.sh/tunn.exe" dial --relay 127.0.0.1 -- %h %p` + "\n"
	if !strings.Contains(custom, wantCustom) {
		t.Errorf("windows custom relay DialBlockFor missing %q:\n%s", wantCustom, custom)
	}
	// Default-port Windows DialBlockFor emits Host tunn.sh with ProxyCommand
	// and Host *.tunn with ProxyCommand + ServerAliveInterval 0.
	winDefault := DialBlockFor("windows", "tunn.sh", "22", "", `C:\Users\dev user\.cache\tunn.sh\tunn.exe`)
	wantWinDefault := BlockStart + "\n" +
		"Host tunn.sh\n" +
		`  ProxyCommand "C:/Users/dev user/.cache/tunn.sh/tunn.exe" dial -- %h %p` + "\n" +
		"Host *.tunn\n" +
		`  ProxyCommand "C:/Users/dev user/.cache/tunn.sh/tunn.exe" dial -- %h %p` + "\n" +
		"  ServerAliveInterval 0\n" +
		BlockEnd + "\n"
	if winDefault != wantWinDefault {
		t.Errorf("windows default-port DialBlockFor mismatch:\ngot:\n%s\nwant:\n%s", winDefault, wantWinDefault)
	}
	// Unix DialBlockFor matches DialBlock exactly.
	if got, want := DialBlockFor("linux", "tunn.sh", "22", "", "/unused"), DialBlock("tunn.sh", "22", ""); got != want {
		t.Errorf("linux DialBlockFor mismatch:\n%s\nwant\n%s", got, want)
	}
}

func TestInstallAndRefreshWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, ".ssh", "config")
	bin := `C:\Users\dev\.cache\tunn.sh\tunn.exe`

	// Creates ~/.ssh/config when absent.
	changed, err := installFor("windows", cfg, "tunn.sh", "2222", "", true, bin)
	if err != nil || !changed {
		t.Fatalf("initial installFor: changed=%v err=%v", changed, err)
	}
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	got := string(b)
	if strings.HasPrefix(got, "\xef\xbb\xbf") {
		t.Error("config must not have UTF-8 BOM")
	}
	if strings.Contains(got, "\r\n") {
		t.Error("config must use LF endings")
	}
	wantPC := `  ProxyCommand "C:/Users/dev/.cache/tunn.sh/tunn.exe" dial -- %h %p`
	if !strings.Contains(got, wantPC) || !strings.Contains(got, "  Port 2222\n") {
		t.Errorf("installed windows config unexpected:\n%s", got)
	}

	// Idempotent second install.
	if changed, err := installFor("windows", cfg, "tunn.sh", "2222", "", true, bin); err != nil || changed {
		t.Fatalf("second installFor: changed=%v err=%v, want false nil", changed, err)
	}

	// Install in --dial=false (ProxyJump) mode replaces the block and preserves
	// user content with CRLF/BOM normalized.
	withUser := "\xef\xbb\xbfHost mybox\r\n  HostName example.com\r\n\r\n" + got
	if err := os.WriteFile(cfg, []byte(withUser), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := installFor("windows", cfg, "tunn.sh", "22", "", false, bin); err != nil || !changed {
		t.Fatalf("ProxyJump installFor: changed=%v err=%v", changed, err)
	}
	b, _ = os.ReadFile(cfg)
	got = string(b)
	if strings.HasPrefix(got, "\xef\xbb\xbf") || strings.Contains(got, "\r\n") {
		t.Errorf("BOM or CRLF remained:\n%q", got)
	}
	if !strings.Contains(got, "Host mybox\n  HostName example.com\n") || !strings.Contains(got, "  ProxyJump tunn.sh\n") {
		t.Errorf("ProxyJump install unexpected:\n%s", got)
	}

	// Refresh on Windows preserves Windows ProxyCommand (and any pinned port/identity).
	if changed, err := refreshFor("windows", cfg, "tunn.sh", bin); err != nil || !changed {
		t.Fatalf("refreshFor windows: changed=%v err=%v", changed, err)
	}
	b, _ = os.ReadFile(cfg)
	got = string(b)
	if !strings.Contains(got, wantPC) || strings.Contains(got, "sh -c") {
		t.Errorf("refreshFor windows did not write Windows ProxyCommand:\n%s", got)
	}
	if changed, err := refreshFor("windows", cfg, "tunn.sh", bin); err != nil || changed {
		t.Fatalf("second refreshFor windows: changed=%v err=%v, want false nil", changed, err)
	}
}

func TestSnippetPS1(t *testing.T) {
	t.Parallel()
	s := SnippetPS1("tunn.sh", "2222", "")
	for _, want := range []string{
		"\n& {\n",
		"$ErrorActionPreference = 'Stop'",
		"Join-Path $env:USERPROFILE '.ssh'",
		BlockStart,
		BlockEnd,
		"Host tunn.sh",
		"  Port 2222",
		"  ProxyJump tunn.sh",
		"[Text.UTF8Encoding]::new($false)",
		"[IO.File]::WriteAllText(",
		"Move-Item -LiteralPath $tmp -Destination $cfg -Force",
		"\n'@\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("SnippetPS1 missing %q:\n%s", want, s)
		}
	}
	if !strings.HasSuffix(s, "\n}\n") {
		t.Errorf("SnippetPS1 must end with closing scriptblock:\n%s", s)
	}
	if strings.Index(s, "& {") > strings.Index(s, "$ErrorActionPreference = 'Stop'") {
		t.Errorf("$ErrorActionPreference must be scoped inside & { ... }:\n%s", s)
	}
}

func TestRemove(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")

	// Missing file -> (false, nil).
	if removed, err := Remove(cfg); err != nil || removed {
		t.Fatalf("Remove missing: removed=%v err=%v, want false nil", removed, err)
	}

	// File without managed block -> (false, nil), untouched.
	user := "Host mybox\n  HostName 10.0.0.1\n"
	if err := os.WriteFile(cfg, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := Remove(cfg); err != nil || removed {
		t.Fatalf("Remove without block: removed=%v err=%v, want false nil", removed, err)
	}
	if b, _ := os.ReadFile(cfg); string(b) != user {
		t.Fatalf("file changed unexpectedly:\n%q", string(b))
	}

	// Managed block at end -> removed cleanly, user config preserved without trailing blank lines.
	withEnd := Replace(user, DialBlock("tunn.sh", "22", ""))
	if err := os.WriteFile(cfg, []byte(withEnd), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := Remove(cfg); err != nil || !removed {
		t.Fatalf("Remove at end: removed=%v err=%v, want true nil", removed, err)
	}
	if b, _ := os.ReadFile(cfg); string(b) != user {
		t.Fatalf("after Remove at end:\ngot:  %q\nwant: %q", string(b), user)
	}

	// Managed block in middle -> surrounding blocks preserved with single blank line.
	after := "Host other\n  HostName 10.0.0.2\n"
	inMiddle := user + "\n" + DialBlock("tunn.sh", "22", "") + "\n" + after
	if err := os.WriteFile(cfg, []byte(inMiddle), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := Remove(cfg); err != nil || !removed {
		t.Fatalf("Remove in middle: removed=%v err=%v, want true nil", removed, err)
	}
	wantMiddle := user + "\n" + after
	if b, _ := os.ReadFile(cfg); string(b) != wantMiddle {
		t.Fatalf("after Remove in middle:\ngot:  %q\nwant: %q", string(b), wantMiddle)
	}

	// Managed block only -> empty file.
	if err := os.WriteFile(cfg, []byte(DialBlock("tunn.sh", "22", "")), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := Remove(cfg); err != nil || !removed {
		t.Fatalf("Remove only block: removed=%v err=%v, want true nil", removed, err)
	}
	if b, _ := os.ReadFile(cfg); string(b) != "" {
		t.Fatalf("after Remove only block: got %q, want empty", string(b))
	}

	// Second call is a no-op.
	if removed, err := Remove(cfg); err != nil || removed {
		t.Fatalf("second Remove: removed=%v err=%v, want false nil", removed, err)
	}
}
