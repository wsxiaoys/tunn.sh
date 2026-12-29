//go:build unix

package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestStartOSExposeProcessReapsLingeringGrandchild verifies that an expose ssh
// subprocess that exits while a grandchild keeps stderr open does not deadlock
// startOSExposeProcess's stdout/stderr readers or leak the grandchild.
func TestStartOSExposeProcessReapsLingeringGrandchild(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	pidFile := filepath.Join(dir, "grandchild.pid")
	scriptPath := filepath.Join(dir, "fake-expose-ssh.sh")

	script := "#!/bin/sh\n" +
		"sleep 30 </dev/null >/dev/null &\n" +
		"gpid=$!\n" +
		"printf '%d\\n' \"$gpid\" > '" + pidFile + ".tmp'\n" +
		"mv '" + pidFile + ".tmp' '" + pidFile + "'\n" +
		"printf 'Timeout, server tunn.sh not responding.\\n' >&2\n" +
		"exit 255\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	proc, err := startOSExposeProcess(ctx, exposeRunSpec{
		SSHBin: scriptPath,
	})
	if err != nil {
		t.Fatalf("startOSExposeProcess: %v", err)
	}

	var gpid int
	waitForCond(t, 3*time.Second, "grandchild pid file", func() bool {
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
	t.Cleanup(func() { _ = syscall.Kill(gpid, syscall.SIGKILL) })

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

	var res drainResult
	select {
	case res = <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("startOSExposeProcess hung for >5s with grandchild pid %d holding stderr open", gpid)
	}
	if res.err == nil {
		t.Fatal("Wait() = nil, want non-zero exit error")
	}
	if !strings.Contains(res.stderr, "Timeout, server tunn.sh not responding.") {
		t.Fatalf("stderr = %q, want timeout diagnostic", res.stderr)
	}
	waitForCond(t, 2*time.Second, "grandchild reaped", func() bool {
		return errors.Is(syscall.Kill(gpid, 0), syscall.ESRCH)
	})
}
