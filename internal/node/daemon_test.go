//go:build unix

package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/usersvc"
)

func TestDaemonArgs(t *testing.T) {
	t.Parallel()
	got := daemonArgs(Config{Server: "tunn.sh"}, "/cache/tunn")
	want := []string{"/cache/tunn", "_daemon", "--relay", "tunn.sh"}
	if !slices.Equal(got, want) {
		t.Fatalf("daemonArgs = %v, want %v", got, want)
	}
	gotShell := daemonArgs(Config{Server: "tunn.sh:2222", Shell: "herdr"}, "/cache/tunn")
	wantShell := []string{"/cache/tunn", "_daemon", "--relay", "tunn.sh:2222", "--shell", "herdr"}
	if !slices.Equal(gotShell, wantShell) {
		t.Fatalf("daemonArgs with shell = %v, want %v", gotShell, wantShell)
	}
	gotNoRelay := daemonArgs(Config{Server: "tunn.sh", NoRelay: true}, "/cache/tunn")
	wantNoRelay := []string{"/cache/tunn", "_daemon", "--relay", "tunn.sh", "--peer-relay=false"}
	if !slices.Equal(gotNoRelay, wantNoRelay) {
		t.Fatalf("daemonArgs with peer-relay=false = %v, want %v", gotNoRelay, wantNoRelay)
	}
	if got := persistCommand(Config{Server: "tunn.sh", NoRelay: true}, "/cache/tunn"); !strings.Contains(got, "--peer-relay=false") {
		t.Fatalf("persistCommand with NoRelay = %q, want --peer-relay=false", got)
	}
	if got := persistCommand(Config{Server: "tunn.sh", NoRelay: false}, "/cache/tunn"); strings.Contains(got, "--exit") {
		t.Fatalf("persistCommand with NoRelay=false = %q, must not contain --exit", got)
	}
	for _, arg := range got {
		if strings.Contains(arg, "--exit") {
			t.Fatalf("daemonArgs with NoRelay=false = %v, must not contain --exit", got)
		}
	}
}

func TestDaemonSpecDirectPort(t *testing.T) {
	baseCfg := Config{
		Server:   "tunn.sh",
		SSH:      []string{"ssh"},
		CacheDir: "/cache",
		StateDir: "/state",
		DataDir:  "/data",
	}

	// Default (DirectPort == 0) with TUNN_DIRECT_PORT unset: TUNN_DIRECT_PORT
	// must be omitted so existing unit files and detached scripts remain
	// byte-identical.
	t.Run("default_env_unset", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_PORT", "")
		if err := os.Unsetenv("TUNN_DIRECT_PORT"); err != nil {
			t.Fatalf("Unsetenv: %v", err)
		}
		specZero := daemonSpec(baseCfg, "/cache/tunn")
		if _, ok := specZero.Env["TUNN_DIRECT_PORT"]; ok {
			t.Fatalf("daemonSpec(DirectPort=0) unexpectedly set TUNN_DIRECT_PORT=%q", specZero.Env["TUNN_DIRECT_PORT"])
		}
		if unit := usersvc.RenderSystemd(specZero); strings.Contains(unit, "TUNN_DIRECT_PORT") {
			t.Errorf("RenderSystemd(DirectPort=0) must not contain TUNN_DIRECT_PORT:\n%s", unit)
		}
		if plist := usersvc.RenderLaunchd(specZero); strings.Contains(plist, "TUNN_DIRECT_PORT") {
			t.Errorf("RenderLaunchd(DirectPort=0) must not contain TUNN_DIRECT_PORT:\n%s", plist)
		}
		if script := detachedScript(baseCfg, "/cache/tunn", 0); strings.Contains(script, "TUNN_DIRECT_PORT") {
			t.Errorf("detachedScript(DirectPort=0, env unset) must not contain TUNN_DIRECT_PORT:\n%s", script)
		}
		if cmd := persistCommand(baseCfg, "/cache/tunn"); strings.Contains(cmd, "--direct-port") {
			t.Errorf("persistCommand(DirectPort=0) must not contain --direct-port: %q", cmd)
		}
	})

	// Default (DirectPort == 0) with TUNN_DIRECT_PORT set in parent env: the
	// detached launcher inherits the parent environment, so it must neutralize
	// TUNN_DIRECT_PORT so `--direct-port 0` overrides the env var.
	t.Run("default_neutralizes_parent_env", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_PORT", "31234")
		script := detachedScript(baseCfg, "/cache/tunn", 0)
		if !strings.Contains(script, "TUNN_DIRECT_PORT= ") {
			t.Errorf("detachedScript(DirectPort=0, parent TUNN_DIRECT_PORT=31234) must neutralize TUNN_DIRECT_PORT:\n%s", script)
		}
		if strings.Contains(script, "TUNN_DIRECT_PORT=31234") {
			t.Errorf("detachedScript(DirectPort=0) must not emit parent port:\n%s", script)
		}
	})

	// Fixed port (DirectPort > 0): propagated to systemd unit, launchd plist,
	// detached launcher (overriding any parent env), and container persist command.
	t.Run("fixed_port", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_PORT", "9999")
		fixedCfg := baseCfg
		fixedCfg.DirectPort = 31234
		specFixed := daemonSpec(fixedCfg, "/cache/tunn")
		if got := specFixed.Env["TUNN_DIRECT_PORT"]; got != "31234" {
			t.Fatalf("daemonSpec(DirectPort=31234).Env[TUNN_DIRECT_PORT] = %q, want 31234", got)
		}
		if unit := usersvc.RenderSystemd(specFixed); !strings.Contains(unit, `Environment="TUNN_DIRECT_PORT=31234"`) {
			t.Errorf("RenderSystemd(DirectPort=31234) missing TUNN_DIRECT_PORT:\n%s", unit)
		}
		if plist := usersvc.RenderLaunchd(specFixed); !strings.Contains(plist, "<key>TUNN_DIRECT_PORT</key><string>31234</string>") {
			t.Errorf("RenderLaunchd(DirectPort=31234) missing TUNN_DIRECT_PORT:\n%s", plist)
		}
		script := detachedScript(fixedCfg, "/cache/tunn", 0)
		if !strings.Contains(script, "TUNN_DIRECT_PORT=31234 ") {
			t.Errorf("detachedScript(DirectPort=31234) missing TUNN_DIRECT_PORT:\n%s", script)
		}
		if strings.Contains(script, "9999") {
			t.Errorf("detachedScript(DirectPort=31234) must not emit parent env value:\n%s", script)
		}
		if cmd := persistCommand(fixedCfg, "/cache/tunn"); !strings.Contains(cmd, "--direct-port 31234") {
			t.Errorf("persistCommand(DirectPort=31234) missing --direct-port 31234: %q", cmd)
		}
	})
}

// daemonHarness swaps the OS / service-manager seams for recording fakes so the
// install logic can be exercised without a real systemd or launchd.
type daemonHarness struct {
	goos            string
	home            string
	cache           string
	state           string
	log             strings.Builder
	calls           []string // service-manager verbs run to completion, space-joined
	detached        []string // shell lines handed to the detached child
	killed          []int    // pids killPID was asked to SIGTERM
	systemd         bool     // systemctl --user reachable?
	launchd         bool     // launchctl gui/<uid> reachable?
	linger          string   // value for "Linger=<linger>\n" (default "yes")
	lingerOut       string   // raw stdout override for loginctl show-user
	lingerProbeErr  error    // error returned by loginctl show-user
	lingerEnableErr error    // error returned by loginctl enable-linger
	alive           map[int]bool
}

