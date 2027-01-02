package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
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

	sp := map[string]string{"herdr.space": "sp1"}
	srv := startFakeHCServer(t,
		muxertest.HCTerminal{
			Address: "t1",
			Argv:    []string{"/bin/sh"},
			Cwd:     dirInit,
			State:   "live",
			Labels:  sp,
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
			Labels:  sp,
			Status:  &muxertest.HCStatus{State: "working", Msg: "indexing"},
		},
		muxertest.HCTerminal{
			Address: "t5",
			Argv:    []string{"bash"},
			Cwd:     dirInit,
			State:   "live",
			Labels:  sp,
		},
		muxertest.HCTerminal{
			Address: "t6",
			Name:    "done-term",
			Cwd:     dirInit,
			State:   "finished",
			Labels:  sp,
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
	if tabs[0].ID != "t1" || tabs[0].Title != "sh" || tabs[0].Workspace != "sp1" || !tabs[0].Active || tabs[0].paneCwd != dirLive {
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
		muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
		muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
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
	srv1 := startFakeHCServer(t, muxertest.HCTerminal{Address: "t-state-1", Argv: []string{"sh"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}})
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

	srv2 := startFakeHCServer(t, muxertest.HCTerminal{Address: "t-run-2", Argv: []string{"sh"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}})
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
	runHub := hcHubFor(runSock)
	runHub.mu.Lock()
	runConn := runHub.conn
	runHub.mu.Unlock()
	srv2.Close()
	if runConn != nil {
		waitClosed(t, runConn.done, "runSock hub to observe srv2 close")
	}
	_ = os.Remove(runSock)
	createStaleSocket(t, runSock)

	srv3 := startFakeHCServer(t, muxertest.HCTerminal{Address: "t-state-3", Argv: []string{"sh"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}})
	_ = os.Remove(stateSock)
	if err := os.Symlink(srv3.SockPath, stateSock); err != nil {
		t.Fatal(err)
	}
	tabs, _, err = (hcMuxer{}).Tabs(ctx, q)
	if err != nil || len(tabs) != 1 || tabs[0].ID != "t-state-3" {
		t.Fatalf("phase 3 Tabs = (%+v, %v), want [t-state-3]", tabs, err)
	}

	// Phase 4: srv3 stops leaving only stale sockets; NewTab auto-starts srv4.
	stateHub := hcHubFor(stateSock)
	stateHub.mu.Lock()
	stateConn := stateHub.conn
	stateHub.mu.Unlock()
	srv3.Close()
	if stateConn != nil {
		waitClosed(t, stateConn.done, "stateSock hub to observe srv3 close")
	}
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

	sp := map[string]string{"herdr.space": "sp1"}
	srv := startFakeHCServer(t,
		muxertest.HCTerminal{
			Address:  "t1",
			Title:    "old osc title",
			Agent:    "bash",
			Cwd:      workDir,
			State:    "live",
			Labels:   sp,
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
			Labels:  sp,
			Status: &muxertest.HCStatus{
				State:    "working",
				Title:    "Ignored by explicit Name",
				Progress: &pBad,
			},
		},
	)
	srv.SetDoc("herdr-app", 1, map[string]any{
		"spaces": []map[string]any{{"id": "sp1", "name": "Work"}},
	})
	withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})

	tabs, _, err := Tabs(context.Background(), hcMuxer{}, Query{Shell: "hc attach"})
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}

	if tabs[0].Title != "Fix login race" || tabs[0].App != "claude" || tabs[0].Workspace != "sp1" || tabs[0].WorkspaceLabel != "Work" || tabs[0].CwdLabel != "api" {
		t.Errorf("tab[0] = (title=%q app=%q ws=%q wsLabel=%q cwdLabel=%q)", tabs[0].Title, tabs[0].App, tabs[0].Workspace, tabs[0].WorkspaceLabel, tabs[0].CwdLabel)
	}
	if tabs[0].Status == nil || tabs[0].Status.Progress == nil || *tabs[0].Status.Progress != 65 || tabs[0].Status.Since != "2026-12-06T07:30:15Z" {
		t.Errorf("tab[0].Status = %+v, want Progress=65 Since=2026-12-06T07:30:15Z", tabs[0].Status)
	}

	if tabs[1].Title != "deploy" || tabs[1].App != "codex" || tabs[1].Workspace != "sp1" || tabs[1].WorkspaceLabel != "Work" || tabs[1].CwdLabel != "api" {
		t.Errorf("tab[1] = (title=%q app=%q ws=%q wsLabel=%q cwdLabel=%q)", tabs[1].Title, tabs[1].App, tabs[1].Workspace, tabs[1].WorkspaceLabel, tabs[1].CwdLabel)
	}
	if tabs[1].Status == nil || tabs[1].Status.Progress != nil {
		t.Errorf("tab[1].Status = %+v, want Progress=nil for out-of-range 105", tabs[1].Status)
	}
}

// TestHCWorkspaceLabelMapping verifies opt-in labels["workspace"] visibility,
// path-like label rejection, live labels events promoting/hiding terminals,
// NewTab custom workspace vs auto-space placement, and same-workspace CloseTab
// / FallbackUnit neighbour selection.
func TestHCWorkspaceLabelMapping(t *testing.T) {
	herdrSpaceIDRE := regexp.MustCompile(`^sp[0-9a-f]{32}$`)
	herdrTabIDRE := regexp.MustCompile(`^tb[0-9a-f]{32}$`)

	t.Run("unlabeled and path-like terminals stay hidden", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"where": "local", "fct": "job"}},
			muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live"},
			muxertest.HCTerminal{Address: "t3", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "/tmp/work"}},
			muxertest.HCTerminal{Address: "t4", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "~"}},
			muxertest.HCTerminal{Address: "t5", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "~/dev"}},
			muxertest.HCTerminal{Address: "t6", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "   "}},
			muxertest.HCTerminal{Address: "t7", Argv: []string{"bash"}, State: "finished", Labels: map[string]string{"workspace": "fct-jobs"}},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		tabs, _, err := (hcMuxer{}).Tabs(context.Background(), Query{Shell: "hc attach", Unit: "t1"})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		if len(tabs) != 0 {
			t.Fatalf("len(tabs) = %d, want 0 (unlabeled/invalid hidden): %+v", len(tabs), tabs)
		}
	})

	t.Run("only valid workspace-labeled terminals appear while unlabeled stay hidden", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live"},
			muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": " fct-jobs "}},
			muxertest.HCTerminal{Address: "t3", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "/tmp/work"}},
			muxertest.HCTerminal{Address: "t4", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "ops"}},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		tabs, _, err := (hcMuxer{}).Tabs(context.Background(), Query{Shell: "hc attach", Unit: "t2"})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		want := []struct {
			id string
			ws string
		}{
			{"t2", "fct-jobs"},
			{"t4", "ops"},
		}
		if len(tabs) != len(want) {
			t.Fatalf("len(tabs) = %d, want %d: %+v", len(tabs), len(want), tabs)
		}
		for i, w := range want {
			if tabs[i].ID != w.id || tabs[i].Workspace != w.ws || tabs[i].WorkspaceLabel != w.ws {
				t.Errorf("tab[%d] = (id=%q ws=%q wsLabel=%q), want (id=%q ws=%q)", i, tabs[i].ID, tabs[i].Workspace, tabs[i].WorkspaceLabel, w.id, w.ws)
			}
		}
	})

	t.Run("live labels event dynamically promotes, updates, and hides terminals", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live"},
			muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live"},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach", Unit: "t2"}

		// Initially both terminals are unlabeled and hidden.
		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 0 {
			t.Fatalf("initial Tabs = (%+v, %v), want 0 hidden tabs", tabs, err)
		}

		// Wrapped {"labels": {"workspace": "fct-jobs"}} promotes t2 into Tabs.
		srv.BroadcastEvent(1, "labels", "t2", map[string]any{
			"labels": map[string]string{"workspace": "fct-jobs"},
		})
		eventually(t, 2*time.Second, "labels event promotes t2", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 1 &&
				tabs[0].ID == "t2" && tabs[0].Workspace == "fct-jobs" && tabs[0].WorkspaceLabel == "fct-jobs"
		})

		// Raw map event updates t2 to a different workspace.
		srv.BroadcastEvent(2, "labels", "t2", map[string]string{"workspace": "review"})
		eventually(t, 2*time.Second, "raw labels event updates workspace", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 1 &&
				tabs[0].ID == "t2" && tabs[0].Workspace == "review" && tabs[0].WorkspaceLabel == "review"
		})

		// Clearing labels hides t2 again.
		srv.BroadcastEvent(3, "labels", "t2", map[string]any{"labels": map[string]string{}})
		eventually(t, 2*time.Second, "clearing labels hides t2 again", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 0
		})
	})

	t.Run("NewTab forwards custom workspace and auto-assigns herdr.space for default or invalid", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live"},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach", Unit: "t1"}

		idWS, err := DoTabAction(ctx, q, TabRequest{Action: "new", Workspace: " fct-jobs "})
		if err != nil || idWS == "" {
			t.Fatalf("new(fct-jobs) = (%q, %v)", idWS, err)
		}
		idMain, err := DoTabAction(ctx, q, TabRequest{Action: "new", Workspace: "main"})
		if err != nil || idMain == "" {
			t.Fatalf("new(main) = (%q, %v)", idMain, err)
		}
		idEmpty, err := DoTabAction(ctx, q, TabRequest{Action: "new", Workspace: ""})
		if err != nil || idEmpty == "" {
			t.Fatalf("new(empty) = (%q, %v)", idEmpty, err)
		}
		idPath, err := DoTabAction(ctx, q, TabRequest{Action: "new", Workspace: "/tmp/work"})
		if err != nil || idPath == "" {
			t.Fatalf("new(path) = (%q, %v)", idPath, err)
		}

		runReqs := srv.RunReqs()
		if len(runReqs) != 4 {
			t.Fatalf("len(runReqs) = %d, want 4", len(runReqs))
		}
		// Custom workspace fct-jobs stays Tunn-only (no keep, no herdr.space).
		if _, hasKeep := runReqs[0]["keep"]; hasKeep {
			t.Errorf("run[0] (fct-jobs) unexpectedly set keep = %#v", runReqs[0]["keep"])
		}
		labels0, ok := runReqs[0]["labels"].(map[string]any)
		if !ok || labels0["workspace"] != "fct-jobs" || len(labels0) != 1 {
			t.Errorf("run[0].labels = %#v, want map[workspace:fct-jobs]", runReqs[0]["labels"])
		}

		// "main", "", and path-like mint a fresh sp<32-hex> on run[1] and reuse it on run[2..3].
		mintedSpace := ""
		for i := 1; i < 4; i++ {
			if keep, _ := runReqs[i]["keep"].(bool); !keep {
				t.Errorf("run[%d].keep = %#v, want true", i, runReqs[i]["keep"])
			}
			lbls, ok := runReqs[i]["labels"].(map[string]any)
			if !ok {
				t.Fatalf("run[%d].labels = %#v, want map", i, runReqs[i]["labels"])
			}
			sp, _ := lbls["herdr.space"].(string)
			tb, _ := lbls["herdr.tab"].(string)
			if !herdrSpaceIDRE.MatchString(sp) {
				t.Errorf("run[%d].labels[herdr.space] = %q, want match %s", i, sp, herdrSpaceIDRE)
			}
			if !herdrTabIDRE.MatchString(tb) {
				t.Errorf("run[%d].labels[herdr.tab] = %q, want match %s", i, tb, herdrTabIDRE)
			}
			if mintedSpace == "" {
				mintedSpace = sp
			} else if sp != mintedSpace {
				t.Errorf("run[%d] minted new space %q instead of reusing %q", i, sp, mintedSpace)
			}
		}

		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		// Unlabeled t1 stays hidden; the 4 created terminals appear.
		if len(tabs) != 4 {
			t.Fatalf("len(tabs) = %d, want 4: %+v", len(tabs), tabs)
		}
		gotWS := make(map[string]string, len(tabs))
		for _, tab := range tabs {
			gotWS[tab.ID] = tab.Workspace
		}
		if gotWS[idWS] != "fct-jobs" {
			t.Errorf("tab %s Workspace = %q, want fct-jobs", idWS, gotWS[idWS])
		}
		for _, id := range []string{idMain, idEmpty, idPath} {
			if gotWS[id] != mintedSpace {
				t.Errorf("tab %s Workspace = %q, want %q", id, gotWS[id], mintedSpace)
			}
		}
	})

	t.Run("CloseTab prefers same-workspace neighbour and skips hidden workers", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "spMain"}},
			muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "fct-jobs"}},
			muxertest.HCTerminal{Address: "t-bg", Argv: []string{"bash"}, State: "live"},
			muxertest.HCTerminal{Address: "t3", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "spMain"}},
			muxertest.HCTerminal{Address: "t4", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "fct-jobs"}},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()

		// Closing active t2 (fct-jobs) skips t-bg and t3 (spMain) and picks t4 (fct-jobs).
		next, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t2"}, TabRequest{Action: "close", ID: "t2"})
		if err != nil || next != "t4" {
			t.Fatalf("close t2 = (%q, %v), want (t4, nil)", next, err)
		}

		// Closing active t4 (last fct-jobs terminal) falls back to surviving visible neighbour t3 (never t-bg).
		next, err = DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t4"}, TabRequest{Action: "close", ID: "t4"})
		if err != nil || next != "t3" {
			t.Fatalf("close t4 = (%q, %v), want (t3, nil)", next, err)
		}
	})

	t.Run("FallbackUnit prefers same-workspace neighbour, preserves position, and skips hidden workers", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "fct-jobs"}},
			muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "spMain"}},
			muxertest.HCTerminal{Address: "t3", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "fct-jobs"}},
			muxertest.HCTerminal{Address: "t-bg", Argv: []string{"bash"}, State: "live"},
			muxertest.HCTerminal{Address: "t4", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "spMain"}},
			muxertest.HCTerminal{Address: "t5", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "fct-jobs"}},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach", Unit: "t3"}
		// Prime hub connection so events arrive before FallbackUnit calls.
		if _, _, err := (hcMuxer{}).Tabs(ctx, q); err != nil {
			t.Fatalf("prime Tabs: %v", err)
		}

		// t3 exits: keeps position among fct-jobs [t1, t3, t5] -> picks t5 (not t1, t-bg, or t4).
		srv.FinishTerminal("t3")
		eventually(t, 2*time.Second, "t3 finished", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 4
		})
		if got := (hcMuxer{}).FallbackUnit(ctx, q, "t3"); got != "t5" {
			t.Fatalf("FallbackUnit(t3) = %q, want t5", got)
		}

		// t5 exits: picks remaining fct-jobs terminal t1.
		srv.FinishTerminal("t5")
		eventually(t, 2*time.Second, "t5 finished", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 3
		})
		if got := (hcMuxer{}).FallbackUnit(ctx, q, "t5"); got != "t1" {
			t.Fatalf("FallbackUnit(t5) = %q, want t1", got)
		}

		// t1 (last fct-jobs) exits: falls back to surviving visible terminal t2 (never t-bg).
		srv.FinishTerminal("t1")
		eventually(t, 2*time.Second, "t1 finished", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 2
		})
		if got := (hcMuxer{}).FallbackUnit(ctx, q, "t1"); got != "t2" {
			t.Fatalf("FallbackUnit(t1) = %q, want t2", got)
		}
	})
}

