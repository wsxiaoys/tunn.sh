//go:build windows

package winjob

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

func replaceEnv(base []string, overrides ...string) []string {
	keys := make(map[string]struct{}, len(overrides))
	for _, kv := range overrides {
		if k, _, ok := strings.Cut(kv, "="); ok {
			keys[strings.ToUpper(k)] = struct{}{}
		}
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		if k, _, ok := strings.Cut(kv, "="); ok {
			if _, drop := keys[strings.ToUpper(k)]; drop {
				continue
			}
		}
		out = append(out, kv)
	}
	return append(out, overrides...)
}

func writePIDFileAtomic(path string, pid int) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(strconv.Itoa(pid)), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func TestWinJobHelper(t *testing.T) {
	mode := os.Getenv("TUNN_WINJOB_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "grandchild", "sleeper":
		time.Sleep(30 * time.Second)
	case "parent":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		gc := exec.Command(exe, "-test.run=^TestWinJobHelper$")
		gc.Env = replaceEnv(os.Environ(), "TUNN_WINJOB_HELPER=grandchild")
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		if err := writePIDFileAtomic(os.Getenv("TUNN_WINJOB_PIDFILE"), gc.Process.Pid); err != nil {
			_ = gc.Process.Kill()
			os.Exit(4)
		}
		time.Sleep(30 * time.Second)
	case "breakaway-parent":
		job, err := AttachCurrentProcess()
		if err != nil {
			os.Exit(10)
		}
		exe, err := os.Executable()
		if err != nil {
			os.Exit(11)
		}
		restore, err := job.AllowChildBreakaway()
		if err != nil {
			os.Exit(12)
		}
		survivor := exec.Command(exe, "-test.run=^TestWinJobHelper$")
		survivor.Env = replaceEnv(os.Environ(), "TUNN_WINJOB_HELPER=sleeper")
		if err := survivor.Start(); err != nil {
			_ = restore()
			os.Exit(13)
		}
		if err := restore(); err != nil {
			_ = survivor.Process.Kill()
			os.Exit(14)
		}
		bound := exec.Command(exe, "-test.run=^TestWinJobHelper$")
		bound.Env = replaceEnv(os.Environ(), "TUNN_WINJOB_HELPER=sleeper")
		if err := bound.Start(); err != nil {
			_ = survivor.Process.Kill()
			os.Exit(15)
		}
		if err := writePIDFileAtomic(os.Getenv("TUNN_WINJOB_SURVIVOR_PIDFILE"), survivor.Process.Pid); err != nil {
			_ = survivor.Process.Kill()
			_ = bound.Process.Kill()
			os.Exit(16)
		}
		if err := writePIDFileAtomic(os.Getenv("TUNN_WINJOB_BOUND_PIDFILE"), bound.Process.Pid); err != nil {
			_ = survivor.Process.Kill()
			_ = bound.Process.Kill()
			os.Exit(17)
		}
		// Wait until the test process has opened handles to both children and
		// closes stdin, then exit so the OS closes job's sole handle.
		_, _ = io.ReadAll(os.Stdin)
		os.Exit(0)
	}
	os.Exit(0)
}

func waitForPIDFile(t *testing.T, path string, timeout time.Duration) int {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(path)
		if err == nil {
			if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n > 0 {
				return n
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0
}

func queryJobLimitFlags(t *testing.T, j *Job) uint32 {
	t.Helper()
	j.mu.Lock()
	h := j.h
	j.mu.Unlock()
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	var retLen uint32
	if err := windows.QueryInformationJobObject(
		h,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
		&retLen,
	); err != nil {
		t.Fatalf("QueryInformationJobObject: %v", err)
	}
	return info.BasicLimitInformation.LimitFlags
}

func TestWinJobReapsProcessTree(t *testing.T) {
	cases := []struct {
		name string
		stop func(j *Job) error
	}{
		{
			name: "TerminateAndClose",
			stop: func(j *Job) error { return j.TerminateAndClose(1) },
		},
		{
			name: "Close",
			stop: func(j *Job) error { return j.Close() },
		},
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
			cmd := exec.Command(exe, "-test.run=^TestWinJobHelper$")
			cmd.Env = replaceEnv(os.Environ(),
				"TUNN_WINJOB_HELPER=parent",
				"TUNN_WINJOB_PIDFILE="+pidFile,
			)
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			parentDone := make(chan struct{})
			go func() {
				_ = cmd.Wait()
				close(parentDone)
			}()
			t.Cleanup(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
				<-parentDone
			})

			job, err := AttachPID(cmd.Process.Pid)
			if err != nil {
				t.Fatalf("AttachPID: %v", err)
			}
			defer job.Close()

			gpid := waitForPIDFile(t, pidFile, 5*time.Second)
			gh, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(gpid))
			if err != nil {
				t.Fatalf("OpenProcess(grandchild %d): %v", gpid, err)
			}
			t.Cleanup(func() {
				_ = windows.TerminateProcess(gh, 1)
				_, _ = windows.WaitForSingleObject(gh, 2000)
				_ = windows.CloseHandle(gh)
			})

			if err := tc.stop(job); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}

			select {
			case <-parentDone:
			case <-time.After(2 * time.Second):
				t.Fatalf("parent did not exit within 2s after %s", tc.name)
			}

			ev, err := windows.WaitForSingleObject(gh, 2000)
			if err != nil {
				t.Fatalf("WaitForSingleObject(grandchild %d): %v", gpid, err)
			}
			if ev != windows.WAIT_OBJECT_0 {
				t.Fatalf("grandchild pid %d still alive after 2s (event=%d)", gpid, ev)
			}
		})
	}
}

