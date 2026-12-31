//go:build windows

package node

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

func TestReadPIDMetaUTF8BOMAndMultiline(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Legacy single-line daemon.pid with UTF-8 BOM + CRLF (PowerShell 5.1 / Notepad).
	bomPath := filepath.Join(dir, "bom.pid")
	if err := os.WriteFile(bomPath, append([]byte{0xef, 0xbb, 0xbf}, []byte("4242\r\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readPID(bomPath); got != 4242 {
		t.Fatalf("readPID(UTF-8 BOM) = %d, want 4242", got)
	}

	// Multiline daemon.pid with UTF-8 BOM, start_time_ft, and spaced Windows exe path.
	metaPath := filepath.Join(dir, "meta.pid")
	raw := "\xef\xbb\xbf12345\r\nstart_time_ft=133800000000000000\r\nexe=C:\\Program Files\\tunn\\tunn.exe\r\n"
	if err := os.WriteFile(metaPath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	meta := readPIDMeta(metaPath)
	if meta.pid != 12345 || meta.startTimeFT != 133800000000000000 || meta.exe != `C:\Program Files\tunn\tunn.exe` {
		t.Fatalf("readPIDMeta = %+v, want pid=12345 startTimeFT=133800000000000000 exe=C:\\Program Files\\tunn\\tunn.exe", meta)
	}
	if got := readPID(metaPath); got != 12345 {
		t.Fatalf("readPID(multiline) = %d, want 12345", got)
	}
}

// TestWindowsNonCacheDisconnectCrossPathUpgradeAndSiblingTOCTOU verifies live
// on Windows:
//  1. Disconnect stops a running non-cache tools\tunn.exe daemon even when
//     CacheDir is empty and graceful stop event is unavailable (no
//     errPIDImageMismatch lockout).
//  2. installDetachedWindows cleanly replaces a running daemon from toolsA\tunn.exe
//     with a binary at toolsB\tunn.exe.
//  3. defaultKillDaemonPID refuses to kill an innocent sibling tunn.exe sharing
//     the exact same binary path when start_time_ft differs (TOCTOU PID reuse)
//     or when the daemon.pid flock is no longer held.
func TestWindowsNonCacheDisconnectCrossPathUpgradeAndSiblingTOCTOU(t *testing.T) {
	t.Run("non_cache_binary_disconnect_succeeds", func(t *testing.T) {
		origSig := signalStopEvent
		origRun := runService
		origWait := disconnectWait
		origPoll := disconnectPoll
		t.Cleanup(func() {
			signalStopEvent = origSig
			runService = origRun
			disconnectWait = origWait
			disconnectPoll = origPoll
		})
		// Force Disconnect past graceful stop event directly into stopDaemonPID.
		signalStopEvent = func(string) bool { return false }
		runService = func(string, ...string) ([]byte, error) { return nil, errors.New("schtasks disabled") }
		disconnectWait = 3 * time.Second
		disconnectPoll = 25 * time.Millisecond

		toolsDir := t.TempDir()
		emptyCache := t.TempDir()
		stateDir := t.TempDir()
		toolsBin := copyTestExeAsTunn(t, toolsDir)

		t.Setenv("TUNN_WIN_DETACHED_HELPER", "hold")
		t.Setenv("TUNN_WIN_DETACHED_STATE", stateDir)
		t.Setenv("TUNN_WIN_DETACHED_OUT", "")

		cfg := Config{
			Server:   "tunn.sh",
			SSH:      []string{"ssh"},
			CacheDir: emptyCache,
			StateDir: stateDir,
			DataDir:  t.TempDir(),
			Log:      &bytes.Buffer{},
		}
		if _, err := installDetached(cfg, toolsBin, &bytes.Buffer{}); err != nil {
			t.Fatalf("installDetached(toolsBin): %v", err)
		}
		pid := readPID(pidFilePath(stateDir))
		if pid <= 0 || !defaultPIDAlive(pid) {
			t.Fatalf("expected live non-cache daemon PID, got %d", pid)
		}
		t.Cleanup(func() { _ = defaultKillPID(pid, toolsBin) })

		meta := readPIDMeta(pidFilePath(stateDir))
		if meta.startTimeFT == 0 || !sameWinPath(meta.exe, toolsBin) {
			t.Fatalf("daemon.pid meta = %+v, want non-zero startTimeFT and exe=%q", meta, toolsBin)
		}

		actions, err := Disconnect(cfg)
		if err != nil {
			t.Fatalf("Disconnect(non-cache toolsBin, empty CacheDir) = %v, want nil (actions=%v)", err, actions)
		}
		eventually(t, 5*time.Second, "non-cache daemon to terminate", func() bool {
			return !defaultPIDAlive(pid)
		})
	})

	t.Run("cross_path_detached_upgrade_binA_to_binB", func(t *testing.T) {
		origSig := signalStopEvent
		origWait := disconnectWait
		origPoll := disconnectPoll
		t.Cleanup(func() {
			signalStopEvent = origSig
			disconnectWait = origWait
			disconnectPoll = origPoll
		})
		// Force installDetachedWindows to use stopDaemonPID (cross-session fallback).
		signalStopEvent = func(string) bool { return false }
		disconnectWait = 3 * time.Second
		disconnectPoll = 25 * time.Millisecond

		dirA := t.TempDir()
		dirB := t.TempDir()
		stateDir := t.TempDir()
		binA := copyTestExeAsTunn(t, dirA)
		binB := copyTestExeAsTunn(t, dirB)

		t.Setenv("TUNN_WIN_DETACHED_HELPER", "hold")
		t.Setenv("TUNN_WIN_DETACHED_STATE", stateDir)
		t.Setenv("TUNN_WIN_DETACHED_OUT", "")

		cfg := Config{
			Server:   "tunn.sh",
			SSH:      []string{"ssh"},
			CacheDir: dirB,
			StateDir: stateDir,
			DataDir:  t.TempDir(),
			Log:      &bytes.Buffer{},
		}
		if _, err := installDetached(cfg, binA, &bytes.Buffer{}); err != nil {
			t.Fatalf("installDetached(binA): %v", err)
		}
		pidA := readPID(pidFilePath(stateDir))
		t.Cleanup(func() { _ = defaultKillPID(pidA, binA) })

		if _, err := installDetached(cfg, binB, &bytes.Buffer{}); err != nil {
			t.Fatalf("installDetached(binB replacing binA): %v", err)
		}
		pidB := readPID(pidFilePath(stateDir))
		t.Cleanup(func() { _ = defaultKillPID(pidB, binB) })

		if pidB == 0 || pidB == pidA {
			t.Fatalf("replacement PID = %d, want new PID != %d", pidB, pidA)
		}
		eventually(t, 5*time.Second, "old binA daemon to exit", func() bool {
			return !defaultPIDAlive(pidA)
		})
		if !defaultPIDAlive(pidB) {
			t.Fatalf("new binB daemon (pid %d) is not alive", pidB)
		}
		metaB := readPIDMeta(pidFilePath(stateDir))
		if !sameWinPath(metaB.exe, binB) {
			t.Errorf("new daemon.pid exe = %q, want %q", metaB.exe, binB)
		}
	})

	t.Run("sibling_same_image_refused_on_start_time_or_unlocked_toctou", func(t *testing.T) {
		toolsDir := t.TempDir()
		siblingState := t.TempDir()
		targetState := t.TempDir()
		tunnBin := copyTestExeAsTunn(t, toolsDir)

		t.Setenv("TUNN_WIN_DETACHED_HELPER", "hold")
		t.Setenv("TUNN_WIN_DETACHED_STATE", siblingState)
		t.Setenv("TUNN_WIN_DETACHED_OUT", "")

		sibCfg := Config{
			Server:   "tunn.sh",
			SSH:      []string{"ssh"},
			CacheDir: toolsDir,
			StateDir: siblingState,
			DataDir:  t.TempDir(),
			Log:      &bytes.Buffer{},
		}
		if _, err := installDetached(sibCfg, tunnBin, &bytes.Buffer{}); err != nil {
			t.Fatalf("start sibling tunn.exe: %v", err)
		}
		sibMeta := readPIDMeta(pidFilePath(siblingState))
		if sibMeta.pid <= 0 || sibMeta.startTimeFT == 0 {
			t.Fatalf("unexpected sibling meta: %+v", sibMeta)
		}
		t.Cleanup(func() {
			_ = defaultKillPID(sibMeta.pid, tunnBin)
			eventually(t, 5*time.Second, "sibling to exit", func() bool {
				return !defaultPIDAlive(sibMeta.pid)
			})
		})

		// 1. Mismatched start_time_ft refuses even with identical image path & held lock.
		wrongTimeMeta := pidMeta{
			pid:         sibMeta.pid,
			startTimeFT: sibMeta.startTimeFT - 1000,
			exe:         tunnBin,
		}
		err := defaultKillDaemonPID(siblingState, wrongTimeMeta, tunnBin)
		if !errors.Is(err, errPIDStartTimeMismatch) {
			t.Fatalf("defaultKillDaemonPID(wrong start_time_ft) = %v, want errPIDStartTimeMismatch", err)
		}
		if !defaultPIDAlive(sibMeta.pid) {
			t.Fatal("innocent sibling tunn.exe was killed despite start_time_ft mismatch")
		}

		// 2. Legacy single-line daemon.pid (startTimeFT == 0) in targetState without
		// a held flock refuses to kill sibling tunn.exe via errPIDLockNotHeld.
		if err := os.WriteFile(pidFilePath(targetState), []byte(strconv.Itoa(sibMeta.pid)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		legacyMeta := pidMeta{pid: sibMeta.pid}
		err = defaultKillDaemonPID(targetState, legacyMeta, tunnBin)
		if !errors.Is(err, errPIDLockNotHeld) {
			t.Fatalf("defaultKillDaemonPID(unlocked legacy daemon.pid) = %v, want errPIDLockNotHeld", err)
		}
		if !defaultPIDAlive(sibMeta.pid) {
			t.Fatal("innocent sibling tunn.exe was killed despite unlocked daemon.pid")
		}
	})
}