func newDaemonHarness(t *testing.T, wantGOOS string) *daemonHarness {
	t.Helper()
	home := t.TempDir()
	h := &daemonHarness{
		goos:   wantGOOS,
		home:   home,
		cache:  filepath.Join(home, "cache"),
		state:  filepath.Join(home, "state"),
		linger: "yes",
		alive:  map[int]bool{},
	}
	prevGOOS, prevHome := goos, userHomeDir
	prevRun, prevStart := runService, startDetached
	prevAlive := pidAlive
	prevKill := killPID
	prevUser := currentUsername
	t.Cleanup(func() {
		goos, userHomeDir = prevGOOS, prevHome
		runService, startDetached = prevRun, prevStart
		pidAlive = prevAlive
		killPID = prevKill
		currentUsername = prevUser
	})
	goos = wantGOOS
	userHomeDir = func() (string, error) { return h.home, nil }
	currentUsername = func() string { return "testuser" }
	// The reachability probes (usersvc.SystemdReachable / LaunchdReachable) run
	// through this runner too, so the fake answers them the way a host with no
	// user bus / no GUI launchd domain answers, and records only the verbs an
	// install or uninstall actually ran — a probe is a host-state query.
	// loginctl linger calls are recorded in h.calls so tests verify exact calls.
	runService = func(name string, args ...string) ([]byte, error) {
		call := strings.Join(append([]string{name}, args...), " ")
		switch call {
		case "systemctl --user show-environment":
			if !h.systemd {
				return nil, errors.New("Failed to connect to bus: No such file or directory")
			}
			return nil, nil
		case "launchctl print " + usersvc.LaunchdDomain():
			if !h.launchd {
				return nil, errors.New("Could not find domain for gui")
			}
			return nil, nil
		}
		h.calls = append(h.calls, call)
		if name == "loginctl" && len(args) > 0 {
			switch args[0] {
			case "show-user":
				if h.lingerProbeErr != nil {
					return []byte("Failed to get user"), h.lingerProbeErr
				}
				if h.lingerOut != "" {
					return []byte(h.lingerOut), nil
				}
				return []byte("Linger=" + h.linger + "\n"), nil
			case "enable-linger":
				if h.lingerEnableErr != nil {
					return []byte("Access denied"), h.lingerEnableErr
				}
				return nil, nil
			}
		}
		return nil, nil
	}
	startDetached = func(line string) error {
		h.detached = append(h.detached, line)
		return nil
	}
	pidAlive = func(pid int) bool { return h.alive[pid] }
	// killPID records the pid and marks the process dead, so Disconnect's
	// wait loop cannot spin and no real signal is sent.
	killPID = func(pid int, _ string) error {
		h.killed = append(h.killed, pid)
		h.alive[pid] = false
		return nil
	}
	return h
}

// holdLock simulates a running detached daemon: it writes pid into the pid file
// and holds the daemon's single-instance flock on it for the test's lifetime.
// A second flock on the same file (what daemonRunning does) then blocks, which
// is exactly the "a daemon is running" signal.
func (h *daemonHarness) holdLock(t *testing.T, pid int) {
	t.Helper()
	if err := os.MkdirAll(h.state, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(pidFilePath(h.state), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("hold daemon lock: %v", err)
	}
	if _, err := f.WriteAt([]byte(fmt.Sprintf("%d\n", pid)), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	})
}

func (h *daemonHarness) systemdPath() string {
	return filepath.Join(h.home, ".config", "systemd", "user", unitName+".service")
}

func (h *daemonHarness) launchdPath() string {
	return filepath.Join(h.home, "Library", "LaunchAgents", launchLabel+".plist")
}

func (h *daemonHarness) logString() string { return h.log.String() }

// spec is the user service a node install from cfg would write, for a test that
// seeds the on-disk artifact with exactly what the install regenerates.
func (h *daemonHarness) spec(server string) usersvc.Spec {
	return daemonSpec(Config{Server: server, CacheDir: h.cache, StateDir: h.state, Log: &h.log}, "/cache/tunn")
}

// A first install writes the unit and starts it synchronously: nothing is
// running yet, so `enable --now` / launchd bootstrap cannot kill our session.
func TestInstallDaemonFirstInstallSystemd(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = true
	cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}
	res, err := InstallDaemon(cfg, "/cache/tunn")
	if err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if res.Fallback {
		t.Fatalf("a reachable systemd must not fall back: %+v", res)
	}
	if res.Path != h.systemdPath() {
		t.Fatalf("path = %q, want %q", res.Path, h.systemdPath())
	}
	want := []string{
		"systemctl --user daemon-reload",
		"systemctl --user enable --now tunn",
		"loginctl show-user testuser -p Linger",
	}
	if !slices.Equal(h.calls, want) {
		t.Fatalf("service calls = %v, want %v", h.calls, want)
	}
	if !res.Linger || res.LingerDisabled {
		t.Fatalf("linger result = (Linger=%v, LingerDisabled=%v), want (true, false)", res.Linger, res.LingerDisabled)
	}
	if len(h.detached) != 0 {
		t.Fatalf("first install must not schedule a detached restart, got %v", h.detached)
	}
	if strings.Contains(h.logString(), "about to restart") {
		t.Fatalf("first install must not warn about a restart: %s", h.logString())
	}
	got, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatalf("read unit: %v", err)
	}
	unit := string(got)
	for _, want := range []string{"Restart=on-failure", "ExecStart=", "_daemon", "KillMode=process"} {
		if !strings.Contains(unit, want) {
			t.Fatalf("unit missing %q:\n%s", want, unit)
		}
	}
	// A refusal must not be restarted, and that is carried by the exit code
	// alone (`tunn _daemon` exits 0 for it), so the unit needs no
	// RestartPreventExitStatus — which launchd has no equivalent of anyway.
	if strings.Contains(unit, "RestartPreventExitStatus") {
		t.Fatalf("unit should not carry RestartPreventExitStatus:\n%s", unit)
	}
}

