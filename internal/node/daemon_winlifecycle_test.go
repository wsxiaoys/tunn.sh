package node

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf16"

	"tunn.sh/internal/usersvc"
)

func decodeUTF16LEFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	if len(b) < 2 || b[0] != 0xFF || b[1] != 0xFE {
		t.Fatalf("%s missing UTF-16 LE BOM", path)
	}
	body := b[2:]
	u := make([]uint16, len(body)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(body[i*2:])
	}
	return string(utf16.Decode(u))
}

type directLaunchCall struct {
	bin  string
	args []string
	env  []string
}

type fakeDetachedProc struct {
	pid      int
	exited   bool
	exitErr  error
	released bool
}

func (f *fakeDetachedProc) PID() int              { return f.pid }
func (f *fakeDetachedProc) Exited() (bool, error) { return f.exited, f.exitErr }
func (f *fakeDetachedProc) Release()              { f.released = true }

type winDaemonHarness struct {
	calls             []string
	detachedShell     []string
	directLaunches    []directLaunchCall
	fail              map[string]error
	simSchtasksStarts bool
	simDetachedStarts bool
	simRunning        bool
	nextProc          *fakeDetachedProc
}

func stubWindowsDaemonSeams(t *testing.T) *winDaemonHarness {
	t.Helper()
	origGOOS := goos
	origHome := userHomeDir
	origRun := runService
	origDetach := startDetached
	origDirect := startDetachedDirect
	origRunning := isDaemonRunning
	origElev := isElevated
	origUID := currentUserID
	origSig := signalStopEvent
	origKill := killPID
	origAlive := pidAlive
	origWait := disconnectWait
	origPoll := disconnectPoll
	origDetWait := detachedStartupWait
	origDetPoll := detachedStartupPoll
	origSchWait := schtasksStartupWait
	origSchPoll := schtasksStartupPoll

	h := &winDaemonHarness{
		fail:              make(map[string]error),
		simSchtasksStarts: true,
		simDetachedStarts: true,
	}

	home := t.TempDir()
	goos = "windows"
	userHomeDir = func() (string, error) { return home, nil }
	runService = func(name string, args ...string) ([]byte, error) {
		cmd := strings.Join(append([]string{name}, args...), " ")
		h.calls = append(h.calls, cmd)
		if err := h.fail[cmd]; err != nil {
			return []byte("fail: " + cmd), err
		}
		if strings.HasPrefix(cmd, "schtasks /Run /TN ") && h.simSchtasksStarts {
			h.simRunning = true
		}
		return nil, nil
	}
	startDetached = func(line string) error {
		h.detachedShell = append(h.detachedShell, line)
		return nil
	}
	startDetachedDirect = func(bin string, args []string, envv []string) (detachedProcess, error) {
		h.directLaunches = append(h.directLaunches, directLaunchCall{
			bin:  bin,
			args: append([]string(nil), args...),
			env:  append([]string(nil), envv...),
		})
		if h.nextProc != nil {
			p := h.nextProc
			h.nextProc = nil
			if h.simDetachedStarts && !p.exited {
				h.simRunning = true
			}
			return p, nil
		}
		if h.simDetachedStarts {
			h.simRunning = true
		}
		return &fakeDetachedProc{pid: 9001}, nil
	}
	isDaemonRunning = func(state string) bool {
		return h.simRunning || daemonRunning(state)
	}
	isElevated = func() bool { return false }
	currentUserID = func() (string, error) { return "S-1-5-21-100-200-300-1001", nil }
	signalStopEvent = func(string) bool { return false }
	disconnectWait = 50 * time.Millisecond
	disconnectPoll = 5 * time.Millisecond
	detachedStartupWait = 60 * time.Millisecond
	detachedStartupPoll = 5 * time.Millisecond
	schtasksStartupWait = 60 * time.Millisecond
	schtasksStartupPoll = 5 * time.Millisecond

	t.Cleanup(func() {
		goos = origGOOS
		userHomeDir = origHome
		runService = origRun
		startDetached = origDetach
		startDetachedDirect = origDirect
		isDaemonRunning = origRunning
		isElevated = origElev
		currentUserID = origUID
		signalStopEvent = origSig
		killPID = origKill
		pidAlive = origAlive
		disconnectWait = origWait
		disconnectPoll = origPoll
		detachedStartupWait = origDetWait
		detachedStartupPoll = origDetPoll
		schtasksStartupWait = origSchWait
		schtasksStartupPoll = origSchPoll
	})
	return h
}

