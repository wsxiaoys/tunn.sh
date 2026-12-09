package muxer

import "sync"

// hubRegistry caches persistent per-socket muxer hubs keyed by socket path.
type hubRegistry[H any] struct {
	mu      sync.Mutex
	hubs    map[string]*H
	closeFn func(*H)
}

func newHubRegistry[H any](closeFn func(*H)) *hubRegistry[H] {
	return &hubRegistry[H]{
		hubs:    map[string]*H{},
		closeFn: closeFn,
	}
}

func (r *hubRegistry[H]) forKey(key string, newHub func(string) *H) *H {
	r.mu.Lock()
	defer r.mu.Unlock()
	if h, ok := r.hubs[key]; ok {
		return h
	}
	h := newHub(key)
	r.hubs[key] = h
	return h
}

func (r *hubRegistry[H]) closeKey(key string) {
	r.mu.Lock()
	h, ok := r.hubs[key]
	if ok {
		delete(r.hubs, key)
	}
	r.mu.Unlock()
	if ok && r.closeFn != nil {
		r.closeFn(h)
	}
}

func (r *hubRegistry[H]) reset() {
	r.mu.Lock()
	hubs := make([]*H, 0, len(r.hubs))
	for k, h := range r.hubs {
		hubs = append(hubs, h)
		delete(r.hubs, k)
	}
	r.mu.Unlock()
	if r.closeFn == nil {
		return
	}
	for _, h := range hubs {
		r.closeFn(h)
	}
}

func (r *hubRegistry[H]) len() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.hubs)
}

// hubConnSlot manages the double-checked-locking lifecycle of one active
// persistent hub connection. Embedding it in a hub struct provides mu, conn,
// and connectMu while letting the hub use mu for its own cached state.
type hubConnSlot[C any] struct {
	connectMu sync.Mutex

	mu     sync.Mutex
	conn   *C
	synced bool
}

func (s *hubConnSlot[C]) live(done func(*C) <-chan struct{}) (*C, bool) {
	s.mu.Lock()
	c := s.conn
	synced := s.synced
	s.mu.Unlock()
	if c != nil && synced {
		select {
		case <-done(c):
		default:
			return c, true
		}
	}
	return nil, false
}

func (s *hubConnSlot[C]) set(c *C) {
	s.mu.Lock()
	s.conn = c
	s.synced = true
	s.mu.Unlock()
}

func (s *hubConnSlot[C]) clear(c *C) {
	s.mu.Lock()
	if s.conn == c {
		s.conn = nil
		s.synced = false
	}
	s.mu.Unlock()
}

func (s *hubConnSlot[C]) ensure(done func(*C) <-chan struct{}, dial func() (*C, error), start func(*C)) (*C, error) {
	if c, ok := s.live(done); ok {
		return c, nil
	}
	s.connectMu.Lock()
	defer s.connectMu.Unlock()
	if c, ok := s.live(done); ok {
		return c, nil
	}
	c, err := dial()
	if err != nil {
		return nil, err
	}
	s.set(c)
	if start != nil {
		start(c)
	}
	return c, nil
}

func (s *hubConnSlot[C]) closeConn(fn func(*C)) {
	s.connectMu.Lock()
	defer s.connectMu.Unlock()
	s.mu.Lock()
	c := s.conn
	s.conn = nil
	s.synced = false
	s.mu.Unlock()
	if c != nil {
		fn(c)
	}
}
