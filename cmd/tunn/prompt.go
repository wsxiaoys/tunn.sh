//go:build unix

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/muxer"
)

// shellChoice is one row of the install picker: what to show, the value to
// pass as --shell ("" = the login shell), a note, and whether the row asks
// for a free-text command or names a muxer that is not installed.
type shellChoice struct {
	label       string
	value       string
	note        string
	custom      bool
	unavailable bool
}

// ChooseShell asks, with an arrow picker, what a plain `ssh <node>.tunn`
// login should run. It reads the keyboard and draws on /dev/tty, so it works
// even when the caller is `... | sh` and stdin is the script. ok is false when
// there is no controlling terminal; the caller then keeps the login shell.
func ChooseShell(preselect string) (command string, ok bool, err error) {
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return "", false, nil
	}
	defer tty.Close()

	final, err := tea.NewProgram(newChooseModel(shellChoices(), preselect),
		tea.WithInput(tty), tea.WithOutput(tty)).Run()
	if err != nil {
		return "", false, err
	}
	got, _ := final.(chooseModel)
	switch {
	case got.cancelled:
		return "", true, nil
	case got.other:
		return strings.TrimSpace(got.input), true, nil
	case got.cursor >= 0 && got.cursor < len(got.choices):
		return got.choices[got.cursor].value, true, nil
	}
	return "", true, nil
}

// shellChoices is the picker's menu: every muxer tunn.sh knows (marked
// installed / not installed), the login shell, and a free-text "other". The
// value is the muxer's attach-or-create invocation, so picking zellij
// reattaches the one session instead of starting a new one (see muxer.attach).
func shellChoices() []shellChoice {
	var out []shellChoice
	for _, m := range muxer.All() {
		if m.AttachCmd() == "" {
			continue
		}
		note := "installed"
		unavailable := false
		if _, err := appDeps.LookPath(m.Name()); err != nil {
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
	out = append(out, shellChoice{label: LoginShellName(), note: "your login shell"})
	out = append(out, shellChoice{label: "other…", note: "type a command", custom: true})
	return out
}

// LoginShellName is the login shell's name for the menu ("zsh", "bash"). The
// login shell is what --shell empty means, so its value stays "".
func LoginShellName() string {
	if sh := os.Getenv("SHELL"); sh != "" {
		if base := filepath.Base(sh); base != "" && base != "." && base != "/" {
			return base
		}
	}
	return "login shell"
}

// chooseModel is the Bubble Tea model behind ChooseShell.
type chooseModel struct {
	choices   []shellChoice
	cursor    int
	other     bool   // typing a custom command
	input     string // the custom command being typed
	cancelled bool
	errMsg    string
}

func (m chooseModel) loginLabel() string {
	for _, c := range m.choices {
		if c.value == "" && !c.custom && c.label != "" {
			return c.label
		}
	}
	return "the login shell"
}

// newChooseModel starts on the configured shell, else the first installed
// muxer, else the login shell.
func newChooseModel(choices []shellChoice, preselect string) chooseModel {
	m := chooseModel{choices: choices, cursor: -1}
	for i, c := range choices {
		if preselect != "" && c.value == preselect && !c.custom {
			return chooseModel{choices: choices, cursor: i}
		}
	}
	for i, c := range choices {
		if c.value != "" && !c.custom && !c.unavailable {
			m.cursor = i
			break
		}
	}
	if m.cursor < 0 {
		for i, c := range choices {
			if c.value == "" && !c.custom {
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
	if m.other {
		return m.inputKey(key)
	}
	return m.listKey(key)
}

func (m chooseModel) listKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "up", "k":
		m.cursor = (m.cursor - 1 + len(m.choices)) % len(m.choices)
		m.errMsg = ""
	case "down", "j":
		m.cursor = (m.cursor + 1) % len(m.choices)
		m.errMsg = ""
	case "enter":
		c := m.choices[m.cursor]
		if c.custom {
			m.errMsg = ""
			m.other = true
			return m, nil
		}
		if c.unavailable {
			m.errMsg = fmt.Sprintf("%s is not installed — install it first, or pick %s (you can re-run connect later)", c.label, m.loginLabel())
			return m, nil
		}
		return m, tea.Quit
	case "esc", "q", "ctrl+c":
		m.cancelled = true
		return m, tea.Quit
	}
	return m, nil
}

func (m chooseModel) inputKey(k tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch k.String() {
	case "enter":
		if strings.TrimSpace(m.input) != "" {
			return m, tea.Quit
		}
	case "esc", "ctrl+c":
		m.cancelled = true
		return m, tea.Quit
	case "backspace":
		if r := []rune(m.input); len(r) > 0 {
			m.input = string(r[:len(r)-1])
		}
	case "ctrl+u":
		m.input = ""
	default:
		for _, r := range k.Text {
			if r >= 0x20 && r != 0x7f {
				m.input += string(r)
			}
		}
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
	b.WriteString(pickTitle.Render("What should a plain `ssh <node>.tunn` login run?") + "\n\n")

	if m.other {
		b.WriteString("  command (run by a login shell): " + m.input + "▏\n\n")
		b.WriteString(pickDim.Render("  ⏎ accept · esc cancel") + "\n")
		return tea.NewView(b.String())
	}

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
