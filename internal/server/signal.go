package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sync"
	"sync/atomic"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

const (
	// maxSignalInflight bounds the concurrent in-flight RPCs one signal session
	// may run, so a caller cannot pin unbounded node streams by pipelining requests.
	maxSignalInflight = 16
	// maxSignalQueued bounds how many additional non-control requests may wait
	// for a maxSignalInflight slot without blocking the signal reader loop, so
	// SignalOpPing and SignalOpCancel always remain responsive under saturation
	// while preventing unbounded goroutine/memory growth.
	maxSignalQueued = 64
)

// cmdSignal serves `ssh -T <relay> signal`: the persistent, multiplexed
// signaling session a `tunn dial` or embedded caller keeps open for resolve,
// punch, and peer-relay signaling. It reads NDJSON SignalReq lines until the
// caller half-closes (EOF) or the session's context ends, runs each request in
// its own goroutine (bounded by maxSignalInflight) via resolveInfo,
// punchExchange, and relaySignalStream, and writes each SignalResp back as it
// completes — out of order, matched by id, with writes serialized so concurrent
// responses never interleave.
func (s *Server) cmdSignal(sess ssh.Session) int {
	return s.cmdSignalWith(sess.Context(), sess)
}

// cmdSignalWith is cmdSignal with an explicit context, so a test can drive it
// without a real ssh session context.
func (s *Server) cmdSignalWith(ctx context.Context, sess ssh.Session) int {
	res, ok, err := s.Mesh.Store.Lookup(sessionKey(sess))
	if err != nil {
		slog.Warn("ssh signal lookup failed", "fp", fingerprint(sess.PublicKey()), "err", err)
		fmt.Fprintf(sess.Stderr(), "tunn.sh: %v\n", store.ErrUnavailable)
		return 1
	}
	return s.cmdSignalWithLookup(ctx, sess, res, ok)
}

func (s *Server) cmdSignalWithLookup(ctx context.Context, sess ssh.Session, res store.LookupResult, ok bool) int {
	if !ok {
		fmt.Fprintln(sess.Stderr(), "tunn.sh: permission denied (this key is not in a room)")
		return 1
	}
	if s.serveSignalStream(ctx, sessionKey(sess), clientIP(sess.RemoteAddr()), res.Room.ID, sess) {
		return 1
	}
	return 0
}

// ServeSignalStream serves the persistent, multiplexed NDJSON signaling
// protocol on rw for caller key and source ip. It rejects keys that are not in
// any room (or when the store is unavailable) immediately by closing rw, then
// reads SignalReq lines until rw hits EOF, an error occurs, ctx is canceled, or
// the caller key is revoked/rotated out of its room. It runs up to
// maxSignalInflight requests concurrently, writes SignalResp lines back
// serialized by a mutex, and waits for in-flight handlers before returning.
func (s *Server) ServeSignalStream(ctx context.Context, key, ip string, rw io.ReadWriteCloser) {
	res, ok, err := s.Mesh.Store.Lookup(key)
	if err != nil || !ok {
		if err != nil {
			slog.Warn("signal stream lookup failed", "fp", store.KeyFingerprint(key), "err", err)
		}
		_ = rw.Close()
		return
	}
	s.serveSignalStream(ctx, key, ip, res.Room.ID, rw)
}

