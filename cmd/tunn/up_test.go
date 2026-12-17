package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/fstest"
	"time"
	"unicode/utf16"

	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/webproxy"
)

// saveUpSeams restores every up test seam on cleanup, so a test can swap the
// side-effecting ones freely.
func saveUpSeams(t *testing.T) {
	t.Helper()
	snap := currentUpSeams()
	t.Cleanup(func() { applyUpSeams(snap) })
}

func stubUpOS(t *testing.T, goos string) *[][]string {
	t.Helper()
	saveUpSeams(t)
	calls := &[][]string{}
	upGOOS = goos
	switch goos {
	case "linux":
		upSystemdReachable = func() bool { return true }
		upLaunchdReachable = func() bool { return true }
		upExecutable = func() (string, error) { return "/opt/tunn", nil }
	case "darwin":
		upLaunchdReachable = func() bool { return true }
		upExecutable = func() (string, error) { return "/usr/local/bin/tunn", nil }
	case "windows":
		upSchtasksReachable = func() bool { return true }
		upCurrentUserID = func() (string, error) { return "S-1-5-21-100-200-300-1001", nil }
		upExecutable = func() (string, error) { return `C:\Users\u\.cache\tunn.sh\tunn.exe`, nil }
	default:
		t.Fatalf("stubUpOS: unsupported goos %q", goos)
	}
	upRunService = func(name string, args ...string) ([]byte, error) {
		*calls = append(*calls, append([]string{name}, args...))
		return nil, nil
	}
	upWaitReady = func(string, time.Duration) error { return nil }
	upProbe = func(string) bool { return false }
	upFetchStatus = func(string) ([]byte, bool) { return nil, false }
	upIsHeadless = func() bool { return true }
	upOpenBrowser = func(string) error { return nil }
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

// usageTo advertises `tunn up` / `tunn down` and hides `_up` and removed verbs.
func TestUsageListsUpDown(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	usageTo(&b)
	out := b.String()
	for _, want := range []string{usageUp, usageDown, "tunn up [--port 22879]", "tunn down"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q:\n%s", want, out)
		}
	}
	for _, bad := range []string{"tunn proxy", usageUpInternal} {
		if strings.Contains(out, bad) {
			t.Errorf("usage must not list %q:\n%s", bad, out)
		}
	}
}

// Clean break: removed verbs exit 2 (usage), and invalid `up`/`down` args exit 2.
func TestUpDownDispatchUsage(t *testing.T) {
	statusEnv(t)
	stubUpOS(t, "linux")
	cases := [][]string{
		{"web"},
		{"web", "on"},
		{"web", "off"},
		{"_" + "web"},
		{"up", "extra"},
		{"down", "extra"},
		{"up", "--port", "0"},
		{"up", "--port", "70000"},
		{"up", "--nope"},
		{"down", "--nope"},
	}
	for _, args := range cases {
		var out, errb strings.Builder
		if code := run(args, &out, &errb); code != exitUsage {
			t.Errorf("run(%v) exit = %d, want %d (stderr %q)", args, code, exitUsage, errb.String())
		}
	}
}

func TestUpInternalDispatchUsage(t *testing.T) {
	statusEnv(t)
	var out, errb strings.Builder
	if code := run([]string{"_up", "extra"}, &out, &errb); code != exitUsage {
		t.Fatalf("_up extra exit = %d, want %d", code, exitUsage)
	}
	if !strings.Contains(errb.String(), "usage: "+usageUpInternal) {
		t.Errorf("_up usage not printed: %q", errb.String())
	}
}

func TestUpServiceEnvOmitsSSHAuthSock(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "/run/agent/deadbeef.sock")
	for k, v := range upServiceEnv() {
		if k == "SSH_AUTH_SOCK" || strings.Contains(v, "deadbeef") {
			t.Fatalf("upServiceEnv leaked SSH_AUTH_SOCK: %s=%s", k, v)
		}
	}
}

