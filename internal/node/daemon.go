package node

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"tunn.sh/internal/flock"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/winconsole"
)

const (
	unitName        = "tunn"
	launchLabel     = "sh.tunn.client"
	windowsTaskName = "tunn-node"

	// restartDelaySeconds is how long the detached (re)start waits before it
	// stops the running node. `connect` runs inside a session that node serves,
	// so restarting it tears down the caller's own PTY; the delay lets `connect`
	// print its ✔ and exit before the node goes away.
	restartDelaySeconds = 2
)

// Test seams, overridden in daemon_test.go. Real installs use the defaults.
var (
	goos        = runtime.GOOS
	userHomeDir = os.UserHomeDir

	// runService runs a service-manager verb to completion and returns its
	// combined output.
	runService = func(name string, args ...string) ([]byte, error) {
		return serviceCmd(name, args...).CombinedOutput()
	}

	// startDetached runs a shell line detached from the current session and
	// returns without waiting for it. On Unix, Setsid keeps the child alive
	// when the node serving `connect` dies; on Windows, CREATE_NEW_PROCESS_GROUP
	// | CREATE_NO_WINDOW keeps helper shell commands headless.
	startDetached = defaultStartDetached

	// startDetachedDirect spawns the daemon binary directly on Windows without
	// a PowerShell or cmd.exe wrapper. Seamable for unit tests.
	startDetachedDirect = defaultStartDetachedDirect

	// isDaemonRunning reports whether a daemon currently holds the flock on
	// $state/daemon.pid. Seamable for tests.
	isDaemonRunning = daemonRunning

	// pidAlive reports whether pid names a live process. A seam so tests can
	// drive the pid-replacement path deterministically.
	pidAlive = defaultPIDAlive

	// lockDaemon's retry cadence: how long to wait between attempts at the
	// single-instance lock, and how many retries after the first try. A seam so
	// a test does not have to sit through the real 3s.
	daemonLockRetry = time.Second
	daemonLockTries = 3

	// killPID stops a daemon pid (Disconnect's detached path and Windows
	// detached replacement fallback). Nil in production, which delegates to
	// defaultKillDaemonPID (verifying Windows CreationTime, image path, and
	// daemon.pid flock liveness before TerminateProcess). Overridden in tests
	// so they never signal a real process.
	killPID func(pid int, expectedBin string) error

	// disconnectWait bounds how long Disconnect waits for a SIGTERM'd daemon to
	// exit, and disconnectPoll is the check interval. Seams so a test does not
	// have to sit through the real ~2s.
	disconnectWait = 2 * time.Second
	disconnectPoll = 50 * time.Millisecond

	// detachedStartupWait / detachedStartupPoll bound how long Windows
	// installDetached polls for daemon.pid lock acquisition after spawning
	// tunn.exe directly. Seams so tests stay fast.
	detachedStartupWait = 5 * time.Second
	detachedStartupPoll = 50 * time.Millisecond

	// schtasksStartupWait / schtasksStartupPoll bound how long Windows
	// Task Scheduler installs and self-upgrades poll for daemon.pid lock
	// acquisition after `schtasks /Run` returns 0 asynchronously. Seams so
	// tests stay fast.
	schtasksStartupWait = 4 * time.Second
	schtasksStartupPoll = 100 * time.Millisecond

	// isElevated reports whether the current process has an elevated token
	// (Administrator on Windows). Seamable for tests.
	isElevated = defaultIsElevated

	// currentUserID returns the current user's SID (Windows) or UID/username.
	// Seamable for tests.
	currentUserID = defaultCurrentUserID

	// currentUsername returns the current OS username for loginctl linger
	// operations on Linux. Seamable for tests.
	currentUsername = defaultCurrentUsername

	// signalStopEvent signals a running Windows daemon's named graceful-stop
	// Event so it can flush lease removal before falling back to killPID.
	// Seamable for tests; no-op returning false on Unix.
	signalStopEvent = defaultSignalStopEvent
)

// detachedProcess tracks a directly spawned detached daemon process during
// startup liveness verification.
type detachedProcess interface {
	PID() int
	Exited() (bool, error)
	Release()
}

func serviceCmd(name string, args ...string) *exec.Cmd {
	cmd := exec.Command(name, args...)
	winconsole.HideWindow(cmd)
	return cmd
}

func resolveExpectedDaemonBinary(cacheDir, explicitBin string, meta pidMeta) string {
	if meta.exe != "" {
		return meta.exe
	}
	if explicitBin != "" {
		return explicitBin
	}
	if cacheDir != "" {
		cacheBin := filepath.Join(cacheDir, selfupdate.BinaryNameFor(goos))
		if usersvc.FileExists(cacheBin) {
			return cacheBin
		}
	}
	if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
		return exe
	}
	return ""
}

func stopDaemonPID(stateDir string, meta pidMeta, expectedBin string) error {
	if killPID != nil {
		return killPID(meta.pid, expectedBin)
	}
	return defaultKillDaemonPID(stateDir, meta, expectedBin)
}

func defaultCurrentUserID() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	if u.Uid != "" {
		return u.Uid, nil
	}
	return u.Username, nil
}

func defaultCurrentUsername() string {
	u, err := user.Current()
	if err != nil {
		return ""
	}
	return u.Username
}

// stopEventName returns the per-state-dir Windows named Event name used for
// graceful shutdown signaling between Disconnect and a running daemon.
func stopEventName(stateDir string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(filepath.Clean(stateDir))))
	return `Local\tunn-node-stop-` + hex.EncodeToString(sum[:8])
}

// InstallResult describes what InstallDaemon installed: the unit / pid file it
// wrote, whether it fell back to a self-managed detached process (no usable
// user service manager), whether a boot-level (system) task was installed on
// Windows, systemd linger state on Linux, and — for the fallback — the command
// to place in a container entrypoint or startup hook so the node also survives
// a restart.
type InstallResult struct {
	Path           string
	Fallback       bool
	FallbackReason string
	System         bool
	// Linger reports that systemd user lingering is confirmed enabled (Linux
	// systemd --user installs only; false on other platforms and fallback).
	Linger bool
	// LingerDisabled reports that systemd-logind reported Linger=no and
	// enabling linger failed (Linux systemd --user installs only; false on
	// other platforms and fallback).
	LingerDisabled bool
	Command        string
}

