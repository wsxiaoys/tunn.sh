package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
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

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/webproxy"
	"tunn.sh/internal/x/link"
)

func stubUpOS(t *testing.T, goos string) *[]node.Config {
	t.Helper()
	deps := withAppDeps(t)

	installed := &[]node.Config{}
	deps.GOOS = goos
	switch goos {
	case "linux":
		deps.Executable = func() (string, error) { return "/opt/tunn", nil }
	case "darwin":
		deps.Executable = func() (string, error) { return "/usr/local/bin/tunn", nil }
	case "windows":
		deps.Executable = func() (string, error) { return `C:\Users\u\.cache\tunn.sh\tunn.exe`, nil }
	default:
		t.Fatalf("stubUpOS: unsupported goos %q", goos)
	}
	deps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
		*installed = append(*installed, cfg)
		return node.InstallResult{Path: "/tmp/tunn.service"}, nil
	}
	deps.WaitUpReady = func(string, time.Duration) error { return nil }
	deps.ProbeUp = func(string) bool { return false }
	deps.FetchUpStatus = func(string) ([]byte, bool) { return nil, false }
	deps.IsHeadless = func() bool { return true }
	deps.OpenBrowser = func(string) error { return nil }
	return installed
}

// usageTo advertises `tunn up` / `tunn down` and hides removed verbs.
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
	for _, bad := range []string{"tunn proxy", "tunn _up"} {
		if strings.Contains(out, bad) {
			t.Errorf("usage must not list %q:\n%s", bad, out)
		}
	}
}

