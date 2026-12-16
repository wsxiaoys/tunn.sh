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
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/dialcli"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/usersvc"
)

func TestUpExitPortFlagsAndPrefsPersistence(t *testing.T) {
	home, _ := statusEnv(t)
	stubUpOS(t, "linux")

	// Invalid --exit-port values exit with usage.
	invalidCases := [][]string{
		{"up", "--exit-port", "0"},
		{"up", "--exit-port", "70000"},
		{"up", "--port", "22880", "--exit-port", "22880"},
		{"_up", "--exit-port", "0"},
		{"_up", "--exit-port", "70000"},
		{"_up", "--port", "22880", "--exit-port", "22880"},
	}
	for _, args := range invalidCases {
		var out, errb strings.Builder
		if code := run(args, &out, &errb); code != exitUsage {
			t.Errorf("run(%v) exit = %d, want %d (stderr %q)", args, code, exitUsage, errb.String())
		}
	}

	// Explicit --exit-port saves to prefs.json, passes --exit-port to _up unit,
	// and prints both SOCKS5 and HTTP exit URLs.
	var out, errb strings.Builder
	if code := runUp([]string{"--port", "22879", "--exit-port", "23880", "--no-open"}, &out, &errb); code != 0 {
		t.Fatalf("runUp(--exit-port 23880) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got := out.String()
	for _, want := range []string{
		"http://127.0.0.1:22879/",
		"http://127.0.0.1:22879/proxy.pac",
		"socks5h://127.0.0.1:23880",
		"http://127.0.0.1:23880",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("runUp output missing %q:\n%s", want, got)
		}
	}
	p, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatalf("prefs.Load: %v", err)
	}
	if p.ExitPort != 23880 {
		t.Fatalf("prefs.ExitPort = %d, want 23880", p.ExitPort)
	}
	unitBytes, err := os.ReadFile(usersvc.UnitPath(home, upUnitName))
	if err != nil {
		t.Fatalf("read systemd unit: %v", err)
	}
	if !strings.Contains(string(unitBytes), `"--exit-port" "23880"`) {
		t.Errorf("systemd unit missing --exit-port 23880:\n%s", unitBytes)
	}

	// Subsequent runUp without --exit-port resolves 23880 from prefs.json
	// without adding --exit-port to the unit argv.
	out.Reset()
	errb.Reset()
	if code := runUp([]string{"--port", "22879", "--no-open"}, &out, &errb); code != 0 {
		t.Fatalf("runUp(default) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if !strings.Contains(out.String(), "socks5h://127.0.0.1:23880") {
		t.Errorf("runUp(default) did not use persisted exit_port 23880:\n%s", out.String())
	}
	unitBytes, err = os.ReadFile(usersvc.UnitPath(home, upUnitName))
	if err != nil {
		t.Fatalf("read systemd unit (2nd): %v", err)
	}
	if strings.Contains(string(unitBytes), "--exit-port") {
		t.Errorf("systemd unit should omit --exit-port when flag not passed:\n%s", unitBytes)
	}
}

func TestUpStateExitPortRoundTrip(t *testing.T) {
	statusEnv(t)
	want := upState{Port: 22879, ExitPort: 23880}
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
	closed  atomic.Bool
}

func (f *fakeExitSession) DialTCP(ctx context.Context, host string, port uint16) (net.Conn, error) {
	if f.dialTCP != nil {
		return f.dialTCP(ctx, host, port)
	}
	return nil, errors.New("not implemented")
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

	// 1. up.json records both panel port and exit_port.
	st, ok, err := loadUpState(upStatePath())
	if err != nil || !ok || st.Port <= 0 || st.ExitPort <= 0 {
		t.Fatalf("up.json = (%+v, %v, %v), want positive port & exit_port", st, ok, err)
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
	if statusRep.Device.Exit == nil || statusRep.Device.ExitPort != st.ExitPort {
		t.Fatalf("status device.exit = %+v, exit_port = %d, want %d", statusRep.Device.Exit, statusRep.Device.ExitPort, st.ExitPort)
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
