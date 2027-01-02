//go:build unix

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/muxer/muxertest"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

// TestPanelMuxRejectsAllDaemonOnlyAndMuxerRoutes verifies that panelMux (TCP)
// physically omits all daemon-only control and /v1/muxer/* routes and fails
// closed with 403 Forbidden JSON on both GET and POST, while keeping the
// embedded web UI routes accessible.
func TestPanelMuxRejectsAllDaemonOnlyAndMuxerRoutes(t *testing.T) {
	statusEnv(t)
	panelAddr, _, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
	}, nil)

	forbiddenPaths := []string{
		"/v1/node/start",
		"/v1/node/stop",
		"/v1/node/reload",
		"/v1/device/start",
		"/v1/device/stop",
		"/v1/expose",
		"/v1/expose/add",
		"/v1/expose/remove",
		"/v1/daemon/shutdown",
		"/v1/muxer/tabs",
		"/v1/muxer/tabs/t1",
		"/v1/muxer/tabs/t1/screen",
		"/v1/muxer/tabs/t1/screen?ansi=1",
		"/v1/muxer/tabs/t1/input",
		"/v1/git/status?cwd=/tmp",
		"/v1/git/diff?repo=/tmp&path=a.go",
		"/v1/git/docs?cwd=/tmp",
		"/v1/unknown/future-route",
	}

	client := &http.Client{Timeout: 5 * time.Second}
	for _, path := range forbiddenPaths {
		for _, method := range []string{http.MethodGet, http.MethodPost, http.MethodDelete} {
			var body io.Reader
			if method == http.MethodPost {
				body = strings.NewReader(`{}`)
			}
			req, err := http.NewRequest(method, "http://"+panelAddr+path, body)
			if err != nil {
				t.Fatalf("new request %s %s: %v", method, path, err)
			}
			if method == http.MethodPost {
				req.Header.Set("Content-Type", "application/json")
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Fatalf("TCP %s %s: %v", method, path, err)
			}
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden {
				t.Errorf("TCP %s %s status = %d, want 403 (body=%s)", method, path, resp.StatusCode, raw)
				continue
			}
			var errObj map[string]string
			if err := json.Unmarshal(raw, &errObj); err != nil {
				t.Errorf("TCP %s %s non-JSON 403 body %q: %v", method, path, raw, err)
				continue
			}
			if errObj["error"] != "forbidden: only allowed over daemon.sock" {
				t.Errorf("TCP %s %s error = %q, want %q", method, path, errObj["error"], "forbidden: only allowed over daemon.sock")
			}
		}
	}

	// Panel routes remain reachable on TCP.
	for _, path := range []string{"/", "/v1/status", "/v1/logs", "/v1/exit", "/v1/ping"} {
		resp, err := client.Get("http://" + panelAddr + path)
		if err != nil {
			t.Fatalf("TCP GET %s: %v", path, err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("TCP GET %s status = %d, want 200", path, resp.StatusCode)
		}
	}
}

