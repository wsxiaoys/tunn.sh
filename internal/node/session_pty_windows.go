//go:build windows

package node

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

type ptyHandle = *winConPTY

type sessionPlatform struct {
	winJob      *winJob
	winProcDone <-chan struct{}
}

type exitCodeError int

func (e exitCodeError) Error() string {
	return fmt.Sprintf("exit status %d", int(e))
}

func exitStatus(err error) (code int, sig string, coreDump bool, isExit bool) {
	var ec exitCodeError
	if errors.As(err, &ec) {
		return int(ec), "", false, true
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), "", false, true
	}
	return 0, "", false, false
}

var (
	kernel32DLL                   = windows.NewLazySystemDLL("kernel32.dll")
	procUpdateProcThreadAttribute = kernel32DLL.NewProc("UpdateProcThreadAttribute")
	procSetConsoleCtrlHandler     = kernel32DLL.NewProc("SetConsoleCtrlHandler")
)

var conptyAvailable = sync.OnceValue(func() error {
	for _, name := range []string{"CreatePseudoConsole", "ResizePseudoConsole", "ClosePseudoConsole"} {
		if err := kernel32DLL.NewProc(name).Find(); err != nil {
			return fmt.Errorf("Windows ConPTY (%s) is unavailable; Windows 10 1809 (build 17763) or later is required: %w", name, err)
		}
	}
	if err := procUpdateProcThreadAttribute.Find(); err != nil {
		return fmt.Errorf("Windows UpdateProcThreadAttribute is unavailable: %w", err)
	}
	return nil
})

// winJob wraps an unnamed Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so closing the handle guarantees the
// spawned child and all of its descendants terminate with zero orphans.
type winJob struct {
	mu sync.Mutex
	h  windows.Handle
}

func newKillOnCloseJob() (*winJob, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	_, err = windows.SetInformationJobObject(
		h,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	)
	if err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &winJob{h: h}, nil
}

func (j *winJob) Assign(proc windows.Handle) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return os.ErrClosed
	}
	return windows.AssignProcessToJobObject(j.h, proc)
}

func (j *winJob) Close() error {
	j.mu.Lock()
	h := j.h
	j.h = 0
	j.mu.Unlock()
	if h == 0 {
		return nil
	}
	return windows.CloseHandle(h)
}

// winConPTY owns a Windows Pseudo Console (HPCON) and its parent-side I/O
// pipes.
type winConPTY struct {
	mu        sync.Mutex
	hpc       windows.Handle
	cols      uint16
	rows      uint16
	in        *os.File
	out       *os.File
	closeOnce sync.Once
}

func openConPTY(cols, rows uint16) (*winConPTY, error) {
	if err := conptyAvailable(); err != nil {
		return nil, err
	}
	// Clear any inherited CONSOLE_IGNORE_CTRL_C flag (set when tunn _daemon is
	// launched with CREATE_NEW_PROCESS_GROUP, Task Scheduler, or
	// CreateProcessWithLogonW) so ConPTY children receive CTRL_C_EVENT on \x03.
	if procSetConsoleCtrlHandler.Find() == nil {
		_, _, _ = procSetConsoleCtrlHandler.Call(0, 0)
	}
	if cols == 0 {
		cols = 80
	}
	if rows == 0 {
		rows = 24
	}
	var inRead, inWrite, outRead, outWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return nil, fmt.Errorf("CreatePipe (in): %w", err)
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(inWrite)
		return nil, fmt.Errorf("CreatePipe (out): %w", err)
	}
	var hpc windows.Handle
	size := windows.Coord{X: int16(cols), Y: int16(rows)}
	err := windows.CreatePseudoConsole(size, inRead, outWrite, 0, &hpc)
	// ConPTY duplicates the slave pipe ends internally; close our copies
	// immediately so closing the pseudo console signals EOF on outRead.
	_ = windows.CloseHandle(inRead)
	_ = windows.CloseHandle(outWrite)
	if err != nil {
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		return nil, fmt.Errorf("CreatePseudoConsole: %w", err)
	}
	return &winConPTY{
		hpc:  hpc,
		cols: cols,
		rows: rows,
		in:   os.NewFile(uintptr(inWrite), "conpty-in"),
		out:  os.NewFile(uintptr(outRead), "conpty-out"),
	}, nil
}