func newWinTestConfig(t *testing.T, persist PersistMode, log *bytes.Buffer) Config {
	t.Helper()
	return Config{
		Server:   "tunn.sh",
		SSH:      []string{"ssh"},
		CacheDir: t.TempDir(),
		StateDir: t.TempDir(),
		DataDir:  t.TempDir(),
		Persist:  persist,
		Log:      log,
	}
}

func TestInstallDaemonWindowsModes(t *testing.T) {
	t.Run("auto elevated installs S4U BootTrigger", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		isElevated = func() bool { return true }
		var log bytes.Buffer
		cfg := newWinTestConfig(t, PersistAuto, &log)
		cacheDir := cfg.CacheDir
		res, err := InstallDaemon(cfg, filepath.Join(cacheDir, "tunn.exe"))
		if err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if res.Fallback || !res.System {
			t.Fatalf("res = %+v, want Fallback=false System=true", res)
		}
		if len(h.detachedShell) != 0 || len(h.directLaunches) != 0 {
			t.Fatalf("unexpected detached calls: shell=%v direct=%v", h.detachedShell, h.directLaunches)
		}
		xml := decodeUTF16LEFile(t, res.Path)
		for _, want := range []string{"<BootTrigger>", "<LogonType>S4U</LogonType>", "<RunLevel>HighestAvailable</RunLevel>", "--log"} {
			if !strings.Contains(xml, want) {
				t.Errorf("XML missing %q:\n%s", want, xml)
			}
		}
		if !strings.Contains(log.String(), "boot-level scheduled task") {
			t.Errorf("log missing boot-level notice: %q", log.String())
		}
		if len(h.calls) < 3 || !strings.Contains(h.calls[len(h.calls)-1], "schtasks /Run /TN tunn-node") {
			t.Errorf("unexpected schtasks calls: %v", h.calls)
		}

		st := Status(cfg)
		if st.Mode != "schtasks" || st.UnitPath != res.Path {
			t.Errorf("Status = (Mode=%q UnitPath=%q), want (schtasks, %q)", st.Mode, st.UnitPath, res.Path)
		}
		if !strings.HasSuffix(st.Binary, "tunn.exe") {
			t.Errorf("Status.Binary = %q, want suffix tunn.exe", st.Binary)
		}
	})

	t.Run("auto non-elevated installs session task with hint", func(t *testing.T) {
		_ = stubWindowsDaemonSeams(t)
		isElevated = func() bool { return false }
		var log bytes.Buffer
		cfg := newWinTestConfig(t, PersistAuto, &log)
		cacheDir := cfg.CacheDir
		res, err := InstallDaemon(cfg, filepath.Join(cacheDir, "tunn.exe"))
		if err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if res.Fallback || res.System {
			t.Fatalf("res = %+v, want Fallback=false System=false", res)
		}
		xml := decodeUTF16LEFile(t, res.Path)
		for _, want := range []string{"<LogonTrigger>", "<LogonType>InteractiveToken</LogonType>", "<RunLevel>LeastPrivilege</RunLevel>"} {
			if !strings.Contains(xml, want) {
				t.Errorf("XML missing %q:\n%s", want, xml)
			}
		}
		if !strings.Contains(log.String(), "--system") {
			t.Errorf("expected elevation hint mentioning --system, got %q", log.String())
		}
	})

	t.Run("system non-elevated errors without downgrade", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		isElevated = func() bool { return false }
		cfg := newWinTestConfig(t, PersistSystem, &bytes.Buffer{})
		_, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err == nil || !strings.Contains(err.Error(), "Administrator") {
			t.Fatalf("err = %v, want actionable Administrator error", err)
		}
		if len(h.calls) != 0 || len(h.detachedShell) != 0 || len(h.directLaunches) != 0 {
			t.Fatalf("should not invoke schtasks or detached on non-elevated --system: calls=%v shell=%v direct=%v", h.calls, h.detachedShell, h.directLaunches)
		}
	})

	t.Run("session elevated forces InteractiveToken without hint", func(t *testing.T) {
		_ = stubWindowsDaemonSeams(t)
		isElevated = func() bool { return true }
		var log bytes.Buffer
		cfg := newWinTestConfig(t, PersistSession, &log)
		res, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if res.System {
			t.Fatalf("PersistSession produced System=true")
		}
		xml := decodeUTF16LEFile(t, res.Path)
		if !strings.Contains(xml, "<LogonType>InteractiveToken</LogonType>") || strings.Contains(xml, "<BootTrigger>") {
			t.Errorf("unexpected XML for --session:\n%s", xml)
		}
		if strings.Contains(log.String(), "--system") {
			t.Errorf("explicit --session should not print auto-mode hint: %q", log.String())
		}
	})

	t.Run("schtasks unreachable falls back to direct detached in auto mode", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		h.fail["schtasks /?"] = errors.New("not found")
		var log bytes.Buffer
		stateDir := t.TempDir()
		cfg := Config{
			Server:   "tunn.sh",
			SSH:      []string{"ssh"},
			CacheDir: t.TempDir(),
			StateDir: stateDir,
			DataDir:  t.TempDir(),
			Persist:  PersistAuto,
			Log:      &log,
		}
		res, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if !res.Fallback {
			t.Fatalf("expected Fallback=true, got %+v", res)
		}
		if len(h.detachedShell) != 0 {
			t.Fatalf("Windows detached fallback must not invoke PowerShell/shell wrapper: %v", h.detachedShell)
		}
		if len(h.directLaunches) != 1 {
			t.Fatalf("directLaunches = %d, want 1", len(h.directLaunches))
		}
		dl := h.directLaunches[0]
		wantArgs := []string{"_daemon", "--relay", "tunn.sh", "--log", daemonLogPath(stateDir)}
		if dl.bin != `C:\tunn.exe` || !slices.Equal(dl.args, wantArgs) {
			t.Fatalf("direct launch = (%q, %v), want (%q, %v)", dl.bin, dl.args, `C:\tunn.exe`, wantArgs)
		}
		if !strings.Contains(log.String(), "using a background node") {
			t.Errorf("log missing fallback notice: %q", log.String())
		}
	})

	t.Run("schtasks Create policy failure falls back in auto mode and errors in system mode", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		stateDir := t.TempDir()
		xmlPath := usersvc.TaskXMLPath(stateDir, windowsTaskName)
		h.fail["schtasks /Create /TN tunn-node /XML "+xmlPath+" /F"] = os.ErrPermission
		cfg := Config{
			Server:   "tunn.sh",
			SSH:      []string{"ssh"},
			CacheDir: t.TempDir(),
			StateDir: stateDir,
			DataDir:  t.TempDir(),
			Persist:  PersistAuto,
			Log:      &bytes.Buffer{},
		}
		res, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err != nil || !res.Fallback {
			t.Fatalf("auto fallback: res=%+v err=%v", res, err)
		}
		if len(h.directLaunches) != 1 {
			t.Fatalf("expected 1 direct detached call, got %v", h.directLaunches)
		}
		if usersvc.FileExists(xmlPath) {
			t.Errorf("failed schtasks install left stale XML at %s", xmlPath)
		}

		// With --system and elevated, the same /Create failure must return an error.
		isElevated = func() bool { return true }
		cfg.Persist = PersistSystem
		if _, err := InstallDaemon(cfg, `C:\tunn.exe`); err == nil {
			t.Fatal("expected error when --system schtasks /Create fails")
		}
	})
}

