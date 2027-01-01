package server

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"
)

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func assertShSyntax(t *testing.T, label, script string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return
	}
	cmd := exec.Command("sh", "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s failed sh -n: %v\n%s\n%s", label, err, out, script)
	}
}

func writeFakeClients(t *testing.T, files map[string][]byte) string {
	t.Helper()
	dir := t.TempDir()
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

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
	dir := writeFakeClients(t, map[string][]byte{"tunn-linux-amd64": []byte("bin")})
	bin := filepath.Join(dir, "tunn-linux-amd64")
	cs := newClientSet()
	cs.add("linux/amd64", bin)
	s := bootstrapScript(ParsePublic("example.com:2222"), cs, "", connectOpts{})
	assertContainsAll(t, "bootstrapScript", s,
		`'linux/amd64') sum=`+cs.byPlatform["linux/amd64"].sum(),
		`download "$platform" </dev/null`,
		"--relay 'example.com:2222'",
		`bin="$cache/tunn"`,
		`suffix=${name#tunn-}`,
		`link=${HOME:-}/.local/bin/tunn`,
		`ln -s "$bin" "$link"`,
		`exec "$bin" connect --relay`,
	)
	if strings.Contains(s, `tunn-$sum`) || strings.Contains(s, `ln -s "$cache/tunn"`) {
		t.Errorf("script still writes a versioned path or symlinks $cache/tunn:\n%s", s)
	}

	fg := bootstrapScript(ParsePublic("example.com:2222"), cs, "", connectOpts{foreground: true})
	if !strings.Contains(fg, `exec "$bin" connect --relay 'example.com:2222' --foreground`) {
		t.Errorf("foreground script should exec connect --foreground:\n%s", fg)
	}
	if regexp.MustCompile(`\bdaemon\b`).MatchString(fg) {
		t.Errorf("foreground script should not mention bare daemon verb:\n%s", fg)
	}

	cs.add("darwin/arm64", bin)
	multi := bootstrapScript(ParsePublic("example.com:2222"), cs, "", connectOpts{})
	assertContainsAll(t, "multi-platform", multi,
		`'darwin/arm64') sum=`,
		`'linux/amd64') sum=`,
		`available: darwin/arm64, linux/amd64`,
		`download "$platform" </dev/null`,
	)

	// All enrollment modes (--code, --oidc, and bare Device self-enroll) forward
	// --foreground and --name directly to `tunn connect`.
	withCode := bootstrapScript(ParsePublic("tunn.sh"), cs, "", connectOpts{code: "K7QW29XM4T", name: "gpu-1"})
	assertContainsAll(t, "bootstrapScript --code", withCode,
		`exec "$bin" connect --relay 'tunn.sh' --code 'K7QW2-9XM4T' --name 'gpu-1'`,
	)
	withName := bootstrapScript(ParsePublic("tunn.sh"), cs, "", connectOpts{name: "macbook", foreground: true})
	assertContainsAll(t, "bootstrapScript --name --foreground", withName,
		`exec "$bin" connect --relay 'tunn.sh' --foreground --name 'macbook'`,
	)

	dial := installSnippet(ParsePublic("example.com:2222"), cs, "")
	warm := `_signal --relay 'example.com:2222' --warm`
	assertContainsAll(t, "bootstrapper warm", s, `TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache "$bin" `+warm)
	assertContainsAll(t, "dial installer warm", dial, `TUNN_SSH=$ssh_cmd TUNN_CACHE=$cache "$cache/tunn" `+warm)

	deniedSh := deniedScript(ParsePublic("example.com:2222"), "ssh-ed25519 AAAA")
	assertContainsAll(t, "deniedScript", deniedSh,
		"not authorized as a node",
		"ssh -p 2222 example.com, [1] nodes → i",
		"ssh -p 2222 example.com connect --code <code> | sh",
	)
	for _, unwanted := range []string{"[1] nodes → a", "[1] nodes -> a", "ssh-ed25519 AAAA"} {
		if strings.Contains(deniedSh, unwanted) {
			t.Errorf("deniedScript contains stale %q:\n%s", unwanted, deniedSh)
		}
	}
	deniedPS1 := deniedScriptPS1(ParsePublic("example.com:2222"), "ssh-ed25519 AAAA")
	assertContainsAll(t, "deniedScriptPS1", deniedPS1,
		"not authorized as a node",
		"ssh -p 2222 example.com, [1] nodes -> i",
		"ssh -p 2222 example.com connect --ps1 --code <code> | Out-String | iex",
	)
	for _, unwanted := range []string{"[1] nodes -> a", "[1] nodes → a", "ssh-ed25519 AAAA"} {
		if strings.Contains(deniedPS1, unwanted) {
			t.Errorf("deniedScriptPS1 contains stale %q:\n%s", unwanted, deniedPS1)
		}
	}

	for name, script := range map[string]string{
		"default":      s,
		"multi":        multi,
		"withCode":     withCode,
		"withName":     withName,
		"missing":      bootstrapScript(ParsePublic("tunn.sh"), newClientSet(), "", connectOpts{}),
		"denied":       deniedScript(ParsePublic("tunn.sh"), "ssh-ed25519 AAAA"),
		"inviteErr":    inviteErrorScript(ParsePublic("tunn.sh"), "nope"),
		"alreadyNamed": alreadyNodeScript(ParsePublic("tunn.sh"), "room-b", "gpu"),
		"alreadyEmpty": alreadyNodeScript(ParsePublic("tunn.sh"), "room-b", ""),
		"dial":         dial,
		"dialEmpty":    installSnippet(ParsePublic("tunn.sh"), newClientSet(), ""),
	} {
		assertShSyntax(t, name, script)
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

// The bootstrapper lands the client at the single stable path $cache/tunn as
// a regular file, replacing a legacy symlink, and prunes the older
// tunn-<sha256> copies there (each was a distinct app to macOS's TCC).
func TestBootstrapStableInstall(t *testing.T) {
	// Keep sequential: writes and execs fakeSSH / $cache/tunn, which can hit
	// Linux ETXTBSY (golang/go#22315) if a sibling parallel test forks concurrently.
	dir := t.TempDir()
	payload := []byte("#!/bin/sh\nprintf connected > \"$MARKER\"\n")
	clientBin := filepath.Join(dir, "client")
	if err := os.WriteFile(clientBin, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	cs := newClientSet()
	cs.add(runtime.GOOS+"/"+runtime.GOARCH, clientBin)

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
		t.Fatalf("installed binary = %q, %v; want payload", got, err)
	}
	if target, err := os.Readlink(filepath.Join(home, ".local", "bin", "tunn")); err != nil || target != filepath.Join(cache, "tunn") {
		t.Fatalf("PATH link = %q, %v; want -> %s", target, err, filepath.Join(cache, "tunn"))
	}
	if _, err := os.Lstat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy %s not pruned: %v", filepath.Base(legacy), err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("installed client did not run: %v", err)
	}
}

func TestBootstrapShellQuoting(t *testing.T) {
	t.Parallel()
	dir := writeFakeClients(t, map[string][]byte{"tunn-x": []byte("bin")})
	cs := newClientSet()
	cs.add("linux/amd64", filepath.Join(dir, "tunn-x"))
	for _, shell := range []string{"herdr", `herdr --session "a b"`, `it's $HOME; echo pwned`, "`id`"} {
		script := bootstrapScript(ParsePublic("tunn.sh"), cs, "", connectOpts{shell: shell})
		lines := strings.Split(strings.TrimSpace(script), "\n")
		last := lines[len(lines)-1]
		if !strings.Contains(last, `exec "$bin" connect`) {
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
	assertTarget := func(want string) {
		t.Helper()
		got, err := os.Readlink(link)
		if err != nil || got != want {
			t.Fatalf("readlink = (%q, %v), want %q", got, err, want)
		}
	}

	run()
	assertTarget(bin)
	run() // idempotent
	assertTarget(bin)

	// Stale dangling link under cache is re-pointed.
	_ = os.Remove(link)
	if err := os.Symlink(filepath.Join(cache, "tunn-gone"), link); err != nil {
		t.Fatal(err)
	}
	run()
	assertTarget(bin)

	// Foreign link is left alone.
	_ = os.Remove(link)
	foreign := filepath.Join(dir, "other-tunn")
	if err := os.Symlink(foreign, link); err != nil {
		t.Fatal(err)
	}
	run()
	assertTarget(foreign)

	// Real binary is left alone.
	_ = os.Remove(link)
	dev := []byte("#!/bin/sh\necho dev\n")
	if err := os.WriteFile(link, dev, 0o755); err != nil {
		t.Fatal(err)
	}
	run()
	if got, err := os.ReadFile(link); err != nil || !bytes.Equal(got, dev) {
		t.Fatalf("dev binary clobbered: %q, %v", got, err)
	}

	// Missing client links nothing.
	_ = os.Remove(link)
	_ = os.Remove(bin)
	run()
	if _, err := os.Lstat(link); !os.IsNotExist(err) {
		t.Fatalf("missing client still linked: %v", err)
	}
}

func TestInstallSnippetPS1AndUpgradeStructure(t *testing.T) {
	t.Parallel()
	dir := writeFakeClients(t, map[string][]byte{
		"tunn-windows-amd64.exe": []byte("bin-tunn-windows-amd64.exe"),
		"tunn-windows-arm64.exe": []byte("bin-tunn-windows-arm64.exe"),
		"tunn-linux-amd64":       []byte("bin-tunn-linux-amd64"),
	})
	cs := newClientSet()
	cs.add("windows/amd64", filepath.Join(dir, "tunn-windows-amd64.exe"))
	cs.add("windows/arm64", filepath.Join(dir, "tunn-windows-arm64.exe"))
	cs.add("linux/amd64", filepath.Join(dir, "tunn-linux-amd64"))
	pub := ParsePublic("example.com:2222")

	s := installSnippetPS1(pub, cs, "")
	assertContainsAll(t, "installSnippetPS1", s,
		"\n& {\n",
		"$ErrorActionPreference = 'Stop'",
		"$env:PROCESSOR_ARCHITEW6432",
		"$env:PROCESSOR_ARCHITECTURE",
		"$ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($cache)",
		"$env:TUNN_SSH -and $env:TUNN_SSH.Trim()",
		"'windows/amd64' = '"+cs.byPlatform["windows/amd64"].sum()+"'",
		"'windows/arm64' = '"+cs.byPlatform["windows/arm64"].sum()+"'",
		"keeping existing tunn.exe",
		"New-Object System.Diagnostics.ProcessStartInfo",
		"[System.Diagnostics.Process]::Start($psi)",
		"$proc.StandardOutput.BaseStream.CopyTo($fs)",
		"if ($null -ne $proc) { $proc.Dispose() }",
		"-p 2222 example.com download $platform",
		"System.Security.Cryptography.SHA256",
		`"$bin.old.$PID"`,
		"Move-Item -LiteralPath $bak -Destination $bin -Force",
		"[Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames",
		"[Microsoft.Win32.RegistryValueKind]::ExpandString",
		"SendMessageTimeoutW",
		"& $runBin install --relay 'example.com:2222'",
		"ProxyJump example.com",
		"[Text.UTF8Encoding]::new($false)",
		"\n'@\n",
	)
	// SendMessageTimeoutW and Add-Type must be gated inside `if (-not $inUserPath)`.
	ifNotInUser := strings.Index(s, "if (-not $inUserPath)")
	addTypeIdx := strings.Index(s, "Add-Type -Namespace 'TunnNative'")
	sendMsgIdx := strings.Index(s, "SendMessageTimeoutW")
	finallyIdx := strings.Index(s, "$envKey.Dispose()")
	if !(ifNotInUser >= 0 && addTypeIdx > ifNotInUser && sendMsgIdx > addTypeIdx && finallyIdx > sendMsgIdx) {
		t.Errorf("WM_SETTINGCHANGE broadcast must live inside if (-not $inUserPath): if=%d addType=%d sendMsg=%d finally=%d", ifNotInUser, addTypeIdx, sendMsgIdx, finallyIdx)
	}
	if !strings.HasSuffix(s, "\n}\n") || strings.Index(s, "& {") > strings.Index(s, "$ErrorActionPreference = 'Stop'") {
		t.Errorf("installSnippetPS1 scriptblock scoping invalid:\n%s", s)
	}
	if strings.Contains(s, "'linux/amd64'") {
		t.Errorf("installSnippetPS1 included non-windows platform:\n%s", s)
	}

	// POSIX connect bootstrapper must exclude windows/* platforms.
	sh := bootstrapScript(pub, cs, "", connectOpts{})
	if strings.Contains(sh, "windows/amd64") || strings.Contains(sh, "windows/arm64") {
		t.Errorf("POSIX bootstrapScript advertised windows platforms:\n%s", sh)
	}
	if !strings.Contains(sh, "available: linux/amd64") {
		t.Errorf("POSIX bootstrapScript missing linux/amd64:\n%s", sh)
	}

	// Upgrade structure across all 5 PowerShell script generators.
	for _, tc := range []struct {
		name   string
		script string
	}{
		{"bootstrap-ssh", bootstrapScriptPS1(pub, cs, "", connectOpts{ps1: true, name: "win-mbp", foreground: true})},
		{"bootstrap-https", bootstrapScriptPS1(pub, cs, "https://releases.example.com/v1", connectOpts{ps1: true})},
		{"install-ssh", s},
		{"install-https", installSnippetPS1(pub, cs, "https://releases.example.com/v1")},
		{"install-http-endpoint", installSnippetHTTPPS1(pub, cs, "", "https://tunn.sh")},
	} {
		t.Run("ps1_upgrade/"+tc.name, func(t *testing.T) {
			if strings.Contains(tc.script, `$bak = "$bin.old"`) {
				t.Errorf("%s contains fixed backup assignment", tc.name)
			}
			assertContainsAll(t, tc.name, tc.script,
				`$bak = "$bin.old.$PID"`,
				"could not move locked $bin aside:",
				"could not move new binary into ${bin}:",
				".old*",
				"could not replace tunn.exe",
				"could not fetch the tunn client",
				"$got = Get-TunnSha256 $tmp",
				"$sum12 = if ($sum.Length -gt 12)",
				"[IO.FileAttributes]::ReparsePoint",
				"tunn.sh: using cached tunn client ($platform, sha256 $sum12$([char]0x2026))",
				"tunn.sh: verified tunn client ($platform, sha256 $sum12$([char]0x2026))",
				"$need = $false",
				"failed to upgrade tunn.exe",
				"checksum mismatch for tunn client; $fallbackMsg",
			)
			if strings.Contains(tc.script, "gh api") {
				t.Errorf("%s must never invoke gh", tc.name)
			}
			fetchErrIdx := strings.Index(tc.script, "could not fetch the tunn client")
			installIdx := strings.Index(tc.script, "$got = Get-TunnSha256 $tmp")
			replaceErrIdx := strings.Index(tc.script, "could not replace tunn.exe")
			if !(fetchErrIdx >= 0 && installIdx > fetchErrIdx && replaceErrIdx > installIdx) {
				t.Errorf("%s ordering invalid: fetch=%d install=%d replace=%d", tc.name, fetchErrIdx, installIdx, replaceErrIdx)
			}
			guardIdx := strings.Index(tc.script, "failed to upgrade tunn.exe")
			execIdx := strings.Index(tc.script, "& $runBin ")
			if !(guardIdx >= 0 && execIdx > guardIdx) {
				t.Errorf("%s upgrade guard must precede & $runBin: guard=%d exec=%d", tc.name, guardIdx, execIdx)
			}
		})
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

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+fn {
			_, _ = w.Write([]byte(payload))
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	cs := newClientSet()
	cs.addSum(platform, fn, sha256Hex([]byte(payload)))
	cs.addSum("windows/amd64", "tunn-windows-amd64.exe", strings.Repeat("a", 64))
	pub := ParsePublic("example.com:2222")

	connectSh := bootstrapScript(pub, cs, ts.URL, connectOpts{})
	installSh := installSnippet(pub, cs, ts.URL)
	installPS1 := installSnippetPS1(pub, cs, ts.URL)

	for name, script := range map[string]string{"connect": connectSh, "install": installSh} {
		assertContainsAll(t, name, script, `url='`+ts.URL+`'"/tunn-$os-$arch"`)
		if strings.Contains(script, `download "$platform"`) {
			t.Errorf("%s should not use ssh download when dlBaseURL is set", name)
		}
		assertShSyntax(t, name, script)
	}
	assertContainsAll(t, "installPS1", installPS1,
		"$ProgressPreference = 'SilentlyContinue'",
		"New-Object System.Net.WebClient",
		"$wc.DownloadFile($url, $tmp)",
		`$url = '`+ts.URL+`' + "/tunn-windows-$arch.exe"`,
	)
	if strings.Contains(installPS1, "download $platform") {
		t.Errorf("installPS1 should not use ssh download when dlBaseURL is set")
	}

	cmd := exec.Command("sh")
	cmd.Stdin = strings.NewReader(connectSh)
	cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "TUNN_CACHE="+t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("connectSh execution failed: %v\n%s", err, out)
	}
	got, err := os.ReadFile(marker)
	if err != nil || !strings.Contains(string(got), "connect --relay example.com:2222") {
		t.Fatalf("downloaded client marker = (%q, %v), want connect --relay example.com:2222", string(got), err)
	}
}

// ── cmdInstall (POSIX & PowerShell) ────────────────────────────────────────

func TestCmdInstall(t *testing.T) {
	t.Parallel()
	s := &Server{Public: ParsePublic("tunn.sh"), clients: newClientSet()}

	sess := &testSSHSession{}
	if code := s.cmdInstall(sess, nil); code != 0 {
		t.Fatalf("cmdInstall = %d, want 0", code)
	}
	got := sess.out.String()
	assertContainsAll(t, "default install", got,
		sshconfig.BlockStart,
		"Host *.tunn",
		"  ProxyJump tunn.sh",
		"install | sh",
		`exec "$cache/tunn" install --relay 'tunn.sh'`,
		`link=${HOME:-}/.local/bin/tunn`,
	)
	if strings.Contains(got, "ProxyCommand") || strings.Contains(got, "IdentityFile") {
		t.Errorf("default install should use ProxyJump without IdentityFile:\n%s", got)
	}
	assertShSyntax(t, "cmdInstall", got)

	for _, args := range [][]string{{"--dial"}, {"--dial=true"}} {
		d := &testSSHSession{}
		if code := s.cmdInstall(d, args); code != 0 || !strings.Contains(d.out.String(), `exec "$cache/tunn" install --relay 'tunn.sh'`) {
			t.Errorf("%v = (%d, %q)", args, code, d.out.String())
		}
	}

	plain := &testSSHSession{}
	if code := s.cmdInstall(plain, []string{"--dial=false"}); code != 0 {
		t.Fatalf("--dial=false = %d, want 0", code)
	}
	if !strings.Contains(plain.out.String(), "  ProxyJump tunn.sh") || strings.Contains(plain.out.String(), "ProxyCommand") || strings.Contains(plain.out.String(), `exec "$cache/tunn"`) {
		t.Errorf("--dial=false unexpected:\n%s", plain.out.String())
	}

	// PowerShell variants on custom port.
	sPort := &Server{Public: ParsePublic("tunn.sh:2222"), clients: newClientSet()}
	psDial := &testSSHSession{}
	if code := sPort.cmdInstall(psDial, []string{"--ps1"}); code != 0 || !strings.Contains(psDial.out.String(), "& $runBin install --relay 'tunn.sh:2222'") {
		t.Errorf("--ps1 = (%d, %q, %q)", code, psDial.out.String(), psDial.err.String())
	}
	psJump := &testSSHSession{}
	if code := sPort.cmdInstall(psJump, []string{"--ps1", "--dial=false"}); code != 0 || psJump.out.String() != sshconfig.SnippetPS1("tunn.sh", "2222", "") {
		t.Errorf("--ps1 --dial=false = (%d, %q)", code, psJump.out.String())
	}

	for _, args := range [][]string{{"--bogus"}, {"extra"}} {
		u := &testSSHSession{}
		if code := s.cmdInstall(u, args); code != 2 || !strings.Contains(u.err.String(), "usage: install [--dial=false] [--ps1]") {
			t.Errorf("%v = (%d, %q), want exit 2 usage", args, code, u.err.String())
		}
	}
}

// ── ClientSet, SHA256SUMS, DownloadBaseURL & HTTP install endpoints ────────

func TestLoadClientSetAndSHA256SUMS(t *testing.T) {
	t.Parallel()

	t.Run("dir_filtering", func(t *testing.T) {
		t.Parallel()
		dir := writeFakeClients(t, map[string][]byte{
			"tunn-linux-amd64": []byte("x"), "tunn-linux-arm64": []byte("x"), "tunn-darwin-arm64": []byte("x"),
			"tunn-windows-amd64.exe": []byte("x"), "tunn-windows-arm64.exe": []byte("x"),
			"tunn-windows-amd64": []byte("x"), "tunn-linux-amd64.exe": []byte("x"),
			"SHA256SUMS": []byte("x"), "tunn.sh-linux-amd64": []byte("x"), "tunn-linux-amd64.sha256": []byte("x"),
		})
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
	})

	t.Run("advertises_local_build", func(t *testing.T) {
		t.Parallel()
		dir := writeFakeClients(t, map[string][]byte{"tunn-linux-amd64": []byte("fake tunn client\n")})
		s := newSSHTestServer(t, Config{RoomsDir: t.TempDir(), ClientsDir: dir})
		if sum, ok := s.Mesh.ClientSum("linux/amd64"); !ok || len(sum) != 64 {
			t.Fatalf("ClientSum(linux/amd64) = %q, %v; want sha256", sum, ok)
		}
		if _, ok := s.Mesh.ClientSum("linux/arm64"); ok {
			t.Fatal("ClientSum reported absent platform")
		}
		if s.DownloadBaseURL != "" || s.Mesh.ClientDownloadURL("linux/amd64") != "" {
			t.Errorf("DownloadBaseURL = %q, ClientDownloadURL = %q, want empty", s.DownloadBaseURL, s.Mesh.ClientDownloadURL("linux/amd64"))
		}
	})

	t.Run("sha256sums_only_mode", func(t *testing.T) {
		t.Parallel()
		linuxSum, winSum, serverSum := strings.Repeat("a", 64), strings.Repeat("b", 64), strings.Repeat("c", 64)
		manifest := "# comment\n\n" + serverSum + "  tunn.sh-linux-amd64\n" +
			strings.ToUpper(linuxSum) + "  tunn-linux-amd64\n" + winSum + " *tunn-windows-amd64.exe\n"
		dir := writeFakeClients(t, map[string][]byte{"SHA256SUMS": []byte(manifest)})
		s := newSSHTestServer(t, Config{RoomsDir: t.TempDir(), ClientsDir: dir})
		if s.DownloadBaseURL != DefaultDownloadBaseURL {
			t.Fatalf("DownloadBaseURL = %q, want %q", s.DownloadBaseURL, DefaultDownloadBaseURL)
		}
		if got, ok := s.Mesh.ClientSum("linux/amd64"); !ok || got != linuxSum {
			t.Errorf("linux sum = (%q, %v), want %q", got, ok, linuxSum)
		}
		if got, ok := s.Mesh.ClientSum("windows/amd64"); !ok || got != winSum {
			t.Errorf("windows sum = (%q, %v), want %q", got, ok, winSum)
		}
		if got := s.Mesh.ClientDownloadURL("linux/amd64"); got != DefaultDownloadBaseURL+"/tunn-linux-amd64" {
			t.Errorf("linux URL = %q", got)
		}
		if got := s.Mesh.ClientDownloadURL("windows/amd64"); got != DefaultDownloadBaseURL+"/tunn-windows-amd64.exe" {
			t.Errorf("windows URL = %q", got)
		}
		if got := s.Mesh.ClientDownloadURL("darwin/arm64"); got != "" {
			t.Errorf("absent platform URL = %q, want empty", got)
		}
	})

	t.Run("on_disk_overrides_sha256sums", func(t *testing.T) {
		t.Parallel()
		diskPayload := []byte("on-disk-client-binary")
		manifest := strings.Repeat("f", 64) + "  tunn-linux-amd64\n" + strings.Repeat("e", 64) + "  tunn-darwin-arm64\n"
		dir := writeFakeClients(t, map[string][]byte{"tunn-linux-amd64": diskPayload, "SHA256SUMS": []byte(manifest)})
		cs, err := loadClientSet("", dir)
		if err != nil {
			t.Fatal(err)
		}
		if !cs.hasLocalFiles() {
			t.Fatal("hasLocalFiles() = false, want true")
		}
		if c, ok := cs.get("linux/amd64"); !ok || c.sum() != sha256Hex(diskPayload) {
			t.Errorf("linux sum = %q, want on-disk %q", c.sum(), sha256Hex(diskPayload))
		}
		if c, ok := cs.get("darwin/arm64"); !ok || c.sum() != strings.Repeat("e", 64) {
			t.Errorf("darwin sum = %q, want manifest entry", c.sum())
		}
	})

	t.Run("unsigned_manifest_json_only_mode", func(t *testing.T) {
		t.Parallel()
		linuxSum, darwinSum := strings.Repeat("a", 64), strings.Repeat("c", 64)
		for name, manifest := range map[string]string{
			"empty_sig":   `{"v":1,"release_ts":1767150000,"clients":{"linux/amd64":"` + linuxSum + `","darwin/arm64":"` + darwinSum + `"},"sig":""}`,
			"omitted_sig": `{"v":1,"release_ts":1767150000,"clients":{"linux/amd64":"` + linuxSum + `","darwin/arm64":"` + darwinSum + `"}}`,
		} {
			dir := writeFakeClients(t, map[string][]byte{"manifest.json": []byte(manifest)})
			cs, err := loadClientSet("", dir)
			if err != nil {
				t.Fatalf("%s: loadClientSet: %v", name, err)
			}
			if c, ok := cs.get("linux/amd64"); !ok || c.sum() != linuxSum {
				t.Errorf("%s: linux/amd64 sum = %q, want %q", name, c.sum(), linuxSum)
			}
			if c, ok := cs.get("darwin/arm64"); !ok || c.sum() != darwinSum {
				t.Errorf("%s: darwin/arm64 sum = %q, want %q", name, c.sum(), darwinSum)
			}
		}
	})

	t.Run("manifest_json_only_mode", func(t *testing.T) {
		t.Parallel()
		linuxSum, winSum := strings.Repeat("a", 64), strings.Repeat("b", 64)
		manifest := `{"v":1,"release_ts":1767150000,"clients":{"linux/amd64":"` + linuxSum + `","windows/amd64":"` + winSum + `"},"sig":"dummy"}`
		dir := writeFakeClients(t, map[string][]byte{"manifest.json": []byte(manifest)})
		s := newSSHTestServer(t, Config{RoomsDir: t.TempDir(), ClientsDir: dir})
		if s.DownloadBaseURL != DefaultDownloadBaseURL {
			t.Fatalf("DownloadBaseURL = %q, want %q", s.DownloadBaseURL, DefaultDownloadBaseURL)
		}
		if got, ok := s.Mesh.ClientSum("linux/amd64"); !ok || got != linuxSum {
			t.Errorf("linux sum = (%q, %v), want %q", got, ok, linuxSum)
		}
		if got, ok := s.Mesh.ClientSum("windows/amd64"); !ok || got != winSum {
			t.Errorf("windows sum = (%q, %v), want %q", got, ok, winSum)
		}
		if got := s.Mesh.ClientDownloadURL("windows/amd64"); got != DefaultDownloadBaseURL+"/tunn-windows-amd64.exe" {
			t.Errorf("windows URL = %q", got)
		}
		if got := s.Mesh.ClientDownloadURL("darwin/arm64"); got != "" {
			t.Errorf("absent platform URL = %q, want empty", got)
		}
	})

	t.Run("precedence_disk_over_manifest_over_sha256sums", func(t *testing.T) {
		t.Parallel()
		diskPayload := []byte("on-disk-client-binary")
		manifestSum := strings.Repeat("d", 64)
		sumsLinux := strings.Repeat("f", 64)
		sumsDarwin := strings.Repeat("e", 64)
		sumsArm := strings.Repeat("1", 64)
		manifest := `{"v":1,"release_ts":1767150000,"clients":{"linux/amd64":"` + manifestSum + `","darwin/arm64":"` + manifestSum + `"},"sig":"dummy"}`
		sums := sumsLinux + "  tunn-linux-amd64\n" + sumsDarwin + "  tunn-darwin-arm64\n" + sumsArm + "  tunn-linux-arm64\n"
		dir := writeFakeClients(t, map[string][]byte{
			"tunn-linux-amd64": diskPayload,
			"manifest.json":    []byte(manifest),
			"SHA256SUMS":       []byte(sums),
		})
		cs, err := loadClientSet("", dir)
		if err != nil {
			t.Fatal(err)
		}
		if c, ok := cs.get("linux/amd64"); !ok || c.sum() != sha256Hex(diskPayload) {
			t.Errorf("linux/amd64 sum = %q, want on-disk %q", c.sum(), sha256Hex(diskPayload))
		}
		if c, ok := cs.get("darwin/arm64"); !ok || c.sum() != manifestSum {
			t.Errorf("darwin/arm64 sum = %q, want manifest.json %q", c.sum(), manifestSum)
		}
		if c, ok := cs.get("linux/arm64"); !ok || c.sum() != sumsArm {
			t.Errorf("linux/arm64 sum = %q, want SHA256SUMS fallback %q", c.sum(), sumsArm)
		}
	})

	t.Run("errors", func(t *testing.T) {
		t.Parallel()
		if _, err := loadClientSet("", t.TempDir()); err == nil {
			t.Fatal("expected error for empty clientsDir")
		}
		for name, manifest := range map[string]string{
			"only_server": strings.Repeat("a", 64) + "  tunn.sh-linux-amd64\n",
			"bad_hex":     "not-a-sha256  tunn-linux-amd64\n",
		} {
			dir := writeFakeClients(t, map[string][]byte{"SHA256SUMS": []byte(manifest)})
			if _, err := loadClientSet("", dir); err == nil {
				t.Errorf("%s: expected error", name)
			}
		}
		for name, manifest := range map[string]string{
			"manifest_bad_json":    `{not-json`,
			"manifest_bad_version": `{"v":2,"clients":{"linux/amd64":"` + strings.Repeat("a", 64) + `"}}`,
			"manifest_bad_hex":     `{"v":1,"clients":{"linux/amd64":"not-a-sha256"}}`,
			"manifest_empty":       `{"v":1,"clients":{}}`,
		} {
			dir := writeFakeClients(t, map[string][]byte{"manifest.json": []byte(manifest)})
			if _, err := loadClientSet("", dir); err == nil {
				t.Errorf("%s: expected error", name)
			}
		}
	})
}

func TestDownloadBaseURLValidation(t *testing.T) {
	t.Parallel()
	for _, u := range []string{
		"ftp://example.com/releases",
		"https://",
		"https://user:pass@example.com/releases",
		"https://example.com/releases?foo=bar",
		"https://example.com/releases#frag",
		"https://example.com/releases\nrm -rf /",
		"https://example.com/releases with space",
	} {
		if _, err := New(Config{
			RoomsDir: t.TempDir(), HostKeyPath: filepath.Join(t.TempDir(), "host_ed25519"), Public: "tunn.sh", DownloadBaseURL: u,
		}); err == nil {
			t.Errorf("New accepted invalid DownloadBaseURL %q", u)
		}
	}
	s := newSSHTestServer(t, Config{RoomsDir: t.TempDir(), DownloadBaseURL: "https://example.com/dl/"})
	if s.DownloadBaseURL != "https://example.com/dl" {
		t.Errorf("DownloadBaseURL = %q, want trimmed", s.DownloadBaseURL)
	}
}

func TestHTTPInstallEndpointsAndE2E(t *testing.T) {
	t.Parallel()
	linuxBytes := []byte("elf-fake-linux-amd64-binary")
	winBytes := []byte("MZ-fake-windows-amd64-binary")
	files := map[string][]byte{
		"tunn-linux-amd64":       linuxBytes,
		"tunn-darwin-arm64":      []byte("macho-fake-darwin-arm64-binary"),
		"tunn-windows-amd64.exe": winBytes,
	}
	hostScript := []byte("#!/bin/sh\necho \"$@\" > \"$TUNN_TEST_OUT\"\necho \"TUNN_CACHE=$TUNN_CACHE\" >> \"$TUNN_TEST_OUT\"\n")
	wantShSum := sha256Hex(linuxBytes)
	dlCases := []struct {
		path string
		want []byte
	}{
		{"/dl/windows/amd64", winBytes},
		{"/dl/linux/amd64", linuxBytes},
	}
	if runtime.GOOS != "windows" {
		hostName := "tunn-" + runtime.GOOS + "-" + runtime.GOARCH
		files[hostName] = hostScript
		wantShSum = sha256Hex(hostScript)
		dlCases[1] = struct {
			path string
			want []byte
		}{"/dl/" + runtime.GOOS + "/" + runtime.GOARCH, hostScript}
	}
	clientsDir := writeFakeClients(t, files)

	srv := newSSHTestServer(t, Config{Addr: "127.0.0.1:2222", WebAddr: "127.0.0.1:0", ClientsDir: clientsDir})
	ts := httptest.NewServer(srv.Web.Handler)
	defer ts.Close()

	httpGet := func(path string) (int, http.Header, []byte) {
		t.Helper()
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header, b
	}

	// 1. GET /dl/{os}/{arch}
	for _, tc := range dlCases {
		code, hdr, got := httpGet(tc.path)
		if code != http.StatusOK || string(got) != string(tc.want) || hdr.Get("Content-Type") != "application/octet-stream" {
			t.Fatalf("GET %s = (%d, ct=%q, len=%d)", tc.path, code, hdr.Get("Content-Type"), len(got))
		}
	}
	if code, _, _ := httpGet("/dl/freebsd/amd64"); code != http.StatusNotFound {
		t.Errorf("GET /dl/freebsd/amd64 = %d, want 404", code)
	}

	// 2. GET /install.sh
	code, _, shBytes := httpGet("/install.sh")
	if code != http.StatusOK {
		t.Fatalf("GET /install.sh = %d, want 200", code)
	}
	shScript := string(shBytes)
	assertContainsAll(t, "/install.sh", shScript,
		"#!/bin/sh", "curl -fsSL "+ts.URL+"/install.sh | sh", wantShSum,
		"/dl/$os/$arch", "curl -fsSL", "wget -qO", `exec "$cache/tunn" install --relay 'tunn.sh'`,
	)
	if strings.Contains(shScript, "windows/amd64") || strings.Contains(shScript, `download "$platform"`) {
		t.Errorf("/install.sh unexpected content:\n%s", shScript)
	}
	assertShSyntax(t, "/install.sh", shScript)

	if runtime.GOOS != "windows" {
		if _, err := exec.LookPath("curl"); err == nil {
			home := t.TempDir()
			cache := filepath.Join(home, ".cache", "tunn.sh")
			if err := os.MkdirAll(cache, 0o700); err != nil {
				t.Fatal(err)
			}
			oldVersioned := filepath.Join(cache, "tunn-"+strings.Repeat("a", 64))
			if err := os.WriteFile(oldVersioned, []byte("old"), 0o755); err != nil {
				t.Fatal(err)
			}
			outFile := filepath.Join(home, "invoked.txt")
			cmd := exec.Command("sh")
			cmd.Stdin = strings.NewReader(shScript)
			cmd.Env = append(os.Environ(), "HOME="+home, "TUNN_CACHE="+cache, "TUNN_TEST_OUT="+outFile)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("e2e /install.sh failed: %v\n%s", err, out)
			}
			if gotBin, err := os.ReadFile(filepath.Join(cache, "tunn")); err != nil || string(gotBin) != string(hostScript) {
				t.Errorf("installed binary mismatch: err=%v", err)
			}
			if _, err := os.Stat(oldVersioned); !os.IsNotExist(err) {
				t.Errorf("old versioned binary was not cleaned up")
			}
			if target, err := os.Readlink(filepath.Join(home, ".local", "bin", "tunn")); err != nil || target != filepath.Join(cache, "tunn") {
				t.Errorf("symlink = (%q, %v), want %q", target, err, filepath.Join(cache, "tunn"))
			}
			if invoked, err := os.ReadFile(outFile); err != nil || !strings.Contains(string(invoked), "install --relay tunn.sh") {
				t.Errorf("tunn invocation = (%q, %v)", string(invoked), err)
			}
		}
	}

	// 3. GET /install.ps1
	code, _, ps1Bytes := httpGet("/install.ps1")
	if code != http.StatusOK {
		t.Fatalf("GET /install.ps1 = %d, want 200", code)
	}
	ps1Script := string(ps1Bytes)
	assertContainsAll(t, "/install.ps1", ps1Script,
		"irm "+ts.URL+"/install.ps1 | iex", "\n& {\n", "$ErrorActionPreference = 'Stop'",
		"$ProgressPreference = 'SilentlyContinue'", "'windows/amd64' = '"+sha256Hex(winBytes)+"'",
		"[Net.SecurityProtocolType]::Tls12", "New-Object System.Net.WebClient", "$wc.DownloadFile($url, $tmp)",
		`/dl/windows/$arch`, `& $runBin install --relay 'tunn.sh'`, "}\n",
	)
	if strings.Contains(ps1Script, "linux/amd64") || strings.Contains(ps1Script, "darwin/arm64") {
		t.Errorf("/install.ps1 included unix platform:\n%s", ps1Script)
	}
}

func TestHTTPInstallFallbackSanitizeAndDownloadBaseURL(t *testing.T) {
	t.Parallel()

	t.Run("fallback_when_no_client", func(t *testing.T) {
		t.Parallel()
		if runtime.GOOS == "windows" {
			t.Skip("POSIX sh test")
		}
		srv := newSSHTestServer(t, Config{Addr: "127.0.0.1:2222", WebAddr: "127.0.0.1:0"})
		ts := httptest.NewServer(srv.Web.Handler)
		defer ts.Close()

		resp, err := http.Get(ts.URL + "/install.sh")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()

		home := t.TempDir()
		cmd := exec.Command("sh")
		cmd.Stdin = strings.NewReader(string(body))
		cmd.Env = append(os.Environ(), "HOME="+home)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("fallback /install.sh failed: %v\n%s", err, out)
		}
		cfg, err := os.ReadFile(filepath.Join(home, ".ssh", "config"))
		if err != nil {
			t.Fatalf("missing ~/.ssh/config: %v", err)
		}
		absInc := filepath.ToSlash(filepath.Join(home, ".ssh", "config.d", "tunn.conf"))
		hasInc := false
		for _, line := range strings.Split(string(cfg), "\n") {
			line = strings.TrimSpace(line)
			if line == "Include config.d/tunn.conf" || line == "Include "+absInc || line == `Include "`+absInc+`"` {
				hasInc = true
				break
			}
		}
		if !hasInc {
			t.Errorf("~/.ssh/config missing Include:\n%s", cfg)
		}
		if incCfg, err := os.ReadFile(filepath.Join(home, ".ssh", "config.d", "tunn.conf")); err != nil || !strings.Contains(string(incCfg), "ProxyJump tunn.sh") {
			t.Errorf("tunn.conf = (%q, %v), want ProxyJump tunn.sh", string(incCfg), err)
		}
	})

	t.Run("sanitizes_newlines", func(t *testing.T) {
		t.Parallel()
		pub := ParsePublic("tunn.sh")
		if sh := installSnippetHTTP(pub, nil, "", "https://tunn.sh\nrm -rf /"); strings.Contains(sh, "\nrm -rf /") {
			t.Errorf("newline injected into installSnippetHTTP:\n%s", sh)
		}
		if ps1 := installSnippetHTTPPS1(pub, nil, "", "https://tunn.sh\r\nWrite-Host pwned"); strings.Contains(ps1, "\nWrite-Host pwned") {
			t.Errorf("newline injected into installSnippetHTTPPS1:\n%s", ps1)
		}
	})

	t.Run("download_base_url", func(t *testing.T) {
		t.Parallel()
		manifest := strings.Repeat("a", 64) + "  tunn-linux-amd64\n" + strings.Repeat("b", 64) + "  tunn-windows-amd64.exe\n"
		dir := writeFakeClients(t, map[string][]byte{"SHA256SUMS": []byte(manifest)})
		const dlBase = "https://releases.example.com/prod"
		srv := newSSHTestServer(t, Config{Addr: "127.0.0.1:2222", WebAddr: "127.0.0.1:0", ClientsDir: dir, DownloadBaseURL: dlBase})
		ts := httptest.NewServer(srv.Web.Handler)
		defer ts.Close()

		noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
		for _, tc := range []struct{ path, wantLoc string }{
			{"/dl/linux/amd64", dlBase + "/tunn-linux-amd64"},
			{"/dl/windows/amd64", dlBase + "/tunn-windows-amd64.exe"},
		} {
			resp, err := noRedirect.Get(ts.URL + tc.path)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusFound || resp.Header.Get("Location") != tc.wantLoc || resp.Header.Get("Cache-Control") != "no-store" {
				t.Errorf("GET %s = (%d loc=%q cc=%q), want (302 %q no-store)", tc.path, resp.StatusCode, resp.Header.Get("Location"), resp.Header.Get("Cache-Control"), tc.wantLoc)
			}
		}

		resp, err := http.Get(ts.URL + "/install.sh")
		if err != nil {
			t.Fatal(err)
		}
		shBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(shBody), `url='`+dlBase+`'"/tunn-$os-$arch"`) || strings.Contains(string(shBody), "/dl/$os/$arch") {
			t.Errorf("/install.sh dlBaseURL mismatch:\n%s", shBody)
		}

		resp, err = http.Get(ts.URL + "/install.ps1")
		if err != nil {
			t.Fatal(err)
		}
		ps1Body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(ps1Body), `$url = '`+dlBase+`' + "/tunn-windows-$arch.exe"`) || strings.Contains(string(ps1Body), "/dl/windows/$arch") {
			t.Errorf("/install.ps1 dlBaseURL mismatch:\n%s", ps1Body)
		}
	})
}

