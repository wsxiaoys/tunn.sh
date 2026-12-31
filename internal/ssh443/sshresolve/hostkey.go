package sshresolve

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/crypto/ssh"
	xknownhosts "golang.org/x/crypto/ssh/knownhosts"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/ssh443"
)

// RelayKnownHostsFileName is the basename of the managed relay known_hosts
// file inside DataDir. It is kept separate from Host *.tunn's
// <DataDir>/known_hosts and never mutates ~/.ssh/known_hosts.
const RelayKnownHostsFileName = "relay_known_hosts"

var (
	// ErrRelayHostKeyMismatch is returned when the relay presents a host key
	// that differs from a pinned entry in known_hosts or relay_known_hosts.
	ErrRelayHostKeyMismatch = errors.New("sshresolve: relay host key mismatch")
	// ErrRelayHostKeyUnknown is returned when StrictHostKeyChecking=yes (or no
	// DataDir is available to pin) and the relay's host key is not in any
	// configured known_hosts file.
	ErrRelayHostKeyUnknown = errors.New("sshresolve: relay host key unknown")
)

var (
	utf8BOM    = []byte{0xEF, 0xBB, 0xBF}
	utf16LEBOM = []byte{0xFF, 0xFE}
	utf16BEBOM = []byte{0xFE, 0xFF}
)

// RelayKnownHostsPath returns the managed relay known_hosts file path under
// dataDir, or "" if dataDir is empty or whitespace-only.
func RelayKnownHostsPath(dataDir string) string {
	if strings.TrimSpace(dataDir) == "" {
		return ""
	}
	return filepath.Join(dataDir, RelayKnownHostsFileName)
}

type hostKeyPolicy int

const (
	hostKeyPolicyAcceptNew hostKeyPolicy = iota
	hostKeyPolicyStrict
	hostKeyPolicyIgnore
)

func parseStrictHostKeyChecking(val string) hostKeyPolicy {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case "no", "off":
		return hostKeyPolicyIgnore
	case "yes":
		return hostKeyPolicyStrict
	default:
		// "accept-new", "ask", "", or unrecognized: Option A unattended policy
		// verifies against existing known_hosts and atomically pins unknown
		// hosts into <DataDir>/relay_known_hosts.
		return hostKeyPolicyAcceptNew
	}
}

type relayHostKeyConfig struct {
	policy              hostKeyPolicy
	knownHostsFiles     []string
	relayKnownHostsPath string
	targetAddr          string
}

func isNullKnownHostsPath(p string) bool {
	s := strings.TrimSpace(p)
	if s == "" {
		return true
	}
	return strings.EqualFold(s, "none") || s == "/dev/null" || strings.EqualFold(s, "nul")
}

func buildRelayHostKeyConfig(sshg ssh443.SSHGConfig, sshgOK bool, home, dataDir, host, port string) relayHostKeyConfig {
	if port == "" {
		port = "22"
	}
	normHost := strings.ToLower(strings.TrimSpace(host))
	targetAddr := net.JoinHostPort(normHost, port)
	relayKH := RelayKnownHostsPath(dataDir)

	var policy hostKeyPolicy
	if sshgOK {
		policy = parseStrictHostKeyChecking(sshg.StrictHostKeyChecking)
	} else {
		policy = hostKeyPolicyAcceptNew
	}

	var candidates []string
	seen := make(map[string]struct{})
	addPath := func(raw string) {
		if isNullKnownHostsPath(raw) {
			return
		}
		expanded := ssh443.ExpandSSHPathTokens(strings.TrimSpace(raw), home, host, port)
		if isNullKnownHostsPath(expanded) {
			return
		}
		clean := filepath.Clean(expanded)
		if _, dup := seen[clean]; dup {
			return
		}
		seen[clean] = struct{}{}
		candidates = append(candidates, clean)
	}

	if sshgOK {
		for _, p := range sshg.UserKnownHostsFiles {
			addPath(p)
		}
		for _, p := range sshg.GlobalKnownHostsFiles {
			addPath(p)
		}
	} else if home != "" {
		addPath(filepath.Join(home, ".ssh", "known_hosts"))
	}
	if relayKH != "" {
		addPath(relayKH)
	}

	return relayHostKeyConfig{
		policy:              policy,
		knownHostsFiles:     candidates,
		relayKnownHostsPath: relayKH,
		targetAddr:          targetAddr,
	}
}

