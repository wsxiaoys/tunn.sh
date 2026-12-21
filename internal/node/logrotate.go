package node

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
)

// DefaultMaxLogBytes bounds $state/daemon.log. Two install shapes hand the node
// a log file to write into forever — macOS launchd (StandardOutPath /
// StandardErrorPath) and the detached launcher (`>> $state/daemon.log`) — and
// without a cap the file grows until the disk fills. A systemd --user install
// does not need this: journald owns the unit's output and rotates it itself.
const DefaultMaxLogBytes int64 = 5 << 20 // 5 MiB

// Test seams, overridden in logrotate_test.go.
var (
	// stderrStat stats this process's stderr. A seam so a test can claim that
	// stderr is $state/daemon.log without dup2-ing a real file onto fd 2.
	stderrStat = func() (os.FileInfo, error) { return os.Stderr.Stat() }

	// maxLogBytes is the cap the daemon's own log is opened with. A seam so a
	// test does not have to write 5 MiB to see a rotation.
	maxLogBytes = DefaultMaxLogBytes
)

// daemonLogPath is the daemon's log file inside the state dir: what launchd's
// StandardOutPath and the detached launcher's redirect both point at, and what
// `tunn logs` reads.
func daemonLogPath(stateDir string) string { return filepath.Join(stateDir, "daemon.log") }

// backupPath is where a rotated log goes. One generation is kept, so
// daemon.log plus daemon.log.1 cap the state dir's log usage at ~2*maxBytes.
func backupPath(path string) string { return path + ".1" }

// RotateLogIfNeeded moves path aside to path+".1" when it is already at or past
// maxBytes, so a start that appends to an existing log (a launchd kickstart, a
// detached restart, a crash loop) never continues writing into an oversized
// file. A missing file and a file under the bound are both left alone.
//
// This one renames, because it runs before the node opens the log and so has
// the file to itself. The running-daemon case cannot rename — see RotatingLog.
func RotateLogIfNeeded(path string, maxBytes int64) error {
	fi, err := os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if fi.Size() < maxBytes {
		return nil
	}
	return os.Rename(path, backupPath(path))
}

// RotatingLog is a size-bounded log file: writes append to path until the file
// would grow past maxBytes, at which point its contents are copied aside to
// path+".1" (replacing the previous generation) and path is emptied in place.
//
// The file is emptied rather than replaced because the daemon's log is shared.
// launchd and the detached launcher each hold a descriptor on daemon.log — they
// are what bound the node's stdout/stderr to it — and the process itself writes
// a little to stderr directly (the stdlib logger quic-go uses, a panic trace).
// A rename would strand every one of those writers on the rotated copy, where
// nothing bounds them; emptying in place keeps the one file they all append to,
// and this writer is the thing that bounds it.
//
// It is safe for concurrent writers — the node logs from its accept loop, its
// stream handlers and its child processes — and `tunn logs -f` follows it
// across a rotation: the file shrinks to nothing and is refilled, which is the
// "the file shrank, re-read it from the start" case followLog handles.
type RotatingLog struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	f        *os.File
	size     int64
}

// OpenRotatingLog opens path for appending and returns a writer that keeps it
// under maxBytes. Whatever the file already holds counts toward the bound: a
// writer that inherits an oversized file rotates it on its first write.
func OpenRotatingLog(path string, maxBytes int64) (*RotatingLog, error) {
	l := &RotatingLog{path: path, maxBytes: maxBytes}
	if err := l.reopenLocked(); err != nil {
		return nil, err
	}
	return l, nil
}

// Write appends p, rotating first when p would push the file past maxBytes. A
// single write bigger than maxBytes still goes out whole, into an emptied file:
// refusing it would silence the very message that says something is wrong.
func (l *RotatingLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		if err := l.reopenLocked(); err != nil {
			return 0, err
		}
	}
	if l.size > 0 && l.size+int64(len(p)) > l.maxBytes {
		l.rotateLocked()
	}
	n, err := l.f.Write(p)
	l.size += int64(n)
	return n, err
}

// Close closes the underlying file. Writing after Close reopens it, so the
// daemon's late exit message is never lost to a sequencing mistake.
func (l *RotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.f == nil {
		return nil
	}
	err := l.f.Close()
	l.f = nil
	l.size = 0
	return err
}

// rotateLocked copies the log's current contents aside and empties it, so the
// next write starts a fresh generation. The caller holds the mutex.
//
// Rotation is best effort: a state dir with no room for the copy, or a
// read-only one, leaves the log growing for now. That is the right trade —
// reporting the failure here would drop the caller's log line, and a daemon
// going silent is worse than the cap being late.
func (l *RotatingLog) rotateLocked() {
	if err := l.f.Sync(); err != nil {
		return
	}
	if err := copyFile(l.path, backupPath(l.path)); err != nil {
		return
	}
	// O_APPEND seeks to the end on every write, so an emptied file is a fresh
	// one: no seek is needed and the handle stays valid for every writer that
	// holds it. On Windows, Go opens O_WRONLY|O_APPEND handles with only
	// FILE_APPEND_DATA (without FILE_WRITE_DATA), so l.f.Truncate(0) fails with
	// ERROR_ACCESS_DENIED; os.Truncate opens a separate shared O_WRONLY handle
	// to truncate the same file in place while keeping open append handles valid.
	if runtime.GOOS == "windows" {
		if err := os.Truncate(l.path, 0); err != nil {
			return
		}
	} else if err := l.f.Truncate(0); err != nil {
		return
	}
	l.size = 0
}

// reopenLocked opens path and counts what is already in it, so the writer knows
// the size it is working against. The caller holds the mutex.
func (l *RotatingLog) reopenLocked() error {
	f, err := openLogAppend(l.path)
	if err != nil {
		return err
	}
	fi, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.f, l.size = f, fi.Size()
	return nil
}

// openLogAppend opens a log file with the daemon's own mode: owner-only, since
// a daemon log carries node names, relay addresses and session detail.
func openLogAppend(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
}

// copyFile replaces dst with a copy of src's current contents, read through its
// own handle so the writer's append handle is left alone. The copy is flushed
// before it returns, so a rotation never leaves an emptied live log next to a
// half-written backup.
func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}

// stderrIsDaemonLog reports whether this process's stderr is already
// $state/daemon.log: true for a launchd install (the plist points both
// StandardOutPath and StandardErrorPath at it) and for the detached launcher
// (`>> $state/daemon.log`), false for a systemd --user node (stderr is
// journald's socket) and for an interactive `tunn connect -f` (stderr is the
// terminal). Only the first case is a file this process owns and must bound.
func stderrIsDaemonLog(stateDir string) bool {
	stderr, err := stderrStat()
	if err != nil {
		return false
	}
	log, err := os.Stat(daemonLogPath(stateDir))
	if err != nil {
		return false
	}
	return os.SameFile(stderr, log)
}

// daemonRotatingLog returns the writer the node should log through when the
// service manager has bound its stderr to $state/daemon.log, and nil when it
// has not (a journald socket, a terminal, a caller's own writer — all left
// untouched). The returned writer is closed by Run when the node exits.
func daemonRotatingLog(cfg Config) io.WriteCloser {
	if cfg.Log != os.Stderr || !stderrIsDaemonLog(cfg.StateDir) {
		return nil
	}
	rl, err := OpenRotatingLog(daemonLogPath(cfg.StateDir), maxLogBytes)
	if err != nil {
		fmt.Fprintf(cfg.Log, "tunn.sh: rotating log: %v; %s will grow without a cap\n",
			err, daemonLogPath(cfg.StateDir))
		return nil
	}
	return rl
}
