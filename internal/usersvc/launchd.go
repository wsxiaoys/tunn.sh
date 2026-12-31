package usersvc

import (
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// launchdRetry is how long loadLaunchd waits between bootstrap attempts:
// `launchctl bootout` returns before the old job is actually gone, and a
// bootstrap in that window fails with error 5 and leaves no agent at all.
// A var so tests do not sleep.
var launchdRetry = 250 * time.Millisecond

// RenderLaunchd renders spec's launchd LaunchAgent plist. Environment keys are
// emitted in sorted order, so an unchanged install reproduces the file byte for
// byte.
func RenderLaunchd(spec Spec) string {
	x := html.EscapeString
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0"><dict>
  <key>Label</key><string>` + x(spec.LaunchLabel) + `</string>
  <key>ProgramArguments</key><array>
`)
	for _, a := range spec.Argv {
		b.WriteString("    <string>" + x(a) + "</string>\n")
	}
	b.WriteString("  </array>\n  <key>EnvironmentVariables</key><dict>\n")
	for _, k := range sortedKeys(spec.Env) {
		b.WriteString("    <key>" + x(k) + "</key><string>" + x(spec.Env[k]) + "</string>\n")
	}
	// KeepAlive{SuccessfulExit: false} is launchd's Restart=on-failure: the
	// agent comes back when it dies, and stays down when it exits cleanly
	// because there was nothing left to do.
	keepAlive := "<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>"
	if spec.AlwaysKeepAlive {
		keepAlive = "<key>KeepAlive</key><true/>"
	}
	b.WriteString("  </dict>\n" +
		"  <key>RunAtLoad</key><true/>\n" +
		"  " + keepAlive + "\n" +
		"  <key>ThrottleInterval</key><integer>10</integer>\n")
	if spec.KeepChildren {
		b.WriteString("  <key>AbandonProcessGroup</key><true/>\n")
	}
	b.WriteString("  <key>StandardOutPath</key><string>" + x(spec.LogPath) + "</string>\n" +
		"  <key>StandardErrorPath</key><string>" + x(spec.LogPath) + "</string>\n" +
		"</dict></plist>\n")
	return b.String()
}

// InstallLaunchd writes spec's plist to PlistPath(home, spec.LaunchLabel) and
// loads it, returning the path it wrote. Its policy — when a changed plist is
// handed to a detached child, when an unchanged one is left alone — is the
// same as InstallSystemd's; see Options.
func InstallLaunchd(home string, spec Spec, opt Options) (string, error) {
	path := PlistPath(home, spec.LaunchLabel)
	if opt.RefreshOnly {
		return refreshLaunchd(path, spec, opt)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	want := RenderLaunchd(spec)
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
	if existed && (changed || opt.ForceRestart) && opt.Detach != nil {
		if opt.Warn != nil {
			opt.Warn()
		}
		return path, opt.Detach(restartLaunchdScript(spec.LaunchLabel, path, opt.RestartDelay))
	}
	if err := loadLaunchd(opt.Run, spec.LaunchLabel, path); err != nil {
		if !existed {
			_ = os.Remove(path)
		}
		return path, err
	}
	return path, nil
}

// refreshLaunchd rewrites a changed plist and re-registers the job through a
// detached child. launchd keeps a loaded job's ProgramArguments from bootstrap
// time and does not re-read the plist when it restarts a crashed job, so a
// file-only refresh would leave the loaded job naming the old argv and the next
// crash would restart the node into it: the job has to be re-registered
// (bootout + bootstrap + kickstart, the shell twin of loadLaunchd) for the
// rewritten argv to take effect. Never does that synchronously — booting the
// job out from inside it would kill this process before it can exec. With no
// plist on disk nothing is written.
func refreshLaunchd(path string, spec Spec, opt Options) (string, error) {
	prev, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return path, nil
		}
		return "", err
	}
	want := RenderLaunchd(spec)
	if string(prev) == want {
		return path, nil
	}
	if err := os.WriteFile(path, []byte(want), 0o644); err != nil {
		return "", err
	}
	if opt.Refreshed != nil {
		opt.Refreshed(path)
	}
	if opt.Detach == nil {
		return path, nil
	}
	return path, opt.Detach(restartLaunchdScript(spec.LaunchLabel, path, opt.RestartDelay))
}

// loadLaunchd replaces the agent's loaded job with path's plist: bootout the
// old job (legitimately "not found" on a first install, hence the ignored
// error), then bootstrap the new plist, retrying while launchd reports the old
// job is still going away.
func loadLaunchd(run Runner, label, path string) error {
	domain := LaunchdDomain()
	_, _ = run("launchctl", "bootout", domain+"/"+label)
	for try := 0; ; try++ {
		err := verb(run, "launchctl", "bootstrap", domain, path)
		if err == nil {
			return nil
		}
		if try == 20 {
			return err
		}
		time.Sleep(launchdRetry)
	}
}

// restartLaunchdScript is the detached shell line that reloads a changed plist
// and restarts the agent: bootout unloads the old job (stopping the running
// daemon), bootstrap re-registers the new plist, and kickstart -k brings the
// agent back on it. It is the shell twin of loadLaunchd, with the same bounded
// bootstrap retry, and runs after the delay so the command that scheduled it
// returns first.
func restartLaunchdScript(label, path string, delaySeconds int) string {
	domain := LaunchdDomain()
	job := shQuote(domain + "/" + label)
	return fmt.Sprintf(`sleep %d
launchctl bootout %s 2>/dev/null || true
n=0
while ! launchctl bootstrap %s %s; do
  n=$((n + 1))
  [ "$n" -ge 20 ] && break
  sleep 0.25
done
launchctl kickstart -k %s
`, delaySeconds, job, shQuote(domain), shQuote(path), job)
}

// UninstallLaunchd boots out and removes label's agent, returning the actions
// it took for the caller to report. It is idempotent: with no plist on disk it
// returns no actions and a nil error.
func UninstallLaunchd(home, label string, run Runner) ([]string, error) {
	return uninstallLaunchd(home, label, run, true)
}

// UninstallLaunchdNoStop removes label's LaunchAgent plist without calling
// `launchctl bootout` synchronously (which would SIGTERM the running agent
// before graceful shutdown completes). Combined with a clean exit(0) under
// KeepAlive{SuccessfulExit: false}, launchd will not restart the agent or load
// it on the next login/reboot.
func UninstallLaunchdNoStop(home, label string, run Runner) ([]string, error) {
	return uninstallLaunchd(home, label, run, false)
}

func uninstallLaunchd(home, label string, run Runner, bootout bool) ([]string, error) {
	path := PlistPath(home, label)
	if !FileExists(path) {
		return nil, nil
	}
	var actions []string
	if bootout && LaunchdReachable(run) {
		job := LaunchdDomain() + "/" + label
		if err := verb(run, "launchctl", "bootout", job); err != nil {
			// When the job is already unloaded from the GUI domain (e.g.
			// disabled in System Settings or previously booted out),
			// `launchctl bootout` exits non-zero (exit 3 / 113). Probe
			// whether the job is still loaded; if not, proceed to remove the
			// plist without recording a bootout action.
			if _, perr := run("launchctl", "print", job); perr == nil {
				return actions, err
			}
		} else {
			actions = append(actions, "booted out "+job)
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return actions, err
	}
	actions = append(actions, "removed "+path)
	return actions, nil
}
