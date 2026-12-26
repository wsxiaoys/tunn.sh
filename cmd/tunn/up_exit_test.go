package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/webproxy"
	"tunn.sh/internal/x/link/dial"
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
	upFetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	upRunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

	const maxBindAttempts = 5
	var (
		panelAddr string
		exitAddr  string
		bound     string
		lastErr   string
	)
	logPath := daemonLogFilePath()
	for range maxBindAttempts {
		panelPort := testport.FreeTCPPortPair(t)
		panelAddr = fmt.Sprintf("127.0.0.1:%d", panelPort)
		exitAddr = fmt.Sprintf("127.0.0.1:%d", panelPort+1)

		prevLog, _ := os.ReadFile(logPath)
		logOffset := len(prevLog)

		ctx, cancel := context.WithCancel(context.Background())
		readyCh := make(chan string, 1)
		doneCh := make(chan int, 1)
		var runErrb strings.Builder
		go func() {
			doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
				Mode:            daemonModeForegroundDevice,
				PanelListenAddr: panelAddr,
				RelayOverride:   "127.0.0.1:9",
				RelaySet:        true,
				LogPath:         logPath,
				OnReady:         func(b, _ string) { readyCh <- b },
			}, &runErrb)
		}()

		select {
		case bound = <-readyCh:
			t.Cleanup(func() {
				cancel()
				select {
				case <-doneCh:
				case <-time.After(5 * time.Second):
				}
			})
		case code := <-doneCh:
			cancel()
			attemptLog := runErrb.String()
			if data, err := os.ReadFile(logPath); err == nil {
				if len(data) >= logOffset {
					attemptLog += "\n" + string(data[logOffset:])
				} else {
					attemptLog += "\n" + string(data)
				}
			}
			lastErr = fmt.Sprintf("addr=%s exit=%d log=%q", panelAddr, code, attemptLog)
			if code == exitErr && testport.IsAddrInUseString(attemptLog) {
				continue
			}
			t.Fatalf("serveUp(%s) exited before ready (%s)", panelAddr, lastErr)
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatalf("serveUp(%s) did not become ready", panelAddr)
		}
		break
	}
	if bound == "" {
		t.Fatalf("serveUp failed with bind collision after %d attempts (%s)", maxBindAttempts, lastErr)
	}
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
	saveUpSeams(t)

	upRunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }

	var fetchCalls atomic.Int32
	upFetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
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
	upExitDial = func(_ string, _ io.Writer) exit.DialFunc {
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

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	var stderr strings.Builder
	go func() {
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   "127.0.0.1:9",
			RelaySet:        true,
			LogPath:         daemonLogFilePath(),
			OnReady:         func(bound, _ string) { readyCh <- bound },
		}, &stderr)
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("serveUp did not become ready (stderr %q)", stderr.String())
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
		}
	})

	baseURL := "http://" + addr

	// 1. GET /v1/status includes exit state.
	resp, err := http.Get(baseURL + "/v1/status")
	if err != nil {
		t.Fatalf("GET /v1/status: %v", err)
	}
	var statusRep statusReport
	if err := json.NewDecoder(resp.Body).Decode(&statusRep); err != nil {
		resp.Body.Close()
		t.Fatalf("decode /v1/status: %v", err)
	}
	resp.Body.Close()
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

	// 6. Select "gpu": dials immediately and reports direct-wan.
	r, b := postExit(`{"enabled":true,"node":"gpu"}`, map[string]string{"Sec-Fetch-Site": "same-origin"})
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
	saveUpSeams(t)

	upFetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	upRunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	// Non-loopback bind address must be refused by exit.NewMixedServer.
	upExitListenAddr = func(int) string { return "0.0.0.0:22880" }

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
	saveUpSeams(t)
	// Snapshot a nonexistent ssh binary before serveUp constructs webproxy.NewHandler,
	// so *.tunn requests fail fast and return the webproxy 502 page.
	t.Setenv("TUNN_SSH", "/nonexistent-ssh-for-test")

	upRunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }
	upFetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
		return roomInfo{Nodes: []exitNodeInfo{
			{Name: "gpu", Status: "online", Relay: true, NAT: "full-cone", HostKey: "hk-gpu"},
			{Name: "sym-node", Status: "online", Relay: true, NAT: "symmetric", HostKey: "hk-sym"},
		}}, nil
	}
	upExitDial = func(_ string, _ io.Writer) exit.DialFunc {
		return func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: &fakeExitSession{}, PathKind: string(exit.StatusDirect)}, nil
		}
	}

	var (
		pacMu        sync.Mutex
		appliedURLs  []string
		restoreCalls int
	)
	upApplyPAC = func(pacURL, _ string) (sysproxy.ApplyResult, error) {
		pacMu.Lock()
		appliedURLs = append(appliedURLs, pacURL)
		pacMu.Unlock()
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	upRestorePAC = func(_ string) ([]string, []string, error) {
		pacMu.Lock()
		restoreCalls++
		pacMu.Unlock()
		return []string{"Wi-Fi"}, nil, nil
	}
	upLoadPACState = func(string) (sysproxy.State, bool, error) {
		return sysproxy.State{}, false, nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	var stderr strings.Builder
	go func() {
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   "127.0.0.1:9",
			RelaySet:        true,
			LogPath:         daemonLogFilePath(),
			OnReady:         func(bound, _ string) { readyCh <- bound },
		}, &stderr)
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("serveUp did not become ready (stderr %q)", stderr.String())
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
		}
	})

	baseURL := "http://" + addr
	stResp, err := http.Get(baseURL + "/v1/status")
	if err != nil {
		t.Fatalf("GET /v1/status: %v", err)
	}
	var stRep statusReport
	if err := json.NewDecoder(stResp.Body).Decode(&stRep); err != nil {
		stResp.Body.Close()
		t.Fatalf("decode /v1/status: %v", err)
	}
	stResp.Body.Close()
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

	// Verify the unified proxy (:22880) always routes *.tunn regardless of
	// web_enabled or exitEnabled; with TUNN_SSH set to a nonexistent binary
	// before serveUp, the webproxy dial fails fast and returns its 502 page.
	unifiedProxyClient := &http.Client{
		Transport: &http.Transport{
			Proxy: http.ProxyURL(&url.URL{Scheme: "http", Host: exitAddr}),
		},
		Timeout: 2 * time.Second,
	}
	assertUnifiedRoutesTunn := func(stage string) {
		t.Helper()
		resp, err := unifiedProxyClient.Get("http://box.tunn:8080/hello")
		if err != nil {
			t.Fatalf("%s: proxied GET *.tunn to unified proxy: %v", stage, err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("%s: read unified proxy response body: %v", stage, err)
		}
		if resp.StatusCode == http.StatusForbidden {
			t.Fatalf("%s: unified proxy rejected *.tunn with 403", stage)
		}
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("%s: unified proxy status = %d, want %d (body %q)", stage, resp.StatusCode, http.StatusBadGateway, string(body))
		}
		if !strings.Contains(string(body), "<title>502 Bad Gateway · tunn</title>") {
			t.Fatalf("%s: unified proxy 502 body missing webproxy marker: %q", stage, string(body))
		}
	}

	// 1. *.tunn Web (PAC) is OFF: toggling Exit on & off does NOT call ApplyPAC/RestorePAC,
	// /proxy.pac stays plain *.tunn-only, and :22880 routes *.tunn.
	assertPlainPAC("initial")
	assertUnifiedRoutesTunn("web=off,exit=off")

	postJSON("/v1/exit", `{"enabled":true,"node":"gpu"}`)
	assertPlainPAC("web=off,exit=on")
	assertUnifiedRoutesTunn("web=off,exit=on")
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
	assertUnifiedRoutesTunn("web=on,exit=off")

	// 3. Enable Exit, switch Exit node, and disable Exit while web=on ->
	// NEVER calls ApplyPAC or RestorePAC, NEVER changes /proxy.pac.
	postJSON("/v1/exit", `{"enabled":true,"node":"gpu"}`)
	assertPlainPAC("web=on,exit=on")
	assertUnifiedRoutesTunn("web=on,exit=on")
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
	saveUpSeams(t)

	upLocalNodeName = func() string { return "self-box" }
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }
	upRunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) { return sysproxy.ApplyResult{}, nil }
	upRestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	upLoadPACState = func(string) (sysproxy.State, bool, error) { return sysproxy.State{}, false, nil }

	rawNodes := []exitNodeInfo{
		{Name: "self-box", Status: "online", Relay: true, NAT: "cone"},
		{Name: "peer-relay", Status: "online", Relay: true, NAT: "cone"},
		{Name: "peer-client", Status: "online", Relay: false},
	}

	// 1. defaultExitNode skips the local node even when it is first and highest-ranked.
	best, ok := defaultExitNode(rawNodes)
	if !ok || best.Name != "peer-relay" {
		t.Fatalf("defaultExitNode = (%+v, %v), want peer-relay", best, ok)
	}

	upFetchRoomInfo = func(context.Context, string) (roomInfo, error) {
		return roomInfo{Nodes: rawNodes}, nil
	}
	upExitDial = func(string, io.Writer) exit.DialFunc {
		return func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: &fakeExitSession{}, PathKind: "direct"}, nil
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	var stderr strings.Builder
	go func() {
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   "127.0.0.1:9",
			RelaySet:        true,
			LogPath:         daemonLogFilePath(),
			OnReady:         func(bound, _ string) { readyCh <- bound },
		}, &stderr)
	}()
	var addr string
	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("serveUp did not become ready (stderr %q)", stderr.String())
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
		}
	})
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
	saveUpSeams(t)

	upFetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	upRunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }

	var capturedDialTunn exit.DialTunnFunc
	var capturedShouldRewriteTunn func(string, uint16) bool
	origNewExitServer := upNewExitServer
	upNewExitServer = func(cfg exit.MixedConfig) (*exit.MixedServer, error) {
		capturedDialTunn = cfg.DialTunn
		capturedShouldRewriteTunn = cfg.ShouldRewriteTunn
		return origNewExitServer(cfg)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	var stderr strings.Builder
	go func() {
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   "127.0.0.1:9",
			RelaySet:        true,
			LogPath:         daemonLogFilePath(),
			OnReady:         func(bound, _ string) { readyCh <- bound },
		}, &stderr)
	}()

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("serveUp did not become ready (stderr %q)", stderr.String())
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
		}
	})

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

