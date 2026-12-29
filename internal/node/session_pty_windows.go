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
	winJob         *winJob
	winProcDone    <-chan struct{}
	winProcPID     uint32
	winProcCreated windows.Filetime
	winSweepTree   bool
	winTermSig     string
	winTermCode    uint32
}

type exitCodeError int

func (e exitCodeError) Error() string {
	return fmt.Sprintf("exit status %d", int(e))
}

type exitSignalError string

func (e exitSignalError) Error() string {
	return fmt.Sprintf("signal: %s", string(e))
}

func exitStatus(err error) (code int, sig string, coreDump bool, isExit bool) {
	var es exitSignalError
	if errors.As(err, &es) {
		return 0, strings.TrimPrefix(string(es), "SIG"), false, true
	}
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

func winSignalExitCode(name string) uint32 {
	switch name {
	case "HUP":
		return 129
	case "INT":
		return 130
	case "QUIT":
		return 131
	case "KILL":
		return 137
	case "TERM":
		return 143
	default:
		return 1
	}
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

// Terminate forcefully terminates every active process in the job with
// exitCode. Calling Terminate with a non-zero exitCode before Close ensures
// killed processes never report exit-status 0 (which KILL_ON_JOB_CLOSE alone
// produces when the last job handle closes).
func (j *winJob) Terminate(exitCode uint32) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return os.ErrClosed
	}
	return windows.TerminateJobObject(j.h, exitCode)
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
	pid       uint32
	created   windows.Filetime
	sweepTree bool
	handle    windows.Handle
	job       *winJob
	done      chan struct{}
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

func filetimeToUint64(ft windows.Filetime) uint64 {
	return uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
}

func processCreationTime(pid uint32) (windows.Filetime, bool) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
	if err != nil {
		return windows.Filetime{}, false
	}
	defer windows.CloseHandle(h)
	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(h, &creation, &exit, &kernel, &user); err != nil {
		return windows.Filetime{}, false
	}
	return creation, true
}

// sweepWinDescendants terminates any surviving descendants of rootPID using a
// Toolhelp32 process snapshot, verifying ParentProcessID and process creation
// timestamps at each hop to guard against PID reuse. This supplements Job
// Object teardown when MSIX/Store pwsh.exe spawns children outside the job.
func sweepWinDescendants(rootPID uint32, rootCreated windows.Filetime, exitCode uint32) {
	rootTime := filetimeToUint64(rootCreated)
	if rootPID == 0 || rootTime == 0 {
		return
	}
	if exitCode == 0 {
		exitCode = 1
	}
	selfPID := uint32(os.Getpid())

	type procNode struct {
		pid     uint32
		created uint64
	}

	for pass := 0; pass < 2; pass++ {
		snap, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
		if err != nil {
			return
		}
		byPPID := make(map[uint32][]uint32)
		inSnap := make(map[uint32]bool)
		var pe windows.ProcessEntry32
		pe.Size = uint32(unsafe.Sizeof(pe))
		if err := windows.Process32First(snap, &pe); err == nil {
			for {
				inSnap[pe.ProcessID] = true
				byPPID[pe.ParentProcessID] = append(byPPID[pe.ParentProcessID], pe.ProcessID)
				pe.Size = uint32(unsafe.Sizeof(pe))
				if err := windows.Process32Next(snap, &pe); err != nil {
					break
				}
			}
		}
		_ = windows.CloseHandle(snap)

		visited := map[uint32]bool{rootPID: true}
		queue := []procNode{{pid: rootPID, created: rootTime}}
		killed := 0

		for len(queue) > 0 {
			cur := queue[0]
			queue = queue[1:]

			// If cur.pid is currently alive with a different creation time, the
			// OS has recycled that PID; ignore any children created at or after
			// the new process's start time.
			var reusedAt uint64
			if inSnap[cur.pid] {
				if actual, ok := processCreationTime(cur.pid); ok {
					if actualTime := filetimeToUint64(actual); actualTime != 0 && actualTime != cur.created {
						reusedAt = actualTime
					}
				}
			}

			for _, childPID := range byPPID[cur.pid] {
				if childPID == 0 || childPID == selfPID || visited[childPID] {
					continue
				}
				canTerm := true
				h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE, false, childPID)
				if err != nil {
					canTerm = false
					h, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, childPID)
					if err != nil {
						continue
					}
				}
				var creation, exit, kernel, user windows.Filetime
				err = windows.GetProcessTimes(h, &creation, &exit, &kernel, &user)
				if err != nil {
					_ = windows.CloseHandle(h)
					continue
				}
				childTime := filetimeToUint64(creation)
				if childTime == 0 || childTime < cur.created || (reusedAt != 0 && childTime >= reusedAt) {
					_ = windows.CloseHandle(h)
					continue
				}
				visited[childPID] = true
				queue = append(queue, procNode{pid: childPID, created: childTime})
				if canTerm {
					if windows.TerminateProcess(h, exitCode) == nil {
						killed++
					}
				}
				_ = windows.CloseHandle(h)
			}
		}
		if killed == 0 {
			break
		}
	}
}

