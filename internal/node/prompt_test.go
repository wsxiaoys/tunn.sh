package node

import (
	"testing"

	tea "charm.land/bubbletea/v2"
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
		{label: "tmux", value: "tmux", note: "installed"},
		{label: "screen", value: "screen", note: "not installed"},
		{label: "herdr", value: "herdr", note: "not installed"},
		{label: "zsh", note: "your login shell"},
		{label: "other…", note: "type a command", custom: true},
	}
}

func TestChooseModelStartsOnFirstInstalled(t *testing.T) {
	m := newChooseModel(testChoices(), "")
	if m.cursor != 0 {
		t.Fatalf("cursor = %d, want 0 (first installed)", m.cursor)
	}
}

func TestChooseModelPreselectsConfiguredShell(t *testing.T) {
	m := newChooseModel(testChoices(), "herdr")
	if m.cursor != 2 {
		t.Fatalf("cursor = %d, want 2 (preselected herdr)", m.cursor)
	}
}

func TestChooseModelNavigationWraps(t *testing.T) {
	m, _ := press(t, newChooseModel(testChoices(), ""), "up")
	if m.cursor != 4 {
		t.Fatalf("up from 0 = %d, want wrap to 4", m.cursor)
	}
	m, _ = press(t, m, "down")
	if m.cursor != 0 {
		t.Fatalf("down from 4 = %d, want wrap to 0", m.cursor)
	}
}

func TestChooseModelSelectFurnishesACommand(t *testing.T) {
	m := newChooseModel(testChoices(), "herdr")
	m, cmd := press(t, m, "enter")
	if cmd == nil || m.other {
		t.Fatalf("enter on a muxer should quit with it selected: cmd=%v other=%v", cmd, m.other)
	}
	if got := m.choices[m.cursor].value; got != "herdr" {
		t.Fatalf("selected %q, want herdr", got)
	}
}

func TestChooseModelCancelKeepsLoginShell(t *testing.T) {
	m, cmd := press(t, newChooseModel(testChoices(), ""), "esc")
	if cmd == nil || !m.cancelled {
		t.Fatalf("esc should quit cancelled: cmd=%v cancelled=%v", cmd, m.cancelled)
	}
}

func TestChooseModelOtherCommand(t *testing.T) {
	m := newChooseModel(testChoices(), "")
	m, _ = press(t, m, "down", "down", "down", "down") // other…
	if m.cursor != 4 {
		t.Fatalf("cursor = %d, want 4 (other)", m.cursor)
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
	model := newChooseModel(testChoices(), "")
	model.other = true
	model, cmd := press(t, model, "enter")
	if cmd != nil {
		t.Fatal("enter with an empty command must not quit")
	}
}

func TestShellChoicesListsAttachableMuxersThenShellThenOther(t *testing.T) {
	t.Setenv("SHELL", "/bin/zsh")

	var want []muxer
	for _, m := range muxers {
		if m.attachable {
			want = append(want, m)
		}
	}

	choices := shellChoices()
	if len(choices) != len(want)+2 {
		t.Fatalf("%d choices, want %d attachable muxers + login + other", len(choices), len(want))
	}
	// The value is each muxer's attach-or-create invocation, not its bare
	// name: picking tmux must land back in the one session.
	for i, m := range want {
		if choices[i].label != m.name || choices[i].value != m.attach {
			t.Errorf("choice %d = %+v, want label %q value %q", i, choices[i], m.name, m.attach)
		}
	}
	login := choices[len(want)]
	if login.label != "zsh" || login.value != "" {
		t.Errorf("login choice = %+v, want label zsh value \"\"", login)
	}
	if last := choices[len(choices)-1]; !last.custom {
		t.Errorf("last choice = %+v, want a custom option", last)
	}
}

// rex has no interactive attach, so it must never be a picker option — but it
// stays in muxers for detection.
func TestShellChoicesExcludesRex(t *testing.T) {
	found := false
	for _, m := range muxers {
		if m.name == "rex" {
			found = true
			if m.attachable {
				t.Error("rex is marked attachable; it has no interactive attach")
			}
		}
	}
	if !found {
		t.Fatal("rex missing from muxers; detection would lose it")
	}
	for _, c := range shellChoices() {
		if c.label == "rex" || c.value == "rex" {
			t.Errorf("rex appears in the picker: %+v", c)
		}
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
