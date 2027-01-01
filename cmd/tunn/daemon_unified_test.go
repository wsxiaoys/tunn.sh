//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/usersvc"
)

// occupyTestPanelPort holds a loopback TCP listener open for the duration of
// the test and returns its port (guaranteed in 1..65534).
func saveTestPrefs(t *testing.T, p prefs.Prefs) {
	t.Helper()
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}
}

func fetchDaemonStatus(t *testing.T, dc *daemonClient) statusReport {
	t.Helper()
	raw, ok := dc.fetchStatus()
	if !ok {
		t.Fatal("daemon.sock GET /v1/status failed")
	}
	var rep statusReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("unmarshal daemon status: %v", err)
	}
	return rep
}

func postDaemonSocket(t *testing.T, dc *daemonClient, path, body string) (int, string) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	resp, err := dc.httpClient(5*time.Second).Post("http://daemon"+path, "application/json", r)
	if err != nil {
		t.Fatalf("POST %s: %v", path, err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	return resp.StatusCode, string(b)
}

func occupyTestPanelPort(t *testing.T) int {
	t.Helper()
	for range 16 {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen ephemeral occupied port: %v", err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if port >= 1 && port <= 65534 {
			t.Cleanup(func() { _ = ln.Close() })
			return port
		}
		_ = ln.Close()
	}
	t.Fatal("could not occupy ephemeral panel port <= 65534")
	return 0
}

// startTestUnifiedDaemon launches runUnifiedDaemon in-process on ephemeral
// loopback ports with stubbed runNode / signal / PAC seams.
func startTestUnifiedDaemon(
	t *testing.T,
	supCfg daemonSupervisorConfig,
	nodeFn func(context.Context, node.Config) error,
) (panelAddr, sockPath string, cancel context.CancelFunc, done <-chan int) {
	t.Helper()
	withAppDeps(t)
	if nodeFn != nil {
		appDeps.Daemon.RunNode = nodeFn
	} else {
		appDeps.Daemon.RunNode = func(ctx context.Context, cfg node.Config) error {
			fmt.Fprintln(cfg.Log, "stub node started")
			<-ctx.Done()
			return nil
		}
	}
	appDeps.Daemon.ExitListenAddr = func(int) string { return "127.0.0.1:0" }
	if appDeps.Daemon.FetchRoomInfo == nil && supCfg.Deps.FetchRoomInfo == nil {
		supCfg.Deps.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	}
	appDeps.Daemon.ApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
		return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
	}
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) {
		return []string{"Wi-Fi"}, nil, nil
	}
	appDeps.Daemon.LoadPACState = func(string) (sysproxy.State, bool, error) {
		return sysproxy.State{}, false, nil
	}
	if appDeps.Daemon.RunSignal == nil {
		appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
			<-ctx.Done()
			return ctx.Err()
		}
	}

	canRetryPort := !supCfg.PanelPortSet && supCfg.PanelListenAddr == ""
	return startUnifiedDaemonWithRetry(t, canRetryPort, func(port int) daemonSupervisorConfig {
		appDeps.DefaultPort = port
		return supCfg
	})
}

// TestUnifiedDaemonSubsystemHotLifecycle verifies Node-only, Both, hot-reload
// of Node without disturbing Device, and hot start/stop of Device without
// disturbing Node.
func TestUnifiedDaemonSubsystemHotLifecycle(t *testing.T) {
	statusEnv(t)

	// Start with Node enabled, Device disabled.
	p := prefs.Default()
	p.Node.Enabled = true
	p.Node.Shell = "zsh"
	p.Device.Enabled = false
	saveTestPrefs(t, p)

	var mu sync.Mutex
	var nodeShells []string
	var nodeStarts atomic.Int32
	nodeStartedCh := make(chan string, 4)

	panelAddr, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		PanelPortOverride: 0,
	}, func(ctx context.Context, cfg node.Config) error {
		nodeStarts.Add(1)
		mu.Lock()
		nodeShells = append(nodeShells, cfg.Shell)
		mu.Unlock()
		fmt.Fprintf(cfg.Log, "node running shell=%s\n", cfg.Shell)
		nodeStartedCh <- cfg.Shell
		<-ctx.Done()
		return nil
	})

	select {
	case sh := <-nodeStartedCh:
		if sh != "zsh" {
			t.Fatalf("initial node shell = %q, want zsh", sh)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("node never started")
	}

	dc := newDaemonClient(sockPath)

	// 1. Node-only: GET /v1/status shows node_enabled=true, device_enabled=false.
	rep := fetchDaemonStatus(t, dc)
	if !rep.Running || !rep.NodeEnabled || rep.DeviceEnabled || rep.Device.Running {
		t.Fatalf("Node-only status = (Running=%v NodeEnabled=%v DeviceEnabled=%v Device.Running=%v), want true/true/false/false",
			rep.Running, rep.NodeEnabled, rep.DeviceEnabled, rep.Device.Running)
	}

	// Device endpoints return 409 Conflict when Device is stopped.
	resp, err := http.Post("http://"+panelAddr+"/v1/web", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("POST /v1/web while device stopped = %d, want 409", resp.StatusCode)
	}

	// 2. Hot-start Device without disturbing Node.
	startResp, err := dc.deviceStart(context.Background())
	if err != nil {
		t.Fatalf("POST /v1/device/start: %v", err)
	}
	if !startResp.Running || startResp.ExitListen == "" {
		t.Fatalf("deviceStart resp = %+v, want running with exit_listen", startResp)
	}
	if nodeStarts.Load() != 1 {
		t.Fatalf("nodeStarts = %d after deviceStart, want 1 (node must not restart)", nodeStarts.Load())
	}

	// 3. Hot-reload Node with updated prefs.json without disturbing Device.
	p.Node.Shell = "tmux"
	saveTestPrefs(t, p)
	if err := dc.nodeReload(context.Background()); err != nil {
		t.Fatalf("POST /v1/node/reload: %v", err)
	}
	select {
	case sh := <-nodeStartedCh:
		if sh != "tmux" {
			t.Fatalf("reloaded node shell = %q, want tmux", sh)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("reloaded node did not start")
	}

	// Device must still be running on the exact same exit listener!
	rep = fetchDaemonStatus(t, dc)
	if !rep.Device.Running || rep.Device.Exit == nil || rep.Device.Exit.Listen != startResp.ExitListen {
		t.Fatalf("device disturbed by node reload: %+v (want exit listen %s)", rep.Device, startResp.ExitListen)
	}

	// 4. Hot-stop Node while Device stays running.
	nodeStopRes, err := dc.nodeStop(context.Background())
	if err != nil {
		t.Fatalf("POST /v1/node/stop: %v", err)
	}
	if nodeStopRes.Running || nodeStopRes.NodeRunning || !nodeStopRes.DeviceRunning || nodeStopRes.RemainingExpose != 0 || !nodeStopRes.AnyActive {
		t.Fatalf("nodeStop resp = %+v, want Running=false NodeRunning=false DeviceRunning=true RemainingExpose=0 AnyActive=true", nodeStopRes)
	}
	rep = fetchDaemonStatus(t, dc)
	if rep.Running || rep.NodeEnabled {
		t.Fatalf("node still running after nodeStop: Running=%v NodeEnabled=%v", rep.Running, rep.NodeEnabled)
	}
	if !rep.Device.Running || !rep.DeviceEnabled {
		t.Fatalf("device stopped after nodeStop: Running=%v DeviceEnabled=%v", rep.Device.Running, rep.DeviceEnabled)
	}

	// 5. Hot-stop Device restores PAC.
	stopResp, err := dc.deviceStop(context.Background())
	if err != nil {
		t.Fatalf("POST /v1/device/stop: %v", err)
	}
	if stopResp.Running || len(stopResp.Restored) != 1 || stopResp.Restored[0] != "Wi-Fi" || stopResp.AnyActive || stopResp.NodeRunning || stopResp.DeviceRunning || stopResp.RemainingExpose != 0 {
		t.Fatalf("deviceStop resp = %+v, want Running=false Restored=[Wi-Fi] AnyActive=false", stopResp)
	}
}

// TestUnifiedDaemonSocketPermsNoPanelAndTCPShutdown403 verifies:
//   - daemon.sock is mode 0600
//   - POST /v1/daemon/shutdown is rejected with 403 over TCP 22879
//   - POST /v1/daemon/shutdown succeeds over daemon.sock
//   - --no-panel disables TCP while keeping daemon.sock and `tunn status --json` working
func TestUnifiedDaemonSocketPermsNoPanelAndTCPShutdown403(t *testing.T) {
	statusEnv(t)

	panelAddr, sockPath, _, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

	fi, err := os.Stat(sockPath)
	if err != nil {
		t.Fatalf("stat daemon.sock: %v", err)
	}
	if perm := fi.Mode().Perm(); perm != 0o600 {
		t.Errorf("daemon.sock perm = %o, want 0600", perm)
	}

	// TCP POST /v1/daemon/shutdown must return 403 Forbidden.
	resp, err := http.Post("http://"+panelAddr+"/v1/daemon/shutdown", "application/json", nil)
	if err != nil {
		t.Fatalf("TCP POST /v1/daemon/shutdown: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("TCP /v1/daemon/shutdown status = %d, want 403", resp.StatusCode)
	}

	// Unix socket POST /v1/daemon/shutdown must succeed and terminate the daemon.
	dc := newDaemonClient(sockPath)
	if err := dc.shutdown(context.Background()); err != nil {
		t.Fatalf("Unix /v1/daemon/shutdown: %v", err)
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("daemon exit code = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit after Unix shutdown")
	}

	// Now start with --no-panel: panelAddr is empty, but `tunn status --json`
	// works over daemon.sock.
	panelAddr2, sockPath2, cancel2, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{NoPanel: true}, nil)
	defer cancel2()
	if panelAddr2 != "" {
		t.Fatalf("NoPanel bound TCP panelAddr = %q, want empty", panelAddr2)
	}
	if sockPath2 == "" {
		t.Fatal("NoPanel did not bind daemon.sock")
	}
	var out, errb bytes.Buffer
	if code := statusCmd([]string{"--json"}, &out, &errb); code != 0 {
		t.Fatalf("status --json under --no-panel exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	var rep statusReport
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("unmarshal status --json: %v", err)
	}
	if !rep.Running || rep.PanelPort != 0 {
		t.Fatalf("NoPanel status = (Running=%v PanelPort=%d), want true, 0", rep.Running, rep.PanelPort)
	}
}

// TestUnifiedDaemonDisconnectAndDownKeepServiceAlive verifies that
// `tunn disconnect` keeps the daemon alive while Device is enabled, `tunn down`
// keeps the daemon alive while Node is enabled, and disabling both shuts the
// daemon down cleanly.
func TestUnifiedDaemonDisconnectAndDownKeepServiceAlive(t *testing.T) {
	statusEnv(t)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = true
	saveTestPrefs(t, p)

	_, sockPath, _, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)
	dc := newDaemonClient(sockPath)

	// 1. `tunn disconnect` stops Node but keeps daemon alive for Device.
	var errb strings.Builder
	if code := disconnectCmd(nil, &errb); code != 0 {
		t.Fatalf("disconnect exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "kept running for device") {
		t.Errorf("disconnect stderr = %q, want kept running for device", errb.String())
	}
	if !dc.probe() {
		t.Fatal("daemon stopped after disconnect even though Device was still enabled")
	}

	// Re-enable Node and test `tunn down` keeping daemon alive for Node.
	p, _ = prefs.Load(env.DataDir())
	p.Node.Enabled = true
	_ = prefs.Save(env.DataDir(), p)
	if err := dc.nodeStart(context.Background()); err != nil {
		t.Fatalf("nodeStart: %v", err)
	}

	errb.Reset()
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("down exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "kept running for node") {
		t.Errorf("down stderr = %q, want kept running for node", errb.String())
	}
	if !dc.probe() {
		t.Fatal("daemon stopped after down even though Node was still enabled")
	}

	// 2. Now `tunn disconnect` disables the last role and shuts down the daemon.
	errb.Reset()
	if code := disconnectCmd(nil, &errb); code != 0 {
		t.Fatalf("final disconnect exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("daemon exit = %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down after both roles disabled")
	}
}

// TestUnifiedDaemonLogsSourceFiltering verifies tagged logRing filtering
// (`source=all|node|device`) over daemon.sock, SSE streaming, and `tunn logs --node` / `--device`.
func TestUnifiedDaemonLogsSourceFiltering(t *testing.T) {
	statusEnv(t)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = true
	saveTestPrefs(t, p)

	nodeLogged := make(chan struct{})
	panelAddr, _, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, func(ctx context.Context, cfg node.Config) error {
		fmt.Fprintln(cfg.Log, "hello-from-node-subsystem")
		close(nodeLogged)
		<-ctx.Done()
		return nil
	})
	<-nodeLogged

	// CLI `tunn logs --node` only contains [node] lines.
	var out, errb strings.Builder
	if code := logsCmd(context.Background(), []string{"--node", "-n", "50"}, &out, &errb); code != 0 {
		t.Fatalf("logs --node exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(out.String(), "[node] hello-from-node-subsystem") {
		t.Errorf("logs --node missing node line:\n%s", out.String())
	}
	if strings.Contains(out.String(), "[device]") {
		t.Errorf("logs --node unexpectedly contained device line:\n%s", out.String())
	}

	// CLI `tunn logs --device` only contains [device] lines.
	out.Reset()
	errb.Reset()
	if code := logsCmd(context.Background(), []string{"--device", "-n", "50"}, &out, &errb); code != 0 {
		t.Fatalf("logs --device exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(out.String(), "[device] tunn up: listening on") {
		t.Errorf("logs --device missing device line:\n%s", out.String())
	}
	if strings.Contains(out.String(), "[node]") {
		t.Errorf("logs --device unexpectedly contained node line:\n%s", out.String())
	}

	// `--node` and `--device` together is a usage error.
	out.Reset()
	errb.Reset()
	if code := logsCmd(context.Background(), []string{"--node", "--device"}, &out, &errb); code != exitUsage {
		t.Fatalf("logs --node --device exit = %d, want %d", code, exitUsage)
	}

	// SSE follow=1 with source=node delivers [node] lines.
	sseCtx, sseCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer sseCancel()
	req, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, "http://"+panelAddr+"/v1/logs?n=20&follow=1&source=node", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("SSE GET /v1/logs: %v", err)
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	found := false
	for sc.Scan() {
		if strings.Contains(sc.Text(), "hello-from-node-subsystem") {
			found = true
			break
		}
	}
	if !found {
		t.Fatal("SSE source=node did not deliver node log line")
	}

	// daemon.log on disk contains tagged [node], [device], [panel] prefixes.
	logBytes, err := os.ReadFile(daemonLogFilePath())
	if err != nil {
		t.Fatalf("read daemon.log: %v", err)
	}
	logText := string(logBytes)
	for _, want := range []string{"[node] hello-from-node-subsystem", "[device] tunn up: listening on", "[panel] daemon ready"} {
		if !strings.Contains(logText, want) {
			t.Errorf("daemon.log missing %q:\n%s", want, logText)
		}
	}
}

// TestUnifiedDaemonSignalMuxLifecycle verifies SignalMux is started with
// AllowSSHFallback=true when Device starts and stopped when Device stops with
// no Node uplink.
func TestUnifiedDaemonSignalMuxLifecycle(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	type sigEvent struct {
		allowSSH bool
	}
	sigStarted := make(chan sigEvent, 4)
	sigStopped := make(chan struct{}, 4)

	appDeps.Daemon.RunSignal = func(ctx context.Context, cfg cli.SignalProxyConfig) error {
		sigStarted <- sigEvent{allowSSH: cfg.AllowSSHFallback}
		<-ctx.Done()
		sigStopped <- struct{}{}
		return ctx.Err()
	}

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = false
	_ = prefs.Save(env.DataDir(), p)

	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

	// Neither Device nor live Node uplink -> SignalMux must not start.
	select {
	case ev := <-sigStarted:
		t.Fatalf("SignalMux started unexpectedly when neither Device nor uplink active: %+v", ev)
	case <-time.After(150 * time.Millisecond):
	}

	// Start Device -> SignalMux starts with AllowSSHFallback=true.
	dc := newDaemonClient(sockPath)
	if _, err := dc.deviceStart(context.Background()); err != nil {
		t.Fatalf("deviceStart: %v", err)
	}
	select {
	case ev := <-sigStarted:
		if !ev.allowSSH {
			t.Fatalf("SignalMux AllowSSHFallback = false, want true when Device enabled")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("SignalMux did not start after deviceStart")
	}

	// Stop Device -> SignalMux tears down.
	if _, err := dc.deviceStop(context.Background()); err != nil {
		t.Fatalf("deviceStop: %v", err)
	}
	select {
	case <-sigStopped:
	case <-time.After(3 * time.Second):
		t.Fatal("SignalMux did not stop after deviceStop")
	}
}

// TestUnifiedDaemonWindowsSystemDisallowsDevice verifies that enabling Device
// under a Windows --system (S4U) scheduled task is rejected with a clear error.
func TestUnifiedDaemonWindowsSystemDisallowsDevice(t *testing.T) {
	_, state := statusEnv(t)
	withAppDeps(t)

	appDeps.GOOS = "windows"
	taskXML := usersvc.TaskXMLPath(state, "tunn-node")
	if err := os.MkdirAll(filepath.Dir(taskXML), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(taskXML, []byte("<Task><Triggers><BootTrigger></BootTrigger></Triggers></Task>"), 0o644); err != nil {
		t.Fatal(err)
	}

	// `tunn up` refuses directly.
	var out, errb strings.Builder
	if code := runUp([]string{"--no-open"}, &out, &errb); code != exitErr {
		t.Fatalf("runUp under Windows --system exit = %d, want %d", code, exitErr)
	}
	if !strings.Contains(errb.String(), "--session") {
		t.Errorf("runUp stderr = %q, want guidance to --session", errb.String())
	}

	// And POST /v1/device/start returns 409 Conflict.
	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)
	dc := newDaemonClient(sockPath)
	code, body := postDaemonSocket(t, dc, "/v1/device/start", "")
	if code != http.StatusConflict || !strings.Contains(body, "--session") {
		t.Fatalf("POST /v1/device/start = %d %q, want 409 with --session hint", code, body)
	}
}

// TestUnifiedDaemonNoPanelRejectsDeviceStart verifies that POST /v1/device/start
// returns 409 Conflict when the daemon was started with --no-panel.
func TestUnifiedDaemonNoPanelRejectsDeviceStart(t *testing.T) {
	statusEnv(t)

	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{NoPanel: true}, nil)
	dc := newDaemonClient(sockPath)
	code, body := postDaemonSocket(t, dc, "/v1/device/start", "")
	if code != http.StatusConflict || !strings.Contains(body, "--no-panel") {
		t.Fatalf("POST /v1/device/start under --no-panel = %d %q, want 409 with --no-panel", code, body)
	}
}

// TestUnifiedDaemonConcurrentPingRace exercises concurrent POST /v1/ping calls
// against the unified daemon under -race to verify pingRT.relay synchronization.
func TestUnifiedDaemonConcurrentPingRace(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	appDeps.Daemon.PingRun = func(_ context.Context, _ string, target string, _ io.Writer) (ping.PingResult, error) {
		return ping.PingResult{Target: target}, nil
	}

	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)
	dc := newDaemonClient(sockPath)

	var wg sync.WaitGroup
	for i := range 8 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			target := fmt.Sprintf("node-%d", idx)
			resp, err := dc.httpClient(5*time.Second).Post(
				"http://daemon/v1/ping",
				"application/json",
				strings.NewReader(fmt.Sprintf(`{"target":%q}`, target)),
			)
			if err != nil {
				t.Errorf("POST /v1/ping (%s): %v", target, err)
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				t.Errorf("POST /v1/ping (%s) status = %d, want 200", target, resp.StatusCode)
			}
		}(i)
	}
	wg.Wait()
}

// TestUnifiedDaemonRapidSignalMuxToggleAndShutdownRace exercises rapid
// concurrent Device start/stop + shutdown transitions to ensure syncSignalMux
// never races or leaks a goroutine after shutdown begins.
func TestUnifiedDaemonRapidSignalMuxToggleAndShutdownRace(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	var activeSignals atomic.Int32
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		activeSignals.Add(1)
		defer activeSignals.Add(-1)
		<-ctx.Done()
		return ctx.Err()
	}

	_, sockPath, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)
	dc := newDaemonClient(sockPath)

	toggleStarted := make(chan struct{})
	var toggleOnce sync.Once
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				_, _ = dc.deviceStart(context.Background())
				toggleOnce.Do(func() { close(toggleStarted) })
				_, _ = dc.deviceStop(context.Background())
			}
		}()
	}
	// Cancel mid-flight once toggles are actively racing.
	select {
	case <-toggleStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("toggles never started")
	}
	cancel()
	wg.Wait()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not exit cleanly after concurrent toggles + shutdown")
	}
	if n := activeSignals.Load(); n != 0 {
		t.Fatalf("leaked %d SignalMux goroutine(s) after daemon shutdown", n)
	}
}

