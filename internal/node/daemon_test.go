package node

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestDaemonArgs(t *testing.T) {
	got := daemonArgs(Config{Server: "tunn.sh"}, "/cache/tunn")
	want := []string{"/cache/tunn", "node", "--relay", "tunn.sh"}
	if !slices.Equal(got, want) {
		t.Fatalf("daemonArgs = %v, want %v", got, want)
	}
	gotShell := daemonArgs(Config{Server: "tunn.sh:2222", Shell: "herdr"}, "/cache/tunn")
	wantShell := []string{"/cache/tunn", "node", "--relay", "tunn.sh:2222", "--shell", "herdr"}
	if !slices.Equal(gotShell, wantShell) {
		t.Fatalf("daemonArgs with shell = %v, want %v", gotShell, wantShell)
	}
	gotNoRelay := daemonArgs(Config{Server: "tunn.sh", NoRelay: true}, "/cache/tunn")
	wantNoRelay := []string{"/cache/tunn", "node", "--relay", "tunn.sh", "--no-peer-relay"}
	if !slices.Equal(gotNoRelay, wantNoRelay) {
		t.Fatalf("daemonArgs with no-relay = %v, want %v", gotNoRelay, wantNoRelay)
	}
}

func TestSystemdQuote(t *testing.T) {
	for in, want := range map[string]string{
		"herdr":                 `"herdr"`,
		`herdr --session "a b"`: `"herdr --session \"a b\""`,
		"echo $HOME 100%":       `"echo $$HOME 100%%"`,
		"PATH=/usr/bin:/bin":    `"PATH=/usr/bin:/bin"`,
	} {
		if got := systemdQuote(in); got != want {
			t.Errorf("systemdQuote(%q) = %s, want %s", in, got, want)
		}
	}
}

// daemonHarness swaps the OS / service-manager seams for recording fakes so the
// install logic can be exercised without a real systemd or launchd.
type daemonHarness struct {
	goos     string
	home     string
	cache    string
	log      strings.Builder
	calls    []string // service-manager verbs run to completion, space-joined
	detached []string // shell lines handed to the detached child
	systemd  bool     // systemctl --user reachable?
	launchd  bool     // launchctl gui/<uid> reachable?
	alive    map[int]bool
}

func newDaemonHarness(t *testing.T, wantGOOS string) *daemonHarness {
	t.Helper()
	home := t.TempDir()
	h := &daemonHarness{goos: wantGOOS, home: home, cache: filepath.Join(home, "cache"), alive: map[int]bool{}}
	prevGOOS, prevHome := goos, userHomeDir
	prevRun, prevStart := runService, startDetached
	prevSystemd, prevLaunchd, prevAlive := systemdReachable, launchdReachable, pidAlive
	t.Cleanup(func() {
		goos, userHomeDir = prevGOOS, prevHome
		runService, startDetached = prevRun, prevStart
		systemdReachable, launchdReachable, pidAlive = prevSystemd, prevLaunchd, prevAlive
	})
	goos = wantGOOS
	userHomeDir = func() (string, error) { return h.home, nil }
	runService = func(name string, args ...string) ([]byte, error) {
		h.calls = append(h.calls, strings.Join(append([]string{name}, args...), " "))
		return nil, nil
	}
	startDetached = func(line string) error {
		h.detached = append(h.detached, line)
		return nil
	}
	systemdReachable = func() bool { return h.systemd }
	launchdReachable = func() bool { return h.launchd }
	pidAlive = func(pid int) bool { return h.alive[pid] }
	return h
}

func (h *daemonHarness) systemdPath() string {
	return filepath.Join(h.home, ".config", "systemd", "user", unitName+".service")
}

func (h *daemonHarness) launchdPath() string {
	return filepath.Join(h.home, "Library", "LaunchAgents", launchLabel+".plist")
}

func (h *daemonHarness) logString() string { return h.log.String() }

// unitBytes is the rendered unit an install with the given args/env would write.
func (h *daemonHarness) unitBytes(args []string, env map[string]string, cache string) string {
	if h.goos == "darwin" {
		return launchdPlist(args, env, cache)
	}
	return systemdUnit(args, env)
}

func testEnv() map[string]string {
	return map[string]string{
		"TUNN_SSH":   "ssh",
		"TUNN_CACHE": "/cache/tunn.sh",
		"PATH":       "/usr/bin:/bin",
	}
}

