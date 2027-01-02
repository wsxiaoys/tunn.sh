//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/cmd/tunn-app/internal/muxer"
)

type shellChoice struct {
	label       string
	value       string
	note        string
	unavailable bool
}

func loginShellName() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		if base := filepath.Base(sh); base != "" && base != "." && base != "/" {
			return base
		}
	}
	return "login shell"
}

func chooseMuxerInteractive(preselect string, lookPath func(string) (string, error)) (command string, ok bool, err error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", false, nil
	}
	defer tty.Close()

	final, err := tea.NewProgram(newChooseModel(muxerChoices(lookPath), preselect),
		tea.WithInput(tty), tea.WithOutput(tty)).Run()
	if err != nil {
		return "", false, err
	}
	got, _ := final.(chooseModel)
	switch {
	case got.cancelled:
		return "", true, nil
	case got.cursor >= 0 && got.cursor < len(got.choices):
		return got.choices[got.cursor].value, true, nil
	}
	return "", true, nil
}

func muxerChoices(lookPath func(string) (string, error)) []shellChoice {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	var out []shellChoice
	for _, m := range muxer.All() {
		if m.AttachCmd() == "" {
			continue
		}
		note := "installed"
		unavailable := false
		if _, err := lookPath(m.Name()); err != nil {
			note = "not installed"
			unavailable = true
		} else if !m.SupportsAgentStatus() {
			note = "installed · tabs only"
		}
		out = append(out, shellChoice{
			label:       m.Name(),
			value:       m.AttachCmd(),
			note:        note,
			unavailable: unavailable,
		})
	}
	out = append(out, shellChoice{label: loginShellName(), note: "your login shell (no muxer)"})
	return out
}

type chooseModel struct {
	choices   []shellChoice
	cursor    int
	cancelled bool
	errMsg    string
}

func (m chooseModel) loginLabel() string {
	for _, c := range m.choices {
		if c.value == "" && c.label != "" {
			return c.label
		}
	}
	return "the login shell"
}

func newChooseModel(choices []shellChoice, preselect string) chooseModel {
	m := chooseModel{choices: choices, cursor: -1}
	for i, c := range choices {
		if preselect != "" && c.value == preselect {
			return chooseModel{choices: choices, cursor: i}
		}
	}
	for i, c := range choices {
		if c.value != "" && !c.unavailable {
			m.cursor = i
			break
		}
	}
	if m.cursor < 0 {
		for i, c := range choices {
			if c.value == "" {
				m.cursor = i
			}
		}
	}
	if m.cursor < 0 {
		m.cursor = 0
	}
	return m
}

func (m chooseModel) Init() tea.Cmd { return nil }

func (m chooseModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return m, nil
	}
	switch key.String() {
	case "up", "k":
		m.cursor = (m.cursor - 1 + len(m.choices)) % len(m.choices)
		m.errMsg = ""
	case "down", "j":
		m.cursor = (m.cursor + 1) % len(m.choices)
		m.errMsg = ""
	case "enter":
		c := m.choices[m.cursor]
		if c.unavailable {
			m.errMsg = fmt.Sprintf("%s is not installed — install it first, or pick %s", c.label, m.loginLabel())
			return m, nil
		}
		return m, tea.Quit
	case "esc", "q", "ctrl+c":
		m.cancelled = true
		return m, tea.Quit
	}
	return m, nil
}

var (
	pickTitle  = lipgloss.NewStyle().Bold(true)
	pickDim    = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	pickCursor = lipgloss.NewStyle().Foreground(lipgloss.Color("212")).Bold(true)
	pickSel    = lipgloss.NewStyle().Bold(true)
	pickWarn   = lipgloss.NewStyle().Foreground(lipgloss.Color("214"))
)

func (m chooseModel) View() tea.View {
	var b strings.Builder
	b.WriteString(pickTitle.Render("Which terminal multiplexer should `ssh <node>.tunn` attach to?") + "\n\n")
	width := 0
	for _, c := range m.choices {
		width = max(width, lipgloss.Width(c.label))
	}
	for i, c := range m.choices {
		cursor, label := "  ", c.label
		if i == m.cursor {
			cursor = pickCursor.Render("❯ ")
			if c.unavailable {
				label = pickDim.Render(c.label)
			} else {
				label = pickSel.Render(c.label)
			}
		} else if c.unavailable {
			label = pickDim.Render(c.label)
		}
		line := cursor + label + strings.Repeat(" ", width-lipgloss.Width(c.label))
		if c.note != "" {
			line += "  " + pickDim.Render(c.note)
		}
		b.WriteString(line + "\n")
	}
	if m.errMsg != "" {
		b.WriteString("\n" + pickWarn.Render("  ! "+m.errMsg) + "\n")
	}
	b.WriteString("\n" + pickDim.Render("  ↑/↓ move · ⏎ select · esc = login shell") + "\n")
	return tea.NewView(b.String())
}
