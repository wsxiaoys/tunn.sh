package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/usersvc"
)

func TestMain(m *testing.M) {
	// Isolate every test in cmd/tunn from the host systemd user bus so no
	// test — even one that skips statusEnv(t) or forgets to stub
	// DisconnectNode — can reach `systemctl --user`.
	_ = os.Unsetenv("DBUS_SESSION_BUS_ADDRESS")
	_ = os.Unsetenv("XDG_RUNTIME_DIR")
	os.Exit(m.Run())
}

// needShortStateDir reports whether candidate's daemon.sock path reaches or
// exceeds 100 bytes and must be shortened. Windows AF_UNIX has the same
// ~108-byte sun_path limit as macOS, so exempting Windows is wrong.
func needShortStateDir(goos, candidate string) bool {
	return len(filepath.Join(candidate, "daemon.sock")) >= 100
}

// shortStateDir returns candidate when its daemon.sock path fits comfortably
// under the ~108-byte sun_path limit, otherwise minting a short unique
// directory under /tmp (or os.TempDir() on Windows) that is removed on test
// cleanup. Windows AF_UNIX has the same ~108-byte sun_path limit as macOS,
// so exempting Windows is wrong.
func shortStateDir(t *testing.T, candidate string) string {
	t.Helper()
	if !needShortStateDir(runtime.GOOS, candidate) {
		return candidate
	}
	base := "/tmp"
	if runtime.GOOS == "windows" {
		base = os.TempDir()
	}
	dir, err := os.MkdirTemp(base, "tunn-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// statusEnv points every dir at a fresh temporary tree so tests see a clean
// home, state, cache, data, and runtime layout isolated from any host systemd
// user bus.
func statusEnv(t *testing.T) (home, state string) {
	t.Helper()
	home = t.TempDir()
	state = shortStateDir(t, filepath.Join(home, "state"))
	runtimeDir := shortStateDir(t, filepath.Join(home, "runtime"))
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_STATE", state)
	t.Setenv("TUNN_CACHE", filepath.Join(home, "cache"))
	t.Setenv("TUNN_DATA", filepath.Join(home, "data"))
	t.Setenv("TUNN_RUNTIME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("XDG_RUNTIME_DIR", runtimeDir)
	t.Setenv("TUNN_SSH_443", "")
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "")
	return home, state
}

// waitFor polls cond until it holds or the test times out.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	waitForCond(t, 5*time.Second, "condition", cond)
}

func TestInstallCmdAllEnabledAndReversibleRemoval(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfg := filepath.Join(home, ".ssh", "config")
	skillFile := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")

	withAppDeps(t)

	warmed := ""
	appDeps.WarmSignal = func(_ context.Context, relay string) error { warmed = relay; return nil }
	appDeps.FetchRoom = func(_ context.Context, _ []string, _ string) (string, error) {
		return "hazy-gecko-59", nil
	}

	// First run: all enabled.
	appDeps.ChooseSetup = func(initial prefs.Prefs, ctx setupContext) (prefs.Prefs, bool, bool, error) {
		if ctx.Relay != "example.com" || ctx.Port != "2222" {
			t.Errorf("setupContext = %+v, want Relay=example.com Port=2222", ctx)
		}
		return initial, true, false, nil
	}
	var out, errb strings.Builder
	if code := run([]string{"install", "--relay", "example.com:2222"}, &out, &errb); code != 0 {
		t.Fatalf("install exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if warmed != "example.com:2222" {
		t.Errorf("warmSignal relay = %q, want example.com:2222", warmed)
	}
	for _, want := range []string{
		"✔ installed tunn",
		"ssh config   ~/.ssh/config.d/tunn.conf (Host *.tunn)",
		"agent skill  ~/.agents/skills/tunn",
		"auto update  enabled",
	} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("stderr missing %q:\n%s", want, errb.String())
		}
	}
	b, err := os.ReadFile(cfg)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	if !strings.Contains(string(b), sshconfig.IncludeDirective(cfg)) {
		t.Errorf("config missing %q:\n%s", sshconfig.IncludeDirective(cfg), string(b))
	}
	ib, err := os.ReadFile(sshconfig.IncludePath(cfg))
	if err != nil {
		t.Fatalf("read include config: %v", err)
	}
	for _, want := range []string{sshconfig.BlockStart, "Host example.com\n", "  Port 2222\n", "Host *.tunn\n", "ProxyCommand ", sshconfig.BlockEnd} {
		if !strings.Contains(string(ib), want) {
			t.Errorf("include config missing %q:\n%s", want, string(ib))
		}
	}
	skillBytes, err := os.ReadFile(skillFile)
	if err != nil {
		t.Fatalf("skill not installed: %v", err)
	}
	if !strings.Contains(string(skillBytes), "(hazy-gecko-59)") {
		t.Errorf("installed skill missing room ID:\n%s", string(skillBytes))
	}
	saved, err := prefs.Load(dataDir)
	if err != nil || !reflect.DeepEqual(saved, prefs.Default()) {
		t.Fatalf("saved prefs = %+v, err=%v", saved, err)
	}

	// Second run: uncheck everything -> removes ssh config & skill, saves all false.
	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		if !reflect.DeepEqual(initial, prefs.Default()) {
			t.Errorf("re-run initial = %+v, want Default()", initial)
		}
		return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: false}, true, false, nil
	}
	errb.Reset()
	if code := run([]string{"install", "--relay", "example.com:2222"}, &out, &errb); code != 0 {
		t.Fatalf("re-run install exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	for _, want := range []string{
		"ssh config   removed",
		"agent skill  removed",
		"auto update  off",
	} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("re-run stderr missing %q:\n%s", want, errb.String())
		}
	}
	if b, _ := os.ReadFile(cfg); strings.Contains(string(b), sshconfig.IncludeLine) || strings.Contains(string(b), sshconfig.IncludeDirective(cfg)) || strings.Contains(string(b), sshconfig.BlockStart) {
		t.Errorf("managed include/block not removed:\n%s", string(b))
	}
	if _, err := os.Stat(sshconfig.IncludePath(cfg)); !os.IsNotExist(err) {
		t.Errorf("include file still exists: %v", err)
	}
	if _, err := os.Lstat(filepath.Dir(skillFile)); !os.IsNotExist(err) {
		t.Errorf("skill dir still exists: %v", err)
	}
	saved, _ = prefs.Load(dataDir)
	wantUnchecked := prefs.Default()
	wantUnchecked.SSHConfig = false
	wantUnchecked.Skill = false
	wantUnchecked.AutoUpdate = false
	if !reflect.DeepEqual(saved, wantUnchecked) {
		t.Fatalf("saved prefs after uncheck = %+v, want %+v", saved, wantUnchecked)
	}

	// Third run: still all false -> shows "off" instead of "removed".
	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		return initial, true, false, nil
	}
	errb.Reset()
	if code := run([]string{"install"}, &out, &errb); code != 0 {
		t.Fatalf("third install exit = %d, want 0", code)
	}
	if !strings.Contains(errb.String(), "ssh config   off") || !strings.Contains(errb.String(), "agent skill  off") {
		t.Errorf("third run stderr = %q, want off", errb.String())
	}

	// Extra positional arg returns usage error.
	errb.Reset()
	if code := run([]string{"install", "extra"}, &out, &errb); code != exitUsage {
		t.Errorf("extra arg exit = %d, want %d", code, exitUsage)
	}
}