// TestHCHerdrSpaceInterop verifies Herdr.app's opt-in space model: hiding
// unlabeled background workers across all visibility APIs, live label
// promotion, read-only "herdr-app" document caching and label fallback chain,
// live doc events, doc space ordering, coexistence with labels["workspace"],
// auto-space EnsureAttachUnit and NewTab placement, remote mirror filtering,
// and graceful fallbacks with zero doc.set calls.
func TestHCHerdrSpaceInterop(t *testing.T) {
	herdrSpaceIDRE := regexp.MustCompile(`^sp[0-9a-f]{32}$`)
	herdrTabIDRE := regexp.MustCompile(`^tb[0-9a-f]{32}$`)

	t.Run("unlabeled background workers stay hidden and live herdr.space promotion reveals them", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "bg1", Argv: []string{"bash"}, State: "live", Cols: 90, Rows: 30},
			muxertest.HCTerminal{Address: "bg2", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"fct": "job"}},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach"}
		hub := hcHubFor(srv.SockPath)

		if tabs, _, err := (hcMuxer{}).Tabs(ctx, q); err != nil || len(tabs) != 0 {
			t.Fatalf("Tabs(only bg workers) = (%+v, %v), want 0", tabs, err)
		}
		if got, err := hub.DefaultAttachID(ctx); err != nil || got != "" {
			t.Errorf("DefaultAttachID = (%q, %v), want empty", got, err)
		}
		if got, err := hub.FirstLiveID(ctx); err != nil || got != "" {
			t.Errorf("FirstLiveID = (%q, %v), want empty", got, err)
		}
		if got := (hcMuxer{}).FallbackUnit(ctx, q, "t-gone"); got != "" {
			t.Errorf("FallbackUnit = %q, want empty", got)
		}

		// EnsureAttachUnit ignores hidden workers and mints a visible Herdr.app space tab.
		if got, err := (hcMuxer{}).ensureAttachUnit(ctx, q); err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		runs := srv.RunReqs()
		if len(runs) != 1 {
			t.Fatalf("terminal.run calls = %d, want 1", len(runs))
		}
		if keep, _ := runs[0]["keep"].(bool); !keep {
			t.Errorf("ensureAttachUnit keep = %#v, want true", runs[0]["keep"])
		}
		lbls, _ := runs[0]["labels"].(map[string]any)
		ensureSpace, _ := lbls["herdr.space"].(string)
		ensureTab, _ := lbls["herdr.tab"].(string)
		if !herdrSpaceIDRE.MatchString(ensureSpace) || !herdrTabIDRE.MatchString(ensureTab) {
			t.Fatalf("ensureAttachUnit labels = %#v, want sp<32-hex> and tb<32-hex>", lbls)
		}

		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].Workspace != ensureSpace {
			t.Fatalf("Tabs after ensure = (%+v, %v), want 1 tab in %q", tabs, err, ensureSpace)
		}
		// Second EnsureAttachUnit sees the visible tab and does not create another.
		if _, err := (hcMuxer{}).ensureAttachUnit(ctx, q); err != nil {
			t.Fatalf("second ensureAttachUnit: %v", err)
		}
		if len(srv.RunReqs()) != 1 {
			t.Errorf("second ensureAttachUnit unexpectedly spawned a terminal: %d runs", len(srv.RunReqs()))
		}

		// Live labels event adding herdr.space promotes bg2 into Tabs immediately.
		srv.BroadcastEvent(10, "labels", "bg2", map[string]any{
			"labels": map[string]string{"fct": "job", "herdr.space": "spPromoted"},
		})
		eventually(t, 2*time.Second, "bg2 promoted via live labels event", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			if err != nil || len(tabs) != 2 {
				return false
			}
			return tabs[0].ID == "bg2" && tabs[0].Workspace == "spPromoted" && tabs[1].Workspace == ensureSpace
		})

		// Explicit unit operations (Source / CaptureScreen / TerminalSize) still work on hidden bg1.
		srv.SetScreen("bg1", "background output")
		if screen, err := (hcMuxer{}).CaptureScreen(ctx, q, "bg1"); err != nil || screen != "background output" {
			t.Errorf("CaptureScreen(bg1) = (%q, %v), want (background output, nil)", screen, err)
		}
		if cols, rows := hub.TerminalSize(ctx, "bg1"); cols != 90 || rows != 30 {
			t.Errorf("TerminalSize(bg1) = (%d, %d), want (90, 30)", cols, rows)
		}
		if stream, err := (hcMuxer{}).Source(ctx, Query{Shell: "hc attach", Cols: 80, Rows: 24}, "bg1"); err != nil {
			t.Errorf("Source(bg1) err = %v, want nil", err)
		} else {
			_ = stream.Close()
		}
		if got := srv.DocSetCalls(); got != 0 {
			t.Errorf("doc.set calls = %d, want 0", got)
		}
	})

	t.Run("EnsureAttachUnit reuses existing herdr-app doc space when present", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "bg1", Argv: []string{"bash"}, State: "live"},
		)
		srv.SetDoc("herdr-app", 1, map[string]any{
			"spaces": []map[string]any{
				{"id": "spDocFirst", "name": "Primary"},
				{"id": "spDocSecond", "name": "Secondary"},
			},
		})
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach"}
		if _, err := (hcMuxer{}).ensureAttachUnit(ctx, q); err != nil {
			t.Fatalf("ensureAttachUnit: %v", err)
		}
		runs := srv.RunReqs()
		if len(runs) != 1 {
			t.Fatalf("len(runs) = %d, want 1", len(runs))
		}
		if keep, _ := runs[0]["keep"].(bool); !keep {
			t.Errorf("keep = %#v, want true", runs[0]["keep"])
		}
		lbls, _ := runs[0]["labels"].(map[string]any)
		if lbls["herdr.space"] != "spDocFirst" || !herdrTabIDRE.MatchString(fmt.Sprint(lbls["herdr.tab"])) {
			t.Errorf("labels = %#v, want herdr.space=spDocFirst + valid herdr.tab", lbls)
		}
		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].Workspace != "spDocFirst" || tabs[0].WorkspaceLabel != "Primary" {
			t.Fatalf("Tabs = (%+v, %v), want 1 tab in spDocFirst/Primary", tabs, err)
		}
		if got := srv.DocSetCalls(); got != 0 {
			t.Errorf("doc.set calls = %d, want 0", got)
		}
	})

	t.Run("label resolution priority chain and home tilde", func(t *testing.T) {
		tmp := t.TempDir()
		homePath := filepath.Join(tmp, "home")
		dirFirst := filepath.Join(tmp, "alpha-live")
		dirSecond := filepath.Join(tmp, "beta-ignored")
		for _, d := range []string{homePath, dirFirst, dirSecond} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		srv := startFakeHCServer(t,
			// spNamed: explicit space.name wins over cwd, folder, and where.
			muxertest.HCTerminal{
				Address: "t1",
				Argv:    []string{"bash"},
				Cwd:     dirFirst,
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "spNamed",
					"where":       "wrong / 1",
				},
			},
			// spCwd: empty space.name -> first live terminal's live foreground cwd basename.
			muxertest.HCTerminal{
				Address:    "t2",
				Argv:       []string{"bash"},
				Cwd:        dirSecond,
				State:      "live",
				Foreground: &muxertest.HCForeground{PID: 201, Name: "bash", Cwd: dirFirst},
				Labels: map[string]string{
					"herdr.space": "spCwd",
					"where":       "fallback / 1",
				},
			},
			// Second terminal in spCwd inherits the first terminal's cwd basename.
			muxertest.HCTerminal{
				Address: "t3",
				Argv:    []string{"bash"},
				Cwd:     dirSecond,
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "spCwd",
					"where":       "fallback / 2",
				},
			},
			// spHome: live cwd == HOME -> "~".
			muxertest.HCTerminal{
				Address: "t4",
				Argv:    []string{"bash"},
				Cwd:     homePath,
				State:   "live",
				Labels:  map[string]string{"herdr.space": "spHome"},
			},
			// spFolder: empty name and no live cwd -> doc space.folder basename.
			muxertest.HCTerminal{
				Address: "t5",
				Argv:    []string{"bash"},
				Cwd:     "/nonexistent/hc/dir",
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "spFolder",
					"where":       "where-fallback / 1",
				},
			},
			// spWhere: empty name, no live cwd, empty folder -> prefix before " / " in where.
			muxertest.HCTerminal{
				Address: "t6",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "spWhere",
					"where":       "  fct-ops / 1 ",
				},
			},
			// spRaw: no name, no cwd, no folder, no valid where separator -> spaceID itself.
			muxertest.HCTerminal{
				Address: "t7",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "spRaw",
					"where":       "noseparator",
				},
			},
		)
		srv.SetDoc("herdr-app", 1, map[string]any{
			"spaces": []map[string]any{
				{"id": "spNamed", "name": "  Work Space  ", "folder": "/ignored/folder"},
				{"id": "spCwd", "name": "", "folder": "/ignored/doc-folder"},
				{"id": "spHome", "name": ""},
				{"id": "spFolder", "name": "", "folder": "/srv/repos/backend"},
				{"id": "spWhere", "name": "", "folder": ""},
				{"id": "spRaw"},
				{"id": "  ", "name": "ignored-blank"},
				{"id": "spNamed", "name": "ignored-dup"},
			},
		})
		t.Setenv("HOME", homePath)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath, "HOME=" + homePath})
		forbidSubprocess(t)

		tabs, _, err := (hcMuxer{}).Tabs(context.Background(), Query{Shell: "hc attach", Unit: "t1"})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		want := []struct {
			id    string
			ws    string
			label string
		}{
			{"t1", "spNamed", "Work Space"},
			{"t2", "spCwd", "alpha-live"},
			{"t3", "spCwd", "alpha-live"},
			{"t4", "spHome", "~"},
			{"t5", "spFolder", "backend"},
			{"t6", "spWhere", "fct-ops"},
			{"t7", "spRaw", "spRaw"},
		}
		if len(tabs) != len(want) {
			t.Fatalf("len(tabs) = %d, want %d: %+v", len(tabs), len(want), tabs)
		}
		for i, w := range want {
			if tabs[i].ID != w.id || tabs[i].Workspace != w.ws || tabs[i].WorkspaceLabel != w.label {
				t.Errorf("tab[%d] = (id=%q ws=%q wsLabel=%q), want (id=%q ws=%q wsLabel=%q)",
					i, tabs[i].ID, tabs[i].Workspace, tabs[i].WorkspaceLabel, w.id, w.ws, w.label)
			}
		}
		if got := srv.DocSetCalls(); got != 0 {
			t.Errorf("doc.set calls = %d, want 0", got)
		}
		subs := srv.SubscribeReqs()
		if len(subs) == 0 {
			t.Fatalf("expected events.subscribe request")
		}
		if len(subs[0]) != 0 {
			t.Errorf("events.subscribe params = %#v, want empty {} so terminal events are not dropped", subs[0])
		}
	})

	t.Run("live doc event refreshes space name without breaking terminal events", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{
				Address: "t1",
				Argv:    []string{"bash"},
				State:   "live",
				Labels:  map[string]string{"herdr.space": "sp1"},
			},
		)
		srv.SetDoc("herdr-app", 1, map[string]any{
			"spaces": []map[string]any{{"id": "sp1", "name": "Old Name"}},
		})
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach", Unit: "t1"}

		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].WorkspaceLabel != "Old Name" {
			t.Fatalf("initial Tabs = (%+v, %v), want WorkspaceLabel=Old Name", tabs, err)
		}

		// Unrelated doc event should not trigger a doc.get.
		getsBefore := len(srv.DocGetReqs())
		srv.BroadcastDocEvent(1, "other-app", 9)
		// Terminal title event continues flowing alongside doc events.
		srv.BroadcastEvent(2, "title", "t1", map[string]string{"title": "build-fix"})
		eventually(t, 2*time.Second, "terminal title event applied after unrelated doc event", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 1 && tabs[0].Title == "build-fix"
		})
		if got := len(srv.DocGetReqs()); got != getsBefore {
			t.Errorf("unrelated doc event triggered doc.get: got %d, want %d", got, getsBefore)
		}

		// Live herdr-app doc event refreshes cached name.
		srv.SetDoc("herdr-app", 2, map[string]any{
			"spaces": []map[string]any{{"id": "sp1", "name": "Renamed Space"}},
		})
		srv.BroadcastDocEvent(3, "herdr-app", 2)
		eventually(t, 2*time.Second, "doc event refreshes space name", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 1 &&
				tabs[0].Workspace == "sp1" && tabs[0].WorkspaceLabel == "Renamed Space" && tabs[0].Title == "build-fix"
		})

		// Missed notification also refreshes the herdr-app doc.
		srv.SetDoc("herdr-app", 3, map[string]any{
			"spaces": []map[string]any{{"id": "sp1", "name": "After Missed"}},
		})
		srv.BroadcastMissed(10, []muxertest.HCTerminal{
			{Address: "t1", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
		})
		eventually(t, 2*time.Second, "missed notification refreshes space name", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 1 && tabs[0].WorkspaceLabel == "After Missed"
		})
		if got := srv.DocSetCalls(); got != 0 {
			t.Errorf("doc.set calls = %d, want 0", got)
		}
	})

	t.Run("coexistence ordering and same-space CloseTab and FallbackUnit", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t-bg", Argv: []string{"bash"}, State: "live"},
			muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "fct-jobs"}},
			muxertest.HCTerminal{Address: "t3", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "spB"}},
			muxertest.HCTerminal{Address: "t4", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "spA", "workspace": "ignored-ws"}},
			muxertest.HCTerminal{Address: "t5", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "spB"}},
			muxertest.HCTerminal{Address: "t6", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "spA"}},
		)
		srv.SetDoc("herdr-app", 1, map[string]any{
			"spaces": []map[string]any{
				{"id": "spA", "name": "Alpha"},
				{"id": "spEmpty", "name": "Empty Space"},
				{"id": "spB", "name": "Beta"},
			},
		})
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach", Unit: "t4"}
		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		// Doc spaces spA then spB appear first (preserving h.order within each),
		// followed by remaining visible terminals (t2 fct-jobs); unlabeled t-bg
		// stays hidden and empty doc space spEmpty produces no fake tabs.
		want := []struct {
			id    string
			ws    string
			label string
		}{
			{"t4", "spA", "Alpha"},
			{"t6", "spA", "Alpha"},
			{"t3", "spB", "Beta"},
			{"t5", "spB", "Beta"},
			{"t2", "fct-jobs", "fct-jobs"},
		}
		if len(tabs) != len(want) {
			t.Fatalf("len(tabs) = %d, want %d: %+v", len(tabs), len(want), tabs)
		}
		for i, w := range want {
			if tabs[i].ID != w.id || tabs[i].Workspace != w.ws || tabs[i].WorkspaceLabel != w.label {
				t.Errorf("tab[%d] = (id=%q ws=%q wsLabel=%q), want (id=%q ws=%q wsLabel=%q)",
					i, tabs[i].ID, tabs[i].Workspace, tabs[i].WorkspaceLabel, w.id, w.ws, w.label)
			}
		}

		// CloseTab on active t4 (spA) picks same-space neighbour t6 (spA).
		next, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t4"}, TabRequest{Action: "close", ID: "t4"})
		if err != nil || next != "t6" {
			t.Fatalf("close t4 = (%q, %v), want (t6, nil)", next, err)
		}

		// FallbackUnit when t3 (spB) exits picks same-space neighbour t5 (spB).
		srv.FinishTerminal("t3")
		eventually(t, 2*time.Second, "t3 finished", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 3
		})
		if got := (hcMuxer{}).FallbackUnit(ctx, q, "t3"); got != "t5" {
			t.Fatalf("FallbackUnit(t3) = %q, want t5", got)
		}
	})

	t.Run("NewTab auto-space placement rules for Herdr.app and custom workspaces", func(t *testing.T) {
		ctx := context.Background()

		// Case 1: 2+ Herdr.app spaces:
		// - empty workspace joins active unit's herdr.space (sp2),
		// - empty workspace without active herdr.space joins first known space (sp1),
		// - explicit known space (sp2) joins sp2,
		// - custom non-Herdr.app workspace (fct-jobs) keeps labels["workspace"].
		srvTwo := startFakeHCServer(t,
			muxertest.HCTerminal{Address: "t1", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "sp1"}},
			muxertest.HCTerminal{Address: "t2", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"herdr.space": "sp2"}},
			muxertest.HCTerminal{Address: "t3", Argv: []string{"bash"}, State: "live", Labels: map[string]string{"workspace": "fct-jobs"}},
		)
		srvTwo.SetDoc("herdr-app", 1, map[string]any{
			"spaces": []map[string]any{
				{"id": "sp1", "name": "One"},
				{"id": "sp2", "name": "Two"},
			},
		})
		withEnviron(t, []string{"HC_SOCKET=" + srvTwo.SockPath})
		forbidSubprocess(t)

		// Active unit t2 (in sp2) + empty workspace -> joins sp2.
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t2"}, TabRequest{Action: "new", Workspace: ""}); err != nil {
			t.Fatalf("new(active=t2, ws=empty): %v", err)
		}
		// Active unit t3 (fct-jobs, no herdr.space) + empty workspace -> joins knownHerdr[0] (sp1).
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t3"}, TabRequest{Action: "new", Workspace: ""}); err != nil {
			t.Fatalf("new(active=t3, ws=empty): %v", err)
		}
		// Explicit target sp2 -> joins sp2 with keep:true + herdr.tab.
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t1"}, TabRequest{Action: "new", Workspace: "sp2"}); err != nil {
			t.Fatalf("new(ws=sp2): %v", err)
		}
		// Explicit custom workspace fct-jobs -> labels["workspace"] = "fct-jobs" without keep/herdr.space.
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t1"}, TabRequest{Action: "new", Workspace: "fct-jobs"}); err != nil {
			t.Fatalf("new(ws=fct-jobs): %v", err)
		}

		runsTwo := srvTwo.RunReqs()
		if len(runsTwo) != 4 {
			t.Fatalf("len(runsTwo) = %d, want 4", len(runsTwo))
		}
		wantSpaces := []string{"sp2", "sp1", "sp2"}
		seenTabs := make(map[string]bool)
		for i, wantSp := range wantSpaces {
			if keep, _ := runsTwo[i]["keep"].(bool); !keep {
				t.Errorf("runsTwo[%d].keep = %#v, want true", i, runsTwo[i]["keep"])
			}
			lbls, _ := runsTwo[i]["labels"].(map[string]any)
			tabID, _ := lbls["herdr.tab"].(string)
			if lbls["herdr.space"] != wantSp || !herdrTabIDRE.MatchString(tabID) {
				t.Errorf("runsTwo[%d].labels = %#v, want herdr.space=%s + valid herdr.tab", i, lbls, wantSp)
			}
			if _, hasWS := lbls["workspace"]; hasWS {
				t.Errorf("runsTwo[%d].labels unexpectedly set workspace: %#v", i, lbls)
			}
			if seenTabs[tabID] {
				t.Errorf("duplicate herdr.tab ID %q", tabID)
			}
			seenTabs[tabID] = true
		}
		if _, hasKeep := runsTwo[3]["keep"]; hasKeep {
			t.Errorf("runsTwo[3] (fct-jobs) unexpectedly set keep=%#v", runsTwo[3]["keep"])
		}
		lbls3, _ := runsTwo[3]["labels"].(map[string]any)
		if lbls3["workspace"] != "fct-jobs" || len(lbls3) != 1 {
			t.Errorf("runsTwo[3].labels = %#v, want map[workspace:fct-jobs]", lbls3)
		}
		if got := srvTwo.DocSetCalls(); got != 0 {
			t.Errorf("srvTwo doc.set calls = %d, want 0", got)
		}

		// Case 2: 0 Herdr.app spaces (brand-new / pure-hc node) -> first NewTab mints
		// sp<32-hex>, second NewTab joins that minted space.
		srvZero := startFakeHCServer(t)
		withEnviron(t, []string{"HC_SOCKET=" + srvZero.SockPath})
		id1, err := DoTabAction(ctx, Query{Shell: "hc attach"}, TabRequest{Action: "new"})
		if err != nil || id1 == "" {
			t.Fatalf("srvZero first new = (%q, %v)", id1, err)
		}
		id2, err := DoTabAction(ctx, Query{Shell: "hc attach"}, TabRequest{Action: "new"})
		if err != nil || id2 == "" {
			t.Fatalf("srvZero second new = (%q, %v)", id2, err)
		}
		runsZero := srvZero.RunReqs()
		if len(runsZero) != 2 {
			t.Fatalf("len(runsZero) = %d, want 2", len(runsZero))
		}
		l0, _ := runsZero[0]["labels"].(map[string]any)
		l1, _ := runsZero[1]["labels"].(map[string]any)
		sp0, _ := l0["herdr.space"].(string)
		sp1, _ := l1["herdr.space"].(string)
		if !herdrSpaceIDRE.MatchString(sp0) || sp1 != sp0 {
			t.Fatalf("srvZero spaces = (%q, %q), want matching minted sp<32-hex>", sp0, sp1)
		}
		if keep0, _ := runsZero[0]["keep"].(bool); !keep0 {
			t.Errorf("srvZero run[0].keep = %#v, want true", runsZero[0]["keep"])
		}
		if keep1, _ := runsZero[1]["keep"].(bool); !keep1 {
			t.Errorf("srvZero run[1].keep = %#v, want true", runsZero[1]["keep"])
		}
		if !herdrTabIDRE.MatchString(fmt.Sprint(l0["herdr.tab"])) || !herdrTabIDRE.MatchString(fmt.Sprint(l1["herdr.tab"])) || l0["herdr.tab"] == l1["herdr.tab"] {
			t.Errorf("srvZero herdr.tab = (%v, %v), want distinct tb<32-hex>", l0["herdr.tab"], l1["herdr.tab"])
		}
		if tabs, _, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach"}); err != nil || len(tabs) != 2 || tabs[0].Workspace != sp0 || tabs[1].Workspace != sp0 {
			t.Fatalf("srvZero Tabs = (%+v, %v), want 2 visible tabs in %q", tabs, err, sp0)
		}
	})

	t.Run("remote slash-qualified mirror addresses are excluded everywhere", func(t *testing.T) {
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{
				Address: "workstation-a/t67",
				Argv:    []string{"bash"},
				State:   "live",
				Labels:  map[string]string{"herdr.space": "spRemote"},
			},
			muxertest.HCTerminal{
				Address: "t1",
				Argv:    []string{"bash"},
				State:   "live",
				Labels:  map[string]string{"herdr.space": "spLocal"},
			},
			muxertest.HCTerminal{
				Address: "workstation-b/t99",
				Argv:    []string{"bash"},
				State:   "live",
				Labels:  map[string]string{"workspace": "remote-ws"},
			},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach"}
		hub := hcHubFor(srv.SockPath)

		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		if len(tabs) != 1 || tabs[0].ID != "t1" || tabs[0].Workspace != "spLocal" {
			t.Fatalf("Tabs = %+v, want only local [t1] in spLocal", tabs)
		}
		if got, err := hub.DefaultAttachID(ctx); err != nil || got != "t1" {
			t.Errorf("DefaultAttachID = (%q, %v), want (t1, nil)", got, err)
		}
		if got, err := hub.FirstLiveID(ctx); err != nil || got != "t1" {
			t.Errorf("FirstLiveID = (%q, %v), want (t1, nil)", got, err)
		}
		// Finishing t1 leaves only remote mirrors -> FallbackUnit returns "".
		srv.FinishTerminal("t1")
		eventually(t, 2*time.Second, "t1 finished", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 0
		})
		if got := (hcMuxer{}).FallbackUnit(ctx, q, "t1"); got != "" {
			t.Errorf("FallbackUnit(t1) = %q, want empty (remote mirrors excluded)", got)
		}
		// NewTab with empty workspace must NOT adopt remote terminal's spRemote; it mints a fresh local sp<32-hex>.
		if _, err := DoTabAction(ctx, q, TabRequest{Action: "new"}); err != nil {
			t.Fatalf("NewTab err = %v", err)
		}
		runs := srv.RunReqs()
		if len(runs) != 1 {
			t.Fatalf("len(runs) = %d, want 1", len(runs))
		}
		lbls, _ := runs[0]["labels"].(map[string]any)
		sp, _ := lbls["herdr.space"].(string)
		if sp == "spRemote" || !herdrSpaceIDRE.MatchString(sp) {
			t.Errorf("NewTab adopted remote space or invalid space: labels=%#v", lbls)
		}
	})

	t.Run("graceful fallback on doc.get error, null value, and malformed payload", func(t *testing.T) {
		ctx := context.Background()
		q := Query{Shell: "hc attach", Unit: "t1"}

		// RPC error on connect must not fail Tabs; falls back to where / spaceID.
		srvErr := startFakeHCServer(t,
			muxertest.HCTerminal{
				Address: "t1",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "sp1",
					"where":       "fallback-space / 1",
				},
			},
		)
		srvErr.SetDocError("herdr-app", errors.New("method not found"))
		withEnviron(t, []string{"HC_SOCKET=" + srvErr.SockPath})
		forbidSubprocess(t)

		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].Workspace != "sp1" || tabs[0].WorkspaceLabel != "fallback-space" {
			t.Fatalf("Tabs(doc.get err) = (%+v, %v), want sp1/fallback-space", tabs, err)
		}

		// Cached doc survives a subsequent RPC error, then clears on value:null or invalid spaces.
		srv := startFakeHCServer(t,
			muxertest.HCTerminal{
				Address: "t1",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "sp1",
					"where":       "where-name / 1",
				},
			},
		)
		srv.SetDoc("herdr-app", 1, map[string]any{
			"spaces": []map[string]any{{"id": "sp1", "name": "Cached Name"}},
		})
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})

		tabs, _, err = (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].WorkspaceLabel != "Cached Name" {
			t.Fatalf("initial cached Tabs = (%+v, %v), want Cached Name", tabs, err)
		}

		// Transient RPC error on live doc event preserves existing cache.
		srv.SetDocError("herdr-app", errors.New("temporary error"))
		srv.BroadcastDocEvent(1, "herdr-app", 2)
		tabs, _, err = (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].WorkspaceLabel != "Cached Name" {
			t.Fatalf("after doc.get error Tabs = (%+v, %v), want preserved Cached Name", tabs, err)
		}

		// Malformed doc.get response JSON also leaves cache untouched.
		srv.SetDocRaw("herdr-app", json.RawMessage(`"not-a-doc-envelope"`))
		srv.BroadcastDocEvent(2, "herdr-app", 3)
		tabs, _, err = (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].WorkspaceLabel != "Cached Name" {
			t.Fatalf("after malformed envelope Tabs = (%+v, %v), want preserved Cached Name", tabs, err)
		}

		// Invalid spaces shape clears cache -> falls back to where prefix.
		srv.SetDoc("herdr-app", 4, map[string]any{"spaces": "not-an-array"})
		srv.BroadcastDocEvent(3, "herdr-app", 4)
		eventually(t, 2*time.Second, "invalid spaces clears cache", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 1 && tabs[0].WorkspaceLabel == "where-name"
		})

		// Restore doc then clear via value:null.
		srv.SetDoc("herdr-app", 5, map[string]any{
			"spaces": []map[string]any{{"id": "sp1", "name": "Back Again"}},
		})
		srv.BroadcastDocEvent(4, "herdr-app", 5)
		eventually(t, 2*time.Second, "restored doc name", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 1 && tabs[0].WorkspaceLabel == "Back Again"
		})

		srv.SetDoc("herdr-app", 6, nil)
		srv.BroadcastDocEvent(5, "herdr-app", 6)
		eventually(t, 2*time.Second, "null doc value clears cache", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 1 && tabs[0].WorkspaceLabel == "where-name"
		})

		if got := srv.DocSetCalls(); got != 0 {
			t.Errorf("doc.set calls = %d, want 0", got)
		}
	})
}

