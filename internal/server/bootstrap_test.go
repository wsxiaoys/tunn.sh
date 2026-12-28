package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestPublic(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn-linux-amd64")
	os.WriteFile(bin, []byte("bin"), 0o755)
	cs := newClientSet()
	cs.add("linux/amd64", bin)
	s := bootstrapScript(ParsePublic("example.com:2222"), cs, "", connectOpts{})
	for _, want := range []string{
		`'linux/amd64') sum=` + cs.byPlatform["linux/amd64"].sum(),
		`download "$platform" </dev/null`,
		"--relay 'example.com:2222'", `bin="$cache/tunn"`,
		`suffix=${name#tunn-}`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("script missing %q:\n%s", want, s)
		}
	}
	// No versioned filename: one stable path (macOS TCC). The client stays a
	// regular file — the PATH link points AT it, never the other way round.
	if strings.Contains(s, `tunn-$sum`) || strings.Contains(s, `ln -s "$cache/tunn"`) {
		t.Errorf("script still writes a versioned path or symlinks $cache/tunn:\n%s", s)
	}
	if !strings.Contains(s, `link=${HOME:-}/.local/bin/tunn`) || !strings.Contains(s, `ln -s "$bin" "$link"`) {
		t.Errorf("script does not put tunn on PATH:\n%s", s)
	}
	if !strings.Contains(s, `exec "$bin" connect --relay`) {
		t.Errorf("default script should exec connect:\n%s", s)
	}
	fg := bootstrapScript(ParsePublic("example.com:2222"), cs, "", connectOpts{foreground: true})
	if !strings.Contains(fg, `exec "$bin" _daemon --relay`) {
		t.Errorf("foreground script should exec _daemon:\n%s", fg)
	}
	if regexp.MustCompile(`\bdaemon\b`).MatchString(fg) {
		t.Errorf("foreground script should not mention bare daemon verb:\n%s", fg)
	}
	cs.add("darwin/arm64", bin)
	multi := bootstrapScript(ParsePublic("example.com:2222"), cs, "", connectOpts{})
	for _, want := range []string{
		`'darwin/arm64') sum=`, `'linux/amd64') sum=`,
		`available: darwin/arm64, linux/amd64`, `download "$platform" </dev/null`,
	} {
		if !strings.Contains(multi, want) {
			t.Errorf("multi-platform script missing %q:\n%s", want, multi)
		}
	}
	missing := bootstrapScript(ParsePublic("tunn.sh"), newClientSet(), "", connectOpts{})
	// An invite code is server-only: it never reaches the bootstrapper.
	if withCode := bootstrapScript(ParsePublic("tunn.sh"), cs, "", connectOpts{code: "K7QW29XM4T"}); strings.Contains(withCode, "K7QW29XM4T") || strings.Contains(withCode, "--code") {
		t.Errorf("the bootstrapper leaked the invite code:\n%s", withCode)
	}
	for _, script := range []string{
		s, multi, missing,
		deniedScript(ParsePublic("tunn.sh"), "ssh-ed25519 AAAA"),
		inviteErrorScript(ParsePublic("tunn.sh"), "nope"),
		alreadyNodeScript(ParsePublic("tunn.sh"), "room-b", "gpu"),
		alreadyNodeScript(ParsePublic("tunn.sh"), "room-b", ""),
	} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("sh -n: %v\n%s\n%s", err, out, script)
		}
	}
	// Both served installers pre-warm the persistent signal stream, best
	// effort, exporting TUNN_CACHE and the FULL relay (host:port — not just the
	// host), so the first caller resolve/punch is fast and reaches a non-22
	// relay.
	dial := installSnippet(ParsePublic("example.com:2222"), cs, "")
	warm := `_signal --relay 'example.com:2222' --warm`
	for _, tc := range []struct{ name, script, want string }{
		{"bootstrapper", s, `TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache "$bin" ` + warm},
		{"dial installer", dial, `TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache "$cache/tunn" ` + warm},
	} {
		if !strings.Contains(tc.script, tc.want) {
			t.Errorf("%s does not pre-warm the signal stream:\nwant %q\n%s", tc.name, tc.want, tc.script)
		}
	}
	for _, script := range []string{dial, installSnippet(ParsePublic("tunn.sh"), newClientSet(), "")} {
		if out, err := exec.Command("sh", "-n", "-c", script).CombinedOutput(); err != nil {
			t.Fatalf("dial installer sh -n: %v\n%s\n%s", err, out, script)
		}
	}
}

