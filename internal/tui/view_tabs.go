package tui

import (
	"fmt"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"tunn.sh/internal/store"
)

func (m Model) table(W int, heads []string, bases []int, n int,
	cells func(i int) ([]string, bool), detail func(i int) string) string {
	t := m.theme
	// 2 columns for the selection mark, 1 for the scrollbar gutter.
	widths := colWidths(bases, W-3)
	line := func(mark string, cols []string, st lipgloss.Style) string {
		var b strings.Builder
		b.WriteString(mark)
		for i, c := range cols {
			w := widths[min(i, len(widths)-1)]
			b.WriteString(padRight(st.Render(truncate(c, w-1)), w))
		}
		return b.String()
	}
	// The list and the detail block each own a slice of the body whose sum is
	// fixed, so adding a row or moving the selection never changes bodyHeight().
	// A wrapped note can grow the detail block past detailH, borrowing rows
	// from the list pane while keeping at least one list row visible; shorter
	// details are padded to detailH so normal rows never shift the block.
	det := ""
	if n > 0 {
		det = detail(min(m.cursor, n-1))
	}
	detH := detailH
	if dh := height(det); dh > detH {
		detH = min(dh, max(m.bodyHeight()-3, detailH))
	}
	budget := max(m.bodyHeight()-2-detH, 1)
	det = padHeight(clipHeight(det, detH), detH)
	start, rows := window(m.cursor, budget, n)
	above, below := start, max(n-(start+rows), 0)

	block := make([]string, 0, budget)
	switch {
	case n == 0 && m.query != "":
		// A filter that hides every row explains itself inside the list
		// pane, so the body keeps its height and the footer never jumps.
		block = append(block, lipgloss.PlaceHorizontal(W-1, lipgloss.Center, m.noMatch()))
	case above > 0:
		block = append(block, t.Muted.Render(fmt.Sprintf("  … %d above", above)))
	}
	for i := start; i < min(start+rows, n); i++ {
		cols, live := cells(i)
		mark, st := "  ", t.Muted
		if live {
			st = t.Text
		}
		if i == m.cursor {
			mark, st = t.Accent.Render("▸ "), st.Bold(true)
		}
		block = append(block, line(mark, cols, st))
	}
	if below > 0 {
		block = append(block, t.Muted.Render(fmt.Sprintf("  … %d more", below)))
	}
	// Pad the pane to its full height so the detail block keeps the same top
	// line whether the list holds one row or twenty.
	for len(block) < budget {
		block = append(block, "")
	}

	out := []string{padRight(line("  ", heads, t.TableHd), W-1) + " "}
	bar := scrollbar(n, start, rows, budget)
	for i, l := range block {
		g := " "
		switch bar[i] {
		case '█':
			g = t.Muted.Render("█")
		case '│':
			g = t.Subtle.Render("│")
		}
		out = append(out, padRight(l, W-1)+g)
	}
	out = append(out, "", det)
	return strings.Join(out, "\n")
}

// window returns the first visible row and how many rows the list shows for a
// list of n with the cursor at c. The pane is listRows lines tall, and each
// overflow hint it needs ("… N above" / "… N more") takes one of them, so the
// number of visible rows shrinks as the hints appear. The cursor stays
// visible.

func window(cursor, budget, n int) (start, rows int) {
	rows = budget
	for {
		start = min(max(cursor-rows+1, 0), max(n-rows, 0))
		need := 0
		if start > 0 {
			need++
		}
		if start+rows < n {
			need++
		}
		want := min(max(budget-need, 1), budget)
		if want == rows {
			return start, rows
		}
		rows = want
	}
}

// scrollbar returns one gutter rune per list line: a thumb over the visible
// slice of a list of n rows, a track on the rest, and blanks when the whole
// list fits the pane.

func scrollbar(n, start, rows, budget int) []rune {
	bar := make([]rune, budget)
	for i := range bar {
		bar[i] = ' '
	}
	if n <= rows {
		return bar
	}
	for i := range bar {
		bar[i] = '│'
	}
	top := 0
	if start > 0 {
		top = 1 // the top hint owns the pane's first line
	}
	thumb := max(1, rows*rows/n)
	pos := start * (rows - thumb) / max(n-rows, 1)
	for i := 0; i < thumb && top+pos+i < budget; i++ {
		bar[top+pos+i] = '█'
	}
	return bar
}

func sum(xs []int) int {
	n := 0
	for _, x := range xs {
		n += x
	}
	return n
}

// colWidths grows or shrinks the base column widths so they exactly fill the
// avail columns available to the row (the frame minus the selection mark and
// the scrollbar gutter), sharing the difference evenly. It never looks at the
// cells, so the nodes and devices tabs get identical columns and switching
// tabs does not shift a column.

