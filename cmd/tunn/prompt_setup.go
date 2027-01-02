//go:build unix

package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"

	"charm.land/bubbles/v2/viewport"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"golang.org/x/sys/unix"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/sshconfig"
)

type previewKind int

const (
	previewNone previewKind = iota
	previewSSHConfig
	previewSkill
)

const (
	defaultTermWidth  = 80
	defaultTermHeight = 24
)

var (
	previewBorder  = lipgloss.NewStyle().Border(lipgloss.RoundedBorder()).BorderForeground(lipgloss.Color("8")).Padding(0, 1)
	previewDivider = lipgloss.NewStyle().Foreground(lipgloss.Color("8"))
	previewHeading = lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("212"))
	previewKey     = lipgloss.NewStyle().Foreground(lipgloss.Color("141"))
	previewCode    = lipgloss.NewStyle().Foreground(lipgloss.Color("114"))
	previewBullet  = lipgloss.NewStyle().Foreground(lipgloss.Color("212")).Bold(true)
	previewChecked = lipgloss.NewStyle().Foreground(lipgloss.Color("42")).Bold(true)
)

type setupItem struct {
	key         string
	label       string
	path        string
	desc        string
	checked     bool
	preview     previewKind
	previewPath string
}

// ChooseSetup presents the interactive multi-select checklist asking what
// tunn.sh should set up on this machine. It reads and draws on /dev/tty so it
// works even when invoked via `... | sh`. When no controlling terminal is
// available, it returns (initial, false, false, nil) without prompting.
func ChooseSetup(initial prefs.Prefs, ctx setupContext) (chosen prefs.Prefs, interactive bool, cancelled bool, err error) {
	if !isTTY(os.Stderr) && !isTTY(os.Stdout) {
		return initial, false, false, nil
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return initial, false, false, nil
	}
	defer tty.Close()

	if !ctx.OfferGitHubStar {
		ctx.OfferGitHubStar = canOfferGitHubStar(initial)
	}
	final, err := tea.NewProgram(newSetupModel(initial, claudeDirExists(), ctx),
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

func isInteractiveTerminal() bool {
	return isTTY(os.Stdin) && isTTY(os.Stderr)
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
	base      prefs.Prefs // preserved from initial prefs; non-checklist fields stay intact
	ctx       setupContext
	cursor    int
	cancelled bool

	width  int
	height int

	previewing bool // expanded full-height preview popup
	vp         viewport.Model
}

func newSetupModel(initial prefs.Prefs, hasClaude bool, ctx setupContext) setupModel {
	skillPath := "~/.agents/skills/tunn"
	skillPreviewPath := "~/.agents/skills/tunn/SKILL.md"
	if hasClaude {
		skillPath += " (+ ~/.claude)"
		skillPreviewPath += " (+ ~/.claude)"
	}
	m := setupModel{
		base:   initial.Clone(),
		ctx:    ctx,
		width:  defaultTermWidth,
		height: defaultTermHeight,
		vp:     viewport.New(),
		items: []setupItem{
			{
				key:         "ssh_config",
				label:       "ssh config",
				path:        "~/.ssh/config.d/tunn.conf",
				desc:        "ssh <node>.tunn — direct QUIC & session resume (via Include)",
				checked:     initial.SSHConfig,
				preview:     previewSSHConfig,
				previewPath: "~/.ssh/config.d/tunn.conf",
			},
			{
				key:         "skill",
				label:       "agent skill",
				path:        skillPath,
				desc:        "makes coding agents aware of your room — run & offload work on any node",
				checked:     initial.Skill,
				preview:     previewSkill,
				previewPath: skillPreviewPath,
			},
			{
				key:     "auto_update",
				label:   "auto update",
				path:    "~/.cache/tunn.sh/tunn",
				desc:    "pull fixes and speedups while tunn.sh is in beta",
				checked: initial.AutoUpdate,
			},
		},
	}
	if ctx.OfferAppExt {
		m.items = append(m.items, setupItem{
			key:     "ext_app",
			label:   "tunn-app extension",
			path:    "~/.cache/tunn.sh/tunn-app",
			desc:    "muxer tabs, git & agent status (opt-in)",
			checked: initial.Node.Ext["app"].Enabled,
		})
	}
	if ctx.OfferGitHubStar && !initial.GitHubStarred {
		m.items = append(m.items, setupItem{
			key:     "github_star",
			label:   "github star",
			path:    githubStarRepo,
			desc:    "star via gh — helps other developers discover tunn.sh",
			checked: true,
		})
	}
	m.syncPreviewContent(true)
	return m
}

func (m setupModel) prefs() prefs.Prefs {
	out := m.base.Clone()
	for _, item := range m.items {
		switch item.key {
		case "ssh_config":
			out.SSHConfig = item.checked
		case "skill":
			out.Skill = item.checked
		case "auto_update":
			out.AutoUpdate = item.checked
		case "ext_app":
			if item.checked {
				if out.Node.Ext == nil {
					out.Node.Ext = make(map[string]prefs.ExtPrefs)
				}
				out.Node.Ext["app"] = prefs.ExtPrefs{Enabled: true}
			} else if out.Node.Ext != nil {
				delete(out.Node.Ext, "app")
				if len(out.Node.Ext) == 0 {
					out.Node.Ext = nil
				}
			}
		case "github_star":
			out.GitHubStarred = item.checked
		}
	}
	return out
}

func (m setupModel) Init() tea.Cmd { return nil }

func (m setupModel) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.syncPreviewContent(false)
		return m, nil
	case tea.KeyPressMsg:
		if m.previewing {
			return m.updatePreview(msg)
		}
		return m.updateChecklist(msg)
	}
	return m, nil
}

