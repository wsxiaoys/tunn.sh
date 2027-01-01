package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/usersvc"
)

// TestUnifiedDaemonUpgradeTeardownBeforeExec verifies across Unix and Windows
// that when node.Run triggers OnUpgradeReady:
//   - Expose workers, SignalMux, HTTP/panel listeners, Device exit proxy, and
//     Node all shut down cleanly before RefreshInstall/ExecSelf (with no 5s
//     stopNode deadlock);
//   - daemon.pid lock and daemon.sock are released before RefreshInstall/ExecSelf;
//   - Device PAC/system proxy settings are preserved (RestorePAC is not called);
//   - RefreshInstall and ExecSelf receive the unified `tunn _daemon` argv with
//     supervisor flags (--port, --log) and reconciled TUNN_DIRECT_PORT env.
func TestUnifiedDaemonUpgradeTeardownBeforeExec(t *testing.T) {
	_, stateDir := statusEnv(t)
	withAppDeps(t)

	p := prefs.Default()
	p.Relay = "relay.example:2222"
	p.Node.Enabled = true
	p.Node.Shell = "zsh"
	p.Node.PeerRelay = false
	p.Node.MDNS = false
	p.Device.Enabled = true
	p.Web.Enabled = true
	p.Expose = []prefs.ExposeRule{
		{Name: "app", Target: "127.0.0.1:8080"},
	}
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

	panelPort := testport.FreeTCPPortPair(t)
	exitPort := upExitPort(panelPort)
	customLog := filepath.Join(t.TempDir(), "custom-daemon.log")
	newBin := filepath.Join(env.CacheDir(), selfupdate.BinaryName())
	sockPath := daemonSockPath()

	var (
		nodeStopped     atomic.Bool
		exposeStarted   atomic.Bool
		exposeStopped   atomic.Bool
		signalStarted   atomic.Bool
		signalStopped   atomic.Bool
		applyPACCalls   atomic.Int32
		restorePACCalls atomic.Int32
		reapCalled      atomic.Bool
		refreshCalled   atomic.Bool
		execCalled      atomic.Bool
	)

	var (
		mu           sync.Mutex
		order        []string
		refreshSpec  usersvc.Spec
		refreshErrs  []string
		execBin      string
		execArgv     []string
		execEnv      []string
		execErrs     []string
		upgradeStart time.Time
	)
	record := func(step string) {
		mu.Lock()
		order = append(order, step)
		mu.Unlock()
	}

	readyCh := make(chan struct{}, 1)
	triggerUpgrade := make(chan struct{})

	supCfg := daemonSupervisorConfig{
		Mode:               daemonModeUnified,
		DirectPortOverride: 31234,
		PanelPortOverride:  panelPort,
		PanelPortSet:       true,
		LogPath:            customLog,
		OnReady: func(string, string) {
			select {
			case readyCh <- struct{}{}:
			default:
			}
		},
		Deps: daemonDeps{
			NodeStopTimeout: 5 * time.Second,
			FetchRoomInfo: func(context.Context, string) (roomInfo, error) {
				return roomInfo{}, nil
			},
			ApplyPAC: func(string, string) (sysproxy.ApplyResult, error) {
				applyPACCalls.Add(1)
				return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
			},
			RestorePAC: func(string) ([]string, []string, error) {
				restorePACCalls.Add(1)
				return []string{"Wi-Fi"}, nil, nil
			},
			LoadPACState: func(string) (sysproxy.State, bool, error) {
				return sysproxy.State{}, false, nil
			},
			RunSignal: func(ctx context.Context, _ cli.SignalProxyConfig) error {
				signalStarted.Store(true)
				<-ctx.Done()
				signalStopped.Store(true)
				record("signal_stopped")
				return ctx.Err()
			},
			ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) {
				return nil, func() {}
			},
			ExposeStart: func(ctx context.Context, _ exposeRunSpec) (exposeProcess, error) {
				proc := newFakeExposeProc()
				exposeStarted.Store(true)
				go func() {
					<-ctx.Done()
					exposeStopped.Store(true)
					record("expose_stopped")
					proc.finish(ctx.Err())
				}()
				return proc, nil
			},
			RunNode: func(ctx context.Context, cfg node.Config) error {
				select {
				case <-triggerUpgrade:
				case <-ctx.Done():
					return nil
				}
				mu.Lock()
				upgradeStart = time.Now()
				mu.Unlock()
				// Invoke OnUpgradeReady synchronously on node.Run's goroutine
				// (matching upgradeOnWelcome): must not deadlock stopNode().
				if err := cfg.OnUpgradeReady(newBin); err != nil {
					return err
				}
				<-ctx.Done()
				nodeStopped.Store(true)
				record("node_stopped")
				return nil
			},
			ReapChildren: func(time.Duration) {
				reapCalled.Store(true)
				record("reap")
			},
			RefreshInstall: func(_ node.Config, spec usersvc.Spec) {
				refreshCalled.Store(true)
				record("refresh")
				var errs []string
				if node.DaemonRunning(stateDir) {
					errs = append(errs, "daemon.pid lock still held at RefreshInstall")
				}
				if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
					errs = append(errs, fmt.Sprintf("daemon.sock still exists at RefreshInstall (err=%v)", err))
				}
				mu.Lock()
				refreshSpec = spec
				refreshErrs = errs
				mu.Unlock()
			},
			ExecSelf: func(argv0 string, argv []string, envv []string) error {
				execCalled.Store(true)
				record("exec")
				var errs []string
				if !nodeStopped.Load() {
					errs = append(errs, "node not stopped before ExecSelf")
				}
				if !exposeStopped.Load() {
					errs = append(errs, "expose not stopped before ExecSelf")
				}
				if !signalStopped.Load() {
					errs = append(errs, "signal mux not stopped before ExecSelf")
				}
				if !reapCalled.Load() {
					errs = append(errs, "ReapChildren not called before ExecSelf")
				}
				if !refreshCalled.Load() {
					errs = append(errs, "RefreshInstall not called before ExecSelf")
				}
				if restorePACCalls.Load() != 0 {
					errs = append(errs, fmt.Sprintf("RestorePAC called %d times, want 0", restorePACCalls.Load()))
				}
				// Verify panel TCP listener is already released.
				if ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(panelPort))); err != nil {
					errs = append(errs, fmt.Sprintf("panel port %d still bound at ExecSelf: %v", panelPort, err))
				} else {
					_ = ln.Close()
				}
				// Verify Device exit TCP listener is already released.
				if ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(exitPort))); err != nil {
					errs = append(errs, fmt.Sprintf("exit port %d still bound at ExecSelf: %v", exitPort, err))
				} else {
					_ = ln.Close()
				}
				// Verify daemon.sock is removed.
				if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
					errs = append(errs, fmt.Sprintf("daemon.sock still present at ExecSelf (err=%v)", err))
				}
				// Verify daemon.pid flock is released and can be acquired by the replacement.
				if node.DaemonRunning(stateDir) {
					errs = append(errs, "daemon.pid lock still held at ExecSelf")
				}
				if lock, err := node.LockDaemon(stateDir); err != nil {
					errs = append(errs, fmt.Sprintf("replacement could not acquire daemon.pid at ExecSelf: %v", err))
				} else {
					lock.Release()
				}
				mu.Lock()
				execBin = argv0
				execArgv = append([]string(nil), argv...)
				execEnv = append([]string(nil), envv...)
				execErrs = errs
				mu.Unlock()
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

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	waitForCond(t, 3*time.Second, "expose and signal mux started", func() bool {
		return exposeStarted.Load() && signalStarted.Load() && applyPACCalls.Load() > 0
	})

	// Trigger upgrade from inside node.Run.
	close(triggerUpgrade)

	var exitCode int
	select {
	case exitCode = <-done:
	case <-time.After(4 * time.Second):
		t.Fatal("runUnifiedDaemon hung during upgrade handoff (possible stopNode deadlock)")
	}
	if exitCode != 0 {
		t.Fatalf("runUnifiedDaemon exitCode = %d, want 0", exitCode)
	}

	mu.Lock()
	elapsed := time.Since(upgradeStart)
	gotRefreshErrs := append([]string(nil), refreshErrs...)
	gotExecErrs := append([]string(nil), execErrs...)
	gotRefreshSpec := refreshSpec
	gotBin := execBin
	gotArgv := execArgv
	gotEnv := execEnv
	gotOrder := append([]string(nil), order...)
	mu.Unlock()

	if elapsed >= 3*time.Second {
		t.Errorf("upgrade handoff took %s, expected well under 5s NodeStopTimeout (order=%v)", elapsed, gotOrder)
	}
	if !execCalled.Load() {
		t.Fatal("ExecSelf was not called")
	}
	if len(gotRefreshErrs) > 0 {
		t.Errorf("RefreshInstall precondition failures: %v", gotRefreshErrs)
	}
	if len(gotExecErrs) > 0 {
		t.Errorf("ExecSelf precondition failures: %v", gotExecErrs)
	}
	if restorePACCalls.Load() != 0 {
		t.Errorf("RestorePAC called %d times, want 0 (PAC must be preserved across self-upgrade)", restorePACCalls.Load())
	}
	if gotBin != newBin {
		t.Errorf("ExecSelf bin = %q, want %q", gotBin, newBin)
	}
	wantArgv := []string{
		newBin,
		"_daemon",
		"--port", strconv.Itoa(panelPort),
		"--log", customLog,
	}
	if !slices.Equal(gotArgv, wantArgv) {
		t.Errorf("ExecSelf argv = %v, want %v", gotArgv, wantArgv)
	}
	if !slices.Equal(gotRefreshSpec.Argv, wantArgv) {
		t.Errorf("RefreshInstall spec.Argv = %v, want %v", gotRefreshSpec.Argv, wantArgv)
	}
	if !slices.Contains(gotEnv, "TUNN_DIRECT_PORT=31234") {
		t.Errorf("ExecSelf env missing TUNN_DIRECT_PORT=31234")
	}
}

