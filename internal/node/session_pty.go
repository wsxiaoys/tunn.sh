package node

import (
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/creack/pty"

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

func (s *session) runPipes(cmd *exec.Cmd, readInput bool) error {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = s.ch
	cmd.Stderr = s.ch.Stderr()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	trackChild(cmd)
	var attachIn io.WriteCloser
	if !readInput {
		attachIn = stdin
	}
	s.recordCmd(cmd, nil, attachIn)
	if readInput {
		go func() {
			_, _ = io.Copy(stdin, s.ch)
			_ = stdin.Close()
		}()
	}
	err = cmd.Wait()
	untrackChild(cmd)
	s.mu.Lock()
	s.cmd = nil
	if !readInput && s.attachIn == stdin {
		s.attachIn = nil
	}
	s.mu.Unlock()
	if !readInput {
		_ = stdin.Close()
	}
	return err
}

func (s *session) runPty(cmd *exec.Cmd, p *ptyRequest, readInput bool) error {
	ptmx, err := startPty(cmd, &pty.Winsize{Cols: uint16(p.Cols), Rows: uint16(p.Rows)})
	if err != nil {
		return err
	}
	var attachIn io.WriteCloser
	if !readInput {
		attachIn = ptmx
	}
	s.recordCmd(cmd, ptmx, attachIn)
	if readInput {
		go func() { _, _ = io.Copy(ptmx, s.ch) }()
	}
	out := make(chan struct{})
	go func() {
		_, _ = io.Copy(s.ch, ptmx)
		close(out)
	}()
	err = cmd.Wait()
	untrackChild(cmd)
	// Drain what the process wrote before exiting, then hang up the PTY.
	select {
	case <-out:
	case <-time.After(300 * time.Millisecond):
	}
	// Clear ptmx, cmd, and attachIn under mu so no later state query or input
	// pump write touches a closed fd and no retarget/signal hits a dead/reusable
	// pgid, and hold ptmxMu so a query already inside termState finishes before
	// the close.
	s.ptmxMu.Lock()
	s.mu.Lock()
	s.ptmx = nil
	s.cmd = nil
	if !readInput && s.attachIn == ptmx {
		s.attachIn = nil
	}
	s.mu.Unlock()
	_ = ptmx.Close()
	s.ptmxMu.Unlock()
	return err
}

// startPty runs cmd on a fresh pseudo-terminal and returns the master. It
// mirrors pty.StartWithSize (new session, controlling terminal) but opens the
// terminal itself so it can name the slave and export SSH_TTY — the terminal
// device path — the way OpenSSH's sshd does when a PTY is allocated. Without
// it, a script that keys on SSH_TTY to detect an interactive login takes the
// wrong branch through tunn.
func startPty(cmd *exec.Cmd, ws *pty.Winsize) (*os.File, error) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tty.Close() }() // best effort; the child holds its own fd
	if ws != nil && ws.Cols != 0 && ws.Rows != 0 {
		if err := pty.Setsize(ptmx, ws); err != nil {
			_ = ptmx.Close()
			return nil, err
		}
	}
	if cmd.Stdout == nil {
		cmd.Stdout = tty
	}
	if cmd.Stderr == nil {
		cmd.Stderr = tty
	}
	if cmd.Stdin == nil {
		cmd.Stdin = tty
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	cmd.Env = append(cmd.Env, "SSH_TTY="+tty.Name())
	if err := cmd.Start(); err != nil {
		_ = ptmx.Close()
		return nil, err
	}
	trackChild(cmd)
	return ptmx, nil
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
		_ = pty.Setsize(ptmx, &pty.Winsize{
			Cols: uint16(cols),
			Rows: uint16(rows),
			X:    uint16(width),
			Y:    uint16(height),
		})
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

var signals = map[string]syscall.Signal{
	"ABRT": syscall.SIGABRT, "ALRM": syscall.SIGALRM, "FPE": syscall.SIGFPE,
	"HUP": syscall.SIGHUP, "ILL": syscall.SIGILL, "INT": syscall.SIGINT,
	"KILL": syscall.SIGKILL, "PIPE": syscall.SIGPIPE, "QUIT": syscall.SIGQUIT,
	"SEGV": syscall.SIGSEGV, "TERM": syscall.SIGTERM, "USR1": syscall.SIGUSR1,
	"USR2": syscall.SIGUSR2,
}

func signalName(sig syscall.Signal) string {
	for n, s := range signals {
		if s == sig {
			return n
		}
	}
	return "KILL"
}

// signal delivers a caller's signal to the process group.
func (s *session) signal(name string) {
	sig, ok := signals[name]
	if !ok {
		return
	}
	s.mu.Lock()
	cmd := s.cmd
	s.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, sig)
	}
}

// recordCmd publishes the session's running command (and its pty, if any) for
// the state queries and signal(). If the caller already hung up while the
// command was still being launched — hangup ran before s.cmd was set, so it
// could not signal the group — the group is signalled here instead. A command
// must not outlive the caller that started it; the next hangup would never
// come, because the caller is already gone.
func (s *session) recordCmd(cmd *exec.Cmd, ptmx *os.File, attachIn io.WriteCloser) {
	s.mu.Lock()
	s.cmd, s.ptmx = cmd, ptmx
	if attachIn != nil {
		s.attachIn = attachIn
	}
	pending := s.hangingUp
	if s.attachRetarget != nil && len(s.attachSwitch) > 0 {
		// A retarget landed while this attach child was still launching; end it
		// so runAttach restarts on the queued (newly focused) command.
		pending = true
	}
	sig := s.childEndSignalLocked()
	s.mu.Unlock()
	if pending && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, sig)
	}
}

// childEndSignalLocked returns the signal that ends this session's child. A
// plain shell dies on SIGHUP (the terminal-hangup signal), so it keeps that
// behaviour; a session whose child is a pipe-a-TUI attach client that installs
// its own SIGHUP handler (tuios attach) is ended with SIGTERM instead, so a
// caller hangup never leaks an orphan attach process. Caller must hold s.mu.
func (s *session) childEndSignalLocked() syscall.Signal {
	if s.attachRetarget != nil {
		return syscall.SIGTERM
	}
	return syscall.SIGHUP
}
