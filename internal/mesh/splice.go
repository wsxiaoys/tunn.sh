package mesh

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/metrics"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

// relayDrain is how long a relay waits, once the node's side has ended, for
// the caller to finish its side before both are closed.
const relayDrain = 5 * time.Second

// nodeOpenTimeout bounds writing the stream header (and optional pipelined
// payload) on a node tunnel inside openNode. Kept strictly below
// interedge.OpenTimeout (10s) so a half-open or stalled node tunnel fails fast
// cleanly without triggering an inter-edge splice timeout. It is a variable so
// tests can shorten it.
var nodeOpenTimeout = 3 * time.Second

// Target is a node Resolve authorized a caller to reach: held by this edge,
// or by the edge its lease names.
type Target struct {
	host   string // as the caller named it, for errors
	room   string
	key    string // the node's member key
	caller string // the caller's member key, re-checked by a holding edge
	region string // holding edge's region (m.region when held locally)

	node  *Node      // held here; nil when another edge holds it
	lease *nodeLease // the holding edge, when node is nil
}

// Room is the id of the room the grant was read from.
func (t *Target) Room() string { return t.room }

// NodeKey is the target node's member key.
func (t *Target) NodeKey() string { return t.key }

// LeaseEpoch returns the registration epoch of the remote lease this target
// was resolved from, or "" when this edge holds the node locally.
func (t *Target) LeaseEpoch() string {
	if t.lease != nil {
		return string(t.lease.Epoch)
	}
	return ""
}

// Serves reports whether the node accepts streams of kind: as its tunnel
// said in its hello, or, held elsewhere, as its lease records.
func (t *Target) Serves(kind string) bool {
	if t.node != nil {
		return t.node.Serves(kind)
	}
	return slices.Contains(t.lease.Kinds, kind)
}

// acceptsStream reports whether a node whose advertised capabilities match
// serves may accept a server-opened stream of kind. Every kind requires
// explicit advertisement via serves(kind) except proto.StreamRelay: advertising
// StreamRelay signals willingness to serve as an in-room peer relay R (and exit
// node) and is omitted when --peer-relay=false, while every node advertising
// proto.StreamPunch still accepts StreamRelay with Role "target" so callers can
// reach it via AMP or an in-room peer relay.
func acceptsStream(serves func(string) bool, kind string) bool {
	if kind == proto.StreamRelay {
		return serves(proto.StreamRelay) || serves(proto.StreamPunch)
	}
	return serves(kind)
}

// Candidates returns the node's current direct-link candidates (ip:port):
// read off the node when this edge holds it (so a live refresh is seen at
// once), else the lease the holding edge wrote (so a caller on any edge
// resolves them). Empty when the node reports none. It is metadata only — the
// relay never carries direct-link bytes — so a caller can try the candidates
// directly and fall back to the relay.
func (t *Target) Candidates() []link.Candidate {
	if t.node != nil {
		return t.node.Candidates()
	}
	if t.lease != nil {
		return t.lease.Candidates
	}
	return nil
}

// HostKey returns the node's inner SSH host key (authorized_keys format), for
// a caller to pin the node's QUIC certificate on a direct link: read off the
// node when this edge holds it, else the lease the holding edge wrote. Empty
// when the node reported none.
func (t *Target) HostKey() string {
	if t.node != nil {
		return t.node.HostKey
	}
	if t.lease != nil {
		return t.lease.HostKey
	}
	return ""
}

// NAT returns the node's NAT classification: read off the node when this edge
// holds it, else the lease the holding edge wrote. Empty when unreported.
func (t *Target) NAT() string {
	if t.node != nil {
		return t.node.NAT()
	}
	if t.lease != nil {
		return t.lease.NAT
	}
	return ""
}

// Region returns the region of the edge holding the node ("" when unset).
func (t *Target) Region() string {
	if t.node != nil {
		return t.region
	}
	if t.lease != nil {
		return t.lease.Region
	}
	return ""
}

