package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer"
	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
	"tunn.sh/cmd/tunn-app/internal/observer"
	"tunn.sh/cmd/tunn-app/internal/workspace"
	"tunn.sh/pkg/ext"
)

func shortSockPath(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "ta-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "d.sock")
}

func TestVersionSubcommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := run([]string{"version"}, &stdout, &stderr); code != 0 {
		t.Fatalf("version exit = %d, stderr=%q", code, stderr.String())
	}
	if !strings.HasPrefix(stdout.String(), "tunn-app ") {
		t.Fatalf("version stdout = %q, want prefix \"tunn-app \"", stdout.String())
	}

	origVer, origRev := buildVersion, buildRevision
	t.Cleanup(func() {
		buildVersion = origVer
		buildRevision = origRev
	})
	buildVersion = "0.2.3"
	buildRevision = "abcdef1234567890"
	got := versionString()
	if !strings.HasPrefix(got, "tunn-app 0.2.3 ") || !strings.HasSuffix(got, " (abcdef123456)") {
		t.Fatalf("versionString() with overrides = %q", got)
	}
}

func TestSetupShellFlagClaimsMuxersAndLeavesBareShellsUntouched(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("TUNN_CONFIG", cfgDir)
	cfgPath := ext.ConfigPath("app")

	// 1. Bare shell is NOT claimed; app.json is left untouched.
	var stdout, stderr bytes.Buffer
	code := runSetup([]string{"--shell", "zsh"}, &stdout, &stderr, func(string) (string, error) {
		return "/bin/zsh", nil
	}, nil)
	if code != 0 {
		t.Fatalf("setup --shell zsh exit = %d, stderr=%q", code, stderr.String())
	}
	var res setupResult
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode setup stdout: %v (%q)", err, stdout.String())
	}
	if res.Claimed {
		t.Fatalf("zsh should not be claimed: %+v", res)
	}
	if _, err := os.Stat(cfgPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("app.json should remain untouched for non-muxer shell, err=%v", err)
	}

	// 2. Recognized muxer missing from PATH returns exit 1 and leaves app.json untouched.
	stdout.Reset()
	stderr.Reset()
	code = runSetup([]string{"--shell", "hc"}, &stdout, &stderr, func(string) (string, error) {
		return "", errors.New("not found")
	}, nil)
	if code != exitErr {
		t.Fatalf("missing muxer exit = %d, want %d", code, exitErr)
	}
	if !strings.Contains(stderr.String(), `muxer "hc" is not installed`) {
		t.Fatalf("missing muxer stderr = %q", stderr.String())
	}

	// 3. Installed muxer is claimed and written to $TUNN_CONFIG/ext/app.json.
	stdout.Reset()
	stderr.Reset()
	code = runSetup([]string{"--shell", "rex attach"}, &stdout, &stderr, func(name string) (string, error) {
		if name != "rex" {
			return "", errors.New("unexpected binary")
		}
		return "/usr/local/bin/rex", nil
	}, nil)
	if code != 0 {
		t.Fatalf("setup --shell rex attach exit = %d, stderr=%q", code, stderr.String())
	}
	res = setupResult{}
	if err := json.Unmarshal(stdout.Bytes(), &res); err != nil {
		t.Fatalf("decode setup stdout: %v", err)
	}
	if !res.Claimed || res.Muxer != "rex" || res.Shell != "rex attach" {
		t.Fatalf("setup result = %+v, want claimed=true muxer=rex shell=\"rex attach\"", res)
	}
	saved, err := workspace.LoadConfig(cfgPath)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	if saved.Shell != "rex attach" {
		t.Fatalf("saved shell = %q, want \"rex attach\"", saved.Shell)
	}
}

