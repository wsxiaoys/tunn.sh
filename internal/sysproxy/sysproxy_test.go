package sysproxy

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestFormatRules pins the ready-to-paste Clash and Surge snippets for the
// fallback path when a system proxy conflict leaves the PAC slot alone.
func TestFormatRules(t *testing.T) {
	t.Parallel()
	got := FormatRules("127.0.0.1", 22879)
	wants := []string{
		"{name: tunn-local, type: http, server: 127.0.0.1, port: 22879}",
		"tunn-local = http, 127.0.0.1, 22879",
		"PROCESS-NAME,tunn,DIRECT",
		"DOMAIN,tunn.sh,DIRECT",
		"DOMAIN-SUFFIX,tunn,tunn-local",
	}
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("FormatRules missing %q\n---\n%s", want, got)
		}
	}
	for _, rule := range []string{"PROCESS-NAME,tunn,DIRECT", "DOMAIN,tunn.sh,DIRECT", "DOMAIN-SUFFIX,tunn,tunn-local"} {
		if n := strings.Count(got, rule); n != 2 {
			t.Errorf("expected rule %q in both snippets, found %d\n---\n%s", rule, n, got)
		}
	}
	// Anti-loopback DIRECT rules must appear above DOMAIN-SUFFIX,tunn,tunn-local in both snippets.
	clashSection, surgeSection, ok := strings.Cut(got, "Surge:")
	if !ok {
		t.Fatalf("FormatRules missing Surge section\n---\n%s", got)
	}
	for name, sec := range map[string]string{"Clash": clashSection, "Surge": surgeSection} {
		procIdx := strings.Index(sec, "PROCESS-NAME,tunn,DIRECT")
		domIdx := strings.Index(sec, "DOMAIN,tunn.sh,DIRECT")
		tunnIdx := strings.Index(sec, "DOMAIN-SUFFIX,tunn,tunn-local")
		if procIdx < 0 || domIdx < 0 || tunnIdx < 0 {
			t.Errorf("%s section missing expected rules:\n%s", name, sec)
			continue
		}
		if procIdx >= tunnIdx || domIdx >= tunnIdx {
			t.Errorf("%s section must place DIRECT rules above DOMAIN-SUFFIX,tunn,tunn-local:\n%s", name, sec)
		}
	}
	if !strings.Contains(got, "Clash") || !strings.Contains(got, "Surge") {
		t.Errorf("FormatRules should label both snippets\n---\n%s", got)
	}
}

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
	if _, _, err := LoadState(path); err == nil {
		t.Fatal("corrupt file: expected an error")
	}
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

// TestApplyPacOther documents that an unsupported platform is a result, not an
// error, so the caller can print the fallback rules.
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
