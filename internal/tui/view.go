package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/pair"
)

const (
	frameMaxW = 104
	frameMinW = 30
	bodyH     = 14 // fixed so header/footer don't jump between views
	headerH   = 3
	footerH   = 2

	// detailLabelW is the label column in a detail block; "visibility" is the
	// longest label, so leave a space after it.
	detailLabelW = 11

	// formLabelW is the label column in the add/edit form. The note wraps
	// with continuation lines aligned to this column.
	formLabelW = 14

	// listNameW / listInfoW / listStatusW are the base widths of the nodes
	// and devices list columns. colWidths spreads the frame's leftover width
	// evenly on top of them. The bases never depend on the cells (the OS and
	// TYPE columns share listInfoW), so both tabs lay out identically and
	// switching tabs does not shift a column.
	listNameW   = 18
	listInfoW   = 12
	listStatusW = 10

	// detailH is the slice of the body reserved for the selected row's
	// detail block. Node detail is the tallest (ssh/start, visibility, note,
	// shell, edge, key), so reserving it keeps the block on the same line
	// whichever tab or row is selected, and keeps the list's row count
	// constant as the selection moves.
	detailH = 6
)

// bodyHeight is the body's line budget: bodyH on a compact or uninitialized
// terminal, growing with the terminal so a tall window lists more rows, and
// capped so the frame stays balanced on a giant monitor (see mainView). The
// cap keeps the TUI in a landscape shape on a desktop terminal — a handful of
// list rows over the detail block — instead of a tall empty column.

func (m Model) bodyHeight() int {
	if m.h <= 0 {
		return bodyH
	}
	return max(bodyH, min(m.h-headerH-footerH-4, 20))
}

// listRows is the height of the scroll pane below the table header: the body
// minus the header, the blank separator and the detail block.

func (m Model) listRows() int { return m.bodyHeight() - 2 - detailH }

// scrollStep is how many rows PageUp / PageDown move the selection: one pane
// of list minus the row the hint line takes.

func (m Model) scrollStep() int { return max(m.listRows()-1, 1) }

// View implements tea.Model.

func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	// CellMotion (not AllMotion) so the wheel scrolls the list without
	// flooding us with motion events, and only while the list is what is on
	// screen: with mouse reporting on the terminal hands us every drag, so
	// text cannot be selected — and the one thing an admin must select is the
	// pairing link. A dialog has nothing to scroll, so it gives the mouse
	// back.
	v.MouseMode = tea.MouseModeNone
	if m.listVisible() {
		v.MouseMode = tea.MouseModeCellMotion
	}
	v.WindowTitle = "tunn.sh · " + m.roomID
	return v
}

// listVisible reports whether the list is the screen's content, i.e. whether
// the mouse has something to scroll.
func (m Model) listVisible() bool {
	switch m.mode {
	case modeNormal, modeFilter:
		return true
	}
	return false
}

// render draws the full screen with bare "\n" line breaks.

func (m Model) render() string {
	switch m.phase {
	case phaseSplash:
		if m.w <= 0 || m.h <= 0 {
			return m.splashView(m.frame, 0)
		}
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.splashView(m.frame, 0))
	case phaseTransition:
		return m.transitionView()
	}
	return m.mainView()
}

func (m Model) frameW() int {
	W := frameMaxW
	if m.w > 0 {
		W = min(frameMaxW, m.w-4)
	}
	return max(W, frameMinW)
}

