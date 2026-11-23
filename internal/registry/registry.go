// Package registry tracks per-key bandwidth limiters and live connection
// counts. It is the in-memory, ephemeral state described in the PRD (D8).
package registry

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"
)

// DefaultBurst is the token bucket size. It is roughly one io.Copy buffer so
// that short bursts are smoothed without meaningfully inflating throughput.
const DefaultBurst = 32 * 1024

// Config configures a Registry.
type Config struct {
	// DownBytesPerSec caps server -> client throughput per key. Zero disables.
	DownBytesPerSec float64
	// UpBytesPerSec caps client -> server throughput per key. Zero disables.
	UpBytesPerSec float64
	// Burst is the token bucket burst in bytes. Defaults to DefaultBurst.
	Burst int
	// MaxConns is the max concurrent authenticated connections per key.
	// Defaults to 1.
	MaxConns int
}

// Key is the shared, per-fingerprint state. All channels of all connections
// belonging to a key draw from the same limiter pair (Plan A, D3).
type Key struct {
	Fingerprint string

	// Down limits server -> client; Up limits client -> server.
	Down *rate.Limiter
	Up   *rate.Limiter

	// conns is the number of authenticated SSH transports, guarded by
	// Registry.mu. forwards and the byte counters are touched on the data path
	// and are therefore atomic.
	conns     int
	forwards  atomic.Int64
	downBytes atomic.Int64
	upBytes   atomic.Int64

	// dests breaks traffic down by destination host, guarded by destMu.
	destMu sync.Mutex
	dests  map[string]*Dest
}

// MaxDests bounds the per-key destination table. When full, the least
// recently used idle host is evicted.
const MaxDests = 256

// Dest is the per-destination-host traffic counter for one key.
type Dest struct {
	Host string

	active   atomic.Int64 // live channels to this host
	opened   atomic.Int64 // channels ever opened to this host
	down, up atomic.Int64 // cumulative bytes
	lastSeen atomic.Int64 // unix nanos of the last open/close/traffic
}

// AddDown records bytes received from the destination.
func (d *Dest) AddDown(n int64) { d.down.Add(n); d.touch() }

// AddUp records bytes sent to the destination.
func (d *Dest) AddUp(n int64) { d.up.Add(n); d.touch() }

// Close marks one channel to the destination as finished.
func (d *Dest) Close() { d.active.Add(-1); d.touch() }

func (d *Dest) touch() { d.lastSeen.Store(time.Now().UnixNano()) }

// OpenDest registers a new channel to host and returns its counter. The
// caller must call Close on the returned Dest when the channel ends.
func (k *Key) OpenDest(host string) *Dest {
	k.destMu.Lock()
	defer k.destMu.Unlock()
	if k.dests == nil {
		k.dests = make(map[string]*Dest)
	}
	d := k.dests[host]
	if d == nil {
		if len(k.dests) >= MaxDests {
			k.evictLocked()
		}
		d = &Dest{Host: host}
		k.dests[host] = d
	}
	d.active.Add(1)
	d.opened.Add(1)
	d.touch()
	return d
}

// evictLocked drops the least recently seen idle destination.
func (k *Key) evictLocked() {
	var victim string
	var oldest int64
	for h, d := range k.dests {
		if d.active.Load() > 0 {
			continue
		}
		if ls := d.lastSeen.Load(); victim == "" || ls < oldest {
			victim, oldest = h, ls
		}
	}
	if victim != "" {
		delete(k.dests, victim)
	}
}

// DestStats is a read-only snapshot of one destination host.
type DestStats struct {
	Host      string
	Active    int64
	Opened    int64
	DownBytes int64
	UpBytes   int64
	LastSeen  time.Time
}