// Clean break: removed verbs (including `_up`) exit 2 (usage), and invalid
// `up`/`down` args exit 2.
func TestUpDownDispatchUsage(t *testing.T) {
	statusEnv(t)
	stubUpOS(t, "linux")
	cases := [][]string{
		{"web"},
		{"web", "on"},
		{"web", "off"},
		{"_" + "web"},
		{"_up"},
		{"_up", "--port", "22879"},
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

// `tunn up` persists device.enabled=true in prefs.json, installs the single
// unified daemon via ensureDaemon/installDaemon, and opens the browser only
// when not headless and not --no-open.
func TestUpInstallsUnifiedDaemon(t *testing.T) {
	statusEnv(t)
	installed := stubUpOS(t, "linux")

	var opened []string
	appDeps.IsHeadless = func() bool { return false }
	appDeps.OpenBrowser = func(u string) error {
		opened = append(opened, u)
		return nil
	}

	var out, errb strings.Builder
	if code := runUp([]string{"--port", "22879"}, &out, &errb); code != 0 {
		t.Fatalf("up exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{"✔ tunn up", "http://127.0.0.1:22879/", "http://127.0.0.1:22879/proxy.pac", "/tmp/tunn.service"} {
		if !strings.Contains(got, want) {
			t.Errorf("up output missing %q:\n%s", want, got)
		}
	}
	if len(*installed) != 1 {
		t.Fatalf("installDaemon calls = %d, want 1", len(*installed))
	}
	p, err := prefs.Load(env.DataDir())
	if err != nil || !p.Device.Enabled || p.PanelPort != 22879 {
		t.Fatalf("prefs after up = %+v (err=%v), want Device.Enabled=true PanelPort=22879", p, err)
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

// `tunn down` restores the PAC (using web-pac.json) and clears device.enabled
// when offline.
func TestDownRestoresPACOffline(t *testing.T) {
	statusEnv(t)
	stubUpOS(t, "linux")
	if err := prefs.Save(env.DataDir(), prefs.Prefs{
		Device: prefs.DevicePrefs{Enabled: true},
	}); err != nil {
		t.Fatal(err)
	}
	appDeps.Daemon.RestorePAC = func(path string) ([]string, []string, error) {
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
	for _, want := range []string{"restored system PAC on Wi-Fi", "tunn down"} {
		if !strings.Contains(got, want) {
			t.Errorf("down output missing %q:\n%s", want, got)
		}
	}
	p, err := prefs.Load(env.DataDir())
	if err != nil || p.Device.Enabled {
		t.Fatalf("prefs after down = %+v (err=%v), want Device.Enabled=false", p, err)
	}
}

func TestDownIdempotent(t *testing.T) {
	statusEnv(t)
	stubUpOS(t, "linux")
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	var errb strings.Builder
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("down exit = %d, want 0", code)
	}
	if !strings.Contains(errb.String(), "already down") {
		t.Errorf("down output = %q", errb.String())
	}
}

// startTestUpServer starts runUnifiedDaemon in foreground Device mode on
// 127.0.0.1:0 with stubbed signal & PAC seams and returns the bound host:port,
// a cancel func, and the exit code chan.
func startTestUpServer(t *testing.T, _ bool, onShutdown ...func()) (addr string, cancel context.CancelFunc, done <-chan int, signalStarts *atomic.Int32) {
	t.Helper()
	var shutdownFn func()
	if len(onShutdown) > 0 {
		shutdownFn = onShutdown[0]
	}
	return startTestUpServerWithRelay(t, "127.0.0.1:9", shutdownFn)
}

func startTestUpServerWithRelay(t *testing.T, relay string, onShutdown func()) (addr string, cancel context.CancelFunc, done <-chan int, signalStarts *atomic.Int32) {
	t.Helper()
	signalStarts = &atomic.Int32{}
	signalStarted := make(chan struct{}, 1)
	appDeps.Daemon.RunSignal = func(ctx context.Context, cfg cli.SignalProxyConfig) error {
		signalStarts.Add(1)
		select {
		case signalStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}
	appDeps.Daemon.ExitListenAddr = func(int) string { return "127.0.0.1:0" }
	if appDeps.Daemon.FetchRoomInfo == nil {
		appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	}

	ctx, cancelFn := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	finished := make(chan struct{})
	var stderr syncBuffer
	go func() {
		defer close(finished)
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   relay,
			RelaySet:        true,
			LogPath:         daemonLogFilePath(),
			OnReady:         func(bound, _ string) { readyCh <- bound },
			OnShutdown:      onShutdown,
		}, &stderr)
	}()

	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancelFn()
		t.Fatalf("serveUp did not become ready (stderr %q)", stderr.String())
	}
	select {
	case <-signalStarted:
	case <-time.After(5 * time.Second):
		cancelFn()
		t.Fatal("signal supervisor did not start")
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

func getJSON[T any](t *testing.T, rawURL string) T {
	t.Helper()
	resp, err := http.Get(rawURL)
	if err != nil {
		t.Fatalf("GET %s: %v", rawURL, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET %s status = %d: %s", rawURL, resp.StatusCode, b)
	}
	var out T
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode GET %s: %v", rawURL, err)
	}
	return out
}

func postJSONRaw(t *testing.T, rawURL, body string, headers map[string]string) (int, []byte) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, rawURL, strings.NewReader(body))
	if err != nil {
		t.Fatalf("NewRequest POST %s: %v", rawURL, err)
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", rawURL, err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, b
}

func assertUnifiedRoutesTunn(t *testing.T, exitAddr, stage string) {
	t.Helper()
	c := &http.Client{
		Transport: &http.Transport{Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: exitAddr})},
		Timeout:   2 * time.Second,
	}
	resp, err := c.Get("http://box.tunn:8080/hello")
	if err != nil {
		t.Fatalf("%s: proxied GET *.tunn to unified proxy: %v", stage, err)
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		t.Fatalf("%s: read unified proxy response body: %v", stage, err)
	}
	if resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(body), "<title>502 Bad Gateway · tunn</title>") {
		t.Fatalf("%s: unified proxy status = %d (body %q), want 502 webproxy page", stage, resp.StatusCode, string(body))
	}
}

// Foreground lifecycle: web_enabled starts false, POST /v1/web flips proxy
// forwarding (403 while off), `/` and `/v1/*` answer in every state, `_signal`
// is never restarted, and PAC restore happens on shutdown.
func TestUpForegroundLifecycleAndToggle(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	// Inject a fast-failing NodeDialer so *.tunn requests fail immediately
	// and return the webproxy 502 page without touching the network.
	appDeps.Daemon.NodeDialer = failingTestNodeDialer

	var applied, restored atomic.Int32
	appDeps.Daemon.ApplyPAC = func(pacURL, statePath string) (sysproxy.ApplyResult, error) {
		applied.Add(1)
		if filepath.Base(statePath) != "web-pac.json" {
			t.Errorf("statePath = %q, want web-pac.json", statePath)
		}
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	appDeps.Daemon.RestorePAC = func(statePath string) ([]string, []string, error) {
		restored.Add(1)
		return []string{"Wi-Fi"}, nil, nil
	}
	appDeps.Daemon.LoadPACState = func(string) (sysproxy.State, bool, error) {
		return sysproxy.State{}, false, nil
	}

	addr, cancel, done, signalStarts := startTestUpServer(t, true)
	baseURL := "http://" + addr

	// 1. Starts with web.enabled=false in prefs.json.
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

	initRep := getJSON[statusReport](t, baseURL+"/v1/status")
	if initRep.Device.Exit == nil || initRep.Device.Exit.Listen == "" {
		t.Fatalf("status device.exit = %+v, want non-empty listen", initRep.Device.Exit)
	}
	assertUnifiedRoutesTunn(t, initRep.Device.Exit.Listen, "while PAC off")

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
	assertUnifiedRoutesTunn(t, initRep.Device.Exit.Listen, "while PAC on")

	// 5. POST /v1/web {"enabled":false} restores System PAC; unified proxy still forwards *.tunn.
	offResp := postToggle(false)
	if offResp.Enabled || offResp.PACState != "off" || restored.Load() != 1 {
		t.Fatalf("toggle off resp = %+v, restored = %d", offResp, restored.Load())
	}
	assertUnifiedRoutesTunn(t, initRep.Device.Exit.Listen, "after PAC disable")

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
	withAppDeps(t)
	appDeps.Daemon.ApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{
			Conflicts: []sysproxy.Conflict{
				{Target: "Wi-Fi", Kind: "http", Detail: "HTTP proxy already enabled (127.0.0.1:7890)"},
			},
		}, nil
	}
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }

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

// If ApplyPAC or RestorePAC fails, POST /v1/web returns 500 without mutating
// proxy state, rt.webEnabled, or up.json.
func TestUpWebTogglePACErrorKeepsStateCoherent(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	// Inject a fast-failing NodeDialer so *.tunn requests fail immediately
	// and return the webproxy 502 page without touching the network.
	appDeps.Daemon.NodeDialer = failingTestNodeDialer

	var applyErr error
	var restoreErr error
	appDeps.Daemon.ApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		if applyErr != nil {
			return sysproxy.ApplyResult{}, applyErr
		}
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) {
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

	if rep.Device.Exit != nil && rep.Device.Exit.Listen != "" {
		assertUnifiedRoutesTunn(t, rep.Device.Exit.Listen, "after failed enable")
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
	withAppDeps(t)

	var mu sync.Mutex
	var events []string
	applyEntered := make(chan struct{})
	applyRelease := make(chan struct{})

	appDeps.Daemon.ApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		close(applyEntered)
		<-applyRelease
		mu.Lock()
		events = append(events, "apply-done")
		mu.Unlock()
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) {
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
			withAppDeps(t)

			var restored atomic.Int32
			appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) {
				restored.Add(1)
				return []string{"Wi-Fi"}, nil, nil
			}
			appDeps.Daemon.RunSignal = func(ctx context.Context, cfg cli.SignalProxyConfig) error {
				<-ctx.Done()
				return ctx.Err()
			}
			appDeps.IsHeadless = func() bool { return true }
			appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }

			// Launch `tunn up -f` on a collision-resilient port pair, retrying if
			// another process grabs the panel or exit (port+1) port before bind.
			const maxAttempts = 5
			var done chan int
			started := false
			var lastErr string
			for range maxAttempts {
				port := testport.FreeTCPPortPair(t)
				addr := fmt.Sprintf("127.0.0.1:%d", port)
				done = make(chan int, 1)
				var errb syncBuffer
				go func() {
					var out strings.Builder
					done <- runUp([]string{"-f", "--no-open", "--port", fmt.Sprintf("%d", port)}, &out, &errb)
				}()

				deadline := time.Now().Add(5 * time.Second)
				collided := false
				for time.Now().Before(deadline) {
					if probeUp(addr) {
						started = true
						break
					}
					select {
					case code := <-done:
						lastErr = fmt.Sprintf("exit=%d stderr=%q", code, errb.String())
						if code == exitErr && testport.IsAddrInUseString(errb.String()) {
							collided = true
						} else {
							t.Fatalf("runUp -f exited before ready on %s (%s)", tc.name, lastErr)
						}
					case <-time.After(15 * time.Millisecond):
					}
					if collided {
						break
					}
				}
				if started {
					break
				}
				if !collided {
					t.Fatalf("runUp -f did not become ready on %s (%s)", addr, errb.String())
				}
			}
			if !started {
				t.Fatalf("runUp -f failed with bind collision after %d attempts (%s)", maxAttempts, lastErr)
			}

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
	withAppDeps(t)
	appDeps.Daemon.ApplyPAC = func(string, string) (sysproxy.ApplyResult, error) { return sysproxy.ApplyResult{}, nil }
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }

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

