package main

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/webproxy"
)

// saveWebSeams restores every web test seam on cleanup, so a test can swap the
// side-effecting ones freely.
func saveWebSeams(t *testing.T) {
	t.Helper()
	runService, goos := webRunService, webGOOS
	systemd, launchd, schtasks := webSystemdReachable, webLaunchdReachable, webSchtasksReachable
	uid, detach := webCurrentUserID, webDetachConsole
	exe, apply, restore, load := webExecutable, webApplyPAC, webRestorePAC, webLoadState
	probe, wait := webProbe, webWaitReady
	start, signal := webStartProxy, webRunSignal
	t.Cleanup(func() {
		webRunService, webGOOS = runService, goos
		webSystemdReachable, webLaunchdReachable, webSchtasksReachable = systemd, launchd, schtasks
		webCurrentUserID, webDetachConsole = uid, detach
		webExecutable, webApplyPAC, webRestorePAC, webLoadState = exe, apply, restore, load
		webProbe, webWaitReady = probe, wait
		webStartProxy, webRunSignal = start, signal
	})
}

// stubWebLinux points the web seams at a Linux host with a reachable systemd
// user manager and no-op service verbs, returning the recorded invocations.
func stubWebLinux(t *testing.T) *[][]string {
	t.Helper()
	saveWebSeams(t)
	calls := &[][]string{}
	webGOOS = "linux"
	webSystemdReachable = func() bool { return true }
	webLaunchdReachable = func() bool { return true }
	webExecutable = func() (string, error) { return "/opt/tunn", nil }
	webRunService = func(name string, args ...string) ([]byte, error) {
		*calls = append(*calls, append([]string{name}, args...))
		return nil, nil
	}
	webWaitReady = func(string, time.Duration) error { return nil }
	webProbe = func(string) bool { return false }
	return calls
}

