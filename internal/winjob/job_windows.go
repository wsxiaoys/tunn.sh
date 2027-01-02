//go:build windows

// Package winjob manages unnamed Windows Job Objects configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE so subprocess trees and foreground CLI
// child trees terminate atomically with zero orphaned descendants.
package winjob

import (
	"fmt"
	"os"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Job wraps an unnamed Windows Job Object configured with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE (and optional JOB_OBJECT_LIMIT_BREAKAWAY_OK
// when created via NewKillOnCloseWithBreakaway) so terminating or closing the
// Job Object terminates all assigned processes and their non-breakaway
// descendants atomically.
type Job struct {
	mu              sync.Mutex
	h               windows.Handle
	baseFlags       uint32
	manualBreakaway bool
	breakawayRefs   int
}

var (
	processJobMu sync.Mutex
	processJob   *Job
)

func setJobLimitFlags(h windows.Handle, flags uint32) error {
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = flags
	if _, err := windows.SetInformationJobObject(
		h,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		return fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return nil
}

func newJobWithFlags(flags uint32) (*Job, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	if err := setJobLimitFlags(h, flags); err != nil {
		_ = windows.CloseHandle(h)
		return nil, err
	}
	return &Job{h: h, baseFlags: flags}, nil
}

// NewKillOnClose creates an unnamed Windows Job Object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE (and intentionally without
// JOB_OBJECT_LIMIT_BREAKAWAY_OK).
func NewKillOnClose() (*Job, error) {
	return newJobWithFlags(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
}

// NewKillOnCloseWithBreakaway creates an unnamed Windows Job Object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | JOB_OBJECT_LIMIT_BREAKAWAY_OK.
//
// Used for supervised extension children (such as tunn-app.exe) that have
// broken out of the parent daemon's non-breakaway Job Object: if the parent
// daemon dies, Windows closes this Job Object and atomically kills the
// extension child with zero orphans, while long-lived daemons (such as hc/rex)
// that the extension spawns with CREATE_BREAKAWAY_FROM_JOB survive untouched.
func NewKillOnCloseWithBreakaway() (*Job, error) {
	return newJobWithFlags(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK)
}

// AttachPID creates a kill-on-close Job Object and assigns pid to it. If
// assignment fails, the Job Object handle is closed before returning the error.
func AttachPID(pid int) (*Job, error) {
	j, err := NewKillOnClose()
	if err != nil {
		return nil, err
	}
	if err := j.AssignPID(pid); err != nil {
		_ = j.Close()
		return nil, err
	}
	return j, nil
}

// AttachPIDWithBreakaway creates a kill-on-close Job Object with
// JOB_OBJECT_LIMIT_BREAKAWAY_OK and assigns pid to it. If assignment fails,
// the Job Object handle is closed before returning the error.
func AttachPIDWithBreakaway(pid int) (*Job, error) {
	j, err := NewKillOnCloseWithBreakaway()
	if err != nil {
		return nil, err
	}
	if err := j.AssignPID(pid); err != nil {
		_ = j.Close()
		return nil, err
	}
	return j, nil
}

// AttachCurrentProcess creates a kill-on-close Job Object and assigns the
// current process to it. Because JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE is set,
// callers must keep the returned *Job open for the process lifetime so Windows
// closes the handle and reaps child processes only when this process exits.
func AttachCurrentProcess() (*Job, error) {
	j, err := NewKillOnClose()
	if err != nil {
		return nil, err
	}
	if err := j.AssignCurrentProcess(); err != nil {
		_ = j.Close()
		return nil, err
	}
	return j, nil
}

// SetProcessJob registers j as the current process's lifetime Job Object
// (such as cmd/tunn's upJob) and returns the previously registered Job, if
// any. Passing nil clears the registration.
func SetProcessJob(j *Job) *Job {
	processJobMu.Lock()
	defer processJobMu.Unlock()
	prev := processJob
	processJob = j
	return prev
}

// AllowChildBreakaway temporarily enables JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
// alongside JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE on the registered process Job
// Object so a self-upgrade replacement child or supervised extension child
// breaks out of the current process's kill-on-close Job Object without passing
// CREATE_BREAKAWAY_FROM_JOB (which fails with ERROR_ACCESS_DENIED under
// restrictive ancestor Job Objects). If no process Job Object is registered,
// it returns a no-op restore function and nil error.
func AllowChildBreakaway() (func() error, error) {
	processJobMu.Lock()
	j := processJob
	processJobMu.Unlock()
	if j == nil {
		return func() error { return nil }, nil
	}
	return j.AllowChildBreakaway()
}

func (j *Job) effectiveBaseFlagsLocked() uint32 {
	if j.baseFlags != 0 {
		return j.baseFlags
	}
	return windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
}

// SetSilentBreakaway enables or disables JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
// on the Job Object while preserving its base flags.
func (j *Job) SetSilentBreakaway(enable bool) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return os.ErrClosed
	}
	flags := j.effectiveBaseFlagsLocked()
	if enable || j.breakawayRefs > 0 {
		flags |= windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
	}
	if err := setJobLimitFlags(j.h, flags); err != nil {
		return err
	}
	j.manualBreakaway = enable
	return nil
}

// AllowChildBreakaway temporarily enables JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
// alongside the Job Object's base flags so newly spawned child processes are
// created outside j without needing CREATE_BREAKAWAY_FROM_JOB. Calling the
// returned restore function clears JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK once
// all active breakaway scopes have restored (unless SetSilentBreakaway(true)
// is active). restore is idempotent.
func (j *Job) AllowChildBreakaway() (func() error, error) {
	if j == nil {
		return func() error { return nil }, nil
	}
	j.mu.Lock()
	if j.h == 0 {
		j.mu.Unlock()
		return nil, os.ErrClosed
	}
	base := j.effectiveBaseFlagsLocked()
	if !j.manualBreakaway && j.breakawayRefs == 0 {
		flags := base | windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK
		if err := setJobLimitFlags(j.h, flags); err != nil {
			j.mu.Unlock()
			return nil, err
		}
	}
	j.breakawayRefs++
	j.mu.Unlock()

	var once sync.Once
	restore := func() error {
		var retErr error
		once.Do(func() {
			j.mu.Lock()
			defer j.mu.Unlock()
			if j.breakawayRefs > 0 {
				j.breakawayRefs--
			}
			if j.breakawayRefs == 0 && !j.manualBreakaway && j.h != 0 {
				retErr = setJobLimitFlags(j.h, j.effectiveBaseFlagsLocked())
			}
		})
		return retErr
	}
	return restore, nil
}

// AssignProcess assigns an open process handle to the Job Object.
func (j *Job) AssignProcess(proc windows.Handle) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return os.ErrClosed
	}
	return windows.AssignProcessToJobObject(j.h, proc)
}

