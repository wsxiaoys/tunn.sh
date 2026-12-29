// Package usersvc renders and (un)installs the user-level service a tunn.sh
// binary runs under: a `systemd --user` unit on Linux and a launchd LaunchAgent
// on macOS. Both `tunn connect` (internal/node) and `tunn up` (cmd/tunn)
// install one, and they used to carry a private copy of every path, renderer
// and service-manager verb below.
//
// Everything a caller cannot do for itself is injected: the service-manager
// runner (so a test never invokes a real systemctl/launchctl) and, where the
// two callers genuinely differ, a policy knob (see Options). The package is
// stdlib-only.
package usersvc

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Runner runs a service-manager verb to completion and returns its combined
// output. Every operation that touches systemd/launchd takes one.
type Runner func(name string, args ...string) ([]byte, error)

// Spec describes the user service to install.
type Spec struct {
	// Description is the systemd unit's Description= string. launchd has no
	// equivalent and ignores it.
	Description string
	// UnitName names the systemd unit — <UnitName>.service under
	// ~/.config/systemd/user — and is the name every `systemctl --user` verb is
	// given.
	UnitName string
	// LaunchLabel is the launchd job's label: <LaunchLabel>.plist under
	// ~/Library/LaunchAgents, and the Label key inside that plist.
	LaunchLabel string
	// Argv is the service's command line (ExecStart / ProgramArguments).
	Argv []string
	// Env is the environment carried into the unit. Keys are emitted in sorted
	// order, so two installs from the same inputs render a byte-identical file
	// — the installs compare raw bytes to decide whether to touch a running
	// service.
	Env map[string]string
	// LogPath, when set, is where launchd sends the service's stdout and stderr
	// (StandardOutPath / StandardErrorPath). systemd inherits no log path from
	// it: the unit's output goes to the journal.
	LogPath string
	// AlwaysKeepAlive selects the unconditional restart policy — systemd
	// Restart=always, launchd KeepAlive=true — instead of the default
	// restart-on-failure (Restart=on-failure / KeepAlive{SuccessfulExit:false}),
	// which brings a crashed service back without relaunching one that exited
	// cleanly on purpose.
	AlwaysKeepAlive bool
	// KeepChildren, when true, configures the supervisor to kill only the main
	// service process on stop/restart (systemd KillMode=process, launchd
	// AbandonProcessGroup=true) so user muxers (rex, tmux, zellij, hc) and
	// background processes spawned via SSH survive node restarts. False by
	// default so the device service retains full process-group teardown.
	KeepChildren bool
	// System, when true on Windows, renders a system-level (boot-triggered)
	// Task Scheduler XML using <BootTrigger>, <LogonType>S4U</LogonType>, and
	// <RunLevel>HighestAvailable</RunLevel> under the user's SID/UserId. That
	// starts at boot without interactive logon, survives Sign out, stores no
	// password, and still runs as the user (reading %USERPROFILE%). Registering
	// an S4U + BootTrigger task requires an elevated token. When false (the
	// default), RenderSchtasksXML emits a session-level <LogonTrigger> +
	// InteractiveToken + LeastPrivilege task that any standard non-admin user
	// can register without UAC.
	System bool
}