// TestEnsureDaemonWindowsPersistSwitch verifies that ensureDaemon reinstalls
// the Windows scheduled task on both --session -> --system upgrades and
// --system -> --session downgrades when the daemon is already running.
func TestEnsureDaemonWindowsPersistSwitch(t *testing.T) {
	_, state := statusEnv(t)
	withAppDeps(t)

	// Start a live daemon so daemon.sock answers probe().
	_, _, _, _ = startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

	appDeps.GOOS = "windows"
	taskXML := usersvc.TaskXMLPath(state, "tunn-node")
	if err := os.MkdirAll(filepath.Dir(taskXML), 0o755); err != nil {
		t.Fatal(err)
	}

	var installs []node.PersistMode
	appDeps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
		installs = append(installs, cfg.Persist)
		return node.InstallResult{Path: taskXML, System: cfg.Persist == node.PersistSystem}, nil
	}

	// 1. Existing session task (no BootTrigger) + PersistSystem -> reinstalls.
	if err := os.WriteFile(taskXML, []byte("<Task><Triggers><LogonTrigger></LogonTrigger></Triggers></Task>"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := statusConfig()
	cfg.Persist = node.PersistSystem
	_, already, err := ensureDaemon(cfg, "tunn.exe")
	if err != nil || already {
		t.Fatalf("upgrade session->system = (already=%v, err=%v), want (false, nil)", already, err)
	}
	if len(installs) != 1 || installs[0] != node.PersistSystem {
		t.Fatalf("installs after upgrade = %v, want [system]", installs)
	}

	// 2. Existing system task (BootTrigger) + PersistSession -> reinstalls.
	if err := os.WriteFile(taskXML, []byte("<Task><Triggers><BootTrigger></BootTrigger></Triggers></Task>"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg.Persist = node.PersistSession
	_, already, err = ensureDaemon(cfg, "tunn.exe")
	if err != nil || already {
		t.Fatalf("downgrade system->session = (already=%v, err=%v), want (false, nil)", already, err)
	}
	if len(installs) != 2 || installs[1] != node.PersistSession {
		t.Fatalf("installs after downgrade = %v, want [system session]", installs)
	}

	// 3. Existing system task + PersistAuto -> leaves running daemon alone.
	cfg.Persist = node.PersistAuto
	_, already, err = ensureDaemon(cfg, "tunn.exe")
	if err != nil || !already {
		t.Fatalf("matching auto persist = (already=%v, err=%v), want (true, nil)", already, err)
	}
	if len(installs) != 2 {
		t.Fatalf("installs after no-op auto = %v, want len 2", installs)
	}
}

// TestUnifiedDaemonRoleTogglePersistsPrefsAndIdleExit verifies that:
//   - POST /v1/node/start|stop|reload and POST /v1/device/start|stop are rejected
//     with 403 Forbidden over TCP without mutating prefs.json or subsystem state
//   - Those same endpoints succeed over daemon.sock and persist prefs.json
//   - GET /v1/exit returns 200 OK idle exitStatus when Device is stopped
//   - POST /v1/exit returns 409 Conflict when Device is stopped
func TestUnifiedDaemonRoleTogglePersistsPrefsAndIdleExit(t *testing.T) {
	statusEnv(t)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = false
	saveTestPrefs(t, p)

	panelAddr, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)
	dc := newDaemonClient(sockPath)

	// GET /v1/exit while Device is stopped -> 200 OK idle.
	resp, err := http.Get("http://" + panelAddr + "/v1/exit")
	if err != nil {
		t.Fatalf("GET /v1/exit while device stopped: %v", err)
	}
	var ex exitStatus
	if err := json.NewDecoder(resp.Body).Decode(&ex); err != nil {
		resp.Body.Close()
		t.Fatalf("decode idle exitStatus: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || ex.Enabled || ex.Status != "idle" {
		t.Fatalf("GET /v1/exit while stopped = %d %+v, want 200 idle", resp.StatusCode, ex)
	}

	// POST /v1/exit while Device is stopped -> 409 Conflict.
	resp, err = http.Post("http://"+panelAddr+"/v1/exit", "application/json", strings.NewReader(`{"enabled":true}`))
	if err != nil {
		t.Fatalf("POST /v1/exit while device stopped: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("POST /v1/exit while stopped = %d, want 409", resp.StatusCode)
	}

	// All 5 lifecycle endpoints must return 403 Forbidden over TCP without
	// mutating prefs.json or subsystem state.
	for _, path := range []string{
		"/v1/node/start",
		"/v1/node/stop",
		"/v1/node/reload",
		"/v1/device/start",
		"/v1/device/stop",
	} {
		resp, err = http.Post("http://"+panelAddr+path, "application/json", nil)
		if err != nil {
			t.Fatalf("TCP POST %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("TCP POST %s status = %d, want 403", path, resp.StatusCode)
		}
	}
	saved, _ := prefs.Load(env.DataDir())
	if !saved.Node.Enabled || saved.Device.Enabled {
		t.Fatalf("TCP lifecycle requests mutated prefs: Node.Enabled=%v Device.Enabled=%v, want true/false",
			saved.Node.Enabled, saved.Device.Enabled)
	}
	rep := fetchDaemonStatus(t, dc)
	if !rep.Running || rep.Device.Running {
		t.Fatalf("TCP lifecycle requests mutated subsystem state: Running=%v Device.Running=%v, want true/false",
			rep.Running, rep.Device.Running)
	}

	// POST /v1/device/start over daemon.sock succeeds and persists Device.Enabled = true.
	if _, err := dc.deviceStart(context.Background()); err != nil {
		t.Fatalf("Unix POST /v1/device/start: %v", err)
	}
	saved, _ = prefs.Load(env.DataDir())
	if !saved.Device.Enabled {
		t.Fatalf("prefs.Device.Enabled = false after Unix /v1/device/start, want true")
	}

	// POST /v1/node/stop over daemon.sock persists Node.Enabled = false.
	if _, err := dc.nodeStop(context.Background()); err != nil {
		t.Fatalf("Unix POST /v1/node/stop: %v", err)
	}
	saved, _ = prefs.Load(env.DataDir())
	if saved.Node.Enabled {
		t.Fatalf("prefs.Node.Enabled = true after Unix /v1/node/stop, want false")
	}

	// POST /v1/node/start over daemon.sock persists Node.Enabled = true.
	if err := dc.nodeStart(context.Background()); err != nil {
		t.Fatalf("Unix POST /v1/node/start: %v", err)
	}
	saved, _ = prefs.Load(env.DataDir())
	if !saved.Node.Enabled {
		t.Fatalf("prefs.Node.Enabled = false after Unix /v1/node/start, want true")
	}

	// POST /v1/node/reload over daemon.sock succeeds.
	if err := dc.nodeReload(context.Background()); err != nil {
		t.Fatalf("Unix POST /v1/node/reload: %v", err)
	}

	// POST /v1/device/stop over daemon.sock persists Device.Enabled = false.
	if _, err := dc.deviceStop(context.Background()); err != nil {
		t.Fatalf("Unix POST /v1/device/stop: %v", err)
	}
	saved, _ = prefs.Load(env.DataDir())
	if saved.Device.Enabled {
		t.Fatalf("prefs.Device.Enabled = true after Unix /v1/device/stop, want false")
	}
}

// GET /v1/status is byte-equal to `tunn status --json` when the unified daemon
// is running (via daemon.sock), and `tunn status --json` returns the same
// struct with device.running=false when the daemon is not running.
func TestStatusJSONByteEqualToLocalAPI(t *testing.T) {
	statusEnv(t)

	p := prefs.Default()
	p.Node.Enabled = false
	p.Device.Enabled = true
	saveTestPrefs(t, p)

	addr, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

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
	for _, want := range []string{"device:  running (" + addr + ")", "daemon.log"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("human status missing %q:\n%s", want, out.String())
		}
	}

	// Stop daemon and verify offline fallback reports device.running=false.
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
	if !strings.HasSuffix(rep.Device.LogPath, "daemon.log") {
		t.Errorf("offline status device.log_path = %q, want suffix daemon.log", rep.Device.LogPath)
	}
}

// TestUnifiedDaemonPanelPortOccupiedFallback verifies that in pure-Node mode
// without an explicit --port flag, an already-occupied panel port does not
// abort daemon startup: the daemon falls back to daemon.sock-only (PanelPort==0),
// runs Node normally, and rejects POST /v1/device/start with 409 Conflict.
func TestUnifiedDaemonPanelPortOccupiedFallback(t *testing.T) {
	statusEnv(t)

	occupiedPort := occupyTestPanelPort(t)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = false
	p.PanelPort = occupiedPort
	saveTestPrefs(t, p)

	nodeStarted := make(chan struct{}, 1)
	panelAddr, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, func(ctx context.Context, cfg node.Config) error {
		select {
		case nodeStarted <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil
	})

	if panelAddr != "" {
		t.Fatalf("panelAddr = %q, want empty when default panel port is occupied in pure-Node mode", panelAddr)
	}
	if sockPath == "" {
		t.Fatal("daemon.sock was not bound")
	}

	select {
	case <-nodeStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("node did not start after panel port fallback")
	}

	dc := newDaemonClient(sockPath)
	rep := fetchDaemonStatus(t, dc)
	if !rep.Running || !rep.NodeEnabled || rep.DeviceEnabled || rep.PanelPort != 0 {
		t.Fatalf("status = (Running=%v NodeEnabled=%v DeviceEnabled=%v PanelPort=%d), want true/true/false/0",
			rep.Running, rep.NodeEnabled, rep.DeviceEnabled, rep.PanelPort)
	}

	code, body := postDaemonSocket(t, dc, "/v1/device/start", "")
	if code != http.StatusConflict || !strings.Contains(body, "--port") {
		t.Fatalf("POST /v1/device/start = %d %q, want 409 mentioning --port", code, body)
	}
}

// TestUnifiedDaemonPanelPortOccupiedFailsWhenExplicitOrDevice verifies that an
// occupied panel port still fails startup with exitErr when either --port was
// explicitly specified or Device is enabled in prefs.json.
func TestUnifiedDaemonPanelPortOccupiedFailsWhenExplicitOrDevice(t *testing.T) {
	cases := []struct {
		name          string
		deviceEnabled bool
		panelPortSet  bool
	}{
		{name: "explicit_port_flag", deviceEnabled: false, panelPortSet: true},
		{name: "device_enabled", deviceEnabled: true, panelPortSet: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			statusEnv(t)
			withAppDeps(t)
			appDeps.Daemon.RunNode = func(ctx context.Context, _ node.Config) error {
				<-ctx.Done()
				return nil
			}
			appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
				<-ctx.Done()
				return ctx.Err()
			}
			appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
				<-ctx.Done()
				return ctx.Err()
			}

			occupiedPort := occupyTestPanelPort(t)

			p := prefs.Default()
			p.Node.Enabled = true
			p.Device.Enabled = tc.deviceEnabled
			p.PanelPort = occupiedPort
			saveTestPrefs(t, p)

			cfg := daemonSupervisorConfig{}
			if tc.panelPortSet {
				cfg.PanelPortOverride = occupiedPort
				cfg.PanelPortSet = true
			}

			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var stderr strings.Builder
			code := runUnifiedDaemon(ctx, cfg, &stderr)
			if code != exitErr {
				t.Fatalf("runUnifiedDaemon exit = %d, want %d (stderr=%q)", code, exitErr, stderr.String())
			}
			if !strings.Contains(stderr.String(), "listen 127.0.0.1:") {
				t.Errorf("stderr = %q, want listen error", stderr.String())
			}
		})
	}
}

func TestParseRoomRoles(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		raw     string
		want    *roomRoles
		wantErr bool
	}{
		{
			name: "device_only",
			raw:  `{"room":"r1","self":"macbook","nodes":[{"name":"box-a"},{"name":"box-b"}],"devices":[{"name":"macbook","self":true}]}`,
			want: &roomRoles{Device: true, Node: false},
		},
		{
			name: "device_only_empty_devices_array",
			raw:  `{"room":"r1","self":"macbook","nodes":[],"devices":[]}`,
			want: &roomRoles{Device: true, Node: false},
		},
		{
			name: "node_only",
			raw:  `{"room":"r1","self":"box-a","nodes":[{"name":"box-a"},{"name":"box-b"}]}`,
			want: &roomRoles{Device: false, Node: true},
		},
		{
			name: "dual_role_case_insensitive",
			raw:  `{"room":"r1","self":"Workstation","nodes":[{"name":"workstation"},{"name":"box-b"}],"devices":[{"name":"Workstation","self":true}]}`,
			want: &roomRoles{Device: true, Node: true},
		},
		{
			name: "legacy_relay_without_devices_field_fails_open",
			raw:  `{"room":"r1","self":"macbook","nodes":[{"name":"box-a"}]}`,
			want: nil,
		},
		{
			name: "empty_json_object",
			raw:  `{}`,
			want: nil,
		},
		{
			name:    "empty_input",
			raw:     ``,
			wantErr: true,
		},
		{
			name:    "invalid_json",
			raw:     `not-json`,
			wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			info, err := parseRoomInfo([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseRoomInfo(%q) = (%+v, nil), want error", tc.raw, info)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseRoomInfo(%q) unexpected error: %v", tc.raw, err)
			}
			if tc.want == nil {
				if info.Roles != nil {
					t.Fatalf("parseRoomInfo(%q).Roles = %+v, want nil", tc.raw, info.Roles)
				}
				return
			}
			if info.Roles == nil || *info.Roles != *tc.want {
				t.Fatalf("parseRoomInfo(%q).Roles = %+v, want %+v", tc.raw, info.Roles, tc.want)
			}
		})
	}
}

