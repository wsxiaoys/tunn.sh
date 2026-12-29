//go:build windows

package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"unicode/utf16"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"
)

// TestWindowsPS1InstallersLive exercises the real generated PowerShell
// installers (`install --ps1` and `install --dial=false --ps1`) against a
// live in-process tunn.sh SSH server using real Win32-OpenSSH (`ssh.exe`),
// Windows PowerShell 5.1 (`powershell.exe`), and PowerShell 7 (`pwsh.exe`)
// when present.
func TestWindowsPS1InstallersLive(t *testing.T) {
	t.Parallel()
	sshExe, err := exec.LookPath("ssh")
	if err != nil {
		t.Skipf("ssh not on PATH: %v", err)
	}

	// Build a real tunn-windows-<arch>.exe binary for the server to hand out.
	clientsDir := t.TempDir()
	clientName := fmt.Sprintf("tunn-windows-%s.exe", runtime.GOARCH)
	builtClient := filepath.Join(clientsDir, clientName)
	buildCmd := exec.Command("go", "build", "-o", builtClient, "../../cmd/tunn")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build tunn.exe: %v\n%s", err, out)
	}
	wantSHA, err := selfupdate.FileSHA256(builtClient)
	if err != nil {
		t.Fatal(err)
	}

	// Bind an ephemeral loopback port and start a real tunn.sh SSH server.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	publicAddr := "127.0.0.1:" + port

	srvDir := t.TempDir()
	srv, err := New(Config{
		Addr:        ln.Addr().String(),
		Public:      publicAddr,
		HostKeyPath: filepath.Join(srvDir, "host_ed25519"),
		RoomsDir:    filepath.Join(srvDir, "rooms"),
		ClientsDir:  clientsDir,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	go func() { _ = srv.SSH.Serve(ln) }()

	// Generate a throwaway caller SSH key and register it in a room so `install`
	// and `download` succeed.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Mesh.Store.CreateRoom(store.KeyString(sshPub)); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	keyDir := t.TempDir()
	keyPath := filepath.Join(keyDir, "caller_ed25519")
	pemBlock, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	restrictWindowsKeyACL(t, keyPath)

	// Save and restore User PATH registry value so the test leaves the runner clean.
	origUserPath := getWindowsUserPath(t)
	t.Cleanup(func() { setWindowsUserPath(t, origUserPath) })

	// Discover available PowerShell binaries: Windows PowerShell 5.1 and PS 7+.
	var shells []struct {
		name string
		exe  string
	}
	for _, cand := range []struct{ name, bin string }{
		{"powershell-5.1", "powershell.exe"},
		{"pwsh-7", "pwsh.exe"},
	} {
		if p, err := exec.LookPath(cand.bin); err == nil {
			shells = append(shells, struct{ name, exe string }{cand.name, p})
		}
	}
	if len(shells) == 0 {
		t.Fatal("neither powershell.exe nor pwsh.exe found on PATH")
	}

	sshBase := fmt.Sprintf("ssh -i %s -o StrictHostKeyChecking=no -o UserKnownHostsFile=NUL -o BatchMode=yes", keyPath)

	for _, sh := range shells {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			// Include a space in USERPROFILE to verify space handling in cache
			// paths, ~/.ssh/config, and ProxyCommand quoting.
			home := filepath.Join(t.TempDir(), "dev user")
			if err := os.MkdirAll(home, 0o755); err != nil {
				t.Fatal(err)
			}
			runtimeDir := t.TempDir()
			installedBin := filepath.Join(home, ".cache", "tunn.sh", "tunn.exe")
			// `_signal --warm` spawns a detached background `tunn.exe _signal`
			// proxy; terminate any process running from installedBin before
			// TempDir cleanup so Windows releases the image lock.
			t.Cleanup(func() {
				stopExeProcesses(installedBin)
			})

			env := replaceEnv(os.Environ(), map[string]string{
				"USERPROFILE":  home,
				"HOME":         home,
				"TUNN_SSH":     sshBase,
				"TUNN_CACHE":   "",
				"TUNN_RUNTIME": runtimeDir,
			})

			// 1. Run `install --ps1 | Out-String | iex` and verify scope isolation,
			//    raw binary download integrity, PATH update, and UTF-8 no-BOM config.
			dialCmd := fmt.Sprintf(
				`$ErrorActionPreference = 'Continue'; `+
					`%s -p %s 127.0.0.1 install --ps1 | Out-String | iex; `+
					`Write-Output ("EAP=" + $ErrorActionPreference); `+
					`Write-Output ("LEAK_BIN=" + (Test-Path variable:bin)); `+
					`Write-Output ("LEAK_CACHE=" + (Test-Path variable:cache)); `+
					`Write-Output ("LEAK_SUMS=" + (Test-Path variable:sums)); `+
					`Write-Output ("PATH_HAS_CACHE=" + ($env:Path -like '*\.cache\tunn.sh*'))`,
				sshBase, port,
			)
			out := runPS(t, sh.exe, env, dialCmd)
			for _, want := range []string{
				"EAP=Continue",
				"LEAK_BIN=False",
				"LEAK_CACHE=False",
				"LEAK_SUMS=False",
				"PATH_HAS_CACHE=True",
			} {
				if !strings.Contains(out, want) {
					t.Fatalf("dial installer output missing %q:\n%s", want, out)
				}
			}

			gotSHA, err := selfupdate.FileSHA256(installedBin)
			if err != nil {
				t.Fatalf("downloaded tunn.exe missing: %v", err)
			}
			if gotSHA != wantSHA {
				t.Fatalf("downloaded tunn.exe SHA256 = %s, want %s", gotSHA, wantSHA)
			}

			cfgPath := filepath.Join(home, ".ssh", "config")
			incPath := sshconfig.IncludePath(cfgPath)
			cfgBytes, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatalf("read ~/.ssh/config: %v", err)
			}
			if bytes.HasPrefix(cfgBytes, []byte{0xEF, 0xBB, 0xBF}) {
				t.Fatalf("~/.ssh/config has UTF-8 BOM")
			}
			if bytes.Contains(cfgBytes, []byte("\r\n")) {
				t.Fatalf("~/.ssh/config contains CRLF:\n%s", cfgBytes)
			}
			if !strings.Contains(string(cfgBytes), sshconfig.IncludeLine) {
				t.Fatalf("~/.ssh/config missing %q:\n%s", sshconfig.IncludeLine, cfgBytes)
			}
			incBytes, err := os.ReadFile(incPath)
			if err != nil {
				t.Fatalf("read ~/.ssh/config.d/tunn.conf: %v", err)
			}
			if bytes.HasPrefix(incBytes, []byte{0xEF, 0xBB, 0xBF}) {
				t.Fatalf("~/.ssh/config.d/tunn.conf has UTF-8 BOM")
			}
			if bytes.Contains(incBytes, []byte("\r\n")) {
				t.Fatalf("~/.ssh/config.d/tunn.conf contains CRLF:\n%s", incBytes)
			}
			wantSlashBin := strings.ReplaceAll(installedBin, `\`, "/")
			wantPC := fmt.Sprintf(`ProxyCommand "%s" dial --relay 127.0.0.1 -- %%h %%p`, wantSlashBin)
			if !strings.Contains(string(incBytes), wantPC) {
				t.Fatalf("~/.ssh/config.d/tunn.conf missing %q:\n%s", wantPC, incBytes)
			}

			// Verify real Win32-OpenSSH parses the generated config cleanly.
			sshG := exec.Command(sshExe, "-F", cfgPath, "-G", "demo.tunn")
			sshG.Env = env
			sshGOut, err := sshG.CombinedOutput()
			if err != nil {
				t.Fatalf("ssh -F config -G demo.tunn failed: %v\n%s", err, sshGOut)
			}
			wantResolved := fmt.Sprintf(`proxycommand "%s" dial --relay 127.0.0.1 -- %%h %%p`, wantSlashBin)
			if !strings.Contains(strings.ToLower(string(sshGOut)), strings.ToLower(wantResolved)) {
				t.Fatalf("ssh -G output missing expected proxycommand %q:\n%s", wantResolved, sshGOut)
			}

			// Verify downloaded tunn.exe subcommands work natively on Windows.
			verOut, err := exec.Command(installedBin, "version").CombinedOutput()
			if err != nil || !strings.Contains(string(verOut), "tunn windows/") {
				t.Fatalf("tunn.exe version: err=%v out=%q", err, verOut)
			}
			helpCmd := exec.Command(installedBin, "connect", "--help")
			helpOut, err := helpCmd.CombinedOutput()
			if err != nil || !strings.Contains(string(helpOut), "--system") || !strings.Contains(string(helpOut), "--session") {
				t.Fatalf("tunn.exe connect --help: err=%v out=%q", err, helpOut)
			}
			badFlagCmd := exec.Command(installedBin, "connect", "--system", "--session")
			badFlagOut, err := badFlagCmd.CombinedOutput()
			if err == nil || !strings.Contains(string(badFlagOut), "cannot be used together") {
				t.Fatalf("tunn.exe connect --system --session: err=%v out=%q", err, badFlagOut)
			}

			// Verify _refresh-ssh-config preserves the Windows ProxyCommand.
			refCmd := exec.Command(installedBin, "_refresh-ssh-config", "--relay", "127.0.0.1")
			refCmd.Env = env
			if refOut, err := refCmd.CombinedOutput(); err != nil {
				t.Fatalf("_refresh-ssh-config: %v\n%s", err, refOut)
			}
			refBytes, _ := os.ReadFile(incPath)
			if !strings.Contains(string(refBytes), wantPC) || strings.Contains(string(refBytes), "sh -c") {
				t.Fatalf("_refresh-ssh-config broke Windows config:\n%s", refBytes)
			}

			// 2. Run `install --dial=false --ps1 | Out-String | iex` and verify
			//    ProxyJump replacement, no BOM, and scope isolation.
			jumpCmd := fmt.Sprintf(
				`$ErrorActionPreference = 'Continue'; `+
					`%s -p %s 127.0.0.1 install --dial=false --ps1 | Out-String | iex; `+
					`Write-Output ("EAP=" + $ErrorActionPreference); `+
					`Write-Output ("LEAK_BLOCK=" + (Test-Path variable:block))`,
				sshBase, port,
			)
			jumpOut := runPS(t, sh.exe, env, jumpCmd)
			if !strings.Contains(jumpOut, "EAP=Continue") || !strings.Contains(jumpOut, "LEAK_BLOCK=False") {
				t.Fatalf("ProxyJump installer scope check failed:\n%s", jumpOut)
			}
			jumpCfg, err := os.ReadFile(cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.HasPrefix(jumpCfg, []byte{0xEF, 0xBB, 0xBF}) {
				t.Fatalf("ProxyJump ~/.ssh/config has UTF-8 BOM")
			}
			if strings.Count(string(jumpCfg), sshconfig.IncludeLine) != 1 {
				t.Fatalf("expected exactly 1 Include line:\n%s", jumpCfg)
			}
			jumpInc, err := os.ReadFile(incPath)
			if err != nil {
				t.Fatal(err)
			}
			if bytes.HasPrefix(jumpInc, []byte{0xEF, 0xBB, 0xBF}) {
				t.Fatalf("ProxyJump ~/.ssh/config.d/tunn.conf has UTF-8 BOM")
			}
			if !strings.Contains(string(jumpInc), "ProxyJump 127.0.0.1") || strings.Contains(string(jumpInc), "ProxyCommand") {
				t.Fatalf("ProxyJump ~/.ssh/config.d/tunn.conf unexpected:\n%s", jumpInc)
			}
			if strings.Count(string(jumpInc), sshconfig.BlockStart) != 1 {
				t.Fatalf("expected exactly 1 managed block:\n%s", jumpInc)
			}
		})
	}
}

// TestWindowsPS1ConnectScriptsParse verifies that every generated PowerShell
// script emitted by `ssh tunn.sh connect --ps1` (bootstrapper for SSH and
// HTTPS downloads, plus error scripts) parses with zero syntax errors under
// Windows PowerShell 5.1 and PowerShell 7+.
func TestWindowsPS1ConnectScriptsParse(t *testing.T) {
	t.Parallel()
	var shells []struct {
		name string
		exe  string
	}
	for _, cand := range []struct{ name, bin string }{
		{"powershell-5.1", "powershell.exe"},
		{"pwsh-7", "pwsh.exe"},
	} {
		if p, err := exec.LookPath(cand.bin); err == nil {
			shells = append(shells, struct{ name, exe string }{cand.name, p})
		}
	}
	if len(shells) == 0 {
		t.Fatal("neither powershell.exe nor pwsh.exe found on PATH")
	}

	clientsDir := t.TempDir()
	for _, name := range []string{"tunn-windows-amd64.exe", "tunn-windows-arm64.exe"} {
		if err := os.WriteFile(filepath.Join(clientsDir, name), []byte("stub-"+name), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cs, err := loadClientSet(clientsDir, "")
	if err != nil {
		t.Fatalf("loadClientSet: %v", err)
	}
	pub := Public{Host: "tunn.sh", Port: "22"}
	scripts := map[string]string{
		"bootstrap-ssh":          bootstrapScriptPS1(pub, cs, "", connectOpts{ps1: true, system: true, shell: "pwsh -NoLogo"}),
		"bootstrap-https-fg":     bootstrapScriptPS1(pub, cs, "https://releases.example.com/v1", connectOpts{ps1: true, foreground: true, session: true}),
		"install-ssh":            installSnippetPS1(pub, cs, ""),
		"install-https":          installSnippetPS1(pub, cs, "https://releases.example.com/v1"),
		"install-http":           installSnippetHTTPPS1(pub, cs, "", "https://tunn.sh"),
		"no-client":              noClientScriptPS1,
		"denied":                 deniedScriptPS1(pub, "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAItest"),
		"invite-error":           inviteErrorScriptPS1(pub, "this invite code is invalid, expired or already used"),
		"already-node":           alreadyNodeScriptPS1(pub, "room-123", "win-box"),
		"parse-error-line":       connectErrorLine("tunn.sh: --system and --session cannot be used together", true, 2),
		"keyless-connect":        keylessBootstrapScriptPS1(pub, buildConnectRemoteCmd(connectOpts{ps1: true, system: true, code: "K7QW2-9XM4T", name: "winbox", shell: "pwsh -NoLogo"})),
		"keyless-connect-port":   keylessBootstrapScriptPS1(Public{Host: "example.com", Port: "2222"}, buildConnectRemoteCmd(connectOpts{ps1: true, foreground: true, shell: "echo {"})),
		"keyless-install":        keylessBootstrapScriptPS1(pub, buildInstallRemoteCmd(true, true)),
		"keyless-install-nodial": keylessBootstrapScriptPS1(pub, buildInstallRemoteCmd(false, true)),
	}

	for _, sh := range shells {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			for name, body := range scripts {
				scriptPath := filepath.Join(t.TempDir(), name+".ps1")
				if err := os.WriteFile(scriptPath, []byte(body), 0o644); err != nil {
					t.Fatal(err)
				}
				check := fmt.Sprintf(
					`$tokens = $null; $errs = $null; `+
						`[void][System.Management.Automation.Language.Parser]::ParseFile(%s, [ref]$tokens, [ref]$errs); `+
						`if ($errs -and $errs.Count -gt 0) { $errs | ForEach-Object { [Console]::Error.WriteLine($_.Message) }; exit 1 }`,
					psq(scriptPath),
				)
				runPS(t, sh.exe, os.Environ(), check)
			}
		})
	}
}

// TestWindowsPS1KeylessLive exercises the real keyless PowerShell bootstrapper
// (`install --dial=false --ps1 | Out-String | iex`) against a live in-process
// tunn.sh SSH server using real Win32-OpenSSH (`ssh.exe` and `ssh-keygen.exe`),
// Windows PowerShell 5.1 (`powershell.exe`), and PowerShell 7 (`pwsh.exe`).
func TestWindowsPS1KeylessLive(t *testing.T) {
	t.Parallel()
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh not on PATH: %v", err)
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skipf("ssh-keygen not on PATH: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	publicAddr := "127.0.0.1:" + port

	srvDir := t.TempDir()
	srv, err := New(Config{
		Addr:        ln.Addr().String(),
		Public:      publicAddr,
		HostKeyPath: filepath.Join(srvDir, "host_ed25519"),
		RoomsDir:    filepath.Join(srvDir, "rooms"),
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	go func() { _ = srv.SSH.Serve(ln) }()

	var shells []struct {
		name string
		exe  string
	}
	for _, cand := range []struct{ name, bin string }{
		{"powershell-5.1", "powershell.exe"},
		{"pwsh-7", "pwsh.exe"},
	} {
		if p, err := exec.LookPath(cand.bin); err == nil {
			shells = append(shells, struct{ name, exe string }{cand.name, p})
		}
	}
	if len(shells) == 0 {
		t.Fatal("neither powershell.exe nor pwsh.exe found on PATH")
	}

	keylessSSH := fmt.Sprintf("ssh -F NUL -o PubkeyAuthentication=no -o StrictHostKeyChecking=no -o UserKnownHostsFile=NUL -p %s 127.0.0.1", port)
	reexecSSH := "ssh -F NUL -o StrictHostKeyChecking=no -o UserKnownHostsFile=NUL -o BatchMode=yes"

	for _, sh := range shells {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			// 1. Fresh USERPROFILE (with a space) -> generates id_ed25519 via
			//    ssh-keygen ProcessStartInfo (-N ""), re-execs with BatchMode=yes
			//    (proving publickey auth), installs ProxyJump config, and keeps
			//    env/scope isolated.
			t.Run("fresh_home_install_no_dial", func(t *testing.T) {
				home := filepath.Join(t.TempDir(), "dev user")
				if err := os.MkdirAll(home, 0o755); err != nil {
					t.Fatal(err)
				}
				env := replaceEnv(os.Environ(), map[string]string{
					"USERPROFILE":       home,
					"HOME":              home,
					"TUNN_SSH":          reexecSSH,
					"TUNN_KEYGEN_RETRY": "",
				})
				cmd := fmt.Sprintf(
					`$ErrorActionPreference = 'Continue'; `+
						`%s install --dial=false --ps1 | Out-String | iex; `+
						`Write-Output ("EAP=" + $ErrorActionPreference); `+
						`Write-Output ("RETRY=" + $env:TUNN_KEYGEN_RETRY); `+
						`Write-Output ("SSH=" + $env:TUNN_SSH); `+
						`Write-Output ("LEAK_KEY=" + (Test-Path variable:key))`,
					keylessSSH,
				)
				out := runPS(t, sh.exe, env, cmd)
				for _, want := range []string{
					"EAP=Continue",
					"SSH=" + reexecSSH,
					"LEAK_KEY=False",
				} {
					if !strings.Contains(out, want) {
						t.Fatalf("output missing %q:\n%s", want, out)
					}
				}
				if strings.Contains(out, "RETRY=1") {
					t.Fatalf("TUNN_KEYGEN_RETRY leaked into caller env:\n%s", out)
				}

				pubBytes, err := os.ReadFile(filepath.Join(home, ".ssh", "id_ed25519.pub"))
				if err != nil {
					t.Fatalf("expected id_ed25519.pub created: %v", err)
				}
				if _, _, _, _, err := gossh.ParseAuthorizedKey(pubBytes); err != nil {
					t.Fatalf("parse generated id_ed25519.pub: %v", err)
				}
				incPath := sshconfig.IncludePath(filepath.Join(home, ".ssh", "config"))
				incBytes, err := os.ReadFile(incPath)
				if err != nil {
					t.Fatalf("expected tunn.conf written: %v", err)
				}
				if !strings.Contains(string(incBytes), "ProxyJump 127.0.0.1") {
					t.Fatalf("tunn.conf missing ProxyJump 127.0.0.1:\n%s", incBytes)
				}
			})

			// 2. Pre-existing id_ed25519 must not be overwritten; generates
			//    tunn_ed25519, completes publickey re-exec, and restores TUNN_SSH.
			t.Run("existing_key_uses_tunn_ed25519", func(t *testing.T) {
				home := t.TempDir()
				sshDir := filepath.Join(home, ".ssh")
				if err := os.MkdirAll(sshDir, 0o700); err != nil {
					t.Fatal(err)
				}
				existingKey := filepath.Join(sshDir, "id_ed25519")
				const sentinel = "PRE-EXISTING-WIN-KEY\n"
				if err := os.WriteFile(existingKey, []byte(sentinel), 0o600); err != nil {
					t.Fatal(err)
				}
				env := replaceEnv(os.Environ(), map[string]string{
					"USERPROFILE":       home,
					"HOME":              home,
					"TUNN_SSH":          reexecSSH,
					"TUNN_KEYGEN_RETRY": "",
				})
				cmd := fmt.Sprintf(
					`$ErrorActionPreference = 'Continue'; `+
						`%s install --dial=false --ps1 | Out-String | iex; `+
						`Write-Output ("RETRY=" + $env:TUNN_KEYGEN_RETRY); `+
						`Write-Output ("SSH=" + $env:TUNN_SSH)`,
					keylessSSH,
				)
				out := runPS(t, sh.exe, env, cmd)
				if !strings.Contains(out, "SSH="+reexecSSH) || strings.Contains(out, "RETRY=1") {
					t.Fatalf("env restoration failed:\n%s", out)
				}
				gotExisting, err := os.ReadFile(existingKey)
				if err != nil || string(gotExisting) != sentinel {
					t.Fatalf("existing id_ed25519 overwritten: err=%v got=%q", err, string(gotExisting))
				}
				pubBytes, err := os.ReadFile(filepath.Join(sshDir, "tunn_ed25519.pub"))
				if err != nil {
					t.Fatalf("expected tunn_ed25519.pub created: %v", err)
				}
				if _, _, _, _, err := gossh.ParseAuthorizedKey(pubBytes); err != nil {
					t.Fatalf("parse generated tunn_ed25519.pub: %v", err)
				}
				incBytes, err := os.ReadFile(sshconfig.IncludePath(filepath.Join(sshDir, "config")))
				if err != nil || !strings.Contains(string(incBytes), "ProxyJump 127.0.0.1") {
					t.Fatalf("tunn.conf check failed: err=%v body=%q", err, string(incBytes))
				}
			})

			// 3. TUNN_KEYGEN_RETRY=1 aborts immediately without creating .ssh.
			t.Run("infinite_loop_guard", func(t *testing.T) {
				home := t.TempDir()
				env := replaceEnv(os.Environ(), map[string]string{
					"USERPROFILE":       home,
					"HOME":              home,
					"TUNN_KEYGEN_RETRY": "1",
				})
				cmd := fmt.Sprintf(
					`$ErrorActionPreference = 'Continue'; %s install --dial=false --ps1 | Out-String | iex`,
					keylessSSH,
				)
				out, err := runPSAllowError(sh.exe, env, cmd)
				if err == nil {
					t.Fatalf("expected non-zero exit with TUNN_KEYGEN_RETRY=1:\n%s", out)
				}
				if !strings.Contains(out, "still did not offer a public key") {
					t.Fatalf("unexpected output:\n%s", out)
				}
				if _, statErr := os.Stat(filepath.Join(home, ".ssh")); !os.IsNotExist(statErr) {
					t.Fatalf("expected no .ssh created when TUNN_KEYGEN_RETRY=1 (err=%v)", statErr)
				}
			})
		})
	}
}

// TestWindowsPS1UpgradeLive exercises upgrading an existing stale tunn.exe via
// `install --ps1` and `connect --ps1` under real Windows PowerShell 5.1 and
// PowerShell 7+, including locked leftover `tunn.exe.old` and locked `tunn.exe`
// failure handling. Kept serial because it writes the User PATH registry.
func TestWindowsPS1UpgradeLive(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skipf("ssh not on PATH: %v", err)
	}

	// Build a real tunn-windows-<arch>.exe binary for the server to hand out.
	clientsDir := t.TempDir()
	clientName := fmt.Sprintf("tunn-windows-%s.exe", runtime.GOARCH)
	builtClient := filepath.Join(clientsDir, clientName)
	buildCmd := exec.Command("go", "build", "-o", builtClient, "../../cmd/tunn")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("build tunn.exe: %v\n%s", err, out)
	}
	wantSHA, err := selfupdate.FileSHA256(builtClient)
	if err != nil {
		t.Fatal(err)
	}

	// Build a tiny helper exe once to stand in as a stale existing tunn.exe.
	// If executed, it writes a marker file named by TUNN_STALE_MARKER.
	helperDir := t.TempDir()
	helperSrc := filepath.Join(helperDir, "main.go")
	helperCode := `package main

import "os"

func main() {
	if os.Getenv("TUNN_STALE_HOLD") == "1" {
		_, _ = os.Stdout.Write([]byte("ok"))
		buf := make([]byte, 1)
		_, _ = os.Stdin.Read(buf)
		return
	}
	if p := os.Getenv("TUNN_STALE_MARKER"); p != "" {
		_ = os.WriteFile(p, []byte("ran"), 0o644)
	}
}
`
	if err := os.WriteFile(helperSrc, []byte(helperCode), 0o644); err != nil {
		t.Fatal(err)
	}
	staleHelper := filepath.Join(helperDir, "stale-helper.exe")
	helperBuild := exec.Command("go", "build", "-o", staleHelper, helperSrc)
	helperBuild.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := helperBuild.CombinedOutput(); err != nil {
		t.Fatalf("build stale helper: %v\n%s", err, out)
	}
	staleHelperBytes, err := os.ReadFile(staleHelper)
	if err != nil {
		t.Fatal(err)
	}

	// Bind an ephemeral loopback port and start a real tunn.sh SSH server.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	publicAddr := "127.0.0.1:" + port

	srvDir := t.TempDir()
	srv, err := New(Config{
		Addr:        ln.Addr().String(),
		Public:      publicAddr,
		HostKeyPath: filepath.Join(srvDir, "host_ed25519"),
		RoomsDir:    filepath.Join(srvDir, "rooms"),
		ClientsDir:  clientsDir,
	})
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })
	go func() { _ = srv.SSH.Serve(ln) }()

	// Generate a throwaway room-owner SSH key so `install`, `download`, and
	// `connect --ps1` all succeed against the in-process server.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.Mesh.Store.CreateRoom(store.KeyString(sshPub)); err != nil {
		t.Fatalf("CreateRoom: %v", err)
	}

	keyDir := t.TempDir()
	keyPath := filepath.Join(keyDir, "caller_ed25519")
	pemBlock, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	restrictWindowsKeyACL(t, keyPath)

	// Save and restore User PATH registry value so the test leaves the runner clean.
	origUserPath := getWindowsUserPath(t)
	t.Cleanup(func() { setWindowsUserPath(t, origUserPath) })

	// Discover available PowerShell binaries: Windows PowerShell 5.1 and PS 7+.
	var shells []struct {
		name string
		exe  string
	}
	for _, cand := range []struct{ name, bin string }{
		{"powershell-5.1", "powershell.exe"},
		{"pwsh-7", "pwsh.exe"},
	} {
		if p, err := exec.LookPath(cand.bin); err == nil {
			shells = append(shells, struct{ name, exe string }{cand.name, p})
		}
	}
	if len(shells) == 0 {
		t.Fatal("neither powershell.exe nor pwsh.exe found on PATH")
	}

	sshBase := fmt.Sprintf("ssh -i %s -o StrictHostKeyChecking=no -o UserKnownHostsFile=NUL -o BatchMode=yes", keyPath)

	listOldEntries := func(t *testing.T, cacheDir string) []string {
		t.Helper()
		entries, err := os.ReadDir(cacheDir)
		if err != nil {
			t.Fatalf("ReadDir(%s): %v", cacheDir, err)
		}
		var found []string
		for _, e := range entries {
			if strings.HasPrefix(strings.ToLower(e.Name()), "tunn.exe.old") {
				found = append(found, e.Name())
			}
		}
		return found
	}

	for _, sh := range shells {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			newCaseEnv := func(t *testing.T, extra map[string]string) (string, string, []string) {
				t.Helper()
				home := filepath.Join(t.TempDir(), "dev user")
				cacheDir := filepath.Join(home, ".cache", "tunn.sh")
				if err := os.MkdirAll(cacheDir, 0o755); err != nil {
					t.Fatal(err)
				}
				installedBin := filepath.Join(cacheDir, "tunn.exe")
				t.Cleanup(func() {
					stopExeProcesses(installedBin)
				})
				overrides := map[string]string{
					"USERPROFILE":  home,
					"HOME":         home,
					"TUNN_SSH":     sshBase,
					"TUNN_CACHE":   "",
					"TUNN_RUNTIME": t.TempDir(),
				}
				for k, v := range extra {
					overrides[k] = v
				}
				return cacheDir, installedBin, replaceEnv(os.Environ(), overrides)
			}

			// (a) Unlocked stale tunn.exe upgrades cleanly with no .old* leftovers.
			t.Run("upgrade_unlocked", func(t *testing.T) {
				cacheDir, installedBin, env := newCaseEnv(t, nil)
				if err := os.WriteFile(installedBin, staleHelperBytes, 0o755); err != nil {
					t.Fatal(err)
				}

				cmd := fmt.Sprintf(`%s -p %s 127.0.0.1 install --ps1 | Out-String | iex`, sshBase, port)
				out := runPS(t, sh.exe, env, cmd)
				if strings.Contains(out, "could not replace") {
					t.Fatalf("unexpected replace error in output:\n%s", out)
				}
				gotSHA, err := selfupdate.FileSHA256(installedBin)
				if err != nil {
					t.Fatalf("upgraded tunn.exe missing: %v", err)
				}
				if gotSHA != wantSHA {
					t.Fatalf("upgraded tunn.exe SHA256 = %s, want %s", gotSHA, wantSHA)
				}
				if old := listOldEntries(t, cacheDir); len(old) != 0 {
					t.Fatalf("unexpected .old* leftovers in %s: %v", cacheDir, old)
				}
			})

			// (b) Running stale tunn.exe (locked against overwrite, renameable
			// aside) + locked leftover tunn.exe.old still upgrades cleanly and
			// leaves the locked tunn.exe.old untouched.
			t.Run("upgrade_with_locked_stale_old", func(t *testing.T) {
				cacheDir, installedBin, env := newCaseEnv(t, nil)
				if err := os.WriteFile(installedBin, staleHelperBytes, 0o755); err != nil {
					t.Fatal(err)
				}
				// Hold an image lock on tunn.exe by running the stale helper
				// (waiting on stdin), like a running old device-only tunn.exe.
				// Windows refuses to overwrite a running image but allows
				// renaming it aside, which forces the .old swap fallback.
				holdCmd := exec.Command(installedBin)
				holdCmd.Env = replaceEnv(env, map[string]string{"TUNN_STALE_HOLD": "1"})
				holdStdin, err := holdCmd.StdinPipe()
				if err != nil {
					t.Fatal(err)
				}
				holdStdout, err := holdCmd.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				if err := holdCmd.Start(); err != nil {
					t.Fatalf("start running stale tunn.exe: %v", err)
				}
				t.Cleanup(func() {
					_ = holdStdin.Close()
					_ = holdCmd.Wait()
				})
				ready := make([]byte, 2)
				if _, err := holdStdout.Read(ready); err != nil {
					t.Fatalf("running stale tunn.exe did not signal ready: %v", err)
				}

				oldPath := filepath.Join(cacheDir, "tunn.exe.old")
				lockedOldBytes := []byte("locked-stale-old-binary")
				if err := os.WriteFile(oldPath, lockedOldBytes, 0o644); err != nil {
					t.Fatal(err)
				}

				cmd := fmt.Sprintf(
					`$lock = [System.IO.File]::Open(%s, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::Read); `+
						`try { %s -p %s 127.0.0.1 install --ps1 | Out-String | iex } finally { $lock.Dispose() }`,
					psq(oldPath), sshBase, port,
				)
				out := runPS(t, sh.exe, env, cmd)
				if strings.Contains(out, "could not replace") {
					t.Fatalf("unexpected replace error in output:\n%s", out)
				}
				gotSHA, err := selfupdate.FileSHA256(installedBin)
				if err != nil {
					t.Fatalf("upgraded tunn.exe missing: %v", err)
				}
				if gotSHA != wantSHA {
					t.Fatalf("upgraded tunn.exe SHA256 = %s, want %s", gotSHA, wantSHA)
				}
				gotOld, err := os.ReadFile(oldPath)
				if err != nil {
					t.Fatalf("locked tunn.exe.old missing: %v", err)
				}
				if !bytes.Equal(gotOld, lockedOldBytes) {
					t.Fatalf("locked tunn.exe.old modified: got %q, want %q", gotOld, lockedOldBytes)
				}
				for _, name := range listOldEntries(t, cacheDir) {
					// The still-running old binary's per-PID backup may remain
					// until the process exits; everything else must be gone.
					if strings.EqualFold(name, "tunn.exe.old") {
						continue
					}
					if !strings.HasPrefix(strings.ToLower(name), "tunn.exe.old.") {
						t.Fatalf("unexpected .old* entry in %s: %v", cacheDir, name)
					}
				}
			})

			// (c) Locked stale tunn.exe fails connect --ps1 loudly with a replace error
			// (not a fetch error) and never executes the stale binary.
			t.Run("connect_locked_stale_bin_aborts", func(t *testing.T) {
				markerPath := filepath.Join(t.TempDir(), "stale.ran")
				_, installedBin, env := newCaseEnv(t, map[string]string{
					"TUNN_STALE_MARKER": markerPath,
				})
				if err := os.WriteFile(installedBin, staleHelperBytes, 0o755); err != nil {
					t.Fatal(err)
				}

				cmd := fmt.Sprintf(
					`$lock = [System.IO.File]::Open(%s, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::Read); `+
						`try { %s -p %s 127.0.0.1 connect --ps1 | Out-String | iex } finally { $lock.Dispose() }`,
					psq(installedBin), sshBase, port,
				)
				out, err := runPSAllowError(sh.exe, env, cmd)
				if err == nil {
					t.Fatalf("connect --ps1 unexpectedly succeeded with locked stale tunn.exe:\n%s", out)
				}
				if !strings.Contains(out, "could not replace") {
					t.Fatalf("expected 'could not replace' in output:\n%s", out)
				}
				if strings.Contains(out, "could not fetch") {
					t.Fatalf("output must not misreport replace failure as 'could not fetch':\n%s", out)
				}
				if _, statErr := os.Stat(markerPath); !os.IsNotExist(statErr) {
					t.Fatalf("stale helper binary was executed (marker %s exists, err=%v):\n%s", markerPath, statErr, out)
				}
			})
		})
	}
}

func runPSAllowError(psExe string, env []string, script string) (string, error) {
	cmd := exec.Command(psExe, "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func runPS(t *testing.T, psExe string, env []string, script string) string {
	t.Helper()
	out, err := runPSAllowError(psExe, env, script)
	if err != nil {
		t.Fatalf("%s failed: %v\noutput:\n%s", psExe, err, out)
	}
	return out
}

func restrictWindowsKeyACL(t *testing.T, keyPath string) {
	t.Helper()
	user := os.Getenv("USERNAME")
	if user == "" {
		return
	}
	cmd := exec.Command("icacls", keyPath, "/inheritance:r", "/grant:r", user+":R")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("icacls %s: %v\n%s", keyPath, err, out)
	}
}

type windowsUserPathSnapshot struct {
	exists bool
	kind   string
	value  string
}

func getWindowsUserPath(t *testing.T) windowsUserPathSnapshot {
	t.Helper()
	script := `$k = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $false)
if ($null -eq $k) { Write-Output 'ABSENT'; exit 0 }
try {
  $names = $k.GetValueNames()
  if ($names -notcontains 'Path') { Write-Output 'ABSENT'; exit 0 }
  $kind = $k.GetValueKind('Path').ToString()
  $val = [string]$k.GetValue('Path', '', [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
  Write-Output ("PRESENT|" + $kind + "|" + $val)
} finally {
  $k.Dispose()
}`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("read User PATH: %v", err)
	}
	raw := strings.TrimRight(string(out), "\r\n")
	if raw == "ABSENT" || !strings.HasPrefix(raw, "PRESENT|") {
		return windowsUserPathSnapshot{}
	}
	rest := strings.TrimPrefix(raw, "PRESENT|")
	kind, val, ok := strings.Cut(rest, "|")
	if !ok {
		t.Fatalf("unexpected User PATH snapshot format: %q", raw)
	}
	return windowsUserPathSnapshot{exists: true, kind: kind, value: val}
}

func setWindowsUserPath(t *testing.T, snap windowsUserPathSnapshot) {
	t.Helper()
	script := `$k = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey('Environment', $true)
if ($null -eq $k) {
  if ($env:TUNN_RESTORE_EXISTS -ne '1') { exit 0 }
  $k = [Microsoft.Win32.Registry]::CurrentUser.CreateSubKey('Environment')
}
try {
  if ($env:TUNN_RESTORE_EXISTS -ne '1') {
    try { $k.DeleteValue('Path', $false) } catch {}
    exit 0
  }
  $kind = [Microsoft.Win32.RegistryValueKind]::ExpandString
  if ($env:TUNN_RESTORE_KIND) {
    try { $kind = [Enum]::Parse([Microsoft.Win32.RegistryValueKind], $env:TUNN_RESTORE_KIND, $true) } catch {}
  }
  $k.SetValue('Path', $env:TUNN_RESTORE_PATH, $kind)
} finally {
  $k.Dispose()
}`
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command", script)
	existsStr := "0"
	if snap.exists {
		existsStr = "1"
	}
	cmd.Env = append(os.Environ(),
		"TUNN_RESTORE_EXISTS="+existsStr,
		"TUNN_RESTORE_KIND="+snap.kind,
		"TUNN_RESTORE_PATH="+snap.value,
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("restore User PATH: %v\n%s", err, out)
	}
}

func stopExeProcesses(exePath string) {
	// Match both the raw path (which may retain 8.3 short names like RUNNER~1
	// when CreateProcessW was invoked via %TEMP%) and the resolved long path
	// (e.g. runneradmin), since Get-Process.Path reports whichever form started
	// the image. Wait for exit so Windows releases the binary lock before
	// t.TempDir() cleanup runs RemoveAll.
	rawPath := filepath.Clean(exePath)
	resolvedPath := rawPath
	if resolved, err := filepath.EvalSymlinks(rawPath); err == nil {
		resolvedPath = resolved
	}
	cmd := exec.Command("pwsh.exe", "-NoProfile", "-NonInteractive", "-Command",
		`Get-Process -Name tunn -ErrorAction SilentlyContinue | Where-Object {
			$p = $_.Path
			if (-not $p) { return $false }
			if ($p -ieq $env:TUNN_KILL_EXE_RAW -or $p -ieq $env:TUNN_KILL_EXE_RESOLVED) { return $true }
			try {
				$rp = (Get-Item -LiteralPath $p -ErrorAction Stop).FullName
				return ($rp -ieq $env:TUNN_KILL_EXE_RAW -or $rp -ieq $env:TUNN_KILL_EXE_RESOLVED)
			} catch { return $false }
		} | ForEach-Object {
			Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue
			try { $_.WaitForExit(5000) | Out-Null } catch {}
		}`)
	cmd.Env = append(os.Environ(),
		"TUNN_KILL_EXE_RAW="+rawPath,
		"TUNN_KILL_EXE_RESOLVED="+resolvedPath,
	)
	_ = cmd.Run()
}

func replaceEnv(base []string, overrides map[string]string) []string {
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		skip := false
		for okKey := range overrides {
			if strings.EqualFold(k, okKey) {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	for k, v := range overrides {
		if v != "" {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// TestWindowsPS1BlockInstallerBOMAndReadOnlyCRLF exercises sshconfig.SnippetPS1
// (BlockInstallerPS1) directly under real Windows PowerShell 5.1 and PowerShell 7+
// against UTF-8 BOM, UTF-16LE BOM, UTF-16BE BOM, read-only CRLF, non-ASCII
// USERPROFILE, and embedded-comment marker configs.
func TestWindowsPS1BlockInstallerBOMAndReadOnlyCRLF(t *testing.T) {
	t.Parallel()
	var shells []struct {
		name string
		exe  string
	}
	for _, cand := range []struct{ name, bin string }{
		{"powershell-5.1", "powershell.exe"},
		{"pwsh-7", "pwsh.exe"},
	} {
		if p, err := exec.LookPath(cand.bin); err == nil {
			shells = append(shells, struct{ name, exe string }{cand.name, p})
		}
	}
	if len(shells) == 0 {
		t.Fatal("neither powershell.exe nor pwsh.exe found on PATH")
	}

	encodeUTF16 := func(s string, le bool) []byte {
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

	script := sshconfig.SnippetPS1("tunn.sh", "22", "")
	runSnippet := func(t *testing.T, psExe, home string) {
		t.Helper()
		scriptPath := filepath.Join(t.TempDir(), "install.ps1")
		if err := os.WriteFile(scriptPath, []byte(script), 0o644); err != nil {
			t.Fatal(err)
		}
		env := replaceEnv(os.Environ(), map[string]string{
			"USERPROFILE": home,
			"HOME":        home,
		})
		runPS(t, psExe, env, "& "+psq(scriptPath))
	}

	for _, sh := range shells {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			// 1. UTF-8 BOM, UTF-16LE BOM, UTF-16BE BOM configs are rewritten to BOM-less UTF-8.
			for _, tc := range []struct {
				name string
				raw  []byte
			}{
				{
					name: "utf8_bom_with_include",
					raw:  append([]byte{0xEF, 0xBB, 0xBF}, []byte(sshconfig.IncludeLine+"\r\n\r\nHost mybox\r\n  HostName 10.0.0.1\r\n")...),
				},
				{
					name: "utf16le_bom",
					raw:  encodeUTF16("Host mybox\r\n  HostName 10.0.0.1\r\n", true),
				},
				{
					name: "utf16be_bom_with_include",
					raw:  encodeUTF16(sshconfig.IncludeLine+"\r\n\r\nHost mybox\r\n  HostName 10.0.0.1\r\n", false),
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					home := t.TempDir()
					cfgPath := filepath.Join(home, ".ssh", "config")
					if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(cfgPath, tc.raw, 0o600); err != nil {
						t.Fatal(err)
					}
					runSnippet(t, sh.exe, home)
					got, err := os.ReadFile(cfgPath)
					if err != nil {
						t.Fatal(err)
					}
					if bytes.HasPrefix(got, []byte{0xEF, 0xBB, 0xBF}) ||
						bytes.HasPrefix(got, []byte{0xFF, 0xFE}) ||
						bytes.HasPrefix(got, []byte{0xFE, 0xFF}) {
						t.Fatalf("%s: BOM still present in %q", tc.name, got)
					}
					if !strings.Contains(string(got), sshconfig.IncludeLine) || !strings.Contains(string(got), "Host mybox") {
						t.Fatalf("%s: unexpected config:\n%s", tc.name, got)
					}
				})
			}

			// 2. Untouched read-only CRLF config is preserved with zero errors.
			t.Run("readonly_crlf_preserved", func(t *testing.T) {
				home := t.TempDir()
				cfgPath := filepath.Join(home, ".ssh", "config")
				if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
					t.Fatal(err)
				}
				orig := sshconfig.IncludeLine + "\r\n\r\nHost mybox\r\n  HostName 10.0.0.1\r\n"
				if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(cfgPath, 0o444); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(cfgPath, 0o600) })

				runSnippet(t, sh.exe, home)
				got, err := os.ReadFile(cfgPath)
				if err != nil {
					t.Fatal(err)
				}
				if string(got) != orig {
					t.Fatalf("read-only CRLF config modified:\ngot:  %q\nwant: %q", string(got), orig)
				}
			})

			// 3. Non-ASCII USERPROFILE emits quoted absolute Include and parses in Win32-OpenSSH.
			t.Run("non_ascii_userprofile", func(t *testing.T) {
				home := filepath.Join(t.TempDir(), "用户张三")
				if err := os.MkdirAll(home, 0o755); err != nil {
					t.Fatal(err)
				}
				runSnippet(t, sh.exe, home)
				cfgPath := filepath.Join(home, ".ssh", "config")
				got, err := os.ReadFile(cfgPath)
				if err != nil {
					t.Fatal(err)
				}
				wantInc := `Include "` + strings.ReplaceAll(sshconfig.IncludePath(cfgPath), `\`, "/") + `"`
				if !strings.Contains(string(got), wantInc) {
					t.Fatalf("non-ASCII config missing %q:\n%s", wantInc, got)
				}
				if sshExe, err := exec.LookPath("ssh"); err == nil {
					sshG := exec.Command(sshExe, "-F", cfgPath, "-G", "demo.tunn")
					sshG.Env = replaceEnv(os.Environ(), map[string]string{
						"USERPROFILE": home,
						"HOME":        home,
					})
					out, err := sshG.CombinedOutput()
					if err != nil {
						t.Fatalf("ssh -F non-ASCII config -G demo.tunn failed: %v\n%s", err, out)
					}
					if !strings.Contains(strings.ToLower(string(out)), "proxyjump tunn.sh") {
						t.Fatalf("ssh -G output missing proxyjump tunn.sh:\n%s", out)
					}
				}
			})

			// 4. Non-anchored marker text inside comment does not delete user Host block.
			t.Run("embedded_marker_preserves_user_host", func(t *testing.T) {
				home := t.TempDir()
				cfgPath := filepath.Join(home, ".ssh", "config")
				if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
					t.Fatal(err)
				}
				orig := "# note: " + sshconfig.BlockStart + "\r\nHost keep\r\n  HostName 10.0.0.5\r\n# end: " + sshconfig.BlockEnd + "\r\n"
				if err := os.WriteFile(cfgPath, []byte(orig), 0o600); err != nil {
					t.Fatal(err)
				}
				runSnippet(t, sh.exe, home)
				got, err := os.ReadFile(cfgPath)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(got), "Host keep") || !strings.Contains(string(got), "HostName 10.0.0.5") {
					t.Fatalf("embedded comment marker ate user Host stanza:\n%s", got)
				}
			})
		})
	}
}

// TestWindowsPS1UserPathExpandSZ verifies on live Windows PowerShell 5.1 and
// PowerShell 7 that ps1PathSetup:
//  1. Preserves REG_EXPAND_SZ (ExpandString) and unexpanded %USERPROFILE%
//     entries in HKCU\Environment\Path.
//  2. Defaults to REG_EXPAND_SZ when HKCU\Environment\Path is absent.
//  3. Skips Add-Type / SendMessageTimeoutW broadcast on idempotent re-runs.
func TestWindowsPS1UserPathExpandSZ(t *testing.T) {
	origUserPath := getWindowsUserPath(t)
	t.Cleanup(func() { setWindowsUserPath(t, origUserPath) })

	var shells []struct {
		name string
		exe  string
	}
	for _, cand := range []struct{ name, bin string }{
		{"powershell-5.1", "powershell.exe"},
		{"pwsh-7", "pwsh.exe"},
	} {
		if p, err := exec.LookPath(cand.bin); err == nil {
			shells = append(shells, struct{ name, exe string }{cand.name, p})
		}
	}
	if len(shells) == 0 {
		t.Fatal("neither powershell.exe nor pwsh.exe found on PATH")
	}

	for _, sh := range shells {
		sh := sh
		t.Run(sh.name, func(t *testing.T) {
			cacheDir := filepath.Join(t.TempDir(), ".cache", "tunn.sh")
			if err := os.MkdirAll(cacheDir, 0o755); err != nil {
				t.Fatal(err)
			}
			binPath := filepath.Join(cacheDir, "tunn.exe")
			if err := os.WriteFile(binPath, []byte("fake"), 0o755); err != nil {
				t.Fatal(err)
			}

			// 1. Pre-seed HKCU\Environment\Path as REG_EXPAND_SZ with %USERPROFILE%\mytools.
			setWindowsUserPath(t, windowsUserPathSnapshot{
				exists: true,
				kind:   "ExpandString",
				value:  `%USERPROFILE%\mytools`,
			})

			runSetup := `$ErrorActionPreference = 'Stop'
$cache = ` + psq(cacheDir) + `
$bin = ` + psq(binPath) + `
` + ps1PathSetup + `
Write-Output ("USER32_LOADED=" + ($null -ne ('TunnNative.User32' -as [type])))
Write-Output ("SESS_HAS_CACHE=" + ($env:Path -like ('*' + $cache + '*')))
`
			out1 := runPS(t, sh.exe, os.Environ(), runSetup)
			if !strings.Contains(out1, "USER32_LOADED=True") {
				t.Fatalf("first run should broadcast via TunnNative.User32:\n%s", out1)
			}
			if !strings.Contains(out1, "SESS_HAS_CACHE=True") {
				t.Fatalf("first run should add cache to session PATH:\n%s", out1)
			}

			after1 := getWindowsUserPath(t)
			if !after1.exists || after1.kind != "ExpandString" {
				t.Fatalf("after first run: exists=%v kind=%q, want ExpandString", after1.exists, after1.kind)
			}
			wantVal := `%USERPROFILE%\mytools;` + cacheDir
			if after1.value != wantVal {
				t.Fatalf("after first run: raw Path = %q, want %q (must keep %%USERPROFILE%% unexpanded)", after1.value, wantVal)
			}

			// 2. Idempotent re-run in a fresh shell must skip Add-Type / SendMessageTimeoutW.
			out2 := runPS(t, sh.exe, os.Environ(), runSetup)
			if !strings.Contains(out2, "USER32_LOADED=False") {
				t.Fatalf("idempotent re-run must skip Add-Type/SendMessageTimeoutW:\n%s", out2)
			}
			after2 := getWindowsUserPath(t)
			if !after2.exists || after2.kind != "ExpandString" || after2.value != wantVal {
				t.Fatalf("after idempotent re-run: %+v, want ExpandString %q", after2, wantVal)
			}

			// 3. When HKCU\Environment\Path is absent, ps1PathSetup defaults to ExpandString.
			setWindowsUserPath(t, windowsUserPathSnapshot{exists: false})
			_ = runPS(t, sh.exe, os.Environ(), runSetup)
			afterAbsent := getWindowsUserPath(t)
			if !afterAbsent.exists || afterAbsent.kind != "ExpandString" || afterAbsent.value != cacheDir {
				t.Fatalf("after absent Path: %+v, want ExpandString %q", afterAbsent, cacheDir)
			}
		})
	}
}
