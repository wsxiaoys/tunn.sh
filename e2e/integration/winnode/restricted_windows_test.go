//go:build windows

package winnode

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/usersvc"
)

const (
	envEnable        = "TUNN_WIN_E2E"
	envLowPrivUser   = "TUNN_WIN_LOWPRIV_USER"
	envLowPrivPass   = "TUNN_WIN_LOWPRIV_PASS"
	envLowPrivProf   = "TUNN_WIN_LOWPRIV_PROFILE"
	envTunnBin       = "TUNN_WIN_TUNN_BIN"
	envServerBin     = "TUNN_WIN_SERVER_BIN"
	envReplaceHelper = "TUNN_WIN_E2E_REPLACE_HELPER"
	envHoldExe       = "TUNN_WIN_E2E_HOLD_EXE"
	envSwapDir       = "TUNN_WIN_SWAP_DIR"
)

var (
	builtServerBin string
	builtClientBin string
)

func TestMain(m *testing.M) {
	if os.Getenv(envHoldExe) == "1" {
		_, _ = os.Stdout.Write([]byte("ok"))
		buf := make([]byte, 1)
		_, _ = os.Stdin.Read(buf)
		os.Exit(0)
	}
	if os.Getenv(envReplaceHelper) == "1" {
		if err := runReplaceHelper(); err != nil {
			fmt.Fprintln(os.Stderr, "replace helper failed:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	if os.Getenv(envEnable) != "1" {
		os.Exit(m.Run())
	}

	root, _ := filepath.Abs("../../..")
	binDir, err := os.MkdirTemp("", "tunn-winnode-e2e-bin")
	if err != nil {
		fmt.Fprintln(os.Stderr, "mkdirtemp:", err)
		os.Exit(1)
	}

	builtServerBin = os.Getenv(envServerBin)
	if builtServerBin == "" {
		builtServerBin = filepath.Join(binDir, "tunn.sh.exe")
		cmd := exec.Command("go", "build", "-o", builtServerBin, "./cmd/tunn.sh")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "build tunn.sh.exe:", err)
			_ = os.RemoveAll(binDir)
			os.Exit(1)
		}
	}

	builtClientBin = os.Getenv(envTunnBin)
	if builtClientBin == "" {
		builtClientBin = filepath.Join(binDir, "tunn.exe")
		cmd := exec.Command("go", "build", "-o", builtClientBin, "./cmd/tunn")
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "build tunn.exe:", err)
			_ = os.RemoveAll(binDir)
			os.Exit(1)
		}
	}

	code := m.Run()
	_ = os.RemoveAll(binDir)
	os.Exit(code)
}

func runReplaceHelper() error {
	swapDir := os.Getenv(envSwapDir)
	if swapDir == "" {
		return errors.New("TUNN_WIN_SWAP_DIR not set")
	}
	if err := os.MkdirAll(swapDir, 0o755); err != nil {
		return err
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(exe)
	if err != nil {
		return err
	}
	dst := filepath.Join(swapDir, "tunn.exe")
	if err := os.WriteFile(dst, raw, 0o755); err != nil {
		return err
	}

	cmd := exec.Command(dst)
	cmd.Env = append(os.Environ(), envHoldExe+"=1", envReplaceHelper+"=")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start locked exe: %w", err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Wait()
	}()

	ready := make([]byte, 2)
	if _, err := io.ReadFull(stdout, ready); err != nil {
		return fmt.Errorf("locked exe did not become ready: %w", err)
	}

	src := filepath.Join(swapDir, "tunn.dl.new.exe")
	want := []byte("replacement-binary-lowpriv-v2")
	if err := os.WriteFile(src, want, 0o755); err != nil {
		return err
	}
	if err := selfupdate.ReplaceFile(src, dst); err != nil {
		return fmt.Errorf("ReplaceFile: %w", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		return fmt.Errorf("read replaced dst: %w", err)
	}
	if !bytes.Equal(got, want) {
		return fmt.Errorf("dst mismatch: got %q, want %q", got, want)
	}
	pidPrefix := dst + ".old." + strconv.Itoa(os.Getpid()) + "."
	baks, err := filepath.Glob(pidPrefix + "*")
	if err != nil {
		return fmt.Errorf("glob backups %s*: %w", pidPrefix, err)
	}
	if len(baks) != 1 {
		return fmt.Errorf("expected 1 unique %s<hex> backup while locked, got %v", pidPrefix, baks)
	}
	if _, err := os.Stat(dst + ".old"); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unexpected fixed .old backup after replace: %v", err)
	}
	if _, err := os.Stat(dst + ".old." + strconv.Itoa(os.Getpid())); !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("unexpected bare .old.<pid> backup after replace: %v", err)
	}
	return nil
}