// A first install writes the unit and starts it synchronously: nothing is
// running yet, so `enable --now` / launchd bootstrap cannot kill our session.
func TestInstallDaemonFirstInstallSystemd(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	args := daemonArgs(Config{Server: "tunn.sh"}, "/cache/tunn")
	path, err := installSystemd(args, testEnv(), h.home, "tunn.sh", &h.log)
	if err != nil {
		t.Fatalf("installSystemd: %v", err)
	}
	if path != h.systemdPath() {
		t.Fatalf("path = %q, want %q", path, h.systemdPath())
	}
	want := []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable --now tunn",
	}
	if !slices.Equal(h.calls, want) {
		t.Fatalf("service calls = %v, want %v", h.calls, want)
	}
	if len(h.detached) != 0 {
		t.Fatalf("first install must not schedule a detached restart, got %v", h.detached)
	}
	if strings.Contains(h.logString(), "about to restart") {
		t.Fatalf("first install must not warn about a restart: %s", h.logString())
	}
	got, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	unit := string(got)
	for _, want := range []string{"Restart=on-failure", "RestartPreventExitStatus=3", "ExecStart="} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
}

// A re-install whose unit is byte-identical must not touch the running node at
// all — no service verb, no detached restart.
func TestInstallDaemonUnchangedUnit(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	args := daemonArgs(Config{Server: "tunn.sh"}, "/cache/tunn")
	env := testEnv()
	if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	// Seed the on-disk unit with exactly what the install would generate.
	if err := os.WriteFile(h.systemdPath(), []byte(systemdUnit(args, env)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := installSystemd(args, env, h.home, "tunn.sh", &h.log); err != nil {
		t.Fatalf("installSystemd: %v", err)
	}
	if len(h.calls) != 0 {
		t.Fatalf("unchanged unit must run no service verb, got %v", h.calls)
	}
	if len(h.detached) != 0 {
		t.Fatalf("unchanged unit must not restart, got %v", h.detached)
	}
	if !strings.Contains(h.logString(), "unit unchanged") {
		t.Fatalf("expected an 'unchanged' note, got %q", h.logString())
	}
}

// The fix only works because the restart runs in a detached (setsid) child: a
// child that shared this process's group would be SIGHUP'd the moment the node
// it restarts dies, before it could restart anything. Exercise the REAL
// startDetached seam (no fake) and confirm the child leads its own session
// (its session id is its own pid) and completes after the call returns.
func TestStartDetachedRunsInItsOwnSession(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "child")
	line := "echo \"$$ $(ps -o sid= -p $$)\" > " + shQuote(marker)
	if err := startDetached(line); err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	var fields []string
	deadline := time.Now().Add(5 * time.Second)
	for {
		data, err := os.ReadFile(marker)
		if err == nil {
			fields = strings.Fields(string(data))
			if len(fields) == 2 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("detached child did not run: %v (marker=%q)", err, data)
		}
		time.Sleep(20 * time.Millisecond)
	}
	pid, sid := fields[0], fields[1]
	if pid != sid {
		t.Fatalf("detached child pid=%s session=%s; Setsid must make it a session leader", pid, sid)
	}
}

// The whole point of the detached restart is that it outlives the process that
// scheduled it: that process is running inside the session the node to be
// restarted serves, so it dies the moment the restart starts. Re-exec this test
// binary as a short-lived helper that schedules a detached child and then hangs
// up its own process group (as the node's session teardown does); only a child
// in its own session can still run its command afterwards.
func TestStartDetachedSurvivesParentExit(t *testing.T) {
	if os.Getenv("TUNN_DETACH_HELPER") == "1" {
		line := "sleep 1; echo alive > " + shQuote(os.Getenv("TUNN_DETACH_MARKER"))
		if err := startDetached(line); err != nil {
			fmt.Fprintln(os.Stderr, "startDetached:", err)
			os.Exit(1)
		}
		// HUP our whole process group — the helper is its leader (Setpgid
		// below). A detached child lives in a different session and group, so
		// it must survive; one sharing our group dies here, before it could
		// restart anything.
		_ = syscall.Kill(-syscall.Getpgrp(), syscall.SIGHUP)
		os.Exit(0)
	}
	marker := filepath.Join(t.TempDir(), "marker")
	cmd := exec.Command(os.Args[0], "-test.run=TestStartDetachedSurvivesParentExit")
	cmd.Env = append(os.Environ(), "TUNN_DETACH_HELPER=1", "TUNN_DETACH_MARKER="+marker)
	// Its own process group, so the helper's SIGHUP cannot reach this test.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// The helper hangs its own group up on purpose, so a signal exit is the
	// expected outcome; only its (absent) verbatim message would signal a
	// start failure.
	out, _ := cmd.CombinedOutput()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("detached child did not survive its parent's session hangup; helper output: %s", out)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A changed unit under a running node must warn, then hand the service
// manager's own restart verb to a detached child after a short delay — never
// a synchronous restart (which would stop the node carrying this session) and
// never a raw kill.
func TestInstallDaemonChangedUnitSystemd(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	args := daemonArgs(Config{Server: "tunn.sh"}, "/cache/tunn")
	env := testEnv()
	if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.systemdPath(), []byte("old unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := installSystemd(args, env, h.home, "tunn.sh", &h.log); err != nil {
		t.Fatalf("installSystemd: %v", err)
	}
	if want := []string{"systemctl --user daemon-reload"}; !slices.Equal(h.calls, want) {
		t.Fatalf("service calls = %v, want %v (no synchronous restart/enable)", h.calls, want)
	}
	if len(h.detached) != 1 {
		t.Fatalf("want exactly one detached restart, got %v", h.detached)
	}
	line := h.detached[0]
	// shQuote leaves each verb single-quoted for /bin/sh -c.
	if want := "sleep 2; 'systemctl' '--user' 'restart' 'tunn'"; line != want {
		t.Fatalf("detached line = %q, want %q", line, want)
	}
	if strings.Contains(line, "kill") {
		t.Fatalf("detached restart must not use kill: %q", line)
	}
	log := h.logString()
	if !strings.Contains(log, "about to restart") || !strings.Contains(log, "ssh tunn.sh+<node>") {
		t.Fatalf("warning to the | sh user missing:\n%s", log)
	}
	// The new unit must be the one on disk.
	got, err := os.ReadFile(h.systemdPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != systemdUnit(args, env) {
		t.Fatalf("unit on disk is not the regenerated unit:\n%s", got)
	}
}

// macOS first install: bootstrap synchronously, no detached restart.
func TestInstallDaemonFirstInstallLaunchd(t *testing.T) {
	h := newDaemonHarness(t, "darwin")
	args := daemonArgs(Config{Server: "tunn.sh"}, "/cache/tunn")
	path, err := installLaunchd(args, testEnv(), h.home, "/cache/tunn.sh", "tunn.sh", &h.log)
	if err != nil {
		t.Fatalf("installLaunchd: %v", err)
	}
	if path != h.launchdPath() {
		t.Fatalf("path = %q, want %q", path, h.launchdPath())
	}
	joined := strings.Join(h.calls, "\n")
	if !strings.Contains(joined, "launchctl bootstrap") {
		t.Fatalf("first install must bootstrap, calls:\n%s", joined)
	}
	if len(h.detached) != 0 {
		t.Fatalf("first install must not schedule a detached restart, got %v", h.detached)
	}
	if strings.Contains(h.logString(), "about to restart") {
		t.Fatalf("first install must not warn: %s", h.logString())
	}
}

// macOS changed unit: the whole bootout → bootstrap → kickstart -k sequence,
// including the kill, must run in the detached child after the delay.
func TestInstallDaemonChangedUnitLaunchd(t *testing.T) {
	h := newDaemonHarness(t, "darwin")
	args := daemonArgs(Config{Server: "tunn.sh"}, "/cache/tunn")
	cache := "/cache/tunn.sh"
	if err := os.MkdirAll(filepath.Dir(h.launchdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.launchdPath(), []byte("<old plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := installLaunchd(args, testEnv(), h.home, cache, "tunn.sh", &h.log); err != nil {
		t.Fatalf("installLaunchd: %v", err)
	}
	if len(h.calls) != 0 {
		t.Fatalf("changed unit must run no service verb inline, got %v", h.calls)
	}
	if len(h.detached) != 1 {
		t.Fatalf("want exactly one detached restart, got %v", h.detached)
	}
	line := h.detached[0]
	for _, want := range []string{
		"sleep 2",
		"launchctl bootout",
		"launchctl bootstrap",
		"launchctl kickstart -k",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("detached line %q missing %q", line, want)
		}
	}
	if !strings.Contains(h.logString(), "about to restart") {
		t.Fatalf("warning to the | sh user missing:\n%s", h.logString())
	}
	got, err := os.ReadFile(h.launchdPath())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != launchdPlist(args, testEnv(), cache) {
		t.Fatalf("plist on disk is not the regenerated one:\n%s", got)
	}
}

// A host without a reachable `systemctl --user` must not get a dead unit file:
// `connect` exits 0 and falls back to a detached background node instead.
func TestInstallDaemonFallbackNoSystemd(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = false
	res, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, Log: &h.log}, "/cache/tunn")
	if err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if !res.Fallback {
		t.Fatalf("expected the detached fallback, got %+v", res)
	}
	if _, err := os.Stat(h.systemdPath()); !os.IsNotExist(err) {
		t.Fatalf("fallback must not write a dead systemd unit (stat err = %v)", err)
	}
	if len(h.calls) != 0 {
		t.Fatalf("fallback must run no service-manager verb, got %v", h.calls)
	}
	if len(h.detached) != 1 {
		t.Fatalf("want exactly one detached launch, got %v", h.detached)
	}
	line := h.detached[0]
	for _, want := range []string{
		"'/cache/tunn'", "'node'", "'--relay'", "'tunn.sh'",
		"</dev/null", "tunn.log", "tunn.pid",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("detached line %q missing %q", line, want)
		}
	}
	if strings.Contains(line, "sleep") {
		t.Fatalf("a first install must start at once, got %q", line)
	}
	if res.Command != "/cache/tunn node --relay tunn.sh" {
		t.Fatalf("persist command = %q", res.Command)
	}
}

// On a host WITH systemd the normal unit path is unchanged: no fallback.
func TestInstallDaemonSystemdWhenReachable(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = true
	res, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, Log: &h.log}, "/cache/tunn")
	if err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if res.Fallback {
		t.Fatalf("a reachable systemd must not fall back: %+v", res)
	}
	if _, err := os.Stat(h.systemdPath()); err != nil {
		t.Fatalf("unit not written: %v", err)
	}
	if len(h.detached) != 0 {
		t.Fatalf("systemd path must not spawn a detached node, got %v", h.detached)
	}
}

