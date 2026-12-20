// Package diag is the wire protocol for a tunn.sh diagnostic stream: a
// transport-agnostic echo-ping and bounded bandwidth session that the node
// serves identically over a direct QUIC leg (link.DirectFlagDiag), a
// peer-relay leg (spliced through R), and the central relay (proto.StreamDiag).
// One handler on the node therefore gives uniform continuous RTT/jitter and
// throughput measurement across every route, with no route-specific diag code.
//
// The protocol is a tiny length-framed binary exchange (type byte + 4-byte
// big-endian payload length + payload) and is standard-library only, so the
// static `tunn` client stays small. Both the server (Serve) and the caller
// (Conn) live here so the two ends cannot drift.
//
// A session is bounded on the node: Serve enforces a whole-session deadline
// (MaxSession) and each bandwidth phase is capped (MaxPhase), so a diagnostic
// stream can never pin a goroutine or act as an unbounded amplifier. The
// bandwidth phases are memory-only — an upload is discarded and a download is
// a reused zero-filled buffer — so neither end allocates per-byte.
package diag

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sort"
	"time"
)

const (
	// MaxSession bounds a whole diagnostic session on the node.
	MaxSession = 30 * time.Second
	// MaxPhase bounds one bandwidth phase (a hard server-side cap).
	MaxPhase = 5 * time.Second
	// DefaultPhase is a phase's length when the caller does not ask for one.
	DefaultPhase = 2 * time.Second
	// MaxPayload bounds one frame's payload: a ping's data or a data chunk.
	MaxPayload = 64 << 10
	// ResolveTimeout bounds the resolve metadata lookup. Because the resolve
	// signal op triggers a server-side wake (wakeOffline) for sleeping nodes,
	// it must exceed the server's wake wait (defaultWakeTimeout = 20s).
	ResolveTimeout = 25 * time.Second
)

// Stream is a live central-relay diagnostic stream. It is a half-closable
// duplex byte pipe, plus Reason, which reports any transport diagnostic (the
// relay's stderr) once the session has ended — the node's client being too old
// for StreamDiag surfaces there, so `tunn ping` can report it instead of a
// bare timeout.
type Stream interface {
	io.ReadWriteCloser
	CloseWrite() error
	Reason() string
}

// Frame types.
const (
	framePing   byte = 'P' // caller → node: 4-byte seq + opaque data; answered with a pong
	framePong   byte = 'p' // node → caller: the same payload echoed back
	frameBwUp   byte = 'U' // caller → node: 8-byte phase-ns; then data frames, then end
	frameBwDown byte = 'D' // caller → node: 8-byte phase-ns; node answers with data frames then end
	frameData   byte = 'd' // payload = bytes to count (upload) or discard (download)
	frameEnd    byte = 'e' // end of a data phase
	frameResult byte = 'r' // node → caller: 8-byte bytes + 8-byte duration-ns
	frameBye    byte = 'b' // caller → node: clean shutdown
)

// Result is the outcome of one bandwidth phase: the bytes moved and the
// measured wall-clock duration.
type Result struct {
	Bytes    int64
	Duration time.Duration
}

// Rate is the throughput in bytes per second, or 0 when the duration is not
// positive.
func (r Result) Rate() float64 {
	if r.Duration <= 0 {
		return 0
	}
	return float64(r.Bytes) / r.Duration.Seconds()
}

// Stats summarizes a run of ping samples.
type Stats struct {
	Count int           // samples that returned
	Lost  int           // samples that did not
	Min   time.Duration // fastest
	Avg   time.Duration // arithmetic mean
	P95   time.Duration // 95th percentile (nearest-rank)
}