// GET /v1/logs snapshot and follow=1 SSE streaming.
func TestLocalAPILogsSnapshotAndSSE(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	appDeps.Daemon.ApplyPAC = func(string, string) (sysproxy.ApplyResult, error) { return sysproxy.ApplyResult{}, nil }
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }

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
			if strings.Contains(ev, "tunn web enabled") {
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
	statusEnv(t)

	dir, err := os.MkdirTemp("", "uprt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("TUNN_RUNTIME", dir)
	t.Setenv("TUNN_SSH_443", "off")

	// Start an in-process Go SSH server answering `signal` exec requests so
	// RunSignalProxyPersistent dials in-process via DialRelaySSH and a real
	// dialcli caller completes a signaling round-trip over `_up`'s socket.
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}
	pemBlock, err := ssh.MarshalPrivateKey(clientPriv, "")
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(pemBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostSigner)
	sshLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sshLn.Close() })
	go func() {
		for {
			c, err := sshLn.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				ssc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer ssc.Close()
				go func() {
					for r := range reqs {
						if r.WantReply {
							_ = r.Reply(true, nil)
						}
					}
				}()
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for r := range chReqs {
							if r.Type != "exec" {
								if r.WantReply {
									_ = r.Reply(false, nil)
								}
								continue
							}
							if r.WantReply {
								_ = r.Reply(true, nil)
							}
							br := bufio.NewReader(ch)
							for {
								var req proto.SignalReq
								if err := proto.ReadSignalReq(br, &req); err != nil {
									return
								}
								_ = proto.WriteSignalResp(ch, proto.SignalResp{
									ID:      req.ID,
									OK:      true,
									Payload: json.RawMessage(`{"ok":true}`),
								})
							}
						}
					}()
				}
			}(c)
		}
	}()

	sshCmd := []string{
		"ssh",
		"-F", os.DevNull,
		"-i", keyPath,
		"-o", "IdentitiesOnly=yes",
		"-o", "StrictHostKeyChecking=no",
		"-o", "UserKnownHostsFile=" + os.DevNull,
	}
	t.Setenv("TUNN_SSH", strings.Join(sshCmd, " "))
	relay := sshLn.Addr().String()

	withAppDeps(t)
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	appDeps.Daemon.ExitListenAddr = func(int) string { return "127.0.0.1:0" }
	// upRunSignal stays the real cli.RunSignalProxyPersistent.

	ctx, cancel := context.WithCancel(context.Background())
	logBuf := &syncBuffer{}
	readyCh := make(chan string, 1)
	done := make(chan int, 1)
	go func() {
		done <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   relay,
			RelaySet:        true,
			ExtraLog:        logBuf,
			LogPath:         daemonLogFilePath(),
			Deps: daemonDeps{
				FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
			},
			OnReady: func(bound, _ string) { readyCh <- bound },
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
	// cli.Transport must reuse `_up`'s socket and complete end-to-end.
	tr := cli.NewTransport(cli.TransportConfig{
		Relay:  relay,
		Target: "peer",
		SSH:    sshCmd,
	})
	rctx, rcancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer rcancel()
	resp, err := tr.Relay(rctx, link.RelayReq{})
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
	sockGlob := filepath.Join(dir, "s-????????????")
	if matches, _ := filepath.Glob(sockGlob); len(matches) != 0 {
		t.Errorf("signal socket not removed after teardown: %v", matches)
	}

	// After teardown, the `tunn dial` caller path must fall back to attempting
	// to spawn an ephemeral `tunn _signal` (which fails here in defaultSignalExec
	// because the test binary is not named `tunn`).
	if err := cli.WarmSignal(rctx, relay); err == nil {
		t.Fatal("WarmSignal succeeded after teardown; expected fallback spawn attempt")
	} else if !strings.Contains(err.Error(), "not the tunn client binary") {
		t.Fatalf("WarmSignal after teardown err = %v, want fallback spawn error", err)
	}
	if _, err := tr.Relay(rctx, link.RelayReq{}); err == nil {
		t.Fatal("dialcli Relay succeeded after teardown; expected fallback spawn attempt")
	} else if !strings.Contains(err.Error(), "not the tunn client binary") {
		t.Fatalf("dialcli Relay after teardown err = %v, want fallback spawn error", err)
	}
}

// waitForUpSignalSocket polls until a persistent s-<12hex> socket in dir is
// bound and accepts a Unix connection, without invoking cli.WarmSignal.
func waitForUpSignalSocket(t *testing.T, dir string, logBuf *syncBuffer) {
	t.Helper()
	glob := filepath.Join(dir, "s-????????????")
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

func runDaemonRetryBind(t *testing.T, logPath string) (int, string, []byte) {
	t.Helper()
	const maxAttempts = 5
	var lastAttemptLog string
	for range maxAttempts {
		port := fmt.Sprintf("%d", testport.FreeTCPPortPair(t))
		prev, _ := os.ReadFile(logPath)
		offset := len(prev)

		var errb strings.Builder
		code := runDaemon([]string{"--port", port, "--log", logPath}, &errb)
		data, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("read log file: %v", err)
		}
		attemptLog := string(data)
		if len(data) >= offset {
			attemptLog = string(data[offset:])
		}
		lastAttemptLog = attemptLog
		if code == exitErr && testport.IsAddrInUseString(attemptLog) {
			continue
		}
		return code, errb.String(), data
	}
	t.Fatalf("runDaemon failed with bind collision after %d attempts; last log: %q", maxAttempts, lastAttemptLog)
	return 0, "", nil
}

func TestUpDaemonLogFlag(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	appDeps.Daemon.RunNode = func(context.Context, node.Config) error {
		return nil // clean exit triggers immediate return from runDaemon when device is off
	}

	logPath := filepath.Join(t.TempDir(), "nested", "daemon.log")
	code, stderr, data := runDaemonRetryBind(t, logPath)
	if code != 0 {
		t.Fatalf("runDaemon exit = %d, want 0 (stderr %q)", code, stderr)
	}
	if !strings.Contains(string(data), "daemon ready") {
		t.Errorf("log file missing startup line: %q", string(data))
	}

	// Verify that a node error is also captured in the log file.
	appDeps.Daemon.RunNode = func(context.Context, node.Config) error {
		return errors.New("boom")
	}
	code, _, data = runDaemonRetryBind(t, logPath)
	if code != exitErr {
		t.Fatalf("runDaemon on node err = %d, want %d", code, exitErr)
	}
	if !strings.Contains(string(data), "boom") {
		t.Errorf("log file missing error line: %q", string(data))
	}
}

