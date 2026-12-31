//go:build unix

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/usersvc"
)

// TestUnifiedDaemonUpgradeStopsRealExposeSSHChildrenBeforeExec verifies on Unix
// that real exposeSupervisor subprocesses spawned with Setpgid: true (untracked
// by internal/node's children table), along with their process-group
// grandchildren, are terminated and reaped before ExecSelf is invoked.
func TestUnifiedDaemonUpgradeStopsRealExposeSSHChildrenBeforeExec(t *testing.T) {
	_, stateDir := statusEnv(t)
	withAppDeps(t)

	dir := t.TempDir()
	pidsFile := filepath.Join(dir, "expose-pids.txt")
	scriptPath := filepath.Join(dir, "fake-expose-ssh.sh")
	script := "#!/bin/sh\n" +
		"sleep 30 </dev/null >/dev/null &\n" +
		"gpid=$!\n" +
		"printf '%d %d\\n' \"$$\" \"$gpid\" > '" + pidsFile + ".tmp'\n" +
		"mv '" + pidsFile + ".tmp' '" + pidsFile + "'\n" +
		"wait \"$gpid\"\n"
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = false
	p.Expose = []prefs.ExposeRule{
		{Name: "web", Target: "127.0.0.1:8080"},
	}
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

	var childPID, grandPID atomic.Int32
	triggerUpgrade := make(chan struct{})
	var execCalled atomic.Bool
	var execErr atomic.Pointer[string]
	newBin := filepath.Join(env.CacheDir(), selfupdate.BinaryName())
	sockPath := daemonSockPath()

	supCfg := daemonSupervisorConfig{
		Mode:    daemonModeUnified,
		NoPanel: true,
		Deps: daemonDeps{
			NodeStopTimeout: 5 * time.Second,
			FetchRoomInfo:   func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
			ExposeNetmon:    func(context.Context) (<-chan netmon.Change, func()) { return nil, func() {} },
			ExposeStart: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				spec.SSHBin = scriptPath
				spec.Args = nil
				return startOSExposeProcess(ctx, spec)
			},
			RunNode: func(ctx context.Context, cfg node.Config) error {
				select {
				case <-triggerUpgrade:
				case <-ctx.Done():
					return nil
				}
				if err := cfg.OnUpgradeReady(newBin); err != nil {
					return err
				}
				<-ctx.Done()
				return nil
			},
			RefreshInstall: func(node.Config, usersvc.Spec) {},
			ExecSelf: func(string, []string, []string) error {
				execCalled.Store(true)
				cpid := int(childPID.Load())
				gpid := int(grandPID.Load())
				var errs []string
				if err := syscall.Kill(cpid, 0); !errors.Is(err, syscall.ESRCH) {
					errs = append(errs, fmt.Sprintf("expose child pid %d survived ExecSelf (kill 0 err=%v)", cpid, err))
				}
				gDead := false
				deadline := time.Now().Add(2 * time.Second)
				for {
					if errors.Is(syscall.Kill(gpid, 0), syscall.ESRCH) {
						gDead = true
						break
					}
					if !time.Now().Before(deadline) {
						break
					}
					time.Sleep(10 * time.Millisecond)
				}
				if !gDead {
					errs = append(errs, fmt.Sprintf("expose grandchild pid %d survived ExecSelf (kill 0 err=%v)", gpid, syscall.Kill(gpid, 0)))
				}
				if node.DaemonRunning(stateDir) {
					errs = append(errs, "daemon.pid lock still held at ExecSelf")
				}
				if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
					errs = append(errs, fmt.Sprintf("daemon.sock still exists at ExecSelf (err=%v)", err))
				}
				if len(errs) > 0 {
					s := strings.Join(errs, "; ")
					execErr.Store(&s)
				}
				return nil
			},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- runUnifiedDaemon(ctx, supCfg, io.Discard)
	}()

	waitForCond(t, 5*time.Second, "expose child and grandchild started", func() bool {
		b, err := os.ReadFile(pidsFile)
		if err != nil {
			return false
		}
		fields := strings.Fields(string(b))
		if len(fields) != 2 {
			return false
		}
		c, err1 := strconv.Atoi(fields[0])
		g, err2 := strconv.Atoi(fields[1])
		if err1 != nil || err2 != nil || c <= 0 || g <= 0 {
			return false
		}
		childPID.Store(int32(c))
		grandPID.Store(int32(g))
		return syscall.Kill(c, 0) == nil && syscall.Kill(g, 0) == nil
	})
	t.Cleanup(func() {
		if c := int(childPID.Load()); c > 0 {
			_ = syscall.Kill(-c, syscall.SIGKILL)
		}
		if g := int(grandPID.Load()); g > 0 {
			_ = syscall.Kill(g, syscall.SIGKILL)
		}
	})

	close(triggerUpgrade)

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("runUnifiedDaemon exit = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runUnifiedDaemon hung waiting for upgrade handoff")
	}
	if !execCalled.Load() {
		t.Fatal("ExecSelf was not called")
	}
	if msg := execErr.Load(); msg != nil {
		t.Fatal(*msg)
	}
}