func TestUnifiedDaemonStatusRoomRoles(t *testing.T) {
	t.Run("cached_roles_exposed", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		fetched := make(chan struct{}, 1)
		appDeps.Daemon.FetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
			select {
			case fetched <- struct{}{}:
			default:
			}
			return roomInfo{Roles: &roomRoles{Device: true, Node: false}}, nil
		}

		panelAddr, _, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

		select {
		case <-fetched:
		case <-time.After(3 * time.Second):
			t.Fatal("startup room roles refresh did not run")
		}

		deadline := time.NewTimer(3 * time.Second)
		defer deadline.Stop()
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			resp, err := http.Get("http://" + panelAddr + "/v1/status")
			if err != nil {
				t.Fatalf("GET /v1/status: %v", err)
			}
			var rep statusReport
			err = json.NewDecoder(resp.Body).Decode(&rep)
			resp.Body.Close()
			if err != nil {
				t.Fatalf("decode status: %v", err)
			}
			if rep.RoomRoles != nil {
				if !rep.RoomRoles.Device || rep.RoomRoles.Node {
					t.Fatalf("RoomRoles = %+v, want {Device:true Node:false}", *rep.RoomRoles)
				}
				return
			}
			select {
			case <-ticker.C:
			case <-deadline.C:
				t.Fatal("GET /v1/status never exposed cached room_roles")
			}
		}
	})

	t.Run("omitted_when_fetch_fails", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		fetched := make(chan struct{}, 1)
		appDeps.Daemon.FetchRoomInfo = func(_ context.Context, _ string) (roomInfo, error) {
			select {
			case fetched <- struct{}{}:
			default:
			}
			return roomInfo{}, errors.New("ssh offline")
		}

		panelAddr, _, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

		select {
		case <-fetched:
		case <-time.After(3 * time.Second):
			t.Fatal("startup room roles refresh did not run")
		}
		time.Sleep(50 * time.Millisecond)

		resp, err := http.Get("http://" + panelAddr + "/v1/status")
		if err != nil {
			t.Fatalf("GET /v1/status: %v", err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("read status: %v", err)
		}
		if strings.Contains(string(body), `"room_roles"`) {
			t.Fatalf("GET /v1/status unexpectedly included room_roles on fetch failure: %s", string(body))
		}
	})
}

// TestUnifiedDaemonPrefsSerializationAndRunDown verifies that concurrent
// /v1/web, /v1/web/rewrite, and lifecycle handlers serialize prefs.json writes
// through daemonSupervisor.prefsMu, and that `tunn down` against a live daemon
// does not overwrite daemon-persisted prefs with a stale snapshot.
func TestUnifiedDaemonPrefsSerializationAndRunDown(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	saveTestPrefs(t, prefs.Prefs{
		Relay:  "tunn.sh",
		Node:   prefs.NodePrefs{Enabled: true},
		Device: prefs.DevicePrefs{Enabled: true},
		Web:    prefs.WebPrefs{Enabled: false},
	})

	panelAddr, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)
	dc := newDaemonClient(sockPath)

	// Concurrently mutate Web.Enabled, Web.Rewrite, and Node.Enabled.
	var wg sync.WaitGroup
	var errs sync.Map
	postPanel := func(name, path, body string) {
		defer wg.Done()
		req, _ := http.NewRequest(http.MethodPost, "http://"+panelAddr+path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			errs.Store(name, err)
			return
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			b, _ := io.ReadAll(resp.Body)
			errs.Store(name, fmt.Errorf("status %d: %s", resp.StatusCode, string(b)))
		}
	}
	wg.Add(3)
	go postPanel("web", "/v1/web", `{"enabled":true}`)
	go postPanel("rewrite", "/v1/web/rewrite", `{"origin":"vite.tunn:5173","enabled":true}`)
	go func() {
		defer wg.Done()
		if err := dc.nodeStart(context.Background()); err != nil {
			errs.Store("node-start", err)
		}
	}()
	wg.Wait()
	errs.Range(func(k, v any) bool {
		t.Fatalf("%s failed: %v", k, v)
		return false
	})

	saved, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatalf("prefs.Load: %v", err)
	}
	if !saved.Web.Enabled {
		t.Errorf("Web.Enabled = false after concurrent updates, want true")
	}
	if !saved.Web.Rewrite["vite.tunn:5173"] {
		t.Errorf("Web.Rewrite missing vite.tunn:5173 after concurrent updates: %+v", saved.Web.Rewrite)
	}
	if !saved.Node.Enabled || !saved.Device.Enabled {
		t.Errorf("Node/Device enabled = (%v, %v), want (true, true)", saved.Node.Enabled, saved.Device.Enabled)
	}

	// Now run `tunn down` against the live daemon, and simulate a concurrent
	// prefs update during stop: verify runDown does not clobber Web.Enabled or
	// Web.Rewrite with a stale snapshot and leaves Device.Enabled = false.
	var errb strings.Builder
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("runDown exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	afterDown, err := prefs.Load(env.DataDir())
	if err != nil {
		t.Fatalf("prefs.Load after down: %v", err)
	}
	if afterDown.Device.Enabled {
		t.Errorf("Device.Enabled = true after runDown, want false")
	}
	if !afterDown.Node.Enabled || !afterDown.Web.Enabled || !afterDown.Web.Rewrite["vite.tunn:5173"] {
		t.Errorf("runDown clobbered prefs: %+v", afterDown)
	}
}

// TestUnifiedDaemonReloadNodeAfterStopTimeout verifies that if a hung Node
// takes longer than stopNodeLocked's timeout to exit, reloadNode still starts
// the replacement Node and the late exit of the old goroutine does not clear
// nodeRunning.
func TestUnifiedDaemonReloadNodeAfterStopTimeout(t *testing.T) {
	statusEnv(t)

	var starts atomic.Int32
	firstStarted := make(chan struct{})
	secondStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	firstExited := make(chan struct{})

	nodeFn := func(ctx context.Context, _ node.Config) error {
		n := starts.Add(1)
		if n == 1 {
			close(firstStarted)
			<-releaseFirst // intentionally ignore ctx.Done() past nodeStopTimeout
			close(firstExited)
			return nil
		}
		if n == 2 {
			close(secondStarted)
		}
		<-ctx.Done()
		return nil
	}

	panelAddr, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		Deps: daemonDeps{NodeStopTimeout: 40 * time.Millisecond},
	}, nodeFn)
	defer func() {
		select {
		case <-releaseFirst:
		default:
			close(releaseFirst)
		}
	}()

	select {
	case <-firstStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("first node did not start")
	}

	dc := newDaemonClient(sockPath)
	if err := dc.nodeReload(context.Background()); err != nil {
		t.Fatalf("POST /v1/node/reload: %v", err)
	}

	// Replacement node must start even though the first node hung past timeout.
	select {
	case <-secondStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("replacement node did not start after stopNodeLocked timeout")
	}

	// Release the old hung node goroutine and ensure its late cleanup does NOT
	// mark Node stopped.
	close(releaseFirst)
	select {
	case <-firstExited:
	case <-time.After(3 * time.Second):
		t.Fatal("old node goroutine did not exit")
	}
	time.Sleep(30 * time.Millisecond)

	rep := getJSON[statusReport](t, "http://"+panelAddr+"/v1/status")
	if !rep.NodeEnabled || !rep.Running {
		t.Fatalf("after old goroutine exit: NodeEnabled=%v Running=%v, want true/true", rep.NodeEnabled, rep.Running)
	}
}

