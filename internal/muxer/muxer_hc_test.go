package muxer

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/muxer/muxertest"
)

// TestHCProviderRegistry pins hc's registration as a speak-a-core ProtoSource
// provider, its install-picker command, and its nesting-env stripping.
func TestHCProviderRegistry(t *testing.T) {
	t.Parallel()
	var found *Provider
	for i := range muxers {
		if muxers[i].Name() == "hc" {
			found = &muxers[i]
			break
		}
	}
	if found == nil {
		t.Fatal("hc provider not registered in muxers")
	}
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
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
		return nil, errors.New("unexpected subprocess")
	})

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
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
		return nil, errors.New("unexpected subprocess")
	})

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
		if runtime.GOOS == "windows" {
			t.Skip("unix-domain sockets are not supported on windows")
		}
		tmp, err := os.MkdirTemp("/tmp", "hc-att-stale-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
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
	if runtime.GOOS == "windows" {
		t.Skip("unix-domain sockets are not supported on windows")
	}
	tmp, err := os.MkdirTemp("/tmp", "hc-sw-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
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
