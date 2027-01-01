//go:build windows

package cli

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/winconsole"
)

const (
	detachTestModeEnv    = "TUNN_DETACH_TEST_MODE"
	detachTestPIDFileEnv = "TUNN_DETACH_TEST_PID_FILE"
	stillActiveExitCode  = 259 // Win32 STILL_ACTIVE
)

// TestDetachWindowsHelperProcess is a helper entry point re-exec'd by
// TestStartDetachedWindowsJobObject to exercise real Win32 Job Object breakaway
// and ERROR_ACCESS_DENIED fallback.
func TestDetachWindowsHelperProcess(t *testing.T) {
	mode := os.Getenv(detachTestModeEnv)
	if mode == "" {
		return
	}
	pidFile := os.Getenv(detachTestPIDFileEnv)
	switch mode {
	case "parent":
		// Wait for the test harness to assign this parent process to the target
		// Job Object and close stdin before spawning the detached child.
		var buf [1]byte
		_, _ = os.Stdin.Read(buf[:])

		exe, err := os.Executable()
		if err != nil {
			fmt.Fprintf(os.Stderr, "os.Executable: %v\n", err)
			os.Exit(2)
		}
		devnull, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			fmt.Fprintf(os.Stderr, "open devnull: %v\n", err)
			os.Exit(2)
		}
		defer devnull.Close()

		cmd, err := startDetached(func() *exec.Cmd {
			c := exec.Command(exe, "-test.run=^TestDetachWindowsHelperProcess$")
			c.Env = append(os.Environ(),
				detachTestModeEnv+"=child",
				detachTestPIDFileEnv+"="+pidFile,
			)
			c.Stdin, c.Stdout, c.Stderr = devnull, devnull, devnull
			winconsole.HideWindow(c)
			return c
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "startDetached failed: %v\n", err)
			os.Exit(3)
		}
		if err := os.WriteFile(pidFile, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
			fmt.Fprintf(os.Stderr, "write pid file: %v\n", err)
			os.Exit(4)
		}
		os.Exit(0)
	case "child":
		time.Sleep(30 * time.Second)
		os.Exit(0)
	default:
		os.Exit(5)
	}
}

func createTestJobObject(t *testing.T, limitFlags uint32) windows.Handle {
	t.Helper()
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		t.Fatalf("CreateJobObject: %v", err)
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = limitFlags
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		t.Fatalf("SetInformationJobObject(%#x): %v", limitFlags, err)
	}
	return job
}