func (m setupModel) updateChecklist(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	hasPreview := m.items[m.cursor].preview != previewNone
	switch key.String() {
	case "up", "k":
		m.cursor = (m.cursor - 1 + len(m.items)) % len(m.items)
		m.syncPreviewContent(true)
	case "down", "j":
		m.cursor = (m.cursor + 1) % len(m.items)
		m.syncPreviewContent(true)
	case "space", " ":
		m.items[m.cursor].checked = !m.items[m.cursor].checked
	case "pgup":
		if hasPreview {
			m.vp.PageUp()
		}
	case "pgdown":
		if hasPreview {
			m.vp.PageDown()
		}
	case "ctrl+u":
		if hasPreview {
			m.vp.HalfPageUp()
		}
	case "ctrl+d":
		if hasPreview {
			m.vp.HalfPageDown()
		}
	case "p":
		if hasPreview {
			m.previewing = true
			m.syncPreviewContent(false)
		}
	case "enter":
		return m, tea.Quit
	case "ctrl+c", "esc":
		m.cancelled = true
		return m, tea.Quit
	}
	return m, nil
}

func (m setupModel) updatePreview(key tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch key.String() {
	case "up", "k":
		m.vp.ScrollUp(1)
	case "down", "j":
		m.vp.ScrollDown(1)
	case "pgup", "b":
		m.vp.PageUp()
	case "pgdown", "f":
		m.vp.PageDown()
	case "ctrl+u":
		m.vp.HalfPageUp()
	case "ctrl+d":
		m.vp.HalfPageDown()
	case "home", "g":
		m.vp.GotoTop()
	case "end", "G":
		m.vp.GotoBottom()
	case "space", " ":
		m.items[m.cursor].checked = !m.items[m.cursor].checked
	case "p", "esc", "q", "left":
		m.previewing = false
		m.syncPreviewContent(false)
	case "ctrl+c":
		m.cancelled = true
		return m, tea.Quit
	}
	return m, nil
}

func (m setupModel) previewDimensions() (boxW, innerW, maxVpH int) {
	termW := m.width
	if termW <= 0 {
		termW = defaultTermWidth
	}
	termH := m.height
	if termH <= 0 {
		termH = defaultTermHeight
	}
	boxW = min(max(termW-4, 24), 88)
	if termW < 28 {
		boxW = max(termW, 12)
	}
	innerW = max(boxW-4, 8)
	if m.previewing {
		maxVpH = min(max(termH-8, 3), 32)
	} else {
		// Compact inline card below the checklist (~16 lines of checklist + card chrome).
		maxVpH = min(max(termH-16, 4), 14)
	}
	return boxW, innerW, maxVpH
}

func (m *setupModel) syncPreviewContent(resetScroll bool) {
	item := m.items[m.cursor]
	if item.preview == previewNone {
		return
	}
	_, innerW, maxVpH := m.previewDimensions()
	var styled string
	switch item.preview {
	case previewSSHConfig:
		relay := m.ctx.Relay
		if relay == "" {
			relay = "tunn.sh"
		}
		styled = styleSSHConfig(sshconfig.DialBlock(relay, m.ctx.Port, ""), innerW)
	case previewSkill:
		room := m.ctx.Room
		if room == "" {
			room = "<your-room>"
		}
		styled = styleMarkdown(skill.Markdown(room, ""), innerW)
	}
	styled = strings.TrimRight(styled, "\n")
	lineCount := strings.Count(styled, "\n") + 1
	vpH := max(min(maxVpH, lineCount), 1)
	m.vp.SetWidth(innerW)
	m.vp.SetHeight(vpH)
	m.vp.SetContent(styled)
	if resetScroll {
		m.vp.GotoTop()
	}
}

