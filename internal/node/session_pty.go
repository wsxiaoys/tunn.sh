package node

import (
	"os"
	"os/exec"
)

// run executes cmd attached to the channel (through a PTY if requested) and
// reports its exit status.
func (s *session) run(cmd *exec.Cmd) {
	defer close(s.done)
	defer s.closeAgent()
	s.finish(s.serveCmd(cmd, true))
}

// serveCmd wires one child command's environment and start directory, then runs
// it on the session PTY (or pipes) until it exits.
func (s *session) serveCmd(cmd *exec.Cmd, readInput bool) error {
	s.mu.Lock()
	var p *ptyRequest
	if s.pty != nil {
		cp := *s.pty
		p = &cp
	}
	agentSock := s.agentSock
	cmd.Env = buildEnv(s.env, p, agentSock, s.addrConn())
	s.mu.Unlock()
	if home, err := os.UserHomeDir(); err == nil {
		cmd.Dir = home
	}
	if p != nil {
		return s.runPty(cmd, p, readInput)
	}
	return s.runPipes(cmd, readInput)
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
	if s.pty != nil {
		s.pty.Cols, s.pty.Rows = cols, rows
		s.pty.Width, s.pty.H = width, height
	}
	ptmx := s.ptmx
	s.mu.Unlock()
	if ptmx != nil {
		resizePty(ptmx, cols, rows, width, height)
	}
	s.ptmxMu.RUnlock()
}
