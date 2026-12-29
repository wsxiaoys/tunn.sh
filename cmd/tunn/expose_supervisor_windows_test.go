//go:build windows

package main

import (
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestExposeWindowsProcHelper(t *testing.T) {
	mode := os.Getenv("TUNN_EXPOSE_WIN_HELPER")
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
		gc := exec.Command(exe, "-test.run=^TestExposeWindowsProcHelper$")
		gc.Env = append(os.Environ(), "TUNN_EXPOSE_WIN_HELPER=grandchild")
		// Inherit parent's stdout/stderr pipes to mirror `ssh -R` +
		// `ProxyCommand tunn.exe _ssh443`.
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		pidFile := os.Getenv("TUNN_EXPOSE_WIN_PIDFILE")
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			_ = gc.Process.Kill()
			os.Exit(4)
		}
		if err := os.Rename(tmp, pidFile); err != nil {
			_ = gc.Process.Kill()
			os.Exit(5)
		}
		_, _ = os.Stderr.WriteString("expose-helper-ready\n")
		if os.Getenv("TUNN_EXPOSE_WIN_EXIT_NOW") == "1" {
			os.Exit(255)
		}
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func TestStartOSExposeProcessCancelReapsGrandchild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	t.Setenv("TUNN_EXPOSE_WIN_HELPER", "parent")
	t.Setenv("TUNN_EXPOSE_WIN_PIDFILE", pidFile)
	t.Setenv("TUNN_EXPOSE_WIN_EXIT_NOW", "")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	proc, err := startOSExposeProcess(ctx, exposeRunSpec{
		SSHBin: exe,
		Args:   []string{"-test.run=^TestExposeWindowsProcHelper$"},
	})
	if err != nil {
		t.Fatalf("startOSExposeProcess: %v", err)
	}

	type drainResult struct {
		stderr string
		err    error
	}
	done := make(chan drainResult, 1)
	go func() {
		var wg sync.WaitGroup
		var errBytes []byte
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, proc.Stdout())
		}()
		go func() {
			defer wg.Done()
			errBytes, _ = io.ReadAll(proc.Stderr())
		}()
		wg.Wait()
		done <- drainResult{stderr: string(errBytes), err: proc.Wait()}
	}()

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

	cancelStart := time.Now()
	cancel()

	select {
	case <-done:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("startOSExposeProcess did not unblock promptly (<1.5s) after cancel; grandchild pid %d still holding stderr", gpid)
	}
	if elapsed := time.Since(cancelStart); elapsed >= 2*time.Second {
		t.Fatalf("cancel teardown took %v (>= 2s WaitDelay), expected immediate Job Object reap", elapsed)
	}

	ev, err := windows.WaitForSingleObject(gh, 2000)
	if err != nil {
		t.Fatalf("WaitForSingleObject(grandchild %d): %v", gpid, err)
	}
	if ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("grandchild pid %d still alive after 2s (event=%d)", gpid, ev)
	}
}

func TestStartOSExposeProcessNaturalExitReapsGrandchild(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	t.Setenv("TUNN_EXPOSE_WIN_HELPER", "parent")
	t.Setenv("TUNN_EXPOSE_WIN_PIDFILE", pidFile)
	t.Setenv("TUNN_EXPOSE_WIN_EXIT_NOW", "1")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	proc, err := startOSExposeProcess(ctx, exposeRunSpec{
		SSHBin: exe,
		Args:   []string{"-test.run=^TestExposeWindowsProcHelper$"},
	})
	if err != nil {
		t.Fatalf("startOSExposeProcess: %v", err)
	}

	type drainResult struct {
		stderr string
		err    error
	}
	done := make(chan drainResult, 1)
	go func() {
		var wg sync.WaitGroup
		var errBytes []byte
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, proc.Stdout())
		}()
		go func() {
			defer wg.Done()
			errBytes, _ = io.ReadAll(proc.Stderr())
		}()
		wg.Wait()
		done <- drainResult{stderr: string(errBytes), err: proc.Wait()}
	}()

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
		// Grandchild may already have been reaped if WaitDelay elapsed before OpenProcess.
		gh = 0
	} else {
		defer windows.CloseHandle(gh)
		t.Cleanup(func() { _ = windows.TerminateProcess(gh, 1) })
	}

	var res drainResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("startOSExposeProcess hung >5s with lingering grandchild pid %d", gpid)
	}
	if res.err == nil {
		t.Fatal("Wait() = nil, want non-zero exit error")
	}
	if !strings.Contains(res.stderr, "expose-helper-ready") {
		t.Fatalf("stderr = %q, want expose-helper-ready", res.stderr)
	}
	if gh != 0 {
		ev, err := windows.WaitForSingleObject(gh, 2000)
		if err != nil {
			t.Fatalf("WaitForSingleObject(grandchild %d): %v", gpid, err)
		}
		if ev != windows.WAIT_OBJECT_0 {
			t.Fatalf("grandchild pid %d still alive after 2s (event=%d)", gpid, ev)
		}
	}
}