func TestFetchRoomNodesArgsFor(t *testing.T) {
	statusEnv(t)
	wantControlPath := "ControlPath=" + cli.ControlSocketPath()

	hasPair := func(args []string, k, v string) bool {
		for i := 0; i+1 < len(args); i++ {
			if args[i] == k && args[i+1] == v {
				return true
			}
		}
		return false
	}
	hasSubstr := func(args []string, sub string) bool {
		for _, a := range args {
			if strings.Contains(a, sub) {
				return true
			}
		}
		return false
	}

	for _, goos := range []string{"darwin", "linux"} {
		args := fetchRoomNodesArgsFor(goos, "tunn.sh")
		if len(args) < 3 || args[len(args)-3] != "tunn.sh" || args[len(args)-2] != "info" || args[len(args)-1] != "--json" {
			t.Fatalf("%s args tail = %v, want [..., tunn.sh, info, --json]", goos, args)
		}
		for _, opt := range []string{
			"ConnectTimeout=5",
			"ControlMaster=auto",
			wantControlPath,
			"ControlPersist=300",
			"BatchMode=yes",
		} {
			if !hasPair(args, "-o", opt) {
				t.Errorf("%s args missing -o %s: %v", goos, opt, args)
			}
		}
		if hasSubstr(args, "-p") {
			t.Errorf("%s args for default port should omit -p: %v", goos, args)
		}

		args22 := fetchRoomNodesArgsFor(goos, "tunn.sh:22")
		if hasSubstr(args22, "-p") {
			t.Errorf("%s args for port 22 should omit -p: %v", goos, args22)
		}

		argsPort := fetchRoomNodesArgsFor(goos, "relay.example:2222")
		if !hasPair(argsPort, "-p", "2222") {
			t.Errorf("%s args for non-22 port missing -p 2222: %v", goos, argsPort)
		}
		if argsPort[len(argsPort)-3] != "relay.example" {
			t.Errorf("%s args host = %q, want relay.example (%v)", goos, argsPort[len(argsPort)-3], argsPort)
		}
	}

	winArgs := fetchRoomNodesArgsFor("windows", "relay.example:2222")
	for _, forbidden := range []string{"ControlMaster", "ControlPath", "ControlPersist"} {
		if hasSubstr(winArgs, forbidden) {
			t.Errorf("windows args unexpectedly contain %s: %v", forbidden, winArgs)
		}
	}
	for _, opt := range []string{"ConnectTimeout=5", "BatchMode=yes"} {
		if !hasPair(winArgs, "-o", opt) {
			t.Errorf("windows args missing -o %s: %v", opt, winArgs)
		}
	}
	if !hasPair(winArgs, "-p", "2222") {
		t.Errorf("windows args missing -p 2222: %v", winArgs)
	}
	if len(winArgs) < 3 || winArgs[len(winArgs)-3] != "relay.example" || winArgs[len(winArgs)-2] != "info" || winArgs[len(winArgs)-1] != "--json" {
		t.Fatalf("windows args tail = %v, want [..., relay.example, info, --json]", winArgs)
	}
}

