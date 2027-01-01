//go:build unix

package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"tunn.sh/internal/muxer"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sshconfig"
)

func keyMsg(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
	}
	r := []rune(s)[0]
	return tea.KeyPressMsg{Code: r, Text: s}
}

func press(t *testing.T, m chooseModel, keys ...string) (chooseModel, tea.Cmd) {
	t.Helper()
	var cmd tea.Cmd
	for _, k := range keys {
		next, c := m.Update(keyMsg(k))
		got, ok := next.(chooseModel)
		if !ok {
			t.Fatalf("Update returned %T, want chooseModel", next)
		}
		m, cmd = got, c
	}
	return m, cmd
}

func testChoices() []shellChoice {
	return []shellChoice{
		{label: "zellij", value: "zellij attach -c tunn", note: "installed"},
		{label: "herdr", value: "herdr", note: "not installed", unavailable: true},
		{label: "zsh", note: "your login shell"},
		{label: "other…", note: "type a command", custom: true},
	}
}

func TestChooseModelStartsOnFirstInstalled(t *testing.T) {
	t.Parallel()
	m := newChooseModel(testChoices(), "")
	if m.cursor != 0 {
		t.Fatalf("cursor = %d, want 0 (first installed)", m.cursor)
	}
}

func TestChooseModelPreselectsConfiguredShell(t *testing.T) {
	t.Parallel()
	m := newChooseModel(testChoices(), "herdr")
	if m.cursor != 1 {
		t.Fatalf("cursor = %d, want 1 (preselected herdr)", m.cursor)
	}
}

func TestChooseModelNavigationWraps(t *testing.T) {
	t.Parallel()
	m, _ := press(t, newChooseModel(testChoices(), ""), "up")
	if m.cursor != 3 {
		t.Fatalf("up from 0 = %d, want wrap to 3", m.cursor)
	}
	m, _ = press(t, m, "down")
	if m.cursor != 0 {
		t.Fatalf("down from 3 = %d, want wrap to 0", m.cursor)
	}
}

func TestChooseModelSelectFurnishesACommand(t *testing.T) {
	t.Parallel()
	m := newChooseModel(testChoices(), "zellij attach -c tunn")
	m, cmd := press(t, m, "enter")
	if cmd == nil || m.other {
		t.Fatalf("enter on an installed muxer should quit with it selected: cmd=%v other=%v", cmd, m.other)
	}
	if got := m.choices[m.cursor].value; got != "zellij attach -c tunn" {
		t.Fatalf("selected %q, want %q", got, "zellij attach -c tunn")
	}
}

func TestChooseModelRejectsUnavailableMuxer(t *testing.T) {
	t.Parallel()
	m := newChooseModel(testChoices(), "herdr")
	m, cmd := press(t, m, "enter")
	if cmd != nil {
		t.Fatal("enter on an unavailable muxer must not quit")
	}
	if !strings.Contains(m.errMsg, "herdr") || !strings.Contains(m.errMsg, "zsh") {
		t.Fatalf("errMsg = %q, want mention of herdr and zsh", m.errMsg)
	}
	view := m.View().Content
	if !strings.Contains(view, m.errMsg) {
		t.Errorf("View() missing warning %q:\n%s", m.errMsg, view)
	}

	// Moving cursor clears errMsg.
	m, _ = press(t, m, "down")
	if m.errMsg != "" {
		t.Errorf("errMsg after down = %q, want empty", m.errMsg)
	}

	// Trigger again and verify up also clears errMsg.
	m, _ = press(t, m, "up", "enter")
	if m.errMsg == "" {
		t.Fatal("expected errMsg after re-selecting unavailable muxer")
	}
	m, _ = press(t, m, "up")
	if m.errMsg != "" {
		t.Errorf("errMsg after up = %q, want empty", m.errMsg)
	}
}

func TestShellChoicesMarksUnavailableFromLookPath(t *testing.T) {
	withAppDeps(t)
	appDeps.LookPath = func(file string) (string, error) {
		if file == "zellij" {
			return "/usr/local/bin/zellij", nil
		}
		return "", errors.New("not found")
	}

	choices := shellChoices()
	sawZellij, sawHerdr := false, false
	for _, c := range choices {
		switch c.label {
		case "zellij":
			sawZellij = true
			if c.unavailable || c.note != "installed" {
				t.Errorf("zellij = %+v, want unavailable=false note=installed", c)
			}
		case "herdr":
			sawHerdr = true
			if !c.unavailable || c.note != "not installed" {
				t.Errorf("herdr = %+v, want unavailable=true note=%q", c, "not installed")
			}
		}
	}
	if !sawZellij || !sawHerdr {
		t.Fatalf("missing expected muxers: sawZellij=%v sawHerdr=%v", sawZellij, sawHerdr)
	}
}