// TestUnifiedDaemonNodeConfigUpgradeHookAndBusyCheck verifies buildNodeConfig
// wires OnUpgradeReady (instead of smuggling flags via ExtraDaemonArgs) and
// BusyCheck to reflect active Device traffic, while upgradeSpec constructs the
// unified `tunn _daemon` argv with supervisor flags (--port, --no-panel, --log).
func TestUnifiedDaemonNodeConfigUpgradeHookAndBusyCheck(t *testing.T) {
	statusEnv(t)
	var gotCfg atomic.Pointer[node.Config]
	started := make(chan struct{}, 1)

	customLog := filepath.Join(t.TempDir(), "custom-daemon.log")
	port := testport.FreeTCPPortPair(t)
	supCfg := daemonSupervisorConfig{
		PanelPortOverride: port,
		PanelPortSet:      true,
		NoPanel:           true,
		LogPath:           customLog,
	}
	_, _, _, _ = startTestUnifiedDaemon(t, supCfg, func(ctx context.Context, cfg node.Config) error {
		cp := cfg
		gotCfg.Store(&cp)
		select {
		case started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil
	})

	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("node did not start")
	}
	cfg := gotCfg.Load()
	if cfg == nil {
		t.Fatal("node.Config was not captured")
	}
	if cfg.OnUpgradeReady == nil {
		t.Fatal("OnUpgradeReady is nil in unified mode, want wired supervisor handoff")
	}
	if cfg.BusyCheck == nil {
		t.Fatal("BusyCheck is nil, want wired supervisor check")
	}
	if cfg.BusyCheck() {
		t.Fatal("BusyCheck() = true when Device is stopped, want false")
	}
	d := &daemonSupervisor{cfg: supCfg}
	spec := d.upgradeSpec(*cfg, "/cache/tunn")
	wantArgv := []string{"/cache/tunn", "_daemon", "--relay", cfg.Server, "--port", fmt.Sprintf("%d", port), "--no-panel", "--log", customLog}
	if !reflect.DeepEqual(spec.Argv, wantArgv) {
		t.Fatalf("upgradeSpec().Argv = %v, want %v", spec.Argv, wantArgv)
	}
}

// TestUnifiedDaemonSharedRoomInfoCache verifies that one `ssh <relay> info --json`
// poll populates both /v1/status room_roles and /v1/exit nodes (even when Device
// is stopped on a pure-Node host), and invalidates both on relay change.
func TestUnifiedDaemonSharedRoomInfoCache(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	appDeps.Daemon.LocalNodeName = func() string { return "self-node" }

	var fetchCalls atomic.Int32
	fetchedRelays := make(chan string, 4)
	appDeps.Daemon.FetchRoomInfo = func(_ context.Context, relay string) (roomInfo, error) {
		fetchCalls.Add(1)
		select {
		case fetchedRelays <- relay:
		default:
		}
		if relay == "relay-b.example" {
			return parseRoomInfo([]byte(`{
				"self": "self-node",
				"nodes": [
					{"name": "self-node", "status": "online", "relay": true},
					{"name": "beta-box", "status": "online", "relay": true, "nat": "full-cone"}
				]
			}`))
		}
		return parseRoomInfo([]byte(`{
			"self": "self-node",
			"nodes": [
				{"name": "self-node", "status": "online", "relay": true},
				{"name": "alpha-box", "status": "online", "relay": true, "nat": "full-cone"},
				{"name": "plain-box", "status": "online", "relay": false}
			]
		}`))
	}

	// Pure-Node host: Node enabled, Device disabled.
	saveTestPrefs(t, prefs.Prefs{
		Relay:  "relay-a.example",
		Node:   prefs.NodePrefs{Enabled: true},
		Device: prefs.DevicePrefs{Enabled: false},
	})

	panelAddr, _, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

	select {
	case r := <-fetchedRelays:
		if r != "relay-a.example" {
			t.Fatalf("startup fetched relay %q, want relay-a.example", r)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("startup room info fetch did not run")
	}

	// Wait for /v1/status to expose cached room_roles (node-only).
	waitForCond(t, 3*time.Second, "/v1/status exposed room_roles", func() bool {
		resp, err := http.Get("http://" + panelAddr + "/v1/status")
		if err != nil {
			t.Fatalf("GET /v1/status: %v", err)
		}
		var rep statusReport
		_ = json.NewDecoder(resp.Body).Decode(&rep)
		resp.Body.Close()
		if rep.RoomRoles == nil {
			return false
		}
		if rep.RoomRoles.Device || !rep.RoomRoles.Node {
			t.Fatalf("RoomRoles = %+v, want {Device:false Node:true}", *rep.RoomRoles)
		}
		return true
	})

	// GET /v1/exit with Device stopped must return cached peer nodes (excluding
	// local node) WITHOUT triggering a second ssh info poll.
	ex := getJSON[exitStatus](t, "http://"+panelAddr+"/v1/exit")
	if ex.Enabled || ex.Status != "idle" {
		t.Fatalf("stopped device /v1/exit = %+v, want enabled=false status=idle", ex)
	}
	if len(ex.Nodes) != 2 || ex.Nodes[0].Name != "alpha-box" || ex.Nodes[1].Name != "plain-box" {
		t.Fatalf("stopped device /v1/exit nodes = %+v, want [alpha-box, plain-box]", ex.Nodes)
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("fetchCalls = %d after /v1/status + /v1/exit, want 1 shared poll", got)
	}

	// Changing relay in prefs.json must invalidate cache and fetch from the new relay.
	saveTestPrefs(t, prefs.Prefs{
		Relay:  "relay-b.example",
		Node:   prefs.NodePrefs{Enabled: true},
		Device: prefs.DevicePrefs{Enabled: false},
	})

	ex2 := getJSON[exitStatus](t, "http://"+panelAddr+"/v1/exit")
	if len(ex2.Nodes) != 1 || ex2.Nodes[0].Name != "beta-box" {
		t.Fatalf("after relay change /v1/exit nodes = %+v, want [beta-box]", ex2.Nodes)
	}
	if got := fetchCalls.Load(); got != 2 {
		t.Fatalf("fetchCalls = %d after relay change, want 2", got)
	}
}

func TestParseRoomInfoFailOpenRolesWithNodes(t *testing.T) {
	t.Parallel()
	info, err := parseRoomInfo([]byte(`{
		"self": "unknown-caller",
		"nodes": [{"name": "peer-a", "status": "online", "relay": true}]
	}`))
	if err != nil {
		t.Fatalf("parseRoomInfo: %v", err)
	}
	if info.Roles != nil {
		t.Fatalf("Roles = %+v, want nil (fail-open)", info.Roles)
	}
	if len(info.Nodes) != 1 || info.Nodes[0].Name != "peer-a" {
		t.Fatalf("Nodes = %+v, want [peer-a]", info.Nodes)
	}
}

// startFakeDaemonSockServer starts a minimal HTTP server on daemon.sock
// returning statusJSON on GET /v1/status and recording POST /v1/node/reload
// and POST /v1/daemon/shutdown calls.
func startFakeDaemonSockServer(t *testing.T, statusJSON string) (reloadCalls, shutdownCalls *atomic.Int32) {
	t.Helper()
	sockPath := daemonSockPath()
	if err := os.MkdirAll(filepath.Dir(sockPath), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(sockPath)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen fake daemon.sock: %v", err)
	}
	reloadCalls = &atomic.Int32{}
	shutdownCalls = &atomic.Int32{}
	mux := http.NewServeMux()
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, statusJSON)
	})
	mux.HandleFunc("/v1/node/reload", func(w http.ResponseWriter, r *http.Request) {
		reloadCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"running":true}`)
	})
	mux.HandleFunc("/v1/daemon/shutdown", func(w http.ResponseWriter, r *http.Request) {
		shutdownCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"shutting_down":true}`)
	})
	srv := &http.Server{Handler: mux}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		_ = srv.Close()
		_ = os.Remove(sockPath)
	})
	return reloadCalls, shutdownCalls
}

// TestUnifiedDaemonReportsStartupBinarySHA256 verifies that the unified daemon
// computes its executable SHA-256 once at startup, exposes it on GET /v1/status
// over daemon.sock, and keeps reporting the startup hash even after the on-disk
// binary is replaced.
func TestUnifiedDaemonReportsStartupBinarySHA256(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	binPath := filepath.Join(t.TempDir(), "tunn")
	if err := os.WriteFile(binPath, []byte("binary-v1-content"), 0o755); err != nil {
		t.Fatal(err)
	}
	wantV1, err := selfupdate.FileSHA256(binPath)
	if err != nil {
		t.Fatal(err)
	}

	appDeps.Executable = func() (string, error) { return binPath, nil }
	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

	dc := newDaemonClient(sockPath)
	rep := fetchDaemonStatus(t, dc)
	if rep.BinarySHA256 != wantV1 {
		t.Fatalf("startup BinarySHA256 = %q, want %q", rep.BinarySHA256, wantV1)
	}

	// Replace the binary on disk; running daemon must still report its startup hash.
	if err := os.WriteFile(binPath, []byte("binary-v2-content-updated"), 0o755); err != nil {
		t.Fatal(err)
	}
	repAfter := fetchDaemonStatus(t, dc)
	if repAfter.BinarySHA256 != wantV1 {
		t.Fatalf("after on-disk replace BinarySHA256 = %q, want original startup hash %q", repAfter.BinarySHA256, wantV1)
	}
}