func TestInstallCmdCancelDoesNotModifyAnything(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfg := filepath.Join(home, ".ssh", "config")

	withAppDeps(t)

	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		return initial, true, true, nil
	}
	appDeps.FetchRoom = func(_ context.Context, _ []string, _ string) (string, error) {
		t.Error("fetchRoom must not be called when cancelled")
		return "", nil
	}
	appDeps.WarmSignal = func(context.Context, string) error {
		t.Error("warmSignal must not be called when cancelled")
		return nil
	}

	var out, errb strings.Builder
	if code := run([]string{"install"}, &out, &errb); code != exitErr {
		t.Fatalf("cancelled install exit = %d, want %d", code, exitErr)
	}
	if !strings.Contains(errb.String(), "tunn.sh: cancelled") {
		t.Errorf("stderr = %q, want cancelled", errb.String())
	}
	if _, err := os.Stat(cfg); !os.IsNotExist(err) {
		t.Errorf("cancelled install created %s", cfg)
	}
	if _, err := os.Stat(prefs.Path(dataDir)); !os.IsNotExist(err) {
		t.Errorf("cancelled install created prefs.json")
	}
}

func TestInstallCmdSkillFetchWarningIsNonFatal(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		return initial, false, false, nil
	}
	appDeps.FetchRoom = func(_ context.Context, _ []string, _ string) (string, error) {
		return "", errors.New("not in a room")
	}
	appDeps.WarmSignal = func(context.Context, string) error { return nil }

	var out, errb strings.Builder
	if code := run([]string{"install"}, &out, &errb); code != 0 {
		t.Fatalf("install with failed skill fetch exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "warning: could not fetch agent skill") {
		t.Errorf("expected non-fatal warning in stderr:\n%s", errb.String())
	}
	if !strings.Contains(errb.String(), "✔ installed tunn") {
		t.Errorf("expected install summary in stderr:\n%s", errb.String())
	}
}