// Streams returns the stream kinds the node serves: read off the node when
// this edge holds it, else the lease the holding edge wrote.
func (t *Target) Streams() []string {
	if t.node != nil {
		return t.node.Kinds
	}
	if t.lease != nil {
		return t.lease.Kinds
	}
	return nil
}

func (m *Mesh) offline(t *Target) error {
	if since, ok := m.nodes.lastSeen(t.key); ok {
		if age := time.Since(since); age >= time.Second {
			return fmt.Errorf("%s: %w for %s", t.host, ErrOffline, shortAgo(age))
		}
	}
	return fmt.Errorf("%s: %w", t.host, ErrOffline)
}

// shortAgo formats d as a compact one- or two-unit duration: seconds below a
// minute ("30s"), minutes below an hour ("10m"), hours and minutes below a day
// ("2h5m"), and days and hours at a day or more ("1d2h").
func shortAgo(d time.Duration) string {
	sec := int64(d / time.Second)
	switch {
	case sec < 60:
		return fmt.Sprintf("%ds", sec)
	case sec < 3600:
		return fmt.Sprintf("%dm", sec/60)
	case sec < 86400:
		h, m := sec/3600, (sec%3600)/60
		if m == 0 {
			return fmt.Sprintf("%dh", h)
		}
		return fmt.Sprintf("%dh%dm", h, m)
	default:
		days, h := sec/86400, (sec%86400)/3600
		if h == 0 {
			return fmt.Sprintf("%dd", days)
		}
		return fmt.Sprintf("%dd%dh", days, h)
	}
}

func errUnsupported(kind string) error {
	return fmt.Errorf("%w: the node's tunn client is too old for %s streams; update it", ErrUnsupported, kind)
}

// Unsupported is errUnsupported, for a caller that checks a target's Serves
// itself — the punch command, before it reads the caller's request — and
// reports the refusal exactly as Open would.
func Unsupported(kind string) error { return errUnsupported(kind) }

// Stream is a confirmed stream to a node: opened on its tunnel when this
// edge holds it, else spliced through the holding edge. tunn.sh never looks
// inside: the bytes are an inner SSH connection or a Noise session,
// end-to-end encrypted either way.
type Stream struct {
	st         io.ReadWriteCloser // the node stream, shaped where it is opened (openNode); or the splice
	node       *Node              // held here, and counts the bytes; nil when spliced (the holding edge counts)
	splicedOut *atomic.Int64      // the mesh's count of live spliced-out streams, when node is nil
	metrics    *metrics.Metrics
}

// Open opens a stream of kind (e.g. proto.StreamSSH) to t and
// confirms it, so a caller's channel is accepted only once the node is
// reached. A local target is today's path: a stream on the node's
// tunnel with its header. A remote one is a splice: the holding edge
// re-checks the grant and opens the node stream, and A gets its answer; on
// offline (a stale lease) the lease is read again and the splice retried
// once if it now names another edge or a newer registration.
//
// The errors are those callers already map: ErrOffline, ErrDenied,
// ErrUnsupported, ErrTooManyStreams, and store.ErrUnavailable. Close a Stream
// that is not relayed.
func (m *Mesh) Open(ctx context.Context, t *Target, kind string) (*Stream, error) {
	return m.OpenWithPayload(ctx, t, kind, nil)
}