func TestWinJobSetSilentBreakawayAndProcessJob(t *testing.T) {
	prev := SetProcessJob(nil)
	t.Cleanup(func() { SetProcessJob(prev) })

	restoreNoop, err := AllowChildBreakaway()
	if err != nil {
		t.Fatalf("AllowChildBreakaway with nil process job: %v", err)
	}
	if err := restoreNoop(); err != nil {
		t.Fatalf("noop restore: %v", err)
	}

	job, err := NewKillOnClose()
	if err != nil {
		t.Fatalf("NewKillOnClose: %v", err)
	}
	defer job.Close()

	const (
		killFlag   = uint32(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE)
		silentFlag = uint32(windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK)
	)

	if got := queryJobLimitFlags(t, job); got != killFlag {
		t.Fatalf("initial LimitFlags = %#x, want %#x", got, killFlag)
	}

	if err := job.SetSilentBreakaway(true); err != nil {
		t.Fatalf("SetSilentBreakaway(true): %v", err)
	}
	if got := queryJobLimitFlags(t, job); got != killFlag|silentFlag {
		t.Fatalf("after SetSilentBreakaway(true), LimitFlags = %#x, want %#x", got, killFlag|silentFlag)
	}
	if err := job.SetSilentBreakaway(false); err != nil {
		t.Fatalf("SetSilentBreakaway(false): %v", err)
	}
	if got := queryJobLimitFlags(t, job); got != killFlag {
		t.Fatalf("after SetSilentBreakaway(false), LimitFlags = %#x, want %#x", got, killFlag)
	}

	SetProcessJob(job)

	restore1, err := AllowChildBreakaway()
	if err != nil {
		t.Fatalf("AllowChildBreakaway #1: %v", err)
	}
	if got := queryJobLimitFlags(t, job); got != killFlag|silentFlag {
		t.Fatalf("after AllowChildBreakaway #1, LimitFlags = %#x, want %#x", got, killFlag|silentFlag)
	}

	restore2, err := AllowChildBreakaway()
	if err != nil {
		t.Fatalf("AllowChildBreakaway #2: %v", err)
	}
	if err := restore1(); err != nil {
		t.Fatalf("restore1: %v", err)
	}
	// Calling restore1 a second time must be idempotent and keep scope #2 active.
	if err := restore1(); err != nil {
		t.Fatalf("restore1 repeat: %v", err)
	}
	if got := queryJobLimitFlags(t, job); got != killFlag|silentFlag {
		t.Fatalf("while scope #2 still active, LimitFlags = %#x, want %#x", got, killFlag|silentFlag)
	}

	if err := restore2(); err != nil {
		t.Fatalf("restore2: %v", err)
	}
	if got := queryJobLimitFlags(t, job); got != killFlag {
		t.Fatalf("after all scopes restored, LimitFlags = %#x, want %#x", got, killFlag)
	}

	if err := job.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := job.SetSilentBreakaway(true); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("SetSilentBreakaway on closed job = %v, want os.ErrClosed", err)
	}
	if _, err := job.AllowChildBreakaway(); !errors.Is(err, os.ErrClosed) {
		t.Fatalf("AllowChildBreakaway on closed job = %v, want os.ErrClosed", err)
	}
}