// winEnvKey returns the uppercased environment variable name for kv, preserving
// Windows' hidden per-drive CWD entries (e.g. "=C:=C:\dir") as distinct keys.
func winEnvKey(kv string) string {
	if strings.HasPrefix(kv, "=") {
		if idx := strings.IndexByte(kv[1:], '='); idx >= 0 {
			return strings.ToUpper(kv[:idx+2])
		}
		return strings.ToUpper(kv)
	}
	k, _, _ := strings.Cut(kv, "=")
	return strings.ToUpper(k)
}

// buildWinEnvBlock deduplicates env case-insensitively (last-wins) and encodes
// it as a sorted, double-NUL-terminated UTF-16 environment block suitable for
// CreateProcessW with CREATE_UNICODE_ENVIRONMENT.
func buildWinEnvBlock(env []string) []uint16 {
	if env == nil {
		env = os.Environ()
	}
	index := make(map[string]int, len(env))
	dedup := make([]string, 0, len(env))
	for _, kv := range env {
		clean := strings.ReplaceAll(kv, "\x00", "")
		if clean == "" {
			continue
		}
		key := winEnvKey(clean)
		if idx, ok := index[key]; ok {
			dedup[idx] = clean
		} else {
			index[key] = len(dedup)
			dedup = append(dedup, clean)
		}
	}
	sort.SliceStable(dedup, func(i, j int) bool {
		return winEnvKey(dedup[i]) < winEnvKey(dedup[j])
	})
	var block []uint16
	for _, kv := range dedup {
		block = append(block, utf16.Encode([]rune(kv))...)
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

	var creation, exitFT, kernelFT, userFT windows.Filetime
	_ = windows.GetProcessTimes(pi.Process, &creation, &exitFT, &kernelFT, &userFT)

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
		pid:       pi.ProcessId,
		created:   creation,
		sweepTree: isMSIXShellPath(appPath) || isPwshPath(appPath),
		handle:    pi.Process,
		job:       job,
		done:      make(chan struct{}),
	}, nil
}

