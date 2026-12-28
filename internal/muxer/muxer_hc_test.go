package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/muxer/muxertest"
)

// TestHCProviderRegistry pins hc's registration as a speak-a-core ProtoSource
// provider, its install-picker command, and its nesting-env stripping.
func TestHCProviderRegistry(t *testing.T) {
	t.Parallel()
	found := findProvider(t, "hc")
	if found.kind != kindSpeakCore {
		t.Errorf("hc kind = %q, want %q", found.kind, kindSpeakCore)
	}
	if _, ok := found.Muxer.(ProtoSource); !ok {
		t.Error("hcMuxer does not implement ProtoSource")
	}
	if _, ok := found.Muxer.(UnitFallbacker); !ok {
		t.Error("hcMuxer does not implement UnitFallbacker")
	}
	if got := found.AttachCmd(); got != "hc attach" {
		t.Errorf("hc AttachCmd = %q, want %q", got, "hc attach")
	}
	if got := found.ChildEnv(); got != nil {
		t.Errorf("hc ChildEnv = %v, want nil", got)
	}
	if got := found.Cwd(context.Background(), Query{Shell: "hc attach"}); got != "" {
		t.Errorf("hc Cwd = %q, want empty", got)
	}
	for _, k := range []string{"HC_TERMINAL_ID", "HC_SCOPE", "HC_SOCKET", "HC_SESSION"} {
		if !found.StripEnv(k) || !NestingEnv(k) {
			t.Errorf("NestingEnv/StripEnv(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"TERM_PROGRAM", "OSC7577_TOKEN", "PATH", "HOME"} {
		if found.StripEnv(k) {
			t.Errorf("hc.StripEnv(%q) = true, want false", k)
		}
	}
	if m := Active(context.Background(), Query{Shell: "hc attach"}); m == nil || m.Name() != "hc" {
		t.Errorf("Active(\"hc attach\") = %v, want hc", m)
	}
}

// TestHCTabsViaHub verifies hcMuxer.Tabs reads from the persistent framed
// hcHub with zero CLI subprocess forks, preserves full OSC 7501 state/kind/msg
// across root status + records, prefers live foreground.cwd over initial cwd,
// filters finished terminals, and applies title priority cleanly.
func TestHCTabsViaHub(t *testing.T) {
	dirInit := t.TempDir()
	dirLive := t.TempDir()

	srv := startFakeHCServer(t,
		muxertest.HCTerminal{
			Address: "t1",
			Argv:    []string{"/bin/sh"},
			Cwd:     dirInit,
			State:   "live",
			Status:  &muxertest.HCStatus{State: "working", Msg: "running tests"},
			Records: map[string]muxertest.HCStatus{
				"gate": {State: "blocked", Kind: "permission", Msg: "Allow push?"},
			},
			Foreground: &muxertest.HCForeground{PID: 101, Name: "sh", Cwd: dirLive},
		},
		muxertest.HCTerminal{
			Address: "t4",
			Name:    "worker",
			Title:   "ignored-by-name",
			Cwd:     dirInit,
			State:   "live",
			Status:  &muxertest.HCStatus{State: "working", Msg: "indexing"},
		},
		muxertest.HCTerminal{
			Address: "t5",
			Argv:    []string{"bash"},
			Cwd:     dirInit,
			State:   "live",
		},
		muxertest.HCTerminal{
			Address: "t6",
			Name:    "done-term",
			Cwd:     dirInit,
			State:   "finished",
		},
	)
	withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
	forbidSubprocess(t)

	tabs, cwd, err := (hcMuxer{}).Tabs(context.Background(), Query{Shell: "hc attach", Unit: "t1", NeedCwd: true})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(tabs) != 3 {
		t.Fatalf("len(tabs) = %d, want 3 live terminals: %+v", len(tabs), tabs)
	}
	if cwd != dirLive {
		t.Errorf("cwd = %q, want live foreground cwd %q", cwd, dirLive)
	}

	// t1: blocked/permission/'Allow push?' from folded record, active, live cwd.
	if tabs[0].ID != "t1" || tabs[0].Title != "sh" || tabs[0].Workspace != "" || !tabs[0].Active || tabs[0].paneCwd != dirLive {
		t.Errorf("tab[0] = %+v", tabs[0])
	}
	if tabs[0].Status == nil || tabs[0].Status.State != "blocked" || tabs[0].Status.Kind != "permission" || tabs[0].Status.Msg != "Allow push?" {
		t.Errorf("tab[0].Status = %+v, want blocked/permission/'Allow push?'", tabs[0].Status)
	}

	// t4: explicit Name beats Title; msg preserved.
	if tabs[1].ID != "t4" || tabs[1].Title != "worker" || tabs[1].Active {
		t.Errorf("tab[1] = %+v", tabs[1])
	}
	if tabs[1].Status == nil || tabs[1].Status.State != "working" || tabs[1].Status.Msg != "indexing" {
		t.Errorf("tab[1].Status = %+v, want working/'indexing'", tabs[1].Status)
	}

	// t5: no reported status -> nil.
	if tabs[2].ID != "t5" || tabs[2].Title != "bash" || tabs[2].Status != nil {
		t.Errorf("tab[2] = %+v", tabs[2])
	}
}

// TestHCTabActionsViaHub verifies SelectTab (identity), NewTab (`terminal.run`
// RPC with workspace cwd & harness argv), CloseTab (`terminal.kill` RPC with
// neighbour retargeting), unknown harness rejection, and zero-state startup
// (`hc server start`) when no socket exists and HC_SOCKET is unset.
func TestHCTabActionsViaHub(t *testing.T) {
	work := t.TempDir()
	srv := startFakeHCServer(t,
		muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live"},
		muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live"},
	)
	withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
	forbidSubprocess(t)

	ctx := context.Background()
	hc := Query{Shell: "hc attach", Unit: "t1"}

	// SelectTab is identity.
	next, err := DoTabAction(ctx, hc, TabRequest{Action: "select", ID: "t2"})
	if err != nil || next != "t2" {
		t.Fatalf("select = (%q, %v), want (t2, nil)", next, err)
	}

	// NewTab with valid directory cwd and harness passes cwd and argv.
	next, err = DoTabAction(ctx, hc, TabRequest{Action: "new", Cwd: work, Harness: "claude"})
	if err != nil || next == "" || next == "t1" {
		t.Fatalf("new(claude) = (%q, %v)", next, err)
	}
	// NewTab with empty harness omits argv; non-existent cwd falls back to homeDir.
	next2, err := DoTabAction(ctx, hc, TabRequest{Action: "new", Cwd: "/no/such/hc/cwd"})
	if err != nil || next2 == "" || next2 == next {
		t.Fatalf("new(plain) = (%q, %v)", next2, err)
	}
	// NewTab with harness and prompt passes full interactive argv.
	nextPrompt, err := DoTabAction(ctx, hc, TabRequest{Action: "new", Cwd: work, Harness: "opencode", Prompt: "summarize recent commits"})
	if err != nil || nextPrompt == "" {
		t.Fatalf("new(opencode+prompt) = (%q, %v)", nextPrompt, err)
	}
	// Unknown harness or prompt without harness fails before any RPC.
	if _, err := DoTabAction(ctx, hc, TabRequest{Action: "new", Harness: "unknown-harness"}); err == nil {
		t.Fatal("accepted unknown harness")
	}
	if _, err := DoTabAction(ctx, hc, TabRequest{Action: "new", Prompt: "hello"}); err == nil {
		t.Fatal("accepted prompt without harness")
	}

	runReqs := srv.RunReqs()
	if len(runReqs) != 3 {
		t.Fatalf("runReqs = %d, want 3", len(runReqs))
	}
	r0, r1, r2 := runReqs[0], runReqs[1], runReqs[2]

	if r0["cwd"] != work {
		t.Errorf("run[0].cwd = %v, want %q", r0["cwd"], work)
	}
	if argv, ok := r0["argv"].([]any); !ok || len(argv) != 1 || argv[0] != "claude" {
		t.Errorf("run[0].argv = %#v, want [claude]", r0["argv"])
	}
	if r1["cwd"] == work {
		t.Errorf("run[1].cwd = %v, must ignore Workspace and fall back to homeDir", r1["cwd"])
	}
	if _, hasArgv := r1["argv"]; hasArgv {
		t.Errorf("run[1] unexpectedly set argv = %#v", r1["argv"])
	}
	if argv, ok := r2["argv"].([]any); !ok || len(argv) != 3 || argv[0] != "opencode" || argv[1] != "--prompt" || argv[2] != "summarize recent commits" {
		t.Errorf("run[2].argv = %#v, want [opencode --prompt summarize recent commits]", r2["argv"])
	}

	// CloseTab of non-active preserves q.unit.
	nextClose, err := DoTabAction(ctx, hc, TabRequest{Action: "close", ID: next2})
	if err != nil || nextClose != "t1" {
		t.Fatalf("close non-active = (%q, %v), want (t1, nil)", nextClose, err)
	}
	// CloseTab of active returns surviving neighbour t2.
	nextClose, err = DoTabAction(ctx, hc, TabRequest{Action: "close", ID: "t1"})
	if err != nil || nextClose != "t2" {
		t.Fatalf("close active = (%q, %v), want (t2, nil)", nextClose, err)
	}
}

// TestHCEnsureAttachUnit verifies EnsureAttachUnit creates one terminal via
// RPC when none exist, is a no-op when live terminals already exist, returns ""
// (in-process ProtoSource attach), and starts the core once via `hc server
// start` when no socket exists yet and HC_SOCKET is unset.
func TestHCEnsureAttachUnit(t *testing.T) {
	t.Run("zero live terminals creates one via RPC", func(t *testing.T) {
		srv := startFakeHCServer(t)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "hc attach"})
		if err != nil || got != "" {
			t.Fatalf("EnsureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		tabs, _, err := (hcMuxer{}).Tabs(context.Background(), Query{Shell: "hc attach"})
		if err != nil || len(tabs) != 1 {
			t.Fatalf("Tabs after ensure = (%+v, %v), want 1 terminal", tabs, err)
		}

		// Second call does not create another terminal.
		if got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "hc attach"}); err != nil || got != "" {
			t.Fatalf("second EnsureAttachUnit = (%q, %v)", got, err)
		}
		if runs := len(srv.RunReqs()); runs != 1 {
			t.Errorf("terminal.run calls = %d, want 1", runs)
		}
	})

	t.Run("zero-state starts core via hc server start when HC_SOCKET unset", func(t *testing.T) {
		tmp := t.TempDir()
		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + tmp,
			"XDG_STATE_HOME=" + filepath.Join(tmp, "state"),
			"HC_SESSION=boot",
		})
		var started []string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			started = append(started, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			return nil, errors.New("stubbed start")
		})
		_, _ = (hcMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "hc attach"})
		if len(started) != 1 || started[0] != "hc server start" {
			t.Fatalf("zero-state commands = %v, want [hc server start]", started)
		}
	})

	t.Run("stale state socket triggers hc server start and attaches to live server", func(t *testing.T) {
		tmp := shortTempDir(t, "hc-att-stale-*")
		runDir := filepath.Join(tmp, "run")
		homeDir := filepath.Join(tmp, "home")
		createStaleSocket(t, filepath.Join(homeDir, ".local", "state", "herdr-core", "att-stale", "att-stale.sock"))
		runSock := filepath.Join(runDir, "herdr-core", "att-stale.sock")
		t.Cleanup(func() { closeHCHub(runSock) })

		withEnviron(t, []string{
			"XDG_RUNTIME_DIR=" + runDir,
			"HOME=" + homeDir,
			"HC_SESSION=att-stale",
		})
		var started []string
		var srv *muxertest.FakeHCServer
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			started = append(started, strings.TrimSpace(name+" "+strings.Join(args, " ")))
			srv = startFakeHCServer(t)
			if err := os.MkdirAll(filepath.Dir(runSock), 0o755); err != nil {
				return nil, err
			}
			if err := os.Symlink(srv.SockPath, runSock); err != nil {
				return nil, err
			}
			return nil, nil
		})

		ctx := context.Background()
		got, err := (hcMuxer{}).ensureAttachUnit(ctx, Query{Shell: "hc attach"})
		if err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if len(started) != 1 || started[0] != "hc server start" {
			t.Fatalf("commands = %v, want [hc server start]", started)
		}
		tabs, _, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach"})
		if err != nil || len(tabs) != 1 {
			t.Fatalf("Tabs after stale-socket autostart = (%+v, %v), want 1 terminal", tabs, err)
		}
	})
}