func TestInstallDaemonWindowsSession0Fallback(t *testing.T) {
	t.Run("non-elevated auto cleans up task and falls back to detached", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		h.simSchtasksStarts = false // schtasks /Run exits 0, but daemon never starts (Session-0)
		isElevated = func() bool { return false }

		var log bytes.Buffer
		cfg := newWinTestConfig(t, PersistAuto, &log)
		xmlPath := usersvc.TaskXMLPath(cfg.StateDir, windowsTaskName)

		res, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err != nil {
			t.Fatalf("InstallDaemon: %v", err)
		}
		if !res.Fallback {
			t.Fatalf("expected Fallback=true on Session-0 non-starting task, got %+v", res)
		}
		if res.FallbackReason == "" {
			t.Errorf("expected non-empty FallbackReason on Session-0 fallback")
		}
		if usersvc.FileExists(xmlPath) {
			t.Errorf("non-starting task XML was not removed: %s", xmlPath)
		}
		joined := strings.Join(h.calls, "\n")
		if !strings.Contains(joined, "schtasks /Delete /TN tunn-node /F") {
			t.Errorf("expected scheduled task deletion, calls:\n%s", joined)
		}
		if len(h.directLaunches) != 1 {
			t.Fatalf("expected 1 direct detached fallback launch, got %d", len(h.directLaunches))
		}
		if !strings.Contains(log.String(), "did not start") {
			t.Errorf("expected clear warning in log, got %q", log.String())
		}
	})

	t.Run("elevated session warns with --system and falls back to detached", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		h.simSchtasksStarts = false
		isElevated = func() bool { return true }

		var log bytes.Buffer
		cfg := newWinTestConfig(t, PersistSession, &log)
		res, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err != nil || !res.Fallback {
			t.Fatalf("InstallDaemon: res=%+v err=%v, want Fallback=true", res, err)
		}
		if !strings.Contains(log.String(), "--system") {
			t.Errorf("elevated Session-0 fallback warning should mention --system, got %q", log.String())
		}
		if len(h.directLaunches) != 1 {
			t.Fatalf("expected 1 direct detached fallback launch, got %d", len(h.directLaunches))
		}
	})

	t.Run("elevated system does not silently downgrade when task fails to start", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		h.simSchtasksStarts = false
		isElevated = func() bool { return true }

		cfg := newWinTestConfig(t, PersistSystem, &bytes.Buffer{})
		if _, err := InstallDaemon(cfg, `C:\tunn.exe`); err == nil {
			t.Fatal("expected error when --system scheduled task fails to start")
		}
		if len(h.directLaunches) != 0 {
			t.Fatalf("--system must not silently fall back to detached, got %v", h.directLaunches)
		}
	})
}