// InstallDaemon installs and starts a user-level autostart unit (systemd
// --user on Linux, launchd on macOS) running `<bin> _daemon --relay …
// [--shell …]` with the current TUNN_SSH / TUNN_CACHE / TUNN_STATE / TUNN_DATA
// / PATH. `_daemon` is the
// foreground verb: unlike `connect` (which installs the unit and exits), it
// runs the node loop directly, so the unit's ExecStart / ProgramArguments
// need no extra flag to keep it in the foreground of the service manager.
//
// When no supported user service manager is reachable — an unprivileged
// container or sandbox with no `systemd --user`, or a macOS SSH session with
// no GUI launchd domain — it does NOT write a dead unit file and does NOT
// fail: it falls back to a self-managed detached `tunn _daemon` (installDetached)
// so `tunn connect` still exits 0 and the node comes online.
//
// It is idempotent: when the generated unit is byte-identical to the one on
// disk nothing is written and the running node is left alone — the advertised
// re-install (`ssh tunn.sh connect | sh`) must not cycle the node. When the
// unit did change and one was already installed, the restart is scheduled
// detached (after a short delay, with a warning on cfg.Log) so it cannot kill
// the session that is running `connect`.
func InstallDaemon(cfg Config, bin string) (InstallResult, error) {
	log := cfg.Log
	if log == nil {
		log = os.Stderr
	}
	home, err := userHomeDir()
	if err != nil {
		return InstallResult{}, err
	}
	spec := daemonSpec(cfg, bin)
	opt := daemonInstallOptions(log, cfg.ForceRestart)
	switch goos {
	case "linux":
		if usersvc.SystemdReachable(runService) {
			if cfg.ForceRestart && !usersvc.FileExists(usersvc.UnitPath(home, spec.UnitName)) {
				stopDetachedForUpgrade(cfg.StateDir, cfg.CacheDir, bin)
			}
			if path, err := usersvc.InstallSystemd(home, spec, opt); err == nil {
				st := usersvc.EnsureLinger(runService, log, currentUsername())
				return InstallResult{
					Path:           path,
					Linger:         st == usersvc.LingerEnabled,
					LingerDisabled: st == usersvc.LingerDisabled,
				}, nil
			} else {
				fmt.Fprintf(log, "tunn.sh: systemd --user install failed (%v); using a background node\n", err)
			}
		} else {
			fmt.Fprintln(log, "tunn.sh: systemd --user is not reachable here; using a background node")
		}
	case "darwin":
		if usersvc.LaunchdReachable(runService) {
			if cfg.ForceRestart && !usersvc.FileExists(usersvc.PlistPath(home, spec.LaunchLabel)) {
				stopDetachedForUpgrade(cfg.StateDir, cfg.CacheDir, bin)
			}
			if path, err := usersvc.InstallLaunchd(home, spec, opt); err == nil {
				return InstallResult{Path: path}, nil
			} else {
				fmt.Fprintf(log, "tunn.sh: launchd install failed (%v); using a background node\n", err)
			}
		} else {
			fmt.Fprintln(log, "tunn.sh: launchd is not reachable here; using a background node")
		}
	case "windows":
		res, handled, err := installWindowsDaemon(cfg, bin, spec, opt, log)
		if handled {
			return res, err
		}
		fbRes, fbErr := installDetached(cfg, bin, log)
		if fbErr == nil && res.FallbackReason != "" {
			fbRes.FallbackReason = res.FallbackReason
		}
		return fbRes, fbErr
	default:
		fmt.Fprintf(log, "tunn.sh: no user service manager on %s; using a background node\n", goos)
	}
	return installDetached(cfg, bin, log)
}