// Dests returns a snapshot of the key's destinations, sorted by host.
func (k *Key) Dests() []DestStats {
	k.destMu.Lock()
	defer k.destMu.Unlock()
	out := make([]DestStats, 0, len(k.dests))
	for _, d := range k.dests {
		out = append(out, DestStats{
			Host:      d.Host,
			Active:    d.active.Load(),
			Opened:    d.opened.Load(),
			DownBytes: d.down.Load(),
			UpBytes:   d.up.Load(),
			LastSeen:  time.Unix(0, d.lastSeen.Load()),
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Host < out[j].Host })
	return out
}

// AddForward adjusts the count of live direct-tcpip channels for the key.
func (k *Key) AddForward(delta int64) { k.forwards.Add(delta) }

// Forwards returns the number of live direct-tcpip channels for the key.
func (k *Key) Forwards() int64 { return k.forwards.Load() }

// AddDown records bytes copied server -> client through this key.
func (k *Key) AddDown(n int64) { k.downBytes.Add(n) }

// AddUp records bytes copied client -> server through this key.
func (k *Key) AddUp(n int64) { k.upBytes.Add(n) }

// Registry is a concurrency-safe map of fingerprint -> *Key.
type Registry struct {
	cfg Config

	mu   sync.Mutex
	keys map[string]*Key
}

// New returns a Registry. Zero/invalid fields fall back to sane defaults.
func New(cfg Config) *Registry {
	if cfg.Burst <= 0 {
		cfg.Burst = DefaultBurst
	}
	if cfg.MaxConns <= 0 {
		cfg.MaxConns = 1
	}
	return &Registry{
		cfg:  cfg,
		keys: make(map[string]*Key),
	}
}

// newLimiter builds a limiter at bps bytes/sec. The initial full burst is
// drained so that measured throughput reflects the configured rate rather than
// getting a free head start.
func (r *Registry) newLimiter(bps float64) *rate.Limiter {
	if bps <= 0 {
		return nil
	}
	l := rate.NewLimiter(rate.Limit(bps), r.cfg.Burst)
	l.AllowN(time.Now(), r.cfg.Burst)
	return l
}

// Acquire registers one authenticated connection for the fingerprint. It
// returns the key state and true when under the concurrency cap; otherwise it
// returns false and the caller must refuse the connection.
func (r *Registry) Acquire(fingerprint string) (*Key, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	k := r.keys[fingerprint]
	if k == nil {
		k = &Key{
			Fingerprint: fingerprint,
			Down:        r.newLimiter(r.cfg.DownBytesPerSec),
			Up:          r.newLimiter(r.cfg.UpBytesPerSec),
		}
		r.keys[fingerprint] = k
	}
	if k.conns >= r.cfg.MaxConns {
		return k, false
	}
	k.conns++
	return k, true
}

// Release drops one authenticated connection for the fingerprint. The
// limiters are intentionally retained so a reconnect doesn't reset the token
// history.
func (r *Registry) Release(fingerprint string) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if k := r.keys[fingerprint]; k != nil && k.conns > 0 {
		k.conns--
	}
}

// Get returns the key state, if any.
func (r *Registry) Get(fingerprint string) (*Key, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.keys[fingerprint]
	return k, ok
}

// DestsFor returns the destination breakdown for one fingerprint.
func (r *Registry) DestsFor(fingerprint string) []DestStats {
	k, ok := r.Get(fingerprint)
	if !ok {
		return nil
	}
	return k.Dests()
}

// Stats is a read-only snapshot of one key's live state.
type Stats struct {
	Fingerprint     string
	Conns           int
	Forwards        int64
	DownBytesPerSec float64
	UpBytesPerSec   float64

	// DownBytes / UpBytes are cumulative counters, used by the UI to derive
	// live throughput by sampling over time.
	DownBytes int64
	UpBytes   int64
}

// StatsFor returns a snapshot of one key's live state.
func (r *Registry) StatsFor(fingerprint string) (Stats, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	k, ok := r.keys[fingerprint]
	if !ok {
		return Stats{Fingerprint: fingerprint}, false
	}
	return r.statsLocked(k), true
}

func (r *Registry) statsLocked(k *Key) Stats {
	return Stats{
		Fingerprint:     k.Fingerprint,
		Conns:           k.conns,
		Forwards:        k.forwards.Load(),
		DownBytesPerSec: limiterRate(k.Down),
		UpBytesPerSec:   limiterRate(k.Up),
		DownBytes:       k.downBytes.Load(),
		UpBytes:         k.upBytes.Load(),
	}
}

// Snapshot returns a sorted snapshot of all known keys.
func (r *Registry) Snapshot() []Stats {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]Stats, 0, len(r.keys))
	for _, k := range r.keys {
		out = append(out, r.statsLocked(k))
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].Fingerprint < out[j].Fingerprint
	})
	return out
}

// Limits returns the configured per-direction byte rates.
func (r *Registry) Limits() (down, up float64) {
	return r.cfg.DownBytesPerSec, r.cfg.UpBytesPerSec
}

// MaxConns returns the configured concurrency cap.
func (r *Registry) MaxConns() int { return r.cfg.MaxConns }

func limiterRate(l *rate.Limiter) float64 {
	if l == nil {
		return 0
	}
	return float64(l.Limit())
}