// TestUnifiedDaemonUpgradeExecErrorReturnsNonZero verifies that if ExecSelf
// fails after teardown, runUnifiedDaemon exits non-zero so the OS service
// manager restarts the daemon on the swapped binary.
func TestUnifiedDaemonUpgradeExecErrorReturnsNonZero(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = false
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

	newBin := filepath.Join(env.CacheDir(), selfupdate.BinaryName())
	code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
		Mode:    daemonModeUnified,
		NoPanel: true,
		Deps: daemonDeps{
			FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
			RunNode: func(ctx context.Context, cfg node.Config) error {
				if err := cfg.OnUpgradeReady(newBin); err != nil {
					return err
				}
				<-ctx.Done()
				return nil
			},
			ReapChildren:   func(time.Duration) {},
			RefreshInstall: func(node.Config, usersvc.Spec) {},
			ExecSelf: func(string, []string, []string) error {
				return errors.New("simulated exec failure")
			},
		},
	}, io.Discard)
	if code != exitErr {
		t.Fatalf("runUnifiedDaemon exit = %d, want %d on ExecSelf error", code, exitErr)
	}
}

// TestUnifiedDaemonExternalCancelSuppressesUpgradeExec verifies that an
// external shutdown signal (parentCtx cancel) suppresses ExecSelf even if
// node.Run attempts to arm an upgrade concurrently.
func TestUnifiedDaemonExternalCancelSuppressesUpgradeExec(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = false
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	var execCalled atomic.Bool
	ready := make(chan struct{}, 1)
	nodeStarted := make(chan node.Config, 1)

	done := make(chan int, 1)
	go func() {
		done <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:    daemonModeUnified,
			NoPanel: true,
			OnReady: func(string, string) {
				select {
				case ready <- struct{}{}:
				default:
				}
			},
			Deps: daemonDeps{
				FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
				RunNode: func(nctx context.Context, cfg node.Config) error {
					nodeStarted <- cfg
					<-nctx.Done()
					// Late callback after external cancel must be rejected.
					_ = cfg.OnUpgradeReady(filepath.Join(env.CacheDir(), selfupdate.BinaryName()))
					return nil
				},
				ReapChildren:   func(time.Duration) {},
				RefreshInstall: func(node.Config, usersvc.Spec) {},
				ExecSelf: func(string, []string, []string) error {
					execCalled.Store(true)
					return nil
				},
			},
		}, io.Discard)
	}()

	select {
	case <-ready:
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not become ready")
	}
	select {
	case <-nodeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("node did not start")
	}
	cancel()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("exitCode = %d, want 0", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not exit")
	}
	if execCalled.Load() {
		t.Fatal("ExecSelf must not be called on external cancel")
	}
}