// ── cmdSync & cmdDownload ──────────────────────────────────────────────────

type syncReply struct {
	Build       string `json:"build"`
	DownloadURL string `json:"download_url"`
	Room        string `json:"room"`
	CallerFP    string `json:"caller_fp"`
}

func TestCmdSyncAndDownload(t *testing.T) {
	t.Parallel()
	s, roomID, adminPK, adminKey := newLocalMeshServer(t)
	dir := writeFakeClients(t, map[string][]byte{"tunn-linux-amd64": []byte("fake tunn client\n")})
	cs := newClientSet()
	cs.add("linux/amd64", filepath.Join(dir, "tunn-linux-amd64"))
	s.clients = cs

	runSync := func(args []string) syncReply {
		t.Helper()
		sess := &testSSHSession{pk: adminPK}
		if code := s.cmdSync(sess, args); code != 0 {
			t.Fatalf("cmdSync(%v) = %d, stderr %q", args, code, sess.err.String())
		}
		var got syncReply
		if err := json.Unmarshal(sess.out.Bytes(), &got); err != nil {
			t.Fatalf("unmarshal %q: %v", sess.out.String(), err)
		}
		return got
	}

	// Known platform without DownloadBaseURL.
	got := runSync([]string{"linux/amd64"})
	if want := cs.byPlatform["linux/amd64"].sum(); got.Build != want || got.Build == "" || got.Room != roomID || got.DownloadURL != "" {
		t.Errorf("sync linux/amd64 = %+v, want build=%q room=%q", got, want, roomID)
	}
	if wantFP := store.KeyFingerprint(adminKey); got.CallerFP != wantFP || wantFP == "" {
		t.Errorf("caller_fp = %q, want %q", got.CallerFP, wantFP)
	}

	// Unknown platform returns empty build/url with room ID.
	got = runSync([]string{"plan9/mips"})
	if got.Build != "" || got.DownloadURL != "" || got.Room != roomID {
		t.Errorf("sync plan9/mips = %+v, want empty build/url room=%q", got, roomID)
	}

	// Unknown SSH key can download local binaries when DownloadBaseURL == ""
	// (needed so `connect --code <code> | sh` works before host_ed25519 is enrolled).
	strangerPK, _ := sessionKeyPair(t)
	strangerDL := &testSSHSession{pk: strangerPK}
	if code := s.cmdDownload(strangerDL, []string{"linux/amd64"}); code != 0 || strangerDL.out.String() != "fake tunn client\n" || strangerDL.err.Len() != 0 {
		t.Errorf("cmdDownload(stranger, local) = (%d, out=%q, err=%q), want exit 0 with binary", code, strangerDL.out.String(), strangerDL.err.String())
	}

	// With DownloadBaseURL configured, sync includes download_url and cmdDownload
	// refuses both room members and unknown SSH keys.
	s.DownloadBaseURL = "https://github.com/wsxiaoys/tunn.sh/releases/download/prod"
	wantURL := s.DownloadBaseURL + "/tunn-linux-amd64"
	got = runSync([]string{"linux/amd64"})
	if got.DownloadURL != wantURL {
		t.Errorf("download_url = %q, want %q", got.DownloadURL, wantURL)
	}
	dlSess := &testSSHSession{pk: adminPK}
	if code := s.cmdDownload(dlSess, []string{"linux/amd64"}); code != 1 || dlSess.out.Len() != 0 || !strings.Contains(dlSess.err.String(), wantURL) {
		t.Errorf("cmdDownload = (%d, out=%d, err=%q), want exit 1 mentioning %q", code, dlSess.out.Len(), dlSess.err.String(), wantURL)
	}
	strangerDLBase := &testSSHSession{pk: strangerPK}
	if code := s.cmdDownload(strangerDLBase, []string{"linux/amd64"}); code != 1 || strangerDLBase.out.Len() != 0 || !strings.Contains(strangerDLBase.err.String(), wantURL) {
		t.Errorf("cmdDownload(stranger, dlBaseURL) = (%d, out=%d, err=%q), want exit 1 mentioning %q", code, strangerDLBase.out.Len(), strangerDLBase.err.String(), wantURL)
	}

	// Usage error (missing platform) -> exit 2.
	usageSess := &testSSHSession{pk: adminPK}
	if code := s.cmdSync(usageSess, nil); code != 2 || !strings.Contains(usageSess.err.String(), "usage") {
		t.Errorf("cmdSync(nil) = (%d, %q), want exit 2 usage", code, usageSess.err.String())
	}

	// Key not in any room -> sync still refused.
	authSess := &testSSHSession{pk: strangerPK}
	if code := s.cmdSync(authSess, []string{"linux/amd64"}); code == 0 || !strings.Contains(authSess.err.String(), "not in a room") {
		t.Errorf("cmdSync(stranger) = (%d, %q), want non-zero not in a room", code, authSess.err.String())
	}
}