// installWindowsDaemon resolves Windows persistence mode (Auto / --system /
// --session) and attempts to register a Windows Task Scheduler task. It returns
// handled=true on success or on a hard --system error (never silently
// downgrading --system); handled=false falls through to installDetached.
func installWindowsDaemon(cfg Config, bin string, spec usersvc.Spec, opt usersvc.Options, log io.Writer) (InstallResult, bool, error) {
	var systemTask bool
	switch cfg.Persist {
	case PersistSystem:
		if !isElevated() {
			return InstallResult{}, true, errors.New("--system requires an elevated (Administrator) PowerShell; re-run as Administrator or omit --system for a session-level task")
		}
		systemTask = true
	case PersistSession:
		systemTask = false
	case PersistAuto:
		systemTask = isElevated()
	default:
		return InstallResult{}, true, fmt.Errorf("unknown persistence mode %q", cfg.Persist)
	}

	if !usersvc.SchtasksReachable(runService) {
		if cfg.Persist == PersistSystem {
			return InstallResult{}, true, errors.New("Windows Task Scheduler (schtasks) is not reachable; cannot install --system task")
		}
		fmt.Fprintln(log, "tunn.sh: Windows Task Scheduler (schtasks) is not reachable here; using a background node")
		return InstallResult{}, false, nil
	}

	userID, err := currentUserID()
	if err != nil || userID == "" {
		if cfg.Persist == PersistSystem {
			return InstallResult{}, true, fmt.Errorf("cannot resolve current user ID for --system task: %v", err)
		}
		fmt.Fprintf(log, "tunn.sh: cannot resolve current user ID (%v); using a background node\n", err)
		return InstallResult{}, false, nil
	}

	winSpec := windowsDaemonSpec(spec, systemTask)
	taskExisted := usersvc.FileExists(usersvc.TaskXMLPath(cfg.StateDir, windowsTaskName))
	prevPID := 0
	if isDaemonRunning(cfg.StateDir) {
		prevPID = readPID(pidFilePath(cfg.StateDir))
	}
	if cfg.ForceRestart {
		if !taskExisted {
			stopDetachedForUpgrade(cfg.StateDir, cfg.CacheDir, bin)
		} else if isDaemonRunning(cfg.StateDir) {
			if pid := readPID(pidFilePath(cfg.StateDir)); pid > 0 && pid != os.Getpid() && signalStopEvent(cfg.StateDir) {
				deadline := time.Now().Add(disconnectWait)
				for pidAlive(pid) && time.Now().Before(deadline) {
					time.Sleep(disconnectPoll)
				}
			}
		}
	} else if !taskExisted && prevPID > 0 {
		stopDetachedForUpgrade(cfg.StateDir, cfg.CacheDir, bin)
	}

	winOpt := opt
	winOpt.Ready = func() bool {
		if !isDaemonRunning(cfg.StateDir) {
			return false
		}
		if prevPID > 0 {
			if p := readPID(pidFilePath(cfg.StateDir)); p == prevPID && pidAlive(prevPID) {
				return false
			}
		}
		return true
	}
	winOpt.ReadyTimeout = schtasksStartupWait
	winOpt.ReadyPoll = schtasksStartupPoll

	path, err := usersvc.InstallSchtasks(cfg.StateDir, userID, winSpec, winOpt)
	if err != nil {
		if cfg.Persist == PersistSystem {
			return InstallResult{}, true, fmt.Errorf("installing boot-level scheduled task: %w", err)
		}
		if errors.Is(err, usersvc.ErrTaskDidNotStart) {
			if isElevated() {
				fmt.Fprintln(log, "tunn.sh: Windows scheduled task did not start (no interactive desktop session); removed task and using a background node (re-run with --system for a boot-level task)")
			} else {
				fmt.Fprintln(log, "tunn.sh: Windows scheduled task did not start (no interactive desktop session); removed task and using a background node (re-run from an elevated PowerShell with --system for a boot-level task)")
			}
			return InstallResult{FallbackReason: "Windows Task Scheduler could not start a session task here"}, false, nil
		}
		fmt.Fprintf(log, "tunn.sh: Task Scheduler install failed (%v); using a background node\n", err)
		return InstallResult{}, false, nil
	}
	if systemTask {
		fmt.Fprintln(log, "tunn.sh: installed boot-level scheduled task (S4U + BootTrigger); starts at boot and survives sign-out")
	} else if cfg.Persist == PersistAuto {
		fmt.Fprintln(log, "tunn.sh: installed session-level scheduled task (starts at logon); re-run from an elevated PowerShell (or pass --system) for boot-level persistence")
	}
	return InstallResult{Path: path, System: systemTask}, true, nil
}

func hasArgFlag(argv []string, flagName string) bool {
	prefix := flagName + "="
	for _, a := range argv {
		if a == flagName || strings.HasPrefix(a, prefix) {
			return true
		}
	}
	return false
}

func windowsDaemonSpec(spec usersvc.Spec, systemTask bool) usersvc.Spec {
	winSpec := spec
	winSpec.UnitName = windowsTaskName
	winSpec.System = systemTask
	winSpec.Argv = append([]string(nil), spec.Argv...)
	if !hasArgFlag(winSpec.Argv, "--log") {
		winSpec.Argv = append(winSpec.Argv, "--log", spec.LogPath)
	}
	return winSpec
}

// taskXMLIsSystem reports whether an existing UTF-16 LE Task Scheduler XML file
// at path was registered as a system/boot-level task (<BootTrigger>).
func taskXMLIsSystem(path string) bool {
	raw, err := os.ReadFile(path)
	if err != nil || len(raw) < 4 {
		return false
	}
	if raw[0] == 0xFF && raw[1] == 0xFE {
		body := raw[2:]
		if len(body)%2 != 0 {
			return false
		}
		u := make([]uint16, len(body)/2)
		for i := range u {
			u[i] = binary.LittleEndian.Uint16(body[i*2:])
		}
		return strings.Contains(string(utf16.Decode(u)), "<BootTrigger>")
	}
	return strings.Contains(string(raw), "<BootTrigger>")
}

// DaemonSpec returns the persisted user-service spec for `tunn _daemon` built
// from cfg and bin. Callers such as the unified daemon supervisor may append
// supervisor-specific flags to spec.Argv before calling RefreshInstall/ExecSelf.
func DaemonSpec(cfg Config, bin string) usersvc.Spec {
	return daemonSpec(cfg, bin)
}

// RefreshInstall best-effort rewrites this node's persisted user service unit
// from spec when the unit on disk has drifted. Called by the unified daemon
// supervisor after teardown and before ExecSelf.
func RefreshInstall(cfg Config, spec usersvc.Spec) {
	refreshInstall(cfg, spec)
}

// daemonSpec is the user service `tunn connect` installs: `tunn _daemon --relay
// … [--shell …]` with the installing user's TUNN_SSH / TUNN_CACHE / TUNN_STATE /
// TUNN_DATA / PATH.
//
// The service manager starts it with a bare environment, so without SHELL the
// node's userShell() falls back to /bin/sh: interactive logins lose ~/.zshrc /
// ~/.bashrc and `--shell` PATH resolution. Carry the installing user's SHELL
// through; omit it when unset so an install is byte-identical to before on
// hosts (and tests) with no SHELL.
func daemonSpec(cfg Config, bin string) usersvc.Spec {
	env := map[string]string{
		"TUNN_SSH":   strings.Join(cfg.SSH, " "),
		"TUNN_CACHE": cfg.CacheDir,
		"TUNN_STATE": cfg.StateDir,
		"TUNN_DATA":  cfg.DataDir,
		"PATH":       os.Getenv("PATH"),
	}
	if sh := os.Getenv("SHELL"); sh != "" {
		env["SHELL"] = sh
	}
	if cfg.DirectPort > 0 {
		env["TUNN_DIRECT_PORT"] = strconv.Itoa(cfg.DirectPort)
	}
	return usersvc.Spec{
		Description:  "tunn (tunn.sh node)",
		UnitName:     unitName,
		LaunchLabel:  launchLabel,
		Argv:         daemonArgs(cfg, bin),
		Env:          env,
		LogPath:      daemonLogPath(cfg.StateDir),
		KeepChildren: true,
	}
}

