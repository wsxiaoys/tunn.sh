//go:build unix

package workspace

import (
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"

	"github.com/creack/pty"

	"tunn.sh/cmd/tunn-app/internal/muxer"
)

const ptySupported = true

type ptyHandle = *os.File

func userShell() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		if _, err := os.Stat(sh); err == nil {
			return sh
		}
	}
	return "/bin/sh"
}

func customShell(c string) *exec.Cmd {
	cmd := exec.Command(userShell(), "-l", "-c", "exec "+c) // exec-detached: interactive PTY shell is terminated via process-group SIGHUP/SIGTERM on hangup
	muxer.HideWindow(cmd)
	return cmd
}

func buildShellEnv(reqEnv []string, term, sshClient, sshConn string) []string {
	hasAgentSock := false
	for _, kv := range reqEnv {
		if k, _, ok := strings.Cut(kv, "="); ok && k == "SSH_AUTH_SOCK" {
			hasAgentSock = true
			break
		}
	}
	var env []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if k == "SSH_TTY" || k == "SSH_CLIENT" || k == "SSH_CONNECTION" || muxer.NestingEnv(k) {
			continue
		}
		if k == "SSH_AUTH_SOCK" && hasAgentSock {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, reqEnv...)
	if term != "" {
		env = append(env, "TERM="+resolveTerm(term))
	}
	if sshClient != "" {
		env = append(env, "SSH_CLIENT="+sshClient)
	}
	if sshConn != "" {
		env = append(env, "SSH_CONNECTION="+sshConn)
	}
	return env
}

func (s *shellSession) serveCmd(cmd *exec.Cmd, readInput bool) error {
	s.mu.Lock()
	p := s.pty
	keepSize := s.keepSize
	cmd.Env = buildShellEnv(s.req.Env, p.Term, s.req.SSHClient, s.req.SSHConnection)
	s.mu.Unlock()

	q := s.muxQuery(false)
	muxCtx, muxCancel := s.boundedCtx(stateTimeout)
	pdr := s.srv.resolveMuxerProvider(muxCtx, q)
	muxCancel()
	if pdr != nil && pdr.Muxer != nil {
		cmd.Env = append(cmd.Env, pdr.Muxer.ChildEnv()...)
		if keepSize {
			if sq, ok := pdr.Muxer.(muxer.SizeQuerier); ok {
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
	return s.runPty(cmd, p, readInput)
}

func (s *shellSession) runPty(cmd *exec.Cmd, p ptyGeometry, readInput bool) error {
	ws := &pty.Winsize{
		Cols: uint16(p.Cols),
		Rows: uint16(p.Rows),
		X:    uint16(p.Width),
		Y:    uint16(p.H),
	}
	ptmx, err := startPty(cmd, ws)
	if err != nil {
		return err
	}
	var attachIn io.WriteCloser
	if !readInput {
		attachIn = ptmx
	}
	s.recordCmd(cmd, ptmx, attachIn)

	if readInput {
		go func() {
			_, _ = io.Copy(ptmx, s.inR)
			s.hangup()
		}()
	}

	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		_, _ = io.Copy(s.out, ptmx)
	}()

	err = cmd.Wait()
	<-outDone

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

func startPty(cmd *exec.Cmd, ws *pty.Winsize) (*os.File, error) {
	ptmx, tty, err := pty.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = tty.Close() }()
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
	return ptmx, nil
}

func ptySize(ptmx *os.File) (cols, rows int, ok bool) {
	if ptmx == nil {
		return 0, 0, false
	}
	r, c, err := pty.Getsize(ptmx)
	if err != nil || c <= 0 || r <= 0 {
		return 0, 0, false
	}
	return c, r, true
}

func resizePty(ptmx *os.File, cols, rows, width, height uint32) {
	_ = pty.Setsize(ptmx, &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
		X:    uint16(width),
		Y:    uint16(height),
	})
}

var signals = map[string]syscall.Signal{
	"ABRT": syscall.SIGABRT, "ALRM": syscall.SIGALRM, "FPE": syscall.SIGFPE,
	"HUP": syscall.SIGHUP, "ILL": syscall.SIGILL, "INT": syscall.SIGINT,
	"KILL": syscall.SIGKILL, "PIPE": syscall.SIGPIPE, "QUIT": syscall.SIGQUIT,
	"SEGV": syscall.SIGSEGV, "TERM": syscall.SIGTERM, "USR1": syscall.SIGUSR1,
	"USR2": syscall.SIGUSR2,
}

func (s *shellSession) signal(name string) {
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

func (s *shellSession) recordCmd(cmd *exec.Cmd, ptmx *os.File, attachIn io.WriteCloser) {
	s.mu.Lock()
	s.cmd, s.ptmx = cmd, ptmx
	if attachIn != nil {
		s.attachIn = attachIn
	}
	pending := s.hangingUp
	if s.attachRetarget != nil && len(s.attachSwitch) > 0 {
		pending = true
	}
	sig := s.childEndSignalLocked()
	s.mu.Unlock()
	if pending && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, sig)
	}
}

func (s *shellSession) childEndSignalLocked() syscall.Signal {
	if s.attachRetarget != nil {
		return syscall.SIGTERM
	}
	return syscall.SIGHUP
}

func (s *shellSession) prepareChildHangupLocked() func() {
	cmd := s.cmd
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	sig := s.childEndSignalLocked()
	pid := cmd.Process.Pid
	return func() {
		_ = syscall.Kill(-pid, sig)
	}
}

func (s *shellSession) prepareChildTerminateLocked() func() {
	cmd := s.cmd
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	return func() {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
	}
}
