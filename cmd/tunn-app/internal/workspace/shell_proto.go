package workspace

import (
	"context"
	"errors"
	"io"

	"tunn.sh/cmd/tunn-app/internal/muxer"
)

const (
	protoResetModes = "\x1b[?1049l\x1b[?1047l" +
		"\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?1007l\x1b[?2004l\x1b[?2026l" +
		"\x1b[?1l\x1b[?6l\x1b[?7h\x1b[?25h\x1b[?66l\x1b[4l" +
		"\x1b[r\x1b[0m"
	protoAttachReset = protoResetModes + "\x1b[2J\x1b[H"
	protoSwitchReset = protoResetModes + "\x1b[2J\x1b[3J\x1b[H"
)

func (s *shellSession) runProtoEnsure(src muxer.ProtoSource) {
	ctx, cancel := s.boundedCtx(stateTimeout)
	q := s.muxQuery(false)
	if p := s.srv.resolveMuxerProvider(ctx, q); p != nil && p.Muxer != nil {
		_ = muxer.EnsureAttachUnit(ctx, p.Muxer, q)
	}
	cancel()
	s.runProto(src)
}

func (s *shellSession) runProto(src muxer.ProtoSource) {
	defer close(s.done)

	switchCh := make(chan string, 1)
	s.mu.Lock()
	if s.hangingUp {
		s.mu.Unlock()
		s.finish(nil)
		return
	}
	ctx, cancel := context.WithCancel(s.sessionCtxLocked())
	s.protoSwitch = switchCh
	s.protoCancel = cancel
	unit := s.selectedUnit
	s.mu.Unlock()
	defer cancel()
	defer s.cleanupProto()

	s.startProtoInputPump(switchCh)

	switched := false
	noticeEmitted := false
	initialFallbackPending := unit != ""
	for {
		stream, nextUnit, retarget, hangingUp, err := s.openProtoStreamWithFallback(ctx, src, switchCh, unit, &initialFallbackPending)
		if retarget {
			unit = nextUnit
			continue
		}
		if hangingUp {
			s.finish(nil)
			return
		}
		if err != nil {
			s.finish(err)
			return
		}
		unit = nextUnit

		resolvedUnit, nextUnit, retarget, hangingUp := s.adoptProtoStream(stream, switchCh, unit)
		if hangingUp {
			s.finish(nil)
			return
		}
		initialFallbackPending = false
		if retarget {
			unit = nextUnit
			continue
		}
		unit = resolvedUnit

		s.writeProtoPreamble(ctx, stream, switchCh, switched, &noticeEmitted)
		s.publishProtoReady(stream, switchCh)

		_, copyErr := io.Copy(s.out, stream)

		s.clearProtoStream(stream)

		nextUnit, retarget, hangingUp = s.awaitRetarget(ctx, switchCh)
		if retarget {
			unit = nextUnit
			switched = true
			continue
		}

		if !hangingUp && (copyErr == nil || errors.Is(copyErr, io.EOF)) {
			nextUnit, retarget, hangingUp = s.tryProtoFallback(ctx, src, switchCh, unit)
			if retarget {
				unit = nextUnit
				switched = true
				continue
			}
		}

		if hangingUp || copyErr == nil || errors.Is(copyErr, io.EOF) {
			s.finish(nil)
			return
		}
		s.finish(copyErr)
		return
	}
}

func (s *shellSession) cleanupProto() {
	s.mu.Lock()
	ps := s.proto
	s.proto = nil
	s.protoReady = false
	s.protoSwitch = nil
	s.protoCancel = nil
	s.protoDone = true
	s.broadcastInputLocked()
	s.mu.Unlock()
	if ps != nil {
		_ = ps.Close()
	}
}

func (s *shellSession) startProtoInputPump(switchCh <-chan string) {
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := s.inR.Read(buf)
			if n > 0 {
				data := buf[:n]
				for {
					s.mu.Lock()
					for (s.proto == nil || !s.protoReady || len(switchCh) > 0) && !s.hangingUp && !s.protoDone {
						s.inputCondLocked().Wait()
					}
					ps := s.proto
					done := s.hangingUp || s.protoDone
					s.mu.Unlock()
					if done || ps == nil {
						break
					}
					if _, werr := ps.Write(data); werr != nil {
						s.mu.Lock()
						retargeted := (s.proto != ps || !s.protoReady || len(switchCh) > 0) && !s.hangingUp && !s.protoDone
						s.mu.Unlock()
						if retargeted {
							continue
						}
					}
					break
				}
			}
			if err != nil {
				s.hangup()
				return
			}
		}
	}()
}