// OpenWithPayload is Open with the caller's bounded first request line written
// right behind the open, on the same stream. Open sends nothing after the
// open, so a cross-edge caller (StreamPunch / StreamRelay) pays an extra
// inter-edge round trip: it writes nothing until the holding edge answers
// ResultOK. Pipelining payload lets the holding edge forward it to the node the
// moment it has opened the node stream, so the caller's first byte and the
// node's first reply cost one inter-edge round trip, not two. payload is a
// line already framed for the node (a PunchReq / RelayControl line); the edges
// never look inside it. On a stale lease the retry replays open + payload.
func (m *Mesh) OpenWithPayload(ctx context.Context, t *Target, kind string, payload []byte) (*Stream, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if t.node != nil {
		return m.openLocal(ctx, t, t.node, kind, payload)
	}
	if !acceptsStream(t.Serves, kind) {
		return nil, errUnsupported(kind)
	}
	l := *t.lease
	for retried := false; ; retried = true {
		st, result, err := m.splice(ctx, l, t, kind, payload)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			slog.Warn("inter-edge splice dial failed", "edge", l.EdgeID, "addr", l.EdgeAddr, "err", err)
			return nil, m.offline(t)
		}
		switch result {
		case interedge.ResultOK:
			return &Stream{st: st, splicedOut: &m.splicedOut, metrics: m.Metrics}, nil
		case interedge.ResultDenied:
			return nil, ErrDenied
		case interedge.ResultUnsupported:
			return nil, errUnsupported(kind)
		case interedge.ResultUnavailable:
			return nil, store.ErrUnavailable
		case interedge.ResultTooManyStreams:
			return nil, ErrTooManyStreams
		}
		// Offline: the lease was stale. The node may have moved, here or
		// to another edge; this edge never deletes a lease it does not hold,
		// but it drops the registration from its presence view.
		if m.nodes.forget(t.key, l.Epoch) {
			m.nodeChanged(t.room, t.key)
		}
		if retried {
			return nil, m.offline(t)
		}
		if n := m.node(t.room, t.key); n != nil {
			return m.openLocal(ctx, t, n, kind, payload)
		}
		next, ok := m.nodes.holder(t.key)
		if !ok || (next.EdgeID == l.EdgeID && next.Epoch <= l.Epoch) {
			return nil, m.offline(t)
		}
		l = next
	}
}

// openLocal opens a stream of kind to t on node n's tunnel.
func (m *Mesh) openLocal(ctx context.Context, t *Target, n *Node, kind string, payload []byte) (*Stream, error) {
	st, err := m.openNode(ctx, n, kind, payload)
	if err != nil {
		if errors.Is(err, errNodeGone) {
			return nil, m.offline(t)
		}
		return nil, err
	}
	return &Stream{st: st, node: n, metrics: m.Metrics}, nil
}

var errNodeGone = errors.New("node tunnel closed")

