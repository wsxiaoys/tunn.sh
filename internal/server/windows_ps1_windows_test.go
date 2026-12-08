//go:build windows

package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/store"
)

// TestWindowsPS1InstallersLive exercises the real generated PowerShell
// installers (`ssh-config --ps1`, `ssh-config --dial=false --ps1`, and
// `skill --ps1`) against a live in-process tunn.sh SSH server using real
// Win32-OpenSSH (`ssh.exe`), Windows PowerShell 5.1 (`powershell.exe`), and
// PowerShell 7 (`pwsh.exe`) when present.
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

	// Generate a throwaway caller SSH key and register it in a room so `skill`
	// succeeds as well as `ssh-config` and `download`.
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := gossh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	room, err := srv.Mesh.Store.CreateRoom(store.KeyString(sshPub))
	if err != nil {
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
			// Pre-create .claude so `skill --ps1` exercises the Claude copy path.
			claudeRoot := filepath.Join(home, ".claude")
			if err := os.MkdirAll(claudeRoot, 0o755); err != nil {
				t.Fatal(err)
			}

			env := replaceEnv(os.Environ(), map[string]string{
				"USERPROFILE":  home,
				"HOME":         home,
				"TUNN_SSH":     sshBase,
				"TUNN_CACHE":   "",
				"TUNN_RUNTIME": runtimeDir,
			})

			// 1. Run `ssh-config --ps1 | Out-String | iex` and verify scope isolation,
			//    raw binary download integrity, PATH update, and UTF-8 no-BOM config.
			dialCmd := fmt.Sprintf(
				`$ErrorActionPreference = 'Continue'; `+
					`%s -p %s 127.0.0.1 ssh-config --ps1 | Out-String | iex; `+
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
			wantSlashBin := strings.ReplaceAll(installedBin, `\`, "/")
			wantPC := fmt.Sprintf(`ProxyCommand "%s" dial --relay 127.0.0.1 -- %%h %%p`, wantSlashBin)
			if !strings.Contains(string(cfgBytes), wantPC) {
				t.Fatalf("~/.ssh/config missing %q:\n%s", wantPC, cfgBytes)
			}

			// Verify real Win32-OpenSSH parses the generated config cleanly.
			sshG := exec.Command(sshExe, "-F", cfgPath, "-G", "demo.tunn")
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
			connCmd := exec.Command(installedBin, "connect")
			connOut, err := connCmd.CombinedOutput()
			if err == nil || !strings.Contains(string(connOut), "not yet supported on windows (caller-only build)") {
				t.Fatalf("tunn.exe connect: err=%v out=%q", err, connOut)
			}

			// Verify _refresh-ssh-config preserves the Windows ProxyCommand.
			refCmd := exec.Command(installedBin, "_refresh-ssh-config", "--relay", "127.0.0.1")
			refCmd.Env = env
			if refOut, err := refCmd.CombinedOutput(); err != nil {
				t.Fatalf("_refresh-ssh-config: %v\n%s", err, refOut)
			}
			refBytes, _ := os.ReadFile(cfgPath)
			if !strings.Contains(string(refBytes), wantPC) || strings.Contains(string(refBytes), "sh -c") {
				t.Fatalf("_refresh-ssh-config broke Windows config:\n%s", refBytes)
			}

			// 2. Run `ssh-config --dial=false --ps1 | Out-String | iex` and verify
			//    ProxyJump replacement, no BOM, and scope isolation.
			jumpCmd := fmt.Sprintf(
				`$ErrorActionPreference = 'Continue'; `+
					`%s -p %s 127.0.0.1 ssh-config --dial=false --ps1 | Out-String | iex; `+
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
			if !strings.Contains(string(jumpCfg), "ProxyJump 127.0.0.1") || strings.Contains(string(jumpCfg), "ProxyCommand") {
				t.Fatalf("ProxyJump ~/.ssh/config unexpected:\n%s", jumpCfg)
			}
			if strings.Count(string(jumpCfg), sshconfig.BlockStart) != 1 {
				t.Fatalf("expected exactly 1 managed block:\n%s", jumpCfg)
			}

			// 3. Run `skill --ps1 | Out-String | iex`, then replace .claude\skills\tunn
			//    with a directory junction to .agents\skills\tunn and re-run to prove
			//    symlink/junction safety.
			skillCmd := fmt.Sprintf(
				`$ErrorActionPreference = 'Continue'; `+
					`%s -p %s 127.0.0.1 skill --ps1 | Out-String | iex; `+
					`Write-Output ("EAP=" + $ErrorActionPreference); `+
					`Write-Output ("LEAK_BYTES=" + (Test-Path variable:bytes))`,
				sshBase, port,
			)
			skillOut := runPS(t, sh.exe, env, skillCmd)
			if !strings.Contains(skillOut, "EAP=Continue") || !strings.Contains(skillOut, "LEAK_BYTES=False") {
				t.Fatalf("skill installer scope check failed:\n%s", skillOut)
			}
			wantSkill := skill.Markdown(room.ID)
			agentsSkill := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")
			claudeSkill := filepath.Join(home, ".claude", "skills", "tunn", "SKILL.md")
			for _, p := range []string{agentsSkill, claudeSkill} {
				b, err := os.ReadFile(p)
				if err != nil {
					t.Fatalf("read %s: %v", p, err)
				}
				if bytes.HasPrefix(b, []byte{0xEF, 0xBB, 0xBF}) {
					t.Fatalf("%s has UTF-8 BOM", p)
				}
				if string(b) != wantSkill {
					t.Fatalf("%s content mismatch", p)
				}
			}

			// Turn .claude\skills\tunn into a directory junction to .agents\skills\tunn
			// and re-run skill --ps1 (exercises Finding 3 fix on real NTFS).
			claudeLink := filepath.Join(home, ".claude", "skills", "tunn")
			if err := os.RemoveAll(claudeLink); err != nil {
				t.Fatal(err)
			}
			mklink := exec.Command("cmd", "/c", "mklink", "/J", claudeLink, filepath.Dir(agentsSkill))
			if out, err := mklink.CombinedOutput(); err != nil {
				t.Fatalf("mklink /J: %v\n%s", err, out)
			}
			runPS(t, sh.exe, env, skillCmd)
			b, err := os.ReadFile(agentsSkill)
			if err != nil || string(b) != wantSkill {
				t.Fatalf("skill corrupted after junction re-run: err=%v", err)
			}
		})
	}
}

func runPS(t *testing.T, psExe string, env []string, script string) string {
	t.Helper()
	cmd := exec.Command(psExe, "-NoProfile", "-NonInteractive", "-Command", script)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s failed: %v\noutput:\n%s", psExe, err, out)
	}
	return string(out)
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

func getWindowsUserPath(t *testing.T) string {
	t.Helper()
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		`[Environment]::GetEnvironmentVariable('Path', 'User')`)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("read User PATH: %v", err)
	}
	return strings.TrimRight(string(out), "\r\n")
}

func setWindowsUserPath(t *testing.T, val string) {
	t.Helper()
	cmd := exec.Command("powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
		`[Environment]::SetEnvironmentVariable('Path', $env:TUNN_RESTORE_PATH, 'User')`)
	cmd.Env = append(os.Environ(), "TUNN_RESTORE_PATH="+val)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Errorf("restore User PATH: %v\n%s", err, out)
	}
}

func stopExeProcesses(exePath string) {
	// Resolve 8.3 short names (e.g. RUNNER~1 -> runneradmin) so the path
	// matches Get-Process.Path, then stop and wait so Windows releases the lock
	// before t.TempDir() cleanup runs RemoveAll.
	if resolved, err := filepath.EvalSymlinks(exePath); err == nil {
		exePath = resolved
	}
	cmd := exec.Command("pwsh.exe", "-NoProfile", "-NonInteractive", "-Command",
		`Get-Process -Name tunn -ErrorAction SilentlyContinue | Where-Object { $_.Path -ieq $env:TUNN_KILL_EXE } | ForEach-Object { Stop-Process -Id $_.Id -Force -ErrorAction SilentlyContinue; try { $_.WaitForExit(5000) | Out-Null } catch {} }`)
	cmd.Env = append(os.Environ(), "TUNN_KILL_EXE="+exePath)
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
