package cli

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"tunn.sh/internal/env"
	"tunn.sh/internal/winconsole"
)

// runtimeDir is the per-user runtime directory for ephemeral sockets and locks
// (the ControlMaster socket and the signal proxy's Unix socket). It delegates
// to env.RuntimeDir: TUNN_RUNTIME, then $XDG_RUNTIME_DIR/tunn.sh when that
// variable is non-empty and absolute, otherwise /tmp/tunn-<uid> (or
// <os.TempDir()>/tunn on Windows). It is not created here; ensureRuntimeDir
// does that, 0700.
func runtimeDir() string {
	return env.RuntimeDir()
}

// ensureRuntimeDir creates runtimeDir() 0700 and returns it. A per-user 0700
// directory keeps the ControlMaster socket and the signal socket private.
func ensureRuntimeDir() (string, error) {
	dir := runtimeDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// ControlSocketPath is the shared ControlMaster socket path pattern (ssh's
// %C), under runtimeDir(). DialRelay uses it so interactive `ssh -W` relay
// fallbacks can reuse a short-lived OpenSSH ControlMaster socket.
func ControlSocketPath() string {
	dir, err := ensureRuntimeDir()
	if err != nil {
		// Fall back to a best-effort join: ssh will report a real error if the
		// directory is unusable, and a dial must not fail on the control path.
		dir = runtimeDir()
	}
	return filepath.Join(dir, "%C")
}

// SpawnSyncWithSSH starts `tunn _sync` in its own session (detached), so it
// survives the caller closing this ProxyCommand and never blocks or writes to
// the caller's stdout/stderr — this process is OpenSSH's byte pipe.
// `tunn _sync` connects in-process via DialRelaySSH to refresh the client, the
// ssh config block and the room skill, forwarding sshCmd via repeatable
// `--ssh-arg` flags so the detached child authenticates with the caller's
// resolved `Host *.tunn` identity instead of falling back to `Host <relay>`.
// Best effort: any failure is silent. TUNN_SYNC=false disables it.
func SpawnSyncWithSSH(relay, cacheDir, stateDir string, sshCmd []string) {
	if !env.Bool("TUNN_SYNC", true) {
		return
	}
	exe, err := os.Executable()
	if err != nil {
		return
	}
	// Only the tunn client binary understands the `sync` subcommand; a test
	// binary (or any other host) must not be re-run with it.
	if base := filepath.Base(exe); base != "tunn" && !strings.EqualFold(base, "tunn.exe") {
		return
	}
	devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
	if err != nil {
		return
	}
	cmd, err := startDetached(func() *exec.Cmd {
		cmd := syncCmdWithSSH(exe, relay, cacheDir, stateDir, sshCmd)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
		return cmd
	})
	if err != nil {
		_ = devnull.Close()
		return
	}
	go func() {
		_ = cmd.Wait() // reap the detached child
		_ = devnull.Close()
	}()
}

func syncCmdWithSSH(exe, relay, cacheDir, stateDir string, sshCmd []string) *exec.Cmd {
	args := []string{"_sync", "--relay", relay, "--cache", cacheDir, "--state", stateDir}
	for _, tok := range sshCmd {
		args = append(args, "--ssh-arg", tok)
	}
	cmd := exec.Command(exe, args...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	return cmd
}
