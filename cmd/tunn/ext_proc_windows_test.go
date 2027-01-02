//go:build windows

package main

import (
	"context"
	"io"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/winjob"
)

func TestWindowsExtProcUsesAllowChildBreakawayAndPerExtBreakawayJob(t *testing.T) {
	origAllow := winExtAllowChildBreakaway
	origAttach := winExtAttachPIDWithBreakaway
	t.Cleanup(func() {
		winExtAllowChildBreakaway = origAllow
		winExtAttachPIDWithBreakaway = origAttach
	})

	var (
		mu       sync.Mutex
		order    []string
		attached int
	)
	winExtAllowChildBreakaway = func() (func() error, error) {
		mu.Lock()
		order = append(order, "allow_breakaway")
		mu.Unlock()
		return func() error {
			mu.Lock()
			order = append(order, "restore_breakaway")
			mu.Unlock()
			return nil
		}, nil
	}
	winExtAttachPIDWithBreakaway = func(pid int) (*winjob.Job, error) {
		mu.Lock()
		order = append(order, "attach_per_ext_job")
		attached = pid
		mu.Unlock()
		return winjob.AttachPIDWithBreakaway(pid)
	}

	cmdExe, err := exec.LookPath("cmd.exe")
	if err != nil {
		t.Skip("cmd.exe not found")
	}
	proc, err := startExtProcessOS(context.Background(), cmdExe, nil, io.Discard, io.Discard, time.Second)
	if err != nil {
		t.Fatalf("startExtProcessOS: %v", err)
	}
	_ = proc.Stop(time.Second)

	mu.Lock()
	gotOrder := strings.Join(order, ",")
	gotPID := attached
	mu.Unlock()

	if gotOrder != "allow_breakaway,restore_breakaway,attach_per_ext_job" {
		t.Fatalf("winjob call order = %q, want allow_breakaway,restore_breakaway,attach_per_ext_job", gotOrder)
	}
	if gotPID <= 0 {
		t.Fatalf("attached pid = %d, want > 0", gotPID)
	}
}
