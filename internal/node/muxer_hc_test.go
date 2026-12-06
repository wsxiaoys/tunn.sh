package node

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// TestHCProviderRegistry pins hc's registration as a speak-a-core protoSource
// provider, its install-picker command, and its nesting-env stripping.
func TestHCProviderRegistry(t *testing.T) {
	var found *muxProvider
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
	if asProtoSource(*found) == nil {
		t.Error("hcMuxer does not implement protoSource")
	}
	if asUnitFallbacker(*found) == nil {
		t.Error("hcMuxer does not implement unitFallbacker")
	}
	if got := found.AttachCmd(); got != "hc attach" {
		t.Errorf("hc AttachCmd = %q, want %q", got, "hc attach")
	}
	if got := found.ChildEnv(); got != nil {
		t.Errorf("hc ChildEnv = %v, want nil", got)
	}
	if got := found.Cwd(context.Background(), muxQuery{shell: "hc attach"}); got != "" {
		t.Errorf("hc Cwd = %q, want empty", got)
	}
	for _, k := range []string{"HC_TERMINAL_ID", "HC_SCOPE", "HC_SOCKET", "HC_SESSION"} {
		if !found.StripEnv(k) || !nestingEnv(k) {
			t.Errorf("nestingEnv/StripEnv(%q) = false, want true", k)
		}
	}
	for _, k := range []string{"TERM_PROGRAM", "OSC7577_TOKEN", "PATH", "HOME"} {
		if found.StripEnv(k) {
			t.Errorf("hc.StripEnv(%q) = true, want false", k)
		}
	}
	if m := activeMuxer(context.Background(), muxQuery{shell: "hc attach"}); m == nil || m.Name() != "hc" {
		t.Errorf("activeMuxer(\"hc attach\") = %v, want hc", m)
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
		hcTerminal{
			Address: "t1",
			Argv:    []string{"/bin/sh"},
			Cwd:     dirInit,
			State:   "live",
			Status:  &hcStatus{State: "working", Msg: "running tests"},
			Records: map[string]hcStatus{
				"gate": {State: "blocked", Kind: "permission", Msg: "Allow push?"},
			},
			Foreground: &hcForeground{PID: 101, Name: "sh", Cwd: dirLive},
		},
		hcTerminal{
			Address: "t4",
			Name:    "worker",
			Title:   "ignored-by-name",
			Cwd:     dirInit,
			State:   "live",
			Status:  &hcStatus{State: "working", Msg: "indexing"},
		},
		hcTerminal{
			Address: "t5",
			Argv:    []string{"bash"},
			Cwd:     dirInit,
			State:   "live",
		},
		hcTerminal{
			Address: "t6",
			Name:    "done-term",
			Cwd:     dirInit,
			State:   "finished",
		},
	)
	withEnviron(t, []string{"HC_SOCKET=" + srv.sockPath})
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
		return nil, errors.New("unexpected subprocess")
	})

	tabs, cwd, err := (hcMuxer{}).Tabs(context.Background(), muxQuery{shell: "hc attach", unit: "t1", needCwd: true})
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
		hcTerminal{Address: "t1", Argv: []string{"bash"}, State: "live"},
		hcTerminal{Address: "t2", Argv: []string{"bash"}, State: "live"},
	)
	withEnviron(t, []string{"HC_SOCKET=" + srv.sockPath})
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
		return nil, errors.New("unexpected subprocess")
	})

	ctx := context.Background()
	hc := term{shell: "hc attach", unit: "t1"}

	// SelectTab is identity.
	next, err := muxerTabAction(ctx, hc, tabRequest{Action: "select", ID: "t2"})
	if err != nil || next != "t2" {
		t.Fatalf("select = (%q, %v), want (t2, nil)", next, err)
	}

	// NewTab with valid directory cwd and harness passes cwd and argv.
	next, err = muxerTabAction(ctx, hc, tabRequest{Action: "new", Cwd: work, Harness: "claude"})
	if err != nil || next == "" || next == "t1" {
		t.Fatalf("new(claude) = (%q, %v)", next, err)
	}
	// NewTab with empty harness omits argv; non-existent cwd falls back to homeDir
	// and Workspace is ignored even when it names an existing directory.
	next2, err := muxerTabAction(ctx, hc, tabRequest{Action: "new", Workspace: work, Cwd: "/no/such/hc/cwd"})
	if err != nil || next2 == "" || next2 == next {
		t.Fatalf("new(plain) = (%q, %v)", next2, err)
	}
	// NewTab with harness and prompt passes full interactive argv.
	nextPrompt, err := muxerTabAction(ctx, hc, tabRequest{Action: "new", Cwd: work, Harness: "opencode", Prompt: "summarize recent commits"})
	if err != nil || nextPrompt == "" {
		t.Fatalf("new(opencode+prompt) = (%q, %v)", nextPrompt, err)
	}
	// Unknown harness or prompt without harness fails before any RPC.
	if _, err := muxerTabAction(ctx, hc, tabRequest{Action: "new", Harness: "unknown-harness"}); err == nil {
		t.Fatal("accepted unknown harness")
	}
	if _, err := muxerTabAction(ctx, hc, tabRequest{Action: "new", Prompt: "hello"}); err == nil {
		t.Fatal("accepted prompt without harness")
	}

	srv.mu.Lock()
	if len(srv.runReqs) != 3 {
		srv.mu.Unlock()
		t.Fatalf("runReqs = %d, want 3", len(srv.runReqs))
	}
	r0, r1, r2 := srv.runReqs[0], srv.runReqs[1], srv.runReqs[2]
	srv.mu.Unlock()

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
	nextClose, err := muxerTabAction(ctx, hc, tabRequest{Action: "close", ID: next2})
	if err != nil || nextClose != "t1" {
		t.Fatalf("close non-active = (%q, %v), want (t1, nil)", nextClose, err)
	}
	// CloseTab of active returns surviving neighbour t2.
	nextClose, err = muxerTabAction(ctx, hc, tabRequest{Action: "close", ID: "t1"})
	if err != nil || nextClose != "t2" {
		t.Fatalf("close active = (%q, %v), want (t2, nil)", nextClose, err)
	}
}

