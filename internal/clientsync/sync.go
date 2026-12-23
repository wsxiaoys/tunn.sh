// Package clientsync implements `tunn _sync`: the caller-side background
// refresh that `tunn dial` spawns once a punch succeeds. Over the relay's warm
// ControlMaster it asks `ssh <relay> sync <os>/<arch>` what the current client
// build and room ID are, then refreshes the client binary at $cache/tunn,
// the managed ~/.ssh/config block and the locally rendered agent skill. It is
// entirely best-effort and never blocks or writes to the caller; a non-blocking
// flock, a cooldown stamp and a failure backoff keep it cheap.
package clientsync

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/winconsole"
)

// syncSuccess is the cooldown after a successful refresh. Failures back off
// 15m → 1h → 6h (see syncInterval).
const syncSuccess = 6 * time.Hour

// Config configures one `tunn _sync` run.
type Config struct {
	Relay    string   // relay ssh host (or host:port): "tunn.sh"
	CacheDir string   // cache dir (binary); "" derives from TUNN_CACHE / ~/.cache/tunn.sh
	StateDir string   // state dir (sync lock + stamp); "" derives from TUNN_STATE / ~/.local/state/tunn.sh
	DataDir  string   // data dir (prefs.json); "" derives from TUNN_DATA / ~/.local/share/tunn.sh
	SSH      []string // ssh command prefix (TUNN_SSH), default ["ssh"]
	Log      io.Writer
	Now      func() time.Time // test seam; nil = time.Now
}

// execPath is os.Executable, a seam so tests can stand in an eligible binary.
var execPath = os.Executable

