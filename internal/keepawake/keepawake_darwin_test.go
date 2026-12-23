//go:build darwin

package keepawake

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestCaffeinateArgs(t *testing.T) {
	t.Parallel()
	if got, want := caffeinateArgs(ModeAC, 1234), []string{"-s", "-w", "1234"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ModeAC args = %v, want %v", got, want)
	}
	if got, want := caffeinateArgs(ModeAlways, 1234), []string{"-i", "-w", "1234"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("ModeAlways args = %v, want %v", got, want)
	}
}

func TestDarwinMissingBinaryDegradesGracefully(t *testing.T) {
	prev := darwinCaffeinateBin
	darwinCaffeinateBin = filepath.Join(t.TempDir(), "no-such-caffeinate")
	t.Cleanup(func() { darwinCaffeinateBin = prev })

	var log bytes.Buffer
	ch := make(chan State, 4)
	stop := Start(context.Background(), Config{
		Mode:     ModeAC,
		Log:      &log,
		OnChange: func(st State) { ch <- st },
	})
	defer stop()

	select {
	case st := <-ch:
		if st != StateUnavailable {
			t.Fatalf("state = %q, want %q", st, StateUnavailable)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for StateUnavailable")
	}
	if !strings.Contains(log.String(), "keep-awake unavailable") {
		t.Errorf("log = %q, want unavailable message", log.String())
	}
}

func TestDarwinStartStopAndRestart(t *testing.T) {
	dir := t.TempDir()
	argsFile := filepath.Join(dir, "args.txt")
	pidFile := filepath.Join(dir, "pid.txt")
	countFile := filepath.Join(dir, "count.txt")
	fakeBin := filepath.Join(dir, "fake-caffeinate")

	// First invocation exits immediately with status 1 to exercise restart;
	// second invocation records args + pid and sleeps until killed.
	script := `#!/bin/sh
n=0
if [ -f ` + countFile + ` ]; then
  n=$(cat ` + countFile + `)
fi
n=$((n + 1))
echo "$n" > ` + countFile + `
echo "$@" > ` + argsFile + `
if [ "$n" -eq 1 ]; then
  exit 1
fi
echo $$ > ` + pidFile + `
exec sleep 60
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	prevBin, prevInit, prevMax := darwinCaffeinateBin, darwinInitialBackoff, darwinMaxBackoff
	darwinCaffeinateBin = fakeBin
	darwinInitialBackoff = 20 * time.Millisecond
	darwinMaxBackoff = 50 * time.Millisecond
	t.Cleanup(func() {
		darwinCaffeinateBin = prevBin
		darwinInitialBackoff = prevInit
		darwinMaxBackoff = prevMax
	})

	ch := make(chan State, 10)
	stop := Start(context.Background(), Config{
		Mode:     ModeAlways,
		OnChange: func(st State) { ch <- st },
	})

	// Wait until the second invocation has written its PID file.
	deadline := time.Now().Add(3 * time.Second)
	var childPID int
	for time.Now().Before(deadline) {
		if b, err := os.ReadFile(pidFile); err == nil {
			if p, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && p > 0 {
				childPID = p
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if childPID == 0 {
		t.Fatal("fake caffeinate never restarted and wrote pid file")
	}

	argsBytes, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read args: %v", err)
	}
	wantArgs := "-i -w " + strconv.Itoa(os.Getpid())
	if got := strings.TrimSpace(string(argsBytes)); got != wantArgs {
		t.Fatalf("args = %q, want %q", got, wantArgs)
	}

	// Stop must kill and reap the child cleanly (idempotent).
	stop()
	stop()

	// Process should be gone (ESRCH) and not left as a zombie.
	if err := syscall.Kill(childPID, 0); err == nil {
		t.Fatalf("child pid %d still alive after stop()", childPID)
	}
}