// AssignPID opens pid with PROCESS_SET_QUOTA|PROCESS_TERMINATE and assigns it
// to the Job Object.
func (j *Job) AssignPID(pid int) error {
	if pid <= 0 {
		return fmt.Errorf("winjob: invalid pid %d", pid)
	}
	h, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return fmt.Errorf("OpenProcess(%d): %w", pid, err)
	}
	defer windows.CloseHandle(h)
	return j.AssignProcess(h)
}

// AssignCurrentProcess assigns the current process to the Job Object.
func (j *Job) AssignCurrentProcess() error {
	return j.AssignProcess(windows.CurrentProcess())
}

// Terminate terminates all processes currently associated with the Job Object
// with exitCode.
func (j *Job) Terminate(exitCode uint32) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return os.ErrClosed
	}
	return windows.TerminateJobObject(j.h, exitCode)
}

// TerminateAndClose terminates all processes associated with the Job Object
// with exitCode and closes the handle atomically under the job lock. It is
// idempotent.
func (j *Job) TerminateAndClose(exitCode uint32) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return nil
	}
	h := j.h
	j.h = 0
	termErr := windows.TerminateJobObject(h, exitCode)
	closeErr := windows.CloseHandle(h)
	if termErr != nil {
		return termErr
	}
	return closeErr
}

// Close closes the Job Object handle. Because JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
// is set, closing the last handle also terminates all processes in the job.
// Close is idempotent.
func (j *Job) Close() error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.h == 0 {
		return nil
	}
	h := j.h
	j.h = 0
	return windows.CloseHandle(h)
}
