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

func replaceFGJobEnv(base []string, overrides ...string) []string {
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

func TestForegroundJobHelper(t *testing.T) {
	mode := os.Getenv("TUNN_FG_JOB_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "grandchild":
		time.Sleep(30 * time.Second)
	case "upgrade-child":
		pidFile := os.Getenv("TUNN_FG_JOB_PIDFILE")
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(os.Getpid())), 0o600); err != nil {
			os.Exit(8)
		}
		if err := os.Rename(tmp, pidFile); err != nil {
			os.Exit(9)
		}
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
		gc.Env = replaceFGJobEnv(os.Environ(), "TUNN_FG_JOB_HELPER=grandchild")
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
	case "upgrade-parent":
		bindForegroundJobObject()
		exe, err := os.Executable()
		if err != nil {
			os.Exit(2)
		}
		childEnv := replaceFGJobEnv(os.Environ(), "TUNN_FG_JOB_HELPER=upgrade-child")
		if err := node.ExecSelf(exe, []string{exe, "-test.run=^TestForegroundJobHelper$", "--", "--log", "unused"}, childEnv); err != nil {
			os.Exit(7)
		}
		os.Exit(10)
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
	parent.Env = replaceFGJobEnv(os.Environ(),
		"TUNN_FG_JOB_HELPER=parent",
		"TUNN_FG_JOB_PIDFILE="+pidFile,
	)
	if err := parent.Start(); err != nil {
		t.Fatalf("Start parent: %v", err)
	}
	parentDone := make(chan struct{})
	go func() {
		_ = parent.Wait()
		close(parentDone)
	}()
	t.Cleanup(func() {
		if parent.Process != nil {
			_ = parent.Process.Kill()
		}
		<-parentDone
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
	t.Cleanup(func() {
		_ = windows.TerminateProcess(gh, 1)
		_, _ = windows.WaitForSingleObject(gh, 2000)
		_ = windows.CloseHandle(gh)
	})

	if err := parent.Process.Kill(); err != nil {
		t.Fatalf("Kill parent: %v", err)
	}
	<-parentDone

	ev, err := windows.WaitForSingleObject(gh, 2000)
	if err != nil {
		t.Fatalf("WaitForSingleObject(grandchild %d): %v", gpid, err)
	}
	if ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("grandchild pid %d survived foreground parent death (>2s, event=%d)", gpid, ev)
	}
}

func TestBindForegroundJobObjectAllowsExecSelfSurvivor(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	tmpDir := t.TempDir()
	stateDir := filepath.Join(tmpDir, "state")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	pidFile := filepath.Join(tmpDir, "replacement.pid")

	parent := exec.Command(exe, "-test.run=^TestForegroundJobHelper$")
	parent.Env = replaceFGJobEnv(os.Environ(),
		"TUNN_FG_JOB_HELPER=upgrade-parent",
		"TUNN_FG_JOB_PIDFILE="+pidFile,
		"TUNN_STATE="+stateDir,
	)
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
		if parent.Process != nil {
			_ = parent.Process.Kill()
		}
		<-parentDone
	})

	select {
	case <-parentDone:
		if parentErr != nil {
			t.Fatalf("upgrade-parent exited with error: %v", parentErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("upgrade-parent did not exit within 5s")
	}

	var gpid int
	waitForCond(t, 5*time.Second, "replacement pid file", func() bool {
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
		t.Fatalf("OpenProcess(replacement %d): %v", gpid, err)
	}
	t.Cleanup(func() {
		_ = windows.TerminateProcess(gh, 1)
		_, _ = windows.WaitForSingleObject(gh, 2000)
		_ = windows.CloseHandle(gh)
	})

	ev, err := windows.WaitForSingleObject(gh, 300)
	if err != nil {
		t.Fatalf("WaitForSingleObject(replacement %d): %v", gpid, err)
	}
	if ev != uint32(windows.WAIT_TIMEOUT) {
		t.Fatalf("replacement pid %d died after upJob closed on ExecSelf exit (event=%d)", gpid, ev)
	}
}
