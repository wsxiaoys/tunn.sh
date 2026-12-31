package interedge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"
)

// A splice is one yamux stream on an inter-edge session. The
// caller's edge (A) opens it and writes one Open line; the holding edge (B)
// re-checks the grant against its own store, opens the node stream
// and answers one Result line. Only on ResultOK does A accept the caller's
// channel; after the two lines neither edge parses a byte.

// KindExposeHTTP is the Open.Kind used to forward a public expose HTTP/WS/SSE
// request from the ingress edge to the edge holding the active expose route
// (Target carries the normalized host label).
const KindExposeHTTP = "expose-http"

// Open is the first line A writes on a splice stream: which node, for which
// caller, in which room, and the stream kind (e.g. proto.StreamSSH or
// KindExposeHTTP).
type Open struct {
	Room   string `json:"room"`
	Target string `json:"target"` // the node's member key, or host label for KindExposeHTTP
	Kind   string `json:"kind"`
	Caller string `json:"caller"` // the caller's member key, re-checked by B
}

// Results B answers to an Open.
const (
	ResultOK             = "ok"               // the node stream is open; raw bytes follow both ways
	ResultOffline        = "offline"          // B does not hold the node (a stale lease)
	ResultUnsupported    = "unsupported"      // the node does not serve the kind
	ResultDenied         = "denied"           // B's store does not allow the caller on the node
	ResultUnavailable    = "unavailable"      // B could not read its store: no answer about the caller
	ResultTooManyStreams = "too-many-streams" // the node is at its concurrent data stream limit
)

// OpenTimeout bounds the open exchange: reading the Open line on B, and
// waiting for the Result on A.
const OpenTimeout = 10 * time.Second

// maxLine bounds an Open or Result line. Member keys are authorized_keys
// lines, so an RSA caller and target take most of it.
const maxLine = 8192

// SpliceRequest describes an outbound inter-edge splice stream to open on a
// pooled session.
type SpliceRequest struct {
	EdgeAddr string
	EdgeID   string // optional expected peer edge ID; if set, mismatches evict & retry once
	Open     Open
	Payload  []byte        // optional initial payload written via OpenAndWriteBounded
	Control  bool          // true -> ControlSession, false -> DataSession
	Timeout  time.Duration // <= 0 defaults to OpenTimeout
}

// AbortStream ends c in both directions at once. hashicorp/yamux v0.1.2 has no
// stream reset: Close only sends a FIN (and wakes a blocked Write), while a
// Read blocked on the stream keeps waiting for the far side's FIN. Expiring
// deadlines before Close wakes any blocked Read immediately even if yamux
// sendClose stalls on ConnectionWriteTimeout (hashicorp/yamux#192).
func AbortStream(c io.Closer) {
	if c == nil {
		return
	}
	if d, ok := c.(interface{ SetDeadline(time.Time) error }); ok {
		_ = d.SetDeadline(time.Unix(1, 0))
	} else if d, ok := c.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = d.SetReadDeadline(time.Unix(1, 0))
	}
	_ = c.Close()
}

func isTimeoutError(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, yamux.ErrTimeout) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isSessionError(sess *yamux.Session, err error) bool {
	if sess.IsClosed() {
		return true
	}
	return errors.Is(err, yamux.ErrSessionShutdown) ||
		errors.Is(err, yamux.ErrRemoteGoAway) ||
		errors.Is(err, yamux.ErrConnectionReset) ||
		errors.Is(err, yamux.ErrStreamsExhausted) ||
		errors.Is(err, net.ErrClosed)
}