func (m setupModel) View() tea.View {
	if m.previewing {
		return tea.NewView(m.renderPreviewBox(true) + "\n")
	}
	var b strings.Builder
	b.WriteString(pickTitle.Render("Set up on this machine") + "\n\n")
	width := 0
	for _, item := range m.items {
		width = max(width, lipgloss.Width(item.label))
	}
	for i, item := range m.items {
		cursor, label := "  ", item.label
		if i == m.cursor {
			cursor, label = pickCursor.Render("❯ "), pickSel.Render(item.label)
		}
		box := "[ ]"
		if item.checked {
			box = "[✓]"
		}
		pad := strings.Repeat(" ", width-lipgloss.Width(item.label))
		b.WriteString(cursor + box + " " + label + pad + "  " + pickDim.Render(item.path) + "\n")
		b.WriteString("      " + pickDim.Render(item.desc) + "\n\n")
	}
	hasPreview := m.items[m.cursor].preview != previewNone
	if hasPreview {
		b.WriteString(m.renderPreviewBox(false) + "\n")
	}
	hint := "  ↑/↓ move   space toggle   enter continue   ctrl+c cancel"
	if hasPreview {
		hint = "  ↑/↓ move   space toggle   pgup/pgdn scroll   p expand   enter continue   ctrl+c cancel"
	}
	b.WriteString(pickDim.Render(hint) + "\n")
	return tea.NewView(b.String())
}

func (m setupModel) renderPreviewBox(expanded bool) string {
	boxW, innerW, _ := m.previewDimensions()
	item := m.items[m.cursor]

	box := pickDim.Render("[ ]")
	if item.checked {
		box = previewChecked.Render("[✓]")
	}
	pct := pickDim.Render(fmt.Sprintf("%d%%", int(math.Round(m.vp.ScrollPercent()*100))))
	title := box + " " + pickSel.Render(item.label)

	// Fit target path between title and scroll percentage without wrapping.
	availPath := innerW - lipgloss.Width(title) - lipgloss.Width(pct) - 3
	headerLeft := title
	if item.previewPath != "" && availPath >= 4 {
		headerLeft += "  " + pickDim.Render(truncateText(item.previewPath, availPath))
	}
	gap := max(innerW-lipgloss.Width(headerLeft)-lipgloss.Width(pct), 1)
	header := headerLeft + strings.Repeat(" ", gap) + pct

	divider := previewDivider.Render(strings.Repeat("─", innerW))

	parts := []string{
		header,
		divider,
		m.vp.View(),
	}
	if expanded {
		footerText := "↑/↓ scroll   space toggle   p/esc back"
		if innerW < lipgloss.Width(footerText) {
			footerText = truncateText("↑/↓ scroll  space toggle  esc back", innerW)
		}
		parts = append(parts, divider, pickDim.Render(footerText))
	}
	return previewBorder.Width(boxW).Render(strings.Join(parts, "\n"))
}

// styleSSHConfig applies lightweight lipgloss styling and line wrapping to a
// rendered sshconfig managed block.
func styleSSHConfig(raw string, width int) string {
	width = max(width, 8)
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	var out []string
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "":
			out = append(out, "")
		case strings.HasPrefix(trimmed, "#"):
			for _, w := range wrapText(trimmed, width) {
				out = append(out, pickDim.Render(w))
			}
		case strings.HasPrefix(line, "Host "):
			for _, w := range wrapText(line, width) {
				out = append(out, previewHeading.Render(w))
			}
		case strings.HasPrefix(line, "  ") || strings.HasPrefix(line, "\t"):
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			kw, val, hasVal := strings.Cut(trimmed, " ")
			if !hasVal {
				out = append(out, indent+previewKey.Render(kw))
				continue
			}
			firstAvail := max(width-lipgloss.Width(indent)-lipgloss.Width(kw)-1, 4)
			contIndent := indent + "  "
			contAvail := max(width-lipgloss.Width(contIndent), 4)
			wrapped := wrapWithFirstWidth(strings.TrimSpace(val), firstAvail, contAvail)
			for i, part := range wrapped {
				if i == 0 {
					out = append(out, indent+previewKey.Render(kw)+" "+part)
				} else {
					out = append(out, contIndent+part)
				}
			}
		default:
			out = append(out, wrapText(line, width)...)
		}
	}
	return strings.Join(out, "\n")
}

