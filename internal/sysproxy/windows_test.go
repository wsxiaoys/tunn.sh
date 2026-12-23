package sysproxy

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// fakeReg simulates `reg query|add|delete` against Internet Settings.
type fakeReg struct {
	proxyEnable   string
	proxyServer   string
	autoConfigURL string
	extraLines    []string
	calls         [][]string
}

func (f *fakeReg) Run(name string, args ...string) ([]byte, error) {
	f.calls = append(f.calls, append([]string{name}, args...))
	if name != "reg" || len(args) < 2 {
		return nil, fmt.Errorf("fakeReg: unexpected %q %v", name, args)
	}
	switch args[0] {
	case "query":
		var b strings.Builder
		b.WriteString("\r\nHKEY_CURRENT_USER\\Software\\Microsoft\\Windows\\CurrentVersion\\Internet Settings\r\n")
		if f.proxyEnable != "" {
			b.WriteString("    ProxyEnable    REG_DWORD    " + f.proxyEnable + "\r\n")
		}
		if f.proxyServer != "" {
			b.WriteString("    ProxyServer    REG_SZ    " + f.proxyServer + "\r\n")
		}
		if f.autoConfigURL != "" {
			b.WriteString("    AutoConfigURL    REG_SZ    " + f.autoConfigURL + "\r\n")
		}
		for _, line := range f.extraLines {
			b.WriteString(line + "\r\n")
		}
		return []byte(b.String()), nil
	case "add":
		if argValue(args, "/v") == "AutoConfigURL" {
			f.autoConfigURL = argValue(args, "/d")
			return nil, nil
		}
	case "delete":
		if argValue(args, "/v") == "AutoConfigURL" {
			f.autoConfigURL = ""
			return nil, nil
		}
	}
	return nil, fmt.Errorf("fakeReg: unhandled %v", args)
}

func hookWinNotify(t *testing.T) *int {
	t.Helper()
	prev := winNotifyInternetSettings
	count := 0
	winNotifyInternetSettings = func() { count++ }
	t.Cleanup(func() { winNotifyInternetSettings = prev })
	return &count
}

func TestParseRegQuery(t *testing.T) {
	t.Parallel()
	raw := "\r\nHKEY_CURRENT_USER\\Software\\Microsoft\\Windows\\CurrentVersion\\Internet Settings\r\n" +
		"    ProxyEnable    REG_DWORD    0x1\r\n" +
		"    ProxyServer    REG_SZ    http=127.0.0.1:7890;https=127.0.0.1:7890\r\n" +
		"    AutoConfigURL    REG_SZ    http://127.0.0.1:22879/my proxy.pac\r\n" +
		"    User Agent    REG_SZ    Mozilla/4.0 (compatible; MSIE 8.0; Win32)\r\n" +
		"    EmptyVal    REG_SZ    \r\n"
	vals := parseRegQuery([]byte(raw))
	cases := map[string]string{
		"proxyenable":   "0x1",
		"proxyserver":   "http=127.0.0.1:7890;https=127.0.0.1:7890",
		"autoconfigurl": "http://127.0.0.1:22879/my proxy.pac",
		"user agent":    "Mozilla/4.0 (compatible; MSIE 8.0; Win32)",
		"emptyval":      "",
	}
	for k, want := range cases {
		if got := vals[k]; got != want {
			t.Errorf("vals[%q] = %q, want %q", k, got, want)
		}
	}
}

func TestWindowsApplyFresh(t *testing.T) {
	notified := hookWinNotify(t)
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := &fakeReg{proxyEnable: "0x0"}

	res, err := applyPacWindows(f, testPAC, statePath)
	if err != nil {
		t.Fatalf("applyPacWindows: %v", err)
	}
	if len(res.Conflicts) != 0 {
		t.Fatalf("unexpected conflicts: %+v", res.Conflicts)
	}
	if len(res.Applied) != 1 || res.Applied[0] != winProxyTarget {
		t.Fatalf("applied = %v, want [%s]", res.Applied, winProxyTarget)
	}
	if f.autoConfigURL != testPAC {
		t.Fatalf("AutoConfigURL = %q, want %q", f.autoConfigURL, testPAC)
	}
	if *notified != 1 {
		t.Errorf("notify calls = %d, want 1", *notified)
	}
	st := mustState(t, statePath)
	if st.Backend != "windows" || st.PACURL != testPAC || len(st.Modified) != 1 || st.Modified[0] != winProxyTarget {
		t.Fatalf("state = %+v", st)
	}
}

func TestWindowsApplyIdempotent(t *testing.T) {
	notified := hookWinNotify(t)
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := &fakeReg{proxyEnable: "0x0", autoConfigURL: testPAC}

	res, err := applyPacWindows(f, testPAC, statePath)
	if err != nil {
		t.Fatalf("applyPacWindows: %v", err)
	}
	if len(res.Conflicts) != 0 || len(res.Applied) != 1 {
		t.Fatalf("res = %+v, want applied without conflicts", res)
	}
	if *notified != 1 {
		t.Errorf("notify calls = %d, want 1", *notified)
	}
}