// TestHCEnsureAttachUnit verifies ensureAttachUnit creates one terminal via
// RPC when none exist, is a no-op when live terminals already exist, returns ""
// (in-process protoSource attach), and starts the core once via `hc server
// start` when no socket exists yet and HC_SOCKET is unset.
func TestHCEnsureAttachUnit(t *testing.T) {
	t.Run("zero live terminals creates one via RPC", func(t *testing.T) {
		srv := startFakeHCServer(t)
		withEnviron(t, []string{"HC_SOCKET=" + srv.sockPath})
		withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
			t.Fatalf("unexpected CLI subprocess: %s %v", name, args)
			return nil, errors.New("unexpected")
		})

		got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"})
		if err != nil || got != "" {
			t.Fatalf("ensureAttachUnit = (%q, %v), want (\"\", nil)", got, err)
		}
		tabs, _, err := (hcMuxer{}).Tabs(context.Background(), muxQuery{shell: "hc attach"})
		if err != nil || len(tabs) != 1 {
			t.Fatalf("Tabs after ensure = (%+v, %v), want 1 terminal", tabs, err)
		}

		// Second call does not create another terminal.
		if got, err := (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"}); err != nil || got != "" {
			t.Fatalf("second ensureAttachUnit = (%q, %v)", got, err)
		}
		srv.mu.Lock()
		runs := len(srv.runReqs)
		srv.mu.Unlock()
		if runs != 1 {
			t.Errorf("terminal.run calls = %d, want 1", runs)
		}
	})

	t.Run("zero-state starts core via hc server start when HC_SOCKET unset", func(t *testing.T) {
		tmp, err := os.MkdirTemp("/tmp", "hc-zstart-*")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(tmp) })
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
		_, _ = (hcMuxer{}).ensureAttachUnit(context.Background(), muxQuery{shell: "hc attach"})
		if len(started) != 1 || started[0] != "hc server start" {
			t.Fatalf("zero-state commands = %v, want [hc server start]", started)
		}
	})
}

