//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/usersvc"
	"tunn.sh/pkg/ext"
)

func TestExtSupervisorBackoffEnvAndLogRing(t *testing.T) {
	t.Parallel()

	ring := newLogRing(64)
	var fileBuf bytes.Buffer
	var mu sync.Mutex
	var envSeen []string
	var startCount int
	secondStarted := make(chan struct{}, 1)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sup := newExtSupervisor(ctx, extSupervisorConfig{
		CacheDir:       func() string { return "/fake/cache" },
		StateDir:       func() string { return "/fake/state" },
		ConfigDir:      func() string { return "/fake/config" },
		SockPath:       "/fake/state/daemon.sock",
		GOOS:           "linux",
		Ring:           ring,
		FileOut:        &syncWriter{w: &fileBuf},
		InitialBackoff: 15 * time.Millisecond,
		MaxBackoff:     60 * time.Millisecond,
		StopGrace:      200 * time.Millisecond,
		Start: func(_ context.Context, name, binPath string, envv []string, stdout, _ io.Writer, _ time.Duration) (extProcess, error) {
			mu.Lock()
			startCount++
			n := startCount
			if envSeen == nil {
				envSeen = append([]string(nil), envv...)
			}
			mu.Unlock()
			_, _ = io.WriteString(stdout, "attempt "+strconv.Itoa(n)+" "+binPath+"\n")
			fp := newFakeExtProc(nil)
			if n == 1 {
				fp.exitWith(errors.New("crash-1"))
				return fp, nil
			}
			select {
			case secondStarted <- struct{}{}:
			default:
			}
			return fp, nil
		},
	})

	if err := sup.Start("app"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	select {
	case <-secondStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("extSupervisor did not restart crashed extension with backoff")
	}

	// Verify required env vars explicitly passed.
	wantEnv := map[string]string{
		"TUNN_DAEMON_SOCK": "/fake/state/daemon.sock",
		"TUNN_STATE":       "/fake/state",
		"TUNN_CONFIG":      "/fake/config",
	}
	for k, want := range wantEnv {
		found := ""
		for _, kv := range envSeen {
			if ek, ev, ok := strings.Cut(kv, "="); ok && ek == k {
				found = ev
			}
		}
		if found != want {
			t.Errorf("child env %s = %q, want %q", k, found, want)
		}
	}

	// Verify logRing tagged with ext:app.
	lines := ring.SnapshotSource(20, "ext:app")
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "[ext:app] attempt 1 /fake/cache/tunn-app") ||
		!strings.Contains(joined, "[ext:app] attempt 2 /fake/cache/tunn-app") {
		t.Errorf("ext:app logRing lines = %q", joined)
	}

	sup.Close()
	if sup.IsSupervised("app") {
		t.Fatal("app still supervised after Close")
	}
}

