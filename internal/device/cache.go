// Package device provides tunn.sh's host-side device defaults and adapters for
// the link stack: file-backed and in-memory CacheStore implementations,
// TUNN_* environment resolution, room fallback from $StateDir/daemon.json,
// netmon NetMonitor adapter, and tuned UDP socket creation.
package device

import (
	"errors"
	"os"
	"path/filepath"
	"sync"

	"tunn.sh/internal/atomicfile"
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
	b, err := atomicfile.ReadFile(s.pathFor(namespace))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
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
	guard, err := flock.Lock(path+".lock", 0o600)
	if err != nil {
		return err
	}
	defer guard.Release()
	cur, err := atomicfile.ReadFile(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		cur = nil
	}
	next, err := fn(cur)
	if err != nil || next == nil {
		return err
	}
	return atomicfile.WriteManaged(path, namespace+"-*.tmp", next, 0o600)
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
