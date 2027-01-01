package main

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/webproxy"
	"tunn.sh/internal/x/stun"
)

func TestUpPortPlusOneDerivationAndFlags(t *testing.T) {
	statusEnv(t)
	stubUpOS(t, "linux")

	removedFlag := strings.Join([]string{"--exit", "port"}, "-")
	removedKey := strings.Join([]string{"exit", "port"}, "_")

	// The removed exit port flag, removed `_up` verb, and out-of-range --port
	// values (including 65535, which leaves no room for port+1) exit with usage.
	invalidCases := [][]string{
		{"up", removedFlag, "22880"},
		{"up", removedFlag, "0"},
		{"up", "--port", "0"},
		{"up", "--port", "65535"},
		{"up", "--port", "70000"},
		{"_up", removedFlag, "22880"},
		{"_up", "--port", "22879"},
		{"_daemon", "--port", "0"},
		{"_daemon", "--port", "65535"},
		{"_daemon", "--port", "70000"},
	}
	for _, args := range invalidCases {
		var out, errb strings.Builder
		if code := run(args, &out, &errb); code != exitUsage {
			t.Errorf("run(%v) exit = %d, want %d (stderr %q)", args, code, exitUsage, errb.String())
		}
	}

	// Default --port 22879 derives exit 127.0.0.1:22880 and persists panel_port in prefs.json.
	var out, errb strings.Builder
	if code := runUp([]string{"--port", "22879", "--no-open"}, &out, &errb); code != 0 {
		t.Fatalf("runUp(--port 22879) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{
		"http://127.0.0.1:22879/",
		"http://127.0.0.1:22879/proxy.pac",
		"socks5h://127.0.0.1:22880",
		"http://127.0.0.1:22880",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("runUp(22879) output missing %q:\n%s", want, got)
		}
	}

	// Custom --port 23879 derives exit 127.0.0.1:23880.
	out.Reset()
	errb.Reset()
	if code := runUp([]string{"--port", "23879", "--no-open"}, &out, &errb); code != 0 {
		t.Fatalf("runUp(--port 23879) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	for _, want := range []string{
		"http://127.0.0.1:23879/",
		"http://127.0.0.1:23879/proxy.pac",
		"socks5h://127.0.0.1:23880",
		"http://127.0.0.1:23880",
	} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("runUp(23879) output missing %q:\n%s", want, out.String())
		}
	}

	// localDeviceStatus also derives exit port as port + 1 from prefs.json PanelPort.
	lds := localDeviceStatus()
	if lds.Exit == nil || lds.Exit.Listen != "127.0.0.1:23880" ||
		lds.Exit.SOCKS5URL != "socks5h://127.0.0.1:23880" ||
		lds.Exit.HTTPURL != "http://127.0.0.1:23880" {
		t.Fatalf("localDeviceStatus().Exit = %+v, want 127.0.0.1:23880", lds.Exit)
	}

	// Live serveUp on a collision-safe port pair binds the exit Mixed proxy on port+1
	// and reports port+1 in /v1/status without a separate exit port key on device.
	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

	var (
		panelAddr string
		exitAddr  string
	)
	logPath := daemonLogFilePath()
	bound, _, _, _ := startUnifiedDaemonWithRetry(t, true, func(panelPort int) daemonSupervisorConfig {
		panelAddr = fmt.Sprintf("127.0.0.1:%d", panelPort)
		exitAddr = fmt.Sprintf("127.0.0.1:%d", panelPort+1)
		return daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: panelAddr,
			RelayOverride:   "127.0.0.1:9",
			RelaySet:        true,
			LogPath:         logPath,
		}
	})
	if bound != panelAddr {
		t.Fatalf("bound = %q, want %s", bound, panelAddr)
	}

	resp, err := http.Get("http://" + panelAddr + "/v1/status")
	if err != nil {
		t.Fatalf("GET /v1/status: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if strings.Contains(string(body), removedKey) {
		t.Errorf("/v1/status should not contain %s: %s", removedKey, body)
	}
	var statusRep statusReport
	if err := json.Unmarshal(body, &statusRep); err != nil {
		t.Fatalf("decode /v1/status: %v", err)
	}
	if statusRep.Device.Exit == nil {
		t.Fatalf("status device.exit is nil")
	}
	if statusRep.Device.Exit.Listen != exitAddr ||
		statusRep.Device.Exit.SOCKS5URL != "socks5h://"+exitAddr ||
		statusRep.Device.Exit.HTTPURL != "http://"+exitAddr {
		t.Fatalf("status device.exit = %+v, want listen/urls on %s", statusRep.Device.Exit, exitAddr)
	}
	// Verify the Mixed proxy is actually listening on port+1.
	c, err := net.DialTimeout("tcp", exitAddr, 2*time.Second)
	if err != nil {
		t.Fatalf("dial exit proxy %s: %v", exitAddr, err)
	}
	_ = c.Close()
}

type fakeExitSession struct {
	dialTCP func(ctx context.Context, host string, port uint16) (net.Conn, error)
	openUDP func() (exit.ExitUDPSession, error)
	closed  atomic.Bool
}

func (f *fakeExitSession) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	if f.dialTCP != nil {
		return f.dialTCP(ctx, host, port)
	}
	return nil, errors.New("not implemented")
}

func (f *fakeExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	if f.openUDP != nil {
		return f.openUDP()
	}
	return nil, exit.ErrDatagramsUnsupported
}

func (f *fakeExitSession) Close() error {
	f.closed.Store(true)
	return nil
}