func TestChooseModelCancelKeepsLoginShell(t *testing.T) {
	t.Parallel()
	m, cmd := press(t, newChooseModel(testChoices(), ""), "esc")
	if cmd == nil || !m.cancelled {
		t.Fatalf("esc should quit cancelled: cmd=%v cancelled=%v", cmd, m.cancelled)
	}
}

func TestChooseModelOtherCommand(t *testing.T) {
	t.Parallel()
	m := newChooseModel(testChoices(), "")
	m, _ = press(t, m, "down", "down", "down") // other…
	if m.cursor != 3 {
		t.Fatalf("cursor = %d, want 3 (other)", m.cursor)
	}
	m, cmd := press(t, m, "enter")
	if cmd != nil || !m.other {
		t.Fatalf("enter on other should open the input: cmd=%v other=%v", cmd, m.other)
	}
	m, _ = press(t, m, "h", "e", "r", "d", "r", "backspace")
	if m.input != "herd" {
		t.Fatalf("input = %q, want herd", m.input)
	}
	if _, cmd := press(t, m, "enter"); cmd == nil {
		t.Fatal("enter with a non-empty command should quit")
	}
}

func TestChooseModelOtherIgnoresEmpty(t *testing.T) {
	t.Parallel()
	model := newChooseModel(testChoices(), "")
	model.other = true
	model, cmd := press(t, model, "enter")
	if cmd != nil {
		t.Fatal("enter with an empty command must not quit")
	}
}

func TestShellChoicesListsMuxersThenShellThenOther(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")

	var attachable []muxer.Provider
	for _, m := range muxer.All() {
		if m.AttachCmd() != "" {
			attachable = append(attachable, m)
		}
	}

	choices := shellChoices()
	if len(choices) != len(attachable)+2 {
		t.Fatalf("%d choices, want %d attachable muxers + login + other", len(choices), len(attachable))
	}
	// The value is each muxer's attach-or-create invocation, not its bare
	// name: picking zellij must land back in the one session.
	for i, m := range attachable {
		if choices[i].label != m.Name() || choices[i].value != m.AttachCmd() {
			t.Errorf("choice %d = %+v, want label %q value %q", i, choices[i], m.Name(), m.AttachCmd())
		}
	}
	login := choices[len(attachable)]
	if login.label != "zsh" || login.value != "" {
		t.Errorf("login choice = %+v, want label zsh value \"\"", login)
	}
	if last := choices[len(choices)-1]; !last.custom {
		t.Errorf("last choice = %+v, want a custom option", last)
	}
}

func TestLoginShellName(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")
	if got := LoginShellName(); got != "zsh" {
		t.Fatalf("LoginShellName = %q, want zsh", got)
	}
	t.Setenv("SHELL", "")
	if got := LoginShellName(); got != "login shell" {
		t.Fatalf("LoginShellName with no SHELL = %q, want \"login shell\"", got)
	}
}

// TestRexIncludedInShellPicker verifies rex is offered as a --shell row in the
// install picker alongside hc.
func TestRexIncludedInShellPicker(t *testing.T) {
	t.Parallel()
	choices := shellChoices()
	sawRex, sawHC := false, false
	for _, c := range choices {
		if c.label == "rex" {
			sawRex = true
			if c.value != "rex attach" {
				t.Errorf("rex shellChoice value = %q, want %q", c.value, "rex attach")
			}
		}
		if c.label == "hc" {
			sawHC = true
		}
	}
	if !sawRex {
		t.Error("shellChoices() missing rex")
	}
	if !sawHC {
		t.Error("shellChoices() missing hc")
	}
}

// TestTuiosIncludedInShellPicker verifies tuios is offered as a --shell row in
// the install picker.
func TestTuiosIncludedInShellPicker(t *testing.T) {
	t.Parallel()
	for _, c := range shellChoices() {
		if c.label == "tuios" {
			if c.value != "tuios attach" {
				t.Errorf("tuios shellChoice value = %q, want %q", c.value, "tuios attach")
			}
			return
		}
	}
	t.Error("shellChoices() missing tuios")
}