func TestWindowsApplyConflictManual(t *testing.T) {
	notified := hookWinNotify(t)
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := &fakeReg{proxyEnable: "0x1", proxyServer: "127.0.0.1:7890"}

	res, err := applyPacWindows(f, testPAC, statePath)
	if err != nil {
		t.Fatalf("applyPacWindows: %v", err)
	}
	if len(res.Applied) != 0 {
		t.Fatalf("nothing should be applied, got %v", res.Applied)
	}
	if len(res.Conflicts) != 1 {
		t.Fatalf("conflicts = %+v, want 1", res.Conflicts)
	}
	c := res.Conflicts[0]
	if c.Target != winProxyTarget || c.Kind != "manual" || !strings.Contains(c.Detail, "127.0.0.1:7890") {
		t.Fatalf("unexpected conflict: %+v", c)
	}
	if called(f.calls, "reg", "add") {
		t.Fatal("must not call reg add on conflict")
	}
	if *notified != 0 {
		t.Errorf("notify calls = %d, want 0", *notified)
	}
	if _, ok, _ := LoadState(statePath); ok {
		t.Fatal("state file must not be written on conflict")
	}
}

func TestWindowsApplyConflictOtherPAC(t *testing.T) {
	notified := hookWinNotify(t)
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := &fakeReg{proxyEnable: "0x0", autoConfigURL: "http://corp.example/proxy.pac"}

	res, err := applyPacWindows(f, testPAC, statePath)
	if err != nil {
		t.Fatalf("applyPacWindows: %v", err)
	}
	if len(res.Applied) != 0 || len(res.Conflicts) != 1 {
		t.Fatalf("res = %+v, want 1 conflict", res)
	}
	c := res.Conflicts[0]
	if c.Target != winProxyTarget || c.Kind != "pac" || !strings.Contains(c.Detail, "http://corp.example/proxy.pac") {
		t.Fatalf("unexpected conflict: %+v", c)
	}
	if called(f.calls, "reg", "add") {
		t.Fatal("must not call reg add on conflict")
	}
	if *notified != 0 {
		t.Errorf("notify calls = %d, want 0", *notified)
	}
}

func TestWindowsRestoreMatchingAndChanged(t *testing.T) {
	t.Run("matching", func(t *testing.T) {
		notified := hookWinNotify(t)
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{winProxyTarget}, Backend: "windows"})
		f := &fakeReg{autoConfigURL: testPAC}

		restored, skipped, err := restorePAC(f, statePath, envMap(nil), lookPathAbsent)
		if err != nil {
			t.Fatalf("restorePAC: %v", err)
		}
		if len(restored) != 1 || restored[0] != winProxyTarget || len(skipped) != 0 {
			t.Fatalf("restored=%v skipped=%v", restored, skipped)
		}
		if f.autoConfigURL != "" {
			t.Fatalf("AutoConfigURL not deleted: %q", f.autoConfigURL)
		}
		if *notified != 1 {
			t.Errorf("notify calls = %d, want 1", *notified)
		}
		if _, ok, _ := LoadState(statePath); ok {
			t.Fatal("state file should be removed after restore")
		}
	})

	t.Run("changed by another tool", func(t *testing.T) {
		notified := hookWinNotify(t)
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{winProxyTarget}, Backend: "windows"})
		f := &fakeReg{autoConfigURL: "http://other.example/proxy.pac"}

		restored, skipped, err := restorePAC(f, statePath, envMap(nil), lookPathAbsent)
		if err != nil {
			t.Fatalf("restorePAC: %v", err)
		}
		if len(restored) != 0 || len(skipped) != 1 || skipped[0] != winProxyTarget {
			t.Fatalf("restored=%v skipped=%v, want skipped", restored, skipped)
		}
		if f.autoConfigURL != "http://other.example/proxy.pac" {
			t.Fatalf("AutoConfigURL was modified: %q", f.autoConfigURL)
		}
		if called(f.calls, "reg", "delete") {
			t.Fatal("must not call reg delete when URL changed")
		}
		if *notified != 0 {
			t.Errorf("notify calls = %d, want 0", *notified)
		}
		if _, ok, _ := LoadState(statePath); ok {
			t.Fatal("state file should be removed after restore")
		}
	})

	t.Run("already missing", func(t *testing.T) {
		notified := hookWinNotify(t)
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		writeStateFile(t, statePath, State{PACURL: testPAC, Modified: []string{winProxyTarget}, Backend: "windows"})
		f := &fakeReg{}

		restored, skipped, err := restorePAC(f, statePath, envMap(nil), lookPathAbsent)
		if err != nil {
			t.Fatalf("restorePAC: %v", err)
		}
		if len(restored) != 0 || len(skipped) != 1 {
			t.Fatalf("restored=%v skipped=%v, want skipped", restored, skipped)
		}
		if *notified != 0 {
			t.Errorf("notify calls = %d, want 0", *notified)
		}
	})
}

