package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

const (
	frameMaxW = 76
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

	// listNameW / listInfoW size the nodes and devices lists. The OS and
	// TYPE columns share listInfoW so switching tabs does not shift the
	// STATUS column.
	listNameW = 18
	listInfoW = 12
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
	case m.tab == tabMesh:
		body = m.meshView(W)
	default:
		body = m.nodesView(W)
	}
	// The body always occupies exactly bodyH lines so the frame keeps a
	// constant height. Otherwise long content (e.g. a wrapped ssh key) grows
	// the frame and re-centers the whole screen as the selection moves.
	// The pairing dialog is the exception: its QR code needs more room than
	// bodyH, and pairView only shows the code when the terminal has it.
	h := bodyH
	if m.mode == modePair {
		h = max(bodyH, lipgloss.Height(body))
	}
	body = clipHeight(body, h)
	if m.h == 0 || m.h >= headerH+h+footerH+2 {
		body = lipgloss.Place(W, h, lipgloss.Left, lipgloss.Top, body)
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
	// Size the detail block first, then give the list whatever is left, so
	// the body always occupies exactly bodyH lines. A long ssh key would
	// otherwise grow the frame and shove the header, list and footer around
	// whenever the selection changes.
	det := ""
	if n > 0 {
		det = detail(min(m.cursor, n-1))
	}
	budget := bodyH - 2 - height(det) // table header + blank separator
	if budget < 1 {
		budget = 1
		det = clipHeight(det, bodyH-3)
	}
	out := []string{line("  ", heads, t.TableHd)}

	start := 0
	if m.cursor >= budget {
		start = m.cursor - budget + 1
	}
	more := n - (start + budget)
	if more > 0 && budget > 1 {
		// The "… N more" hint takes one of the list's lines so the body
		// height stays exact.
		budget--
		if m.cursor >= start+budget {
			start = m.cursor - budget + 1
		}
		more = n - (start + budget)
	} else if more > 0 {
		more = 0 // a single visible row is worth more than the hint
	}
	for i := start; i < n && i < start+budget; i++ {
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
	if more > 0 {
		out = append(out, t.Muted.Render(fmt.Sprintf("  … %d more", more)))
	}
	out = append(out, "", det)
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
const emptyHint = "Your keys reach every node; peer nodes reach each other only when the target is shared."

func (m Model) nodesView(W int) string {
	t := m.theme
	cmd := func(s string) string { return t.Accent.UnsetBold().Render(s) }
	rows := m.nodes()
	if len(rows) == 0 {
		lines := []string{
			t.Bold.Render("No nodes yet."),
			"",
			t.Muted.Render("1. Press ") + t.Key.Render("a") + t.Muted.Render(" and paste the node's public key"),
			t.Muted.Render("   (your own key works too)"),
			t.Muted.Render("2. On that node run:"),
			"   " + cmd(m.connectCmd()) + t.Muted.Render("  space copy"),
		}
		if m.pairReg != nil {
			lines = append(lines, t.Muted.Render("Or press ")+t.Key.Render("i")+
				t.Muted.Render(" for an invite code the machine joins with."))
		}
		lines = append(lines, "",
			lipgloss.NewStyle().Width(W).Render(t.Muted.Render("Nodes run ")+cmd(m.connectCmd())+
				t.Muted.Render(". "+emptyHint)))
		return strings.Join(lines, "\n")
	}
	// Which node, whether it is up and its OS/arch; the public key is in the
	// detail block below.
	cells := func(i int) ([]string, bool) {
		mem := rows[i]
		n, on := m.onlineNode(mem)
		if !on {
			return []string{m.you(mem), "", "○ offline"}, false
		}
		return []string{m.you(mem), n.Platform, "● online"}, true
	}
	return m.table(W, []string{"NAME", "OS", "STATUS"}, []int{listNameW, listInfoW},
		len(rows), cells, func(i int) string { return m.nodeDetail(rows[i], W) })
}

func (m Model) nodeDetail(mem store.Member, W int) string {
	t := m.theme
	cmd := t.Text
	copyHint := t.Muted.Render("  space copy")
	row := func(label, val string) string { return t.Muted.Render(padRight(label, detailLabelW)) + val }
	n, on := m.onlineNode(mem)
	var lines []string
	if on {
		lines = append(lines, row("ssh", cmd.Render(m.jumpCmd(mem))+copyHint))
	} else {
		lines = append(lines, row("start", cmd.Render(m.connectCmd())+copyHint+t.Muted.Render("  (on "+mem.Name+")")))
	}
	// visibility is the terse state: isolated (your keys only) or shared
	// (peer nodes may reach it too). The add/edit form explains it.
	vis := "isolated"
	if mem.Reachable {
		vis = "shared"
	}
	lines = append(lines, row("visibility", t.Text.Render(vis)))
	if mem.Note != "" {
		lines = append(lines, row("note", t.Text.Render(truncate(mem.Note, max(W-detailLabelW, 10)))))
	}
	if on && n.Shell != "" {
		lines = append(lines, row("shell", t.Text.Render(truncate(n.Shell, W-10))))
	}
	// The edge holding the node's tunnel: its region, then its id, muted.
	if on && n.Region != "" {
		region := truncate(n.Region, max(W-detailLabelW, 10))
		edge := t.Text.Render(region)
		if rest := W - detailLabelW - lipgloss.Width(region) - 2; n.EdgeID != "" && rest >= 10 {
			edge += t.Muted.Render("  " + truncate(n.EdgeID, rest))
		}
		lines = append(lines, row("edge", edge))
	}
	lines = append(lines, m.keyLine("key", mem.Key, W))
	return strings.Join(lines, "\n")
}

// keyLine shows a public key on one line under a muted label, truncated with
// an ellipsis so it cannot grow the detail block or move the rest of the
// layout.
func (m Model) keyLine(label, key string, W int) string {
	t := m.theme
	return t.Muted.Render(padRight(label, detailLabelW)) + t.Text.Render(truncate(key, max(W-detailLabelW, 10)))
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
	return m.table(W, []string{"NAME", "TYPE", "STATUS"}, []int{listNameW, listInfoW},
		len(rows), cells, func(i int) string {
			mem := rows[i]
			// Metadata first, then the key (matching the nodes tab), on one
			// line so a few list rows stay visible.
			lines := []string{
				t.Muted.Render(padRight("added", detailLabelW)) + t.Text.Render(mem.Added.Local().Format("2006-01-02")),
				t.Muted.Render(padRight("last seen", detailLabelW)) + t.Text.Render(m.lastSeen(mem)),
				m.keyLine("key", mem.Key, W),
			}
			return strings.Join(lines, "\n")
		})
}

// deviceStatus is a paired browser's presence: it is online while its relay
// socket is open, and offline after it closes.
func (m Model) deviceStatus(mem store.Member) string {
	on, _ := m.mesh.DeviceSeen(mem.Key)
	return m.presence(on)
}

// sshStatus is an ssh key's presence: it is online while it has an open SSH
// connection (the TUI, a command, `ssh tunn.sh+<name>`, or a node's tunnel).
func (m Model) sshStatus(mem store.Member) string {
	on, _ := m.mesh.SSHSeen(mem.Key)
	return m.presence(on)
}

func (m Model) presence(connected bool) string {
	if connected {
		return "● online"
	}
	return "○ offline"
}

// lastSeen describes when a paired browser was last online.
func (m Model) lastSeen(mem store.Member) string {
	on, last := m.mesh.DeviceSeen(mem.Key)
	switch {
	case on:
		return "now"
	case last.IsZero():
		return "never"
	}
	return ago(m.now.Sub(last))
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

// noteDisplay renders the note as a single form row. The value is edited in
// the full-width note dialog (enter on this field), so the row never wraps and
// the form layout is fixed.
func (m Model) noteDisplay(inW int) string {
	v := m.noteIn.Value()
	if v == "" {
		return m.theme.Subtle.Render("what it is for, e.g. gpu: training")
	}
	st := m.theme.Muted
	if m.focus == fieldNote {
		st = m.theme.Text
	}
	return st.Render(truncate(v, inW))
}

// ── add / edit form ────────────────────────────────────────────────────────

// noteView is the full-width note dialog: a single wrapping editor, so a long
// note is readable without changing the form's layout.
func (m Model) noteView(W int) string {
	t := m.theme
	m.noteIn.SetWidth(max(W-2, 10))
	return strings.Join([]string{
		t.Bold.Render("Edit note"),
		"",
		m.noteIn.View(),
	}, "\n")
}

func (m Model) formView(W int) string {
	t := m.theme
	label := func(f int, s string) string {
		if m.focus == f {
			return t.Accent.Render(padRight("▸ "+s, formLabelW))
		}
		return t.Muted.Render(padRight("  "+s, formLabelW))
	}
	inW := max(W-formLabelW-1, 10)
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
		lines = append(lines, label(fieldNote, "Note")+m.noteDisplay(inW))
		box, st := "[ ]", t.Muted
		if m.reach {
			box, st = "[x]", t.Text
		}
		if m.focus == fieldReach {
			st = t.Accent
		}
		lines = append(lines, label(fieldReach, "Access")+st.Render(box+" shared with peer nodes"))
	}
	lines = append(lines, "")
	switch {
	case m.formErr != "":
		lines = append(lines, t.Bad.Render("✗ "+m.formErr))
	case nodeTab:
		lines = append(lines,
			t.Muted.Render("Your keys always reach it. Sharing also lets peer nodes reach it."),
			"",
			t.Muted.Render("Then on that node: ")+t.Accent.UnsetBold().Render(m.connectCmd()))
	default:
		lines = append(lines, t.Muted.Render("Authorizes an ssh device: it opens this TUI and can reach every node."))
	}
	return strings.Join(lines, "\n")
}

// addDeviceView asks which kind of device to authorize. Reaching browser
// pairing through `a` keeps the devices footer the same as the nodes footer.
func (m Model) addDeviceView(W int) string {
	t := m.theme
	option := func(i int, key, name, desc string) string {
		mark, st := "  ", t.Text
		if i == m.addChoice {
			mark, st = t.Accent.Render("▸ "), t.Bold
		}
		return mark + st.Render(key+" "+padRight(name, 9)) + t.Muted.Render(desc)
	}
	return strings.Join([]string{
		t.Bold.Render("Add a device"),
		"",
		option(0, "[1]", "ssh key", "opens this TUI and can reach every node"),
		option(1, "[2]", "browser", "pairs the web app, no ssh"),
		"",
		t.Muted.Render("Enter selects, esc cancels."),
	}, "\n")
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
		row("log in", cmd("ssh "+j+"+<name>")),
		row("run a command", cmd("ssh "+j+"+<name> '<cmd>'")),
		row("copy files", cmd("scp file "+j+"+<name>:~/")),
		row("install config", cmd(m.sshCmd+" ssh-config | sh")),
		row("connect a node", cmd(m.connectCmd())),
		row("visibility", t.Key.Render("e")+t.Muted.Render("  edit a node, then toggle Access")),
		row("room info", cmd(m.sshCmd+" info")),
		row("pair a browser", t.Key.Render("a")+t.Muted.Render("  on the devices tab, choose browser")),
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
		switch m.focus {
		case fieldReach:
			hints = append(hints,
				key.NewBinding(key.WithKeys("space"), key.WithHelp("space", "toggle")),
				key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")))
		case fieldNote:
			hints = append(hints, key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "edit note")))
		default:
			hints = append(hints, key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")))
		}
		hints = append(hints, k.Back)
	case modeNote:
		hints = []key.Binding{
			key.NewBinding(key.WithKeys("enter"), key.WithHelp("enter", "save")),
			key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "cancel")),
		}
	case modeClosed, modeConfirmClose, modeConfirmRevoke:
		hints = nil
	case modePair:
		copyLabel := "copy link"
		if m.link != nil && m.link.Kind == pair.KindNode {
			copyLabel = "copy command"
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
	default:
		hints = []key.Binding{k.Add, k.Edit, k.Revoke, k.Help, k.Quit}
		if m.tab == tabNodes && m.pairReg != nil {
			hints = []key.Binding{k.Invite, k.Add, k.Edit, k.Revoke, k.Help, k.Quit}
		}
		switch {
		case m.tab == tabMesh:
			// Read-only: no add/edit/revoke. Shared hints keep their order.
			hints = []key.Binding{k.Tab, k.Help, k.Quit}
			if m.meshMaxScroll(W) > 0 {
				scroll := key.NewBinding(key.WithKeys("up", "down"), key.WithHelp("↑/↓", "scroll"))
				hints = append([]key.Binding{scroll}, hints...)
			}
		case len(m.rows()) == 0:
			hints = []key.Binding{k.Add, k.Tab, k.Help, k.Quit}
			if m.tab == tabNodes && m.pairReg != nil {
				hints = []key.Binding{k.Invite, k.Add, k.Tab, k.Help, k.Quit}
			}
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
	if m.mode == modeNormal {
		left = t.Muted.Render(fmt.Sprintf("%d/%d nodes online", len(m.online), len(m.nodes())))
	}
	line := justify(left, right, W)
	if lipgloss.Width(line) > W {
		line = right
	}
	return rule + "\n" + line
}
