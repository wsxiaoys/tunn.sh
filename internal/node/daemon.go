package node

import (
	"fmt"
	"html"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	unitName    = "tunn"
	launchLabel = "sh.tunn.client"
)

// InstallDaemon installs and starts a user-level autostart unit (systemd
// --user on Linux, launchd on macOS) running `<bin> node --server …
// [--shell …]` with the current TUNN_SSH / TUNN_CACHE / PATH. `node` is the
// foreground verb: unlike `connect` (which installs the unit and exits), it
// runs the node loop directly, so the unit's ExecStart / ProgramArguments
// need no extra flag to keep it in the foreground of the service manager.
func InstallDaemon(cfg Config, bin string) (string, error) {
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
	switch runtime.GOOS {
	case "linux":
		return installSystemd(args, env)
	case "darwin":
		return installLaunchd(args, env, cfg.CacheDir)
	}
	return "", fmt.Errorf("the daemon is not supported on %s", runtime.GOOS)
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

func installSystemd(args []string, env map[string]string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, ".config", "systemd", "user")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString("[Unit]\nDescription=tunn (tunn.sh node)\nAfter=network-online.target\n\n[Service]\n")
	for k, v := range env {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(k+"="+v))
	}
	q := make([]string, len(args))
	for i, a := range args {
		q[i] = systemdQuote(a)
	}
	fmt.Fprintf(&b, "ExecStart=%s\nRestart=on-failure\nRestartSec=5\n", strings.Join(q, " "))
	// Exit 3 = refused by tunn.sh (revoked, replaced, room closed): stay down.
	b.WriteString("RestartPreventExitStatus=3\n\n[Install]\nWantedBy=default.target\n")
	path := filepath.Join(dir, unitName+".service")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	for _, c := range [][]string{
		{"systemctl", "--user", "daemon-reload"},
		{"systemctl", "--user", "enable", "--now", unitName},
		{"systemctl", "--user", "restart", unitName},
	} {
		if out, err := exec.Command(c[0], c[1:]...).CombinedOutput(); err != nil {
			return path, fmt.Errorf("%s: %v: %s", strings.Join(c, " "), err, out)
		}
	}
	return path, nil
}

// systemdQuote double-quotes s for a unit file, escaping systemd's own
// specifiers ("%") and variable expansion ("$") so values such as a --shell
// command reach the process verbatim.
func systemdQuote(s string) string {
	q := fmt.Sprintf("%q", s)
	q = strings.ReplaceAll(q, "%", "%%")
	return strings.ReplaceAll(q, "$", "$$")
}

func installLaunchd(args []string, env map[string]string, cache string) (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(home, "Library", "LaunchAgents")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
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
	for k, v := range env {
		b.WriteString("    <key>" + x(k) + "</key><string>" + x(v) + "</string>\n")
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
	path := filepath.Join(dir, launchLabel+".plist")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	domain := fmt.Sprintf("gui/%d", os.Getuid())
	// bootout legitimately fails with "not found" on a first install, and the
	// bootstrap below recreates the job regardless, so its error is not fatal.
	_ = exec.Command("launchctl", "bootout", domain+"/"+launchLabel).Run()
	// bootout returns before the old agent is gone; bootstrapping meanwhile
	// fails with error 5 (and leaves no agent at all). Retry for a while.
	var out []byte
	for try := 0; ; try++ {
		if out, err = exec.Command("launchctl", "bootstrap", domain, path).CombinedOutput(); err == nil {
			break
		}
		if try == 20 {
			return path, fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
		}
		time.Sleep(250 * time.Millisecond)
	}
	// bootstrap only registers the job; when an old instance is still running
	// (the upgrade case) launchd keeps it, so it never picks up the replaced
	// $cache/tunn and the daemon stays on the old build. kickstart -k kills
	// that process and starts a fresh one from the rewritten plist.
	if out, err = exec.Command("launchctl", "kickstart", "-k", domain+"/"+launchLabel).CombinedOutput(); err != nil {
		return path, fmt.Errorf("launchctl kickstart: %v: %s", err, out)
	}
	return path, nil
}
