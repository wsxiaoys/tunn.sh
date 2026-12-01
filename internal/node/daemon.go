package node

import (
	"errors"
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	unitName    = "tunn"
	launchLabel = "sh.tunn.client"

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
		return exec.Command(name, args...).CombinedOutput()
	}

	// startDetached runs a /bin/sh line in its own session and returns without
	// waiting for it. Setsid (Go, not the non-existent-on-macOS `setsid(1)`) is
	// what keeps the child alive: one that shared this session's process group
	// would be SIGHUP'd the instant the node it is restarting dies, before it
	// could restart anything.
	startDetached = func(line string) error {
		cmd := exec.Command("/bin/sh", "-c", line)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		return cmd.Start()
	}

	// systemdReachable probes whether `systemctl --user` can actually talk to a
	// user manager. `show-environment` is a side-effect-free query: it fails
	// ("Failed to connect to bus") when there is no user bus — the unprivileged
	// container / sandbox case — so the unit file is never written there.
	systemdReachable = func() bool {
		_, err := runService("systemctl", "--user", "show-environment")
		return err == nil
	}

	// launchdReachable probes whether this user's launchd GUI domain is
	// reachable. Over a plain SSH session with no GUI domain `launchctl print
	// gui/<uid>` fails, and the node falls through to the detached path.
	launchdReachable = func() bool {
		_, err := runService("launchctl", "print", fmt.Sprintf("gui/%d", os.Getuid()))
		return err == nil
	}

	// pidAlive reports whether pid names a live process (signal 0). A seam so
	// tests can drive the pid-replacement path deterministically.
	pidAlive = func(pid int) bool {
		return syscall.Kill(pid, 0) == nil
	}

	// lockDaemon's retry cadence: how long to wait between attempts at the
	// single-instance lock, and how many retries after the first try. A seam so
	// a test does not have to sit through the real 3s.
	daemonLockRetry = time.Second
	daemonLockTries = 3

	// killPID sends SIGTERM to a daemon pid (Disconnect's detached path). A
	// seam so a test never signals a real process.
	killPID = func(pid int) error { return syscall.Kill(pid, syscall.SIGTERM) }

	// disconnectWait bounds how long Disconnect waits for a SIGTERM'd daemon to
	// exit, and disconnectPoll is the check interval. Seams so a test does not
	// have to sit through the real ~2s.
	disconnectWait = 2 * time.Second
	disconnectPoll = 50 * time.Millisecond
)

// InstallResult describes what InstallDaemon installed: the unit / pid file it
// wrote, whether it fell back to a self-managed detached process (no usable
// user service manager), and — for the fallback — the command to place in a
// container entrypoint or startup hook so the node also survives a restart.
type InstallResult struct {
	Path     string
	Fallback bool
	Command  string
}