// A re-install whose unit is byte-identical must not touch the running node at
// all — no service verb, no detached restart.
func TestInstallDaemonUnchangedUnit(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = true
	cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}
	if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	// Seed the on-disk unit with exactly what the install would generate.
	if err := os.WriteFile(h.systemdPath(), []byte(usersvc.RenderSystemd(h.spec("tunn.sh"))), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := InstallDaemon(cfg, "/cache/tunn")
	if err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	want := []string{"loginctl show-user testuser -p Linger"}
	if !slices.Equal(h.calls, want) {
		t.Fatalf("unchanged unit must run no systemctl verb, got %v, want %v", h.calls, want)
	}
	if !res.Linger || res.LingerDisabled {
		t.Fatalf("linger result = (Linger=%v, LingerDisabled=%v), want (true, false)", res.Linger, res.LingerDisabled)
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
	t.Parallel()
	if marker := os.Getenv("TUNN_SID_HELPER_MARKER"); marker != "" {
		pid := os.Getpid()
		sid, err := unix.Getsid(0)
		if err != nil {
			fmt.Fprintln(os.Stderr, "getsid:", err)
			os.Exit(1)
		}
		tmp := marker + ".tmp"
		if err := os.WriteFile(tmp, []byte(fmt.Sprintf("%d %d\n", pid, sid)), 0o600); err != nil {
			fmt.Fprintln(os.Stderr, "write marker:", err)
			os.Exit(1)
		}
		if err := os.Rename(tmp, marker); err != nil {
			fmt.Fprintln(os.Stderr, "rename marker:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	dir := t.TempDir()
	marker := filepath.Join(dir, "child")
	// exec replaces /bin/sh with the same PID and session leadership, then
	// queries POSIX getsid(0) directly so the check works on both Linux and
	// macOS (BSD ps does not support `-o sid=`).
	line := "TUNN_SID_HELPER_MARKER=" + shQuote(marker) + " exec " + shQuote(os.Args[0]) + " -test.run=^TestStartDetachedRunsInItsOwnSession$"
	if err := startDetached(line); err != nil {
		t.Fatalf("startDetached: %v", err)
	}
	var fields []string
	eventually(t, 5*time.Second, "detached child to write pid/sid marker", func() bool {
		data, err := os.ReadFile(marker)
		if err != nil {
			return false
		}
		fields = strings.Fields(string(data))
		return len(fields) == 2
	})
	pid, sid := fields[0], fields[1]
	if pid != sid {
		t.Fatalf("detached child pid=%s session=%s; Setsid must make it a session leader", pid, sid)
	}
	if parentSID, err := unix.Getsid(0); err == nil && sid == strconv.Itoa(parentSID) {
		t.Fatalf("detached child session=%s matches parent session=%d; Setsid must create a new session", sid, parentSID)
	}
}

// The whole point of the detached restart is that it outlives the process that
// scheduled it: that process is running inside the session the node to be
// restarted serves, so it dies the moment the restart starts. Re-exec this test
// binary as a short-lived helper that schedules a detached child and then hangs
// up its own process group (as the node's session teardown does); only a child
// in its own session can still run its command afterwards.
func TestStartDetachedSurvivesParentExit(t *testing.T) {
	t.Parallel()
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
	eventually(t, 10*time.Second, "detached child to survive parent exit (helper output: "+string(out)+")", func() bool {
		_, err := os.Stat(marker)
		return err == nil
	})
}

// A changed unit under a running node must warn, then hand the service
// manager's own restart verb to a detached child after a short delay — never
// a synchronous restart (which would stop the node carrying this session) and
// never a raw kill.
func TestInstallDaemonChangedUnitSystemd(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = true
	cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}
	if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.systemdPath(), []byte("old unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if want := []string{"systemctl --user daemon-reload", "loginctl show-user testuser -p Linger"}; !slices.Equal(h.calls, want) {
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
	if !strings.Contains(log, "about to restart") || !strings.Contains(log, "ssh <node>.tunn") {
		t.Fatalf("warning to the | sh user missing:\n%s", log)
	}
	if got, err := os.ReadFile(h.systemdPath()); err != nil {
		t.Fatal(err)
	} else if string(got) != usersvc.RenderSystemd(h.spec("tunn.sh")) {
		t.Fatalf("unit on disk is not the regenerated unit:\n%s", got)
	}
}

func TestInstallDaemonSystemdLinger(t *testing.T) {
	cases := []struct {
		name            string
		linger          string
		lingerOut       string
		lingerProbeErr  error
		lingerEnableErr error
		seedUnchanged   bool
		wantLinger      bool
		wantDisabled    bool
		wantCalls       []string
		wantLogSubstr   string
		forbidLogSubstr string
	}{
		{
			name:            "linger already enabled",
			linger:          "yes",
			wantLinger:      true,
			wantCalls:       []string{"systemctl --user daemon-reload", "systemctl --user enable --now tunn", "loginctl show-user testuser -p Linger"},
			forbidLogSubstr: "linger",
		},
		{
			name:            "linger disabled then enabled",
			linger:          "no",
			wantLinger:      true,
			wantCalls:       []string{"systemctl --user daemon-reload", "systemctl --user enable --now tunn", "loginctl show-user testuser -p Linger", "loginctl enable-linger testuser"},
			forbidLogSubstr: "linger",
		},
		{
			name:            "linger disabled and enable fails",
			linger:          "no",
			lingerEnableErr: os.ErrPermission,
			wantDisabled:    true,
			wantLogSubstr:   "sudo loginctl enable-linger testuser",
		},
		{
			name:            "probe unknown on error",
			lingerProbeErr:  os.ErrNotExist,
			wantCalls:       []string{"systemctl --user daemon-reload", "systemctl --user enable --now tunn", "loginctl show-user testuser -p Linger"},
			forbidLogSubstr: "linger",
		},
		{
			name:            "probe unknown on unexpected output",
			lingerOut:       "Linger=unexpected\n",
			wantCalls:       []string{"systemctl --user daemon-reload", "systemctl --user enable --now tunn", "loginctl show-user testuser -p Linger"},
			forbidLogSubstr: "linger",
		},
		{
			name:            "unchanged unit repairs disabled linger without systemctl verbs",
			linger:          "no",
			seedUnchanged:   true,
			wantLinger:      true,
			wantCalls:       []string{"loginctl show-user testuser -p Linger", "loginctl enable-linger testuser"},
			forbidLogSubstr: "sudo loginctl",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDaemonHarness(t, "linux")
			h.systemd = true
			h.linger = tc.linger
			h.lingerOut = tc.lingerOut
			h.lingerProbeErr = tc.lingerProbeErr
			h.lingerEnableErr = tc.lingerEnableErr
			if tc.seedUnchanged {
				seedFile(t, h.systemdPath(), usersvc.RenderSystemd(h.spec("tunn.sh")))
			}
			res, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}, "/cache/tunn")
			if err != nil {
				t.Fatalf("InstallDaemon: %v", err)
			}
			if res.Linger != tc.wantLinger || res.LingerDisabled != tc.wantDisabled {
				t.Fatalf("result = %+v, want Linger=%v LingerDisabled=%v", res, tc.wantLinger, tc.wantDisabled)
			}
			if tc.wantCalls != nil && !slices.Equal(h.calls, tc.wantCalls) {
				t.Fatalf("calls = %v, want %v", h.calls, tc.wantCalls)
			}
			if tc.seedUnchanged && len(h.detached) != 0 {
				t.Fatalf("unchanged unit must not restart, got %v", h.detached)
			}
			if tc.wantLogSubstr != "" && !strings.Contains(h.logString(), tc.wantLogSubstr) {
				t.Fatalf("log = %q, want substring %q", h.logString(), tc.wantLogSubstr)
			}
			if tc.forbidLogSubstr != "" && strings.Contains(h.logString(), tc.forbidLogSubstr) {
				t.Fatalf("unexpected log substring %q in %q", tc.forbidLogSubstr, h.logString())
			}
		})
	}
}

// macOS first install: bootstrap synchronously, no detached restart.
func TestInstallDaemonFirstInstallLaunchd(t *testing.T) {
	h := newDaemonHarness(t, "darwin")
	h.launchd = true
	cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}
	res, err := InstallDaemon(cfg, "/cache/tunn")
	if err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if res.Path != h.launchdPath() {
		t.Fatalf("path = %q, want %q", res.Path, h.launchdPath())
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
	got, err := os.ReadFile(res.Path)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	if plist := string(got); !strings.Contains(plist, "<key>AbandonProcessGroup</key><true/>") || !strings.Contains(plist, "<string>_daemon</string>") {
		t.Fatalf("plist missing AbandonProcessGroup or _daemon:\n%s", plist)
	}
}

// macOS changed unit: the whole bootout → bootstrap → kickstart -k sequence,
// including the kill, must run in the detached child after the delay.
func TestInstallDaemonChangedUnitLaunchd(t *testing.T) {
	h := newDaemonHarness(t, "darwin")
	h.launchd = true
	cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}
	if err := os.MkdirAll(filepath.Dir(h.launchdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.launchdPath(), []byte("<old plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
		t.Fatalf("InstallDaemon: %v", err)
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
	if string(got) != usersvc.RenderLaunchd(h.spec("tunn.sh")) {
		t.Fatalf("plist on disk is not the regenerated one:\n%s", got)
	}
}

// A host without a reachable `systemctl --user` must not get a dead unit file:
// `connect` exits 0 and falls back to a detached background node instead.
func TestInstallDaemonFallbackNoSystemd(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = false
	res, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}, "/cache/tunn")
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
		"'/cache/tunn'", "'_daemon'", "'--relay'", "'tunn.sh'",
		"</dev/null", "daemon.log",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("detached line %q missing %q", line, want)
		}
	}
	// The launcher must not write the pid file: the daemon records its own pid
	// once it holds the lock, so a refused start cannot clobber a live pid.
	if strings.Contains(line, "daemon.pid") {
		t.Fatalf("detached launcher must not write the pid file, got %q", line)
	}
	if strings.Contains(line, "sleep") {
		t.Fatalf("a first install must start at once, got %q", line)
	}
	if res.Command != "/cache/tunn connect -f --relay tunn.sh" {
		t.Fatalf("persist command = %q", res.Command)
	}
}