func TestUpRewriteAPIAndPersistence(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	appDeps.Daemon.ApplyPAC = func(pacURL, statePath string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	appDeps.Daemon.LoadPACState = func(string) (sysproxy.State, bool, error) { return sysproxy.State{}, false, nil }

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
	mux := (&daemonSupervisor{devRunning: true, devRT: rt}).buildMux()
	srv := localSecurityMiddleware(22879, mux, nil)

	rec := httptest.NewRecorder()
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:22879/v1/web/rewrite-prompt?id="+id, nil)
	req.Host = "127.0.0.1:22879"
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/web/rewrite-prompt status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
	}
	var got rewritePrompt
	if err := json.NewDecoder(rec.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}
	if got.Origin != "laptop.tunn:5173" || got.URL != "http://laptop.tunn:5173/dashboard?tab=1" || got.Status != 403 {
		t.Fatalf("prompt = %+v", got)
	}

	// Unknown ID returns 404.
	rec404 := httptest.NewRecorder()
	req404, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:22879/v1/web/rewrite-prompt?id=nonexistent", nil)
	req404.Host = "127.0.0.1:22879"
	srv.ServeHTTP(rec404, req404)
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("unknown prompt status = %d, want 404", rec404.Code)
	}

	// Expired prompt returns 404.
	rt.promptMu.Lock()
	p := rt.prompts[id]
	p.createdAt = time.Now().Add(-rewritePromptTTL - time.Second)
	rt.prompts[id] = p
	rt.promptMu.Unlock()

	recExp := httptest.NewRecorder()
	srv.ServeHTTP(recExp, req)
	if recExp.Code != http.StatusNotFound {
		t.Fatalf("expired prompt status = %d, want 404", recExp.Code)
	}
}