// TestTmuxShellPickerPositionNoteAndPreselection verifies tmux is listed last
// among muxers with the "installed · tabs only" note when installed, that a
// modern OSC 7501 muxer still wins default preselection over tmux, and that
// tmux is preselected when it is the only installed muxer.
func TestTmuxShellPickerPositionNoteAndPreselection(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")

	withAppDeps(t)
	installed := map[string]bool{"zellij": true, "tmux": true}
	appDeps.LookPath = func(file string) (string, error) {
		if installed[file] {
			return "/usr/bin/" + file, nil
		}
		return "", errors.New("not found")
	}

	choices := shellChoices()
	// Last two entries are login shell and "other…"; tmux must be the last muxer.
	if len(choices) < 3 {
		t.Fatalf("choices len = %d, want >= 3", len(choices))
	}
	tmuxChoice := choices[len(choices)-3]
	if tmuxChoice.label != "tmux" || tmuxChoice.value != "tmux new -A -s tunn" {
		t.Fatalf("last muxer choice = %+v, want tmux / tmux new -A -s tunn", tmuxChoice)
	}
	if tmuxChoice.unavailable || tmuxChoice.note != "installed · tabs only" {
		t.Errorf("installed tmux choice = %+v, want unavailable=false note=%q", tmuxChoice, "installed · tabs only")
	}
	mBoth := newChooseModel(choices, "")
	if got := mBoth.choices[mBoth.cursor].label; got != "zellij" {
		t.Errorf("preselected with zellij+tmux = %q, want zellij", got)
	}

	// When only tmux is installed, it is preselected as the first installed muxer.
	installed = map[string]bool{"tmux": true}
	mOnlyTmux := newChooseModel(shellChoices(), "")
	if got := mOnlyTmux.choices[mOnlyTmux.cursor].label; got != "tmux" {
		t.Errorf("preselected with only tmux = %q, want tmux", got)
	}

	// When tmux is not installed, it keeps "not installed" / unavailable=true
	// and preselection falls back to the login shell.
	installed = map[string]bool{}
	choicesNone := shellChoices()
	tmuxMissing := choicesNone[len(choicesNone)-3]
	if !tmuxMissing.unavailable || tmuxMissing.note != "not installed" {
		t.Errorf("missing tmux choice = %+v, want unavailable=true note=%q", tmuxMissing, "not installed")
	}
	mNone := newChooseModel(choicesNone, "")
	if got := mNone.choices[mNone.cursor].label; got != "zsh" {
		t.Errorf("preselected with no muxers = %q, want zsh", got)
	}
}

// ── Setup checklist prompt (folded from prompt_setup_test.go) ────────────

func setupKeyMsg(s string) tea.KeyPressMsg {
	switch s {
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
	case "ctrl+u":
		return tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}
	case "ctrl+d":
		return tea.KeyPressMsg{Code: 'd', Mod: tea.ModCtrl}
	case "left":
		return tea.KeyPressMsg{Code: tea.KeyLeft}
	case "pgup":
		return tea.KeyPressMsg{Code: tea.KeyPgUp}
	case "pgdown":
		return tea.KeyPressMsg{Code: tea.KeyPgDown}
	case "home":
		return tea.KeyPressMsg{Code: tea.KeyHome}
	case "end":
		return tea.KeyPressMsg{Code: tea.KeyEnd}
	default:
		return keyMsg(s)
	}
}

func pressSetup(t *testing.T, m setupModel, keys ...string) (setupModel, tea.Cmd) {
	t.Helper()
	var cmd tea.Cmd
	for _, k := range keys {
		next, c := m.Update(setupKeyMsg(k))
		got, ok := next.(setupModel)
		if !ok {
			t.Fatalf("Update returned %T, want setupModel", next)
		}
		m, cmd = got, c
	}
	return m, cmd
}

func sendSetupMsg(t *testing.T, m setupModel, msg tea.Msg) (setupModel, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	got, ok := next.(setupModel)
	if !ok {
		t.Fatalf("Update returned %T, want setupModel", next)
	}
	return got, cmd
}

func TestSetupModelDefaultsAndToggle(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), true, setupContext{})
	if got := m.prefs(); !reflect.DeepEqual(got, prefs.Default()) {
		t.Fatalf("initial prefs = %+v, want Default()", got)
	}
	// Toggle SSH config off, move down to Coding agent skill, toggle off, confirm.
	m, cmd := pressSetup(t, m, "space", "down", "space", "enter")
	if cmd == nil || m.cancelled {
		t.Fatalf("enter should quit uncancelled: cmd=%v cancelled=%v", cmd, m.cancelled)
	}
	want := prefs.Default()
	want.SSHConfig = false
	want.Skill = false
	if got := m.prefs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("prefs = %+v, want %+v", got, want)
	}
}