// Re-running `connect` in fallback mode replaces the running detached instance:
// the launcher stops the previous pid after the short delay (so connect prints
// its ✔ first) and starts a fresh node.
func TestInstallDaemonFallbackReplacesDetached(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = false
	h.holdLock(t, 4242)
	h.alive[4242] = true
	res, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}, "/cache/tunn")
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

// A stale daemon.pid whose flock is NOT held must never be killed by
// installDetached, even when pidAlive reports the PID as live (PID reuse).
func TestInstallDaemonFallbackIgnoresStalePID(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = false
	if err := os.MkdirAll(h.state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidFilePath(h.state), []byte("4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	h.alive[4242] = true
	res, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}, "/cache/tunn")
	if err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if !res.Fallback {
		t.Fatalf("expected detached fallback, got %+v", res)
	}
	if len(h.detached) != 1 {
		t.Fatalf("want 1 detached launch, got %v", h.detached)
	}
	if strings.Contains(h.detached[0], "kill 4242") || strings.Contains(h.detached[0], "sleep ") {
		t.Fatalf("stale PID without flock must not be killed: %q", h.detached[0])
	}
	if strings.Contains(h.logString(), "about to restart") {
		t.Fatalf("stale PID must not trigger restart warning: %q", h.logString())
	}
}

// The daemon's single-instance lock is exclusive: while one holder has it, a
// second lockDaemon on the same cache dir must fail with DaemonRunningError —
// never silently share the lock.
func TestLockDaemonIsExclusive(t *testing.T) {
	prevRetry, prevTries := daemonLockRetry, daemonLockTries
	daemonLockRetry, daemonLockTries = time.Millisecond, 2
	t.Cleanup(func() { daemonLockRetry, daemonLockTries = prevRetry, prevTries })

	cache := t.TempDir()
	first, err := lockDaemon(cache)
	if err != nil {
		t.Fatalf("first lockDaemon: %v", err)
	}
	defer first.release()
	if got := readPID(pidFilePath(cache)); got != os.Getpid() {
		t.Fatalf("lockDaemon recorded pid %d, want %d", got, os.Getpid())
	}

	_, err = lockDaemon(cache)
	if err == nil {
		t.Fatal("a second lockDaemon acquired a held lock")
	}
	var running *DaemonRunningError
	if !errors.As(err, &running) {
		t.Fatalf("second lockDaemon: got %v, want DaemonRunningError", err)
	}
	if !strings.Contains(err.Error(), "already running") {
		t.Fatalf("refusal message = %q", err.Error())
	}
}

// Two daemon instances on one cache dir: the first holds the single-instance
// lock, the second must print the "already running" message and exit 0 — a
// refusal is not a failure, because a supervisor's restart-on-failure rule is
// what keeps the node down (see cmd/tunn.runDaemon) — and the first must stay
// alive. Re-exec this test binary as each instance (as
// TestStartDetachedSurvivesParentExit does): the first blocks on a fake ssh so
// it keeps the lock, the second is refused before it dials anything. The
// discriminator is the message, not the exit code: with the lock removed from
// Run the second dials its /bin/false ssh and reports that instead.
func TestDaemonRefusesSecondInstance(t *testing.T) {
	t.Parallel()
	if role := os.Getenv("TUNN_DAEMON_TEST_ROLE"); role != "" {
		// role=first holds the lock by blocking in runOnce; role=second must
		// be refused before it ever starts this ssh.
		ssh := []string{"/bin/sh", "-c", "sleep 300"}
		if role == "second" {
			ssh = []string{"/bin/false"}
		}
		err := Run(context.Background(), Config{
			Server:        "tunn.sh",
			SSH:           ssh,
			CacheDir:      os.Getenv("TUNN_DAEMON_TEST_CACHE"),
			StateDir:      os.Getenv("TUNN_DAEMON_TEST_CACHE"),
			DataDir:       os.Getenv("TUNN_DAEMON_TEST_DATA"),
			StunPrimary:   "off",
			StunSecondary: "off",
			Log:           io.Discard,
		})
		var running *DaemonRunningError
		if errors.As(err, &running) {
			// Mirror cmd/tunn: a refusal exits 0, so a supervisor's
			// restart-on-failure leaves the node down.
			fmt.Fprintln(os.Stderr, err)
			return
		}
		if role == "second" {
			fmt.Fprintf(os.Stderr, "second instance did not refuse: %v\n", err)
			os.Exit(1)
		}
		return
	}

	cache := t.TempDir()
	data := t.TempDir()
	first := exec.Command(os.Args[0], "-test.run=TestDaemonRefusesSecondInstance")
	first.Env = append(os.Environ(), "TUNN_DAEMON_TEST_ROLE=first", "TUNN_DAEMON_TEST_CACHE="+cache, "TUNN_DAEMON_TEST_DATA="+data)
	if err := first.Start(); err != nil {
		t.Fatalf("start first daemon: %v", err)
	}
	t.Cleanup(func() {
		_ = first.Process.Kill()
		_, _ = first.Process.Wait()
	})

	// The daemon records its pid once it holds the lock: that is the ready
	// signal, and it proves the first instance is up and holding the lock.
	pid := 0
	eventually(t, 10*time.Second, "first daemon to take the lock", func() bool {
		if p := readPID(pidFilePath(cache)); p > 0 && pidAlive(p) {
			pid = p
			return true
		}
		return false
	})

	second := exec.Command(os.Args[0], "-test.run=TestDaemonRefusesSecondInstance")
	second.Env = append(os.Environ(), "TUNN_DAEMON_TEST_ROLE=second", "TUNN_DAEMON_TEST_CACHE="+cache, "TUNN_DAEMON_TEST_DATA="+data)
	out, err := second.CombinedOutput()
	if err != nil {
		t.Fatalf("second instance failed (err %v); a refusal is not a failure:\n%s", err, out)
	}
	// The message, not the exit code, is the discriminator: exit 0 is
	// deliberate (a supervisor's restart-on-failure rule is what keeps the node
	// down), so the code cannot tell a refusal from a node that ran.
	if !strings.Contains(string(out), "already running") {
		t.Fatalf("second instance output missing the refusal:\n%s", out)
	}
	if !pidAlive(pid) {
		t.Fatalf("first daemon (pid %d) is gone; the lock did not protect it", pid)
	}
	if p := readPID(pidFilePath(cache)); p != pid {
		t.Fatalf("pid file = %d, want the first daemon %d", p, pid)
	}
}

// Status on a machine where nothing is installed: not running, mode "none",
// and — the card's "zero side effects" requirement — the state dir is not even
// created.
func TestStatusNotInstalled(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	state := filepath.Join(h.home, "fresh-state")
	st := Status(Config{CacheDir: h.cache, StateDir: state})
	if st.Running {
		t.Errorf("running = true with no daemon")
	}
	if st.PID != 0 {
		t.Errorf("pid = %d, want 0", st.PID)
	}
	if st.Mode != "none" {
		t.Errorf("mode = %q, want \"none\"", st.Mode)
	}
	if st.UnitPath != "" {
		t.Errorf("unit_path = %q, want empty", st.UnitPath)
	}
	if st.StateDir != state || st.LogPath != filepath.Join(state, "daemon.log") {
		t.Errorf("paths = %q / %q", st.StateDir, st.LogPath)
	}
	if st.Binary != filepath.Join(h.cache, "tunn") {
		t.Errorf("binary = %q", st.Binary)
	}
	// Zero side effects: the state dir (and thus daemon.pid) must not exist.
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("Status created the state dir (stat err = %v)", err)
	}
}

