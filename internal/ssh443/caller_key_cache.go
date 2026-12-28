package ssh443

import (
	"encoding/json"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"tunn.sh/internal/atomicfile"
	"tunn.sh/internal/env"
)

const callerKeyCacheFile = "caller-keys.json"

var callerKeyCacheMu sync.Mutex

// CanonicalRelayKey normalizes a relay host[:port] to a canonical lowercase
// host:port key (defaulting empty relay to "tunn.sh" and omitted port to "22").
func CanonicalRelayKey(relay string) string {
	relay = strings.TrimSpace(relay)
	if relay == "" {
		relay = "tunn.sh"
	}
	host, port := SplitRelay(relay)
	host = strings.TrimSpace(host)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		host = "tunn.sh"
	}
	port = strings.TrimSpace(port)
	if port == "" {
		port = "22"
	}
	return net.JoinHostPort(host, port)
}

// RelayKeyFromWSURL derives the canonical caller-key cache key from a :443
// WebSocket URL. Default-port WebSocket URLs (wss://<host>[:443] and
// ws://<host>[:80]) map to <host>:22 so :443 fallback and desktop Exit Node
// auth share the same cached caller key entry for a relay.
func RelayKeyFromWSURL(rawURL string) string {
	return CanonicalRelayKey(relayHostPortFromWSURL(rawURL))
}

func relayHostPortFromWSURL(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Host == "" {
		return "tunn.sh"
	}
	host, port := SplitRelay(u.Host)
	if len(host) >= 2 && host[0] == '[' && host[len(host)-1] == ']' {
		host = host[1 : len(host)-1]
	}
	if host == "" {
		return "tunn.sh"
	}
	defaultPort := "80"
	if strings.EqualFold(u.Scheme, "wss") {
		defaultPort = "443"
	}
	if port == "" || port == defaultPort {
		return host
	}
	return net.JoinHostPort(host, port)
}

func callerKeyCachePath(stateDir string) string {
	if strings.TrimSpace(stateDir) == "" {
		stateDir = env.StateDir()
	}
	return filepath.Join(stateDir, callerKeyCacheFile)
}

func readCallerKeyCacheLocked(path string) map[string]string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var m map[string]string
	if err := json.Unmarshal(b, &m); err != nil {
		return nil
	}
	return m
}

// LoadCachedCallerFP returns the last successfully authenticated caller
// public-key SHA-256 fingerprint for relay from stateDir (defaulting to
// env.StateDir() when empty), or "" if none is cached.
func LoadCachedCallerFP(stateDir, relay string) string {
	callerKeyCacheMu.Lock()
	defer callerKeyCacheMu.Unlock()
	m := readCallerKeyCacheLocked(callerKeyCachePath(stateDir))
	if len(m) == 0 {
		return ""
	}
	return strings.TrimSpace(m[CanonicalRelayKey(relay)])
}

// SaveCachedCallerFP atomically persists the caller public-key SHA-256
// fingerprint for relay in stateDir (mode 0600).
func SaveCachedCallerFP(stateDir, relay, fp string) error {
	fp = strings.TrimSpace(fp)
	if fp == "" {
		return ClearCachedCallerFP(stateDir, relay)
	}
	key := CanonicalRelayKey(relay)
	path := callerKeyCachePath(stateDir)

	callerKeyCacheMu.Lock()
	defer callerKeyCacheMu.Unlock()

	m := readCallerKeyCacheLocked(path)
	if m == nil {
		m = make(map[string]string, 1)
	}
	if m[key] == fp {
		return nil
	}
	m[key] = fp
	return writeCallerKeyCacheLocked(path, m)
}

// ClearCachedCallerFP removes any cached caller public-key fingerprint for
// relay in stateDir. It is a no-op when no entry is present.
func ClearCachedCallerFP(stateDir, relay string) error {
	key := CanonicalRelayKey(relay)
	path := callerKeyCachePath(stateDir)

	callerKeyCacheMu.Lock()
	defer callerKeyCacheMu.Unlock()

	m := readCallerKeyCacheLocked(path)
	if len(m) == 0 {
		return nil
	}
	if _, ok := m[key]; !ok {
		return nil
	}
	delete(m, key)
	return writeCallerKeyCacheLocked(path, m)
}

func writeCallerKeyCacheLocked(path string, m map[string]string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return atomicfile.Write(path, ".caller-keys-*.tmp", data, 0o600)
}