// DialSplice opens a splice stream to req.EdgeAddr, writes req.Open (plus any
// optional pipelined req.Payload), and reads the holding edge's Result line.
//
// It retries once if the pooled session identifies a different peer EdgeID than
// req.EdgeID (closing the mismatched session and, once the redial confirms the
// address rolled over to a different edge ID, sweeping any remaining cached
// sessions for the old edge) or if a non-timeout session error occurs. For
// striped data sessions (Control: false), the stripe index is pinned across
// retry attempts and re-looked up under p.mu so attempt 1 redials the same
// slot instead of stepping onto another stale stripe. Per-stream deadline
// expirations and caller cancellations abort only the single stream and never
// close the shared inter-edge yamux session.
//
// On ResultOK, DialSplice clears the stream deadline and returns
// (st, edgeID, ResultOK, nil). On any non-ResultOK remote answer, DialSplice
// aborts the stream and returns (nil, edgeID, result, nil).
func (p *Pool) DialSplice(ctx context.Context, req SpliceRequest) (st *yamux.Stream, edgeID, result string, err error) {
	if p == nil {
		return nil, "", "", errors.New("inter-edge pool unavailable")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = OpenTimeout
	}
	payload := bytes.Clone(req.Payload)

	stripeIdx := -1
	if !req.Control {
		if err := ctx.Err(); err != nil {
			return nil, "", "", err
		}
		stripeIdx, err = p.nextDataStripe(req.EdgeAddr)
		if err != nil {
			return nil, "", "", err
		}
	}

	var mismatchedEdge string
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, "", "", err
		}
		var sess *Session
		if req.Control {
			sess, err = p.ControlSession(ctx, req.EdgeAddr)
		} else {
			sess, err = p.dataSessionAt(ctx, req.EdgeAddr, stripeIdx)
		}
		if err != nil {
			return nil, "", "", err
		}
		// Only sweep remaining stripes + control slot for mismatchedEdge once
		// attempt 1's fresh redial proves req.EdgeAddr actually rolled over to
		// a different edge ID. If sess.Edge == mismatchedEdge, the caller held
		// a stale lease and sibling stripes must remain untouched.
		if attempt > 0 && mismatchedEdge != "" && sess.Edge != mismatchedEdge {
			p.evictEdge(req.EdgeAddr, mismatchedEdge)
		}
		// If the pooled session points to a different (e.g. draining) edge ID
		// that previously bound req.EdgeAddr, close only this slot's session on
		// attempt 0 so attempt 1 redials the same slot to confirm whether
		// req.EdgeAddr rolled over.
		if req.EdgeID != "" && sess.Edge != req.EdgeID {
			if attempt == 0 {
				mismatchedEdge = sess.Edge
				_ = sess.Close()
				continue
			}
			return nil, "", "", fmt.Errorf("inter-edge peer mismatch at %s: got %s, want %s", req.EdgeAddr, sess.Edge, req.EdgeID)
		}

		// Apply only the stream-level timeout as the yamux deadline and let
		// OpenAndWriteBounded / context.AfterFunc enforce ctx cancellation and
		// deadline. Clamping the yamux deadline to ctx.Deadline() races yamux's
		// timer against ctx's own timer, allowing ReadResult to return
		// yamux.ErrTimeout before ctx.Err() becomes context.DeadlineExceeded.
		deadline := time.Now().Add(timeout)
		st, err = OpenAndWriteBounded(ctx, sess.Session, deadline, func(st *yamux.Stream) error {
			if err := WriteOpen(st, req.Open); err != nil {
				return err
			}
			if len(payload) > 0 {
				_, err := st.Write(payload)
				return err
			}
			return nil
		})
		if err != nil {
			if ctx.Err() != nil {
				return nil, "", "", ctx.Err()
			}
			if !isTimeoutError(err) && isSessionError(sess.Session, err) {
				_ = sess.Close()
				if attempt == 0 {
					continue
				}
			}
			return nil, "", "", err
		}

		_ = st.SetReadDeadline(deadline)
		// Bind a loop-local variable for the AfterFunc closure; capturing the
		// named return parameter st races with returning nil on ctx cancel and
		// can pass (*yamux.Stream)(nil) to AbortStream.
		stream := st
		stopCancel := context.AfterFunc(ctx, func() {
			AbortStream(stream)
		})
		result, err = ReadResult(st)
		if err != nil {
			if stopCancel() {
				AbortStream(st)
			} else {
				_ = st.SetDeadline(time.Unix(1, 0))
			}
			if ctx.Err() != nil {
				return nil, "", "", ctx.Err()
			}
			if !isTimeoutError(err) && isSessionError(sess.Session, err) {
				_ = sess.Close()
				if attempt == 0 {
					continue
				}
			}
			return nil, "", "", err
		}
		if !stopCancel() {
			_ = st.SetDeadline(time.Unix(1, 0))
			return nil, "", "", ctx.Err()
		}
		if result != ResultOK {
			AbortStream(st)
			return nil, sess.Edge, result, nil
		}
		_ = st.SetDeadline(time.Time{})
		return st, sess.Edge, result, nil
	}
	return nil, "", "", errors.New("inter-edge splice failed")
}

