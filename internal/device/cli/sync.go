package cli

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"

	"tunn.sh/internal/env"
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
// %C), under runtimeDir(). `tunn _sync` reuses it so its background ssh reuses
// the dial agent's warm master instead of opening a new handshake.
func ControlSocketPath() string {
	dir, err := ensureRuntimeDir()
	if err != nil {
		// Fall back to a best-effort join: ssh will report a real error if the
		// directory is unusable, and a dial must not fail on the control path.
		dir = runtimeDir()
	}
	return filepath.Join(dir, "%C")
}

func splitRelayHostPort(relay string) (host, port string) {
	if h, p, err := net.SplitHostPort(relay); err == nil {
		return h, p
	}
	return relay, ""
}

// ControlMasterArgs returns OpenSSH base arguments for running a
// non-interactive command against relay over the shared warm ControlMaster on
// Unix (-T, ConnectTimeout=5, ControlMaster=auto, ControlPath=ControlSocketPath(),
// ControlPersist=300, BatchMode=yes, and -p <port> for non-22 ports). On
// Windows, Win32-OpenSSH does not support ControlMaster, so those flags are
// omitted. Callers append <host> and their remote command arguments.
func ControlMasterArgs(relay string) []string {
	return ControlMasterArgsFor(runtime.GOOS, relay)
}

// ControlMasterArgsFor is like ControlMasterArgs with an explicit target GOOS
// so cross-platform callers and unit tests can build platform-specific argv.
func ControlMasterArgsFor(goos, relay string) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
	}
	if goos != "windows" {
		args = append(args,
			"-o", "ControlMaster=auto",
			"-o", "ControlPath="+ControlSocketPath(),
			"-o", "ControlPersist=300",
		)
	}
	args = append(args, "-o", "BatchMode=yes")
	if _, port := splitRelayHostPort(relay); port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	return args
}

// SpawnSync starts `tunn _sync` in its own session (detached), so it survives
// the caller closing this ProxyCommand and never blocks or writes to the
// caller's stdout/stderr — this process is OpenSSH's byte pipe. It reuses the
// warm relay ControlMaster to refresh the client, the ssh config block and the
// room skill. Best effort: any failure is silent. TUNN_SYNC=false disables it.
func SpawnSync(relay, cacheDir, stateDir string) {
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
	cmd := syncCmd(exe, relay, cacheDir, stateDir)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, devnull, devnull
	detachChild(cmd)
	if err := cmd.Start(); err != nil {
		devnull.Close()
		return
	}
	go func() {
		_ = cmd.Wait() // reap the detached child
		devnull.Close()
	}()
}

func syncCmd(exe, relay, cacheDir, stateDir string) *exec.Cmd {
	cmd := exec.Command(exe, "_sync", "--relay", relay, "--cache", cacheDir, "--state", stateDir)
	cmd.Env = env.SubprocessEnv()
	return cmd
}
