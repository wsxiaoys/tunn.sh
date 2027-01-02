package sshconfig

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"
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

// The served snippet installs config.d/tunn.conf + Include and is idempotent:
// running it twice leaves exactly one Include line and one managed file.
func TestSnippetIdempotent(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	script := Snippet("tunn.sh", "22", "~/.ssh/id")
	runSnippet(t, home, script)
	runSnippet(t, home, script)

	cfg := filepath.Join(home, ".ssh", "config")
	wantInc := wantSHIncludeLine(cfg)
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != wantInc+"\n" {
		t.Fatalf("config after two runs:\ngot:  %q\nwant: %q", string(b), wantInc+"\n")
	}
	inc := IncludePath(cfg)
	ib, err := os.ReadFile(inc)
	if err != nil {
		t.Fatal(err)
	}
	for _, marker := range []string{BlockStart, BlockEnd} {
		if n := strings.Count(string(ib), marker); n != 1 {
			t.Fatalf("%d %q markers after two runs:\n%s", n, marker, ib)
		}
	}
	for _, want := range []string{"Host *.tunn", "ProxyJump tunn.sh", "IdentityFile ~/.ssh/id"} {
		if !strings.Contains(string(ib), want) {
			t.Errorf("include file missing %q:\n%s", want, ib)
		}
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{cfg, inc} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode = %v (err %v); want 0600", p, fi.Mode(), err)
			}
		}
	}
}