// TestHCSocketSwitchAcrossCandidates verifies hcMuxer (Tabs, Source, NewTab)
// and hcHubFor do not get pinned to a dead/stale socket when herdr-core stops
// at one candidate path and restarts at another (and back again).
func TestHCSocketSwitchAcrossCandidates(t *testing.T) {
	tmp := shortTempDir(t, "hc-sw-*")
	runDir := filepath.Join(tmp, "run")
	stateDir := filepath.Join(tmp, "state")
	runSock := filepath.Join(runDir, "herdr-core", "switch.sock")
	stateSock := filepath.Join(stateDir, "herdr-core", "switch", "switch.sock")
	t.Cleanup(func() {
		closeHCHub(runSock)
		closeHCHub(stateSock)
	})
	withEnviron(t, []string{
		"XDG_RUNTIME_DIR=" + runDir,
		"XDG_STATE_HOME=" + stateDir,
		"HC_SESSION=switch",
	})

	ctx := context.Background()
	q := Query{Shell: "hc attach", Cols: 80, Rows: 24}

	// Phase 1: live server at XDG_STATE_HOME socket.
	srv1 := startFakeHCServer(t, muxertest.HCTerminal{Address: "t-state-1", Argv: []string{"sh"}, State: "live"})
	if err := os.MkdirAll(filepath.Dir(stateSock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(srv1.SockPath, stateSock); err != nil {
		t.Fatal(err)
	}
	tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
	if err != nil || len(tabs) != 1 || tabs[0].ID != "t-state-1" {
		t.Fatalf("phase 1 Tabs = (%+v, %v), want [t-state-1]", tabs, err)
	}

	// Phase 2: srv1 stops leaving stale stateSock; srv2 starts at runSock.
	srv1.Close()
	_ = os.Remove(stateSock)
	createStaleSocket(t, stateSock)

	srv2 := startFakeHCServer(t, muxertest.HCTerminal{Address: "t-run-2", Argv: []string{"sh"}, State: "live"})
	if err := os.MkdirAll(filepath.Dir(runSock), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(srv2.SockPath, runSock); err != nil {
		t.Fatal(err)
	}
	tabs, _, err = (hcMuxer{}).Tabs(ctx, q)
	if err != nil || len(tabs) != 1 || tabs[0].ID != "t-run-2" {
		t.Fatalf("phase 2 Tabs = (%+v, %v), want [t-run-2]", tabs, err)
	}
	stream, err := (hcMuxer{}).Source(ctx, q, "t-run-2")
	if err != nil {
		t.Fatalf("phase 2 Source = %v", err)
	}
	_ = stream.Close()

	// Phase 3: srv2 stops leaving stale runSock; srv3 restarts at stateSock
	// (reusing the previously cached hcHub key for stateSock).
	srv2.Close()
	_ = os.Remove(runSock)
	createStaleSocket(t, runSock)

	srv3 := startFakeHCServer(t, muxertest.HCTerminal{Address: "t-state-3", Argv: []string{"sh"}, State: "live"})
	_ = os.Remove(stateSock)
	if err := os.Symlink(srv3.SockPath, stateSock); err != nil {
		t.Fatal(err)
	}
	tabs, _, err = (hcMuxer{}).Tabs(ctx, q)
	if err != nil || len(tabs) != 1 || tabs[0].ID != "t-state-3" {
		t.Fatalf("phase 3 Tabs = (%+v, %v), want [t-state-3]", tabs, err)
	}

	// Phase 4: srv3 stops leaving only stale sockets; NewTab auto-starts srv4.
	srv3.Close()
	_ = os.Remove(stateSock)
	createStaleSocket(t, stateSock)
	var started []string
	withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
		started = append(started, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		srv4 := startFakeHCServer(t)
		_ = os.Remove(runSock)
		if err := os.Symlink(srv4.SockPath, runSock); err != nil {
			return nil, err
		}
		return nil, nil
	})
	id, err := (hcMuxer{}).NewTab(ctx, q, NewTabOpts{})
	if err != nil || id == "" {
		t.Fatalf("phase 4 NewTab = (%q, %v), want created terminal id", id, err)
	}
	if len(started) != 1 || started[0] != "hc server start" {
		t.Fatalf("phase 4 commands = %v, want [hc server start]", started)
	}
}

func TestHCRichStatusTitleProgressSinceAndApp(t *testing.T) {
	workDir := filepath.Join(t.TempDir(), "api")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	resetTabStatusMemory()
	t.Cleanup(resetTabStatusMemory)

	p65 := uint8(65)
	pBad := uint8(105)
	statusMs := uint64(time.Date(2026, 12, 6, 7, 30, 15, 456000000, time.UTC).UnixMilli())

	srv := startFakeHCServer(t,
		muxertest.HCTerminal{
			Address:  "t1",
			Title:    "old osc title",
			Agent:    "bash",
			Cwd:      workDir,
			State:    "live",
			StatusMs: &statusMs,
			Status: &muxertest.HCStatus{
				State:    "working",
				Msg:      "Running tests",
				App:      "claude",
				Title:    "Fix login race",
				Progress: &p65,
			},
		},
		muxertest.HCTerminal{
			Address: "t2",
			Name:    "deploy",
			Agent:   "codex",
			Cwd:     workDir,
			State:   "live",
			Status: &muxertest.HCStatus{
				State:    "working",
				Title:    "Ignored by explicit Name",
				Progress: &pBad,
			},
		},
	)
	withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})

	tabs, _, err := Tabs(context.Background(), hcMuxer{}, Query{Shell: "hc attach"})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}

	if tabs[0].Title != "Fix login race" || tabs[0].App != "claude" || tabs[0].Workspace != "" || tabs[0].WorkspaceLabel != "" || tabs[0].CwdLabel != "api" {
		t.Errorf("tab[0] = (title=%q app=%q ws=%q wsLabel=%q cwdLabel=%q)", tabs[0].Title, tabs[0].App, tabs[0].Workspace, tabs[0].WorkspaceLabel, tabs[0].CwdLabel)
	}
	if tabs[0].Status == nil || tabs[0].Status.Progress == nil || *tabs[0].Status.Progress != 65 || tabs[0].Status.Since != "2026-12-06T07:30:15Z" {
		t.Errorf("tab[0].Status = %+v, want Progress=65 Since=2026-12-06T07:30:15Z", tabs[0].Status)
	}

	if tabs[1].Title != "deploy" || tabs[1].App != "codex" || tabs[1].Workspace != "" || tabs[1].WorkspaceLabel != "" || tabs[1].CwdLabel != "api" {
		t.Errorf("tab[1] = (title=%q app=%q ws=%q wsLabel=%q cwdLabel=%q)", tabs[1].Title, tabs[1].App, tabs[1].Workspace, tabs[1].WorkspaceLabel, tabs[1].CwdLabel)
	}
	if tabs[1].Status == nil || tabs[1].Status.Progress != nil {
		t.Errorf("tab[1].Status = %+v, want Progress=nil for out-of-range 105", tabs[1].Status)
	}
}

