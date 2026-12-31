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

	"golang.org/x/crypto/ssh"
	xknownhosts "golang.org/x/crypto/ssh/knownhosts"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/naming"
)

// FileName is the basename of the managed known_hosts file inside DataDir.
const FileName = "known_hosts"

// ErrHostKeyMismatch is returned by Ensure and Verify when path already pins a
// different host key for the target. Ensure never overwrites a mismatched pin.
var ErrHostKeyMismatch = errors.New("knownhosts: host key mismatch")

// ErrHostKeyUnknown is returned by Verify when path does not exist or has no
// pinned host key entry for the target.
var ErrHostKeyUnknown = errors.New("knownhosts: host key unknown")

var (
	utf8BOM    = []byte{0xEF, 0xBB, 0xBF}
	utf16LEBOM = []byte{0xFF, 0xFE}
	utf16BEBOM = []byte{0xFE, 0xFF}
)

// Path returns the managed known_hosts file path under dataDir, or "" if
// dataDir is empty or whitespace-only.
func Path(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	return filepath.Join(dataDir, FileName)
}

func normalizeTargetAddr(target, port string) (string, error) {
	host := strings.ToLower(strings.TrimSuffix(strings.TrimSpace(target), "."))
	if !strings.HasSuffix(host, naming.TargetSuffix) {
		return "", fmt.Errorf("knownhosts: invalid target %q", target)
	}
	name := strings.TrimSuffix(host, naming.TargetSuffix)
	if !naming.ValidName(name) {
		return "", fmt.Errorf("knownhosts: invalid target %q", target)
	}

	portNum := "22"
	if p := strings.TrimSpace(port); p != "" && p != "22" {
		n, err := strconv.ParseUint(p, 10, 16)
		if err != nil || n == 0 || n > 65535 {
			return "", fmt.Errorf("knownhosts: invalid port %q", port)
		}
		portNum = strconv.FormatUint(n, 10)
	}
	return net.JoinHostPort(host, portNum), nil
}

// Verify checks pub against an existing known_hosts file at path without
// modifying it. It returns nil if a matching pin exists, ErrHostKeyMismatch if
// path pins a different key for target:port, or ErrHostKeyUnknown if path does
// not exist or has no pin for target:port.
func Verify(path, target, port string, pub ssh.PublicKey) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("knownhosts: empty path")
	}
	if pub == nil {
		return errors.New("knownhosts: nil public key")
	}
	addr, err := normalizeTargetAddr(target, port)
	if err != nil {
		return err
	}

	existing, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrHostKeyUnknown
		}
		return fmt.Errorf("knownhosts: read %s: %w", path, err)
	}
	if bytes.HasPrefix(existing, utf16LEBOM) || bytes.HasPrefix(existing, utf16BEBOM) {
		return fmt.Errorf("knownhosts: %s uses unsupported UTF-16 encoding (BOM detected)", path)
	}
	hadUTF8BOM := bytes.HasPrefix(existing, utf8BOM)
	if hadUTF8BOM {
		existing = existing[len(utf8BOM):]
	}
	if len(bytes.TrimSpace(existing)) == 0 {
		return ErrHostKeyUnknown
	}

	verifyPath := path
	if hadUTF8BOM {
		tmp, err := os.CreateTemp("", "known_hosts.verify-*.tmp")
		if err != nil {
			return fmt.Errorf("knownhosts: create temp for BOM verification: %w", err)
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName)
		if _, err := tmp.Write(existing); err != nil {
			_ = tmp.Close()
			return fmt.Errorf("knownhosts: write temp for BOM verification: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return fmt.Errorf("knownhosts: close temp for BOM verification: %w", err)
		}
		verifyPath = tmpName
	}

	cb, err := xknownhosts.New(verifyPath)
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
		return ErrHostKeyUnknown
	}
	return fmt.Errorf("knownhosts: verify %s: %w", addr, err)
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

	addr, err := normalizeTargetAddr(target, port)
	if err != nil {
		return err
	}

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

	if bytes.HasPrefix(existing, utf16LEBOM) || bytes.HasPrefix(existing, utf16BEBOM) {
		return fmt.Errorf("knownhosts: %s uses unsupported UTF-16 encoding (BOM detected)", path)
	}
	hadUTF8BOM := bytes.HasPrefix(existing, utf8BOM)
	if hadUTF8BOM {
		existing = existing[len(utf8BOM):]
	}

	if exists && len(existing) > 0 {
		verifyPath := path
		if hadUTF8BOM {
			tmp, err := os.CreateTemp(dir, "known_hosts.bom-*.tmp")
			if err != nil {
				return fmt.Errorf("knownhosts: create temp for BOM verification: %w", err)
			}
			tmpName := tmp.Name()
			defer os.Remove(tmpName)
			if _, err := tmp.Write(existing); err != nil {
				_ = tmp.Close()
				return fmt.Errorf("knownhosts: write temp for BOM verification: %w", err)
			}
			if err := tmp.Close(); err != nil {
				return fmt.Errorf("knownhosts: close temp for BOM verification: %w", err)
			}
			verifyPath = tmpName
		}
		cb, err := xknownhosts.New(verifyPath)
		if err != nil {
			return fmt.Errorf("knownhosts: parse %s: %w", path, err)
		}
		err = cb(addr, &net.TCPAddr{}, pub)
		if err == nil {
			if hadUTF8BOM {
				return writeAtomic(path, existing)
			}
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
	if err := atomicfile.Write(path, "known_hosts.*.tmp", data, 0o600); err != nil {
		return fmt.Errorf("knownhosts: write atomic: %w", err)
	}
	return nil
}
