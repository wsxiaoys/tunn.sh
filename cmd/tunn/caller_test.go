package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sshconfig"
)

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
// home, state, cache, and data layout.
func statusEnv(t *testing.T) (home, state string) {
	t.Helper()
	home = t.TempDir()
	state = shortStateDir(t, filepath.Join(home, "state"))
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_STATE", state)
	t.Setenv("TUNN_CACHE", filepath.Join(home, "cache"))
	t.Setenv("TUNN_DATA", filepath.Join(home, "data"))
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("TUNN_SSH_443", "")
	return home, state
}

// waitFor polls cond until it holds or the test times out.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(5 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatal("condition not met within 5s")
		}
	}
}

func TestInstallCmdAllEnabledAndReversibleRemoval(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfg := filepath.Join(home, ".ssh", "config")
	skillFile := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")

	origChoose, origFetch, origWarm := appDeps.ChooseSetup, appDeps.FetchRoom, appDeps.WarmSignal
	t.Cleanup(func() {
		appDeps.ChooseSetup, appDeps.FetchRoom, appDeps.WarmSignal = origChoose, origFetch, origWarm
	})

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

	origChoose, origFetch, origWarm := appDeps.ChooseSetup, appDeps.FetchRoom, appDeps.WarmSignal
	t.Cleanup(func() {
		appDeps.ChooseSetup, appDeps.FetchRoom, appDeps.WarmSignal = origChoose, origFetch, origWarm
	})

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
	origChoose, origFetch, origWarm := appDeps.ChooseSetup, appDeps.FetchRoom, appDeps.WarmSignal
	t.Cleanup(func() {
		appDeps.ChooseSetup, appDeps.FetchRoom, appDeps.WarmSignal = origChoose, origFetch, origWarm
	})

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

	origChoose, origFetch, origWarm := appDeps.ChooseSetup, appDeps.FetchRoom, appDeps.WarmSignal
	t.Cleanup(func() {
		appDeps.ChooseSetup, appDeps.FetchRoom, appDeps.WarmSignal = origChoose, origFetch, origWarm
	})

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