// The snippet migrates a legacy inline block to config.d/tunn.conf + Include
// at the top and preserves the rest of the file (and respects a user-placed
// Include line on subsequent runs).
func TestSnippetPreservesUserConfig(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	cfg := filepath.Join(home, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	user := "Host myserver\n  HostName example.com\n"
	os.WriteFile(cfg, []byte(user+"\n"+Block("tunn.sh", "22", "")), 0o600)

	runSnippet(t, home, Snippet("tunn.sh", "22", "~/.ssh/id"))
	wantInc := wantSHIncludeLine(cfg)
	b, _ := os.ReadFile(cfg)
	wantCfg := wantInc + "\n\n" + user
	if string(b) != wantCfg {
		t.Errorf("migrated config mismatch:\ngot:\n%q\nwant:\n%q", string(b), wantCfg)
	}
	ib, err := os.ReadFile(IncludePath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(ib), "IdentityFile ~/.ssh/id") {
		t.Errorf("new include file not written:\n%s", ib)
	}

	// If the user moves Include below a custom override, re-running preserves it.
	reordered := "Host foo.tunn\n  User alice\n\nHost *\n\n" + wantInc + "\n\n" + user
	os.WriteFile(cfg, []byte(reordered), 0o600)
	runSnippet(t, home, Snippet("tunn.sh", "22", "~/.ssh/id"))
	b2, _ := os.ReadFile(cfg)
	if string(b2) != reordered {
		t.Errorf("reordered Include was not preserved:\ngot:\n%q\nwant:\n%q", string(b2), reordered)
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
		"  UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts\n" +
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
		"  UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts\n" +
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
		"  UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts\n" +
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
		"  UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts\n" +
		BlockEnd + "\n"
	if custom != wantCustom {
		t.Errorf("custom non-22 dial block mismatch:\ngot:\n%s\nwant:\n%s", custom, wantCustom)
	}
	if strings.Contains(Block("tunn.sh", "22", ""), "ServerAliveInterval") {
		t.Errorf("the ProxyJump block must not disable OpenSSH keepalive:\n%s", Block("tunn.sh", "22", ""))
	}
	if strings.Contains(Block("tunn.sh", "22", ""), "UserKnownHostsFile") {
		t.Errorf("the ProxyJump block must not set UserKnownHostsFile:\n%s", Block("tunn.sh", "22", ""))
	}
	home := t.TempDir()
	script := InstallScript("tunn.sh", block)
	runSnippet(t, home, script)
	runSnippet(t, home, script)
	cfg := filepath.Join(home, ".ssh", "config")
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(b), wantSHIncludeLine(cfg)); n != 1 {
		t.Fatalf("%d Include lines after two installs:\n%s", n, b)
	}
	ib, err := os.ReadFile(IncludePath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(ib), BlockStart); n != 1 {
		t.Fatalf("%d blocks after two installs:\n%s", n, ib)
	}
	if !strings.Contains(string(ib), "ProxyCommand") {
		t.Errorf("installer did not write the dial block:\n%s", ib)
	}
}

// Refresh migrates a legacy inline managed block to config.d/tunn.conf +
// Include, refreshes config.d/tunn.conf in place, keeps any IdentityFile/Port
// the old block pinned, is a no-op when absent, and is idempotent once current.
func TestRefresh(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	inc := IncludePath(cfg)

	// No managed block or include file: a no-op that leaves the file untouched.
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
	if _, err := os.Stat(inc); !os.IsNotExist(err) {
		t.Fatalf("absent-block refresh created include file: %v", err)
	}

	// A legacy inline ProxyJump block (no identity): refresh migrates it to
	// config.d/tunn.conf (dial block) and replaces inline block with Include.
	pinned := user + "\n" + Block("tunn.sh", "22", "")
	if err := os.WriteFile(cfg, []byte(pinned), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := Refresh(cfg, "tunn.sh")
	if err != nil || !changed {
		t.Fatalf("refresh: changed=%v err=%v, want true nil", changed, err)
	}
	b, _ := os.ReadFile(cfg)
	wantCfg := IncludeDirective(cfg) + "\n\n" + user
	if string(b) != wantCfg {
		t.Fatalf("migrated config mismatch:\ngot:\n%q\nwant:\n%q", string(b), wantCfg)
	}
	ib, err := os.ReadFile(inc)
	if err != nil {
		t.Fatal(err)
	}
	got := string(ib)
	wantPC := "  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n"
	if runtime.GOOS == "windows" {
		wantPC = `tunn.exe" dial -- %h %p`
	}
	if !strings.Contains(got, BlockStart) || !strings.Contains(got, wantPC) || strings.Contains(got, "  ProxyJump") {
		t.Errorf("refreshed include file unexpected:\n%s", got)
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
	inc := IncludePath(cfg)
	old := Block("tunn.sh", "2222", "~/.ssh/id")
	if err := os.WriteFile(cfg, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := Refresh(cfg, "tunn.sh"); err != nil || !changed {
		t.Fatalf("refresh: changed=%v err=%v, want true nil", changed, err)
	}
	b, _ := os.ReadFile(cfg)
	if string(b) != IncludeDirective(cfg)+"\n" {
		t.Fatalf("migrated config = %q, want %q", string(b), IncludeDirective(cfg)+"\n")
	}
	ib, err := os.ReadFile(inc)
	if err != nil {
		t.Fatal(err)
	}
	got := string(ib)
	wantPC := "  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n"
	if runtime.GOOS == "windows" {
		wantPC = `tunn.exe" dial -- %h %p`
	}
	for _, want := range []string{"  Port 2222\n", "  IdentityFile ~/.ssh/id\n", wantPC} {
		if !strings.Contains(got, want) {
			t.Errorf("refreshed include file missing %q:\n%s", want, got)
		}
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{cfg, inc} {
			if fi, err := os.Stat(p); err != nil || fi.Mode().Perm() != 0o600 {
				t.Errorf("%s mode = %v (err %v); want 0600", p, fi.Mode(), err)
			}
		}
	}
}

// Refresh upgrades a pre-migration managed block (`Host tunn.sh+*`) to
// `Host *.tunn` inside config.d/tunn.conf while preserving its pinned Port
// and IdentityFile.
func TestRefreshUpgradesLegacyPlusBlock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	inc := IncludePath(cfg)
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
	wantCfg := IncludeDirective(cfg) + "\n\nHost mybox\n  HostName example.com\n"
	if string(b) != wantCfg {
		t.Fatalf("migrated config mismatch:\ngot:\n%q\nwant:\n%q", string(b), wantCfg)
	}
	ib, err := os.ReadFile(inc)
	if err != nil {
		t.Fatal(err)
	}
	got := string(ib)
	wantPC := "  ProxyCommand ~/.local/bin/tunn dial -- %h %p\n"
	if runtime.GOOS == "windows" {
		wantPC = `tunn.exe" dial -- %h %p`
	}
	for _, want := range []string{
		"Host tunn.sh\n",
		"  Port 2222\n",
		"  IdentityFile ~/.ssh/id_tunn\n",
		"Host *.tunn\n",
		wantPC,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("upgraded include file missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Host tunn.sh+*") || strings.Contains(got, "sh -c") {
		t.Errorf("upgraded include file still contains legacy block:\n%s", got)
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

// wantSHIncludeLine returns the Include line BlockInstaller is expected to
// emit for cfg on this host. On Windows (Git Bash), getent is absent and ~$u
// yields empty, so the sh snippet cannot detect HOME != pw_dir and keeps the
// relative IncludeLine.
func wantSHIncludeLine(cfg string) string {
	if runtime.GOOS == "windows" {
		return IncludeLine
	}
	return IncludeDirective(cfg)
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
		"  UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts\n",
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
		"  UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts\n" +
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
	inc := IncludePath(cfg)
	bin := `C:\Users\dev\.cache\tunn.sh\tunn.exe`

	// Creates ~/.ssh/config + ~/.ssh/config.d/tunn.conf when absent.
	changed, err := installSplitFor("windows", cfg, "tunn.sh", "2222", HostIdentity{}, HostIdentity{}, true, bin)
	if err != nil || !changed {
		t.Fatalf("initial installSplitFor: changed=%v err=%v", changed, err)
	}
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	wantWinInc := includeDirectiveFor("windows", cfg, defaultSSHDir("windows"))
	if string(b) != wantWinInc+"\n" {
		t.Fatalf("config = %q, want %q", string(b), wantWinInc+"\n")
	}
	ib, err := os.ReadFile(inc)
	if err != nil {
		t.Fatal(err)
	}
	got := string(ib)
	if strings.HasPrefix(got, "\xef\xbb\xbf") {
		t.Error("include file must not have UTF-8 BOM")
	}
	if strings.Contains(got, "\r\n") {
		t.Error("include file must use LF endings")
	}
	wantPC := `  ProxyCommand "C:/Users/dev/.cache/tunn.sh/tunn.exe" dial -- %h %p`
	if !strings.Contains(got, wantPC) || !strings.Contains(got, "  Port 2222\n") {
		t.Errorf("installed windows include file unexpected:\n%s", got)
	}

	// Idempotent second install.
	if changed, err := installSplitFor("windows", cfg, "tunn.sh", "2222", HostIdentity{}, HostIdentity{}, true, bin); err != nil || changed {
		t.Fatalf("second installSplitFor: changed=%v err=%v, want false nil", changed, err)
	}

	// Install in --dial=false (ProxyJump) mode migrates a legacy inline block
	// and preserves user content with CRLF/BOM normalized.
	withUser := "\xef\xbb\xbfHost mybox\r\n  HostName example.com\r\n\r\n" + got
	if err := os.WriteFile(cfg, []byte(withUser), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := installSplitFor("windows", cfg, "tunn.sh", "22", HostIdentity{}, HostIdentity{}, false, bin); err != nil || !changed {
		t.Fatalf("ProxyJump installSplitFor: changed=%v err=%v", changed, err)
	}
	b, _ = os.ReadFile(cfg)
	gotCfg := string(b)
	if strings.HasPrefix(gotCfg, "\xef\xbb\xbf") || strings.Contains(gotCfg, "\r\n") {
		t.Errorf("BOM or CRLF remained:\n%q", gotCfg)
	}
	wantCfg := wantWinInc + "\n\nHost mybox\n  HostName example.com\n"
	if gotCfg != wantCfg {
		t.Errorf("ProxyJump config mismatch:\ngot:\n%q\nwant:\n%q", gotCfg, wantCfg)
	}
	ib, _ = os.ReadFile(inc)
	if !strings.Contains(string(ib), "  ProxyJump tunn.sh\n") {
		t.Errorf("ProxyJump include file unexpected:\n%s", ib)
	}

	// Refresh on Windows preserves Windows ProxyCommand (and any pinned port/identity).
	if changed, err := refreshFor("windows", cfg, "tunn.sh", bin); err != nil || !changed {
		t.Fatalf("refreshFor windows: changed=%v err=%v", changed, err)
	}
	ib, _ = os.ReadFile(inc)
	got = string(ib)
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
		"Join-Path $sshDir 'config.d'",
		"Join-Path $incDir 'tunn.conf'",
		IncludeLine,
		BlockStart,
		BlockEnd,
		"Host tunn.sh",
		"  Port 2222",
		"  ProxyJump tunn.sh",
		"[Text.UTF8Encoding]::new($false)",
		"[IO.File]::WriteAllText(",
		"Move-Item -LiteralPath $tmp -Destination $cfg -Force",
		"$bytes[0] -eq 0xFF -and $bytes[1] -eq 0xFE",
		"$bytes[0] -eq 0xFE -and $bytes[1] -eq 0xFF",
		"$line.Trim() -eq $start",
		"if ($cfgExists -and $hasInc -and -not $stripped -and -not $hasBOM)",
		"\n'@\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("SnippetPS1 missing %q:\n%s", want, s)
		}
	}
	if strings.Contains(s, `$rawOrig.Contains("`+"`r`n"+`")`) {
		t.Errorf("SnippetPS1 must not reject untouched CRLF files:\n%s", s)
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
	inc := IncludePath(cfg)

	// Missing file -> (false, nil).
	if removed, err := Remove(cfg); err != nil || removed {
		t.Fatalf("Remove missing: removed=%v err=%v, want false nil", removed, err)
	}

	// File without managed include or block -> (false, nil), untouched.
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

	// New Include layout -> removes include file AND Include line cleanly.
	if changed, err := Install(cfg, "tunn.sh", "22", "", true, ""); err != nil || !changed {
		t.Fatalf("Install: changed=%v err=%v", changed, err)
	}
	if removed, err := Remove(cfg); err != nil || !removed {
		t.Fatalf("Remove Include layout: removed=%v err=%v, want true nil", removed, err)
	}
	if _, err := os.Stat(inc); !os.IsNotExist(err) {
		t.Fatalf("include file still exists after Remove: %v", err)
	}
	if b, _ := os.ReadFile(cfg); string(b) != user {
		t.Fatalf("after Remove Include layout:\ngot:  %q\nwant: %q", string(b), user)
	}

	// Legacy managed block at end -> removed cleanly, user config preserved.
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

	// Legacy managed block in middle -> surrounding blocks preserved with single blank line.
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

	// Include line only -> empty file.
	if err := os.WriteFile(cfg, []byte(IncludeLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if removed, err := Remove(cfg); err != nil || !removed {
		t.Fatalf("Remove only include: removed=%v err=%v, want true nil", removed, err)
	}
	if b, _ := os.ReadFile(cfg); string(b) != "" {
		t.Fatalf("after Remove only include: got %q, want empty", string(b))
	}

	// Second call is a no-op.
	if removed, err := Remove(cfg); err != nil || removed {
		t.Fatalf("second Remove: removed=%v err=%v, want false nil", removed, err)
	}
}

func TestOpenSSHResolvesInclude(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix ssh -G check")
	}
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh not in PATH")
	}
	// Use a path with spaces and invoke ssh with a different HOME to prove
	// IncludeDirective resolves reliably even when $HOME != pw_dir.
	base := t.TempDir()
	home := filepath.Join(base, "my home")
	cfg := filepath.Join(home, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	// User defines a per-node User override in ~/.ssh/config; Include at top
	// provides ProxyCommand and ServerAliveInterval 0 without clobbering User.
	user := "Host gpu.tunn\n  User alice\n"
	if err := os.WriteFile(cfg, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Install(cfg, "tunn.sh", "22", "", true, ""); err != nil {
		t.Fatal(err)
	}
	otherHome := filepath.Join(base, "other")
	if err := os.MkdirAll(otherHome, 0o700); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("ssh", "-F", cfg, "-G", "gpu.tunn")
	cmd.Env = append(os.Environ(), "HOME="+otherHome)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("ssh -G failed: %v\n%s", err, out)
	}
	got := string(out)
	for _, want := range []string{
		"user alice\n",
		"proxycommand ~/.local/bin/tunn dial -- %h %p\n",
		"serveraliveinterval 0\n",
		"userknownhostsfile ",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ssh -G output missing %q:\n%s", want, got)
		}
	}
}

func TestIncludeDirective(t *testing.T) {
	t.Parallel()
	// Matching real ssh dir -> portable relative IncludeLine.
	if got := includeDirectiveFor("linux", "/home/alice/.ssh/config", "/home/alice/.ssh"); got != IncludeLine {
		t.Errorf("matching unix dir = %q, want %q", got, IncludeLine)
	}
	if got := includeDirectiveFor("windows", `C:\Users\Alice\.ssh\config`, `c:\users\alice\.ssh`); got != IncludeLine {
		t.Errorf("matching windows dir = %q, want %q", got, IncludeLine)
	}
	// Mismatched dir (container/sandbox/custom -F) -> absolute Include path.
	if got := includeDirectiveFor("linux", "/tmp/sandbox/.ssh/config", "/root/.ssh"); got != "Include /tmp/sandbox/.ssh/config.d/tunn.conf" {
		t.Errorf("mismatched unix dir = %q", got)
	}
	if got := includeDirectiveFor("windows", `D:\sandbox\.ssh\config`, `C:\Users\Alice\.ssh`); got != "Include D:/sandbox/.ssh/config.d/tunn.conf" {
		t.Errorf("mismatched windows dir = %q", got)
	}
	// Spaces in path -> quoted absolute Include path.
	if got := includeDirectiveFor("linux", "/tmp/my sandbox/.ssh/config", "/root/.ssh"); got != `Include "/tmp/my sandbox/.ssh/config.d/tunn.conf"` {
		t.Errorf("spaced unix path = %q", got)
	}
	if got := includeDirectiveFor("windows", `D:\my sandbox\.ssh\config`, `C:\Users\Alice\.ssh`); got != `Include "D:/my sandbox/.ssh/config.d/tunn.conf"` {
		t.Errorf("spaced windows path = %q", got)
	}

	// Switching between relative and absolute Include replaces in place (no duplicate).
	incPath := "/tmp/sandbox/.ssh/config.d/tunn.conf"
	absLine := "Include " + incPath
	switched, _ := ensureIncludeForPath("linux", IncludeLine+"\n\nHost a\n  HostName b\n", absLine, incPath)
	wantSwitched := absLine + "\n\nHost a\n  HostName b\n"
	if switched != wantSwitched {
		t.Errorf("relative->absolute switch:\ngot:  %q\nwant: %q", switched, wantSwitched)
	}
	switchedBack, _ := ensureIncludeForPath("linux", switched, IncludeLine, incPath)
	wantBack := IncludeLine + "\n\nHost a\n  HostName b\n"
	if switchedBack != wantBack {
		t.Errorf("absolute->relative switch:\ngot:  %q\nwant: %q", switchedBack, wantBack)
	}
}

func TestKnownHostsDirective(t *testing.T) {
	t.Parallel()
	// Empty dataDir -> default ~ form.
	if got := knownHostsDirectiveFor("linux", "", "/home/alice/.ssh"); got != "UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts" {
		t.Errorf("empty dataDir = %q", got)
	}
	// Matching default home -> portable ~ form.
	if got := knownHostsDirectiveFor("linux", "/home/alice/.local/share/tunn.sh", "/home/alice/.ssh"); got != "UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts" {
		t.Errorf("matching unix home = %q", got)
	}
	if got := knownHostsDirectiveFor("windows", `C:\Users\Alice\.local\share\tunn.sh`, `c:\users\alice\.ssh`); got != "UserKnownHostsFile ~/.local/share/tunn.sh/known_hosts" {
		t.Errorf("matching windows home = %q", got)
	}
	// Custom TUNN_DATA / XDG_DATA_HOME / $HOME != pw_dir -> explicit path.
	if got := knownHostsDirectiveFor("linux", "/tmp/sandbox/data", "/root/.ssh"); got != "UserKnownHostsFile /tmp/sandbox/data/known_hosts" {
		t.Errorf("custom unix dataDir = %q", got)
	}
	if got := knownHostsDirectiveFor("windows", `D:\sandbox\data`, `C:\Users\Alice\.ssh`); got != "UserKnownHostsFile D:/sandbox/data/known_hosts" {
		t.Errorf("custom windows dataDir = %q", got)
	}
	// Spaces in path -> quoted explicit path.
	if got := knownHostsDirectiveFor("linux", "/tmp/my sandbox/data", "/root/.ssh"); got != `UserKnownHostsFile "/tmp/my sandbox/data/known_hosts"` {
		t.Errorf("spaced unix dataDir = %q", got)
	}
	if got := knownHostsDirectiveFor("windows", `D:\my sandbox\data`, `C:\Users\Alice\.ssh`); got != `UserKnownHostsFile "D:/my sandbox/data/known_hosts"` {
		t.Errorf("spaced windows dataDir = %q", got)
	}
}

func TestInstallRespectsCustomTunnData(t *testing.T) {
	// Not parallel: uses t.Setenv("TUNN_DATA", ...).
	base := t.TempDir()
	dataDir := filepath.Join(base, "my data")
	t.Setenv("TUNN_DATA", dataDir)

	cfg := filepath.Join(base, ".ssh", "config")
	if _, err := Install(cfg, "tunn.sh", "22", "", true, ""); err != nil {
		t.Fatalf("Install: %v", err)
	}
	ib, err := os.ReadFile(IncludePath(cfg))
	if err != nil {
		t.Fatal(err)
	}
	wantLine := formatKnownHostsLine(filepath.Join(dataDir, "known_hosts"))
	if !strings.Contains(string(ib), "  "+wantLine+"\n") {
		t.Errorf("installed include file missing %q:\n%s", wantLine, string(ib))
	}

	// Refresh also preserves the custom TUNN_DATA path.
	if changed, err := Refresh(cfg, "tunn.sh"); err != nil || changed {
		t.Fatalf("Refresh after Install: changed=%v err=%v, want false nil", changed, err)
	}
}

func TestEdgeCasesOrphanEndAndUnterminatedBlock(t *testing.T) {
	t.Parallel()
	// Orphan BlockEnd before a valid managed block must not prevent stripping.
	orphan := "# stray\n" + BlockEnd + "\nHost keep\n  HostName 1.2.3.4\n\n" + Block("tunn.sh", "22", "")
	got := EnsureInclude(orphan)
	if strings.Contains(got, BlockStart) || strings.Contains(got, "ProxyJump") {
		t.Fatalf("valid block after orphan BlockEnd was not stripped:\n%s", got)
	}
	if !strings.Contains(got, "Host keep\n  HostName 1.2.3.4\n") {
		t.Fatalf("user config lost:\n%s", got)
	}

	// Unterminated legacy block must not lose subsequent lines.
	unterm := BlockStart + "\nHost broken\nHost keep\n  HostName 1.2.3.4\n"
	gotUnterm := EnsureInclude(unterm)
	if !strings.Contains(gotUnterm, "Host keep\n  HostName 1.2.3.4\n") {
		t.Fatalf("unterminated block dropped user config:\n%s", gotUnterm)
	}

	// Refresh also handles orphan BlockEnd before valid legacy block.
	dir := t.TempDir()
	cfg := filepath.Join(dir, "config")
	if err := os.WriteFile(cfg, []byte(orphan), 0o600); err != nil {
		t.Fatal(err)
	}
	if changed, err := Refresh(cfg, "tunn.sh"); err != nil || !changed {
		t.Fatalf("Refresh with orphan BlockEnd: changed=%v err=%v", changed, err)
	}
	if b, _ := os.ReadFile(cfg); strings.Contains(string(b), BlockStart) {
		t.Fatalf("Refresh did not migrate block after orphan BlockEnd:\n%s", b)
	}
}

func TestSnippetEdgeCasesCRLFAndUnterminatedAndSymlink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix sh snippet test")
	}
	// 1. CRLF + UTF-8 BOM with existing Include must not duplicate Include.
	home := t.TempDir()
	cfg := filepath.Join(home, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	// Run once to learn what inc_line this environment produces.
	runSnippet(t, home, Snippet("tunn.sh", "22", ""))
	firstBytes, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	incLine := strings.TrimSpace(string(firstBytes))
	crlfBOM := "\xef\xbb\xbf" + incLine + "\r\n\r\nHost mybox\r\n  HostName example.com\r\n"
	if err := os.WriteFile(cfg, []byte(crlfBOM), 0o600); err != nil {
		t.Fatal(err)
	}
	runSnippet(t, home, Snippet("tunn.sh", "22", ""))
	b, _ := os.ReadFile(cfg)
	if n := strings.Count(string(b), incLine); n != 1 {
		t.Fatalf("expected 1 Include line after CRLF+BOM, got %d:\n%q", n, string(b))
	}
	if strings.Contains(string(b), "\r") || strings.HasPrefix(string(b), "\xef\xbb\xbf") {
		t.Fatalf("CRLF or BOM not normalized:\n%q", string(b))
	}

	// 2. Unterminated legacy block must not delete trailing user config.
	unterm := BlockStart + "\nHost broken\nHost important\n  HostName 10.0.0.9\n"
	if err := os.WriteFile(cfg, []byte(unterm), 0o600); err != nil {
		t.Fatal(err)
	}
	runSnippet(t, home, Snippet("tunn.sh", "22", ""))
	b2, _ := os.ReadFile(cfg)
	if !strings.Contains(string(b2), "Host important\n  HostName 10.0.0.9\n") {
		t.Fatalf("unterminated legacy block lost user config:\n%s", b2)
	}

	// 3. Symlinked ~/.ssh/config already containing incLine is not replaced.
	homeSym := t.TempDir()
	sshDir := filepath.Join(homeSym, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	// Run once in a throwaway file to get exact inc_line for homeSym, then replace with symlink.
	runSnippet(t, homeSym, Snippet("tunn.sh", "22", ""))
	symCfg := filepath.Join(sshDir, "config")
	symIncLineBytes, _ := os.ReadFile(symCfg)
	symIncLine := strings.TrimSpace(string(symIncLineBytes))
	target := filepath.Join(homeSym, "dotfiles_ssh_config")
	if err := os.WriteFile(target, []byte(symIncLine+"\n\nHost dotfile\n  HostName 1.2.3.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(symCfg); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, symCfg); err != nil {
		t.Fatal(err)
	}
	runSnippet(t, homeSym, Snippet("tunn.sh", "22", ""))
	fi, err := os.Lstat(symCfg)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("symlinked ~/.ssh/config was replaced with a regular file")
	}
}

func TestIdentityFileOmittedAndSpacedRoundTrip(t *testing.T) {
	t.Parallel()

	// 1. Routing-only block (empty identity) omits IdentityFile completely and
	// Refresh keeps it omitted.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".ssh", "config")
	if _, err := installSplitFor("unix", cfgPath, "tunn.sh", "", HostIdentity{}, HostIdentity{}, true, ""); err != nil {
		t.Fatalf("installSplitFor empty identity: %v", err)
	}
	incBytes, err := os.ReadFile(IncludePath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(incBytes), "IdentityFile") {
		t.Fatalf("routing-only tunn.conf must not contain IdentityFile:\n%s", string(incBytes))
	}
	if _, err := refreshFor("unix", cfgPath, "tunn.sh", ""); err != nil {
		t.Fatalf("refreshFor empty identity: %v", err)
	}
	incAfter, err := os.ReadFile(IncludePath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(incAfter), "IdentityFile") {
		t.Fatalf("Refresh added IdentityFile to routing-only tunn.conf:\n%s", string(incAfter))
	}

	// 2. Spaced Windows path is normalized to forward slashes, double-quoted,
	// and round-trips through Refresh with changed == false (no double-quoting).
	winDir := t.TempDir()
	winCfg := filepath.Join(winDir, ".ssh", "config")
	winKey := `C:\Users\Alice Smith\.local\share\tunn.sh\host_ed25519`
	winBin := `C:\Users\Alice Smith\.cache\tunn.sh\tunn.exe`
	if _, err := installSplitFor("windows", winCfg, "tunn.sh", "", HostIdentity{File: winKey}, HostIdentity{File: winKey}, true, winBin); err != nil {
		t.Fatalf("installSplitFor windows spaced identity: %v", err)
	}
	winInc, err := os.ReadFile(IncludePath(winCfg))
	if err != nil {
		t.Fatal(err)
	}
	wantLine := `  IdentityFile "C:/Users/Alice Smith/.local/share/tunn.sh/host_ed25519"` + "\n"
	if strings.Count(string(winInc), wantLine) != 2 {
		t.Fatalf("expected 2 occurrences of %q in windows tunn.conf:\n%s", wantLine, string(winInc))
	}
	changed, err := refreshFor("windows", winCfg, "tunn.sh", winBin)
	if err != nil {
		t.Fatalf("refreshFor windows spaced identity: %v", err)
	}
	if changed {
		after, _ := os.ReadFile(IncludePath(winCfg))
		t.Fatalf("Refresh unexpectedly changed spaced identity tunn.conf:\nbefore:\n%s\nafter:\n%s", string(winInc), string(after))
	}
}

func TestInstalledIdentity(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".ssh", "config")

	if id, ok := InstalledIdentity(cfgPath); ok || id != "" {
		t.Fatalf("InstalledIdentity(missing) = (%q, %v), want (\"\", false)", id, ok)
	}

	if _, err := installSplitFor("unix", cfgPath, "tunn.sh", "", HostIdentity{}, HostIdentity{}, true, ""); err != nil {
		t.Fatal(err)
	}
	if id, ok := InstalledIdentity(cfgPath); !ok || id != "" {
		t.Fatalf("InstalledIdentity(routing-only) = (%q, %v), want (\"\", true)", id, ok)
	}

	spaced := `C:/Users/Alice Smith/.local/share/tunn.sh/host_ed25519`
	if _, err := installSplitFor("windows", cfgPath, "tunn.sh", "", HostIdentity{File: spaced}, HostIdentity{File: spaced}, true, ""); err != nil {
		t.Fatal(err)
	}
	if id, ok := InstalledIdentity(cfgPath); !ok || id != spaced {
		t.Fatalf("InstalledIdentity(spaced) = (%q, %v), want (%q, true)", id, ok, spaced)
	}
}

func TestDialBlockSplitCombinations(t *testing.T) {
	t.Parallel()

	hostKey := "/home/dev/.local/share/tunn.sh/host_ed25519"
	iso := IsolatedIdentity(hostKey)
	if empty := IsolatedIdentity("   "); empty != (HostIdentity{}) {
		t.Fatalf("IsolatedIdentity(blank) = %+v, want zero value", empty)
	}

	splitStanzas := func(t *testing.T, blk string) (relayStanza, targetStanza string) {
		t.Helper()
		i := strings.Index(blk, "Host *.tunn\n")
		if i < 0 {
			t.Fatalf("missing Host *.tunn stanza:\n%s", blk)
		}
		return blk[:i], blk[i:]
	}

	cases := []struct {
		name       string
		relayID    HostIdentity
		targetID   HostIdentity
		wantRelay  bool
		wantTarget bool
	}{
		{
			name:       "neither_pinned",
			relayID:    HostIdentity{},
			targetID:   HostIdentity{},
			wantRelay:  false,
			wantTarget: false,
		},
		{
			name:       "target_only_pinned_device_unrestricted",
			relayID:    HostIdentity{},
			targetID:   iso,
			wantRelay:  false,
			wantTarget: true,
		},
		{
			name:       "both_pinned_headless_unrestricted",
			relayID:    iso,
			targetID:   iso,
			wantRelay:  true,
			wantTarget: true,
		},
		{
			name:       "relay_only_pinned",
			relayID:    iso,
			targetID:   HostIdentity{},
			wantRelay:  true,
			wantTarget: false,
		},
		{
			name:       "blank_file_omits_orphan_isolated_flags",
			relayID:    HostIdentity{File: " ", IdentitiesOnly: true, IdentityAgent: "none"},
			targetID:   HostIdentity{File: "", IdentitiesOnly: true, IdentityAgent: "none"},
			wantRelay:  false,
			wantTarget: false,
		},
	}

	wantLines := "  IdentityFile " + hostKey + "\n  IdentitiesOnly yes\n  IdentityAgent none\n"
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			blk := DialBlockSplit("tunn.sh", "", tc.relayID, tc.targetID)
			relayPart, targetPart := splitStanzas(t, blk)

			if tc.wantRelay {
				if !strings.Contains(relayPart, wantLines) {
					t.Errorf("Host tunn.sh missing isolated identity lines:\n%s", relayPart)
				}
			} else {
				for _, forbid := range []string{"IdentityFile", "IdentitiesOnly", "IdentityAgent"} {
					if strings.Contains(relayPart, forbid) {
						t.Errorf("Host tunn.sh unexpectedly contains %q:\n%s", forbid, relayPart)
					}
				}
			}

			if tc.wantTarget {
				if !strings.Contains(targetPart, wantLines) {
					t.Errorf("Host *.tunn missing isolated identity lines:\n%s", targetPart)
				}
			} else {
				for _, forbid := range []string{"IdentityFile", "IdentitiesOnly", "IdentityAgent"} {
					if strings.Contains(targetPart, forbid) {
						t.Errorf("Host *.tunn unexpectedly contains %q:\n%s", forbid, targetPart)
					}
				}
			}
		})
	}
}

func TestRefreshPreservesSplitIdentitiesAndWindowsSpaces(t *testing.T) {
	t.Parallel()

	// 1. Unix split block: Host tunn.sh routing-only, Host *.tunn isolated host_ed25519.
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, ".ssh", "config")
	hostKey := "/Users/alice/.local/share/tunn.sh/host_ed25519"
	if changed, err := installSplitFor("unix", cfgPath, "tunn.sh", "", HostIdentity{}, IsolatedIdentity(hostKey), true, ""); err != nil || !changed {
		t.Fatalf("installSplitFor unix: changed=%v err=%v", changed, err)
	}
	before, err := os.ReadFile(IncludePath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	// Refresh must be an idempotent no-op and must NOT copy IdentityFile into Host tunn.sh.
	if changed, err := refreshFor("unix", cfgPath, "tunn.sh", ""); err != nil || changed {
		after, _ := os.ReadFile(IncludePath(cfgPath))
		t.Fatalf("refreshFor unix split: changed=%v err=%v\nbefore:\n%s\nafter:\n%s", changed, err, before, after)
	}
	idx := strings.Index(string(before), "Host *.tunn\n")
	if idx < 0 {
		t.Fatalf("missing Host *.tunn:\n%s", before)
	}
	relayPart, targetPart := string(before)[:idx], string(before)[idx:]
	if strings.Contains(relayPart, "IdentityFile") || strings.Contains(relayPart, "IdentitiesOnly") || strings.Contains(relayPart, "IdentityAgent") {
		t.Fatalf("Host tunn.sh leaked identity directives:\n%s", relayPart)
	}
	wantTarget := "  IdentityFile " + hostKey + "\n  IdentitiesOnly yes\n  IdentityAgent none\n"
	if !strings.Contains(targetPart, wantTarget) {
		t.Fatalf("Host *.tunn missing isolated identity directives:\n%s", targetPart)
	}

	// 2. Non-default port with split block preserves Port + split identities.
	portDir := t.TempDir()
	portCfg := filepath.Join(portDir, ".ssh", "config")
	if _, err := installSplitFor("unix", portCfg, "tunn.sh", "2222", HostIdentity{}, IsolatedIdentity(hostKey), true, ""); err != nil {
		t.Fatal(err)
	}
	if changed, err := refreshFor("unix", portCfg, "tunn.sh", ""); err != nil || changed {
		t.Fatalf("refreshFor custom port split: changed=%v err=%v", changed, err)
	}
	portInc, _ := os.ReadFile(IncludePath(portCfg))
	if !strings.Contains(string(portInc), "  Port 2222\n") || !strings.Contains(string(portInc), wantTarget) {
		t.Fatalf("custom port split block unexpected:\n%s", portInc)
	}

	// 3. Windows split block with spaces in both host_ed25519 and tunn.exe paths.
	winDir := t.TempDir()
	winCfg := filepath.Join(winDir, ".ssh", "config")
	winKey := `C:\Users\Alice Smith\.local\share\tunn.sh\host_ed25519`
	winBin := `C:\Users\Alice Smith\.cache\tunn.sh\tunn.exe`
	if changed, err := installSplitFor("windows", winCfg, "tunn.sh", "", HostIdentity{}, IsolatedIdentity(winKey), true, winBin); err != nil || !changed {
		t.Fatalf("installSplitFor windows: changed=%v err=%v", changed, err)
	}
	winInc, err := os.ReadFile(IncludePath(winCfg))
	if err != nil {
		t.Fatal(err)
	}
	wantWinTarget := `  IdentityFile "C:/Users/Alice Smith/.local/share/tunn.sh/host_ed25519"` + "\n  IdentitiesOnly yes\n  IdentityAgent none\n"
	wIdx := strings.Index(string(winInc), "Host *.tunn\n")
	if wIdx < 0 {
		t.Fatalf("windows split missing Host *.tunn:\n%s", winInc)
	}
	if strings.Contains(string(winInc)[:wIdx], "IdentityFile") {
		t.Fatalf("windows Host tunn.sh unexpectedly contains IdentityFile:\n%s", string(winInc)[:wIdx])
	}
	if !strings.Contains(string(winInc)[wIdx:], wantWinTarget) {
		t.Fatalf("windows Host *.tunn missing quoted isolated identity:\n%s", string(winInc)[wIdx:])
	}
	if changed, err := refreshFor("windows", winCfg, "tunn.sh", winBin); err != nil || changed {
		after, _ := os.ReadFile(IncludePath(winCfg))
		t.Fatalf("refreshFor windows split: changed=%v err=%v\nbefore:\n%s\nafter:\n%s", changed, err, winInc, after)
	}
}

func encodeUTF16(s string, le bool) []byte {
	u16 := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(u16)*2)
	var order binary.ByteOrder = binary.LittleEndian
	if le {
		out[0], out[1] = 0xFF, 0xFE
	} else {
		out[0], out[1] = 0xFE, 0xFF
		order = binary.BigEndian
	}
	for i, v := range u16 {
		order.PutUint16(out[2+i*2:2+i*2+2], v)
	}
	return out
}

func TestIncludeDirectiveNonASCIIWindows(t *testing.T) {
	t.Parallel()
	// Windows non-ASCII profile path emits quoted absolute Include.
	got := includeDirectiveFor("windows", `C:\Users\张三\.ssh\config`, `C:\Users\张三\.ssh`)
	want := `Include "C:/Users/张三/.ssh/config.d/tunn.conf"`
	if got != want {
		t.Errorf("windows non-ASCII Include = %q, want %q", got, want)
	}
	// Windows non-ASCII mismatched dir also quotes.
	gotMismatch := includeDirectiveFor("windows", `D:\测试\.ssh\config`, `C:\Users\Alice\.ssh`)
	wantMismatch := `Include "D:/测试/.ssh/config.d/tunn.conf"`
	if gotMismatch != wantMismatch {
		t.Errorf("windows non-ASCII mismatch = %q, want %q", gotMismatch, wantMismatch)
	}
	// Windows ASCII profile paths (including spaces) keep relative IncludeLine.
	if got := includeDirectiveFor("windows", `C:\Users\Alice\.ssh\config`, `c:\users\alice\.ssh`); got != IncludeLine {
		t.Errorf("windows ASCII Include = %q, want %q", got, IncludeLine)
	}
	if got := includeDirectiveFor("windows", `C:\Users\Alice Smith\.ssh\config`, `C:\Users\Alice Smith\.ssh`); got != IncludeLine {
		t.Errorf("windows ASCII spaced Include = %q, want %q", got, IncludeLine)
	}
	// Unix non-ASCII matching home keeps relative IncludeLine.
	if got := includeDirectiveFor("linux", "/home/张三/.ssh/config", "/home/张三/.ssh"); got != IncludeLine {
		t.Errorf("linux non-ASCII Include = %q, want %q", got, IncludeLine)
	}
}

func TestPercentEscapingSSHConfig(t *testing.T) {
	t.Parallel()
	bin := `C:\Users\100%dev\.cache\tunn.sh\tunn.exe`
	idFile := `C:\Users\100%dev\.local\share\tunn.sh\host_ed25519`
	agentSock := `C:\Users\100% dev\agent.sock`
	khLine := formatKnownHostsLine(`C:\Users\100% dev\.local\share\tunn.sh\known_hosts`)
	if wantKH := `UserKnownHostsFile "C:/Users/100%% dev/.local/share/tunn.sh/known_hosts"`; khLine != wantKH {
		t.Errorf("formatKnownHostsLine = %q, want %q", khLine, wantKH)
	}
	if gotNoSpace := formatKnownHostsLine(`C:\Users\100%dev\.local\share\tunn.sh\known_hosts`); gotNoSpace != `UserKnownHostsFile C:/Users/100%%dev/.local/share/tunn.sh/known_hosts` {
		t.Errorf("formatKnownHostsLine(no space) = %q", gotNoSpace)
	}

	id := HostIdentity{File: idFile, IdentitiesOnly: true, IdentityAgent: agentSock}
	blk := dialBlockSplitFor("windows", "tunn.sh", "", HostIdentity{}, id, bin, khLine)
	for _, want := range []string{
		`  ProxyCommand "C:/Users/100%%dev/.cache/tunn.sh/tunn.exe" dial -- %h %p` + "\n",
		`  IdentityFile C:/Users/100%%dev/.local/share/tunn.sh/host_ed25519` + "\n",
		`  IdentityAgent "C:/Users/100%% dev/agent.sock"` + "\n",
		`  UserKnownHostsFile "C:/Users/100%% dev/.local/share/tunn.sh/known_hosts"` + "\n",
	} {
		if !strings.Contains(blk, want) {
			t.Errorf("dialBlockSplitFor missing %q:\n%s", want, blk)
		}
	}
	if strings.Contains(blk, "%%h") || strings.Contains(blk, "%%p") {
		t.Errorf("dialBlockSplitFor must preserve %%h and %%p verbatim:\n%s", blk)
	}

	// Round-trip through installSplitFor -> InstalledIdentity -> refreshFor:
	// must unescape on read and avoid double-escaping to %%%%.
	dir := t.TempDir()
	cfg := filepath.Join(dir, ".ssh", "config")
	spacedID := HostIdentity{
		File:           `C:\Users\100% dev\.local\share\tunn.sh\host_ed25519`,
		IdentitiesOnly: true,
		IdentityAgent:  "none",
	}
	if changed, err := installSplitFor("windows", cfg, "tunn.sh", "", HostIdentity{}, spacedID, true, bin); err != nil || !changed {
		t.Fatalf("installSplitFor: changed=%v err=%v", changed, err)
	}
	gotID, ok := InstalledIdentity(cfg)
	if !ok || gotID != "C:/Users/100% dev/.local/share/tunn.sh/host_ed25519" {
		t.Fatalf("InstalledIdentity = (%q, %v), want unescaped path", gotID, ok)
	}
	if changed, err := refreshFor("windows", cfg, "tunn.sh", bin); err != nil || changed {
		ib, _ := os.ReadFile(IncludePath(cfg))
		t.Fatalf("refreshFor after installSplitFor: changed=%v err=%v\ntunn.conf:\n%s", changed, err, ib)
	}
	ib, _ := os.ReadFile(IncludePath(cfg))
	if strings.Contains(string(ib), "%%%%") {
		t.Fatalf("double-escaped percent in tunn.conf:\n%s", ib)
	}
}

func TestDecodeConfigBytes(t *testing.T) {
	t.Parallel()
	const sample = "Host mybox\r\n  # 张三 🚀\r\n  HostName 10.0.0.1\r\n"

	t.Run("empty", func(t *testing.T) {
		got, tr, err := decodeConfigBytes(nil)
		if err != nil || tr || got != "" {
			t.Fatalf("decodeConfigBytes(nil) = (%q, %v, %v)", got, tr, err)
		}
	})
	t.Run("plain_utf8", func(t *testing.T) {
		got, tr, err := decodeConfigBytes([]byte(sample))
		if err != nil || tr || got != sample {
			t.Fatalf("plain = (%q, %v, %v)", got, tr, err)
		}
	})
	t.Run("utf8_bom", func(t *testing.T) {
		raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(sample)...)
		got, tr, err := decodeConfigBytes(raw)
		if err != nil || tr || got != sample {
			t.Fatalf("utf8_bom = (%q, %v, %v)", got, tr, err)
		}
	})
	t.Run("utf16le_bom", func(t *testing.T) {
		got, tr, err := decodeConfigBytes(encodeUTF16(sample, true))
		if err != nil || !tr || got != sample {
			t.Fatalf("utf16le = (%q, %v, %v)", got, tr, err)
		}
	})
	t.Run("utf16be_bom", func(t *testing.T) {
		got, tr, err := decodeConfigBytes(encodeUTF16(sample, false))
		if err != nil || !tr || got != sample {
			t.Fatalf("utf16be = (%q, %v, %v)", got, tr, err)
		}
	})
	for _, tc := range []struct {
		name string
		raw  []byte
	}{
		{"odd_utf16le", []byte{0xFF, 0xFE, 'H'}},
		{"odd_utf16be", []byte{0xFE, 0xFF, 0x00, 'H', 0x00}},
		{"utf32le_nul_unit", []byte{0xFF, 0xFE, 0x00, 0x00, 'H', 0x00, 0x00, 0x00}},
		{"bomless_nul", []byte{'H', 0x00, 'o', 0x00}},
		{"utf8_bom_nul", []byte{0xEF, 0xBB, 0xBF, 'H', 0x00}},
	} {
		t.Run("fail_closed_"+tc.name, func(t *testing.T) {
			if _, _, err := decodeConfigBytes(tc.raw); err == nil {
				t.Fatalf("decodeConfigBytes(%s) = nil, want error", tc.name)
			}
		})
	}
}

