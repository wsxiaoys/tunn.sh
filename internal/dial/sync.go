// This file is `tunn _sync`: the caller-side background refresh that `tunn
// dial` spawns once a punch succeeds. Over the relay's warm ControlMaster it
// asks `ssh <relay> sync <os>/<arch>` what the current client build and room
// skill are, then refreshes the client binary at $cache/tunn, the managed
// ~/.ssh/config block and the room's agent skill. It is entirely best-effort
// and never blocks or writes to the caller; a non-blocking flock, a cooldown
// stamp and a failure backoff keep it cheap.
package dial

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/updatesig"
)

// syncSuccess is the cooldown after a successful refresh. Failures back off
// 15m → 1h → 6h (see syncInterval).
const syncSuccess = 6 * time.Hour

// SyncConfig configures one `tunn _sync` run.
type SyncConfig struct {
	Relay    string   // relay ssh host (or host:port): "tunn.sh"
	CacheDir string   // cache dir (binary); "" derives from TUNN_CACHE / ~/.cache/tunn.sh
	StateDir string   // state dir (sync lock + stamp); "" derives from TUNN_STATE / ~/.local/state/tunn.sh
	SSH      []string // ssh command prefix (TUNN_SSH), default ["ssh"]
	Log      io.Writer
	Now      func() time.Time // test seam; nil = time.Now
}

// execPath is os.Executable, a seam so tests can stand in an eligible binary.
var execPath = os.Executable

// RunSync refreshes the client binary, the managed ssh config block and the
// room's agent skill from the relay. It returns nil when there is nothing to
// do (another sync holds the lock, or the cooldown has not elapsed); every
// failure writes a failure stamp and returns the wrapped error. It never
// panics.
func RunSync(ctx context.Context, cfg SyncConfig) error {
	if cfg.Log == nil {
		cfg.Log = io.Discard
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	dir := cfg.CacheDir
	if dir == "" {
		dir = defaultCacheDir()
	}
	state := cfg.StateDir
	if state == "" {
		state = defaultStateDir()
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		return err
	}

	// Non-blocking: if another sync is already running, bow out.
	unlock, ok := tryLock(filepath.Join(state, "sync.lock"))
	if !ok {
		return nil
	}
	defer unlock()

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
		Build   string `json:"build"`
		Version uint64 `json:"version"`
		Sig     string `json:"sig"`
		Skill   string `json:"skill"`
	}
	if err := json.Unmarshal(out, &resp); err != nil {
		return fail(fmt.Errorf("sync: %w", err))
	}

	if resp.Skill != "" {
		if err := skill.Install(resp.Skill); err != nil {
			return fail(fmt.Errorf("sync: skill: %w", err))
		}
	}

	// Replace $cache/tunn only when this process *is* that binary: a dev or
	// package-managed binary must not be clobbered.
	bin := filepath.Join(dir, "tunn")
	replaced := false
	if resp.Build != "" && eligible(dir) {
		if cur, _ := fileSHA256(bin); cur != resp.Build {
			if err := downloadBinary(ctx, sshCmd, cfg.Relay, platform, dir, resp.Build, resp.Version, resp.Sig); err != nil {
				return fail(fmt.Errorf("sync: binary: %w", err))
			}
			replaced = true
		}
	}

	// Refresh the managed ssh config block with the (possibly just-replaced)
	// binary — a no-op unless a managed block is present. The block carries the
	// pin a node's `connect` wrote, so this keeps a dual-role machine current.
	refreshBin := bin
	if !replaced {
		if exe, err := execPath(); err == nil {
			refreshBin = exe
		}
	}
	if fi, err := os.Stat(refreshBin); err == nil && !fi.IsDir() {
		_ = runRefresh(ctx, refreshBin, cfg.Relay)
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

// tryLock takes a non-blocking exclusive flock on path. It returns a release
// func and whether the lock was acquired.
func tryLock(path string) (func(), bool) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return func() {}, false
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return func() {}, false
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		f.Close()
	}, true
}

// eligible reports whether the running executable is the sync-managed binary
// at <cache>/tunn: the resolved executable path equals it and the entry is not
// a symlink. TUNN_SYNC=false disables sync entirely.
func eligible(cache string) bool {
	if !env.Bool("TUNN_SYNC", true) {
		return false
	}
	exe, err := execPath()
	if err != nil {
		return false
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return false
	}
	bin := filepath.Join(cache, "tunn")
	fi, err := os.Lstat(bin)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 {
		return false
	}
	return exe == bin
}