// TestHCOvisWorkspaceLabels verifies Ovis workspace label precedence in
// resolveHerdrSpaceLabelLocked, live labels event updates/clears, visibility
// non-opt-in, Tab.Title non-interference, and NewTab ovis.workspace inheritance.
func TestHCOvisWorkspaceLabels(t *testing.T) {
	herdrSpaceIDRE := regexp.MustCompile(`^sp[0-9a-f]{32}$`)
	herdrTabIDRE := regexp.MustCompile(`^tb[0-9a-f]{32}$`)

	t.Run("precedence, shared space inheritance, whitespace fallback, and non-goals", func(t *testing.T) {
		tmp := t.TempDir()
		homePath := filepath.Join(tmp, "home")
		dirFirst := filepath.Join(tmp, "alpha-live")
		dirSecond := filepath.Join(tmp, "beta-ignored")
		for _, d := range []string{homePath, dirFirst, dirSecond} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		srv := startFakeHCServer(t,
			// ovis.workspace alone must NOT opt a terminal into visibility.
			muxertest.HCTerminal{
				Address: "t-hidden",
				Argv:    []string{"bash"},
				Cwd:     dirFirst,
				State:   "live",
				Labels:  map[string]string{"ovis.workspace": "Hidden Only"},
			},
			// Non-empty herdr-app doc sp.Name still wins over ovis.workspace, cwd, folder, and where.
			muxertest.HCTerminal{
				Address: "t-named",
				Argv:    []string{"bash"},
				Cwd:     dirFirst,
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "spNamed",
					"ovis.workspace": "Ovis Ignored",
					"where":          "where-ignored / 1",
				},
			},
			// Empty doc sp.Name: t-ovis-1 has no ovis.workspace, t-ovis-2 sets trimmed ovis.workspace.
			// Both tabs inherit it, and ovis.tab/ovis.pane do not alter Tab.Title.
			muxertest.HCTerminal{
				Address:    "t-ovis-1",
				Argv:       []string{"bash"},
				Cwd:        dirSecond,
				State:      "live",
				Foreground: &muxertest.HCForeground{PID: 301, Name: "bash", Cwd: dirFirst},
				Labels: map[string]string{
					"herdr.space": "spOvis",
					"ovis.tab":    "Ignored Ovis Tab",
					"ovis.pane":   "Ignored Ovis Pane",
					"where":       "where-ignored / 1",
				},
			},
			muxertest.HCTerminal{
				Address: "t-ovis-2",
				Argv:    []string{"bash"},
				Cwd:     dirSecond,
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "spOvis",
					"ovis.workspace": "  Ovis API  ",
					"where":          "where-ignored / 2",
				},
			},
			// Space absent from herdr-app doc uses trimmed ovis.workspace over cwd and where.
			muxertest.HCTerminal{
				Address: "t-ovis-nodoc",
				Argv:    []string{"bash"},
				Cwd:     dirFirst,
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "spOvisNoDoc",
					"ovis.workspace": "  Scratchpad  ",
					"where":          "where-ignored / 1",
				},
			},
			// Whitespace-only ovis.workspace is ignored and falls through to live cwd basename.
			muxertest.HCTerminal{
				Address: "t-blank-ovis",
				Argv:    []string{"bash"},
				Cwd:     dirFirst,
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "spBlankOvis",
					"ovis.workspace": "   	  ",
					"where":          "where-fallback / 1",
				},
			},
			// Non-Herdr custom workspace keeps labels["workspace"] as its WorkspaceLabel.
			muxertest.HCTerminal{
				Address: "t-custom",
				Argv:    []string{"bash"},
				Cwd:     dirFirst,
				State:   "live",
				Labels: map[string]string{
					"workspace":      "fct-jobs",
					"ovis.workspace": "Ignored For Custom",
				},
			},
		)
		srv.SetDoc("herdr-app", 1, map[string]any{
			"spaces": []map[string]any{
				{"id": "spNamed", "name": "Doc Name", "folder": "/ignored/folder"},
				{"id": "spOvis", "name": "", "folder": "/srv/ignored-folder"},
				{"id": "spBlankOvis", "name": "", "folder": "/srv/doc-folder"},
			},
		})
		t.Setenv("HOME", homePath)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath, "HOME=" + homePath})
		forbidSubprocess(t)

		tabs, _, err := (hcMuxer{}).Tabs(context.Background(), Query{Shell: "hc attach", Unit: "t-named"})
		if err != nil {
			t.Fatalf("Tabs err = %v", err)
		}
		want := []struct {
			id    string
			ws    string
			label string
			title string
		}{
			{"t-named", "spNamed", "Doc Name", "bash"},
			{"t-ovis-1", "spOvis", "Ovis API", "bash"},
			{"t-ovis-2", "spOvis", "Ovis API", "bash"},
			{"t-blank-ovis", "spBlankOvis", "alpha-live", "bash"},
			{"t-ovis-nodoc", "spOvisNoDoc", "Scratchpad", "bash"},
			{"t-custom", "fct-jobs", "fct-jobs", "bash"},
		}
		if len(tabs) != len(want) {
			t.Fatalf("len(tabs) = %d, want %d: %+v", len(tabs), len(want), tabs)
		}
		for i, w := range want {
			if tabs[i].ID != w.id || tabs[i].Workspace != w.ws || tabs[i].WorkspaceLabel != w.label || tabs[i].Title != w.title {
				t.Errorf("tab[%d] = (id=%q ws=%q wsLabel=%q title=%q), want (id=%q ws=%q wsLabel=%q title=%q)",
					i, tabs[i].ID, tabs[i].Workspace, tabs[i].WorkspaceLabel, tabs[i].Title, w.id, w.ws, w.label, w.title)
			}
		}
		if got := srv.DocSetCalls(); got != 0 {
			t.Errorf("doc.set calls = %d, want 0", got)
		}
	})

	t.Run("null doc and live labels events update or clear ovis.workspace immediately", func(t *testing.T) {
		tmp := t.TempDir()
		homePath := filepath.Join(tmp, "home")
		dirFirst := filepath.Join(tmp, "alpha-live")
		dirSecond := filepath.Join(tmp, "beta-live")
		for _, d := range []string{homePath, dirFirst, dirSecond} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		srv := startFakeHCServer(t,
			muxertest.HCTerminal{
				Address: "t1",
				Argv:    []string{"bash"},
				Cwd:     dirFirst,
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "sp1",
					"ovis.workspace": "Initial Ovis",
				},
			},
			muxertest.HCTerminal{
				Address: "t2",
				Argv:    []string{"bash"},
				Cwd:     dirSecond,
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "sp1",
				},
			},
		)
		srv.SetDoc("herdr-app", 1, nil)
		t.Setenv("HOME", homePath)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath, "HOME=" + homePath})
		forbidSubprocess(t)

		ctx := context.Background()
		q := Query{Shell: "hc attach", Unit: "t1"}

		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 2 || tabs[0].WorkspaceLabel != "Initial Ovis" || tabs[1].WorkspaceLabel != "Initial Ovis" {
			t.Fatalf("initial Tabs = (%+v, %v), want both WorkspaceLabel=Initial Ovis", tabs, err)
		}

		// Live rename updates both tabs sharing sp1 immediately.
		srv.BroadcastEvent(1, "labels", "t1", map[string]any{
			"labels": map[string]string{
				"herdr.space":    "sp1",
				"ovis.workspace": "  Renamed Ovis  ",
			},
		})
		eventually(t, 2*time.Second, "live labels rename updates WorkspaceLabel", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 2 &&
				tabs[0].WorkspaceLabel == "Renamed Ovis" && tabs[1].WorkspaceLabel == "Renamed Ovis"
		})

		// Clearing ovis.workspace falls back immediately to first live cwd basename.
		srv.BroadcastEvent(2, "labels", "t1", map[string]any{
			"labels": map[string]string{
				"herdr.space": "sp1",
			},
		})
		eventually(t, 2*time.Second, "clearing ovis.workspace falls back to firstCwd", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 2 &&
				tabs[0].WorkspaceLabel == "alpha-live" && tabs[1].WorkspaceLabel == "alpha-live"
		})

		// Setting ovis.workspace on another terminal in sp1 propagates across the whole space.
		srv.BroadcastEvent(3, "labels", "t2", map[string]string{
			"herdr.space":    "sp1",
			"ovis.workspace": "From T2",
		})
		eventually(t, 2*time.Second, "setting ovis.workspace on second tab updates space label", func() bool {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			return err == nil && len(tabs) == 2 &&
				tabs[0].WorkspaceLabel == "From T2" && tabs[1].WorkspaceLabel == "From T2"
		})

		if got := srv.DocSetCalls(); got != 0 {
			t.Errorf("doc.set calls = %d, want 0", got)
		}
	})

	t.Run("NewTab inherits trimmed ovis.workspace for existing herdr.space and omits otherwise", func(t *testing.T) {
		ctx := context.Background()

		srv := startFakeHCServer(t,
			muxertest.HCTerminal{
				Address: "t1",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "sp1",
					"ovis.workspace": "  Primary Ovis  ",
				},
			},
			muxertest.HCTerminal{
				Address: "t2a",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "sp2",
					"ovis.workspace": "   ",
				},
			},
			muxertest.HCTerminal{
				Address: "t2b",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "sp2",
					"ovis.workspace": "  Secondary Ovis  ",
				},
			},
			muxertest.HCTerminal{
				Address: "t3",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space": "sp3",
				},
			},
			muxertest.HCTerminal{
				Address: "t3-done",
				Argv:    []string{"bash"},
				State:   "finished",
				Labels: map[string]string{
					"herdr.space":    "sp3",
					"ovis.workspace": "Finished Ovis",
				},
			},
			muxertest.HCTerminal{
				Address: "workstation-a/t9",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"herdr.space":    "sp3",
					"ovis.workspace": "Remote Ovis",
				},
			},
			muxertest.HCTerminal{
				Address: "t-custom",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"workspace":      "fct-jobs",
					"ovis.workspace": "Custom Ovis",
				},
			},
			muxertest.HCTerminal{
				Address: "t-hidden",
				Argv:    []string{"bash"},
				State:   "live",
				Labels: map[string]string{
					"ovis.workspace": "Hidden Ovis",
				},
			},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
		forbidSubprocess(t)

		// 1. Explicit target opts.Workspace = sp2 -> inherits Secondary Ovis (skipping t2a whitespace).
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t1"}, TabRequest{Action: "new", Workspace: "sp2"}); err != nil {
			t.Fatalf("new(ws=sp2): %v", err)
		}
		// 2. Active q.Unit in sp2 + empty Workspace -> inherits Secondary Ovis.
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t2a"}, TabRequest{Action: "new"}); err != nil {
			t.Fatalf("new(active=t2a): %v", err)
		}
		// 3. Active q.Unit in custom workspace + empty Workspace -> joins knownHerdr[0] (sp1), inherits Primary Ovis.
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t-custom"}, TabRequest{Action: "new"}); err != nil {
			t.Fatalf("new(active=t-custom): %v", err)
		}
		// 4. Explicit target sp3 (no live local ovis.workspace; finished & remote ignored) -> omits ovis.workspace.
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t1"}, TabRequest{Action: "new", Workspace: "sp3"}); err != nil {
			t.Fatalf("new(ws=sp3): %v", err)
		}
		// 5. Explicit non-Herdr custom workspace -> labels["workspace"] only, omits ovis.workspace.
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach", Unit: "t1"}, TabRequest{Action: "new", Workspace: "fct-jobs"}); err != nil {
			t.Fatalf("new(ws=fct-jobs): %v", err)
		}

		runs := srv.RunReqs()
		if len(runs) != 5 {
			t.Fatalf("len(runs) = %d, want 5", len(runs))
		}

		wantHerdr := []struct {
			space string
			ovis  string
		}{
			{"sp2", "Secondary Ovis"},
			{"sp2", "Secondary Ovis"},
			{"sp1", "Primary Ovis"},
			{"sp3", ""},
		}
		for i, w := range wantHerdr {
			if keep, _ := runs[i]["keep"].(bool); !keep {
				t.Errorf("runs[%d].keep = %#v, want true", i, runs[i]["keep"])
			}
			lbls, _ := runs[i]["labels"].(map[string]any)
			tabID, _ := lbls["herdr.tab"].(string)
			if lbls["herdr.space"] != w.space || !herdrTabIDRE.MatchString(tabID) {
				t.Errorf("runs[%d].labels = %#v, want herdr.space=%q + valid herdr.tab", i, lbls, w.space)
			}
			gotOvis, hasOvis := lbls["ovis.workspace"]
			if w.ovis == "" {
				if hasOvis {
					t.Errorf("runs[%d].labels unexpectedly set ovis.workspace=%#v", i, gotOvis)
				}
			} else if gotOvis != w.ovis {
				t.Errorf("runs[%d].labels[ovis.workspace] = %#v, want %q", i, gotOvis, w.ovis)
			}
		}

		if _, hasKeep := runs[4]["keep"]; hasKeep {
			t.Errorf("runs[4] (fct-jobs) unexpectedly set keep=%#v", runs[4]["keep"])
		}
		lbls4, _ := runs[4]["labels"].(map[string]any)
		if lbls4["workspace"] != "fct-jobs" || len(lbls4) != 1 {
			t.Errorf("runs[4].labels = %#v, want map[workspace:fct-jobs]", lbls4)
		}
		if got := srv.DocSetCalls(); got != 0 {
			t.Errorf("srv doc.set calls = %d, want 0", got)
		}

		// Minting a brand-new space ID must omit ovis.workspace even if hidden/custom terminals carry it.
		srvZero := startFakeHCServer(t,
			muxertest.HCTerminal{
				Address: "bg1",
				Argv:    []string{"bash"},
				State:   "live",
				Labels:  map[string]string{"ovis.workspace": "Hidden Ovis"},
			},
			muxertest.HCTerminal{
				Address: "c1",
				Argv:    []string{"bash"},
				State:   "live",
				Labels:  map[string]string{"workspace": "fct-jobs", "ovis.workspace": "Custom Ovis"},
			},
		)
		withEnviron(t, []string{"HC_SOCKET=" + srvZero.SockPath})
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach"}, TabRequest{Action: "new"}); err != nil {
			t.Fatalf("srvZero new: %v", err)
		}
		runsZero := srvZero.RunReqs()
		if len(runsZero) != 1 {
			t.Fatalf("len(runsZero) = %d, want 1", len(runsZero))
		}
		l0, _ := runsZero[0]["labels"].(map[string]any)
		if !herdrSpaceIDRE.MatchString(fmt.Sprint(l0["herdr.space"])) || !herdrTabIDRE.MatchString(fmt.Sprint(l0["herdr.tab"])) {
			t.Errorf("runsZero[0].labels = %#v, want minted sp/tb IDs", l0)
		}
		if _, hasOvis := l0["ovis.workspace"]; hasOvis {
			t.Errorf("runsZero[0].labels unexpectedly set ovis.workspace: %#v", l0)
		}
		if got := srvZero.DocSetCalls(); got != 0 {
			t.Errorf("srvZero doc.set calls = %d, want 0", got)
		}

		// Existing herdr-app doc space with no live terminals omits ovis.workspace.
		srvDocEmpty := startFakeHCServer(t)
		srvDocEmpty.SetDoc("herdr-app", 1, map[string]any{
			"spaces": []map[string]any{{"id": "spDocOnly", "name": "Doc Only"}},
		})
		withEnviron(t, []string{"HC_SOCKET=" + srvDocEmpty.SockPath})
		if _, err := DoTabAction(ctx, Query{Shell: "hc attach"}, TabRequest{Action: "new", Workspace: "spDocOnly"}); err != nil {
			t.Fatalf("srvDocEmpty new: %v", err)
		}
		runsDoc := srvDocEmpty.RunReqs()
		if len(runsDoc) != 1 {
			t.Fatalf("len(runsDoc) = %d, want 1", len(runsDoc))
		}
		ld, _ := runsDoc[0]["labels"].(map[string]any)
		if ld["herdr.space"] != "spDocOnly" || !herdrTabIDRE.MatchString(fmt.Sprint(ld["herdr.tab"])) {
			t.Errorf("runsDoc[0].labels = %#v, want herdr.space=spDocOnly + valid herdr.tab", ld)
		}
		if _, hasOvis := ld["ovis.workspace"]; hasOvis {
			t.Errorf("runsDoc[0].labels unexpectedly set ovis.workspace: %#v", ld)
		}
		if got := srvDocEmpty.DocSetCalls(); got != 0 {
			t.Errorf("srvDocEmpty doc.set calls = %d, want 0", got)
		}
	})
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
	params := map[string]any{
		"cwd":    cwd,
		"labels": map[string]string{"herdr.space": "sp00000000000000000000000000000001"},
	}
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
	v2, err := openHCStreamWithKeepSize(ctx, sockPath, tid, 60, 20, 8, 16, false)
	if err != nil {
		t.Fatalf("v2 openHCStreamWithKeepSize: %v", err)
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

	// Before autostart, hcSockets.socketPath discovers the stale state socket without
	// dial-probing; recovery happens on actual dial via hcWithSocket.
	if got, err := hcSockets.socketPath(); err != nil || got != staleStateSock {
		t.Fatalf("hcSockets.socketPath() before recovery = (%q, %v), want (%q, nil)", got, err, staleStateSock)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// ensureAttachUnit recovers from staleStateSock (ECONNREFUSED), unlinks it,
	// starts real herdr-core, and creates an initial live terminal.
	if got, err := (hcMuxer{}).ensureAttachUnit(ctx, Query{Shell: "hc attach"}); err != nil || got != "" {
		t.Fatalf("ensureAttachUnit = (%q, %v)", got, err)
	}
	if _, err := os.Lstat(staleStateSock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stale state socket %s still present after recovery (err=%v)", staleStateSock, err)
	}
	if sock, err := hcSockets.socketPath(); err != nil || sock != wantRunSock {
		t.Fatalf("hcSockets.socketPath() after recovery = (%q, %v), want (%q, nil)", sock, err, wantRunSock)
	}
	tabs, _, err := (hcMuxer{}).Tabs(ctx, Query{Shell: "hc attach"})
	if err != nil || len(tabs) == 0 {
		t.Fatalf("Tabs after live autostart = (%+v, %v), want >= 1 live terminal", tabs, err)
	}
	for i := 0; i < 3; i++ {
		if p, err := hcSockets.socketPath(); err != nil || p != wantRunSock {
			t.Fatalf("resolve %d hcSockets.socketPath() = (%q, %v), want (%q, nil)", i, p, err, wantRunSock)
		}
	}
}

func newColdHCEnv(t *testing.T) (xdgDir, runSock, stateSock string) {
	t.Helper()
	xdgDir = shortTempDir(t, "hc-cold-*")
	withHCRunUserDir(t, "")
	withEnviron(t, []string{
		"XDG_RUNTIME_DIR=" + xdgDir,
		"XDG_STATE_HOME=" + filepath.Join(xdgDir, "state"),
		"HOME=" + filepath.Join(xdgDir, "home"),
		"HC_SESSION=cold",
	})
	return xdgDir,
		filepath.Join(xdgDir, "herdr-core", "cold.sock"),
		filepath.Join(xdgDir, "state", "herdr-core", "cold", "cold.sock")
}

func TestHCStaleSocketRecovery(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("herdr-core Unix domain socket server requires Unix")
	}
	sp := map[string]string{"herdr.space": "sp1"}

	t.Run("EnsureAttachUnit recovers from stale auto-discovered socket", func(t *testing.T) {
		_, sockPath, _ := newColdHCEnv(t)
		createStaleSocket(t, sockPath)

		var (
			srv  *muxertest.FakeHCServer
			cmds [][]string
		)
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("stale socket %s still present before hc server start (err=%v)", sockPath, err)
			}
			srv = startFakeHCServerAt(t, sockPath)
			return nil, nil
		})

		got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "hc attach"})
		if err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if !reflect.DeepEqual(cmds, [][]string{{"hc", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[hc server start]]", cmds)
		}
		if srv == nil || len(srv.RunReqs()) != 1 {
			t.Fatalf("expected 1 terminal.run on recovered server; srv=%v", srv)
		}
	})

	t.Run("NewTab recovers from stale auto-discovered socket", func(t *testing.T) {
		_, sockPath, _ := newColdHCEnv(t)
		createStaleSocket(t, sockPath)
		workDir := t.TempDir()

		var (
			srv  *muxertest.FakeHCServer
			cmds [][]string
		)
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			if _, err := os.Lstat(sockPath); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("stale socket %s still present before hc server start (err=%v)", sockPath, err)
			}
			srv = startFakeHCServerAt(t, sockPath)
			return nil, nil
		})

		got, err := (hcMuxer{}).NewTab(context.Background(), Query{Shell: "hc attach"}, NewTabOpts{
			Cwd: workDir,
		})
		if err != nil || got == "" {
			t.Fatalf("NewTab = (%q, %v), want non-empty terminal id", got, err)
		}
		if !reflect.DeepEqual(cmds, [][]string{{"hc", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[hc server start]]", cmds)
		}
		if srv == nil || len(srv.RunReqs()) != 1 {
			t.Fatalf("expected 1 terminal.run on recovered server; srv=%v", srv)
		}
	})

	t.Run("stale earlier candidate falls through to live later candidate without autostart", func(t *testing.T) {
		_, staleSock, liveSock := newColdHCEnv(t)
		srv := startFakeHCServerAt(t, liveSock,
			muxertest.HCTerminal{Address: "t-live-1", Argv: []string{"sh"}, State: "live", Labels: sp},
			muxertest.HCTerminal{Address: "t-live-2", Argv: []string{"sh"}, State: "live", Labels: sp},
		)
		srv.SetScreen("t-live-1", "captured-screen")

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command when later candidate is live: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		ctx := context.Background()
		q := Query{Shell: "hc attach", Cols: 80, Rows: 24}

		// Tabs removes stale candidate #1 and connects to live candidate #2.
		createStaleSocket(t, staleSock)
		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 2 || tabs[0].ID != "t-live-1" {
			t.Fatalf("Tabs = (%+v, %v), want [t-live-1 t-live-2]", tabs, err)
		}
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed after Tabs, err=%v", staleSock, err)
		}

		// Source falls through stale candidate #1 to live candidate #2.
		createStaleSocket(t, staleSock)
		stream, err := (hcMuxer{}).Source(ctx, q, "t-live-1")
		if err != nil {
			t.Fatalf("Source: %v", err)
		}
		_ = stream.Close()
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed after Source, err=%v", staleSock, err)
		}

		// CaptureScreen falls through stale candidate #1 to live candidate #2.
		createStaleSocket(t, staleSock)
		text, err := (hcMuxer{}).CaptureScreen(ctx, q, "t-live-1")
		if err != nil || text != "captured-screen" {
			t.Fatalf("CaptureScreen = (%q, %v), want (captured-screen, nil)", text, err)
		}
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed after CaptureScreen, err=%v", staleSock, err)
		}

		// FallbackUnit falls through stale candidate #1 to live candidate #2.
		createStaleSocket(t, staleSock)
		if fb := (hcMuxer{}).FallbackUnit(ctx, q, "t-live-1"); fb != "t-live-2" {
			t.Fatalf("FallbackUnit = %q, want t-live-2", fb)
		}
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed after FallbackUnit, err=%v", staleSock, err)
		}

		// NewTab falls through stale candidate #1 to live candidate #2 without autostart.
		createStaleSocket(t, staleSock)
		newID, err := (hcMuxer{}).NewTab(ctx, q, NewTabOpts{})
		if err != nil || newID == "" {
			t.Fatalf("NewTab = (%q, %v), want created terminal id", newID, err)
		}
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed after NewTab, err=%v", staleSock, err)
		}

		// CloseTab falls through stale candidate #1 to live candidate #2.
		createStaleSocket(t, staleSock)
		if next, err := (hcMuxer{}).CloseTab(ctx, Query{Shell: "hc attach", Unit: "t-live-1"}, newID); err != nil || next != "t-live-1" {
			t.Fatalf("CloseTab = (%q, %v), want (t-live-1, nil)", next, err)
		}
		if _, err := os.Lstat(staleSock); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale candidate %s to be removed after CloseTab, err=%v", staleSock, err)
		}
	})

	t.Run("multiple stale candidates cleaned before single hc server start", func(t *testing.T) {
		_, firstSock, secondSock := newColdHCEnv(t)
		createStaleSocket(t, firstSock)
		createStaleSocket(t, secondSock)

		var cmds [][]string
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			cmds = append(cmds, append([]string{name}, args...))
			if _, err := os.Lstat(firstSock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("first stale socket %s still present before start (err=%v)", firstSock, err)
			}
			if _, err := os.Lstat(secondSock); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("second stale socket %s still present before start (err=%v)", secondSock, err)
			}
			_ = startFakeHCServerAt(t, firstSock)
			return nil, nil
		})

		got, err := (hcMuxer{}).NewTab(context.Background(), Query{Shell: "hc attach"}, NewTabOpts{})
		if err != nil || got == "" {
			t.Fatalf("NewTab = (%q, %v), want non-empty terminal id", got, err)
		}
		if !reflect.DeepEqual(cmds, [][]string{{"hc", "server", "start"}}) {
			t.Fatalf("commands = %#v, want [[hc server start]]", cmds)
		}
	})

	t.Run("explicit HC_SOCKET stale socket is never unlinked or autostarted", func(t *testing.T) {
		xdgDir, _, _ := newColdHCEnv(t)
		deadSock := filepath.Join(xdgDir, "explicit.sock")
		createStaleSocket(t, deadSock)

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command with explicit HC_SOCKET: %s %v", name, args)
			return nil, errors.New("unexpected")
		})
		withEnviron(t, []string{"HC_SOCKET=" + deadSock})

		if _, err := (hcMuxer{}).NewTab(context.Background(), Query{Shell: "hc attach"}, NewTabOpts{}); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("NewTab(HC_SOCKET) err = %v, want ECONNREFUSED", err)
		}
		if _, _, err := (hcMuxer{}).Tabs(context.Background(), Query{Shell: "hc attach"}); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("Tabs(HC_SOCKET) err = %v, want ECONNREFUSED", err)
		}
		if got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), Query{Shell: "hc attach"}); err != nil || got != "" {
			t.Fatalf("ensureAttachUnit(HC_SOCKET) = (%q, %v), want (\"\", nil)", got, err)
		}
		info, err := os.Lstat(deadSock)
		if err != nil || info.Mode()&os.ModeSocket == 0 {
			t.Fatalf("explicit HC_SOCKET %s was modified/removed: info=%v err=%v", deadSock, info, err)
		}
	})

	t.Run("symlink to stale socket is never unlinked", func(t *testing.T) {
		xdgDir, linkPath, _ := newColdHCEnv(t)
		targetSock := filepath.Join(xdgDir, "elsewhere", "dead.sock")
		createStaleSocket(t, targetSock)
		if err := os.MkdirAll(filepath.Dir(linkPath), 0o755); err != nil {
			t.Fatalf("MkdirAll: %v", err)
		}
		if err := os.Symlink(targetSock, linkPath); err != nil {
			t.Fatalf("Symlink: %v", err)
		}

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command for Tabs: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		if _, _, err := (hcMuxer{}).Tabs(context.Background(), Query{Shell: "hc attach"}); !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("Tabs(symlink) err = %v, want ECONNREFUSED", err)
		}
		if linfo, err := os.Lstat(linkPath); err != nil || linfo.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink %s was modified/removed: info=%v err=%v", linkPath, linfo, err)
		}
		if tinfo, err := os.Lstat(targetSock); err != nil || tinfo.Mode()&os.ModeSocket == 0 {
			t.Fatalf("symlink target %s was modified/removed: info=%v err=%v", targetSock, tinfo, err)
		}
	})

	t.Run("os.SameFile guard never unlinks concurrently recreated socket", func(t *testing.T) {
		_, sockPath, _ := newColdHCEnv(t)
		createStaleSocket(t, sockPath)
		oldInfo, err := os.Lstat(sockPath)
		if err != nil {
			t.Fatalf("Lstat stale socket: %v", err)
		}
		// Keep the old inode pinned via a hard link so ext4/tmpfs cannot
		// immediately recycle the exact same inode number on bind.
		holdInode := sockPath + ".old-inode"
		if err := os.Link(sockPath, holdInode); err != nil {
			t.Fatalf("Link old inode: %v", err)
		}
		t.Cleanup(func() { _ = os.Remove(holdInode) })

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command when socket was recreated: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		var (
			attempts int
			newInfo  os.FileInfo
			tabs     []Tab
		)
		err = hcWithSocket(context.Background(), false, func(sock string) error {
			attempts++
			if attempts == 1 {
				// Simulate another process removing the stale inode and binding
				// a fresh live hc server (new inode) at the exact same path before recovery runs.
				if err := os.Remove(sockPath); err != nil {
					return err
				}
				_ = startFakeHCServerAt(t, sockPath, muxertest.HCTerminal{
					Address: "t-recreated", Argv: []string{"sh"}, State: "live", Labels: sp,
				})
				var lerr error
				newInfo, lerr = os.Lstat(sockPath)
				if lerr != nil {
					return lerr
				}
				if os.SameFile(oldInfo, newInfo) {
					t.Fatalf("expected distinct inode for recreated socket")
				}
				return syscall.ECONNREFUSED
			}
			var err error
			tabs, _, err = hcHubFor(sock).Tabs(context.Background(), Query{Shell: "hc attach"})
			return err
		})
		if err != nil {
			t.Fatalf("hcWithSocket after concurrent recreate failed: %v", err)
		}
		if attempts != 2 || len(tabs) != 1 || tabs[0].ID != "t-recreated" {
			t.Fatalf("attempts=%d tabs=%+v, want attempts=2 tabs=[t-recreated]", attempts, tabs)
		}
		curInfo, lerr := os.Lstat(sockPath)
		if lerr != nil || !os.SameFile(newInfo, curInfo) {
			t.Fatalf("recreated socket was unlinked or replaced: lerr=%v sameFile=%v", lerr, lerr == nil && os.SameFile(newInfo, curInfo))
		}
	})

	t.Run("concurrent ENOENT is treated as recoverable", func(t *testing.T) {
		// Sub-case 1: ENOENT falls through to a remaining live candidate without autostart.
		_, firstSock, liveSock := newColdHCEnv(t)
		createStaleSocket(t, firstSock)
		_ = startFakeHCServerAt(t, liveSock, muxertest.HCTerminal{
			Address: "t-enoent-fb", Argv: []string{"sh"}, State: "live", Labels: sp,
		})
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command on ENOENT fallback: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		var (
			removed bool
			tabs    []Tab
		)
		err := hcWithSocket(context.Background(), false, func(sock string) error {
			if !removed && sock == firstSock {
				// Simulate a concurrent cleanup unlinking firstSock before dial.
				removed = true
				_ = os.Remove(firstSock)
			}
			var err error
			tabs, _, err = hcHubFor(sock).Tabs(context.Background(), Query{Shell: "hc attach"})
			return err
		})
		if err != nil || len(tabs) != 1 || tabs[0].ID != "t-enoent-fb" {
			t.Fatalf("ENOENT fallback = (%+v, %v), want [t-enoent-fb]", tabs, err)
		}

		// Sub-case 2: ENOENT with no remaining candidate triggers single cold-start when allowStart=true.
		_, soloSock, _ := newColdHCEnv(t)
		createStaleSocket(t, soloSock)
		var starts atomic.Int32
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			starts.Add(1)
			_ = startFakeHCServerAt(t, soloSock, muxertest.HCTerminal{
				Address: "t-enoent-start", Argv: []string{"sh"}, State: "live", Labels: sp,
			})
			return nil, nil
		})
		removed = false
		tabs = nil
		err = hcWithSocket(context.Background(), true, func(sock string) error {
			if !removed {
				removed = true
				_ = os.Remove(sock)
			}
			var err error
			tabs, _, err = hcHubFor(sock).Tabs(context.Background(), Query{Shell: "hc attach"})
			return err
		})
		if err != nil || len(tabs) != 1 || tabs[0].ID != "t-enoent-start" {
			t.Fatalf("ENOENT cold-start = (%+v, %v), want [t-enoent-start]", tabs, err)
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("hc server start count after ENOENT = %d, want 1", got)
		}
	})

	t.Run("switching hc socket candidate paths evicts previous hub via closeHCHub", func(t *testing.T) {
		_, runSock, stateSock := newColdHCEnv(t)
		srv1 := startFakeHCServerAt(t, runSock, muxertest.HCTerminal{
			Address: "t-old", Argv: []string{"sh"}, State: "live", Labels: sp,
		})
		ctx := context.Background()
		q := Query{Shell: "hc attach"}

		tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].ID != "t-old" {
			t.Fatalf("phase 1 Tabs = (%+v, %v), want [t-old]", tabs, err)
		}
		hcHubs.mu.Lock()
		oldHub, ok := hcHubs.hubs[runSock]
		hcHubs.mu.Unlock()
		if !ok || oldHub == nil {
			t.Fatalf("expected cached hcHub for %s", runSock)
		}
		oldHub.mu.Lock()
		oldConn := oldHub.conn
		oldHub.mu.Unlock()

		// srv1 stops leaving a stale runSock; srv2 runs at stateSock.
		srv1.Close()
		if oldConn != nil {
			waitClosed(t, oldConn.done, "old hcHub to observe srv1 close")
		}
		createStaleSocket(t, runSock)
		_ = startFakeHCServerAt(t, stateSock, muxertest.HCTerminal{
			Address: "t-new", Argv: []string{"sh"}, State: "live", Labels: sp,
		})

		tabs, _, err = (hcMuxer{}).Tabs(ctx, q)
		if err != nil || len(tabs) != 1 || tabs[0].ID != "t-new" {
			t.Fatalf("phase 2 Tabs = (%+v, %v), want [t-new]", tabs, err)
		}

		hcHubs.mu.Lock()
		_, oldStillCached := hcHubs.hubs[runSock]
		_, newCached := hcHubs.hubs[stateSock]
		hcHubs.mu.Unlock()
		if oldStillCached {
			t.Fatalf("stale socket hub %s was not evicted from hcHubs on path switch", runSock)
		}
		if !newCached {
			t.Fatalf("new socket hub %s missing from hcHubs after path switch", stateSock)
		}
	})

	t.Run("no infinite loop when hc server start still leaves refusing socket", func(t *testing.T) {
		_, sockPath, _ := newColdHCEnv(t)
		createStaleSocket(t, sockPath)

		var starts atomic.Int32
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			starts.Add(1)
			createStaleSocket(t, sockPath)
			return nil, nil
		})

		_, err := (hcMuxer{}).NewTab(context.Background(), Query{Shell: "hc attach"}, NewTabOpts{})
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatalf("NewTab err = %v, want ECONNREFUSED", err)
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("hc server start count = %d, want 1", got)
		}
	})

	t.Run("no infinite loop when hc server start fails", func(t *testing.T) {
		_, sockPath, _ := newColdHCEnv(t)
		createStaleSocket(t, sockPath)

		var starts atomic.Int32
		startErr := errors.New("hc start failed")
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			starts.Add(1)
			return nil, startErr
		})

		_, err := (hcMuxer{}).NewTab(context.Background(), Query{Shell: "hc attach"}, NewTabOpts{})
		if !errors.Is(err, startErr) {
			t.Fatalf("NewTab err = %v, want %v", err, startErr)
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("hc server start count = %d, want 1", got)
		}
	})

	t.Run("concurrent stale socket recovery serializes single start", func(t *testing.T) {
		_, sockPath, _ := newColdHCEnv(t)
		createStaleSocket(t, sockPath)

		var starts atomic.Int32
		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			starts.Add(1)
			_ = startFakeHCServerAt(t, sockPath)
			return nil, nil
		})

		const workers = 6
		errs := make(chan error, workers)
		var wg sync.WaitGroup
		for range workers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				id, err := (hcMuxer{}).NewTab(context.Background(), Query{Shell: "hc attach"}, NewTabOpts{})
				if err != nil {
					errs <- err
					return
				}
				if id == "" {
					errs <- errors.New("empty terminal id")
					return
				}
				errs <- nil
			}()
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			if err != nil {
				t.Fatalf("concurrent NewTab failed: %v", err)
			}
		}
		if got := starts.Load(); got != 1 {
			t.Fatalf("hc server start count = %d, want 1", got)
		}
	})

	t.Run("steady-state live server performs zero throwaway probe dials", func(t *testing.T) {
		_, sockPath, _ := newColdHCEnv(t)
		srv := startFakeHCServerAt(t, sockPath, muxertest.HCTerminal{
			Address: "t-steady-1", Argv: []string{"sh"}, State: "live", Labels: sp,
		})
		srv.SetScreen("t-steady-1", "steady-screen")

		withRunDir(t, func(_ context.Context, _, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected start command on live server: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		ctx := context.Background()
		q := Query{Shell: "hc attach", Cols: 80, Rows: 24}

		if got, err := hcSockets.ensureSocket(ctx); err != nil || got != sockPath {
			t.Fatalf("hcSockets.ensureSocket = (%q, %v), want (%q, nil)", got, err, sockPath)
		}
		if n := srv.AcceptedConns(); n != 0 {
			t.Fatalf("AcceptedConns after hcSockets.ensureSocket = %d, want 0 (no probe dial)", n)
		}

		for i := range 5 {
			tabs, _, err := (hcMuxer{}).Tabs(ctx, q)
			if err != nil || len(tabs) != 1 || tabs[0].ID != "t-steady-1" {
				t.Fatalf("Tabs[%d] = (%+v, %v), want [t-steady-1]", i, tabs, err)
			}
		}
		if n := srv.AcceptedConns(); n != 1 {
			t.Fatalf("AcceptedConns after 5 Tabs calls = %d, want 1 (single persistent hub, zero probe dials)", n)
		}

		if got, err := (hcMuxer{}).ensureAttachUnit(ctx, q); err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		if got, err := (hcMuxer{}).SelectTab(ctx, q, "t-steady-1"); err != nil || got != "t-steady-1" {
			t.Fatalf("SelectTab = (%q, %v), want (t-steady-1, nil)", got, err)
		}
		if text, err := (hcMuxer{}).CaptureScreen(ctx, q, "t-steady-1"); err != nil || text != "steady-screen" {
			t.Fatalf("CaptureScreen = (%q, %v), want (steady-screen, nil)", text, err)
		}
		if got, err := (hcMuxer{}).NewTab(ctx, q, NewTabOpts{}); err != nil || got == "" {
			t.Fatalf("NewTab = (%q, %v), want non-empty terminal id", got, err)
		}
		if n := srv.AcceptedConns(); n != 1 {
			t.Fatalf("AcceptedConns after EnsureAttachUnit+SelectTab+CaptureScreen+NewTab = %d, want 1", n)
		}

		stream, err := (hcMuxer{}).Source(ctx, q, "t-steady-1")
		if err != nil {
			t.Fatalf("Source: %v", err)
		}
		_ = stream.Close()
		if n := srv.AcceptedConns(); n != 2 {
			t.Fatalf("AcceptedConns after Source = %d, want 2 (1 hub + 1 stream, zero probe dials)", n)
		}
	})
}