func TestWinJobSilentBreakawayChildSurvivesAndRestoreReaps(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}

	tmpDir := t.TempDir()
	survivorPIDFile := filepath.Join(tmpDir, "survivor.pid")
	boundPIDFile := filepath.Join(tmpDir, "bound.pid")

	parent := exec.Command(exe, "-test.run=^TestWinJobHelper$")
	parent.Env = replaceEnv(os.Environ(),
		"TUNN_WINJOB_HELPER=breakaway-parent",
		"TUNN_WINJOB_SURVIVOR_PIDFILE="+survivorPIDFile,
		"TUNN_WINJOB_BOUND_PIDFILE="+boundPIDFile,
	)
	stdin, err := parent.StdinPipe()
	if err != nil {
		t.Fatalf("StdinPipe: %v", err)
	}
	if err := parent.Start(); err != nil {
		t.Fatalf("Start parent: %v", err)
	}
	parentDone := make(chan struct{})
	var parentErr error
	go func() {
		parentErr = parent.Wait()
		close(parentDone)
	}()
	t.Cleanup(func() {
		_ = stdin.Close()
		if parent.Process != nil {
			_ = parent.Process.Kill()
		}
		<-parentDone
	})

	survivorPID := waitForPIDFile(t, survivorPIDFile, 5*time.Second)
	boundPID := waitForPIDFile(t, boundPIDFile, 5*time.Second)

	survivorH, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(survivorPID))
	if err != nil {
		t.Fatalf("OpenProcess(survivor %d): %v", survivorPID, err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(survivorH, 1)
		_, _ = windows.WaitForSingleObject(survivorH, 2000)
		_ = windows.CloseHandle(survivorH)
	})

	boundH, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(boundPID))
	if err != nil {
		t.Fatalf("OpenProcess(bound %d): %v", boundPID, err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(boundH, 1)
		_, _ = windows.WaitForSingleObject(boundH, 2000)
		_ = windows.CloseHandle(boundH)
	})

	// Both children must be running before the parent exits and closes its job.
	if ev, err := windows.WaitForSingleObject(survivorH, 0); err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("survivor pid %d not running before parent exit (ev=%d, err=%v)", survivorPID, ev, err)
	}
	if ev, err := windows.WaitForSingleObject(boundH, 0); err != nil || ev != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("bound pid %d not running before parent exit (ev=%d, err=%v)", boundPID, ev, err)
	}

	if err := stdin.Close(); err != nil {
		t.Fatalf("close parent stdin: %v", err)
	}
	select {
	case <-parentDone:
		if parentErr != nil {
			t.Fatalf("parent exited with error: %v", parentErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("parent did not exit within 5s")
	}

	// Child spawned after restore() must be terminated when parent's job closes.
	ev, err := windows.WaitForSingleObject(boundH, 2000)
	if err != nil {
		t.Fatalf("WaitForSingleObject(bound %d): %v", boundPID, err)
	}
	if ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("bound pid %d survived job close after restore (event=%d)", boundPID, ev)
	}

	// Child spawned while AllowChildBreakaway() was active must survive job close.
	ev, err = windows.WaitForSingleObject(survivorH, 300)
	if err != nil {
		t.Fatalf("WaitForSingleObject(survivor %d): %v", survivorPID, err)
	}
	if ev != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("survivor pid %d was killed on job close (event=%d)", survivorPID, ev)
	}
}

func TestWinJobKillOnCloseWithBreakaway(t *testing.T) {
	j, err := NewKillOnCloseWithBreakaway()
	if err != nil {
		t.Fatalf("NewKillOnCloseWithBreakaway: %v", err)
	}
	defer func() { _ = j.Close() }()

	wantBase := uint32(windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE | windows.JOB_OBJECT_LIMIT_BREAKAWAY_OK)
	if got := queryJobLimitFlags(t, j); got != wantBase {
		t.Fatalf("initial LimitFlags = %#x, want %#x", got, wantBase)
	}

	// AllowChildBreakaway must preserve BREAKAWAY_OK when restoring.
	restore, err := j.AllowChildBreakaway()
	if err != nil {
		t.Fatalf("AllowChildBreakaway: %v", err)
	}
	wantWithSilent := wantBase | uint32(windows.JOB_OBJECT_LIMIT_SILENT_BREAKAWAY_OK)
	if got := queryJobLimitFlags(t, j); got != wantWithSilent {
		t.Fatalf("during AllowChildBreakaway LimitFlags = %#x, want %#x", got, wantWithSilent)
	}
	if err := restore(); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := queryJobLimitFlags(t, j); got != wantBase {
		t.Fatalf("after restore LimitFlags = %#x, want %#x", got, wantBase)
	}
}