func hasCall(calls [][]string, name string, args ...string) bool {
	for _, call := range calls {
		if len(call) != len(args)+1 || call[0] != name {
			continue
		}
		ok := true
		for i, a := range args {
			if call[i+1] != a {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// usageTo advertises `tunn web on` / `tunn web off` and nothing it should not.
func TestUsageListsWeb(t *testing.T) {
	var b strings.Builder
	usageTo(&b)
	out := b.String()
	for _, want := range []string{usageWebOn, usageWebOff, "tunn web on [--port 22879]", "tunn web off"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"tunn proxy", "web status", usageWebInternal} {
		if strings.Contains(out, bad) {
			t.Errorf("usage must not list %q:\n%s", bad, out)
		}
	}
}

// `tunn web` dispatch: a missing/unknown verb and any stray positional is a
// usage error (exit 2) and never installs anything.
func TestWebDispatchUsage(t *testing.T) {
	statusEnv(t)
	stubWebLinux(t)
	cases := [][]string{
		{"web"},
		{"web", "bogus"},
		{"web", "on", "extra"},
		{"web", "off", "extra"},
		{"web", "on", "--port", "0"},
		{"web", "on", "--port", "70000"},
		{"web", "on", "--nope"},
		{"web", "off", "--nope"},
	}
	for _, args := range cases {
		var out, errb strings.Builder
		if code := run(args, &out, &errb); code != exitUsage {
			t.Errorf("run(%v) exit = %d, want %d (stderr %q)", args, code, exitUsage, errb.String())
		}
	}
}

// The hidden `_web` verb is not advertised but is dispatched: a stray positional
// is a usage error.
func TestWebInternalDispatchUsage(t *testing.T) {
	statusEnv(t)
	var out, errb strings.Builder
	if code := run([]string{"_web", "extra"}, &out, &errb); code != exitUsage {
		t.Fatalf("_web extra exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errb.String(), "usage: "+usageWebInternal) {
		t.Errorf("_web usage not printed: %q", errb.String())
	}
}

// The rendered systemd unit carries the ExecStart and env, and — crucially — no
// SSH_AUTH_SOCK override, even when the installing shell has one.
func TestSystemdWebUnitNoSSHAuthSock(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/run/agent/deadbeef.sock")
	// The env the install actually carries must not pick a socket up either.
	for k, v := range webServiceEnv() {
		if strings.Contains(k, "SSH_AUTH_SOCK") || strings.Contains(v, "deadbeef") {
			t.Fatalf("webServiceEnv leaked SSH_AUTH_SOCK: %s=%s", k, v)
		}
	}
	unit := usersvc.RenderSystemd(usersvc.Spec{
		Description: "tunn web (caller browser proxy)",
		UnitName:    webUnitName,
		LaunchLabel: webLaunchLabel,
		Argv:        []string{"/opt/tunn", "_web", "--port", "22879", "--relay", "tunn.sh"},
		Env:         map[string]string{"TUNN_STATE": "/s", "PATH": "/usr/bin"},
		LogPath:     "/s/web.log",
	})
	if strings.Contains(unit, "SSH_AUTH_SOCK") || strings.Contains(unit, "deadbeef") {
		t.Fatalf("systemd unit leaked SSH_AUTH_SOCK:\n%s", unit)
	}
	for _, want := range []string{
		"ExecStart=\"/opt/tunn\" \"_web\" \"--port\" \"22879\" \"--relay\" \"tunn.sh\"",
		"Environment=\"PATH=/usr/bin\"",
		"Environment=\"TUNN_STATE=/s\"",
		"Restart=on-failure",
		"WantedBy=default.target",
	} {
		if !strings.Contains(unit, want) {
			t.Errorf("systemd unit missing %q:\n%s", want, unit)
		}
	}
}

// The rendered launchd plist carries the label, program args and log paths, and
// no SSH_AUTH_SOCK override.
func TestLaunchdWebPlistNoSSHAuthSock(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/run/agent/deadbeef.sock")
	for k, v := range webServiceEnv() {
		if strings.Contains(k, "SSH_AUTH_SOCK") || strings.Contains(v, "deadbeef") {
			t.Fatalf("webServiceEnv leaked SSH_AUTH_SOCK: %s=%s", k, v)
		}
	}
	plist := usersvc.RenderLaunchd(usersvc.Spec{
		Description: "tunn web (caller browser proxy)",
		UnitName:    webUnitName,
		LaunchLabel: webLaunchLabel,
		Argv:        []string{"/opt/tunn", "_web", "--port", "22879", "--relay", "tunn.sh"},
		Env:         map[string]string{"TUNN_STATE": "/s"},
		LogPath:     "/s/web.log",
	})
	if strings.Contains(plist, "SSH_AUTH_SOCK") || strings.Contains(plist, "deadbeef") {
		t.Fatalf("plist leaked SSH_AUTH_SOCK:\n%s", plist)
	}
	for _, want := range []string{
		"<string>" + webLaunchLabel + "</string>",
		"<string>_web</string>",
		"<key>TUNN_STATE</key><string>/s</string>",
		"/s/web.log",
		"<key>KeepAlive</key>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("plist missing %q:\n%s", want, plist)
		}
	}
}

// `tunn web on` applies the PAC and reports the applied services appended to
// the proxy/pac/service header.
func TestWebOnAppliesPAC(t *testing.T) {
	_, _ = statusEnv(t)
	calls := stubWebLinux(t)
	webApplyPAC = func(pacURL, statePath string) (sysproxy.ApplyResult, error) {
		if pacURL != "http://127.0.0.1:22879/proxy.pac" {
			t.Errorf("pacURL = %q", pacURL)
		}
		if statePath != webPACStatePath() {
			t.Errorf("statePath = %q, want %q", statePath, webPACStatePath())
		}
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}

	var out, errb strings.Builder
	if code := runWebOn([]string{"--port", "22879"}, &out, &errb); code != 0 {
		t.Fatalf("web on exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"✔ tunn web on", "http://127.0.0.1:22879", "applied to Wi-Fi", "systemd"} {
		if !strings.Contains(got, want) {
			t.Errorf("web on output missing %q:\n%s", want, got)
		}
	}
	// The service was enabled and started.
	if !hasCall(*calls, "systemctl", "--user", "enable", "--now", webUnitName) {
		t.Errorf("web on did not enable the service: %v", *calls)
	}
}

// A conflicting system PAC slot is reported, nothing is overwritten, and the
// manual Clash/Surge rules are printed.
func TestWebOnConflictPrintsRules(t *testing.T) {
	_, _ = statusEnv(t)
	stubWebLinux(t)
	webApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{Conflicts: []sysproxy.Conflict{
			{Target: "Wi-Fi", Kind: "http", Detail: "HTTP proxy already enabled (10.0.0.1:8080)"},
		}}, nil
	}
	var out, errb strings.Builder
	if code := runWebOn(nil, &out, &errb); code != 0 {
		t.Fatalf("web on exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"left untouched", "Wi-Fi", "HTTP proxy already enabled", "DOMAIN-SUFFIX,tunn,tunn-local"} {
		if !strings.Contains(got, want) {
			t.Errorf("conflict output missing %q:\n%s", want, got)
		}
	}
}

// An unsupported desktop reports it and prints the rules instead of failing.
func TestWebOnUnsupportedDesktopPrintsRules(t *testing.T) {
	_, _ = statusEnv(t)
	stubWebLinux(t)
	webApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{Unsupported: true, UnsupportedReason: `no system PAC backend for XDG_CURRENT_DESKTOP=""`}, nil
	}
	var out, errb strings.Builder
	if code := runWebOn(nil, &out, &errb); code != 0 {
		t.Fatalf("web on exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"not configured", "XDG_CURRENT_DESKTOP", "tunn-local"} {
		if !strings.Contains(got, want) {
			t.Errorf("unsupported output missing %q:\n%s", want, got)
		}
	}
}

// `tunn web off` restores the PAC and stops + removes the service.
func TestWebOffRestoresAndUninstalls(t *testing.T) {
	home, _ := statusEnv(t)
	calls := stubWebLinux(t)
	unit := usersvc.UnitPath(home, webUnitName)
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	webRestorePAC = func(path string) ([]string, []string, error) {
		if path != webPACStatePath() {
			t.Errorf("restore path = %q", path)
		}
		return []string{"Wi-Fi"}, nil, nil
	}

	var errb strings.Builder
	if code := runWebOff(nil, &errb); code != 0 {
		t.Fatalf("web off exit = %d, want 0", code)
	}
	got := errb.String()
	for _, want := range []string{"restored system PAC on Wi-Fi", "stopped and disabled " + webUnitName, "removed " + unit, "tunn web off"} {
		if !strings.Contains(got, want) {
			t.Errorf("web off output missing %q:\n%s", want, got)
		}
	}
	if usersvc.FileExists(unit) {
		t.Errorf("unit file still present after web off")
	}
	if !hasCall(*calls, "systemctl", "--user", "disable", "--now", webUnitName) {
		t.Errorf("web off did not disable the service: %v", *calls)
	}
}

// `tunn web off` with nothing installed is idempotent and reports so.
func TestWebOffIdempotent(t *testing.T) {
	statusEnv(t)
	stubWebLinux(t)
	webRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	var errb strings.Builder
	if code := runWebOff(nil, &errb); code != 0 {
		t.Fatalf("web off exit = %d, want 0", code)
	}
	if !strings.Contains(errb.String(), "already off") {
		t.Errorf("web off output = %q", errb.String())
	}
}

// webStatusReport reflects an installed service, an applied PAC and a running
// proxy, and writeWebStatus renders it.
func TestWebStatusReport(t *testing.T) {
	home, state := statusEnv(t)
	saveWebSeams(t)
	unit := usersvc.UnitPath(home, webUnitName)
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	blob, _ := json.Marshal(sysproxy.State{PACURL: "http://127.0.0.1:23999/proxy.pac", Backend: "gnome"})
	if err := os.WriteFile(webPACStatePath(), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	webProbe = func(addr string) bool { return addr == "127.0.0.1:23999" }

	ws := webStatusReport()
	if !ws.Installed || ws.Mode != "systemd" || !ws.Running {
		t.Fatalf("webStatusReport = %+v, want installed systemd running", ws)
	}
	if ws.Listen != "127.0.0.1:23999" || ws.PACState != "active" {
		t.Fatalf("webStatusReport = %+v, want listen/PAC from state", ws)
	}
	var b strings.Builder
	writeWebStatus(&b, ws)
	if !strings.Contains(b.String(), "web:     running (127.0.0.1:23999) · PAC active") {
		t.Errorf("writeWebStatus = %q", b.String())
	}
}

// On a clean machine the web section reads "not installed".
func TestWebStatusReportNotInstalled(t *testing.T) {
	statusEnv(t)
	saveWebSeams(t)
	webProbe = func(string) bool { return false }
	ws := webStatusReport()
	if ws.Installed || ws.Running || ws.PACState != "not-installed" || ws.Mode != "none" {
		t.Fatalf("webStatusReport = %+v, want clean", ws)
	}
	var b strings.Builder
	writeWebStatus(&b, ws)
	if !strings.Contains(b.String(), "web:     not installed") {
		t.Errorf("writeWebStatus = %q", b.String())
	}
}

// `tunn status --json` carries a web object AND keeps every node field at the
// top level, so existing consumers keep working.
func TestStatusJSONIncludesWeb(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("status is Unix-only (caller-only Windows build)")
	}
	statusEnv(t)
	saveWebSeams(t)
	webProbe = func(string) bool { return false }
	var out, errb strings.Builder
	if code := statusCmd([]string{"--json"}, &out, &errb); code != exitErr {
		t.Fatalf("status --json exit = %d, want %d", code, exitErr)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal([]byte(out.String()), &raw); err != nil {
		t.Fatalf("status --json invalid: %v\n%s", err, out.String())
	}
	for _, key := range []string{"running", "mode", "state_dir", "binary", "web"} {
		if _, ok := raw[key]; !ok {
			t.Errorf("status --json missing top-level %q: %s", key, out.String())
		}
	}
	var web struct {
		Installed bool   `json:"installed"`
		Running   bool   `json:"running"`
		Mode      string `json:"mode"`
		PACState  string `json:"pac_state"`
	}
	if err := json.Unmarshal(raw["web"], &web); err != nil {
		t.Fatalf("web object invalid: %v", err)
	}
	if web.Installed || web.Running || web.Mode != "none" || web.PACState != "not-installed" {
		t.Errorf("web object = %+v, want clean", web)
	}
}

// The human `tunn status` prints the web line alongside the node summary.
func TestStatusHumanIncludesWeb(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("status is Unix-only (caller-only Windows build)")
	}
	statusEnv(t)
	saveWebSeams(t)
	webProbe = func(string) bool { return false }
	var out, errb strings.Builder
	statusCmd(nil, &out, &errb)
	if !strings.Contains(out.String(), "web:     not installed") {
		t.Errorf("human status missing the web line:\n%s", out.String())
	}
}

// The `_web` daemon serves /proxy.pac and the `_signal` Unix socket at the same
// time, and tears both down cleanly when its context is cancelled (the SIGTERM
// path).
func TestWebDaemonServesPACAndSignal(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a #!/bin/sh fake ssh script")
	}
	statusEnv(t)

	dir, err := os.MkdirTemp("", "webrt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("TUNN_RUNTIME", dir)
	t.Setenv("TUNN_SSH_443", "off")

	// A stand-in ssh that keeps the upstream stream open, so the real
	// RunSignalProxyPersistent binds and serves the socket.
	script := filepath.Join(t.TempDir(), "fakessh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TUNN_SSH", script)

	saveWebSeams(t)
	addrCh := make(chan string, 1)
	webStartProxy = func(cfg webproxy.Config) (webServer, error) {
		s, err := webproxy.Start(cfg)
		if err != nil {
			return nil, err
		}
		addrCh <- s.Addr()
		return s, nil
	}
	// webRunSignal stays the real dial.RunSignalProxyPersistent.

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() {
		done <- serveWeb(ctx, webDaemonConfig{Addr: "127.0.0.1:0", Relay: "127.0.0.1:9"}, &strings.Builder{})
	}()

	var addr string
	select {
	case addr = <-addrCh:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy did not start")
	}
	waitFor(t, func() bool { return probeWeb(addr) })

	sockGlob := filepath.Join(dir, "signal-*.sock")
	var sock string
	waitFor(t, func() bool {
		matches, _ := filepath.Glob(sockGlob)
		if len(matches) == 0 {
			return false
		}
		sock = matches[0]
		c, err := net.Dial("unix", sock)
		if err != nil {
			return false
		}
		c.Close()
		return true
	})

	// Both endpoints are live simultaneously.
	if !probeWeb(addr) {
		t.Fatal("proxy PAC endpoint not serving")
	}
	if c, err := net.Dial("unix", sock); err != nil {
		t.Fatalf("signal socket not serving: %v", err)
	} else {
		c.Close()
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serveWeb exit = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveWeb did not return after cancel")
	}

	if probeWeb(addr) {
		t.Error("proxy still serving after teardown")
	}
	if matches, _ := filepath.Glob(sockGlob); len(matches) != 0 {
		t.Errorf("signal socket not removed: %v", matches)
	}
}

func stubWebWindows(t *testing.T) *[][]string {
	t.Helper()
	saveWebSeams(t)
	calls := &[][]string{}
	webGOOS = "windows"
	webSchtasksReachable = func() bool { return true }
	webCurrentUserID = func() (string, error) { return "S-1-5-21-100-200-300-1001", nil }
	webExecutable = func() (string, error) { return `C:\Users\u\.cache\tunn.sh\tunn.exe`, nil }
	webRunService = func(name string, args ...string) ([]byte, error) {
		*calls = append(*calls, append([]string{name}, args...))
		return nil, nil
	}
	webWaitReady = func(string, time.Duration) error { return nil }
	webProbe = func(string) bool { return false }
	return calls
}

func TestWebOnWindows(t *testing.T) {
	_, state := statusEnv(t)
	calls := stubWebWindows(t)
	webApplyPAC = func(pacURL, statePath string) (sysproxy.ApplyResult, error) {
		if pacURL != "http://127.0.0.1:22879/proxy.pac" {
			t.Errorf("pacURL = %q", pacURL)
		}
		return sysproxy.ApplyResult{Applied: []string{"Internet Settings"}}, nil
	}

	var out, errb strings.Builder
	if code := runWebOn([]string{"--port", "22879"}, &out, &errb); code != 0 {
		t.Fatalf("web on exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"✔ tunn web on", "schtasks", "applied to Internet Settings"} {
		if !strings.Contains(got, want) {
			t.Errorf("web on output missing %q:\n%s", want, got)
		}
	}
	taskXML := usersvc.TaskXMLPath(state, webUnitName)
	if !usersvc.FileExists(taskXML) {
		t.Fatalf("task XML %s not written", taskXML)
	}
	if !hasCall(*calls, "schtasks", "/Create", "/TN", webUnitName, "/XML", taskXML, "/F") {
		t.Errorf("missing schtasks /Create call: %v", *calls)
	}
	if !hasCall(*calls, "schtasks", "/Run", "/TN", webUnitName) {
		t.Errorf("missing schtasks /Run call: %v", *calls)
	}
}

func TestWebOffWindows(t *testing.T) {
	_, state := statusEnv(t)
	calls := stubWebWindows(t)
	taskXML := usersvc.TaskXMLPath(state, webUnitName)
	if err := os.MkdirAll(filepath.Dir(taskXML), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskXML, []byte("xml"), 0o644); err != nil {
		t.Fatal(err)
	}
	webRestorePAC = func(string) ([]string, []string, error) {
		return []string{"Internet Settings"}, nil, nil
	}

	var errb strings.Builder
	if code := runWebOff(nil, &errb); code != 0 {
		t.Fatalf("web off exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := errb.String()
	for _, want := range []string{"restored system PAC on Internet Settings", "deleted scheduled task " + webUnitName, "removed " + taskXML, "tunn web off"} {
		if !strings.Contains(got, want) {
			t.Errorf("web off output missing %q:\n%s", want, got)
		}
	}
	if usersvc.FileExists(taskXML) {
		t.Error("task XML still present after web off")
	}
	if !hasCall(*calls, "schtasks", "/Delete", "/TN", webUnitName, "/F") {
		t.Errorf("missing schtasks /Delete call: %v", *calls)
	}
}

func TestWebStatusReportWindows(t *testing.T) {
	_, state := statusEnv(t)
	saveWebSeams(t)
	taskXML := usersvc.TaskXMLPath(state, webUnitName)
	if err := os.MkdirAll(filepath.Dir(taskXML), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskXML, []byte("xml"), 0o644); err != nil {
		t.Fatal(err)
	}
	blob, _ := json.Marshal(sysproxy.State{PACURL: "http://127.0.0.1:22879/proxy.pac", Backend: "windows"})
	if err := os.WriteFile(webPACStatePath(), blob, 0o644); err != nil {
		t.Fatal(err)
	}
	webProbe = func(addr string) bool { return addr == "127.0.0.1:22879" }

	ws := webStatusReport()
	if !ws.Installed || ws.Mode != "schtasks" || ws.UnitPath != taskXML || !ws.Running {
		t.Fatalf("webStatusReport = %+v, want installed schtasks running", ws)
	}
	if ws.PACState != "active" || ws.Listen != "127.0.0.1:22879" {
		t.Fatalf("webStatusReport = %+v, want active PAC on 127.0.0.1:22879", ws)
	}
}

type fakeWebServer struct {
	addr string
}

func (f fakeWebServer) Addr() string   { return f.addr }
func (f fakeWebServer) PACURL() string { return "http://" + f.addr + "/proxy.pac" }
func (f fakeWebServer) Close() error   { return nil }

func TestWebDaemonLogFlag(t *testing.T) {
	statusEnv(t)
	saveWebSeams(t)

	detached := 0
	webDetachConsole = func() { detached++ }
	webStartProxy = func(cfg webproxy.Config) (webServer, error) {
		return fakeWebServer{addr: cfg.Addr}, nil
	}
	webRunSignal = func(ctx context.Context, cfg dial.SignalProxyConfig) error {
		return nil // clean exit triggers immediate return from serveWeb
	}

	logPath := filepath.Join(t.TempDir(), "nested", "web.log")
	var errb strings.Builder
	code := runWebDaemon([]string{"--port", "22879", "--log", logPath}, &errb)
	if code != 0 {
		t.Fatalf("runWebDaemon exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if detached != 1 {
		t.Errorf("webDetachConsole called %d times, want 1", detached)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(data), "tunn web: proxy on http://127.0.0.1:22879") {
		t.Errorf("log file missing startup line: %q", string(data))
	}

	// Verify that a signal error is also captured in the log file.
	webRunSignal = func(ctx context.Context, cfg dial.SignalProxyConfig) error {
		return errors.New("boom")
	}
	if code := runWebDaemon([]string{"--port", "22879", "--log", logPath}, &errb); code != exitErr {
		t.Fatalf("runWebDaemon on signal err = %d, want %d", code, exitErr)
	}
	data, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "boom") {
		t.Errorf("log file missing error line: %q", string(data))
	}
}