func TestWindowsEdgeCases(t *testing.T) {
	t.Run("stale ProxyServer with ProxyEnable 0x0 does not conflict", func(t *testing.T) {
		notified := hookWinNotify(t)
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		f := &fakeReg{proxyEnable: "0x0", proxyServer: "127.0.0.1:7890"}

		res, err := applyPacWindows(f, testPAC, statePath)
		if err != nil {
			t.Fatalf("applyPacWindows: %v", err)
		}
		if len(res.Conflicts) != 0 || len(res.Applied) != 1 {
			t.Fatalf("res = %+v, want applied without conflicts", res)
		}
		if *notified != 1 {
			t.Errorf("notify calls = %d, want 1", *notified)
		}
	})

	t.Run("ProxyEnable 0x1 with empty ProxyServer conflicts", func(t *testing.T) {
		notified := hookWinNotify(t)
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		f := &fakeReg{proxyEnable: "0x1"}

		res, err := applyPacWindows(f, testPAC, statePath)
		if err != nil {
			t.Fatalf("applyPacWindows: %v", err)
		}
		if len(res.Conflicts) != 1 || res.Conflicts[0].Kind != "manual" || res.Conflicts[0].Detail != "manual proxy already enabled" {
			t.Fatalf("conflicts = %+v, want manual without server detail", res.Conflicts)
		}
		if *notified != 0 {
			t.Errorf("notify calls = %d, want 0", *notified)
		}
	})

	t.Run("ProxyEnable 0x1 and conflicting AutoConfigURL reports both", func(t *testing.T) {
		notified := hookWinNotify(t)
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		f := &fakeReg{
			proxyEnable:   "0x1",
			proxyServer:   "10.0.0.1:8080",
			autoConfigURL: "http://corp.example/proxy.pac",
		}

		res, err := applyPacWindows(f, testPAC, statePath)
		if err != nil {
			t.Fatalf("applyPacWindows: %v", err)
		}
		if len(res.Applied) != 0 || len(res.Conflicts) != 2 {
			t.Fatalf("res = %+v, want 2 conflicts", res)
		}
		if res.Conflicts[0].Kind != "manual" || res.Conflicts[1].Kind != "pac" {
			t.Fatalf("conflicts = %+v, want [manual, pac]", res.Conflicts)
		}
		if *notified != 0 {
			t.Errorf("notify calls = %d, want 0", *notified)
		}
	})

	t.Run("REG_EXPAND_SZ and decimal ProxyEnable", func(t *testing.T) {
		notified := hookWinNotify(t)
		statePath := filepath.Join(t.TempDir(), "web-pac.json")
		f := &fakeReg{
			proxyEnable: "1",
			extraLines:  []string{`    AutoConfigURL    REG_EXPAND_SZ    http://other.example/proxy.pac`},
		}

		res, err := applyPacWindows(f, testPAC, statePath)
		if err != nil {
			t.Fatalf("applyPacWindows: %v", err)
		}
		if len(res.Conflicts) != 2 || res.Conflicts[0].Kind != "manual" || res.Conflicts[1].Kind != "pac" {
			t.Fatalf("conflicts = %+v, want [manual, pac]", res.Conflicts)
		}
		if *notified != 0 {
			t.Errorf("notify calls = %d, want 0", *notified)
		}
	})
}

func TestWindowsSameTunnPACQueryAndCase(t *testing.T) {
	const pacV1 = "http://127.0.0.1:22879/proxy.pac?v=1"
	const pacV2Upper = "HTTP://127.0.0.1:22879/proxy.pac?v=2"

	notified := hookWinNotify(t)
	statePath := filepath.Join(t.TempDir(), "web-pac.json")
	f := &fakeReg{autoConfigURL: pacV1}

	res, err := applyPacWindows(f, pacV2Upper, statePath)
	if err != nil {
		t.Fatalf("applyPacWindows: %v", err)
	}
	if len(res.Conflicts) != 0 || len(res.Applied) != 1 {
		t.Fatalf("applyPacWindows = %+v, want applied without conflicts", res)
	}
	if *notified != 1 {
		t.Fatalf("notify calls after apply = %d, want 1", *notified)
	}

	// Simulate PAC version bump before restore.
	f.autoConfigURL = "http://127.0.0.1:22879/proxy.pac?v=3"
	restored, skipped, err := restorePAC(f, statePath, envMap(nil), lookPathAbsent)
	if err != nil {
		t.Fatalf("restorePAC: %v", err)
	}
	if len(restored) != 1 || len(skipped) != 0 {
		t.Fatalf("restored=%v skipped=%v, want restored", restored, skipped)
	}
	if f.autoConfigURL != "" {
		t.Fatalf("AutoConfigURL after restore = %q, want empty", f.autoConfigURL)
	}
	if *notified != 2 {
		t.Fatalf("notify calls after restore = %d, want 2", *notified)
	}
}