func TestInstallCmdPersistsSSH443FromEnv(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")

	withAppDeps(t)

	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		return initial, false, false, nil
	}
	appDeps.FetchRoom = func(_ context.Context, _ []string, _ string) (string, error) {
		return "hazy-gecko-59", nil
	}
	appDeps.WarmSignal = func(context.Context, string) error { return nil }

	// 1. TUNN_SSH_443=always persists SSH443=true and reports it in the summary.
	t.Setenv("TUNN_SSH_443", "always")
	var out, errb strings.Builder
	if code := run([]string{"install"}, &out, &errb); code != 0 {
		t.Fatalf("install (always) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "ssh 443      always") {
		t.Errorf("stderr missing ssh 443 summary:\n%s", errb.String())
	}
	saved, err := prefs.Load(dataDir)
	if err != nil || !saved.SSH443 {
		t.Fatalf("saved prefs = %+v, err=%v; want SSH443=true", saved, err)
	}

	// 2. Re-running with TUNN_SSH_443 unset preserves SSH443=true.
	t.Setenv("TUNN_SSH_443", "")
	errb.Reset()
	if code := run([]string{"install"}, &out, &errb); code != 0 {
		t.Fatalf("install (unset) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "ssh 443      always") {
		t.Errorf("re-run stderr missing ssh 443 summary:\n%s", errb.String())
	}
	saved, err = prefs.Load(dataDir)
	if err != nil || !saved.SSH443 {
		t.Fatalf("saved prefs after unset re-run = %+v, err=%v; want SSH443=true", saved, err)
	}

	// 3. Re-running with unrecognized value also preserves SSH443=true.
	t.Setenv("TUNN_SSH_443", "bogus")
	errb.Reset()
	if code := run([]string{"install"}, &out, &errb); code != 0 {
		t.Fatalf("install (bogus) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	saved, err = prefs.Load(dataDir)
	if err != nil || !saved.SSH443 {
		t.Fatalf("saved prefs after unrecognized value = %+v, err=%v; want SSH443=true", saved, err)
	}

	// 4. Re-running with TUNN_SSH_443=auto clears SSH443 back to false.
	t.Setenv("TUNN_SSH_443", "auto")
	errb.Reset()
	if code := run([]string{"install"}, &out, &errb); code != 0 {
		t.Fatalf("install (auto) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if strings.Contains(errb.String(), "ssh 443") {
		t.Errorf("auto re-run stderr should omit ssh 443 line:\n%s", errb.String())
	}
	saved, err = prefs.Load(dataDir)
	if err != nil || saved.SSH443 {
		t.Fatalf("saved prefs after auto re-run = %+v, err=%v; want SSH443=false", saved, err)
	}
}

func TestShortStateDir(t *testing.T) {
	t.Parallel()
	short := "/tmp/short"
	if needShortStateDir("linux", short) {
		t.Fatalf("needShortStateDir(linux, %q) = true, want false", short)
	}

	// Boundary: len(filepath.Join(candidate, "daemon.sock")) == 99 vs 100.
	under := "/tmp/" + strings.Repeat("a", 82)
	if n := len(filepath.Join(under, "daemon.sock")); n != 99 {
		t.Fatalf("setup under len = %d, want 99", n)
	}
	if needShortStateDir("linux", under) {
		t.Fatalf("needShortStateDir(linux, len 99) = true, want false")
	}

	at := "/tmp/" + strings.Repeat("a", 83)
	if n := len(filepath.Join(at, "daemon.sock")); n != 100 {
		t.Fatalf("setup at len = %d, want 100", n)
	}
	if !needShortStateDir("linux", at) {
		t.Fatalf("needShortStateDir(linux, len 100) = false, want true")
	}
	if !needShortStateDir("windows", at) {
		t.Fatalf("needShortStateDir(windows, len 100) = false, want true")
	}

	long := filepath.Join("/tmp", strings.Repeat("x", 120))
	if !needShortStateDir("windows", long) {
		t.Fatalf("needShortStateDir(windows, %q) = false, want true", long)
	}

	var minted string
	t.Run("shortens_and_cleans_up", func(t *testing.T) {
		minted = shortStateDir(t, long)
		if minted == long {
			t.Fatalf("shortStateDir returned unshortened %q", minted)
		}
		if sockLen := len(filepath.Join(minted, "daemon.sock")); sockLen >= 100 {
			t.Fatalf("shortened daemon.sock path len = %d, want < 100 (%q)", sockLen, minted)
		}
		if _, err := os.Stat(minted); err != nil {
			t.Fatalf("minted dir %q should exist during subtest: %v", minted, err)
		}
	})

	if _, err := os.Stat(minted); !os.IsNotExist(err) {
		t.Fatalf("minted dir %q should be removed after subtest cleanup; os.Stat err = %v", minted, err)
	}
}

// assertContainsAll fails if got does not contain every substring in wants.
func assertContainsAll(t *testing.T, label, got string, wants ...string) {
	t.Helper()
	for _, w := range wants {
		if !strings.Contains(got, w) {
			t.Errorf("%s missing %q:\n%s", label, w, got)
		}
	}
}

// writeTestFile creates parent directories and writes content to path.
func writeTestFile(t *testing.T, path, content string, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), perm); err != nil {
		t.Fatal(err)
	}
}

// ── syncBuffer (folded from syncbuffer_test.go) ────────────────────────────

// syncBuffer is a writer safe to hand a follow goroutine while the test reads it.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// ── Dependency injection seams (folded from deps_test.go) ──────────────────

// withAppDeps snapshots appDeps, restores it via t.Cleanup, and returns a
// pointer to the active bundle so a test can override fields without
// per-seam save/restore boilerplate.
func withAppDeps(t *testing.T) *cliDeps {
	t.Helper()
	orig := appDeps
	t.Cleanup(func() { appDeps = orig })
	return &appDeps
}

func TestDaemonDepsResolveAndSingleGOOS(t *testing.T) {
	deps := withAppDeps(t)
	deps.GOOS = "windows"
	deps.DefaultPort = 23456
	deps.Daemon.LocalNodeName = func() string { return "  Self-Box  " }
	deps.Daemon.NodeStopTimeout = 123 * time.Millisecond

	resolved := (daemonDeps{}).resolve()
	if appDeps.effectiveGOOS() != "windows" {
		t.Fatalf("effectiveGOOS = %q, want windows", appDeps.effectiveGOOS())
	}
	if appDeps.effectiveDefaultPort() != 23456 {
		t.Fatalf("effectiveDefaultPort = %d, want 23456", appDeps.effectiveDefaultPort())
	}
	if got := resolved.LocalNodeName(); got != "  Self-Box  " {
		t.Fatalf("resolved.LocalNodeName() = %q", got)
	}
	if resolved.NodeStopTimeout != 123*time.Millisecond {
		t.Fatalf("resolved.NodeStopTimeout = %v, want 123ms", resolved.NodeStopTimeout)
	}
	if resolved.ApplyPAC == nil || resolved.RestorePAC == nil || resolved.LoadPACState == nil || resolved.PingRun == nil {
		t.Fatal("resolved daemonDeps left production defaults nil")
	}

	// Explicit daemonDeps overrides beat appDeps.Daemon.
	custom := (daemonDeps{
		LocalNodeName: func() string {
			return "override-box"
		},
		PingRun: func(context.Context, string, string, io.Writer) (ping.PingResult, error) {
			return ping.PingResult{Target: "custom"}, nil
		},
		NodeStopTimeout: 77 * time.Millisecond,
	}).resolve()
	if custom.LocalNodeName() != "override-box" || custom.NodeStopTimeout != 77*time.Millisecond {
		t.Fatalf("explicit daemonDeps override lost: %+v", custom)
	}
	if res, _ := custom.PingRun(context.Background(), "", "", nil); res.Target != "custom" {
		t.Fatalf("custom.PingRun = %+v, want Target=custom", res)
	}

	// Single canonical GOOS drives isWindowsSystemDaemon for CLI and daemonSupervisor.
	stateDir := t.TempDir()
	t.Setenv("TUNN_STATE", stateDir)
	if err := os.WriteFile(usersvc.TaskXMLPath(stateDir, "tunn-node"), []byte("<Task><Triggers><BootTrigger></BootTrigger></Triggers></Task>"), 0o600); err != nil {
		t.Fatal(err)
	}
	supWin := &daemonSupervisor{goos: appDeps.effectiveGOOS()}
	if !appDeps.isWindowsSystemDaemon() || !supWin.isWindowsSystemDaemon() {
		t.Fatal("expected isWindowsSystemDaemon=true for windows + S4U task")
	}
	supLinux := &daemonSupervisor{goos: "linux"}
	if supLinux.isWindowsSystemDaemon() {
		t.Fatal("expected isWindowsSystemDaemon=false when daemonSupervisor.goos=linux")
	}
}

// Not parallel: mutates package-global appDeps via withAppDeps.
func TestDefaultExitNodeUsesInjectedLocalName(t *testing.T) {
	nodes := []exitNodeInfo{
		{Name: "alpha", Status: "online", Relay: true, NAT: "cone"},
		{Name: "beta", Status: "online", Relay: true, NAT: "cone"},
	}
	// Injected local node name is skipped regardless of any global state.
	got, ok := defaultExitNode(nodes, " ALPHA ")
	if !ok || got.Name != "beta" {
		t.Fatalf("defaultExitNode(nodes, ALPHA) = (%+v, %v), want beta", got, ok)
	}
	got, ok = defaultExitNode(nodes, "")
	if !ok || got.Name != "alpha" {
		t.Fatalf("defaultExitNode(nodes, %q) = (%+v, %v), want alpha", "", got, ok)
	}
}

// ── Connect startup & Windows persist flags (folded from connect_linger/windows_flags_test.go) ──

func TestConnectStartupDescription(t *testing.T) {
	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}

	statusEnv(t)

	appDeps.ChooseShell = func(string) (string, bool, error) {
		return "", true, nil
	}
	appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		p.SSHConfig = false
		p.Skill = false
		return p, false, false, nil
	}

	for _, tc := range []struct {
		name   string
		goos   string
		res    node.InstallResult
		want   string
		forbid []string
	}{
		{
			name: "linux linger enabled",
			goos: "linux",
			res: node.InstallResult{
				Path:   "/home/testuser/.config/systemd/user/tunn.service",
				Linger: true,
			},
			want: "starts at boot · survives sign-out · reconnects automatically",
		},
		{
			name: "linux linger unknown",
			goos: "linux",
			res: node.InstallResult{
				Path:   "/home/testuser/.config/systemd/user/tunn.service",
				Linger: false,
			},
			want:   "starts at login · reconnects automatically",
			forbid: []string{"survives sign-out", "stops when you log out"},
		},
		{
			name: "linux linger disabled",
			goos: "linux",
			res: node.InstallResult{
				Path:           "/home/testuser/.config/systemd/user/tunn.service",
				LingerDisabled: true,
			},
			want:   "starts at login · stops when you log out · reconnects automatically",
			forbid: []string{"survives sign-out"},
		},
		{
			name: "windows system task unchanged",
			goos: "windows",
			res: node.InstallResult{
				Path:   `C:\state\tunn-node.task.xml`,
				System: true,
			},
			want: "starts at boot · survives sign-out · reconnects automatically",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			appDeps.GOOS = tc.goos
			appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
				return tc.res, nil
			}
			var stderr bytes.Buffer
			if code := runConnect([]string{"--relay", ""}, &stderr); code != 0 {
				t.Fatalf("code = %d, stderr=%q", code, stderr.String())
			}
			out := stderr.String()
			if !strings.Contains(out, tc.want) {
				t.Errorf("stderr missing %q:\n%s", tc.want, out)
			}
			for _, f := range tc.forbid {
				if strings.Contains(out, f) {
					t.Errorf("stderr unexpectedly contains %q:\n%s", f, out)
				}
			}
		})
	}
}

