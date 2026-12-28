package server

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
)

// punchTimeout bounds one punch signaling exchange: a node that never answers
// must not pin a node stream. It is a variable so a test can shorten it.
var punchTimeout = 5 * time.Second

// punchExchange runs one punch signaling exchange for a caller that reached the
// relay over the multiplexed signal stream (`ssh -T <relay> signal`): it opens a
// StreamPunch to the target with the caller's raw PunchReq line pipelined behind
// the open, then returns the node's raw PunchResp line. The relay never parses
// reqLine — the signaling stays opaque end to end. Every failure (unknown,
// offline or denied target, an old node, or a timeout) is returned as an error.
func (s *Server) punchExchange(ctx context.Context, key, arg string, reqLine []byte) ([]byte, error) {
	_, host, err := resolveTarget(arg)
	if err != nil {
		s.metrics.IncSignal("punch", signalErrorResult(err))
		return nil, err
	}
	t, err := s.wakeOffline(ctx, key, host)
	if err != nil {
		s.metrics.IncSignal("punch", signalErrorResult(err))
		return nil, err
	}
	if !t.Serves(proto.StreamPunch) {
		err := mesh.Unsupported(proto.StreamPunch)
		s.metrics.IncSignal("punch", signalErrorResult(err))
		return nil, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	openCtx, cancelOpen := context.WithTimeout(ctx, punchTimeout)
	stream, err := s.Mesh.OpenWithPayload(openCtx, t, proto.StreamPunch, reqLine)
	cancelOpen()
	if err != nil && errors.Is(err, mesh.ErrOffline) {
		stale := t.LeaseEpoch()
		if werr := s.wakeIfOffline(ctx, key, host, err, stale, stale != ""); werr != nil {
			s.metrics.IncSignal("punch", signalErrorResult(werr))
			return nil, werr
		}
		t, err = s.Mesh.Resolve(key, host)
		if err != nil {
			s.metrics.IncSignal("punch", signalErrorResult(err))
			return nil, err
		}
		if !t.Serves(proto.StreamPunch) {
			err := mesh.Unsupported(proto.StreamPunch)
			s.metrics.IncSignal("punch", signalErrorResult(err))
			return nil, err
		}
		retryCtx, cancelRetry := context.WithTimeout(ctx, punchTimeout)
		stream, err = s.Mesh.OpenWithPayload(retryCtx, t, proto.StreamPunch, reqLine)
		cancelRetry()
	}
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			s.metrics.IncSignal("punch", "timeout")
		} else if ctx.Err() == nil {
			s.metrics.IncSignal("punch", signalErrorResult(err))
		}
		return nil, err
	}
	defer stream.Close()
	stopCancel := context.AfterFunc(ctx, func() {
		stream.Close()
	})
	defer stopCancel()
	var timedOut atomic.Bool
	timer := time.AfterFunc(punchTimeout, func() {
		timedOut.Store(true)
		stream.Close()
	})
	defer timer.Stop()
	line, err := proto.ReadRawLine(stream)
	if err != nil {
		if ctx.Err() != nil && !timedOut.Load() {
			return nil, ctx.Err()
		}
		if timedOut.Load() {
			s.metrics.IncSignal("punch", "timeout")
		} else {
			s.metrics.IncSignal("punch", signalErrorResult(err))
		}
		return nil, err
	}
	s.metrics.IncSignal("punch", "ok")
	return line, nil
}
