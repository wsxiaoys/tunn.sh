package usersvc

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

// ErrTaskDidNotStart is returned by InstallSchtasks when `schtasks /Run`
// returned exit 0 asynchronously but opt.Ready never became true within the
// bounded poll window (e.g. an InteractiveToken task in Session-0 / headless
// SSH). The non-starting task and its XML file are removed before returning
// this error.
var ErrTaskDidNotStart = errors.New("scheduled task did not start")

// schtasksStopWait is how long InstallSchtasks waits after `schtasks /End`
// succeeds so the previous instance can exit and release its TCP port before
// the replacement task starts. A var so tests do not sleep.
var schtasksStopWait = 250 * time.Millisecond

// schtasksStartWait and schtasksStartPoll are the default bounded liveness poll
// window and interval used by InstallSchtasks when opt.Ready is set and
// ReadyTimeout / ReadyPoll are zero. Vars so tests can override them.
var (
	schtasksStartWait = 4 * time.Second
	schtasksStartPoll = 100 * time.Millisecond
)

// TaskXMLPath is the Task Scheduler XML file persisted in stateDir for
// taskName. Its presence lets `tunn web off` and status checks detect an
// installed Windows scheduled task without shelling out to schtasks.
func TaskXMLPath(stateDir, taskName string) string {
	return filepath.Join(stateDir, taskName+".task.xml")
}

// SchtasksReachable probes whether the Windows Task Scheduler CLI (schtasks)
// is available. `schtasks /?` is fast, locale-independent, and requires no
// administrative privileges.
func SchtasksReachable(run Runner) bool {
	_, err := run("schtasks", "/?")
	return err == nil
}

// RenderSchtasksXML renders a Task Scheduler 1.2 XML document for spec,
// encoded as UTF-16 LE with BOM (0xFF, 0xFE) as required by
// `schtasks /Create /XML`.
//
// userID should be the current user's SID (e.g. "S-1-5-21-...") or username.
// By default (spec.System == false), InteractiveToken + LeastPrivilege +
// LogonTrigger allows a standard non-admin user to register an ONLOGON task
// without elevation. When spec.System is true, BootTrigger + S4U +
// HighestAvailable registers a boot-level task under the user's SID that starts
// at boot without logon, survives Sign out, and stores no password (requires an
// elevated token).
func RenderSchtasksXML(spec Spec, userID string) []byte {
	x := html.EscapeString
	var cmd, args string
	if len(spec.Argv) > 0 {
		cmd = quoteWinCommand(spec.Argv[0])
	}
	if len(spec.Argv) > 1 {
		quoted := make([]string, len(spec.Argv)-1)
		for i, a := range spec.Argv[1:] {
			quoted[i] = quoteWinArg(a)
		}
		args = strings.Join(quoted, " ")
	}

	logonType := "InteractiveToken"
	runLevel := "LeastPrivilege"
	if spec.System {
		logonType = "S4U"
		runLevel = "HighestAvailable"
	}

	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-16"?>` + "\r\n")
	b.WriteString(`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">` + "\r\n")
	b.WriteString("  <RegistrationInfo>\r\n")
	b.WriteString("    <Description>" + x(spec.Description) + "</Description>\r\n")
	b.WriteString("  </RegistrationInfo>\r\n")
	b.WriteString("  <Triggers>\r\n")
	if spec.System {
		b.WriteString("    <BootTrigger>\r\n")
		b.WriteString("      <Enabled>true</Enabled>\r\n")
		b.WriteString("    </BootTrigger>\r\n")
	} else {
		b.WriteString("    <LogonTrigger>\r\n")
		b.WriteString("      <Enabled>true</Enabled>\r\n")
		b.WriteString("      <UserId>" + x(userID) + "</UserId>\r\n")
		b.WriteString("    </LogonTrigger>\r\n")
	}
	b.WriteString("  </Triggers>\r\n")
	b.WriteString("  <Principals>\r\n")
	b.WriteString("    <Principal id=\"Author\">\r\n")
	b.WriteString("      <UserId>" + x(userID) + "</UserId>\r\n")
	b.WriteString("      <LogonType>" + logonType + "</LogonType>\r\n")
	b.WriteString("      <RunLevel>" + runLevel + "</RunLevel>\r\n")
	b.WriteString("    </Principal>\r\n")
	b.WriteString("  </Principals>\r\n")
	b.WriteString("  <Settings>\r\n")
	b.WriteString("    <MultipleInstancesPolicy>StopExisting</MultipleInstancesPolicy>\r\n")
	b.WriteString("    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>\r\n")
	b.WriteString("    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>\r\n")
	b.WriteString("    <AllowHardTerminate>true</AllowHardTerminate>\r\n")
	b.WriteString("    <StartWhenAvailable>false</StartWhenAvailable>\r\n")
	b.WriteString("    <RunOnlyIfNetworkAvailable>false</RunOnlyIfNetworkAvailable>\r\n")
	b.WriteString("    <AllowStartOnDemand>true</AllowStartOnDemand>\r\n")
	b.WriteString("    <Enabled>true</Enabled>\r\n")
	b.WriteString("    <Hidden>true</Hidden>\r\n")
	b.WriteString("    <RunOnlyIfIdle>false</RunOnlyIfIdle>\r\n")
	b.WriteString("    <WakeToRun>false</WakeToRun>\r\n")
	b.WriteString("    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>\r\n")
	b.WriteString("    <Priority>7</Priority>\r\n")
	b.WriteString("    <RestartOnFailure>\r\n")
	b.WriteString("      <Interval>PT1M</Interval>\r\n")
	b.WriteString("      <Count>999</Count>\r\n")
	b.WriteString("    </RestartOnFailure>\r\n")
	b.WriteString("  </Settings>\r\n")
	b.WriteString("  <Actions Context=\"Author\">\r\n")
	b.WriteString("    <Exec>\r\n")
	b.WriteString("      <Command>" + x(cmd) + "</Command>\r\n")
	if args != "" {
		b.WriteString("      <Arguments>" + x(args) + "</Arguments>\r\n")
	}
	b.WriteString("    </Exec>\r\n")
	b.WriteString("  </Actions>\r\n")
	b.WriteString("</Task>\r\n")

	return encodeUTF16LEBOM(b.String())
}

