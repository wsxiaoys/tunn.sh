//go:build unix

package main

import (
	"errors"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"tunn.sh/internal/muxer"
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
	origLookPath := appDeps.LookPath
	t.Cleanup(func() { appDeps.LookPath = origLookPath })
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