// daemonInstallOptions is the install policy both platforms share: an unchanged
// unit is left alone (the advertised re-install must not cycle a running node),
// and a changed one is restarted by a detached child after restartDelaySeconds
// — warned about first, since that child outlives the session `connect` runs in,
// which is the session the node it restarts serves.
func daemonInstallOptions(log io.Writer, forceRestart bool) usersvc.Options {
	return usersvc.Options{
		Run:           runService,
		Log:           log,
		KeepUnchanged: true,
		ForceRestart:  forceRestart,
		Detach:        startDetached,
		RestartDelay:  restartDelaySeconds,
		Warn:          func() { warnRestart(log) },
	}
}

// stopDetachedForUpgrade gracefully stops an unmanaged detached daemon before a
// first-time OS service install so the newly registered service can acquire
// $state/daemon.pid cleanly.
func stopDetachedForUpgrade(stateDir, cacheDir, explicitBin string) {
	if stateDir == "" || !isDaemonRunning(stateDir) {
		return
	}
	meta := readPIDMeta(pidFilePath(stateDir))
	if meta.pid <= 0 || meta.pid == os.Getpid() {
		return
	}
	if signalStopEvent(stateDir) {
		deadline := time.Now().Add(disconnectWait)
		for pidAlive(meta.pid) && isDaemonRunning(stateDir) && time.Now().Before(deadline) {
			time.Sleep(disconnectPoll)
		}
		if !pidAlive(meta.pid) || !isDaemonRunning(stateDir) {
			return
		}
	}
	expectedBin := resolveExpectedDaemonBinary(cacheDir, explicitBin, meta)
	if err := stopDaemonPID(stateDir, meta, expectedBin); err == nil {
		deadline := time.Now().Add(disconnectWait)
		for pidAlive(meta.pid) && isDaemonRunning(stateDir) && time.Now().Before(deadline) {
			time.Sleep(disconnectPoll)
		}
	}
}

// refreshInstall rewrites this node's persisted user service from spec when the
// unit on disk has drifted from it, so the launch contract that names the
// binary's argv keeps up with the binary it names. Called from upgrade() before
// the re-exec.
//
// Best effort by design: a node whose unit cannot be rewritten must still
// upgrade, so every failure is logged and swallowed here. A node installed as a
// detached fallback has no unit — its persisted contract is the command
// persistCommand prints for a container entrypoint — so there is nothing to
// refresh and nothing is written.
func refreshInstall(cfg Config, spec usersvc.Spec) {
	log := cfg.Log
	if log == nil {
		log = io.Discard
	}
	home, err := userHomeDir()
	if err != nil || home == "" {
		return
	}
	opt := usersvc.Options{
		Run:          runService,
		Log:          log,
		RefreshOnly:  true,
		Detach:       startDetached,
		RestartDelay: restartDelaySeconds,
	}
	opt.Refreshed = func(path string) {
		// The process's own argv is the argv the previous install wrote — that is
		// what the supervisor exec'd — so it is the honest "before" side of the
		// change, with no parsing of the unit text.
		fmt.Fprintf(log, "tunn.sh: refreshed %s: argv %s -> %s\n",
			path, strings.Join(os.Args, " "), strings.Join(spec.Argv, " "))
	}
	switch goos {
	case "linux":
		if _, err := usersvc.InstallSystemd(home, spec, opt); err != nil {
			fmt.Fprintf(log, "tunn.sh: refreshing the systemd unit: %v\n", err)
		}
	case "darwin":
		if _, err := usersvc.InstallLaunchd(home, spec, opt); err != nil {
			fmt.Fprintf(log, "tunn.sh: refreshing the launchd plist: %v\n", err)
		}
	case "windows":
		taskPath := usersvc.TaskXMLPath(cfg.StateDir, windowsTaskName)
		if !usersvc.FileExists(taskPath) {
			return
		}
		userID, err := currentUserID()
		if err != nil || userID == "" {
			return
		}
		winSpec := windowsDaemonSpec(spec, taskXMLIsSystem(taskPath))
		if _, err := usersvc.InstallSchtasks(cfg.StateDir, userID, winSpec, opt); err != nil {
			fmt.Fprintf(log, "tunn.sh: refreshing the scheduled task: %v\n", err)
		}
	}
}

// installDetached is the fallback when no user service manager is available:
// run `tunn _daemon` as a self-managed detached background process instead of a
// systemd / launchd unit. The node's stdio is bound to /dev/null and the log
// file — never to the caller's pipes — so `ssh host 'ssh tunn.sh connect | sh'`
// does not hang waiting for them to close. The launcher Setsid-detaches it from
// connect's session so it survives the caller logging out, but a container or
// sandbox restart destroys the PID namespace and takes the node with it; the
// returned Command is what to put in an entrypoint if persistence is required.
//
// A previous instance named by the pid file is replaced after
// restartDelaySeconds. That pid is only a hint (readPID + signal 0); whether a
// node is actually running is decided by the daemon's own flock on the pid file
// (lockDaemon in Run), so a stale pid just means "start fresh" and the new
// daemon exits with DaemonRunningError if the old one never died.
func installDetached(cfg Config, bin string, log io.Writer) (InstallResult, error) {
	if err := os.MkdirAll(cfg.StateDir, 0o755); err != nil {
		return InstallResult{}, err
	}
	if err := os.MkdirAll(cfg.CacheDir, 0o755); err != nil {
		return InstallResult{}, err
	}
	pidPath := pidFilePath(cfg.StateDir)
	// Never append to an already-oversized log: rotate one that is at the cap
	// before the new node opens it, so a restart (a crash loop, a replace)
	// starts on a bounded file even if the previous run predates the in-process
	// rotation and left a huge one behind.
	logPath := daemonLogPath(cfg.StateDir)
	if err := RotateLogIfNeeded(logPath, maxLogBytes); err != nil {
		fmt.Fprintf(log, "tunn.sh: rotating %s: %v\n", logPath, err)
	}
	// Guard reading daemon.pid with the flock liveness check so a stale pid
	// file whose PID was reused by an unrelated process is never signalled.
	old := 0
	if isDaemonRunning(cfg.StateDir) {
		if p := readPID(pidPath); p > 0 && p != os.Getpid() && pidAlive(p) {
			old = p
		}
	}
	if goos == "windows" {
		return installDetachedWindows(cfg, bin, old, log)
	}
	if err := startDetached(detachedScript(cfg, bin, old)); err != nil {
		return InstallResult{}, err
	}
	if old > 0 {
		warnRestart(log)
	}
	return InstallResult{Path: pidPath, Fallback: true, Command: persistCommand(cfg, bin)}, nil
}

