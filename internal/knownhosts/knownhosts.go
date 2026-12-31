// Package knownhosts manages tunn.sh's dedicated OpenSSH UserKnownHostsFile
// (~/.local/share/tunn.sh/known_hosts) and provides low-level OpenSSH
// known_hosts file check/pin primitives shared with relay verification. When
// `tunn dial` learns a room node's Ed25519 host key over authenticated relay
// signaling, Ensure pins that key on first connect so OpenSSH verifies the
// inner SSH session without a TOFU prompt, while refusing to overwrite an
// existing different or revoked key (fail-closed).
package knownhosts

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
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

// ErrHostKeyMismatch is returned by Ensure, Verify, and PinFile when path
// already pins a different host key or marks the key @revoked for the target.
// Ensure and PinFile never overwrite a mismatched or revoked pin.
var ErrHostKeyMismatch = errors.New("knownhosts: host key mismatch")

// ErrHostKeyUnknown is returned by Verify when path does not exist or has no
// pinned host key entry for the target.
var ErrHostKeyUnknown = errors.New("knownhosts: host key unknown")

var (
	utf8BOM    = []byte{0xEF, 0xBB, 0xBF}
	utf16LEBOM = []byte{0xFF, 0xFE}
	utf16BEBOM = []byte{0xFE, 0xFF}
)

// CheckStatus classifies the outcome of checking a single known_hosts file
// against a canonical host:port address and public key.
type CheckStatus int

const (
	CheckUnknown  CheckStatus = iota // missing, empty, absent, or leniently skipped
	CheckMatched                     // matching key pinned
	CheckMismatch                    // different key pinned (KeyErr populated)
	CheckRevoked                     // key marked @revoked (Revoked populated)
)

// CheckResult is the structured outcome of CheckFile.
type CheckResult struct {
	Status  CheckStatus
	KeyErr  *xknownhosts.KeyError
	Revoked *xknownhosts.RevokedError
}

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

func stripBOM(raw []byte) (content []byte, hadUTF8BOM, isUTF16 bool) {
	if bytes.HasPrefix(raw, utf16LEBOM) || bytes.HasPrefix(raw, utf16BEBOM) {
		return nil, false, true
	}
	if bytes.HasPrefix(raw, utf8BOM) {
		return raw[len(utf8BOM):], true, false
	}
	return raw, false, false
}

func validateFileArgs(path, addr string, key ssh.PublicKey) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("knownhosts: empty path")
	}
	if strings.TrimSpace(addr) == "" {
		return errors.New("knownhosts: empty address")
	}
	if key == nil {
		return errors.New("knownhosts: nil public key")
	}
	return nil
}

// CheckFile checks key against a single OpenSSH known_hosts file at path for
// addr (canonical "host:port") without modifying path.
//
// When strictParse is false, permission errors, UTF-16 BOM files, and parse
// errors are treated as CheckUnknown (matching OpenSSH's lenient handling of
// UserKnownHostsFile / GlobalKnownHostsFile). When strictParse is true, those
// conditions return an error.
//
// UTF-8 BOM-prefixed files are verified via a temporary copy in os.TempDir()
// so read-only directories (such as /etc/ssh) never fail with EACCES.
func CheckFile(path, addr string, key ssh.PublicKey, strictParse bool) (CheckResult, error) {
	if err := validateFileArgs(path, addr, key); err != nil {
		return CheckResult{}, err
	}
	raw, err := atomicfile.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) || (!strictParse && os.IsPermission(err)) {
			return CheckResult{Status: CheckUnknown}, nil
		}
		return CheckResult{}, fmt.Errorf("knownhosts: read %s: %w", path, err)
	}
	content, hadUTF8BOM, isUTF16 := stripBOM(raw)
	if isUTF16 {
		if strictParse {
			return CheckResult{}, fmt.Errorf("knownhosts: %s uses unsupported UTF-16 encoding (BOM detected)", path)
		}
		return CheckResult{Status: CheckUnknown}, nil
	}
	if len(bytes.TrimSpace(content)) == 0 {
		return CheckResult{Status: CheckUnknown}, nil
	}
	// Empty tempDir keeps BOM verification temp files in os.TempDir(), never
	// next to path (which may live in a read-only directory such as /etc/ssh).
	return checkStripped(path, content, hadUTF8BOM, addr, key, strictParse, "")
}