func TestSetupModelPrepopulatesFromSavedPrefs(t *testing.T) {
	t.Parallel()
	saved := prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: false}
	m := newSetupModel(saved, false, setupContext{})
	if got := m.prefs(); !reflect.DeepEqual(got, saved) {
		t.Fatalf("initial prefs = %+v, want %+v", got, saved)
	}
	// Navigate up (wraps to Auto-update) and toggle it on.
	m, _ = pressSetup(t, m, "up", "space")
	want := prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: true}
	if got := m.prefs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("after wrap+toggle: %+v, want %+v", got, want)
	}
}

func TestSetupModelPreservesSSH443AndWeb(t *testing.T) {
	t.Parallel()
	saved := prefs.Prefs{
		Relay:      "relay.example.com:2222",
		PanelPort:  23879,
		SSHConfig:  true,
		Skill:      true,
		AutoUpdate: true,
		SSH443:     true,
		Web: prefs.WebPrefs{
			Enabled: true,
			Rewrite: map[string]bool{
				"*":                true,
				"laptop.tunn:5173": false,
			},
		},
		Node: prefs.NodePrefs{
			Enabled:   true,
			Shell:     "tmux",
			PeerRelay: false,
			MDNS:      true,
		},
		Device: prefs.DevicePrefs{
			Enabled: true,
		},
	}
	m := newSetupModel(saved, false, setupContext{})
	if len(m.items) != 3 {
		t.Fatalf("items len = %d, want 3 (ssh_443/web/node/device must not add checklist items)", len(m.items))
	}
	// Toggle one checklist item and confirm; non-checklist fields must remain intact.
	m, cmd := pressSetup(t, m, "space", "enter")
	if cmd == nil || m.cancelled {
		t.Fatalf("enter should quit uncancelled: cmd=%v cancelled=%v", cmd, m.cancelled)
	}
	want := saved.Clone()
	want.SSHConfig = false
	if got := m.prefs(); !reflect.DeepEqual(got, want) {
		t.Fatalf("prefs() = %+v, want %+v", got, want)
	}
}

func TestSetupModelCancel(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"esc", "ctrl+c"} {
		m, cmd := pressSetup(t, newSetupModel(prefs.Default(), false, setupContext{}), key)
		if cmd == nil || !m.cancelled {
			t.Errorf("%s should quit cancelled: cmd=%v cancelled=%v", key, cmd, m.cancelled)
		}
	}
}

func TestSetupModelViewClaudeNote(t *testing.T) {
	t.Parallel()
	withClaude := newSetupModel(prefs.Default(), true, setupContext{}).View().Content
	for _, want := range []string{
		"Set up on this machine",
		"[✓]",
		"ssh config",
		"~/.ssh/config.d/tunn.conf",
		"agent skill",
		"~/.agents/skills/tunn (+ ~/.claude)",
		"auto update",
		"~/.cache/tunn.sh/tunn",
		"↑/↓ move   space toggle   pgup/pgdn scroll   p expand   enter continue   ctrl+c cancel",
	} {
		if !strings.Contains(withClaude, want) {
			t.Errorf("view with claude missing %q:\n%s", want, withClaude)
		}
	}

	withoutClaude := newSetupModel(prefs.Prefs{SSHConfig: false, Skill: true, AutoUpdate: true}, false, setupContext{}).View().Content
	if strings.Contains(withoutClaude, "+ ~/.claude") {
		t.Errorf("view without claude should not mention + ~/.claude:\n%s", withoutClaude)
	}
	if !strings.Contains(withoutClaude, "[ ]") {
		t.Errorf("view with unchecked item should render [ ]:\n%s", withoutClaude)
	}
}