// installDetachedWindows spawns `tunn.exe _daemon ...` directly via Go's
// exec.Command (no PowerShell or cmd.exe wrapper), coordinates replacement of
// an existing running daemon via the stateDir-scoped stop Event and verified
// killPID, and confirms startup liveness before returning success.
func installDetachedWindows(cfg Config, bin string, old int, log io.Writer) (InstallResult, error) {
	pidPath := pidFilePath(cfg.StateDir)
	logPath := daemonLogPath(cfg.StateDir)
	oldStopped := true
	if old > 0 {
		warnRestart(log)
		if signalStopEvent(cfg.StateDir) {
			deadline := time.Now().Add(disconnectWait)
			for pidAlive(old) && isDaemonRunning(cfg.StateDir) && time.Now().Before(deadline) {
				time.Sleep(disconnectPoll)
			}
		}
		if pidAlive(old) && isDaemonRunning(cfg.StateDir) {
			oldMeta := readPIDMeta(pidPath)
			if oldMeta.pid != old {
				oldMeta = pidMeta{pid: old}
			}
			expectedBin := resolveExpectedDaemonBinary(cfg.CacheDir, bin, oldMeta)
			if err := stopDaemonPID(cfg.StateDir, oldMeta, expectedBin); err != nil && !isNoSuchProcess(err) {
				return InstallResult{}, fmt.Errorf("stopping previous daemon (pid %d): %w", old, err)
			}
			deadline := time.Now().Add(disconnectWait)
			for pidAlive(old) && isDaemonRunning(cfg.StateDir) && time.Now().Before(deadline) {
				time.Sleep(disconnectPoll)
			}
		}
		oldStopped = !pidAlive(old) || !isDaemonRunning(cfg.StateDir)
	}

	argv := daemonArgs(cfg, bin)
	if !hasArgFlag(argv, "--log") {
		argv = append(argv, "--log", logPath)
	}
	envv := upgradeEnv(os.Environ(), cfg.DirectPort)
	proc, err := startDetachedDirect(argv[0], argv[1:], envv)
	if err != nil {
		return InstallResult{}, fmt.Errorf("starting detached daemon: %w", err)
	}
	defer proc.Release()

	deadline := time.Now().Add(detachedStartupWait)
	for {
		if exited, exitErr := proc.Exited(); exited {
			if exitErr != nil {
				return InstallResult{}, fmt.Errorf("detached daemon exited immediately (%v); check %s", exitErr, logPath)
			}
			return InstallResult{}, fmt.Errorf("detached daemon exited immediately (exit 0); check %s", logPath)
		}
		if isDaemonRunning(cfg.StateDir) {
			if oldStopped || readPID(pidPath) != old {
				return InstallResult{Path: pidPath, Fallback: true, Command: persistCommand(cfg, bin)}, nil
			}
		}
		if !time.Now().Before(deadline) {
			return InstallResult{}, fmt.Errorf("detached daemon (pid %d) did not become ready within %s; check %s", proc.PID(), detachedStartupWait, logPath)
		}
		time.Sleep(detachedStartupPoll)
	}
}

// detachedScript is the /bin/sh line the detached launcher runs on Unix: stop a
// previous instance (after a short delay, so `connect` — which runs inside the
// session that node serves — prints its ✔ and exits before the node goes away),
// then start a fresh `tunn _daemon` with its stdio bound to /dev/null and
// $state/daemon.log. It does not write the pid file: the daemon records its own
// pid once it holds the lock, so a refused start leaves the running node's pid
// (and thus the next replace) intact.
func detachedScript(cfg Config, bin string, oldPID int) string {
	var b strings.Builder
	if oldPID > 0 {
		fmt.Fprintf(&b, "sleep %d\n", restartDelaySeconds)
		fmt.Fprintf(&b, "kill %d 2>/dev/null || true\n", oldPID)
	}
	words := daemonArgs(cfg, bin)
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = shQuote(w)
	}
	logPath := daemonLogPath(cfg.StateDir)
	if cfg.DirectPort > 0 {
		fmt.Fprintf(&b, "TUNN_DIRECT_PORT=%d ", cfg.DirectPort)
	} else if os.Getenv("TUNN_DIRECT_PORT") != "" {
		b.WriteString("TUNN_DIRECT_PORT= ")
	}
	fmt.Fprintf(&b, "%s </dev/null >>%s 2>&1 &\n", strings.Join(q, " "), shQuote(logPath))
	return b.String()
}

// IsSystemTask reports whether an existing Windows Task Scheduler XML for the
// daemon in stateDir was registered as a boot-level (--system / S4U) task.
func IsSystemTask(stateDir string) bool {
	if stateDir == "" {
		return false
	}
	return taskXMLIsSystem(usersvc.TaskXMLPath(stateDir, windowsTaskName))
}

// DaemonLock is a held single-instance lock on $state/daemon.pid.
type DaemonLock struct{ inner *daemonLock }

// Release releases the underlying flock. Safe to call on a nil receiver.
func (l *DaemonLock) Release() {
	if l != nil && l.inner != nil {
		l.inner.release()
	}
}

// LockDaemon acquires the $state/daemon.pid single-instance flock for the
// process lifetime and records os.Getpid(). Used by the unified local daemon
// supervisor so starting/stopping/reloading the Node subsystem in-process never
// releases or contends on the daemon's flock.
func LockDaemon(stateDir string) (*DaemonLock, error) {
	l, err := lockDaemon(stateDir)
	if err != nil {
		return nil, err
	}
	return &DaemonLock{inner: l}, nil
}