func TestLoadClientSet(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, name := range []string{
		"tunn-linux-amd64", "tunn-linux-arm64", "tunn-darwin-arm64",
		"tunn-windows-amd64.exe", "tunn-windows-arm64.exe",
		"tunn-windows-amd64", "tunn-linux-amd64.exe",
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
	if got, want := cs.list(), "darwin/arm64, linux/amd64, linux/arm64, windows/amd64, windows/arm64"; got != want {
		t.Fatalf("platforms = %q, want %q", got, want)
	}
	if _, err := loadClientSet("", filepath.Join(dir, "missing")); err == nil {
		t.Fatal("missing clients dir should fail")
	}
}

func TestSplitWords(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	// Keep sequential: writes and execs fakeSSH / $cache/tunn, which can hit
	// Linux ETXTBSY (golang/go#22315) if a sibling parallel test forks concurrently.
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
	home := filepath.Join(dir, "home")

	cmd := exec.Command("sh", "-c", bootstrapScript(ParsePublic("tunn.sh"), cs, "", connectOpts{}))
	cmd.Env = []string{
		"PATH=" + binDir + ":" + os.Getenv("PATH"),
		"HOME=" + home,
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
	// And it is linked onto PATH, pointing at the stable cache path.
	if target, err := os.Readlink(filepath.Join(home, ".local", "bin", "tunn")); err != nil || target != filepath.Join(cache, "tunn") {
		t.Fatalf("PATH link = %q, %v; want -> %s", target, err, filepath.Join(cache, "tunn"))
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
	t.Parallel()
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn-x")
	os.WriteFile(bin, []byte("bin"), 0o755)
	cs := newClientSet()
	cs.add("linux/amd64", bin)
	for _, shell := range []string{"herdr", `herdr --session "a b"`, `it's $HOME; echo pwned`, "`id`"} {
		script := bootstrapScript(ParsePublic("tunn.sh"), cs, "", connectOpts{shell: shell})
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
		want := "[connect]\n[--relay]\n[tunn.sh]\n[--shell]\n[" + shell + "]\n"
		if string(out) != want {
			t.Errorf("shell %q: argv\n%s\nwant\n%s", shell, out, want)
		}
	}
}

// clientLink puts the client on PATH ($HOME/.local/bin/tunn -> $cache/tunn) but
// never clobbers what it did not create: an absent name is created, our own (or
// a dangling) link is re-pointed, and a real binary or another tool's link is
// left alone. A missing client links nothing.
func TestClientLink(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cache := filepath.Join(dir, "cache")
	bin := filepath.Join(cache, "tunn")
	home := filepath.Join(dir, "home")
	link := filepath.Join(home, ".local", "bin", "tunn")
	for _, d := range []string{cache, filepath.Dir(link)} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(bin, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	run := func() {
		t.Helper()
		cmd := exec.Command("sh", "-eu", "-c", `bin=$1; cache=$2; `+clientLink, "sh", bin, cache)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH")}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("clientLink: %v\n%s", err, out)
		}
	}
	target := func() string {
		t.Helper()
		got, err := os.Readlink(link)
		if err != nil {
			t.Fatalf("readlink %s: %v", link, err)
		}
		return got
	}

	run() // absent: created
	if got := target(); got != bin {
		t.Fatalf("created link = %q, want %q", got, bin)
	}
	run() // already ours: unchanged
	if got := target(); got != bin {
		t.Fatalf("second run link = %q, want %q", got, bin)
	}

	// A stale (dangling) link under the cache is re-pointed.
	os.Remove(link)
	if err := os.Symlink(filepath.Join(cache, "tunn-gone"), link); err != nil {
		t.Fatal(err)
	}
	run()
	if got := target(); got != bin {
		t.Fatalf("stale link = %q, want %q", got, bin)
	}

	// Another tool's link is left alone.
	os.Remove(link)
	foreign := filepath.Join(dir, "other-tunn")
	if err := os.Symlink(foreign, link); err != nil {
		t.Fatal(err)
	}
	run()
	if got := target(); got != foreign {
		t.Fatalf("foreign link was clobbered: %q", got)
	}

	// A real (dev/package-managed) binary is left alone.
	os.Remove(link)
	dev := []byte("#!/bin/sh\necho dev\n")
	if err := os.WriteFile(link, dev, 0o755); err != nil {
		t.Fatal(err)
	}
	run()
	if got, err := os.ReadFile(link); err != nil || !bytes.Equal(got, dev) {
		t.Fatalf("dev binary was clobbered: %q, %v", got, err)
	}

	// A missing client links nothing: no dangling `tunn` on PATH.
	os.Remove(link)
	os.Remove(bin)
	run()
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("missing client still linked: %v", err)
	}
}

func TestInstallSnippetPS1(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	amd64Bin := filepath.Join(dir, "tunn-windows-amd64.exe")
	arm64Bin := filepath.Join(dir, "tunn-windows-arm64.exe")
	linuxBin := filepath.Join(dir, "tunn-linux-amd64")
	for _, p := range []string{amd64Bin, arm64Bin, linuxBin} {
		if err := os.WriteFile(p, []byte("bin-"+filepath.Base(p)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cs := newClientSet()
	cs.add("windows/amd64", amd64Bin)
	cs.add("windows/arm64", arm64Bin)
	cs.add("linux/amd64", linuxBin)

	s := installSnippetPS1(ParsePublic("example.com:2222"), cs, "")
	for _, want := range []string{
		"\n& {\n",
		"$ErrorActionPreference = 'Stop'",
		"$env:PROCESSOR_ARCHITEW6432",
		"$env:PROCESSOR_ARCHITECTURE",
		"$ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($cache)",
		"$env:TUNN_SSH -and $env:TUNN_SSH.Trim()",
		"'windows/amd64' = '" + cs.byPlatform["windows/amd64"].sum() + "'",
		"'windows/arm64' = '" + cs.byPlatform["windows/arm64"].sum() + "'",
		"keeping existing tunn.exe",
		"New-Object System.Diagnostics.ProcessStartInfo",
		"[System.Diagnostics.Process]::Start($psi)",
		"$proc.StandardOutput.BaseStream.CopyTo($fs)",
		"if ($null -ne $proc) { $proc.Dispose() }",
		"-p 2222 example.com download $platform",
		"System.Security.Cryptography.SHA256",
		`"$bin.old.$PID"`,
		"Move-Item -LiteralPath $bak -Destination $bin -Force",
		"[Environment]::GetEnvironmentVariable('Path', 'User')",
		"[Environment]::SetEnvironmentVariable('Path', $newUserPath, 'User')",
		"& $bin install --relay 'example.com:2222'",
		"ProxyJump example.com",
		"[Text.UTF8Encoding]::new($false)",
		"\n'@\n",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("installSnippetPS1 missing %q:\n%s", want, s)
		}
	}
	if !strings.HasSuffix(s, "\n}\n") {
		t.Errorf("installSnippetPS1 must end with closing scriptblock:\n%s", s)
	}
	if strings.Index(s, "& {") > strings.Index(s, "$ErrorActionPreference = 'Stop'") {
		t.Errorf("$ErrorActionPreference must be scoped inside & { ... }:\n%s", s)
	}
	// Only windows/* entries belong in the PowerShell checksum table.
	if strings.Contains(s, "'linux/amd64'") {
		t.Errorf("installSnippetPS1 included non-windows platform:\n%s", s)
	}

	// POSIX connect bootstrapper must exclude windows/* (device-only) from its
	// case list and available platforms message.
	sh := bootstrapScript(ParsePublic("example.com:2222"), cs, "", connectOpts{})
	if strings.Contains(sh, "windows/amd64") || strings.Contains(sh, "windows/arm64") {
		t.Errorf("POSIX bootstrapScript must not advertise windows platforms:\n%s", sh)
	}
	if !strings.Contains(sh, "available: linux/amd64") {
		t.Errorf("POSIX bootstrapScript missing linux/amd64 in available list:\n%s", sh)
	}
}

func TestScriptsWithDownloadBaseURL(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	fn, ok := clientFilename(platform)
	if !ok {
		t.Skipf("unsupported host platform %s", platform)
	}
	marker := filepath.Join(t.TempDir(), "ran")
	payload := "#!/bin/sh\necho \"$@\" > " + shq(marker) + "\n"
	sumArr := sha256.Sum256([]byte(payload))
	sum := hex.EncodeToString(sumArr[:])

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+fn {
			_, _ = w.Write([]byte(payload))
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	cs := newClientSet()
	cs.addSum(platform, fn, sum)
	cs.addSum("windows/amd64", "tunn-windows-amd64.exe", strings.Repeat("a", 64))
	pub := ParsePublic("example.com:2222")

	// Check syntax and content of connect, install, and install --ps1 scripts.
	connectSh := bootstrapScript(pub, cs, ts.URL, connectOpts{})
	installSh := installSnippet(pub, cs, ts.URL)
	installPS1 := installSnippetPS1(pub, cs, ts.URL)

	for name, script := range map[string]string{"connect": connectSh, "install": installSh} {
		if !strings.Contains(script, `url='`+ts.URL+`'"/tunn-$os-$arch"`) {
			t.Errorf("%s script missing HTTPS download URL:\n%s", name, script)
		}
		if strings.Contains(script, `download "$platform"`) {
			t.Errorf("%s script should not use ssh download when dlBaseURL is set:\n%s", name, script)
		}
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s script failed sh -n: %v\n%s", name, err, out)
		}
	}
	if !strings.Contains(installPS1, "$ProgressPreference = 'SilentlyContinue'") {
		t.Errorf("installSnippetPS1 missing $ProgressPreference:\n%s", installPS1)
	}
	if !strings.Contains(installPS1, `Invoke-WebRequest -UseBasicParsing`) {
		t.Errorf("installSnippetPS1 missing Invoke-WebRequest:\n%s", installPS1)
	}
	if !strings.Contains(installPS1, `$url = '`+ts.URL+`' + "/tunn-windows-$arch.exe"`) {
		t.Errorf("installSnippetPS1 missing direct dlBaseURL:\n%s", installPS1)
	}
	if strings.Contains(installPS1, "download $platform") {
		t.Errorf("installSnippetPS1 should not use ssh download when dlBaseURL is set:\n%s", installPS1)
	}

	// Actually execute connectSh against the mock release server.
	cache := t.TempDir()
	home := t.TempDir()
	cmd := exec.Command("sh")
	cmd.Stdin = strings.NewReader(connectSh)
	cmd.Env = append(os.Environ(), "HOME="+home, "TUNN_CACHE="+cache)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("connectSh execution failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(marker)
	if err != nil {
		t.Fatalf("downloaded client did not execute: %v", err)
	}
	if !strings.Contains(string(got), "connect --relay example.com:2222") {
		t.Errorf("downloaded client args = %q, want connect --relay example.com:2222", string(got))
	}
}