func colWidths(bases []int, avail int) []int {
	n := len(bases)
	extra := avail - sum(bases)
	q, r := extra/n, extra%n
	widths := make([]int, n)
	for i, b := range bases {
		widths[i] = max(b+q, 4)
	}
	for i := 0; i < r && i < n; i++ {
		widths[i]++
	}
	for i := 0; i < -r && i < n; i++ {
		widths[n-1-i]--
	}
	return widths
}

func (m Model) you(mem store.Member) string {
	if mem.Key == m.selfKey {
		return mem.Name + " (you)"
	}
	return mem.Name
}

// emptyHint explains the access model in one line.

func (m Model) nodesView(W int) string {
	t := m.theme
	rows := m.rows()
	if len(rows) == 0 && m.query == "" {
		// The invite and add dialogs show the commands, so the empty view
		// only says which key opens them.
		lines := []string{t.Bold.Render("No nodes yet."), ""}
		if m.pairReg != nil {
			lines = append(lines,
				t.Muted.Render("Press ")+t.Key.Render("i")+t.Muted.Render(" to invite a node,"),
				t.Muted.Render("or ")+t.Key.Render("a")+t.Muted.Render(" to add a public key directly."),
			)
		} else {
			lines = append(lines,
				t.Muted.Render("Press ")+t.Key.Render("a")+t.Muted.Render(" to add a node's public key directly."),
			)
		}
		lines = append(lines, "", t.Muted.Render(emptyHint))
		return ansi.Wrap(strings.Join(lines, "\n"), W, "")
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
	return m.table(W, []string{"NAME", "OS", "STATUS"}, []int{listNameW, listInfoW, listStatusW},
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
		noteW := max(W-detailLabelW, 10)
		for i, seg := range strings.Split(ansi.Wrap(mem.Note, noteW, ""), "\n") {
			label := ""
			if i == 0 {
				label = "note"
			}
			lines = append(lines, row(label, t.Text.Render(seg)))
		}
	}
	if on && n.Shell != "" {
		lines = append(lines, row("shell", t.Text.Render(truncate(n.Shell, W-10))))
	}
	// The edge that holds the tunnel, its NAT class and how long the node has
	// been up — matching `ssh tunn.sh info`'s `region · nat · up <dur>` cell.
	// Each part is optional (a local mesh reports no edge), and the row is
	// omitted when the node reported none of them.
	if on {
		var parts []string
		switch {
		case n.Region != "":
			parts = append(parts, n.Region)
			if n.NAT != "" {
				parts = append(parts, n.NAT)
			}
		case n.NAT != "":
			parts = append(parts, "nat: "+n.NAT)
		}
		if !n.Since.IsZero() {
			parts = append(parts, "up "+upDur(m.now.Sub(n.Since)))
		}
		if len(parts) > 0 {
			lines = append(lines, row("edge", t.Text.Render(strings.Join(parts, " · "))))
		}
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

// devicesView lists what may use the room — ssh keys and paired devices —
// with a uniform presence status. The key is in the detail block below.

func (m Model) devicesView(W int) string {
	t := m.theme
	rows := m.rows()
	cells := func(i int) ([]string, bool) {
		mem := rows[i]
		return []string{m.you(mem), mem.Kind, m.deviceStatus(mem)}, true
	}
	return m.table(W, []string{"NAME", "TYPE", "STATUS"}, []int{listNameW, listInfoW, listStatusW},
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

// deviceStatus is a device's presence: a device is online while it has an open
// relay socket (the web client) or an open SSH connection (the app after
// pairing, or a TUI session).

func (m Model) deviceStatus(mem store.Member) string {
	return m.presence(m.deviceOnline(mem.Key))
}

// deviceOnline reports whether key is online as a device.

func (m Model) deviceOnline(key string) bool {
	dOn, _ := m.mesh.DeviceSeen(key)
	sOn, _ := m.mesh.SSHSeen(key)
	return dOn || sOn
}

func (m Model) presence(connected bool) string {
	if connected {
		return "● online"
	}
	return "○ offline"
}

// lastSeen describes when a device was last online: its relay socket (the web
// client) or an ssh connection (the app after pairing).

func (m Model) lastSeen(mem store.Member) string {
	_, dLast := m.mesh.DeviceSeen(mem.Key)
	_, sLast := m.mesh.SSHSeen(mem.Key)
	last := dLast
	if sLast.After(last) {
		last = sLast
	}
	switch {
	case m.deviceOnline(mem.Key):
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

// upDur renders a node's uptime tersely, matching `ssh tunn.sh info`'s net
// cell: sub-minute as `<1m`, then whole minutes under an hour, whole hours
// under two days, and whole days beyond that.

func upDur(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "<1m"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

// noMatch is the empty state when a filter hides every row. / clears the line
// by esc, so the message says so.

func (m Model) noMatch() string {
	return m.theme.Bold.Render(fmt.Sprintf("No matches for %q", m.query)) + " " + m.theme.Muted.Render("(esc to clear)")
}

// noteDisplay renders the note as a single form row. The value is edited in
// the full-width note dialog (enter on this field), so the row never wraps and
// the form layout is fixed.
