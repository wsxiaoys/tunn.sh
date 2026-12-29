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
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE (and intentionally without
// JOB_OBJECT_LIMIT_BREAKAWAY_OK) so terminating or closing the Job Object
// terminates all assigned processes and their descendants atomically.
type Job struct {
	mu sync.Mutex
	h  windows.Handle
}

// NewKillOnClose creates an unnamed Windows Job Object with
// JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE.
func NewKillOnClose() (*Job, error) {
	h, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return nil, fmt.Errorf("CreateJobObject: %w", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		h,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("SetInformationJobObject: %w", err)
	}
	return &Job{h: h}, nil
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