func TestRefreshExitNodesDeduplicatesConcurrentCalls(t *testing.T) {
	saveUpSeams(t)

	synctest.Test(t, func(t *testing.T) {
		var fetchCalls atomic.Int32
		started := make(chan struct{}, 4)
		release := make(chan struct{})
		upFetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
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

func TestRefreshExitNodesCancelledWaiterDoesNotCorruptSharedFetch(t *testing.T) {
	saveUpSeams(t)

	synctest.Test(t, func(t *testing.T) {
		var fetchCalls atomic.Int32
		var fetchCtxErr atomic.Value
		started := make(chan struct{}, 2)
		release := make(chan struct{})
		upFetchRoomInfo = func(ctx context.Context, _ string) (roomInfo, error) {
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
	def := upExitDirectHosts()
	if len(def) == 0 {
		t.Fatalf("upExitDirectHosts() = empty, want STUN secondary hosts")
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
		t.Fatalf("upExitDirectHosts() unexpectedly contains central relay %q: %v", upDefaultRelay, def)
	}
	for _, raw := range stun.DefaultSecondaries {
		h := raw
		if hostOnly, _, err := net.SplitHostPort(raw); err == nil {
			h = hostOnly
		}
		h = strings.ToLower(strings.TrimRight(strings.TrimSpace(h), "."))
		if !hasHost(def, h) {
			t.Errorf("upExitDirectHosts() missing STUN host %q: %v", h, def)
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
	saveUpSeams(t)
	t.Setenv(ssh443.ExcludeProxyEnv, "")
	_ = os.Unsetenv(ssh443.ExcludeProxyEnv)

	upFetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	upRunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }

	stunHost := upExitDirectHosts()[0]
	stunIP := netip.MustParseAddr("198.51.100.55")
	relayIP := netip.MustParseAddr("198.51.100.66")

	var (
		capturedDirectHosts []string
		capturedSrv         *exit.MixedServer
	)
	origNewExitServer := upNewExitServer
	upNewExitServer = func(cfg exit.MixedConfig) (*exit.MixedServer, error) {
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

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	var stderr strings.Builder
	go func() {
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   "relay.example.test:2222",
			RelaySet:        true,
			LogPath:         daemonLogFilePath(),
			OnReady:         func(bound, _ string) { readyCh <- bound },
		}, &stderr)
	}()

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("serveUp did not become ready (stderr %q)", stderr.String())
	}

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
	deadline := time.Now().Add(2 * time.Second)
	for !capturedSrv.IsBypassIP(stunIP) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !capturedSrv.IsBypassIP(stunIP) {
		cancel()
		<-doneCh
		t.Fatal("DirectHosts resolved STUN IP was not seeded into MixedServer bypassIPs")
	}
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
	saveUpSeams(t)

	upRunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }
	upFetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
		return roomInfo{Nodes: []exitNodeInfo{
			{Name: "exit-a", Status: "online", Relay: true, NAT: "full-cone", HostKey: "hk-a"},
			{Name: "exit-b", Status: "online", Relay: true, NAT: "full-cone", HostKey: "hk-b"},
		}}, nil
	}

	ipA := netip.MustParseAddr("93.184.216.34")
	ipB := netip.MustParseAddr("93.184.216.35")
	upExitDial = func(_ string, _ io.Writer) exit.DialFunc {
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
	origNewExitServer := upNewExitServer
	upNewExitServer = func(cfg exit.MixedConfig) (*exit.MixedServer, error) {
		cfg.ResolveDirect = func(context.Context, string) ([]netip.Addr, error) { return nil, nil }
		srv, err := origNewExitServer(cfg)
		capturedSrv = srv
		return srv, err
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	var stderr strings.Builder
	go func() {
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			RelayOverride:   "relay.example.test:2222",
			RelaySet:        true,
			LogPath:         daemonLogFilePath(),
			OnReady:         func(bound, _ string) { readyCh <- bound },
		}, &stderr)
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatalf("serveUp did not become ready (stderr %q)", stderr.String())
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
		}
	})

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

func TestMergeUpExitRelayExcludesCaseInsensitiveDedup(t *testing.T) {
	tracker := exit.NewDegradedRelayTracker(time.Minute)
	tracker.Mark("Exit-A", " AMP-2 ")
	tracker.Mark("exit-a.tunn", "AMP-1")
	ctx := exit.WithExcludePeerRelays(context.Background(), []string{"amp-1", " Amp-3 ", "AMP-2", ""})

	got := mergeUpExitRelayExcludes(ctx, "exit-a.tunn", tracker)
	if strings.Join(got, ",") != "amp-1,amp-2,amp-3" {
		t.Fatalf("mergeUpExitRelayExcludes = %v, want [amp-1 amp-2 amp-3]", got)
	}

	tracker.Clear()
	got = mergeUpExitRelayExcludes(context.Background(), "exit-a", tracker)
	if len(got) != 0 {
		t.Fatalf("mergeUpExitRelayExcludes after Clear = %v, want empty", got)
	}
}

func TestUpExitClientConfigWiresSharedDegradedRelaysIntoDirectDial(t *testing.T) {
	saveUpSeams(t)
	origDialExit := upDialExit
	origAutoMigrate := upAutoMigrateOnConnected
	t.Cleanup(func() {
		upDialExit = origDialExit
		upAutoMigrateOnConnected = origAutoMigrate
		upExitDegradedRelays.Clear()
		upExitDegraded.Clear()
	})

	upExitDegradedRelays.Clear()
	upExitDegraded.Clear()
	upExitDegradedRelays.Mark("exit-a", "AMP-1")

	var (
		autoMigrateCalled bool
		autoMigrateOpts   exitdial.AutoMigrateOptions
		capturedDialCfg   exitdial.ExitDialConfig
	)
	upAutoMigrateOnConnected = func(opts exitdial.AutoMigrateOptions) func(*dial.ExitConn, *exit.Session) func() {
		autoMigrateCalled = true
		autoMigrateOpts = opts
		return func(*dial.ExitConn, *exit.Session) func() { return nil }
	}
	upDialExit = func(_ context.Context, cfg exitdial.ExitDialConfig, _ exit.ExitNode) (exit.DialResult, error) {
		capturedDialCfg = cfg
		return exit.DialResult{}, nil
	}

	exitCfg := newUpExitClientConfig("relay.example.test", io.Discard, nil, nil)
	if exitCfg.DegradedRelays != upExitDegradedRelays {
		t.Fatalf("exitCfg.DegradedRelays = %p, want %p", exitCfg.DegradedRelays, upExitDegradedRelays)
	}

	ctx := exit.WithExcludePeerRelays(context.Background(), []string{"amp-2"})
	node := exit.ExitNode{Name: "exit-a"}

	// 1. DirectDial (used for background direct recovery) must attach
	// AutoMigrateOnConnected with the shared upExitDegradedRelays ledger so a
	// post-recovery roam failure clears stale relays, while leaving
	// ExcludePeerRelays empty on direct-only dials.
	autoMigrateCalled = false
	autoMigrateOpts = exitdial.AutoMigrateOptions{}
	capturedDialCfg = exitdial.ExitDialConfig{}
	if _, err := exitCfg.DirectDial(ctx, node); err != nil {
		t.Fatalf("DirectDial: %v", err)
	}
	if !autoMigrateCalled || capturedDialCfg.OnConnected == nil {
		t.Fatalf("DirectDial did not wire AutoMigrateOnConnected (called=%v onConnected=%v)", autoMigrateCalled, capturedDialCfg.OnConnected != nil)
	}
	if autoMigrateOpts.Target != "exit-a" || autoMigrateOpts.Degraded != upExitDegraded || autoMigrateOpts.DegradedRelays != upExitDegradedRelays {
		t.Fatalf("DirectDial AutoMigrateOptions = %+v, want Target=exit-a Degraded=%p DegradedRelays=%p",
			autoMigrateOpts, upExitDegraded, upExitDegradedRelays)
	}
	directDialCfg := capturedDialCfg.BuildDialConfig(ctx, "exit-a")
	if !directDialCfg.DirectOnly || directDialCfg.PeerRelayOnly {
		t.Fatalf("DirectDial BuildDialConfig DirectOnly=%v PeerRelayOnly=%v, want true/false",
			directDialCfg.DirectOnly, directDialCfg.PeerRelayOnly)
	}
	if len(directDialCfg.ExcludePeerRelays) != 0 {
		t.Fatalf("DirectDial BuildDialConfig ExcludePeerRelays = %v, want empty", directDialCfg.ExcludePeerRelays)
	}

	// 2. Full Dial merges degraded + context exclusions and shares the ledger.
	autoMigrateCalled = false
	autoMigrateOpts = exitdial.AutoMigrateOptions{}
	capturedDialCfg = exitdial.ExitDialConfig{}
	if _, err := exitCfg.Dial(ctx, node); err != nil {
		t.Fatalf("Dial: %v", err)
	}
	if !autoMigrateCalled || autoMigrateOpts.DegradedRelays != upExitDegradedRelays {
		t.Fatalf("Dial AutoMigrateOptions.DegradedRelays = %p (called=%v), want %p",
			autoMigrateOpts.DegradedRelays, autoMigrateCalled, upExitDegradedRelays)
	}
	fullDialCfg := capturedDialCfg.BuildDialConfig(ctx, "exit-a")
	if fullDialCfg.DirectOnly || fullDialCfg.PeerRelayOnly {
		t.Fatalf("Dial BuildDialConfig DirectOnly=%v PeerRelayOnly=%v, want false/false",
			fullDialCfg.DirectOnly, fullDialCfg.PeerRelayOnly)
	}
	if strings.Join(fullDialCfg.ExcludePeerRelays, ",") != "amp-1,amp-2" {
		t.Fatalf("Dial BuildDialConfig ExcludePeerRelays = %v, want [amp-1 amp-2]", fullDialCfg.ExcludePeerRelays)
	}

	// 3. PeerRelayDial merges degraded + context exclusions and does not attach AutoMigrate.
	autoMigrateCalled = false
	capturedDialCfg = exitdial.ExitDialConfig{}
	if _, err := exitCfg.PeerRelayDial(ctx, node); err != nil {
		t.Fatalf("PeerRelayDial: %v", err)
	}
	if autoMigrateCalled || capturedDialCfg.OnConnected != nil {
		t.Fatalf("PeerRelayDial unexpectedly wired AutoMigrateOnConnected")
	}
	peerDialCfg := capturedDialCfg.BuildDialConfig(ctx, "exit-a")
	if peerDialCfg.DirectOnly || !peerDialCfg.PeerRelayOnly {
		t.Fatalf("PeerRelayDial BuildDialConfig DirectOnly=%v PeerRelayOnly=%v, want false/true",
			peerDialCfg.DirectOnly, peerDialCfg.PeerRelayOnly)
	}
	if strings.Join(peerDialCfg.ExcludePeerRelays, ",") != "amp-1,amp-2" {
		t.Fatalf("PeerRelayDial BuildDialConfig ExcludePeerRelays = %v, want [amp-1 amp-2]", peerDialCfg.ExcludePeerRelays)
	}
}
