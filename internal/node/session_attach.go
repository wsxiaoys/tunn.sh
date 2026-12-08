package node

import (
	"context"

	"tunn.sh/internal/muxer"
)

// attachCommand is the command the node execs for an interactive login whose
// --shell names a muxer. A provider with an ensure step may return an
// id-qualified attach (creating a unit first when the target has none); otherwise
// the configured shell is used unchanged.
func attachCommand(ctx context.Context, shell string) string {
	if shell == "" {
		return shell
	}
	q := muxer.Query{Shell: shell}
	if m := muxer.Active(ctx, q); m != nil {
		if cmd := muxer.EnsureAttachUnit(ctx, m, q); cmd != "" {
			return cmd
		}
	}
	return shell
}

// shellAttach resolves the active muxer for s.srv.shell and runs its
// attach-time ensure step under a bounded context, returning the muxer (if any)
// and the attach command to exec. When the client supplied TUNN_INITIAL_TAB
// before starting the shell, it selects that tab up front and retargets any
// AttachRetargeter before exec, falling back cleanly if the tab is stale.
func (s *session) shellAttach() (muxer.Muxer, string) {
	ctx, cancel := context.WithTimeout(context.Background(), stateTimeout)
	defer cancel()
	q := s.term().muxQuery(false)
	if q.Shell == "" {
		return nil, ""
	}
	initial := q.Unit
	m := muxer.Active(ctx, q)
	if m == nil {
		if initial != "" {
			s.mu.Lock()
			if s.selectedUnit == initial {
				s.selectedUnit = ""
			}
			s.mu.Unlock()
		}
		return nil, q.Shell
	}
	ensureCmd := muxer.EnsureAttachUnit(ctx, m, q)
	if initial != "" {
		selQ := q
		selQ.Unit = ""
		next, err := m.SelectTab(ctx, selQ, initial)
		if err == nil {
			s.mu.Lock()
			if s.selectedUnit == initial {
				s.selectedUnit = next
			}
			s.mu.Unlock()
			q.Unit = next
			if r, ok := m.(muxer.AttachRetargeter); ok {
				if cmd := r.RetargetCmd(ctx, q); cmd != "" {
					return m, cmd
				}
			}
		} else {
			s.mu.Lock()
			if s.selectedUnit == initial {
				s.selectedUnit = ""
			}
			s.mu.Unlock()
		}
	}
	if ensureCmd != "" {
		return m, ensureCmd
	}
	return m, q.Shell
}

// runShellAttach runs the bounded attach-time ensure off the serve(reqs)
// goroutine, then hands off to run — or to runAttach for a pipe-a-TUI provider
// that opts into in-session attach retargeting (see muxer.AttachRetargeter).
func (s *session) runShellAttach() {
	m, cmd := s.shellAttach()
	r, _ := m.(muxer.AttachRetargeter)
	if r == nil {
		s.run(customShell(cmd))
		return
	}
	s.mu.Lock()
	s.attachRetarget = r
	s.mu.Unlock()
	s.runAttach(cmd)
}

// pumpAttachInput forwards client keystrokes from the SSH channel to the
// current attach child's input, for the whole runAttach loop. One reader for
// the session's life: a per-restart reader would accumulate on s.ch and
// steal keystrokes (see runProto).
func (s *session) pumpAttachInput() {
	buf := make([]byte, 4096)
	for {
		n, err := s.ch.Read(buf)
		if n > 0 {
			s.mu.Lock()
			w := s.attachIn
			s.mu.Unlock()
			if w != nil {
				_, _ = w.Write(buf[:n])
			}
		}
		if err != nil {
			s.hangup()
			return
		}
	}
}

// runAttach runs a pipe-a-TUI attach child and restarts it on the same SSH
// channel whenever tabAction queues a new attach command — so a tab select,
// new, or close repaints the client to the focused unit while the SSH session
// and the muxer's own server stay up. The session only reaches here for a
// provider that opts into attachRetargeter; each iteration execs the command
// tabAction handed it (the muxer's focus has already moved, so the fresh child
// paints the focused unit) and a run with no queued command ends the session.
func (s *session) runAttach(cmdStr string) {
	defer close(s.done)
	defer s.closeAgent()
	if s.cs != nil {
		defer s.cs.clearShell(s)
	}

	switchCh := make(chan string, 1)
	s.mu.Lock()
	if s.hangingUp {
		s.mu.Unlock()
		s.finish(nil)
		return
	}
	s.attachSwitch = switchCh
	s.attachCmd = cmdStr
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.attachSwitch = nil
		s.attachRetarget = nil
		s.attachIn = nil
		s.attachCmd = ""
		s.mu.Unlock()
	}()

	go s.pumpAttachInput()

	switched := false
	for {
		// Clear the previous client's screen on a restart so its chrome never
		// bleeds into the newly painted unit — the same reset runProto writes
		// on a protoSource switch.
		if switched {
			_, _ = s.ch.Write([]byte(protoSwitchReset))
		}

		err := s.serveCmd(customShell(cmdStr), false)

		next, retarget, hangingUp := s.awaitAttachRetarget(switchCh)
		if hangingUp {
			s.finish(nil)
			return
		}
		if !retarget {
			s.finish(err)
			return
		}
		cmdStr = next
		switched = true
	}
}

// awaitAttachRetarget drains a queued attach command from switchCh under s.mu.
// If a tabAction("close") is currently in flight (and the session is not
// hanging up and no retarget is already queued), it waits until that close
// finishes so a dying pane-view child cannot race ahead of CloseTab/retargetCmd
// and end the session prematurely. An empty queue after any in-flight close
// means the child exited on its own and the session ends.
func (s *session) awaitAttachRetarget(switchCh <-chan string) (next string, retarget, hangingUp bool) {
	for {
		s.mu.Lock()
		hangingUp = s.hangingUp
		if !hangingUp {
			select {
			case next = <-switchCh:
				s.attachCmd = next
				s.mu.Unlock()
				return next, true, false
			default:
			}
		}
		wait := s.closingDone
		s.mu.Unlock()

		if hangingUp || wait == nil {
			return "", false, hangingUp
		}
		<-wait
	}
}