func TestUTF16AndBOMInstallRefreshRemove(t *testing.T) {
	t.Parallel()
	encoders := []struct {
		name   string
		encode func(string) []byte
	}{
		{"utf8_bom", func(s string) []byte { return append([]byte{0xEF, 0xBB, 0xBF}, []byte(s)...) }},
		{"utf16le_bom", func(s string) []byte { return encodeUTF16(s, true) }},
		{"utf16be_bom", func(s string) []byte { return encodeUTF16(s, false) }},
	}
	userBlock := "# 张三的SSH配置\r\nHost mybox\r\n  HostName 10.0.0.1\r\n"
	wantUserLF := "# 张三的SSH配置\nHost mybox\n  HostName 10.0.0.1\n"

	for _, enc := range encoders {
		enc := enc
		t.Run(enc.name, func(t *testing.T) {
			t.Parallel()
			// 1. Install on BOM/UTF-16 config.
			dir := t.TempDir()
			cfg := filepath.Join(dir, ".ssh", "config")
			if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfg, enc.encode(userBlock), 0o600); err != nil {
				t.Fatal(err)
			}
			if changed, err := installSplitFor("windows", cfg, "tunn.sh", "22", HostIdentity{}, HostIdentity{}, true, `C:\tunn.exe`); err != nil || !changed {
				t.Fatalf("installSplitFor(%s): changed=%v err=%v", enc.name, changed, err)
			}
			gotBytes, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if hasBOM(gotBytes) || bytes.Contains(gotBytes, []byte("\r\n")) {
				t.Fatalf("installSplitFor(%s) left BOM or CRLF: %q", enc.name, gotBytes)
			}
			wantInc := includeDirectiveFor("windows", cfg, defaultSSHDir("windows"))
			if string(gotBytes) != wantInc+"\n\n"+wantUserLF {
				t.Fatalf("installSplitFor(%s) mismatch:\ngot:  %q\nwant: %q", enc.name, string(gotBytes), wantInc+"\n\n"+wantUserLF)
			}

			// 2. Refresh migrating legacy inline block from BOM/UTF-16 config.
			dirRef := t.TempDir()
			cfgRef := filepath.Join(dirRef, ".ssh", "config")
			if err := os.MkdirAll(filepath.Dir(cfgRef), 0o700); err != nil {
				t.Fatal(err)
			}
			legacy := userBlock + "\r\n" + strings.ReplaceAll(Block("tunn.sh", "2222", ""), "\n", "\r\n")
			if err := os.WriteFile(cfgRef, enc.encode(legacy), 0o600); err != nil {
				t.Fatal(err)
			}
			if changed, err := refreshFor("windows", cfgRef, "tunn.sh", `C:\tunn.exe`); err != nil || !changed {
				t.Fatalf("refreshFor(%s): changed=%v err=%v", enc.name, changed, err)
			}
			refBytes, _ := os.ReadFile(cfgRef)
			if hasBOM(refBytes) || bytes.Contains(refBytes, []byte("\r\n")) {
				t.Fatalf("refreshFor(%s) left BOM or CRLF: %q", enc.name, refBytes)
			}
			wantRefInc := includeDirectiveFor("windows", cfgRef, defaultSSHDir("windows"))
			if string(refBytes) != wantRefInc+"\n\n"+wantUserLF {
				t.Fatalf("refreshFor(%s) mismatch:\ngot:  %q\nwant: %q", enc.name, string(refBytes), wantRefInc+"\n\n"+wantUserLF)
			}

			// 3. Remove from BOM/UTF-16 config containing Include.
			if err := os.WriteFile(cfgRef, enc.encode(wantRefInc+"\r\n\r\n"+userBlock), 0o600); err != nil {
				t.Fatal(err)
			}
			if removed, err := removeFor("windows", cfgRef); err != nil || !removed {
				t.Fatalf("removeFor(%s): removed=%v err=%v", enc.name, removed, err)
			}
			remBytes, _ := os.ReadFile(cfgRef)
			if hasBOM(remBytes) || string(remBytes) != wantUserLF {
				t.Fatalf("removeFor(%s) mismatch:\ngot:  %q\nwant: %q", enc.name, string(remBytes), wantUserLF)
			}
		})
	}

	// Fail-closed: odd-length UTF-16 and BOM-less NUL bytes must fail without modifying disk.
	badInputs := []struct {
		name string
		raw  []byte
	}{
		{"odd_utf16le", []byte{0xFF, 0xFE, 'H'}},
		{"odd_utf16be", []byte{0xFE, 0xFF, 0x00, 'H', 0x00}},
		{"bomless_nul", []byte{'H', 0x00, 'o', 0x00, 's', 0x00, 't', 0x00}},
	}
	for _, tc := range badInputs {
		tc := tc
		t.Run("fail_closed_"+tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			cfg := filepath.Join(dir, ".ssh", "config")
			inc := IncludePath(cfg)
			if err := os.MkdirAll(filepath.Dir(inc), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(cfg, tc.raw, 0o600); err != nil {
				t.Fatal(err)
			}

			// Install must fail and NOT create tunn.conf or touch config.
			if _, err := installSplitFor("windows", cfg, "tunn.sh", "22", HostIdentity{}, HostIdentity{}, true, `C:\tunn.exe`); err == nil {
				t.Fatalf("installSplitFor(%s) succeeded, want error", tc.name)
			}
			if _, err := os.Stat(inc); !os.IsNotExist(err) {
				t.Fatalf("installSplitFor(%s) created tunn.conf on error", tc.name)
			}
			if got, _ := os.ReadFile(cfg); !bytes.Equal(got, tc.raw) {
				t.Fatalf("installSplitFor(%s) modified config on error", tc.name)
			}

			// Seed an existing tunn.conf; Refresh and Remove must both fail
			// WITHOUT modifying or deleting tunn.conf or config.
			origInc := []byte(DialBlockFor("windows", "tunn.sh", "22", "", `C:\old.exe`))
			if err := os.WriteFile(inc, origInc, 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := refreshFor("windows", cfg, "tunn.sh", `C:\new.exe`); err == nil {
				t.Fatalf("refreshFor(%s) succeeded, want error", tc.name)
			}
			if got, _ := os.ReadFile(inc); !bytes.Equal(got, origInc) {
				t.Fatalf("refreshFor(%s) modified tunn.conf on error", tc.name)
			}
			if got, _ := os.ReadFile(cfg); !bytes.Equal(got, tc.raw) {
				t.Fatalf("refreshFor(%s) modified config on error", tc.name)
			}

			if _, err := removeFor("windows", cfg); err == nil {
				t.Fatalf("removeFor(%s) succeeded, want error", tc.name)
			}
			if got, err := os.ReadFile(inc); err != nil || !bytes.Equal(got, origInc) {
				t.Fatalf("removeFor(%s) deleted or modified tunn.conf on error: err=%v", tc.name, err)
			}
			if got, _ := os.ReadFile(cfg); !bytes.Equal(got, tc.raw) {
				t.Fatalf("removeFor(%s) modified config on error", tc.name)
			}
		})
	}
}

