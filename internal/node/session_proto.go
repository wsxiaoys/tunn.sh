package node

import (
	"context"
	"errors"
	"io"

	"tunn.sh/internal/muxer"
)

// protoSource returns the protoSource provider for this interactive shell when
// --shell names one (e.g. "rex attach"), or when the session is hosted inside
// a protoSource core with an explicitly selected unit. Returning non-nil causes
// launch to open an in-process stream instead of exec'ing a child (critical
// for rex, whose CLI `rex attach` is print-only).
func (s *session) protoSource() muxer.ProtoSource {
	q := s.term().muxQuery(false)
	if q.Shell != "" {
		prog := muxer.ProgramName(q.Shell)
		for _, m := range muxer.All() {
			if m.Name() == prog {
				ps, _ := m.Muxer.(muxer.ProtoSource)
				return ps
			}
		}
		return nil
	}
	if q.Unit != "" {
		ctx, cancel := s.boundedCtx(stateTimeout)
		defer cancel()
		if m := muxer.Active(ctx, q); m != nil {
			ps, _ := m.(muxer.ProtoSource)
			return ps
		}
	}
	return nil
}

const (
	// protoResetModes restores common terminal modes that a previously viewed
	// unit or TUI may have altered (alt screen, mouse/focus/paste/sync-output/
	// keypad/origin modes, cursor visibility, autowrap, scroll margins, SGR)
	// before replaying a target screen. Every sequence is handled by both
	// standard xterm-like terminals and tunn.sh's embedded terminal.
	protoResetModes = "\x1b[?1049l\x1b[?1047l" +
		"\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1004l\x1b[?1006l\x1b[?1007l\x1b[?2004l\x1b[?2026l" +
		"\x1b[?1l\x1b[?6l\x1b[?7h\x1b[?25h\x1b[?66l\x1b[4l" +
		"\x1b[r\x1b[0m"

	// protoAttachReset clears the visible screen and homes the cursor on first
	// attach without wiping a desktop SSH client's pre-attach scrollback.
	protoAttachReset = protoResetModes + "\x1b[2J\x1b[H"

	// protoSwitchReset also clears scrollback (CSI 3 J) when switching units so
	// the previous unit's scrollback never bleeds into the newly selected unit.
	protoSwitchReset = protoResetModes + "\x1b[2J\x1b[3J\x1b[H"
)

// runProtoEnsure runs the provider's attach-time ensure step under a bounded
// context off the serve(reqs) goroutine before handing off to runProto.
func (s *session) runProtoEnsure(src muxer.ProtoSource) {
	ctx, cancel := s.boundedCtx(stateTimeout)
	q := s.term().muxQuery(false)
	if m := muxer.Active(ctx, q); m != nil {
		_ = muxer.EnsureAttachUnit(ctx, m, q)
	}
	cancel()
	s.runProto(src)
}