func TestExtSupervisorUnixPIDOnlyKillPreservesDetachedGrandchild(t *testing.T) {
	t.Parallel()

	tmp := t.TempDir()
	gcPIDFile := filepath.Join(tmp, "gc.pid")
	childReadyFile := filepath.Join(tmp, "ready")

	// Script spawns a detached grandchild (setsid/nohup-style background sleeper)
	// and then sleeps itself. Stopping the extension must signal ONLY the direct
	// extension PID (NEVER -pgid), leaving the detached grandchild alive.
	scriptPath := filepath.Join(tmp, "tunn-app")
	script := `#!/bin/sh
setsid sh -c 'echo $$ > "` + gcPIDFile + `.tmp"; mv "` + gcPIDFile + `.tmp" "` + gcPIDFile + `"; exec sleep 30' </dev/null >/dev/null 2>&1 &
touch "` + childReadyFile + `"
trap 'exit 0' TERM
while true; do sleep 1; done
`
	if err := os.WriteFile(scriptPath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sup := newExtSupervisor(ctx, extSupervisorConfig{
		CacheDir:  func() string { return tmp },
		StateDir:  func() string { return tmp },
		ConfigDir: func() string { return tmp },
		SockPath:  filepath.Join(tmp, "daemon.sock"),
		GOOS:      "linux",
		StopGrace: 1 * time.Second,
	})
	if err := sup.Start("app"); err != nil {
		t.Fatalf("Start: %v", err)
	}

	waitUntil(t, 3*time.Second, "detached grandchild pid file", func() bool {
		b, err := os.ReadFile(gcPIDFile)
		return err == nil && len(bytes.TrimSpace(b)) > 0
	})
	rawPID, err := os.ReadFile(gcPIDFile)
	if err != nil {
		t.Fatal(err)
	}
	gcPID, err := strconv.Atoi(strings.TrimSpace(string(rawPID)))
	if err != nil || gcPID <= 0 {
		t.Fatalf("invalid gc pid %q", string(rawPID))
	}
	t.Cleanup(func() {
		_ = syscall.Kill(gcPID, syscall.SIGKILL)
	})

	// Stop extension: must wait for direct child to exit and be reaped,
	// while preserving the detached grandchild.
	sup.Stop("app")

	if err := syscall.Kill(gcPID, 0); err != nil {
		t.Fatalf("detached grandchild pid %d was killed when stopping extension: %v", gcPID, err)
	}
}

func TestDaemonExtRoutesLocalOnly403OverTCPAndSSH(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	p0 := prefs.Default()
	p0.Node.Enabled = true
	if err := prefs.Save(env.DataDir(), p0); err != nil {
		t.Fatal(err)
	}

	panelPort := testport.FreeTCPPortPair(t)
	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	appDeps.Daemon.RunNode = func(ctx context.Context, _ node.Config) error {
		<-ctx.Done()
		return nil
	}
	appDeps.Daemon.ExtStart = func(_ context.Context, _, _ string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
		return newFakeExtProc(nil), nil
	}

	readyCh := make(chan string, 1)
	dCtx, dCancel := context.WithCancel(context.Background())
	defer dCancel()
	dDone := make(chan int, 1)
	go func() {
		dDone <- runUnifiedDaemon(dCtx, daemonSupervisorConfig{
			Mode:              daemonModeUnified,
			PanelPortOverride: panelPort,
			PanelPortSet:      true,
			SkipLogFile:       true,
			OnReady: func(panelAddr, _ string) {
				readyCh <- panelAddr
			},
		}, io.Discard)
	}()
	panelAddr := <-readyCh

	// 1. Local daemon.sock allows /v1/ext/{name}/{start,restart,stop} (200).
	dc := newDaemonClient(daemonSockPath())
	for _, action := range []string{"start", "restart", "stop"} {
		req, _ := http.NewRequest(http.MethodPost, "http://daemon/v1/ext/app/"+action, nil)
		resp, err := dc.httpClient(3 * time.Second).Do(req)
		if err != nil {
			t.Fatalf("unix POST /v1/ext/app/%s: %v", action, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("unix POST /v1/ext/app/%s = %d, want 200", action, resp.StatusCode)
		}
	}

	// 2. TCP panel listener rejects /v1/ext/{name}/{start,stop,restart} with 403.
	for _, action := range []string{"start", "stop", "restart"} {
		req, _ := http.NewRequest(http.MethodPost, "http://"+panelAddr+"/v1/ext/app/"+action, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("tcp POST /v1/ext/app/%s: %v", action, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("tcp POST /v1/ext/app/%s = %d, want 403", action, resp.StatusCode)
		}
	}

	// 3. SSH controlMux rejects /v1/ext/{name}/{start,stop,restart} with 403.
	// Verified directly via internal/node's controlHandler (daemon.sock over SSH).
	dCancel()
	<-dDone
}

func TestDaemonExecSelfClosesExtHostBeforeStoppingExtChildren(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	p0 := prefs.Default()
	p0.Node.Enabled = true
	p0.Node.Ext = map[string]prefs.ExtPrefs{"app": {Enabled: true}}
	if err := prefs.Save(env.DataDir(), p0); err != nil {
		t.Fatal(err)
	}

	var (
		orderMu    sync.Mutex
		order      []string
		extStopped atomic.Bool
	)
	record := func(step string) {
		orderMu.Lock()
		order = append(order, step)
		orderMu.Unlock()
	}

	extStartedCh := make(chan struct{}, 1)
	regClosed := make(chan struct{})
	triggerUpgrade := make(chan struct{})
	readyCh := make(chan string, 1)

	dCtx, dCancel := context.WithCancel(context.Background())
	defer dCancel()
	dDone := make(chan int, 1)

	newBin := filepath.Join(env.CacheDir(), selfupdate.BinaryName())
	go func() {
		dDone <- runUnifiedDaemon(dCtx, daemonSupervisorConfig{
			Mode:        daemonModeUnified,
			NoPanel:     true,
			SkipLogFile: true,
			OnReady: func(_, sockPath string) {
				readyCh <- sockPath
			},
			Deps: daemonDeps{
				FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
				RunNode: func(ctx context.Context, cfg node.Config) error {
					select {
					case <-triggerUpgrade:
						_ = cfg.OnUpgradeReady(newBin)
					case <-ctx.Done():
					}
					<-ctx.Done()
					return nil
				},
				ExtStart: func(_ context.Context, _, _ string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
					fp := newFakeExtProc(func() {
						// extHost.Close() must have ALREADY disconnected registered
						// extensions before extSup.Close() stops child processes.
						select {
						case <-regClosed:
						case <-time.After(2 * time.Second):
							t.Error("extHost was not closed before stopping extension child")
						}
						record("ext_child_stopped")
						extStopped.Store(true)
					})
					select {
					case extStartedCh <- struct{}{}:
					default:
					}
					return fp, nil
				},
				ReapChildren:   func(time.Duration) { record("reap_children") },
				RefreshInstall: func(node.Config, usersvc.Spec) { record("refresh_install") },
				ExecSelf: func(string, []string, []string) error {
					if !extStopped.Load() {
						t.Error("ExecSelf called before supervised extension child was stopped and waited")
					}
					record("exec_self")
					return nil
				},
			},
		}, io.Discard)
	}()

	sockPath := <-readyCh
	<-extStartedCh

	// Register a live extension connection on daemon.sock so we can prove
	// extHost.Close() fires BEFORE ext_child_stopped and ExecSelf.
	regReady := make(chan struct{}, 1)
	client := ext.NewClient(ext.ClientConfig{
		Name:        "app",
		SocketPath:  sockPath,
		Transport:   ext.TransportHTTP,
		OnConnected: func() { regReady <- struct{}{} },
	})
	cCtx, cCancel := context.WithCancel(context.Background())
	defer cCancel()
	go func() {
		_ = client.ConnectOnce(cCtx)
		record("ext_host_closed")
		close(regClosed)
	}()
	<-regReady

	close(triggerUpgrade)
	select {
	case code := <-dDone:
		if code != 0 {
			t.Fatalf("daemon exited with code %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not finish ExecSelf handoff")
	}

	orderMu.Lock()
	got := append([]string(nil), order...)
	orderMu.Unlock()

	idxOf := func(step string) int {
		for i, s := range got {
			if s == step {
				return i
			}
		}
		return -1
	}
	iStop := idxOf("ext_child_stopped")
	iExec := idxOf("exec_self")
	if iStop < 0 || iExec < 0 || iStop >= iExec {
		t.Fatalf("expected ext_child_stopped before exec_self; order = %v", got)
	}
}

func TestExtAutoUpgradeOnWelcomeWaitsForIdleAndSwapsChildOnly(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	p0 := prefs.Default()
	p0.AutoUpdate = true
	p0.Node.Enabled = true
	p0.Node.Ext = map[string]prefs.ExtPrefs{"app": {Enabled: true}}
	if err := prefs.Save(env.DataDir(), p0); err != nil {
		t.Fatal(err)
	}

	v1 := []byte("#!/bin/sh\necho v1\n")
	v2 := []byte("#!/bin/sh\nif [ \"$1\" = \"version\" ]; then echo v2; exit 0; fi\n")
	if err := os.MkdirAll(env.CacheDir(), 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(env.CacheDir(), selfupdate.ExtBinaryName("app"))
	if err := os.WriteFile(dst, v1, 0o755); err != nil {
		t.Fatal(err)
	}

	srv, pubKeys := setupSignedExtReleaseServer(t, "app", map[string][]byte{"prod": v2}, nil)
	withSelfupdateReleaseOverrides(t, srv.URL+"/releases/", pubKeys)

	var (
		mu       sync.Mutex
		events   []string
		restarts atomic.Int32
		idleFlag atomic.Bool
	)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sup := newExtSupervisor(ctx, extSupervisorConfig{
		SockPath: daemonSockPath(),
		GOOS:     runtime.GOOS,
		Start: func(_ context.Context, name, _ string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
			mu.Lock()
			events = append(events, "start:"+name)
			mu.Unlock()
			restarts.Add(1)
			return newFakeExtProc(func() {
				mu.Lock()
				events = append(events, "stop:"+name)
				mu.Unlock()
			}), nil
		},
	})
	if err := sup.Start("app"); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 2*time.Second, "initial app start", func() bool { return restarts.Load() == 1 })

	updater := newExtAutoUpdater(ctx, sup, func() bool { return true }, srv.Client(), 15*time.Millisecond, io.Discard)
	updater.preflight = func(context.Context, string) error { return nil }

	// Node is busy initially -> auto-upgrade must wait and NOT replace binary yet.
	idleFlag.Store(false)
	updater.OnWelcome(node.WelcomeInfo{
		DownloadURL: srv.URL + "/releases/prod/tunn-linux-amd64",
		IsIdle:      idleFlag.Load,
	})

	// Confirm binary is still v1 while busy, then flip idle -> true and notify.
	gotBusy, _ := os.ReadFile(dst)
	if !bytes.Equal(gotBusy, v1) {
		t.Fatalf("binary swapped while node was busy")
	}

	idleFlag.Store(true)
	updater.NotifyIdle()

	waitUntil(t, 3*time.Second, "app binary swapped and child restarted after idle", func() bool {
		b, err := os.ReadFile(dst)
		return err == nil && bytes.Equal(b, v2) && restarts.Load() == 2
	})

	mu.Lock()
	gotEvents := strings.Join(events, ",")
	mu.Unlock()
	if gotEvents != "start:app,stop:app,start:app" {
		t.Errorf("events = %q, want start:app,stop:app,start:app", gotEvents)
	}
	sup.Close()
}

func TestExtAutoUpgradeGuardsNodeStoppedDisabledRemovedAndTunnSync(t *testing.T) {
	cases := []struct {
		name      string
		mutate    func(t *testing.T, dst string, nodeRunning *atomic.Bool)
		wantExist bool
		wantBytes []byte
	}{
		{
			name: "node_stopped_during_wait_idle",
			mutate: func(t *testing.T, _ string, nodeRunning *atomic.Bool) {
				// Simulate `tunn disconnect`: Node stops (prefs.Node.Enabled=false)
				// while preserving prefs.Node.Ext["app"].Enabled=true.
				nodeRunning.Store(false)
				if _, err := prefs.Update(env.DataDir(), func(p *prefs.Prefs) error {
					p.Node.Enabled = false
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			},
			wantExist: true,
			wantBytes: []byte("#!/bin/sh\necho v1\n"),
		},
		{
			name: "ext_disabled_during_wait_idle",
			mutate: func(t *testing.T, _ string, _ *atomic.Bool) {
				if _, err := prefs.Update(env.DataDir(), func(p *prefs.Prefs) error {
					p.Node.Ext = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
			},
			wantExist: true,
			wantBytes: []byte("#!/bin/sh\necho v1\n"),
		},
		{
			name: "ext_removed_during_wait_idle",
			mutate: func(t *testing.T, dst string, _ *atomic.Bool) {
				if _, err := prefs.Update(env.DataDir(), func(p *prefs.Prefs) error {
					p.Node.Ext = nil
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(dst); err != nil {
					t.Fatal(err)
				}
			},
			wantExist: false,
		},
	}

	v1 := []byte("#!/bin/sh\necho v1\n")
	v2 := []byte("#!/bin/sh\necho v2\n")

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statusEnv(t)
			withAppDeps(t)

			p0 := prefs.Default()
			p0.AutoUpdate = true
			p0.Node.Enabled = true
			p0.Node.Ext = map[string]prefs.ExtPrefs{"app": {Enabled: true}}
			if err := prefs.Save(env.DataDir(), p0); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(env.CacheDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			dst := filepath.Join(env.CacheDir(), selfupdate.ExtBinaryName("app"))
			if err := os.WriteFile(dst, v1, 0o755); err != nil {
				t.Fatal(err)
			}

			srv, pubKeys := setupSignedExtReleaseServer(t, "app", map[string][]byte{"prod": v2}, nil)
			withSelfupdateReleaseOverrides(t, srv.URL+"/releases/", pubKeys)

			var starts, stops atomic.Int32
			var idleFlag, nodeRunning atomic.Bool
			nodeRunning.Store(true)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			sup := newExtSupervisor(ctx, extSupervisorConfig{
				SockPath: daemonSockPath(),
				GOOS:     runtime.GOOS,
				Start: func(_ context.Context, _, _ string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
					starts.Add(1)
					return newFakeExtProc(func() { stops.Add(1) }), nil
				},
			})
			defer sup.Close()

			preflightDone := make(chan struct{})
			updater := newExtAutoUpdater(ctx, sup, nodeRunning.Load, srv.Client(), 15*time.Millisecond, io.Discard)
			updater.preflight = func(context.Context, string) error {
				close(preflightDone)
				return nil
			}

			idleFlag.Store(false)
			updater.OnWelcome(node.WelcomeInfo{
				DownloadURL: srv.URL + "/releases/prod/tunn-linux-amd64",
				IsIdle:      idleFlag.Load,
			})

			select {
			case <-preflightDone:
			case <-time.After(3 * time.Second):
				t.Fatal("timed out waiting for auto-upgrade preflight before waitIdle")
			}

			tc.mutate(t, dst, &nodeRunning)
			idleFlag.Store(true)
			updater.NotifyIdle()

			waitUntil(t, 3*time.Second, "extAutoUpdater goroutine to finish", func() bool {
				updater.mu.Lock()
				defer updater.mu.Unlock()
				return !updater.inFlight
			})

			if starts.Load() != 0 {
				t.Errorf("extension was unexpectedly started %d times, want 0", starts.Load())
			}
			if stops.Load() != 0 {
				t.Errorf("extension stop called %d times, want 0", stops.Load())
			}
			got, err := os.ReadFile(dst)
			if tc.wantExist {
				if err != nil {
					t.Fatalf("expected %s to remain on disk: %v", dst, err)
				}
				if !bytes.Equal(got, tc.wantBytes) {
					t.Errorf("binary on disk = %q, want unchanged %q", got, tc.wantBytes)
				}
			} else if !errors.Is(err, os.ErrNotExist) {
				t.Errorf("deleted binary %s was resurrected (err=%v)", dst, err)
			}
		})
	}

	t.Run("tunn_sync_false_disables_autoupgrade", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)
		t.Setenv("TUNN_SYNC", "false")

		p0 := prefs.Default()
		p0.AutoUpdate = true
		p0.Node.Enabled = true
		p0.Node.Ext = map[string]prefs.ExtPrefs{"app": {Enabled: true}}
		if err := prefs.Save(env.DataDir(), p0); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(env.CacheDir(), 0o755); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(env.CacheDir(), selfupdate.ExtBinaryName("app"))
		if err := os.WriteFile(dst, v1, 0o755); err != nil {
			t.Fatal(err)
		}

		srv, pubKeys := setupSignedExtReleaseServer(t, "app", map[string][]byte{"prod": v2}, nil)
		withSelfupdateReleaseOverrides(t, srv.URL+"/releases/", pubKeys)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var starts atomic.Int32
		sup := newExtSupervisor(ctx, extSupervisorConfig{
			SockPath: daemonSockPath(),
			GOOS:     runtime.GOOS,
			Start: func(_ context.Context, _, _ string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
				starts.Add(1)
				return newFakeExtProc(nil), nil
			},
		})
		defer sup.Close()

		updater := newExtAutoUpdater(ctx, sup, func() bool { return true }, srv.Client(), 15*time.Millisecond, io.Discard)
		updater.OnWelcome(node.WelcomeInfo{
			DownloadURL: srv.URL + "/releases/prod/tunn-linux-amd64",
			IsIdle:      func() bool { return true },
		})

		updater.mu.Lock()
		inFlight := updater.inFlight
		updater.mu.Unlock()
		if inFlight {
			t.Fatal("extAutoUpdater started background check despite TUNN_SYNC=false")
		}
		if starts.Load() != 0 {
			t.Errorf("starts = %d, want 0", starts.Load())
		}
		got, _ := os.ReadFile(dst)
		if !bytes.Equal(got, v1) {
			t.Errorf("binary changed under TUNN_SYNC=false: got %q, want %q", got, v1)
		}
	})
}

func TestDaemonExtStartAndRestartNoopWhenNodeStopped(t *testing.T) {
	statusEnv(t)

	// Unified daemon in Device-only mode (Node.Enabled=false, Device.Enabled=true).
	p0 := prefs.Default()
	p0.Node.Enabled = false
	p0.Device.Enabled = true
	p0.Node.Ext = map[string]prefs.ExtPrefs{"app": {Enabled: true}}
	if err := prefs.Save(env.DataDir(), p0); err != nil {
		t.Fatal(err)
	}

	var extStarts atomic.Int32
	_, sockPath, dCancel, dDone := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		SkipLogFile: true,
		Deps: daemonDeps{
			ExtStart: func(_ context.Context, _, _ string, _ []string, _, _ io.Writer, _ time.Duration) (extProcess, error) {
				extStarts.Add(1)
				return newFakeExtProc(nil), nil
			},
		},
	}, nil)

	dc := newDaemonClient(sockPath)
	httpClient := dc.httpClient(5 * time.Second)

	for _, action := range []string{"start", "restart"} {
		resp, err := httpClient.Post("http://daemon/v1/ext/app/"+action, "application/json", nil)
		if err != nil {
			t.Fatalf("POST /v1/ext/app/%s: %v", action, err)
		}
		var body struct {
			Name    string `json:"name"`
			Running bool   `json:"running"`
		}
		decErr := json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("POST /v1/ext/app/%s status = %d, want 200", action, resp.StatusCode)
		}
		if decErr != nil {
			t.Fatalf("decode /v1/ext/app/%s response: %v", action, decErr)
		}
		if body.Name != "app" || body.Running {
			t.Errorf("POST /v1/ext/app/%s body = %+v, want {Name:app Running:false}", action, body)
		}
	}

	if extStarts.Load() != 0 {
		t.Errorf("ExtStart called %d times while Node was stopped, want 0", extStarts.Load())
	}

	dCancel()
	<-dDone
}
