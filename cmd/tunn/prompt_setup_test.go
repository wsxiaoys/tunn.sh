//go:build unix

package main

import (
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"

	"tunn.sh/internal/prefs"
)

func setupKeyMsg(s string) tea.KeyPressMsg {
	switch s {
	case "space":
		return tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}
	case "ctrl+c":
		return tea.KeyPressMsg{Code: 'c', Mod: tea.ModCtrl}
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

func TestSetupModelDefaultsAndToggle(t *testing.T) {
	t.Parallel()
	m := newSetupModel(prefs.Default(), true)
	if got := m.prefs(); got != prefs.Default() {
		t.Fatalf("initial prefs = %+v, want Default()", got)
	}
	// Toggle SSH config off, move down to Coding agent skill, toggle off, confirm.
	m, cmd := pressSetup(t, m, "space", "down", "space", "enter")
	if cmd == nil || m.cancelled {
		t.Fatalf("enter should quit uncancelled: cmd=%v cancelled=%v", cmd, m.cancelled)
	}
	want := prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: true}
	if got := m.prefs(); got != want {
		t.Fatalf("prefs = %+v, want %+v", got, want)
	}
}

func TestSetupModelPrepopulatesFromSavedPrefs(t *testing.T) {
	t.Parallel()
	saved := prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: false}
	m := newSetupModel(saved, false)
	if got := m.prefs(); got != saved {
		t.Fatalf("initial prefs = %+v, want %+v", got, saved)
	}
	// Navigate up (wraps to Auto-update) and toggle it on.
	m, _ = pressSetup(t, m, "up", "space")
	want := prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: true}
	if got := m.prefs(); got != want {
		t.Fatalf("after wrap+toggle: %+v, want %+v", got, want)
	}
}

func TestSetupModelCancel(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"esc", "ctrl+c"} {
		m, cmd := pressSetup(t, newSetupModel(prefs.Default(), false), key)
		if cmd == nil || !m.cancelled {
			t.Errorf("%s should quit cancelled: cmd=%v cancelled=%v", key, cmd, m.cancelled)
		}
	}
}

func TestSetupModelViewClaudeNote(t *testing.T) {
	t.Parallel()
	withClaude := newSetupModel(prefs.Default(), true).View().Content
	for _, want := range []string{
		"Set up on this machine",
		"[✓]",
		"ssh config",
		"~/.ssh/config",
		"agent skill",
		"~/.agents/skills/tunn (+ ~/.claude)",
		"auto update",
		"~/.cache/tunn.sh/tunn",
		"↑/↓ move   space toggle   enter continue   ctrl+c cancel",
	} {
		if !strings.Contains(withClaude, want) {
			t.Errorf("view with claude missing %q:\n%s", want, withClaude)
		}
	}

	withoutClaude := newSetupModel(prefs.Prefs{SSHConfig: false, Skill: true, AutoUpdate: true}, false).View().Content
	if strings.Contains(withoutClaude, "+ ~/.claude") {
		t.Errorf("view without claude should not mention + ~/.claude:\n%s", withoutClaude)
	}
	if !strings.Contains(withoutClaude, "[ ]") {
		t.Errorf("view with unchecked item should render [ ]:\n%s", withoutClaude)
	}
}