// A live daemon (a real flock held on the pid file) reads as running, with its
// pid and mode "detached" when no unit/plist is present.
func TestStatusRunningDetached(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.holdLock(t, 4242)
	st := Status(Config{CacheDir: h.cache, StateDir: h.state})
	if !st.Running {
		t.Fatalf("running = false with a held daemon lock")
	}
	if st.PID != 4242 {
		t.Errorf("pid = %d, want 4242", st.PID)
	}
	if st.Mode != "detached" {
		t.Errorf("mode = %q, want \"detached\"", st.Mode)
	}
}

// An installed systemd unit is reported even when the daemon is stopped.
func TestStatusSystemdUnitPresent(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	if err := os.MkdirAll(filepath.Dir(h.systemdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.systemdPath(), []byte("unit"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := Status(Config{CacheDir: h.cache, StateDir: h.state})
	if st.Mode != "systemd" {
		t.Errorf("mode = %q, want \"systemd\"", st.Mode)
	}
	if st.UnitPath != h.systemdPath() {
		t.Errorf("unit_path = %q, want %q", st.UnitPath, h.systemdPath())
	}
	if st.Running {
		t.Errorf("running = true with no held lock")
	}
}

// An installed launchd plist is reported with mode "launchd".
func TestStatusLaunchdPlistPresent(t *testing.T) {
	h := newDaemonHarness(t, "darwin")
	if err := os.MkdirAll(filepath.Dir(h.launchdPath()), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.launchdPath(), []byte("<plist/>"), 0o644); err != nil {
		t.Fatal(err)
	}
	st := Status(Config{CacheDir: h.cache, StateDir: h.state})
	if st.Mode != "launchd" {
		t.Errorf("mode = %q, want \"launchd\"", st.Mode)
	}
	if st.UnitPath != h.launchdPath() {
		t.Errorf("unit_path = %q, want %q", st.UnitPath, h.launchdPath())
	}
}

// TestDisconnectServiceUnits verifies Disconnect across systemd (reachable and
// unreachable) and launchd hosts.
func TestDisconnectServiceUnits(t *testing.T) {
	cases := []struct {
		name           string
		goos           string
		systemd        bool
		launchd        bool
		unitContent    string
		wantCalls      func() []string
		unitPath       func(*daemonHarness) string
		wantActionPath bool
		wantAnyAction  bool
	}{
		{
			name:        "systemd_reachable",
			goos:        "linux",
			systemd:     true,
			unitContent: "unit",
			wantCalls: func() []string {
				return []string{"systemctl --user disable --now tunn", "systemctl --user daemon-reload"}
			},
			unitPath:       func(h *daemonHarness) string { return h.systemdPath() },
			wantActionPath: true,
		},
		{
			name:        "systemd_unreachable",
			goos:        "linux",
			systemd:     false,
			unitContent: "unit",
			wantCalls:   func() []string { return nil },
			unitPath:    func(h *daemonHarness) string { return h.systemdPath() },
		},
		{
			name:          "launchd",
			goos:          "darwin",
			launchd:       true,
			unitContent:   "<plist/>",
			wantCalls:     func() []string { return []string{fmt.Sprintf("launchctl bootout gui/%d/%s", os.Getuid(), launchLabel)} },
			unitPath:      func(h *daemonHarness) string { return h.launchdPath() },
			wantAnyAction: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDaemonHarness(t, tc.goos)
			h.systemd = tc.systemd
			h.launchd = tc.launchd
			up := tc.unitPath(h)
			seedFile(t, up, tc.unitContent)
			actions, err := Disconnect(Config{CacheDir: h.cache, StateDir: h.state})
			if err != nil {
				t.Fatalf("Disconnect: %v", err)
			}
			if want := tc.wantCalls(); !slices.Equal(h.calls, want) {
				t.Fatalf("service calls = %v, want %v", h.calls, want)
			}
			if _, err := os.Stat(up); !os.IsNotExist(err) {
				t.Errorf("unit file not removed (stat err = %v)", err)
			}
			if tc.wantActionPath && !strings.Contains(strings.Join(actions, "\n"), up) {
				t.Errorf("actions do not mention removed unit %s: %v", up, actions)
			}
			if tc.wantAnyAction && len(actions) == 0 {
				t.Errorf("expected actions describing removal")
			}
		})
	}
}

// A running detached daemon (no unit) is SIGTERM'd via the killPID seam.
func TestDisconnectDetachedSigterm(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.holdLock(t, 4242)
	h.alive[4242] = true
	actions, err := Disconnect(Config{CacheDir: h.cache, StateDir: h.state})
	if err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if !slices.Equal(h.killed, []int{4242}) {
		t.Fatalf("killPID calls = %v, want [4242]", h.killed)
	}
	if joined := strings.Join(actions, "\n"); !strings.Contains(joined, "pid 4242") {
		t.Errorf("actions do not report the stopped pid: %v", actions)
	}
}

// A stale pid file with no daemon behind it (no held lock) must NOT be
// signalled — the pid may have been reused.
func TestDisconnectStalePidNotSignalled(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	if err := os.MkdirAll(h.state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pidFilePath(h.state), []byte("4242\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	actions, err := Disconnect(Config{CacheDir: h.cache, StateDir: h.state})
	if err != nil {
		t.Fatalf("Disconnect: %v", err)
	}
	if len(h.killed) != 0 {
		t.Errorf("a stale pid must not be signalled, killed = %v", h.killed)
	}
	if len(actions) != 0 {
		t.Errorf("actions = %v, want none", actions)
	}
}

// Nothing installed and nothing running: Disconnect is a clean no-op.
func TestDisconnectIdempotent(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	actions, err := Disconnect(Config{CacheDir: h.cache, StateDir: h.state})
	if err != nil {
		t.Fatalf("Disconnect on a clean host: %v", err)
	}
	if len(actions) != 0 {
		t.Errorf("actions = %v, want none", actions)
	}
	if len(h.calls) != 0 || len(h.killed) != 0 {
		t.Errorf("clean host ran side effects: calls=%v killed=%v", h.calls, h.killed)
	}
}

// A live daemon (a real flock held on the pid file) plus a daemon.json it
// published reads back with the full live connection state.
func TestStatusReadsLiveState(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.holdLock(t, 4242)
	since := time.Now().Add(-time.Hour)
	newStatusWriter(h.state).connected(liveStatus{
		Room:       "amber-fox-42",
		Node:       "macbook",
		Relay:      "tunn.sh",
		Transport:  ":22",
		NAT:        "cone",
		DirectPort: 54321,
		Candidates: 3,
		Shell:      "herdr",
		Since:      since,
	})

	st := Status(Config{CacheDir: h.cache, StateDir: h.state})
	if !st.Running {
		t.Fatal("running = false with a held daemon lock")
	}
	if st.State != "connected" {
		t.Errorf("state = %q, want \"connected\"", st.State)
	}
	if st.Node != "macbook" || st.Room != "amber-fox-42" {
		t.Errorf("identity = %q / %q", st.Node, st.Room)
	}
	if st.Relay != "tunn.sh" || st.Transport != ":22" {
		t.Errorf("relay = %q / %q", st.Relay, st.Transport)
	}
	if st.NAT != "cone" || st.DirectPort != 54321 || st.Candidates != 3 {
		t.Errorf("direct = %+v", st)
	}
	if st.Shell != "herdr" {
		t.Errorf("shell = %q", st.Shell)
	}
	if st.Since == nil || !st.Since.Equal(since) {
		t.Errorf("since = %v, want %v", st.Since, since)
	}
}

// A stale daemon.json left by a crashed daemon must NOT be reported as live: it
// is read only while the flock is held. Here the file exists but no lock is.
func TestStatusIgnoresStaleLiveState(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	if err := os.MkdirAll(h.state, 0o755); err != nil {
		t.Fatal(err)
	}
	newStatusWriter(h.state).connected(liveStatus{
		Room:      "amber-fox-42",
		Node:      "macbook",
		Relay:     "tunn.sh",
		Transport: ":22",
	})

	st := Status(Config{CacheDir: h.cache, StateDir: h.state})
	if st.Running {
		t.Fatal("running = true with a stale daemon.json and no held lock")
	}
	if st.State != "" || st.Node != "" || st.Room != "" {
		t.Errorf("stale live fields reported: %+v", st)
	}
}

// Status on an existing-but-fresh state dir creates nothing: no daemon.pid and
// no daemon.json.
func TestStatusCreatesNoFiles(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	if err := os.MkdirAll(h.state, 0o755); err != nil {
		t.Fatal(err)
	}
	Status(Config{CacheDir: h.cache, StateDir: h.state})
	entries, err := os.ReadDir(h.state)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		names := make([]string, len(entries))
		for i, e := range entries {
			names[i] = e.Name()
		}
		t.Fatalf("Status created files in a fresh state dir: %v", names)
	}
}

// shellUnitCases pairs each generated-unit flavor with its install path.
var shellUnitCases = []struct {
	goos string
	path func(*daemonHarness) string
}{
	{"linux", (*daemonHarness).systemdPath},
	{"darwin", (*daemonHarness).launchdPath},
}

// SHELL must survive into the generated unit. The service manager starts
// `tunn _daemon` with a bare environment, so without SHELL the node's
// userShell() silently falls back to /bin/sh: interactive logins skip
// ~/.zshrc / ~/.bashrc and `--shell` PATH resolution lands on the wrong shell.
// TestInstallDaemonShellEnv verifies SHELL is persisted into the rendered
// service unit when set and omitted cleanly when unset.
func TestInstallDaemonShellEnv(t *testing.T) {
	for _, setShell := range []string{"/bin/zsh", ""} {
		mode := "preserves"
		if setShell == "" {
			mode = "omits_unset"
		}
		for _, tc := range shellUnitCases {
			t.Run(mode+"/"+tc.goos, func(t *testing.T) {
				h := newDaemonHarness(t, tc.goos)
				if tc.goos == "linux" {
					h.systemd = true
				} else {
					h.launchd = true
				}
				t.Setenv("SHELL", setShell)
				if _, err := InstallDaemon(Config{Server: "tunn.sh"}, "/cache/tunn"); err != nil {
					t.Fatalf("InstallDaemon: %v", err)
				}
				b, err := os.ReadFile(tc.path(h))
				if err != nil {
					t.Fatalf("read unit: %v", err)
				}
				if setShell != "" && !strings.Contains(string(b), setShell) {
					t.Fatalf("unit does not carry SHELL %q:\n%s", setShell, b)
				}
				if setShell == "" && strings.Contains(string(b), "SHELL") {
					t.Fatalf("unit carries SHELL with none set:\n%s", b)
				}
			})
		}
	}
}

// A detached (re)start must not append to a log that is already at the cap: the
// install rotates it aside first, and still points the launcher at daemon.log.
func TestInstallDaemonFallbackRotatesOversizedLog(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = false
	setMaxLogBytes(t, 1024)
	if err := os.MkdirAll(h.state, 0o755); err != nil {
		t.Fatal(err)
	}
	path := daemonLogPath(h.state)
	big := strings.Repeat("x", 2048)
	if err := os.WriteFile(path, []byte(big), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}, "/cache/tunn")
	if err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if !res.Fallback {
		t.Fatalf("expected the detached fallback, got %+v", res)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the oversized log is still in place (stat err = %v)", err)
	}
	if got, err := os.ReadFile(backupPath(path)); err != nil || string(got) != big {
		t.Errorf("daemon.log.1 = (%q, %v), want the oversized generation", got, err)
	}
	if len(h.detached) != 1 || !strings.Contains(h.detached[0], "daemon.log") {
		t.Fatalf("launcher must still write daemon.log, got %v", h.detached)
	}
	if strings.Contains(h.detached[0], "daemon.log.1") {
		t.Errorf("launcher must not be redirected to the rotated file, got %q", h.detached[0])
	}
	if strings.Contains(h.logString(), "rotating") {
		t.Errorf("a successful rotation must not warn: %q", h.logString())
	}
}

// A log under the cap is left exactly where it is.
func TestInstallDaemonFallbackKeepsSmallLog(t *testing.T) {
	h := newDaemonHarness(t, "linux")
	h.systemd = false
	setMaxLogBytes(t, 1024)
	if err := os.MkdirAll(h.state, 0o755); err != nil {
		t.Fatal(err)
	}
	path := daemonLogPath(h.state)
	if err := os.WriteFile(path, []byte("earlier run\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InstallDaemon(Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log}, "/cache/tunn"); err != nil {
		t.Fatalf("InstallDaemon: %v", err)
	}
	if got, err := os.ReadFile(path); err != nil || string(got) != "earlier run\n" {
		t.Errorf("daemon.log = (%q, %v), want it untouched", got, err)
	}
	if _, err := os.Stat(backupPath(path)); !os.IsNotExist(err) {
		t.Errorf("a log under the cap must not rotate (stat err = %v)", err)
	}
}

func TestManagedBlockWrite(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), ".ssh", "config")
	incPath := sshconfig.IncludePath(path)
	user := "Host myserver\n  HostName example.com\n"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	id1 := sshconfig.HostIdentity{File: "~/.ssh/id_ed25519"}
	changed, err := writeManagedBlockSplit(path, "tunn.sh", "22", id1, id1)
	if err != nil || !changed {
		t.Fatalf("first write: changed=%v err=%v", changed, err)
	}
	b, _ := os.ReadFile(path)
	wantCfg := sshconfig.IncludeDirective(path) + "\n\n" + user
	if string(b) != wantCfg {
		t.Errorf("config mismatch:\ngot:\n%q\nwant:\n%q", string(b), wantCfg)
	}
	ib, err := os.ReadFile(incPath)
	if err != nil {
		t.Fatalf("read include file: %v", err)
	}
	gotInc := string(ib)
	for _, want := range []string{
		sshBlockStart,
		"Host tunn.sh\n",
		"  IdentityFile ~/.ssh/id_ed25519\n",
		"Host *.tunn\n",
		"  ProxyCommand",
		sshBlockEnd,
	} {
		if !strings.Contains(gotInc, want) {
			t.Errorf("missing %q in:\n%s", want, gotInc)
		}
	}
	// Backed up once, to the pre-managed content.
	bak, err := os.ReadFile(path + ".tunn.bak")
	if err != nil || string(bak) != user {
		t.Fatalf("backup = %q %v", bak, err)
	}
	// Idempotent: the same block writes nothing.
	changed, err = writeManagedBlockSplit(path, "tunn.sh", "22", id1, id1)
	if err != nil || changed {
		t.Fatalf("second write: changed=%v err=%v", changed, err)
	}
	if b2, _ := os.ReadFile(path); string(b2) != wantCfg {
		t.Fatalf("second write changed the config:\n%s", b2)
	}
	if ib2, _ := os.ReadFile(incPath); string(ib2) != gotInc {
		t.Fatalf("second write changed the include file:\n%s", ib2)
	}
	// A new identity replaces the include file in place: still one Include, user kept.
	id2 := sshconfig.HostIdentity{File: "~/.ssh/node"}
	changed, err = writeManagedBlockSplit(path, "tunn.sh", "22", id2, id2)
	if err != nil || !changed {
		t.Fatalf("identity change: changed=%v err=%v", changed, err)
	}
	b3, _ := os.ReadFile(path)
	if string(b3) != wantCfg {
		t.Fatalf("config changed unexpectedly:\n%s", b3)
	}
	ib3, _ := os.ReadFile(incPath)
	if n := strings.Count(string(ib3), sshBlockStart); n != 1 {
		t.Fatalf("%d managed blocks:\n%s", n, ib3)
	}
	if !strings.Contains(string(ib3), "IdentityFile ~/.ssh/node") || strings.Contains(string(ib3), "id_ed25519") {
		t.Fatalf("identity not replaced:\n%s", ib3)
	}
}

// identityFile reads `ssh -G` output: the first IdentityFile that exists,
// else the first one listed.
func TestIdentityFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	key := filepath.Join(dir, "id_ed25519")
	if err := os.WriteFile(key, []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(dir, "ssh")
	writeFakeSSH(t, fake, "identityfile /nope/missing", "identityfile "+key)
	if got := identityFile([]string{"/bin/sh", fake}, "tunn.sh", "22"); got != key {
		t.Fatalf("identityFile = %q, want %q", got, key)
	}
	writeFakeSSH(t, fake, "identityfile /nope/missing")
	if got := identityFile([]string{"/bin/sh", fake}, "tunn.sh", "22"); got != "/nope/missing" {
		t.Fatalf("fallback identityFile = %q", got)
	}
	if got := identityFile(nil, "tunn.sh", "22"); got != "" {
		t.Fatalf("no ssh command should give no identity, got %q", got)
	}
}

func TestIdentityFilePreservesTilde(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), []byte("k"), 0o600); err != nil {
		t.Fatal(err)
	}
	fake := filepath.Join(home, "ssh")
	writeFakeSSH(t, fake, "identityfile ~/.ssh/id_missing", "identityfile ~/.ssh/id_ed25519")
	if got := identityFile([]string{"/bin/sh", fake}, "tunn.sh", "22"); got != "~/.ssh/id_ed25519" {
		t.Fatalf("identityFile = %q, want %q (unexpanded ~ token)", got, "~/.ssh/id_ed25519")
	}
}