// Run refreshes the client binary, the managed ssh config block and the
// room's agent skill from the relay. It returns nil when there is nothing to
// do (another sync holds the lock, or the cooldown has not elapsed); every
// failure writes a failure stamp and returns the wrapped error. It never
// panics.
func Run(ctx context.Context, cfg Config) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	dataDir := cfg.DataDir
	if dataDir == "" {
		dataDir = env.DataDir()
	}
	p, _ := prefs.Load(dataDir)
	if !p.Skill && !p.SSHConfig && !p.AutoUpdate {
		return nil
	}

	dir := cfg.CacheDir
	if dir == "" {
		dir = env.CacheDir()
	}
	state := cfg.StateDir
	if state == "" {
		state = env.StateDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		return err
	}

	// Non-blocking: if another sync is already running, bow out.
	guard, err := flock.TryLock(filepath.Join(state, "sync.lock"), 0o644)
	if err != nil {
		return nil
	}
	defer guard.Release()

	stampPath := filepath.Join(state, "sync.stamp")
	st := readStamp(stampPath)
	if !due(st, now()) {
		return nil
	}
	fail := func(err error) error {
		_ = writeStamp(stampPath, stamp{last: now().Unix(), failures: st.failures + 1})
		return err
	}

	sshCmd := cfg.SSH
	if len(sshCmd) == 0 {
		sshCmd = []string{"ssh"}
	}
	host, _ := splitRelay(cfg.Relay)
	platform := runtime.GOOS + "/" + runtime.GOARCH

	// Query the relay over the dial agent's warm ControlMaster.
	out, err := runSSH(ctx, sshCmd, append(syncBaseArgs(cfg.Relay), host, "sync", platform))
	if err != nil {
		return fail(fmt.Errorf("sync: %w", err))
	}
	var resp struct {
		Build       string `json:"build"`
		DownloadURL string `json:"download_url"`
		Room        string `json:"room"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return fail(fmt.Errorf("sync: %w", err))
	}

	if p.Skill && resp.Room != "" {
		if err := skill.InstallRoom(resp.Room); err != nil {
			return fail(fmt.Errorf("sync: skill: %w", err))
		}
	}

	// Replace $cache/tunn (or tunn.exe on Windows) only when auto-update is
	// enabled and this process *is* that binary: a dev or package-managed
	// binary must not be clobbered.
	bin := filepath.Join(dir, selfupdate.BinaryName())
	replaced := false
	if p.AutoUpdate && resp.Build != "" && eligible(dir) {
		if cur, _ := selfupdate.FileSHA256(bin); cur != resp.Build {
			if err := downloadBinary(ctx, sshCmd, cfg.Relay, platform, dir, resp.Build, resp.DownloadURL); err != nil {
				return fail(fmt.Errorf("sync: binary: %w", err))
			}
			replaced = true
		}
	}

	// Refresh the managed ssh config block with the (possibly just-replaced)
	// binary — a no-op unless a managed block is present. The block carries the
	// pin a node's `connect` wrote, so this keeps a dual-role machine current.
	if p.SSHConfig {
		refreshBin := bin
		if !replaced {
			if exe, err := execPath(); err == nil {
				refreshBin = exe
			}
		}
		if fi, err := os.Stat(refreshBin); err == nil && !fi.IsDir() {
			_ = runRefresh(ctx, refreshBin, cfg.Relay)
		}
	}

	_ = writeStamp(stampPath, stamp{last: now().Unix(), failures: 0})
	return nil
}

// syncInterval is how long to wait before the next attempt: syncSuccess after
// a success, and an escalating backoff after consecutive failures (15m → 1h →
// 6h for 1, 2, ≥3 failures).
func syncInterval(failures int) time.Duration {
	switch {
	case failures <= 0:
		return syncSuccess
	case failures == 1:
		return 15 * time.Minute
	case failures == 2:
		return time.Hour
	default:
		return syncSuccess
	}
}

// stamp records the last attempt (unix seconds) and the consecutive failure
// count.
type stamp struct {
	last     int64
	failures int
}

// due reports whether the cooldown has elapsed.
func due(s stamp, now time.Time) bool {
	if s.last <= 0 {
		return true
	}
	return now.Unix() >= s.last+int64(syncInterval(s.failures)/time.Second)
}

func readStamp(path string) stamp {
	b, err := os.ReadFile(path)
	if err != nil {
		return stamp{}
	}
	f := strings.Fields(string(b))
	var s stamp
	if len(f) > 0 {
		s.last, _ = strconv.ParseInt(f[0], 10, 64)
	}
	if len(f) > 1 {
		s.failures, _ = strconv.Atoi(f[1])
	}
	return s
}

func writeStamp(path string, s stamp) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "sync.stamp.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	if _, err := fmt.Fprintf(f, "%d %d\n", s.last, s.failures); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

// eligible reports whether the running executable is the sync-managed binary
// at <cache>/tunn: the resolved executable path equals it and the entry is not
// a symlink. TUNN_SYNC=false disables sync entirely.
func eligible(cache string) bool {
	return selfupdate.Eligible(cache, execPath)
}

// splitRelay splits an ssh host ("tunn.sh") from an optional port.
func splitRelay(s string) (host, port string) {
	if h, p, err := net.SplitHostPort(s); err == nil {
		return h, p
	}
	return s, ""
}

// syncBaseArgs matches the dial agent's ControlMaster options on Unix so the
// sync ssh reuses the warm master: -T, a short connect timeout,
// ControlMaster=auto on the same control path with ControlPersist=300,
// BatchMode, and -p for a non-22 relay port. On Windows, Win32-OpenSSH does not
// support ControlMaster, so those flags are omitted.
func syncBaseArgs(relay string) []string {
	return syncBaseArgsFor(runtime.GOOS, relay)
}

func syncBaseArgsFor(goos, relay string) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
	}
	if goos != "windows" {
		args = append(args,
			"-o", "ControlMaster=auto",
			"-o", "ControlPath="+cli.ControlSocketPath(),
			"-o", "ControlPersist=300",
		)
	}
	args = append(args,
		"-o", "ProxyCommand=none",
		"-o", "BatchMode=yes",
	)
	if _, port := splitRelay(relay); port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	return args
}

// runSSH runs the ssh command with args and returns its stdout.
func runSSH(ctx context.Context, sshCmd, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, sshCmd[0], append(append([]string(nil), sshCmd[1:]...), args...)...)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return nil, fmt.Errorf("%v: %s", err, msg)
		}
		return nil, err
	}
	return stdout.Bytes(), nil
}

// preflightCheck runs the freshly downloaded binary with `version` and requires
// a zero exit within selfupdate.PreflightTimeout, so a corrupt or foreign
// binary never replaces a working $cache/tunn. A seam for tests.
var preflightCheck = selfupdate.Preflight

// downloadBinary fetches the client binary (over HTTPS when downloadURL is set,
// else via `ssh [baseArgs] <host> download <platform>`) into a unique temp file
// in dir, verifies its sha256 equals want, chmods it 0755, runs the
// `tmp version` pre-flight check, and only then replaces <dir>/tunn. On any
// failure it removes the temp file and leaves the existing binary untouched.
func downloadBinary(ctx context.Context, sshCmd []string, relay, platform, dir, want, downloadURL string) error {
	dlCfg := selfupdate.DownloadConfig{
		CacheDir:  dir,
		WantSHA:   want,
		Preflight: preflightCheck,
	}
	if downloadURL != "" {
		dlCfg.URL = downloadURL
	} else {
		host, _ := splitRelay(relay)
		cmd := append([]string(nil), sshCmd...)
		cmd = append(cmd, syncBaseArgs(relay)...)
		cmd = append(cmd, host, "download", platform)
		dlCfg.Command = cmd
	}
	return selfupdate.Download(ctx, dlCfg)
}

// runRefresh execs bin's `_refresh-ssh-config --relay <relay>` to rewrite the
// managed ssh config block in place.
func runRefresh(ctx context.Context, bin, relay string) error {
	cmd := exec.CommandContext(ctx, bin, "_refresh-ssh-config", "--relay", relay)
	cmd.Env = env.SubprocessEnv()
	winconsole.HideWindow(cmd)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}
