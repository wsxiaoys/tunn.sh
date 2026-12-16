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
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/usersvc"
	"tunn.sh/internal/webproxy"
)

func TestUpPortPlusOneDerivationAndFlags(t *testing.T) {
	home, _ := statusEnv(t)
	stubUpOS(t, "linux")

	removedFlag := strings.Join([]string{"--exit", "port"}, "-")
	removedKey := strings.Join([]string{"exit", "port"}, "_")

	// The removed exit port flag and out-of-range --port values (including 65535,
	// which leaves no room for port+1) exit with usage.
	invalidCases := [][]string{
		{"up", removedFlag, "22880"},
		{"up", removedFlag, "0"},
		{"up", "--port", "0"},
		{"up", "--port", "65535"},
		{"up", "--port", "70000"},
		{"_up", removedFlag, "22880"},
		{"_up", removedFlag, "0"},
		{"_up", "--port", "0"},
		{"_up", "--port", "65535"},
		{"_up", "--port", "70000"},
	}
	for _, args := range invalidCases {
		var out, errb strings.Builder
		if code := run(args, &out, &errb); code != exitUsage {
			t.Errorf("run(%v) exit = %d, want %d (stderr %q)", args, code, exitUsage, errb.String())
		}
	}

	// Default --port 22879 derives exit 127.0.0.1:22880, does not write prefs.json,
	// and does not include the removed flag in the systemd unit argv.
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
	if _, err := os.Stat(prefs.Path(env.DataDir())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("runUp unexpectedly wrote prefs.json (stat err = %v)", err)
	}
	unitBytes, err := os.ReadFile(usersvc.UnitPath(home, upUnitName))
	if err != nil {
		t.Fatalf("read systemd unit: %v", err)
	}
	if strings.Contains(string(unitBytes), removedFlag) {
		t.Errorf("systemd unit should not contain %s:\n%s", removedFlag, unitBytes)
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
	if _, err := os.Stat(prefs.Path(env.DataDir())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("runUp(23879) unexpectedly wrote prefs.json (stat err = %v)", err)
	}
	unitBytes, err = os.ReadFile(usersvc.UnitPath(home, upUnitName))
	if err != nil {
		t.Fatalf("read systemd unit (23879): %v", err)
	}
	if strings.Contains(string(unitBytes), removedFlag) {
		t.Errorf("systemd unit (23879) should not contain %s:\n%s", removedFlag, unitBytes)
	}

	// Live serveUp on 127.0.0.1:23879 binds the exit Mixed proxy on 127.0.0.1:23880,
	// writes only {"port":23879} to up.json, leaves prefs.json untouched, and reports
	// 127.0.0.1:23880 in /v1/status without a separate exit port key on device.
	upRunSignal = func(ctx context.Context, _ dialcli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- serveUp(ctx, upDaemonConfig{
			Addr:       "127.0.0.1:23879",
			Relay:      "127.0.0.1:9",
			LogPath:    upLogPath(),
			Foreground: true,
			OnReady:    func(bound string) { readyCh <- bound },
		}, &strings.Builder{})
	}()

	var bound string
	select {
	case bound = <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("serveUp(23879) did not become ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
		}
	})
	if bound != "127.0.0.1:23879" {
		t.Fatalf("bound = %q, want 127.0.0.1:23879", bound)
	}

	rawUp, err := os.ReadFile(upStatePath())
	if err != nil {
		t.Fatalf("read up.json: %v", err)
	}
	if strings.Contains(string(rawUp), removedKey) {
		t.Errorf("up.json should not contain %s: %s", removedKey, rawUp)
	}
	var upFields map[string]any
	if err := json.Unmarshal(rawUp, &upFields); err != nil {
		t.Fatalf("unmarshal up.json: %v", err)
	}
	if len(upFields) != 1 || upFields["port"] != float64(23879) {
		t.Fatalf("up.json fields = %v, want only port=23879", upFields)
	}
	if _, err := os.Stat(prefs.Path(env.DataDir())); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("serveUp unexpectedly wrote prefs.json (stat err = %v)", err)
	}

	resp, err := http.Get("http://127.0.0.1:23879/v1/status")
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
	if statusRep.Device.Exit.Listen != "127.0.0.1:23880" ||
		statusRep.Device.Exit.SOCKS5URL != "socks5h://127.0.0.1:23880" ||
		statusRep.Device.Exit.HTTPURL != "http://127.0.0.1:23880" {
		t.Fatalf("status device.exit = %+v, want listen/urls on 127.0.0.1:23880", statusRep.Device.Exit)
	}
	// Verify the Mixed proxy is actually listening on 127.0.0.1:23880.
	c, err := net.DialTimeout("tcp", "127.0.0.1:23880", 2*time.Second)
	if err != nil {
		t.Fatalf("dial exit proxy 127.0.0.1:23880: %v", err)
	}
	_ = c.Close()

	// localDeviceStatus also derives exit port as port + 1 from upListenAddr().
	lds := localDeviceStatus()
	if lds.Exit == nil || lds.Exit.Listen != "127.0.0.1:23880" ||
		lds.Exit.SOCKS5URL != "socks5h://127.0.0.1:23880" ||
		lds.Exit.HTTPURL != "http://127.0.0.1:23880" {
		t.Fatalf("localDeviceStatus().Exit = %+v, want 127.0.0.1:23880", lds.Exit)
	}
}