func writeFakeSSH(t *testing.T, path string, lines ...string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	for _, l := range lines {
		b.WriteString("echo '" + l + "'\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInstallDaemonForceRestartUnchangedUnits(t *testing.T) {
	t.Run("systemd_unchanged_force_restart", func(t *testing.T) {
		h := newDaemonHarness(t, "linux")
		h.systemd = true
		seedFile(t, h.systemdPath(), usersvc.RenderSystemd(h.spec("tunn.sh")))
		cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log, ForceRestart: true}
		if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		wantCalls := []string{"systemctl --user daemon-reload", "loginctl show-user testuser -p Linger"}
		if !slices.Equal(h.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", h.calls, wantCalls)
		}
		if len(h.detached) != 1 || h.detached[0] != "sleep 2; 'systemctl' '--user' 'restart' 'tunn'" {
			t.Fatalf("detached = %v, want systemd restart script", h.detached)
		}
		if strings.Contains(h.logString(), "unit unchanged") {
			t.Fatalf("ForceRestart must not skip unchanged unit: %q", h.logString())
		}
	})

	t.Run("launchd_unchanged_force_restart", func(t *testing.T) {
		h := newDaemonHarness(t, "darwin")
		h.launchd = true
		seedFile(t, h.launchdPath(), usersvc.RenderLaunchd(h.spec("tunn.sh")))
		cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log, ForceRestart: true}
		if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if len(h.calls) != 0 {
			t.Fatalf("expected no inline launchctl calls, got %v", h.calls)
		}
		if len(h.detached) != 1 {
			t.Fatalf("detached = %v, want 1 launchd restart script", h.detached)
		}
		for _, want := range []string{"sleep 2", "launchctl bootout", "launchctl bootstrap", "launchctl kickstart -k"} {
			if !strings.Contains(h.detached[0], want) {
				t.Fatalf("detached script missing %q:\n%s", want, h.detached[0])
			}
		}
	})

	t.Run("detached_to_systemd_stops_old_pid", func(t *testing.T) {
		h := newDaemonHarness(t, "linux")
		h.systemd = true
		h.holdLock(t, 4242)
		h.alive[4242] = true
		cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log, ForceRestart: true}
		if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if !slices.Equal(h.killed, []int{4242}) {
			t.Fatalf("killed = %v, want [4242]", h.killed)
		}
		wantCalls := []string{
			"systemctl --user daemon-reload",
			"systemctl --user enable --now tunn",
			"loginctl show-user testuser -p Linger",
		}
		if !slices.Equal(h.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", h.calls, wantCalls)
		}
	})
}

