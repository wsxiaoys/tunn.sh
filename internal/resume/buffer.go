package resume

// replayBuffer holds the bytes a side has produced locally (to send to the peer)
// that it may still need to replay after a reconnect, indexed by absolute stream
// offset. The caller (the session) guards it with its own mutex; this type is
// not safe for concurrent use on its own.
//
// buf holds bytes for offsets [start, start+len(buf)). The front is trimmed as
// the buffer is acknowledged (or, connected, capped to MaxBackup); the back
// grows as the local side writes.
type replayBuffer struct {
	buf   []byte
	start uint64 // absolute stream offset of buf[0]
}

// end returns the absolute offset one past the last retained byte.
func (b *replayBuffer) end() uint64 { return b.start + uint64(len(b.buf)) }

// size returns the number of retained bytes.
func (b *replayBuffer) size() int { return len(b.buf) }

// append adds locally produced bytes at the tail.
func (b *replayBuffer) append(p []byte) {
	b.buf = append(b.buf, p...)
}

// at returns a view of the retained bytes from absolute offset off to the end.
// off must be in [start, end].
func (b *replayBuffer) at(off uint64) []byte {
	i := off - b.start
	return b.buf[i:]
}

// trim drops retained bytes below floor (absolute offset). floor is clamped to
// [start, end]; trimming below start or above end is a no-op.
func (b *replayBuffer) trim(floor uint64) {
	if floor <= b.start {
		return
	}
	if floor > b.end() {
		floor = b.end()
	}
	k := floor - b.start
	b.buf = b.buf[k:]
	b.start = floor
	// Periodically reclaim the wasted prefix so a long-lived session does not
	// pin an ever-growing backing array.
	if cap(b.buf) > 2*len(b.buf)+4096 {
		b.buf = append([]byte(nil), b.buf...)
	}
}

// inbuf is the incoming byte queue: bytes received from the peer and not yet
// read by the local consumer. The caller guards it with its own mutex.
type inbuf struct {
	buf []byte
	off int // consumed prefix
}

// len returns the number of unread bytes.
func (b *inbuf) len() int { return len(b.buf) - b.off }

// push appends received bytes.
func (b *inbuf) push(p []byte) { b.buf = append(b.buf, p...) }

// inbufShrinkCap is the backing-array capacity above which a fully drained
// inbuf releases its array instead of retaining it. A transient burst (a fast
// sender filling the queue before a slow local consumer drains it) would
// otherwise pin its peak allocation for the life of the session.
const inbufShrinkCap = 64 << 10

// read copies up to len(p) unread bytes into p and reports how many were copied.
func (b *inbuf) read(p []byte) int {
	n := copy(p, b.buf[b.off:])
	b.off += n
	switch {
	case b.off == len(b.buf):
		// Fully drained: drop the consumed prefix and, when the backing array
		// is oversized, release it so a burst does not pin megabytes.
		if cap(b.buf) > inbufShrinkCap {
			b.buf = nil
		} else {
			b.buf = b.buf[:0]
		}
		b.off = 0
	case b.off > 0 && b.off >= cap(b.buf)/2:
		// Partially drained and the consumed prefix dominates the allocation:
		// reclaim it so a long-lived session does not pin an ever-growing array.
		b.buf = append([]byte(nil), b.buf[b.off:]...)
		b.off = 0
	}
	return n
}