func TestUpExitLocalAPIAndMixedProxy(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	var fetchCalls atomic.Int32
	appDeps.Daemon.FetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
		fetchCalls.Add(1)
		return roomInfo{Nodes: []exitNodeInfo{
			{Name: "plain", Status: "online", Relay: false, HostKey: "hk-plain"},
			{Name: "sym-node", Status: "online", Relay: true, NAT: "symmetric", HostKey: "hk-sym"},
			{Name: "offline-relay", Status: "offline", Relay: true, HostKey: "hk-off"},
			{Name: "gpu", Status: "online", Relay: true, NAT: "full-cone", HostKey: "hk-gpu"},
		}}, nil
	}

	var dialCalls atomic.Int32
	var gpuSess, symSess *fakeExitSession
	appDeps.Daemon.ExitDial = func(_ string, _ io.Writer) exit.DialFunc {
		return func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			dialCalls.Add(1)
			switch node.Name {
			case "gpu":
				s := &fakeExitSession{
					dialTCP: func(_ context.Context, host string, port uint16) (net.Conn, error) {
						c1, c2 := net.Pipe()
						go func() {
							defer c2.Close()
							req, err := http.ReadRequest(bufio.NewReader(c2))
							if err != nil {
								return
							}
							_, _ = io.Copy(io.Discard, req.Body)
							_ = req.Body.Close()
							_, _ = fmt.Fprintf(c2, "HTTP/1.1 200 OK\r\nContent-Length: 5\r\n\r\nhello")
						}()
						return c1, nil
					},
				}
				gpuSess = s
				return exit.DialResult{Session: s, PathKind: string(exit.StatusDirectWAN)}, nil
			case "sym-node":
				s := &fakeExitSession{}
				symSess = s
				return exit.DialResult{Session: s, PathKind: string(exit.StatusDirect)}, nil
			case "offline-relay":
				return exit.DialResult{}, fmt.Errorf("%w: no candidates", exit.ErrUDPBlocked)
			default:
				return exit.DialResult{}, fmt.Errorf("unexpected node %q", node.Name)
			}
		}
	}

	addr, _, _, _ := startTestUpServer(t, true)

	baseURL := "http://" + addr

	// 1. GET /v1/status includes exit state.
	statusRep := getJSON[statusReport](t, baseURL+"/v1/status")
	if statusRep.Device.Exit == nil || statusRep.Device.Exit.Listen == "" {
		t.Fatalf("status device.exit = %+v, want non-empty listen", statusRep.Device.Exit)
	}
	if statusRep.Device.Exit.Status != string(exit.StatusIdle) || statusRep.Device.Exit.Enabled {
		t.Fatalf("initial exit state = %+v, want enabled=false status=idle", statusRep.Device.Exit)
	}

	// 3. GET /v1/exit fetches & sorts nodes (cached on 2nd call, refreshed on ?refresh=1).
	getExit := func(path string) exitStatus {
		t.Helper()
		r, err := http.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET %s status = %d", path, r.StatusCode)
		}
		var out exitStatus
		if err := json.NewDecoder(r.Body).Decode(&out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out
	}

	ex1 := getExit("/v1/exit")
	if fetchCalls.Load() != 1 {
		t.Fatalf("fetchCalls = %d, want 1", fetchCalls.Load())
	}
	if len(ex1.Nodes) != 4 || ex1.Nodes[0].Name != "gpu" || ex1.Nodes[1].Name != "sym-node" || ex1.Nodes[2].Name != "offline-relay" || ex1.Nodes[3].Name != "plain" {
		t.Fatalf("sorted nodes = %+v, want [gpu, sym-node, offline-relay, plain]", ex1.Nodes)
	}
	_ = getExit("/v1/exit")
	if fetchCalls.Load() != 1 {
		t.Fatalf("cached GET /v1/exit triggered extra fetch (%d)", fetchCalls.Load())
	}
	_ = getExit("/v1/exit?refresh=1")
	if fetchCalls.Load() != 2 {
		t.Fatalf("GET /v1/exit?refresh=1 did not refresh (%d)", fetchCalls.Load())
	}

	postExit := func(body string, headers map[string]string) (*http.Response, []byte) {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/exit", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		r, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("POST /v1/exit: %v", err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		return r, b
	}

	// 4. Cross-site POST /v1/exit is rejected with 403 by localSecurityMiddleware.
	if r, _ := postExit(`{"enabled":true,"node":"gpu"}`, map[string]string{"Sec-Fetch-Site": "cross-site"}); r.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site POST /v1/exit status = %d, want 403", r.StatusCode)
	}

	// 5. Unknown and non-relay nodes are rejected with 400.
	if r, _ := postExit(`{"enabled":true,"node":"nope"}`, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("unknown node status = %d, want 400", r.StatusCode)
	}
	if r, _ := postExit(`{"enabled":true,"node":"plain"}`, nil); r.StatusCode != http.StatusBadRequest {
		t.Fatalf("non-relay node status = %d, want 400", r.StatusCode)
	}

	// 6. Select "GPU" (case-insensitive match for "gpu"): dials immediately and reports direct-wan.
	r, b := postExit(`{"enabled":true,"node":"GPU"}`, map[string]string{"Sec-Fetch-Site": "same-origin"})
	if r.StatusCode != http.StatusOK {
		t.Fatalf("select gpu status = %d: %s", r.StatusCode, b)
	}
	var exSel exitStatus
	if err := json.Unmarshal(b, &exSel); err != nil {
		t.Fatalf("decode select gpu: %v", err)
	}
	if !exSel.Enabled || exSel.SelectedNode != "gpu" || exSel.Status != string(exit.StatusDirectWAN) {
		t.Fatalf("select gpu = %+v, want enabled=true node=gpu status=direct-wan", exSel)
	}

	// 7. Send an HTTP proxy request through the Mixed proxy listener -> reaches fake gpu session.
	proxyConn, err := net.DialTimeout("tcp", exSel.Listen, 2*time.Second)
	if err != nil {
		t.Fatalf("dial mixed proxy %s: %v", exSel.Listen, err)
	}
	_, _ = io.WriteString(proxyConn, "GET http://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	rawResp, _ := io.ReadAll(proxyConn)
	_ = proxyConn.Close()
	if !strings.Contains(string(rawResp), "200 OK") || !strings.Contains(string(rawResp), "hello") {
		t.Fatalf("mixed proxy response = %q, want 200 OK + hello", string(rawResp))
	}

	// 8. Switch to "sym-node" swaps session without closing listener.
	r, b = postExit(`{"node":"sym-node"}`, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("switch sym-node status = %d: %s", r.StatusCode, b)
	}
	exSel = exitStatus{}
	if err := json.Unmarshal(b, &exSel); err != nil {
		t.Fatal(err)
	}
	if !exSel.Enabled || exSel.SelectedNode != "sym-node" || exSel.Status != string(exit.StatusDirect) {
		t.Fatalf("switch sym-node = %+v, want direct", exSel)
	}
	if gpuSess == nil || !gpuSess.closed.Load() {
		t.Fatalf("previous gpu session was not closed on switch")
	}

	// 9. Dial failure with ErrUDPBlocked reports status "UDP blocked" + last_error.
	r, b = postExit(`{"enabled":true,"node":"offline-relay"}`, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("select offline-relay status = %d: %s", r.StatusCode, b)
	}
	exSel = exitStatus{}
	if err := json.Unmarshal(b, &exSel); err != nil {
		t.Fatal(err)
	}
	if exSel.Status != string(exit.StatusUDPBlocked) || exSel.LastError == "" {
		t.Fatalf("offline-relay = %+v, want status='UDP blocked' and non-empty last_error", exSel)
	}
	if symSess == nil || !symSess.closed.Load() {
		t.Fatalf("previous sym-node session was not closed")
	}

	// 10. Disable exit clears selection and resets status to idle.
	r, b = postExit(`{"enabled":false}`, nil)
	if r.StatusCode != http.StatusOK {
		t.Fatalf("disable exit status = %d: %s", r.StatusCode, b)
	}
	exSel = exitStatus{}
	if err := json.Unmarshal(b, &exSel); err != nil {
		t.Fatal(err)
	}
	if exSel.Enabled || exSel.SelectedNode != "" || exSel.Status != string(exit.StatusIdle) {
		t.Fatalf("disable exit = %+v, want enabled=false node='' status=idle", exSel)
	}
}

func TestUpExitBindFailureReturnsExitErr(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	// Non-loopback bind address must be refused by exit.NewMixedServer.
	appDeps.Daemon.ExitListenAddr = func(int) string { return "0.0.0.0:22880" }

	var stderr strings.Builder
	code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
		Mode:            daemonModeForegroundDevice,
		PanelListenAddr: "127.0.0.1:0",
		RelayOverride:   "127.0.0.1:9",
		RelaySet:        true,
		LogPath:         daemonLogFilePath(),
	}, &stderr)
	if code != exitErr {
		t.Fatalf("serveUp with non-loopback exit addr = %d, want %d (stderr %q)", code, exitErr, stderr.String())
	}
	if !strings.Contains(stderr.String(), "loopback") {
		t.Errorf("stderr missing loopback error: %q", stderr.String())
	}
}

