package node

import (
	"context"
	"syscall"
	"time"

	"github.com/creack/pty"

	"tunn.sh/internal/muxer"
)

// term is what this session's process is: its PTY, the process the node
// started there, and the --shell command, read under mu.
func (s *session) term() term {
	s.mu.Lock()
	defer s.mu.Unlock()
	var pid int
	if s.cmd != nil && s.cmd.Process != nil {
		pid = s.cmd.Process.Pid
	}
	return term{ptmx: s.ptmx, pid: pid, shell: s.srv.shell, unit: s.selectedUnit}
}

// state is this session's TermState, for the control channel's "state"
// request: the status sample, the working directory, and the muxer's tabs. A
// fresh session that has not started yet reports just the sample. termState
// may run for up to the muxer's sampling budget, so ptmxMu (not mu) is held
// across it to keep runPty from closing the pty fd underneath.
func (s *session) state() TermState {
	s.ptmxMu.RLock()
	defer s.ptmxMu.RUnlock()
	t := s.term()
	ctx, cancel := context.WithTimeout(context.Background(), termSampleBudget(t))
	defer cancel()
	st, tabsOK := termStateResult(ctx, t)
	s.mu.Lock()
	if tabsOK {
		s.lastMuxer = st.Muxer
		s.lastTabs = cloneTabs(st.Tabs)
	} else if st.Muxer != "" && st.Muxer == s.lastMuxer && len(s.lastTabs) > 0 {
		cached := cloneTabs(s.lastTabs)
		if t.unit != "" {
			for i := range cached {
				cached[i].Active = cached[i].ID == t.unit
			}
		}
		st.Tabs = cached
	}
	ps := s.proto
	s.mu.Unlock()
	if sizer, ok := ps.(muxer.ProtoSizer); ok {
		if cols, rows := sizer.CurrentSize(); cols > 0 && rows > 0 {
			st.Cols, st.Rows = int(cols), int(rows)
		}
	} else if t.ptmx != nil {
		if ws, err := pty.GetsizeFull(t.ptmx); err == nil && ws.Cols > 0 && ws.Rows > 0 {
			st.Cols, st.Rows = int(ws.Cols), int(ws.Rows)
		}
	}
	return st
}

func cloneTabs(tabs []Tab) []Tab {
	if len(tabs) == 0 {
		return nil
	}
	out := make([]Tab, len(tabs))
	copy(out, tabs)
	for i := range out {
		if out[i].Status != nil {
			st := *out[i].Status
			out[i].Status = &st
		}
	}
	return out
}

// ctrlFocusTimeout bounds control-channel focus/blur RPCs so a slow muxer core
// cannot wedge serveCtrl past the client's request timeout.
var ctrlFocusTimeout = 3 * time.Second

func (s *session) focus() error {
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.mu.Lock()
	s.focused = true
	ps := s.proto
	s.mu.Unlock()
	if f, ok := ps.(muxer.ProtoContextFocuser); ok {
		ctx, cancel := context.WithTimeout(context.Background(), ctrlFocusTimeout)
		defer cancel()
		return f.FocusContext(ctx)
	}
	if f, ok := ps.(muxer.ProtoFocuser); ok {
		return f.Focus()
	}
	return nil
}

func (s *session) blur() error {
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.mu.Lock()
	s.focused = false
	ps := s.proto
	s.mu.Unlock()
	if f, ok := ps.(muxer.ProtoContextFocuser); ok {
		ctx, cancel := context.WithTimeout(context.Background(), ctrlFocusTimeout)
		defer cancel()
		return f.BlurContext(ctx)
	}
	if f, ok := ps.(muxer.ProtoFocuser); ok {
		return f.Blur()
	}
	return nil
}

func (s *session) releaseSize() error {
	s.focusMu.Lock()
	defer s.focusMu.Unlock()
	s.mu.Lock()
	s.keepSize = true
	ps := s.proto
	s.mu.Unlock()
	if r, ok := ps.(muxer.ProtoSizeReleaser); ok {
		return r.ReleaseSize()
	}
	return nil
}