// TestEnsureDaemonBinaryHashCheck covers matching, mismatched, and empty/legacy
// daemon binary hashes in ensureDaemon across managed and detached modes.
func TestEnsureDaemonBinaryHashCheck(t *testing.T) {
	t.Run("matching_hash_keeps_running_daemon", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		binPath := filepath.Join(t.TempDir(), "tunn")
		if err := os.WriteFile(binPath, []byte("same-binary-bytes"), 0o755); err != nil {
			t.Fatal(err)
		}

		appDeps.Executable = func() (string, error) { return binPath, nil }
		_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

		installCalls := 0
		appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
			installCalls++
			return node.InstallResult{Path: "/tmp/tunn.service"}, nil
		}

		_, already, err := ensureDaemon(statusConfig(), binPath)
		if err != nil {
			t.Fatalf("ensureDaemon: %v", err)
		}
		if !already {
			t.Fatalf("alreadyRunning = false, want true when hashes match")
		}
		if installCalls != 0 {
			t.Fatalf("InstallDaemon calls = %d, want 0", installCalls)
		}
		if !newDaemonClient(sockPath).probe() {
			t.Fatal("matching daemon was unexpectedly stopped")
		}
	})

	t.Run("mismatched_hash_restarts_detached_inproc_daemon", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		binPath := filepath.Join(t.TempDir(), "tunn")
		if err := os.WriteFile(binPath, []byte("old-binary-v1"), 0o755); err != nil {
			t.Fatal(err)
		}

		appDeps.Executable = func() (string, error) { return binPath, nil }
		_, _, _, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)

		// Overwrite bin on disk to simulate an upgrade downloaded by connect.
		if err := os.WriteFile(binPath, []byte("new-binary-v2"), 0o755); err != nil {
			t.Fatal(err)
		}

		var gotCfg node.Config
		var gotBin string
		installCalls := 0
		appDeps.InstallDaemon = func(cfg node.Config, bin string) (node.InstallResult, error) {
			installCalls++
			gotCfg = cfg
			gotBin = bin
			return node.InstallResult{Path: "/tmp/daemon.pid", Fallback: true}, nil
		}

		cfg := statusConfig()
		var logBuf bytes.Buffer
		cfg.Log = &logBuf
		res, already, err := ensureDaemon(cfg, binPath)
		if err != nil {
			t.Fatalf("ensureDaemon: %v", err)
		}
		if already {
			t.Fatalf("alreadyRunning = true, want false on mismatched hash")
		}
		if installCalls != 1 || !gotCfg.ForceRestart || gotBin != binPath || !res.Fallback {
			t.Fatalf("InstallDaemon = (calls=%d ForceRestart=%v bin=%q res=%+v), want (1, true, %q, Fallback=true)",
				installCalls, gotCfg.ForceRestart, gotBin, res, binPath)
		}
		// Old in-process detached daemon should have been gracefully stopped over IPC.
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Fatal("stale in-process detached daemon was not shut down before reinstall")
		}
	})

	t.Run("empty_legacy_hash_restarts_managed_daemon_without_ipc_shutdown", func(t *testing.T) {
		home, _ := statusEnv(t)
		withAppDeps(t)

		// Place a launchd plist so node.Status reports mode="launchd".
		plistPath := usersvc.PlistPath(home, "sh.tunn.client")
		if err := os.MkdirAll(filepath.Dir(plistPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(plistPath, []byte("<plist/>"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Simulate a legacy pre-fix daemon whose /v1/status omits binary_sha256.
		_, shutdownCalls := startFakeDaemonSockServer(t, `{"running":true,"pid":4242,"mode":"launchd"}`)

		binPath := filepath.Join(t.TempDir(), "tunn")
		if err := os.WriteFile(binPath, []byte("new-binary-v2"), 0o755); err != nil {
			t.Fatal(err)
		}

		var gotCfg node.Config
		installCalls := 0
		appDeps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
			installCalls++
			gotCfg = cfg
			return node.InstallResult{Path: plistPath}, nil
		}

		cfg := statusConfig()
		var logBuf bytes.Buffer
		cfg.Log = &logBuf
		res, already, err := ensureDaemon(cfg, binPath)
		if err != nil {
			t.Fatalf("ensureDaemon: %v", err)
		}
		if already {
			t.Fatalf("alreadyRunning = true, want false on legacy empty hash")
		}
		if installCalls != 1 || !gotCfg.ForceRestart || res.Path != plistPath {
			t.Fatalf("InstallDaemon = (calls=%d ForceRestart=%v res=%+v), want (1, true, %q)",
				installCalls, gotCfg.ForceRestart, res, plistPath)
		}
		// Managed service mode must defer restart to InstallDaemon (detached
		// launchctl kickstart / systemctl restart) rather than shutting down
		// inline over IPC before InstallDaemon runs.
		if got := shutdownCalls.Load(); got != 0 {
			t.Fatalf("managed launchd restart called IPC shutdown %d times, want 0", got)
		}
	})

	t.Run("mismatched_hash_managed_systemd_restarts_without_ipc_shutdown", func(t *testing.T) {
		home, _ := statusEnv(t)
		withAppDeps(t)

		unitPath := usersvc.UnitPath(home, "tunn")
		if err := os.MkdirAll(filepath.Dir(unitPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(unitPath, []byte("[Unit]\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		_, shutdownCalls := startFakeDaemonSockServer(t, `{"running":true,"pid":4242,"mode":"systemd","binary_sha256":"0000000000000000000000000000000000000000000000000000000000000000"}`)

		binPath := filepath.Join(t.TempDir(), "tunn")
		if err := os.WriteFile(binPath, []byte("new-binary-v2"), 0o755); err != nil {
			t.Fatal(err)
		}

		var gotCfg node.Config
		installCalls := 0
		appDeps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
			installCalls++
			gotCfg = cfg
			return node.InstallResult{Path: unitPath}, nil
		}

		cfg := statusConfig()
		cfg.Log = io.Discard
		_, already, err := ensureDaemon(cfg, binPath)
		if err != nil || already {
			t.Fatalf("ensureDaemon = (already=%v err=%v), want (false, nil)", already, err)
		}
		if installCalls != 1 || !gotCfg.ForceRestart {
			t.Fatalf("InstallDaemon = (calls=%d ForceRestart=%v), want (1, true)", installCalls, gotCfg.ForceRestart)
		}
		if got := shutdownCalls.Load(); got != 0 {
			t.Fatalf("managed systemd restart called IPC shutdown %d times, want 0", got)
		}
	})
}

// TestUnifiedDaemonBackfillsPreUnifiedNodePrefs verifies that persistent
// `tunn _daemon` startups with a pre-unified prefs.json (missing the `node`
// block) backfill `node.enabled = true` (and CLI node overrides when unset in
// prefs) before starting Node, while foreground modes (`tunn connect -f`,
// `tunn up -f`) and explicit `tunn disconnect` (Device enabled, Node disabled)
// never backfill or mutate prefs.json.
func TestUnifiedDaemonBackfillsPreUnifiedNodePrefs(t *testing.T) {
	const preUnifiedJSON = `{"ssh_config":true,"skill":true,"auto_update":true}` + "\n"

	writeRawPrefs := func(t *testing.T, raw string) string {
		t.Helper()
		p := prefs.Path(env.DataDir())
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}

	t.Run("persistent_daemon_backfills_node_enabled_and_cli_shell", func(t *testing.T) {
		statusEnv(t)
		writeRawPrefs(t, preUnifiedJSON)

		gotPrefsCh := make(chan prefs.Prefs, 1)
		gotCfgCh := make(chan node.Config, 1)
		_, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode:               daemonModeUnified,
			RelayOverride:      "tunn.sh",
			RelaySet:           true,
			ShellOverride:      "hc attach",
			ShellSet:           true,
			DirectPortOverride: 44123,
		}, func(ctx context.Context, cfg node.Config) error {
			p, _ := prefs.Load(env.DataDir())
			select {
			case gotPrefsCh <- p:
			default:
			}
			select {
			case gotCfgCh <- cfg:
			default:
			}
			<-ctx.Done()
			return nil
		})

		var gotPrefs prefs.Prefs
		var gotCfg node.Config
		select {
		case gotPrefs = <-gotPrefsCh:
		case <-time.After(3 * time.Second):
			t.Fatal("node did not start")
		}
		select {
		case gotCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("missing node.Config")
		}
		cancel()
		<-done

		if gotCfg.Foreground {
			t.Fatal("persistent daemon passed Foreground=true to RunNode")
		}
		if gotCfg.Shell != "hc attach" || gotCfg.DirectPort != 44123 {
			t.Fatalf("node.Config = {Shell:%q DirectPort:%d}, want hc attach / 44123", gotCfg.Shell, gotCfg.DirectPort)
		}
		if !gotPrefs.Node.Enabled || gotPrefs.Node.Shell != "hc attach" {
			t.Fatalf("backfilled prefs.Node = %+v, want Enabled=true Shell=%q", gotPrefs.Node, "hc attach")
		}
		if rawPrefs, err := os.ReadFile(prefs.Path(env.DataDir())); err != nil {
			t.Fatalf("read prefs.json: %v", err)
		} else if strings.Contains(string(rawPrefs), "direct_port") {
			t.Fatalf("backfill must not persist direct_port in prefs.json:\n%s", string(rawPrefs))
		}
		if !gotPrefs.Node.PeerRelay || !gotPrefs.Node.MDNS || !gotPrefs.SSHConfig || !gotPrefs.Skill || !gotPrefs.AutoUpdate {
			t.Fatalf("backfill clobbered existing/default prefs: %+v", gotPrefs)
		}
		if gotPrefs.Relay != "" {
			t.Fatalf("backfilled default relay should stay empty, got %q", gotPrefs.Relay)
		}
	})

	t.Run("persistent_daemon_respects_disconnect_when_device_enabled", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.Node.Enabled = false
		p.Device.Enabled = true
		saveTestPrefs(t, p)

		var nodeStarts atomic.Int32
		_, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode:          daemonModeUnified,
			ShellOverride: "hc attach",
			ShellSet:      true,
		}, func(ctx context.Context, _ node.Config) error {
			nodeStarts.Add(1)
			<-ctx.Done()
			return nil
		})
		cancel()
		<-done

		if nodeStarts.Load() != 0 {
			t.Fatalf("RunNode called %d times when Node.Enabled=false and Device.Enabled=true, want 0", nodeStarts.Load())
		}
		saved, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatal(err)
		}
		if saved.Node.Enabled || saved.Node.Shell != "" {
			t.Fatalf("prefs.Node mutated after disconnect: %+v", saved.Node)
		}
	})

	t.Run("foreground_connect_does_not_mutate_pre_unified_prefs", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)
		prefsFile := writeRawPrefs(t, preUnifiedJSON)

		var gotCfg node.Config
		appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
			gotCfg = cfg
			return nil
		}

		var errb bytes.Buffer
		code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
			Mode:          daemonModeForegroundNode,
			RelayOverride: "tunn.sh",
			RelaySet:      true,
			ShellOverride: "hc attach",
			ShellSet:      true,
			NoPanel:       true,
			SkipLogFile:   true,
		}, &errb)
		if code != 0 {
			t.Fatalf("foreground node exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if !gotCfg.Foreground {
			t.Fatal("foreground connect did not set cfg.Foreground=true")
		}
		rawAfter, err := os.ReadFile(prefsFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(rawAfter) != preUnifiedJSON {
			t.Fatalf("foreground connect mutated prefs.json:\ngot:  %q\nwant: %q", string(rawAfter), preUnifiedJSON)
		}
	})

	t.Run("foreground_up_does_not_mutate_pre_unified_prefs", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)
		prefsFile := writeRawPrefs(t, preUnifiedJSON)
		appDeps.Daemon.ExitListenAddr = func(int) string { return "127.0.0.1:0" }
		appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
		appDeps.Daemon.ApplyPAC = func(string, string) (sysproxy.ApplyResult, error) {
			return sysproxy.ApplyResult{Applied: []string{"Wi-Fi"}}, nil
		}
		appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) {
			return []string{"Wi-Fi"}, nil, nil
		}
		appDeps.Daemon.LoadPACState = func(string) (sysproxy.State, bool, error) {
			return sysproxy.State{}, false, nil
		}
		appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
			<-ctx.Done()
			return ctx.Err()
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var errb bytes.Buffer
		code := runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:            daemonModeForegroundDevice,
			PanelListenAddr: "127.0.0.1:0",
			SkipLogFile:     true,
			OnReady:         func(string, string) { cancel() },
		}, &errb)
		if code != 0 {
			t.Fatalf("foreground device exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		rawAfter, err := os.ReadFile(prefsFile)
		if err != nil {
			t.Fatal(err)
		}
		if string(rawAfter) != preUnifiedJSON {
			t.Fatalf("foreground up mutated prefs.json:\ngot:  %q\nwant: %q", string(rawAfter), preUnifiedJSON)
		}
	})
}

// TestUnifiedDaemonPersistPrefsSerializedUnderConcurrentStartStop verifies that
// concurrent POST /v1/node/start|stop and POST /v1/device/start|stop serialize
// prefs.json persistence with live subsystem transitions under nodeOpMu / devMu
// so prefs.json never ends up inverted relative to live state and no lock-order
// deadlock can occur.
func TestUnifiedDaemonPersistPrefsSerializedUnderConcurrentStartStop(t *testing.T) {
	statusEnv(t)

	p := prefs.Default()
	p.Node.Enabled = false
	p.Device.Enabled = false
	saveTestPrefs(t, p)

	_, sockPath, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)
	defer func() {
		cancel()
		<-done
	}()

	dc := newDaemonClient(sockPath)

	// Run multiple concurrent waves mixing node start/stop, device start/stop,
	// and live status reads; after every wave settles, prefs.json MUST agree
	// with live running state for both Node and Device.
	for wave := range 4 {
		var wg sync.WaitGroup
		for worker := range 4 {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				ctx := context.Background()
				for i := range 6 {
					if (id+i+wave)%2 == 0 {
						if err := dc.nodeStart(ctx); err != nil {
							t.Errorf("wave %d nodeStart: %v", wave, err)
						}
					} else {
						if _, err := dc.nodeStop(ctx); err != nil {
							t.Errorf("wave %d nodeStop: %v", wave, err)
						}
					}
					if (id+i)%2 == 0 {
						if _, err := dc.deviceStart(ctx); err != nil {
							t.Errorf("wave %d deviceStart: %v", wave, err)
						}
					} else {
						if _, err := dc.deviceStop(ctx); err != nil {
							t.Errorf("wave %d deviceStop: %v", wave, err)
						}
					}
				}
			}(worker)
		}
		// Concurrent status reader exercises nodeMu/devMu alongside mutations.
		stopStatus := make(chan struct{})
		statusDone := make(chan struct{})
		go func() {
			defer close(statusDone)
			for {
				select {
				case <-stopStatus:
					return
				default:
					_, _ = dc.fetchStatus()
				}
			}
		}()

		wg.Wait()
		close(stopStatus)
		<-statusDone

		rep := fetchDaemonStatus(t, dc)
		saved, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatalf("wave %d prefs.Load: %v", wave, err)
		}
		if saved.Node.Enabled != rep.NodeEnabled || saved.Node.Enabled != rep.Running {
			t.Fatalf("wave %d node state diverged: prefs.Node.Enabled=%v live=(NodeEnabled=%v Running=%v)",
				wave, saved.Node.Enabled, rep.NodeEnabled, rep.Running)
		}
		if saved.Device.Enabled != rep.DeviceEnabled || saved.Device.Enabled != rep.Device.Running {
			t.Fatalf("wave %d device state diverged: prefs.Device.Enabled=%v live=(DeviceEnabled=%v Device.Running=%v)",
				wave, saved.Device.Enabled, rep.DeviceEnabled, rep.Device.Running)
		}
	}
}