// ── Live herdr-core integration tests (folded from hc_live_test.go) ──────────

func startDisposableHCServer(t *testing.T) (sockPath string, hcEnv []string) {
	t.Helper()
	_, sockPath, hcEnv = muxertest.StartDisposableHCServer(t)
	t.Cleanup(func() { closeHCHub(sockPath) })
	withEnviron(t, hcEnv)
	return sockPath, hcEnv
}

func hcLiveRunTerminal(t *testing.T, sockPath, cwd string, argv []string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, err := hcConnect(ctx, sockPath, nil)
	if err != nil {
		t.Fatalf("hcConnect: %v", err)
	}
	defer conn.Close()
	params := map[string]any{"cwd": cwd}
	if len(argv) > 0 {
		params["argv"] = argv
	}
	raw, err := conn.Call(ctx, "terminal.run", params)
	if err != nil {
		t.Fatalf("terminal.run: %v", err)
	}
	var res hcTerminal
	if err := json.Unmarshal(raw, &res); err != nil || res.Address == "" {
		t.Fatalf("decode terminal.run: %v (%s)", err, string(raw))
	}
	return res.Address
}

func hcLiveGetSize(t *testing.T, conn *hcConn, tid string) (uint16, uint16) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	raw, err := conn.Call(ctx, "terminal.get", map[string]any{"terminal": tid})
	if err != nil {
		t.Fatalf("terminal.get(%s): %v", tid, err)
	}
	var res hcTerminal
	if err := json.Unmarshal(raw, &res); err != nil {
		t.Fatalf("decode terminal.get: %v", err)
	}
	return res.Cols, res.Rows
}

