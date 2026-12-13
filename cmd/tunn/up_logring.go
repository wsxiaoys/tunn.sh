package main

import (
	"io"
	"strings"
	"sync"
)

// ── in-memory log ring buffer ───────────────────────────────────────────────

type logRing struct {
	mu      sync.Mutex
	cap     int
	lines   []string
	partial string
	subs    map[chan string]struct{}
}

func newLogRing(capacity int) *logRing {
	if capacity <= 0 {
		capacity = upLogRingCap
	}
	return &logRing{
		cap:   capacity,
		lines: make([]string, 0, capacity),
		subs:  make(map[chan string]struct{}),
	}
}

func (r *logRing) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	s := r.partial + string(p)
	for {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			r.partial = s
			break
		}
		line := strings.TrimSuffix(s[:idx], "\r")
		s = s[idx+1:]
		r.appendLocked(line)
	}
	return len(p), nil
}

func (r *logRing) appendLocked(line string) {
	if len(r.lines) >= r.cap {
		copy(r.lines, r.lines[1:])
		r.lines[len(r.lines)-1] = line
	} else {
		r.lines = append(r.lines, line)
	}
	for ch := range r.subs {
		select {
		case ch <- line:
		default:
		}
	}
}

func (r *logRing) snapshotLocked(n int) []string {
	if n <= 0 || len(r.lines) == 0 {
		return []string{}
	}
	start := 0
	if len(r.lines) > n {
		start = len(r.lines) - n
	}
	out := make([]string, len(r.lines)-start)
	copy(out, r.lines[start:])
	return out
}

func (r *logRing) Snapshot(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked(n)
}

func (r *logRing) Subscribe(n int) ([]string, <-chan string, func()) {
	r.mu.Lock()
	initial := r.snapshotLocked(n)
	ch := make(chan string, 256)
	r.subs[ch] = struct{}{}
	r.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subs, ch)
			r.mu.Unlock()
		})
	}
	return initial, ch, unsub
}

type syncWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (sw *syncWriter) Write(p []byte) (int, error) {
	sw.mu.Lock()
	defer sw.mu.Unlock()
	return sw.w.Write(p)
}
