package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/x/link/dial"
)

func TestRollingDebugLogEnableDisable(t *testing.T) {
	t.Cleanup(func() { dial.SetDebug(false) })

	dir := t.TempDir()
	l := newRollingDebugLog(defaultDebugLogMaxBytes, defaultDebugLogMaxFiles)
	fixed := time.Date(2026, 12, 12, 9, 8, 7, 123_000_000, time.UTC)
	l.now = func() time.Time { return fixed }

	w := l.writerFor("gpu.tunn")

	// Disabled initially: no file created, no writes.
	if _, err := w.Write([]byte("tunn.sh: ignored while disabled\n")); err != nil {
		t.Fatalf("Write disabled: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "debug.log")); !os.IsNotExist(err) {
		t.Fatalf("expected debug.log not to exist while disabled, stat err=%v", err)
	}

	// Enable: sets dial.DebugEnabled() and starts capturing immediately on existing writer.
	if err := l.configure(dir, true); err != nil {
		t.Fatalf("configure(true): %v", err)
	}
	if !dial.DebugEnabled() {
		t.Fatal("dial.DebugEnabled() = false after configure(true)")
	}

	if _, err := w.Write([]byte("tunn.sh: race started\n\n  plain line  \n")); err != nil {
		t.Fatalf("Write enabled: %v", err)
	}

	// Disable: closes file handle without deleting the file, stops further writes.
	if err := l.configure(dir, false); err != nil {
		t.Fatalf("configure(false): %v", err)
	}
	if dial.DebugEnabled() {
		t.Fatal("dial.DebugEnabled() = true after configure(false)")
	}
	if _, err := w.Write([]byte("tunn.sh: ignored after disable\n")); err != nil {
		t.Fatalf("Write after disable: %v", err)
	}

	gotBytes, err := os.ReadFile(filepath.Join(dir, "debug.log"))
	if err != nil {
		t.Fatalf("ReadFile debug.log: %v", err)
	}
	want := "09:08:07.123 [gpu.tunn] race started\n09:08:07.123 [gpu.tunn] plain line\n"
	if string(gotBytes) != want {
		t.Fatalf("debug.log mismatch:\ngot:\n%q\nwant:\n%q", string(gotBytes), want)
	}
}

func TestRollingDebugLogRotation(t *testing.T) {
	t.Cleanup(func() { dial.SetDebug(false) })

	dir := t.TempDir()
	// Each formatted line is: "12:00:00.000 [n] line-X\n" = 24 bytes.
	// Set maxBytes = 40 so every second line triggers rotation (1 line per file).
	l := newRollingDebugLog(40, 3)
	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return fixed }

	if err := l.configure(dir, true); err != nil {
		t.Fatalf("configure: %v", err)
	}
	t.Cleanup(func() { _ = l.configure(dir, false) })

	for i := 1; i <= 4; i++ {
		l.writeLine("n", fmt.Sprintf("line-%d", i))
	}

	// With maxFiles = 3 and 4 lines (each rotating):
	// line-1 should be dropped; debug.log = line-4, debug.1.log = line-3, debug.2.log = line-2.
	wantFiles := map[string]string{
		"debug.log":   "12:00:00.000 [n] line-4\n",
		"debug.1.log": "12:00:00.000 [n] line-3\n",
		"debug.2.log": "12:00:00.000 [n] line-2\n",
	}
	for name, want := range wantFiles {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("ReadFile(%s): %v", name, err)
		}
		if string(got) != want {
			t.Errorf("%s = %q, want %q", name, string(got), want)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "debug.3.log")); !os.IsNotExist(err) {
		t.Errorf("debug.3.log should not exist, stat err=%v", err)
	}
}