func TestUpExitToggleDoesNotModifyPAC(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	// Inject a fast-failing NodeDialer so *.tunn requests fail immediately
	// and return the webproxy 502 page without touching the network.
	appDeps.Daemon.NodeDialer = failingTestNodeDialer

	appDeps.Daemon.FetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
		return roomInfo{Nodes: []exitNodeInfo{
			{Name: "gpu", Status: "online", Relay: true, NAT: "full-cone", HostKey: "hk-gpu"},
			{Name: "sym-node", Status: "online", Relay: true, NAT: "symmetric", HostKey: "hk-sym"},
		}}, nil
	}
	appDeps.Daemon.ExitDial = func(_ string, _ io.Writer) exit.DialFunc {
		return func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: &fakeExitSession{}, PathKind: string(exit.StatusDirect)}, nil
		}
	}

	var (
		pacMu        sync.Mutex
		appliedURLs  []string
		restoreCalls int
	)
	appDeps.Daemon.ApplyPAC = func(pacURL, _ string) (sysproxy.ApplyResult, error) {
		pacMu.Lock()
		appliedURLs = append(appliedURLs, pacURL)
		pacMu.Unlock()
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	appDeps.Daemon.RestorePAC = func(_ string) ([]string, []string, error) {
		pacMu.Lock()
		restoreCalls++
		pacMu.Unlock()
		return []string{"Wi-Fi"}, nil, nil
	}
	appDeps.Daemon.LoadPACState = func(string) (sysproxy.State, bool, error) {
		return sysproxy.State{}, false, nil
	}

	addr, _, _, _ := startTestUpServer(t, true)

	baseURL := "http://" + addr
	stRep := getJSON[statusReport](t, baseURL+"/v1/status")
	if stRep.Device.Exit == nil || stRep.Device.Exit.Listen == "" {
		t.Fatalf("status device.exit = %+v, want non-empty listen", stRep.Device.Exit)
	}
	exitAddr := stRep.Device.Exit.Listen

	getPAC := func() string {
		t.Helper()
		r, err := http.Get(baseURL + webproxy.PACPath)
		if err != nil {
			t.Fatalf("GET /proxy.pac: %v", err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("GET /proxy.pac status = %d", r.StatusCode)
		}
		return string(b)
	}
	postJSON := func(path, body string) {
		t.Helper()
		r, err := http.Post(baseURL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		b, _ := io.ReadAll(r.Body)
		r.Body.Close()
		if r.StatusCode != http.StatusOK {
			t.Fatalf("POST %s status = %d: %s", path, r.StatusCode, string(b))
		}
	}
	snapshotPACCalls := func() ([]string, int) {
		pacMu.Lock()
		defer pacMu.Unlock()
		return append([]string(nil), appliedURLs...), restoreCalls
	}

	forbiddenRe := regexp.MustCompile(`isInNet|dnsResolve`)
	expectedPAC := webproxy.BuildPAC(webproxy.PACConfig{ProxyAddr: exitAddr})

	assertPlainPAC := func(stage string) {
		t.Helper()
		body := getPAC()
		if body != expectedPAC {
			t.Fatalf("%s: /proxy.pac = %q, want plain *.tunn-only PAC %q", stage, body, expectedPAC)
		}
		if strings.Contains(body, "PROXY "+addr) {
			t.Fatalf("%s: /proxy.pac must never reference panel addr %s:\n%s", stage, addr, body)
		}
		if forbiddenRe.MatchString(body) {
			t.Fatalf("%s: /proxy.pac contains forbidden resolver call:\n%s", stage, body)
		}
	}

	checkTunn := func(stage string) { assertUnifiedRoutesTunn(t, exitAddr, stage) }

	// 1. *.tunn Web (PAC) is OFF: toggling Exit on & off does NOT call ApplyPAC/RestorePAC,
	// /proxy.pac stays plain *.tunn-only, and :22880 routes *.tunn.
	assertPlainPAC("initial")
	checkTunn("web=off,exit=off")

	postJSON("/v1/exit", `{"enabled":true,"node":"gpu"}`)
	assertPlainPAC("web=off,exit=on")
	checkTunn("web=off,exit=on")
	if urls, restores := snapshotPACCalls(); len(urls) != 0 || restores != 0 {
		t.Fatalf("while web=off after exit=on: ApplyPAC=%v restores=%d, want 0/0", urls, restores)
	}

	postJSON("/v1/exit", `{"enabled":false}`)
	assertPlainPAC("web=off,exit=off-again")
	if urls, restores := snapshotPACCalls(); len(urls) != 0 || restores != 0 {
		t.Fatalf("while web=off after exit=off: ApplyPAC=%v restores=%d, want 0/0", urls, restores)
	}

	// 2. Enable *.tunn Web while Exit is OFF -> applies plain PAC (no ?v=).
	postJSON("/v1/web", `{"enabled":true}`)
	urls, restores := snapshotPACCalls()
	if len(urls) != 1 || urls[0] != baseURL+webproxy.PACPath || restores != 0 {
		t.Fatalf("after web=on: ApplyPAC=%v restores=%d, want [%s] / 0", urls, restores, baseURL+webproxy.PACPath)
	}
	assertPlainPAC("web=on,exit=off")
	checkTunn("web=on,exit=off")

	// 3. Enable Exit, switch Exit node, and disable Exit while web=on ->
	// NEVER calls ApplyPAC or RestorePAC, NEVER changes /proxy.pac.
	postJSON("/v1/exit", `{"enabled":true,"node":"gpu"}`)
	assertPlainPAC("web=on,exit=on")
	checkTunn("web=on,exit=on")
	if urls, restores = snapshotPACCalls(); len(urls) != 1 || restores != 0 {
		t.Fatalf("enabling exit while web=on touched PAC: ApplyPAC=%v restores=%d", urls, restores)
	}

	postJSON("/v1/exit", `{"node":"sym-node"}`)
	assertPlainPAC("web=on,exit=switched")
	if urls, restores = snapshotPACCalls(); len(urls) != 1 || restores != 0 {
		t.Fatalf("switching exit node touched PAC: ApplyPAC=%v restores=%d", urls, restores)
	}

	postJSON("/v1/exit", `{"enabled":false}`)
	assertPlainPAC("web=on,exit=off-again")
	if urls, restores = snapshotPACCalls(); len(urls) != 1 || restores != 0 {
		t.Fatalf("disabling exit while web=on touched PAC: ApplyPAC=%v restores=%d", urls, restores)
	}

	// 4. Turn web OFF, turn Exit ON, then turn web ON -> applies plain PAC (still no ?v=).
	postJSON("/v1/web", `{"enabled":false}`)
	postJSON("/v1/exit", `{"enabled":true,"node":"gpu"}`)
	postJSON("/v1/web", `{"enabled":true}`)
	urls, restores = snapshotPACCalls()
	if len(urls) != 2 || urls[1] != baseURL+webproxy.PACPath || restores != 1 {
		t.Fatalf("after web=on with exit=on: ApplyPAC=%v restores=%d, want [plain, plain] / 1", urls, restores)
	}
	assertPlainPAC("web=on-after-exit=on")
}

func TestUpExitExcludesLocalNode(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	appDeps.Daemon.LocalNodeName = func() string { return "self-box" }
	appDeps.Daemon.ExitListenAddr = func(int) string { return "127.0.0.1:0" }
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	appDeps.Daemon.ApplyPAC = func(string, string) (sysproxy.ApplyResult, error) { return sysproxy.ApplyResult{}, nil }
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	appDeps.Daemon.LoadPACState = func(string) (sysproxy.State, bool, error) { return sysproxy.State{}, false, nil }

	rawNodes := []exitNodeInfo{
		{Name: "self-box", Status: "online", Relay: true, NAT: "cone"},
		{Name: "peer-relay", Status: "online", Relay: true, NAT: "cone"},
		{Name: "peer-client", Status: "online", Relay: false},
	}

	// 1. defaultExitNode skips the local node even when it is first and highest-ranked.
	best, ok := defaultExitNode(rawNodes, "self-box")
	if !ok || best.Name != "peer-relay" {
		t.Fatalf("defaultExitNode = (%+v, %v), want peer-relay", best, ok)
	}

	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) {
		return roomInfo{Nodes: rawNodes}, nil
	}
	appDeps.Daemon.ExitDial = func(string, io.Writer) exit.DialFunc {
		return func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: &fakeExitSession{}, PathKind: "direct"}, nil
		}
	}

	addr, _, _, _ := startTestUpServer(t, true)
	baseURL := "http://" + addr

	// 2. GET /v1/exit omits the local node from Nodes.
	resp, err := http.Get(baseURL + "/v1/exit")
	if err != nil {
		t.Fatalf("GET /v1/exit: %v", err)
	}
	var st exitStatus
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		resp.Body.Close()
		t.Fatalf("decode /v1/exit: %v", err)
	}
	resp.Body.Close()
	for _, n := range st.Nodes {
		if strings.EqualFold(n.Name, "self-box") {
			t.Fatalf("GET /v1/exit included local node self-box: %+v", st.Nodes)
		}
	}
	if len(st.Nodes) != 2 || st.Nodes[0].Name != "peer-relay" {
		t.Fatalf("GET /v1/exit nodes = %+v, want [peer-relay peer-client]", st.Nodes)
	}

	// 3. POST /v1/exit explicitly selecting the local node is rejected with HTTP 400 (case-insensitive).
	for _, name := range []string{"self-box", "SELF-BOX"} {
		resp, err = http.Post(baseURL+"/v1/exit", "application/json", strings.NewReader(`{"enabled":true,"node":"`+name+`"}`))
		if err != nil {
			t.Fatalf("POST /v1/exit %s: %v", name, err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(body), "cannot use local node") {
			t.Fatalf("POST /v1/exit %s = (%d, %q), want 400 cannot use local node", name, resp.StatusCode, string(body))
		}
	}

	// 4. POST /v1/exit without node auto-selects peer-relay, never self-box.
	resp, err = http.Post(baseURL+"/v1/exit", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatalf("POST /v1/exit auto: %v", err)
	}
	var enabledSt exitStatus
	if err := json.NewDecoder(resp.Body).Decode(&enabledSt); err != nil {
		resp.Body.Close()
		t.Fatalf("decode auto /v1/exit: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !enabledSt.Enabled || enabledSt.SelectedNode != "peer-relay" {
		t.Fatalf("POST /v1/exit auto = (%d, %+v), want 200 selected peer-relay", resp.StatusCode, enabledSt)
	}
}

func TestUpExitMixedServerWiresDialTunnToWebProxy(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }

	var capturedDialTunn exit.DialTunnFunc
	var capturedShouldRewriteTunn func(string, uint16) bool
	origNewExitServer := appDeps.Daemon.NewExitServer
	appDeps.Daemon.NewExitServer = func(cfg exit.MixedConfig) (*exit.MixedServer, error) {
		capturedDialTunn = cfg.DialTunn
		capturedShouldRewriteTunn = cfg.ShouldRewriteTunn
		return origNewExitServer(cfg)
	}

	_, _, _, _ = startTestUpServer(t, true)

	if capturedDialTunn == nil {
		t.Fatal("serveUp did not wire exit.MixedConfig.DialTunn")
	}
	if capturedShouldRewriteTunn == nil {
		t.Fatal("serveUp did not wire exit.MixedConfig.ShouldRewriteTunn")
	}
	if capturedShouldRewriteTunn("hel1.tunn", 6420) {
		t.Fatal("ShouldRewriteTunn(hel1.tunn, 6420) = true with empty prefs, want false")
	}
	if capturedShouldRewriteTunn("example.com", 80) {
		t.Fatal("ShouldRewriteTunn(example.com, 80) = true, want false")
	}
	// Verify it delegates to webproxy.Handler.DialNode (invalid node name yields webproxy error).
	if _, err := capturedDialTunn(context.Background(), "a.b", 8080); err == nil || !strings.Contains(err.Error(), "webproxy: invalid node name") {
		t.Fatalf("DialTunn(a.b) err = %v, want webproxy invalid node name error", err)
	}
}