func TestSetupInlinePreviewDefaultAndCursorSwitching(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), true, setupContext{Relay: "relay.example.com", Port: "2222"})

	// Cursor 0 (ssh config): live inline preview card is shown by default without pressing p.
	v0 := m.View().Content
	for _, want := range []string{
		"Set up on this machine",
		"╭",
		sshconfig.BlockStart,
		"Host relay.example.com",
		"Host *.tunn",
		"ProxyCommand",
		"pgup/pgdn scroll",
		"p expand",
	} {
		if !strings.Contains(v0, want) {
			t.Errorf("default inline ssh config view missing %q:\n%s", want, v0)
		}
	}

	// Move down to cursor 1 (agent skill): inline preview switches to SKILL.md and resets scroll to top.
	m, _ = pressSetup(t, m, "down")
	v1 := m.View().Content
	for _, want := range []string{
		"Set up on this machine",
		"╭",
		"~/.agents/skills/tunn/SKILL.md (+ ~/.claude)",
		"name:",
		"description:",
		"0%",
		"pgup/pgdn scroll",
		"p expand",
	} {
		if !strings.Contains(v1, want) {
			t.Errorf("inline agent skill view missing %q:\n%s", want, v1)
		}
	}
	if !strings.Contains(m.vp.GetContent(), "<your-room>") {
		t.Errorf("inline agent skill viewport content missing <your-room>")
	}

	// Scroll inline preview, then move to cursor 2 (auto update): preview box disappears and hint omits scroll/expand.
	m, _ = pressSetup(t, m, "pgdown")
	if m.vp.YOffset() == 0 {
		t.Fatal("expected pgdown to scroll inline skill preview")
	}
	m, _ = pressSetup(t, m, "down")
	v2 := m.View().Content
	if strings.Contains(v2, "╭") {
		t.Errorf("auto update should not render inline preview box:\n%s", v2)
	}
	if strings.Contains(v2, "p expand") || strings.Contains(v2, "pgup/pgdn scroll") {
		t.Errorf("auto update hint bar should omit scroll/expand:\n%s", v2)
	}
	if !strings.Contains(v2, "↑/↓ move   space toggle   enter continue   ctrl+c cancel") {
		t.Errorf("auto update missing compact hint bar:\n%s", v2)
	}
	// Pressing p on auto update is a no-op.
	m, cmd := pressSetup(t, m, "p")
	if m.previewing || cmd != nil || m.cancelled {
		t.Fatalf("p on auto update should be a no-op: previewing=%v cmd=%v cancelled=%v",
			m.previewing, cmd, m.cancelled)
	}

	// Move back up to agent skill: scroll offset resets to 0.
	m, _ = pressSetup(t, m, "up")
	if m.vp.YOffset() != 0 {
		t.Fatalf("moving back to agent skill should reset YOffset to 0, got %d", m.vp.YOffset())
	}
}

func TestSetupInlinePreviewScrolling(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), false, setupContext{})
	m, _ = pressSetup(t, m, "down") // agent skill (long markdown)

	if m.vp.YOffset() != 0 {
		t.Fatalf("initial YOffset = %d, want 0", m.vp.YOffset())
	}

	// Page down in checklist mode scrolls inline preview.
	m, _ = pressSetup(t, m, "pgdown")
	offPg := m.vp.YOffset()
	if offPg <= 0 {
		t.Fatalf("YOffset after inline pgdown = %d, want > 0", offPg)
	}

	// Half-page down with ctrl+d.
	m, _ = pressSetup(t, m, "ctrl+d")
	if m.vp.YOffset() <= offPg {
		t.Fatalf("YOffset after inline ctrl+d = %d, want > %d", m.vp.YOffset(), offPg)
	}

	// Half-page up with ctrl+u.
	offCtrlD := m.vp.YOffset()
	m, _ = pressSetup(t, m, "ctrl+u")
	if m.vp.YOffset() >= offCtrlD {
		t.Fatalf("YOffset after inline ctrl+u = %d, want < %d", m.vp.YOffset(), offCtrlD)
	}

	// Page up back toward top.
	m, _ = pressSetup(t, m, "pgup", "pgup")
	if m.vp.YOffset() != 0 {
		t.Fatalf("YOffset after inline pgup = %d, want 0", m.vp.YOffset())
	}
}

