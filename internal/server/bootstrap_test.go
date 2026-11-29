package server

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestPublic(t *testing.T) {
	for in, want := range map[string][2]string{
		"tunn.sh":        {"tunn.sh", "ssh tunn.sh"},
		"tunn.sh:22":     {"tunn.sh", "ssh tunn.sh"},
		"localhost:2222": {"localhost:2222", "ssh -p 2222 localhost"},
	} {
		p := ParsePublic(in)
		if p.Jump() != want[0] || p.SSH() != want[1] {
			t.Errorf("%s: jump %q ssh %q", in, p.Jump(), p.SSH())
		}
	}
}

func TestBootstrapScript(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn-linux-amd64")
	os.WriteFile(bin, []byte("bin"), 0o755)
	cs := newClientSet()
	cs.add("linux/amd64", bin)
	s := bootstrapScript(ParsePublic("example.com:2222"), cs, connectOpts{})
	for _, want := range []string{
		`'linux/amd64') sum=` + cs.byPlatform["linux/amd64"].sum(),
		`download "$platform" </dev/null`,
		"--server 'example.com:2222'", `bin="$cache/tunn"`,
		`suffix=${name#tunn-}`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q:\n%s", want, s)
		}
	}
	// No versioned filename and no symlink: one stable path (macOS TCC).
	if strings.Contains(s, "ln -sf") || strings.Contains(s, `tunn-$sum`) {
		t.Errorf("script still writes a versioned path/symlink:\n%s", s)
	}
	if !strings.Contains(s, `exec "$bin" connect --server`) {
		t.Errorf("default script should exec connect:\n%s", s)
	}
	if fg := bootstrapScript(ParsePublic("example.com:2222"), cs, connectOpts{foreground: true}); !strings.Contains(fg, `exec "$bin" node --server`) {
		t.Errorf("foreground script should exec node:\n%s", fg)
	}
	cs.add("darwin/arm64", bin)
	multi := bootstrapScript(ParsePublic("example.com:2222"), cs, connectOpts{})
	for _, want := range []string{
		`'darwin/arm64') sum=`, `'linux/amd64') sum=`,
		`available: darwin/arm64, linux/amd64`, `download "$platform" </dev/null`,
	} {
		if !strings.Contains(multi, want) {
			t.Errorf("multi-platform script missing %q:\n%s", want, multi)
		}
	}
	missing := bootstrapScript(ParsePublic("tunn.sh"), newClientSet(), connectOpts{})
	// An invite code is server-only: it never reaches the bootstrapper.
	if withCode := bootstrapScript(ParsePublic("tunn.sh"), cs, connectOpts{code: "K7QW29XM4T"}); strings.Contains(withCode, "K7QW29XM4T") || strings.Contains(withCode, "--code") {
		t.Errorf("the bootstrapper leaked the invite code:\n%s", withCode)
	}
	for _, script := range []string{s, multi, missing, deniedScript(ParsePublic("tunn.sh"), "ssh-ed25519 AAAA"), inviteErrorScript(ParsePublic("tunn.sh"), "nope")} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("sh -n: %v\n%s\n%s", err, out, script)
		}
	}
}

func TestLoadClientSet(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"tunn-linux-amd64", "tunn-linux-arm64", "tunn-darwin-arm64",
		"SHA256SUMS", "tunn.sh-linux-amd64", "tunn-linux-amd64.sha256",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("x"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cs, err := loadClientSet("", dir)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cs.list(), "darwin/arm64, linux/amd64, linux/arm64"; got != want {
		t.Fatalf("platforms = %q, want %q", got, want)
	}
	if _, err := loadClientSet("", filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing clients dir should fail")
	}
}

func TestSplitWords(t *testing.T) {
	for in, want := range map[string][]string{
		`connect --daemon`:                     {"connect", "--daemon"},
		`connect  --shell 'herdr --session x'`: {"connect", "--shell", "herdr --session x"},
		`a "b \"c\" $d" e\ f`:                  {"a", `b "c" $d`, "e f"},
		`'it'\''s'`:                            {"it's"},
		``:                                     nil,
	} {
		got, err := splitWords(in)
		if err != nil || strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("splitWords(%q) = %q %v, want %q", in, got, err, want)
		}
	}
	if _, err := splitWords(`a 'b`); err == nil {
		t.Error("unterminated quote accepted")
	}
}