// Not parallel: mutates package-global appDeps via withAppDeps.
func TestRefreshExitNodesDeduplicatesConcurrentCalls(t *testing.T) {
	withAppDeps(t)

	synctest.Test(t, func(t *testing.T) {
		var fetchCalls atomic.Int32
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		appDeps.Daemon.FetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
			fetchCalls.Add(1)
			started <- struct{}{}
			<-release
			return roomInfo{Nodes: []exitNodeInfo{
				{Name: "plain", Status: "online", Relay: false},
				{Name: "gpu", Status: "online", Relay: true, NAT: "full-cone"},
			}}, nil
		}

		rt := &upRuntime{
			relay:      "tunn.sh",
			shutdownCh: make(chan struct{}),
		}

		resA := make(chan []exitNodeInfo, 1)
		resB := make(chan []exitNodeInfo, 1)
		go func() {
			resA <- rt.refreshExitNodes(context.Background(), false)
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("first refreshExitNodes did not start fetch")
		}
		// Concurrent forced caller should share the already in-flight fetch.
		go func() {
			resB <- rt.refreshExitNodes(context.Background(), true)
		}()
		// Wait until caller B is durably blocked on the shared in-flight call.
		synctest.Wait()
		close(release)

		gotA := <-resA
		gotB := <-resB
		if fetchCalls.Load() != 1 {
			t.Fatalf("fetchCalls = %d, want 1", fetchCalls.Load())
		}
		for label, got := range map[string][]exitNodeInfo{"A": gotA, "B": gotB} {
			if len(got) != 2 || got[0].Name != "gpu" || got[1].Name != "plain" {
				t.Fatalf("caller %s got %+v, want sorted [gpu, plain]", label, got)
			}
		}
		// Subsequent non-forced call uses the warm cache.
		gotC := rt.refreshExitNodes(context.Background(), false)
		if fetchCalls.Load() != 1 || len(gotC) != 2 || gotC[0].Name != "gpu" {
			t.Fatalf("cached call = (%+v, calls=%d), want [gpu, plain] with 1 call", gotC, fetchCalls.Load())
		}
	})
}