func TestEndToEndExtensionHostWorkspaceShellPresenceAndPush(t *testing.T) {
	cfgDir := t.TempDir()
	t.Setenv("TUNN_CONFIG", cfgDir)
	cfgPath := ext.ConfigPath("app")
	if err := workspace.SaveConfig(cfgPath, workspace.AppConfig{Shell: "hc"}); err != nil {
		t.Fatal(err)
	}

	fakeHC := muxertest.StartFakeHCServer(t,
		muxertest.HCTerminal{
			Address: "t-1",
			Title:   "claude-work",
			Argv:    []string{"claude"},
			Cwd:     cfgDir,
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
			Cols:    80,
			Rows:    24,
			Status: &muxertest.HCStatus{
				State: "working",
				App:   "claude",
				Msg:   "indexing",
			},
		},
		muxertest.HCTerminal{
			Address: "t-2",
			Title:   "plain-shell",
			Argv:    []string{"sh"},
			Cwd:     cfgDir,
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
			Cols:    80,
			Rows:    24,
		},
	)
	t.Cleanup(muxer.Close)
	t.Cleanup(muxer.WithEnvironForTest([]string{"HC_SOCKET=" + fakeHC.SockPath}))

	// Stand up an in-process daemon.sock hosting ext.Host + /v1/status +
	// /v1/presence/{key} (with anti-ghost on_disconnect clearing) + /v1/push.
	sockPath := shortSockPath(t)
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	var (
		stateMu         sync.Mutex
		presencePayload []byte
		presenceClear   []byte
		presenceCounts  map[string]uint8
		presenceCh      = make(chan []byte, 16)
		pushReqs        []ext.PushRequest
		pushCh          = make(chan ext.PushRequest, 16)
	)

	var host *ext.Host
	host = ext.NewHost(ext.HostOptions{
		OnConnect: func(name string, _ ext.StatusEntry) {
			if name == "app" {
				go func() {
					_ = host.SendEvent(context.Background(), name, ext.Event{
						Type:      ext.EventUplinkState,
						Connected: true,
						Room:      "calm-otter-42",
						Node:      "workstation-a",
					})
				}()
			}
		},
		OnDisconnect: func(name string) {
			if name != "app" {
				return
			}
			stateMu.Lock()
			clearCopy := append([]byte(nil), presenceClear...)
			if len(clearCopy) > 0 {
				presencePayload = clearCopy
				presenceCounts = nil
				presenceClear = nil
			}
			stateMu.Unlock()
			if len(clearCopy) > 0 {
				select {
				case presenceCh <- clearCopy:
				default:
				}
			}
		},
	})
	t.Cleanup(func() { _ = host.Close() })

	mux := http.NewServeMux()
	mux.HandleFunc("/v1/ext", host.HandleRegister)
	mux.HandleFunc("/ext/", host.ServeExt)
	mux.HandleFunc("/v1/status", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"state":      "connected",
			"room":       "calm-otter-42",
			"node":       "workstation-a",
			"extensions": host.Status(),
		})
	})
	mux.HandleFunc("/v1/presence/{key}", func(w http.ResponseWriter, r *http.Request) {
		var req ext.PresenceUpdateRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		raw, _ := base64.StdEncoding.DecodeString(req.PayloadB64)
		clr, _ := base64.StdEncoding.DecodeString(req.OnDisconnectPayloadB64)
		stateMu.Lock()
		presencePayload = raw
		presenceClear = clr
		presenceCounts = req.Counters
		stateMu.Unlock()
		select {
		case presenceCh <- raw:
		default:
		}
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc("/v1/push", func(w http.ResponseWriter, r *http.Request) {
		var req ext.PushRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		stateMu.Lock()
		pushReqs = append(pushReqs, req)
		stateMu.Unlock()
		select {
		case pushCh <- req:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(ext.PushResponse{Recipients: 1})
	})
	mux.HandleFunc("/v1/push/{id}", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})

	httpSrv := &http.Server{Handler: mux}
	go func() { _ = httpSrv.Serve(ln) }()
	t.Cleanup(func() { _ = httpSrv.Close() })

	// Launch tunn-app extension in-process with fast observer interval for test speed.
	extCtx, extCancel := context.WithCancel(context.Background())

	shellFn := func() string { return workspace.EffectiveShell(cfgPath) }
	ws := workspace.NewServer(workspace.Config{Shell: shellFn})

	nowMu := sync.Mutex{}
	curNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return curNow
	}

	var obs *observer.Observer
	connectedCh := make(chan struct{}, 1)
	client := ext.NewClient(ext.ClientConfig{
		Name:       "app",
		SocketPath: sockPath,
		OnConnected: func() {
			select {
			case connectedCh <- struct{}{}:
			default:
			}
			obs.SeedStatusFromSocketAsync(extCtx, sockPath)
		},
	})
	obs = observer.New(observer.Config{
		Shell:      shellFn,
		Uplink:     client,
		Log:        io.Discard,
		Interval:   40 * time.Millisecond,
		Debounce:   20 * time.Millisecond,
		Now:        nowFn,
		HostActive: func() bool { return false },
	})
	client.HandleHTTP(ws.Handler())
	client.OnShell(ws.HandleShell)
	client.OnEvent(obs.HandleEvent)

	obsDone := make(chan struct{})
	go func() {
		defer close(obsDone)
		obs.Serve(extCtx)
	}()
	clientDone := make(chan error, 1)
	go func() { clientDone <- client.Run(extCtx) }()
	var stopOnce sync.Once
	stopExt := func() {
		stopOnce.Do(func() {
			extCancel()
			<-obsDone
			<-clientDone
		})
	}
	t.Cleanup(stopExt)

	select {
	case <-connectedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("tunn-app did not connect to daemon.sock")
	}

	unixClient := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sockPath)
			},
		},
	}

	// 1. /ext/app/_shell is hard-blocked with 404.
	resp, err := unixClient.Post("http://daemon/ext/app/_shell", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("POST /ext/app/_shell = %d, want 404", resp.StatusCode)
	}

	// 2. /ext/app/v1/muxer/tabs returns tabs with unconditional tab.chat.
	resp, err = unixClient.Get("http://daemon/ext/app/v1/muxer/tabs")
	if err != nil {
		t.Fatal(err)
	}
	var tabsResp workspace.MuxerTabsResponse
	_ = json.NewDecoder(resp.Body).Decode(&tabsResp)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || tabsResp.Muxer != "hc" || len(tabsResp.Tabs) != 2 {
		t.Fatalf("GET /ext/app/v1/muxer/tabs = (%d, %+v)", resp.StatusCode, tabsResp)
	}
	if !tabsResp.Tabs[0].Chat || tabsResp.Tabs[1].Chat {
		t.Fatalf("tab.chat flags = [%v, %v], want [true, false]", tabsResp.Tabs[0].Chat, tabsResp.Tabs[1].Chat)
	}

	// 3. /ext/app/v1/git/status works through ext proxy; /v1/stats is not served by tunn-app (stays in tunn core /v1/status).
	resp, err = unixClient.Get("http://daemon/ext/app/v1/git/status?cwd=" + cfgDir)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /ext/app/v1/git/status = %d, want 200", resp.StatusCode)
	}

	resp, err = unixClient.Get("http://daemon/ext/app/v1/stats")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /ext/app/v1/stats = %d, want 404 (stats stays in tunn core /v1/status)", resp.StatusCode)
	}

	// 4. OpenShell 101 muxer attach + DELETE close-guard retargeting.
	shellStream, accepted, err := host.OpenShell(context.Background(), "app", ext.ShellRequest{
		Term: "xterm-256color",
		Cols: 90,
		Rows: 30,
		TunnEnv: map[string]string{
			"TUNN_INITIAL_TAB": "t-2",
		},
	})
	if err != nil || !accepted || shellStream == nil {
		t.Fatalf("OpenShell(hc) = (%v, %v, %v), want 101 accepted", shellStream, accepted, err)
	}
	shellDone := make(chan struct{})
	go func() {
		defer close(shellDone)
		for {
			if _, _, rerr := shellStream.ReadFrame(); rerr != nil {
				return
			}
		}
	}()
	// Delete active tab t-2 -> close-guard retargets to t-1.
	delReq, _ := http.NewRequest(http.MethodDelete, "http://daemon/ext/app/v1/muxer/tabs/t-2", nil)
	delResp, err := unixClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	var delBody workspace.MuxerDeleteTabResponse
	_ = json.NewDecoder(delResp.Body).Decode(&delBody)
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK || !delBody.OK || delBody.FallbackID != "t-1" {
		t.Fatalf("DELETE /ext/app/v1/muxer/tabs/t-2 = (%d, %+v)", delResp.StatusCode, delBody)
	}
	_ = shellStream.Close()
	<-shellDone

	// 5. Observer publishes PUT /v1/presence/agents with working=1.
	deadline := time.NewTimer(3 * time.Second)
	defer deadline.Stop()
	for {
		stateMu.Lock()
		c := presenceCounts
		stateMu.Unlock()
		if c != nil && c["working"] == 1 {
			break
		}
		select {
		case <-presenceCh:
		case <-deadline.C:
			stateMu.Lock()
			t.Fatalf("timed out waiting for working=1 presence PUT; last payload=%s counts=%+v", string(presencePayload), presenceCounts)
			stateMu.Unlock()
		}
	}

	// 6. Agent transitions to blocked, wait for observer to record since at T=0, then advance past dwell -> POST /v1/push fires.
	statusMs := uint64(nowFn().UnixMilli())
	fakeHC.BroadcastEvent(10, "status", "t-1", map[string]any{
		"reported":  true,
		"status_ms": &statusMs,
		"status":    muxertest.HCStatus{State: "blocked", Kind: "permission", App: "claude", Msg: "allow write?"},
	})
	blockedDeadline := time.NewTimer(3 * time.Second)
	defer blockedDeadline.Stop()
	for {
		stateMu.Lock()
		c := presenceCounts
		stateMu.Unlock()
		if c != nil && c["blocked"] == 1 {
			break
		}
		select {
		case <-presenceCh:
		case <-blockedDeadline.C:
			t.Fatal("timed out waiting for blocked=1 presence PUT before dwell")
		}
	}
	nowMu.Lock()
	curNow = curNow.Add(15 * time.Second)
	nowMu.Unlock()

	select {
	case pr := <-pushCh:
		if pr.RoomID != "calm-otter-42" || pr.ID == "" {
			t.Fatalf("push req = %+v, want room calm-otter-42 and non-empty id", pr)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for POST /v1/push after agent blocked past dwell")
	}

	// 7. Clearing app.json shell causes OpenShell to decline with 204 bare-shell fallback.
	if err := workspace.SaveConfig(cfgPath, workspace.AppConfig{Shell: ""}); err != nil {
		t.Fatal(err)
	}
	s2, acc2, err := host.OpenShell(context.Background(), "app", ext.ShellRequest{
		Term: "xterm-256color",
		Cols: 80,
		Rows: 24,
	})
	if err != nil || acc2 || s2 != nil {
		t.Fatalf("OpenShell(no muxer) = (%v, %v, %v), want 204 decline (nil, false, nil)", s2, acc2, err)
	}

	// 8. Stopping tunn-app triggers OnDisconnect anti-ghost clear ({"agents":[]}).
	stopExt()

	clearDeadline := time.NewTimer(3 * time.Second)
	defer clearDeadline.Stop()
	for {
		stateMu.Lock()
		got := string(presencePayload)
		stateMu.Unlock()
		if got == `{"agents":[]}` {
			break
		}
		select {
		case <-presenceCh:
		case <-clearDeadline.C:
			t.Fatalf("expected crash ghost-clear {\"agents\":[]}, got %q", got)
		}
	}
}
