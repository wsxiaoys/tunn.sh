package tui

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

const (
	frameMaxW = 76
	frameMinW = 30
	bodyH     = 14 // fixed so header/footer don't jump between views
	headerH   = 3
	footerH   = 2
)

// View implements tea.Model.
func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "tunn.sh · " + m.roomID
	return v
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
	case m.mode == modeAdd:
		body = m.formView(W)
	case m.mode == modeConfirmRevoke || m.mode == modeConfirmClose:
		body = m.confirmView(W)
	case m.tab == tabBoxes:
		body = m.boxesView(W)
	default:
		body = m.agentView(W)
	}
	if m.h == 0 || m.h >= headerH+bodyH+footerH+2 {
		body = lipgloss.Place(W, bodyH, lipgloss.Left, lipgloss.Center, body)
	}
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

// ── agent tab ──────────────────────────────────────────────────────────────

func (m Model) agentView(W int) string {
	t := m.theme
	cmd := func(s string) string { return t.Accent.UnsetBold().Render(s) }
	agents := m.agents()
	if len(agents) == 0 {
		return strings.Join([]string{
			t.Bold.Render("No agent yet."),
			"",
			t.Muted.Render("1. Authorize your agent machine's public key:"),
			"   " + t.Key.Render("[2] Boxes") + t.Muted.Render(" → ") + t.Key.Render("a") + t.Muted.Render(" (role: agent)"),
			t.Muted.Render("2. On that machine run:"),
			"   " + cmd(m.connectCmd()),
		}, "\n")
	}

	var lines []string
	for i, a := range agents {
		if i > 0 {
			lines = append(lines, "")
		}
		n, on := m.online[a.Name]
		if !on {
			lines = append(lines,
				t.Muted.Render("○ ")+t.Bold.Render(a.Name)+t.Muted.Render("   offline"),
				"",
				t.Muted.Render(padRight("Start it:", 18))+cmd(m.connectCmd()),
				t.Muted.Render(padRight("", 18)+"(on the agent machine)"),
			)
			continue
		}
		status := []string{"online"}
		if n.Mux != "" {
			status = append(status, n.Mux)
		}
		status = append(status, "up "+formatDuration(m.now.Sub(n.Since)))
		if n.Streams > 0 {
			status = append(status, fmt.Sprintf("%d attached", n.Streams))
		}
		lines = append(lines,
			t.Good.Render("● ")+t.Bold.Render(a.Name)+t.Muted.Render("   "+strings.Join(status, " · ")),
			"",
			t.Muted.Render(padRight("Connect (E2EE):", 18))+cmd(m.jumpCmd(a)),
		)
	}
	return strings.Join(lines, "\n")
}

// ── boxes tab ──────────────────────────────────────────────────────────────

func (m Model) boxesView(W int) string {
	t := m.theme
	rows := m.rows()
	if len(rows) == 0 {
		return t.Muted.Render("No keys yet. Press ") + t.Key.Render("a") + t.Muted.Render(" to authorize a machine's public key.")
	}

	const nameW, roleW, statW = 14, 12, 14
	labW := max(W-2-nameW-roleW-statW, 4)
	line := func(mark, name, role, stat, labels string, st lipgloss.Style) string {
		return mark + st.Render(padRight(truncate(name, nameW-1), nameW)) +
			st.Render(padRight(role, roleW)) +
			padRight(stat, statW) +
			st.Render(truncate(labels, labW))
	}
	out := []string{line("  ", "NAME", "ROLE", t.TableHd.Render("STATUS"), "LABELS", t.TableHd)}

	listH := bodyH - 5 // header + detail block
	start := 0
	if m.cursor >= listH {
		start = m.cursor - listH + 1
	}
	for i := start; i < len(rows) && i < start+listH; i++ {
		mem := rows[i]
		n, on := m.online[mem.Name]
		_, isNode := mesh.NodeRole(mem)
		stat, labels := t.Muted.Render("offline"), ""
		switch {
		case on:
			stat = t.Good.Render("● ") + t.Text.Render("up "+formatDuration(m.now.Sub(n.Since)))
			labels = strings.Join(n.Labels, ", ")
		case !isNode:
			stat = t.Subtle.Render("—")
		}
		name := mem.Name
		if mem.Name == m.self {
			name += " (you)"
		}
		mark, st := "  ", t.Text
		if !on {
			st = t.Muted
		}
		if i == m.cursor {
			mark, st = t.Accent.Render("▸ "), st.Bold(true)
		}
		out = append(out, line(mark, name, strings.Join(mem.Roles, "+"), stat, labels, st))
	}
	if more := len(rows) - (start + listH); more > 0 {
		out = append(out, t.Muted.Render(fmt.Sprintf("  … %d more", more)))
	}

	// Detail of the selected key.
	sel := rows[min(m.cursor, len(rows)-1)]
	out = append(out, "", m.detail(sel, W))
	return strings.Join(out, "\n")
}

