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
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/device/cli"
	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/env"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sysproxy"
	"tunn.sh/internal/testport"
	"tunn.sh/internal/usersvc"
)

// freeTestPanelPort returns an unused loopback TCP port in 1..65534 (with
// port+1 also verified free) outside the OS ephemeral range so tests never
// collide with 127.0.0.1:22879 or parallel tests on the host.
func freeTestPanelPort(t *testing.T) int {
	t.Helper()
	return testport.FreeTCPPortPair(t)
}

// occupyTestPanelPort holds a loopback TCP listener open for the duration of
// the test and returns its port (guaranteed in 1..65534).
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
	origRunNode := appDeps.Daemon.RunNode
	t.Cleanup(func() { appDeps.Daemon.RunNode = origRunNode })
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

	type readyInfo struct {
		panel string
		sock  string
	}
	canRetryPort := !supCfg.PanelPortSet && supCfg.PanelListenAddr == ""
	maxAttempts := 1
	if canRetryPort {
		maxAttempts = 5
	}
	var lastErr string
	for range maxAttempts {
		appDeps.DefaultPort = freeTestPanelPort(t)
		cfg := supCfg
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
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var nodeShells []string
	var nodeStarts atomic.Int32
	nodeStartedCh := make(chan string, 4)

	withAppDeps(t)
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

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
	raw, ok := dc.fetchStatus()
	if !ok {
		t.Fatal("daemon.sock GET /v1/status failed")
	}
	var rep statusReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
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
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}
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
	raw, ok = dc.fetchStatus()
	if !ok {
		t.Fatal("fetchStatus after node reload failed")
	}
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
	if !rep.Device.Running || rep.Device.Exit == nil || rep.Device.Exit.Listen != startResp.ExitListen {
		t.Fatalf("device disturbed by node reload: %+v (want exit listen %s)", rep.Device, startResp.ExitListen)
	}

	// 4. Hot-stop Node while Device stays running.
	if err := dc.nodeStop(context.Background()); err != nil {
		t.Fatalf("POST /v1/node/stop: %v", err)
	}
	raw, _ = dc.fetchStatus()
	_ = json.Unmarshal(raw, &rep)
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
	if stopResp.Running || len(stopResp.Restored) != 1 || stopResp.Restored[0] != "Wi-Fi" {
		t.Fatalf("deviceStop resp = %+v, want Running=false Restored=[Wi-Fi]", stopResp)
	}
}

// TestUnifiedDaemonSocketPermsNoPanelAndTCPShutdown403 verifies:
//   - daemon.sock is mode 0600
//   - POST /v1/daemon/shutdown is rejected with 403 over TCP 22879
//   - POST /v1/daemon/shutdown succeeds over daemon.sock
//   - --no-panel disables TCP while keeping daemon.sock and `tunn status --json` working
func TestUnifiedDaemonSocketPermsNoPanelAndTCPShutdown403(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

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
	withAppDeps(t)
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = true
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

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
	withAppDeps(t)
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = true
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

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
	origConnectGOOS := appDeps.GOOS
	t.Cleanup(func() { appDeps.GOOS = origConnectGOOS })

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
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nil)
	dc := newDaemonClient(sockPath)
	resp, err := dc.httpClient(5*time.Second).Post("http://daemon/v1/device/start", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /v1/device/start: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "--session") {
		t.Fatalf("POST /v1/device/start = %d %q, want 409 with --session hint", resp.StatusCode, string(body))
	}
}

// TestUnifiedDaemonNoPanelRejectsDeviceStart verifies that POST /v1/device/start
// returns 409 Conflict when the daemon was started with --no-panel.
func TestUnifiedDaemonNoPanelRejectsDeviceStart(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{NoPanel: true}, nil)
	dc := newDaemonClient(sockPath)
	resp, err := dc.httpClient(5*time.Second).Post("http://daemon/v1/device/start", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /v1/device/start: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "--no-panel") {
		t.Fatalf("POST /v1/device/start under --no-panel = %d %q, want 409 with --no-panel", resp.StatusCode, string(body))
	}
}

// TestUnifiedDaemonConcurrentPingRace exercises concurrent POST /v1/ping calls
// against the unified daemon under -race to verify pingRT.relay synchronization.
func TestUnifiedDaemonConcurrentPingRace(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}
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

	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 5 {
				_, _ = dc.deviceStart(context.Background())
				_, _ = dc.deviceStop(context.Background())
			}
		}()
	}
	// Cancel mid-flight while toggles are racing.
	time.Sleep(30 * time.Millisecond)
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
	origConnectGOOS := appDeps.GOOS
	origInstall := appDeps.InstallDaemon
	t.Cleanup(func() {
		appDeps.GOOS = origConnectGOOS
		appDeps.InstallDaemon = origInstall
	})

	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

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
	withAppDeps(t)
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = false
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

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
	raw, ok := dc.fetchStatus()
	if !ok {
		t.Fatal("fetchStatus after TCP 403s failed")
	}
	var rep statusReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatal(err)
	}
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
	if err := dc.nodeStop(context.Background()); err != nil {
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
	withAppDeps(t)
	appDeps.Daemon.RestorePAC = func(string) ([]string, []string, error) { return nil, nil, nil }
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

	p := prefs.Default()
	p.Node.Enabled = false
	p.Device.Enabled = true
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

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
	withAppDeps(t)
	appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
		<-ctx.Done()
		return ctx.Err()
	}

	occupiedPort := occupyTestPanelPort(t)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Device.Enabled = false
	p.PanelPort = occupiedPort
	if err := prefs.Save(env.DataDir(), p); err != nil {
		t.Fatal(err)
	}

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
	raw, ok := dc.fetchStatus()
	if !ok {
		t.Fatal("GET /v1/status over daemon.sock failed")
	}
	var rep statusReport
	if err := json.Unmarshal(raw, &rep); err != nil {
		t.Fatalf("unmarshal status: %v", err)
	}
	if !rep.Running || !rep.NodeEnabled || rep.DeviceEnabled || rep.PanelPort != 0 {
		t.Fatalf("status = (Running=%v NodeEnabled=%v DeviceEnabled=%v PanelPort=%d), want true/true/false/0",
			rep.Running, rep.NodeEnabled, rep.DeviceEnabled, rep.PanelPort)
	}

	resp, err := dc.httpClient(5*time.Second).Post("http://daemon/v1/device/start", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /v1/device/start: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusConflict || !strings.Contains(string(body), "--port") {
		t.Fatalf("POST /v1/device/start = %d %q, want 409 mentioning --port", resp.StatusCode, string(body))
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
			origRunNode := appDeps.Daemon.RunNode
			t.Cleanup(func() { appDeps.Daemon.RunNode = origRunNode })
			appDeps.Daemon.RunNode = func(ctx context.Context, _ node.Config) error {
				<-ctx.Done()
				return nil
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
			if err := prefs.Save(env.DataDir(), p); err != nil {
				t.Fatal(err)
			}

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
		appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
			<-ctx.Done()
			return ctx.Err()
		}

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

		deadline := time.Now().Add(3 * time.Second)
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
			if time.Now().After(deadline) {
				t.Fatal("GET /v1/status never exposed cached room_roles")
			}
			time.Sleep(20 * time.Millisecond)
		}
	})

	t.Run("omitted_when_fetch_fails", func(t *testing.T) {
		statusEnv(t)
		withAppDeps(t)
		appDeps.Daemon.RunSignal = func(ctx context.Context, _ cli.SignalProxyConfig) error {
			<-ctx.Done()
			return ctx.Err()
		}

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
	if err := prefs.Save(env.DataDir(), prefs.Prefs{
		Relay:  "tunn.sh",
		Node:   prefs.NodePrefs{Enabled: true},
		Device: prefs.DevicePrefs{Enabled: true},
		Web:    prefs.WebPrefs{Enabled: false},
	}); err != nil {
		t.Fatal(err)
	}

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
	origTimeout := nodeStopTimeout
	nodeStopTimeout = 40 * time.Millisecond
	t.Cleanup(func() { nodeStopTimeout = origTimeout })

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

	panelAddr, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{}, nodeFn)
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

	sResp, err := http.Get("http://" + panelAddr + "/v1/status")
	if err != nil {
		t.Fatalf("GET /v1/status: %v", err)
	}
	var rep statusReport
	if err := json.NewDecoder(sResp.Body).Decode(&rep); err != nil {
		sResp.Body.Close()
		t.Fatalf("decode status: %v", err)
	}
	sResp.Body.Close()
	if !rep.NodeEnabled || !rep.Running {
		t.Fatalf("after old goroutine exit: NodeEnabled=%v Running=%v, want true/true", rep.NodeEnabled, rep.Running)
	}
}

