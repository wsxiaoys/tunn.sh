package sysproxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"tunn.sh/internal/atomicfile"
)

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// ErrCorruptState marks a state file that was read from disk but could not be
// parsed as valid JSON (e.g. 0-byte, truncated, or UTF-16/binary garbage),
// distinguishing corruption from transient filesystem/sharing I/O errors.
var ErrCorruptState = errors.New("sysproxy: corrupt state")

// loadState reads and parses the persisted State (retrying transient Windows
// sharing/AV locks and stripping any leading UTF-8 BOM). A missing file is not
// an error: it means tunn owns nothing, so ok is false.
func loadState(statePath string) (State, bool, error) {
	b, err := atomicfile.ReadFile(statePath)
	if errors.Is(err, fs.ErrNotExist) {
		return State{}, false, nil
	}
	if err != nil {
		return State{}, false, err
	}
	b = bytes.TrimPrefix(b, utf8BOM)
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return State{}, false, fmt.Errorf("%w: parse %s: %w", ErrCorruptState, statePath, err)
	}
	return s, true, nil
}

// loadPrevState best-effort loads any valid prior State at statePath for
// crash-recovery ownership checks. Missing, unreadable, or corrupt state files
// return (State{}, false) so foreign proxy settings are never overwritten.
func loadPrevState(statePath string) (State, bool) {
	st, ok, err := loadState(statePath)
	if err != nil || !ok {
		return State{}, false
	}
	return st, true
}

// saveState writes the state atomically (temp file + Windows-resilient rename)
// so a crash mid-write cannot leave a half-written file that a later teardown
// would misread. It is a var so unit tests can inject persistence failures to
// verify rollback paths deterministically.
var saveState = saveStateFile

func saveStateFile(statePath string, s State) error {
	dir := filepath.Dir(statePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicfile.WriteManaged(statePath, ".web-pac-*.tmp", b, 0o600)
}

// removeState deletes the state file, treating an absent file as success. On
// Windows, if a regular state file has FILE_ATTRIBUTE_READONLY set, it clears
// the read-only attribute before retrying removal (never modifying directories
// or symlinks).
func removeState(statePath string) error {
	err := os.Remove(statePath)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if fi, lerr := os.Lstat(statePath); lerr == nil && fi.Mode().IsRegular() {
		if cerr := os.Chmod(statePath, 0o600); cerr == nil {
			if rerr := os.Remove(statePath); rerr == nil || errors.Is(rerr, fs.ErrNotExist) {
				return nil
			}
		}
	}
	return err
}