// `tunn up` on Linux installs `tunn-up.service`, removes a leftover old unit,
// and opens the browser only when not headless and not --no-open.
func TestUpInstallsSystemdAndRemovesLegacy(t *testing.T) {
	home, _ := statusEnv(t)
	calls := stubUpOS(t, "linux")

	// Plant a leftover pre-rename unit to verify opportunistic cleanup.
	legacyUnit := strings.Join([]string{"tunn", "web"}, "-")
	legacyPath := usersvc.UnitPath(home, legacyUnit)
	if err := os.MkdirAll(filepath.Dir(legacyPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(legacyPath, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var opened []string
	upIsHeadless = func() bool { return false }
	upOpenBrowser = func(u string) error {
		opened = append(opened, u)
		return nil
	}

	var out, errb strings.Builder
	if code := runUp([]string{"--port", "22879"}, &out, &errb); code != 0 {
		t.Fatalf("up exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"✔ tunn up", "http://127.0.0.1:22879/", "http://127.0.0.1:22879/proxy.pac", "systemd"} {
		if !strings.Contains(got, want) {
			t.Errorf("up output missing %q:\n%s", want, got)
		}
	}
	if !hasCall(*calls, "systemctl", "--user", "enable", "--now", upUnitName) {
		t.Errorf("up did not enable %s: %v", upUnitName, *calls)
	}
	if !hasCall(*calls, "systemctl", "--user", "disable", "--now", legacyUnit) {
		t.Errorf("up did not disable legacy unit %s: %v", legacyUnit, *calls)
	}
	if usersvc.FileExists(legacyPath) {
		t.Errorf("legacy unit file still present at %s", legacyPath)
	}

	unitBytes, err := os.ReadFile(usersvc.UnitPath(home, upUnitName))
	if err != nil {
		t.Fatalf("read up unit: %v", err)
	}
	if !strings.Contains(string(unitBytes), `"_up" "--port" "22879"`) {
		t.Errorf("up unit missing _up argv:\n%s", unitBytes)
	}
	if strings.Contains(string(unitBytes), "KillMode=process") {
		t.Errorf("up systemd unit must not set KillMode=process:\n%s", unitBytes)
	}
	if len(opened) != 1 || opened[0] != "http://127.0.0.1:22879/" {
		t.Errorf("opened = %v, want [http://127.0.0.1:22879/]", opened)
	}

	// --no-open suppresses browser launch.
	opened = nil
	out.Reset()
	errb.Reset()
	if code := runUp([]string{"--port", "22879", "--no-open"}, &out, &errb); code != 0 {
		t.Fatalf("up --no-open exit = %d, want 0", code)
	}
	if len(opened) != 0 {
		t.Errorf("--no-open still opened browser: %v", opened)
	}
}

func TestUpInstallsLaunchd(t *testing.T) {
	home, _ := statusEnv(t)
	calls := stubUpOS(t, "darwin")

	var out, errb strings.Builder
	if code := runUp([]string{"--port", "22879", "--no-open"}, &out, &errb); code != 0 {
		t.Fatalf("up darwin exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	plistPath := usersvc.PlistPath(home, upLaunchLabel)
	plistBytes, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read plist: %v", err)
	}
	for _, want := range []string{upLaunchLabel, "<string>_up</string>", "up.log"} {
		if !strings.Contains(string(plistBytes), want) {
			t.Errorf("plist missing %q:\n%s", want, plistBytes)
		}
	}
	if !hasCall(*calls, "launchctl", "bootstrap", usersvc.LaunchdDomain(), plistPath) {
		t.Errorf("missing launchctl bootstrap: %v", *calls)
	}
}

func decodeUTF16LEBOM(t *testing.T, b []byte) string {
	t.Helper()
	if len(b) < 2 || b[0] != 0xFF || b[1] != 0xFE {
		t.Fatalf("missing UTF-16 LE BOM: got prefix %x", b[:min(len(b), 4)])
	}
	body := b[2:]
	if len(body)%2 != 0 {
		t.Fatalf("odd UTF-16 LE byte length: %d", len(body))
	}
	u := make([]uint16, len(body)/2)
	for i := range u {
		u[i] = binary.LittleEndian.Uint16(body[i*2:])
	}
	return string(utf16.Decode(u))
}

func TestUpInstallsSchtasksWindows(t *testing.T) {
	_, state := statusEnv(t)
	calls := stubUpOS(t, "windows")

	var out, errb strings.Builder
	if code := runUp([]string{"--port", "22879", "--no-open"}, &out, &errb); code != 0 {
		t.Fatalf("up windows exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"✔ tunn up", "schtasks"} {
		if !strings.Contains(got, want) {
			t.Errorf("up windows output missing %q:\n%s", want, got)
		}
	}
	taskXML := usersvc.TaskXMLPath(state, upUnitName)
	if !strings.Contains(filepath.Base(taskXML), upUnitName) {
		t.Errorf("task XML basename %q does not contain %q", filepath.Base(taskXML), upUnitName)
	}
	rawXML, err := os.ReadFile(taskXML)
	if err != nil {
		t.Fatalf("read task XML %s: %v", taskXML, err)
	}
	xmlText := decodeUTF16LEBOM(t, rawXML)
	for _, want := range []string{"_up", "--port 22879", "--log", "up.log", "tunn up"} {
		if !strings.Contains(xmlText, want) {
			t.Errorf("task XML missing %q:\n%s", want, xmlText)
		}
	}
	if !hasCall(*calls, "schtasks", "/Create", "/TN", upUnitName, "/XML", taskXML, "/F") {
		t.Errorf("missing schtasks /Create call: %v", *calls)
	}
	if !hasCall(*calls, "schtasks", "/Run", "/TN", upUnitName) {
		t.Errorf("missing schtasks /Run call: %v", *calls)
	}
}

// `tunn down` restores the PAC (using web-pac.json) and removes `tunn-up`.
func TestDownRestoresPACAndUninstallsLinux(t *testing.T) {
	home, _ := statusEnv(t)
	calls := stubUpOS(t, "linux")
	unit := usersvc.UnitPath(home, upUnitName)
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveUpState(upStatePath(), upState{Port: 22879}); err != nil {
		t.Fatal(err)
	}
	upRestorePAC = func(path string) ([]string, []string, error) {
		if filepath.Base(path) != "web-pac.json" {
			t.Errorf("restore path = %q, want basename web-pac.json", path)
		}
		return []string{"Wi-Fi"}, nil, nil
	}

	var errb strings.Builder
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("down exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := errb.String()
	for _, want := range []string{"restored system PAC on Wi-Fi", "stopped and disabled " + upUnitName, "removed " + unit, "tunn down"} {
		if !strings.Contains(got, want) {
			t.Errorf("down output missing %q:\n%s", want, got)
		}
	}
	if usersvc.FileExists(unit) {
		t.Errorf("unit file still present after down")
	}
	if usersvc.FileExists(upStatePath()) {
		t.Errorf("up.json still present after down")
	}
	if !hasCall(*calls, "systemctl", "--user", "disable", "--now", upUnitName) {
		t.Errorf("down did not disable %s: %v", upUnitName, *calls)
	}
}

func TestDownDarwin(t *testing.T) {
	home, _ := statusEnv(t)
	calls := stubUpOS(t, "darwin")
	plistPath := usersvc.PlistPath(home, upLaunchLabel)
	if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plistPath, []byte("<plist/>\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveUpState(upStatePath(), upState{Port: 22879}); err != nil {
		t.Fatal(err)
	}
	upRestorePAC = func(string) ([]string, []string, error) {
		return []string{"Wi-Fi"}, nil, nil
	}

	var errb strings.Builder
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("down darwin exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	job := usersvc.LaunchdDomain() + "/" + upLaunchLabel
	got := errb.String()
	for _, want := range []string{"restored system PAC on Wi-Fi", "booted out " + job, "removed " + plistPath, "tunn down"} {
		if !strings.Contains(got, want) {
			t.Errorf("down darwin output missing %q:\n%s", want, got)
		}
	}
	if usersvc.FileExists(plistPath) {
		t.Error("plist still present after down")
	}
	if usersvc.FileExists(upStatePath()) {
		t.Error("up.json still present after down")
	}
	if !hasCall(*calls, "launchctl", "bootout", job) {
		t.Errorf("missing launchctl bootout call: %v", *calls)
	}
}

func TestDownWindows(t *testing.T) {
	_, state := statusEnv(t)
	calls := stubUpOS(t, "windows")
	taskXML := usersvc.TaskXMLPath(state, upUnitName)
	if err := os.MkdirAll(filepath.Dir(taskXML), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskXML, []byte("xml"), 0o644); err != nil {
		t.Fatal(err)
	}
	upRestorePAC = func(string) ([]string, []string, error) {
		return []string{"Internet Settings"}, nil, nil
	}

	var errb strings.Builder
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("down windows exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := errb.String()
	for _, want := range []string{"restored system PAC on Internet Settings", "deleted scheduled task " + upUnitName, "removed " + taskXML, "tunn down"} {
		if !strings.Contains(got, want) {
			t.Errorf("down windows output missing %q:\n%s", want, got)
		}
	}
	if usersvc.FileExists(taskXML) {
		t.Error("task XML still present after down")
	}
	if !hasCall(*calls, "schtasks", "/Delete", "/TN", upUnitName, "/F") {
		t.Errorf("missing schtasks /Delete call: %v", *calls)
	}
}

func TestDownIdempotent(t *testing.T) {
	statusEnv(t)
	stubUpOS(t, "linux")
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	var errb strings.Builder
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("down exit = %d, want 0", code)
	}
	if !strings.Contains(errb.String(), "already down") {
		t.Errorf("down output = %q", errb.String())
	}
}

// startTestUpServer starts serveUp on 127.0.0.1:0 with stubbed signal & PAC
// seams and returns the bound host:port, a cancel func, and the exit code chan.
func startTestUpServer(t *testing.T, foreground bool, onShutdown ...func()) (addr string, cancel context.CancelFunc, done <-chan int, signalStarts *atomic.Int32) {
	t.Helper()
	signalStarts = &atomic.Int32{}
	upRunSignal = func(ctx context.Context, cfg dialcli.SignalProxyConfig) error {
		signalStarts.Add(1)
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }
	upFetchExitNodes = func(context.Context, string) ([]exitNodeInfo, error) { return nil, nil }

	var shutdownFn func()
	if len(onShutdown) > 0 {
		shutdownFn = onShutdown[0]
	}

	ctx, cancelFn := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		doneCh <- serveUp(ctx, upDaemonConfig{
			Addr:       "127.0.0.1:0",
			Relay:      "127.0.0.1:9",
			LogPath:    upLogPath(),
			Foreground: foreground,
			OnReady:    func(bound string) { readyCh <- bound },
			OnShutdown: shutdownFn,
		}, &strings.Builder{})
	}()

	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancelFn()
		t.Fatal("serveUp did not become ready")
	}
	t.Cleanup(func() {
		cancelFn()
		select {
		case <-finished:
		case <-time.After(5 * time.Second):
		}
	})
	return addr, cancelFn, doneCh, signalStarts
}

// Foreground lifecycle: web_enabled starts false, POST /v1/web flips proxy
// forwarding (403 while off), `/` and `/v1/*` answer in every state, `_signal`
// is never restarted, and PAC restore happens on shutdown.
func TestUpForegroundLifecycleAndToggle(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)

	var applied, restored atomic.Int32
	upApplyPAC = func(pacURL, statePath string) (sysproxy.ApplyResult, error) {
		applied.Add(1)
		if filepath.Base(statePath) != "web-pac.json" {
			t.Errorf("statePath = %q, want web-pac.json", statePath)
		}
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	upRestorePAC = func(statePath string) ([]string, []string, error) {
		restored.Add(1)
		return []string{"Wi-Fi"}, nil, nil
	}
	upLoadPACState = func(string) (sysproxy.State, bool, error) {
		return sysproxy.State{}, false, nil
	}

	addr, cancel, done, signalStarts := startTestUpServer(t, true)
	baseURL := "http://" + addr

	// 1. Starts with web.enabled=false in prefs.json and port-only up.json persisted.
	st, ok, err := loadUpState(upStatePath())
	if err != nil || !ok || st.Port <= 0 {
		t.Fatalf("initial up.json = (%+v, %v, %v), want valid port", st, ok, err)
	}
	if rawUp, err := os.ReadFile(upStatePath()); err == nil && strings.Contains(string(rawUp), "web_enabled") {
		t.Fatalf("up.json must not contain web_enabled: %s", rawUp)
	}
	if p, err := prefs.Load(env.DataDir()); err != nil || p.Web.Enabled {
		t.Fatalf("initial prefs.json = (%+v, %v), want web.enabled=false", p, err)
	}
	if applied.Load() != 0 {
		t.Fatalf("ApplyPAC called %d times on first run, want 0", applied.Load())
	}

	// 2. UI, PAC, and LocalAPI all answer 200 while web proxy is OFF, and
	// every bundled script/stylesheet referenced by / is served non-empty.
	for _, path := range []string{"/", "/proxy.pac", "/v1/status", "/v1/logs"} {
		resp, err := http.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("GET %s status = %d, want 200", path, resp.StatusCode)
		}
	}
	t.Run("webui", func(t *testing.T) {
		indexResp, err := http.Get(baseURL + "/")
		if err != nil {
			t.Fatalf("GET /: %v", err)
		}
		indexBytes, err := io.ReadAll(indexResp.Body)
		indexResp.Body.Close()
		if err != nil {
			t.Fatalf("read GET /: %v", err)
		}
		indexHTML := string(indexBytes)

		sub, err := fs.Sub(uiFS, "webui/dist")
		if err != nil {
			t.Fatalf("fs.Sub(uiFS, webui/dist): %v", err)
		}
		if !hasWebUIBundle(sub) {
			if indexResp.StatusCode != http.StatusOK {
				t.Errorf("GET / placeholder status = %d, want 200", indexResp.StatusCode)
			}
			if ct := indexResp.Header.Get("Content-Type"); !strings.Contains(ct, "text/html") {
				t.Errorf("GET / placeholder Content-Type = %q, want text/html", ct)
			}
			if cc := indexResp.Header.Get("Cache-Control"); cc != "no-store" {
				t.Errorf("GET / placeholder Cache-Control = %q, want no-store", cc)
			}
			if !strings.Contains(indexHTML, "make webui") {
				t.Errorf("GET / placeholder body missing 'make webui' hint: %q", indexHTML)
			}
			t.Skip("embedded webui bundle not built; skipping asset assertions (run make webui)")
		}

		if !strings.Contains(indexHTML, `id="root"`) {
			t.Errorf("GET / body missing id=\"root\" React mount point")
		}
		scriptRe := regexp.MustCompile(`<script\b[^>]*\bsrc="([^"]+)"`)
		linkRe := regexp.MustCompile(`<link\b[^>]*\bhref="([^"]+)"`)
		scriptMatches := scriptRe.FindAllStringSubmatch(indexHTML, -1)
		if len(scriptMatches) == 0 {
			t.Fatalf("GET / body referenced no <script src=...> assets")
		}
		var assets []string
		for _, m := range scriptMatches {
			assets = append(assets, m[1])
		}
		for _, m := range linkRe.FindAllStringSubmatch(indexHTML, -1) {
			assets = append(assets, m[1])
		}
		for _, asset := range assets {
			r, err := http.Get(baseURL + asset)
			if err != nil {
				t.Fatalf("GET %s: %v", asset, err)
			}
			b, err := io.ReadAll(r.Body)
			r.Body.Close()
			if err != nil {
				t.Fatalf("read GET %s: %v", asset, err)
			}
			if r.StatusCode != http.StatusOK || len(b) == 0 {
				t.Errorf("GET %s status = %d len = %d, want 200 non-empty", asset, r.StatusCode, len(b))
			}
		}
	})

	// 3. Port 22879 (panel) rejects proxy requests with 403, while the unified
	// proxy port (22880) always forwards *.tunn even when System PAC is OFF.
	t.Setenv("TUNN_SSH", "/nonexistent-ssh-for-test")
	panelProxyClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: addr}),
		},
		Timeout: 2 * time.Second,
	}
	resp, err := panelProxyClient.Get("http://box.tunn:8080/hello")
	if err != nil {
		t.Fatalf("proxied GET to panel port: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("proxied GET to panel port status = %d, want 403", resp.StatusCode)
	}

	stResp, err := http.Get(baseURL + "/v1/status")
	if err != nil {
		t.Fatalf("GET /v1/status: %v", err)
	}
	var initRep statusReport
	if err := json.NewDecoder(stResp.Body).Decode(&initRep); err != nil {
		stResp.Body.Close()
		t.Fatalf("decode /v1/status: %v", err)
	}
	stResp.Body.Close()
	if initRep.Device.Exit == nil || initRep.Device.Exit.Listen == "" {
		t.Fatalf("status device.exit = %+v, want non-empty listen", initRep.Device.Exit)
	}
	unifiedProxyClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: initRep.Device.Exit.Listen}),
		},
		Timeout: 2 * time.Second,
	}
	resp, err = unifiedProxyClient.Get("http://box.tunn:8080/hello")
	if err != nil {
		t.Fatalf("proxied GET to unified proxy while PAC off: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		t.Fatalf("unified proxy *.tunn while PAC off returned 403, want forwarding attempt (e.g. 502)")
	}

	// 4. POST /v1/web {"enabled":true} applies System PAC.
	postToggle := func(enabled bool) webToggleResp {
		t.Helper()
		body := fmt.Sprintf(`{"enabled":%v}`, enabled)
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/web", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/web(%v): %v", enabled, err)
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(r.Body)
			t.Fatalf("POST /v1/web(%v) status = %d: %s", enabled, r.StatusCode, b)
		}
		var out webToggleResp
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatalf("decode toggle resp: %v", err)
		}
		return out
	}

	onResp := postToggle(true)
	if !onResp.Enabled || onResp.PACState != "active" || applied.Load() != 1 {
		t.Fatalf("toggle on resp = %+v, applied = %d", onResp, applied.Load())
	}
	if p, err := prefs.Load(env.DataDir()); err != nil || !p.Web.Enabled {
		t.Fatalf("prefs.json after enable = (%+v, %v), want web.enabled=true", p, err)
	}

	// While System PAC is ON, unified proxy continues forwarding *.tunn.
	resp, err = unifiedProxyClient.Get("http://box.tunn:8080/hello")
	if err != nil {
		t.Fatalf("proxied GET while on: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		t.Fatalf("proxied GET while on returned 403, want forwarding attempt (e.g. 502)")
	}

	// 5. POST /v1/web {"enabled":false} restores System PAC; unified proxy still forwards *.tunn.
	offResp := postToggle(false)
	if offResp.Enabled || offResp.PACState != "off" || restored.Load() != 1 {
		t.Fatalf("toggle off resp = %+v, restored = %d", offResp, restored.Load())
	}
	resp, err = unifiedProxyClient.Get("http://box.tunn:8080/hello")
	if err != nil {
		t.Fatalf("proxied GET after PAC disable: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode == http.StatusForbidden {
		t.Fatalf("unified proxy *.tunn after PAC disable returned 403, want forwarding attempt (e.g. 502)")
	}

	// 6. `/` and `/v1/status` still answer, and `_signal` was never restarted.
	if resp, err := http.Get(baseURL + "/v1/status"); err != nil || resp.StatusCode != 200 {
		t.Fatalf("GET /v1/status after disable failed: %v", err)
	} else {
		resp.Body.Close()
	}
	if got := signalStarts.Load(); got != 1 {
		t.Fatalf("signal supervisor started %d times, want 1 (must not restart on toggle)", got)
	}

	// 7. Shutdown restores PAC.
	cancel()
	if code := <-done; code != 0 {
		t.Fatalf("serveUp exit = %d, want 0", code)
	}
	if restored.Load() < 2 {
		t.Errorf("RestorePAC calls = %d, want >= 2 (toggle off + shutdown)", restored.Load())
	}
}

// Conflict when enabling web proxy reports PACState="conflict" and Conflicts in
// both POST /v1/web and GET /v1/status.
func TestUpConflictReportsConflicts(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)
	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{
			Conflicts: []sysproxy.Conflict{
				{Target: "Wi-Fi", Kind: "http", Detail: "HTTP proxy already enabled (127.0.0.1:7890)"},
			},
		}, nil
	}
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }

	addr, _, _, _ := startTestUpServer(t, true)
	baseURL := "http://" + addr

	resp, err := http.Post(baseURL+"/v1/web", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var toggle webToggleResp
	if err := json.NewDecoder(resp.Body).Decode(&toggle); err != nil {
		t.Fatal(err)
	}
	if toggle.PACState != "conflict" || len(toggle.Conflicts) != 1 || toggle.Conflicts[0].Target != "Wi-Fi" {
		t.Fatalf("toggle conflict resp = %+v, want conflict + Wi-Fi conflict", toggle)
	}

	// GET /v1/status reflects the same conflict.
	sresp, err := http.Get(baseURL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer sresp.Body.Close()
	var rep statusReport
	if err := json.NewDecoder(sresp.Body).Decode(&rep); err != nil {
		t.Fatal(err)
	}
	if rep.Device.PACState != "conflict" || len(rep.Device.Conflicts) != 1 || rep.Device.Conflicts[0].Target != "Wi-Fi" {
		t.Fatalf("status device = %+v, want conflict + Wi-Fi conflict", rep.Device)
	}
}

func TestRelayHostForPAC(t *testing.T) {
	t.Parallel()
	cases := []struct {
		relay string
		want  string
	}{
		{"", upDefaultRelay},
		{"   ", upDefaultRelay},
		{"tunn.sh", "tunn.sh"},
		{"tunn.sh:22", "tunn.sh"},
		{"relay.example.com:2222", "relay.example.com"},
		{"[2001:db8::1]:2222", "2001:db8::1"},
		{"[2001:db8::1]", "2001:db8::1"},
	}
	for _, tc := range cases {
		if got := relayHostForPAC(tc.relay); got != tc.want {
			t.Errorf("relayHostForPAC(%q) = %q, want %q", tc.relay, got, tc.want)
		}
	}
}

// If ApplyPAC or RestorePAC fails, POST /v1/web returns 500 without mutating
// proxy state, rt.webEnabled, or up.json.
func TestUpWebTogglePACErrorKeepsStateCoherent(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)

	var applyErr error
	var restoreErr error
	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		if applyErr != nil {
			return sysproxy.ApplyResult{}, applyErr
		}
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	upRestorePAC = func(string) ([]string, []string, error) {
		if restoreErr != nil {
			return nil, nil, restoreErr
		}
		return []string{"Wi-Fi"}, nil, nil
	}

	addr, _, _, _ := startTestUpServer(t, true)
	baseURL := "http://" + addr
	proxyURL, _ := url.Parse(baseURL)
	proxyClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}

	// 1. Enable fails with PAC error -> 500, stays disabled everywhere.
	applyErr = errors.New("networksetup failed")
	resp, err := http.Post(baseURL+"/v1/web", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("POST /v1/web enable on PAC err status = %d, want 500", resp.StatusCode)
	}

	// Status reports web_enabled=false.
	sresp, err := http.Get(baseURL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	var rep statusReport
	if err := json.NewDecoder(sresp.Body).Decode(&rep); err != nil {
		sresp.Body.Close()
		t.Fatal(err)
	}
	sresp.Body.Close()
	if rep.Device.WebEnabled {
		t.Fatal("status web_enabled = true after failed enable, want false")
	}

	// prefs.json still has web.enabled=false.
	if p, err := prefs.Load(env.DataDir()); err != nil || p.Web.Enabled {
		t.Fatalf("prefs.json after failed enable = (%+v, %v), want web.enabled=false", p, err)
	}

	// Unified proxy still accepts *.tunn forwarding (not 403; fails dialing box.tunn with 502).
	if rep.Device.Exit != nil && rep.Device.Exit.Listen != "" {
		unifiedURL, _ := url.Parse("http://" + rep.Device.Exit.Listen)
		unifiedClient := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(unifiedURL)}}
		presp, err := unifiedClient.Get("http://box.tunn/")
		if err != nil {
			t.Fatal(err)
		}
		presp.Body.Close()
		if presp.StatusCode == http.StatusForbidden {
			t.Fatalf("unified proxy status after failed enable = 403, want forwarding attempt (non-403)")
		}
	}

	// 2. Now enable succeeds, then disable fails with RestorePAC error -> 500, stays enabled everywhere.
	applyErr = nil
	resp, err = http.Post(baseURL+"/v1/web", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/web enable status = %d, want 200", resp.StatusCode)
	}

	restoreErr = errors.New("restore failed")
	resp, err = http.Post(baseURL+"/v1/web", "application/json", strings.NewReader(`{"enabled":false}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("POST /v1/web disable on PAC err status = %d, want 500", resp.StatusCode)
	}

	// Status still reports web_enabled=true and active PAC.
	sresp, err = http.Get(baseURL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	rep = statusReport{}
	if err := json.NewDecoder(sresp.Body).Decode(&rep); err != nil {
		sresp.Body.Close()
		t.Fatal(err)
	}
	sresp.Body.Close()
	if !rep.Device.WebEnabled || rep.Device.PACState != "active" {
		t.Fatalf("status after failed disable = (web_enabled=%v, pac_state=%q), want (true, active)",
			rep.Device.WebEnabled, rep.Device.PACState)
	}

	// prefs.json still has web.enabled=true.
	if p, err := prefs.Load(env.DataDir()); err != nil || !p.Web.Enabled {
		t.Fatalf("prefs.json after failed disable = (%+v, %v), want web.enabled=true", p, err)
	}

	// Panel port rejects proxy requests with 403.
	presp, err := proxyClient.Get("http://box.tunn/")
	if err != nil {
		t.Fatal(err)
	}
	presp.Body.Close()
	if presp.StatusCode != http.StatusForbidden {
		t.Fatalf("panel port proxy status = %d, want 403", presp.StatusCode)
	}

	// Clear restoreErr so test cleanup teardown restores cleanly.
	restoreErr = nil
}

// Teardown drains an in-flight POST /v1/web handler and acquires webMu before
// running the final upRestorePAC, so shutdown cannot be raced by a concurrent
// enable re-applying the PAC after restore.
func TestUpTeardownDrainsInFlightWebToggleBeforeRestorePAC(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)

	var mu sync.Mutex
	var events []string
	applyEntered := make(chan struct{})
	applyRelease := make(chan struct{})

	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		close(applyEntered)
		<-applyRelease
		mu.Lock()
		events = append(events, "apply-done")
		mu.Unlock()
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	upRestorePAC = func(string) ([]string, []string, error) {
		mu.Lock()
		events = append(events, "restore")
		mu.Unlock()
		return []string{"Wi-Fi"}, nil, nil
	}

	shutdownEntered := make(chan struct{})
	addr, cancel, done, _ := startTestUpServer(t, true, func() { close(shutdownEntered) })
	baseURL := "http://" + addr

	toggleDone := make(chan error, 1)
	go func() {
		resp, err := http.Post(baseURL+"/v1/web", "application/json", strings.NewReader(`{"enabled":true}`))
		if err != nil {
			toggleDone <- err
			return
		}
		resp.Body.Close()
		toggleDone <- nil
	}()

	select {
	case <-applyEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for in-flight upApplyPAC")
	}

	// Trigger shutdown while POST /v1/web is still inside upApplyPAC.
	cancel()
	select {
	case <-shutdownEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for serveUp to enter Shutdown")
	}
	mu.Lock()
	earlyEvents := append([]string(nil), events...)
	mu.Unlock()
	if len(earlyEvents) != 0 {
		t.Fatalf("teardown ran %v while POST /v1/web was still in flight", earlyEvents)
	}

	close(applyRelease)
	if err := <-toggleDone; err != nil {
		t.Fatalf("in-flight POST /v1/web error: %v", err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("serveUp exit = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serveUp did not finish after releasing in-flight handler")
	}

	mu.Lock()
	gotEvents := append([]string(nil), events...)
	mu.Unlock()
	if len(gotEvents) != 2 || gotEvents[0] != "apply-done" || gotEvents[1] != "restore" {
		t.Fatalf("event order = %v, want [apply-done restore]", gotEvents)
	}
}

// PAC restore happens on both SIGINT and SIGTERM in `tunn up -f`.
func TestUpRestoresPACOnSIGINTAndSIGTERM(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX SIGINT/SIGTERM self-signal test")
	}
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{
		{"SIGINT", syscall.SIGINT},
		{"SIGTERM", syscall.SIGTERM},
	} {
		t.Run(tc.name, func(t *testing.T) {
			statusEnv(t)
			saveUpSeams(t)

			var restored atomic.Int32
			upRestorePAC = func(string) ([]string, []string, error) {
				restored.Add(1)
				return []string{"Wi-Fi"}, nil, nil
			}
			upRunSignal = func(ctx context.Context, cfg dialcli.SignalProxyConfig) error {
				<-ctx.Done()
				return ctx.Err()
			}
			upIsHeadless = func() bool { return true }

			// Pick a free loopback port.
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			port := ln.Addr().(*net.TCPAddr).Port
			ln.Close()
			addr := fmt.Sprintf("127.0.0.1:%d", port)

			done := make(chan int, 1)
			go func() {
				var out, errb strings.Builder
				done <- runUp([]string{"-f", "--no-open", "--port", fmt.Sprintf("%d", port)}, &out, &errb)
			}()

			waitFor(t, func() bool { return probeUp(addr) })

			if err := signalSelf(tc.sig); err != nil {
				t.Fatalf("kill %s: %v", tc.name, err)
			}
			select {
			case code := <-done:
				if code != 0 {
					t.Fatalf("runUp -f exit on %s = %d, want 0", tc.name, code)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("runUp -f did not exit after %s", tc.name)
			}
			if restored.Load() == 0 {
				t.Errorf("RestorePAC was not called on %s", tc.name)
			}
		})
	}
}

// LocalAPI security: 403 on foreign Host and on cross-site POST /v1/*.
func TestLocalAPISecurityHostAndCSRF(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)
	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) { return sysproxy.ApplyResult{}, nil }
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }

	addr, _, _, _ := startTestUpServer(t, true)
	_, portStr, _ := net.SplitHostPort(addr)
	baseURL := "http://" + addr

	// Foreign Host on GET / and GET /v1/status -> 403.
	for _, path := range []string{"/", "/v1/status", "/v1/logs"} {
		req, _ := http.NewRequest(http.MethodGet, baseURL+path, nil)
		req.Host = "evil.example:" + portStr
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("GET %s foreign host: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Errorf("GET %s foreign host status = %d, want 403", path, resp.StatusCode)
		}
	}

	// localhost:<port> Host is allowed.
	req, _ := http.NewRequest(http.MethodGet, baseURL+"/v1/status", nil)
	req.Host = "localhost:" + portStr
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /v1/status localhost host status = %d, want 200", resp.StatusCode)
	}

	// Cross-site POST /v1/web -> 403.
	postCases := []struct {
		name   string
		origin string
		sfs    string
		want   int
	}{
		{"cross-site Sec-Fetch-Site", "", "cross-site", http.StatusForbidden},
		{"foreign Origin", "https://evil.example", "", http.StatusForbidden},
		{"wrong-port Origin", "http://127.0.0.1:9999", "", http.StatusForbidden},
		{"null Origin", "null", "", http.StatusForbidden},
		{"same-origin Sec-Fetch-Site", "", "same-origin", http.StatusOK},
		{"matching 127.0.0.1 Origin", "http://127.0.0.1:" + portStr, "", http.StatusOK},
		{"matching localhost Origin", "http://localhost:" + portStr, "", http.StatusOK},
		{"non-browser no Origin no SFS", "", "", http.StatusOK},
	}
	for _, tc := range postCases {
		t.Run(tc.name, func(t *testing.T) {
			r, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/web", strings.NewReader(`{"enabled":false}`))
			r.Header.Set("Content-Type", "application/json")
			if tc.origin != "" {
				r.Header.Set("Origin", tc.origin)
			}
			if tc.sfs != "" {
				r.Header.Set("Sec-Fetch-Site", tc.sfs)
			}
			res, err := http.DefaultClient.Do(r)
			if err != nil {
				t.Fatal(err)
			}
			res.Body.Close()
			if res.StatusCode != tc.want {
				t.Errorf("%s: status = %d, want %d", tc.name, res.StatusCode, tc.want)
			}
		})
	}
}

// GET /v1/status is byte-equal to `tunn status --json` when `_up` is running,
// and `tunn status --json` returns the same struct with device.running=false
// when `_up` is not running.
func TestStatusJSONByteEqualToLocalAPI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("status is Unix-only (device-only Windows build)")
	}
	statusEnv(t)
	saveUpSeams(t)
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }

	addr, cancel, done, _ := startTestUpServer(t, true)

	// Live: GET /v1/status vs `tunn status --json` must be byte-equal.
	resp, err := http.Get("http://" + addr + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	apiBytes, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}

	var out, errb bytes.Buffer
	_ = statusCmd([]string{"--json"}, &out, &errb)
	if !bytes.Equal(apiBytes, out.Bytes()) {
		t.Fatalf("tunn status --json != GET /v1/status:\napi: %s\ncli: %s", apiBytes, out.Bytes())
	}

	// Human output reports running device + log path.
	out.Reset()
	_ = statusCmd(nil, &out, &errb)
	for _, want := range []string{"device:  running (" + addr + ")", "up.log"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("human status missing %q:\n%s", want, out.String())
		}
	}

	// Stop `_up` and verify offline fallback reports device.running=false.
	cancel()
	<-done

	out.Reset()
	errb.Reset()
	if code := statusCmd([]string{"--json"}, &out, &errb); code != exitErr {
		t.Fatalf("offline status --json exit = %d, want %d", code, exitErr)
	}
	var rep statusReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("offline status --json invalid: %v\n%s", err, out.String())
	}
	if rep.Device.Running {
		t.Errorf("offline status device.running = true, want false")
	}
	if !strings.HasSuffix(rep.Device.LogPath, "up.log") {
		t.Errorf("offline status device.log_path = %q, want suffix up.log", rep.Device.LogPath)
	}
}

// GET /v1/logs snapshot and follow=1 SSE streaming.
func TestLocalAPILogsSnapshotAndSSE(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)
	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) { return sysproxy.ApplyResult{}, nil }
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }

	addr, _, _, _ := startTestUpServer(t, true)
	baseURL := "http://" + addr

	// Snapshot includes the startup line.
	resp, err := http.Get(baseURL + "/v1/logs?n=50")
	if err != nil {
		t.Fatal(err)
	}
	var snap struct {
		Lines []string `json:"lines"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&snap); err != nil {
		resp.Body.Close()
		t.Fatal(err)
	}
	resp.Body.Close()
	if len(snap.Lines) == 0 || !strings.Contains(strings.Join(snap.Lines, "\n"), "tunn up: listening on") {
		t.Fatalf("snapshot lines = %v, want startup line", snap.Lines)
	}

	// SSE follow=1 delivers initial lines and live toggle events.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, baseURL+"/v1/logs?n=10&follow=1", nil)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer sseResp.Body.Close()
	if ct := sseResp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("SSE Content-Type = %q, want text/event-stream", ct)
	}

	events := make(chan string, 32)
	go func() {
		sc := bufio.NewScanner(sseResp.Body)
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "data: ") {
				events <- strings.TrimPrefix(line, "data: ")
			}
		}
	}()

	// Wait for the initial startup event.
	select {
	case ev := <-events:
		if !strings.Contains(ev, "tunn up: listening on") {
			t.Errorf("first SSE event = %q, want startup line", ev)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for initial SSE event")
	}

	// Trigger a live log line via POST /v1/web.
	r, err := http.Post(baseURL+"/v1/web", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()

	deadline := time.After(3 * time.Second)
	for {
		select {
		case ev := <-events:
			if strings.Contains(ev, "system PAC enabled") {
				return
			}
		case <-deadline:
			t.Fatal("timed out waiting for live SSE event after POST /v1/web")
		}
	}
}

// `_up` hosts the persistent `_signal` Unix socket so `tunn dial` reuses it
// while `_up` runs, and removes the socket on teardown so `tunn dial` falls
// back to ephemeral `_signal` after `tunn down`.
func TestUpDaemonServesSignalAndFallbackAfterDown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a #!/bin/sh fake ssh script")
	}
	statusEnv(t)

	dir, err := os.MkdirTemp("", "uprt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("TUNN_RUNTIME", dir)
	t.Setenv("TUNN_SSH_443", "off")

	// Fake ssh answering SignalReq lines on stdin with a valid SignalResp so a
	// real dialcli caller can complete a signaling round-trip over `_up`'s socket.
	script := filepath.Join(t.TempDir(), "fakessh")
	fakeSSHBody := "#!/bin/sh\nid=0\nwhile IFS= read -r _line; do\n  id=$((id + 1))\n  printf '{\"id\":%d,\"ok\":true,\"payload\":{\"ok\":true}}\\n' \"$id\"\ndone\n"
	if err := os.WriteFile(script, []byte(fakeSSHBody), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TUNN_SSH", script)

	const relay = "127.0.0.1:9"

	saveUpSeams(t)
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	// upRunSignal stays the real dialcli.RunSignalProxyPersistent.

	ctx, cancel := context.WithCancel(context.Background())
	logBuf := &syncBuffer{}
	readyCh := make(chan string, 1)
	done := make(chan int, 1)
	go func() {
		done <- serveUp(ctx, upDaemonConfig{
			Addr:    "127.0.0.1:0",
			Relay:   relay,
			Log:     logBuf,
			LogPath: upLogPath(),
			OnReady: func(bound string) { readyCh <- bound },
		}, logBuf)
	}()

	var stopOnce sync.Once
	stopDaemon := func(onFail func(string, ...any)) {
		stopOnce.Do(func() {
			cancel()
			select {
			case code := <-done:
				if code != 0 {
					onFail("serveUp exit = %d, want 0\nlog:\n%s", code, logBuf.String())
				}
			case <-time.After(5 * time.Second):
				onFail("serveUp did not return after cancel\nlog:\n%s", logBuf.String())
			}
		})
	}
	// Register after saveUpSeams so LIFO cleanup cancels and drains serveUp
	// before applyUpSeams restores package-level seams.
	t.Cleanup(func() { stopDaemon(t.Errorf) })

	var addr string
	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatalf("serveUp did not start\nlog:\n%s", logBuf.String())
	}
	waitFor(t, func() bool { return probeUp(addr) })

	// Poll the persistent signal socket directly instead of calling WarmSignal:
	// WarmSignal mutates state (unlinking the socket before attempting a spawn)
	// and can race with `_up` binding its listener.
	waitForUpSignalSocket(t, dir, logBuf)

	// Both LocalAPI and persistent signal socket are live simultaneously.
	if !probeUp(addr) {
		t.Fatal("LocalAPI not serving")
	}

	// Exercise the real `tunn dial` caller path: a signaling request through
	// dialcli.Transport must reuse `_up`'s socket and complete end-to-end.
	tr := dialcli.NewTransport(dialcli.TransportConfig{
		Relay:  relay,
		Target: "peer",
		SSH:    []string{script},
	})
	rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer rcancel()
	resp, err := tr.Relay(rctx, proto.RelayReq{})
	if err != nil {
		t.Fatalf("dialcli Relay over _up signal socket failed: %v", err)
	}
	if !resp.OK {
		t.Fatalf("dialcli Relay resp.OK = false, want true (%+v)", resp)
	}

	// Tear down `_up`: listener closes and signal socket is removed.
	stopDaemon(t.Fatalf)

	if probeUp(addr) {
		t.Error("LocalAPI still serving after teardown")
	}
	sockGlob := filepath.Join(dir, "signal-*.sock")
	if matches, _ := filepath.Glob(sockGlob); len(matches) != 0 {
		t.Errorf("signal socket not removed after teardown: %v", matches)
	}

	// After teardown, the `tunn dial` caller path must fall back to attempting
	// to spawn an ephemeral `tunn _signal` (which fails here in defaultSignalExec
	// because the test binary is not named `tunn`).
	if err := dialcli.WarmSignal(rctx, relay); err == nil {
		t.Fatal("WarmSignal succeeded after teardown; expected fallback spawn attempt")
	} else if !strings.Contains(err.Error(), "not the tunn client binary") {
		t.Fatalf("WarmSignal after teardown err = %v, want fallback spawn error", err)
	}
	if _, err := tr.Relay(rctx, proto.RelayReq{}); err == nil {
		t.Fatal("dialcli Relay succeeded after teardown; expected fallback spawn attempt")
	} else if !strings.Contains(err.Error(), "not the tunn client binary") {
		t.Fatalf("dialcli Relay after teardown err = %v, want fallback spawn error", err)
	}
}