// Options carries an install's injected side effects, plus the two policy
// choices the callers differ on.
type Options struct {
	// Run runs the service-manager verbs. Required.
	Run Runner
	// Log receives the operator-facing notes. nil discards them.
	Log io.Writer
	// KeepUnchanged leaves an already installed, byte-identical unit in place:
	// nothing is written and no service-manager verb runs. `tunn connect` sets
	// it, so the advertised re-install (`ssh tunn.sh connect | sh`) cannot cycle
	// a node that is serving the session running it. `tunn up` clears it:
	// re-running it is meant to rewrite the unit and re-assert the service
	// state.
	KeepUnchanged bool
	// ForceRestart overrides KeepUnchanged and restarts an already-installed
	// service even when the rendered unit file is byte-identical on disk (for
	// example, when the on-disk binary was replaced in place at the same path).
	// When Detach is set and a unit already existed, the restart runs through
	// the detached restart script (with Warn and RestartDelay) so it does not
	// sever a session served by the running daemon.
	ForceRestart bool
	// Detach, when set, takes over a *changed* install that already existed. The
	// service manager's own restart verb — never a signal, which an
	// on-failure unit reads as a clean exit and refuses to revive — has to run
	// after the installation that schedules it is gone (for `tunn connect` that
	// process lives inside the session the node serves), so it is handed to a
	// detached child. nil reloads a changed unit synchronously, exactly like a
	// first install.
	Detach func(script string) error
	// RestartDelay is how many seconds a detached restart waits before acting,
	// so the command that scheduled it can print its result and exit first.
	RestartDelay int
	// Warn, when set, is called just before a changed install's restart is
	// scheduled, so a caller can tell a `| sh` user their session is about to
	// drop.
	Warn func()
	// RefreshOnly turns an install into a refresh of an EXISTING unit: a changed
	// unit/plist is rewritten and the service manager is told to re-read it, but
	// the running service is never restarted, enabled or unloaded. The caller
	// (self-upgrade) is about to exec the new image itself, so a restart here would
	// tear the node down mid-upgrade. With no unit on disk there is nothing to
	// refresh and nothing is written — a node installed as a detached fallback must
	// not be handed a unit it never had. An unchanged unit is left alone.
	RefreshOnly bool
	// Refreshed, when non-nil, is called by a RefreshOnly install immediately after
	// it has rewritten a changed unit, with the path it wrote. It is not called for
	// an unchanged unit, or when there is no unit to refresh.
	Refreshed func(path string)
	// Ready, when non-nil, is polled after `schtasks /Run` succeeds until it
	// returns true or ReadyTimeout elapses. If the task never starts (for
	// example, an InteractiveToken task in Session-0 / headless SSH),
	// InstallSchtasks removes the non-starting task and returns
	// ErrTaskDidNotStart so the caller can fall back cleanly.
	Ready        func() bool
	ReadyTimeout time.Duration
	ReadyPoll    time.Duration
}

// log is the writer for operator-facing notes; never nil.
func (o Options) log() io.Writer {
	if o.Log == nil {
		return io.Discard
	}
	return o.Log
}

// UnitPath is the systemd user unit for unitName.
func UnitPath(home, unitName string) string {
	return filepath.Join(home, ".config", "systemd", "user", unitName+".service")
}

// PlistPath is the launchd LaunchAgent for label.
func PlistPath(home, label string) string {
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

// LaunchdDomain is this user's launchd GUI domain, "gui/<uid>". A plain SSH
// session with no GUI domain has none.
func LaunchdDomain() string { return fmt.Sprintf("gui/%d", os.Getuid()) }

// FileExists reports whether path names an existing file (or a symlink to one).
// The unit, plist and pid-file existence checks all need it.
func FileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// SystemdReachable probes whether `systemctl --user` can talk to a user manager.
// show-environment is a side-effect-free query: it fails ("Failed to connect to
// bus") where there is no user bus — an unprivileged container or sandbox — so
// no dead unit is ever written there.
func SystemdReachable(run Runner) bool {
	_, err := run("systemctl", "--user", "show-environment")
	return err == nil
}

// LaunchdReachable probes whether this user's launchd GUI domain is reachable.
// Over a plain SSH session it is not, and the caller falls through to its own
// detached fallback.
func LaunchdReachable(run Runner) bool {
	_, err := run("launchctl", "print", LaunchdDomain())
	return err == nil
}

// verb runs a service-manager verb and wraps a failure with the command and its
// output.
func verb(run Runner, name string, args ...string) error {
	out, err := run(name, args...)
	if err != nil {
		return fmt.Errorf("%s: %v: %s", strings.Join(append([]string{name}, args...), " "), err, out)
	}
	return nil
}

// sortedKeys returns m's keys in sorted order.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// shQuote single-quotes s for /bin/sh, so a detached restart script can carry
// the service manager's verb (and any path) verbatim.
func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }
