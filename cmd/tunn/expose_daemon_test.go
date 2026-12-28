//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/env"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

func fakeDaemonExposeStarter(urlFmt string) exposeStarter {
	return func(ctx context.Context, spec exposeRunSpec) (exposeProcess, error) {
		p := newFakeExposeProc()
		go func() {
			p.writeStdout(fmt.Sprintf("tunn.sh expose active:\n  "+urlFmt+"\nPress Ctrl-C to stop.\n", spec.Rule.Name))
			<-ctx.Done()
			p.finish(ctx.Err())
		}()
		return p, nil
	}
}

// TestExposeOnlyDaemonDoesNotForceEnableNode verifies the startup invariant:
// booting the unified daemon with persisted Expose rules (and Node & Device
// disabled) starts Expose ONLY and does NOT force-enable Node.
func TestExposeOnlyDaemonDoesNotForceEnableNode(t *testing.T) {
	statusEnv(t)
	dataDir := env.DataDir()

	if err := prefs.Save(dataDir, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: false, PeerRelay: true, MDNS: true},
		Device:    prefs.DevicePrefs{Enabled: false},
		Expose: []prefs.ExposeRule{
			{Name: "web", Target: "3000", PreserveHost: true, Auth: "dev:s3cr3t-pass"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var nodeStarts atomic.Int32
	panelAddr, sockPath, _, _ := startTestUnifiedDaemon(
		t,
		daemonSupervisorConfig{
			Mode:            daemonModeUnified,
			PanelListenAddr: "127.0.0.1:0",
			SkipLogFile:     true,
			Deps: daemonDeps{
				ExposeStart:  fakeDaemonExposeStarter("https://%s-room.expose.example.com"),
				ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
			},
		},
		func(ctx context.Context, cfg node.Config) error {
			nodeStarts.Add(1)
			<-ctx.Done()
			return nil
		},
	)

	dc := newDaemonClient(sockPath)
	// Wait until the persisted expose rule reaches connected.
	deadline := time.Now().Add(3 * time.Second)
	var list exposeListResp
	for time.Now().Before(deadline) {
		var err error
		list, err = dc.exposeList(context.Background())
		if err == nil && len(list.Rules) == 1 && list.Rules[0].State == exposeStateConnected {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if len(list.Rules) != 1 || list.Rules[0].State != exposeStateConnected {
		t.Fatalf("GET /v1/expose = %+v, want 1 connected rule", list)
	}
	if list.Rules[0].URL != "https://web-room.expose.example.com" {
		t.Fatalf("rule URL = %q, want https://web-room.expose.example.com", list.Rules[0].URL)
	}
	if !list.Rules[0].HasAuth {
		t.Fatalf("expected has_auth=true, got %+v", list.Rules[0])
	}

	// Node must NEVER have been started.
	if n := nodeStarts.Load(); n != 0 {
		t.Fatalf("node started %d times on expose-only boot, want 0", n)
	}

	// Verify GET /v1/expose raw JSON NEVER leaks plaintext auth password.
	resp, err := http.Get("http://" + panelAddr + "/v1/expose")
	if err != nil {
		t.Fatalf("GET http://%s/v1/expose: %v", panelAddr, err)
	}
	rawBody, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/expose status = %d, want 200 (body=%s)", resp.StatusCode, rawBody)
	}
	if strings.Contains(string(rawBody), "s3cr3t-pass") {
		t.Fatalf("GET /v1/expose leaked plaintext auth password: %s", rawBody)
	}
	if !strings.Contains(string(rawBody), `"has_auth":true`) {
		t.Fatalf("GET /v1/expose missing has_auth:true: %s", rawBody)
	}

	// Mutations over TCP panel MUST be forbidden (403); daemon.sock only.
	for _, path := range []string{"/v1/expose/add", "/v1/expose/remove"} {
		preq, _ := http.NewRequest(http.MethodPost, "http://"+panelAddr+path, bytes.NewBufferString(`{"target":"3000"}`))
		preq.Header.Set("Content-Type", "application/json")
		presp, err := http.DefaultClient.Do(preq)
		if err != nil {
			t.Fatalf("POST %s over TCP: %v", path, err)
		}
		_ = presp.Body.Close()
		if presp.StatusCode != http.StatusForbidden {
			t.Fatalf("POST %s over TCP status = %d, want 403", path, presp.StatusCode)
		}
	}

	// `tunn status` exits 0 when Expose is live even with Node & Device stopped.
	var statusOut, statusErr strings.Builder
	if code := statusCmd(nil, &statusOut, &statusErr); code != 0 {
		t.Fatalf("tunn status exit = %d, want 0 (out=%q err=%q)", code, statusOut.String(), statusErr.String())
	}
	if !strings.Contains(statusOut.String(), "tunn expose: 1 route(s)") || !strings.Contains(statusOut.String(), "https://web-room.expose.example.com") {
		t.Fatalf("tunn status output missing expose summary:\n%s", statusOut.String())
	}

	// `GET /v1/logs?source=expose` contains [expose] logs and never leaks password.
	var logOut strings.Builder
	if err := dc.fetchLogs(context.Background(), 50, false, logSourceExpose, &logOut); err != nil {
		t.Fatalf("fetchLogs(expose): %v", err)
	}
	if !strings.Contains(logOut.String(), "[expose]") {
		t.Fatalf("expose logs missing [expose] tag:\n%s", logOut.String())
	}
	if strings.Contains(logOut.String(), "s3cr3t-pass") {
		t.Fatalf("expose logs leaked plaintext password:\n%s", logOut.String())
	}
}

// TestDisconnectAndDownKeepDaemonRunningForExpose verifies that `tunn disconnect`
// and `tunn down` keep the unified daemon running while Expose routes remain
// active, and that removing the last Expose route shuts the daemon down once
// Node and Device are both disabled.
func TestDisconnectAndDownKeepDaemonRunningForExpose(t *testing.T) {
	statusEnv(t)
	dataDir := env.DataDir()

	// Start with Node, Device, and one Expose route all enabled.
	if err := prefs.Save(dataDir, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		Device:    prefs.DevicePrefs{Enabled: true},
		Expose: []prefs.ExposeRule{
			{Name: "api", Target: "8080"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	_, sockPath, _, daemonDone := startTestUnifiedDaemon(
		t,
		daemonSupervisorConfig{
			Mode:            daemonModeUnified,
			PanelListenAddr: "127.0.0.1:0",
			SkipLogFile:     true,
			Deps: daemonDeps{
				ExposeStart:  fakeDaemonExposeStarter("https://%s-room.expose.example.com"),
				ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
			},
		},
		nil,
	)

	// Isolate XDG_RUNTIME_DIR so node.Disconnect never talks to a host systemd bus.
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())

	dc := newDaemonClient(sockPath)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if l, err := dc.exposeList(context.Background()); err == nil && len(l.Rules) == 1 && l.Rules[0].State == exposeStateConnected {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	// 0. Daemon control socket rejects empty name on add/remove, and CLI rejects missing --name.
	if _, err := dc.exposeAdd(context.Background(), exposeAddReq{Name: "", Target: "3000"}); err == nil {
		t.Fatal("daemon exposeAdd with empty name succeeded, want error")
	}
	if _, err := dc.exposeRemove(context.Background(), exposeRemoveReq{Name: "", All: false}); err == nil {
		t.Fatal("daemon exposeRemove with empty name (all=false) succeeded, want error")
	}
	// CLI rejects missing --name even when daemon is running.
	var out, errb strings.Builder
	if code := run([]string{"expose", "3000"}, &out, &errb); code != exitUsage {
		t.Fatalf("tunn expose 3000 (missing --name) exit = %d, want %d", code, exitUsage)
	}
	// `tunn expose rm default` when no rule is literally named "default" must NOT
	// remove sibling routes or alias an unnamed route.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm", "default"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose rm default (absent) exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), `route "default" not found`) {
		t.Fatalf("tunn expose rm default stderr = %q, want not found", errb.String())
	}
	if l, err := dc.exposeList(context.Background()); err != nil || len(l.Rules) != 1 || l.Rules[0].Name != "api" {
		t.Fatalf("after rm missing default: list=(%+v, %v), want [api]", l, err)
	}

	// 1. Add a second expose route literally named "default" via CLI.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "3000", "--name", "default", "--auth", "dev:secret-pw"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose 3000 --name default exit = %d, want 0 (out=%q err=%q)", code, out.String(), errb.String())
	}
	if !strings.Contains(out.String(), "https://default-room.expose.example.com") {
		t.Fatalf("tunn expose stdout missing URL:\n%s", out.String())
	}
	if strings.Contains(out.String(), "secret-pw") || strings.Contains(errb.String(), "secret-pw") {
		t.Fatalf("tunn expose CLI output leaked plaintext auth password")
	}
	// Verify prefs.json mode is 0600 and has both rules.
	fi, err := os.Stat(prefs.Path(dataDir))
	if err != nil {
		t.Fatalf("stat prefs.json: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("prefs.json mode = %o, want 0600", fi.Mode().Perm())
	}

	// 2. `tunn disconnect` stops Node but keeps daemon alive (Device + Expose active).
	errb.Reset()
	if code := disconnectCmd(nil, &errb); code != 0 {
		t.Fatalf("tunn disconnect exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "expose") {
		t.Fatalf("disconnect stderr = %q, want mention of expose", errb.String())
	}
	if !dc.probe() {
		t.Fatal("daemon stopped on disconnect despite active expose/device")
	}

	// 3. `tunn down` stops Device but keeps daemon alive (Expose still active).
	errb.Reset()
	if code := runDown(nil, &errb); code != 0 {
		t.Fatalf("tunn down exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "daemon kept running for expose") {
		t.Fatalf("down stderr = %q, want daemon kept running for expose", errb.String())
	}
	if !dc.probe() {
		t.Fatal("daemon stopped on down despite active expose")
	}

	// 4. `tunn expose ls --json` shows both routes, no plaintext auth.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "ls", "--json"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose ls --json exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if strings.Contains(out.String(), "secret-pw") {
		t.Fatalf("expose ls --json leaked password: %s", out.String())
	}
	var listResp exposeListResp
	if err := json.Unmarshal([]byte(out.String()), &listResp); err != nil {
		t.Fatalf("unmarshal ls --json: %v", err)
	}
	if len(listResp.Rules) != 2 {
		t.Fatalf("ls --json returned %d rules, want 2: %+v", len(listResp.Rules), listResp.Rules)
	}

	// 5. Removing the literal "default" route (`tunn expose rm default`) keeps daemon alive for `api`.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm", "default"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose rm default exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	// Missing <name> without --all is rejected.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm"}, &out, &errb); code != exitUsage {
		t.Fatalf("tunn expose rm (no args) exit = %d, want %d", code, exitUsage)
	}
	if !dc.probe() {
		t.Fatal("daemon stopped while route 'api' was still active")
	}

	// 6. Removing the last route (`tunn expose rm api`) shuts down the daemon cleanly.
	out.Reset()
	errb.Reset()
	if code := run([]string{"expose", "rm", "api"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose rm api exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	select {
	case code := <-daemonDone:
		if code != 0 {
			t.Fatalf("daemon exited with code %d, want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("daemon did not shut down after removing last expose route")
	}

	finalPrefs, err := prefs.Load(dataDir)
	if err != nil {
		t.Fatalf("Load final prefs: %v", err)
	}
	if len(finalPrefs.Expose) != 0 {
		t.Fatalf("final prefs.Expose = %+v, want empty", finalPrefs.Expose)
	}
}

// TestExposeRmAllKeepsDaemonAliveWhenNodeRunning verifies that removing all
// expose routes does NOT shut down the unified daemon while Node is active.
func TestExposeRmAllKeepsDaemonAliveWhenNodeRunning(t *testing.T) {
	statusEnv(t)
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	dataDir := env.DataDir()

	if err := prefs.Save(dataDir, prefs.Prefs{
		SSHConfig: true,
		Node:      prefs.NodePrefs{Enabled: true, PeerRelay: true, MDNS: true},
		Expose: []prefs.ExposeRule{
			{Name: "web", Target: "3000"},
			{Name: "api", Target: "8080"},
		},
	}); err != nil {
		t.Fatal(err)
	}

	_, sockPath, _, _ := startTestUnifiedDaemon(
		t,
		daemonSupervisorConfig{
			Mode:            daemonModeUnified,
			PanelListenAddr: "127.0.0.1:0",
			SkipLogFile:     true,
			Deps: daemonDeps{
				ExposeStart:  fakeDaemonExposeStarter("https://%s-room.expose.example.com"),
				ExposeNetmon: func(context.Context) (<-chan netmon.Change, func()) { return nil, nil },
			},
		},
		nil,
	)

	dc := newDaemonClient(sockPath)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if l, err := dc.exposeList(context.Background()); err == nil && len(l.Rules) == 2 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	var out, errb strings.Builder
	if code := run([]string{"expose", "rm", "--all"}, &out, &errb); code != 0 {
		t.Fatalf("tunn expose rm --all exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if !dc.probe() {
		t.Fatal("daemon stopped after expose rm --all despite Node still running")
	}
	l, err := dc.exposeList(context.Background())
	if err != nil || len(l.Rules) != 0 {
		t.Fatalf("after expose rm --all: list=(%+v, %v), want empty", l, err)
	}
}