func TestPIDAliveUnix(t *testing.T) {
	t.Parallel()

	if !PIDAlive(os.Getpid()) {
		t.Fatalf("PIDAlive(self=%d) = false, want true", os.Getpid())
	}
	for _, badPID := range []int{0, -1, -os.Getpid()} {
		if PIDAlive(badPID) {
			t.Errorf("PIDAlive(%d) = true, want false", badPID)
		}
	}

	cmd := exec.Command("/bin/sh", "-c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run exited helper: %v", err)
	}
	if PIDAlive(cmd.Process.Pid) {
		t.Errorf("PIDAlive(exited=%d) = true, want false", cmd.Process.Pid)
	}

	if err := syscall.Kill(1, 0); errors.Is(err, syscall.EPERM) {
		if !PIDAlive(1) {
			t.Error("PIDAlive(1) = false on EPERM, want true")
		}
	}
}

func TestUninstallServiceNoStopOrKill(t *testing.T) {
	t.Run("systemd_and_live_daemon_never_killed", func(t *testing.T) {
		h := newDaemonHarness(t, "linux")
		h.systemd = true
		h.holdLock(t, 4242)
		h.alive[4242] = true
		seedFile(t, h.systemdPath(), "[Unit]\n")

		var stopEvents int
		origSignal := signalStopEvent
		signalStopEvent = func(string) bool { stopEvents++; return true }
		t.Cleanup(func() { signalStopEvent = origSignal })

		actions, err := UninstallService(Config{CacheDir: h.cache, StateDir: h.state})
		if err != nil {
			t.Fatalf("UninstallService: %v", err)
		}
		wantCalls := []string{
			"systemctl --user disable tunn",
			"systemctl --user daemon-reload",
		}
		if !slices.Equal(h.calls, wantCalls) {
			t.Fatalf("service calls = %v, want %v", h.calls, wantCalls)
		}
		if len(h.killed) != 0 {
			t.Fatalf("UninstallService called killPID: %v", h.killed)
		}
		if stopEvents != 0 {
			t.Fatalf("UninstallService called signalStopEvent %d times, want 0", stopEvents)
		}
		if _, err := os.Stat(h.systemdPath()); !os.IsNotExist(err) {
			t.Fatalf("systemd unit still present: %v", err)
		}
		if len(actions) == 0 {
			t.Fatal("expected non-empty actions")
		}
	})

	t.Run("launchd_removes_plist_without_bootout_or_kill", func(t *testing.T) {
		h := newDaemonHarness(t, "darwin")
		h.launchd = true
		h.holdLock(t, 4242)
		h.alive[4242] = true
		seedFile(t, h.launchdPath(), "<plist/>")

		actions, err := UninstallService(Config{CacheDir: h.cache, StateDir: h.state})
		if err != nil {
			t.Fatalf("UninstallService: %v", err)
		}
		if len(h.calls) != 0 {
			t.Fatalf("UninstallService invoked launchctl calls %v, want none", h.calls)
		}
		if len(h.killed) != 0 {
			t.Fatalf("UninstallService called killPID: %v", h.killed)
		}
		if _, err := os.Stat(h.launchdPath()); !os.IsNotExist(err) {
			t.Fatalf("launchd plist still present: %v", err)
		}
		if len(actions) == 0 {
			t.Fatal("expected non-empty actions")
		}
	})

	t.Run("schtasks_deletes_without_end_or_kill", func(t *testing.T) {
		h := newDaemonHarness(t, "windows")
		h.holdLock(t, 4242)
		h.alive[4242] = true
		xmlPath := usersvc.TaskXMLPath(h.state, windowsTaskName)
		seedFile(t, xmlPath, "<Task/>")

		origRun := runService
		var schCalls []string
		runService = func(name string, args ...string) ([]byte, error) {
			line := name + " " + strings.Join(args, " ")
			schCalls = append(schCalls, line)
			return nil, nil
		}
		t.Cleanup(func() { runService = origRun })

		actions, err := UninstallService(Config{CacheDir: h.cache, StateDir: h.state})
		if err != nil {
			t.Fatalf("UninstallService: %v", err)
		}
		wantCalls := []string{
			"schtasks /?",
			"schtasks /Query /TN " + windowsTaskName,
			"schtasks /Delete /TN " + windowsTaskName + " /F",
		}
		if !slices.Equal(schCalls, wantCalls) {
			t.Fatalf("schtasks calls = %v, want %v", schCalls, wantCalls)
		}
		if len(h.killed) != 0 {
			t.Fatalf("UninstallService called killPID: %v", h.killed)
		}
		if _, err := os.Stat(xmlPath); !os.IsNotExist(err) {
			t.Fatalf("task XML still present: %v", err)
		}
		if len(actions) == 0 {
			t.Fatal("expected non-empty actions")
		}
	})

	t.Run("idempotent_when_clean", func(t *testing.T) {
		h := newDaemonHarness(t, "linux")
		actions, err := UninstallService(Config{CacheDir: h.cache, StateDir: h.state})
		if err != nil {
			t.Fatalf("UninstallService: %v", err)
		}
		if len(actions) != 0 || len(h.calls) != 0 || len(h.killed) != 0 {
			t.Fatalf("clean UninstallService = (actions=%v calls=%v killed=%v), want all empty", actions, h.calls, h.killed)
		}
	})
}