func (m Model) mainView() string {
	W := m.frameW()

	var body string
	switch {
	case m.mode == modeClosed:
		body = m.closedView(W)
	case m.mode == modeHelp:
		body = m.helpView(W)
	case m.mode == modeForm:
		body = m.formView(W)
	case m.mode == modeNote:
		body = m.noteView(W)
	case m.mode == modePair:
		body = m.pairView(W)
	case m.mode == modeAddDevice:
		body = m.addDeviceView(W)
	case m.mode == modeConfirmRevoke || m.mode == modeConfirmClose:
		body = m.confirmView(W)
	case m.tab == tabDevices:
		body = m.devicesView(W)
	default:
		body = m.nodesView(W)
	}
	// The body always occupies exactly bodyH lines so the frame keeps a
	// constant height. Otherwise long content (e.g. a wrapped ssh key) grows
	// the frame and re-centers the whole screen as the selection moves.
	// The pairing dialog is the exception: its QR code needs more room than
	// bodyH, and pairView only shows the code when the terminal has it.
	h := m.bodyHeight()
	if m.mode == modePair {
		h = max(h, lipgloss.Height(body))
	}
	// Every view renders exactly h body lines — a short one (a zero-match
	// filter, an empty room) is padded with blanks — so the frame height is
	// identical whatever the mode or the filter state, and the footer never
	// jumps. Otherwise long content (e.g. a wrapped ssh key) grows the frame
	// and re-centers the whole screen as the selection moves.
	body = padHeight(clipHeight(body, h), h)
	body = lipgloss.Place(W, h, lipgloss.Left, lipgloss.Top, body)
	body = lipgloss.NewStyle().MaxWidth(W).Render(body)

	frame := lipgloss.JoinVertical(lipgloss.Left,
		m.navbar(W),
		"",
		body,
		"",
		m.footer(W),
	)
	if m.w <= 0 || m.h <= 0 {
		return frame
	}
	return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, frame)
}

// ── navbar ──────────────────────────────────────────────────────────────────

func (m Model) navbar(W int) string {
	t := m.theme
	brand := t.Brand.Render("tunn.sh") + t.Muted.Render(" · "+m.roomID)
	cells := []string{brand}
	for i, name := range tabNames {
		if m.mode != modeHelp && tab(i) == m.tab {
			cells = append(cells, t.Accent.Render(name))
		} else {
			cells = append(cells, t.Muted.Render(name))
		}
	}
	widths := fitWidths(cells, W)
	if widths == nil {
		cells[0] = t.Brand.Render("tunn.sh")
		widths = fitWidths(cells, W)
	}
	if widths == nil {
		cells = cells[1:]
		widths = splitWidth(W, len(cells))
	}
	return m.boxRow(cells, widths)
}

// fitWidths sizes cells to content (+1 padding each side) and shares the
// leftover space evenly; nil if they don't fit in W.

func fitWidths(cells []string, W int) []int {
	n := len(cells)
	avail := W - (n + 1)
	widths := make([]int, n)
	used := 0
	for i, c := range cells {
		widths[i] = lipgloss.Width(c) + 2
		used += widths[i]
	}
	if used > avail {
		return nil
	}
	extra := avail - used
	for i := range widths {
		widths[i] += extra / n
		if i < extra%n {
			widths[i]++
		}
	}
	return widths
}

func splitWidth(W, n int) []int {
	avail := W - (n + 1)
	widths := make([]int, n)
	for i := range widths {
		widths[i] = avail / n
		if i < avail%n {
			widths[i]++
		}
	}
	return widths
}

func (m Model) boxRow(cells []string, widths []int) string {
	b := m.theme.Border
	var top, mid, bot strings.Builder
	top.WriteString(b.Render("┌"))
	mid.WriteString(b.Render("│"))
	bot.WriteString(b.Render("└"))
	for i, c := range cells {
		w := widths[i]
		top.WriteString(b.Render(strings.Repeat("─", w)))
		mid.WriteString(lipgloss.PlaceHorizontal(w, lipgloss.Center, truncate(c, w)))
		bot.WriteString(b.Render(strings.Repeat("─", w)))
		sepT, sepB := "┬", "┴"
		if i == len(cells)-1 {
			sepT, sepB = "┐", "┘"
		}
		top.WriteString(b.Render(sepT))
		mid.WriteString(b.Render("│"))
		bot.WriteString(b.Render(sepB))
	}
	return top.String() + "\n" + mid.String() + "\n" + bot.String()
}

// ── nodes / devices tabs ─ ──────────────────────────────────────────────────

