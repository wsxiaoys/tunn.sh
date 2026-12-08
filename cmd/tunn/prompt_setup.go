//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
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
				label:   "ssh config",
				path:    "~/.ssh/config",
				desc:    "ssh <node>.tunn — direct QUIC & session resume",
				checked: initial.SSHConfig,
			},
			{
				label:   "agent skill",
				path:    skillPath,
				desc:    "makes coding agents aware of your room — run & offload work on any node",
				checked: initial.Skill,
			},
			{
				label:   "auto-update",
				path:    "~/.cache/tunn.sh/tunn",
				desc:    "pull fixes and speedups while tunn.sh is in beta",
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
	b.WriteString(pickTitle.Render("Set up on this machine") + "\n\n")
	width := 0
	for _, item := range m.items {
		width = max(width, lipgloss.Width(item.label))
	}
	for i, item := range m.items {
		cursor, label := "  ", item.label
		if i == m.cursor {
			cursor, label = pickCursor.Render("▸ "), pickSel.Render(item.label)
		}
		box := pickDim.Render("[ ]")
		if item.checked {
			box = pickGood.Render("[x]")
		}
		pad := strings.Repeat(" ", width-lipgloss.Width(item.label))
		b.WriteString(cursor + box + " " + label + pad + "  " + pickDim.Render(item.path) + "\n")
		b.WriteString("      " + pickDim.Render(item.desc) + "\n\n")
	}
	b.WriteString(pickHint("↑/↓", "move", "space", "toggle", "enter", "continue", "esc", "cancel") + "\n")
	return tea.NewView(b.String())
}