// OpenAndWriteBounded opens a yamux stream on sess and runs writeFn(st) while
// enforcing both ctx cancellation and deadline even when hashicorp/yamux#192
// causes Session.OpenStream (sendWindowUpdate) or Stream.Write to block inside
// Session.waitForSendErr (which ignores SetWriteDeadline while sendWindow > 0
// and stalls up to ConnectionWriteTimeout).
//
// On error, OpenAndWriteBounded cleans up any opened stream (asynchronously if
// the yamux call is still blocked in waitForSendErr, so the caller never stalls
// another ConnectionWriteTimeout in Stream.Close). On success, st's write
// deadline is cleared before returning.
func OpenAndWriteBounded(ctx context.Context, sess *yamux.Session, deadline time.Time, writeFn func(st *yamux.Stream) error) (*yamux.Stream, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var timer *time.Timer
	var timerC <-chan time.Time
	if !deadline.IsZero() {
		delay := time.Until(deadline)
		if delay <= 0 {
			return nil, yamux.ErrTimeout
		}
		timer = time.NewTimer(delay)
		defer timer.Stop()
		timerC = timer.C
	}

	type result struct {
		st  *yamux.Stream
		err error
	}
	var (
		curStream atomic.Pointer[yamux.Stream]
		aborted   atomic.Bool
	)
	done := make(chan result, 1)
	go func() {
		st, err := sess.OpenStream()
		if err != nil {
			done <- result{err: err}
			return
		}
		_ = st.SetWriteDeadline(deadline)
		curStream.Store(st)
		if aborted.Load() {
			done <- result{st: st, err: yamux.ErrTimeout}
			return
		}
		if writeFn != nil {
			if err := writeFn(st); err != nil {
				done <- result{st: st, err: err}
				return
			}
		}
		done <- result{st: st}
	}()

	abortAsync := func() {
		aborted.Store(true)
		if st := curStream.Load(); st != nil {
			_ = st.SetDeadline(time.Now())
		}
		go func() {
			res := <-done
			if res.st != nil {
				_ = res.st.SetDeadline(time.Now())
				_ = res.st.Close()
			}
		}()
	}

	select {
	case res := <-done:
		if res.err != nil {
			if res.st != nil {
				_ = res.st.SetDeadline(time.Now())
				if errors.Is(res.err, yamux.ErrConnectionWriteTimeout) {
					go func() { _ = res.st.Close() }()
				} else {
					_ = res.st.Close()
				}
			}
			return nil, res.err
		}
		if err := ctx.Err(); err != nil {
			_ = res.st.SetDeadline(time.Now())
			_ = res.st.Close()
			return nil, err
		}
		_ = res.st.SetWriteDeadline(time.Time{})
		return res.st, nil
	case <-ctx.Done():
		abortAsync()
		return nil, ctx.Err()
	case <-timerC:
		abortAsync()
		return nil, yamux.ErrTimeout
	}
}

// WriteOpen writes o as one line.
func WriteOpen(w io.Writer, o Open) error {
	b, _ := json.Marshal(o)
	_, err := w.Write(append(b, '\n'))
	return err
}

// ReadOpen reads an Open line from r without consuming anything after it.
func ReadOpen(r io.Reader) (Open, error) {
	line, err := readLine(r)
	if err != nil {
		return Open{}, err
	}
	var o Open
	if err := json.Unmarshal(line, &o); err != nil {
		return Open{}, fmt.Errorf("splice open: %w", err)
	}
	return o, nil
}

// WriteResult writes one of the Result* words as a line.
func WriteResult(w io.Writer, result string) error {
	_, err := io.WriteString(w, result+"\n")
	return err
}

// ReadResult reads a Result line from r without consuming anything after it.
func ReadResult(r io.Reader) (string, error) {
	line, err := readLine(r)
	if err != nil {
		return "", err
	}
	switch s := string(line); s {
	case ResultOK, ResultOffline, ResultUnsupported, ResultDenied, ResultUnavailable, ResultTooManyStreams:
		return s, nil
	default:
		return "", fmt.Errorf("splice: unknown result %q", s)
	}
}

// readLine reads one line byte by byte, so the bytes that follow it stay in
// r for the relay.
func readLine(r io.Reader) ([]byte, error) {
	var line []byte
	b := make([]byte, 1)
	for {
		if _, err := io.ReadFull(r, b); err != nil {
			return nil, fmt.Errorf("splice: %w", err)
		}
		if b[0] == '\n' {
			return line, nil
		}
		if len(line) >= maxLine {
			return nil, errors.New("splice: line too long")
		}
		line = append(line, b[0])
	}
}