// table renders a selectable list whose columns span the full frame (see
// colWidths) and the selected row's detail below it. The list is a fixed-height
// scroll pane: rows that do not fit are reached by moving the selection, and
// the pane shows "… N above" / "… N more" hints plus a scrollbar in a
// one-column gutter on the right.

const emptyHint = "Your keys reach every node. Peers reach shared nodes only."

func (m Model) footer(W int) string {
	t := m.theme
	k := m.keys
	var hints []key.Binding
	switch m.mode {
	case modeHelp:
		hints = []key.Binding{key.NewBinding(key.WithKeys("esc"), key.WithHelp("any key", "back")), k.Quit}
	case modeForm:
		hints = []key.Binding{key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "next"))}
		switch m.focus {
		case fieldReach:
			hints = append(hints,
				key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "toggle")),
				key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")))
		case fieldNote:
			hints = append(hints,
				key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "edit")),
				key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")))
		default:
			hints = append(hints, key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")))
		}
		hints = append(hints, k.Back)
	case modeNote:
		enterDesc := "done"
		if m.editing != "" {
			enterDesc = "save"
		}
		hints = []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", enterDesc)),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		}
	case modeClosed, modeConfirmClose, modeConfirmRevoke:
		hints = nil
	case modePair:
		copyLabel := "copy link"
		if m.link != nil && m.link.Kind == pair.KindNode {
			copyLabel = "copy join command"
		}
		hints = []key.Binding{key.NewBinding(key.WithKeys("c"), key.WithHelp("c", copyLabel)), k.Back}
		if m.link != nil {
			if _, pending := m.link.Pending(); pending {
				hints = []key.Binding{
					key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "approve")),
					key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "deny")), k.Back}
			}
		}
	case modeAddDevice:
		hints = []key.Binding{key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "select")), k.Back}
	case modeFilter:
		hints = []key.Binding{
			key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "select")),
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "keep")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear")),
		}
	default:
		hints = []key.Binding{k.Filter, k.Add, k.Edit, k.Revoke, k.Help, k.Quit}
		if m.tab == tabNodes && m.pairReg != nil {
			hints = []key.Binding{k.Filter, k.Invite, k.Add, k.Edit, k.Revoke, k.Help, k.Quit}
		}
		switch {
		case len(m.rows()) == 0:
			if m.query != "" {
				hints = []key.Binding{key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear filter")), k.Tab, k.Help, k.Quit}
				break
			}
			hints = []key.Binding{k.Filter, k.Add, k.Tab, k.Help, k.Quit}
			if m.tab == tabNodes && m.pairReg != nil {
				hints = []key.Binding{k.Filter, k.Invite, k.Add, k.Tab, k.Help, k.Quit}
			}
		case m.query != "":
			hints = append(hints, key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "clear filter")))
		}
	}
	h := m.help
	h.SetWidth(W)
	right := h.ShortHelpView(hints)

	rule := t.Border.Render(strings.Repeat("─", W))
	if m.flash != "" && (m.mode == modeNormal || m.mode == modePair) {
		st := t.Good
		if strings.HasPrefix(m.flash, "error") {
			st = t.Bad
		}
		return rule + "\n" + st.Render(truncate(m.flash, W))
	}
	left := ""
	switch {
	case m.mode == modeFilter:
		maxIn := max(W-lipgloss.Width(right)-lipgloss.Width(m.filterIn.Prompt)-4, 8)
		m.filterIn.SetWidth(maxIn)
		left = m.filterIn.View()
	case m.mode == modeNormal && m.query != "":
		maxQ := max(W-lipgloss.Width(right)-4, 6)
		left = t.Accent.Render("/") + t.Text.Render(truncate(m.query, maxQ))
	case m.mode == modeNormal:
		left = t.Muted.Render(fmt.Sprintf("%d/%d nodes online", len(m.online), len(m.nodes())))
	}
	line := justify(left, right, W)
	if lipgloss.Width(line) > W {
		if m.mode == modeFilter {
			line = truncate(left, W)
		} else {
			line = right
		}
	}
	return rule + "\n" + line
}
