package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"

	"charm.land/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

// maxSignalInflight bounds the concurrent in-flight RPCs one signal session may
// run, so a caller cannot pin unbounded node streams by pipelining requests.
const maxSignalInflight = 16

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
	s.ServeSignalStream(ctx, sessionKey(sess), clientIP(sess.RemoteAddr()), sess)
	return 0
}

// ServeSignalStream serves the persistent, multiplexed NDJSON signaling
// protocol on rw for caller key and source ip. It reads SignalReq lines until
// rw hits EOF, an error occurs, or ctx is canceled, runs up to
// maxSignalInflight requests concurrently, and writes SignalResp lines back
// serialized by a mutex. It waits for in-flight handlers before returning.
func (s *Server) ServeSignalStream(ctx context.Context, key, ip string, rw io.ReadWriteCloser) {
	// If ctx is canceled while ReadSignalReq is blocked waiting for the next
	// request, close rw so the read unblocks cleanly instead of leaking the
	// goroutine.
	done := make(chan struct{})
	defer close(done)
	if ctx.Done() != nil {
		go func() {
			select {
			case <-ctx.Done():
				_ = rw.Close()
			case <-done:
			}
		}()
	}

	sem := make(chan struct{}, maxSignalInflight)
	var (
		wmu sync.Mutex
		wg  sync.WaitGroup
	)
	br := bufio.NewReader(rw)
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			break // EOF or the stream ended
		}
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		emit := func(resp proto.SignalResp) error {
			wmu.Lock()
			err := proto.WriteSignalResp(rw, resp)
			wmu.Unlock()
			if err != nil {
				_ = rw.Close()
			}
			return err
		}
		wg.Add(1)
		go func(req proto.SignalReq) {
			defer wg.Done()
			defer func() { <-sem }()
			s.handleSignal(ctx, key, ip, req, emit)
		}(req)
	}
	wg.Wait()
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
	case proto.SignalOpResolve:
		info, err := s.resolveInfo(ctx, key, req.Target)
		if err != nil {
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
			resp.Error, resp.Code = err.Error(), signalErrorCode(err)
			_ = emit(resp)
			return
		}
		resp.OK, resp.Payload = true, line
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
