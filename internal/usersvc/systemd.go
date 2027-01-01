package usersvc

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// RenderSystemd renders spec's systemd user unit. Environment keys are emitted
// in sorted order so two installs from the same inputs produce a byte-identical
// unit — the install compares raw bytes to decide whether a running service has
// to be restarted.
func RenderSystemd(spec Spec) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=%s\nAfter=network-online.target\n\n[Service]\n", spec.Description)
	for _, k := range sortedKeys(spec.Env) {
		fmt.Fprintf(&b, "Environment=%s\n", systemdQuote(k+"="+spec.Env[k]))
	}
	q := make([]string, len(spec.Argv))
	for i, a := range spec.Argv {
		q[i] = systemdQuote(a)
	}
	// Restart=on-failure is the whole "keep the service up" policy: a daemon
	// that dies comes back, while a clean exit is left alone because the
	// service decided there was nothing left to do. No
	// RestartPreventExitStatus is needed for that, and launchd has no
	// equivalent of it: KeepAlive{SuccessfulExit: false} reads the same way.
	restart := "on-failure"
	if spec.AlwaysKeepAlive {
		restart = "always"
	}
	fmt.Fprintf(&b, "ExecStart=%s\nRestart=%s\nRestartSec=5\n", strings.Join(q, " "), restart)
	if spec.KeepChildren {
		b.WriteString("KillMode=process\n")
	}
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

// InstallSystemd writes spec's unit to UnitPath(home, spec.UnitName) and brings
// it up, returning the path it wrote.
//
// A first install — no unit on disk — is loaded synchronously with
// `daemon-reload` + `enable --now`: nothing is running yet, so it cannot take
// the installing session with it. An existing unit whose bytes differ is
// rewritten; how the change reaches the running service then depends on
// Options: with a Detach hook the service manager's own restart verb is
// scheduled in a detached child (Warn is called first), otherwise it is
// reloaded like a first install. An existing, byte-identical unit is left
// entirely alone — no write, no verb — when KeepUnchanged is set.
func InstallSystemd(home string, spec Spec, opt Options) (string, error) {
	path := UnitPath(home, spec.UnitName)
	if opt.RefreshOnly {
		return refreshSystemd(path, spec, opt)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	want := RenderSystemd(spec)
	prev, rerr := os.ReadFile(path)
	existed := rerr == nil
	changed := !existed || string(prev) != want
	if opt.KeepUnchanged && !changed && !opt.ForceRestart {
		fmt.Fprintln(opt.log(), "tunn.sh: unit unchanged; not restarting")
		return path, nil
	}
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		return "", err
	}
	if err := verb(opt.Run, "systemctl", "--user", "daemon-reload"); err != nil {
		return path, err
	}
	if existed && (changed || opt.ForceRestart) && opt.Detach != nil {
		if opt.Warn != nil {
			opt.Warn()
		}
		return path, opt.Detach(restartSystemdScript(spec.UnitName, opt.RestartDelay))
	}
	if existed && opt.ForceRestart {
		if err := verb(opt.Run, "systemctl", "--user", "enable", spec.UnitName); err != nil {
			return path, err
		}
		return path, verb(opt.Run, "systemctl", "--user", "restart", spec.UnitName)
	}
	return path, verb(opt.Run, "systemctl", "--user", "enable", "--now", spec.UnitName)
}

// refreshSystemd rewrites an existing unit whose bytes differ, then reloads the
// systemd user manager so the rewritten ExecStart is what a later (re)start
// uses. It never enables, starts or restarts the service, and with no unit on
// disk it writes nothing.
//
// When TUNN_DIRECT_PORT is injected externally (for example via
// /etc/environment.d/ or a systemd drop-in), the existing unit file contains
// neither TUNN_DIRECT_PORT= nor --direct-port; refreshSystemd omits
// TUNN_DIRECT_PORT from the rendered unit so self-upgrade does not bake an
// externally managed port into the unit file, while preserving it for units
// that already declare TUNN_DIRECT_PORT= or --direct-port.
func refreshSystemd(path string, spec Spec, opt Options) (string, error) {
	prev, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return path, nil
		}
		return "", err
	}
	if _, hasDirectPort := spec.Env["TUNN_DIRECT_PORT"]; hasDirectPort {
		prevText := string(prev)
		if !strings.Contains(prevText, "TUNN_DIRECT_PORT=") && !strings.Contains(prevText, "--direct-port") {
			env := make(map[string]string, len(spec.Env)-1)
			for k, v := range spec.Env {
				if k != "TUNN_DIRECT_PORT" {
					env[k] = v
				}
			}
			spec.Env = env
		}
	}
	want := RenderSystemd(spec)
	if string(prev) == want {
		return path, nil
	}
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		return "", err
	}
	if opt.Refreshed != nil {
		opt.Refreshed(path)
	}
	if err := verb(opt.Run, "systemctl", "--user", "daemon-reload"); err != nil {
		return path, err
	}
	return path, nil
}

