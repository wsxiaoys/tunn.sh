package muxer

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"tunn.sh/cmd/tunn-app/internal/muxer/muxertest"
)

func TestValidateInputRequest(t *testing.T) {
	t.Parallel()

	if err := ValidateInputRequest(InputRequest{}); !errors.Is(err, ErrEmptyInput) {
		t.Fatalf("empty InputRequest err = %v, want ErrEmptyInput", err)
	}

	allKeys := []string{
		"Enter", "Escape", "Up", "Down", "Left", "Right",
		"Tab", "Backspace", "Space", "Ctrl-C", "Ctrl-D", "Ctrl-U", "Ctrl-K",
		"enter", "ctrl-c",
	}
	if err := ValidateInputRequest(InputRequest{Keys: allKeys}); err != nil {
		t.Fatalf("ValidateInputRequest(allKeys) = %v, want nil", err)
	}

	for _, bad := range []string{"", " ", "C-c", "BSpace", "F1", "Enter; kill-server", "esc"} {
		err := ValidateInputRequest(InputRequest{Keys: []string{bad}})
		if !errors.Is(err, ErrInvalidKey) {
			t.Errorf("ValidateInputRequest(key=%q) = %v, want ErrInvalidKey", bad, err)
		}
	}
}

func TestHCForegroundCaptureAndSendInput(t *testing.T) {
	workDir := t.TempDir()
	pid := uint32(4321)
	srv := startFakeHCServer(t,
		muxertest.HCTerminal{
			Address: "t1",
			Argv:    []string{"bash"},
			Cwd:     workDir,
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
			Foreground: &muxertest.HCForeground{
				PID:  9001,
				Name: "claude",
				Argv: []string{"claude", "--resume"},
				Cwd:  workDir,
			},
		},
		muxertest.HCTerminal{
			Address: "t2",
			Argv:    []string{"/bin/zsh", "-l"},
			Cwd:     workDir,
			PID:     &pid,
			State:   "live",
			Labels:  map[string]string{"herdr.space": "sp1"},
		},
	)
	srv.SetScreen("t1", "prompt> hello\n")
	withEnviron(t, []string{"HC_SOCKET=" + srv.SockPath})
	forbidSubprocess(t)

	ctx := context.Background()
	q := Query{Shell: "hc attach", NeedCwd: true}

	// 1. Foreground metadata populated from hcTerminal.Foreground and fallback PID/Argv,
	//    and omitted from Tab JSON wire serialization (preserving mobile TermState contract).
	tabs, _, err := Tabs(ctx, hcMuxer{}, q)
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(tabs) != 2 {
		t.Fatalf("len(tabs) = %d, want 2", len(tabs))
	}
	fg0 := tabs[0].Foreground
	if fg0 == nil || fg0.PID != 9001 || fg0.Name != "claude" || !slices.Equal(fg0.Argv, []string{"claude", "--resume"}) || fg0.Cwd != workDir {
		t.Fatalf("tab[0].Foreground = %+v", fg0)
	}
	fg1 := tabs[1].Foreground
	if fg1 == nil || fg1.PID != 4321 || fg1.Name != "zsh" || !slices.Equal(fg1.Argv, []string{"/bin/zsh", "-l"}) || fg1.Cwd != workDir {
		t.Fatalf("tab[1].Foreground = %+v", fg1)
	}
	rawTab, err := json.Marshal(tabs[0])
	if err != nil {
		t.Fatalf("Marshal tab: %v", err)
	}
	if strings.Contains(string(rawTab), `"foreground"`) {
		t.Fatalf("Tab wire JSON unexpectedly included foreground: %s", rawTab)
	}

	// 2. CaptureScreenWithOptions with ANSI=true accurately reports ansi=false for hc.
	screen, isANSI, err := CaptureScreenWithOptions(ctx, hcMuxer{}, q, "t1", CaptureScreenOpts{ANSI: true})
	if err != nil || isANSI || screen != "prompt> hello\n" {
		t.Fatalf("CaptureScreenWithOptions(hc, ANSI=true) = (%q, %v, %v), want (prompt> hello\\n, false, nil)", screen, isANSI, err)
	}
	if _, _, err := CaptureScreenWithOptions(ctx, hcMuxer{}, q, "missing", CaptureScreenOpts{ANSI: false}); !errors.Is(err, ErrTabNotFound) {
		t.Fatalf("CaptureScreenWithOptions(missing) err = %v, want ErrTabNotFound", err)
	}

	// 3. SendInput: Text+Submit calls terminal.send(force=true) once without extra Enter key.
	if err := SendInput(ctx, hcMuxer{}, q, "t1", InputRequest{Text: "echo hi", Submit: true}); err != nil {
		t.Fatalf("SendInput(text+submit): %v", err)
	}
	sendReqs := srv.SendReqs()
	if len(sendReqs) != 1 || sendReqs[0].Terminal != "t1" || sendReqs[0].Text != "echo hi" || !sendReqs[0].Force {
		t.Fatalf("sendReqs = %+v", sendReqs)
	}
	if keysReqs := srv.KeysReqs(); len(keysReqs) != 0 {
		t.Fatalf("unexpected keysReqs after text+submit (would double-enter): %+v", keysReqs)
	}

	// 4. SendInput: all 13 canonical keys map to exact hc key names.
	allKeys := []string{
		"Enter", "Escape", "Up", "Down", "Left", "Right",
		"Tab", "Backspace", "Space", "Ctrl-C", "Ctrl-D", "Ctrl-U", "Ctrl-K",
	}
	if err := SendInput(ctx, hcMuxer{}, q, "t1", InputRequest{Keys: allKeys}); err != nil {
		t.Fatalf("SendInput(allKeys): %v", err)
	}
	// Submit alone sends ["enter"].
	if err := SendInput(ctx, hcMuxer{}, q, "t1", InputRequest{Submit: true}); err != nil {
		t.Fatalf("SendInput(submit): %v", err)
	}
	// Keys + Submit appends "enter".
	if err := SendInput(ctx, hcMuxer{}, q, "t1", InputRequest{Keys: []string{"Down"}, Submit: true}); err != nil {
		t.Fatalf("SendInput(down+submit): %v", err)
	}
	keysReqs := srv.KeysReqs()
	if len(keysReqs) != 3 {
		t.Fatalf("len(keysReqs) = %d, want 3: %+v", len(keysReqs), keysReqs)
	}
	wantHCKeys := []string{
		"enter", "esc", "up", "down", "left", "right",
		"tab", "backspace", "space", "ctrl+c", "ctrl+d", "ctrl+u", "ctrl+k",
	}
	if !slices.Equal(keysReqs[0].Keys, wantHCKeys) {
		t.Errorf("keysReqs[0].Keys = %v, want %v", keysReqs[0].Keys, wantHCKeys)
	}
	if !slices.Equal(keysReqs[1].Keys, []string{"enter"}) {
		t.Errorf("keysReqs[1].Keys = %v, want [enter]", keysReqs[1].Keys)
	}
	if !slices.Equal(keysReqs[2].Keys, []string{"down", "enter"}) {
		t.Errorf("keysReqs[2].Keys = %v, want [down enter]", keysReqs[2].Keys)
	}

	// 5. Interrupt calls terminal.interrupt.
	if err := SendInput(ctx, hcMuxer{}, q, "t1", InputRequest{Interrupt: true}); err != nil {
		t.Fatalf("SendInput(interrupt): %v", err)
	}
	intReqs := srv.InterruptReqs()
	if len(intReqs) != 1 || intReqs[0].Terminal != "t1" {
		t.Fatalf("interruptReqs = %+v", intReqs)
	}

	// 6. Unknown tab returns ErrTabNotFound; invalid key returns ErrInvalidKey without RPC.
	if err := SendInput(ctx, hcMuxer{}, q, "no-such-tab", InputRequest{Interrupt: true}); !errors.Is(err, ErrTabNotFound) {
		t.Fatalf("SendInput(no-such-tab) err = %v, want ErrTabNotFound", err)
	}
	beforeKeys := len(srv.KeysReqs())
	if err := SendInput(ctx, hcMuxer{}, q, "t1", InputRequest{Keys: []string{"BadKey"}}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("SendInput(BadKey) err = %v, want ErrInvalidKey", err)
	}
	if len(srv.KeysReqs()) != beforeKeys {
		t.Fatal("invalid key unexpectedly issued terminal.keys RPC")
	}
}