// waitForUpSignalSocket polls until a persistent signal-*.sock in dir is bound
// and accepts a Unix connection, without invoking dialcli.WarmSignal.
func waitForUpSignalSocket(t *testing.T, dir string, logBuf *syncBuffer) {
	t.Helper()
	glob := filepath.Join(dir, "signal-*.sock")
	dialable := func() bool {
		matches, err := filepath.Glob(glob)
		if err != nil {
			return false
		}
		for _, p := range matches {
			conn, err := net.DialTimeout("unix", p, 200*time.Millisecond)
			if err == nil {
				_ = conn.Close()
				return true
			}
		}
		return false
	}
	if dialable() {
		return
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(15 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if dialable() {
				return
			}
		case <-timer.C:
			t.Fatalf("timed out waiting for dialable signal socket matching %s\nlog:\n%s", glob, logBuf.String())
		}
	}
}

func TestUpDaemonLogFlag(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)

	detached := 0
	upDetachConsole = func() { detached++ }
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	upRunSignal = func(ctx context.Context, cfg dialcli.SignalProxyConfig) error {
		return nil // clean exit triggers immediate return from serveUp
	}

	// Pick a free loopback port.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := fmt.Sprintf("%d", ln.Addr().(*net.TCPAddr).Port)
	ln.Close()

	logPath := filepath.Join(t.TempDir(), "nested", "up.log")
	var errb strings.Builder
	code := runUpDaemon([]string{"--port", port, "--log", logPath}, &errb)
	if code != 0 {
		t.Fatalf("runUpDaemon exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if detached != 1 {
		t.Errorf("upDetachConsole called %d times, want 1", detached)
	}
	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read log file: %v", err)
	}
	if !strings.Contains(string(data), "tunn up: listening on http://127.0.0.1:"+port) {
		t.Errorf("log file missing startup line: %q", string(data))
	}

	// Verify that a signal error is also captured in the log file.
	upRunSignal = func(ctx context.Context, cfg dialcli.SignalProxyConfig) error {
		return errors.New("boom")
	}
	if code := runUpDaemon([]string{"--port", port, "--log", logPath}, &errb); code != exitErr {
		t.Fatalf("runUpDaemon on signal err = %d, want %d", code, exitErr)
	}
	data, err = os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "boom") {
		t.Errorf("log file missing error line: %q", string(data))
	}
}