// InstallDaemon installs and starts a user-level autostart unit (systemd
// --user on Linux, launchd on macOS) running `<bin> daemon --relay …
// [--shell …]` with the current TUNN_SSH / TUNN_CACHE / TUNN_STATE / TUNN_DATA
// / PATH. `daemon` is the
// foreground verb: unlike `connect` (which installs the unit and exits), it
// runs the node loop directly, so the unit's ExecStart / ProgramArguments
// need no extra flag to keep it in the foreground of the service manager.
//
// When no supported user service manager is reachable — an unprivileged
// container or sandbox with no `systemd --user`, or a macOS SSH session with
// no GUI launchd domain — it does NOT write a dead unit file and does NOT
// fail: it falls back to a self-managed detached `tunn daemon` (installDetached)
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
	env := map[string]string{
		"TUNN_SSH":   strings.Join(cfg.SSH, " "),
		"TUNN_CACHE": cfg.CacheDir,
		"TUNN_STATE": cfg.StateDir,
		"TUNN_DATA":  cfg.DataDir,
		"PATH":       os.Getenv("PATH"),
	}
	// The service manager starts `tunn daemon` with a bare environment, so
	// without SHELL the node's userShell() falls back to /bin/sh: interactive
	// logins lose ~/.zshrc / ~/.bashrc and `--shell` PATH resolution. Carry the
	// installing user's SHELL through; omit it when unset so an install is
	// byte-identical to before on hosts (and tests) with no SHELL.
	if sh := os.Getenv("SHELL"); sh != "" {
		env["SHELL"] = sh
	}
	args := daemonArgs(cfg, bin)
	home, err := userHomeDir()
	if err != nil {
		return InstallResult{}, err
	}
	reconnect := RelayHost(cfg.Server)
	switch goos {
	case "linux":
		if systemdReachable() {
			if path, err := installSystemd(args, env, home, reconnect, log); err == nil {
				return InstallResult{Path: path}, nil
			} else {
				fmt.Fprintf(log, "tunn.sh: systemd --user install failed (%v); using a background node\n", err)
			}
		} else {
			fmt.Fprintln(log, "tunn.sh: systemd --user is not reachable here; using a background node")
		}
	case "darwin":
		if launchdReachable() {
			if path, err := installLaunchd(args, env, home, cfg.StateDir, reconnect, log); err == nil {
				return InstallResult{Path: path}, nil
			} else {
				fmt.Fprintf(log, "tunn.sh: launchd install failed (%v); using a background node\n", err)
			}
		} else {
			fmt.Fprintln(log, "tunn.sh: launchd is not reachable here; using a background node")
		}
	default:
		fmt.Fprintf(log, "tunn.sh: no user service manager on %s; using a background node\n", goos)
	}
	return installDetached(cfg, bin, log)
}

// installDetached is the fallback when no user service manager is available:
// run `tunn daemon` as a self-managed detached background process instead of a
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
	// No install-time flock here: a running daemon holds the flock on this very
	// file for its whole life (Run → lockDaemon), so taking it again would
	// always fail against a live node and `connect` could never replace one.
	// Single-instance is the daemon's lock, not this launcher's.
	old := 0
	if p := readPID(pidPath); p > 0 && p != os.Getpid() && pidAlive(p) {
		old = p
	}
	if err := startDetached(detachedScript(cfg, bin, old)); err != nil {
		return InstallResult{}, err
	}
	if old > 0 {
		warnRestart(log, RelayHost(cfg.Server))
	}
	return InstallResult{Path: pidPath, Fallback: true, Command: persistCommand(cfg, bin)}, nil
}

// detachedScript is the /bin/sh line the detached launcher runs: stop a
// previous instance (after a short delay, so `connect` — which runs inside the
// session that node serves — prints its ✔ and exits before the node goes away),
// then start a fresh `tunn daemon` with its stdio bound to /dev/null and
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
	fmt.Fprintf(&b, "%s </dev/null >>%s 2>&1 &\n", strings.Join(q, " "), shQuote(logPath))
	return b.String()
}

// pidFilePath is the pid file the daemon records itself in — and the file whose
// flock (see lockDaemon) is its single-instance lock. It lives in the state
// dir, so it is not deleted with the cache; the name says whose lock it is.
func pidFilePath(state string) string { return filepath.Join(state, "daemon.pid") }

// daemonLock is a held single-instance lock: the open pid file carrying the
// exclusive flock. Keep it for the process lifetime.
type daemonLock struct{ f *os.File }

func (l *daemonLock) release() {
	_ = syscall.Flock(int(l.f.Fd()), syscall.LOCK_UN)
	_ = l.f.Close()
}