// Re-running `connect` in fallback mode replaces the running detached instance:
// the launcher stops the previous pid after the short delay (so connect prints
// its ✔ first) and starts a fresh node.
func TestInstallDaemonFallbackReplacesDetached(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = false
	if err := os.MkdirAll(h.cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidFilePath(h.cache), []byte("4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.alive[4242] = true
	res, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, Log: &h.log}, "/cache/tunn")
	if err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if !res.Fallback {
		t.Fatalf("expected the detached fallback, got %+v", res)
	}
	if len(h.detached) != 1 {
		t.Fatalf("want exactly one detached launch, got %v", h.detached)
	}
	line := h.detached[0]
	if !strings.Contains(line, "sleep 2") || !strings.Contains(line, "kill 4242") {
		t.Fatalf("expected a delayed replacement of pid 4242, got %q", line)
	}
	if !strings.Contains(h.logString(), "about to restart") {
		t.Fatalf("expected a restart warning to the | sh user, got %q", h.logString())
	}
}

// A second `connect` while the first holds the pid lock must not spawn a
// duplicate node: the flock guard turns it into a no-op.
func TestInstallDetachedLockPreventsDuplicate(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	if err := os.MkdirAll(h.cache, 0o755); err != nil {
		t.Fatal(err)
	}
	unlock, ok := lockFile(pidFilePath(h.cache))
	if !ok {
		t.Fatal("could not take the pid lock")
	}
	defer unlock()
	if _, err := installDetached(Config{Server: "tunn.sh", CacheDir: h.cache, Log: &h.log}, "/cache/tunn", &h.log); err != nil {
		t.Fatalf("installDetached: %v", err)
	}
	if len(h.detached) != 0 {
		t.Fatalf("a locked install must not spawn a duplicate, got %v", h.detached)
	}
	if !strings.Contains(h.logString(), "already in progress") {
		t.Fatalf("expected an 'already in progress' note, got %q", h.logString())
	}
}