func TestConnectPersistFlags(t *testing.T) {
	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}

	statusEnv(t)

	t.Run("system and session mutually exclusive", func(t *testing.T) {
		appDeps.GOOS = "windows"
		var stderr bytes.Buffer
		if code := runConnect([]string{"--system", "--session"}, &stderr); code != exitUsage {
			t.Fatalf("code = %d, want %d; stderr=%q", code, exitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), "cannot be used together") {
			t.Errorf("stderr = %q, want mutual-exclusion error", stderr.String())
		}
	})

	t.Run("system rejected on non-Windows", func(t *testing.T) {
		appDeps.GOOS = "linux"
		var stderr bytes.Buffer
		if code := runConnect([]string{"--system"}, &stderr); code != exitUsage {
			t.Fatalf("code = %d, want %d; stderr=%q", code, exitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), "only supported on Windows") {
			t.Errorf("stderr = %q, want Windows-only error", stderr.String())
		}
	})

	t.Run("windows skips shell picker and forwards persist mode", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			args    []string
			want    node.PersistMode
			sysRes  bool
			wantMsg string
		}{
			{"auto", []string{"--relay", ""}, node.PersistAuto, false, "starts at login"},
			{"system", []string{"--relay", "", "--system"}, node.PersistSystem, true, "starts at boot"},
			{"session", []string{"--relay", "", "--session"}, node.PersistSession, false, "starts at login"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				appDeps.GOOS = "windows"
				shellCalled := false
				appDeps.ChooseShell = func(string) (string, bool, error) {
					shellCalled = true
					return "", false, nil
				}
				appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
					p.SSHConfig = false
					p.Skill = false
					return p, false, false, nil
				}
				var gotCfg node.Config
				appDeps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
					gotCfg = cfg
					return node.InstallResult{Path: `C:\state\tunn-node.task.xml`, System: tc.sysRes}, nil
				}
				var stderr bytes.Buffer
				if code := runConnect(tc.args, &stderr); code != 0 {
					t.Fatalf("code = %d, stderr=%q", code, stderr.String())
				}
				if shellCalled {
					t.Error("chooseShell should be skipped on Windows")
				}
				if gotCfg.Persist != tc.want {
					t.Errorf("cfg.Persist = %q, want %q", gotCfg.Persist, tc.want)
				}
				if !strings.Contains(stderr.String(), tc.wantMsg) {
					t.Errorf("stderr missing %q:\n%s", tc.wantMsg, stderr.String())
				}
				if !strings.Contains(stderr.String(), "connect --ps1") {
					t.Errorf("Windows reinstall hint missing connect --ps1:\n%s", stderr.String())
				}
			})
		}
	})
}

