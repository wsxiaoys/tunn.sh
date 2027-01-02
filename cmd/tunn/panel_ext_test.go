package main

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"tunn.sh/pkg/ext"
)

func TestBuildPanelMuxExtBoundaryAndLogSource(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	host := ext.NewHost(ext.HostOptions{})
	defer host.Close()

	// Seed a live held-HTTP extension via an in-memory httptest server backed by
	// ext.Host so d.extHost.Status() returns real registered extension state.
	regSrv := httptest.NewServer(http.HandlerFunc(host.HandleRegister))
	defer regSrv.Close()

	regCtx, regCancel := context.WithCancel(context.Background())
	defer regCancel()
	regReq, err := http.NewRequestWithContext(
		regCtx,
		http.MethodPost,
		regSrv.URL,
		strings.NewReader(`{"name":"chat","protocol":1,"meta":{"port":7318}}`),
	)
	if err != nil {
		t.Fatal(err)
	}
	regReq.Header.Set("Content-Type", "application/json")
	regResp, err := regSrv.Client().Do(regReq)
	if err != nil {
		t.Fatalf("POST register chat ext: %v", err)
	}
	defer regResp.Body.Close()
	if regResp.StatusCode != http.StatusOK {
		t.Fatalf("register chat ext status = %d, want 200", regResp.StatusCode)
	}

	ring := newLogRing(64)
	ring.Append(logSourceNode, "node connected")
	ring.Append(logSourceExtPrefix+"app", "app ready on yamux")
	ring.Append(logSourceExtPrefix+"chat", "chat listening on 7318")
	ring.Append(logSourceExtPrefix+"app", "app published presence")

	shutdownCh := make(chan struct{})
	defer close(shutdownCh)

	d := &daemonSupervisor{
		cfg:        daemonSupervisorConfig{Mode: daemonModeUnified, RelayOverride: "tunn.sh", RelaySet: true},
		panelAddr:  "127.0.0.1:22879",
		panelPort:  22879,
		logPath:    daemonLogFilePath(),
		extHost:    host,
		ring:       ring,
		shutdownCh: shutdownCh,
	}
	d.roomCache = newRoomInfoCache(
		shutdownCh,
		d.effectiveRelay,
		func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil },
		func() string { return "workstation-a" },
	)
	mux := d.buildPanelMux()

	// 1. TCP panel mux MUST fail closed with 403 JSON on /ext/* and /v1/ext*.
	forbiddenCases := []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/ext/app/v1/muxer/tabs"},
		{http.MethodPost, "/ext/app/v1/muxer/tabs"},
		{http.MethodGet, "/ext/chat/health"},
		{http.MethodPost, "/v1/ext"},
		{http.MethodGet, "/v1/ext"},
		{http.MethodPost, "/v1/ext/app/start"},
		{http.MethodPost, "/v1/ext/app/stop"},
		{http.MethodPost, "/v1/ext/app/restart"},
	}
	for _, tc := range forbiddenCases {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusForbidden {
			t.Errorf("%s %s on buildPanelMux = %d (body=%q), want 403", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
			t.Errorf("%s %s Content-Type = %q, want application/json", tc.method, tc.path, ct)
		}
	}

	// 2. GET /v1/status exposes read-only extensions from extHost.
	statusRec := httptest.NewRecorder()
	mux.ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "/v1/status", nil))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/status = %d, want 200", statusRec.Code)
	}
	var st statusReport
	if err := json.NewDecoder(statusRec.Body).Decode(&st); err != nil {
		t.Fatalf("decode /v1/status: %v", err)
	}
	gotChat, ok := st.Extensions["chat"]
	if !ok || gotChat.Transport != ext.TransportHTTP || string(gotChat.Meta) != `{"port":7318}` {
		t.Fatalf("status.Extensions = %+v, want chat(http, port:7318)", st.Extensions)
	}

	// 3. GET /v1/logs?source=ext:app returns only [ext:app] lines.
	logsRec := httptest.NewRecorder()
	mux.ServeHTTP(logsRec, httptest.NewRequest(http.MethodGet, "/v1/logs?n=200&source=ext:app", nil))
	if logsRec.Code != http.StatusOK {
		t.Fatalf("GET /v1/logs?source=ext:app = %d, want 200", logsRec.Code)
	}
	var logsResp struct {
		Lines []string `json:"lines"`
	}
	if err := json.NewDecoder(logsRec.Body).Decode(&logsResp); err != nil {
		t.Fatalf("decode /v1/logs: %v", err)
	}
	wantLines := []string{"[ext:app] app ready on yamux", "[ext:app] app published presence"}
	if len(logsResp.Lines) != len(wantLines) || logsResp.Lines[0] != wantLines[0] || logsResp.Lines[1] != wantLines[1] {
		t.Fatalf("GET /v1/logs?source=ext:app lines = %q, want %q", logsResp.Lines, wantLines)
	}

	// 4. GET /v1/logs?n=200&follow=1&source=ext%3Aapp streams SSE lines cleanly.
	sseSrv := httptest.NewServer(mux)
	defer sseSrv.Close()
	sseCtx, sseCancel := context.WithCancel(context.Background())
	defer sseCancel()
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, sseSrv.URL+"/v1/logs?n=200&follow=1&source=ext%3Aapp", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseResp, err := sseSrv.Client().Do(sseReq)
	if err != nil {
		t.Fatalf("GET SSE /v1/logs: %v", err)
	}
	defer sseResp.Body.Close()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET SSE /v1/logs status = %d, want 200", sseResp.StatusCode)
	}
	sc := bufio.NewScanner(sseResp.Body)
	var sseLines []string
	for len(sseLines) < 2 && sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			sseLines = append(sseLines, strings.TrimPrefix(line, "data: "))
		}
	}
	sseCancel()
	if len(sseLines) != 2 || sseLines[0] != wantLines[0] || sseLines[1] != wantLines[1] {
		t.Fatalf("SSE /v1/logs?source=ext:app lines = %q, want %q", sseLines, wantLines)
	}

	// 5. Invalid ext log source returns 400 Bad Request.
	badRec := httptest.NewRecorder()
	mux.ServeHTTP(badRec, httptest.NewRequest(http.MethodGet, "/v1/logs?source=ext:BAD!", nil))
	if badRec.Code != http.StatusBadRequest {
		t.Errorf("GET /v1/logs?source=ext:BAD! = %d, want 400", badRec.Code)
	}
}