func TestSetupPreviewExpandAndCollapseKeys(t *testing.T) {
	t.Parallel()
	for _, closeKey := range []string{"p", "esc", "q", "left"} {
		m := newSetupModel(prefs.Default(), false, setupContext{})
		m, _ = sendSetupMsg(t, m, tea.WindowSizeMsg{Width: 100, Height: 36})
		m, _ = pressSetup(t, m, "down") // agent skill
		inlineH := m.vp.Height()

		m, cmd := pressSetup(t, m, "p")
		if !m.previewing || cmd != nil || m.cancelled {
			t.Fatalf("p should expand preview: previewing=%v cmd=%v cancelled=%v", m.previewing, cmd, m.cancelled)
		}
		if m.vp.Height() <= inlineH {
			t.Errorf("expanded viewport height (%d) should be taller than inline height (%d)", m.vp.Height(), inlineH)
		}
		if strings.Contains(m.View().Content, "Set up on this machine") {
			t.Errorf("expanded preview should hide checklist header")
		}

		m, cmd = pressSetup(t, m, closeKey)
		if m.previewing || cmd != nil || m.cancelled {
			t.Errorf("%s should collapse preview without cancelling: previewing=%v cmd=%v cancelled=%v",
				closeKey, m.previewing, cmd, m.cancelled)
		}
		if !strings.Contains(m.View().Content, "Set up on this machine") {
			t.Errorf("after collapsing preview with %s, expected checklist view", closeKey)
		}
		if !strings.Contains(m.View().Content, "╭") {
			t.Errorf("after collapsing preview with %s, inline preview card should remain visible", closeKey)
		}
	}
}

func TestSetupPreviewCtrlCCancels(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), false, setupContext{})
	m, _ = pressSetup(t, m, "p")
	if !m.previewing {
		t.Fatal("expected previewing to be true")
	}
	m, cmd := pressSetup(t, m, "ctrl+c")
	if cmd == nil || !m.cancelled {
		t.Fatalf("ctrl+c in expanded preview should quit cancelled: cmd=%v cancelled=%v", cmd, m.cancelled)
	}
}

func TestSetupExpandedPreviewScrolling(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), false, setupContext{})
	m, _ = pressSetup(t, m, "down", "p")
	if !m.previewing {
		t.Fatal("expected previewing to be true")
	}
	if m.vp.YOffset() != 0 {
		t.Fatalf("initial YOffset = %d, want 0", m.vp.YOffset())
	}
	if !strings.Contains(m.View().Content, "0%") {
		t.Errorf("expected 0%% at top of skill preview:\n%s", m.View().Content)
	}

	// Scroll down with down and j.
	m, _ = pressSetup(t, m, "down", "j")
	if m.vp.YOffset() <= 0 {
		t.Fatalf("YOffset after down+j = %d, want > 0", m.vp.YOffset())
	}
	offAfterLines := m.vp.YOffset()

	// Page down.
	m, _ = pressSetup(t, m, "pgdown")
	if m.vp.YOffset() <= offAfterLines {
		t.Fatalf("YOffset after pgdown = %d, want > %d", m.vp.YOffset(), offAfterLines)
	}

	// Jump to bottom with end.
	m, _ = pressSetup(t, m, "end")
	if !m.vp.AtBottom() {
		t.Fatalf("expected viewport AtBottom() after end (YOffset=%d)", m.vp.YOffset())
	}
	if !strings.Contains(m.View().Content, "100%") {
		t.Errorf("expected 100%% at bottom of preview:\n%s", m.View().Content)
	}

	// Scroll up with up and k.
	bottomOff := m.vp.YOffset()
	m, _ = pressSetup(t, m, "up", "k")
	if m.vp.YOffset() >= bottomOff {
		t.Fatalf("YOffset after up+k = %d, want < %d", m.vp.YOffset(), bottomOff)
	}

	// Jump back to top with home.
	m, _ = pressSetup(t, m, "home")
	if m.vp.YOffset() != 0 {
		t.Fatalf("YOffset after home = %d, want 0", m.vp.YOffset())
	}
}

func TestSetupSpaceTogglesBadgeInInlineAndExpandedPreview(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), false, setupContext{})

	// Inline mode: toggle ssh config off and verify inline card header updates to [ ].
	m, _ = pressSetup(t, m, "space")
	if m.prefs().SSHConfig {
		t.Fatal("expected SSHConfig=false after space in checklist")
	}
	inlineView := m.View().Content
	// Extract the inline box starting at the rounded border.
	if idx := strings.Index(inlineView, "╭"); idx >= 0 {
		box := inlineView[idx:]
		if !strings.Contains(box, "[ ]") {
			t.Errorf("inline preview header should show [ ] after toggle:\n%s", box)
		}
	} else {
		t.Fatalf("inline preview box missing:\n%s", inlineView)
	}

	// Expand and toggle back on inside expanded preview.
	m, _ = pressSetup(t, m, "p")
	if !strings.Contains(m.View().Content, "[ ]") {
		t.Fatalf("expected [ ] in expanded preview header:\n%s", m.View().Content)
	}
	m, _ = pressSetup(t, m, "space")
	if !m.prefs().SSHConfig {
		t.Fatal("expected SSHConfig=true after space in expanded preview")
	}
	if !strings.Contains(m.View().Content, "[✓]") {
		t.Fatalf("expected [✓] in expanded preview header after toggle:\n%s", m.View().Content)
	}
}