// DaemonRunning reports whether a daemon currently holds $state/daemon.pid.
func DaemonRunning(stateDir string) bool { return daemonRunning(stateDir) }

// WatchStopEvent returns a derived context cancelled when the per-state-dir
// Windows graceful-stop Event is signalled. On Unix it is a no-op.
func WatchStopEvent(ctx context.Context, stateDir string) (context.Context, func()) {
	return watchStopEvent(ctx, stateDir)
}

// pidFilePath is the pid file the daemon records itself in — and the file whose
// flock (see lockDaemon) is its single-instance lock. It lives in the state
// dir, so it is not deleted with the cache; the name says whose lock it is.
func pidFilePath(state string) string { return filepath.Join(state, "daemon.pid") }

var (
	heldLocksMu sync.Mutex
	heldLocks   = map[string]*daemonLock{}
)

// daemonLock is a held single-instance lock: the open pid file carrying the
// exclusive flock. Keep it for the process lifetime.
type daemonLock struct {
	state string
	g     *flock.Guard
}

func (l *daemonLock) release() {
	heldLocksMu.Lock()
	g := l.g
	l.g = nil
	if l.state != "" && heldLocks[l.state] == l {
		delete(heldLocks, l.state)
	}
	heldLocksMu.Unlock()
	if g != nil {
		_ = g.Release()
	}
}

// releaseHeldDaemonLock releases the current process's daemon.pid flock for
// stateDir (if held) so a replacement process started during Windows
// self-upgrade can acquire it immediately without waiting for this process to
// exit. Returns the detached daemonLock handle for reacquireHeldDaemonLock.
func releaseHeldDaemonLock(stateDir string) *daemonLock {
	if stateDir == "" {
		return nil
	}
	key := filepath.Clean(stateDir)
	heldLocksMu.Lock()
	l := heldLocks[key]
	var g *flock.Guard
	if l != nil {
		g = l.g
		l.g = nil
		delete(heldLocks, key)
	}
	heldLocksMu.Unlock()
	if g != nil {
		_ = g.Release()
	}
	return l
}

// reacquireHeldDaemonLock best-effort re-acquires the daemon.pid flock on a
// previously released daemonLock if self-upgrade fallback fails to spawn.
func reacquireHeldDaemonLock(l *daemonLock) {
	if l == nil || l.state == "" {
		return
	}
	newLock, err := lockDaemon(l.state)
	if err != nil {
		return
	}
	heldLocksMu.Lock()
	l.g = newLock.g
	newLock.g = nil
	heldLocks[l.state] = l
	heldLocksMu.Unlock()
}

// waitForDaemonStart polls isDaemonRunning(stateDir) until it becomes true or
// timeout elapses. When ignoreSelfPID is true, a lock whose pid file still
// names os.Getpid() is ignored so a self-upgrading daemon does not mistake
// itself for its replacement.
func waitForDaemonStart(stateDir string, timeout, poll time.Duration, ignoreSelfPID bool) bool {
	if timeout <= 0 {
		timeout = schtasksStartupWait
	}
	if poll <= 0 {
		poll = schtasksStartupPoll
	}
	deadline := time.Now().Add(timeout)
	for {
		if isDaemonRunning(stateDir) {
			if !ignoreSelfPID || readPID(pidFilePath(stateDir)) != os.Getpid() {
				return true
			}
		}
		if !time.Now().Before(deadline) {
			return false
		}
		time.Sleep(poll)
	}
}

// lockDaemon takes the daemon's single-instance lock and records our pid in it.
// The caller holds the result for the process lifetime; the kernel releases the
// flock on exit, so a crash leaves no stale lock to clean up.
//
// It retries a held lock on the daemonLockRetry/daemonLockTries cadence (long
// enough that a replace-style restart — the launcher stops the old node, then
// starts a new one — does not depend on millisecond timing), then reports it as
// DaemonRunningError rather than waiting forever: a second start must give up
// fast and cleanly, because `tunn _daemon` exits 0 for it (see
// cmd/tunn.runDaemon) and a supervisor's restart-on-failure rule then leaves
// the node down instead of relaunching it into the same refusal.
//
// The pid file is never unlinked: unlinking a lock file is how two holders
// appear (the second locks a fresh inode while the first still owns the old
// one). The flock — not the recorded pid — is the liveness test; readPID is
// only the detached launcher's replace-old hint.
//
// The exec interaction: self-upgrade replaces the image with syscall.Exec (same
// pid). execve closes every FD_CLOEXEC descriptor — which is what os.OpenFile
// gives by default — so the flock drops across the exec and the new image
// re-acquires it here on startup. That leaves a sub-millisecond window in which
// another instance could win the lock; we accept it, because the exec only
// happens on self-upgrade and the loser exits cleanly with DaemonRunningError
// instead of running a duplicate. It also strands a child process: one still
// running across the exec loses the only *exec.Cmd that could ever wait on it
// in the new image, so selfUpgrade reaps every tracked child before execing
// (see the child table in node.go).
func lockDaemon(state string) (*daemonLock, error) {
	if err := os.MkdirAll(state, 0o755); err != nil {
		return nil, err
	}
	path := pidFilePath(state)
	for try := 0; ; try++ {
		g, err := flock.TryLock(path, 0o644)
		if err == nil {
			f := g.File()
			_ = f.Truncate(0)
			if _, werr := f.WriteAt([]byte(formatPIDMeta()), 0); werr != nil {
				_ = g.Release()
				return nil, werr
			}
			key := filepath.Clean(state)
			l := &daemonLock{state: key, g: g}
			heldLocksMu.Lock()
			heldLocks[key] = l
			heldLocksMu.Unlock()
			return l, nil
		}
		if !errors.Is(err, flock.ErrWouldBlock) {
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if try >= daemonLockTries { // daemonLockTries retries after the first try
			return nil, &DaemonRunningError{PID: readPID(path)}
		}
		time.Sleep(daemonLockRetry)
	}
}

// pidMeta holds the daemon identity recorded under the $state/daemon.pid flock.
// Line 1 is strictly `<pid>\n` so single-line readers stay compatible; optional
// subsequent lines record `start_time_ft=<uint64>` (Windows CreationTime
// FILETIME) and `exe=<resolved os.Executable()>` so Disconnect and detached
// upgrades verify the exact daemon process across non-cache install paths and
// resist same-image PID-reuse TOCTOU.
type pidMeta struct {
	pid         int
	startTimeFT uint64
	exe         string
}

func formatPIDMeta() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d\n", os.Getpid())
	if ft := currentProcessStartTimeFT(); ft != 0 {
		fmt.Fprintf(&b, "start_time_ft=%d\n", ft)
	}
	if exe, err := os.Executable(); err == nil && strings.TrimSpace(exe) != "" {
		fmt.Fprintf(&b, "exe=%s\n", exe)
	}
	return b.String()
}

