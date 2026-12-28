package main

import (
	"io"
	"strings"
	"sync"
)

// Log source tags for the unified daemon log ring and daemon.log.
const (
	logSourceAll    = "all"
	logSourceNode   = "node"
	logSourceDevice = "device"
	logSourcePanel  = "panel"
	logSourceExpose = "expose"
)

type logEntry struct {
	source string
	line   string
}

func (e logEntry) format() string {
	if e.source == "" {
		return e.line
	}
	return "[" + e.source + "] " + e.line
}

func logSourceMatches(filter, source string) bool {
	if filter == "" || filter == logSourceAll {
		return true
	}
	return filter == source
}

type logSub struct {
	source string
	ch     chan string
}

// ── in-memory tagged log ring buffer ────────────────────────────────────────

type logRing struct {
	mu      sync.Mutex
	cap     int
	entries []logEntry
	partial string
	subs    map[*logSub]struct{}
}

func newLogRing(capacity int) *logRing {
	if capacity <= 0 {
		capacity = upLogRingCap
	}
	return &logRing{
		cap:     capacity,
		entries: make([]logEntry, 0, capacity),
		subs:    make(map[*logSub]struct{}),
	}
}

// Write appends untagged lines (defaulting to source "device" for standalone
// foreground `tunn up -f`).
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
		r.appendLocked(logEntry{source: logSourceDevice, line: line})
	}
	return len(p), nil
}

// Append records one tagged log line and fans it out to matching subscribers.
func (r *logRing) Append(source, line string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.appendLocked(logEntry{source: source, line: line})
}

func (r *logRing) appendLocked(e logEntry) {
	if len(r.entries) >= r.cap {
		copy(r.entries, r.entries[1:])
		r.entries[len(r.entries)-1] = e
	} else {
		r.entries = append(r.entries, e)
	}
	formatted := e.format()
	for sub := range r.subs {
		if !logSourceMatches(sub.source, e.source) {
			continue
		}
		select {
		case sub.ch <- formatted:
		default:
		}
	}
}

func (r *logRing) snapshotLocked(n int, source string) []string {
	if n <= 0 || len(r.entries) == 0 {
		return []string{}
	}
	matched := make([]string, 0, min(n, len(r.entries)))
	for _, e := range r.entries {
		if logSourceMatches(source, e.source) {
			matched = append(matched, e.format())
		}
	}
	if len(matched) > n {
		matched = matched[len(matched)-n:]
	}
	return matched
}

func (r *logRing) Snapshot(n int) []string {
	return r.SnapshotSource(n, logSourceAll)
}

func (r *logRing) SnapshotSource(n int, source string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshotLocked(n, source)
}

func (r *logRing) Subscribe(n int) ([]string, <-chan string, func()) {
	return r.SubscribeSource(n, logSourceAll)
}

func (r *logRing) SubscribeSource(n int, source string) ([]string, <-chan string, func()) {
	r.mu.Lock()
	initial := r.snapshotLocked(n, source)
	sub := &logSub{
		source: source,
		ch:     make(chan string, 256),
	}
	r.subs[sub] = struct{}{}
	r.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subs, sub)
			r.mu.Unlock()
		})
	}
	return initial, sub.ch, unsub
}

// TaggedWriter returns an io.Writer that buffers partial lines per source,
// appends completed lines to r with the given source tag, and writes
// "[<source>] <line>\n" to out (when non-nil).
func (r *logRing) TaggedWriter(source string, out io.Writer) io.Writer {
	return &taggedLogWriter{
		ring:   r,
		source: source,
		out:    out,
	}
}

type taggedLogWriter struct {
	mu      sync.Mutex
	ring    *logRing
	source  string
	out     io.Writer
	partial string
}

func (w *taggedLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := w.partial + string(p)
	for {
		idx := strings.IndexByte(s, '\n')
		if idx < 0 {
			w.partial = s
			break
		}
		line := strings.TrimSuffix(s[:idx], "\r")
		s = s[idx+1:]
		if w.ring != nil {
			w.ring.Append(w.source, line)
		}
		if w.out != nil {
			prefix := ""
			if w.source != "" {
				prefix = "[" + w.source + "] "
			}
			_, _ = io.WriteString(w.out, prefix+line+"\n")
		}
	}
	return len(p), nil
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