func TestSetupPreviewSkillContent(t *testing.T) {
	t.Parallel()
	// Default room placeholder (<your-room>) in expanded view.
	m := newSetupModel(prefs.Default(), true, setupContext{})
	m, _ = sendSetupMsg(t, m, tea.WindowSizeMsg{Width: 100, Height: 36})
	m, _ = pressSetup(t, m, "down", "p")
	view := m.View().Content
	for _, want := range []string{
		"agent skill",
		"~/.agents/skills/tunn/SKILL.md (+ ~/.claude)",
		"name:",
		"tunn",
		"<your-room>",
		"tunn.sh — another machine is just another cwd",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("default skill preview missing %q:\n%s", want, view)
		}
	}

	// Explicit room name.
	mRoom := newSetupModel(prefs.Default(), false, setupContext{Room: "bright-otter-42"})
	mRoom, _ = sendSetupMsg(t, mRoom, tea.WindowSizeMsg{Width: 100, Height: 36})
	mRoom, _ = pressSetup(t, mRoom, "down", "p")
	viewRoom := mRoom.View().Content
	if !strings.Contains(viewRoom, "bright-otter-42") {
		t.Errorf("explicit room skill preview missing room name:\n%s", viewRoom)
	}
	if strings.Contains(mRoom.vp.GetContent(), "<your-room>") {
		t.Errorf("explicit room skill preview should not contain placeholder:\n%s", mRoom.vp.GetContent())
	}
	if strings.Contains(viewRoom, "+ ~/.claude") {
		t.Errorf("skill preview without claude should not mention + ~/.claude:\n%s", viewRoom)
	}
}

func TestSetupPreviewSSHConfigContent(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), false, setupContext{Relay: "relay.example.com", Port: "2222"})
	m, _ = pressSetup(t, m, "p")
	view := m.View().Content
	for _, want := range []string{
		"ssh config",
		"~/.ssh/config.d/tunn.conf",
		sshconfig.BlockStart,
		"Host relay.example.com",
		"Port",
		"2222",
		"Host *.tunn",
		"ProxyCommand",
		"ServerAliveInterval",
		sshconfig.BlockEnd,
	} {
		if !strings.Contains(view, want) {
			t.Errorf("ssh config preview missing %q:\n%s", want, view)
		}
	}

	// Empty relay defaults to tunn.sh.
	mDef := newSetupModel(prefs.Default(), false, setupContext{})
	mDef, _ = pressSetup(t, mDef, "p")
	if !strings.Contains(mDef.View().Content, "tunn.sh") {
		t.Errorf("default ssh config preview should mention tunn.sh:\n%s", mDef.View().Content)
	}
}

func TestSetupPreviewWindowResize(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), false, setupContext{})
	m, _ = pressSetup(t, m, "down") // agent skill inline

	// Resize in inline mode.
	m, _ = sendSetupMsg(t, m, tea.WindowSizeMsg{Width: 120, Height: 40})
	if m.width != 120 || m.height != 40 {
		t.Fatalf("size = %dx%d, want 120x40", m.width, m.height)
	}
	largeW := m.vp.Width()
	if largeW <= 0 || m.View().Content == "" {
		t.Fatalf("expected non-empty inline viewport on 120x40: width=%d", largeW)
	}

	// Expand and resize to small terminal without panicking.
	m, _ = pressSetup(t, m, "p")
	m, _ = sendSetupMsg(t, m, tea.WindowSizeMsg{Width: 20, Height: 8})
	if m.vp.Width() >= largeW {
		t.Errorf("expected viewport width to shrink on 20x8: got %d, was %d", m.vp.Width(), largeW)
	}
	if m.View().Content == "" {
		t.Error("expected non-empty view on 20x8 terminal")
	}

	// Zero dimensions should fall back cleanly without panicking.
	m, _ = sendSetupMsg(t, m, tea.WindowSizeMsg{Width: 0, Height: 0})
	if m.View().Content == "" {
		t.Error("expected non-empty view on 0x0 terminal")
	}
}