func TestInstallDaemonWindowsDirectDetachedBehavior(t *testing.T) {
	t.Run("reconciles TUNN_DIRECT_PORT in spawned env", func(t *testing.T) {
		t.Setenv("TUNN_DIRECT_PORT", "9999")
		h := stubWindowsDaemonSeams(t)
		h.fail["schtasks /?"] = errors.New("unavailable")

		cfg := newWinTestConfig(t, PersistAuto, &bytes.Buffer{})
		cfg.DirectPort = 31234
		if _, err := InstallDaemon(cfg, `C:\tunn.exe`); err != nil {
			t.Fatalf("InstallDaemon(DirectPort=31234): %v", err)
		}
		if len(h.directLaunches) != 1 || !slices.Contains(h.directLaunches[0].env, "TUNN_DIRECT_PORT=31234") {
			t.Fatalf("expected TUNN_DIRECT_PORT=31234 in env, got %v", h.directLaunches)
		}

		// DirectPort=0 must strip inherited TUNN_DIRECT_PORT.
		h.directLaunches = nil
		h.simRunning = false
		cfg2 := newWinTestConfig(t, PersistAuto, &bytes.Buffer{})
		cfg2.DirectPort = 0
		if _, err := InstallDaemon(cfg2, `C:\tunn.exe`); err != nil {
			t.Fatalf("InstallDaemon(DirectPort=0): %v", err)
		}
		for _, kv := range h.directLaunches[0].env {
			if k, _, _ := strings.Cut(kv, "="); strings.EqualFold(k, "TUNN_DIRECT_PORT") {
				t.Fatalf("DirectPort=0 should strip TUNN_DIRECT_PORT, found %q", kv)
			}
		}
	})

	t.Run("immediate exit returns error instead of false success", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		h.fail["schtasks /?"] = errors.New("unavailable")
		h.simDetachedStarts = false
		h.nextProc = &fakeDetachedProc{pid: 7777, exited: true, exitErr: errors.New("exit status 1")}

		cfg := newWinTestConfig(t, PersistAuto, &bytes.Buffer{})
		_, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err == nil || !strings.Contains(err.Error(), "exited immediately") {
			t.Fatalf("err = %v, want immediate exit error", err)
		}
	})

	t.Run("timeout without daemonRunning returns error", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		h.fail["schtasks /?"] = errors.New("unavailable")
		h.simDetachedStarts = false

		cfg := newWinTestConfig(t, PersistAuto, &bytes.Buffer{})
		_, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err == nil || !strings.Contains(err.Error(), "did not become ready") {
			t.Fatalf("err = %v, want startup timeout error", err)
		}
	})

	t.Run("stale daemon.pid without flock is never signaled or killed", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		h.fail["schtasks /?"] = errors.New("unavailable")

		cfg := newWinTestConfig(t, PersistAuto, &bytes.Buffer{})
		if err := os.WriteFile(pidFilePath(cfg.StateDir), []byte("4242\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		pidAlive = func(pid int) bool { return pid == 4242 }
		signaled := false
		signalStopEvent = func(string) bool { signaled = true; return true }
		killed := false
		killPID = func(int, string) error { killed = true; return nil }

		res, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err != nil || !res.Fallback {
			t.Fatalf("InstallDaemon: res=%+v err=%v", res, err)
		}
		if signaled || killed {
			t.Fatalf("stale PID without flock must never be signaled/killed: signaled=%v killed=%v", signaled, killed)
		}
	})

	t.Run("live detached daemon replaced via stop event before killPID", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		h.fail["schtasks /?"] = errors.New("unavailable")

		cfg := newWinTestConfig(t, PersistAuto, &bytes.Buffer{})
		lock, err := lockDaemon(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.release()
		// Overwrite pid file with a distinct simulated daemon PID while lock is held.
		if err := lock.g.File().Truncate(0); err != nil {
			t.Fatal(err)
		}
		if _, err := lock.g.File().WriteAt([]byte("4242\n"), 0); err != nil {
			t.Fatal(err)
		}
		alive := true
		pidAlive = func(pid int) bool { return pid == 4242 && alive }
		signaled := false
		signalStopEvent = func(dir string) bool {
			if dir == cfg.StateDir {
				signaled = true
				alive = false
				lock.release()
				return true
			}
			return false
		}
		killed := false
		killPID = func(int, string) error { killed = true; return nil }

		var log bytes.Buffer
		cfg.Log = &log
		res, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err != nil || !res.Fallback {
			t.Fatalf("InstallDaemon: res=%+v err=%v", res, err)
		}
		if !signaled {
			t.Error("expected signalStopEvent to be called for live detached daemon")
		}
		if killed {
			t.Error("killPID should not be called when graceful stop event succeeded")
		}
	})
}