// Not parallel: mutates package-global appDeps via withAppDeps.
func TestRefreshExitNodesCancelledWaiterDoesNotCorruptSharedFetch(t *testing.T) {
	withAppDeps(t)

	synctest.Test(t, func(t *testing.T) {
		var fetchCalls atomic.Int32
		var fetchCtxErr atomic.Value
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		appDeps.Daemon.FetchRoomInfo = func(ctx context.Context, _ string) (roomInfo, error) {
			fetchCalls.Add(1)
			started <- struct{}{}
			<-release
			if err := ctx.Err(); err != nil {
				fetchCtxErr.Store(err)
				return roomInfo{}, err
			}
			return roomInfo{Nodes: []exitNodeInfo{
				{Name: "gpu", Status: "online", Relay: true, NAT: "full-cone"},
			}}, nil
		}

		rt := &upRuntime{
			relay:      "tunn.sh",
			shutdownCh: make(chan struct{}),
		}

		ctxA, cancelA := context.WithCancel(context.Background())
		resA := make(chan []exitNodeInfo, 1)
		go func() {
			resA <- rt.refreshExitNodes(ctxA, false)
		}()
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("fetch did not start")
		}

		resB := make(chan []exitNodeInfo, 1)
		go func() {
			resB <- rt.refreshExitNodes(context.Background(), false)
		}()
		// Wait until caller B is durably blocked on the shared in-flight call.
		synctest.Wait()

		// Cancel caller A while the shared fetch is still blocked; A must return promptly.
		cancelA()
		select {
		case gotA := <-resA:
			if len(gotA) != 0 {
				t.Fatalf("cancelled caller A got %+v, want empty prior cache", gotA)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("cancelled caller A did not return promptly")
		}

		// Unblock the shared fetch; caller B must receive the fresh result cleanly.
		close(release)
		select {
		case gotB := <-resB:
			if len(gotB) != 1 || gotB[0].Name != "gpu" {
				t.Fatalf("caller B got %+v, want [gpu]", gotB)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("caller B did not receive shared fetch result")
		}
		if err := fetchCtxErr.Load(); err != nil {
			t.Fatalf("shared fetch context was unexpectedly cancelled: %v", err)
		}
		if fetchCalls.Load() != 1 {
			t.Fatalf("fetchCalls = %d, want 1", fetchCalls.Load())
		}
		if snap := rt.exitStatusSnapshot(); len(snap.Nodes) != 1 || snap.Nodes[0].Name != "gpu" || snap.NodesFetchError != "" {
			t.Fatalf("snapshot after shared fetch = %+v, want [gpu] with no error", snap)
		}
	})
}

func TestUpExitDirectHosts(t *testing.T) {
	t.Parallel()
	def := exitdial.DirectHosts()
	if len(def) == 0 {
		t.Fatalf("exitdial.DirectHosts() = empty, want STUN secondary hosts")
	}
	hasHost := func(list []string, want string) bool {
		for _, h := range list {
			if h == want {
				return true
			}
		}
		return false
	}
	if hasHost(def, upDefaultRelay) {
		t.Fatalf("exitdial.DirectHosts() unexpectedly contains central relay %q: %v", upDefaultRelay, def)
	}
	for _, raw := range stun.DefaultSecondaries {
		h := raw
		if hostOnly, _, err := net.SplitHostPort(raw); err == nil {
			h = hostOnly
		}
		h = strings.ToLower(strings.TrimRight(strings.TrimSpace(h), "."))
		if !hasHost(def, h) {
			t.Errorf("exitdial.DirectHosts() missing STUN host %q: %v", h, def)
		}
	}
}

func TestExcludeUpSelfProxy(t *testing.T) {
	t.Setenv(ssh443.ExcludeProxyEnv, "")
	_ = os.Unsetenv(ssh443.ExcludeProxyEnv)

	cleanup1 := excludeUpSelfProxy("127.0.0.1:22880")
	if got := os.Getenv(ssh443.ExcludeProxyEnv); got != "127.0.0.1:22880" {
		t.Fatalf("%s = %q, want 127.0.0.1:22880", ssh443.ExcludeProxyEnv, got)
	}
	cleanup2 := excludeUpSelfProxy("127.0.0.1:23880")
	if got := os.Getenv(ssh443.ExcludeProxyEnv); got != "127.0.0.1:22880,127.0.0.1:23880" {
		t.Fatalf("%s = %q, want 127.0.0.1:22880,127.0.0.1:23880", ssh443.ExcludeProxyEnv, got)
	}
	cleanup2()
	if got := os.Getenv(ssh443.ExcludeProxyEnv); got != "127.0.0.1:22880" {
		t.Fatalf("after cleanup2, %s = %q, want 127.0.0.1:22880", ssh443.ExcludeProxyEnv, got)
	}
	cleanup1()
	cleanup1() // idempotent
	if _, ok := os.LookupEnv(ssh443.ExcludeProxyEnv); ok {
		t.Fatalf("after cleanup1, %s should be unset", ssh443.ExcludeProxyEnv)
	}
}

func TestUpExitMixedServerWiresDirectHostsAndBypassIP(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	t.Setenv(ssh443.ExcludeProxyEnv, "")
	_ = os.Unsetenv(ssh443.ExcludeProxyEnv)

	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }

	stunHost := exitdial.DirectHosts()[0]
	stunIP := netip.MustParseAddr("198.51.100.55")
	relayIP := netip.MustParseAddr("198.51.100.66")

	var (
		capturedDirectHosts []string
		capturedSrv         *exit.MixedServer
	)
	origNewExitServer := appDeps.Daemon.NewExitServer
	appDeps.Daemon.NewExitServer = func(cfg exit.MixedConfig) (*exit.MixedServer, error) {
		capturedDirectHosts = append([]string(nil), cfg.DirectHosts...)
		// Avoid real DNS lookups in tests.
		cfg.ResolveDirect = func(ctx context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case stunHost:
				return []netip.Addr{stunIP}, nil
			case "relay.example.test":
				return []netip.Addr{relayIP}, nil
			default:
				return nil, nil
			}
		}
		srv, err := origNewExitServer(cfg)
		capturedSrv = srv
		return srv, err
	}

	_, cancel, doneCh, _ := startTestUpServerWithRelay(t, "relay.example.test:2222", nil)

	for _, h := range capturedDirectHosts {
		if h == "relay.example.test" || h == upDefaultRelay {
			cancel()
			<-doneCh
			t.Fatalf("captured DirectHosts unexpectedly contains relay host %q: %v", h, capturedDirectHosts)
		}
	}
	if len(capturedDirectHosts) == 0 || capturedDirectHosts[0] != stunHost {
		cancel()
		<-doneCh
		t.Fatalf("captured DirectHosts = %v, want %q first", capturedDirectHosts, stunHost)
	}
	if capturedSrv == nil {
		cancel()
		<-doneCh
		t.Fatal("capturedSrv is nil")
	}

	// Verify serveUp excluded its own MixedServer listen address for ssh443.
	exitAddr := capturedSrv.Addr().String()
	if got := os.Getenv(ssh443.ExcludeProxyEnv); got != exitAddr {
		cancel()
		<-doneCh
		t.Fatalf("%s = %q while serveUp running, want %q", ssh443.ExcludeProxyEnv, got, exitAddr)
	}

	// Verify DirectHosts seeding populated the STUN host's resolved IP, not the relay IP.
	waitForCond(t, 2*time.Second, "DirectHosts STUN IP seeded into MixedServer bypassIPs", func() bool {
		return capturedSrv.IsBypassIP(stunIP)
	})
	if capturedSrv.IsBypassIP(relayIP) {
		cancel()
		<-doneCh
		t.Fatal("relay IP was unexpectedly seeded into MixedServer bypassIPs")
	}

	// Verify AddBypassIP updates MixedServer dynamically (used by OnPeerEndpoint).
	ampIP := netip.MustParseAddr("203.0.113.88")
	capturedSrv.AddBypassIP(ampIP)
	if !capturedSrv.IsBypassIP(ampIP) {
		cancel()
		<-doneCh
		t.Fatalf("MixedServer.IsBypassIP(%s) = false after AddBypassIP", ampIP)
	}

	// Verify shutdown cleans up ExcludeProxyEnv.
	cancel()
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("serveUp did not exit after cancel")
	}
	if got, ok := os.LookupEnv(ssh443.ExcludeProxyEnv); ok {
		t.Fatalf("%s = %q after serveUp shutdown, want unset", ssh443.ExcludeProxyEnv, got)
	}
}