// Summarize computes Stats from the returned round-trip samples and the number
// of lost probes. It does not mutate rtts.
func Summarize(rtts []time.Duration, lost int) Stats {
	s := Stats{Count: len(rtts), Lost: lost}
	if len(rtts) == 0 {
		return s
	}
	sorted := append([]time.Duration(nil), rtts...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	s.Min = sorted[0]
	var sum time.Duration
	for _, d := range sorted {
		sum += d
	}
	s.Avg = sum / time.Duration(len(sorted))
	idx := (95*len(sorted) + 99) / 100 // nearest-rank ceil(0.95*n)
	if idx < 1 {
		idx = 1
	}
	if idx > len(sorted) {
		idx = len(sorted)
	}
	s.P95 = sorted[idx-1]
	return s
}

// connect is the deadline surface a conn may offer; Serve and Conn use it when
// present (a net.Conn, a QUIC stream, a yamux stream) and fall back to the
// caller's own timeouts when not (an in-memory pipe in a test).
type deadlineConn interface {
	SetReadDeadline(time.Time) error
	SetWriteDeadline(time.Time) error
}

func setReadDeadline(w io.ReadWriteCloser, t time.Time) {
	if d, ok := w.(deadlineConn); ok {
		_ = d.SetReadDeadline(t)
	}
}

// ── framing ─────────────────────────────────────────────────────────────────

func writeFrame(w io.Writer, typ byte, payload []byte) error {
	if len(payload) > MaxPayload {
		return fmt.Errorf("diag: payload too large (%d)", len(payload))
	}
	var h [5]byte
	h[0] = typ
	binary.BigEndian.PutUint32(h[1:], uint32(len(payload)))
	if _, err := w.Write(h[:]); err != nil {
		return err
	}
	if len(payload) == 0 {
		return nil
	}
	_, err := w.Write(payload)
	return err
}

func readFrame(r io.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if n > MaxPayload {
		return 0, nil, fmt.Errorf("diag: frame too large (%d)", n)
	}
	if n == 0 {
		return h[0], nil, nil
	}
	p := make([]byte, n)
	if _, err := io.ReadFull(r, p); err != nil {
		return 0, nil, err
	}
	return h[0], p, nil
}

func phaseDuration(arg []byte) time.Duration {
	if len(arg) < 8 {
		return DefaultPhase
	}
	d := time.Duration(int64(binary.BigEndian.Uint64(arg)))
	switch {
	case d <= 0:
		return DefaultPhase
	case d > MaxPhase:
		return MaxPhase
	default:
		return d
	}
}

func encodeDuration(d time.Duration) []byte {
	b := make([]byte, 8)
	binary.BigEndian.PutUint64(b, uint64(d))
	return b
}

// ── node side ───────────────────────────────────────────────────────────────

// Serve runs the diagnostic handler on rw until the peer says bye, closes, or
// the session deadline fires. It is what the node runs for a diagnostic stream
// on every route. A returned error is the reason the session ended; a clean
// EOF or a bye is not an error the caller acts on differently.
func Serve(rw io.ReadWriteCloser) error {
	sessionEnd := time.Now().Add(MaxSession)
	setReadDeadline(rw, sessionEnd)
	for {
		setReadDeadline(rw, sessionEnd)
		typ, payload, err := readFrame(rw)
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return nil
			}
			return err
		}
		switch typ {
		case framePing:
			if err := writeFrame(rw, framePong, payload); err != nil {
				return err
			}
		case frameBwUp:
			if err := serveBwUp(rw, payload); err != nil {
				if errors.Is(err, errPhaseDesync) {
					// The caller overran its phase past the grace window,
					// leaving the read side mid-frame; the answer was already
					// sent, so end the session cleanly rather than read garbage.
					return nil
				}
				return err
			}
		case frameBwDown:
			if err := serveBwDown(rw, payload); err != nil {
				return err
			}
		case frameBye:
			return nil
		default:
			return fmt.Errorf("diag: unexpected frame %q", typ)
		}
	}
}

// errPhaseDesync reports that a bandwidth phase's read deadline fired while a
// frame was mid-flight, so the stream can no longer be framed (a byte stream
// cannot be resynchronized). It only happens for a caller that overruns the
// phase past the grace window; the node answers the phase and then ends the
// session.
var errPhaseDesync = errors.New("diag: caller overran the bandwidth phase")

// phaseGrace is added to a bandwidth phase's read deadline on the node: a
// well-behaved caller ends its send loop and writes its end frame at the phase
// length, so the extra grace absorbs the round-trip and jitter without ever
// cutting the caller off mid-frame. Only a caller that keeps sending past
// phase+grace hits the deadline (and is then terminated).
const phaseGrace = 2 * time.Second

// serveBwUp counts the bytes the caller sends for one bandwidth phase and
// answers a Result. The phase ends when the caller sends its end frame; the
// read deadline (the requested length plus phaseGrace) is the backstop against
// a caller that never stops. If that backstop fires it is reported as
// errPhaseDesync, since the stream is left mid-frame.
func serveBwUp(rw io.ReadWriteCloser, arg []byte) error {
	dur := phaseDuration(arg)
	start := time.Now()
	setReadDeadline(rw, start.Add(dur+phaseGrace))
	var n int64
	desync := false
	for {
		typ, p, err := readFrame(rw)
		if err != nil {
			desync = true // the deadline fired mid-frame (or the peer closed)
			break
		}
		if typ == frameEnd {
			break
		}
		if typ != frameData {
			return fmt.Errorf("diag: unexpected frame %q in bw-up", typ)
		}
		n += int64(len(p))
	}
	setReadDeadline(rw, time.Time{})
	if err := writeResult(rw, n, time.Since(start)); err != nil {
		return err
	}
	if desync {
		return errPhaseDesync
	}
	return nil
}