// TestForegroundNodeModeDoesNotArmUpgradeCallback verifies that foreground
// `tunn connect -f` sets Foreground=true and leaves OnUpgradeReady nil.
func TestForegroundNodeModeDoesNotArmUpgradeCallback(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	var gotCfg atomic.Pointer[node.Config]
	code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
		Mode:        daemonModeForegroundNode,
		NoPanel:     true,
		SkipLogFile: true,
		Deps: daemonDeps{
			RunNode: func(_ context.Context, cfg node.Config) error {
				cp := cfg
				gotCfg.Store(&cp)
				return nil
			},
		},
	}, io.Discard)
	if code != 0 {
		t.Fatalf("exitCode = %d, want 0", code)
	}
	cfg := gotCfg.Load()
	if cfg == nil {
		t.Fatal("RunNode was not called")
	}
	if !cfg.Foreground {
		t.Error("Foreground = false, want true")
	}
	if cfg.OnUpgradeReady != nil {
		t.Error("OnUpgradeReady must be nil in foreground node mode")
	}
}

// TestUnifiedDaemonUpgradeStripsInheritedDirectPortWhenZero verifies that when
// the daemon runs with DirectPortOverride == 0 (e.g. `--direct-port 0` clearing
// an inherited TUNN_DIRECT_PORT env var), self-upgrade strips TUNN_DIRECT_PORT
// from the ExecSelf environment.
func TestUnifiedDaemonUpgradeStripsInheritedDirectPortWhenZero(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	t.Setenv("TUNN_DIRECT_PORT", "31234")

	p := prefs.Default()
	p.Node.Enabled = true
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

	newBin := filepath.Join(env.CacheDir(), selfupdate.BinaryName())
	var gotEnv []string
	code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
		Mode:               daemonModeUnified,
		DirectPortOverride: 0,
		NoPanel:            true,
		Deps: daemonDeps{
			FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
			RunNode: func(ctx context.Context, cfg node.Config) error {
				if cfg.DirectPort != 0 {
					t.Errorf("cfg.DirectPort = %d, want 0", cfg.DirectPort)
				}
				if err := cfg.OnUpgradeReady(newBin); err != nil {
					return err
				}
				<-ctx.Done()
				return nil
			},
			ReapChildren:   func(time.Duration) {},
			RefreshInstall: func(node.Config, usersvc.Spec) {},
			ExecSelf: func(_ string, _ []string, envv []string) error {
				gotEnv = append([]string(nil), envv...)
				return nil
			},
		},
	}, io.Discard)
	if code != 0 {
		t.Fatalf("runUnifiedDaemon exit = %d, want 0", code)
	}
	for _, kv := range gotEnv {
		if k, _, _ := strings.Cut(kv, "="); strings.EqualFold(k, "TUNN_DIRECT_PORT") {
			t.Fatalf("ExecSelf env retained %q when DirectPortOverride=0", kv)
		}
	}
}