func TestBootstrapAndInstallVerificationAndCacheHit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh execution test")
	}
	platform := runtime.GOOS + "/" + runtime.GOARCH
	fn, ok := clientFilename(platform)
	if !ok {
		t.Skipf("unsupported host platform %s", platform)
	}

	payload := []byte("#!/bin/sh\nexit 0\n")
	sum := sha256Hex(payload)
	sum12 := sum[:12]
	wantFetch := "tunn.sh: fetching tunn client (" + platform + ")"
	wantVerified := "tunn.sh: verified tunn client (" + platform + ", sha256 " + sum12 + "…)"
	wantCached := "tunn.sh: using cached tunn client (" + platform + ", sha256 " + sum12 + "…)"

	var dlHits int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+fn || r.URL.Path == "/dl/"+platform {
			dlHits++
			_, _ = w.Write(payload)
			return
		}
		http.NotFound(w, r)
	}))
	defer ts.Close()

	cs := newClientSet()
	cs.addSum(platform, fn, sum)
	pub := ParsePublic("tunn.sh")

	// Also verify SSH-download strict & best-effort scripts with a fake ssh.
	clientBin := filepath.Join(t.TempDir(), "client")
	if err := os.WriteFile(clientBin, payload, 0o755); err != nil {
		t.Fatal(err)
	}
	csLocal := newClientSet()
	csLocal.add(platform, clientBin)
	sshHitsFile := filepath.Join(t.TempDir(), "ssh-hits")
	fakeSSH := filepath.Join(t.TempDir(), "fake-ssh.sh")
	if err := os.WriteFile(fakeSSH, []byte("#!/bin/sh\necho hit >> "+shq(sshHitsFile)+"\ncat "+shq(clientBin)+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		script    string
		useHTTP   bool
		sshEnv    string
		resetHits func()
		getHits   func() int
	}{
		{
			name:      "strict_connect_ssh",
			script:    bootstrapScript(pub, csLocal, "", connectOpts{}),
			sshEnv:    fakeSSH,
			resetHits: func() { _ = os.Remove(sshHitsFile) },
			getHits: func() int {
				b, err := os.ReadFile(sshHitsFile)
				if err != nil {
					return 0
				}
				return strings.Count(string(b), "hit")
			},
		},
		{
			name:      "strict_connect_https",
			script:    bootstrapScript(pub, cs, ts.URL, connectOpts{}),
			useHTTP:   true,
			resetHits: func() { dlHits = 0 },
			getHits:   func() int { return dlHits },
		},
		{
			name:      "best_effort_install_ssh",
			script:    installSnippet(pub, csLocal, ""),
			sshEnv:    fakeSSH,
			resetHits: func() { _ = os.Remove(sshHitsFile) },
			getHits: func() int {
				b, err := os.ReadFile(sshHitsFile)
				if err != nil {
					return 0
				}
				return strings.Count(string(b), "hit")
			},
		},
		{
			name:      "best_effort_install_https",
			script:    installSnippetHTTP(pub, csLocal, "", ts.URL),
			useHTTP:   true,
			resetHits: func() { dlHits = 0 },
			getHits:   func() int { return dlHits },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assertShSyntax(t, tc.name, tc.script)
			if strings.Contains(tc.script, "gh api") {
				t.Fatalf("%s must never invoke gh", tc.name)
			}
			if tc.useHTTP {
				if _, err := exec.LookPath("curl"); err != nil {
					if _, werr := exec.LookPath("wget"); werr != nil {
						t.Skip("neither curl nor wget installed")
					}
				}
			}

			home := t.TempDir()
			cache := filepath.Join(home, "cache")
			runOnce := func() (stdout, stderr string) {
				t.Helper()
				cmd := exec.Command("sh")
				cmd.Stdin = strings.NewReader(tc.script)
				env := append(os.Environ(), "HOME="+home, "TUNN_CACHE="+cache)
				if tc.sshEnv != "" {
					env = append(env, "TUNN_SSH="+tc.sshEnv)
				}
				cmd.Env = env
				var outBuf, errBuf bytes.Buffer
				cmd.Stdout, cmd.Stderr = &outBuf, &errBuf
				if err := cmd.Run(); err != nil {
					t.Fatalf("script failed: %v\nstdout:\n%s\nstderr:\n%s", err, outBuf.String(), errBuf.String())
				}
				return outBuf.String(), errBuf.String()
			}

			// 1. Fresh download: emits fetching + verified with 12-hex prefix on stderr.
			tc.resetHits()
			out1, err1 := runOnce()
			if out1 != "" {
				t.Errorf("fresh run polluted stdout: %q", out1)
			}
			if !strings.Contains(err1, wantFetch) {
				t.Errorf("fresh stderr missing %q:\n%s", wantFetch, err1)
			}
			if !strings.Contains(err1, wantVerified) {
				t.Errorf("fresh stderr missing %q:\n%s", wantVerified, err1)
			}
			if strings.Contains(err1, "using cached tunn client") {
				t.Errorf("fresh stderr unexpectedly reported cache hit:\n%s", err1)
			}
			if tc.getHits() != 1 {
				t.Errorf("fresh run fetch hits = %d, want 1", tc.getHits())
			}

			// 2. Cache hit: emits using cached tunn client on stderr and skips fetch.
			tc.resetHits()
			out2, err2 := runOnce()
			if out2 != "" {
				t.Errorf("cached run polluted stdout: %q", out2)
			}
			if !strings.Contains(err2, wantCached) {
				t.Errorf("cached stderr missing %q:\n%s", wantCached, err2)
			}
			if strings.Contains(err2, "fetching tunn client") || strings.Contains(err2, "verified tunn client") {
				t.Errorf("cached stderr unexpectedly fetched/verified:\n%s", err2)
			}
			if tc.getHits() != 0 {
				t.Errorf("cached run fetch hits = %d, want 0", tc.getHits())
			}
		})
	}
}
