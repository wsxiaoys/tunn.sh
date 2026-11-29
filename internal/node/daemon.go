package node

import (
	"fmt"
	"html"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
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
)

// InstallDaemon installs and starts a user-level autostart unit (systemd
// --user on Linux, launchd on macOS) running `<bin> node --server …
// [--shell …]` with the current TUNN_SSH / TUNN_CACHE / PATH. `node` is the
// foreground verb: unlike `connect` (which installs the unit and exits), it
// runs the node loop directly, so the unit's ExecStart / ProgramArguments
// need no extra flag to keep it in the foreground of the service manager.
//
// It is idempotent: when the generated unit is byte-identical to the one on
// disk nothing is written and the running node is left alone — the advertised
// re-install (`ssh tunn.sh connect | sh`) must not cycle the node. When the
// unit did change and one was already installed, the restart is scheduled
// detached (after a short delay, with a warning on cfg.Log) so it cannot kill
// the session that is running `connect`.
func InstallDaemon(cfg Config, bin string) (string, error) {
	log := cfg.Log
	if log == nil {
		log = os.Stderr
	}
	env := map[string]string{
		"TUNN_SSH":   strings.Join(cfg.SSH, " "),
		"TUNN_CACHE": cfg.CacheDir,
		"PATH":       os.Getenv("PATH"),
		// Marks a service-installed daemon: only it replaces itself when the
		// server publishes a newer client. A foreground `tunn connect` (debug
		// or ephemeral) has no marker and is left alone.
		"TUNN_DAEMON": "1",
	}
	args := daemonArgs(cfg, bin)
	home, err := userHomeDir()
	if err != nil {
		return "", err
	}
	reconnect := RelayHost(cfg.Server)
	switch goos {
	case "linux":
		return installSystemd(args, env, home, reconnect, log)
	case "darwin":
		return installLaunchd(args, env, home, cfg.CacheDir, reconnect, log)
	}
	return "", fmt.Errorf("the daemon is not supported on %s", goos)
}

func daemonArgs(cfg Config, bin string) []string {
	args := []string{bin, "node", "--server", cfg.Server}
	if cfg.Shell != "" {
		args = append(args, "--shell", cfg.Shell)
	}
	if cfg.NoRelay {
		args = append(args, "--no-relay")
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
	fmt.Fprintf(&b, "ExecStart=%s\nRestart=on-failure\nRestartSec=5\n", strings.Join(q, " "))
	// Exit 3 = refused by tunn.sh (revoked, replaced, room closed): stay down.
	b.WriteString("RestartPreventExitStatus=3\n\n[Install]\nWantedBy=default.target\n")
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

func installLaunchd(args []string, env map[string]string, home, cache, reconnect string, log io.Writer) (string, error) {
	dir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(dir, launchLabel+".plist")
	want := launchdPlist(args, env, cache)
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
func launchdPlist(args []string, env map[string]string, cache string) string {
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
	logPath := filepath.Join(cache, "tunn.log")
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
