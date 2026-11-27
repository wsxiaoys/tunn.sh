package server

import (
	"os"
	"os/exec"
	"path/filepath"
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
	s := bootstrapScript(ParsePublic("example.com:2222"), cs, connectOpts{daemon: true})
	for _, want := range []string{
		`'linux/amd64') sum=` + cs.byPlatform["linux/amd64"].sum(),
		`download "$platform" </dev/null`,
		"--server 'example.com:2222' --daemon", `"$cache/tunn"`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q:\n%s", want, s)
		}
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
		raw    string
		daemon bool
		shell  string
		code   string
	}{
		{`connect`, false, "", ""},
		{`connect --daemon`, true, "", ""},
		// ssh joins argv with spaces: the quotes are gone remotely.
		{`connect --shell herdr --session default`, false, "herdr --session default", ""},
		{`connect --daemon --shell herdr`, true, "herdr", ""},
		{`connect --shell herdr --daemon`, true, "herdr", ""},
		// Quoted for the remote side: used verbatim.
		{`connect --shell 'herdr --session "a b" $X'`, false, `herdr --session "a b" $X`, ""},
		{`connect --shell=zellij`, false, "zellij", ""},
		// Several words: the raw text, quotes and $ intact.
		{`connect --shell echo 'a b' "it's" $((1+1)) --daemon`, true, `echo 'a b' "it's" $((1+1))`, ""},
		{`connect --shell echo CUSTOM $((20+1))`, false, `echo CUSTOM $((20+1))`, ""},
		// An invite code is normalized, and --shell stops at it.
		{`connect --code K7QW2-9XM4T`, false, "", "K7QW29XM4T"},
		{`connect --code k7qw2-9xm4t --daemon`, true, "", "K7QW29XM4T"},
		{`connect --code=K7QW2-9XM4T`, false, "", "K7QW29XM4T"},
		{`connect --shell herdr --code K7QW2-9XM4T`, false, "herdr", "K7QW29XM4T"},
	} {
		o, err := parseConnectArgs(c.raw)
		if err != nil || o.daemon != c.daemon || o.shell != c.shell || o.code != c.code {
			t.Errorf("%s: %+v %v, want daemon=%v shell=%q code=%q", c.raw, o, err, c.daemon, c.shell, c.code)
		}
	}
	for _, bad := range []string{`connect --shell`, `connect --nope`, `connect --shell --daemon`, `connect --shell 'x`, `connect --code`} {
		if _, err := parseConnectArgs(bad); err == nil {
			t.Errorf("%s: accepted", bad)
		}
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