// InstallSchtasks writes spec's Task Scheduler XML to
// TaskXMLPath(stateDir, spec.UnitName), registers or replaces the task via
// schtasks, and starts it immediately.
func InstallSchtasks(stateDir, userID string, spec Spec, opt Options) (string, error) {
	path := TaskXMLPath(stateDir, spec.UnitName)
	want := RenderSchtasksXML(spec, userID)
	prev, rerr := os.ReadFile(path)
	existed := rerr == nil
	changed := !existed || !bytes.Equal(prev, want)
	if opt.RefreshOnly {
		if !existed {
			return "", nil
		}
		if !changed {
			return path, nil
		}
		if err := os.WriteFile(path, want, 0o644); err != nil {
			return "", err
		}
		if err := verb(opt.Run, "schtasks", "/Create", "/TN", spec.UnitName, "/XML", path, "/F"); err != nil {
			return path, err
		}
		if opt.Refreshed != nil {
			opt.Refreshed(path)
		}
		return path, nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	if opt.KeepUnchanged && !changed && !opt.ForceRestart {
		fmt.Fprintln(opt.log(), "tunn.sh: unit unchanged; not restarting")
		return path, nil
	}
	if err := os.WriteFile(path, want, 0o644); err != nil {
		return "", err
	}
	// Best-effort stop any running instance before replacing and starting.
	// When /End succeeds, wait briefly for the old process to exit and release
	// its TCP port before launching the replacement.
	if _, err := opt.Run("schtasks", "/End", "/TN", spec.UnitName); err == nil && schtasksStopWait > 0 {
		time.Sleep(schtasksStopWait)
	}
	if err := verb(opt.Run, "schtasks", "/Create", "/TN", spec.UnitName, "/XML", path, "/F"); err != nil {
		if !existed {
			_ = os.Remove(path)
		}
		return path, err
	}
	if err := verb(opt.Run, "schtasks", "/Run", "/TN", spec.UnitName); err != nil {
		if !existed {
			_, _ = UninstallSchtasks(stateDir, spec.UnitName, opt.Run)
		}
		return path, err
	}
	if opt.Ready != nil {
		timeout := opt.ReadyTimeout
		if timeout <= 0 {
			timeout = schtasksStartWait
		}
		poll := opt.ReadyPoll
		if poll <= 0 {
			poll = schtasksStartPoll
		}
		deadline := time.Now().Add(timeout)
		ready := false
		for {
			if opt.Ready() {
				ready = true
				break
			}
			if !time.Now().Before(deadline) {
				break
			}
			time.Sleep(poll)
		}
		if !ready {
			_, _ = UninstallSchtasks(stateDir, spec.UnitName, opt.Run)
			return "", ErrTaskDidNotStart
		}
	}
	return path, nil
}

// UninstallSchtasks stops, deletes, and removes taskName's scheduled task and
// XML file, returning the actions it took for the caller to report. It is
// idempotent: with no XML file on disk it returns no actions and a nil error.
func UninstallSchtasks(stateDir, taskName string, run Runner) ([]string, error) {
	return uninstallSchtasks(stateDir, taskName, run, true)
}

// UninstallSchtasksNoStop deletes taskName's scheduled task and XML file
// without running `schtasks /End`, so a running task-managed daemon can remove
// its own autostart registration before exiting cleanly.
func UninstallSchtasksNoStop(stateDir, taskName string, run Runner) ([]string, error) {
	return uninstallSchtasks(stateDir, taskName, run, false)
}

func uninstallSchtasks(stateDir, taskName string, run Runner, endTask bool) ([]string, error) {
	path := TaskXMLPath(stateDir, taskName)
	if !FileExists(path) {
		return nil, nil
	}
	var actions []string
	if SchtasksReachable(run) {
		if _, qerr := run("schtasks", "/Query", "/TN", taskName); qerr == nil {
			if endTask {
				_, _ = run("schtasks", "/End", "/TN", taskName)
			}
			if err := verb(run, "schtasks", "/Delete", "/TN", taskName, "/F"); err != nil {
				return actions, err
			}
			actions = append(actions, "deleted scheduled task "+taskName)
		}
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return actions, err
	}
	actions = append(actions, "removed "+path)
	return actions, nil
}

// quoteWinCommand wraps a Task Scheduler <Command> executable path in double
// quotes if it contains whitespace.
func quoteWinCommand(s string) string {
	if s == "" || !strings.ContainsAny(s, " \t") {
		return s
	}
	return `"` + s + `"`
}

// quoteWinArg quotes a single argument for Windows CommandLineToArgvW parsing
// (matching Go's syscall.EscapeArg).
func quoteWinArg(s string) string {
	if s == "" {
		return `""`
	}
	if !strings.ContainsAny(s, " \t\n\v\"") {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	slashes := 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			slashes++
		case '"':
			for j := 0; j < slashes*2+1; j++ {
				b.WriteByte('\\')
			}
			b.WriteByte('"')
			slashes = 0
		default:
			for j := 0; j < slashes; j++ {
				b.WriteByte('\\')
			}
			slashes = 0
			b.WriteByte(s[i])
		}
	}
	for j := 0; j < slashes*2; j++ {
		b.WriteByte('\\')
	}
	b.WriteByte('"')
	return b.String()
}

// encodeUTF16LEBOM encodes s as UTF-16 LE with a leading BOM (0xFF, 0xFE).
func encodeUTF16LEBOM(s string) []byte {
	u := utf16.Encode([]rune(s))
	out := make([]byte, 2+len(u)*2)
	out[0] = 0xFF
	out[1] = 0xFE
	for i, v := range u {
		binary.LittleEndian.PutUint16(out[2+i*2:], v)
	}
	return out
}
