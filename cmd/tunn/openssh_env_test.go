package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
)

// fdStateHelperEnv makes the test binary act as a grandchild ssh.exe stand-in:
// it prints the Win32-OpenSSH fd state it inherited and exits.
const fdStateHelperEnv = "TUNN_TEST_PRINT_FD_STATE"

func TestFDStateHelperProcess(t *testing.T) {
	if os.Getenv(fdStateHelperEnv) != "1" {
		t.Skip("helper process only")
	}
	v, ok := os.LookupEnv(win32OpenSSHFDStateEnv)
	fmt.Printf("present=%t value=%q", ok, v)
	os.Exit(0)
}

// inheritedFDState spawns a child the way tunn spawns ssh.exe (default
// environment, i.e. os.Environ()) and reports the fd state the child sees.
func inheritedFDState(t *testing.T) string {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestFDStateHelperProcess$")
	cmd.Env = append(os.Environ(), fdStateHelperEnv+"=1")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("helper: %v", err)
	}
	return strings.TrimSpace(string(out))
}

// TestRunDropsWin32OpenSSHFDState reproduces the Windows ProxyCommand chain
// ssh.exe → tunn dial → ssh.exe: the outer ssh.exe hands `tunn dial` its private
// fd-state variable, and unless run drops it before dispatching, every ssh.exe
// tunn starts inherits a description of the outer ssh.exe's overlapped pipes.
func TestRunDropsWin32OpenSSHFDState(t *testing.T) {
	t.Setenv(win32OpenSSHFDStateEnv, "AQAAAAMDAQA=")

	if got := inheritedFDState(t); got != `present=true value="AQAAAAMDAQA="` {
		t.Fatalf("before drop, child saw %s; want the leaked fd state", got)
	}

	if code := run([]string{"help"}, io.Discard, io.Discard); code != 0 {
		t.Fatalf("run help exit = %d, want 0", code)
	}

	if v, ok := os.LookupEnv(win32OpenSSHFDStateEnv); ok {
		t.Fatalf("fd state still in the environment: %q", v)
	}
	if got := inheritedFDState(t); got != `present=false value=""` {
		t.Fatalf("after drop, child saw %s; want no fd state", got)
	}
}