func (p *winConPTY) handle() windows.Handle {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.hpc
}

func (p *winConPTY) size() (int, int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cols == 0 || p.rows == 0 {
		return 0, 0, false
	}
	return int(p.cols), int(p.rows), true
}

func (p *winConPTY) resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hpc == 0 {
		return os.ErrClosed
	}
	if err := windows.ResizePseudoConsole(p.hpc, windows.Coord{X: int16(cols), Y: int16(rows)}); err != nil {
		return err
	}
	p.cols, p.rows = cols, rows
	return nil
}

// closeConsole closes the HPCON handle once, triggering ConPTY to flush any
// pending output and close the output pipe. The output pipe must remain drained
// while this runs so ClosePseudoConsole cannot block.
func (p *winConPTY) closeConsole() {
	p.mu.Lock()
	hpc := p.hpc
	p.hpc = 0
	p.mu.Unlock()
	if hpc != 0 {
		windows.ClosePseudoConsole(hpc)
	}
}

func (p *winConPTY) closePipes() {
	p.closeOnce.Do(func() {
		if p.in != nil {
			_ = p.in.Close()
		}
		if p.out != nil {
			_ = p.out.Close()
		}
	})
}

func ptySize(ptmx ptyHandle) (cols, rows int, ok bool) {
	if ptmx == nil {
		return 0, 0, false
	}
	return ptmx.size()
}

func resizePty(ptmx ptyHandle, cols, rows, _, _ uint32) {
	if ptmx == nil {
		return
	}
	_ = ptmx.resize(uint16(cols), uint16(rows))
}

type winProcess struct {
	pid    int
	handle windows.Handle
	job    *winJob
	done   chan struct{}
}

func (p *winProcess) waitExitCode() (uint32, error) {
	_, err := windows.WaitForSingleObject(p.handle, windows.INFINITE)
	close(p.done)
	if err != nil {
		return 1, err
	}
	var code uint32
	if err := windows.GetExitCodeProcess(p.handle, &code); err != nil {
		return 1, err
	}
	return code, nil
}

func (p *winProcess) closeHandle() {
	if p.handle != 0 {
		_ = windows.CloseHandle(p.handle)
		p.handle = 0
	}
}