// TestStartDetachedWindowsJobObject verifies both Windows Job Object behaviors
// of startDetached:
//  1. Under KILL_ON_JOB_CLOSE | BREAKAWAY_OK, the detached child breaks out of
//     the parent Job Object and remains STILL_ACTIVE after the Job Object closes.
//  2. Under strict KILL_ON_JOB_CLOSE (no BREAKAWAY_OK), CREATE_BREAKAWAY_FROM_JOB
//     hits ERROR_ACCESS_DENIED and startDetached falls back cleanly to a fresh
//     *exec.Cmd without CREATE_BREAKAWAY_FROM_JOB.
func TestStartDetachedWindowsJobObject(t *testing.T) {
	exe := testExe(t)

	runInJob := func(t *testing.T, limitFlags uint32) (closeJob func() error, childHandle windows.Handle, childPID uint32) {
		t.Helper()
		job := createTestJobObject(t, limitFlags)
		jobClosed := false
		closeJob = func() error {
			if jobClosed {
				return nil
			}
			jobClosed = true
			return windows.CloseHandle(job)
		}
		t.Cleanup(func() { _ = closeJob() })

		pidFile := filepath.Join(t.TempDir(), "child.pid")
		parent := exec.Command(exe, "-test.run=^TestDetachWindowsHelperProcess$")
		parent.Env = append(os.Environ(),
			detachTestModeEnv+"=parent",
			detachTestPIDFileEnv+"="+pidFile,
		)
		winconsole.HideWindow(parent)
		stdin, err := parent.StdinPipe()
		if err != nil {
			t.Fatalf("StdinPipe: %v", err)
		}
		var stderr syncBuffer
		parent.Stderr = &stderr
		if err := parent.Start(); err != nil {
			t.Fatalf("start parent helper: %v", err)
		}

		hParent, err := windows.OpenProcess(
			windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE,
			false,
			uint32(parent.Process.Pid),
		)
		if err != nil {
			_ = stdin.Close()
			_ = parent.Process.Kill()
			_ = parent.Wait()
			t.Fatalf("OpenProcess(parent): %v", err)
		}
		assignErr := windows.AssignProcessToJobObject(job, hParent)
		_ = windows.CloseHandle(hParent)
		if assignErr != nil {
			_ = stdin.Close()
			_ = parent.Process.Kill()
			_ = parent.Wait()
			t.Fatalf("AssignProcessToJobObject: %v", assignErr)
		}

		// Release the parent now that it is inside the Job Object.
		_ = stdin.Close()
		if err := parent.Wait(); err != nil {
			t.Fatalf("parent helper failed: %v (stderr=%q)", err, stderr.String())
		}

		raw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatalf("read child pid file: %v", err)
		}
		pid64, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 32)
		if err != nil {
			t.Fatalf("parse child pid %q: %v", string(raw), err)
		}
		childPID = uint32(pid64)
		hChild, err := windows.OpenProcess(
			windows.SYNCHRONIZE|windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_TERMINATE,
			false,
			childPID,
		)
		if err != nil {
			t.Fatalf("OpenProcess(child=%d): %v", childPID, err)
		}
		t.Cleanup(func() {
			_ = windows.TerminateProcess(hChild, 1)
			_, _ = windows.WaitForSingleObject(hChild, 2000)
			_ = windows.CloseHandle(hChild)
		})
		return closeJob, hChild, childPID
	}

	t.Run("breakaway_ok_child_survives_parent_job_close", func(t *testing.T) {
		closeJob, hChild, childPID := runInJob(t, windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE|windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK)

		var code uint32
		if err := windows.GetExitCodeProcess(hChild, &code); err != nil {
			t.Fatalf("GetExitCodeProcess(before job close): %v", err)
		}
		if code != stillActiveExitCode {
			t.Fatalf("child pid %d exit code before job close = %d, want STILL_ACTIVE (%d)", childPID, code, stillActiveExitCode)
		}

		if err := closeJob(); err != nil {
			t.Fatalf("CloseHandle(job): %v", err)
		}
		// Give the kernel time to tear down any process still bound to the closed Job Object.
		waitRes, err := windows.WaitForSingleObject(hChild, 200)
		if err != nil {
			t.Fatalf("WaitForSingleObject(child): %v", err)
		}
		if err := windows.GetExitCodeProcess(hChild, &code); err != nil {
			t.Fatalf("GetExitCodeProcess(after job close): %v", err)
		}
		if waitRes != uint32(windows.WAIT_TIMEOUT) || code != stillActiveExitCode {
			t.Fatalf("child pid %d died when BREAKAWAY_OK parent job closed (wait=%#x exitCode=%d), want STILL_ACTIVE", childPID, waitRes, code)
		}
	})

	t.Run("strict_job_denies_breakaway_and_falls_back_cleanly", func(t *testing.T) {
		closeJob, hChild, childPID := runInJob(t, windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)

		var code uint32
		if err := windows.GetExitCodeProcess(hChild, &code); err != nil {
			t.Fatalf("GetExitCodeProcess(before job close): %v", err)
		}
		if code != stillActiveExitCode {
			t.Fatalf("child pid %d exit code before job close = %d, want STILL_ACTIVE (%d)", childPID, code, stillActiveExitCode)
		}

		// Closing the strict Job Object should terminate the child (confirming
		// it launched via the non-breakaway fallback inside the strict job).
		if err := closeJob(); err != nil {
			t.Fatalf("CloseHandle(job): %v", err)
		}
		waitRes, err := windows.WaitForSingleObject(hChild, 3000)
		if err != nil {
			t.Fatalf("WaitForSingleObject(child): %v", err)
		}
		if waitRes != windows.WAIT_OBJECT_0 {
			t.Fatalf("strict-job child pid %d did not exit on strict job close (wait=%#x)", childPID, waitRes)
		}
	})

	t.Run("non_access_denied_error_does_not_retry", func(t *testing.T) {
		missing := filepath.Join(t.TempDir(), "does-not-exist.exe")
		builds := 0
		_, err := startDetached(func() *exec.Cmd {
			builds++
			return exec.Command(missing)
		})
		if err == nil {
			t.Fatal("startDetached on missing binary unexpectedly succeeded")
		}
		if builds != 1 {
			t.Fatalf("buildCmd called %d times for non-ACCESS_DENIED error, want 1", builds)
		}
	})
}
