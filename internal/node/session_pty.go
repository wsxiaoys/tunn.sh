package node

import (
	"os"
	"os/exec"

	"tunn.sh/internal/muxer"
)

// run executes cmd attached to the channel (through a PTY if requested) and
// reports its exit status.
func (s *session) run(cmd *exec.Cmd) {
	defer close(s.done)
	defer s.closeAgent()
	if s.cs != nil {
		defer s.cs.clearShell(s)
	}
	s.finish(s.serveCmd(cmd, true))
}

// serveCmd wires one child command's environment and start directory, then runs
// it on the session PTY (or pipes) until it exits. It is the body of both run
// and each iteration of runAttach (which re-execs the attach child on the same
// SSH channel). When readInput is true, runPty/runPipes start their own
// s.ch -> child reader goroutine; when false, the caller (runAttach) owns a
// single session-lifetime input pump writing to s.attachIn.
func (s *session) serveCmd(cmd *exec.Cmd, readInput bool) error {
	s.mu.Lock()
	var p *ptyRequest
	if s.pty != nil {
		cp := *s.pty
		p = &cp
	}
	agentSock := s.agentSock
	keepSize := s.keepSize
	cmd.Env = buildEnv(s.env, p, agentSock, s.addrConn())
	s.mu.Unlock()
	q := s.term().muxQuery(false)
	muxCtx, muxCancel := s.boundedCtx(stateTimeout)
	m := muxer.Active(muxCtx, q)
	muxCancel()
	if m != nil {
		cmd.Env = append(cmd.Env, m.ChildEnv()...)
		if p != nil && keepSize {
			if sq, ok := m.(muxer.SizeQuerier); ok {
				szCtx, szCancel := s.boundedCtx(stateTimeout)
				cols, rows := sq.CurrentSize(szCtx, q)
				szCancel()
				if cols > 0 && rows > 0 {
					p.Cols, p.Rows = uint32(cols), uint32(rows)
				}
			}
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	if p != nil {
		return s.runPty(cmd, p, readInput)
	}
	return s.runPipes(cmd, readInput)
}

func cellPixelSize(cols, rows, width, height uint32) (uint16, uint16) {
	if cols == 0 || rows == 0 || width == 0 || height == 0 {
		return 0, 0
	}
	cw := width / cols
	ch := height / rows
	if cw == 0 || ch == 0 || cw > 0xffff || ch > 0xffff {
		return 0, 0
	}
	return uint16(cw), uint16(ch)
}

func (s *session) resize(cols, rows uint32) {
	s.resizePixels(cols, rows, 0, 0)
}

func (s *session) resizePixels(cols, rows, width, height uint32) {
	if cols == 0 || rows == 0 {
		return
	}
	s.ptmxMu.RLock()
	s.mu.Lock()
	s.keepSize = false
	if s.pty != nil {
		s.pty.Cols, s.pty.Rows = cols, rows
		s.pty.Width, s.pty.H = width, height
	}
	ptmx := s.ptmx
	ps := s.proto
	s.mu.Unlock()
	if ptmx != nil {
		resizePty(ptmx, cols, rows, width, height)
	}
	s.ptmxMu.RUnlock()
	if ps != nil {
		cellW, cellH := cellPixelSize(cols, rows, width, height)
		if pr, ok := ps.(muxer.ProtoPixelResizer); ok && cellW > 0 && cellH > 0 {
			_ = pr.ResizePixels(uint16(cols), uint16(rows), cellW, cellH)
		} else {
			_ = ps.Resize(uint16(cols), uint16(rows))
		}
	}
}
