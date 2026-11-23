// Package auth implements the authorized_keys-style key allowlist.
package auth

import (
	"bufio"
	"bytes"
	"os"
	"sync"
	"time"

	"github.com/charmbracelet/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// Allowlist authorizes public keys by SHA256 fingerprint. It reloads the
// backing file when its mtime or size changes, so edits take effect without a
// restart. An empty path accepts every key (open proxy; dev only).
type Allowlist struct {
	path string

	mu      sync.Mutex
	modTime time.Time
	size    int64
	keys    map[string]struct{}
}

// New returns an Allowlist backed by path.
func New(path string) *Allowlist {
	return &Allowlist{path: path}
}

// Open reports whether path is empty, i.e. every key is accepted.
func (a *Allowlist) Open() bool { return a.path == "" }

// Contains reports whether key is authorized.
func (a *Allowlist) Contains(key ssh.PublicKey) bool {
	if a.Open() {
		return true
	}
	fp := gossh.FingerprintSHA256(key)

	a.mu.Lock()
	defer a.mu.Unlock()

	// Reload on mtime/size change (best effort; errors keep the old set).
	if info, err := os.Stat(a.path); err == nil {
		if !info.ModTime().Equal(a.modTime) || info.Size() != a.size {
			if keys, err := load(a.path); err == nil {
				a.keys = keys
				a.modTime = info.ModTime()
				a.size = info.Size()
			}
		}
	}
	_, ok := a.keys[fp]
	return ok
}

func load(path string) (map[string]struct{}, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	keys := make(map[string]struct{})
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		pk, _, _, _, err := gossh.ParseAuthorizedKey(line)
		if err != nil {
			continue
		}
		keys[gossh.FingerprintSHA256(pk)] = struct{}{}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return keys, nil
}

// Count returns the number of loaded fingerprints. It triggers a load if the
// allowlist has not been read yet.
func (a *Allowlist) Count() int {
	if a.Open() {
		return 0
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.keys == nil {
		if info, err := os.Stat(a.path); err == nil {
			if keys, err := load(a.path); err == nil {
				a.keys = keys
				a.modTime = info.ModTime()
				a.size = info.Size()
			}
		}
	}
	return len(a.keys)
}

// Path returns the configured allowlist path.
func (a *Allowlist) Path() string { return a.path }