func TestDisconnectWindowsGracefulStopAndFallback(t *testing.T) {
	t.Run("graceful stop event avoids killPID", func(t *testing.T) {
		_ = stubWindowsDaemonSeams(t)
		stateDir := t.TempDir()
		lock, err := lockDaemon(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.release()

		alive := true
		signaled := false
		killed := false
		pidAlive = func(int) bool { return alive }
		signalStopEvent = func(dir string) bool {
			if dir == stateDir {
				signaled = true
				alive = false
				lock.release()
				return true
			}
			return false
		}
		killPID = func(int, string) error {
			killed = true
			return nil
		}

		actions, err := Disconnect(Config{StateDir: stateDir})
		if err != nil {
			t.Fatalf("Disconnect: %v", err)
		}
		if !signaled {
			t.Error("expected signalStopEvent to be called")
		}
		if killed {
			t.Error("killPID should not be called when graceful stop succeeded")
		}
		if len(actions) == 0 || !strings.Contains(actions[0], "stopped the node daemon") {
			t.Errorf("actions = %v, want stopped daemon action", actions)
		}
	})

	t.Run("graceful stop timeout falls back to killPID with expected binary", func(t *testing.T) {
		_ = stubWindowsDaemonSeams(t)
		stateDir := t.TempDir()
		cacheDir := t.TempDir()
		lock, err := lockDaemon(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.release()

		alive := true
		var killedBin string
		pidAlive = func(int) bool { return alive }
		signalStopEvent = func(string) bool { return true }
		killPID = func(_ int, expectedBin string) error {
			killedBin = expectedBin
			alive = false
			return nil
		}

		if _, err := Disconnect(Config{StateDir: stateDir, CacheDir: cacheDir}); err != nil {
			t.Fatalf("Disconnect: %v", err)
		}
		wantBin := filepath.Join(cacheDir, "tunn.exe")
		if killedBin != wantBin {
			t.Errorf("killPID expectedBin = %q, want %q", killedBin, wantBin)
		}
	})
}

func TestRefreshInstallWindowsPreservesSystemMode(t *testing.T) {
	h := stubWindowsDaemonSeams(t)
	stateDir := t.TempDir()
	cacheDir := t.TempDir()
	cfg := Config{
		Server:   "tunn.sh",
		SSH:      []string{"ssh"},
		CacheDir: cacheDir,
		StateDir: stateDir,
		DataDir:  t.TempDir(),
		Log:      &bytes.Buffer{},
	}
	// Seed an old system-level task XML on disk.
	oldSpec := windowsDaemonSpec(daemonSpec(cfg, filepath.Join(cacheDir, "tunn-old.exe")), true)
	xmlPath := usersvc.TaskXMLPath(stateDir, windowsTaskName)
	if err := os.WriteFile(xmlPath, usersvc.RenderSchtasksXML(oldSpec, "S-1-5-21-100-200-300-1001"), 0o644); err != nil {
		t.Fatal(err)
	}

	refreshInstall(cfg, daemonSpec(cfg, filepath.Join(cacheDir, "tunn.exe")))
	xml := decodeUTF16LEFile(t, xmlPath)
	if !strings.Contains(xml, "<BootTrigger>") || !strings.Contains(xml, "<LogonType>S4U</LogonType>") {
		t.Errorf("refreshInstall lost S4U/BootTrigger mode:\n%s", xml)
	}
	if !strings.Contains(xml, "tunn.exe") {
		t.Errorf("refreshInstall did not update binary path:\n%s", xml)
	}
	if len(h.calls) != 1 || !strings.HasPrefix(h.calls[0], "schtasks /Create /TN tunn-node") {
		t.Errorf("unexpected refreshInstall calls: %v", h.calls)
	}
}

func TestStopEventName(t *testing.T) {
	t.Parallel()
	a := stopEventName(`C:\Users\Alice\.local\state\tunn.sh`)
	b := stopEventName(`c:\users\alice\.local\state\tunn.sh`)
	c := stopEventName(`C:\Users\Bob\.local\state\tunn.sh`)
	if !strings.HasPrefix(a, `Local\tunn-node-stop-`) {
		t.Fatalf("unexpected prefix: %q", a)
	}
	if a != b {
		t.Errorf("expected case-insensitive match: %q != %q", a, b)
	}
	if a == c {
		t.Errorf("distinct state dirs collided: %q", a)
	}
}

func TestInstallDaemonWindowsForceRestartUnchangedTask(t *testing.T) {
	h := stubWindowsDaemonSeams(t)
	var log bytes.Buffer
	cfg := newWinTestConfig(t, PersistSession, &log)
	bin := filepath.Join(cfg.CacheDir, "tunn.exe")

	// First install writes the task XML and runs schtasks.
	if _, err := InstallDaemon(cfg, bin); err != nil {
		t.Fatalf("initial InstallDaemon: %v", err)
	}
	h.calls = nil
	log.Reset()

	// Re-install with ForceRestart=false leaves unchanged XML alone.
	if _, err := InstallDaemon(cfg, bin); err != nil {
		t.Fatalf("unchanged InstallDaemon: %v", err)
	}
	if !strings.Contains(log.String(), "unit unchanged") {
		t.Fatalf("expected unchanged log, got %q", log.String())
	}
	for _, c := range h.calls {
		if strings.Contains(c, "/Run") || strings.Contains(c, "/Create") {
			t.Fatalf("unchanged install should not recreate/run task: %v", h.calls)
		}
	}

	// Re-install with ForceRestart=true restarts even with identical XML.
	h.calls = nil
	log.Reset()
	cfg.ForceRestart = true
	if _, err := InstallDaemon(cfg, bin); err != nil {
		t.Fatalf("ForceRestart InstallDaemon: %v", err)
	}
	if strings.Contains(log.String(), "unit unchanged") {
		t.Fatalf("ForceRestart must not skip unchanged task: %q", log.String())
	}
	joined := strings.Join(h.calls, "\n")
	for _, want := range []string{"schtasks /End /TN tunn-node", "schtasks /Create /TN tunn-node", "schtasks /Run /TN tunn-node"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ForceRestart calls missing %q:\n%s", want, joined)
		}
	}
}

func TestInstallDaemonWindowsEnsureRunningUnchangedTask(t *testing.T) {
	t.Run("stopped_task_recreates_and_runs_synchronously", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		var log bytes.Buffer
		cfg := newWinTestConfig(t, PersistSession, &log)
		bin := filepath.Join(cfg.CacheDir, "tunn.exe")

		if _, err := InstallDaemon(cfg, bin); err != nil {
			t.Fatalf("initial InstallDaemon: %v", err)
		}
		h.calls = nil
		h.simRunning = false
		log.Reset()

		cfg.EnsureRunning = true
		res, err := InstallDaemon(cfg, bin)
		if err != nil {
			t.Fatalf("EnsureRunning InstallDaemon: %v", err)
		}
		if res.Fallback {
			t.Fatalf("expected schtasks start without fallback, got %+v", res)
		}
		if !h.simRunning {
			t.Fatal("expected schtasks /Run to start stopped daemon")
		}
		if strings.Contains(log.String(), "unit unchanged") {
			t.Fatalf("EnsureRunning must not skip unchanged task: %q", log.String())
		}
		if strings.Contains(log.String(), "about to restart") {
			t.Fatalf("stopped EnsureRunning must not warn about session drop: %q", log.String())
		}
		joined := strings.Join(h.calls, "\n")
		for _, want := range []string{"schtasks /Create /TN tunn-node", "schtasks /Run /TN tunn-node"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("EnsureRunning calls missing %q:\n%s", want, joined)
			}
		}
	})

	t.Run("stopped_task_session0_preserves_detached_fallback", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		var log bytes.Buffer
		cfg := newWinTestConfig(t, PersistAuto, &log)
		bin := filepath.Join(cfg.CacheDir, "tunn.exe")

		if _, err := InstallDaemon(cfg, bin); err != nil {
			t.Fatalf("initial InstallDaemon: %v", err)
		}
		h.calls = nil
		h.directLaunches = nil
		h.simRunning = false
		h.simSchtasksStarts = false
		log.Reset()

		cfg.EnsureRunning = true
		res, err := InstallDaemon(cfg, bin)
		if err != nil {
			t.Fatalf("EnsureRunning Session-0 InstallDaemon: %v", err)
		}
		if !res.Fallback {
			t.Fatalf("expected Fallback=true when stopped task fails to start in Session-0, got %+v", res)
		}
		if len(h.directLaunches) != 1 {
			t.Fatalf("expected 1 direct detached fallback launch, got %d", len(h.directLaunches))
		}
	})

	t.Run("running_task_signals_stop_event_and_restarts", func(t *testing.T) {
		h := stubWindowsDaemonSeams(t)
		var log bytes.Buffer
		cfg := newWinTestConfig(t, PersistSession, &log)
		bin := filepath.Join(cfg.CacheDir, "tunn.exe")

		if _, err := InstallDaemon(cfg, bin); err != nil {
			t.Fatalf("initial InstallDaemon: %v", err)
		}
		h.calls = nil
		h.simRunning = false
		log.Reset()

		lock, err := lockDaemon(cfg.StateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.release()
		if err := lock.g.File().Truncate(0); err != nil {
			t.Fatal(err)
		}
		if _, err := lock.g.File().WriteAt([]byte("4242\n"), 0); err != nil {
			t.Fatal(err)
		}
		alive := true
		pidAlive = func(pid int) bool { return pid == 4242 && alive }
		signaled := false
		signalStopEvent = func(dir string) bool {
			if dir == cfg.StateDir {
				signaled = true
				alive = false
				lock.release()
				return true
			}
			return false
		}

		cfg.EnsureRunning = true
		res, err := InstallDaemon(cfg, bin)
		if err != nil {
			t.Fatalf("EnsureRunning running task InstallDaemon: %v", err)
		}
		if res.Fallback {
			t.Fatalf("expected schtasks restart without fallback, got %+v", res)
		}
		if !signaled {
			t.Fatal("expected signalStopEvent to be called when daemon holds daemon.pid")
		}
		joined := strings.Join(h.calls, "\n")
		for _, want := range []string{"schtasks /End /TN tunn-node", "schtasks /Create /TN tunn-node", "schtasks /Run /TN tunn-node"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("calls missing %q:\n%s", want, joined)
			}
		}
	})
}