// TestUnifiedDaemonUpgradeSystemdRefreshDirectPort verifies end-to-end through
// runUnifiedDaemon + upgradeSpec + usersvc.InstallSystemd(RefreshOnly) that:
//   - Units installed with TUNN_DIRECT_PORT= preserve it on self-upgrade.
//   - Units manually edited with ExecStart ... --direct-port P migrate it to
//     Environment="TUNN_DIRECT_PORT=P" on self-upgrade.
//   - Units on hosts with external TUNN_DIRECT_PORT injection (e.g.
//     /etc/environment.d/ or a systemd drop-in, so tunn.service contains
//     neither TUNN_DIRECT_PORT= nor --direct-port) never have TUNN_DIRECT_PORT
//     baked into tunn.service, while ExecSelf still receives TUNN_DIRECT_PORT.
func TestUnifiedDaemonUpgradeSystemdRefreshDirectPort(t *testing.T) {
	cases := []struct {
		name           string
		seedUnit       func(spec usersvc.Spec) string
		wantInUnit     bool
		wantReloadCall bool
	}{
		{
			name: "installed_with_direct_port_flag_or_env_preserved",
			seedUnit: func(spec usersvc.Spec) string {
				return usersvc.RenderSystemd(spec)
			},
			wantInUnit:     true,
			wantReloadCall: false,
		},
		{
			name: "manual_execstart_direct_port_migrated_to_env",
			seedUnit: func(spec usersvc.Spec) string {
				s := spec
				s.Env = make(map[string]string, len(spec.Env))
				for k, v := range spec.Env {
					if k != "TUNN_DIRECT_PORT" {
						s.Env[k] = v
					}
				}
				s.Argv = append(append([]string(nil), spec.Argv...), "--direct-port", "61641")
				return usersvc.RenderSystemd(s)
			},
			wantInUnit:     true,
			wantReloadCall: true,
		},
		{
			name: "external_env_or_dropin_not_baked_into_unit",
			seedUnit: func(spec usersvc.Spec) string {
				s := spec
				s.Env = make(map[string]string, len(spec.Env))
				for k, v := range spec.Env {
					if k != "TUNN_DIRECT_PORT" {
						s.Env[k] = v
					}
				}
				return usersvc.RenderSystemd(s)
			},
			wantInUnit:     false,
			wantReloadCall: false,
		},
		{
			name: "external_env_with_stale_argv_cleaned_without_baking_port",
			seedUnit: func(spec usersvc.Spec) string {
				s := spec
				s.Env = make(map[string]string, len(spec.Env))
				for k, v := range spec.Env {
					if k != "TUNN_DIRECT_PORT" {
						s.Env[k] = v
					}
				}
				s.Argv = []string{spec.Argv[0], "_daemon", "--relay", "tunn.sh", "--no-panel"}
				return usersvc.RenderSystemd(s)
			},
			wantInUnit:     false,
			wantReloadCall: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statusEnv(t)
			withAppDeps(t)

			p := prefs.Default()
			p.Node.Enabled = true
			if err := prefs.Save(env.DataDir(), p); err != nil {
				t.Fatal(err)
			}

			home := t.TempDir()
			newBin := filepath.Join(env.CacheDir(), selfupdate.BinaryName())
			var unitPath string
			var calls []string
			var gotEnv []string

			code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
				Mode:               daemonModeUnified,
				DirectPortOverride: 61641,
				NoPanel:            true,
				Deps: daemonDeps{
					FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
					RunNode: func(ctx context.Context, cfg node.Config) error {
						if err := cfg.OnUpgradeReady(newBin); err != nil {
							return err
						}
						<-ctx.Done()
						return nil
					},
					ReapChildren: func(time.Duration) {},
					RefreshInstall: func(_ node.Config, spec usersvc.Spec) {
						unitPath = usersvc.UnitPath(home, spec.UnitName)
						if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
							t.Fatalf("MkdirAll: %v", err)
						}
						if err := os.WriteFile(unitPath, []byte(tc.seedUnit(spec)), 0o644); err != nil {
							t.Fatalf("seed unit: %v", err)
						}
						if _, err := usersvc.InstallSystemd(home, spec, usersvc.Options{
							RefreshOnly: true,
							Run: func(name string, args ...string) ([]byte, error) {
								calls = append(calls, strings.Join(append([]string{name}, args...), " "))
								return nil, nil
							},
						}); err != nil {
							t.Fatalf("InstallSystemd(RefreshOnly): %v", err)
						}
					},
					ExecSelf: func(_ string, _ []string, envv []string) error {
						gotEnv = append([]string(nil), envv...)
						return nil
					},
				},
			}, io.Discard)
			if code != 0 {
				t.Fatalf("runUnifiedDaemon exit = %d, want 0", code)
			}

			gotUnitBytes, err := os.ReadFile(unitPath)
			if err != nil {
				t.Fatalf("ReadFile(%s): %v", unitPath, err)
			}
			gotUnit := string(gotUnitBytes)
			hasPort := strings.Contains(gotUnit, `Environment="TUNN_DIRECT_PORT=61641"`)
			if hasPort != tc.wantInUnit {
				t.Errorf("unit contains TUNN_DIRECT_PORT=61641: %v, want %v\nunit:\n%s", hasPort, tc.wantInUnit, gotUnit)
			}
			if strings.Contains(gotUnit, "--direct-port") {
				t.Errorf("refreshed unit still contains --direct-port:\n%s", gotUnit)
			}
			if tc.wantReloadCall {
				if !slices.Equal(calls, []string{"systemctl --user daemon-reload"}) {
					t.Errorf("systemctl calls = %v, want [systemctl --user daemon-reload]", calls)
				}
			} else if len(calls) != 0 {
				t.Errorf("unchanged unit ran systemctl calls %v, want none", calls)
			}
			if !slices.Contains(gotEnv, "TUNN_DIRECT_PORT=61641") {
				t.Errorf("ExecSelf env missing TUNN_DIRECT_PORT=61641")
			}
		})
	}
}