func TestRexForegroundCaptureANSIAndSendInput(t *testing.T) {
	workDir := t.TempDir()
	fs := newFakeRexServer(t)
	fs.AddSession(&muxertest.FakeRexSession{
		SessionID: "session:1",
		Label:     "dev",
		Blocks: []*muxertest.FakeRexBlock{
			{
				BlockID: "block:1",
				Label:   "agent",
				Foreground: map[string]any{
					"pid":    777,
					"name":   "claude",
					"argv0":  "claude",
					"script": "/usr/local/bin/claude",
					"cwd":    workDir,
				},
				FormatVT: "\x1b[32mgreen\x1b[0m\n",
			},
		},
	})
	fs.SetRPCHook(func(_ string, method string, payload map[string]any) (bool, any, any) {
		if method != "com.superlogical.terminal.format" {
			return false, nil, nil
		}
		args, _ := payload["args"].(map[string]any)
		if args["format"] == "text" {
			return true, map[string]any{"content": "green\n", "eof": true, "total": 6}, nil
		}
		return false, nil, nil
	})
	withEnviron(t, []string{"REX_SERVER=unix://" + fs.SockPath})
	forbidSubprocess(t)

	ctx := context.Background()
	q := Query{Shell: "rex attach", NeedCwd: true}

	// 1. Foreground populated and excluded from Tab wire JSON.
	tabs, _, err := Tabs(ctx, rexMuxer{}, q)
	if err != nil {
		t.Fatalf("Tabs err = %v", err)
	}
	if len(tabs) != 1 {
		t.Fatalf("len(tabs) = %d, want 1", len(tabs))
	}
	fg := tabs[0].Foreground
	if fg == nil || fg.PID != 777 || fg.Name != "claude" || fg.Cwd != workDir || !slices.Equal(fg.Argv, []string{"claude", "/usr/local/bin/claude"}) {
		t.Fatalf("tab[0].Foreground = %+v", fg)
	}
	rawTab, err := json.Marshal(tabs[0])
	if err != nil {
		t.Fatalf("Marshal tab: %v", err)
	}
	if strings.Contains(string(rawTab), `"foreground"`) {
		t.Fatalf("Tab wire JSON unexpectedly included foreground: %s", rawTab)
	}

	// 2. Plain vs ANSI screen capture via CaptureScreenWithOptions.
	plain, isANSI, err := CaptureScreenWithOptions(ctx, rexMuxer{}, q, "block:1", CaptureScreenOpts{ANSI: false})
	if err != nil || isANSI || plain != "green\n" {
		t.Fatalf("CaptureScreenWithOptions(ANSI=false) = (%q, %v, %v)", plain, isANSI, err)
	}
	ansiText, isANSI, err := CaptureScreenWithOptions(ctx, rexMuxer{}, q, "block:1", CaptureScreenOpts{ANSI: true})
	if err != nil || !isANSI || ansiText != "\x1b[32mgreen\x1b[0m\n" {
		t.Fatalf("CaptureScreenWithOptions(ANSI=true) = (%q, %v, %v)", ansiText, isANSI, err)
	}
	if _, _, err := CaptureScreenWithOptions(ctx, rexMuxer{}, q, "block:missing", CaptureScreenOpts{ANSI: true}); !errors.Is(err, ErrTabNotFound) {
		t.Fatalf("CaptureScreenWithOptions(missing) err = %v, want ErrTabNotFound", err)
	}

	// 3. SendInput writes exact VT bytes over existing persistent hub control connection.
	fs.ClearCalls()
	connsBefore := fs.AcceptedConns()
	req := InputRequest{
		Interrupt: true,
		Text:      "ls -la",
		Keys: []string{
			"Enter", "Escape", "Up", "Down", "Left", "Right",
			"Tab", "Backspace", "Space", "Ctrl-C", "Ctrl-D", "Ctrl-U", "Ctrl-K",
		},
		Submit: true,
	}
	if err := SendInput(ctx, rexMuxer{}, q, "block:1", req); err != nil {
		t.Fatalf("SendInput(rex): %v", err)
	}
	if gotConns := fs.AcceptedConns(); gotConns != connsBefore {
		t.Fatalf("SendInput opened extra connection(s): before=%d after=%d", connsBefore, gotConns)
	}
	writeCall := findRexCall(fs, "com.superlogical.terminal.write")
	if writeCall == nil {
		t.Fatalf("missing com.superlogical.terminal.write call: %+v", fs.RecordedCalls())
	}
	args, _ := writeCall.Payload["args"].(map[string]any)
	wantData := "\x03ls -la\r\x1b\x1b[A\x1b[B\x1b[D\x1b[C\t\x7f \x03\x04\x15\x0b\r"
	if args["data"] != wantData {
		t.Fatalf("write data = %q, want %q", args["data"], wantData)
	}
	if writeCall.Payload["session_id"] != "session:1" || writeCall.Payload["block_id"] != "block:1" {
		t.Fatalf("write target = (%v, %v), want (session:1, block:1)", writeCall.Payload["session_id"], writeCall.Payload["block_id"])
	}

	// 4. Unknown block returns ErrTabNotFound; invalid key returns ErrInvalidKey without RPC.
	if err := SendInput(ctx, rexMuxer{}, q, "block:missing", InputRequest{Text: "hi"}); !errors.Is(err, ErrTabNotFound) {
		t.Fatalf("SendInput(missing) err = %v, want ErrTabNotFound", err)
	}
	fs.ClearCalls()
	if err := SendInput(ctx, rexMuxer{}, q, "block:1", InputRequest{Keys: []string{"NotAKey"}}); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("SendInput(NotAKey) err = %v, want ErrInvalidKey", err)
	}
	if calls := fs.RecordedCalls(); len(calls) != 0 {
		t.Fatalf("invalid key issued unexpected RPCs: %+v", calls)
	}
}