func (m Model) detail(mem store.Member, W int) string {
	t := m.theme
	cmd := t.Accent.UnsetBold()
	row := func(label, val string) string { return t.Muted.Render(padRight(label, 10)) + val }
	n, on := m.online[mem.Name]
	var lines []string
	if jc := m.jumpCmd(mem); jc != "" {
		if on {
			lines = append(lines, row("connect", cmd.Render(jc)))
		} else {
			lines = append(lines, row("start", cmd.Render(m.connectCmd())+t.Muted.Render("  (on "+mem.Name+")")))
		}
	}
	lines = append(lines, row("key", t.Text.Render(truncate(mem.Fingerprint(), W-10))))
	if on && (n.BytesIn+n.BytesOut) > 0 {
		lines = append(lines, row("relayed", t.Text.Render(fmt.Sprintf("↑%s ↓%s", formatBytes(n.BytesIn), formatBytes(n.BytesOut)))+
			t.Muted.Render(" ciphertext")))
	}
	return strings.Join(lines, "\n")
}

// ── add form ───────────────────────────────────────────────────────────────

func (m Model) formView(W int) string {
	t := m.theme
	label := func(f int, s string) string {
		if m.focus == f {
			return t.Accent.Render(padRight("▸ "+s, 14))
		}
		return t.Muted.Render(padRight("  "+s, 14))
	}
	inW := max(W-14-1, 10)
	for i := range m.inputs {
		m.inputs[i].SetWidth(inW)
	}
	var boxes []string
	for i, r := range roleOrder {
		mark := "[ ]"
		if m.roleSet[i] {
			mark = "[x]"
		}
		st := t.Muted
		if m.roleSet[i] {
			st = t.Text
		}
		if m.focus == fieldRole && i == m.roleCur {
			st = t.Accent
		}
		boxes = append(boxes, st.Render(mark+" "+r))
	}
	role := strings.Join(boxes, "   ")

	title, keyRow := "Authorize a public key", label(fieldKey, "Public key")+m.inputs[fieldKey].View()
	if m.editing != "" {
		title = "Edit " + m.editing
		fp := ""
		if mem, ok := m.room.Member(m.editing); ok {
			fp = mem.Fingerprint()
		}
		keyRow = label(fieldKey, "Key") + t.Muted.Render(truncate(fp, inW))
	}
	lines := []string{
		t.Bold.Render(title),
		"",
		keyRow,
		label(fieldName, "Name") + m.inputs[fieldName].View(),
		label(fieldRole, "Roles") + role,
		"",
	}
	if m.formErr != "" {
		lines = append(lines, t.Bad.Render("✗ "+m.formErr))
	} else {
		lines = append(lines, t.Muted.Render("admin: this TUI · agent: muxed terminal, reaches boxes · box: exec/sftp"))
		if m.editing == "" {
			lines = append(lines, t.Muted.Render("A key already in this room gets the extra role (e.g. admin+agent)."))
		}
	}
	lines = append(lines, "",
		t.Muted.Render("Then on that machine: ")+t.Accent.UnsetBold().Render(m.connectCmd()))
	return strings.Join(lines, "\n")
}

// ── confirm / closed / help ────────────────────────────────────────────────