func waitHCSize(t *testing.T, conn *hcConn, tid string, wantCols, wantRows uint16) {
	t.Helper()
	eventually(t, 3*time.Second, fmt.Sprintf("terminal %s size %dx%d", tid, wantCols, wantRows), func() bool {
		c, r := hcLiveGetSize(t, conn, tid)
		return c == wantCols && r == wantRows
	})
}

func TestHCLiveHubAndEvents(t *testing.T) {
	if os.Getenv("TUNN_HC_LIVE") != "1" {
		t.Skip("set TUNN_HC_LIVE=1 to run live hc integration tests")
	}
	sockPath, _ := startDisposableHCServer(t)
	ctx := context.Background()

	workDir := t.TempDir()
	subDir := filepath.Join(workDir, "sub")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}

	// Verify NewTab creates a terminal in workDir via RPC and appears in Tabs.
	tNew, err := (hcMuxer{}).NewTab(ctx, Query{Shell: "hc attach"}, NewTabOpts{Cwd: workDir})
	if err != nil || tNew == "" {
		t.Fatalf("NewTab = (%q, %v)", tNew, err)
	}

	// Spawn a second terminal that sets OSC 0 title, OSC 7501 blocked/permission
	// status, and cd's into subDir so foreground.cwd updates live.
	cmd := fmt.Sprintf(
		`cd %q && printf '\033]0;live-title\007\033]7501;state=blocked:kind=permission:msg=Allow tool?\007' && sleep 30`,
		subDir,
	)
	tEv := hcLiveRunTerminal(t, sockPath, workDir, []string{"/bin/sh", "-c", cmd})

	eventually(t, 5*time.Second, fmt.Sprintf("live events on %s (title=live-title blocked/permission cwd=%q)", tEv, subDir), func() bool {
		tabs, cwd, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach", Unit: tEv, NeedCwd: true})
		if err != nil {
			t.Fatalf("Tabs: %v", err)
		}
		for i := range tabs {
			if tabs[i].ID == tEv {
				return tabs[i].Title == "live-title" &&
					tabs[i].Status != nil && tabs[i].Status.State == "blocked" && tabs[i].Status.Kind == "permission" &&
					cwd == subDir
			}
		}
		return false
	})

	// CloseTab kills tEv and returns surviving neighbour tNew.
	next, err := (hcMuxer{}).CloseTab(ctx, Query{Shell: "hc attach", Unit: tEv}, tEv)
	if err != nil || next != tNew {
		t.Fatalf("CloseTab(%s) = (%q, %v), want (%q, nil)", tEv, next, err, tNew)
	}

	// Finished terminal disappears from Tabs.
	tabs, _, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach", Unit: tNew})
	if err != nil {
		t.Fatalf("Tabs after close: %v", err)
	}
	if len(tabs) != 1 || tabs[0].ID != tNew {
		t.Fatalf("Tabs after close = %+v, want only %s", tabs, tNew)
	}
}