func (s *Server) serveSignalStream(ctx context.Context, key, ip, roomID string, rw io.ReadWriteCloser) bool {
	if ctx == nil {
		ctx = context.Background()
	}
	streamCtx, streamCancel := context.WithCancel(ctx)
	var exited atomic.Bool
	defer func() {
		exited.Store(true)
		streamCancel()
	}()

	// If streamCtx is canceled while ReadSignalReq is blocked waiting for the
	// next request (parent cancel or room-revocation/key-rotation close), close
	// rw asynchronously so the read unblocks cleanly without leaking the
	// goroutine or stalling the revocation notifier.
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-streamCtx.Done():
			if !exited.Load() {
				_ = rw.Close()
			}
		case <-done:
		}
	}()

	var revoked atomic.Bool
	if s.callers != nil && roomID != "" {
		cs := &callerSession{
			caller:      key,
			kind:        "signal",
			fingerprint: store.KeyFingerprint(key),
			close: func() {
				revoked.Store(true)
				streamCancel()
			},
		}
		remove := s.callers.add(roomID, cs)
		defer remove()
	}

	type inflightSignal struct {
		cancel context.CancelFunc
		seq    uint64
	}
	sem := make(chan struct{}, maxSignalInflight)
	queueSem := make(chan struct{}, maxSignalInflight+maxSignalQueued)
	var (
		wmu        sync.Mutex
		wg         sync.WaitGroup
		inflightMu sync.Mutex
		inflight   = make(map[uint64]inflightSignal)
		nextSeq    uint64
	)
	emit := func(resp proto.SignalResp) error {
		b, err := proto.MarshalSignalRespLine(resp)
		if err != nil {
			// Marshal or line-cap error is a per-request payload defect, not a
			// transport write failure: emit a compact error frame without
			// closing rw.
			fallback := proto.SignalResp{ID: resp.ID, Error: err.Error()}
			b, err = proto.MarshalSignalRespLine(fallback)
			if err != nil {
				return err
			}
		}
		wmu.Lock()
		_, werr := rw.Write(b)
		wmu.Unlock()
		if werr != nil {
			_ = rw.Close()
		}
		return werr
	}
	br := bufio.NewReader(rw)
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			break // EOF or the stream ended
		}
		switch req.Op {
		case proto.SignalOpPing:
			// Zero-I/O liveness probe: answer immediately without consuming a
			// maxSignalInflight slot so clients can verify stream health even
			// when all handler slots are busy waiting on cold wakes.
			_ = emit(proto.SignalResp{ID: req.ID, OK: true})
			continue
		case proto.SignalOpCancel:
			// One-way cancellation control frame: cancel the in-flight or
			// queued request matching req.ID without consuming a semaphore
			// slot or writing a response frame.
			inflightMu.Lock()
			entry := inflight[req.ID]
			inflightMu.Unlock()
			if entry.cancel != nil {
				entry.cancel()
			}
			continue
		}
		if streamCtx.Err() != nil {
			break
		}
		// Reject duplicate active request IDs cleanly without overwriting the
		// live cancel handle or tearing down the multiplexed stream. Never
		// block the reader loop on sem: acquire a bounded queue slot
		// non-blockingly and wait for sem asynchronously inside the handler
		// goroutine so SignalOpPing and SignalOpCancel stay responsive even
		// when >maxSignalInflight requests are submitted.
		inflightMu.Lock()
		if _, dup := inflight[req.ID]; dup {
			inflightMu.Unlock()
			_ = emit(proto.SignalResp{ID: req.ID, Error: "signal: duplicate request id"})
			continue
		}
		select {
		case queueSem <- struct{}{}:
		default:
			inflightMu.Unlock()
			_ = emit(proto.SignalResp{ID: req.ID, Error: proto.SignalUnavailable})
			continue
		}
		reqCtx, reqCancel := context.WithCancel(streamCtx)
		nextSeq++
		seq := nextSeq
		inflight[req.ID] = inflightSignal{cancel: reqCancel, seq: seq}
		inflightMu.Unlock()
		wg.Add(1)
		go func(req proto.SignalReq, reqCtx context.Context, reqCancel context.CancelFunc, seq uint64) {
			releaseInflight := func() {
				inflightMu.Lock()
				if cur, ok := inflight[req.ID]; ok && cur.seq == seq {
					delete(inflight, req.ID)
				}
				inflightMu.Unlock()
			}
			defer func() {
				reqCancel()
				releaseInflight()
				<-queueSem
				wg.Done()
			}()
			select {
			case sem <- struct{}{}:
			case <-reqCtx.Done():
				return
			}
			defer func() { <-sem }()
			if reqCtx.Err() != nil {
				return
			}
			reqEmit := func(resp proto.SignalResp) error {
				if !resp.More {
					// Release the active ID before writing the terminal frame so
					// a client that immediately reuses req.ID after reading it
					// never races with handler teardown.
					releaseInflight()
				}
				return emit(resp)
			}
			s.handleSignal(reqCtx, key, ip, req, reqEmit)
		}(req, reqCtx, reqCancel, seq)
	}
	wg.Wait()
	return revoked.Load()
}