func (m Model) confirmView(W int) string {
	t := m.theme
	yn := t.Key.Render("y") + t.Muted.Render(" confirm   ") + t.Key.Render("any key") + t.Muted.Render(" cancel")
	if m.mode == modeConfirmClose {
		return strings.Join([]string{
			t.Bad.Render("Close room " + m.roomID + "?"),
			"",
			t.Muted.Render("Every key is revoked and every node disconnected."),
			t.Muted.Render("Your key will get a fresh room next time."),
			"",
			yn,
		}, "\n")
	}
	rows := m.rows()
	if len(rows) == 0 {
		return ""
	}
	mem := rows[min(m.cursor, len(rows)-1)]
	what := "Its tunnel and access close immediately."
	if mem.Name == m.self {
		what = "This is your own key: you will lose access to this room."
	}
	return strings.Join([]string{
		t.Bad.Render("Revoke " + mem.Name + " (" + strings.Join(mem.Roles, "+") + ")?"),
		"",
		t.Muted.Render(what),
		"",
		yn,
	}, "\n")
}

func (m Model) closedView(W int) string {
	t := m.theme
	return t.Bold.Render(m.closed) + "\n\n" + t.Muted.Render("Press any key to exit.")
}

func (m Model) helpView(W int) string {
	t := m.theme
	cmd := func(s string) string { return t.Accent.UnsetBold().Render(s) }
	row := func(label, val string) string { return t.Muted.Render(padRight(label, 18)) + val }
	j := m.jump
	return strings.Join([]string{
		row("attach to agent", cmd("ssh -J "+j+" agent")),
		row("run on a box", cmd("ssh -J "+j+" box+<name> '<cmd>'")),
		row("copy files", cmd("scp -J "+j+" file box+<name>:~/")),
		row("connect a machine", cmd(m.connectCmd())),
		row("room info", cmd(m.sshCmd+" info")),
		"",
		t.Muted.Render("Node traffic is end-to-end encrypted: tunn.sh relays"),
		t.Muted.Render("ciphertext and never sees your terminal or files."),
		"",
		row("room", t.Text.Render(m.roomID)),
		row("you", t.Text.Render(m.self)),
	}, "\n")
}

// ── footer ─────────────────────────────────────────────────────────────────

func (m Model) footer(W int) string {
	t := m.theme
	k := m.keys
	var hints []key.Binding
	switch m.mode {
	case modeHelp:
		hints = []key.Binding{key.NewBinding(key.WithKeys("esc"), key.WithHelp("any key", "back")), k.Quit}
	case modeAdd:
		hints = []key.Binding{
			key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "next")),
			key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "toggle role")),
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")),
			k.Back,
		}
	case modeClosed, modeConfirmClose, modeConfirmRevoke:
		hints = nil
	default:
		if m.tab == tabBoxes {
			hints = []key.Binding{k.Copy, k.Add, k.Edit, k.Revoke, k.Tab, k.Help, k.Quit}
		} else {
			hints = []key.Binding{k.Copy, k.Tab, k.Close, k.Help, k.Quit}
		}
	}
	h := m.help
	h.SetWidth(W)
	right := h.ShortHelpView(hints)

	rule := t.Border.Render(strings.Repeat("─", W))
	if m.flash != "" && m.mode == modeNormal {
		st := t.Good
		if strings.HasPrefix(m.flash, "error") {
			st = t.Bad
		}
		return rule + "\n" + st.Render(truncate(m.flash, W))
	}
	left := ""
	if m.mode == modeNormal {
		on := 0
		for _, n := range m.online {
			if n.Role == proto.RoleBox {
				on++
			}
		}
		left = t.Muted.Render(fmt.Sprintf("%d/%d boxes online", on, m.countRole(proto.RoleBox)))
	}
	line := justify(left, right, W)
	if lipgloss.Width(line) > W {
		line = right
	}
	return rule + "\n" + line
}

func (m Model) countRole(role string) int {
	n := 0
	for _, mem := range m.room.Members {
		if r, ok := mesh.NodeRole(mem); ok && r == role {
			n++
		}
	}
	return n
}
