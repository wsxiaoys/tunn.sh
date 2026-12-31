//go:build windows

package node

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"sync"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/env"
	"tunn.sh/internal/usersvc"
)

// winExecExit is the exit hook used after spawning the replacement process or
// triggering Task Scheduler restart on Windows self-upgrade. Overridden in
// tests so they can assert restart behavior without terminating the test binary.
var winExecExit = os.Exit

// winExecStart starts the detached replacement process on Windows self-upgrade.
// Overridden in tests so they can inspect the constructed *exec.Cmd.
var winExecStart = func(cmd *exec.Cmd) error { return cmd.Start() }

var (
	upgradeJobDisarmMu sync.Mutex
	upgradeJobDisarmFn func()
)

// SetUpgradeJobDisarm registers a process-level callback invoked only if
// spawning a detached self-upgrade replacement with CREATE_BREAKAWAY_FROM_JOB
// fails with ERROR_ACCESS_DENIED (strict outer host Job Object). The callback
// clears JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE on the daemon's own Job Object
// (after managed children have already been reaped) before retrying without
// CREATE_BREAKAWAY_FROM_JOB.
func SetUpgradeJobDisarm(fn func()) {
	upgradeJobDisarmMu.Lock()
	upgradeJobDisarmFn = fn
	upgradeJobDisarmMu.Unlock()
}

func disarmUpgradeJob() {
	upgradeJobDisarmMu.Lock()
	fn := upgradeJobDisarmFn
	upgradeJobDisarmMu.Unlock()
	if fn != nil {
		fn()
	}
}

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
//     spawns the replacement tunn.exe detached
//     (CREATE_NEW_PROCESS_GROUP | DETACHED_PROCESS) with the same args and
//     environment (ensuring --log points to daemon.log when stateDir is set)
//     and exits cleanly so the replacement acquires the daemon.pid lock.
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
	cmd.SysProcAttr.CreationFlags |= windows.CREATE_BREAKAWAY_FROM_JOB
	if err := winExecStart(cmd); err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
			// An outer host/CI Job Object forbids breakaway. Disarm our own
			// kill-on-close Job Object (managed children have already been
			// reaped) so os.Exit(0) does not terminate the replacement, then
			// retry once without CREATE_BREAKAWAY_FROM_JOB.
			disarmUpgradeJob()
			fallback := detachedDaemonCmd(argv0, args, envv)
			if ferr := winExecStart(fallback); ferr != nil {
				reacquireHeldDaemonLock(releasedLock)
				return ferr
			}
		} else {
			reacquireHeldDaemonLock(releasedLock)
			return err
		}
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
