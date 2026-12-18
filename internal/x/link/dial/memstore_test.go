package dial

import "sync"

// memCacheStore is an in-memory link.CacheStore for dial unit tests.
type memCacheStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func newMemCacheStore() *memCacheStore {
	return &memCacheStore{data: make(map[string][]byte)}
}

func (m *memCacheStore) Load(namespace string) ([]byte, error) {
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

func (m *memCacheStore) Update(namespace string, fn func(cur []byte) ([]byte, error)) error {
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

func (m *memCacheStore) setRaw(namespace string, b []byte) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = make(map[string][]byte)
	}
	cp := make([]byte, len(b))
	copy(cp, b)
	m.data[namespace] = cp
}