// buildWinEnvBlock encodes env as a sorted, double-NUL-terminated UTF-16
// environment block suitable for CreateProcessW with CREATE_UNICODE_ENVIRONMENT.
func buildWinEnvBlock(env []string) []uint16 {
	if env == nil {
		env = os.Environ()
	}
	sorted := make([]string, 0, len(env))
	for _, kv := range env {
		if kv == "" {
			continue
		}
		sorted = append(sorted, kv)
	}
	sort.SliceStable(sorted, func(i, j int) bool {
		ki, _, _ := strings.Cut(sorted[i], "=")
		kj, _, _ := strings.Cut(sorted[j], "=")
		return strings.ToUpper(ki) < strings.ToUpper(kj)
	})
	var block []uint16
	for _, kv := range sorted {
		clean := strings.ReplaceAll(kv, "\x00", "")
		block = append(block, utf16.Encode([]rune(clean))...)
		block = append(block, 0)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	block = append(block, 0)
	return block
}

// startWinProcess creates cmd suspended, assigns it to a fresh kill-on-close
// Job Object, and resumes its main thread (eliminating any grandchild race).
// If hpc != 0, the process is attached to that ConPTY; otherwise it inherits
// stdIn, stdOut, stdErr via PROC_THREAD_ATTRIBUTE_HANDLE_LIST.
func startWinProcess(cmd *exec.Cmd, hpc windows.Handle, stdIn, stdOut, stdErr windows.Handle) (*winProcess, error) {
	if cmd.Err != nil {
		return nil, cmd.Err
	}
	appPath := cmd.Path
	if appPath == "" && len(cmd.Args) > 0 {
		appPath = cmd.Args[0]
	}
	if appPath == "" {
		return nil, errors.New("empty command path")
	}
	args := cmd.Args
	if len(args) == 0 {
		args = []string{appPath}
	}
	cmdLineStr := windows.ComposeCommandLine(args)
	if cmd.SysProcAttr != nil && cmd.SysProcAttr.CmdLine != "" {
		cmdLineStr = cmd.SysProcAttr.CmdLine
	}

	appPtr, err := windows.UTF16PtrFromString(appPath)
	if err != nil {
		return nil, err
	}
	cmdLinePtr, err := windows.UTF16PtrFromString(cmdLineStr)
	if err != nil {
		return nil, err
	}
	var dirPtr *uint16
	if cmd.Dir != "" {
		dirPtr, err = windows.UTF16PtrFromString(cmd.Dir)
		if err != nil {
			return nil, err
		}
	}
	envBlock := buildWinEnvBlock(cmd.Env)

	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, err
	}

	al, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		_ = job.Close()
		return nil, fmt.Errorf("NewProcThreadAttributeList: %w", err)
	}
	defer al.Delete()

	var siEx windows.StartupInfoEx
	siEx.Cb = uint32(unsafe.Sizeof(siEx))
	siEx.ProcThreadAttributeList = al.List()

	var flags uint32 = windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT | windows.CREATE_SUSPENDED
	var inheritHandles bool
	var handleList [3]windows.Handle

	if hpc != 0 {
		// PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE expects the HPCON value itself
		// (not a pointer to it). Calling UpdateProcThreadAttribute directly
		// with uintptr(hpc) avoids unsafe.Pointer(uintptr) conversion.
		r1, _, callErr := procUpdateProcThreadAttribute.Call(
			uintptr(unsafe.Pointer(al.List())),
			0,
			uintptr(windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE),
			uintptr(hpc),
			unsafe.Sizeof(hpc),
			0,
			0,
		)
		if r1 == 0 {
			_ = job.Close()
			return nil, fmt.Errorf("UpdateProcThreadAttribute(PSEUDOCONSOLE): %w", callErr)
		}
		// Set STARTF_USESTDHANDLES with zero/null StdInput, StdOutput, and
		// StdErr handles so CreateProcess does not copy the parent's redirected
		// stdio pipes (e.g. from go test, CI runners, or a daemon log) into the
		// child's PEB. With null handles and PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE,
		// Windows attaches the child's standard handles to the ConPTY instead.
		siEx.Flags = windows.STARTF_USESTDHANDLES
	} else {
		for _, h := range []windows.Handle{stdIn, stdOut, stdErr} {
			if err := windows.SetHandleInformation(h, windows.HANDLE_FLAG_INHERIT, windows.HANDLE_FLAG_INHERIT); err != nil {
				_ = job.Close()
				return nil, fmt.Errorf("SetHandleInformation: %w", err)
			}
		}
		handleList = [3]windows.Handle{stdIn, stdOut, stdErr}
		if err := al.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handleList[0]), unsafe.Sizeof(handleList)); err != nil {
			_ = job.Close()
			return nil, fmt.Errorf("UpdateProcThreadAttribute(HANDLE_LIST): %w", err)
		}
		siEx.Flags = windows.STARTF_USESTDHANDLES
		siEx.StdInput = stdIn
		siEx.StdOutput = stdOut
		siEx.StdErr = stdErr
		flags |= windows.CREATE_NO_WINDOW
		inheritHandles = true
	}

	var pi windows.ProcessInformation
	err = windows.CreateProcess(
		appPtr,
		cmdLinePtr,
		nil,
		nil,
		inheritHandles,
		flags,
		&envBlock[0],
		dirPtr,
		&siEx.StartupInfo,
		&pi,
	)
	runtime.KeepAlive(al)
	runtime.KeepAlive(envBlock)
	runtime.KeepAlive(&handleList)
	runtime.KeepAlive(&siEx)
	if err != nil {
		_ = job.Close()
		return nil, fmt.Errorf("CreateProcess(%s): %w", appPath, err)
	}

	if err := job.Assign(pi.Process); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = job.Close()
		return nil, fmt.Errorf("AssignProcessToJobObject: %w", err)
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		_ = job.Close()
		return nil, fmt.Errorf("ResumeThread: %w", err)
	}
	_ = windows.CloseHandle(pi.Thread)

	if osProc, err := os.FindProcess(int(pi.ProcessId)); err == nil {
		cmd.Process = osProc
	}
	trackChild(cmd)

	return &winProcess{
		pid:    int(pi.ProcessId),
		handle: pi.Process,
		job:    job,
		done:   make(chan struct{}),
	}, nil
}

