//go:build windows

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"

	"tunn.sh/internal/winconsole"
)

func TestForegroundJobHelper(t *testing.T) {
	mode := os.Getenv("TUNN_FG_JOB_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "grandchild":
		time.Sleep(30 * time.Second)
	case "parent":
		hadConsoleBefore := winconsole.HasConsoleWindow()
		bindForegroundJobObject()
		hadConsoleAfter := winconsole.HasConsoleWindow()
		if hadConsoleBefore != hadConsoleAfter {
			os.Exit(6)
		}
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		gc := exec.Command(exe, "-test.run=^TestForegroundJobHelper$")
		gc.Env = append(os.Environ(), "TUNN_FG_JOB_HELPER=grandchild")
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		pidFile := os.Getenv("TUNN_FG_JOB_PIDFILE")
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

func TestBindForegroundJobObjectKillsChildrenOnParentDeath(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	parent := exec.Command(exe, "-test.run=^TestForegroundJobHelper$")
	parent.Env = append(os.Environ(),
		"TUNN_FG_JOB_HELPER=parent",
		"TUNN_FG_JOB_PIDFILE="+pidFile,
	)
	if err := parent.Start(); err != nil {
		t.Fatalf("Start parent: %v", err)
	}
	t.Cleanup(func() {
		if parent.Process != nil {
			_ = parent.Process.Kill()
		}
	})

	var gpid int
	waitForCond(t, 5*time.Second, "grandchild pid file", func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || n <= 0 {
			return false
		}
		gpid = n
		return true
	})

	gh, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(gpid))
	if err != nil {
		t.Fatalf("OpenProcess(grandchild %d): %v", gpid, err)
	}
	defer windows.CloseHandle(gh)
	t.Cleanup(func() { _ = windows.TerminateProcess(gh, 1) })

	if err := parent.Process.Kill(); err != nil {
		t.Fatalf("Kill parent: %v", err)
	}
	_ = parent.Wait()

	ev, err := windows.WaitForSingleObject(gh, 2000)
	if err != nil {
		t.Fatalf("WaitForSingleObject(grandchild %d): %v", gpid, err)
	}
	if ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("grandchild pid %d survived foreground parent death (>2s, event=%d)", gpid, ev)
	}
}