func TestUpRewriteAPIAndPersistence(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)

	upApplyPAC = func(pacURL, statePath string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	upLoadPACState = func(string) (sysproxy.State, bool, error) { return sysproxy.State{}, false, nil }

	// Seed non-web prefs to ensure /v1/web and /v1/web/rewrite preserve them.
	seed := prefs.Prefs{
		SSHConfig:  false,
		Skill:      true,
		AutoUpdate: false,
		SSH443:     true,
		Web: prefs.WebPrefs{
			Enabled: false,
			Rewrite: map[string]bool{
				"laptop.tunn:5173": true,
			},
		},
	}
	if err := prefs.Save(env.DataDir(), seed); err != nil {
		t.Fatal(err)
	}

	addr, _, _, _ := startTestUpServer(t, false)
	baseURL := "http://" + addr

	// 1. Initial GET /v1/status reflects persisted rewrite rules.
	getStatus := func() statusReport {
		t.Helper()
		resp, err := http.Get(baseURL + "/v1/status")
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var rep statusReport
		if err := json.NewDecoder(resp.Body).Decode(&rep); err != nil {
			t.Fatal(err)
		}
		return rep
	}
	rep := getStatus()
	if !reflect.DeepEqual(rep.Device.Rewrite, map[string]bool{"laptop.tunn:5173": true}) {
		t.Fatalf("initial status rewrite = %v, want {laptop.tunn:5173: true}", rep.Device.Rewrite)
	}

	// 2. CSRF / cross-site POST to /v1/web/rewrite is rejected with 403.
	csrfReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/web/rewrite", strings.NewReader(`{"default":true}`))
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfResp, err := http.DefaultClient.Do(csrfReq)
	if err != nil {
		t.Fatal(err)
	}
	csrfResp.Body.Close()
	if csrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site POST /v1/web/rewrite status = %d, want 403", csrfResp.StatusCode)
	}

	// 3. Invalid origin returns 400.
	postRewrite := func(body string) (*http.Response, webRewriteResp) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/web/rewrite", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var out webRewriteResp
		if r.StatusCode == http.StatusOK {
			_ = json.NewDecoder(r.Body).Decode(&out)
		}
		return r, out
	}
	badResp, _ := postRewrite(`{"origin":"example.com:80","enabled":true}`)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid origin status = %d, want 400", badResp.StatusCode)
	}

	// 4. Enable wildcard default + add explicit false override + remove previous origin.
	r, out := postRewrite(`{"default":true,"origin":"Dev.TUNN:3000","enabled":false}`)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/web/rewrite status = %d, want 200", r.StatusCode)
	}
	wantRules := map[string]bool{
		"*":                true,
		"laptop.tunn:5173": true,
		"dev.tunn:3000":    false,
	}
	if !reflect.DeepEqual(out.Rewrite, wantRules) {
		t.Fatalf("rewrite resp = %v, want %v", out.Rewrite, wantRules)
	}

	r, out = postRewrite(`{"origin":"laptop.tunn:5173","remove":true}`)
	r.Body.Close()
	if r.StatusCode != http.StatusOK {
		t.Fatalf("remove origin status = %d, want 200", r.StatusCode)
	}
	wantRules = map[string]bool{
		"*":             true,
		"dev.tunn:3000": false,
	}
	if !reflect.DeepEqual(out.Rewrite, wantRules) {
		t.Fatalf("after remove = %v, want %v", out.Rewrite, wantRules)
	}

	// 5. Verify prefs.json persisted rewrite rules and preserved SSHConfig/Skill/AutoUpdate/SSH443.
	loaded, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatal(err)
	}
	if loaded.SSHConfig != false || loaded.Skill != true || loaded.AutoUpdate != false || loaded.SSH443 != true {
		t.Fatalf("non-web prefs clobbered: %+v", loaded)
	}
	if !reflect.DeepEqual(loaded.Web.Rewrite, wantRules) {
		t.Fatalf("persisted Web.Rewrite = %v, want %v", loaded.Web.Rewrite, wantRules)
	}

	// 6. localDeviceStatus reads WebEnabled and Rewrite from prefs.json when daemon is not running.
	ds := localDeviceStatus()
	if !reflect.DeepEqual(ds.Rewrite, wantRules) {
		t.Fatalf("localDeviceStatus.Rewrite = %v, want %v", ds.Rewrite, wantRules)
	}
}