func checkStripped(path string, content []byte, hadUTF8BOM bool, addr string, key ssh.PublicKey, strictParse bool, tempDir string) (CheckResult, error) {
	verifyPath := path
	// On Windows, verify the already-read snapshot via a private temp file so
	// xknownhosts.New does not re-open path (avoiding ERROR_SHARING_VIOLATION
	// against concurrent atomicfile.Write renames and FILE_SHARE_DELETE stalls).
	if hadUTF8BOM || runtime.GOOS == "windows" {
		tmp, err := os.CreateTemp(tempDir, "known_hosts.verify-*.tmp")
		if err != nil {
			return CheckResult{}, fmt.Errorf("knownhosts: create temp for verification: %w", err)
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName)
		if _, err := tmp.Write(content); err != nil {
			_ = tmp.Close()
			return CheckResult{}, fmt.Errorf("knownhosts: write temp for verification: %w", err)
		}
		if err := tmp.Close(); err != nil {
			return CheckResult{}, fmt.Errorf("knownhosts: close temp for verification: %w", err)
		}
		verifyPath = tmpName
	}

	cb, err := xknownhosts.New(verifyPath)
	if err != nil {
		if strictParse {
			return CheckResult{}, fmt.Errorf("knownhosts: parse %s: %w", path, err)
		}
		return CheckResult{Status: CheckUnknown}, nil
	}
	// Pass a zero net.TCPAddr so host-key matching uses the canonical host:port
	// identically across transports.
	err = cb(addr, &net.TCPAddr{}, key)
	if err == nil {
		return CheckResult{Status: CheckMatched}, nil
	}
	var revErr *xknownhosts.RevokedError
	if errors.As(err, &revErr) {
		if verifyPath != path && revErr.Revoked.Filename == verifyPath {
			revErr.Revoked.Filename = path
		}
		return CheckResult{Status: CheckRevoked, Revoked: revErr}, nil
	}
	var ke *xknownhosts.KeyError
	if errors.As(err, &ke) {
		if len(ke.Want) > 0 {
			if verifyPath != path {
				for i := range ke.Want {
					if ke.Want[i].Filename == verifyPath {
						ke.Want[i].Filename = path
					}
				}
			}
			return CheckResult{Status: CheckMismatch, KeyErr: ke}, nil
		}
		return CheckResult{Status: CheckUnknown}, nil
	}
	return CheckResult{}, fmt.Errorf("knownhosts: verify %s against %s: %w", addr, path, err)
}

func mismatchError(res CheckResult) error {
	switch res.Status {
	case CheckRevoked:
		return fmt.Errorf("%w: %w", ErrHostKeyMismatch, res.Revoked)
	case CheckMismatch:
		return fmt.Errorf("%w: %w", ErrHostKeyMismatch, res.KeyErr)
	default:
		return nil
	}
}

// PinFile atomically ensures key is pinned for addr (canonical "host:port") in
// path under an exclusive file lock named lockName inside filepath.Dir(path).
//
// If path already contains a matching entry, PinFile is a no-op (stripping a
// leading UTF-8 BOM atomically if present). If path pins a different key or
// marks key @revoked, PinFile leaves path untouched and returns an error
// wrapping ErrHostKeyMismatch (and the underlying *xknownhosts.KeyError or
// *xknownhosts.RevokedError). Otherwise it appends xknownhosts.Line([addr], key)
// and replaces path atomically via tmpPattern.
func PinFile(path, lockName, tmpPattern, addr string, key ssh.PublicKey) error {
	if err := validateFileArgs(path, addr, key); err != nil {
		return err
	}

	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("knownhosts: mkdir %s: %w", dir, err)
	}
	if strings.TrimSpace(lockName) == "" {
		lockName = filepath.Base(path) + ".lock"
	}
	if strings.TrimSpace(tmpPattern) == "" {
		tmpPattern = filepath.Base(path) + ".*.tmp"
	}

	lockPath := filepath.Join(dir, lockName)
	guard, err := flock.Lock(lockPath, 0o600)
	if err != nil {
		return fmt.Errorf("knownhosts: lock %s: %w", lockPath, err)
	}
	defer guard.Release()

	existing, err := atomicfile.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("knownhosts: read %s: %w", path, err)
	}
	existing, hadUTF8BOM, isUTF16 := stripBOM(existing)
	if isUTF16 {
		return fmt.Errorf("knownhosts: %s uses unsupported UTF-16 encoding (BOM detected)", path)
	}

	if len(bytes.TrimSpace(existing)) > 0 {
		res, err := checkStripped(path, existing, hadUTF8BOM, addr, key, true, dir)
		if err != nil {
			return err
		}
		if res.Status == CheckMatched {
			if hadUTF8BOM {
				if err := atomicfile.Write(path, tmpPattern, existing, 0o600); err != nil {
					return fmt.Errorf("knownhosts: write atomic: %w", err)
				}
			}
			return nil
		}
		if merr := mismatchError(res); merr != nil {
			return merr
		}
	}

	line := xknownhosts.Line([]string{addr}, key) + "\n"
	out := make([]byte, 0, len(existing)+1+len(line))
	out = append(out, existing...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, line...)

	if err := atomicfile.Write(path, tmpPattern, out, 0o600); err != nil {
		return fmt.Errorf("knownhosts: write atomic: %w", err)
	}
	return nil
}

// Verify checks pub against an existing known_hosts file at path without
// modifying it. It returns nil if a matching pin exists, ErrHostKeyMismatch if
// path pins a different key or marks pub @revoked for target:port, or
// ErrHostKeyUnknown if path does not exist or has no pin for target:port.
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

	res, err := CheckFile(path, addr, pub, true)
	if err != nil {
		return err
	}
	if res.Status == CheckMatched {
		return nil
	}
	if merr := mismatchError(res); merr != nil {
		return merr
	}
	return ErrHostKeyUnknown
}

// Ensure pins hostKey for target (a single-label "<node>.tunn" host) and port
// in the OpenSSH known_hosts file at path.
//
// If path already contains a matching entry (plain or hashed), Ensure is a
// no-op and returns nil. If path already pins a different key or marks the key
// @revoked for target:port, Ensure leaves path untouched and returns
// ErrHostKeyMismatch. Otherwise, Ensure appends the canonical known_hosts line
// and replaces path atomically under an exclusive file lock.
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

	return PinFile(path, "known_hosts.lock", "known_hosts.*.tmp", addr, pub)
}
