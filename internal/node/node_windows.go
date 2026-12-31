//go:build windows

package node

import (
	"fmt"
	"os"
	"os/exec"
	"strings"

	"tunn.sh/internal/env"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/winjob"
)

// winExecExit is the exit hook used after spawning the replacement process or
// triggering Task Scheduler restart on Windows self-upgrade. Overridden in
// tests so they can assert restart behavior without terminating the test binary.
var winExecExit = os.Exit

// winExecStart starts the detached replacement process on Windows self-upgrade.
// Overridden in tests so they can inspect the constructed *exec.Cmd.
var winExecStart = func(cmd *exec.Cmd) error { return cmd.Start() }

// winAllowChildBreakaway temporarily enables JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
// on the process-lifetime Job Object (when attached) right before spawning a
// detached self-upgrade replacement daemon so closing the Job Object on exit
// does not terminate the replacement process. Overridden in tests.
var winAllowChildBreakaway = winjob.AllowChildBreakaway

// defaultExecSelf replaces the running Windows daemon after selfupdate has
// swapped tunn.exe via .old rename (Windows has no in-place exec(2)):
//   - If managed by Windows Task Scheduler (tunn-node.task.xml present),
//     releases our daemon.pid lock, triggers `schtasks /Run /TN tunn-node`,
//     and polls isDaemonRunning for a bounded window. If the scheduled task
//     actually starts (S4U or logged-in desktop), exits cleanly. If it does
//     not come up (e.g. InteractiveToken task while logged out / Session-0),
//     falls through to detached spawn so an online upgrade never orphans or
//     kills the node.
//   - Otherwise (detached / Task Scheduler unreachable / non-starting task),
//     temporarily enables JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK on our own
//     process Job Object (if attached), spawns the replacement tunn.exe
//     detached (CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS, never
//     CREATE_BREAKAWAY_FROM_JOB) with the same args and environment (ensuring
//     --log points to daemon.log when stateDir is set), restores
//     JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE, and exits cleanly so the replacement
//     survives Job Object teardown and acquires the daemon.pid lock.
func defaultExecSelf(argv0 string, argv []string, envv []string) error {
	stateDir := envLookup(envv, "TUNN_STATE")
	if stateDir == "" {
		stateDir = env.StateDir()
	}
	var releasedLock *daemonLock
	if stateDir != "" && usersvc.FileExists(usersvc.TaskXMLPath(stateDir, windowsTaskName)) {
		releasedLock = releaseHeldDaemonLock(stateDir)
		if _, err := runService("schtasks", "/Run", "/TN", windowsTaskName); err == nil {
			if waitForDaemonStart(stateDir, schtasksStartupWait, schtasksStartupPoll, true) {
				winExecExit(0)
				return nil
			}
		}
	}

	var args []string
	if len(argv) > 1 {
		args = append(args, argv[1:]...)
	}
	if stateDir != "" && !hasLogFlag(args) {
		args = append(args, "--log", daemonLogPath(stateDir))
	}
	cmd := detachedDaemonCmd(argv0, args, envv)
	restoreJob, err := winAllowChildBreakaway()
	if err != nil {
		reacquireHeldDaemonLock(releasedLock)
		return fmt.Errorf("allow child breakaway from job object: %w", err)
	}
	if err := winExecStart(cmd); err != nil {
		if restoreJob != nil {
			_ = restoreJob()
		}
		reacquireHeldDaemonLock(releasedLock)
		return err
	}
	if restoreJob != nil {
		_ = restoreJob()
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