// openNode opens a stream of kind on n's tunnel, writes its header, then
// payload behind it when set. It is the one place a node stream is opened (a
// local session, the holding edge of a splice), so for data streams
// (StreamSSH, StreamSSHResume) it enforces the per-node concurrent stream cap
// (MaxNodeDataStreams) and shapes the stream against n's shared per-node rate
// limiter (m.NodeRate), on the holding edge only. Signaling and diagnostic
// streams are neither capped nor shaped.
func (m *Mesh) openNode(ctx context.Context, n *Node, kind string, payload []byte) (io.ReadWriteCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !acceptsStream(n.Serves, kind) {
		return nil, errUnsupported(kind)
	}
	data := isDataStream(kind)
	if data && !n.acquireDataStream(MaxNodeDataStreams) {
		return nil, ErrTooManyStreams
	}
	st, err := n.sess.OpenStream()
	if err != nil {
		if data {
			n.releaseDataStream()
		}
		return nil, errNodeGone
	}
	deadline := time.Now().Add(nodeOpenTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = st.SetWriteDeadline(deadline)
	stopCancel := context.AfterFunc(ctx, func() {
		_ = st.SetWriteDeadline(time.Now())
	})
	if err := proto.WriteStreamHeader(st, kind); err != nil {
		stopCancel()
		abort(st)
		if data {
			n.releaseDataStream()
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errNodeGone
	}
	if len(payload) > 0 {
		if _, err := st.Write(payload); err != nil {
			stopCancel()
			abort(st)
			if data {
				n.releaseDataStream()
			}
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			return nil, errNodeGone
		}
	}
	if !stopCancel() {
		abort(st)
		if data {
			n.releaseDataStream()
		}
		return nil, ctx.Err()
	}
	_ = st.SetWriteDeadline(time.Time{})
	if !data {
		return st, nil
	}
	lim, slice := n.limiter(m.NodeRate, m.NodeBurst)
	return &trackedStream{st: shapeWithLimiterMetrics(st, lim, slice, m.Metrics), node: n}, nil
}

func isSpliceTimeoutError(err error) bool {
	if errors.Is(err, os.ErrDeadlineExceeded) || errors.Is(err, yamux.ErrTimeout) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func isSpliceSessionError(sess *yamux.Session, err error) bool {
	if sess.IsClosed() {
		return true
	}
	return errors.Is(err, yamux.ErrSessionShutdown) ||
		errors.Is(err, yamux.ErrConnectionReset) ||
		errors.Is(err, yamux.ErrStreamsExhausted) ||
		errors.Is(err, net.ErrClosed)
}

// splice opens a stream to the edge holding l's node and asks it for the
// node: the result is B's answer, err a failure to reach B at all. payload, if
// set, is written right behind the open, so B forwards it to the node as soon
// as it has opened the node stream (one inter-edge round trip, not two).
//
// Per-stream deadline expirations and caller cancellations only abort the
// single stream; they never close the shared inter-edge yamux session, which
// is closed only on actual session/transport errors, peer mismatch, or yamux
// keepalive failure.
func (m *Mesh) splice(ctx context.Context, l nodeLease, t *Target, kind string, payload []byte) (*yamux.Stream, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		var (
			sess *interedge.Session
			err  error
		)
		if isDataStream(kind) {
			sess, err = m.peers.DataSession(ctx, l.EdgeAddr)
		} else {
			sess, err = m.peers.ControlSession(ctx, l.EdgeAddr)
		}
		if err != nil {
			return nil, "", err
		}
		// If the pooled session points to a different (e.g. draining) edge ID
		// that previously bound l.EdgeAddr, close it so Pool.Session redials
		// the new edge holding the lease instead of routing to the old edge.
		if l.EdgeID != "" && sess.Edge != l.EdgeID {
			_ = sess.Close()
			if attempt == 0 {
				continue
			}
			return nil, "", fmt.Errorf("inter-edge peer mismatch at %s: got %s, want %s", l.EdgeAddr, sess.Edge, l.EdgeID)
		}
		st, err := sess.OpenStream()
		if err != nil {
			_ = sess.Close()
			if attempt == 0 {
				continue
			}
			return nil, "", err
		}
		deadline := time.Now().Add(interedge.OpenTimeout)
		if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
			deadline = dl
		}
		_ = st.SetDeadline(deadline)
		stopCancel := context.AfterFunc(ctx, func() {
			abort(st)
		})
		open := interedge.Open{Room: t.room, Target: t.key, Kind: kind, Caller: t.caller}
		if err := interedge.WriteOpen(st, open); err != nil {
			stopCancel()
			abort(st)
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			if !isSpliceTimeoutError(err) && isSpliceSessionError(sess.Session, err) {
				_ = sess.Close()
				if attempt == 0 {
					continue
				}
			}
			return nil, "", err
		}
		if len(payload) > 0 {
			if _, err := st.Write(payload); err != nil {
				stopCancel()
				abort(st)
				if ctx.Err() != nil {
					return nil, "", ctx.Err()
				}
				if !isSpliceTimeoutError(err) && isSpliceSessionError(sess.Session, err) {
					_ = sess.Close()
					if attempt == 0 {
						continue
					}
				}
				return nil, "", err
			}
		}
		result, err := interedge.ReadResult(st)
		if err != nil {
			stopCancel()
			abort(st)
			if ctx.Err() != nil {
				return nil, "", ctx.Err()
			}
			if !isSpliceTimeoutError(err) && isSpliceSessionError(sess.Session, err) {
				_ = sess.Close()
				if attempt == 0 {
					continue
				}
			}
			return nil, "", err
		}
		if !stopCancel() {
			abort(st)
			return nil, "", ctx.Err()
		}
		slog.Info("inter-edge splice out", "edge", sess.Edge, "kind", kind, "node", t.host, "result", result)
		if result != interedge.ResultOK {
			abort(st)
			return nil, result, nil
		}
		_ = st.SetDeadline(time.Time{})
		return st, result, nil
	}
	return nil, "", errors.New("inter-edge splice failed")
}

// ServeSplice serves one splice stream the edge called peer opened on this
// edge's inter-edge listener. This edge re-checks the grant
// in its own store, which is the splice's authorization: the
// node is held here, in the named room, serves the kind, and the caller is
// Allowed on it. Lookup revalidates the room's revision, so a
// change the events have not delivered yet is still seen. Then it opens the
// node stream, answers ok and relays; the node's counters accrue here. A
// caller that pipelined its request behind the open (OpenWithPayload) already
// has those bytes in st; ReadOpen leaves them, and relay forwards them to the
// node ahead of anything the caller sends later.
func (m *Mesh) ServeSplice(st *yamux.Stream, peer string) {
	_ = st.SetDeadline(time.Now().Add(interedge.OpenTimeout))
	open, err := interedge.ReadOpen(st)
	if err != nil {
		slog.Warn("inter-edge splice read failed", "peer", peer, "err", err)
		abort(st)
		return
	}
	m.ServeSpliceOpen(st, peer, open)
}

// ServeSpliceOpen serves a splice stream whose Open header has already been
// read by the caller (e.g., an inter-edge listener demultiplexing node splices
// from expose HTTP forwarding).
func (m *Mesh) ServeSpliceOpen(st *yamux.Stream, peer string, open interedge.Open) {
	n, name, result := m.spliceCheck(open)
	var ns io.ReadWriteCloser
	if result == interedge.ResultOK {
		var err error
		if ns, err = m.openNode(context.Background(), n, open.Kind, nil); err != nil {
			if errors.Is(err, ErrTooManyStreams) {
				result = interedge.ResultTooManyStreams
			} else {
				result = interedge.ResultOffline
			}
		}
	}
	slog.Info("inter-edge splice in", "peer", peer, "kind", open.Kind, "node", name, "result", result)
	if err := interedge.WriteResult(st, result); err != nil || result != interedge.ResultOK {
		if ns != nil {
			abort(ns)
		}
		abort(st)
		return
	}
	_ = st.SetDeadline(time.Time{})
	n.streams.Add(1)
	defer n.streams.Add(-1)
	m.Metrics.IncRelayStreamsActive("inter_edge")
	defer m.Metrics.DecRelayStreamsActive("inter_edge")
	// The inter-edge stream is the caller here; its Close is a FIN, the
	// half-close an SSH channel's CloseWrite is on the caller's edge.
	relay(st, st.Close, ns, &n.bytesIn, &n.bytesOut, m.Metrics, "inter_edge")
}

// spliceCheck is the holding edge's re-check of a splice.
func (m *Mesh) spliceCheck(o interedge.Open) (n *Node, name, result string) {
	res, ok, err := m.Store.Lookup(o.Caller)
	if err != nil {
		slog.Warn("inter-edge splice check failed", "err", err)
		return nil, "?", interedge.ResultUnavailable
	}
	if !ok || res.Room.ID != o.Room {
		return nil, "?", interedge.ResultDenied
	}
	target, ok := res.Room.NodeByKey(o.Target)
	if !ok || !Allowed(res.Device, res.Node, target) {
		return nil, "?", interedge.ResultDenied
	}
	if n = m.node(res.Room.ID, target.Key); n == nil {
		return nil, target.Name, interedge.ResultOffline
	}
	if !acceptsStream(n.Serves, o.Kind) {
		return nil, target.Name, interedge.ResultUnsupported
	}
	return n, target.Name, interedge.ResultOK
}

// Relay copies bytes between the stream and caller until both directions
// finish. closeWrite half-closes the caller (an SSH channel): the node's end
// then gives the caller relayDrain to finish its side. Without it the caller
// has no half-close (a WebSocket), so either side ending ends both.
func (s *Stream) Relay(caller io.ReadWriteCloser, closeWrite func() error) {
	if s.node == nil {
		s.splicedOut.Add(1)
		defer s.splicedOut.Add(-1)
		s.metrics.IncRelayStreamsActive("inter_edge")
		defer s.metrics.DecRelayStreamsActive("inter_edge")
		relay(caller, closeWrite, s.st, nil, nil, s.metrics, "inter_edge")
		return
	}
	s.node.streams.Add(1)
	defer s.node.streams.Add(-1)
	s.metrics.IncRelayStreamsActive("local")
	defer s.metrics.DecRelayStreamsActive("local")
	relay(caller, closeWrite, s.st, &s.node.bytesIn, &s.node.bytesOut, s.metrics, "local")
}

// Close ends a stream that will not be relayed (the caller went away
// between Open and accepting its channel).
func (s *Stream) Close() { abort(s.st) }

// Read reads the node stream directly, for a bounded control exchange (the
// punch signaling round trip) rather than a relayed session; Relay is the
// usual path for a session. Write is its counterpart.
func (s *Stream) Read(p []byte) (int, error) { return s.st.Read(p) }

// Write writes the node stream directly, as Read does.
func (s *Stream) Write(p []byte) (int, error) { return s.st.Write(p) }

type countingReader struct {
	r       io.Reader
	metrics *metrics.Metrics
	scope   string
	dir     string
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.metrics.AddRelayBytes(c.scope, c.dir, int64(n))
	}
	return n, err
}

