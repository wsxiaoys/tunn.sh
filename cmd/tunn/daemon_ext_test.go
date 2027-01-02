//go:build unix

package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/node"
	"tunn.sh/pkg/ext"
)

func TestForegroundNodeDaemonSock409AndExtHostShutdown(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	appDeps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
	appDeps.Daemon.RunNode = func(ctx context.Context, _ node.Config) error {
		<-ctx.Done()
		return nil
	}

	readyCh := make(chan string, 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
			Mode:        daemonModeForegroundNode,
			NoPanel:     true,
			SkipLogFile: true,
			OnReady: func(panelAddr, sockPath string) {
				if panelAddr != "" {
					t.Errorf("foreground node unexpectedly bound TCP panel %q", panelAddr)
				}
				readyCh <- sockPath
			},
		}, io.Discard)
	}()

	var sockPath string
	select {
	case sockPath = <-readyCh:
	case <-time.After(3 * time.Second):
		t.Fatal("foreground node daemon did not become ready")
	}
	if sockPath == "" {
		t.Fatal("foreground node did not bind daemon.sock")
	}

	dc := newDaemonClient(sockPath)

	// 1. All prefs.json-mutating routes must return 409 Conflict in foreground mode.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/v1/node/start"},
		{http.MethodPost, "/v1/node/stop"},
		{http.MethodPost, "/v1/node/reload"},
		{http.MethodPost, "/v1/device/start"},
		{http.MethodPost, "/v1/device/stop"},
		{http.MethodGet, "/v1/expose"},
		{http.MethodPost, "/v1/expose/add"},
		{http.MethodPost, "/v1/expose/remove"},
	} {
		req, _ := http.NewRequest(tc.method, "http://daemon"+tc.path, strings.NewReader(`{}`))
		resp, err := dc.httpClient(5 * time.Second).Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusConflict {
			t.Errorf("%s %s in foreground mode = %d, want 409", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 2. Register both a yamux extension ("app") and a held HTTP/SSE extension ("chat") on daemon.sock.
	appReady := make(chan struct{}, 1)
	appClient := ext.NewClient(ext.ClientConfig{
		Name:        "app",
		Meta:        json.RawMessage(`{"mux":"hc"}`),
		SocketPath:  sockPath,
		OnConnected: func() { appReady <- struct{}{} },
	})
	appClient.HandleHTTP(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{"ok": r.URL.Path})
	}))
	appCtx, appCancel := context.WithCancel(context.Background())
	defer appCancel()
	go func() { _ = appClient.ConnectOnce(appCtx) }()
	<-appReady

	chatReady := make(chan struct{}, 1)
	chatClient := ext.NewClient(ext.ClientConfig{
		Name:        "chat",
		Meta:        json.RawMessage(`{"port":7318}`),
		SocketPath:  sockPath,
		Transport:   ext.TransportHTTP,
		OnConnected: func() { chatReady <- struct{}{} },
	})
	chatCtx, chatCancel := context.WithCancel(context.Background())
	defer chatCancel()
	chatDone := make(chan error, 1)
	go func() { chatDone <- chatClient.ConnectOnce(chatCtx) }()
	<-chatReady

	// 3. GET /v1/status reports both extensions with their transport and meta.
	rep := fetchDaemonStatus(t, dc)
	if rep.Extensions["app"].Transport != ext.TransportYamux || string(rep.Extensions["app"].Meta) != `{"mux":"hc"}` {
		t.Fatalf("status.Extensions[app] = %+v", rep.Extensions["app"])
	}
	if rep.Extensions["chat"].Transport != ext.TransportHTTP || string(rep.Extensions["chat"].Meta) != `{"port":7318}` {
		t.Fatalf("status.Extensions[chat] = %+v", rep.Extensions["chat"])
	}

	// 3b. Wrong-method uplink requests on daemon.sock must return JSON 405 (not SPA HTML 200).
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/v1/presence/agents"},
		{http.MethodGet, "/v1/push"},
		{http.MethodPost, "/v1/push/abc"},
	} {
		req, _ := http.NewRequest(tc.method, "http://daemon"+tc.path, nil)
		wResp, err := dc.httpClient(5 * time.Second).Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", tc.method, tc.path, err)
		}
		ct := wResp.Header.Get("Content-Type")
		wResp.Body.Close()
		if wResp.StatusCode != http.StatusMethodNotAllowed {
			t.Errorf("%s %s = %d (Content-Type=%q), want 405", tc.method, tc.path, wResp.StatusCode, ct)
		}
		if !strings.Contains(ct, "application/json") {
			t.Errorf("%s %s Content-Type = %q, want application/json", tc.method, tc.path, ct)
		}
	}

	// 4. /ext/app/* proxies over daemon.sock.
	resp, err := dc.httpClient(5 * time.Second).Get("http://daemon/ext/app/v1/hello")
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]string
	_ = json.NewDecoder(resp.Body).Decode(&body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || body["ok"] != "/v1/hello" {
		t.Fatalf("GET /ext/app/v1/hello = (%d, %+v)", resp.StatusCode, body)
	}

	// 5. Daemon shutdown must call extHost.Close() BEFORE unixSrv.Shutdown so the
	//    held HTTP/SSE registration ("chat") does NOT stall shutdown for upShutdownWait (2s).
	shutStart := time.Now()
	cancel()
	select {
	case code := <-doneCh:
		if code != 0 {
			t.Fatalf("daemon exit code = %d, want 0", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("daemon did not shut down")
	}
	if elapsed := time.Since(shutStart); elapsed > 1200*time.Millisecond {
		t.Fatalf("daemon shutdown with held HTTP/SSE ext took %s (stalled on unixSrv.Shutdown?)", elapsed)
	}
	select {
	case <-chatDone:
	case <-time.After(2 * time.Second):
		t.Fatal("held HTTP/SSE extension did not unblock on daemon shutdown")
	}
}