func TestWebUIHandlerPlaceholderAndBundle(t *testing.T) {
	t.Parallel()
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

func TestLocalSecurityMiddlewareSelfTunnHost(t *testing.T) {
	t.Parallel()
	okHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	cases := []struct {
		name         string
		selfNode     func() string
		method       string
		path         string
		host         string
		origin       string
		secFetchSite string
		wantStatus   int
	}{
		{
			name:       "GET /v1/status allows self.tunn host",
			selfNode:   func() string { return "buildbox" },
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "buildbox.tunn:22879",
			wantStatus: http.StatusOK,
		},
		{
			name:       "GET /v1/status allows self.tunn host case-insensitively",
			selfNode:   func() string { return "BuildBox" },
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "BUILDBOX.TUNN:22879",
			wantStatus: http.StatusOK,
		},
		{
			name:       "GET /v1/status rejects other.tunn host",
			selfNode:   func() string { return "buildbox" },
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "other.tunn:22879",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "GET /v1/status rejects self.tunn when selfNode is nil",
			selfNode:   nil,
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "buildbox.tunn:22879",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "GET /v1/status rejects self.tunn when selfNode returns empty",
			selfNode:   func() string { return "" },
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "buildbox.tunn:22879",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "GET /v1/status rejects self.tunn when selfNode returns invalid multi-label name",
			selfNode:   func() string { return "bad.name" },
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "bad.name.tunn:22879",
			wantStatus: http.StatusForbidden,
		},
		{
			name:         "POST /v1/exit allows same-origin self.tunn",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "buildbox.tunn:22879",
			origin:       "http://buildbox.tunn:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusOK,
		},
		{
			name:         "POST /v1/exit rejects loopback Origin on self.tunn Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "buildbox.tunn:22879",
			origin:       "http://127.0.0.1:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "POST /v1/exit rejects localhost Origin on self.tunn Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "buildbox.tunn:22879",
			origin:       "http://localhost:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "POST /v1/exit rejects self.tunn Origin on loopback Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "127.0.0.1:22879",
			origin:       "http://buildbox.tunn:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "POST /v1/exit rejects cross-site Sec-Fetch-Site on self.tunn Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "buildbox.tunn:22879",
			origin:       "http://buildbox.tunn:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "POST /v1/exit preserves loopback Origin interoperability",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "127.0.0.1:22879",
			origin:       "http://localhost:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusOK,
		},
		{
			name:       "GET /v1/status allows IPv6 [::1] loopback Host",
			selfNode:   func() string { return "buildbox" },
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "[::1]:22879",
			wantStatus: http.StatusOK,
		},
		{
			name:         "POST /v1/exit allows same-origin IPv6 [::1]",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "[::1]:22879",
			origin:       "http://[::1]:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusOK,
		},
		{
			name:         "POST /v1/exit allows [::1] Origin on 127.0.0.1 Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "127.0.0.1:22879",
			origin:       "http://[::1]:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusOK,
		},
		{
			name:         "POST /v1/exit allows 127.0.0.1 Origin on [::1] Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "[::1]:22879",
			origin:       "http://127.0.0.1:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusOK,
		},
		{
			name:         "POST /v1/exit rejects [::1] Origin on self.tunn Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "buildbox.tunn:22879",
			origin:       "http://[::1]:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:       "GET /v1/status rejects non-loopback IPv6 Host",
			selfNode:   func() string { return "buildbox" },
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "[::2]:22879",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "GET /v1/status rejects IPv6 [::1] with wrong port",
			selfNode:   func() string { return "buildbox" },
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "[::1]:9999",
			wantStatus: http.StatusForbidden,
		},
		{
			name:         "POST /v1/exit rejects non-loopback IPv6 Origin on [::1] Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "[::1]:22879",
			origin:       "http://[::2]:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "POST /v1/exit rejects cross-site Sec-Fetch-Site on [::1] Host",
			selfNode:     func() string { return "buildbox" },
			method:       http.MethodPost,
			path:         "/v1/exit",
			host:         "[::1]:22879",
			origin:       "http://[::1]:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := localSecurityMiddleware(22879, okHandler, tc.selfNode)
			req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.secFetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

// startUnifiedDaemonWithRetry launches runUnifiedDaemon in-process and retries
// up to 5 times when canRetryPort is true and a port bind collision occurs.
// prepareCfg is called on each attempt with a freshly reserved free port pair.
func startUnifiedDaemonWithRetry(
	t *testing.T,
	canRetryPort bool,
	prepareCfg func(port int) daemonSupervisorConfig,
) (panelAddr, sockPath string, cancel context.CancelFunc, done <-chan int) {
	t.Helper()
	type readyInfo struct {
		panel string
		sock  string
	}
	maxAttempts := 1
	if canRetryPort {
		maxAttempts = 5
	}
	var lastErr string
	for range maxAttempts {
		port := testport.FreeTCPPortPair(t)
		cfg := prepareCfg(port)
		readyCh := make(chan readyInfo, 1)
		cfg.OnReady = func(p, s string) {
			readyCh <- readyInfo{panel: p, sock: s}
		}
		logPath := cfg.LogPath
		if logPath == "" {
			logPath = daemonLogFilePath()
		}
		prevLog, _ := os.ReadFile(logPath)
		logOffset := len(prevLog)

		ctx, cancelFn := context.WithCancel(context.Background())
		doneCh := make(chan int, 1)
		finished := make(chan struct{})
		var errb strings.Builder
		go func() {
			defer close(finished)
			doneCh <- runUnifiedDaemon(ctx, cfg, &errb)
		}()

		select {
		case ri := <-readyCh:
			t.Cleanup(func() {
				cancelFn()
				select {
				case <-finished:
				case <-time.After(5 * time.Second):
				}
			})
			return ri.panel, ri.sock, cancelFn, doneCh
		case code := <-doneCh:
			cancelFn()
			<-finished
			attemptLog := errb.String()
			if data, err := os.ReadFile(logPath); err == nil {
				if len(data) >= logOffset {
					attemptLog += "\n" + string(data[logOffset:])
				} else {
					attemptLog += "\n" + string(data)
				}
			}
			lastErr = fmt.Sprintf("exit=%d log=%q", code, attemptLog)
			if canRetryPort && code == exitErr && testport.IsAddrInUseString(attemptLog) {
				continue
			}
			t.Fatalf("unified daemon exited before ready (%s)", lastErr)
		case <-time.After(5 * time.Second):
			cancelFn()
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
			}
			t.Fatal("unified daemon did not become ready")
		}
	}
	t.Fatalf("unified daemon failed with bind collision after %d attempts (%s)", maxAttempts, lastErr)
	return "", "", nil, nil
}

// ── LocalAPI /v1/ping & status report (folded from up_ping_test.go) ────────

func TestHandlePingGetPostAndDedupe(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	started := make(chan struct{}, 2)
	release := make(chan struct{})

	pingFn := func(_ context.Context, _ string, target string, _ io.Writer) (ping.PingResult, error) {
		calls.Add(1)
		started <- struct{}{}
		<-release
		return ping.PingResult{
			Target:    target,
			CallerNAT: "cone",
			NodeNAT:   "cone",
			Verdict:   "direct-wan",
			Routes: []ping.RouteResult{
				{Route: ping.RouteLAN, Status: ping.StatusSkipped, Detail: "no lan"},
				{Route: ping.RouteWAN, Status: ping.StatusOK, AvgMs: 12.4, MinMs: 11.1, P95Ms: 14.0, Count: 3},
				{Route: ping.RoutePeer, Status: ping.StatusOK, Amp: true, AvgMs: 19.2, Count: 3},
				{Route: ping.RouteRelay, Status: ping.StatusOK, AvgMs: 38.5, Count: 3},
			},
		}, nil
	}

	rt := newUpRuntime("127.0.0.1:22879", nil, "tunn.sh", "", false, io.Discard, false, daemonDeps{PingRun: pingFn})
	mux := (&daemonSupervisor{cfg: daemonSupervisorConfig{RelayOverride: "tunn.sh", RelaySet: true}, pingRT: rt, devRunning: true, devRT: rt}).buildMux()

	// Initial GET returns empty results map.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/ping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/ping status = %d, want 200", rec.Code)
	}
	var initBody struct {
		Results map[string]ping.PingResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &initBody); err != nil {
		t.Fatalf("decode GET /v1/ping: %v", err)
	}
	if initBody.Results == nil || len(initBody.Results) != 0 {
		t.Fatalf("expected empty results map, got %+v", initBody.Results)
	}

	// Concurrent POSTs for same target (with and without .tunn) must deduplicate.
	var wg sync.WaitGroup
	codes := make([]int, 2)
	bodies := make([][]byte, 2)
	targets := []string{`{"target":"build-box"}`, `{"target":"build-box.tunn"}`}

	runPost := func(idx int) {
		defer wg.Done()
		r := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/ping", strings.NewReader(targets[idx]))
		mux.ServeHTTP(r, req)
		codes[idx] = r.Code
		bodies[idx] = r.Body.Bytes()
	}

	wg.Add(1)
	go runPost(0)
	// Wait until request 0 is actively inside upPingRun so pingInFlight["build-box"] is populated.
	<-started

	wg.Add(1)
	go runPost(1)
	// Let request 1 join the in-flight call before releasing.
	select {
	case <-started:
		t.Fatal("second request spawned a duplicate upPingRun")
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("upPingRun called %d times, want 1 (in-flight dedupe)", calls.Load())
	}
	for i := range 2 {
		if codes[i] != http.StatusOK {
			t.Fatalf("POST[%d] status = %d, want 200 (body=%s)", i, codes[i], string(bodies[i]))
		}
		var res ping.PingResult
		if err := json.Unmarshal(bodies[i], &res); err != nil {
			t.Fatalf("decode POST[%d]: %v", i, err)
		}
		if res.Target != "build-box" || len(res.Routes) != 4 {
			t.Fatalf("unexpected POST[%d] result: %+v", i, res)
		}
	}

	// Subsequent GET returns the cached result.
	rec = httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/v1/ping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /v1/ping after POST status = %d, want 200", rec.Code)
	}
	var cached struct {
		Results map[string]ping.PingResult `json:"results"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &cached); err != nil {
		t.Fatalf("decode cached GET: %v", err)
	}
	if got, ok := cached.Results["build-box"]; !ok || got.Verdict != "direct-wan" {
		t.Fatalf("expected cached build-box result, got %+v", cached.Results)
	}
}

func TestHandlePingValidationAndErrors(t *testing.T) {
	t.Parallel()
	pingFn := func(_ context.Context, _, _ string, _ io.Writer) (ping.PingResult, error) {
		return ping.PingResult{}, errors.New("target offline")
	}

	rt := newUpRuntime("127.0.0.1:22879", nil, "tunn.sh", "", false, io.Discard, false, daemonDeps{PingRun: pingFn})
	mux := (&daemonSupervisor{cfg: daemonSupervisorConfig{RelayOverride: "tunn.sh", RelaySet: true}, pingRT: rt, devRunning: true, devRT: rt}).buildMux()

	badBodies := []string{
		`{}`,
		`{"target":""}`,
		`{"target":"bad target"}`,
		`{"target":"../etc/passwd"}`,
		`{"target":"-v"}`,
		`{"target":"--help"}`,
		`{"target":"."}`,
		`{"target":".."}`,
		`{"target":".tunn"}`,
		`{"target":"a..b"}`,
		`{"target":"trailing."}`,
		`{"target":"` + strings.Repeat("a", 129) + `"}`,
	}
	for _, b := range badBodies {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/ping", bytes.NewBufferString(b)))
		if rec.Code != http.StatusBadRequest {
			t.Errorf("POST %s status = %d, want 400", b, rec.Code)
		}
	}

	// Valid target that fails ping returns 502.
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/v1/ping", strings.NewReader(`{"target":"exit-box"}`)))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("POST failing ping status = %d, want 502", rec.Code)
	}
}

func TestStatusReportIncludesNotesPathAndSessions(t *testing.T) {
	cfgDir := t.TempDir()
	stateDir := t.TempDir()
	t.Setenv("TUNN_CONFIG", cfgDir)
	t.Setenv("TUNN_STATE", stateDir)

	tracker := newDialSessionTrackerWithPID(stateDir, os.Getpid(), "workstation-a.tunn", "22")
	tracker.EnsureWritten()
	defer tracker.Close()

	rt := newUpRuntime("127.0.0.1:22879", nil, "tunn.sh", "", false, io.Discard, false, daemonDeps{})
	rep := buildStatusReport(rt.deviceStatus(node.DaemonStatus{}))

	wantNotes := filepath.Join(cfgDir, "NOTES.md")
	if rep.NotesPath != wantNotes {
		t.Fatalf("NotesPath = %q, want %q", rep.NotesPath, wantNotes)
	}
	if len(rep.Device.Sessions) != 1 || rep.Device.Sessions[0].Target != "workstation-a" {
		t.Fatalf("Device.Sessions = %+v, want [workstation-a]", rep.Device.Sessions)
	}
}

func TestDaemonSockOverLimitPathError(t *testing.T) {
	dir := t.TempDir()
	deepState := dir
	limit := env.UnixSocketPathLimit()
	for len(filepath.Join(deepState, "daemon.sock")) <= limit {
		deepState = filepath.Join(deepState, "state-subdir-padding-0123456789")
	}
	t.Setenv("TUNN_STATE", deepState)
	t.Setenv("TUNN_DATA", dir)
	t.Setenv("TUNN_CACHE", dir)
	t.Setenv("TUNN_RUNTIME", shortStateDir(t, dir))

	var errb bytes.Buffer
	code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
		Mode:        daemonModeUnified,
		NoPanel:     true,
		SkipLogFile: true,
		Deps: daemonDeps{
			RunNode: func(ctx context.Context, _ node.Config) error {
				<-ctx.Done()
				return nil
			},
		},
	}, &errb)
	if code == 0 {
		t.Fatalf("runUnifiedDaemon succeeded with %d-byte daemon.sock path, want non-zero exit", len(filepath.Join(deepState, "daemon.sock")))
	}
	msg := errb.String()
	if !strings.Contains(msg, "TUNN_STATE") || !strings.Contains(msg, "sun_path") {
		t.Fatalf("stderr = %q, want actionable TUNN_STATE sun_path error", msg)
	}
}

func TestPanelIPv6CompanionListenerAndShutdown(t *testing.T) {
	// Skip only on hosts where IPv6 loopback is disabled.
	probe, err := net.Listen("tcp6", "[::1]:0")
	if err != nil {
		if isIPv6DisabledErr(err) {
			t.Skipf("IPv6 loopback unavailable: %v", err)
		}
		t.Fatalf("probe [::1]:0 failed: %v", err)
	}
	_ = probe.Close()

	setupEnv := func(t *testing.T) string {
		t.Helper()
		base := t.TempDir()
		stateDir := shortStateDir(t, base)
		t.Setenv("TUNN_STATE", stateDir)
		t.Setenv("TUNN_DATA", base)
		t.Setenv("TUNN_CACHE", base)
		t.Setenv("TUNN_RUNTIME", stateDir)
		return stateDir
	}

	findDualStackFreePort := func(t *testing.T) int {
		t.Helper()
		for range 32 {
			ln4, err := net.Listen("tcp4", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen tcp4: %v", err)
			}
			port := ln4.Addr().(*net.TCPAddr).Port
			ln6, err := net.Listen("tcp6", net.JoinHostPort("::1", fmt.Sprintf("%d", port)))
			_ = ln4.Close()
			if err == nil {
				_ = ln6.Close()
				return port
			}
		}
		t.Fatal("failed to find a port free on both 127.0.0.1 and [::1]")
		return 0
	}

	t.Run("serves_ipv6_and_closes_both_on_shutdown", func(t *testing.T) {
		setupEnv(t)
		var logBuf syncBuffer
		readyCh := make(chan string, 1)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)

		go func() {
			done <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
				Mode:            daemonModeUnified,
				PanelListenAddr: "127.0.0.1:0",
				SkipLogFile:     true,
				ExtraLog:        &logBuf,
				OnReady: func(panelAddr, _ string) {
					readyCh <- panelAddr
				},
				Deps: daemonDeps{
					RunNode: func(nctx context.Context, _ node.Config) error {
						<-nctx.Done()
						return nil
					},
					FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
					LocalNodeName: func() string { return "selfbox" },
				},
			}, io.Discard)
		}()

		var panelAddr string
		select {
		case panelAddr = <-readyCh:
		case code := <-done:
			t.Fatalf("daemon exited early (code %d)\nlog:\n%s", code, logBuf.String())
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatalf("timed out waiting for daemon ready\nlog:\n%s", logBuf.String())
		}

		_, portStr, err := net.SplitHostPort(panelAddr)
		if err != nil {
			cancel()
			<-done
			t.Fatalf("SplitHostPort(%q): %v", panelAddr, err)
		}
		ipv6Addr := net.JoinHostPort("::1", portStr)

		client := &http.Client{Timeout: 3 * time.Second}
		defer client.CloseIdleConnections()

		// GET http://[::1]:<port>/v1/status returns 200.
		resp6, err := client.Get("http://" + ipv6Addr + "/v1/status")
		if err != nil {
			cancel()
			<-done
			t.Fatalf("GET http://%s/v1/status failed: %v\nlog:\n%s", ipv6Addr, err, logBuf.String())
		}
		_ = resp6.Body.Close()
		if resp6.StatusCode != http.StatusOK {
			cancel()
			<-done
			t.Fatalf("GET http://%s/v1/status = %d, want 200", ipv6Addr, resp6.StatusCode)
		}

		// Non-loopback Host header over [::1] listener still returns 403.
		badReq, _ := http.NewRequest(http.MethodGet, "http://"+ipv6Addr+"/v1/status", nil)
		badReq.Host = "evil.example:" + portStr
		badResp, err := client.Do(badReq)
		if err != nil {
			cancel()
			<-done
			t.Fatalf("bad Host request over [::1]: %v", err)
		}
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusForbidden {
			cancel()
			<-done
			t.Fatalf("non-loopback Host over [::1] status = %d, want 403", badResp.StatusCode)
		}

		// Graceful shutdown closes BOTH IPv4 and IPv6 listeners cleanly.
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Fatalf("daemon exit code = %d, want 0", code)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("daemon did not shut down cleanly")
		}

		if c4, err := net.DialTimeout("tcp4", panelAddr, 200*time.Millisecond); err == nil {
			_ = c4.Close()
			t.Fatalf("IPv4 panel listener %s still accepting after shutdown", panelAddr)
		}
		if c6, err := net.DialTimeout("tcp6", ipv6Addr, 200*time.Millisecond); err == nil {
			_ = c6.Close()
			t.Fatalf("IPv6 panel listener %s still accepting after shutdown", ipv6Addr)
		}
	})

	t.Run("addr_in_use_logs_warning_and_keeps_ipv4", func(t *testing.T) {
		setupEnv(t)
		port := findDualStackFreePort(t)
		blocker6, err := net.Listen("tcp6", net.JoinHostPort("::1", fmt.Sprintf("%d", port)))
		if err != nil {
			t.Fatalf("pre-bind [::1]:%d: %v", port, err)
		}
		defer blocker6.Close()

		var logBuf syncBuffer
		readyCh := make(chan string, 1)
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan int, 1)

		go func() {
			done <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
				Mode:            daemonModeUnified,
				PanelListenAddr: fmt.Sprintf("127.0.0.1:%d", port),
				SkipLogFile:     true,
				ExtraLog:        &logBuf,
				OnReady: func(panelAddr, _ string) {
					readyCh <- panelAddr
				},
				Deps: daemonDeps{
					RunNode: func(nctx context.Context, _ node.Config) error {
						<-nctx.Done()
						return nil
					},
					FetchRoomInfo: func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
					LocalNodeName: func() string { return "selfbox" },
				},
			}, io.Discard)
		}()

		var panelAddr string
		select {
		case panelAddr = <-readyCh:
		case code := <-done:
			t.Fatalf("daemon exited early (code %d)\nlog:\n%s", code, logBuf.String())
		case <-time.After(10 * time.Second):
			cancel()
			t.Fatalf("timed out waiting for daemon ready\nlog:\n%s", logBuf.String())
		}
		defer func() {
			cancel()
			<-done
		}()

		resp, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + panelAddr + "/v1/status")
		if err != nil {
			t.Fatalf("GET http://%s/v1/status: %v", panelAddr, err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("IPv4 panel status = %d, want 200", resp.StatusCode)
		}
		logs := logBuf.String()
		if !strings.Contains(logs, "warning: IPv6 panel companion listen") || !strings.Contains(logs, "already in use") {
			t.Fatalf("expected IPv6 EADDRINUSE warning in log, got:\n%s", logs)
		}
	})
}

type failingNodeDialer struct{}

func (failingNodeDialer) Dial(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
	return nil, nil, errors.New("test node unreachable")
}

func failingTestNodeDialer(string, io.Writer, func(netip.Addr)) exitdial.NodeDialer {
	return failingNodeDialer{}
}

func TestLocalSecurityMiddlewareV1ReadAndPathCleaning(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name         string
		method       string
		path         string
		host         string
		origin       string
		secFetchSite string
		wantStatus   int
		wantPath     string
	}{
		{
			name:         "GET /v1/logs rejects cross-site Sec-Fetch-Site",
			method:       http.MethodGet,
			path:         "/v1/logs?follow=1",
			host:         "127.0.0.1:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "GET /v1/status rejects cross-site Sec-Fetch-Site",
			method:       http.MethodGet,
			path:         "/v1/status",
			host:         "127.0.0.1:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "GET /v1/exit rejects cross-site Sec-Fetch-Site",
			method:       http.MethodGet,
			path:         "/v1/exit?refresh=1",
			host:         "127.0.0.1:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "GET /v1/status rejects same-site cross-port loopback",
			method:       http.MethodGet,
			path:         "/v1/status",
			host:         "127.0.0.1:22879",
			secFetchSite: "same-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "GET /v1/exit rejects same-site cross-port loopback",
			method:       http.MethodGet,
			path:         "/v1/exit?refresh=1",
			host:         "127.0.0.1:22879",
			secFetchSite: "same-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "GET /v1/status allows same-origin Sec-Fetch-Site",
			method:       http.MethodGet,
			path:         "/v1/status",
			host:         "127.0.0.1:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusOK,
			wantPath:     "/v1/status",
		},
		{
			name:         "GET /v1/status allows direct navigation Sec-Fetch-Site none",
			method:       http.MethodGet,
			path:         "/v1/status",
			host:         "127.0.0.1:22879",
			secFetchSite: "none",
			wantStatus:   http.StatusOK,
			wantPath:     "/v1/status",
		},
		{
			name:       "GET /v1/status allows non-browser empty Sec-Fetch-Site",
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "127.0.0.1:22879",
			wantStatus: http.StatusOK,
			wantPath:   "/v1/status",
		},
		{
			name:         "POST /v1/web rejects Sec-Fetch-Site none",
			method:       http.MethodPost,
			path:         "/v1/web",
			host:         "127.0.0.1:22879",
			secFetchSite: "none",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "POST /v1/web rejects Sec-Fetch-Site same-site",
			method:       http.MethodPost,
			path:         "/v1/web",
			host:         "127.0.0.1:22879",
			secFetchSite: "same-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:       "GET /v1/status rejects foreign Origin",
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "127.0.0.1:22879",
			origin:     "https://evil.example",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "GET /v1/status rejects cross-port loopback Origin",
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "127.0.0.1:22879",
			origin:     "http://127.0.0.1:3000",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "GET /v1/status allows matching loopback Origin",
			method:     http.MethodGet,
			path:       "/v1/status",
			host:       "127.0.0.1:22879",
			origin:     "http://127.0.0.1:22879",
			wantStatus: http.StatusOK,
			wantPath:   "/v1/status",
		},
		{
			name:         "POST //v1/web rejects cross-site via cleaned path",
			method:       http.MethodPost,
			path:         "//v1/web",
			host:         "127.0.0.1:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "POST /a/../v1/web rejects cross-site via cleaned path",
			method:       http.MethodPost,
			path:         "/a/../v1/web",
			host:         "127.0.0.1:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "GET //v1/status rejects cross-site via cleaned path",
			method:       http.MethodGet,
			path:         "//v1/status",
			host:         "127.0.0.1:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusForbidden,
		},
		{
			name:         "GET //v1/status does not mutate r.URL.Path when allowed",
			method:       http.MethodGet,
			path:         "//v1/status",
			host:         "127.0.0.1:22879",
			secFetchSite: "same-origin",
			wantStatus:   http.StatusOK,
			wantPath:     "//v1/status",
		},
		{
			name:         "GET / remains accessible with cross-site Sec-Fetch-Site",
			method:       http.MethodGet,
			path:         "/",
			host:         "127.0.0.1:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusOK,
			wantPath:     "/",
		},
		{
			name:         "GET /proxy.pac remains accessible with cross-site Sec-Fetch-Site",
			method:       http.MethodGet,
			path:         "/proxy.pac",
			host:         "127.0.0.1:22879",
			secFetchSite: "cross-site",
			wantStatus:   http.StatusOK,
			wantPath:     "/proxy.pac",
		},
		{
			name:         "GET /proxy.pac remains accessible with Sec-Fetch-Site none",
			method:       http.MethodGet,
			path:         "/proxy.pac",
			host:         "127.0.0.1:22879",
			secFetchSite: "none",
			wantStatus:   http.StatusOK,
			wantPath:     "/proxy.pac",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var gotPath string
			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				w.WriteHeader(http.StatusOK)
			})
			h := localSecurityMiddleware(22879, next, func() string { return "workstation" })
			req := httptest.NewRequest(tc.method, "http://"+tc.host+tc.path, nil)
			req.Host = tc.host
			if tc.origin != "" {
				req.Header.Set("Origin", tc.origin)
			}
			if tc.secFetchSite != "" {
				req.Header.Set("Sec-Fetch-Site", tc.secFetchSite)
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d (body=%q)", rec.Code, tc.wantStatus, rec.Body.String())
			}
			if tc.wantPath != "" && gotPath != tc.wantPath {
				t.Fatalf("next saw r.URL.Path = %q, want %q", gotPath, tc.wantPath)
			}
		})
	}

	t.Run("ServeMux_double_slash_POST_returns_403_not_307", func(t *testing.T) {
		mux := http.NewServeMux()
		mux.HandleFunc("/v1/web", func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})
		h := localSecurityMiddleware(22879, mux, nil)
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:22879//v1/web", nil)
		req.Host = "127.0.0.1:22879"
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("POST //v1/web status = %d, want 403 (Location=%q)", rec.Code, rec.Header().Get("Location"))
		}
	})
}

type sseTestResponseWriter struct {
	mu          sync.Mutex
	header      http.Header
	code        int
	writeErr    error
	onFirstFlsh func()
	flushedOnce bool
}

func newSSETestResponseWriter(writeErr error, onFirstFlush func()) *sseTestResponseWriter {
	return &sseTestResponseWriter{
		header:      make(http.Header),
		writeErr:    writeErr,
		onFirstFlsh: onFirstFlush,
	}
}

func (w *sseTestResponseWriter) Header() http.Header { return w.header }

func (w *sseTestResponseWriter) WriteHeader(code int) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = code
	}
	w.mu.Unlock()
}

func (w *sseTestResponseWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.code == 0 {
		w.code = http.StatusOK
	}
	err := w.writeErr
	w.mu.Unlock()
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *sseTestResponseWriter) Flush() {
	w.mu.Lock()
	cb := w.onFirstFlsh
	first := !w.flushedOnce
	w.flushedOnce = true
	w.mu.Unlock()
	if first && cb != nil {
		cb()
	}
}

func TestServeLogRingSubscriberCapAndWriteError(t *testing.T) {
	t.Parallel()

	t.Run("caps_concurrent_sse_subscribers", func(t *testing.T) {
		t.Parallel()
		ring := newLogRing(64)
		shutdownCh := make(chan struct{})
		defer close(shutdownCh)

		type activeStream struct {
			cancel context.CancelFunc
			done   chan struct{}
			rw     *sseTestResponseWriter
		}
		streams := make([]activeStream, 0, maxLogSSESubscribers)

		openStream := func() activeStream {
			ctx, cancel := context.WithCancel(context.Background())
			flushed := make(chan struct{})
			rw := newSSETestResponseWriter(nil, func() { close(flushed) })
			done := make(chan struct{})
			req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:22879/v1/logs?follow=1", nil).WithContext(ctx)
			go func() {
				defer close(done)
				serveLogRing(rw, req, ring, shutdownCh)
			}()
			select {
			case <-flushed:
			case <-done:
				t.Fatalf("SSE stream exited unexpectedly before flush (status=%d)", rw.code)
			case <-time.After(3 * time.Second):
				cancel()
				t.Fatal("timed out waiting for SSE stream flush")
			}
			return activeStream{cancel: cancel, done: done, rw: rw}
		}

		for i := 0; i < maxLogSSESubscribers; i++ {
			streams = append(streams, openStream())
		}
		defer func() {
			for _, s := range streams {
				s.cancel()
				<-s.done
			}
		}()

		// The (maxLogSSESubscribers + 1)th stream must fail immediately with 429.
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:22879/v1/logs?follow=1", nil)
		serveLogRing(rec, req, ring, shutdownCh)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("over-cap SSE status = %d, want 429 (body=%q)", rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "too many active log streams") {
			t.Fatalf("over-cap SSE body = %q, want too many active log streams", rec.Body.String())
		}

		// Closing one active stream must free a slot for a new subscriber.
		streams[0].cancel()
		select {
		case <-streams[0].done:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for cancelled SSE stream to exit")
		}
		streams[0] = openStream()
		if streams[0].rw.code != http.StatusOK {
			t.Fatalf("replacement SSE status = %d, want 200", streams[0].rw.code)
		}
	})

	t.Run("exits_and_unsubscribes_on_snapshot_write_error", func(t *testing.T) {
		t.Parallel()
		ring := newLogRing(16)
		ring.Append("node", "initial line")
		shutdownCh := make(chan struct{})
		defer close(shutdownCh)

		rw := newSSETestResponseWriter(errors.New("broken pipe"), nil)
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:22879/v1/logs?follow=1", nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			serveLogRing(rw, req, ring, shutdownCh)
		}()

		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("serveLogRing did not exit on snapshot write error")
		}
		ring.mu.Lock()
		subs := len(ring.subs)
		ring.mu.Unlock()
		if subs != 0 {
			t.Fatalf("ring.subs = %d after snapshot write error, want 0", subs)
		}
	})

	t.Run("exits_and_unsubscribes_on_live_write_error", func(t *testing.T) {
		t.Parallel()
		ring := newLogRing(16)
		shutdownCh := make(chan struct{})
		defer close(shutdownCh)

		flushed := make(chan struct{})
		rw := newSSETestResponseWriter(errors.New("broken pipe"), func() { close(flushed) })
		req := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:22879/v1/logs?follow=1", nil)
		done := make(chan struct{})
		go func() {
			defer close(done)
			serveLogRing(rw, req, ring, shutdownCh)
		}()

		select {
		case <-flushed:
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for initial SSE flush")
		}

		ring.Append("node", "live line triggering write error")
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("serveLogRing did not exit on live stream write error")
		}
		ring.mu.Lock()
		subs := len(ring.subs)
		ring.mu.Unlock()
		if subs != 0 {
			t.Fatalf("ring.subs = %d after live write error, want 0", subs)
		}
	})
}
