//go:build windows

package node

import (
	"os"
	"os/exec"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/env"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/winconsole"
)

// winExecExit is the exit hook used after spawning the replacement process or
// triggering Task Scheduler restart on Windows self-upgrade. Overridden in
// tests so they can assert restart behavior without terminating the test binary.
var winExecExit = os.Exit

// winExecStart starts the detached replacement process on Windows self-upgrade.
// Overridden in tests so they can inspect the constructed *exec.Cmd.
var winExecStart = func(cmd *exec.Cmd) error { return cmd.Start() }

// defaultExecSelf replaces the running Windows daemon after selfupdate has
// swapped tunn.exe via .old rename (Windows has no in-place exec(2)):
//   - If managed by Windows Task Scheduler (tunn-node.task.xml present),
//     triggers `schtasks /Run /TN tunn-node` and exits cleanly so Task
//     Scheduler launches the new binary.
//   - Otherwise (detached / foreground / Task Scheduler unreachable), spawns
//     the replacement tunn.exe detached (CREATE_NEW_PROCESS_GROUP |
//     DETACHED_PROCESS) with the same args and environment (ensuring --log
//     points to daemon.log when stateDir is set) and exits cleanly so the
//     replacement acquires the daemon.pid lock on its retry cadence.
func defaultExecSelf(argv0 string, argv []string, envv []string) error {
	stateDir := envLookup(envv, "TUNN_STATE")
	if stateDir == "" {
		stateDir = env.StateDir()
	}
	if stateDir != "" && usersvc.FileExists(usersvc.TaskXMLPath(stateDir, windowsTaskName)) {
		if _, err := runService("schtasks", "/Run", "/TN", windowsTaskName); err == nil {
			winExecExit(0)
			return nil
		}
	}

	var args []string
	if len(argv) > 1 {
		args = append(args, argv[1:]...)
	}
	if stateDir != "" && !hasLogFlag(args) {
		args = append(args, "--log", daemonLogPath(stateDir))
	}
	cmd := exec.Command(argv0, args...)
	cmd.Env = envv
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: windows.CREATE_NEW_PROCESS_GROUP | windows.DETACHED_PROCESS,
	}
	winconsole.HideWindow(cmd)
	if err := winExecStart(cmd); err != nil {
		return err
	}
	winExecExit(0)
	return nil
}

func hasLogFlag(args []string) bool {
	for _, a := range args {
		if a == "--log" || a == "-log" || strings.HasPrefix(a, "--log=") || strings.HasPrefix(a, "-log=") {
			return true
		}
	}
	return false
}

func envLookup(envv []string, key string) string {
	for _, kv := range envv {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}
