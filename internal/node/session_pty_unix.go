//go:build unix

package node

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"github.com/creack/pty"
)

type ptyHandle = *os.File

type sessionPlatform struct{}

func ptySize(ptmx ptyHandle) (cols, rows int, ok bool) {
	if ptmx == nil {
		return 0, 0, false
	}
	ws, err := pty.GetsizeFull(ptmx)
	if err != nil || ws.Cols == 0 || ws.Rows == 0 {
		return 0, 0, false
	}
	return int(ws.Cols), int(ws.Rows), true
}

func resizePty(ptmx ptyHandle, cols, rows, width, height uint32) {
	_ = pty.Setsize(ptmx, &pty.Winsize{
		Cols: uint16(cols),
		Rows: uint16(rows),
		X:    uint16(width),
		Y:    uint16(height),
	})
}

func exitStatus(err error) (code int, sig string, coreDump bool, isExit bool) {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return 0, "", false, false
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 0, strings.TrimPrefix(signalName(ws.Signal()), "SIG"), ws.CoreDump(), true
	}
	return ee.ExitCode(), "", false, true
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
	s.recordCmd(cmd, nil)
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
	s.recordCmd(cmd, ptmx)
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
	// Clear ptmx, cmd, and attachIn under mu so no later query or input pump
	// write touches a closed fd and no retarget/signal hits a dead/reusable
	// pgid, and hold ptmxMu so any in-flight reader (resize, tabAction, live
	// PTY size overlay) finishes before the close.
	s.ptmxMu.Lock()
	s.mu.Lock()
	s.ptmx = nil
	s.cmd = nil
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
func (s *session) recordCmd(cmd *exec.Cmd, ptmx *os.File) {
	s.mu.Lock()
	s.cmd, s.ptmx = cmd, ptmx
	pending := s.hangingUp
	s.mu.Unlock()
	if pending && cmd.Process != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP)
	}
}

func (s *session) prepareChildHangupLocked() func() {
	cmd := s.cmd
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	return func() {
		_ = syscall.Kill(-pid, syscall.SIGHUP)
	}
}
