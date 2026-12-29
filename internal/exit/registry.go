package exit

import (
	"sync"

	"github.com/quic-go/quic-go"
)

// Registry tracks active authenticated exit QUIC connections by the caller's
// SSH key SHA256 fingerprint so setKeys revocation can immediately terminate
// all live exit sessions belonging to a revoked key.
//
// Lock ordering: callers (such as innerServer.authExitConnWithRoute) may call Register
// while holding their own lock (e.g. innerServer.mu). Registry never invokes
// callbacks or closes connections while holding its internal mutex, so lock
// inversion / deadlock is impossible.
type Registry struct {
	mu   sync.Mutex
	byFP map[string]map[*quic.Conn]func()
}

// NewRegistry creates an empty exit connection registry.
func NewRegistry() *Registry {
	return &Registry{
		byFP: make(map[string]map[*quic.Conn]func()),
	}
}

// Register records conn under fp with an optional onRevoke callback (which
// typically sends CtrlNotice(NoticeRevoked) on Stream 0 and closes conn).
func (r *Registry) Register(fp string, conn *quic.Conn, onRevoke func()) {
	if r == nil || fp == "" || conn == nil {
		return
	}
	r.mu.Lock()
	m := r.byFP[fp]
	if m == nil {
		m = make(map[*quic.Conn]func())
		r.byFP[fp] = m
	}
	m[conn] = onRevoke
	r.mu.Unlock()
}

// Unregister removes conn from fp's active set.
func (r *Registry) Unregister(fp string, conn *quic.Conn) {
	if r == nil || fp == "" || conn == nil {
		return
	}
	r.mu.Lock()
	if m := r.byFP[fp]; m != nil {
		delete(m, conn)
		if len(m) == 0 {
			delete(r.byFP, fp)
		}
	}
	r.mu.Unlock()
}

// CloseByOwner removes and terminates every active exit connection owned by fp.
func (r *Registry) CloseByOwner(fp string) int {
	if r == nil || fp == "" {
		return 0
	}
	type entry struct {
		conn     *quic.Conn
		onRevoke func()
	}
	r.mu.Lock()
	m := r.byFP[fp]
	delete(r.byFP, fp)
	entries := make([]entry, 0, len(m))
	for c, fn := range m {
		entries = append(entries, entry{conn: c, onRevoke: fn})
	}
	r.mu.Unlock()

	for _, e := range entries {
		if e.onRevoke != nil {
			e.onRevoke()
		} else {
			_ = e.conn.CloseWithError(0, "revoked")
		}
	}
	return len(entries)
}

// Count returns the total number of currently registered exit connections.
func (r *Registry) Count() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	total := 0
	for _, m := range r.byFP {
		total += len(m)
	}
	return total
}
