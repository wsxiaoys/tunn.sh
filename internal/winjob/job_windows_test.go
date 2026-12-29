//go:build windows

package winjob

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWinJobHelper(t *testing.T) {
	mode := os.Getenv("TUNN_WINJOB_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "grandchild":
		time.Sleep(30 * time.Second)
	case "parent":
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		gc := exec.Command(exe, "-test.run=^TestWinJobHelper$")
		gc.Env = append(os.Environ(), "TUNN_WINJOB_HELPER=grandchild")
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		pidFile := os.Getenv("TUNN_WINJOB_PIDFILE")
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			_ = gc.Process.Kill()
			os.Exit(4)
		}
		if err := os.Rename(tmp, pidFile); err != nil {
			_ = gc.Process.Kill()
			os.Exit(5)
		}
		time.Sleep(30 * time.Second)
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
			cmd.Env = append(os.Environ(),
				"TUNN_WINJOB_HELPER=parent",
				"TUNN_WINJOB_PIDFILE="+pidFile,
			)
			if err := cmd.Start(); err != nil {
				t.Fatalf("Start: %v", err)
			}
			t.Cleanup(func() {
				if cmd.Process != nil {
					_ = cmd.Process.Kill()
				}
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
			defer windows.CloseHandle(gh)
			t.Cleanup(func() { _ = windows.TerminateProcess(gh, 1) })

			waitDone := make(chan error, 1)
			go func() { waitDone <- cmd.Wait() }()

			if err := tc.stop(job); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}

			select {
			case <-waitDone:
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
