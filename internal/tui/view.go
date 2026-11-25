package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/mesh"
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
	case m.mode == modeForm:
		body = m.formView(W)
	case m.mode == modeApps:
		body = m.appsDialogView(W)
	case m.mode == modePair:
		body = m.pairView(W)
	case m.mode == modeConfirmRevoke || m.mode == modeConfirmClose:
		body = m.confirmView(W)
	case m.tab == tabDevices:
		body = m.devicesView(W)
	default:
		body = m.nodesView(W)
	}
	if m.h == 0 || m.h >= headerH+bodyH+footerH+2 {
		body = lipgloss.Place(W, bodyH, lipgloss.Left, lipgloss.Top, body)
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

// ── nodes / devices tabs ─ ──────────────────────────────────────────────────

// table renders a selectable list with fixed-width columns (the last one
// takes the remaining width) and the selected row's detail below it.
func (m Model) table(W int, heads []string, widths []int, n int,
	cells func(i int) ([]string, bool), detail func(i int) string) string {
	t := m.theme
	last := max(W-2-sum(widths), 4)
	line := func(mark string, cols []string, st lipgloss.Style) string {
		var b strings.Builder
		b.WriteString(mark)
		for i, c := range cols {
			if i < len(widths) {
				b.WriteString(padRight(st.Render(truncate(c, widths[i]-1)), widths[i]))
			} else {
				b.WriteString(st.Render(truncate(c, last)))
			}
		}
		return b.String()
	}
	out := []string{line("  ", heads, t.TableHd)}

	listH := bodyH - 5 // header + detail block
	start := 0
	if m.cursor >= listH {
		start = m.cursor - listH + 1
	}
	for i := start; i < n && i < start+listH; i++ {
		cols, live := cells(i)
		mark, st := "  ", t.Muted
		if live {
			st = t.Text
		}
		if i == m.cursor {
			mark, st = t.Accent.Render("▸ "), st.Bold(true)
		}
		out = append(out, line(mark, cols, st))
	}
	if more := n - (start + listH); more > 0 {
		out = append(out, t.Muted.Render(fmt.Sprintf("  … %d more", more)))
	}
	out = append(out, "", detail(min(m.cursor, n-1)))
	return strings.Join(out, "\n")
}

func sum(xs []int) int {
	n := 0
	for _, x := range xs {
		n += x
	}
	return n
}

func (m Model) you(mem store.Member) string {
	if mem.Key == m.selfKey {
		return mem.Name + " (you)"
	}
	return mem.Name
}

// emptyHint explains the access model in one line.
const emptyHint = "Your keys reach every node; nodes reach each other only when the target is reachable by other nodes."

func (m Model) nodesView(W int) string {
	t := m.theme
	cmd := func(s string) string { return t.Accent.UnsetBold().Render(s) }
	rows := m.nodes()
	if len(rows) == 0 {
		return strings.Join([]string{
			t.Bold.Render("No nodes yet."),
			"",
			t.Muted.Render("1. Press ") + t.Key.Render("a") + t.Muted.Render(" and paste the node's public key"),
			t.Muted.Render("   (your own key works too)"),
			t.Muted.Render("2. On that node run:"),
			"   " + cmd(m.connectCmd()),
			"",
			lipgloss.NewStyle().Width(W).Render(t.Muted.Render("Nodes run ") + cmd(m.connectCmd()) +
				t.Muted.Render(". "+emptyHint)),
		}, "\n")
	}
	// Which node, whether it is up and its OS/arch; apps are in the detail
	// pane and the enter dialog (M3 §6).
	cells := func(i int) ([]string, bool) {
		mem := rows[i]
		n, on := m.onlineNode(mem)
		if !on {
			return []string{m.you(mem), "○ offline", ""}, false
		}
		return []string{m.you(mem), "● online", n.Platform}, true
	}
	return m.table(W, []string{"NAME", "STATUS", "OS"}, []int{18, 11},
		len(rows), cells, func(i int) string { return m.nodeDetail(rows[i], W) })
}

func (m Model) nodeDetail(mem store.Member, W int) string {
	t := m.theme
	cmd := t.Accent.UnsetBold()
	row := func(label, val string) string { return t.Muted.Render(padRight(label, 10)) + val }
	n, on := m.onlineNode(mem)
	var lines []string
	if on {
		lines = append(lines, row("ssh", cmd.Render(m.jumpCmd(mem))))
	} else {
		lines = append(lines, row("start", cmd.Render(m.connectCmd())+t.Muted.Render("  (on "+mem.Name+")")))
	}
	if on && len(n.Apps) > 0 {
		var apps []string
		for _, a := range n.Apps {
			apps = append(apps, strings.TrimSpace(a.ID+" "+a.Version))
		}
		lines = append(lines, row("apps", t.Text.Render(strings.Join(apps, ", "))+t.Muted.Render("  enter to open")))
	}
	reach := "your keys only"
	if mem.Reachable {
		reach = "your keys and other nodes"
	}
	lines = append(lines, row("reach", t.Text.Render(reach)+t.Muted.Render("  r toggles")))
	if on && n.Shell != "" {
		lines = append(lines, row("shell", t.Text.Render(truncate(n.Shell, W-10))))
	}
	lines = append(lines, row("key", t.Text.Render(truncate(mem.Fingerprint(), W-10))))
	return strings.Join(lines, "\n")
}

// appsDialogView lists the selected node's local apps (top, scrollable)
// and how to open the selected one (bottom).
func (m Model) appsDialogView(W int) string {
	t := m.theme
	mem, rows := m.dialogApps()
	title := "Apps on " + mem.Name
	if n, on := m.onlineNode(mem); on && n.Platform != "" {
		title += t.Muted.Render(" · " + n.Platform)
	}
	out := []string{t.Bold.Render(title), ""}
	if len(rows) == 0 {
		return strings.Join(append(out, t.Muted.Render("No apps on "+mem.Name+" right now.")), "\n")
	}
	listH := max(bodyH-10, 2)
	cur := min(m.appsCursor, len(rows)-1)
	start := 0
	if cur >= listH {
		start = cur - listH + 1
	}
	for i := start; i < len(rows) && i < start+listH; i++ {
		a := rows[i].app
		line := padRight(a.ID, 12) + padRight(orDash(a.Version), 12) + fmt.Sprintf(":%d", a.Port)
		if i == cur {
			out = append(out, t.Accent.Render("▸ ")+t.Text.Bold(true).Render(line))
		} else {
			out = append(out, "  "+t.Text.Render(line))
		}
	}
	if more := len(rows) - (start + listH); more > 0 {
		out = append(out, t.Muted.Render(fmt.Sprintf("  … %d more", more)))
	}
	out = append(out, t.Border.Render(strings.Repeat("─", W)), m.appDetail(rows[cur]))
	return strings.Join(out, "\n")
}

func (m Model) appDetail(r appRow) string {
	t := m.theme
	cmd := t.Accent.UnsetBold()
	row := func(label, val string) string { return t.Muted.Render(padRight(label, 10)) + val }
	alt := r.app.Port + 10000
	if alt > 65535 {
		alt = r.app.Port - 1
	}
	return strings.Join([]string{
		t.Bold.Render(strings.TrimSpace(r.app.ID+" "+r.app.Version)) + t.Muted.Render(" on "+r.node.Name),
		"",
		row("forward", cmd.Render(mesh.ForwardCmd(m.jump, r.node.Name, r.app))),
		row("open", t.Text.Render(mesh.AppURL(r.app))),
		row("note", t.Muted.Render(fmt.Sprintf("if %d is taken locally, use -L %d:127.0.0.1:%d", r.app.Port, alt, r.app.Port))),
	}, "\n")
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// devicesView lists what may use the room — ssh keys and paired browsers —
// with a uniform presence status. The key is in the detail block below.
func (m Model) devicesView(W int) string {
	t := m.theme
	rows := m.devices()
	cells := func(i int) ([]string, bool) {
		mem := rows[i]
		if mem.Device {
			return []string{mem.Name, "browser", m.deviceStatus(mem)}, true
		}
		return []string{m.you(mem), "ssh", m.sshStatus(mem)}, true
	}
	return m.table(W, []string{"NAME", "TYPE", "STATUS"}, []int{18, 10},
		len(rows), cells, func(i int) string {
			mem := rows[i]
			row := func(label, val string) string { return t.Muted.Render(padRight(label, 10)) + val }
			key := row("key", t.Text.Render(truncate(mem.Fingerprint(), W-10)))
			if !mem.Device {
				hint := "opens this TUI and can ssh -J into every node"
				if m.pairReg != nil {
					hint += " · p pairs a browser"
				}
				return strings.Join([]string{key, row("access", t.Muted.Render(hint))}, "\n")
			}
			return strings.Join([]string{
				key,
				row("added", t.Text.Render(mem.Added.Local().Format("2006-01-02"))),
				row("access", t.Muted.Render("terminals on every node via the web app; no ssh, no TUI")),
			}, "\n")
		})
}

// deviceStatus is a paired browser's presence: it is "connected" while its
// relay socket is open, and remembered after it closes.
func (m Model) deviceStatus(mem store.Member) string {
	on, last := m.mesh.DeviceSeen(mem.Key)
	return m.presence(on, last)
}

// sshStatus is an ssh key's presence: it is "connected" while it has an open
// SSH connection (the TUI, a command, `ssh -J`, or a node's tunnel).
func (m Model) sshStatus(mem store.Member) string {
	on, last := m.mesh.SSHSeen(mem.Key)
	return m.presence(on, last)
}

func (m Model) presence(connected bool, last time.Time) string {
	switch {
	case connected:
		return "● connected"
	case last.IsZero():
		return "○ not seen yet"
	}
	return "○ seen " + ago(m.now.Sub(last))
}

func ago(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	}
	return fmt.Sprintf("%dd ago", int(d.Hours()/24))
}

// ── add / edit form ────────────────────────────────────────────────────────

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
	nodeTab := m.formTab == tabNodes

	title := "Authorize a key"
	if nodeTab {
		title = "Authorize a node"
	}
	keyRow := label(fieldKey, "Public key") + m.inputs[fieldKey].View()
	if m.editing != "" {
		title = "Edit " + m.editing
		fp := ""
		if mem, ok := m.room.Member(m.editing); ok {
			fp = mem.Fingerprint()
		}
		keyRow = label(fieldKey, "Key") + t.Muted.Render(truncate(fp, inW))
	}
	lines := []string{t.Bold.Render(title), "", keyRow, label(fieldName, "Name") + m.inputs[fieldName].View()}
	if nodeTab {
		box, st := "[ ]", t.Muted
		if m.reach {
			box, st = "[x]", t.Text
		}
		if m.focus == fieldReach {
			st = t.Accent
		}
		lines = append(lines, label(fieldReach, "Access")+st.Render(box+" reachable by other nodes"))
	}
	lines = append(lines, "")
	switch {
	case m.formErr != "":
		lines = append(lines, t.Bad.Render("✗ "+m.formErr))
	case nodeTab:
		lines = append(lines,
			t.Muted.Render("Your keys always reach it; check to let other nodes in too."),
			"",
			t.Muted.Render("Then on that node: ")+t.Accent.UnsetBold().Render(m.connectCmd()))
	default:
		lines = append(lines, t.Muted.Render("Authorizes an ssh device: it opens this TUI and can ssh -J into every node."))
	}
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
	mem, ok := m.selected()
	if !ok {
		return ""
	}
	title, what := "Revoke "+mem.Name+"?", "Its tunnel and access close immediately."
	switch {
	case m.tab == tabNodes && mem.Admin:
		title, what = "Remove node "+mem.Name+"?", "The key keeps ssh access; only its tunnel closes."
	case m.tab == tabDevices && mem.Node:
		title, what = "Remove ssh access from "+mem.Name+"?", "The key stays node "+mem.Name+"."
	}
	if mem.Key == m.selfKey && m.tab == tabDevices {
		what = "This is your own key: you will lose access to this TUI."
	}
	return strings.Join([]string{
		t.Bad.Render(title),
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
		row("log in", cmd("ssh -J "+j+" <name>")),
		row("run a command", cmd("ssh -J "+j+" <name> '<cmd>'")),
		row("copy files", cmd("scp -J "+j+" file <name>:~/")),
		row("ssh_config clash", cmd("ssh -J "+j+" node+<name>")),
		row("open an app", t.Key.Render("enter")+t.Muted.Render("  a node's apps and their ssh -L command")),
		row("connect a node", cmd(m.connectCmd())),
		row("toggle reachable", t.Key.Render("r")+t.Muted.Render("  let other nodes in (your keys always)")),
		row("room info", cmd(m.sshCmd+" info")),
		row("pair a browser", t.Key.Render("p")+t.Muted.Render("  on the devices tab: link + QR; approve it here")),
		row("close room", t.Key.Render("x")+t.Muted.Render("  revokes every key")),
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
	case modeForm:
		hints = []key.Binding{key.NewBinding(key.WithKeys("tab"), key.WithHelp("tab", "next"))}
		if m.focus == fieldReach {
			hints = append(hints, key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "toggle")))
		}
		hints = append(hints, key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")), k.Back)
	case modeClosed, modeConfirmClose, modeConfirmRevoke:
		hints = nil
	case modeApps:
		copyFwd := key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "copy ssh -L"))
		hints = []key.Binding{k.Up, k.Down, copyFwd, k.Back}
	case modePair:
		hints = []key.Binding{key.NewBinding(key.WithKeys("c"), key.WithHelp("c", "copy link")), k.Back}
		if m.link != nil {
			if _, pending := m.link.Pending(); pending {
				hints = []key.Binding{
					key.NewBinding(key.WithKeys("y"), key.WithHelp("y", "approve")),
					key.NewBinding(key.WithKeys("n"), key.WithHelp("n", "deny")), k.Back}
			}
		}
	default:
		hints = []key.Binding{k.Add, k.Edit, k.Revoke, k.Help, k.Quit}
		if m.pairReg != nil {
			hints = []key.Binding{k.Pair, k.Add, k.Edit, k.Revoke, k.Help, k.Quit}
		}
		if m.tab == tabNodes {
			hints = []key.Binding{k.Copy, k.Add, k.Edit, k.Reach, k.Revoke, k.Help, k.Quit}
			if m.selectedHasApps() {
				hints = append([]key.Binding{k.Open}, hints...)
			}
		}
		switch {
		case len(m.rows()) == 0:
			hints = []key.Binding{k.Copy, k.Add, k.Tab, k.Help, k.Quit}
		}
	}
	h := m.help
	h.SetWidth(W)
	right := h.ShortHelpView(hints)

	rule := t.Border.Render(strings.Repeat("─", W))
	if m.flash != "" && (m.mode == modeNormal || m.mode == modeApps || m.mode == modePair) {
		st := t.Good
		if strings.HasPrefix(m.flash, "error") {
			st = t.Bad
		}
		return rule + "\n" + st.Render(truncate(m.flash, W))
	}
	left := ""
	if m.mode == modeNormal {
		left = t.Muted.Render(fmt.Sprintf("%d/%d nodes online", len(m.online), len(m.nodes())))
	}
	line := justify(left, right, W)
	if lipgloss.Width(line) > W {
		line = right
	}
	return rule + "\n" + line
}