func TestUntouchedReadOnlyCRLFAndSymlinkPreserved(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(cfg), 0o700); err != nil {
		t.Fatal(err)
	}
	incLine := IncludeDirective(cfg)
	crlfCfg := incLine + "\r\n\r\nHost mybox\r\n  HostName 10.0.0.1\r\n"
	if err := os.WriteFile(cfg, []byte(crlfCfg), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(cfg, 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(cfg, 0o600) })

	// First Install writes tunn.conf only and leaves read-only CRLF config untouched.
	changed, err := Install(cfg, "tunn.sh", "22", "", true, "")
	if err != nil || !changed {
		t.Fatalf("first Install with read-only CRLF config: changed=%v err=%v", changed, err)
	}
	got, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != crlfCfg {
		t.Fatalf("read-only CRLF config was modified:\ngot:  %q\nwant: %q", string(got), crlfCfg)
	}

	// Second Install and Refresh are complete no-ops (changed == false, err == nil).
	if changed, err := Install(cfg, "tunn.sh", "22", "", true, ""); err != nil || changed {
		t.Fatalf("second Install: changed=%v err=%v, want false nil", changed, err)
	}
	if changed, err := Refresh(cfg, "tunn.sh"); err != nil || changed {
		t.Fatalf("Refresh: changed=%v err=%v, want false nil", changed, err)
	}
	if got2, _ := os.ReadFile(cfg); string(got2) != crlfCfg {
		t.Fatalf("read-only CRLF config changed after Refresh:\ngot:  %q\nwant: %q", string(got2), crlfCfg)
	}

	// Symlinked CRLF config is also preserved on Unix.
	if runtime.GOOS != "windows" {
		symDir := t.TempDir()
		symCfg := filepath.Join(symDir, ".ssh", "config")
		if err := os.MkdirAll(filepath.Dir(symCfg), 0o700); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(symDir, "dotfiles_config")
		symInc := IncludeDirective(symCfg)
		symBody := symInc + "\r\n\r\nHost dot\r\n  HostName 10.0.0.2\r\n"
		if err := os.WriteFile(target, []byte(symBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, symCfg); err != nil {
			t.Fatal(err)
		}
		if _, err := Install(symCfg, "tunn.sh", "22", "", true, ""); err != nil {
			t.Fatalf("Install symlinked CRLF config: %v", err)
		}
		fi, err := os.Lstat(symCfg)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode()&os.ModeSymlink == 0 {
			t.Fatal("symlinked ~/.ssh/config was replaced with a regular file")
		}
		if b, _ := os.ReadFile(target); string(b) != symBody {
			t.Fatalf("symlink target modified:\ngot:  %q\nwant: %q", string(b), symBody)
		}
	}
}