// serveBwDown streams zero-filled chunks for the requested phase length (capped
// at MaxPhase) and closes the phase with a frameEnd. The chunk is reused, so the
// phase allocates nothing per byte and can never amplify a small request into
// unbounded memory.
func serveBwDown(rw io.ReadWriteCloser, arg []byte) error {
	dur := phaseDuration(arg)
	chunk := make([]byte, MaxPayload)
	deadline := time.Now().Add(dur)
	for time.Now().Before(deadline) {
		if err := writeFrame(rw, frameData, chunk); err != nil {
			return err
		}
	}
	return writeFrame(rw, frameEnd, nil)
}

func writeResult(rw io.Writer, n int64, d time.Duration) error {
	var b [16]byte
	binary.BigEndian.PutUint64(b[0:], uint64(n))
	binary.BigEndian.PutUint64(b[8:], uint64(d))
	return writeFrame(rw, frameResult, b[:])
}

// ── caller side ─────────────────────────────────────────────────────────────

// Conn is the caller's end of a diagnostic session on a stream.
type Conn struct {
	rw  io.ReadWriteCloser
	seq uint32
}

// NewConn wraps a diagnostic stream.
func NewConn(rw io.ReadWriteCloser) *Conn { return &Conn{rw: rw} }

// Ping sends one echo probe carrying payload and returns its round-trip time.
// The probe is validated to be echoed byte-for-byte, so a stale or reordered
// reply is an error, not a bogus sample.
func (c *Conn) Ping(payload []byte) (time.Duration, error) {
	if len(payload) > MaxPayload-4 {
		return 0, fmt.Errorf("diag: ping payload too large (%d)", len(payload))
	}
	p := make([]byte, 4+len(payload))
	binary.BigEndian.PutUint32(p, c.seq)
	copy(p[4:], payload)
	start := time.Now()
	if err := writeFrame(c.rw, framePing, p); err != nil {
		return 0, err
	}
	typ, got, err := readFrame(c.rw)
	if err != nil {
		return 0, err
	}
	if typ != framePong {
		return 0, fmt.Errorf("diag: ping answered with frame %q", typ)
	}
	if len(got) != len(p) || binary.BigEndian.Uint32(got) != c.seq || !bytesEqual(got[4:], payload) {
		return 0, errors.New("diag: ping echo mismatch")
	}
	rtt := time.Since(start)
	if rtt <= 0 {
		// Windows monotonic clock ticks can be coarser than a loopback round-trip.
		rtt = time.Nanosecond
	}
	c.seq++
	return rtt, nil
}

// BwUp measures upload throughput: it streams data frames for dur (capped at
// MaxPhase), closes the phase, and returns the node's count.
func (c *Conn) BwUp(dur time.Duration) (Result, error) {
	if dur <= 0 || dur > MaxPhase {
		dur = DefaultPhase
	}
	if err := writeFrame(c.rw, frameBwUp, encodeDuration(dur)); err != nil {
		return Result{}, err
	}
	chunk := make([]byte, MaxPayload)
	deadline := time.Now().Add(dur)
	for time.Now().Before(deadline) {
		if err := writeFrame(c.rw, frameData, chunk); err != nil {
			return Result{}, fmt.Errorf("diag: bw-up send: %w", err)
		}
	}
	if err := writeFrame(c.rw, frameEnd, nil); err != nil {
		return Result{}, fmt.Errorf("diag: bw-up end: %w", err)
	}
	typ, p, err := readFrame(c.rw)
	if err != nil {
		return Result{}, fmt.Errorf("diag: bw-up result: %w", err)
	}
	if typ != frameResult || len(p) < 16 {
		return Result{}, fmt.Errorf("diag: bw-up answered with frame %q", typ)
	}
	return Result{
		Bytes:    int64(binary.BigEndian.Uint64(p[0:])),
		Duration: time.Duration(int64(binary.BigEndian.Uint64(p[8:]))),
	}, nil
}

// BwDown measures download throughput: it asks the node for a phase of dur
// (capped at MaxPhase) and counts the bytes it receives until the node closes
// the phase.
func (c *Conn) BwDown(dur time.Duration) (Result, error) {
	if dur <= 0 || dur > MaxPhase {
		dur = DefaultPhase
	}
	if err := writeFrame(c.rw, frameBwDown, encodeDuration(dur)); err != nil {
		return Result{}, err
	}
	start := time.Now()
	var n int64
	for {
		typ, p, err := readFrame(c.rw)
		if err != nil {
			return Result{}, err
		}
		if typ == frameEnd {
			break
		}
		if typ != frameData {
			return Result{}, fmt.Errorf("diag: bw-down got frame %q", typ)
		}
		n += int64(len(p))
	}
	return Result{Bytes: n, Duration: time.Since(start)}, nil
}

// Bye ends the session cleanly so the node's handler returns without waiting
// for the session deadline.
func (c *Conn) Bye() error { return writeFrame(c.rw, frameBye, nil) }

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