// TestUnifiedDaemonExposeAddShutdownNoPhantomPrefs verifies that handleExposeAdd
// never persists a phantom expose route into prefs.json when the supervisor or
// exposeSupervisor is shutting down / rejects Upsert.
func TestUnifiedDaemonExposeAddShutdownNoPhantomPrefs(t *testing.T) {
	newBareSupervisor := func(t *testing.T) *daemonSupervisor {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		sup := newExposeSupervisor(ctx, exposeSupervisorConfig{
			Relay:   func() string { return "tunn.sh" },
			DataDir: env.DataDir,
			Log:     io.Discard,
			Start: func(wctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				p := newFakeExposeProc()
				go func() {
					p.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  https://%s-room.expose.example.com\n", spec.Rule.Name))
					<-wctx.Done()
					p.finish(wctx.Err())
				}()
				return p, nil
			},
			Netmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
		})
		t.Cleanup(sup.StopAll)
		return &daemonSupervisor{
			ctx:        ctx,
			cancel:     cancel,
			shutdownCh: make(chan struct{}),
			exposeLog:  io.Discard,
			exposeSup:  sup,
		}
	}

	callExposeAdd := func(d *daemonSupervisor, name, target string) int {
		body := fmt.Sprintf(`{"name":%q,"target":%q,"wait_ms":-1}`, name, target)
		req := httptest.NewRequest(http.MethodPost, "/v1/expose/add", strings.NewReader(body))
		rec := httptest.NewRecorder()
		withUnixSocketContext(http.HandlerFunc(d.handleExposeAdd)).ServeHTTP(rec, req)
		return rec.Code
	}

	t.Run("rejects_after_expose_stop_all_without_writing_prefs", func(t *testing.T) {
		statusEnv(t)
		saveTestPrefs(t, prefs.Default())

		d := newBareSupervisor(t)
		d.exposeSup.StopAll()

		if code := callExposeAdd(d, "phantom", "3000"); code != http.StatusServiceUnavailable {
			t.Fatalf("handleExposeAdd after StopAll status = %d, want 503", code)
		}
		saved, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatalf("prefs.Load: %v", err)
		}
		if len(saved.Expose) != 0 {
			t.Fatalf("prefs.Expose = %+v after rejected add during shutdown, want empty", saved.Expose)
		}
	})

	t.Run("rejects_after_supervisor_ctx_cancel_without_writing_prefs", func(t *testing.T) {
		statusEnv(t)
		saveTestPrefs(t, prefs.Default())

		d := newBareSupervisor(t)
		d.cancel()

		if code := callExposeAdd(d, "phantom-ctx", "3000"); code != http.StatusServiceUnavailable {
			t.Fatalf("handleExposeAdd after ctx cancel status = %d, want 503", code)
		}
		saved, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatalf("prefs.Load: %v", err)
		}
		if len(saved.Expose) != 0 {
			t.Fatalf("prefs.Expose = %+v after rejected add on canceled ctx, want empty", saved.Expose)
		}
	})

	t.Run("concurrent_add_and_shutdown_never_persists_rejected_routes", func(t *testing.T) {
		for iter := range 12 {
			statusEnv(t)
			p := prefs.Default()
			p.Expose = []prefs.ExposeRule{{Name: "keep", Target: "127.0.0.1:8080"}}
			saveTestPrefs(t, p)

			d := newBareSupervisor(t)
			d.exposeSup.Upsert(p.Expose[0])

			const nRoutes = 4
			codes := make([]int, nRoutes)
			startGate := make(chan struct{})
			var wg sync.WaitGroup
			for i := range nRoutes {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-startGate
					name := fmt.Sprintf("route-%d", idx)
					codes[idx] = callExposeAdd(d, name, fmt.Sprintf("%d", 3000+idx))
				}(i)
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-startGate
				d.cancel()
				d.stopExpose()
			}()

			close(startGate)
			wg.Wait()

			saved, err := prefs.Load(env.DataDir())
			if err != nil {
				t.Fatalf("iter %d prefs.Load: %v", iter, err)
			}
			persisted := make(map[string]bool, len(saved.Expose))
			for _, r := range saved.Expose {
				persisted[r.Name] = true
			}
			if !persisted["keep"] {
				t.Fatalf("iter %d lost pre-existing rule keep: %+v", iter, saved.Expose)
			}
			for i, code := range codes {
				name := fmt.Sprintf("route-%d", i)
				switch code {
				case http.StatusServiceUnavailable:
					if persisted[name] {
						t.Fatalf("iter %d route %q returned 503 on shutdown but leaked into prefs.json: %+v", iter, name, saved.Expose)
					}
				case http.StatusOK:
					if !persisted[name] {
						t.Fatalf("iter %d route %q returned 200 OK but missing from prefs.json: %+v", iter, name, saved.Expose)
					}
				default:
					t.Fatalf("iter %d route %q unexpected HTTP status %d", iter, name, code)
				}
			}
		}
	})
}