// TestHCRunProtoRetargetAndFallback drives session.runProto end-to-end with
// hcMuxer against a fake framed hc server, verifying initial unit resolution,
// select/new/close retargeting with protoSwitchReset, unrelated close
// preservation, and spontaneous exit fallback via unitFallbacker.
func TestHCRunProtoRetargetAndFallback(t *testing.T) {
	srv := startFakeHCServer(t,
		hcTerminal{Address: "t1", Argv: []string{"sh"}, State: "live"},
		hcTerminal{Address: "t2", Argv: []string{"sh"}, State: "live"},
	)
	withEnviron(t, []string{"HC_SOCKET=" + srv.sockPath})

	ch := newFakeSSHChannel()
	s := &session{
		srv:  &innerServer{shell: "hc attach"},
		ch:   ch,
		pty:  &ptyRequest{Term: "xterm-256color", Cols: 80, Rows: 24, Width: 640, H: 384},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		s.hangup()
		_ = ch.Close()
		select {
		case <-s.done:
		case <-time.After(2 * time.Second):
		}
	})

	if src := s.protoSource(); src == nil {
		t.Fatal("session.protoSource() = nil for hc attach, want hcMuxer")
	}

	go s.runProto(hcMuxer{})

	waitOutput(t, ch, "[unit:t1]")
	s.mu.Lock()
	selected := s.selectedUnit
	s.mu.Unlock()
	if selected != "t1" {
		t.Fatalf("initial selectedUnit = %q, want t1", selected)
	}

	// Select t2 -> switches stream, emits protoSwitchReset, routes input to t2.
	if err := s.tabAction(tabRequest{Action: "select", ID: "t2"}); err != nil {
		t.Fatalf("tabAction(select, t2): %v", err)
	}
	waitOutput(t, ch, protoSwitchReset)
	waitOutput(t, ch, "[unit:t2]")
	ch.feedInput("ping\n")
	waitOutput(t, ch, "[unit:t2]ping")

	// New tab creates t3 and retargets onto it.
	if err := s.tabAction(tabRequest{Action: "new"}); err != nil {
		t.Fatalf("tabAction(new): %v", err)
	}
	waitOutput(t, ch, "[unit:t3]")
	ch.feedInput("hello\n")
	waitOutput(t, ch, "[unit:t3]hello")

	// Closing unrelated t1 keeps active t3 stream intact.
	s.mu.Lock()
	psBefore := s.proto
	s.mu.Unlock()
	if err := s.tabAction(tabRequest{Action: "close", ID: "t1"}); err != nil {
		t.Fatalf("tabAction(close, t1): %v", err)
	}
	s.mu.Lock()
	psAfter := s.proto
	selected = s.selectedUnit
	s.mu.Unlock()
	if psAfter != psBefore || selected != "t3" {
		t.Fatalf("unrelated close disturbed stream or selection (selected=%q)", selected)
	}

	// Closing active t3 retargets to surviving neighbour t2 without ending session.
	if err := s.tabAction(tabRequest{Action: "close", ID: "t3"}); err != nil {
		t.Fatalf("tabAction(close, t3): %v", err)
	}
	waitOutput(t, ch, "[unit:t2]")
	select {
	case <-s.done:
		t.Fatal("session ended after closing active tab while t2 remained")
	default:
	}

	// Spontaneous exit on last remaining t2 (finished + CLOSE frame) ends cleanly.
	srv.mu.Lock()
	srv.terms["t2"].State = "finished"
	srv.seq++
	evSeq := srv.seq
	srv.mu.Unlock()
	srv.broadcastEvent(evSeq, "finished", "t2", map[string]any{"reason": "exited", "exit_code": 0})
	srv.sendToTerminal("t2", hcFrameClose, []byte(`{"reason":"exited","exit_code":0,"signal":null}`))

	select {
	case <-s.done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish after last terminal exited")
	}
}

// TestShellAttachBoundedContext verifies that session.shellAttach runs a TUI
// muxer's ensure step under a context with a deadline bounded by stateTimeout.
func TestShellAttachBoundedContext(t *testing.T) {
	var gotCtx context.Context
	withRun(t, func(ctx context.Context, _ string, _ ...string) ([]byte, error) {
		gotCtx = ctx
		return []byte(`{"windows":[]}`), nil
	})

	s := &session{srv: &innerServer{shell: "tuios attach"}}
	m, cmd := s.shellAttach()
	if m == nil || m.Name() != "tuios" {
		t.Fatalf("shellAttach muxer = %v, want tuios", m)
	}
	if cmd != "tuios attach" {
		t.Errorf("shellAttach cmd = %q, want %q", cmd, "tuios attach")
	}
	if gotCtx == nil {
		t.Fatal("runContext was not called")
	}
	deadline, ok := gotCtx.Deadline()
	if !ok {
		t.Fatal("ensure context has no deadline; want bounded by stateTimeout")
	}
	if rem := time.Until(deadline); rem <= 0 || rem > stateTimeout+time.Second {
		t.Errorf("ensure deadline remaining = %v, want within (0, %v]", rem, stateTimeout+time.Second)
	}
}