func TestUpExitDirectBypassClearsOnSwitchAndDisable(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	appDeps.Daemon.FetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
		return roomInfo{Nodes: []exitNodeInfo{
			{Name: "exit-a", Status: "online", Relay: true, NAT: "full-cone", HostKey: "hk-a"},
			{Name: "exit-b", Status: "online", Relay: true, NAT: "full-cone", HostKey: "hk-b"},
		}}, nil
	}

	ipA := netip.MustParseAddr("93.184.216.34")
	ipB := netip.MustParseAddr("93.184.216.35")
	appDeps.Daemon.ExitDial = func(_ string, _ io.Writer) exit.DialFunc {
		return func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			switch node.Name {
			case "exit-a":
				return exit.DialResult{Session: &fakeExitSession{}, PathKind: string(exit.StatusDirectWAN), RemoteIP: ipA}, nil
			case "exit-b":
				return exit.DialResult{Session: &fakeExitSession{}, PathKind: string(exit.StatusDirectWAN), RemoteIP: ipB}, nil
			default:
				return exit.DialResult{}, fmt.Errorf("unexpected node %q", node.Name)
			}
		}
	}

	var capturedSrv *exit.MixedServer
	origNewExitServer := appDeps.Daemon.NewExitServer
	appDeps.Daemon.NewExitServer = func(cfg exit.MixedConfig) (*exit.MixedServer, error) {
		cfg.ResolveDirect = func(context.Context, string) ([]netip.Addr, error) { return nil, nil }
		srv, err := origNewExitServer(cfg)
		capturedSrv = srv
		return srv, err
	}

	addr, _, _, _ := startTestUpServerWithRelay(t, "relay.example.test:2222", nil)

	postExit := func(body string) {
		t.Helper()
		resp, err := http.Post("http://"+addr+"/v1/exit", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatalf("POST /v1/exit: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("POST /v1/exit %s -> %d: %s", body, resp.StatusCode, b)
		}
	}

	// Fetch nodes so POST /v1/exit accepts exit-a and exit-b.
	r, err := http.Get("http://" + addr + "/v1/exit")
	if err != nil {
		t.Fatalf("GET /v1/exit: %v", err)
	}
	_ = r.Body.Close()

	// 1. Select exit-a: ipA is bypassed dynamically via exitClient.RemoteIP().
	postExit(`{"enabled":true,"node":"exit-a"}`)
	if !capturedSrv.IsBypassIP(ipA) {
		t.Fatalf("IsBypassIP(%s) = false while exit-a is active", ipA)
	}
	if capturedSrv.IsBypassIP(ipB) {
		t.Fatalf("IsBypassIP(%s) = true while exit-a is active", ipB)
	}

	// 2. Switch to exit-b: ipA is no longer bypassed, ipB is bypassed.
	postExit(`{"node":"exit-b"}`)
	if capturedSrv.IsBypassIP(ipA) {
		t.Fatalf("IsBypassIP(%s) = true after switching to exit-b (should not be permanently pinned)", ipA)
	}
	if !capturedSrv.IsBypassIP(ipB) {
		t.Fatalf("IsBypassIP(%s) = false while exit-b is active", ipB)
	}

	// 3. Disable exit: neither IP is bypassed.
	postExit(`{"enabled":false}`)
	if capturedSrv.IsBypassIP(ipA) || capturedSrv.IsBypassIP(ipB) {
		t.Fatalf("IsBypassIP after disable: ipA=%v ipB=%v, want false/false",
			capturedSrv.IsBypassIP(ipA), capturedSrv.IsBypassIP(ipB))
	}
}

// Not parallel: mutates package-global appDeps via withAppDeps.
func TestUpExitClientConfigWiresThreeModeExitDial(t *testing.T) {
	withAppDeps(t)

	exitCfg := newUpExitClientConfig("relay.example.test", io.Discard, nil, nil)
	if exitCfg.Dial == nil || exitCfg.PeerRelayDial == nil || exitCfg.DirectDial == nil {
		t.Fatalf("newUpExitClientConfig missing 3-mode dialers: dial=%v peerRelay=%v direct=%v",
			exitCfg.Dial != nil, exitCfg.PeerRelayDial != nil, exitCfg.DirectDial != nil)
	}
	if exitCfg.DegradedRelays == nil {
		t.Fatal("newUpExitClientConfig did not wire shared DegradedRelays tracker")
	}
	if exitCfg.OnReset == nil {
		t.Fatal("newUpExitClientConfig did not wire OnReset")
	}

	// Custom dial override returns single-dial config without background probes.
	var customCalled bool
	customCfg := newUpExitClientConfig("relay.example.test", io.Discard, nil, func(relay string, _ io.Writer) exit.DialFunc {
		return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
			customCalled = true
			return exit.DialResult{}, nil
		}
	})
	if customCfg.PeerRelayDial != nil || customCfg.DirectDial != nil {
		t.Fatalf("customDial config unexpectedly set PeerRelayDial/DirectDial")
	}
	_, _ = customCfg.Dial(context.Background(), exit.ExitNode{Name: "exit-a"})
	if !customCalled {
		t.Fatal("customDial was not invoked")
	}
}

func startTestRoomInfoSSHServer(
	t *testing.T,
	handler func(cmd string, stdout, stderr io.Writer) int,
) (addr string, clientSigner ssh.Signer, gotUser *atomic.Value) {
	t.Helper()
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
	clientSigner, err = ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}

	gotUser = &atomic.Value{}
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			gotUser.Store(c.User())
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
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
				go ssh.DiscardRequests(reqs)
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
						for req := range chReqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var payload struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &payload)
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							code := handler(payload.Command, ch, ch.Stderr())
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&struct{ Status uint32 }{Status: uint32(code)}))
							return
						}
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String(), clientSigner, gotUser
}

func TestRunRoomInfoJSONInProcessDialRelaySSH(t *testing.T) {
	t.Parallel()

	t.Run("success_and_host_tunn_options", func(t *testing.T) {
		t.Parallel()
		var gotCmd atomic.Value
		addr, signer, gotUser := startTestRoomInfoSSHServer(t, func(cmd string, stdout, _ io.Writer) int {
			gotCmd.Store(cmd)
			_, _ = io.WriteString(stdout, `{"self":"workstation","nodes":[{"name":"gpu","status":"online","relay":true}],"devices":[{"fingerprint":"fp1","self":true}]}`+"\n")
			return 0
		})
		dataDir := t.TempDir()
		var gotOpts sshresolve.RelayDialOptions
		out, err := runRoomInfoJSONWithDial(
			context.Background(),
			addr,
			dataDir,
			[]string{"ssh", "-i", "/custom/key"},
			func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				gotOpts = opts
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		)
		if err != nil {
			t.Fatalf("runRoomInfoJSONWithDial: %v", err)
		}
		if gotOpts.ConfigHost != sshresolve.DefaultTargetProbeHost {
			t.Errorf("ConfigHost = %q, want %q", gotOpts.ConfigHost, sshresolve.DefaultTargetProbeHost)
		}
		if gotOpts.DataDir != dataDir {
			t.Errorf("DataDir = %q, want %q", gotOpts.DataDir, dataDir)
		}
		if u, _ := gotUser.Load().(string); u != "tunn" {
			t.Errorf("SSH user = %q, want tunn", u)
		}
		if cmd, _ := gotCmd.Load().(string); cmd != "info --json" {
			t.Errorf("SSH exec command = %q, want info --json", cmd)
		}
		info, err := parseRoomInfo(out)
		if err != nil || len(info.Nodes) != 1 || info.Nodes[0].Name != "gpu" || info.Roles == nil || !info.Roles.Device {
			t.Fatalf("parseRoomInfo = (%+v, %v)", info, err)
		}
		// Verify Option A pinned the relay host key in <DataDir>/relay_known_hosts.
		if _, err := os.Stat(sshresolve.RelayKnownHostsPath(dataDir)); err != nil {
			t.Errorf("relay_known_hosts not pinned: %v", err)
		}
	})

	t.Run("remote_stderr_error_surfaced", func(t *testing.T) {
		t.Parallel()
		addr, signer, _ := startTestRoomInfoSSHServer(t, func(_ string, _, stderr io.Writer) int {
			_, _ = io.WriteString(stderr, "tunn.sh: permission denied\n")
			return 1
		})
		dataDir := t.TempDir()
		_, err := runRoomInfoJSONWithDial(
			context.Background(),
			addr,
			dataDir,
			nil,
			func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		)
		if err == nil || !strings.Contains(err.Error(), "permission denied") {
			t.Fatalf("err = %v, want permission denied", err)
		}
	})
}