// TestUnixMuxMuxerAPIWithHC exercises GET /v1/muxer/tabs,
// GET /v1/muxer/tabs/{id}/screen[?ansi=1], and POST /v1/muxer/tabs/{id}/input
// over daemon.sock backed by FakeHCServer.
func TestUnixMuxMuxerAPIWithHC(t *testing.T) {
	statusEnv(t)
	t.Cleanup(muxer.Close)

	home := t.TempDir()
	t.Setenv("HOME", home)
	workDir := filepath.Join(home, "proj", "fct")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}

	srv := muxertest.StartFakeHCServer(t,
		muxertest.HCTerminal{
			Address: "t1",
			Argv:    []string{"bash"},
			Cwd:     workDir,
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
			Status: &muxertest.HCStatus{
				State: "working",
				Msg:   "Editing brief.md",
				App:   "claude",
				Title: "claude",
			},
			Foreground: &muxertest.HCForeground{
				PID:  12345,
				Name: "claude",
				Argv: []string{"claude", "--model", "opus"},
				Cwd:  workDir,
			},
		},
		muxertest.HCTerminal{
			Address: "t-hidden",
			Argv:    []string{"bash"},
			Cwd:     workDir,
			State:   "live",
		},
	)
	srv.SetDoc("herdr-app", 1, map[string]any{
		"spaces": []map[string]any{{"id": "sp1", "name": "fct"}},
	})
	srv.SetScreen("t1", "Claude Code\n> Ready\n")
	srv.SetScreen("t-hidden", "secret worker output\n")
	t.Setenv("HC_SOCKET", srv.SockPath)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Node.Shell = "hc attach"
	saveTestPrefs(t, p)

	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
	}, nil)
	dc := newDaemonClient(sockPath)
	client := dc.httpClient(5 * time.Second)

	// 1. GET /v1/muxer/tabs returns visible tabs with expanded absolute cwd and foreground metadata.
	resp, err := client.Get("http://daemon/v1/muxer/tabs")
	if err != nil {
		t.Fatalf("GET /v1/muxer/tabs: %v", err)
	}
	var tabsResp node.MuxerTabsResponse
	if err := json.NewDecoder(resp.Body).Decode(&tabsResp); err != nil {
		resp.Body.Close()
		t.Fatalf("decode /v1/muxer/tabs: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/muxer/tabs status = %d, want 200", resp.StatusCode)
	}
	if tabsResp.Muxer != "hc" || tabsResp.Home != home || len(tabsResp.Tabs) != 1 {
		t.Fatalf("tabsResp = %+v, want muxer=hc, home=%q, and 1 visible tab", tabsResp, home)
	}
	tb := tabsResp.Tabs[0]
	if tb.ID != "t1" || tb.App != "claude" || tb.Workspace != "sp1" || tb.WorkspaceLabel != "fct" {
		t.Errorf("tab identity = %+v", tb)
	}
	if tb.Cwd != workDir || strings.HasPrefix(tb.Cwd, "~") {
		t.Errorf("tab.Cwd = %q, want expanded absolute %q", tb.Cwd, workDir)
	}
	if tb.Status == nil || tb.Status.State != "working" || tb.Status.Msg != "Editing brief.md" {
		t.Errorf("tab.Status = %+v", tb.Status)
	}
	if tb.Foreground == nil || tb.Foreground.PID != 12345 || tb.Foreground.Name != "claude" ||
		!slices.Equal(tb.Foreground.Argv, []string{"claude", "--model", "opus"}) || tb.Foreground.Cwd != workDir {
		t.Errorf("tab.Foreground = %+v", tb.Foreground)
	}

	// 2. GET /v1/muxer/tabs/t1/screen (plain and ?ansi=1 both report ansi=false for hc).
	for _, query := range []string{"", "?ansi=1"} {
		sresp, err := client.Get("http://daemon/v1/muxer/tabs/t1/screen" + query)
		if err != nil {
			t.Fatalf("GET screen%s: %v", query, err)
		}
		var sr node.MuxerScreenResponse
		if err := json.NewDecoder(sresp.Body).Decode(&sr); err != nil {
			sresp.Body.Close()
			t.Fatalf("decode screen%s: %v", query, err)
		}
		sresp.Body.Close()
		if sresp.StatusCode != http.StatusOK || sr.ID != "t1" || sr.ANSI || sr.Screen != "Claude Code\n> Ready\n" {
			t.Fatalf("screen%s = (%d, %+v)", query, sresp.StatusCode, sr)
		}
	}

	// Hidden background worker and unknown tab IDs return 404 Not Found.
	for _, badID := range []string{"t-hidden", "no-such-tab"} {
		sresp, err := client.Get("http://daemon/v1/muxer/tabs/" + badID + "/screen")
		if err != nil {
			t.Fatalf("GET screen(%s): %v", badID, err)
		}
		sresp.Body.Close()
		if sresp.StatusCode != http.StatusNotFound {
			t.Errorf("GET screen(%s) status = %d, want 404", badID, sresp.StatusCode)
		}
	}

	// 3. POST /v1/muxer/tabs/t1/input succeeds and reaches FakeHCServer.
	code, body := postDaemonSocket(t, dc, "/v1/muxer/tabs/t1/input", `{"text":"approve","submit":true}`)
	if code != http.StatusOK || !strings.Contains(body, `"ok":true`) {
		t.Fatalf("POST input(text+submit) = (%d, %q), want 200 ok:true", code, body)
	}
	code, _ = postDaemonSocket(t, dc, "/v1/muxer/tabs/t1/input", `{"keys":["Up","Enter"]}`)
	if code != http.StatusOK {
		t.Fatalf("POST input(keys) status = %d, want 200", code)
	}
	code, _ = postDaemonSocket(t, dc, "/v1/muxer/tabs/t1/input", `{"interrupt":true}`)
	if code != http.StatusOK {
		t.Fatalf("POST input(interrupt) status = %d, want 200", code)
	}
	if sends := srv.SendReqs(); len(sends) != 1 || sends[0].Text != "approve" {
		t.Errorf("hc SendReqs = %+v, want [approve]", sends)
	}
	if keys := srv.KeysReqs(); len(keys) != 1 || !slices.Equal(keys[0].Keys, []string{"up", "enter"}) {
		t.Errorf("hc KeysReqs = %+v, want [[up enter]]", keys)
	}
	if ints := srv.InterruptReqs(); len(ints) != 1 || ints[0].Terminal != "t1" {
		t.Errorf("hc InterruptReqs = %+v, want [t1]", ints)
	}

	// 4. Input validation errors -> 400; unknown/hidden tab -> 404; wrong method -> 405.
	for _, badBody := range []string{
		`{}`,
		`{not-json`,
		`{"text":"hi"}{"text":"extra"}`,
		`{"keys":["BogusKey"]}`,
		`{"text":"` + strings.Repeat("a", node.MuxerInputMaxBodyBytes+10) + `"}`,
	} {
		code, _ = postDaemonSocket(t, dc, "/v1/muxer/tabs/t1/input", badBody)
		if code != http.StatusBadRequest {
			t.Errorf("POST input(%d bytes) status = %d, want 400", len(badBody), code)
		}
	}
	for _, badID := range []string{"t-hidden", "no-such-tab"} {
		code, _ = postDaemonSocket(t, dc, "/v1/muxer/tabs/"+badID+"/input", `{"interrupt":true}`)
		if code != http.StatusNotFound {
			t.Errorf("POST input(%s) status = %d, want 404", badID, code)
		}
	}

	// 5. POST /v1/muxer/tabs creates a new tab and returns its ID, and DELETE removes it.
	code, body = postDaemonSocket(t, dc, "/v1/muxer/tabs", `{"cwd":"`+workDir+`"}`)
	if code != http.StatusOK {
		t.Fatalf("POST /v1/muxer/tabs = (%d, %q), want 200", code, body)
	}
	var created node.MuxerCreateTabResponse
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.ID == "" {
		t.Fatalf("POST /v1/muxer/tabs body = %q (err=%v), want non-empty id", body, err)
	}
	delReq, _ := http.NewRequest(http.MethodDelete, "http://daemon/v1/muxer/tabs/"+created.ID, nil)
	delResp, err := client.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE /v1/muxer/tabs/%s: %v", created.ID, err)
	}
	var deleted node.MuxerDeleteTabResponse
	_ = json.NewDecoder(delResp.Body).Decode(&deleted)
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK || !deleted.OK || deleted.FallbackID != "t1" {
		t.Fatalf("DELETE /v1/muxer/tabs/%s = (%d, %+v), want 200 ok=true fallback_id=t1", created.ID, delResp.StatusCode, deleted)
	}

	// Wrong HTTP methods return 405 with Allow header.
	methodChecks := []struct {
		method    string
		path      string
		wantAllow string
	}{
		{http.MethodDelete, "/v1/muxer/tabs", "GET, POST"},
		{http.MethodGet, "/v1/muxer/tabs/t1", http.MethodDelete},
		{http.MethodPost, "/v1/muxer/tabs/t1", http.MethodDelete},
		{http.MethodPost, "/v1/muxer/tabs/t1/screen", http.MethodGet},
		{http.MethodGet, "/v1/muxer/tabs/t1/input", http.MethodPost},
	}
	for _, mc := range methodChecks {
		req, _ := http.NewRequest(mc.method, "http://daemon"+mc.path, bytes.NewReader(nil))
		mresp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", mc.method, mc.path, err)
		}
		mresp.Body.Close()
		if mresp.StatusCode != http.StatusMethodNotAllowed || mresp.Header.Get("Allow") != mc.wantAllow {
			t.Errorf("%s %s = (%d, Allow=%q), want (405, Allow=%q)", mc.method, mc.path, mresp.StatusCode, mresp.Header.Get("Allow"), mc.wantAllow)
		}
	}
}

