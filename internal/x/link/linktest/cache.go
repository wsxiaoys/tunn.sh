package linktest

import "sync"

// MemCacheStore is an in-memory link.CacheStore for unit and natlab tests.
type MemCacheStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

// NewMemCacheStore creates an empty in-memory CacheStore.
func NewMemCacheStore() *MemCacheStore {
	return &MemCacheStore{data: make(map[string][]byte)}
}

func (m *MemCacheStore) Load(namespace string) ([]byte, error) {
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

func (m *MemCacheStore) Update(namespace string, fn func(cur []byte) ([]byte, error)) error {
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

// SetRaw writes raw bytes directly to a cache namespace (e.g. to seed fixtures
// or test corrupt-JSON recovery).
func (m *MemCacheStore) SetRaw(namespace string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = make(map[string][]byte)
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	m.data[namespace] = cp
}