func (s *shellSession) protoQuery() muxer.Query {
	q := s.muxQuery(false)
	s.mu.Lock()
	if s.pty.Cols > 0 && s.pty.Rows > 0 {
		q.Cols, q.Rows = uint16(s.pty.Cols), uint16(s.pty.Rows)
		q.CellW, q.CellH = cellPixelSize(s.pty.Cols, s.pty.Rows, s.pty.Width, s.pty.H)
	}
	q.KeepSize = s.keepSize
	s.mu.Unlock()
	return q
}

func (s *shellSession) openProtoStreamWithFallback(ctx context.Context, src muxer.ProtoSource, switchCh <-chan string, unit string, initialFallbackPending *bool) (stream muxer.ProtoStream, nextUnit string, retarget, hangingUp bool, err error) {
	q := s.protoQuery()
	stream, err = src.Source(ctx, q, unit)
	if err != nil && *initialFallbackPending && unit != "" && ctx.Err() == nil {
		stale := unit
		s.mu.Lock()
		var queued string
		var hasQueued bool
		if !s.hangingUp {
			select {
			case queued = <-switchCh:
				hasQueued = true
			default:
			}
		}
		hangingUp = s.hangingUp
		if !hasQueued && !hangingUp && s.selectedUnit == stale {
			s.selectedUnit = ""
		}
		s.mu.Unlock()
		if hangingUp {
			return nil, "", false, true, nil
		}
		*initialFallbackPending = false
		if hasQueued {
			return nil, queued, true, false, nil
		}
		unit = ""
		q.Unit = ""
		stream, err = src.Source(ctx, q, "")
	}
	if err != nil {
		nextUnit, retarget, hangingUp = s.awaitRetarget(ctx, switchCh)
		if retarget {
			*initialFallbackPending = false
			return nil, nextUnit, true, false, nil
		}
		if hangingUp {
			return nil, "", false, true, nil
		}
		return nil, "", false, false, err
	}
	return stream, unit, false, false, nil
}

func (s *shellSession) adoptProtoStream(stream muxer.ProtoStream, switchCh <-chan string, unit string) (resolvedUnit, nextUnit string, retarget, hangingUp bool) {
	s.mu.Lock()
	if s.hangingUp {
		s.mu.Unlock()
		_ = stream.Close()
		return "", "", false, true
	}
	select {
	case next := <-switchCh:
		s.mu.Unlock()
		_ = stream.Close()
		return "", next, true, false
	default:
	}
	s.proto = stream
	s.protoReady = false
	if u, ok := stream.(muxer.ProtoUnit); ok {
		if resolved := u.UnitID(); resolved != "" {
			unit = resolved
			if s.selectedUnit == "" {
				s.selectedUnit = resolved
			}
		}
	}
	var cols, rows, cellW, cellH uint16
	if s.pty.Cols > 0 && s.pty.Rows > 0 {
		cols, rows = uint16(s.pty.Cols), uint16(s.pty.Rows)
		cellW, cellH = cellPixelSize(s.pty.Cols, s.pty.Rows, s.pty.Width, s.pty.H)
	}
	keepSize := s.keepSize
	s.mu.Unlock()

	if !keepSize && cols > 0 && rows > 0 {
		if pr, ok := stream.(muxer.ProtoPixelResizer); ok && cellW > 0 && cellH > 0 {
			_ = pr.ResizePixels(cols, rows, cellW, cellH)
		} else {
			_ = stream.Resize(cols, rows)
		}
	}
	s.focusMu.Lock()
	s.mu.Lock()
	applyFocus := s.focused && s.proto == stream
	s.mu.Unlock()
	if applyFocus {
		if f, ok := stream.(muxer.ProtoFocuser); ok {
			_ = f.Focus()
		}
	}
	s.focusMu.Unlock()
	return unit, "", false, false
}