func TestRollingDebugLogClear(t *testing.T) {
	t.Cleanup(func() { dial.SetDebug(false) })

	dir := t.TempDir()
	l := newRollingDebugLog(40, 3)
	fixed := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	l.now = func() time.Time { return fixed }

	if err := l.configure(dir, true); err != nil {
		t.Fatalf("configure: %v", err)
	}
	t.Cleanup(func() { _ = l.configure(dir, false) })

	for i := 1; i <= 3; i++ {
		l.writeLine("n", fmt.Sprintf("line-%d", i))
	}

	// Clear while enabled: rotated files removed, fresh debug.log reopened for subsequent writes.
	if err := l.clear(); err != nil {
		t.Fatalf("clear while enabled: %v", err)
	}
	for _, rotated := range []string{"debug.1.log", "debug.2.log"} {
		if _, err := os.Stat(filepath.Join(dir, rotated)); !os.IsNotExist(err) {
			t.Errorf("%s still exists after clear: err=%v", rotated, err)
		}
	}

	l.writeLine("n", "after-clear")
	got, err := os.ReadFile(filepath.Join(dir, "debug.log"))
	if err != nil {
		t.Fatalf("ReadFile debug.log after clear: %v", err)
	}
	want := "12:00:00.000 [n] after-clear\n"
	if string(got) != want {
		t.Fatalf("debug.log after clear = %q, want %q", string(got), want)
	}

	// Disable and clear: removes debug.log using remembered dir, does not recreate it.
	if err := l.configure(dir, false); err != nil {
		t.Fatalf("configure(false): %v", err)
	}
	if err := l.clear(); err != nil {
		t.Fatalf("clear while disabled: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "debug.log")); !os.IsNotExist(err) {
		t.Errorf("debug.log still exists after clear while disabled: err=%v", err)
	}
}

func TestRollingDebugLogConcurrent(t *testing.T) {
	t.Cleanup(func() { dial.SetDebug(false) })

	dir := t.TempDir()
	l := newRollingDebugLog(2048, 3)
	if err := l.configure(dir, true); err != nil {
		t.Fatalf("configure: %v", err)
	}
	t.Cleanup(func() { _ = l.configure(dir, false) })

	targets := []string{"alpha.tunn", "beta.tunn", "gamma.tunn", "delta.tunn"}
	var wg sync.WaitGroup
	for _, tgt := range targets {
		wg.Add(1)
		go func(target string) {
			defer wg.Done()
			w := l.writerFor(target)
			for i := 0; i < 50; i++ {
				_, _ = fmt.Fprintf(w, "tunn.sh: event %d\n", i)
			}
		}(tgt)
	}
	wg.Wait()

	data, err := os.ReadFile(filepath.Join(dir, "debug.log"))
	if err != nil {
		t.Fatalf("ReadFile debug.log: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("expected non-empty debug.log after concurrent writes")
	}
}

func TestDebugLogJSONAPI(t *testing.T) {
	t.Cleanup(func() {
		_ = appDebugLog.configure("", false)
		dial.SetDebug(false)
	})

	// Enabling with empty dir returns {"error":...}.
	var errResp map[string]any
	if err := json.Unmarshal([]byte(debugLogConfigure("", true)), &errResp); err != nil {
		t.Fatalf("unmarshal error response: %v", err)
	}
	if msg, _ := errResp["error"].(string); !strings.Contains(msg, "directory") {
		t.Fatalf("expected directory error, got %v", errResp)
	}

	dir := t.TempDir()
	var okResp map[string]any
	if err := json.Unmarshal([]byte(debugLogConfigure(dir, true)), &okResp); err != nil {
		t.Fatalf("unmarshal configure ok: %v", err)
	}
	if ok, _ := okResp["ok"].(bool); !ok {
		t.Fatalf("debugLogConfigure(dir, true) = %v, want ok:true", okResp)
	}

	w := appDebugLog.writerFor("api.tunn")
	_, _ = w.Write([]byte("tunn.sh: hello api\n"))

	var clearResp map[string]any
	if err := json.Unmarshal([]byte(debugLogClear()), &clearResp); err != nil {
		t.Fatalf("unmarshal clear ok: %v", err)
	}
	if ok, _ := clearResp["ok"].(bool); !ok {
		t.Fatalf("debugLogClear() = %v, want ok:true", clearResp)
	}

	var disableResp map[string]any
	if err := json.Unmarshal([]byte(debugLogConfigure(dir, false)), &disableResp); err != nil {
		t.Fatalf("unmarshal disable ok: %v", err)
	}
	if ok, _ := disableResp["ok"].(bool); !ok {
		t.Fatalf("debugLogConfigure(dir, false) = %v, want ok:true", disableResp)
	}
}

func TestDebugLogWriterEnabled(t *testing.T) {
	t.Cleanup(func() { dial.SetDebug(false) })

	dir := t.TempDir()
	l := newRollingDebugLog(defaultDebugLogMaxBytes, defaultDebugLogMaxFiles)
	w := l.writerFor("tun")

	ec, ok := w.(interface{ Enabled() bool })
	if !ok {
		t.Fatalf("writerFor(\"tun\") (%T) does not implement Enabled() bool", w)
	}
	if ec.Enabled() {
		t.Fatal("Enabled() = true before configure, want false")
	}

	if err := l.configure(dir, true); err != nil {
		t.Fatalf("configure(true): %v", err)
	}
	if !ec.Enabled() {
		t.Fatal("Enabled() = false after configure(true), want true")
	}

	if err := l.configure(dir, false); err != nil {
		t.Fatalf("configure(false): %v", err)
	}
	if ec.Enabled() {
		t.Fatal("Enabled() = true after configure(false), want false")
	}
}