func TestFormatRemainingSubsystems(t *testing.T) {
	cases := []struct {
		name string
		sum  subsystemSummary
		want string
	}{
		{
			name: "none",
			sum:  subsystemSummary{},
			want: "",
		},
		{
			name: "node_only",
			sum:  subsystemSummary{NodeRunning: true, AnyActive: true},
			want: "daemon kept running for node; run `tunn disconnect` to stop node too",
		},
		{
			name: "device_only",
			sum:  subsystemSummary{DeviceRunning: true, AnyActive: true},
			want: "daemon kept running for device; run `tunn down` to stop device too",
		},
		{
			name: "expose_only",
			sum:  subsystemSummary{RemainingExpose: 2, AnyActive: true},
			want: "daemon kept running for expose; run `tunn expose rm --all` to stop expose too",
		},
		{
			name: "node_and_device",
			sum:  subsystemSummary{NodeRunning: true, DeviceRunning: true, AnyActive: true},
			want: "daemon kept running for node and device; run `tunn disconnect` and `tunn down` to stop them too",
		},
		{
			name: "node_and_expose",
			sum:  subsystemSummary{NodeRunning: true, RemainingExpose: 1, AnyActive: true},
			want: "daemon kept running for node and expose; run `tunn disconnect` and `tunn expose rm --all` to stop them too",
		},
		{
			name: "device_and_expose",
			sum:  subsystemSummary{DeviceRunning: true, RemainingExpose: 1, AnyActive: true},
			want: "daemon kept running for device and expose; run `tunn down` and `tunn expose rm --all` to stop them too",
		},
		{
			name: "all_three",
			sum:  subsystemSummary{NodeRunning: true, DeviceRunning: true, RemainingExpose: 3, AnyActive: true},
			want: "daemon kept running for node, device, and expose; run `tunn disconnect`, `tunn down`, and `tunn expose rm --all` to stop them too",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := formatRemainingSubsystems(tc.sum); got != tc.want {
				t.Fatalf("formatRemainingSubsystems(%+v) = %q, want %q", tc.sum, got, tc.want)
			}
		})
	}
}

