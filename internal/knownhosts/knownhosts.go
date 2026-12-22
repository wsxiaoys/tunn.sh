// Package knownhosts manages tunn.sh's dedicated OpenSSH UserKnownHostsFile
// (~/.local/share/tunn.sh/known_hosts). When `tunn dial` learns a room node's
// Ed25519 host key over authenticated relay signaling, Ensure pins that key
// on first connect so OpenSSH verifies the inner SSH session without a TOFU
// prompt, while refusing to overwrite an existing different key (fail-closed).
package knownhosts

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"
	xknownhosts "golang.org/x/crypto/ssh/knownhosts"

	"tunn.sh/internal/flock"
	"tunn.sh/internal/naming"
)

// FileName is the basename of the managed known_hosts file inside DataDir.
const FileName = "known_hosts"

// ErrHostKeyMismatch is returned by Ensure when path already pins a different
// host key for the target. Ensure never overwrites a mismatched pin.
var ErrHostKeyMismatch = errors.New("knownhosts: host key mismatch")

// Path returns the managed known_hosts file path under dataDir, or "" if
// dataDir is empty or whitespace-only.
func Path(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	return filepath.Join(dataDir, FileName)
}

// Ensure pins hostKey for target (a single-label "<node>.tunn" host) and port
// in the OpenSSH known_hosts file at path.
//
// If path already contains a matching entry (plain or hashed), Ensure is a
// no-op and returns nil. If path already pins a different key for target:port,
// Ensure leaves path untouched and returns ErrHostKeyMismatch. Otherwise,
// Ensure appends the canonical known_hosts line and replaces path atomically
// under an exclusive file lock.
func Ensure(path, target, port, hostKey string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("knownhosts: empty path")
	}

	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(target), "."))
	if !strings.HasSuffix(host, naming.TargetSuffix) {
		return fmt.Errorf("knownhosts: invalid target %q", target)
	}
	name := strings.TrimSuffix(host, naming.TargetSuffix)
	if !naming.ValidName(name) {
		return fmt.Errorf("knownhosts: invalid target %q", target)
	}

	portNum := "22"
	if p := strings.TrimSpace(port); p != "" && p != "22" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 || n > 65535 {
			return fmt.Errorf("knownhosts: invalid port %q", port)
		}
		portNum = strconv.FormatUint(n, 10)
	}
	addr := net.JoinHostPort(host, portNum)

	pub, _, opts, rest, err := ssh.ParseAuthorizedKey([]byte(hostKey))
	if err != nil {
		return fmt.Errorf("knownhosts: parse host key: %w", err)
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return errors.New("knownhosts: trailing data in host key is not allowed")
	}
	if len(opts) > 0 {
		return errors.New("knownhosts: host key options are not allowed")
	}
	if pub.Type() != ssh.KeyAlgoED25519 {
		return fmt.Errorf("knownhosts: unsupported host key type %q", pub.Type())
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("knownhosts: mkdir %s: %w", dir, err)
	}

	lockPath := filepath.Join(dir, "known_hosts.lock")
	guard, err := flock.Lock(lockPath, 0o600)
	if err != nil {
		return fmt.Errorf("knownhosts: lock %s: %w", lockPath, err)
	}
	defer guard.Release()

	existing, err := os.ReadFile(path)
	exists := true
	if err != nil {
		if os.IsNotExist(err) {
			exists = false
			existing = nil
		} else {
			return fmt.Errorf("knownhosts: read %s: %w", path, err)
		}
	}

	if exists && len(existing) > 0 {
		cb, err := xknownhosts.New(path)
		if err != nil {
			return fmt.Errorf("knownhosts: parse %s: %w", path, err)
		}
		err = cb(addr, &net.TCPAddr{}, pub)
		if err == nil {
			return nil
		}
		var ke *xknownhosts.KeyError
		if errors.As(err, &ke) {
			if len(ke.Want) > 0 {
				return ErrHostKeyMismatch
			}
			// Host is not yet pinned; proceed to append.
		} else {
			return fmt.Errorf("knownhosts: verify %s: %w", addr, err)
		}
	}

	line := xknownhosts.Line([]string{addr}, pub) + "\n"
	out := make([]byte, 0, len(existing)+1+len(line))
	out = append(out, existing...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, line...)

	return writeAtomic(path, out)
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "known_hosts.*.tmp")
	if err != nil {
		return fmt.Errorf("knownhosts: create temp: %w", err)
	}
	tmp := f.Name()
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("knownhosts: write temp: %w", err)
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("knownhosts: close temp: %w", err)
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("knownhosts: chmod temp: %w", err)
	}
	// On Windows, concurrent ssh.exe readers open known_hosts without
	// FILE_SHARE_DELETE, so MoveFileExW can briefly fail with sharing/access
	// errors; retry briefly before giving up.
	const renameAttempts = 10
	var renameErr error
	for attempt := range renameAttempts {
		if attempt > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		if renameErr = os.Rename(tmp, path); renameErr == nil {
			return nil
		}
	}
	_ = os.Remove(tmp)
	return fmt.Errorf("knownhosts: rename temp: %w", renameErr)
}