// syncBaseArgs matches the dial agent's ControlMaster options so the sync ssh
// reuses the warm master: -T, a short connect timeout, ControlMaster=auto on
// the same control path with ControlPersist=300, BatchMode, and -p for a
// non-22 relay port.
func syncBaseArgs(relay string) []string {
	args := []string{
		"-T",
		"-o", "ConnectTimeout=5",
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + controlSocketPath(),
		"-o", "ControlPersist=300",
		"-o", "BatchMode=yes",
	}
	if _, port := splitRelay(relay); port != "" && port != "22" {
		args = append(args, "-p", port)
	}
	return args
}

// runSSH runs the ssh command with args and returns its stdout.
func runSSH(ctx context.Context, sshCmd, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, sshCmd[0], append(append([]string(nil), sshCmd[1:]...), args...)...)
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

// preflightTimeout bounds the `tmp version` smoke check.
const preflightTimeout = 5 * time.Second

// preflightCheck runs the freshly downloaded binary with `version` and requires
// a zero exit within preflightTimeout, so a corrupt or foreign binary never
// replaces a working $cache/tunn. A seam for tests.
var preflightCheck = func(ctx context.Context, path string) error {
	cctx, cancel := context.WithTimeout(ctx, preflightTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, path, "version")
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("pre-flight check failed: %w", err)
	}
	return nil
}

// downloadBinary fetches `ssh [baseArgs] <host> download <platform>` into a
// unique temp file in dir, verifies its sha256 equals want and its offline
// Ed25519 signature (verified against the trusted keys when configured, with a
// strictly increasing version), chmods it 0755, runs the `tmp version`
// pre-flight check, and only then renames it over <dir>/tunn. On any failure it
// removes the temp file and leaves the existing binary untouched.
func downloadBinary(ctx context.Context, sshCmd []string, relay, platform, dir, want string, version uint64, sig string) error {
	host, _ := splitRelay(relay)
	args := append(syncBaseArgs(relay), host, "download", platform)
	cmd := exec.CommandContext(ctx, sshCmd[0], append(append([]string(nil), sshCmd[1:]...), args...)...)
	f, err := os.CreateTemp(dir, "tunn.dl.*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	var stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = f, &stderr
	runErr := cmd.Run()
	if cerr := f.Close(); runErr == nil {
		runErr = cerr
	}
	if runErr != nil {
		os.Remove(tmp)
		if msg := strings.TrimSpace(stderr.String()); msg != "" {
			return fmt.Errorf("%v: %s", runErr, msg)
		}
		return runErr
	}
	got, err := fileSHA256(tmp)
	if err != nil {
		os.Remove(tmp)
		return err
	}
	if got != want {
		os.Remove(tmp)
		return errors.New("checksum mismatch for tunn client")
	}
	if err := updatesig.VerifyUpdate(platform, want, version, sig); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := preflightCheck(ctx, tmp); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "tunn"))
}

// runRefresh execs bin's `_refresh-ssh-config --relay <relay>` to rewrite the
// managed ssh config block in place.
func runRefresh(ctx context.Context, bin, relay string) error {
	cmd := exec.CommandContext(ctx, bin, "_refresh-ssh-config", "--relay", relay)
	cmd.Stdout = io.Discard
	cmd.Stderr = io.Discard
	return cmd.Run()
}

// fileSHA256 is the hex sha256 of the file at path, or "" when unreadable.
func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// defaultCacheDir mirrors cmd/tunn's cacheDir() (TUNN_CACHE, then
// XDG_CACHE_HOME/tunn.sh, then ~/.cache/tunn.sh).
func defaultCacheDir() string {
	if d := os.Getenv("TUNN_CACHE"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_CACHE_HOME"); d != "" {
		return filepath.Join(d, "tunn.sh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".tunn.sh-cache"
	}
	return filepath.Join(home, ".cache", "tunn.sh")
}

// defaultStateDir mirrors cmd/tunn's stateDir() (TUNN_STATE, then
// XDG_STATE_HOME/tunn.sh, then ~/.local/state/tunn.sh): where the sync lock
// and stamp live, apart from the regenerable cache.
func defaultStateDir() string {
	if d := os.Getenv("TUNN_STATE"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_STATE_HOME"); d != "" {
		return filepath.Join(d, "tunn.sh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".tunn.sh-state"
	}
	return filepath.Join(home, ".local", "state", "tunn.sh")
}