func parsePIDMeta(raw []byte) pidMeta {
	// Strip optional leading UTF-8 BOM (e.g. PowerShell 5.1 / Notepad).
	s := strings.TrimPrefix(string(raw), "\xef\xbb\xbf")
	lines := strings.Split(strings.ReplaceAll(s, "\r\n", "\n"), "\n")
	if len(lines) == 0 {
		return pidMeta{}
	}
	pid, err := strconv.Atoi(strings.TrimSpace(lines[0]))
	if err != nil || pid <= 0 {
		return pidMeta{}
	}
	meta := pidMeta{pid: pid}
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if v, ok := strings.CutPrefix(line, "start_time_ft="); ok {
			if ft, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil && ft != 0 {
				meta.startTimeFT = ft
			}
		} else if v, ok := strings.CutPrefix(line, "exe="); ok {
			meta.exe = strings.TrimSpace(v)
		}
	}
	return meta
}

func readPIDMeta(path string) pidMeta {
	b, err := os.ReadFile(path)
	if err != nil {
		return pidMeta{}
	}
	return parsePIDMeta(b)
}

// readPID reads a pid from line 1 of path (stripping any leading UTF-8 BOM),
// returning 0 when it is absent or malformed.
func readPID(path string) int {
	return readPIDMeta(path).pid
}