// lockDaemon takes the daemon's single-instance lock and records our pid in it.
// The caller holds the result for the process lifetime; the kernel releases the
// flock on exit, so a crash leaves no stale lock to clean up.
//
// It retries a held lock on the daemonLockRetry/daemonLockTries cadence (long
// enough that a replace-style restart — the launcher stops the old node, then
// starts a new one — does not depend on millisecond timing), then reports it as
// DaemonRunningError rather than waiting forever: a second start must give up
// fast and cleanly, because `tunn daemon` exits 0 for it (see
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
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
		if err != nil {
			return nil, err
		}
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			_ = f.Truncate(0)
			if _, werr := f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0); werr != nil {
				f.Close()
				return nil, werr
			}
			return &daemonLock{f: f}, nil
		}
		f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("lock %s: %w", path, err)
		}
		if try >= daemonLockTries { // daemonLockTries retries after the first try
			return nil, &DaemonRunningError{PID: readPID(path)}
		}
		time.Sleep(daemonLockRetry)
	}
}

// readPID reads a pid from path, returning 0 when it is absent or malformed.
func readPID(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || pid <= 0 {
		return 0
	}
	return pid
}

// fileExists reports whether path names an existing file (or a symlink to one).
func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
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
	if !fileExists(path) {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.Is(err, syscall.EWOULDBLOCK)
	}
	// We took the lock, so no daemon holds it. Release at once and report not
	// running; the daemon's own lock is the only liveness signal.
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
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
	// readable. Reachable and Since are pointers so a false/zero value is
	// omitted from the JSON when the daemon is not running.
	State      string     `json:"state,omitempty"`
	Room       string     `json:"room,omitempty"`
	Node       string     `json:"node,omitempty"`
	Reachable  *bool      `json:"reachable,omitempty"`
	Relay      string     `json:"relay,omitempty"`
	Transport  string     `json:"transport,omitempty"`
	NAT        string     `json:"nat,omitempty"`
	DirectPort int        `json:"direct_port,omitempty"`
	Candidates int        `json:"candidates,omitempty"`
	Shell      string     `json:"shell,omitempty"`
	Since      *time.Time `json:"since,omitempty"`
	LastError  string     `json:"last_error,omitempty"`
	RetryIn    string     `json:"retry_in,omitempty"`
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
		Binary:   filepath.Join(cfg.CacheDir, "tunn"),
	}
	if home, err := userHomeDir(); err == nil && home != "" {
		if p := filepath.Join(home, ".config", "systemd", "user", unitName+".service"); fileExists(p) {
			st.Mode, st.UnitPath = "systemd", p
		} else if p := filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist"); fileExists(p) {
			st.Mode, st.UnitPath = "launchd", p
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
			reach := ls.Reachable
			st.Reachable = &reach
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
		unitPath := filepath.Join(home, ".config", "systemd", "user", unitName+".service")
		if fileExists(unitPath) {
			if systemdReachable() {
				if err := service("systemctl", "--user", "disable", "--now", unitName); err != nil {
					return actions, err
				}
				actions = append(actions, "stopped and disabled "+unitName+".service")
			}
			if err := os.Remove(unitPath); err != nil && !os.IsNotExist(err) {
				return actions, err
			}
			actions = append(actions, "removed "+unitPath)
			if systemdReachable() {
				if err := service("systemctl", "--user", "daemon-reload"); err != nil {
					return actions, err
				}
				actions = append(actions, "reloaded the systemd user manager")
			}
		}

		plistPath := filepath.Join(home, "Library", "LaunchAgents", launchLabel+".plist")
		if fileExists(plistPath) {
			if launchdReachable() {
				domain := fmt.Sprintf("gui/%d", os.Getuid())
				if err := service("launchctl", "bootout", domain+"/"+launchLabel); err != nil {
					return actions, err
				}
				actions = append(actions, "booted out "+domain+"/"+launchLabel)
			}
			if err := os.Remove(plistPath); err != nil && !os.IsNotExist(err) {
				return actions, err
			}
			actions = append(actions, "removed "+plistPath)
		}
	}

	// Detached / still-running daemon: it holds no unit, so stop it directly.
	// daemonRunning guards against signalling a stale pid that has since been
	// reused by an unrelated process.
	if daemonRunning(cfg.StateDir) {
		if pid := readPID(pidFilePath(cfg.StateDir)); pid > 0 {
			if err := killPID(pid); err != nil && !errors.Is(err, syscall.ESRCH) {
				return actions, err
			}
			actions = append(actions, fmt.Sprintf("stopped the node daemon (pid %d)", pid))
			deadline := time.Now().Add(disconnectWait)
			for pidAlive(pid) && time.Now().Before(deadline) {
				time.Sleep(disconnectPoll)
			}
		}
	}
	return actions, nil
}