func TestHCLiveMultiViewerFocusOwnership(t *testing.T) {
	if os.Getenv("TUNN_HC_LIVE") != "1" {
		t.Skip("set TUNN_HC_LIVE=1 to run live hc integration tests")
	}
	sockPath, _ := startDisposableHCServer(t)
	ctx := context.Background()
	workDir := t.TempDir()

	tid := hcLiveRunTerminal(t, sockPath, workDir, []string{"/bin/sh", "-c", "sleep 60"})

	// Competing viewer V1 (simulating a desktop client) attaches at 100x30 and focuses.
	v1, err := hcConnect(ctx, sockPath, nil)
	if err != nil {
		t.Fatalf("v1 connect: %v", err)
	}
	defer v1.Close()
	raw, err := v1.Call(ctx, "terminal.attach", map[string]any{
		"terminal": tid,
		"cols":     100,
		"rows":     30,
	})
	if err != nil {
		t.Fatalf("v1 attach: %v", err)
	}
	var ar struct {
		Channel uint32 `json:"channel"`
	}
	if err := json.Unmarshal(raw, &ar); err != nil || ar.Channel == 0 {
		t.Fatalf("v1 decode attach: %v (%s)", err, string(raw))
	}
	if err := v1.SendFrame(ar.Channel, hcFrameFocus, []byte{1}); err != nil {
		t.Fatalf("v1 FOCUS(1): %v", err)
	}
	waitHCSize(t, v1, tid, 100, 30)

	// hcStream V2 attaches passively at 60x20 (resumed=true) -> must NOT hijack V1!
	v2, err := openHCStream(ctx, sockPath, tid, 60, 20, 8, 16)
	if err != nil {
		t.Fatalf("v2 openHCStream: %v", err)
	}
	defer v2.Close()

	// Matching initial ResizePixels (as runProto calls right after source) is a no-op.
	if err := v2.ResizePixels(60, 20, 8, 16); err != nil {
		t.Fatalf("v2 ResizePixels(same): %v", err)
	}
	time.Sleep(150 * time.Millisecond)
	if c, r := hcLiveGetSize(t, v1, tid); c != 100 || r != 30 {
		t.Fatalf("passive attach + same-dims ResizePixels disrupted V1: got %dx%d, want 100x30", c, r)
	}

	// V2 Focus() claims 60x20.
	if err := v2.Focus(); err != nil {
		t.Fatalf("v2 Focus: %v", err)
	}
	waitHCSize(t, v1, tid, 60, 20)

	// V2 Blur() + V1 FOCUS(1) restores 100x30.
	if err := v2.Blur(); err != nil {
		t.Fatalf("v2 Blur: %v", err)
	}
	if err := v1.SendFrame(ar.Channel, hcFrameFocus, []byte{1}); err != nil {
		t.Fatalf("v1 FOCUS(1) reclaim: %v", err)
	}
	waitHCSize(t, v1, tid, 100, 30)

	// V2 typing DATA dynamically reclaims 60x20.
	if _, err := v2.Write([]byte(" ")); err != nil {
		t.Fatalf("v2 Write: %v", err)
	}
	waitHCSize(t, v1, tid, 60, 20)

	// V2 Close() sends empty CLOSE and immediately restores V1's 100x30.
	if err := v2.Close(); err != nil {
		t.Fatalf("v2 Close: %v", err)
	}
	waitHCSize(t, v1, tid, 100, 30)
}

