//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"

	"tunn.sh/internal/prefs"
)

type setupItem struct {
	label   string
	path    string
	desc    string
	checked bool
}

// ChooseSetup presents the interactive multi-select checklist asking what
// tunn.sh should set up on this machine. It reads and draws on /dev/tty so it
// works even when invoked via `... | sh`. When no controlling terminal is
// available, it returns (initial, false, false, nil) without prompting.
func ChooseSetup(initial prefs.Prefs) (chosen prefs.Prefs, interactive bool, cancelled bool, err error) {
	if !isTTY(os.Stderr) && !isTTY(os.Stdout) {
		return initial, false, false, nil
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return initial, false, false, nil
	}
	defer tty.Close()

	final, err := tea.NewProgram(newSetupModel(initial, claudeDirExists()),
		tea.WithInput(tty), tea.WithOutput(tty)).Run()
	if err != nil {
		return initial, false, false, err
	}
	got, _ := final.(setupModel)
	if got.cancelled {
		return initial, true, true, nil
	}
	return got.prefs(), true, false, nil
}

func isTTY(f *os.File) bool {
	if f == nil {
		return false
	}
	_, err := unix.IoctlGetWinsize(int(f.Fd()), unix.TIOCGWINSZ)
	return err == nil
}

func claudeDirExists() bool {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(home, ".claude"))
	return err == nil && fi.IsDir()
}

type setupModel struct {
	items     []setupItem
	cursor    int
	cancelled bool
}

func newSetupModel(initial prefs.Prefs, hasClaude bool) setupModel {
	skillPath := "~/.agents/skills/tunn"
	if hasClaude {
		skillPath += " (+ ~/.claude)"
	}
	return setupModel{
		items: []setupItem{
			{
				label:   "SSH config",
				path:    "~/.ssh/config",
				desc:    "Enables `ssh <node>.tunn` with faster direct QUIC and session resume",
				checked: initial.SSHConfig,
			},
			{
				label:   "Coding agent skill",
				path:    skillPath,
				desc:    "Lets coding agents discover your room and run commands/transfers on nodes",
				checked: initial.Skill,
			},
			{
				label:   "Auto-update",
				path:    "~/.cache/tunn.sh/tunn",
				desc:    "Recommended while tunn.sh is in beta: security fixes, new features, and speedups",
				checked: initial.AutoUpdate,
			},
		},
	}
}

func (m setupModel) prefs() prefs.Prefs {
	return prefs.Prefs{
		SSHConfig:  m.items[0].checked,
		Skill:      m.items[1].checked,
		AutoUpdate: m.items[2].checked,
	}
}

func (m setupModel) Init() tea.Cmd { return nil }

func (m setupModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "up", "k":
		m.cursor = (m.cursor - 1 + len(m.items)) % len(m.items)
	case "down", "j":
		m.cursor = (m.cursor + 1) % len(m.items)
	case "space", " ":
		m.items[m.cursor].checked = !m.items[m.cursor].checked
	case "enter":
		return m, tea.Quit
	case "ctrl+c", "esc":
		m.cancelled = true
		return m, tea.Quit
	}
	return m, nil
}

func (m setupModel) View() tea.View {
	var b strings.Builder
	b.WriteString(pickTitle.Render("What should tunn.sh set up on this machine?") + "\n\n")
	for i, item := range m.items {
		cursor, label := "  ", item.label
		if i == m.cursor {
			cursor, label = pickCursor.Render("❯ "), pickSel.Render(item.label)
		}
		box := "[ ]"
		if item.checked {
			box = "[✓]"
		}
		b.WriteString(cursor + box + " " + label + "  " + pickDim.Render(item.path) + "\n")
		b.WriteString("      " + pickDim.Render(item.desc) + "\n\n")
	}
	b.WriteString(pickDim.Render("  ↑/↓ move · space toggle · ⏎ continue · ctrl+c cancel") + "\n")
	return tea.NewView(b.String())
}