// handleSignal runs one signal request and emits one or more response frames
// through the serialized emit callback. Single-response ops emit one terminal
// frame (More: false); streaming ops such as SignalOpRelay emit zero or more
// intermediate frames (More: true) followed by a terminal frame (More: false).
// An op that ran sets OK true with the op's payload; a failure sets Error and
// leaves OK false, so the caller can tell an application error (this op) from
// the signal path being unusable (the proxy reports proto.SignalUnavailable
// instead).
func (s *Server) handleSignal(ctx context.Context, key, ip string, req proto.SignalReq, emit func(proto.SignalResp) error) {
	resp := proto.SignalResp{ID: req.ID}
	switch req.Op {
	case proto.SignalOpPing:
		resp.OK = true
		_ = emit(resp)

	case proto.SignalOpCancel:
		return

	case proto.SignalOpResolve:
		info, err := s.resolveInfo(ctx, key, req.Target)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			resp.Error, resp.Code = err.Error(), signalErrorCode(err)
			_ = emit(resp)
			return
		}
		b, err := json.Marshal(info)
		if err != nil {
			resp.Error = err.Error()
			_ = emit(resp)
			return
		}
		resp.OK, resp.Payload = true, b
		_ = emit(resp)

	case proto.SignalOpPunch:
		// The relay never parses the PunchReq: forward the caller's opaque
		// payload (with the line terminator the node's reader frames on) and
		// return the node's raw PunchResp line.
		reqLine := append(append([]byte(nil), req.Payload...), '\n')
		line, err := s.punchExchange(ctx, key, req.Target, reqLine)
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			resp.Error, resp.Code = err.Error(), signalErrorCode(err)
			_ = emit(resp)
			return
		}
		if len(line) == 0 || !json.Valid(line) {
			resp.Error = "punch: invalid response from node"
			_ = emit(resp)
			return
		}
		resp.OK, resp.Payload = true, line
		if _, err := proto.MarshalSignalRespLine(resp); err != nil {
			resp = proto.SignalResp{ID: req.ID, Error: "punch: response too large"}
		}
		_ = emit(resp)

	case proto.SignalOpRelay:
		var rreq link.RelayReq
		if len(req.Payload) > 0 {
			if err := json.Unmarshal(req.Payload, &rreq); err != nil {
				s.metrics.IncSignal("peer_relay_arm", "error")
				resp.Error = "relay: " + err.Error()
				_ = emit(resp)
				return
			}
		}
		s.relaySignalStream(ctx, key, ip, req.Target, rreq, req.ID, emit)

	default:
		resp.Error = fmt.Sprintf("unknown signal op %q", req.Op)
		_ = emit(resp)
	}
}

// signalErrorCode maps a server/mesh error to its structured proto.ErrCode*
// value, or "" for an unclassified or transient error.
func signalErrorCode(err error) string {
	switch {
	case errors.Is(err, mesh.ErrOffline):
		return link.ErrCodeOffline
	case errors.Is(err, mesh.ErrUnknownNode):
		return link.ErrCodeNotFound
	case errors.Is(err, mesh.ErrDenied):
		return link.ErrCodeDenied
	case errors.Is(err, mesh.ErrBadTarget):
		return link.ErrCodeBadTarget
	case errors.Is(err, mesh.ErrUnsupported):
		return link.ErrCodeUnsupported
	default:
		return ""
	}
}

func signalErrorResult(err error) string {
	if code := signalErrorCode(err); code != "" {
		return code
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return "timeout"
	}
	return "error"
}