func TestUpExitRoomInfoEvictsIdleDirectOnOfflineOrSinceChange(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	// Verify parseRoomInfo preserves the RFC3339 "since" timestamp from info --json.
	t1 := time.Date(2026, 5, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(45 * time.Second)
	parsed, err := parseRoomInfo([]byte(`{"self":"dev","nodes":[{"name":"lan-exit","status":"online","relay":true,"host_key":"hk-lan","since":"2026-05-01T10:00:00Z"}]}`))
	if err != nil {
		t.Fatalf("parseRoomInfo: %v", err)
	}
	if len(parsed.Nodes) != 1 || parsed.Nodes[0].Since == nil || !parsed.Nodes[0].Since.Equal(t1) {
		t.Fatalf("parsed since = %+v, want %v", parsed.Nodes, t1)
	}

	var (
		mu       sync.Mutex
		status   = "online"
		sincePtr = &t1
		fetchErr error
	)
	appDeps.Daemon.FetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
		mu.Lock()
		st, sp, err := status, sincePtr, fetchErr
		mu.Unlock()
		if err != nil {
			return roomInfo{}, err
		}
		var sinceCopy *time.Time
		if sp != nil {
			cp := *sp
			sinceCopy = &cp
		}
		return roomInfo{Nodes: []exitNodeInfo{
			{Name: "lan-exit", Status: st, Relay: true, NAT: "cone", HostKey: "hk-lan", Since: sinceCopy},
		}}, nil
	}

	var (
		sessMu   sync.Mutex
		sessions []*fakeExitSession
	)
	appDeps.Daemon.ExitDial = func(_ string, _ io.Writer) exit.DialFunc {
		return func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			s := &fakeExitSession{}
			sessMu.Lock()
			sessions = append(sessions, s)
			sessMu.Unlock()
			return exit.DialResult{Session: s, PathKind: string(exit.StatusDirect)}, nil
		}
	}

	addr, _, _, _ := startTestUpServer(t, true)
	baseURL := "http://" + addr

	getExit := func(path string) exitStatus {
		t.Helper()
		resp, err := http.Get(baseURL + path)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		var out exitStatus
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode %s: %v", path, err)
		}
		return out
	}
	selectLan := func() exitStatus {
		t.Helper()
		resp, err := http.Post(baseURL+"/v1/exit", "application/json", strings.NewReader(`{"enabled":true,"node":"lan-exit"}`))
		if err != nil {
			t.Fatalf("POST /v1/exit: %v", err)
		}
		defer resp.Body.Close()
		var out exitStatus
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatalf("decode POST /v1/exit: %v", err)
		}
		return out
	}

	// 1. Select lan-exit (online, since=t1) -> StatusDirect.
	if sel := selectLan(); sel.Status != string(exit.StatusDirect) {
		t.Fatalf("initial status = %q, want %q", sel.Status, exit.StatusDirect)
	}

	// 2. Refresh with unchanged online + same since=t1 -> must NOT evict.
	if same := getExit("/v1/exit?refresh=1"); same.Status != string(exit.StatusDirect) {
		t.Fatalf("unchanged refresh evicted active session: status=%q", same.Status)
	}

	// 3. Transient FetchRoomInfo error -> must NOT falsely evict.
	mu.Lock()
	fetchErr = errors.New("temporary relay timeout")
	mu.Unlock()
	if transient := getExit("/v1/exit?refresh=1"); transient.Status != string(exit.StatusDirect) {
		t.Fatalf("transient fetch error evicted active session: status=%q", transient.Status)
	}

	// 4. Node flips offline while idle -> immediately evicted to StatusIdle.
	mu.Lock()
	fetchErr = nil
	status = "offline"
	sincePtr = nil
	mu.Unlock()
	afterOffline := getExit("/v1/exit?refresh=1")
	if afterOffline.Status != string(exit.StatusIdle) {
		t.Fatalf("status after offline refresh = %q, want %q", afterOffline.Status, exit.StatusIdle)
	}
	if afterOffline.SelectedNode != "lan-exit" {
		t.Fatalf("selected_node = %q, want lan-exit preserved", afterOffline.SelectedNode)
	}
	sessMu.Lock()
	s1 := sessions[0]
	sessMu.Unlock()
	if !s1.closed.Load() {
		t.Fatal("idle StatusDirect session 1 was not closed when node went offline")
	}

	// 5. Node comes back online with since=t1, re-select -> StatusDirect.
	mu.Lock()
	status = "online"
	sincePtr = &t1
	mu.Unlock()
	_ = getExit("/v1/exit?refresh=1")
	if sel := selectLan(); sel.Status != string(exit.StatusDirect) {
		t.Fatalf("re-select status = %q, want %q", sel.Status, exit.StatusDirect)
	}

	// 6. Node restarts fast without being observed offline (since changes t1 -> t2):
	//    idle StatusDirect session must be proactively evicted to StatusIdle.
	mu.Lock()
	sincePtr = &t2
	mu.Unlock()
	afterRestart := getExit("/v1/exit?refresh=1")
	if afterRestart.Status != string(exit.StatusIdle) {
		t.Fatalf("status after since-change refresh = %q, want %q", afterRestart.Status, exit.StatusIdle)
	}
	sessMu.Lock()
	s2 := sessions[len(sessions)-1]
	sessMu.Unlock()
	if !s2.closed.Load() {
		t.Fatal("idle StatusDirect session 2 was not closed when node since timestamp changed")
	}
}