func TestStatusEnvIsolatesSystemdUserBus(t *testing.T) {
	if got := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); got != "" {
		t.Fatalf("TestMain left DBUS_SESSION_BUS_ADDRESS = %q, want empty", got)
	}
	if got := os.Getenv("XDG_RUNTIME_DIR"); got != "" {
		t.Fatalf("TestMain left XDG_RUNTIME_DIR = %q, want empty", got)
	}

	// Seed polluted values to verify statusEnv(t) isolates them independently
	// of TestMain.
	t.Setenv("DBUS_SESSION_BUS_ADDRESS", "unix:path=/nonexistent/host-bus")
	t.Setenv("XDG_RUNTIME_DIR", "/run/user/0")
	t.Setenv("TUNN_RUNTIME", "/tmp/polluted-tunn-runtime")

	statusEnv(t)

	if got := os.Getenv("DBUS_SESSION_BUS_ADDRESS"); got != "" {
		t.Fatalf("DBUS_SESSION_BUS_ADDRESS = %q, want empty", got)
	}
	if got := os.Getenv("TUNN_RUNTIME"); got != "" {
		t.Fatalf("TUNN_RUNTIME = %q, want empty", got)
	}
	xdg := os.Getenv("XDG_RUNTIME_DIR")
	if xdg == "" || xdg == "/run/user/0" {
		t.Fatalf("XDG_RUNTIME_DIR = %q, want isolated per-test directory", xdg)
	}
	if got, want := env.RuntimeDir(), filepath.Join(xdg, "tunn.sh"); got != want {
		t.Fatalf("env.RuntimeDir() = %q, want %q", got, want)
	}
	if runtime.GOOS != "linux" {
		return
	}
	if _, err := exec.LookPath("systemctl"); err != nil {
		t.Skip("systemctl not on PATH")
	}
	run := func(name string, args ...string) ([]byte, error) {
		return exec.Command(name, args...).CombinedOutput()
	}
	if usersvc.SystemdReachable(run) {
		t.Fatal("usersvc.SystemdReachable = true under statusEnv(t), want false")
	}
}