// runProto pumps an in-process protoSource terminal stream onto the SSH
// session channel without exec'ing a child process. Selecting, creating, or
// closing a unit retargets the stream onto the next unit without dropping the
// SSH session.
func (s *session) runProto(src muxer.ProtoSource) {
	defer close(s.done)
	defer s.closeAgent()
	if s.cs != nil {
		defer s.cs.clearShell(s)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	switchCh := make(chan string, 1)
	s.mu.Lock()
	if s.hangingUp {
		s.mu.Unlock()
		s.finish(nil)
		return
	}
	s.protoSwitch = switchCh
	s.protoCancel = cancel
	unit := s.selectedUnit
	s.mu.Unlock()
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

		_, copyErr := io.Copy(s.ch, stream)

		s.clearProtoStream(stream)

		// Drain any queued retarget (waiting for an in-flight tabAction("close")
		// to finish first so a dying block's EOF cannot race ahead of CloseTab).
		nextUnit, retarget, hangingUp = s.awaitRetarget(ctx, switchCh)
		if retarget {
			unit = nextUnit
			switched = true
			continue
		}

		// If the attached block exited on its own (e.g. `exit` in the shell)
		// while other blocks remain, switch to a surviving block instead of
		// dropping the SSH session.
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

func (s *session) cleanupProto() {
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

// startProtoInputPump runs the single reader goroutine for client keystrokes ->
// active protoStream. It holds keystrokes across transient retarget windows
// (while a previous stream is closing and the next stream is opening) so typing
// immediately after tabAction returns ok is never silently dropped.
func (s *session) startProtoInputPump(switchCh <-chan string) {
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := s.ch.Read(buf)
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

func (s *session) protoQuery() muxer.Query {
	q := s.term().muxQuery(false)
	s.mu.Lock()
	if s.pty != nil && s.pty.Cols > 0 && s.pty.Rows > 0 {
		q.Cols, q.Rows = uint16(s.pty.Cols), uint16(s.pty.Rows)
		q.CellW, q.CellH = cellPixelSize(s.pty.Cols, s.pty.Rows, s.pty.Width, s.pty.H)
	}
	q.KeepSize = s.keepSize
	s.mu.Unlock()
	return q
}

// openProtoStreamWithFallback dials the target unit's protoStream, falling back
// to the default unit once if a client-requested TUNN_INITIAL_TAB is stale or
// closed, and honoring any queued retarget or hangup on error.
func (s *session) openProtoStreamWithFallback(ctx context.Context, src muxer.ProtoSource, switchCh <-chan string, unit string, initialFallbackPending *bool) (stream muxer.ProtoStream, nextUnit string, retarget, hangingUp bool, err error) {
	q := s.protoQuery()
	stream, err = src.Source(ctx, q, unit)
	if err != nil && *initialFallbackPending && unit != "" && ctx.Err() == nil {
		// A client-requested TUNN_INITIAL_TAB may be stale or closed; clear
		// it and fall back to the default unit instead of dropping the SSH
		// session.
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

// adoptProtoStream installs a newly opened stream as s.proto (closing it if a
// hangup or retarget already arrived), resolves its unit ID, and applies the
// session's current PTY size and focus state.
func (s *session) adoptProtoStream(stream muxer.ProtoStream, switchCh <-chan string, unit string) (resolvedUnit, nextUnit string, retarget, hangingUp bool) {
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
	if s.pty != nil && s.pty.Cols > 0 && s.pty.Rows > 0 {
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

// writeProtoPreamble builds and writes any attach/switch preamble (terminal
// reset + screen replay, or a once-per-session fallback notice) before pumping
// live output. Combining reset + replay into one write avoids a blank flash
// while a client's tab-switch scrim waits for the first stdout bytes.
func (s *session) writeProtoPreamble(ctx context.Context, stream muxer.ProtoStream, switchCh <-chan string, switched bool, noticeEmitted *bool) {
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
		_, _ = s.ch.Write(preamble)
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

// publishProtoReady releases client keystrokes to stream once Replay() and
// preamble emission have completed, so keystrokes never race with
// rexStream.Replay's liveBuf drain and lose their output.
func (s *session) publishProtoReady(stream muxer.ProtoStream, switchCh <-chan string) {
	s.mu.Lock()
	if s.proto == stream && !s.hangingUp && len(switchCh) == 0 {
		s.protoReady = true
		s.broadcastInputLocked()
	}
	s.mu.Unlock()
}

func (s *session) clearProtoStream(stream muxer.ProtoStream) {
	s.mu.Lock()
	if s.proto == stream {
		s.proto = nil
		s.protoReady = false
	}
	s.mu.Unlock()
	_ = stream.Close()
}

// tryProtoFallback queries a UnitFallbacker provider for a surviving unit after
// the active stream closes cleanly, honoring any concurrent retarget or hangup.
func (s *session) tryProtoFallback(ctx context.Context, src muxer.ProtoSource, switchCh <-chan string, unit string) (nextUnit string, retarget, hangingUp bool) {
	fb, ok := src.(muxer.UnitFallbacker)
	if !ok {
		return "", false, false
	}
	fbCtx, fbCancel := context.WithTimeout(ctx, stateTimeout)
	fallback := fb.FallbackUnit(fbCtx, s.term().muxQuery(false), unit)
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

// awaitRetarget drains any queued retarget from switchCh under s.mu. If a
// tabAction("close") is currently in flight (and the session is not hanging up
// and no retarget is already queued), it waits until that close finishes (or
// ctx is cancelled) and re-checks switchCh — closing the race where killing
// the active unit closes its stream before CloseTab returns the surviving
// neighbour.
func (s *session) awaitRetarget(ctx context.Context, switchCh <-chan string) (nextUnit string, retarget, hangingUp bool) {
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