func TestCanOfferGitHubStar(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("GH_CONFIG_DIR", "")

	withAppDeps(t)
	ghFound := true
	appDeps.LookPath = func(file string) (string, error) {
		if file == "gh" && ghFound {
			return "/usr/bin/gh", nil
		}
		return "", errors.New("not found")
	}

	// 1. Missing hosts.yml -> false.
	if canOfferGitHubStar(prefs.Default()) {
		t.Fatal("canOfferGitHubStar = true without hosts.yml, want false")
	}

	// 2. Empty / whitespace-only hosts.yml -> false.
	ghDir := filepath.Join(home, ".config", "gh")
	if err := os.MkdirAll(ghDir, 0o700); err != nil {
		t.Fatal(err)
	}
	hostsFile := filepath.Join(ghDir, "hosts.yml")
	if err := os.WriteFile(hostsFile, []byte("   \n\t\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if canOfferGitHubStar(prefs.Default()) {
		t.Fatal("canOfferGitHubStar = true with whitespace-only hosts.yml, want false")
	}

	// 3. Non-empty ~/.config/gh/hosts.yml + gh on PATH + not starred -> true.
	if err := os.WriteFile(hostsFile, []byte("github.com:\n  user: dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !canOfferGitHubStar(prefs.Default()) {
		t.Fatal("canOfferGitHubStar = false with gh + hosts.yml, want true")
	}

	// 4. Already starred -> false.
	starred := prefs.Default()
	starred.GitHubStarred = true
	if canOfferGitHubStar(starred) {
		t.Fatal("canOfferGitHubStar = true when already starred, want false")
	}

	// 5. Missing gh binary -> false.
	ghFound = false
	if canOfferGitHubStar(prefs.Default()) {
		t.Fatal("canOfferGitHubStar = true when gh missing from PATH, want false")
	}
	ghFound = true

	// 6. GH_CONFIG_DIR overrides ~/.config/gh.
	customGH := t.TempDir()
	t.Setenv("GH_CONFIG_DIR", customGH)
	if canOfferGitHubStar(prefs.Default()) {
		t.Fatal("canOfferGitHubStar = true when GH_CONFIG_DIR has no hosts.yml, want false")
	}
	if err := os.WriteFile(filepath.Join(customGH, "hosts.yml"), []byte("github.com:\n  user: dev\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !canOfferGitHubStar(prefs.Default()) {
		t.Fatal("canOfferGitHubStar = false with GH_CONFIG_DIR/hosts.yml, want true")
	}
}

func TestSetupModelGitHubStarItem(t *testing.T) {
	t.Parallel()

	// Hidden when OfferGitHubStar is false.
	hidden := newSetupModel(prefs.Default(), false, setupContext{})
	if len(hidden.items) != 3 {
		t.Fatalf("hidden items len = %d, want 3", len(hidden.items))
	}
	if strings.Contains(hidden.View().Content, "github star") {
		t.Fatalf("hidden view unexpectedly rendered github star:\n%s", hidden.View().Content)
	}

	// Hidden when already starred even if OfferGitHubStar is true.
	already := prefs.Default()
	already.GitHubStarred = true
	alreadyM := newSetupModel(already, false, setupContext{OfferGitHubStar: true})
	if len(alreadyM.items) != 3 {
		t.Fatalf("already-starred items len = %d, want 3", len(alreadyM.items))
	}

	// Shown as 4th item, default checked, Space toggles off, no preview box.
	m := newSetupModel(prefs.Default(), false, setupContext{OfferGitHubStar: true})
	if len(m.items) != 4 {
		t.Fatalf("offered items len = %d, want 4", len(m.items))
	}
	if !m.prefs().GitHubStarred {
		t.Fatal("github star should default checked (GitHubStarred=true)")
	}
	ansiRe := regexp.MustCompile(`\x1b\[[0-9;]*[a-zA-Z]`)
	view := ansiRe.ReplaceAllString(m.View().Content, "")
	for _, want := range []string{
		"[✓] github star  wsxiaoys/tunn.sh",
		"star via gh — helps other developers discover tunn.sh",
	} {
		if !strings.Contains(view, want) {
			t.Errorf("view missing %q:\n%s", want, view)
		}
	}

	// Navigate to 4th item (up wraps from 0 to 3): no preview box, space toggles off.
	m, _ = pressSetup(t, m, "up")
	if m.cursor != 3 {
		t.Fatalf("cursor after up = %d, want 3", m.cursor)
	}
	v3 := m.View().Content
	if strings.Contains(v3, "╭") {
		t.Errorf("github star should not render preview box:\n%s", v3)
	}
	m, _ = pressSetup(t, m, "space")
	if m.prefs().GitHubStarred {
		t.Fatal("github star should be unchecked after space")
	}
}
