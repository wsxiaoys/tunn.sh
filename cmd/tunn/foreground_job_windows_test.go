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

	"tunn.sh/internal/node"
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
	case "replacement":
		pidFile := os.Getenv("TUNN_FG_JOB_REPPID")
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600); err == nil {
			_ = os.Rename(tmp, pidFile)
		}
		time.Sleep(30 * time.Second)
	case "upgrade_parent":
		bindForegroundJobObject()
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
		envv := append(os.Environ(),
			"TUNN_FG_JOB_HELPER=replacement",
			"TUNN_FG_JOB_REPPID="+os.Getenv("TUNN_FG_JOB_REPPID"),
		)
		// node.ExecSelf spawns the replacement with CREATE_BREAKAWAY_FROM_JOB
		// and exits 0 cleanly; upJob kills managed grandchild while replacement survives.
		// Trailing "-- --log ignored" prevents defaultExecSelf from appending
		// "--log <path>" where Go's testing flag parser would reject it.
		if err := node.ExecSelf(exe, []string{exe, "-test.run=^TestForegroundJobHelper$", "--", "--log", "ignored"}, envv); err != nil {
			os.Exit(7)
		}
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

func TestBindUpJobObjectAllowsSelfUpgradeBreakaway(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	managedPIDFile := filepath.Join(dir, "managed.pid")
	repPIDFile := filepath.Join(dir, "replacement.pid")
	stateDir := filepath.Join(dir, "state")

	parent := exec.Command(exe, "-test.run=^TestForegroundJobHelper$")
	parent.Env = append(os.Environ(),
		"TUNN_FG_JOB_HELPER=upgrade_parent",
		"TUNN_FG_JOB_PIDFILE="+managedPIDFile,
		"TUNN_FG_JOB_REPPID="+repPIDFile,
		"TUNN_STATE="+stateDir,
	)
	out, err := parent.CombinedOutput()
	if err != nil {
		t.Fatalf("upgrade_parent failed: %v (out=%q)", err, string(out))
	}

	readPID := func(p string) int {
		t.Helper()
		var pid int
		waitForCond(t, 5*time.Second, p, func() bool {
			b, err := os.ReadFile(p)
			if err != nil {
				return false
			}
			n, err := strconv.Atoi(strings.TrimSpace(string(b)))
			if err != nil || n <= 0 {
				return false
			}
			pid = n
			return true
		})
		return pid
	}

	managedPID := readPID(managedPIDFile)
	repPID := readPID(repPIDFile)

	// Open handle to replacement immediately and ensure cleanup kills it.
	repH, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(repPID))
	if err != nil {
		t.Fatalf("replacement daemon pid %d died immediately on parent exit (OpenProcess: %v)", repPID, err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(repH, 0)
		_, _ = windows.WaitForSingleObject(repH, 2000)
		_ = windows.CloseHandle(repH)
	})

	// Replacement must still be active after parent exited cleanly.
	var exitCode uint32
	if err := windows.GetExitCodeProcess(repH, &exitCode); err != nil {
		t.Fatalf("GetExitCodeProcess(replacement %d): %v", repPID, err)
	}
	if exitCode != 259 { // STILL_ACTIVE
		t.Fatalf("replacement daemon pid %d exited with code %d, want STILL_ACTIVE (259)", repPID, exitCode)
	}

	// Normal managed child (without CREATE_BREAKAWAY_FROM_JOB) must be dead.
	if mh, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(managedPID)); err == nil {
		defer windows.CloseHandle(mh)
		ev, _ := windows.WaitForSingleObject(mh, 2000)
		if ev != windows.WAIT_OBJECT_0 {
			_ = windows.TerminateProcess(mh, 1)
			t.Fatalf("managed child pid %d survived parent exit despite kill-on-close Job Object", managedPID)
		}
	}
}