// TestUnifiedDaemonExplicitlyEmptiedPrefsExitsZeroWithoutBackfill verifies
// defense-in-depth in runUnifiedDaemon:
//   - An explicitly-emptied unified prefs.json (DaemonManaged=true, zero active
//     subsystems) NEVER backfills node.enabled=true, NEVER starts Node,
//     uninstalls any lingering OS autostart service (without killPID), and
//     exits cleanly with code 0.
//   - `tunn install` preserves DaemonManaged as false on legacy pre-unified
//     installs (so legacy upgrade backfill still works) AND preserves
//     DaemonManaged as true on previously disconnected hosts (so reboot still
//     exits 0 without re-enabling Node).
func TestUnifiedDaemonExplicitlyEmptiedPrefsExitsZeroWithoutBackfill(t *testing.T) {
	t.Run("daemon_managed_empty_prefs_exits_zero_and_uninstalls_service", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		p := prefs.Default()
		p.DaemonManaged = true
		p.Node.Enabled = false
		p.Device.Enabled = false
		saveTestPrefs(t, p)

		var nodeStarts, uninstallCalls atomic.Int32
		code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
			Mode:            daemonModeUnified,
			PanelListenAddr: "127.0.0.1:0",
			SkipLogFile:     true,
			Deps: daemonDeps{
				RunNode: func(ctx context.Context, _ node.Config) error {
					nodeStarts.Add(1)
					<-ctx.Done()
					return nil
				},
				UninstallService: func(node.Config) ([]string, error) {
					uninstallCalls.Add(1)
					return []string{"removed leftover unit"}, nil
				},
			},
		}, io.Discard)

		if code != 0 {
			t.Fatalf("runUnifiedDaemon exit = %d, want 0", code)
		}
		if nodeStarts.Load() != 0 {
			t.Fatalf("RunNode called %d times on explicitly emptied prefs, want 0", nodeStarts.Load())
		}
		if uninstallCalls.Load() != 1 {
			t.Fatalf("UninstallService called %d times, want 1", uninstallCalls.Load())
		}
		saved, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatalf("prefs.Load: %v", err)
		}
		if saved.Node.Enabled || saved.Device.Enabled || len(saved.Expose) != 0 || !saved.DaemonManaged {
			t.Fatalf("prefs mutated unexpectedly: %+v", saved)
		}
		if _, err := os.Stat(daemonSockPath()); !os.IsNotExist(err) {
			t.Fatalf("daemon.sock should not exist after immediate idle exit: %v", err)
		}
	})

	t.Run("tunn_install_preserves_legacy_backfill_and_disconnected_guard", func(t *testing.T) {
		// Part 1: Legacy pre-unified prefs.json + `tunn install` keeps
		// DaemonManaged=false so unified daemon upgrade still backfills Node.
		statusEnv(t)
		deps := withAppDeps(t)
		deps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			initial.SSHConfig = false
			initial.Skill = false
			return initial, false, false, nil
		}
		deps.WarmSignal = func(context.Context, string) error { return nil }

		prefsFile := prefs.Path(env.DataDir())
		if err := os.MkdirAll(filepath.Dir(prefsFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(prefsFile, []byte(`{"ssh_config":true,"skill":true,"auto_update":true}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		var errb strings.Builder
		if code := runInstall(nil, &errb); code != 0 {
			t.Fatalf("runInstall (legacy) exit = %d, stderr = %q", code, errb.String())
		}
		afterInstall, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatal(err)
		}
		if afterInstall.DaemonManaged {
			t.Fatalf("runInstall on legacy host set DaemonManaged=true: %+v", afterInstall)
		}

		nodeStarted := make(chan struct{}, 1)
		_, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode: daemonModeUnified,
		}, func(ctx context.Context, _ node.Config) error {
			select {
			case nodeStarted <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil
		})
		select {
		case <-nodeStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("legacy host after tunn install did not backfill/start Node")
		}
		cancel()
		<-done

		backfilled, _ := prefs.Load(env.DataDir())
		if !backfilled.Node.Enabled || !backfilled.DaemonManaged {
			t.Fatalf("after legacy backfill prefs = %+v, want Node.Enabled=true DaemonManaged=true", backfilled)
		}

		// Part 2: User disconnects -> runs `tunn install` again -> DaemonManaged
		// stays true, so a subsequent daemon start exits 0 without enabling Node.
		errb.Reset()
		deps = withAppDeps(t)
		deps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			initial.SSHConfig = false
			initial.Skill = false
			return initial, false, false, nil
		}
		deps.WarmSignal = func(context.Context, string) error { return nil }
		deps.DisconnectNode = func(node.Config) ([]string, error) { return nil, nil }

		if code := disconnectCmd(nil, &errb); code != 0 {
			t.Fatalf("disconnectCmd exit = %d, stderr = %q", code, errb.String())
		}
		errb.Reset()
		if code := runInstall(nil, &errb); code != 0 {
			t.Fatalf("runInstall (disconnected) exit = %d, stderr = %q", code, errb.String())
		}
		stillManaged, _ := prefs.Load(env.DataDir())
		if !stillManaged.DaemonManaged || stillManaged.Node.Enabled {
			t.Fatalf("after disconnect + install prefs = %+v, want DaemonManaged=true Node.Enabled=false", stillManaged)
		}

		var postDisconnectStarts atomic.Int32
		code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
			Mode:            daemonModeUnified,
			PanelListenAddr: "127.0.0.1:0",
			SkipLogFile:     true,
			Deps: daemonDeps{
				RunNode: func(ctx context.Context, _ node.Config) error {
					postDisconnectStarts.Add(1)
					<-ctx.Done()
					return nil
				},
				UninstallService: func(node.Config) ([]string, error) { return nil, nil },
			},
		}, io.Discard)
		if code != 0 || postDisconnectStarts.Load() != 0 {
			t.Fatalf("post-disconnect daemon = (code=%d nodeStarts=%d), want (0, 0)", code, postDisconnectStarts.Load())
		}
	})
}

// TestUnifiedDaemonPrefsAuthoritativeOverStaleServiceArgv verifies that once
// prefs.json is daemon-managed or has active subsystems, a unified daemon boot
// treats prefs.json as the single source of truth for user preferences (relay,
// shell, peer_relay, mdns — including clearing Shell back to login shell and
// Relay back to default), while direct_port is strictly a runtime CLI/env
// setting (--direct-port > TUNN_DIRECT_PORT > 0), legacy pre-unified installs
// still backfill TUNN_SHELL without persisting direct_port, and foreground
// modes keep CLI flag precedence.
func TestUnifiedDaemonPrefsAuthoritativeOverStaleServiceArgv(t *testing.T) {
	staleUnitCfg := daemonSupervisorConfig{
		Mode:               daemonModeUnified,
		RelayOverride:      "stale-unit.relay:2222",
		RelaySet:           true,
		ShellOverride:      "tmux attach",
		ShellSet:           true,
		PeerRelayOverride:  false,
		PeerRelaySet:       true,
		MDNSOverride:       false,
		MDNSSet:            true,
		DirectPortOverride: 31234,
	}

	t.Run("daemon_managed_prefs_win_over_stale_unit_argv_including_zero_values", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.DaemonManaged = true
		p.Relay = "prefs.relay:2222"
		p.Node.Enabled = true
		p.Node.Shell = ""       // cleared back to login shell
		p.Node.PeerRelay = true // re-enabled over stale --peer-relay=false
		p.Node.MDNS = true      // re-enabled over stale --mdns=false
		saveTestPrefs(t, p)

		gotCfgCh := make(chan node.Config, 1)
		_, sockPath, cancel, done := startTestUnifiedDaemon(t, staleUnitCfg, func(ctx context.Context, cfg node.Config) error {
			select {
			case gotCfgCh <- cfg:
			default:
			}
			<-ctx.Done()
			return nil
		})
		defer func() {
			cancel()
			<-done
		}()

		var gotCfg node.Config
		select {
		case gotCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("RunNode was not called")
		}
		if gotCfg.Server != "prefs.relay:2222" {
			t.Fatalf("cfg.Server = %q, want prefs.relay:2222", gotCfg.Server)
		}
		if gotCfg.Shell != "" {
			t.Fatalf("cfg.Shell = %q, want empty (login shell)", gotCfg.Shell)
		}
		if gotCfg.NoRelay {
			t.Fatal("cfg.NoRelay = true, want false (from prefs.Node.PeerRelay=true)")
		}
		if gotCfg.NoMDNS {
			t.Fatal("cfg.NoMDNS = true, want false (from prefs.Node.MDNS=true)")
		}
		if gotCfg.DirectPort != 31234 {
			t.Fatalf("cfg.DirectPort = %d, want 31234 (from runtime DirectPortOverride)", gotCfg.DirectPort)
		}

		dc := newDaemonClient(sockPath)
		rep := fetchDaemonStatus(t, dc)
		if rep.DaemonStatus.Relay != "prefs.relay:2222" {
			t.Fatalf("/v1/status relay = %q, want prefs.relay:2222", rep.DaemonStatus.Relay)
		}
	})

	t.Run("daemon_managed_empty_relay_returns_default_relay_over_stale_unit", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.DaemonManaged = true
		p.Relay = ""
		p.Node.Enabled = true
		saveTestPrefs(t, p)

		gotCfgCh := make(chan node.Config, 1)
		_, sockPath, cancel, done := startTestUnifiedDaemon(t, staleUnitCfg, func(ctx context.Context, cfg node.Config) error {
			select {
			case gotCfgCh <- cfg:
			default:
			}
			<-ctx.Done()
			return nil
		})
		defer func() {
			cancel()
			<-done
		}()

		var gotCfg node.Config
		select {
		case gotCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("RunNode was not called")
		}
		if gotCfg.Server != prefs.DefaultRelay {
			t.Fatalf("cfg.Server = %q, want %q", gotCfg.Server, prefs.DefaultRelay)
		}
		dc := newDaemonClient(sockPath)
		if rep := fetchDaemonStatus(t, dc); rep.DaemonStatus.Relay != prefs.DefaultRelay {
			t.Fatalf("/v1/status relay = %q, want %q", rep.DaemonStatus.Relay, prefs.DefaultRelay)
		}
	})

	t.Run("pre_daemon_managed_active_subsystems_still_authoritative", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.DaemonManaged = false // pre-a409b5d8 install
		p.Relay = "active-sub.relay:2222"
		p.Node.Enabled = true
		p.Node.Shell = "zsh"
		p.Node.PeerRelay = true
		p.Node.MDNS = true
		saveTestPrefs(t, p)

		gotCfgCh := make(chan node.Config, 1)
		_, sockPath, cancel, done := startTestUnifiedDaemon(t, staleUnitCfg, func(ctx context.Context, cfg node.Config) error {
			select {
			case gotCfgCh <- cfg:
			default:
			}
			<-ctx.Done()
			return nil
		})
		defer func() {
			cancel()
			<-done
		}()

		var gotCfg node.Config
		select {
		case gotCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("RunNode was not called")
		}
		if gotCfg.Server != "active-sub.relay:2222" || gotCfg.Shell != "zsh" || gotCfg.NoRelay || gotCfg.NoMDNS || gotCfg.DirectPort != 31234 {
			t.Fatalf("pre-DaemonManaged active prefs unexpected cfg: %+v", gotCfg)
		}
		dc := newDaemonClient(sockPath)
		if rep := fetchDaemonStatus(t, dc); rep.DaemonStatus.Relay != "active-sub.relay:2222" {
			t.Fatalf("/v1/status relay = %q, want active-sub.relay:2222", rep.DaemonStatus.Relay)
		}
	})

	t.Run("legacy_pre_unified_backfills_env_shell_and_keeps_runtime_direct_port", func(t *testing.T) {
		statusEnv(t)
		prefsFile := prefs.Path(env.DataDir())
		if err := os.MkdirAll(filepath.Dir(prefsFile), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(prefsFile, []byte(`{"ssh_config":true,"skill":true,"auto_update":true}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		gotCfgCh := make(chan node.Config, 1)
		_, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode:               daemonModeUnified,
			RelayOverride:      "legacy.relay:2222",
			RelaySet:           true,
			ShellOverride:      "fish",
			ShellSet:           false, // from TUNN_SHELL env var
			DirectPortOverride: 31234, // from TUNN_DIRECT_PORT env var
		}, func(ctx context.Context, cfg node.Config) error {
			select {
			case gotCfgCh <- cfg:
			default:
			}
			<-ctx.Done()
			return nil
		})

		var gotCfg node.Config
		select {
		case gotCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("RunNode was not called")
		}
		cancel()
		<-done

		if gotCfg.Server != "legacy.relay:2222" || gotCfg.Shell != "fish" || gotCfg.DirectPort != 31234 {
			t.Fatalf("legacy env backfill cfg = {Server:%q Shell:%q DirectPort:%d}, want legacy.relay:2222 / fish / 31234",
				gotCfg.Server, gotCfg.Shell, gotCfg.DirectPort)
		}
		saved, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatal(err)
		}
		if !saved.DaemonManaged || !saved.Node.Enabled || saved.Relay != "legacy.relay:2222" || saved.Node.Shell != "fish" {
			t.Fatalf("backfilled prefs = %+v, want DaemonManaged=true Node.Enabled=true Relay=legacy.relay:2222 Shell=fish", saved)
		}
		rawPrefs, err := os.ReadFile(prefsFile)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(rawPrefs), "direct_port") {
			t.Fatalf("backfill must not write direct_port to prefs.json:\n%s", string(rawPrefs))
		}
	})

	t.Run("authoritative_prefs_uses_runtime_direct_port_on_start_and_reload", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.DaemonManaged = true
		p.Relay = "prefs.relay:2222"
		p.Node.Enabled = true
		p.Node.Shell = "zsh"
		p.Node.PeerRelay = true
		p.Node.MDNS = false
		p.Device.Enabled = true // keep daemon alive across node stop/start too
		saveTestPrefs(t, p)

		gotCfgCh := make(chan node.Config, 4)
		_, sockPath, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode:               daemonModeUnified,
			RelayOverride:      "stale-unit.relay:2222",
			RelaySet:           true,
			ShellOverride:      "tmux",
			ShellSet:           true,
			PeerRelayOverride:  false,
			PeerRelaySet:       true,
			MDNSOverride:       true,
			MDNSSet:            true,
			DirectPortOverride: 41641, // e.g. from TUNN_DIRECT_PORT env var
		}, func(ctx context.Context, cfg node.Config) error {
			gotCfgCh <- cfg
			<-ctx.Done()
			return nil
		})
		defer func() {
			cancel()
			<-done
		}()

		// Initial start: runtime DirectPort applies while user prefs stay authoritative.
		var firstCfg node.Config
		select {
		case firstCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("initial RunNode was not called")
		}
		if firstCfg.DirectPort != 41641 {
			t.Fatalf("initial cfg.DirectPort = %d, want 41641", firstCfg.DirectPort)
		}
		if firstCfg.Server != "prefs.relay:2222" || firstCfg.Shell != "zsh" || firstCfg.NoRelay || !firstCfg.NoMDNS {
			t.Fatalf("initial cfg user prefs mismatch: %+v", firstCfg)
		}

		// Live reloadNode() (`applyOverrides == false`): must preserve DirectPort=41641
		// and pick up updated prefs.json fields.
		if _, err := prefs.Update(env.DataDir(), func(cur *prefs.Prefs) error {
			cur.Node.PeerRelay = false
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		dc := newDaemonClient(sockPath)
		if err := dc.nodeReload(context.Background()); err != nil {
			t.Fatalf("nodeReload: %v", err)
		}
		var reloadedCfg node.Config
		select {
		case reloadedCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("reloaded RunNode was not called")
		}
		if reloadedCfg.DirectPort != 41641 {
			t.Fatalf("reloaded cfg.DirectPort = %d, want 41641", reloadedCfg.DirectPort)
		}
		if !reloadedCfg.NoRelay || !reloadedCfg.NoMDNS || reloadedCfg.Server != "prefs.relay:2222" || reloadedCfg.Shell != "zsh" {
			t.Fatalf("reloaded cfg user prefs mismatch: %+v", reloadedCfg)
		}

		// Stop and restart via POST /v1/node/start (`applyOverrides == false`):
		// must still preserve DirectPort=41641.
		if _, err := dc.nodeStop(context.Background()); err != nil {
			t.Fatalf("nodeStop: %v", err)
		}
		if err := dc.nodeStart(context.Background()); err != nil {
			t.Fatalf("nodeStart: %v", err)
		}
		var restartedCfg node.Config
		select {
		case restartedCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("restarted RunNode was not called")
		}
		if restartedCfg.DirectPort != 41641 {
			t.Fatalf("restarted cfg.DirectPort = %d, want 41641", restartedCfg.DirectPort)
		}
	})

	t.Run("authoritative_prefs_ignores_legacy_direct_port_when_env_unset", func(t *testing.T) {
		statusEnv(t)
		prefsFile := prefs.Path(env.DataDir())
		if err := os.MkdirAll(filepath.Dir(prefsFile), 0o755); err != nil {
			t.Fatal(err)
		}
		legacyAuthoritative := `{
  "daemon_managed": true,
  "relay": "prefs.relay:2222",
  "node": {
    "enabled": true,
    "shell": "zsh",
    "peer_relay": true,
    "mdns": true,
    "direct_port": 41641
  }
}
`
		if err := os.WriteFile(prefsFile, []byte(legacyAuthoritative), 0o600); err != nil {
			t.Fatal(err)
		}

		gotCfgCh := make(chan node.Config, 1)
		_, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode:               daemonModeUnified,
			DirectPortOverride: 0, // TUNN_DIRECT_PORT unset
		}, func(ctx context.Context, cfg node.Config) error {
			select {
			case gotCfgCh <- cfg:
			default:
			}
			<-ctx.Done()
			return nil
		})
		defer func() {
			cancel()
			<-done
		}()

		var gotCfg node.Config
		select {
		case gotCfg = <-gotCfgCh:
		case <-time.After(3 * time.Second):
			t.Fatal("RunNode was not called")
		}
		if gotCfg.DirectPort != 0 {
			t.Fatalf("cfg.DirectPort = %d, want 0 (legacy prefs.json direct_port must be ignored)", gotCfg.DirectPort)
		}
		if gotCfg.Server != "prefs.relay:2222" || gotCfg.Shell != "zsh" || gotCfg.NoRelay || gotCfg.NoMDNS {
			t.Fatalf("cfg user prefs mismatch: %+v", gotCfg)
		}
	})

	t.Run("run_daemon_env_direct_port_applies_with_authoritative_prefs", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)
		t.Setenv("TUNN_DIRECT_PORT", "41641")

		p := prefs.Default()
		p.DaemonManaged = true
		p.Relay = "prefs.relay:2222"
		p.Node.Enabled = true
		p.Node.Shell = "zsh"
		p.Node.PeerRelay = false
		p.Node.MDNS = true
		saveTestPrefs(t, p)

		var gotCfg node.Config
		appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
			gotCfg = cfg
			return nil
		}

		var out, errb strings.Builder
		code := run([]string{"_daemon", "--no-panel", "--relay", "stale.relay:2222", "--shell", "tmux", "--peer-relay=true", "--mdns=false"}, &out, &errb)
		if code != 0 {
			t.Fatalf("run(_daemon) exit = %d, stderr = %q", code, errb.String())
		}
		if gotCfg.DirectPort != 41641 {
			t.Fatalf("cfg.DirectPort = %d, want 41641 (from TUNN_DIRECT_PORT env)", gotCfg.DirectPort)
		}
		if gotCfg.Server != "prefs.relay:2222" || gotCfg.Shell != "zsh" || !gotCfg.NoRelay || gotCfg.NoMDNS {
			t.Fatalf("authoritative prefs overridden by CLI flags: %+v", gotCfg)
		}
	})

	t.Run("foreground_node_keeps_cli_flag_precedence_over_daemon_managed_prefs", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		p := prefs.Default()
		p.DaemonManaged = true
		p.Relay = "saved.relay:2222"
		p.Node.Enabled = true
		p.Node.Shell = "tmux"
		p.Node.PeerRelay = false
		p.Node.MDNS = false
		saveTestPrefs(t, p)

		var gotCfg node.Config
		appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
			gotCfg = cfg
			return nil
		}

		var errb bytes.Buffer
		code := runUnifiedDaemon(context.Background(), daemonSupervisorConfig{
			Mode:               daemonModeForegroundNode,
			RelayOverride:      "cli.relay:2222",
			RelaySet:           true,
			ShellOverride:      "zsh",
			ShellSet:           true,
			PeerRelayOverride:  true,
			PeerRelaySet:       true,
			MDNSOverride:       true,
			MDNSSet:            true,
			DirectPortOverride: 42000,
			NoPanel:            true,
			SkipLogFile:        true,
		}, &errb)
		if code != 0 {
			t.Fatalf("foreground node exit = %d, stderr = %q", code, errb.String())
		}
		if gotCfg.Server != "cli.relay:2222" || gotCfg.Shell != "zsh" || gotCfg.NoRelay || gotCfg.NoMDNS || gotCfg.DirectPort != 42000 {
			t.Fatalf("foreground node cfg = %+v, want CLI overrides to win over prefs", gotCfg)
		}
	})

	t.Run("foreground_device_keeps_cli_relay_precedence_over_daemon_managed_prefs", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)

		p := prefs.Default()
		p.DaemonManaged = true
		p.Relay = "saved.relay:2222"
		p.Device.Enabled = true
		saveTestPrefs(t, p)

		sigRelayCh := make(chan string, 1)
		readyCh := make(chan string, 1)
		ctx, cancel := context.WithCancel(context.Background())
		doneCh := make(chan int, 1)
		go func() {
			doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
				Mode:            daemonModeForegroundDevice,
				PanelListenAddr: "127.0.0.1:0",
				RelayOverride:   "cli-dev.relay:2222",
				RelaySet:        true,
				SkipLogFile:     true,
				Deps: daemonDeps{
					ExitListenAddr: func(int) string { return "127.0.0.1:0" },
					FetchRoomInfo:  func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
					RestorePAC:     func(string) ([]string, []string, error) { return nil, nil, nil },
					RunSignal: func(sctx context.Context, cfg cli.SignalProxyConfig) error {
						select {
						case sigRelayCh <- cfg.Relay:
						default:
						}
						<-sctx.Done()
						return sctx.Err()
					},
				},
				OnReady: func(bound, _ string) { readyCh <- bound },
			}, io.Discard)
		}()

		var panelAddr string
		select {
		case panelAddr = <-readyCh:
		case <-time.After(5 * time.Second):
			cancel()
			t.Fatal("foreground device did not become ready")
		}
		defer func() {
			cancel()
			<-doneCh
		}()

		resp, err := http.Get("http://" + panelAddr + "/v1/status")
		if err != nil {
			t.Fatalf("GET /v1/status: %v", err)
		}
		var rep statusReport
		err = json.NewDecoder(resp.Body).Decode(&rep)
		resp.Body.Close()
		if err != nil {
			t.Fatalf("decode /v1/status: %v", err)
		}
		if rep.DaemonStatus.Relay != "cli-dev.relay:2222" || rep.Device.Relay != "cli-dev.relay:2222" {
			t.Fatalf("foreground device relays = (status=%q device=%q), want cli-dev.relay:2222", rep.DaemonStatus.Relay, rep.Device.Relay)
		}
		select {
		case gotSigRelay := <-sigRelayCh:
			if gotSigRelay != "cli-dev.relay:2222" {
				t.Fatalf("foreground device signal relay = %q, want cli-dev.relay:2222", gotSigRelay)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("foreground device signal proxy did not start")
		}
	})
}