// TestUnixMuxMuxerAPIWithRex verifies ANSI screen capture (?ansi=1 -> ansi:true)
// and input sending over daemon.sock backed by FakeRexServer.
func TestUnixMuxMuxerAPIWithRex(t *testing.T) {
	statusEnv(t)
	t.Cleanup(muxer.Close)

	workDir := t.TempDir()
	fs := muxertest.NewFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Label:     "work",
		Blocks: []*muxertest.FakeRexBlock{
			{
				BlockID: "block:1",
				Label:   "codex",
				Foreground: map[string]any{
					"pid":   555,
					"name":  "codex",
					"argv0": "codex",
					"cwd":   workDir,
				},
				FormatVT: "\x1b[36mhello rex\x1b[0m\n",
			},
		},
	})
	t.Setenv("REX_SERVER", "unix://"+fs.SockPath)

	p := prefs.Default()
	p.Node.Enabled = true
	p.Node.Shell = "rex attach"
	saveTestPrefs(t, p)

	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
	}, nil)
	dc := newDaemonClient(sockPath)
	client := dc.httpClient(5 * time.Second)

	resp, err := client.Get("http://daemon/v1/muxer/tabs/block%3A1/screen?ansi=1")
	if err != nil {
		t.Fatalf("GET rex screen?ansi=1: %v", err)
	}
	var sr node.MuxerScreenResponse
	if err := json.NewDecoder(resp.Body).Decode(&sr); err != nil {
		resp.Body.Close()
		t.Fatalf("decode rex screen: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !sr.ANSI || sr.Screen != "\x1b[36mhello rex\x1b[0m\n" {
		t.Fatalf("rex screen?ansi=1 = (%d, %+v)", resp.StatusCode, sr)
	}

	fs.ClearCalls()
	code, _ := postDaemonSocket(t, dc, "/v1/muxer/tabs/block%3A1/input", `{"text":"status","submit":true}`)
	if code != http.StatusOK {
		t.Fatalf("POST rex input status = %d, want 200", code)
	}
	foundWrite := false
	for _, c := range fs.RecordedCalls() {
		if c.Method == "com.superlogical.terminal.write" {
			args, _ := c.Payload["args"].(map[string]any)
			if args["data"] == "status\r" {
				foundWrite = true
			}
		}
	}
	if !foundWrite {
		t.Fatalf("expected com.superlogical.terminal.write with status\\r, got calls: %+v", fs.RecordedCalls())
	}
}

type stubBareMuxer struct{}

func (stubBareMuxer) Name() string         { return "bare" }
func (stubBareMuxer) AttachCmd() string    { return "bare" }
func (stubBareMuxer) StripEnv(string) bool { return false }
func (stubBareMuxer) ChildEnv() []string   { return nil }
func (stubBareMuxer) Tabs(context.Context, muxer.Query) ([]muxer.Tab, string, error) {
	return []muxer.Tab{{ID: "b1", Title: "sh"}}, "", nil
}
func (stubBareMuxer) SelectTab(context.Context, muxer.Query, string) (string, error) { return "", nil }
func (stubBareMuxer) NewTab(context.Context, muxer.Query, muxer.NewTabOpts) (string, error) {
	return "", nil
}
func (stubBareMuxer) CloseTab(context.Context, muxer.Query, string) (string, error) { return "", nil }

// TestUnixMuxMuxerAPINoMuxerAndUnsupported verifies graceful responses when no
// muxer is configured/active (200 empty tabs, 404 on tab endpoints) and when
// the active muxer does not implement ScreenCapturer / InputSender (501).
func TestUnixMuxMuxerAPINoMuxerAndUnsupported(t *testing.T) {
	t.Run("no active muxer", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.Node.Enabled = true
		p.Node.Shell = ""
		saveTestPrefs(t, p)

		_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			PanelListenAddr: "127.0.0.1:0",
			SkipLogFile:     true,
			Deps: daemonDeps{
				MuxerProvider: func(context.Context, muxer.Query) *muxer.Provider { return nil },
			},
		}, nil)
		dc := newDaemonClient(sockPath)
		client := dc.httpClient(5 * time.Second)

		resp, err := client.Get("http://daemon/v1/muxer/tabs")
		if err != nil {
			t.Fatalf("GET /v1/muxer/tabs: %v", err)
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		var noMux node.MuxerTabsResponse
		if resp.StatusCode != http.StatusOK || json.Unmarshal(raw, &noMux) != nil || noMux.Muxer != "" || len(noMux.Tabs) != 0 || !strings.Contains(string(raw), `"tabs":[]`) {
			t.Fatalf("no-muxer /v1/muxer/tabs = (%d, %s), want 200 empty muxer & tabs", resp.StatusCode, raw)
		}

		sresp, err := client.Get("http://daemon/v1/muxer/tabs/t1/screen")
		if err != nil {
			t.Fatalf("GET /v1/muxer/tabs/t1/screen: %v", err)
		}
		sresp.Body.Close()
		if sresp.StatusCode != http.StatusNotFound {
			t.Errorf("no-muxer /screen status = %d, want 404", sresp.StatusCode)
		}

		code, _ := postDaemonSocket(t, dc, "/v1/muxer/tabs/t1/input", `{"interrupt":true}`)
		if code != http.StatusNotFound {
			t.Errorf("no-muxer /input status = %d, want 404", code)
		}
	})

	t.Run("muxer without capture or input support returns 501", func(t *testing.T) {
		statusEnv(t)
		p := prefs.Default()
		p.Node.Enabled = true
		p.Node.Shell = "bare"
		saveTestPrefs(t, p)

		_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
			PanelListenAddr: "127.0.0.1:0",
			SkipLogFile:     true,
			Deps: daemonDeps{
				MuxerProvider: func(context.Context, muxer.Query) *muxer.Provider {
					return &muxer.Provider{Muxer: stubBareMuxer{}}
				},
			},
		}, nil)
		dc := newDaemonClient(sockPath)
		client := dc.httpClient(5 * time.Second)

		sresp, err := client.Get("http://daemon/v1/muxer/tabs/b1/screen")
		if err != nil {
			t.Fatalf("GET bare /screen: %v", err)
		}
		sresp.Body.Close()
		if sresp.StatusCode != http.StatusNotImplemented {
			t.Errorf("bare /screen status = %d, want 501", sresp.StatusCode)
		}

		code, _ := postDaemonSocket(t, dc, "/v1/muxer/tabs/b1/input", `{"text":"hi"}`)
		if code != http.StatusNotImplemented {
			t.Errorf("bare /input status = %d, want 501", code)
		}
	})
}