func TestStoppedDeviceStatusPreservesCachedRoomNodes(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	newStoppedSupervisor := func(
		t *testing.T,
		fetchFn func(context.Context, string) (roomInfo, error),
	) (*daemonSupervisor, http.Handler) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		shutdownCh := make(chan struct{})
		t.Cleanup(func() {
			cancel()
			close(shutdownCh)
		})
		d := &daemonSupervisor{
			cfg: daemonSupervisorConfig{
				RelayOverride: "tunn.sh",
				RelaySet:      true,
			},
			ctx:        ctx,
			cancel:     cancel,
			shutdownCh: shutdownCh,
			panelAddr:  "127.0.0.1:22879",
			panelPort:  22879,
			logPath:    daemonLogFilePath(),
		}
		d.roomCache = newRoomInfoCache(
			shutdownCh,
			d.effectiveRelay,
			fetchFn,
			func() string { return "workstation-a" },
		)
		return d, d.buildPanelMux()
	}

	getStatus := func(t *testing.T, h http.Handler) (statusReport, map[string]any) {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/status", nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/status status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var rep statusReport
		if err := json.Unmarshal(rec.Body.Bytes(), &rep); err != nil {
			t.Fatalf("unmarshal statusReport: %v", err)
		}
		var raw map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
			t.Fatalf("unmarshal raw status JSON: %v", err)
		}
		return rep, raw
	}

	getExit := func(t *testing.T, h http.Handler, query string) exitStatus {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/v1/exit"+query, nil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /v1/exit%s status = %d, want 200 (body=%s)", query, rec.Code, rec.Body.String())
		}
		var out exitStatus
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("unmarshal exitStatus: %v", err)
		}
		return out
	}

	rawExitMap := func(t *testing.T, raw map[string]any) map[string]any {
		t.Helper()
		dev, ok := raw["device"].(map[string]any)
		if !ok {
			t.Fatalf("raw status missing device object: %+v", raw)
		}
		ex, ok := dev["exit"].(map[string]any)
		if !ok {
			t.Fatalf("raw status missing device.exit object: %+v", dev)
		}
		return ex
	}

	t.Run("empty_room_cache_omits_nodes", func(t *testing.T) {
		_, h := newStoppedSupervisor(t, func(context.Context, string) (roomInfo, error) {
			return roomInfo{}, nil
		})

		rep, raw := getStatus(t, h)
		if rep.Device.Running {
			t.Fatal("device.running = true, want false")
		}
		if rep.Device.Exit == nil {
			t.Fatal("device.exit is nil")
		}
		if rep.Device.Exit.Enabled || rep.Device.Exit.Status != string(exit.StatusIdle) {
			t.Fatalf("device.exit = %+v, want enabled=false status=idle", rep.Device.Exit)
		}
		if len(rep.Device.Exit.Nodes) != 0 || rep.Device.Exit.NodesFetchError != "" {
			t.Fatalf("device.exit cached fields = (nodes=%+v, err=%q), want empty", rep.Device.Exit.Nodes, rep.Device.Exit.NodesFetchError)
		}
		rawExit := rawExitMap(t, raw)
		if _, exists := rawExit["nodes"]; exists {
			t.Fatalf("raw device.exit should omit nodes when roomCache is empty: %+v", rawExit)
		}
		if _, exists := rawExit["nodes_fetch_error"]; exists {
			t.Fatalf("raw device.exit should omit nodes_fetch_error when empty: %+v", rawExit)
		}
	})

	t.Run("cached_nodes_and_fetch_error_preserved", func(t *testing.T) {
		var (
			mu       sync.Mutex
			fetchErr error
		)
		d, h := newStoppedSupervisor(t, func(_ context.Context, _ string) (roomInfo, error) {
			mu.Lock()
			err := fetchErr
			mu.Unlock()
			if err != nil {
				return roomInfo{}, err
			}
			return roomInfo{
				Roles: &roomRoles{Node: true},
				Nodes: []exitNodeInfo{
					{Name: "workstation-a", Status: "online", Platform: "linux/amd64", Relay: false},
					{Name: "exit-box", Status: "online", Platform: "linux/amd64", Note: "Primary exit relay", NAT: "cone", Relay: true},
					{Name: "workstation-b", Status: "online", Platform: "linux/arm64", Relay: false},
				},
			}, nil
		})

		// Simulate WebUI initial load: GET /v1/exit?refresh=1 populates roomCache.
		exitResp := getExit(t, h, "?refresh=1")
		if len(exitResp.Nodes) != 2 {
			t.Fatalf("GET /v1/exit returned %d nodes, want 2: %+v", len(exitResp.Nodes), exitResp.Nodes)
		}

		// Simulate 3s WebUI poll: GET /v1/status must retain cached peer nodes when Device is stopped.
		rep, raw := getStatus(t, h)
		if rep.Device.Running {
			t.Fatal("device.running = true, want false")
		}
		if rep.Device.Exit == nil {
			t.Fatal("device.exit is nil")
		}
		if rep.Device.Exit.Enabled || rep.Device.Exit.Status != string(exit.StatusIdle) {
			t.Fatalf("device.exit = %+v, want enabled=false status=idle", rep.Device.Exit)
		}
		if len(rep.Device.Exit.Nodes) != 2 {
			t.Fatalf("GET /v1/status device.exit.nodes len = %d, want 2: %+v", len(rep.Device.Exit.Nodes), rep.Device.Exit.Nodes)
		}
		if rep.Device.Exit.Nodes[0].Name != "exit-box" || !rep.Device.Exit.Nodes[0].Relay {
			t.Fatalf("nodes[0] = %+v, want exit-box relay", rep.Device.Exit.Nodes[0])
		}
		if rep.Device.Exit.Nodes[1].Name != "workstation-b" || rep.Device.Exit.Nodes[1].Relay {
			t.Fatalf("nodes[1] = %+v, want workstation-b non-relay", rep.Device.Exit.Nodes[1])
		}
		if rep.Device.Exit.NodesFetchError != "" {
			t.Fatalf("nodes_fetch_error = %q, want empty", rep.Device.Exit.NodesFetchError)
		}
		if _, exists := rawExitMap(t, raw)["nodes_fetch_error"]; exists {
			t.Fatalf("raw device.exit should omit empty nodes_fetch_error: %+v", rawExitMap(t, raw))
		}

		// Verify stoppedDeviceStatus itself stays untouched (offline CLI / golden fixtures).
		direct := stoppedDeviceStatus(d.panelAddr, d.panelPort, d.effectiveRelay(), d.logPath, rep.DaemonStatus)
		if direct.Exit == nil || len(direct.Exit.Nodes) != 0 || direct.Exit.NodesFetchError != "" {
			t.Fatalf("stoppedDeviceStatus() mutated Exit nodes/error: %+v", direct.Exit)
		}

		// Transient fetch error surfaces nodes_fetch_error while keeping cached peers on same relay.
		mu.Lock()
		fetchErr = errors.New("relay info failed")
		mu.Unlock()
		errExitResp := getExit(t, h, "?refresh=1")
		if errExitResp.NodesFetchError != "relay info failed" {
			t.Fatalf("GET /v1/exit nodes_fetch_error = %q, want %q", errExitResp.NodesFetchError, "relay info failed")
		}

		repErr, _ := getStatus(t, h)
		if repErr.Device.Exit == nil {
			t.Fatal("device.exit is nil on error")
		}
		if repErr.Device.Exit.NodesFetchError != "relay info failed" {
			t.Fatalf("GET /v1/status nodes_fetch_error = %q, want %q", repErr.Device.Exit.NodesFetchError, "relay info failed")
		}
		if len(repErr.Device.Exit.Nodes) != 2 {
			t.Fatalf("GET /v1/status dropped cached nodes on same-relay error: %+v", repErr.Device.Exit.Nodes)
		}
	})

	t.Run("fetch_error_without_prior_nodes", func(t *testing.T) {
		_, h := newStoppedSupervisor(t, func(context.Context, string) (roomInfo, error) {
			return roomInfo{}, errors.New("relay unreachable")
		})

		_ = getExit(t, h, "?refresh=1")
		rep, raw := getStatus(t, h)
		if rep.Device.Exit == nil {
			t.Fatal("device.exit is nil")
		}
		if rep.Device.Exit.NodesFetchError != "relay unreachable" {
			t.Fatalf("GET /v1/status nodes_fetch_error = %q, want %q", rep.Device.Exit.NodesFetchError, "relay unreachable")
		}
		if len(rep.Device.Exit.Nodes) != 0 {
			t.Fatalf("GET /v1/status nodes = %+v, want empty", rep.Device.Exit.Nodes)
		}
		if _, exists := rawExitMap(t, raw)["nodes"]; exists {
			t.Fatalf("raw device.exit should omit nodes when empty: %+v", rawExitMap(t, raw))
		}
	})
}
