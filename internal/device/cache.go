// Package device provides tunn.sh's host-side device defaults and adapters for
// the link stack: file-backed and in-memory CacheStore implementations,
// TUNN_* environment resolution, room fallback from $StateDir/daemon.json,
// netmon NetMonitor adapter, and tuned UDP socket creation.
package device

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"tunn.sh/internal/flock"
	"tunn.sh/internal/x/link"
)

var (
	_ link.CacheStore = (*FileStore)(nil)
	_ link.CacheStore = (*MemStore)(nil)
)

// FileStore is a link.CacheStore backed by per-namespace JSON files
// (<dir>/<namespace>.json) with cross-process flock serialization and atomic
// temp-file rename (with Windows share-violation retry).
type FileStore struct {
	dir string
}

// NewFileStore returns a FileStore rooted at dir. If dir is empty, it returns
// nil (disabling persistence).
func NewFileStore(dir string) *FileStore {
	if dir == "" {
		return nil
	}
	return &FileStore{dir: dir}
}

func (s *FileStore) pathFor(namespace string) string {
	return filepath.Join(s.dir, namespace+".json")
}

// Load returns the raw bytes stored for namespace, or (nil, nil) if the file
// does not exist.
func (s *FileStore) Load(namespace string) ([]byte, error) {
	if s == nil {
		return nil, nil
	}
	b, err := os.ReadFile(s.pathFor(namespace))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	return b, nil
}

// Update serializes a read-modify-write on <dir>/<namespace>.json with an
// exclusive flock on <path>.lock and atomically renames the updated temp file
// into place with 0600 permissions. Returning (nil, nil) from fn is a no-op.
func (s *FileStore) Update(namespace string, fn func(cur []byte) ([]byte, error)) error {
	if s == nil {
		return nil
	}
	path := s.pathFor(namespace)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	if guard, err := flock.Lock(path+".lock", 0o600); err == nil {
		defer guard.Release()
	}
	cur, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		cur = nil
	}
	next, err := fn(cur)
	if err != nil || next == nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), namespace+"-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(next); err != nil {
		_ = tmp.Close()
		_ = os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	_ = os.Chmod(name, 0o600)
	// On Windows, os.Open opens without FILE_SHARE_DELETE, so a concurrent
	// reader can briefly cause MoveFileEx to fail with sharing/access errors.
	// Retry briefly before giving up.
	const renameAttempts = 10
	var renameErr error
	for attempt := range renameAttempts {
		if attempt > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		if renameErr = os.Rename(name, path); renameErr == nil {
			return nil
		}
	}
	_ = os.Remove(name)
	return renameErr
}

// MemStore is a concurrency-safe in-memory link.CacheStore for embedded
// callers (libtunn) and unit tests.
type MemStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

// NewMemStore returns an empty in-memory CacheStore.
func NewMemStore() *MemStore {
	return &MemStore{data: make(map[string][]byte)}
}

// Load returns a copy of the bytes stored for namespace, or (nil, nil) if absent.
func (m *MemStore) Load(namespace string) ([]byte, error) {
	if m == nil {
		return nil, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	b, ok := m.data[namespace]
	if !ok {
		return nil, nil
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	return cp, nil
}

// Update atomically reads, transforms, and replaces the bytes for namespace.
// Returning (nil, nil) from fn leaves the stored value untouched.
func (m *MemStore) Update(namespace string, fn func(cur []byte) ([]byte, error)) error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var cur []byte
	if b, ok := m.data[namespace]; ok {
		cur = make([]byte, len(b))
		copy(cur, b)
	}
	next, err := fn(cur)
	if err != nil || next == nil {
		return err
	}
	if m.data == nil {
		m.data = make(map[string][]byte)
	}
	cp := make([]byte, len(next))
	copy(cp, next)
	m.data[namespace] = cp
	return nil
}