// styleMarkdown applies lightweight lipgloss styling and line wrapping to
// SKILL.md (YAML frontmatter, headings, fenced code blocks, bullets, prose).
func styleMarkdown(raw string, width int) string {
	width = max(width, 8)
	lines := strings.Split(strings.TrimRight(raw, "\n"), "\n")
	var out []string
	inFrontmatter := false
	inCode := false

	for i, line := range lines {
		trimmed := strings.TrimSpace(line)

		if i == 0 && trimmed == "---" {
			inFrontmatter = true
			out = append(out, pickDim.Render("---"))
			continue
		}
		if inFrontmatter {
			if trimmed == "---" {
				inFrontmatter = false
				out = append(out, pickDim.Render("---"))
				continue
			}
			out = append(out, styleFrontmatterLine(line, width)...)
			continue
		}

		if strings.HasPrefix(trimmed, "```") {
			inCode = !inCode
			out = append(out, pickDim.Render(truncateText(trimmed, width)))
			continue
		}
		if inCode {
			if trimmed == "" {
				out = append(out, "")
				continue
			}
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			avail := max(width-lipgloss.Width(indent), 4)
			st := previewCode
			if strings.HasPrefix(trimmed, "#") {
				st = pickDim
			}
			for _, w := range wrapText(trimmed, avail) {
				out = append(out, indent+st.Render(w))
			}
			continue
		}

		switch {
		case trimmed == "":
			out = append(out, "")
		case strings.HasPrefix(trimmed, "#"):
			for _, w := range wrapText(trimmed, width) {
				out = append(out, previewHeading.Render(w))
			}
		case strings.HasPrefix(trimmed, "- "):
			rest := strings.TrimPrefix(trimmed, "- ")
			wrapped := wrapText(rest, max(width-2, 4))
			for j, w := range wrapped {
				if j == 0 {
					out = append(out, previewBullet.Render("- ")+w)
				} else {
					out = append(out, "  "+w)
				}
			}
		default:
			indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
			avail := max(width-lipgloss.Width(indent), 4)
			for _, w := range wrapText(trimmed, avail) {
				out = append(out, indent+w)
			}
		}
	}
	return strings.Join(out, "\n")
}

func styleFrontmatterLine(line string, width int) []string {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return []string{""}
	}
	indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
	if key, rest, ok := strings.Cut(trimmed, ":"); ok && !strings.ContainsAny(key, " \t") {
		prefix := indent + previewKey.Render(key+":")
		rest = strings.TrimSpace(rest)
		if rest == "" {
			return []string{prefix}
		}
		firstAvail := max(width-lipgloss.Width(indent)-lipgloss.Width(key)-2, 4)
		contIndent := indent + "  "
		contAvail := max(width-lipgloss.Width(contIndent), 4)
		wrapped := wrapWithFirstWidth(rest, firstAvail, contAvail)
		var out []string
		for i, w := range wrapped {
			if i == 0 {
				out = append(out, prefix+" "+w)
			} else {
				out = append(out, contIndent+w)
			}
		}
		return out
	}
	avail := max(width-lipgloss.Width(indent), 4)
	var out []string
	for _, w := range wrapText(trimmed, avail) {
		out = append(out, indent+w)
	}
	return out
}

func wrapText(s string, width int) []string {
	return wrapWithFirstWidth(s, width, width)
}

func wrapWithFirstWidth(s string, firstWidth, contWidth int) []string {
	firstWidth = max(firstWidth, 1)
	contWidth = max(contWidth, 1)
	words := strings.Fields(s)
	if len(words) == 0 {
		return []string{""}
	}
	var lines []string
	cur := ""
	limit := firstWidth

	flush := func() {
		if cur != "" {
			lines = append(lines, cur)
			cur = ""
			limit = contWidth
		}
	}

	for _, word := range words {
		if cur == "" {
			if lipgloss.Width(word) <= limit {
				cur = word
				continue
			}
			for _, chunk := range hardBreak(word, limit, contWidth) {
				if cur != "" {
					flush()
				}
				cur = chunk
				if lipgloss.Width(cur) >= limit {
					flush()
				}
			}
			continue
		}
		if lipgloss.Width(cur)+1+lipgloss.Width(word) <= limit {
			cur += " " + word
			continue
		}
		flush()
		if lipgloss.Width(word) <= limit {
			cur = word
			continue
		}
		for _, chunk := range hardBreak(word, limit, contWidth) {
			if cur != "" {
				flush()
			}
			cur = chunk
			if lipgloss.Width(cur) >= limit {
				flush()
			}
		}
	}
	if cur != "" {
		lines = append(lines, cur)
	}
	return lines
}

func hardBreak(word string, firstWidth, contWidth int) []string {
	var chunks []string
	limit := max(firstWidth, 1)
	var b strings.Builder
	w := 0
	for _, r := range word {
		rw := lipgloss.Width(string(r))
		if w > 0 && w+rw > limit {
			chunks = append(chunks, b.String())
			b.Reset()
			w = 0
			limit = max(contWidth, 1)
		}
		b.WriteRune(r)
		w += rw
	}
	if b.Len() > 0 {
		chunks = append(chunks, b.String())
	}
	return chunks
}

func truncateText(s string, maxW int) string {
	if maxW <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= maxW {
		return s
	}
	if maxW == 1 {
		return "…"
	}
	var b strings.Builder
	w := 0
	for _, r := range s {
		rw := lipgloss.Width(string(r))
		if w+rw > maxW-1 {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return b.String() + "…"
}