func TestHCLiveStaleSocketAutostart(t *testing.T) {
	if os.Getenv("TUNN_HC_LIVE") != "1" {
		t.Skip("set TUNN_HC_LIVE=1 to run live hc integration tests")
	}
	hcBin := muxertest.FindHCBinary(t)
	tmpDir := shortTempDir(t, "hc-s-*")
	runDir := filepath.Join(tmpDir, "r")
	stateDir := filepath.Join(tmpDir, "s")
	cfgDir := filepath.Join(tmpDir, "c")
	for _, d := range []string{runDir, stateDir, cfgDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatalf("MkdirAll(%s): %v", d, err)
		}
	}
	sessName := "sl-" + strings.TrimPrefix(filepath.Base(tmpDir), "hc-s-")
	staleStateSock := filepath.Join(stateDir, "herdr-core", sessName, sessName+".sock")
	wantRunSock := filepath.Join(runDir, "herdr-core", sessName+".sock")
	createStaleSocket(t, staleStateSock)

	var baseEnv []string
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "HC_") || k == "XDG_RUNTIME_DIR" || k == "XDG_STATE_HOME" || k == "XDG_CONFIG_HOME" {
			continue
		}
		baseEnv = append(baseEnv, kv)
	}
	hcEnv := append(baseEnv,
		"HC_SESSION="+sessName,
		"XDG_RUNTIME_DIR="+runDir,
		"XDG_STATE_HOME="+stateDir,
		"XDG_CONFIG_HOME="+cfgDir,
	)
	t.Cleanup(func() {
		closeHCHub(wantRunSock)
		closeHCHub(staleStateSock)
		stopCmd := exec.Command(hcBin, "server", "stop")
		stopCmd.Env = hcEnv
		_ = stopCmd.Run()
	})

	withEnviron(t, hcEnv)
	withRunDir(t, func(ctx context.Context, dir, name string, args ...string) ([]byte, error) {
		if name == "hc" {
			name = hcBin
		}
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Env = hcEnv
		if dir != "" {
			cmd.Dir = dir
		}
		return cmd.Output()
	})

	// Before autostart, hcSocketPath must ignore the stale state socket.
	if got, err := hcSocketPath(); err == nil {
		t.Fatalf("hcSocketPath() before start = %q, want error", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sock, err := hcEnsureSocket(ctx)
	if err != nil {
		t.Fatalf("hcEnsureSocket() error = %v", err)
	}
	if sock != wantRunSock {
		t.Fatalf("hcEnsureSocket() = %q, want %q", sock, wantRunSock)
	}

	// Repeated liveness probes and hub operations succeed cleanly on real herdr-core.
	if got, err := (hcMuxer{}).ensureAttachUnit(ctx, Query{Shell: "hc attach"}); err != nil || got != "" {
		t.Fatalf("ensureAttachUnit = (%q, %v)", got, err)
	}
	tabs, _, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach"})
	if err != nil || len(tabs) == 0 {
		t.Fatalf("Tabs after live autostart = (%+v, %v), want >= 1 live terminal", tabs, err)
	}
	for i := 0; i < 3; i++ {
		if p, err := hcSocketPath(); err != nil || p != wantRunSock {
			t.Fatalf("probe %d hcSocketPath() = (%q, %v), want (%q, nil)", i, p, err, wantRunSock)
		}
	}
}