// stopWinChild cleanly shuts down a Windows child process tree: close the
// ConPTY handle first (delivering CTRL_CLOSE_EVENT), wait briefly for graceful
// exit, then close the Job Object to terminate any remaining processes.
func stopWinChild(ptmx *winConPTY, job *winJob, procDone <-chan struct{}) {
	if ptmx != nil {
		ptmx.closeConsole()
	}
	if procDone != nil {
		select {
		case <-procDone:
		case <-time.After(200 * time.Millisecond):
		}
	}
	if job != nil {
		_ = job.Close()
	}
}

func (s *session) runPipes(cmd *exec.Cmd, readInput bool) error {
	var inRead, inWrite, outRead, outWrite, errRead, errWrite windows.Handle
	if err := windows.CreatePipe(&inRead, &inWrite, nil, 0); err != nil {
		return err
	}
	if err := windows.CreatePipe(&outRead, &outWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(inWrite)
		return err
	}
	if err := windows.CreatePipe(&errRead, &errWrite, nil, 0); err != nil {
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		_ = windows.CloseHandle(outWrite)
		return err
	}

	proc, err := startWinProcess(cmd, 0, inRead, outWrite, errWrite)
	// Always close child pipe ends in the parent so EOF propagates when the
	// child exits.
	_ = windows.CloseHandle(inRead)
	_ = windows.CloseHandle(outWrite)
	_ = windows.CloseHandle(errWrite)
	if err != nil {
		_ = windows.CloseHandle(inWrite)
		_ = windows.CloseHandle(outRead)
		_ = windows.CloseHandle(errRead)
		return err
	}

	stdinFile := os.NewFile(uintptr(inWrite), "pipe-in")
	stdoutFile := os.NewFile(uintptr(outRead), "pipe-out")
	stderrFile := os.NewFile(uintptr(errRead), "pipe-err")

	var attachIn io.WriteCloser
	if !readInput {
		attachIn = stdinFile
	}
	s.recordCmd(cmd, nil, attachIn, proc.job, proc.done)

	if readInput {
		go func() {
			_, _ = io.Copy(stdinFile, s.ch)
			_ = stdinFile.Close()
		}()
	}
	stdoutDone := make(chan struct{})
	go func() {
		defer close(stdoutDone)
		_, _ = io.Copy(s.ch, stdoutFile)
	}()
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		_, _ = io.Copy(s.ch.Stderr(), stderrFile)
	}()

	exitCode, waitErr := proc.waitExitCode()
	untrackChild(cmd)

	// Close the Job Object before draining stdout/stderr so any lingering
	// grandchild that inherited the pipe handles is terminated immediately.
	_ = proc.job.Close()

	drainDeadline := time.NewTimer(2 * time.Second)
	defer drainDeadline.Stop()
	select {
	case <-stdoutDone:
	case <-drainDeadline.C:
	}
	select {
	case <-stderrDone:
	case <-drainDeadline.C:
	}

	s.mu.Lock()
	s.cmd = nil
	s.winJob = nil
	s.winProcDone = nil
	if !readInput && s.attachIn == stdinFile {
		s.attachIn = nil
	}
	s.mu.Unlock()

	_ = stdinFile.Close()
	_ = stdoutFile.Close()
	_ = stderrFile.Close()
	proc.closeHandle()
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}

	if waitErr != nil {
		return waitErr
	}
	if exitCode != 0 {
		return exitCodeError(exitCode)
	}
	return nil
}