func buildRelayHostKeyCallback(cfg relayHostKeyConfig) ssh.HostKeyCallback {
	if cfg.policy == hostKeyPolicyIgnore {
		return func(string, net.Addr, ssh.PublicKey) error { return nil }
	}
	return func(hostname string, _ net.Addr, key ssh.PublicKey) error {
		if key == nil {
			return errors.New("sshresolve: relay presented nil host key")
		}
		addr := cfg.targetAddr
		if addr == "" {
			addr = hostname
		}
		return verifyRelayHostKey(cfg, addr, key)
	}
}

type khCheckResult int

const (
	khUnknown khCheckResult = iota
	khMatched
	khMismatch
)

func checkSingleKnownHostsFile(path, addr string, key ssh.PublicKey, strictParse bool) (khCheckResult, *xknownhosts.KeyError, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) || (!strictParse && os.IsPermission(err)) {
			return khUnknown, nil, nil
		}
		return khUnknown, nil, fmt.Errorf("sshresolve: read known_hosts %s: %w", path, err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return khUnknown, nil, nil
	}
	if bytes.HasPrefix(raw, utf16LEBOM) || bytes.HasPrefix(raw, utf16BEBOM) {
		if strictParse {
			return khUnknown, nil, fmt.Errorf("sshresolve: %s uses unsupported UTF-16 encoding (BOM detected)", path)
		}
		return khUnknown, nil, nil
	}
	verifyPath := path
	if bytes.HasPrefix(raw, utf8BOM) {
		tmp, err := os.CreateTemp("", "relay_known_hosts.bom-*.tmp")
		if err != nil {
			return khUnknown, nil, fmt.Errorf("sshresolve: temp file for BOM verification: %w", err)
		}
		tmpName := tmp.Name()
		defer os.Remove(tmpName)
		if _, err := tmp.Write(raw[len(utf8BOM):]); err != nil {
			_ = tmp.Close()
			return khUnknown, nil, err
		}
		if err := tmp.Close(); err != nil {
			return khUnknown, nil, err
		}
		verifyPath = tmpName
	}

	cb, err := xknownhosts.New(verifyPath)
	if err != nil {
		if strictParse {
			return khUnknown, nil, fmt.Errorf("sshresolve: parse %s: %w", path, err)
		}
		return khUnknown, nil, nil
	}
	// Pass a zero net.TCPAddr so host-key matching uses the canonical target
	// host:port identically over both direct :22 and :443 WebSocket transports.
	err = cb(addr, &net.TCPAddr{}, key)
	if err == nil {
		return khMatched, nil, nil
	}
	var revErr *xknownhosts.RevokedError
	if errors.As(err, &revErr) {
		return khMismatch, nil, fmt.Errorf("%w: host key for %s (%s) is revoked in %s",
			ErrRelayHostKeyMismatch, xknownhosts.Normalize(addr), ssh.FingerprintSHA256(key), path)
	}
	var ke *xknownhosts.KeyError
	if errors.As(err, &ke) {
		if len(ke.Want) > 0 {
			return khMismatch, ke, nil
		}
		return khUnknown, nil, nil
	}
	return khUnknown, nil, fmt.Errorf("sshresolve: verify %s against %s: %w", addr, path, err)
}

func formatMismatchError(addr string, presented ssh.PublicKey, ke *xknownhosts.KeyError, fallbackPath string) error {
	hostLabel := xknownhosts.Normalize(addr)
	var expected []string
	var source string
	if ke != nil && len(ke.Want) > 0 {
		for _, w := range ke.Want {
			if w.Key != nil {
				expected = append(expected, fmt.Sprintf("%s %s", w.Key.Type(), ssh.FingerprintSHA256(w.Key)))
			}
			if source == "" && w.Filename != "" {
				source = fmt.Sprintf("%s:%d", w.Filename, w.Line)
			}
		}
	}
	if source == "" {
		source = fallbackPath
	}
	if len(expected) == 0 {
		return fmt.Errorf("%w: host %s presented %s %s which does not match %s — refusing to connect",
			ErrRelayHostKeyMismatch, hostLabel, presented.Type(), ssh.FingerprintSHA256(presented), source)
	}
	return fmt.Errorf("%w: host %s presented %s %s, expected %s (from %s) — possible MITM or relay key rotation; remove the stale entry if the key change is expected",
		ErrRelayHostKeyMismatch, hostLabel, presented.Type(), ssh.FingerprintSHA256(presented), strings.Join(expected, ", "), source)
}