func TestParseConnectArgs(t *testing.T) {
	for _, c := range []struct {
		raw        string
		foreground bool
		shell      string
		code       string
	}{
		{`connect`, false, "", ""},
		{`connect --foreground`, true, "", ""},
		// ssh joins argv with spaces: the quotes are gone remotely.
		{`connect --shell herdr --session default`, false, "herdr --session default", ""},
		{`connect --foreground --shell herdr`, true, "herdr", ""},
		{`connect --shell herdr --foreground`, true, "herdr", ""},
		// Quoted for the remote side: used verbatim.
		{`connect --shell 'herdr --session "a b" $X'`, false, `herdr --session "a b" $X`, ""},
		{`connect --shell=zellij`, false, "zellij", ""},
		// Several words: the raw text, quotes and $ intact.
		{`connect --shell echo 'a b' "it's" $((1+1)) --foreground`, true, `echo 'a b' "it's" $((1+1))`, ""},
		{`connect --shell echo CUSTOM $((20+1))`, false, `echo CUSTOM $((20+1))`, ""},
		// An invite code is normalized, and --shell stops at it.
		{`connect --code K7QW2-9XM4T`, false, "", "K7QW29XM4T"},
		{`connect --code k7qw2-9xm4t --foreground`, true, "", "K7QW29XM4T"},
		{`connect --code=K7QW2-9XM4T`, false, "", "K7QW29XM4T"},
		{`connect --shell herdr --code K7QW2-9XM4T`, false, "herdr", "K7QW29XM4T"},
	} {
		o, err := parseConnectArgs(c.raw)
		if err != nil || o.foreground != c.foreground || o.shell != c.shell || o.code != c.code {
			t.Errorf("%s: %+v %v, want foreground=%v shell=%q code=%q", c.raw, o, err, c.foreground, c.shell, c.code)
		}
	}
	// --daemon and --no-daemon were both removed (clean break, no alias): each
	// is now an unknown flag.
	for _, bad := range []string{`connect --shell`, `connect --nope`, `connect --daemon`, `connect --no-daemon`, `connect --shell --no-daemon`, `connect --shell 'x`, `connect --code`} {
		if _, err := parseConnectArgs(bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
	}
}

// The bootstrapper lands the client at the single stable path $cache/tunn as
// a regular file, replacing a legacy symlink, and prunes the older
// tunn-<sha256> copies there (each was a distinct app to macOS's TCC).
func TestBootstrapStableInstall(t *testing.T) {
	dir := t.TempDir()
	payload := []byte("#!/bin/sh\nprintf connected > \"$MARKER\"\n")
	clientBin := filepath.Join(dir, "client")
	if err := os.WriteFile(clientBin, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	cs := newClientSet()
	platform := runtime.GOOS + "/" + runtime.GOARCH
	cs.add(platform, clientBin)

	cache := filepath.Join(dir, "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(cache, "tunn-"+strings.Repeat("a", 64))
	if err := os.WriteFile(legacy, []byte("old"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Base(legacy), filepath.Join(cache, "tunn")); err != nil {
		t.Skipf("symlink: %v", err)
	}

	// A fake ssh that serves the payload for `… download <platform>`.
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeSSH := filepath.Join(binDir, "ssh")
	if err := os.WriteFile(fakeSSH, []byte("#!/bin/sh\ncat "+shq(clientBin)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dir, "marker")

	cmd := exec.Command("sh", "-c", bootstrapScript(ParsePublic("tunn.sh"), cs, connectOpts{}))
	cmd.Env = []string{
		"PATH=" + binDir + ":" + os.Getenv("PATH"),
		"TUNN_SSH=" + fakeSSH,
		"TUNN_CACHE=" + cache,
		"MARKER=" + marker,
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("bootstrap: %v\n%s", err, out)
	}

	fi, err := os.Lstat(filepath.Join(cache, "tunn"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Fatal("$cache/tunn is still a symlink")
	}
	if got, err := os.ReadFile(filepath.Join(cache, "tunn")); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("installed binary = %q, %v; want the payload", got, err)
	}
	if _, err := os.Lstat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy %s not pruned: %v", filepath.Base(legacy), err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the installed client did not run: %v", err)
	}
}

// The --shell value survives the bootstrapper's quoting: run the script's
// final exec line through sh with a fake tunn that prints its argv.
func TestBootstrapShellQuoting(t *testing.T) {
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn-x")
	os.WriteFile(bin, []byte("bin"), 0o755)
	cs := newClientSet()
	cs.add("linux/amd64", bin)
	for _, shell := range []string{"herdr", `herdr --session "a b"`, `it's $HOME; echo pwned`, "`id`"} {
		script := bootstrapScript(ParsePublic("tunn.sh"), cs, connectOpts{shell: shell})
		var last string
		for _, l := range strings.Split(strings.TrimSpace(script), "\n") {
			last = l
		}
		if !strings.Contains(last, "exec \"$bin\" connect") {
			t.Fatalf("last line: %q", last)
		}
		cmd := exec.Command("sh", "-c", `bin=./printargs; ssh_cmd=ssh; cache=/c; printargs() { :; }; `+
			strings.Replace(last, `exec "$bin"`, `printf '[%s]\n'`, 1))
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, out)
		}
		want := "[connect]\n[--server]\n[tunn.sh]\n[--shell]\n[" + shell + "]\n"
		if string(out) != want {
			t.Errorf("shell %q: argv\n%s\nwant\n%s", shell, out, want)
		}
	}
}