// persistCommand is the command a user places in a container entrypoint or
// startup hook to start the node without `connect`.
func persistCommand(cfg Config, bin string) string {
	c := bin + " daemon --relay " + cfg.Server
	if cfg.Shell != "" {
		c += " --shell " + shQuote(cfg.Shell)
	}
	if cfg.NoRelay {
		c += " --peer-relay=false"
	}
	return c
}

func daemonArgs(cfg Config, bin string) []string {
	args := []string{bin, "daemon", "--relay", cfg.Server}
	if cfg.Shell != "" {
		args = append(args, "--shell", cfg.Shell)
	}
	if cfg.NoRelay {
		args = append(args, "--peer-relay=false")
	}
	return args
}

func installSystemd(args []string, env map[string]string, home, reconnect string, log io.Writer) (string, error) {
	dir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, unitName+".service")
	want := systemdUnit(args, env)
	prev, rerr := os.ReadFile(path)
	existed := rerr == nil
	if existed && string(prev) == want {
		fmt.Fprintln(log, "tunn.sh: unit unchanged; not restarting")
		return path, nil
	}
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		return "", err
	}
	if err := service("systemctl", "--user", "daemon-reload"); err != nil {
		return path, err
	}
	if !existed {
		// First install: nothing is running yet, so a synchronous start is safe.
		return path, service("systemctl", "--user", "enable", "--now", unitName)
	}
	// The unit changed under a running node. Restarting it synchronously would
	// stop the node that carries our own session before `connect` can return,
	// so hand the restart to a detached child that outlives us.
	warnRestart(log, reconnect)
	return path, restartDetached("systemctl", "--user", "restart", unitName)
}

// systemdUnit renders the unit file. Environment keys are emitted in sorted
// order so two installs with the same inputs produce a byte-identical unit —
// the idempotency check compares raw bytes.
func systemdUnit(args []string, env map[string]string) string {
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=tunn (tunn.sh node)\nAfter=network-online.target\n\n[Service]\n")
	for _, k := range sortedKeys(env) {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(k+"="+env[k]))
	}
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = systemdQuote(a)
	}
	// Restart=on-failure is the whole "keep the node up" policy: a tunnel that
	// dies comes back, while a refusal (exit 0 — see cmd/tunn.runDaemon) does
	// not, because there is nothing left to try. No RestartPreventExitStatus is
	// needed, and launchd has no equivalent of it: KeepAlive{SuccessfulExit:
	// false} reads the same way.
	fmt.Fprintf(&b, "ExecStart=%s\nRestart=on-failure\nRestartSec=5\n", strings.Join(q, " "))
	b.WriteString("\n[Install]\nWantedBy=default.target\n")
	return b.String()
}

// systemdQuote double-quotes s for a unit file, escaping systemd's own
// specifiers ("%") and variable expansion ("$") so values such as a --shell
// command reach the process verbatim.
func systemdQuote(s string) string {
	q := fmt.Sprintf("%q", s)
	q = strings.ReplaceAll(q, "%", "%%")
	return strings.ReplaceAll(q, "$", "$$")
}

func installLaunchd(args []string, env map[string]string, home, state, reconnect string, log io.Writer) (string, error) {
	dir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, launchLabel+".plist")
	want := launchdPlist(args, env, state)
	prev, rerr := os.ReadFile(path)
	existed := rerr == nil
	if existed && string(prev) == want {
		fmt.Fprintln(log, "tunn.sh: unit unchanged; not restarting")
		return path, nil
	}
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		return "", err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	if !existed {
		// First install: nothing is loaded yet, so this synchronous
		// bootout+bootstrap is safe.
		return path, launchdBootstrap(domain, path)
	}
	// Changed while a node is running: bootout (which stops it, taking our own
	// session with it), the bootstrap retry and the kickstart all have to
	// happen in the detached child, not here.
	warnRestart(log, reconnect)
	return path, startDetached(launchdRestartScript(domain, path))
}