func TestUpStatePortRoundTrip(t *testing.T) {
	statusEnv(t)
	want := upState{Port: 22879}
	if err := saveUpState(upStatePath(), want); err != nil {
		t.Fatalf("saveUpState: %v", err)
	}
	got, ok, err := loadUpState(upStatePath())
	if err != nil || !ok {
		t.Fatalf("loadUpState = (%+v, %v, %v), want ok", got, ok, err)
	}
	if got != want {
		t.Fatalf("loadUpState = %+v, want %+v", got, want)
	}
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

	upRunSignal = func(ctx context.Context, _ dialcli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }

	var fetchCalls atomic.Int32
	upFetchExitNodes = func(_ context.Context, _ string) ([]exitNodeInfo, error) {
		fetchCalls.Add(1)
		return []exitNodeInfo{
			{Name: "plain", Online: true, Relay: false, HostKey: "hk-plain"},
			{Name: "sym-node", Online: true, Relay: true, NAT: "symmetric", HostKey: "hk-sym"},
			{Name: "offline-relay", Online: false, Relay: true, HostKey: "hk-off"},
			{Name: "gpu", Online: true, Relay: true, NAT: "full-cone", HostKey: "hk-gpu"},
		}, nil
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
				return exit.DialResult{Session: s, PathKind: string(exit.StatusPeerRelay)}, nil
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
	go func() {
		doneCh <- serveUp(ctx, upDaemonConfig{
			Addr:       "127.0.0.1:0",
			Relay:      "127.0.0.1:9",
			LogPath:    upLogPath(),
			Foreground: true,
			OnReady:    func(bound string) { readyCh <- bound },
		}, &strings.Builder{})
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("serveUp did not become ready")
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-doneCh:
		case <-time.After(5 * time.Second):
		}
	})

	baseURL := "http://" + addr

	// 1. up.json records only the panel port.
	st, ok, err := loadUpState(upStatePath())
	if err != nil || !ok || st.Port <= 0 {
		t.Fatalf("up.json = (%+v, %v, %v), want positive port", st, ok, err)
	}

	// 2. GET /v1/status includes exit state.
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
	if !exSel.Enabled || exSel.SelectedNode != "sym-node" || exSel.Status != string(exit.StatusPeerRelay) {
		t.Fatalf("switch sym-node = %+v, want peer-relay", exSel)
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

	upRunSignal = func(ctx context.Context, _ dialcli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	// Non-loopback bind address must be refused by exit.NewMixedServer.
	upExitListenAddr = func(int) string { return "0.0.0.0:22880" }

	var stderr strings.Builder
	code := serveUp(context.Background(), upDaemonConfig{
		Addr:    "127.0.0.1:0",
		Relay:   "127.0.0.1:9",
		LogPath: upLogPath(),
	}, &stderr)
	if code != exitErr {
		t.Fatalf("serveUp with non-loopback exit addr = %d, want %d (stderr %q)", code, exitErr, stderr.String())
	}
	if !strings.Contains(stderr.String(), "loopback") {
		t.Errorf("stderr missing loopback error: %q", stderr.String())
	}
}

func TestUpExitTogglePACSynchronization(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)

	upRunSignal = func(ctx context.Context, _ dialcli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }
	upFetchExitNodes = func(_ context.Context, _ string) ([]exitNodeInfo, error) {
		return []exitNodeInfo{
			{Name: "gpu", Online: true, Relay: true, NAT: "full-cone", HostKey: "hk-gpu"},
			{Name: "sym-node", Online: true, Relay: true, NAT: "symmetric", HostKey: "hk-sym"},
		}, nil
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
	go func() {
		doneCh <- serveUp(ctx, upDaemonConfig{
			Addr:       "127.0.0.1:0",
			Relay:      "127.0.0.1:9",
			LogPath:    upLogPath(),
			Foreground: true,
			OnReady:    func(bound string) { readyCh <- bound },
		}, &strings.Builder{})
	}()

	var addr string
	select {
	case addr = <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("serveUp did not become ready")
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

	// 1. Browser proxy is OFF: toggling Exit on & off does NOT call ApplyPAC/RestorePAC and keeps served PAC plain.
	postJSON("/v1/exit", `{"enabled":true,"node":"gpu"}`)
	if body := getPAC(); strings.Contains(body, exitAddr) {
		t.Fatalf("PAC while web=off should stay plain, got:\n%s", body)
	}
	if urls, restores := snapshotPACCalls(); len(urls) != 0 || restores != 0 {
		t.Fatalf("while web=off: ApplyPAC=%v restores=%d, want 0/0", urls, restores)
	}
	postJSON("/v1/exit", `{"enabled":false}`)
	if urls, restores := snapshotPACCalls(); len(urls) != 0 || restores != 0 {
		t.Fatalf("while web=off after disable: ApplyPAC=%v restores=%d, want 0/0", urls, restores)
	}

	// 2. Enable browser proxy while Exit is OFF -> applies plain PAC (no ?v=).
	postJSON("/v1/web", `{"enabled":true}`)
	urls, _ := snapshotPACCalls()
	if len(urls) != 1 || urls[0] != baseURL+webproxy.PACPath {
		t.Fatalf("after web=on: ApplyPAC=%v, want [%s]", urls, baseURL+webproxy.PACPath)
	}
	if body := getPAC(); strings.Contains(body, exitAddr) {
		t.Fatalf("PAC with web=on, exit=off should be plain, got:\n%s", body)
	}

	// 3. Enable Exit while web=on -> bumps ?v=1, restores + applies PAC, served PAC includes exit proxy and no DNS calls.
	postJSON("/v1/exit", `{"enabled":true,"node":"gpu"}`)
	urls, restores := snapshotPACCalls()
	if len(urls) != 2 || urls[1] != baseURL+webproxy.PACPath+"?v=1" || restores != 1 {
		t.Fatalf("after exit=on: ApplyPAC=%v restores=%d, want [..., ?v=1] and 1 restore", urls, restores)
	}
	exitPACBody := getPAC()
	if !strings.Contains(exitPACBody, "PROXY "+exitAddr) || !strings.Contains(exitPACBody, "PROXY "+addr) {
		t.Fatalf("exit-active PAC missing expected PROXY clauses:\n%s", exitPACBody)
	}
	if forbiddenRe.MatchString(exitPACBody) {
		t.Fatalf("exit-active PAC contains forbidden resolver call:\n%s", exitPACBody)
	}

	// 4. Switch exit node while Exit is already active -> NO effective PAC change -> no bump, no reapply.
	postJSON("/v1/exit", `{"node":"sym-node"}`)
	urls, restores = snapshotPACCalls()
	if len(urls) != 2 || restores != 1 {
		t.Fatalf("switching exit node triggered unnecessary PAC reapply: ApplyPAC=%v restores=%d", urls, restores)
	}

	// 5. Disable Exit -> bumps ?v=2, restores + applies plain PAC.
	postJSON("/v1/exit", `{"enabled":false}`)
	urls, restores = snapshotPACCalls()
	if len(urls) != 3 || urls[2] != baseURL+webproxy.PACPath+"?v=2" || restores != 2 {
		t.Fatalf("after exit=off: ApplyPAC=%v restores=%d, want [..., ?v=2] and 2 restores", urls, restores)
	}
	if body := getPAC(); strings.Contains(body, exitAddr) {
		t.Fatalf("PAC after exit=off should be plain, got:\n%s", body)
	}

	// 6. Disabling Exit a second time -> no-op, no bump, no reapply.
	postJSON("/v1/exit", `{"enabled":false}`)
	urls, restores = snapshotPACCalls()
	if len(urls) != 3 || restores != 2 {
		t.Fatalf("2nd exit=off triggered unnecessary PAC reapply: ApplyPAC=%v restores=%d", urls, restores)
	}

	// 7. Turn web OFF, turn Exit ON, then turn web ON -> applies PAC with ?v=3 and exit clause.
	postJSON("/v1/web", `{"enabled":false}`)
	postJSON("/v1/exit", `{"enabled":true,"node":"gpu"}`)
	postJSON("/v1/web", `{"enabled":true}`)
	urls, _ = snapshotPACCalls()
	if len(urls) != 4 || urls[3] != baseURL+webproxy.PACPath+"?v=3" {
		t.Fatalf("after web=on with exit=on: ApplyPAC=%v, want [..., ?v=3]", urls)
	}
	if body := getPAC(); !strings.Contains(body, "PROXY "+exitAddr) {
		t.Fatalf("PAC after web=on with exit=on missing exit proxy:\n%s", body)
	}
}

func TestUpExitSyncPACSkipsWhenShutdownClosed(t *testing.T) {
	saveUpSeams(t)

	var applyCalls, restoreCalls atomic.Int32
	upApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		applyCalls.Add(1)
		return sysproxy.ApplyResult{}, nil
	}
	upRestorePAC = func(string) ([]string, []string, error) {
		restoreCalls.Add(1)
		return nil, nil, nil
	}

	sh := make(chan struct{})
	close(sh)
	rt := &upRuntime{
		addr:       "127.0.0.1:22879",
		exitAddr:   "127.0.0.1:22880",
		webEnabled: true,
		shutdownCh: sh,
		logw:       io.Discard,
	}
	rt.syncExitPAC(true)
	if applyCalls.Load() != 0 || restoreCalls.Load() != 0 {
		t.Fatalf("syncExitPAC ran on closed shutdownCh: apply=%d restore=%d", applyCalls.Load(), restoreCalls.Load())
	}
}

func TestUpExitMixedServerWiresDialTunnToWebProxy(t *testing.T) {
	statusEnv(t)
	saveUpSeams(t)

	upRunSignal = func(ctx context.Context, _ dialcli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	upExitListenAddr = func(int) string { return "127.0.0.1:0" }

	var capturedDialTunn exit.DialTunnFunc
	origNewExitServer := upNewExitServer
	upNewExitServer = func(cfg exit.MixedConfig) (*exit.MixedServer, error) {
		capturedDialTunn = cfg.DialTunn
		return origNewExitServer(cfg)
	}

	ctx, cancel := context.WithCancel(context.Background())
	readyCh := make(chan string, 1)
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- serveUp(ctx, upDaemonConfig{
			Addr:       "127.0.0.1:0",
			Relay:      "127.0.0.1:9",
			LogPath:    upLogPath(),
			Foreground: true,
			OnReady:    func(bound string) { readyCh <- bound },
		}, &strings.Builder{})
	}()

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		cancel()
		t.Fatal("serveUp did not become ready")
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
	// Verify it delegates to webproxy.Handler.DialNode (invalid node name yields webproxy error).
	if _, err := capturedDialTunn(context.Background(), "a.b", 8080); err == nil || !strings.Contains(err.Error(), "webproxy: invalid node name") {
		t.Fatalf("DialTunn(a.b) err = %v, want webproxy invalid node name error", err)
	}
}
