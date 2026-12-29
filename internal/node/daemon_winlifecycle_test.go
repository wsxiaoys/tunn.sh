package node

import (
	"bytes"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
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

func stubWindowsDaemonSeams(t *testing.T) (calls *[]string, detached *[]string, failMap map[string]error) {
	t.Helper()
	origGOOS := goos
	origHome := userHomeDir
	origRun := runService
	origDetach := startDetached
	origElev := isElevated
	origUID := currentUserID
	origSig := signalStopEvent
	origKill := killPID
	origAlive := pidAlive
	origWait := disconnectWait
	origPoll := disconnectPoll

	var c []string
	var d []string
	fail := make(map[string]error)

	home := t.TempDir()
	goos = "windows"
	userHomeDir = func() (string, error) { return home, nil }
	runService = func(name string, args ...string) ([]byte, error) {
		cmd := strings.Join(append([]string{name}, args...), " ")
		c = append(c, cmd)
		if err := fail[cmd]; err != nil {
			return []byte("fail: " + cmd), err
		}
		return nil, nil
	}
	startDetached = func(line string) error {
		d = append(d, line)
		return nil
	}
	isElevated = func() bool { return false }
	currentUserID = func() (string, error) { return "S-1-5-21-100-200-300-1001", nil }
	signalStopEvent = func(string) bool { return false }
	disconnectWait = 50 * time.Millisecond
	disconnectPoll = 5 * time.Millisecond

	t.Cleanup(func() {
		goos = origGOOS
		userHomeDir = origHome
		runService = origRun
		startDetached = origDetach
		isElevated = origElev
		currentUserID = origUID
		signalStopEvent = origSig
		killPID = origKill
		pidAlive = origAlive
		disconnectWait = origWait
		disconnectPoll = origPoll
	})
	return &c, &d, fail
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
		calls, detached, _ := stubWindowsDaemonSeams(t)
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
		if len(*detached) != 0 {
			t.Fatalf("unexpected detached calls: %v", *detached)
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
		if len(*calls) < 3 || !strings.Contains((*calls)[len(*calls)-1], "schtasks /Run /TN tunn-node") {
			t.Errorf("unexpected schtasks calls: %v", *calls)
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
		_, _, _ = stubWindowsDaemonSeams(t)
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
		calls, detached, _ := stubWindowsDaemonSeams(t)
		isElevated = func() bool { return false }
		cfg := newWinTestConfig(t, PersistSystem, &bytes.Buffer{})
		_, err := InstallDaemon(cfg, `C:\tunn.exe`)
		if err == nil || !strings.Contains(err.Error(), "Administrator") {
			t.Fatalf("err = %v, want actionable Administrator error", err)
		}
		if len(*calls) != 0 || len(*detached) != 0 {
			t.Fatalf("should not invoke schtasks or detached on non-elevated --system: calls=%v detached=%v", *calls, *detached)
		}
	})

	t.Run("session elevated forces InteractiveToken without hint", func(t *testing.T) {
		_, _, _ = stubWindowsDaemonSeams(t)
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

	t.Run("schtasks unreachable falls back to detached in auto mode", func(t *testing.T) {
		_, detached, fail := stubWindowsDaemonSeams(t)
		fail["schtasks /?"] = errors.New("not found")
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
		if len(*detached) != 1 || !strings.Contains((*detached)[0], "'_daemon'") || !strings.Contains((*detached)[0], "'--log'") {
			t.Fatalf("detached = %v, want PowerShell _daemon --log command", *detached)
		}
		if !strings.Contains(log.String(), "using a background node") {
			t.Errorf("log missing fallback notice: %q", log.String())
		}
	})

	t.Run("schtasks Create policy failure falls back in auto mode and errors in system mode", func(t *testing.T) {
		_, detached, fail := stubWindowsDaemonSeams(t)
		stateDir := t.TempDir()
		xmlPath := usersvc.TaskXMLPath(stateDir, windowsTaskName)
		fail["schtasks /Create /TN tunn-node /XML "+xmlPath+" /F"] = os.ErrPermission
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
		if len(*detached) != 1 {
			t.Fatalf("expected 1 detached call, got %v", *detached)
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

func TestDisconnectWindowsGracefulStopAndFallback(t *testing.T) {
	t.Run("graceful stop event avoids killPID", func(t *testing.T) {
		_, _, _ = stubWindowsDaemonSeams(t)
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
		killPID = func(int) error {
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

	t.Run("graceful stop timeout falls back to killPID", func(t *testing.T) {
		_, _, _ = stubWindowsDaemonSeams(t)
		stateDir := t.TempDir()
		lock, err := lockDaemon(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.release()

		alive := true
		killed := false
		pidAlive = func(int) bool { return alive }
		signalStopEvent = func(string) bool { return true }
		killPID = func(int) error {
			killed = true
			alive = false
			return nil
		}

		if _, err := Disconnect(Config{StateDir: stateDir}); err != nil {
			t.Fatalf("Disconnect: %v", err)
		}
		if !killed {
			t.Error("expected killPID fallback after graceful stop timeout")
		}
	})
}

func TestRefreshInstallWindowsPreservesSystemMode(t *testing.T) {
	calls, _, _ := stubWindowsDaemonSeams(t)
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
	if len(*calls) != 1 || !strings.HasPrefix((*calls)[0], "schtasks /Create /TN tunn-node") {
		t.Errorf("unexpected refreshInstall calls: %v", *calls)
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
	calls, _, _ := stubWindowsDaemonSeams(t)
	var log bytes.Buffer
	cfg := newWinTestConfig(t, PersistSession, &log)
	bin := filepath.Join(cfg.CacheDir, "tunn.exe")

	// First install writes the task XML and runs schtasks.
	if _, err := InstallDaemon(cfg, bin); err != nil {
		t.Fatalf("initial InstallDaemon: %v", err)
	}
	*calls = nil
	log.Reset()

	// Re-install with ForceRestart=false leaves unchanged XML alone.
	if _, err := InstallDaemon(cfg, bin); err != nil {
		t.Fatalf("unchanged InstallDaemon: %v", err)
	}
	if !strings.Contains(log.String(), "unit unchanged") {
		t.Fatalf("expected unchanged log, got %q", log.String())
	}
	for _, c := range *calls {
		if strings.Contains(c, "/Run") || strings.Contains(c, "/Create") {
			t.Fatalf("unchanged install should not recreate/run task: %v", *calls)
		}
	}

	// Re-install with ForceRestart=true restarts even with identical XML.
	*calls = nil
	log.Reset()
	cfg.ForceRestart = true
	if _, err := InstallDaemon(cfg, bin); err != nil {
		t.Fatalf("ForceRestart InstallDaemon: %v", err)
	}
	if strings.Contains(log.String(), "unit unchanged") {
		t.Fatalf("ForceRestart must not skip unchanged task: %q", log.String())
	}
	joined := strings.Join(*calls, "\n")
	for _, want := range []string{"schtasks /End /TN tunn-node", "schtasks /Create /TN tunn-node", "schtasks /Run /TN tunn-node"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("ForceRestart calls missing %q:\n%s", want, joined)
		}
	}
}
