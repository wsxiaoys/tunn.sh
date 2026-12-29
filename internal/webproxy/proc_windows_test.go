//go:build windows

package webproxy

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestWebproxyProcHelper(t *testing.T) {
	mode := os.Getenv("TUNN_WEBPROXY_PROC_HELPER")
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
		gc := exec.Command(exe, "-test.run=^TestWebproxyProcHelper$")
		gc.Env = append(os.Environ(), "TUNN_WEBPROXY_PROC_HELPER=grandchild")
		// Inherit parent's stdout/stderr so the grandchild keeps the stderr
		// pipe open, matching `ssh -N -D` + `ProxyCommand tunn.exe dial`.
		gc.Stdout = os.Stdout
		gc.Stderr = os.Stderr
		if err := gc.Start(); err != nil {
			os.Exit(3)
		}
		pidFile := os.Getenv("TUNN_WEBPROXY_PIDFILE")
		tmp := pidFile + ".tmp"
		if err := os.WriteFile(tmp, []byte(strconv.Itoa(gc.Process.Pid)), 0o600); err != nil {
			_ = gc.Process.Kill()
			os.Exit(4)
		}
		if err := os.Rename(tmp, pidFile); err != nil {
			_ = gc.Process.Kill()
			os.Exit(5)
		}
		_, _ = os.Stderr.WriteString("webproxy-child-ready\n")
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func TestSetProcGroupHidesWindowAndSetsWaitDelay(t *testing.T) {
	cmd := exec.Command("ssh.exe", "-N")
	setProcGroup(cmd)
	if cmd.SysProcAttr == nil {
		t.Fatal("SysProcAttr is nil, want non-nil")
	}
	wantFlags := uint32(windows.CREATE_NEW_PROCESS_GROUP | windows.CREATE_NO_WINDOW)
	if cmd.SysProcAttr.CreationFlags&wantFlags != wantFlags {
		t.Errorf("CreationFlags = %#x, want bits %#x set", cmd.SysProcAttr.CreationFlags, wantFlags)
	}
	if !cmd.SysProcAttr.HideWindow {
		t.Error("HideWindow = false, want true")
	}
	if cmd.WaitDelay != execWaitDelay {
		t.Errorf("WaitDelay = %v, want %v", cmd.WaitDelay, execWaitDelay)
	}
}

func TestExecProcessKillReapsGrandchildAndUnblocksWait(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	cmd := exec.Command(exe, "-test.run=^TestWebproxyProcHelper$")
	cmd.Env = append(os.Environ(),
		"TUNN_WEBPROXY_PROC_HELPER=parent",
		"TUNN_WEBPROXY_PIDFILE="+pidFile,
	)
	errb := &syncBuffer{}
	cmd.Stderr = errb
	cmd.Stdout = io.Discard

	proc, err := startExecProcess(cmd, errb)
	if err != nil {
		t.Fatalf("startExecProcess: %v", err)
	}
	t.Cleanup(func() { _ = proc.Kill() })

	waitCh := make(chan error, 1)
	go func() { waitCh <- proc.Wait() }()

	var gpid int
	waitFor(t, 5*time.Second, func() bool {
		b, err := os.ReadFile(pidFile)
		if err != nil {
			return false
		}
		n, err := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || n <= 0 {
			return false
		}
		gpid = n
		return strings.Contains(proc.Stderr(), "webproxy-child-ready")
	})

	gh, err := windows.OpenProcess(windows.SYNCHRONIZE|windows.PROCESS_TERMINATE, false, uint32(gpid))
	if err != nil {
		t.Fatalf("OpenProcess(grandchild %d): %v", gpid, err)
	}
	defer windows.CloseHandle(gh)
	t.Cleanup(func() { _ = windows.TerminateProcess(gh, 1) })

	killStart := time.Now()
	if err := proc.Kill(); err != nil {
		t.Fatalf("proc.Kill: %v", err)
	}

	select {
	case <-waitCh:
	case <-time.After(1500 * time.Millisecond):
		t.Fatalf("proc.Wait() did not unblock promptly (<1.5s) after Kill(); grandchild pid %d likely held stderr open", gpid)
	}
	if elapsed := time.Since(killStart); elapsed >= execWaitDelay {
		t.Fatalf("proc.Wait() took %v (>= WaitDelay %v), expected immediate Job Object termination", elapsed, execWaitDelay)
	}

	ev, err := windows.WaitForSingleObject(gh, 2000)
	if err != nil {
		t.Fatalf("WaitForSingleObject(grandchild %d): %v", gpid, err)
	}
	if ev != windows.WAIT_OBJECT_0 {
		t.Fatalf("grandchild pid %d still alive after 2s (event=%d)", gpid, ev)
	}
}

func TestExecProcessKillFallbackWithoutJob(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	cmd := exec.Command(exe, "-test.run=^TestWebproxyProcHelper$")
	cmd.Env = append(os.Environ(), "TUNN_WEBPROXY_PROC_HELPER=grandchild")
	setProcGroup(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatalf("Start: %v", err)
	}
	p := &execProcess{
		cmd:    cmd,
		stderr: &syncBuffer{},
		ctrl:   &procController{cmd: cmd}, // simulates nil Job Object fallback
	}
	waitCh := make(chan error, 1)
	go func() { waitCh <- p.Wait() }()

	if err := p.Kill(); err != nil {
		t.Fatalf("Kill fallback: %v", err)
	}
	select {
	case <-waitCh:
	case <-time.After(2 * time.Second):
		t.Fatal("Wait did not return within 2s on fallback kill")
	}
}