func (s *session) runPty(cmd *exec.Cmd, p *ptyRequest, readInput bool) error {
	ptmx, err := openConPTY(uint16(p.Cols), uint16(p.Rows))
	if err != nil {
		return err
	}
	proc, err := startWinProcess(cmd, ptmx.handle(), 0, 0, 0)
	if err != nil {
		ptmx.closeConsole()
		ptmx.closePipes()
		return err
	}

	var attachIn io.WriteCloser
	if !readInput {
		attachIn = ptmx.in
	}
	s.recordCmd(cmd, ptmx, attachIn, proc.job, proc.done)

	if readInput {
		go func() { _, _ = io.Copy(ptmx.in, s.ch) }()
	}
	out := make(chan struct{})
	go func() {
		defer close(out)
		_, _ = io.Copy(s.ch, ptmx.out)
		// If the SSH channel closed while ConPTY is still shutting down, drain
		// remaining output so ClosePseudoConsole never blocks on a full pipe.
		_, _ = io.Copy(io.Discard, ptmx.out)
	}()

	exitCode, waitErr := proc.waitExitCode()
	untrackChild(cmd)

	// Close ConPTY while the output goroutine is still draining so final
	// terminal bytes flush to s.ch and the output pipe reaches EOF.
	ptmx.closeConsole()
	select {
	case <-out:
	case <-time.After(500 * time.Millisecond):
	}

	s.ptmxMu.Lock()
	s.mu.Lock()
	s.ptmx = nil
	s.cmd = nil
	s.winJob = nil
	s.winProcDone = nil
	if !readInput && s.attachIn == ptmx.in {
		s.attachIn = nil
	}
	s.mu.Unlock()
	ptmx.closePipes()
	_ = proc.job.Close()
	proc.closeHandle()
	if cmd.Process != nil {
		_ = cmd.Process.Release()
	}
	s.ptmxMu.Unlock()

	if waitErr != nil {
		return waitErr
	}
	if exitCode != 0 {
		return exitCodeError(exitCode)
	}
	return nil
}

// signal delivers an SSH signal request to the Windows child: INT writes Ctrl-C
// (\x03) to ConPTY (or terminates a non-PTY job), while TERM/KILL/HUP/QUIT
// close the ConPTY and Job Object to tear down the process tree.
func (s *session) signal(name string) {
	s.mu.Lock()
	ptmx := s.ptmx
	job := s.winJob
	procDone := s.winProcDone
	s.mu.Unlock()

	switch name {
	case "INT":
		if ptmx != nil && ptmx.in != nil {
			_, _ = ptmx.in.Write([]byte{0x03})
			return
		}
		if job != nil {
			_ = job.Close()
		}
	case "TERM", "KILL", "HUP", "QUIT":
		go stopWinChild(ptmx, job, procDone)
	}
}

func (s *session) recordCmd(cmd *exec.Cmd, ptmx ptyHandle, attachIn io.WriteCloser, job *winJob, procDone <-chan struct{}) {
	s.mu.Lock()
	s.cmd, s.ptmx = cmd, ptmx
	s.winJob, s.winProcDone = job, procDone
	if attachIn != nil {
		s.attachIn = attachIn
	}
	pending := s.hangingUp
	if s.attachRetarget != nil && len(s.attachSwitch) > 0 {
		pending = true
	}
	s.mu.Unlock()
	if pending {
		go stopWinChild(ptmx, job, procDone)
	}
}

func (s *session) prepareChildHangupLocked() func() {
	ptmx := s.ptmx
	job := s.winJob
	procDone := s.winProcDone
	if ptmx == nil && job == nil {
		return nil
	}
	return func() {
		stopWinChild(ptmx, job, procDone)
	}
}

func (s *session) prepareChildTerminateLocked() func() {
	return s.prepareChildHangupLocked()
}