// discardSSHChannel is a minimal ssh.Channel stub for unit tests that only need
// session.launch to run off-goroutine without a real SSH transport.
type discardSSHChannel struct{}

func (discardSSHChannel) Read([]byte) (int, error)                       { return 0, io.EOF }
func (discardSSHChannel) Write(p []byte) (int, error)                    { return len(p), nil }
func (discardSSHChannel) Close() error                                   { return nil }
func (discardSSHChannel) CloseWrite() error                              { return nil }
func (discardSSHChannel) SendRequest(string, bool, []byte) (bool, error) { return true, nil }
func (discardSSHChannel) Stderr() io.ReadWriter                          { return discardRW{} }

type discardRW struct{}

func (discardRW) Read([]byte) (int, error)    { return 0, io.EOF }
func (discardRW) Write(p []byte) (int, error) { return len(p), nil }

// TestLaunchDoesNotBlockOnEnsure verifies that session.launch returns
// immediately instead of running hc's attach-time ensure on the serve(reqs)
// goroutine.
func TestLaunchDoesNotBlockOnEnsure(t *testing.T) {
	withEnviron(t, []string{
		"XDG_RUNTIME_DIR=" + t.TempDir(),
		"XDG_STATE_HOME=" + t.TempDir(),
		"HC_SESSION=launch-nonblock",
	})
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	withRunDir(t, func(ctx context.Context, _, _ string, _ ...string) ([]byte, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil, errors.New("released")
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	})

	s := &session{
		srv:  &innerServer{shell: "hc attach"},
		ch:   discardSSHChannel{},
		kind: "shell",
		pty:  &ptyRequest{Cols: 80, Rows: 24},
		done: make(chan struct{}),
	}
	t.Cleanup(func() {
		close(release)
		select {
		case <-s.done:
		case <-time.After(3 * time.Second):
		}
	})

	launched := make(chan struct{})
	go func() {
		s.launch()
		close(launched)
	}()

	select {
	case <-launched:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("launch() blocked on muxer ensure instead of running it in the launched goroutine")
	}
	select {
	case <-entered:
	case <-time.After(2 * time.Second):
		t.Fatal("ensure never ran in the launched goroutine")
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
		hcTerminal{
			Address:  "t1",
			Title:    "old osc title",
			Agent:    "bash",
			Cwd:      workDir,
			State:    "live",
			StatusMs: &statusMs,
			Status: &hcStatus{
				State:    "working",
				Msg:      "Running tests",
				App:      "claude",
				Title:    "Fix login race",
				Progress: &p65,
			},
		},
		hcTerminal{
			Address: "t2",
			Name:    "deploy",
			Agent:   "codex",
			Cwd:     workDir,
			State:   "live",
			Status: &hcStatus{
				State:    "working",
				Title:    "Ignored by explicit Name",
				Progress: &pBad,
			},
		},
	)
	withEnviron(t, []string{"HC_SOCKET=" + srv.sockPath})

	tabs, _, err := muxerTabs(context.Background(), hcMuxer{}, muxQuery{shell: "hc attach"})
	if err != nil {
		t.Fatalf("muxerTabs err = %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}

	if tabs[0].Title != "Fix login race" || tabs[0].App != "claude" || tabs[0].WorkspaceLabel != "api" || tabs[0].CwdLabel != "" {
		t.Errorf("tab[0] = (title=%q app=%q wsLabel=%q cwdLabel=%q)", tabs[0].Title, tabs[0].App, tabs[0].WorkspaceLabel, tabs[0].CwdLabel)
	}
	if tabs[0].Status == nil || tabs[0].Status.Progress == nil || *tabs[0].Status.Progress != 65 || tabs[0].Status.Since != "2026-12-06T07:30:15Z" {
		t.Errorf("tab[0].Status = %+v, want Progress=65 Since=2026-12-06T07:30:15Z", tabs[0].Status)
	}

	if tabs[1].Title != "deploy" || tabs[1].App != "codex" || tabs[1].CwdLabel != "" {
		t.Errorf("tab[1] = (title=%q app=%q cwdLabel=%q)", tabs[1].Title, tabs[1].App, tabs[1].CwdLabel)
	}
	if tabs[1].Status == nil || tabs[1].Status.Progress != nil {
		t.Errorf("tab[1].Status = %+v, want Progress=nil for out-of-range 105", tabs[1].Status)
	}
}