// TestRestrictedWindowsNodeE2E exercises the full Windows target-node lifecycle
// running strictly as a non-admin local user (tunn_lowpriv) behind a firewall
// profile that blocks inbound connections, outbound UDP, and outbound SSH,
// leaving only the relay's :443 WebSocket endpoint reachable.
func TestRestrictedWindowsNodeE2E(t *testing.T) {
	if os.Getenv(envEnable) != "1" {
		t.Skipf("set %s=1 to run restricted Windows node E2E tests", envEnable)
	}

	user := os.Getenv(envLowPrivUser)
	if user == "" {
		user = "tunn_lowpriv"
	}
	pass := os.Getenv(envLowPrivPass)
	if pass == "" {
		t.Fatalf("%s must be set when %s=1", envLowPrivPass, envEnable)
	}
	cred := userCred{User: user, Domain: ".", Pass: pass}

	profile := os.Getenv(envLowPrivProf)
	if profile == "" {
		// Trigger initial LOGON_WITH_PROFILE so Windows creates the user's real
		// profile directory before we create any subdirectories inside it.
		initLogDir := filepath.Join(t.TempDir(), "init-logs")
		if err := os.MkdirAll(initLogDir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", initLogDir, err)
		}
		grantDirToUser(t, initLogDir, user)
		pctx, pcancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer pcancel()
		cmdExe, err := exec.LookPath("cmd.exe")
		if err != nil {
			t.Fatalf("LookPath cmd.exe: %v", err)
		}
		out, serr, code, err := runAsUser(pctx, cred, cmdExe, []string{"/c", "echo %USERPROFILE%"}, `C:\`, nil, initLogDir, "init-profile")
		if err != nil || code != 0 {
			t.Fatalf("resolve %s USERPROFILE (code=%d err=%v): stdout=%q stderr=%q", user, code, err, out, serr)
		}
		profile = strings.TrimSpace(out)
		if profile == "" || strings.Contains(profile, "%USERPROFILE%") {
			profile = filepath.Join(`C:\Users`, user)
		}
	}

	// Keep all files/dirs that tunn_lowpriv reads or writes (including stdout/
	// stderr capture logs) inside tunn_lowpriv's own profile rather than
	// t.TempDir() (which lives under the admin runner's profile).
	lowPrivRunDir := filepath.Join(profile, fmt.Sprintf(".tunn-e2e-%d", time.Now().UnixNano()))
	logDir := filepath.Join(lowPrivRunDir, "logs")
	t.Cleanup(func() { _ = os.RemoveAll(lowPrivRunDir) })

	cacheDir := filepath.Join(profile, ".cache", "tunn.sh")
	stateDir := filepath.Join(profile, ".local", "state", "tunn.sh")
	dataDir := filepath.Join(profile, ".local", "share", "tunn.sh")
	sshDir := filepath.Join(profile, ".ssh")
	tempDir := filepath.Join(profile, "AppData", "Local", "Temp")
	for _, d := range []string{lowPrivRunDir, logDir, cacheDir, stateDir, dataDir, sshDir, tempDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
		grantDirToUser(t, d, user)
	}

	// Ensure tunn.exe lives inside tunn_lowpriv's cache dir (or use the
	// CI-provided path already scoped by Windows Firewall rules).
	nodeBin := filepath.Join(cacheDir, "tunn.exe")
	if !samePath(builtClientBin, nodeBin) {
		copyFile(t, builtClientBin, nodeBin)
	}
	grantFileToUser(t, nodeBin, user)

	lowPrivEnv := buildLowPrivEnv(user, profile, cacheDir, stateDir, dataDir)

	// 1. Verify tunn_lowpriv is genuinely non-admin and cannot write to
	//    Program Files or HKLM.
	t.Run("LowPrivTokenAndIsolation", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		whoamiExe, err := exec.LookPath("whoami.exe")
		if err != nil {
			t.Fatalf("LookPath whoami.exe: %v", err)
		}
		stdout, stderr, code, err := runAsUser(ctx, cred, whoamiExe, []string{"/groups"}, profile, lowPrivEnv, logDir, "whoami")
		if err != nil || code != 0 {
			t.Fatalf("whoami /groups failed (code=%d err=%v): stdout=%s stderr=%s", code, err, stdout, stderr)
		}
		if strings.Contains(stdout, "S-1-5-32-544") {
			t.Fatalf("tunn_lowpriv is unexpectedly in BUILTIN\\Administrators (S-1-5-32-544):\n%s", stdout)
		}
		if strings.Contains(stdout, "S-1-16-12288") {
			t.Fatalf("tunn_lowpriv unexpectedly has High Mandatory Level (S-1-16-12288):\n%s", stdout)
		}

		psExe := findPowerShell(t)
		probeScript := strings.Join([]string{
			"$pfBlocked = $false; try { [IO.File]::WriteAllText('C:\\Program Files\\tunn-e2e-probe.txt','x') } catch { $pfBlocked = $true }",
			"$regBlocked = $false; try { New-Item -Path 'HKLM:\\SOFTWARE\\tunn-e2e-probe' -Force -ErrorAction Stop | Out-Null; Remove-Item -Path 'HKLM:\\SOFTWARE\\tunn-e2e-probe' -Force } catch { $regBlocked = $true }",
			"Write-Output \"PF_BLOCKED=$pfBlocked REG_BLOCKED=$regBlocked\"",
		}, "; ")
		// Always pass -InputFormat None so Windows PowerShell 5.1 does not hang
		// when stdin is redirected to NUL under CreateProcessWithLogonW.
		probeCtx, probeCancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer probeCancel()
		stdout, stderr, code, err = runAsUser(probeCtx, cred, psExe, []string{"-NoProfile", "-NonInteractive", "-InputFormat", "None", "-Command", probeScript}, profile, lowPrivEnv, logDir, "priv-probe")
		if err != nil || code != 0 {
			t.Fatalf("priv probe failed (code=%d err=%v): stdout=%s stderr=%s", code, err, stdout, stderr)
		}
		if !strings.Contains(stdout, "PF_BLOCKED=True") || !strings.Contains(stdout, "REG_BLOCKED=True") {
			t.Fatalf("expected Program Files and HKLM writes to be denied for %s, got:\n%s", user, stdout)
		}
	})

	// 2. Start a self-contained local relay on loopback (SSH + WebSocket).
	workDir := t.TempDir()
	sshPort := freeLoopbackPort(t)
	wsPort := freeLoopbackPort(t)
	deadPort := freeLoopbackPort(t)

	adminKeyPath := filepath.Join(workDir, "admin_ed25519")
	adminPub := generateEd25519Key(t, adminKeyPath)
	adminSigner := loadSigner(t, adminKeyPath)

	nodeKeyPath := filepath.Join(sshDir, "id_ed25519_winnode")
	_ = os.Remove(nodeKeyPath)
	_ = os.Remove(nodeKeyPath + ".pub")
	nodePub := generateEd25519Key(t, nodeKeyPath)
	lockDownKeyForUser(t, nodeKeyPath, user)

	nodeSSHConfig := filepath.Join(sshDir, "e2e_ssh_config")
	cfgText := fmt.Sprintf("Host *\n  IdentityFile %s\n  IdentitiesOnly yes\n  StrictHostKeyChecking no\n  UserKnownHostsFile NUL\n  BatchMode yes\n  ConnectTimeout 5\n", nodeKeyPath)
	if err := os.WriteFile(nodeSSHConfig, []byte(cfgText), 0o600); err != nil {
		t.Fatalf("write ssh config: %v", err)
	}
	grantFileToUser(t, nodeSSHConfig, user)

	roomsDir := filepath.Join(workDir, "rooms")
	if err := os.MkdirAll(roomsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	roomObj := map[string]any{
		"id": "win-e2e-room",
		"devices": []map[string]any{
			{"name": "admin", "key": stripKeyComment(adminPub), "kind": "ssh"},
		},
		"nodes": []map[string]any{
			{"name": "winnode", "key": stripKeyComment(nodePub)},
		},
	}
	roomBytes, err := json.Marshal(roomObj)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roomsDir, "room-win-e2e-room.json"), roomBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	const maxRelayBindAttempts = 5
	var srvCmd *exec.Cmd
	var srvLog syncBuf
	relayStarted := false
	for attempt := range maxRelayBindAttempts {
		if attempt > 0 {
			sshPort = freeLoopbackPort(t)
			wsPort = freeLoopbackPort(t)
		}
		var attemptLog syncBuf
		cmd := exec.Command(builtServerBin,
			"--addr", fmt.Sprintf("127.0.0.1:%d", sshPort),
			"--web-addr", fmt.Sprintf("127.0.0.1:%d", wsPort),
			"--rooms", roomsDir,
			"--key", filepath.Join(workDir, "relay_host_ed25519"),
			"--public", "tunn.sh",
		)
		cmd.Stdout = &attemptLog
		cmd.Stderr = &attemptLog
		if err := cmd.Start(); err != nil {
			t.Fatalf("start local relay: %v", err)
		}
		exitCh := make(chan error, 1)
		go func() { exitCh <- cmd.Wait() }()

		sshAddr := fmt.Sprintf("127.0.0.1:%d", sshPort)
		wsAddr := fmt.Sprintf("127.0.0.1:%d", wsPort)
		ready, exitedEarly := waitTCPPairOrExit(sshAddr, wsAddr, 15*time.Second, exitCh)
		if ready {
			srvCmd = cmd
			_, _ = srvLog.Write([]byte(attemptLog.String()))
			relayStarted = true
			t.Cleanup(func() {
				_ = cmd.Process.Kill()
				<-exitCh
				if t.Failed() {
					t.Logf("relay server log:\n%s", attemptLog.String())
				}
			})
			break
		}
		if !exitedEarly {
			_ = cmd.Process.Kill()
			<-exitCh
			t.Fatalf("relay server did not open %s and %s within 15s:\n%s", sshAddr, wsAddr, attemptLog.String())
		}
		if !testport.IsAddrInUseString(attemptLog.String()) {
			t.Fatalf("relay server exited before ready on %s / %s:\n%s", sshAddr, wsAddr, attemptLog.String())
		}
	}
	if !relayStarted || srvCmd == nil {
		t.Fatalf("relay server failed with bind collision after %d attempts", maxRelayBindAttempts)
	}

	// 3. Start tunn.exe _daemon strictly under tunn_lowpriv pointed at deadPort
	//    with TUNN_SSH_443=auto and TUNN_SSH_443_URL=ws://127.0.0.1:<wsPort>.
	//    Combined with the CI Windows Firewall rules (blocking inbound, outbound
	//    UDP, and outbound SSH), this proves the node reaches the relay over
	//    WebSocket (:443 fallback) as a restricted non-admin user.
	wsURL := fmt.Sprintf("ws://127.0.0.1:%d", wsPort)
	sshExe := `C:\Windows\System32\OpenSSH\ssh.exe`
	if _, err := os.Stat(sshExe); err != nil {
		if p, lerr := exec.LookPath("ssh"); lerr == nil {
			sshExe = p
		}
	}
	t.Logf("using ssh binary: %s", sshExe)
	nodeDaemonEnv := append(append([]string(nil), lowPrivEnv...),
		fmt.Sprintf("TUNN_SSH=%s -F %s -i %s", sshExe, nodeSSHConfig, nodeKeyPath),
		"TUNN_SSH_443=auto",
		"TUNN_SSH_443_URL="+wsURL,
	)

	nodePrefs := prefs.Default()
	nodePrefs.Relay = fmt.Sprintf("127.0.0.1:%d", deadPort)
	nodePrefs.Node.Enabled = true
	if err := prefs.Save(dataDir, nodePrefs); err != nil {
		t.Fatalf("save node prefs.json: %v", err)
	}
	grantFileToUser(t, prefs.Path(dataDir), user)

	daemonProc, err := startAsUser(
		cred,
		nodeBin,
		[]string{"_daemon", "--no-panel"},
		profile,
		nodeDaemonEnv,
		logDir,
		"node-daemon",
	)
	if err != nil {
		t.Fatalf("start tunn.exe _daemon as %s: %v", user, err)
	}
	daemonStopped := false
	stopDaemon := func() {
		if daemonStopped {
			return
		}
		daemonStopped = true
		_ = daemonProc.Kill()
		waitCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = daemonProc.Wait(waitCtx)
	}
	daemonLogPath := filepath.Join(stateDir, "daemon.log")
	t.Cleanup(func() {
		stopDaemon()
		if t.Failed() {
			t.Logf("tunn_lowpriv daemon log:\n%s", daemonProc.Output())
			if b, rerr := os.ReadFile(daemonLogPath); rerr == nil {
				t.Logf("tunn_lowpriv daemon.log:\n%s", string(b))
			}
			dCtx, dCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer dCancel()
			pOut, pErr, pCode, pRunErr := runAsUser(dCtx, cred, nodeBin, []string{"_ssh443", "-i", nodeKeyPath, wsURL}, profile, lowPrivEnv, logDir, "diag-ssh443")
			t.Logf("diag _ssh443 (code=%d err=%v):\nstdout=%q\nstderr=%q", pCode, pRunErr, pOut, pErr)
			sCtx, sCancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer sCancel()
			pc := fmt.Sprintf(`"%s" _ssh443 -i %s %s`, strings.ReplaceAll(nodeBin, `\`, "/"), strings.ReplaceAll(nodeKeyPath, `\`, "/"), wsURL)
			sshDiagLog := filepath.Join(logDir, "diag-ssh-debug.log")
			sOut, sErr, sCode, sRunErr := runAsUser(sCtx, cred, sshExe, []string{"-vv", "-E", sshDiagLog, "-F", nodeSSHConfig, "-i", nodeKeyPath, "-T", "-s", "-o", "ProxyCommand=" + pc, "-p", strconv.Itoa(deadPort), "127.0.0.1", "tunn-node"}, profile, lowPrivEnv, logDir, "diag-ssh")
			sLogRaw, _ := os.ReadFile(sshDiagLog)
			t.Logf("diag ssh -vv (code=%d err=%v):\nstdout=%q\nstderr=%q\n-E log:\n%s", sCode, sRunErr, sOut, sErr, string(sLogRaw))
		}
	})

	eventually(t, 30*time.Second, "tunn_lowpriv daemon to fall back to :443 and connect", func() bool {
		b, err := os.ReadFile(daemonLogPath)
		if err != nil {
			return false
		}
		out := string(b)
		return strings.Contains(out, "over :443") && strings.Contains(out, "✔")
	})

	// Verify the node is visible as online in `info --json` and wrote its state
	// strictly inside tunn_lowpriv's profile.
	relayAddr := fmt.Sprintf("127.0.0.1:%d", sshPort)
	eventually(t, 15*time.Second, "winnode to appear online in info --json", func() bool {
		infoOut, err := relayExec(relayAddr, adminSigner, "info --json")
		if err != nil {
			return false
		}
		var info struct {
			Nodes []struct {
				Name     string `json:"name"`
				Status   string `json:"status"`
				Platform string `json:"platform"`
			} `json:"nodes"`
		}
		if err := json.Unmarshal([]byte(infoOut), &info); err != nil {
			return false
		}
		for _, n := range info.Nodes {
			if n.Name == "winnode" && n.Status == "online" && strings.HasPrefix(n.Platform, "windows/") {
				return true
			}
		}
		return false
	})

	for _, expectedPath := range []string{
		filepath.Join(dataDir, "host_ed25519"),
		filepath.Join(stateDir, "daemon.pid"),
		filepath.Join(stateDir, "daemon.json"),
	} {
		if _, err := os.Stat(expectedPath); err != nil {
			t.Fatalf("expected node file in %s profile missing (%s): %v", user, expectedPath, err)
		}
	}

	// 4. Functional E2E assertions: caller (admin) -> relay -> tunn_lowpriv node.
	t.Run("InteractiveConPTY", func(t *testing.T) {
		inner, cleanup := dialNodeViaRelay(t, relayAddr, adminSigner, "winnode")
		defer cleanup()

		sess, err := inner.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()

		if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}
		stdin, err := sess.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		var out syncBuf
		sess.Stdout = &out
		sess.Stderr = &out
		if err := sess.Shell(); err != nil {
			t.Fatalf("Shell: %v", err)
		}

		if _, err := io.WriteString(stdin, "Write-Output ('CONPTY_' + (21 * 2))\r"); err != nil {
			t.Fatal(err)
		}
		waitCleanOutput(t, &out, "CONPTY_42", 25*time.Second)

		if err := sess.WindowChange(40, 120); err != nil {
			t.Fatalf("WindowChange: %v", err)
		}
		if _, err := io.WriteString(stdin, "Write-Output ('WINSIZE_' + [Console]::WindowWidth + 'x' + [Console]::WindowHeight)\r"); err != nil {
			t.Fatal(err)
		}
		waitCleanOutput(t, &out, "WINSIZE_120x40", 15*time.Second)

		if _, err := io.WriteString(stdin, "Write-Output ('SLEEP_' + 'READY'); Start-Sleep -Seconds 30; Write-Output ('NEVER_' + 'REACHED')\r\n"); err != nil {
			t.Fatal(err)
		}
		waitCleanOutput(t, &out, "SLEEP_READY", 15*time.Second)
		afterReady := out.Len()
		if _, err := stdin.Write([]byte{0x03}); err != nil {
			t.Fatal(err)
		}
		waitCleanOutputFrom(t, &out, afterReady, ">", 15*time.Second)
		if _, err := io.WriteString(stdin, "\r\nWrite-Output ('AFTER_INT_' + (40 + 2))\r\n"); err != nil {
			t.Fatal(err)
		}
		clean := waitCleanOutput(t, &out, "AFTER_INT_42", 15*time.Second)
		if strings.Contains(clean, "NEVER_REACHED") {
			t.Fatalf("Ctrl-C did not interrupt Start-Sleep:\n%s", clean)
		}

		if _, err := io.WriteString(stdin, "exit 0\r\n"); err != nil {
			t.Fatal(err)
		}
		waitDone := make(chan error, 1)
		go func() { waitDone <- sess.Wait() }()
		select {
		case err := <-waitDone:
			if err != nil {
				t.Fatalf("sess.Wait: %v", err)
			}
		case <-time.After(15 * time.Second):
			t.Fatalf("timed out waiting for shell exit:\n%s", stripANSI(out.String()))
		}
	})

	t.Run("JobObjectOrphanCleanup", func(t *testing.T) {
		inner, cleanup := dialNodeViaRelay(t, relayAddr, adminSigner, "winnode")
		defer cleanup()

		sess, err := inner.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
			t.Fatalf("RequestPty: %v", err)
		}
		stdin, err := sess.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		var out syncBuf
		sess.Stdout = &out
		sess.Stderr = &out
		if err := sess.Shell(); err != nil {
			t.Fatalf("Shell: %v", err)
		}

		psExe := findPowerShell(t)
		cmdLine := "$p = Start-Process -FilePath '" + psExe + "' -ArgumentList '-NoProfile','-NonInteractive','-Command','Start-Sleep -Seconds 120' -NoNewWindow -PassThru; Write-Output ('ORPHAN_PIDS:' + $PID + ':' + $p.Id)\r\n"
		if _, err := io.WriteString(stdin, cmdLine); err != nil {
			t.Fatal(err)
		}

		pidRe := regexp.MustCompile(`ORPHAN_PIDS:(\d+):(\d+)`)
		var childPID, grandchildPID int
		eventually(t, 25*time.Second, "child and grandchild PIDs", func() bool {
			m := pidRe.FindStringSubmatch(stripANSI(out.String()))
			if len(m) != 3 {
				return false
			}
			c, err1 := strconv.Atoi(m[1])
			g, err2 := strconv.Atoi(m[2])
			if err1 != nil || err2 != nil || c <= 0 || g <= 0 {
				return false
			}
			childPID, grandchildPID = c, g
			return true
		})

		if !pidAlive(childPID) || !pidAlive(grandchildPID) {
			t.Fatalf("expected both child (%d) and grandchild (%d) alive before drop", childPID, grandchildPID)
		}

		// Abruptly drop the SSH session and underlying connection.
		_ = sess.Close()
		cleanup()

		eventually(t, 10*time.Second, "child PID to terminate", func() bool {
			return !pidAlive(childPID)
		})
		eventually(t, 10*time.Second, "grandchild PID to terminate", func() bool {
			return !pidAlive(grandchildPID)
		})
	})

	t.Run("NonInteractiveExec", func(t *testing.T) {
		inner, cleanup := dialNodeViaRelay(t, relayAddr, adminSigner, "winnode")
		defer cleanup()

		sess, err := inner.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		var stdout, stderr bytes.Buffer
		sess.Stdout = &stdout
		sess.Stderr = &stderr
		err = sess.Run(`Write-Output "HELLO_EXEC"; exit 42`)
		var ee *ssh.ExitError
		if !errors.As(err, &ee) {
			t.Fatalf("Run err = %v (%T), want *ssh.ExitError (stdout=%q stderr=%q)", err, err, stdout.String(), stderr.String())
		}
		if ee.ExitStatus() != 42 {
			t.Fatalf("ExitStatus = %d, want 42", ee.ExitStatus())
		}
		if !strings.Contains(stdout.String(), "HELLO_EXEC") {
			t.Fatalf("stdout = %q, want HELLO_EXEC", stdout.String())
		}
	})

	t.Run("LoopbackPortForward", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen loopback: %v", err)
		}
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.WriteString(w, "TUNN_WIN_LOOPBACK_OK")
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		t.Cleanup(func() {
			_ = srv.Close()
			_ = ln.Close()
		})

		inner, cleanup := dialNodeViaRelay(t, relayAddr, adminSigner, "winnode")
		defer cleanup()

		conn, err := inner.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatalf("direct-tcpip dial %s: %v", ln.Addr(), err)
		}
		defer conn.Close()

		req, _ := http.NewRequest(http.MethodGet, "http://"+ln.Addr().String()+"/", nil)
		if err := req.Write(conn); err != nil {
			t.Fatalf("write HTTP request: %v", err)
		}
		resp, err := http.ReadResponse(bufio.NewReader(conn), req)
		if err != nil {
			t.Fatalf("read HTTP response: %v", err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || string(body) != "TUNN_WIN_LOOPBACK_OK" {
			t.Fatalf("loopback HTTP response = %d %q, want 200 TUNN_WIN_LOOPBACK_OK", resp.StatusCode, string(body))
		}
	})

	t.Run("SFTPFileTransfer", func(t *testing.T) {
		inner, cleanup := dialNodeViaRelay(t, relayAddr, adminSigner, "winnode")
		defer cleanup()

		sc, err := sftp.NewClient(inner)
		if err != nil {
			t.Fatalf("sftp.NewClient: %v", err)
		}
		defer sc.Close()

		payload := make([]byte, 128*1024)
		if _, err := rand.Read(payload); err != nil {
			t.Fatal(err)
		}
		wantSum := sha256.Sum256(payload)

		remotePath := fmt.Sprintf("tunn-e2e-sftp-%d.bin", time.Now().UnixNano())
		t.Cleanup(func() { _ = sc.Remove(remotePath) })

		f, err := sc.Create(remotePath)
		if err != nil {
			t.Fatalf("sftp Create %s: %v", remotePath, err)
		}
		if _, err := f.Write(payload); err != nil {
			_ = f.Close()
			t.Fatalf("sftp Write: %v", err)
		}
		if err := f.Close(); err != nil {
			t.Fatalf("sftp Close write: %v", err)
		}

		rf, err := sc.Open(remotePath)
		if err != nil {
			t.Fatalf("sftp Open %s: %v", remotePath, err)
		}
		got, err := io.ReadAll(rf)
		_ = rf.Close()
		if err != nil {
			t.Fatalf("sftp ReadAll: %v", err)
		}
		gotSum := sha256.Sum256(got)
		if gotSum != wantSum {
			t.Fatalf("SFTP SHA-256 mismatch: got %s, want %s", hex.EncodeToString(gotSum[:]), hex.EncodeToString(wantSum[:]))
		}
	})

	// Stop the foreground _daemon before testing persistence modes so the
	// daemon.pid lock is free for `tunn connect`.
	stopDaemon()

	// 5. Persistence modes & teardown (low-priv and elevated).
	t.Run("PersistenceModesAndTeardown", func(t *testing.T) {
		// Pre-write prefs.json so connect skips ssh_config/skill/auto_update
		// side effects outside the isolated dirs and isolates the panel port.
		noSideEffectsPrefs := []byte(fmt.Sprintf(`{"ssh_config":false,"skill":false,"auto_update":false,"panel_port":%d}`, freeLoopbackPort(t)))
		if err := os.WriteFile(filepath.Join(dataDir, "prefs.json"), noSideEffectsPrefs, 0o644); err != nil {
			t.Fatal(err)
		}
		grantFileToUser(t, filepath.Join(dataDir, "prefs.json"), user)

		t.Run("LowPrivSystemFlagRefused", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			stdout, stderr, code, err := runAsUser(
				ctx, cred, nodeBin,
				[]string{"connect", "--system", "--relay", fmt.Sprintf("127.0.0.1:%d", deadPort)},
				profile, nodeDaemonEnv, logDir, "lowpriv-system",
			)
			if err != nil {
				t.Fatalf("runAsUser: %v", err)
			}
			combined := stdout + "\n" + stderr
			if code == 0 {
				t.Fatalf("expected non-zero exit for `tunn connect --system` as %s; output:\n%s", user, combined)
			}
			low := strings.ToLower(combined)
			if !strings.Contains(low, "administrator") && !strings.Contains(low, "elevated") {
				t.Fatalf("expected clear elevation error, got:\n%s", combined)
			}
		})

		t.Run("LowPrivDefaultPersistStatusLogsDisconnect", func(t *testing.T) {
			t.Cleanup(func() {
				ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
				defer cancel()
				_, _, _, _ = runAsUser(ctx, cred, nodeBin, []string{"disconnect"}, profile, nodeDaemonEnv, logDir, "lowpriv-cleanup")
			})

			ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
			defer cancel()
			stdout, stderr, code, err := runAsUser(
				ctx, cred, nodeBin,
				[]string{"connect", "--relay", fmt.Sprintf("127.0.0.1:%d", deadPort)},
				profile, nodeDaemonEnv, logDir, "lowpriv-connect",
			)
			if err != nil || code != 0 {
				t.Fatalf("low-priv connect failed (code=%d err=%v): stdout=%s stderr=%s", code, err, stdout, stderr)
			}
			t.Logf("low-priv connect output:\n%s%s", stdout, stderr)

			// Check whether low-priv connect installed a least-privilege Task
			// Scheduler unit or fell back to detached background mode.
			taskXML := filepath.Join(stateDir, "tunn-node.task.xml")
			if _, statErr := os.Stat(taskXML); statErr == nil {
				xmlText := readUTF16OrUTF8(t, taskXML)
				if !strings.Contains(xmlText, "<LogonType>InteractiveToken</LogonType>") ||
					!strings.Contains(xmlText, "<RunLevel>LeastPrivilege</RunLevel>") {
					t.Fatalf("low-priv task XML must be InteractiveToken + LeastPrivilege:\n%s", xmlText)
				}
				// Under CreateProcessWithLogonW (no interactive desktop logon
				// session for tunn_lowpriv), Task Scheduler registers the
				// InteractiveToken task but cannot start it until an
				// interactive logon occurs (`status --json` exits 1 when
				// running==false, so validate the JSON payload itself).
				sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer scancel()
				sout, serrStr, scode, serr := runAsUser(sctx, cred, nodeBin, []string{"status", "--json"}, profile, nodeDaemonEnv, logDir, "lowpriv-status")
				if serr != nil || (scode != 0 && scode != 1) {
					t.Fatalf("low-priv status --json failed (code=%d err=%v): stdout=%s stderr=%s", scode, serr, sout, serrStr)
				}
				var st struct {
					Mode     string `json:"mode"`
					UnitPath string `json:"unit_path"`
				}
				if err := json.Unmarshal([]byte(sout), &st); err != nil {
					t.Fatalf("parse low-priv status --json (%q): %v", sout, err)
				}
				if st.Mode != "schtasks" {
					t.Fatalf("low-priv status mode = %q, want schtasks", st.Mode)
				}
				if !samePath(st.UnitPath, taskXML) {
					t.Fatalf("low-priv status unit_path = %q, want %q", st.UnitPath, taskXML)
				}
			} else {
				var st struct {
					Running bool   `json:"running"`
					Mode    string `json:"mode"`
				}
				eventually(t, 20*time.Second, "low-priv detached tunn status --json to report running", func() bool {
					sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer scancel()
					out, _, scode, serr := runAsUser(sctx, cred, nodeBin, []string{"status", "--json"}, profile, nodeDaemonEnv, logDir, "lowpriv-status")
					if serr != nil || scode != 0 {
						return false
					}
					if err := json.Unmarshal([]byte(out), &st); err != nil {
						return false
					}
					return st.Running
				})
				if st.Mode != "detached" {
					t.Fatalf("low-priv status mode = %q, want detached", st.Mode)
				}
			}

			if _, logStatErr := os.Stat(filepath.Join(stateDir, "daemon.log")); logStatErr == nil {
				lctx, lcancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer lcancel()
				_, lerr, lcode, err := runAsUser(lctx, cred, nodeBin, []string{"logs", "-n", "50"}, profile, nodeDaemonEnv, logDir, "lowpriv-logs")
				if err != nil || lcode != 0 {
					t.Fatalf("low-priv logs failed (code=%d err=%v): stderr=%s", lcode, err, lerr)
				}
			}

			dctx, dcancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer dcancel()
			dout, derr, dcode, err := runAsUser(dctx, cred, nodeBin, []string{"disconnect"}, profile, nodeDaemonEnv, logDir, "lowpriv-disconnect")
			if err != nil || dcode != 0 {
				t.Fatalf("low-priv disconnect failed (code=%d err=%v): stdout=%s stderr=%s", dcode, err, dout, derr)
			}
			if _, statErr := os.Stat(taskXML); !os.IsNotExist(statErr) {
				t.Fatalf("expected %s to be removed by disconnect, stat err=%v", taskXML, statErr)
			}

			eventually(t, 10*time.Second, "low-priv daemon to stop after disconnect", func() bool {
				sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer scancel()
				out, _, scode, serr := runAsUser(sctx, cred, nodeBin, []string{"status", "--json"}, profile, nodeDaemonEnv, logDir, "lowpriv-status-after")
				if serr != nil || (scode != 0 && scode != 1) {
					return false
				}
				var after struct {
					Running bool `json:"running"`
				}
				if err := json.Unmarshal([]byte(out), &after); err != nil {
					return false
				}
				return !after.Running
			})
		})

		t.Run("ElevatedSystemAndSessionModes", func(t *testing.T) {
			if !isCurrentProcessElevated() {
				t.Skip("current test process is not elevated; skipping elevated --system/--session check")
			}

			// Keep the temp path short so <elevState>\daemon.sock fits within the 108-byte AF_UNIX limit.
			elevDir, err := os.MkdirTemp("", "tunn-elev-*")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.RemoveAll(elevDir) })
			elevState := filepath.Join(elevDir, "state")
			elevCache := filepath.Join(elevDir, "cache")
			elevData := filepath.Join(elevDir, "data")
			for _, d := range []string{elevState, elevCache, elevData} {
				if err := os.MkdirAll(d, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(elevData, "prefs.json"), noSideEffectsPrefs, 0o644); err != nil {
				t.Fatal(err)
			}

			elevBin := filepath.Join(elevCache, "tunn.exe")
			copyFile(t, builtClientBin, elevBin)

			// Exercise offline --system/--session Task Scheduler persistence
			// against deadPort; set a custom TUNN_SSH override (matching
			// nodeDaemonEnv) so bare `tunn connect` skips default-SSH
			// host-key self-enrollment (!node.UseHostKeyActive).
			var elevEnv []string
			for _, kv := range os.Environ() {
				if k, _, ok := strings.Cut(kv, "="); ok {
					switch strings.ToUpper(k) {
					case "TUNN_STATE", "TUNN_CACHE", "TUNN_DATA", "TUNN_SSH", "TUNN_SSH_443", "TUNN_SSH_443_URL":
						continue
					}
				}
				elevEnv = append(elevEnv, kv)
			}
			elevEnv = append(elevEnv,
				"TUNN_STATE="+elevState,
				"TUNN_CACHE="+elevCache,
				"TUNN_DATA="+elevData,
				fmt.Sprintf("TUNN_SSH=%s -F %s -i %s", sshExe, nodeSSHConfig, nodeKeyPath),
				"TUNN_SSH_443=off",
			)
			runElev := func(args ...string) (string, error) {
				cmd := exec.Command(elevBin, args...)
				cmd.Env = elevEnv
				out, err := cmd.CombinedOutput()
				return string(out), err
			}
			t.Cleanup(func() { _, _ = runElev("disconnect") })

			// --system must register <BootTrigger> + S4U.
			if out, err := runElev("connect", "--system", "--relay", fmt.Sprintf("127.0.0.1:%d", deadPort)); err != nil {
				t.Fatalf("elevated connect --system: %v\n%s", err, out)
			}
			xmlPath := usersvc.TaskXMLPath(elevState, "tunn-node")
			xmlText := readUTF16OrUTF8(t, xmlPath)
			if !strings.Contains(xmlText, "<BootTrigger>") || !strings.Contains(xmlText, "<LogonType>S4U</LogonType>") {
				t.Fatalf("--system task XML missing BootTrigger/S4U:\n%s", xmlText)
			}
			if out, err := runElev("disconnect"); err != nil {
				t.Fatalf("elevated disconnect (--system): %v\n%s", err, out)
			}
			if _, err := os.Stat(xmlPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s removed after disconnect, got err=%v", xmlPath, err)
			}

			// --session must force <LogonTrigger> + InteractiveToken even when elevated
			// (or cleanly remove the non-starting task and fall back to detached on headless Session-0).
			sessOut, err := runElev("connect", "--session", "--relay", fmt.Sprintf("127.0.0.1:%d", deadPort))
			if err != nil {
				t.Fatalf("elevated connect --session: %v\n%s", err, sessOut)
			}
			if _, statErr := os.Stat(xmlPath); statErr == nil {
				xmlText = readUTF16OrUTF8(t, xmlPath)
				if !strings.Contains(xmlText, "<LogonTrigger>") || !strings.Contains(xmlText, "<LogonType>InteractiveToken</LogonType>") {
					t.Fatalf("--session task XML missing LogonTrigger/InteractiveToken:\n%s", xmlText)
				}
			} else {
				if !strings.Contains(sessOut, "--system") {
					t.Fatalf("elevated Session-0 fallback missing --system hint:\n%s", sessOut)
				}
				stOut, stErr := runElev("status", "--json")
				if stErr != nil {
					t.Fatalf("elevated --session fallback status --json: %v\n%s", stErr, stOut)
				}
				var st struct {
					Running bool   `json:"running"`
					Mode    string `json:"mode"`
				}
				if err := json.Unmarshal([]byte(stOut), &st); err != nil {
					t.Fatalf("parse status --json (%q): %v", stOut, err)
				}
				if !st.Running || st.Mode != "detached" {
					t.Fatalf("elevated --session fallback status = %+v, want Running=true Mode=detached", st)
				}
			}
			if out, err := runElev("disconnect"); err != nil {
				t.Fatalf("elevated disconnect (--session): %v\n%s", err, out)
			}
			if _, err := os.Stat(xmlPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("expected %s removed after disconnect, got err=%v", xmlPath, err)
			}
		})
	})

	// 6. Self-upgrade binary swap (.old.<pid>.<hex> rename) strictly under tunn_lowpriv.
	t.Run("SelfUpgradeBinarySwapLowPriv", func(t *testing.T) {
		selfExe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		helperExe := filepath.Join(cacheDir, "tunn-swap-helper.exe")
		copyFile(t, selfExe, helperExe)
		grantFileToUser(t, helperExe, user)
		t.Cleanup(func() { _ = os.Remove(helperExe) })

		swapDir := filepath.Join(cacheDir, fmt.Sprintf("swap-test-%d", time.Now().UnixNano()))
		if err := os.MkdirAll(swapDir, 0o755); err != nil {
			t.Fatal(err)
		}
		grantDirToUser(t, swapDir, user)
		t.Cleanup(func() { _ = os.RemoveAll(swapDir) })

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		swapEnv := append(append([]string(nil), lowPrivEnv...),
			envReplaceHelper+"=1",
			envSwapDir+"="+swapDir,
		)
		stdout, stderr, code, err := runAsUser(ctx, cred, helperExe, nil, swapDir, swapEnv, logDir, "self-swap")
		if err != nil || code != 0 {
			t.Fatalf("low-priv binary swap failed (code=%d err=%v): stdout=%s stderr=%s", code, err, stdout, stderr)
		}
	})
}

// ── helpers ────────────────────────────────────────────────────────────────

var ansiSeqRe = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)

func stripANSI(s string) string { return ansiSeqRe.ReplaceAllString(s, "") }

type syncBuf struct {
	mu     sync.Mutex
	b      bytes.Buffer
	notify chan struct{}
}

func (s *syncBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	n, err := s.b.Write(p)
	ch := s.notify
	s.mu.Unlock()
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (s *syncBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *syncBuf) Len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Len()
}

func (s *syncBuf) StringFrom(offset int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw := s.b.Bytes()
	if offset >= len(raw) {
		return ""
	}
	return string(raw[offset:])
}

func (s *syncBuf) watch() <-chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.notify == nil {
		s.notify = make(chan struct{}, 1)
	}
	return s.notify
}

func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %v waiting for %s", timeout, desc)
		}
	}
}

func waitCleanOutput(t *testing.T, buf *syncBuf, substr string, timeout time.Duration) string {
	t.Helper()
	return waitCleanOutputFrom(t, buf, 0, substr, timeout)
}

func waitCleanOutputFrom(t *testing.T, buf *syncBuf, offset int, substr string, timeout time.Duration) string {
	t.Helper()
	ch := buf.watch()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		clean := stripANSI(buf.StringFrom(offset))
		if strings.Contains(clean, substr) {
			return clean
		}
		select {
		case <-ch:
		case <-timer.C:
			clean = stripANSI(buf.StringFrom(offset))
			if strings.Contains(clean, substr) {
				return clean
			}
			t.Fatalf("timed out after %v waiting for %q in output:\n%s", timeout, substr, clean)
			return ""
		}
	}
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	return testport.FreeTCPPortPair(t)
}

func waitTCPPairOrExit(addr1, addr2 string, timeout time.Duration, exitCh <-chan error) (ready, exitedEarly bool) {
	tryDial := func(addr string) bool {
		c, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return true
		}
		return false
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		if tryDial(addr1) && tryDial(addr2) {
			return true, false
		}
		select {
		case <-exitCh:
			return false, true
		case <-deadline.C:
			return false, false
		case <-ticker.C:
		}
	}
}

func waitTCP(t *testing.T, addr string, timeout time.Duration, log *syncBuf) {
	t.Helper()
	tryDial := func() bool {
		c, err := net.DialTimeout("tcp", addr, 250*time.Millisecond)
		if err == nil {
			_ = c.Close()
			return true
		}
		return false
	}
	if tryDial() {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if tryDial() {
				return
			}
		case <-timer.C:
			if tryDial() {
				return
			}
			t.Fatalf("timed out waiting for %s to listen; log:\n%s", addr, log.String())
		}
	}
}

func generateEd25519Key(t *testing.T, path string) string {
	t.Helper()
	cmd := exec.Command("ssh-keygen", "-t", "ed25519", "-N", "", "-q", "-C", "e2e@winnode", "-f", path)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ssh-keygen %s: %v\n%s", path, err, out)
	}
	b, err := os.ReadFile(path + ".pub")
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func loadSigner(t *testing.T, keyPath string) ssh.Signer {
	t.Helper()
	raw, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ssh.ParsePrivateKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func stripKeyComment(pub string) string {
	f := strings.Fields(pub)
	if len(f) >= 2 {
		return f[0] + " " + f[1]
	}
	return pub
}

func relayExec(relayAddr string, signer ssh.Signer, command string) (string, error) {
	cfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         10 * time.Second,
	}
	cl, err := ssh.Dial("tcp", relayAddr, cfg)
	if err != nil {
		return "", err
	}
	defer cl.Close()
	sess, err := cl.NewSession()
	if err != nil {
		return "", err
	}
	defer sess.Close()
	out, err := sess.CombinedOutput(command)
	return string(out), err
}

func dialNodeViaRelay(t *testing.T, relayAddr string, signer ssh.Signer, nodeName string) (*ssh.Client, func()) {
	t.Helper()
	outerCfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         15 * time.Second,
	}
	outer, err := ssh.Dial("tcp", relayAddr, outerCfg)
	if err != nil {
		t.Fatalf("dial relay %s: %v", relayAddr, err)
	}
	jumpConn, err := outer.Dial("tcp", nodeName+":22")
	if err != nil {
		_ = outer.Close()
		t.Fatalf("jump to %s via relay: %v", nodeName, err)
	}
	innerCfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
		HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		Timeout:         15 * time.Second,
	}
	cc, chans, reqs, err := ssh.NewClientConn(jumpConn, nodeName+":22", innerCfg)
	if err != nil {
		_ = jumpConn.Close()
		_ = outer.Close()
		t.Fatalf("inner SSH handshake to %s: %v", nodeName, err)
	}
	inner := ssh.NewClient(cc, chans, reqs)
	var once sync.Once
	cleanup := func() {
		once.Do(func() {
			_ = inner.Close()
			_ = outer.Close()
		})
	}
	return inner, cleanup
}

func buildLowPrivEnv(user, profile, cacheDir, stateDir, dataDir string) []string {
	vol := filepath.VolumeName(profile)
	homePath := strings.TrimPrefix(profile, vol)
	overrides := map[string]string{
		"USERNAME":     user,
		"HOMEDRIVE":    vol,
		"HOMEPATH":     homePath,
		"USERPROFILE":  profile,
		"HOME":         profile,
		"LOCALAPPDATA": filepath.Join(profile, "AppData", "Local"),
		"APPDATA":      filepath.Join(profile, "AppData", "Roaming"),
		"TEMP":         filepath.Join(profile, "AppData", "Local", "Temp"),
		"TMP":          filepath.Join(profile, "AppData", "Local", "Temp"),
		"TUNN_CACHE":   cacheDir,
		"TUNN_STATE":   stateDir,
		"TUNN_DATA":    dataDir,
	}
	drop := map[string]bool{
		"TUNN_SSH":              true,
		"TUNN_SSH_443":          true,
		"TUNN_SSH_443_URL":      true,
		"TUNN_SHELL":            true,
		"TUNN_DIRECT_PORT":      true,
		"TUNN_WIN_LOWPRIV_PASS": true,
		"SSH_AUTH_SOCK":         true,
	}
	seen := make(map[string]bool, len(overrides))
	var env []string
	for _, kv := range os.Environ() {
		k, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		uk := strings.ToUpper(k)
		if drop[uk] {
			continue
		}
		if v, rep := overrides[uk]; rep {
			env = append(env, k+"="+v)
			seen[uk] = true
			continue
		}
		env = append(env, kv)
	}
	for k, v := range overrides {
		if !seen[k] {
			env = append(env, k+"="+v)
		}
	}
	return env
}

func grantDirToUser(t *testing.T, dir, user string) {
	t.Helper()
	cmd := exec.Command("icacls", dir, "/grant", user+":(OI)(CI)F", "/T", "/Q")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("icacls dir %s: %v\n%s", dir, err, out)
	}
}

func grantFileToUser(t *testing.T, path, user string) {
	t.Helper()
	cmd := exec.Command("icacls", path, "/grant", user+":F", "/Q")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("icacls file %s: %v\n%s", path, err, out)
	}
}

func lockDownKeyForUser(t *testing.T, keyPath, user string) {
	t.Helper()
	cmd := exec.Command("icacls", keyPath, "/setowner", user, "/Q")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("icacls setowner %s: %v\n%s", keyPath, err, out)
	}
	args := []string{keyPath, "/inheritance:r", "/grant:r", user + ":F"}
	if cur := os.Getenv("USERNAME"); cur != "" && !strings.EqualFold(cur, user) {
		args = append(args, "/remove:g", cur)
	}
	args = append(args, "/Q")
	cmd = exec.Command("icacls", args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("icacls key %s: %v\n%s", keyPath, err, out)
	}
}

func copyFile(t *testing.T, src, dst string) {
	t.Helper()
	raw, err := os.ReadFile(src)
	if err != nil {
		t.Fatalf("read %s: %v", src, err)
	}
	if err := os.WriteFile(dst, raw, 0o755); err != nil {
		t.Fatalf("write %s: %v", dst, err)
	}
}

func samePath(a, b string) bool {
	ca, err1 := filepath.Abs(a)
	cb, err2 := filepath.Abs(b)
	if err1 != nil || err2 != nil {
		return strings.EqualFold(filepath.Clean(a), filepath.Clean(b))
	}
	return strings.EqualFold(ca, cb)
}

func findPowerShell(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"powershell.exe", "pwsh.exe"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	t.Fatal("neither powershell.exe nor pwsh.exe found on PATH")
	return ""
}

func readUTF16OrUTF8(t *testing.T, path string) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(raw) >= 2 && raw[0] == 0xFF && raw[1] == 0xFE {
		body := raw[2:]
		u := make([]uint16, len(body)/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(body[i*2:])
		}
		return string(utf16.Decode(u))
	}
	return string(raw)
}
