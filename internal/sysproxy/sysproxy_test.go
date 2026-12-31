package sysproxy

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// TestLoadState covers the three cases callers distinguish: no state (tunn
// owns nothing), a valid state file, and a corrupt one.
func TestLoadState(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	path := filepath.Join(dir, "web-pac.json")

	if _, ok, err := LoadState(path); ok || err != nil {
		t.Fatalf("missing file: ok=%v err=%v, want false,nil", ok, err)
	}

	want := State{PACURL: "http://127.0.0.1:22879/proxy.pac", Modified: []string{"Wi-Fi"}, Backend: "darwin"}
	if err := saveState(path, want); err != nil {
		t.Fatalf("saveState: %v", err)
	}
	got, ok, err := LoadState(path)
	if err != nil || !ok {
		t.Fatalf("valid file: ok=%v err=%v", ok, err)
	}
	if got.PACURL != want.PACURL || got.Backend != want.Backend || len(got.Modified) != 1 || got.Modified[0] != "Wi-Fi" {
		t.Fatalf("round-trip mismatch: got %+v want %+v", got, want)
	}

	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadState(path); err == nil || !errors.Is(err, ErrCorruptState) {
		t.Fatalf("corrupt file: err=%v, want ErrCorruptState", err)
	}
}

func TestLoadStateUTF8BOMAndCorruptVariants(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	t.Run("utf8_bom_valid_json", func(t *testing.T) {
		path := filepath.Join(dir, "bom.json")
		raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"pac_url":"http://127.0.0.1:22879/proxy.pac","modified":["Internet Settings"],"backend":"windows"}`)...)
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		st, ok, err := LoadState(path)
		if err != nil || !ok {
			t.Fatalf("LoadState(utf8 BOM) = (%+v, %v, %v), want ok", st, ok, err)
		}
		if st.PACURL != testPAC || st.Backend != "windows" {
			t.Fatalf("state = %+v", st)
		}
	})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"empty_0_bytes", nil},
		{"utf8_bom_only", []byte{0xEF, 0xBB, 0xBF}},
		{"truncated_json", []byte(`{"pac_url":"http://127.0.0.1:22879/proxy.pac"`)},
		{"utf16le_bom", []byte{0xFF, 0xFE, '{', 0, '}', 0}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+".json")
			if err := os.WriteFile(path, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			_, ok, err := LoadState(path)
			if ok || !errors.Is(err, ErrCorruptState) {
				t.Fatalf("LoadState(%s) = (ok=%v, err=%v), want (false, ErrCorruptState)", tc.name, ok, err)
			}
		})
	}

	t.Run("directory_io_error_not_corrupt", func(t *testing.T) {
		dirPath := filepath.Join(dir, "as-dir")
		if err := os.MkdirAll(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		_, ok, err := LoadState(dirPath)
		if ok || err == nil || errors.Is(err, ErrCorruptState) {
			t.Fatalf("LoadState(dir) = (ok=%v, err=%v), want non-ErrCorruptState error", ok, err)
		}
	})
}

// TestRestorePACBOMAndCorruptState verifies UTF-8 BOM state files restore
// normally, while 0-byte/truncated/UTF-16 corrupt state files are removed
// without touching OS proxy settings (preserving #290) and without returning
// a permanent error.
func TestRestorePACBOMAndCorruptState(t *testing.T) {
	t.Run("utf8_bom_restores_cleanly", func(t *testing.T) {
		notified := hookWinNotify(t)
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		raw := append([]byte{0xEF, 0xBB, 0xBF}, []byte(`{"pac_url":"`+testPAC+`","modified":["Internet Settings"],"backend":"windows"}`)...)
		if err := os.WriteFile(statePath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		f := &fakeReg{autoConfigURL: testPAC}

		restored, skipped, err := restorePAC(f, statePath, envMap(nil), lookPathAbsent)
		if err != nil {
			t.Fatalf("restorePAC(utf8 BOM): %v", err)
		}
		if len(restored) != 1 || restored[0] != winProxyTarget || len(skipped) != 0 {
			t.Fatalf("restored=%v skipped=%v, want [%s] / nil", restored, skipped, winProxyTarget)
		}
		if f.autoConfigURL != "" {
			t.Fatalf("AutoConfigURL = %q, want empty", f.autoConfigURL)
		}
		if *notified != 1 {
			t.Fatalf("notify calls = %d, want 1", *notified)
		}
		if _, err := os.Stat(statePath); !os.IsNotExist(err) {
			t.Fatalf("state file still exists after restore: %v", err)
		}
	})

	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"zero_byte", nil},
		{"utf8_bom_only", []byte{0xEF, 0xBB, 0xBF}},
		{"truncated_json", []byte(`{"pac_url":`)},
		{"utf16le_bom", []byte{0xFF, 0xFE, '{', 0, '}', 0}},
	} {
		t.Run("corrupt_"+tc.name+"_respects_foreign_pac_and_unblocks", func(t *testing.T) {
			notified := hookWinNotify(t)
			statePath := filepath.Join(t.TempDir(), "web-pac.json")
			if err := os.WriteFile(statePath, tc.data, 0o600); err != nil {
				t.Fatal(err)
			}
			const existingPAC = "http://corp.example/proxy.pac"
			f := &fakeReg{autoConfigURL: existingPAC}

			restored, skipped, err := restorePAC(f, statePath, envMap(nil), lookPathAbsent)
			if err != nil {
				t.Fatalf("restorePAC(%s) returned error: %v", tc.name, err)
			}
			if len(restored) != 0 || len(skipped) != 1 || skipped[0] != statePath {
				t.Fatalf("restored=%v skipped=%v, want [] / [%s]", restored, skipped, statePath)
			}
			if f.autoConfigURL != existingPAC {
				t.Fatalf("AutoConfigURL modified on corrupt state: got %q, want %q", f.autoConfigURL, existingPAC)
			}
			if called(f.calls, "reg", "delete") || len(f.calls) != 0 {
				t.Fatalf("corrupt state restore must not mutate registry, calls=%v", f.calls)
			}
			if *notified != 0 {
				t.Fatalf("notify calls = %d, want 0", *notified)
			}
			if _, err := os.Stat(statePath); !os.IsNotExist(err) {
				t.Fatalf("corrupt state file was not removed: %v", err)
			}
		})
	}

	t.Run("non_corrupt_io_error_surfaces_and_preserves_path", func(t *testing.T) {
		notified := hookWinNotify(t)
		dirPath := filepath.Join(t.TempDir(), "web-pac.json")
		if err := os.MkdirAll(dirPath, 0o700); err != nil {
			t.Fatal(err)
		}
		f := &fakeReg{autoConfigURL: testPAC}

		_, _, err := restorePAC(f, dirPath, envMap(nil), lookPathAbsent)
		if err == nil {
			t.Fatal("restorePAC(dir) unexpectedly succeeded")
		}
		if f.autoConfigURL != testPAC || *notified != 0 {
			t.Fatalf("registry/notify mutated on I/O error: url=%q notified=%d", f.autoConfigURL, *notified)
		}
		if _, statErr := os.Stat(dirPath); statErr != nil {
			t.Fatalf("non-corrupt I/O error must not delete path: %v", statErr)
		}
	})
}

// TestExecRunnerPinsLocale proves the production runner exports LC_ALL=C, which
// both the macOS networksetup parsing and the Linux tool output rely on.
func TestExecRunnerPinsLocale(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("sh is not available on Windows")
	}
	out, err := execRunner{}.Run("sh", "-c", `printf %s "$LC_ALL"`)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if string(out) != "C" {
		t.Fatalf("LC_ALL = %q, want %q", string(out), "C")
	}
}

// TestApplyPacOther documents that an unsupported platform is reported as a
// structured result rather than an error.
func TestApplyPacOther(t *testing.T) {
	t.Parallel()
	res, err := applyPacOther("freebsd")
	if err != nil {
		t.Fatalf("applyPacOther: %v", err)
	}
	if !res.Unsupported || res.UnsupportedReason == "" {
		t.Fatalf("want Unsupported with a reason, got %+v", res)
	}
}

// TestRestorePACUnknownBackend drops stale state it cannot map to a backend.
func TestRestorePACUnknownBackend(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "web-pac.json")
	writeStateFile(t, path, State{PACURL: "http://x", Modified: []string{"y"}, Backend: "plan9"})

	restored, skipped, err := restorePAC(newFakeNetworksetup(), path, envMap(nil), lookPathAbsent)
	if err != nil {
		t.Fatalf("restorePAC: %v", err)
	}
	if len(restored) != 0 || len(skipped) != 1 {
		t.Fatalf("restored=%v skipped=%v, want none restored", restored, skipped)
	}
	if _, ok, _ := LoadState(path); ok {
		t.Fatal("stale state file should be removed")
	}
}