// relay copies caller ↔ st with the half-close semantics of one edge, on
// both edges of a splice. yamux Close is a FIN: a caller's
// EOF reaches the node as a write-close and the node's output still drains
// back. in and out, if set, count caller → node and node → caller bytes.
func relay(caller io.ReadWriteCloser, closeWrite func() error, st io.ReadWriteCloser, in, out *atomic.Int64, m *metrics.Metrics, scope string) {
	var rxSrc io.Reader = caller
	var txSrc io.Reader = st
	if m != nil {
		rxSrc = &countingReader{r: caller, metrics: m, scope: scope, dir: "rx"}
		txSrc = &countingReader{r: st, metrics: m, scope: scope, dir: "tx"}
	}
	done := make(chan struct{})
	go func() {
		c, _ := io.Copy(st, rxSrc)
		add(in, c)
		_ = st.Close() // FIN
		if closeWrite == nil {
			// A caller without a half-close is gone: stop waiting for the
			// node's FIN, which the caller could no longer receive.
			abort(st)
		}
		close(done)
	}()
	c, _ := io.Copy(caller, txSrc)
	add(out, c)
	if closeWrite != nil {
		_ = closeWrite()
		select {
		case <-done:
		case <-time.After(relayDrain):
		}
	}
	abort(caller)
	abort(st)
}

func add(n *atomic.Int64, c int64) {
	if n != nil {
		n.Add(c)
	}
}

// abort ends c in both directions at once. hashicorp/yamux v0.1.2 has no
// stream reset: Close only sends a FIN (and wakes a blocked Write), while a
// Read blocked on the stream keeps waiting for the far side's FIN. A read
// deadline in the past returns that Read now, so a torn-down splice never
// waits on the other side; the FIN still tells the far side, which tears
// its own half down the same way. A tracked data stream's concurrency slot is
// released and a shaped stream's pending waits end too.
func abort(c io.Closer) {
	if t, ok := c.(*trackedStream); ok {
		t.release()
		c = t.st
	}
	if s, ok := c.(*shapedStream); ok {
		s.cancel()
		c = s.st
	}
	_ = c.Close()
	if d, ok := c.(interface{ SetReadDeadline(time.Time) error }); ok {
		_ = d.SetReadDeadline(time.Now())
	}
}