func TestStripBlockLineAnchored(t *testing.T) {
	t.Parallel()
	// 1. Marker embedded inside a user comment must NOT truncate user Host stanzas.
	embedded := strings.Join([]string{
		"# Note: do not edit " + BlockStart,
		"Host prod",
		"  HostName prod.example.com",
		"# end reminder " + BlockEnd,
		"",
	}, "\n")
	if got, stripped := stripBlock(embedded); stripped || got != embedded {
		t.Fatalf("embedded comment markers should not match:\nstripped=%v\ngot:\n%s", stripped, got)
	}

	// 2. Marker with trailing text on the same line must NOT match.
	trailing := strings.Join([]string{
		BlockStart + " extra note",
		"Host prod",
		"  HostName prod.example.com",
		BlockEnd,
		"",
	}, "\n")
	if got, stripped := stripBlock(trailing); stripped || got != trailing {
		t.Fatalf("non-anchored start line should not match:\nstripped=%v\ngot:\n%s", stripped, got)
	}

	// 3. Marker inside a directive value must NOT match.
	inValue := strings.Join([]string{
		"Host prod",
		`  SetEnv NOTE="` + BlockStart + `"`,
		"  HostName prod.example.com",
		`  SetEnv DONE="` + BlockEnd + `"`,
		"",
	}, "\n")
	if got, stripped := stripBlock(inValue); stripped || got != inValue {
		t.Fatalf("directive-embedded markers should not match:\nstripped=%v\ngot:\n%s", stripped, got)
	}

	// 4. Orphan BlockStart followed by a user Host stanza and then a valid
	//    managed block must strip ONLY the valid managed block.
	orphanStart := strings.Join([]string{
		BlockStart,
		"Host keepme",
		"  HostName 10.0.0.9",
		"",
		BlockStart,
		"Host *.tunn",
		"  ProxyJump tunn.sh",
		BlockEnd,
		"",
	}, "\n")
	gotOrphan, stripped := stripAllBlocks(orphanStart)
	if !stripped {
		t.Fatalf("expected valid block after orphan BlockStart to be stripped")
	}
	if !strings.Contains(gotOrphan, "Host keepme\n  HostName 10.0.0.9\n") {
		t.Fatalf("orphan BlockStart ate user Host stanza:\n%s", gotOrphan)
	}
	if strings.Contains(gotOrphan, "ProxyJump tunn.sh") {
		t.Fatalf("valid managed block was not stripped:\n%s", gotOrphan)
	}
}

