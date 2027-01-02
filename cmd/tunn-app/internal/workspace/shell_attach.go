package workspace

import "tunn.sh/cmd/tunn-app/internal/muxer"

func (s *shellSession) shellAttach() (muxer.Muxer, string) {
	ctx, cancel := s.boundedCtx(stateTimeout)
	defer cancel()
	q := s.muxQuery(false)
	if q.Shell == "" {
		return nil, ""
	}
	initial := q.Unit
	p := s.srv.resolveMuxerProvider(ctx, q)
	if p == nil || p.Muxer == nil {
		if initial != "" {
			s.mu.Lock()
			if s.selectedUnit == initial {
				s.selectedUnit = ""
			}
			s.mu.Unlock()
		}
		return nil, q.Shell
	}
	m := p.Muxer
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

func (s *shellSession) runShellAttach() {
	m, cmd := s.shellAttach()
	r, _ := m.(muxer.AttachRetargeter)
	if r == nil {
		defer close(s.done)
		s.finish(s.serveCmd(customShell(cmd), true))
		return
	}
	s.mu.Lock()
	s.attachRetarget = r
	s.mu.Unlock()
	s.runAttach(cmd)
}

func (s *shellSession) pumpAttachInput() {
	buf := make([]byte, 4096)
	for {
		n, err := s.inR.Read(buf)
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

func (s *shellSession) runAttach(cmdStr string) {
	defer close(s.done)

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
		if switched {
			_, _ = s.out.Write([]byte(protoSwitchReset))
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

func (s *shellSession) awaitAttachRetarget(switchCh <-chan string) (next string, retarget, hangingUp bool) {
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