func TestUpRewritePromptAndOpenRedirectValidation(t *testing.T) {
	statusEnv(t)

	rt := &upRuntime{
		addr:    "127.0.0.1:22879",
		port:    22879,
		prompts: make(map[string]rewritePrompt),
	}

	// Open-redirect / non-.tunn / https / userinfo URLs must be rejected.
	for _, badURL := range []string{
		"https://laptop.tunn:5173/",
		"http://evil.com/",
		"http://user:pass@laptop.tunn:5173/",
		"javascript:alert(1)",
		"http://a.b.tunn:5173/",
		"",
	} {
		if got := rt.recordRewritePrompt(webproxy.HostRejection{
			Origin: "laptop.tunn:5173",
			URL:    badURL,
			Status: 403,
		}); got != "" {
			t.Errorf("recordRewritePrompt(%q) = %q, want empty", badURL, got)
		}
	}

	// Valid http://<node>.tunn:<port>/... URL creates a short-lived prompt.
	promptURL := rt.recordRewritePrompt(webproxy.HostRejection{
		Origin:  "laptop.tunn:5173",
		URL:     "http://laptop.tunn:5173/dashboard?tab=1",
		Status:  403,
		Snippet: "Blocked request. This host is not allowed.",
	})
	if !strings.HasPrefix(promptURL, "http://127.0.0.1:22879/?rewrite_prompt=") {
		t.Fatalf("promptURL = %q, want panel redirect with rewrite_prompt", promptURL)
	}
	u, err := url.Parse(promptURL)
	if err != nil {
		t.Fatal(err)
	}
	id := u.Query().Get("rewrite_prompt")

	// Start mux via httptest to verify GET /v1/web/rewrite-prompt.
	mux := rt.buildMux()
	srv := localSecurityMiddleware(22879, mux)

	rec := &responseCapture{header: make(http.Header)}
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:22879/v1/web/rewrite-prompt?id="+id, nil)
	req.Host = "127.0.0.1:22879"
	srv.ServeHTTP(rec, req)
	if rec.code != http.StatusOK {
		t.Fatalf("GET /v1/web/rewrite-prompt status = %d, want 200 (body=%s)", rec.code, rec.body.String())
	}
	var got rewritePrompt
	if err := json.NewDecoder(&rec.body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Origin != "laptop.tunn:5173" || got.URL != "http://laptop.tunn:5173/dashboard?tab=1" || got.Status != 403 {
		t.Fatalf("prompt = %+v", got)
	}

	// Unknown ID returns 404.
	rec404 := &responseCapture{header: make(http.Header)}
	req404, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:22879/v1/web/rewrite-prompt?id=nonexistent", nil)
	req404.Host = "127.0.0.1:22879"
	srv.ServeHTTP(rec404, req404)
	if rec404.code != http.StatusNotFound {
		t.Fatalf("unknown prompt status = %d, want 404", rec404.code)
	}

	// Expired prompt returns 404.
	rt.promptMu.Lock()
	p := rt.prompts[id]
	p.createdAt = time.Now().Add(-rewritePromptTTL - time.Second)
	rt.prompts[id] = p
	rt.promptMu.Unlock()

	recExp := &responseCapture{header: make(http.Header)}
	srv.ServeHTTP(recExp, req)
	if recExp.code != http.StatusNotFound {
		t.Fatalf("expired prompt status = %d, want 404", recExp.code)
	}
}

type responseCapture struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (r *responseCapture) Header() http.Header         { return r.header }
func (r *responseCapture) WriteHeader(statusCode int)  { r.code = statusCode }
func (r *responseCapture) Write(b []byte) (int, error) { return r.body.Write(b) }

func TestWebUIHandlerPlaceholderAndBundle(t *testing.T) {
	t.Run("placeholder when index.html absent", func(t *testing.T) {
		h := newWebUIHandler(fstest.MapFS{
			".gitkeep": &fstest.MapFile{},
		})

		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
			t.Errorf("Content-Type = %q, want text/html", ct)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		body := rec.Body.String()
		if !strings.Contains(body, "make webui") {
			t.Errorf("placeholder body missing 'make webui': %q", body)
		}
		if strings.Contains(body, ".gitkeep") {
			t.Errorf("placeholder body must not list directory contents: %q", body)
		}

		headRec := httptest.NewRecorder()
		h.ServeHTTP(headRec, httptest.NewRequest(http.MethodHead, "/", nil))
		if headRec.Code != http.StatusOK {
			t.Fatalf("HEAD / status = %d, want 200", headRec.Code)
		}
		if headRec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("HEAD / Cache-Control = %q, want no-store", headRec.Header().Get("Cache-Control"))
		}
		if headRec.Body.Len() != 0 {
			t.Errorf("HEAD / body len = %d, want 0", headRec.Body.Len())
		}

		postRec := httptest.NewRecorder()
		h.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/", nil))
		if postRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST / status = %d, want 405", postRec.Code)
		}
		if allow := postRec.Header().Get("Allow"); allow != "GET, HEAD" {
			t.Errorf("POST / Allow = %q, want GET, HEAD", allow)
		}
	})

	t.Run("bundle when index.html present", func(t *testing.T) {
		h := newWebUIHandler(fstest.MapFS{
			"index.html":    &fstest.MapFile{Data: []byte(`<!doctype html><div id="root"></div>`)},
			"assets/app.js": &fstest.MapFile{Data: []byte(`console.log("ok")`)},
		})

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", rec.Code)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Errorf("Cache-Control = %q, want no-store", cc)
		}
		if !strings.Contains(rec.Body.String(), `id="root"`) {
			t.Errorf("GET / body = %q, want id=\"root\"", rec.Body.String())
		}

		assetRec := httptest.NewRecorder()
		h.ServeHTTP(assetRec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
		if assetRec.Code != http.StatusOK {
			t.Fatalf("GET /assets/app.js status = %d, want 200", assetRec.Code)
		}
		if assetRec.Body.String() != `console.log("ok")` {
			t.Errorf("GET /assets/app.js body = %q", assetRec.Body.String())
		}

		postRec := httptest.NewRecorder()
		h.ServeHTTP(postRec, httptest.NewRequest(http.MethodPost, "/", nil))
		if postRec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("POST / status = %d, want 405", postRec.Code)
		}
	})
}