func TestStripIncludeLinesWindowsVariants(t *testing.T) {
	t.Parallel()
	incPath := `C:\Users\My Name\.ssh\config.d\tunn.conf`
	cases := []struct {
		name        string
		goos        string
		in          string
		want        string
		wantRemoved bool
	}{
		{
			name:        "windows_backslash_relative",
			goos:        "windows",
			in:          "Include config.d\\tunn.conf\n\nHost a\n  HostName b\n",
			want:        "Host a\n  HostName b\n",
			wantRemoved: true,
		},
		{
			name:        "windows_case_insensitive_keyword_and_path",
			goos:        "windows",
			in:          "include CONFIG.D\\TUNN.CONF\n\nHost a\n",
			want:        "Host a\n",
			wantRemoved: true,
		},
		{
			name:        "windows_equals_separator_and_comment",
			goos:        "windows",
			in:          "INCLUDE=\"c:\\users\\my name\\.ssh\\config.d\\tunn.conf\" # managed by tunn\n\nHost a\n",
			want:        "Host a\n",
			wantRemoved: true,
		},
		{
			name:        "windows_space_equals_separator",
			goos:        "windows",
			in:          "Include = config.d/tunn.conf\n",
			want:        "",
			wantRemoved: true,
		},
		{
			name:        "windows_multi_pattern_preserves_user_spelling_and_quotes",
			goos:        "windows",
			in:          "Include \"C:\\Users\\My Name\\.ssh\\config.d\\tunn.conf\" \"C:\\Users\\other.conf\"\n\nHost a\n",
			want:        "Include \"C:\\Users\\other.conf\"\n\nHost a\n",
			wantRemoved: true,
		},
		{
			name:        "windows_multi_pattern_middle_and_hash_in_quotes",
			goos:        "windows",
			in:          "  Include \"C:\\Users\\first.conf\" config.d\\tunn.conf \"C:\\Users\\a#b\\other.conf\" # trailing\nHost a\n",
			want:        "  Include \"C:\\Users\\first.conf\" \"C:\\Users\\a#b\\other.conf\"\nHost a\n",
			wantRemoved: true,
		},
		{
			name:        "unrelated_and_prefix_collision_untouched",
			goos:        "windows",
			in:          "Include config.d/tunn.conf.bak\nInclude other.conf\n",
			want:        "Include config.d/tunn.conf.bak\nInclude other.conf\n",
			wantRemoved: false,
		},
		{
			name:        "unix_case_sensitive",
			goos:        "linux",
			in:          "Include CONFIG.D/TUNN.CONF\n",
			want:        "Include CONFIG.D/TUNN.CONF\n",
			wantRemoved: false,
		},
		{
			name:        "unix_equals_and_multi_pattern",
			goos:        "linux",
			in:          "include=config.d/tunn.conf ~/.ssh/work.conf # note\nHost a\n",
			want:        "Include ~/.ssh/work.conf\nHost a\n",
			wantRemoved: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, removed := stripIncludeLinesFor(tc.goos, tc.in, incPath)
			if removed != tc.wantRemoved || got != tc.want {
				t.Errorf("stripIncludeLinesFor(%s):\ngot:  (%q, %v)\nwant: (%q, %v)", tc.name, got, removed, tc.want, tc.wantRemoved)
			}
		})
	}

	// Ensure ensureIncludeForPath never drops sibling user patterns on a multi-pattern line.
	multi := "Include \"C:\\Users\\My Name\\.ssh\\config.d\\tunn.conf\" \"C:\\Users\\other.conf\"\n\nHost a\n"
	gotEnsure, changed := ensureIncludeForPath("windows", multi, IncludeLine, incPath)
	wantEnsure := "Include config.d/tunn.conf \"C:\\Users\\other.conf\"\n\nHost a\n"
	if !changed || gotEnsure != wantEnsure {
		t.Errorf("ensureIncludeForPath(multi) = (%q, %v), want (%q, true)", gotEnsure, changed, wantEnsure)
	}
}
func TestInstallAndEnsureSplitWithBackupUTF16AndBOM(t *testing.T) {
	t.Parallel()
	encoders := []struct {
		name   string
		encode func(string) []byte
	}{
		{"utf8_bom", func(s string) []byte { return append([]byte{0xEF, 0xBB, 0xBF}, []byte(s)...) }},
		{"utf16le_bom", func(s string) []byte { return encodeUTF16(s, true) }},
		{"utf16be_bom", func(s string) []byte { return encodeUTF16(s, false) }},
	}

	relayID := IsolatedIdentity("/data/host_ed25519")
	targetID := IsolatedIdentity("/data/host_ed25519")

	for _, enc := range encoders {
		enc := enc
		t.Run(enc.name+"_ensure_preserves_utf16_tunn_conf_and_backs_up_config", func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			cfg := filepath.Join(dir, ".ssh", "config")
			inc := IncludePath(cfg)
			if err := os.MkdirAll(filepath.Dir(inc), 0o700); err != nil {
				t.Fatal(err)
			}

			origCfgText := "# user config\r\nHost custom\r\n  User alice\r\n"
			origCfgBytes := enc.encode(origCfgText)
			if err := os.WriteFile(cfg, origCfgBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			// Seed a valid managed tunn.conf encoded in UTF-16/BOM with both Host stanzas pinned.
			origIncBlock := DialBlockSplitFor("unix", "tunn.sh", "22", relayID, targetID, "")
			if err := os.WriteFile(inc, enc.encode(strings.ReplaceAll(origIncBlock, "\n", "\r\n")), 0o600); err != nil {
				t.Fatal(err)
			}

			// EnsureSplitWithBackup must preserve the existing relayID+targetID in tunn.conf
			// (NOT overwrite with fallback empty relayID), transcode both files to BOM-less UTF-8,
			// and back up original cfg bytes once to .tunn.bak.
			changed, err := ensureSplitWithBackupFor("unix", cfg, "tunn.sh", "22", HostIdentity{}, targetID, true, "", true)
			if err != nil || !changed {
				t.Fatalf("ensureSplitWithBackupFor(%s): changed=%v err=%v", enc.name, changed, err)
			}

			bakBytes, err := os.ReadFile(cfg + ".tunn.bak")
			if err != nil {
				t.Fatalf("missing .tunn.bak: %v", err)
			}
			if !bytes.Equal(bakBytes, origCfgBytes) {
				t.Fatalf(".tunn.bak did not preserve original %s bytes", enc.name)
			}

			gotCfg, err := os.ReadFile(cfg)
			if err != nil {
				t.Fatal(err)
			}
			if hasBOM(gotCfg) || !strings.Contains(string(gotCfg), "Include ") || !strings.Contains(string(gotCfg), "Host custom") {
				t.Fatalf("transcoded config unexpected: %q", string(gotCfg))
			}

			gotInc, err := os.ReadFile(inc)
			if err != nil {
				t.Fatal(err)
			}
			if hasBOM(gotInc) {
				t.Fatalf("transcoded tunn.conf still has BOM")
			}
			// Both Host tunn.sh and Host *.tunn must keep isolated host_ed25519!
			if got := strings.Count(string(gotInc), "IdentityAgent none"); got != 2 {
				t.Fatalf("EnsureSplitWithBackup(%s) clobbered existing tunn.conf identities (IdentityAgent none count=%d, want 2):\n%s", enc.name, got, string(gotInc))
			}

			// Second call must be a clean no-op.
			changed2, err := ensureSplitWithBackupFor("unix", cfg, "tunn.sh", "22", HostIdentity{}, targetID, true, "", true)
			if err != nil || changed2 {
				t.Fatalf("second ensureSplitWithBackupFor(%s): changed=%v err=%v, want false nil", enc.name, changed2, err)
			}
		})
	}

	t.Run("fail_closed_does_not_create_backup_or_mutate", func(t *testing.T) {
		t.Parallel()
		bad := []byte{0xFF, 0xFE, 'H'} // truncated UTF-16LE

		// Corrupt ~/.ssh/config
		dir1 := t.TempDir()
		cfg1 := filepath.Join(dir1, ".ssh", "config")
		if err := os.MkdirAll(filepath.Dir(cfg1), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg1, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := InstallSplitWithBackup(cfg1, "tunn.sh", "22", HostIdentity{}, targetID, true, ""); err == nil {
			t.Fatal("InstallSplitWithBackup succeeded on truncated UTF-16 config")
		}
		if _, err := os.Stat(cfg1 + ".tunn.bak"); !os.IsNotExist(err) {
			t.Fatal("InstallSplitWithBackup created .tunn.bak on corrupt config")
		}
		if _, err := os.Stat(IncludePath(cfg1)); !os.IsNotExist(err) {
			t.Fatal("InstallSplitWithBackup created tunn.conf on corrupt config")
		}

		// Corrupt tunn.conf
		dir2 := t.TempDir()
		cfg2 := filepath.Join(dir2, ".ssh", "config")
		inc2 := IncludePath(cfg2)
		if err := os.MkdirAll(filepath.Dir(inc2), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(cfg2, []byte("Host foo\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(inc2, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := EnsureSplitWithBackup(cfg2, "tunn.sh", "22", HostIdentity{}, targetID, true, ""); err == nil {
			t.Fatal("EnsureSplitWithBackup succeeded on truncated UTF-16 tunn.conf")
		}
		if _, err := os.Stat(cfg2 + ".tunn.bak"); !os.IsNotExist(err) {
			t.Fatal("EnsureSplitWithBackup created .tunn.bak on corrupt tunn.conf")
		}
		if got, _ := os.ReadFile(inc2); !bytes.Equal(got, bad) {
			t.Fatal("EnsureSplitWithBackup overwrote corrupt tunn.conf")
		}
	})
}

func TestInstallOverwritesCorruptIncludeAndRemoveSkipsBackup(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cfg := filepath.Join(dir, ".ssh", "config")
	inc := IncludePath(cfg)
	if err := os.MkdirAll(filepath.Dir(inc), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfg, []byte("Host foo\n  HostName 10.0.0.1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Truncated UTF-16LE in tunn.conf: Install must overwrite it cleanly rather than failing closed.
	if err := os.WriteFile(inc, []byte{0xFF, 0xFE, 'H'}, 0o600); err != nil {
		t.Fatal(err)
	}

	targetID := IsolatedIdentity("/tmp/host_ed25519")
	changed, err := InstallSplitWithBackup(cfg, "tunn.sh", "22", HostIdentity{}, targetID, true, "")
	if err != nil || !changed {
		t.Fatalf("InstallSplitWithBackup on corrupt tunn.conf: changed=%v err=%v", changed, err)
	}
	gotInc, err := os.ReadFile(inc)
	if err != nil {
		t.Fatal(err)
	}
	if hasBOM(gotInc) || !strings.Contains(string(gotInc), BlockStart) {
		t.Fatalf("InstallSplitWithBackup did not overwrite corrupt tunn.conf cleanly: %q", gotInc)
	}

	// Remove must not create a .tunn.bak backup.
	if err := os.Remove(cfg + ".tunn.bak"); err != nil {
		t.Fatalf("cleanup backup before Remove: %v", err)
	}
	removed, err := Remove(cfg)
	if err != nil || !removed {
		t.Fatalf("Remove: removed=%v err=%v", removed, err)
	}
	if _, err := os.Stat(cfg + ".tunn.bak"); !os.IsNotExist(err) {
		t.Fatalf("Remove unexpectedly created .tunn.bak: err=%v", err)
	}
}