type stubMinimalMuxer struct{}

func (stubMinimalMuxer) Name() string                                              { return "minimal" }
func (stubMinimalMuxer) AttachCmd() string                                         { return "minimal" }
func (stubMinimalMuxer) StripEnv(string) bool                                      { return false }
func (stubMinimalMuxer) ChildEnv() []string                                        { return nil }
func (stubMinimalMuxer) Tabs(context.Context, Query) ([]Tab, string, error)        { return nil, "", nil }
func (stubMinimalMuxer) SelectTab(context.Context, Query, string) (string, error)  { return "", nil }
func (stubMinimalMuxer) NewTab(context.Context, Query, NewTabOpts) (string, error) { return "", nil }
func (stubMinimalMuxer) CloseTab(context.Context, Query, string) (string, error)   { return "", nil }

type stubPlainCaptureMuxer struct{ stubMinimalMuxer }

func (stubPlainCaptureMuxer) CaptureScreen(context.Context, Query, string) (string, error) {
	return "plain-only", nil
}

func TestCaptureAndInputFallbacks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, _, err := CaptureScreenWithOptions(ctx, nil, Query{}, "t1", CaptureScreenOpts{ANSI: true}); !errors.Is(err, ErrUnsupportedCapture) {
		t.Fatalf("CaptureScreenWithOptions(nil) err = %v, want ErrUnsupportedCapture", err)
	}
	if _, _, err := CaptureScreenWithOptions(ctx, stubMinimalMuxer{}, Query{}, "t1", CaptureScreenOpts{ANSI: true}); !errors.Is(err, ErrUnsupportedCapture) {
		t.Fatalf("CaptureScreenWithOptions(minimal) err = %v, want ErrUnsupportedCapture", err)
	}
	got, isANSI, err := CaptureScreenWithOptions(ctx, stubPlainCaptureMuxer{}, Query{}, "t1", CaptureScreenOpts{ANSI: true})
	if err != nil || isANSI || got != "plain-only" {
		t.Fatalf("CaptureScreenWithOptions(plainOnly, ANSI=true) = (%q, %v, %v), want (plain-only, false, nil)", got, isANSI, err)
	}
	if err := SendInput(ctx, stubMinimalMuxer{}, Query{}, "t1", InputRequest{Text: "hi"}); !errors.Is(err, ErrUnsupportedInput) {
		t.Fatalf("SendInput(minimal) err = %v, want ErrUnsupportedInput", err)
	}
}