// daemonRunning reports whether a node daemon currently holds the single
// instance lock on pidFilePath(state). It probes with a non-blocking LOCK_EX:
// the daemon's own lockDaemon holds the flock for its whole life, so a failed
// acquisition (EWOULDBLOCK) means a live daemon while an acquired lock means
// none.
//
// It stats the pid file first and only ever opens an existing file, so
// `tunn status` has ZERO side effects on a state dir where nothing is
// installed — it never creates daemon.pid, nor the state dir.
func daemonRunning(state string) bool {
	path := pidFilePath(state)
	if !usersvc.FileExists(path) {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := flock.TryLockFile(f); err != nil {
		return errors.Is(err, flock.ErrWouldBlock)
	}
	// We took the lock, so no daemon holds it. Release at once and report not
	// running; the daemon's own lock is the only liveness signal.
	_ = flock.UnlockFile(f)
	return false
}

// DaemonStatus is the reported state of the local node daemon: whether it runs,
// its pid, which supervisor (if any) manages it, and the paths an operator
// needs to inspect it. Mode is one of "systemd", "launchd", "detached" or
// "none".
//
// When the daemon is running AND has published its live state ($state/daemon.json),
// the connection fields below are filled in: State is "connected" or
// "reconnecting", and the identity / relay / direct / error fields describe the
// live connection. They are omitted (empty) when nothing is running.
type DaemonStatus struct {
	Running  bool   `json:"running"`
	PID      int    `json:"pid"`
	Mode     string `json:"mode"`
	UnitPath string `json:"unit_path,omitempty"`
	StateDir string `json:"state_dir"`
	LogPath  string `json:"log_path"`
	Binary   string `json:"binary"`

	// Live connection state, present only while Running and daemon.json is
	// readable. Since is a pointer so a zero value is omitted from the JSON
	// when the daemon is not running.
	State           string           `json:"state,omitempty"`
	Room            string           `json:"room,omitempty"`
	Node            string           `json:"node,omitempty"`
	Relay           string           `json:"relay,omitempty"`
	Transport       string           `json:"transport,omitempty"`
	NAT             string           `json:"nat,omitempty"`
	DirectPort      int              `json:"direct_port,omitempty"`
	Candidates      int              `json:"candidates,omitempty"`
	Shell           string           `json:"shell,omitempty"`
	Since           *time.Time       `json:"since,omitempty"`
	LastError       string           `json:"last_error,omitempty"`
	RetryIn         string           `json:"retry_in,omitempty"`
	InboundSessions []InboundSession `json:"inbound_sessions,omitempty"`
}

// Status inspects the local node installation: whether the daemon is running
// (see daemonRunning) and how it was installed. It is read-only — it never
// creates the state dir or the pid file — so `tunn status` is safe to run
// before the first `connect`.
//
// Mode is decided from the supervisor artifact on disk first (a systemd unit or
// a launchd plist), so an installed-but-stopped node still reports "systemd"/
// "launchd"; otherwise a running daemon or a leftover pid file means
// "detached", and nothing at all means "none".
func Status(cfg Config) DaemonStatus {
	st := DaemonStatus{
		StateDir: cfg.StateDir,
		LogPath:  filepath.Join(cfg.StateDir, "daemon.log"),
		Binary:   filepath.Join(cfg.CacheDir, selfupdate.BinaryNameFor(goos)),
	}
	if home, err := userHomeDir(); err == nil && home != "" {
		if p := usersvc.UnitPath(home, unitName); usersvc.FileExists(p) {
			st.Mode, st.UnitPath = "systemd", p
		} else if p := usersvc.PlistPath(home, launchLabel); usersvc.FileExists(p) {
			st.Mode, st.UnitPath = "launchd", p
		}
	}
	if st.Mode == "" && cfg.StateDir != "" {
		if p := usersvc.TaskXMLPath(cfg.StateDir, windowsTaskName); usersvc.FileExists(p) {
			st.Mode, st.UnitPath = "schtasks", p
		}
	}
	st.Running = daemonRunning(cfg.StateDir)
	if st.Running {
		st.PID = readPID(pidFilePath(cfg.StateDir))
		// The live connection state is read only while the daemon actually
		// holds the lock, so a crashed daemon's stale daemon.json is never
		// reported as a live connection. A missing/unreadable file (an older
		// daemon, or one still connecting) leaves the live fields empty and
		// the caller falls back to the plain running summary.
		if ls, ok := readLiveStatus(cfg.StateDir); ok {
			st.State = ls.State
			st.Room = ls.Room
			st.Node = ls.Node
			st.Relay = ls.Relay
			st.Transport = ls.Transport
			st.NAT = ls.NAT
			st.DirectPort = ls.DirectPort
			st.Candidates = ls.Candidates
			st.Shell = ls.Shell
			if !ls.Since.IsZero() {
				since := ls.Since
				st.Since = &since
			}
			st.LastError = ls.LastError
			st.RetryIn = ls.RetryIn
			st.InboundSessions = ls.InboundSessions
		}
	}
	if st.Mode == "" {
		if st.Running || readPID(pidFilePath(cfg.StateDir)) > 0 {
			st.Mode = "detached"
		} else {
			st.Mode = "none"
		}
	}
	return st
}

// Disconnect stops and removes the local node installation across every mode it
// can be installed in, and returns the actions it took (for the caller to
// print) so a repeated `tunn disconnect` reports "nothing to do".
//
//   - systemd: `systemctl --user disable --now tunn` (when systemd is
//     reachable), remove the unit file, then `systemctl --user daemon-reload`.
//     A unit present but systemd unreachable is only removed.
//   - launchd: `launchctl bootout gui/<uid>/sh.tunn.client` (when launchd is
//     reachable), then remove the plist.
//   - detached / still-running: SIGTERM the daemon (killPID) and wait up to
//     disconnectWait for it to exit.
//
// It is idempotent: with nothing installed or running it does nothing and
// returns an empty action list with a nil error. It deliberately does NOT touch
// the host key ($data/host_ed25519) or the managed ssh-config block, so a later
// `connect` preserves the node's identity and caller access.
func Disconnect(cfg Config) ([]string, error) {
	var actions []string
	home, _ := userHomeDir()

	if home != "" {
		// Both supervisors are handled regardless of GOOS: an installation made
		// on the other platform still has its artifact removed. internal/usersvc
		// returns the actions it took, and none when nothing is installed.
		got, err := usersvc.UninstallSystemd(home, unitName, runService)
		if err != nil {
			return append(actions, got...), err
		}
		actions = append(actions, got...)
		got, err = usersvc.UninstallLaunchd(home, launchLabel, runService)
		if err != nil {
			return append(actions, got...), err
		}
		actions = append(actions, got...)
	}
	if cfg.StateDir != "" {
		// On Windows, signal the named graceful-stop Event before `schtasks /End`
		// so a Task Scheduler-managed daemon can flush lease removal cleanly
		// rather than being hard-terminated immediately. No-op on Unix.
		if isDaemonRunning(cfg.StateDir) {
			if pid := readPID(pidFilePath(cfg.StateDir)); pid > 0 && signalStopEvent(cfg.StateDir) {
				deadline := time.Now().Add(disconnectWait)
				for pidAlive(pid) && time.Now().Before(deadline) {
					time.Sleep(disconnectPoll)
				}
				if !pidAlive(pid) {
					actions = append(actions, fmt.Sprintf("stopped the node daemon (pid %d)", pid))
				}
			}
		}
		got, err := usersvc.UninstallSchtasks(cfg.StateDir, windowsTaskName, runService)
		if err != nil {
			return append(actions, got...), err
		}
		actions = append(actions, got...)
	}

	// Detached / still-running daemon: it holds no unit (or survived supervisor
	// teardown), so stop it directly. isDaemonRunning guards against signalling a
	// stale pid that has since been reused by an unrelated process.
	if isDaemonRunning(cfg.StateDir) {
		if meta := readPIDMeta(pidFilePath(cfg.StateDir)); meta.pid > 0 {
			expectedBin := resolveExpectedDaemonBinary(cfg.CacheDir, "", meta)
			if err := stopDaemonPID(cfg.StateDir, meta, expectedBin); err != nil && !isNoSuchProcess(err) {
				return actions, err
			}
			actions = append(actions, fmt.Sprintf("stopped the node daemon (pid %d)", meta.pid))
			deadline := time.Now().Add(disconnectWait)
			for pidAlive(meta.pid) && time.Now().Before(deadline) {
				time.Sleep(disconnectPoll)
			}
		}
	}
	return actions, nil
}

// persistCommand is the command a user places in a container entrypoint or
// startup hook to start the node without `connect`.
func persistCommand(cfg Config, bin string) string {
	c := bin + " connect -f --relay " + cfg.Server
	if cfg.Shell != "" {
		c += " --shell " + shQuote(cfg.Shell)
	}
	if cfg.NoRelay {
		c += " --peer-relay=false"
	}
	if cfg.NoMDNS {
		c += " --mdns=false"
	}
	if cfg.DirectPort > 0 {
		c += " --direct-port " + strconv.Itoa(cfg.DirectPort)
	}
	return c
}

func daemonArgs(cfg Config, bin string) []string {
	args := []string{bin, "_daemon", "--relay", cfg.Server}
	if cfg.Shell != "" {
		args = append(args, "--shell", cfg.Shell)
	}
	if cfg.NoRelay {
		args = append(args, "--peer-relay=false")
	}
	if cfg.NoMDNS {
		args = append(args, "--mdns=false")
	}
	return args
}

// warnRestart tells a `| sh` user that the node serving their session is about
// to go away and how to get back.
func warnRestart(log io.Writer) {
	fmt.Fprintf(log, "tunn.sh: this session is served by the node I'm about to restart.\n"+
		"         it will drop in ~%ds — reconnect:  ssh <node>.tunn\n", restartDelaySeconds)
}