func verifyRelayHostKey(cfg relayHostKeyConfig, addr string, key ssh.PublicKey) error {
	var (
		matched           bool
		firstMismatch     *xknownhosts.KeyError
		firstMismatchPath string
	)
	relayClean := ""
	if cfg.relayKnownHostsPath != "" {
		relayClean = filepath.Clean(cfg.relayKnownHostsPath)
	}
	for _, p := range cfg.knownHostsFiles {
		strictParse := relayClean != "" && filepath.Clean(p) == relayClean
		res, ke, err := checkSingleKnownHostsFile(p, addr, key, strictParse)
		if err != nil {
			return err
		}
		switch res {
		case khMatched:
			matched = true
		case khMismatch:
			if firstMismatch == nil {
				firstMismatch = ke
				firstMismatchPath = p
			}
		}
	}
	if matched {
		return nil
	}
	if firstMismatch != nil {
		return formatMismatchError(addr, key, firstMismatch, firstMismatchPath)
	}

	// Host is unknown across all configured known_hosts files.
	if cfg.policy == hostKeyPolicyStrict {
		return fmt.Errorf("%w: host %s (%s %s) is not in known_hosts (StrictHostKeyChecking=yes)",
			ErrRelayHostKeyUnknown, xknownhosts.Normalize(addr), key.Type(), ssh.FingerprintSHA256(key))
	}
	if cfg.relayKnownHostsPath == "" {
		return fmt.Errorf("%w: host %s (%s %s) is unknown and cannot be pinned (no data dir)",
			ErrRelayHostKeyUnknown, xknownhosts.Normalize(addr), key.Type(), ssh.FingerprintSHA256(key))
	}
	return pinRelayHostKey(cfg.relayKnownHostsPath, addr, key)
}

// pinRelayHostKey atomically appends a canonical known_hosts line for addr and
// key to path under an exclusive file lock. If path was concurrently populated
// with a matching key it is a no-op; if it pins a different key, it fails
// closed with ErrRelayHostKeyMismatch without overwriting.
func pinRelayHostKey(path, addr string, key ssh.PublicKey) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("sshresolve: mkdir %s: %w", dir, err)
	}
	lockPath := filepath.Join(dir, RelayKnownHostsFileName+".lock")
	guard, err := flock.Lock(lockPath, 0o600)
	if err != nil {
		return fmt.Errorf("sshresolve: lock %s: %w", lockPath, err)
	}
	defer guard.Release()

	existing, err := os.ReadFile(path)
	exists := true
	if err != nil {
		if os.IsNotExist(err) {
			exists = false
			existing = nil
		} else {
			return fmt.Errorf("sshresolve: read %s: %w", path, err)
		}
	}

	if bytes.HasPrefix(existing, utf16LEBOM) || bytes.HasPrefix(existing, utf16BEBOM) {
		return fmt.Errorf("sshresolve: %s uses unsupported UTF-16 encoding (BOM detected)", path)
	}
	hadUTF8BOM := bytes.HasPrefix(existing, utf8BOM)
	if hadUTF8BOM {
		existing = existing[len(utf8BOM):]
	}

	if exists && len(bytes.TrimSpace(existing)) > 0 {
		res, ke, cerr := checkSingleKnownHostsFile(path, addr, key, true)
		if cerr != nil {
			return cerr
		}
		switch res {
		case khMatched:
			if hadUTF8BOM {
				return atomicfile.Write(path, RelayKnownHostsFileName+".*.tmp", existing, 0o600)
			}
			return nil
		case khMismatch:
			return formatMismatchError(addr, key, ke, path)
		}
	}

	line := xknownhosts.Line([]string{addr}, key) + "\n"
	out := make([]byte, 0, len(existing)+1+len(line))
	out = append(out, existing...)
	if len(out) > 0 && out[len(out)-1] != '\n' {
		out = append(out, '\n')
	}
	out = append(out, line...)

	if err := atomicfile.Write(path, RelayKnownHostsFileName+".*.tmp", out, 0o600); err != nil {
		return fmt.Errorf("sshresolve: write %s: %w", path, err)
	}
	return nil
}