// restartSystemdScript is the detached shell line that restarts a changed unit
// after the delay: the service manager's own restart verb, never a raw kill —
// systemd reads a kill as a clean exit and, with Restart=on-failure, would
// refuse to revive the service.
func restartSystemdScript(unitName string, delaySeconds int) string {
	words := []string{"systemctl", "--user", "restart", unitName}
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = shQuote(w)
	}
	return fmt.Sprintf("sleep %d; %s", delaySeconds, strings.Join(q, " "))
}

// UninstallSystemd disables, stops and removes unitName's unit, returning the
// actions it took for the caller to report. It is idempotent: with no unit on
// disk it returns no actions and a nil error. A unit present on a host where
// `systemctl --user` is unreachable — the container/sandbox case — is only
// removed: there is no user manager to disable it in.
func UninstallSystemd(home, unitName string, run Runner) ([]string, error) {
	return uninstallSystemd(home, unitName, run, true)
}

// UninstallSystemdNoStop disables autostart and removes unitName's unit file
// without passing `--now`, so a running service can tear down its own unit
// cleanly before exiting 0 instead of being SIGTERM'd mid-handler.
func UninstallSystemdNoStop(home, unitName string, run Runner) ([]string, error) {
	return uninstallSystemd(home, unitName, run, false)
}

func uninstallSystemd(home, unitName string, run Runner, stopNow bool) ([]string, error) {
	path := UnitPath(home, unitName)
	if !FileExists(path) {
		return nil, nil
	}
	var actions []string
	if SystemdReachable(run) {
		if stopNow {
			if err := verb(run, "systemctl", "--user", "disable", "--now", unitName); err != nil {
				return actions, err
			}
			actions = append(actions, "stopped and disabled "+unitName+".service")
		} else {
			if err := verb(run, "systemctl", "--user", "disable", unitName); err != nil {
				return actions, err
			}
			actions = append(actions, "disabled "+unitName+".service")
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return actions, err
	}
	actions = append(actions, "removed "+path)
	if SystemdReachable(run) {
		if err := verb(run, "systemctl", "--user", "daemon-reload"); err != nil {
			return actions, err
		}
		actions = append(actions, "reloaded the systemd user manager")
	}
	return actions, nil
}

// LingerState describes whether systemd-logind lingering is enabled for a user.
type LingerState int

const (
	LingerUnknown LingerState = iota
	LingerDisabled
	LingerEnabled
)

// ProbeLinger queries systemd-logind once for whether lingering is enabled for
// user. Any runner error, empty user, or unexpected output yields LingerUnknown
// so callers never act on an ambiguous probe.
func ProbeLinger(run Runner, user string) LingerState {
	if user == "" {
		return LingerUnknown
	}
	out, err := run("loginctl", "show-user", user, "-p", "Linger")
	if err != nil {
		return LingerUnknown
	}
	for _, line := range strings.Split(string(out), "\n") {
		switch strings.TrimSpace(line) {
		case "Linger=yes":
			return LingerEnabled
		case "Linger=no":
			return LingerDisabled
		}
	}
	return LingerUnknown
}

// EnableLinger asks systemd-logind to enable lingering for user without
// privilege escalation.
func EnableLinger(run Runner, user string) error {
	return verb(run, "loginctl", "enable-linger", user)
}

// EnsureLinger checks whether lingering is enabled for user and, when
// systemd-logind explicitly reports Linger=no, tries to enable it once. If
// enabling fails, it writes a single operator warning to log with the manual
// command and returns LingerDisabled.
func EnsureLinger(run Runner, log io.Writer, user string) LingerState {
	if user == "" {
		return LingerUnknown
	}
	st := ProbeLinger(run, user)
	if st != LingerDisabled {
		return st
	}
	if err := EnableLinger(run, user); err != nil {
		if log != nil {
			detail := strings.Join(strings.Fields(err.Error()), " ")
			fmt.Fprintf(log, "tunn.sh: systemd linger is not enabled for %s and could not be enabled automatically (%s); the node stops when you log out and will not start at boot until you run: sudo loginctl enable-linger %s\n", user, detail, user)
		}
		return LingerDisabled
	}
	return LingerEnabled
}