// TestUnifiedDaemonLiveRelayChangePropagatesAcrossSubsystems verifies that on
// a running unified daemon launched with stale RelaySet=true / RelayOverride,
// updating prefs.Relay immediately switches effectiveRelay() across /v1/status,
// roomCache, /v1/ping, Expose, SignalMux (via /v1/node/reload), and an
// already-running Device (via /v1/device/start, without calling RestorePAC).
func TestUnifiedDaemonLiveRelayChangePropagatesAcrossSubsystems(t *testing.T) {
	statusEnv(t)

	p := prefs.Default()
	p.DaemonManaged = true
	p.Relay = "old.relay:2222"
	p.Node.Enabled = true
	p.Device.Enabled = true
	p.Web.Enabled = true
	saveTestPrefs(t, p)

	var (
		nodeRelaysCh   = make(chan string, 8)
		sigRelaysCh    = make(chan string, 16)
		exposeRelaysCh = make(chan string, 8)
		pingRelaysCh   = make(chan string, 8)
		dialerRelaysCh = make(chan string, 8)
		exitRelaysCh   = make(chan string, 8)

		roomMu       sync.Mutex
		roomRelays   []string
		restoreCalls atomic.Int32
	)

	_, sockPath, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		Mode:          daemonModeUnified,
		RelayOverride: "old.relay:2222",
		RelaySet:      true,
		Deps: daemonDeps{
			FetchRoomInfo: func(_ context.Context, relay string) (roomInfo, error) {
				roomMu.Lock()
				roomRelays = append(roomRelays, relay)
				roomMu.Unlock()
				return roomInfo{Roles: &roomRoles{Node: true, Device: true}}, nil
			},
			RunSignal: func(ctx context.Context, cfg cli.SignalProxyConfig) error {
				select {
				case sigRelaysCh <- cfg.Relay:
				default:
				}
				<-ctx.Done()
				return ctx.Err()
			},
			PingRun: func(_ context.Context, relay, target string, _ io.Writer) (ping.PingResult, error) {
				select {
				case pingRelaysCh <- relay:
				default:
				}
				return ping.PingResult{Target: target, Verdict: "direct-wan"}, nil
			},
			NodeDialer: func(relay string, _ io.Writer, _ func(netip.Addr)) exitdial.NodeDialer {
				select {
				case dialerRelaysCh <- relay:
				default:
				}
				return failingTestNodeDialer(relay, io.Discard, nil)
			},
			ExitDial: func(relay string, _ io.Writer) exit.DialFunc {
				select {
				case exitRelaysCh <- relay:
				default:
				}
				return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
					return exit.DialResult{}, errors.New("unused")
				}
			},
			ExposeStart: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
				select {
				case exposeRelaysCh <- spec.Relay:
				default:
				}
				proc := newFakeExposeProc()
				go func() {
					proc.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  https://%s-room.expose.example.com\n", spec.Rule.Name))
					<-ctx.Done()
					proc.finish(ctx.Err())
				}()
				return proc, nil
			},
			ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
			RestorePAC: func(string) ([]string, []string, error) {
				restoreCalls.Add(1)
				return nil, nil, nil
			},
		},
	}, func(ctx context.Context, cfg node.Config) error {
		select {
		case nodeRelaysCh <- cfg.Server:
		default:
		}
		<-ctx.Done()
		return nil
	})
	defer func() {
		cancel()
		<-done
	}()

	waitRelay := func(t *testing.T, ch <-chan string, want, label string) {
		t.Helper()
		deadline := time.After(4 * time.Second)
		for {
			select {
			case got := <-ch:
				if got == want {
					return
				}
			case <-deadline:
				t.Fatalf("timed out waiting for %s relay %q", label, want)
			}
		}
	}

	// Confirm initial boot wired everything to old.relay:2222.
	waitRelay(t, nodeRelaysCh, "old.relay:2222", "initial node")
	waitRelay(t, sigRelaysCh, "old.relay:2222", "initial signal")
	waitRelay(t, dialerRelaysCh, "old.relay:2222", "initial device dialer")
	waitRelay(t, exitRelaysCh, "old.relay:2222", "initial device exit")

	dc := newDaemonClient(sockPath)
	rep := fetchDaemonStatus(t, dc)
	if rep.DaemonStatus.Relay != "old.relay:2222" || rep.Device.Relay != "old.relay:2222" {
		t.Fatalf("initial status relays = (status=%q device=%q), want old.relay:2222", rep.DaemonStatus.Relay, rep.Device.Relay)
	}

	// Mutate prefs.Relay to new.relay:2222 on the live daemon.
	if _, err := prefs.Update(env.DataDir(), func(cur *prefs.Prefs) error {
		cur.Relay = "new.relay:2222"
		return nil
	}); err != nil {
		t.Fatalf("prefs.Update: %v", err)
	}

	// 1. /v1/status immediately reports new.relay:2222 and triggers roomCache fetch on new.relay:2222.
	rep = fetchDaemonStatus(t, dc)
	if rep.DaemonStatus.Relay != "new.relay:2222" {
		t.Fatalf("/v1/status relay after prefs update = %q, want new.relay:2222", rep.DaemonStatus.Relay)
	}
	waitFor(t, func() bool {
		roomMu.Lock()
		defer roomMu.Unlock()
		for _, r := range roomRelays {
			if r == "new.relay:2222" {
				return true
			}
		}
		return false
	})

	// 2. /v1/ping uses new.relay:2222 immediately.
	if code, body := postDaemonSocket(t, dc, "/v1/ping", `{"target":"peer-a"}`); code != http.StatusOK {
		t.Fatalf("POST /v1/ping status = %d, body = %s", code, body)
	}
	waitRelay(t, pingRelaysCh, "new.relay:2222", "ping")

	// 3. /v1/expose/add uses new.relay:2222 immediately.
	if code, body := postDaemonSocket(t, dc, "/v1/expose/add", `{"name":"app","target":"3000","wait_ms":2000}`); code != http.StatusOK {
		t.Fatalf("POST /v1/expose/add status = %d, body = %s", code, body)
	}
	waitRelay(t, exposeRelaysCh, "new.relay:2222", "expose")

	// 4. /v1/node/reload restarts Node AND moves already-running SignalMux to new.relay:2222.
	if err := dc.nodeReload(context.Background()); err != nil {
		t.Fatalf("nodeReload: %v", err)
	}
	waitRelay(t, nodeRelaysCh, "new.relay:2222", "reloaded node")
	waitRelay(t, sigRelaysCh, "new.relay:2222", "reloaded signal")

	// 5. /v1/device/start restarts already-running Device in-place on new.relay:2222 without RestorePAC.
	startResp, err := dc.deviceStart(context.Background())
	if err != nil {
		t.Fatalf("deviceStart on relay change: %v", err)
	}
	if !startResp.Running || startResp.ExitListen == "" {
		t.Fatalf("deviceStart resp = %+v, want Running=true and ExitListen", startResp)
	}
	waitRelay(t, dialerRelaysCh, "new.relay:2222", "restarted device dialer")
	waitRelay(t, exitRelaysCh, "new.relay:2222", "restarted device exit")

	rep = fetchDaemonStatus(t, dc)
	if rep.Device.Relay != "new.relay:2222" {
		t.Fatalf("/v1/status device.relay after deviceStart = %q, want new.relay:2222", rep.Device.Relay)
	}
	if got := restoreCalls.Load(); got != 0 {
		t.Fatalf("RestorePAC called %d times during in-place Device relay switch, want 0", got)
	}
}

// TestUpAndExposeMatchedPreparePrefsSetsDaemonManaged verifies that updating
// --relay or --port against an already-running daemon via `tunn up` or
// `tunn expose` sets DaemonManaged=true in prefs.json so effectiveRelay()
// immediately treats prefs.json as authoritative.
func TestUpAndExposeMatchedPreparePrefsSetsDaemonManaged(t *testing.T) {
	t.Run("up_matched_relay_sets_daemon_managed", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.DaemonManaged = false
		p.Node.Enabled = true
		saveTestPrefs(t, p)

		_, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode:          daemonModeUnified,
			RelayOverride: "old.relay:2222",
			RelaySet:      true,
		}, nil)
		defer func() {
			cancel()
			<-done
		}()

		appDeps.IsHeadless = func() bool { return true }
		var out, errb strings.Builder
		if code := runUp([]string{"--relay", "new-up.relay:2222", "--no-open"}, &out, &errb); code != 0 {
			t.Fatalf("runUp exit = %d, stderr = %q", code, errb.String())
		}

		saved, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatal(err)
		}
		if !saved.DaemonManaged || saved.Relay != "new-up.relay:2222" || !saved.Device.Enabled {
			t.Fatalf("after runUp --relay prefs = %+v, want DaemonManaged=true Relay=new-up.relay:2222 Device.Enabled=true", saved)
		}
		dc := newDaemonClient(daemonSockPath())
		rep := fetchDaemonStatus(t, dc)
		if rep.DaemonStatus.Relay != "new-up.relay:2222" || rep.Device.Relay != "new-up.relay:2222" {
			t.Fatalf("after runUp --relay status relays = (status=%q device=%q), want new-up.relay:2222", rep.DaemonStatus.Relay, rep.Device.Relay)
		}
	})

	t.Run("up_matched_relay_restarts_running_device_and_signal_without_restore_pac", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.DaemonManaged = true
		p.Relay = "old-dev.relay:2222"
		p.Node.Enabled = false
		p.Device.Enabled = true
		p.Web.Enabled = true
		saveTestPrefs(t, p)

		sigRelaysCh := make(chan string, 8)
		var restoreCalls atomic.Int32
		_, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode:          daemonModeUnified,
			RelayOverride: "old-dev.relay:2222",
			RelaySet:      true,
			Deps: daemonDeps{
				RunSignal: func(ctx context.Context, cfg cli.SignalProxyConfig) error {
					select {
					case sigRelaysCh <- cfg.Relay:
					default:
					}
					<-ctx.Done()
					return ctx.Err()
				},
				RestorePAC: func(string) ([]string, []string, error) {
					restoreCalls.Add(1)
					return nil, nil, nil
				},
			},
		}, nil)
		defer func() {
			cancel()
			<-done
		}()

		select {
		case got := <-sigRelaysCh:
			if got != "old-dev.relay:2222" {
				t.Fatalf("initial signal relay = %q, want old-dev.relay:2222", got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("initial signal did not start")
		}

		appDeps.IsHeadless = func() bool { return true }
		var out, errb strings.Builder
		if code := runUp([]string{"--relay", "new-dev.relay:2222", "--no-open"}, &out, &errb); code != 0 {
			t.Fatalf("runUp exit = %d, stderr = %q", code, errb.String())
		}

		deadline := time.After(4 * time.Second)
		for {
			select {
			case got := <-sigRelaysCh:
				if got == "new-dev.relay:2222" {
					goto switched
				}
			case <-deadline:
				t.Fatal("timed out waiting for SignalMux to switch to new-dev.relay:2222")
			}
		}
	switched:
		dc := newDaemonClient(daemonSockPath())
		rep := fetchDaemonStatus(t, dc)
		if rep.DaemonStatus.Relay != "new-dev.relay:2222" || rep.Device.Relay != "new-dev.relay:2222" {
			t.Fatalf("after runUp --relay status relays = (status=%q device=%q), want new-dev.relay:2222", rep.DaemonStatus.Relay, rep.Device.Relay)
		}
		if got := restoreCalls.Load(); got != 0 {
			t.Fatalf("RestorePAC called %d times during live relay switch, want 0", got)
		}
	})

	t.Run("expose_matched_relay_sets_daemon_managed", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.DaemonManaged = false
		p.Node.Enabled = true
		saveTestPrefs(t, p)

		gotRelayCh := make(chan string, 4)
		_, _, cancel, done := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			Mode:          daemonModeUnified,
			RelayOverride: "old.relay:2222",
			RelaySet:      true,
			Deps: daemonDeps{
				ExposeStart: func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
					select {
					case gotRelayCh <- spec.Relay:
					default:
					}
					proc := newFakeExposeProc()
					go func() {
						proc.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  https://%s-room.expose.example.com\n", spec.Rule.Name))
						<-ctx.Done()
						proc.finish(ctx.Err())
					}()
					return proc, nil
				},
				ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
			},
		}, nil)
		defer func() {
			cancel()
			<-done
		}()

		var out, errb strings.Builder
		if code := runExposeAdd([]string{"3000", "--name", "web", "--relay", "new-exp.relay:2222"}, &out, &errb); code != 0 {
			t.Fatalf("runExposeAdd exit = %d, stderr = %q", code, errb.String())
		}

		saved, err := prefs.Load(env.DataDir())
		if err != nil {
			t.Fatal(err)
		}
		if !saved.DaemonManaged || saved.Relay != "new-exp.relay:2222" {
			t.Fatalf("after runExposeAdd --relay prefs = %+v, want DaemonManaged=true Relay=new-exp.relay:2222", saved)
		}
		select {
		case gotRelay := <-gotRelayCh:
			if gotRelay != "new-exp.relay:2222" {
				t.Fatalf("expose worker relay = %q, want new-exp.relay:2222", gotRelay)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("expose worker did not start")
		}
	})
}

// TestEnsureDaemonSetsEnsureRunningWhenStopped verifies that ensureDaemon sets
// cfg.EnsureRunning=true (and leaves cfg.ForceRestart=false) whenever
// daemon.sock does not answer, so InstallDaemon starts a stopped daemon even
// when its OS service unit file is unchanged on disk.
func TestEnsureDaemonSetsEnsureRunningWhenStopped(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	binPath := filepath.Join(t.TempDir(), "tunn")
	if err := os.WriteFile(binPath, []byte("daemon-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	var gotCfg node.Config
	var gotBin string
	installCalls := 0
	appDeps.InstallDaemon = func(cfg node.Config, bin string) (node.InstallResult, error) {
		installCalls++
		gotCfg = cfg
		gotBin = bin
		return node.InstallResult{Path: "/tmp/tunn.service"}, nil
	}

	cfg := statusConfig()
	cfg.Log = io.Discard
	res, already, err := ensureDaemon(cfg, binPath)
	if err != nil {
		t.Fatalf("ensureDaemon: %v", err)
	}
	if already {
		t.Fatal("alreadyRunning = true, want false when daemon.sock is not answering")
	}
	if installCalls != 1 || !gotCfg.EnsureRunning || gotCfg.ForceRestart || gotBin != binPath || res.Path != "/tmp/tunn.service" {
		t.Fatalf("InstallDaemon = (calls=%d EnsureRunning=%v ForceRestart=%v bin=%q res=%+v), want (1, true, false, %q, /tmp/tunn.service)",
			installCalls, gotCfg.EnsureRunning, gotCfg.ForceRestart, gotBin, res, binPath)
	}
}