func TestInstallDaemonEnsureRunningUnchangedUnits(t *testing.T) {
	t.Run("systemd_stopped_starts_synchronously", func(t *testing.T) {
		h := newDaemonHarness(t, "linux")
		h.systemd = true
		seedFile(t, h.systemdPath(), usersvc.RenderSystemd(h.spec("tunn.sh")))
		cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log, EnsureRunning: true}
		if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		wantCalls := []string{
			"systemctl --user daemon-reload",
			"systemctl --user enable --now tunn",
			"loginctl show-user testuser -p Linger",
		}
		if !slices.Equal(h.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", h.calls, wantCalls)
		}
		if len(h.detached) != 0 {
			t.Fatalf("stopped EnsureRunning must not schedule detached restart, got %v", h.detached)
		}
		if strings.Contains(h.logString(), "unit unchanged") {
			t.Fatalf("EnsureRunning must not skip unchanged unit: %q", h.logString())
		}
		if strings.Contains(h.logString(), "about to restart") {
			t.Fatalf("stopped EnsureRunning must not warn about session drop: %q", h.logString())
		}
	})

	t.Run("systemd_running_preserves_detached_restart", func(t *testing.T) {
		h := newDaemonHarness(t, "linux")
		h.systemd = true
		h.holdLock(t, 4242)
		h.alive[4242] = true
		seedFile(t, h.systemdPath(), usersvc.RenderSystemd(h.spec("tunn.sh")))
		cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log, EnsureRunning: true}
		if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		wantCalls := []string{
			"systemctl --user daemon-reload",
			"loginctl show-user testuser -p Linger",
		}
		if !slices.Equal(h.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", h.calls, wantCalls)
		}
		if len(h.detached) != 1 || h.detached[0] != "sleep 2; 'systemctl' '--user' 'restart' 'tunn'" {
			t.Fatalf("detached = %v, want systemd restart script", h.detached)
		}
		if !strings.Contains(h.logString(), "about to restart") {
			t.Fatalf("running EnsureRunning must preserve restart warning: %q", h.logString())
		}
		if strings.Contains(h.logString(), "unit unchanged") {
			t.Fatalf("running EnsureRunning must not skip unchanged unit: %q", h.logString())
		}
	})

	t.Run("systemd_running_detached_no_unit_stops_old_pid", func(t *testing.T) {
		h := newDaemonHarness(t, "linux")
		h.systemd = true
		h.holdLock(t, 4242)
		h.alive[4242] = true
		cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log, EnsureRunning: true}
		if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if !slices.Equal(h.killed, []int{4242}) {
			t.Fatalf("killed = %v, want [4242]", h.killed)
		}
		wantCalls := []string{
			"systemctl --user daemon-reload",
			"systemctl --user enable --now tunn",
			"loginctl show-user testuser -p Linger",
		}
		if !slices.Equal(h.calls, wantCalls) {
			t.Fatalf("calls = %v, want %v", h.calls, wantCalls)
		}
	})

	t.Run("launchd_stopped_starts_synchronously", func(t *testing.T) {
		h := newDaemonHarness(t, "darwin")
		h.launchd = true
		seedFile(t, h.launchdPath(), usersvc.RenderLaunchd(h.spec("tunn.sh")))
		cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log, EnsureRunning: true}
		if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		joined := strings.Join(h.calls, "\n")
		if !strings.Contains(joined, "launchctl bootout") || !strings.Contains(joined, "launchctl bootstrap") {
			t.Fatalf("stopped launchd EnsureRunning must bootout+bootstrap synchronously, calls:\n%s", joined)
		}
		if len(h.detached) != 0 {
			t.Fatalf("stopped EnsureRunning must not schedule detached restart, got %v", h.detached)
		}
		if strings.Contains(h.logString(), "unit unchanged") {
			t.Fatalf("EnsureRunning must not skip unchanged plist: %q", h.logString())
		}
		if strings.Contains(h.logString(), "about to restart") {
			t.Fatalf("stopped EnsureRunning must not warn about session drop: %q", h.logString())
		}
	})

	t.Run("launchd_running_preserves_detached_restart", func(t *testing.T) {
		h := newDaemonHarness(t, "darwin")
		h.launchd = true
		h.holdLock(t, 4242)
		h.alive[4242] = true
		seedFile(t, h.launchdPath(), usersvc.RenderLaunchd(h.spec("tunn.sh")))
		cfg := Config{Server: "tunn.sh", CacheDir: h.cache, StateDir: h.state, Log: &h.log, EnsureRunning: true}
		if _, err := InstallDaemon(cfg, "/cache/tunn"); err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if len(h.calls) != 0 {
			t.Fatalf("expected no inline launchctl calls, got %v", h.calls)
		}
		if len(h.detached) != 1 {
			t.Fatalf("detached = %v, want 1 launchd restart script", h.detached)
		}
		for _, want := range []string{"sleep 2", "launchctl bootout", "launchctl bootstrap", "launchctl kickstart -k"} {
			if !strings.Contains(h.detached[0], want) {
				t.Fatalf("detached script missing %q:\n%s", want, h.detached[0])
			}
		}
		if !strings.Contains(h.logString(), "about to restart") {
			t.Fatalf("running EnsureRunning must preserve restart warning: %q", h.logString())
		}
		if strings.Contains(h.logString(), "unit unchanged") {
			t.Fatalf("running EnsureRunning must not skip unchanged plist: %q", h.logString())
		}
	})
}
