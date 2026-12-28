package env

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
)

// CacheDir is the regenerable cache directory (the client binary fetched by
// `tunn sync`, plus nat.json, peers.json and ticket.json). TUNN_CACHE wins
// verbatim, then $XDG_CACHE_HOME/tunn.sh, then ~/.cache/tunn.sh (or
// $HOME/Library/Caches/tunn.sh on iOS, where the app sandbox forbids creating
// dotfiles in the container root). When the home directory cannot be resolved
// it falls back to a relative ".tunn.sh-cache".
func CacheDir() string {
	return cacheDirFor(runtime.GOOS)
}

func cacheDirFor(goos string) string {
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
	if goos == "ios" {
		// The iOS app sandbox forbids creating directories like $HOME/.cache in
		// the container root; $HOME/Library/Caches is the writable cache root
		// (matching os.UserCacheDir on GOOS=ios).
		return filepath.Join(home, "Library", "Caches", "tunn.sh")
	}
	return filepath.Join(home, ".cache", "tunn.sh")
}

// StateDir is the durable state directory — the node's SSH host key, its daemon
// pid/lock/log and the sync lock/stamp — which must not be deleted with the
// regenerable cache. TUNN_STATE wins verbatim, then $XDG_STATE_HOME/tunn.sh,
// then ~/.local/state/tunn.sh (one XDG-shaped tree on Linux and macOS).
func StateDir() string {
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

// DataDir is the user-data directory (e.g. durable host key). TUNN_DATA wins
// verbatim, then $XDG_DATA_HOME/tunn.sh, then ~/.local/share/tunn.sh. It
// returns "" when the home directory cannot be resolved, rather than a
// relative path.
func DataDir() string {
	if d := os.Getenv("TUNN_DATA"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "tunn.sh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "tunn.sh")
}

// ConfigDir is the user-configuration directory (e.g. node-local NOTES.md).
// TUNN_CONFIG wins verbatim, then $XDG_CONFIG_HOME/tunn.sh, then
// ~/.config/tunn.sh. It returns "" when the home directory cannot be resolved,
// rather than a relative path.
func ConfigDir() string {
	if d := os.Getenv("TUNN_CONFIG"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
		return filepath.Join(d, "tunn.sh")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "tunn.sh")
}

// RuntimeDir is the per-user runtime directory for ephemeral sockets and locks
// (the ControlMaster socket and the signal proxy's Unix socket). TUNN_RUNTIME
// wins verbatim, then $XDG_RUNTIME_DIR/tunn.sh when that variable is non-empty
// and absolute (Linux systemd: /run/user/<uid>/tunn.sh), otherwise
// /tmp/tunn-<uid> (or <os.TempDir()>/tunn on Windows). It is not created here.
func RuntimeDir() string {
	if d := os.Getenv("TUNN_RUNTIME"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" && filepath.IsAbs(d) {
		return filepath.Join(d, "tunn.sh")
	}
	if runtime.GOOS == "windows" {
		return filepath.Join(os.TempDir(), "tunn")
	}
	base := os.TempDir()
	if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
		base = "/tmp"
	}
	return filepath.Join(base, "tunn-"+strconv.Itoa(os.Getuid()))
}