func (s *shellSession) writeProtoPreamble(ctx context.Context, stream muxer.ProtoStream, switchCh <-chan string, switched bool, noticeEmitted *bool) {
	var preamble []byte
	emittedNotice := false
	if replayer, ok := stream.(muxer.ProtoReplayer); ok {
		replay, rerr := replayer.Replay(ctx)
		reset := protoAttachReset
		if switched {
			reset = protoSwitchReset
		}
		if rerr == nil {
			preamble = make([]byte, 0, len(reset)+len(replay))
			preamble = append(preamble, reset...)
			preamble = append(preamble, replay...)
		} else {
			s.mu.Lock()
			aborted := s.hangingUp || len(switchCh) > 0
			s.mu.Unlock()
			if !aborted {
				preamble = append(preamble, reset...)
				preamble, emittedNotice = appendAttachNotice(preamble, stream, *noticeEmitted)
			}
		}
	} else {
		if switched {
			preamble = append(preamble, protoSwitchReset...)
		}
		preamble, emittedNotice = appendAttachNotice(preamble, stream, *noticeEmitted)
	}
	if len(preamble) == 0 {
		return
	}
	s.mu.Lock()
	aborted := s.hangingUp || len(switchCh) > 0
	s.mu.Unlock()
	if !aborted {
		_, _ = s.out.Write(preamble)
		if emittedNotice {
			*noticeEmitted = true
		}
	}
}

func appendAttachNotice(preamble []byte, stream muxer.ProtoStream, noticeEmitted bool) ([]byte, bool) {
	if noticeEmitted {
		return preamble, false
	}
	if noticer, ok := stream.(muxer.ProtoNoticer); ok {
		if notice := noticer.AttachNotice(); len(notice) > 0 {
			return append(preamble, notice...), true
		}
	}
	return preamble, false
}

func (s *shellSession) publishProtoReady(stream muxer.ProtoStream, switchCh <-chan string) {
	s.mu.Lock()
	if s.proto == stream && !s.hangingUp && len(switchCh) == 0 {
		s.protoReady = true
		s.broadcastInputLocked()
	}
	s.mu.Unlock()
}

func (s *shellSession) clearProtoStream(stream muxer.ProtoStream) {
	s.mu.Lock()
	if s.proto == stream {
		s.proto = nil
		s.protoReady = false
	}
	s.mu.Unlock()
	_ = stream.Close()
}

func (s *shellSession) tryProtoFallback(ctx context.Context, src muxer.ProtoSource, switchCh <-chan string, unit string) (nextUnit string, retarget, hangingUp bool) {
	fb, ok := src.(muxer.UnitFallbacker)
	if !ok {
		return "", false, false
	}
	fbCtx, fbCancel := context.WithTimeout(ctx, stateTimeout)
	fallback := fb.FallbackUnit(fbCtx, s.muxQuery(false), unit)
	fbCancel()
	nextUnit, retarget, hangingUp = s.awaitRetarget(ctx, switchCh)
	if retarget {
		return nextUnit, true, false
	}
	if !hangingUp && fallback != "" && fallback != unit {
		s.mu.Lock()
		if !s.hangingUp {
			s.selectedUnit = fallback
			s.mu.Unlock()
			return fallback, true, false
		}
		s.mu.Unlock()
		return "", false, true
	}
	return "", false, hangingUp
}

func (s *shellSession) awaitRetarget(ctx context.Context, switchCh <-chan string) (nextUnit string, retarget, hangingUp bool) {
	for {
		s.mu.Lock()
		hangingUp = s.hangingUp
		if !hangingUp {
			select {
			case nextUnit = <-switchCh:
				s.mu.Unlock()
				return nextUnit, true, false
			default:
			}
		}
		wait := s.closingDone
		s.mu.Unlock()

		if hangingUp || wait == nil {
			return "", false, hangingUp
		}
		select {
		case <-wait:
		case <-ctx.Done():
			s.mu.Lock()
			hangingUp = s.hangingUp
			s.mu.Unlock()
			return "", false, hangingUp
		}
	}
}