// launchdBootstrap loads the agent synchronously and waits until it is loaded.
// It is only used for a first install, where no old instance exists to kill.
func launchdBootstrap(domain, path string) error {
	// bootout legitimately fails with "not found" on a first install, and the
	// bootstrap below recreates the job regardless, so its error is not fatal.
	_, _ = runService("launchctl", "bootout", domain+"/"+launchLabel)
	// bootout returns before the old agent is gone; bootstrapping meanwhile
	// fails with error 5 (and leaves no agent at all). Retry for a while.
	var err error
	for try := 0; ; try++ {
		if err = service("launchctl", "bootstrap", domain, path); err == nil {
			return nil
		}
		if try == 20 {
			return err
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// launchdRestartScript is the detached shell line that reloads a changed plist
// and restarts the agent: bootout unloads the old job (stopping the running
// node), bootstrap re-registers the new plist, and kickstart -k brings the
// agent back on it. Running it after restartDelaySeconds lets `connect` return
// first.
func launchdRestartScript(domain, path string) string {
	label := shQuote(domain + "/" + launchLabel)
	return fmt.Sprintf(`sleep %d
launchctl bootout %s 2>/dev/null || true
n=0
while ! launchctl bootstrap %s %s; do
  n=$((n + 1))
  [ "$n" -ge 20 ] && break
  sleep 0.25
done
launchctl kickstart -k %s
`, restartDelaySeconds, label, shQuote(domain), shQuote(path), label)
}

// launchdPlist renders the agent plist. Environment keys are emitted in sorted
// order so an unchanged install reproduces the file byte for byte.
func launchdPlist(args []string, env map[string]string, state string) string {
	x := html.EscapeString
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>` + launchLabel + `</string>
  <key>ProgramArguments</key><array>
`)
	for _, a := range args {
		b.WriteString("    <string>" + x(a) + "</string>\n")
	}
	b.WriteString("  </array>\n  <key>EnvironmentVariables</key><dict>\n")
	for _, k := range sortedKeys(env) {
		b.WriteString("    <key>" + x(k) + "</key><string>" + x(env[k]) + "</string>\n")
	}
	logPath := filepath.Join(state, "daemon.log")
	b.WriteString(`  </dict>
  <key>RunAtLoad</key><true/>
  <key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
  <key>ThrottleInterval</key><integer>10</integer>
  <key>StandardOutPath</key><string>` + x(logPath) + `</string>
  <key>StandardErrorPath</key><string>` + x(logPath) + `</string>
</dict></plist>
`)
	return b.String()
}

// restartDetached schedules the service manager's own restart verb — not a raw
// kill, which systemd would treat as a clean exit and refuse to revive
// (Restart=on-failure) — after restartDelaySeconds, in its own session.
func restartDetached(verb ...string) error {
	quoted := make([]string, len(verb))
	for i, w := range verb {
		quoted[i] = shQuote(w)
	}
	return startDetached(fmt.Sprintf("sleep %d; %s", restartDelaySeconds, strings.Join(quoted, " ")))
}

// warnRestart tells a `| sh` user that the node serving their session is about
// to go away and how to get back.
func warnRestart(log io.Writer, reconnect string) {
	fmt.Fprintf(log, "tunn.sh: this session is served by the node I'm about to restart.\n"+
		"         it will drop in ~%ds — reconnect:  ssh %s+<node>\n", restartDelaySeconds, reconnect)
}

// service runs a service-manager verb and wraps a failure with the command and
// its output.
func service(name string, args ...string) error {
	out, err := runService(name, args...)
	if err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(append([]string{name}, args...), " "), err, out)
	}
	return nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