// TestUnifiedDaemonNodeConfigFlagsAndBusyCheck verifies buildNodeConfig wires
// supervisor flags (--port, --no-panel, --log) into ExtraDaemonArgs and sets
// BusyCheck to reflect active Device traffic.
func TestUnifiedDaemonNodeConfigFlagsAndBusyCheck(t *testing.T) {
	statusEnv(t)
	var gotCfg atomic.Pointer[node.Config]
	started := make(chan struct{}, 1)

	customLog := filepath.Join(t.TempDir(), "custom-daemon.log")
	port := freeTestPanelPort(t)
	_, _, _, _ = startTestUnifiedDaemon(t, daemonSupervisorConfig{
		PanelPortOverride: port,
		PanelPortSet:      true,
		NoPanel:           true,
		LogPath:           customLog,
	}, func(ctx context.Context, cfg node.Config) error {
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
	wantExtra := []string{"--port", fmt.Sprintf("%d", port), "--no-panel", "--log", customLog}
	if !reflect.DeepEqual(cfg.ExtraDaemonArgs, wantExtra) {
		t.Fatalf("ExtraDaemonArgs = %v, want %v", cfg.ExtraDaemonArgs, wantExtra)
	}
	if cfg.BusyCheck == nil {
		t.Fatal("BusyCheck is nil, want wired supervisor check")
	}
	if cfg.BusyCheck() {
		t.Fatal("BusyCheck() = true when Device is stopped, want false")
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
	if err := prefs.Save(env.DataDir(), prefs.Prefs{
		Relay:  "relay-a.example",
		Node:   prefs.NodePrefs{Enabled: true},
		Device: prefs.DevicePrefs{Enabled: false},
	}); err != nil {
		t.Fatal(err)
	}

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
	deadline := time.Now().Add(3 * time.Second)
	for {
		resp, err := http.Get("http://" + panelAddr + "/v1/status")
		if err != nil {
			t.Fatalf("GET /v1/status: %v", err)
		}
		var rep statusReport
		_ = json.NewDecoder(resp.Body).Decode(&rep)
		resp.Body.Close()
		if rep.RoomRoles != nil {
			if rep.RoomRoles.Device || !rep.RoomRoles.Node {
				t.Fatalf("RoomRoles = %+v, want {Device:false Node:true}", *rep.RoomRoles)
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("/v1/status never exposed room_roles")
		}
		time.Sleep(15 * time.Millisecond)
	}

	// GET /v1/exit with Device stopped must return cached peer nodes (excluding
	// local node) WITHOUT triggering a second ssh info poll.
	eResp, err := http.Get("http://" + panelAddr + "/v1/exit")
	if err != nil {
		t.Fatalf("GET /v1/exit: %v", err)
	}
	var ex exitStatus
	if err := json.NewDecoder(eResp.Body).Decode(&ex); err != nil {
		eResp.Body.Close()
		t.Fatalf("decode /v1/exit: %v", err)
	}
	eResp.Body.Close()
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
	if err := prefs.Save(env.DataDir(), prefs.Prefs{
		Relay:  "relay-b.example",
		Node:   prefs.NodePrefs{Enabled: true},
		Device: prefs.DevicePrefs{Enabled: false},
	}); err != nil {
		t.Fatal(err)
	}

	eResp2, err := http.Get("http://" + panelAddr + "/v1/exit")
	if err != nil {
		t.Fatalf("GET /v1/exit after relay change: %v", err)
	}
	var ex2 exitStatus
	if err := json.NewDecoder(eResp2.Body).Decode(&ex2); err != nil {
		eResp2.Body.Close()
		t.Fatalf("decode /v1/exit after relay change: %v", err)
	}
	eResp2.Body.Close()
	if len(ex2.Nodes) != 1 || ex2.Nodes[0].Name != "beta-box" {
		t.Fatalf("after relay change /v1/exit nodes = %+v, want [beta-box]", ex2.Nodes)
	}
	if got := fetchCalls.Load(); got != 2 {
		t.Fatalf("fetchCalls = %d after relay change, want 2", got)
	}
}

func TestParseRoomInfoFailOpenRolesWithNodes(t *testing.T) {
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