func TestUnifiedDaemonStatusPassesLiveStateAndReportsStats(t *testing.T) {
	statusEnv(t)
	p := prefs.Default()
	p.Node.Enabled = true
	saveTestPrefs(t, p)

	gotLiveState := make(chan *node.LiveState, 1)
	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
		Deps: daemonDeps{
			RunNode: func(ctx context.Context, cfg node.Config) error {
				select {
				case gotLiveState <- cfg.LiveState:
				default:
				}
				<-ctx.Done()
				return nil
			},
		},
	}, nil)

	select {
	case ls := <-gotLiveState:
		if ls == nil {
			t.Fatal("RunNode received nil cfg.LiveState, want non-nil *node.LiveState")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for RunNode to receive cfg.LiveState")
	}

	dc := newDaemonClient(sockPath)
	rep := fetchDaemonStatus(t, dc)
	if rep.Stats == nil {
		t.Fatal("GET /v1/status missing stats")
	}
}

// TestUnixMuxGitControlRoutes verifies that /v1/git/status, /v1/git/diff, and
// /v1/git/docs are reachable over the local daemon.sock Unix socket.
func TestUnixMuxGitControlRoutes(t *testing.T) {
	statusEnv(t)
	_, sockPath, _, _ := startTestUnifiedDaemon(t, daemonSupervisorConfig{
		PanelListenAddr: "127.0.0.1:0",
		SkipLogFile:     true,
	}, nil)

	repo := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", repo}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repo, "README.md"), []byte("# docs\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", ".")
	runGit("commit", "-m", "init")
	if err := os.WriteFile(filepath.Join(repo, "file.txt"), []byte("v2\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	dc := newDaemonClient(sockPath)
	client := dc.httpClient(5 * time.Second)

	// GET /v1/git/status
	var st node.GitStatusResponse
	resp, err := client.Get("http://daemon/v1/git/status?cwd=" + url.QueryEscape(repo))
	if err != nil {
		t.Fatalf("GET /v1/git/status: %v", err)
	}
	decErr := json.NewDecoder(resp.Body).Decode(&st)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || decErr != nil {
		t.Fatalf("GET /v1/git/status = (%d, err=%v)", resp.StatusCode, decErr)
	}
	if !st.IsRepo || !st.GitAvailable || st.Branch == nil || st.Branch.Name != "main" || len(st.Changes) != 1 {
		t.Fatalf("status = %+v", st)
	}

	// GET /v1/git/diff
	var diff node.GitDiffResponse
	dresp, err := client.Get("http://daemon/v1/git/diff?repo=" + url.QueryEscape(repo) + "&path=file.txt&staged=0")
	if err != nil {
		t.Fatalf("GET /v1/git/diff: %v", err)
	}
	decErr = json.NewDecoder(dresp.Body).Decode(&diff)
	dresp.Body.Close()
	if dresp.StatusCode != http.StatusOK || decErr != nil {
		t.Fatalf("GET /v1/git/diff = (%d, err=%v)", dresp.StatusCode, decErr)
	}
	if diff.Truncated || !strings.Contains(diff.Diff, "+v2") {
		t.Fatalf("diff = %+v", diff)
	}

	// GET /v1/git/docs
	var docs node.GitDocsResponse
	mdResp, err := client.Get("http://daemon/v1/git/docs?cwd=" + url.QueryEscape(repo))
	if err != nil {
		t.Fatalf("GET /v1/git/docs: %v", err)
	}
	decErr = json.NewDecoder(mdResp.Body).Decode(&docs)
	mdResp.Body.Close()
	if mdResp.StatusCode != http.StatusOK || decErr != nil {
		t.Fatalf("GET /v1/git/docs = (%d, err=%v)", mdResp.StatusCode, decErr)
	}
	if docs.Partial || len(docs.Docs) != 1 || docs.Docs[0].Name != "README.md" {
		t.Fatalf("docs = %+v", docs)
	}
}