// beginClose marks a tabAction("close") in flight so runProto waits for its
// retarget decision instead of ending the session on the dying unit's EOF.
// Must be paired with endCloseLocked under s.mu.
func (s *session) beginClose() {
	s.mu.Lock()
	if s.closing == 0 {
		s.closingDone = make(chan struct{})
	}
	s.closing++
	s.mu.Unlock()
}

// endCloseLocked finishes one in-flight tabAction("close"). Caller must hold
// s.mu; closingDone is closed only after any retarget has been queued so a
// waking pump observes it immediately.
func (s *session) endCloseLocked() {
	s.closing--
	if s.closing == 0 && s.closingDone != nil {
		close(s.closingDone)
		s.closingDone = nil
	}
}

// tabAction drives the tab action on this session's muxer, or fails when
// there is none. Like state, it holds ptmxMu across the muxer query.
func (s *session) tabAction(req tabRequest) error {
	s.ptmxMu.RLock()
	defer s.ptmxMu.RUnlock()
	if req.Action == "close" {
		s.beginClose()
	}
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	q := s.term().muxQuery(false)
	next, err := muxer.DoTabAction(ctx, q, req)
	if err != nil {
		if req.Action == "close" {
			s.mu.Lock()
			s.endCloseLocked()
			s.mu.Unlock()
		}
		return err
	}
	// Resolve any pipe-a-TUI attach retarget BEFORE taking s.mu: retargetCmd
	// may exec the muxer CLI (bounded by stateTimeout), and s.mu must never be
	// held across external calls. Retarget on select, new, and close because
	// after the first select the child is a single-pane view pinned to one unit.
	var attachCmd string
	if req.Action == "select" || req.Action == "new" || req.Action == "close" {
		s.mu.Lock()
		r := s.attachRetarget
		hasAttachSwitch := s.attachSwitch != nil
		s.mu.Unlock()
		if r != nil && hasAttachSwitch {
			attachCmd = r.RetargetCmd(ctx, q)
		}
	}
	s.mu.Lock()
	prev := s.selectedUnit
	s.selectedUnit = next
	var retarget muxer.ProtoStream
	if next != "" && (req.Action == "select" || ((req.Action == "new" || req.Action == "close") && next != prev)) {
		if s.protoSwitch != nil {
			// Replace any queued target and close the active stream so runProto
			// immediately re-opens on the newly picked, created, or fallback unit.
			select {
			case <-s.protoSwitch:
			default:
			}
			s.protoSwitch <- next
			retarget = s.proto
			s.proto = nil
			s.protoReady = false
		}
	}
	queuedAttach := false
	if attachCmd != "" && s.attachSwitch != nil {
		// Only restart when the resolved attach target actually changed or a
		// restart is already in flight. Skipping no-op restarts (e.g. closing
		// a non-active tab or selecting the already-focused tab) avoids
		// tearing down and re-attaching tuios pane-view, which would trigger a
		// shrink/grow SIGWINCH cycle that makes readline erase recent output.
		if len(s.attachSwitch) > 0 || attachCmd != s.attachCmd {
			// Replace any pending restart so runAttach wakes with an empty PTY
			// and re-execs the attach command on the newly focused unit.
			select {
			case <-s.attachSwitch:
			default:
			}
			s.attachSwitch <- attachCmd
			queuedAttach = true
		}
	}
	cmd := s.cmd
	if req.Action == "close" {
		s.endCloseLocked()
	}
	s.mu.Unlock()
	if retarget != nil {
		_ = retarget.Close()
	}
	if queuedAttach && cmd != nil && cmd.Process != nil {
		// Hang up the running attach child (its process group). A pipe-a-TUI
		// attach client may install a SIGHUP handler and survive a terminal
		// hangup (tuios attach does), so end it with SIGTERM to guarantee the
		// retarget actually restarts it.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	return nil
}