// stopWinChild cleanly shuts down a Windows child process tree: when backed by
// a ConPTY, close the ConPTY handle first (delivering CTRL_CLOSE_EVENT) and
// wait briefly for graceful exit; for non-PTY processes skip the sleep and
// terminate the Job Object immediately with a non-zero exit code before
// closing the handle. When sweepTree is set (MSIX / pwsh), supplement with a
// Toolhelp32 descendant sweep to catch processes that escaped the Job Object.
func stopWinChild(ptmx *winConPTY, job *winJob, procDone <-chan struct{}, exitCode uint32, pid uint32, created windows.Filetime, sweepTree bool) {
	if exitCode == 0 {
		exitCode = 1
	}
	if ptmx != nil {
		ptmx.closeConsole()
		if procDone != nil {
			select {
			case <-procDone:
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	if job != nil {
		_ = job.Terminate(exitCode)
		_ = job.Close()
	}
	if sweepTree && pid != 0 {
		sweepWinDescendants(pid, created, exitCode)
	}
}

func (s *session) logf(format string, args ...any) {
	if s.srv != nil {
		s.srv.logf(format, args...)
	}
}

// winFallbackCmds returns the ordered list of *exec.Cmd attempts for starting
// a Windows session command. Only default exec and default login shells fall
// back across windowsShellCandidates() when CreateProcess fails; an explicit
// --shell configuration is never overridden.
func (s *session) winFallbackCmds(primary *exec.Cmd, hasPty bool) []*exec.Cmd {
	cmds := []*exec.Cmd{primary}

	s.mu.Lock()
	kind := s.kind
	arg := s.arg
	s.mu.Unlock()

	explicitShell := s.srv != nil && strings.TrimSpace(s.srv.shell) != ""

	var build func(winShellCandidate) *exec.Cmd
	switch {
	case kind == "exec":
		build = func(cand winShellCandidate) *exec.Cmd {
			return shellCommandForCandidate(cand, arg)
		}
	case kind == "shell" && !(hasPty && explicitShell):
		build = loginShellForCandidate
	default:
		return cmds
	}

	for _, cand := range windowsShellCandidates() {
		if sameWinPath(cand.path, primary.Path) {
			continue
		}
		alt := build(cand)
		alt.Env = primary.Env
		alt.Dir = primary.Dir
		cmds = append(cmds, alt)
	}
	return cmds
}

func (s *session) explicitPwshShell() bool {
	return s.srv != nil && strings.Contains(strings.ToLower(s.srv.shell), "pwsh")
}

func (s *session) runPipes(cmd *exec.Cmd, readInput bool) error {
	candidates := s.winFallbackCmds(cmd, false)

	var (
		proc                      *winProcess
		activeCmd                 *exec.Cmd
		inWrite, outRead, errRead windows.Handle
		firstErr, lastErr         error
	)
	for i, candCmd := range candidates {
		var inRead, iW, oR, outWrite, eR, errWrite windows.Handle
		if err := windows.CreatePipe(&inRead, &iW, nil, 0); err != nil {
			return err
		}
		if err := windows.CreatePipe(&oR, &outWrite, nil, 0); err != nil {
			_ = windows.CloseHandle(inRead)
			_ = windows.CloseHandle(iW)
			return err
		}
		if err := windows.CreatePipe(&eR, &errWrite, nil, 0); err != nil {
			_ = windows.CloseHandle(inRead)
			_ = windows.CloseHandle(iW)
			_ = windows.CloseHandle(oR)
			_ = windows.CloseHandle(outWrite)
			return err
		}

		p, err := startWinProcess(candCmd, 0, inRead, outWrite, errWrite)
		// Always close child pipe ends in the parent so EOF propagates when the
		// child exits.
		_ = windows.CloseHandle(inRead)
		_ = windows.CloseHandle(outWrite)
		_ = windows.CloseHandle(errWrite)
		if err == nil {
			if i > 0 {
				s.logf("windows shell %q failed to start (%v); fell back to %q", candidates[0].Path, firstErr, candCmd.Path)
			}
			proc = p
			activeCmd = candCmd
			inWrite, outRead, errRead = iW, oR, eR
			break
		}
		_ = windows.CloseHandle(iW)
		_ = windows.CloseHandle(oR)
		_ = windows.CloseHandle(eR)
		if i == 0 {
			firstErr = err
		}
		lastErr = err
	}
	if proc == nil {
		return lastErr
	}
	if s.explicitPwshShell() {
		proc.sweepTree = true
	}

	stdinFile := os.NewFile(uintptr(inWrite), "pipe-in")
	stdoutFile := os.NewFile(uintptr(outRead), "pipe-out")
	stderrFile := os.NewFile(uintptr(errRead), "pipe-err")

	var attachIn io.WriteCloser
	if !readInput {
		attachIn = stdinFile
	}
	s.recordCmd(activeCmd, nil, attachIn, proc)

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
	untrackChild(activeCmd)

	// Terminate and close the Job Object before draining stdout/stderr so any
	// lingering grandchild that inherited the pipe handles is terminated
	// immediately with a non-zero exit code.
	_ = proc.job.Terminate(1)
	_ = proc.job.Close()
	if proc.sweepTree {
		sweepWinDescendants(proc.pid, proc.created, 1)
	}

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
	termSig := s.winTermSig
	termCode := s.winTermCode
	s.cmd = nil
	s.winJob = nil
	s.winProcDone = nil
	s.winProcPID = 0
	s.winProcCreated = windows.Filetime{}
	s.winSweepTree = false
	s.winTermSig = ""
	s.winTermCode = 0
	if !readInput && s.attachIn == stdinFile {
		s.attachIn = nil
	}
	s.mu.Unlock()

	_ = stdinFile.Close()
	_ = stdoutFile.Close()
	_ = stderrFile.Close()
	proc.closeHandle()
	if activeCmd.Process != nil {
		_ = activeCmd.Process.Release()
	}

	if waitErr != nil {
		return waitErr
	}
	if exitCode != 0 {
		if termSig != "" && (termCode == 0 || exitCode == termCode) {
			return exitSignalError(termSig)
		}
		return exitCodeError(exitCode)
	}
	return nil
}

func (s *session) runPty(cmd *exec.Cmd, p *ptyRequest, readInput bool) error {
	candidates := s.winFallbackCmds(cmd, true)

	var (
		ptmx              *winConPTY
		proc              *winProcess
		activeCmd         *exec.Cmd
		firstErr, lastErr error
	)
	for i, candCmd := range candidates {
		ptyH, err := openConPTY(uint16(p.Cols), uint16(p.Rows))
		if err != nil {
			return err
		}
		wp, err := startWinProcess(candCmd, ptyH.handle(), 0, 0, 0)
		if err == nil {
			if i > 0 {
				s.logf("windows shell %q failed to start (%v); fell back to %q", candidates[0].Path, firstErr, candCmd.Path)
			}
			ptmx = ptyH
			proc = wp
			activeCmd = candCmd
			break
		}
		ptyH.closeConsole()
		ptyH.closePipes()
		if i == 0 {
			firstErr = err
		}
		lastErr = err
	}
	if proc == nil {
		return lastErr
	}
	if s.explicitPwshShell() {
		proc.sweepTree = true
	}

	var attachIn io.WriteCloser
	if !readInput {
		attachIn = ptmx.in
	}
	s.recordCmd(activeCmd, ptmx, attachIn, proc)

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
	untrackChild(activeCmd)

	// Close ConPTY while the output goroutine is still draining so final
	// terminal bytes flush to s.ch and the output pipe reaches EOF.
	ptmx.closeConsole()
	select {
	case <-out:
	case <-time.After(500 * time.Millisecond):
	}

	s.ptmxMu.Lock()
	s.mu.Lock()
	termSig := s.winTermSig
	s.ptmx = nil
	s.cmd = nil
	s.winJob = nil
	s.winProcDone = nil
	s.winProcPID = 0
	s.winProcCreated = windows.Filetime{}
	s.winSweepTree = false
	s.winTermSig = ""
	s.winTermCode = 0
	if !readInput && s.attachIn == ptmx.in {
		s.attachIn = nil
	}
	s.mu.Unlock()
	ptmx.closePipes()
	s.ptmxMu.Unlock()

	_ = proc.job.Terminate(1)
	_ = proc.job.Close()
	if proc.sweepTree {
		sweepWinDescendants(proc.pid, proc.created, 1)
	}
	proc.closeHandle()
	if activeCmd.Process != nil {
		_ = activeCmd.Process.Release()
	}

	if waitErr != nil {
		return waitErr
	}
	if exitCode != 0 {
		if termSig != "" {
			return exitSignalError(termSig)
		}
		return exitCodeError(exitCode)
	}
	return nil
}

// signal delivers an SSH signal request to the Windows child: INT writes Ctrl-C
// (\x03) to ConPTY (or terminates a non-PTY job), while TERM/KILL/HUP/QUIT
// tear down the process tree with a non-zero exit code and record the signal
// for RFC 4254 exit-signal reporting when termination fires before procDone.
func (s *session) signal(name string) {
	switch name {
	case "INT", "TERM", "KILL", "HUP", "QUIT":
	default:
		return
	}

	s.mu.Lock()
	ptmx := s.ptmx
	job := s.winJob
	procDone := s.winProcDone
	pid := s.winProcPID
	created := s.winProcCreated
	sweepTree := s.winSweepTree

	if name == "INT" && ptmx != nil && ptmx.in != nil {
		in := ptmx.in
		s.mu.Unlock()
		_, _ = in.Write([]byte{0x03})
		return
	}

	if procDone == nil {
		s.mu.Unlock()
		return
	}
	select {
	case <-procDone:
		// Process already exited; do not record a signal or race with exit 0.
		s.mu.Unlock()
		return
	default:
	}

	exitCode := winSignalExitCode(name)
	if s.winTermSig == "" {
		s.winTermSig = name
		s.winTermCode = exitCode
	}
	s.mu.Unlock()

	if ptmx == nil {
		stopWinChild(nil, job, procDone, exitCode, pid, created, sweepTree)
		return
	}
	go stopWinChild(ptmx, job, procDone, exitCode, pid, created, sweepTree)
}

func (s *session) recordCmd(cmd *exec.Cmd, ptmx ptyHandle, attachIn io.WriteCloser, proc *winProcess) {
	s.mu.Lock()
	s.cmd, s.ptmx = cmd, ptmx
	s.winJob = proc.job
	s.winProcDone = proc.done
	s.winProcPID = proc.pid
	s.winProcCreated = proc.created
	s.winSweepTree = proc.sweepTree
	s.winTermSig = ""
	s.winTermCode = 0
	if attachIn != nil {
		s.attachIn = attachIn
	}
	pending := s.hangingUp
	if s.attachRetarget != nil && len(s.attachSwitch) > 0 {
		pending = true
	}
	s.mu.Unlock()
	if pending {
		go stopWinChild(ptmx, proc.job, proc.done, 1, proc.pid, proc.created, proc.sweepTree)
	}
}

func (s *session) prepareChildHangupLocked() func() {
	ptmx := s.ptmx
	job := s.winJob
	procDone := s.winProcDone
	pid := s.winProcPID
	created := s.winProcCreated
	sweepTree := s.winSweepTree
	if ptmx == nil && job == nil {
		return nil
	}
	return func() {
		stopWinChild(ptmx, job, procDone, 1, pid, created, sweepTree)
	}
}

func (s *session) prepareChildTerminateLocked() func() {
	return s.prepareChildHangupLocked()
}
