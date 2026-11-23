package tui

import (
	"fmt"
	"image/color"
	"sort"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/config"
	"tunn.sh/internal/registry"
)

const (
	frameMaxW = 76 // frame width on roomy terminals
	frameMinW = 30
	bodyH     = 12 // fixed so header/footer don't jump when toggling help
	headerH   = 3
	footerH   = 2
)

// View implements tea.Model.
func (m Model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	v.WindowTitle = "tunn.sh"
	return v
}

// render draws the full screen. Bubble Tea renders this itself; it must use
// bare "\n" line breaks (never "\r\n").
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

// mainView draws the dashboard (or help) screen.
func (m Model) mainView() string {
	W := frameMaxW
	if m.w > 0 {
		W = min(frameMaxW, m.w-4)
	}
	W = max(W, frameMinW)

	me, _ := m.reg.StatsFor(m.fp)

	var body string
	switch {
	case m.showHelp:
		body = m.helpView(W)
	case m.tab == tabConnections:
		body = m.connectionsView(W)
	default:
		body = m.dashboardView(me, W)
	}

	// Fixed-height, vertically centered body when the terminal is tall
	// enough; otherwise let it take its natural height.
	if m.h == 0 || m.h >= headerH+bodyH+footerH+2 {
		body = lipgloss.Place(W, bodyH, lipgloss.Center, lipgloss.Center, body)
	}

	frame := lipgloss.JoinVertical(lipgloss.Center,
		m.navbar(W),
		"",
		body,
		"",
		m.footer(me, W),
	)
	if m.w <= 0 || m.h <= 0 {
		return frame
	}
	return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, frame)
}

// ── navbar ──────────────────────────────────────────────────────────────────

// navbar is a terminal.shop-style boxed bar: the brand, then the views. The
// active view is highlighted. Labels shorten on narrow terminals.
func (m Model) navbar(W int) string {
	t := m.theme
	label := func(i int, active bool, marker bool) string {
		if active {
			if marker {
				return t.Accent.Render("▸ " + tabNames[i])
			}
			return t.Accent.Render(tabNames[i])
		}
		if marker {
			return t.Muted.Render("  " + tabNames[i])
		}
		return t.Muted.Render(tabNames[i])
	}
	var cells []string
	for _, marker := range []bool{true, false} {
		cells = []string{t.Brand.Render("tunn.sh")}
		for i := range tabNames {
			cells = append(cells, label(i, !m.showHelp && tab(i) == m.tab, marker))
		}
		if fitWidths(cells, W) != nil {
			break
		}
	}
	widths := fitWidths(cells, W)
	if widths == nil { // hopelessly narrow: drop the brand
		cells = cells[1:]
		widths = splitWidth(W, len(cells))
	}
	return m.boxRowWidths(cells, widths)
}

// fitWidths sizes cells to their content (plus 1 padding each side) and
// shares any leftover space evenly. It returns nil if they don't fit in W.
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

// splitWidth divides W columns (minus n+1 separators) into n near-equal cells.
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

// boxRowWidths draws cells side by side in a single-line box with separators.
func (m Model) boxRowWidths(cells []string, widths []int) string {
	b := m.theme.Border
	var top, mid, bot strings.Builder
	top.WriteString(b.Render("┌"))
	mid.WriteString(b.Render("│"))
	bot.WriteString(b.Render("└"))
	for i, c := range cells {
		w := widths[i]
		top.WriteString(b.Render(strings.Repeat("─", w)))
		mid.WriteString(lipgloss.PlaceHorizontal(w, lipgloss.Center, c))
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

// ── dashboard ───────────────────────────────────────────────────────────────

func (m Model) dashboardView(me registry.Stats, W int) string {
	t := m.theme
	capDown, capUp := m.reg.Limits()
	return strings.Join([]string{
		m.meter("↓ download", t.Down, m.downRate, capDown, me.DownBytes, m.downHist, t.P.DownFrom, t.P.DownTo, W),
		"",
		"",
		m.meter("↑ upload", t.Up, m.upRate, capUp, me.UpBytes, m.upHist, t.P.UpFrom, t.P.UpTo, W),
	}, "\n")
}

// meter is one direction: label + rate/cap, utilization bar, history
// sparkline, and totals.
func (m Model) meter(label string, accent lipgloss.Style, rate, capBps float64,
	total int64, hist []float64, from, to color.Color, W int) string {
	t := m.theme

	peak := 0.0
	for _, v := range hist {
		peak = max(peak, v)
	}

	var head, bar string
	if capBps > 0 {
		pct := rate / capBps
		head = justify(accent.Render(label),
			t.Big.Render(speed(rate))+t.Muted.Render(" / "+config.FormatRate(capBps)), W)
		pctStyle := t.Muted
		switch {
		case pct >= 0.95:
			pctStyle = t.Bad
		case pct >= 0.75:
			pctStyle = t.Warn
		}
		bar = t.bar(W-5, pct, from, to) + " " + pctStyle.Render(fmt.Sprintf("%3.0f%%", clamp01(pct)*100))
	} else {
		head = justify(accent.Render(label), t.Big.Render(speed(rate))+t.Muted.Render(" · uncapped"), W)
		bar = t.Subtle.Render(strings.Repeat("─", W))
	}
	spark := t.sparkline(hist, W, max(capBps, peak), accent.UnsetBold())
	foot := justify(
		t.Muted.Render("total ")+t.Text.Render(formatBytes(total)),
		t.Muted.Render("peak ")+t.Text.Render(speed(peak))+
			t.Muted.Render(" · last "+formatDuration(float64(len(hist)))),
		W)
	return strings.Join([]string{head, bar, spark, foot}, "\n")
}

// ── connections ─────────────────────────────────────────────────────────────

const destRows = bodyH - 2 // body minus the table header and summary line

// connectionsView is a per-host breakdown of everything you've tunneled.
func (m Model) connectionsView(W int) string {
	t := m.theme
	if len(m.dests) == 0 {
		return padRight(t.Muted.Render("No connections yet. Open something through the proxy."), W)
	}

	rows := make([]registry.DestStats, len(m.dests))
	copy(rows, m.dests)
	rate := func(d registry.DestStats) float64 {
		r := m.destRates[d.Host]
		return r.down + r.up
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if ra, rb := rate(a), rate(b); ra != rb {
			return ra > rb
		}
		if a.Active != b.Active {
			return a.Active > b.Active
		}
		if ta, tb := a.DownBytes+a.UpBytes, b.DownBytes+b.UpBytes; ta != tb {
			return ta > tb
		}
		return a.Host < b.Host
	})

	// Columns, right to left; drop the least important ones when narrow.
	type col struct {
		title string
		w     int
		cell  func(d registry.DestStats) string
	}
	cols := []col{
		{"LIVE", 5, func(d registry.DestStats) string { return fmt.Sprint(d.Active) }},
		{"OPENED", 7, func(d registry.DestStats) string { return fmt.Sprint(d.Opened) }},
		{"↓ NOW", 10, func(d registry.DestStats) string { return speed(m.destRates[d.Host].down) }},
		{"↓ TOTAL", 10, func(d registry.DestStats) string { return formatBytes(d.DownBytes) }},
		{"↑ TOTAL", 10, func(d registry.DestStats) string { return formatBytes(d.UpBytes) }},
	}
	const minHost = 12
	fixed := func() int {
		n := 0
		for _, c := range cols {
			n += c.w
		}
		return n
	}
	for _, drop := range []int{1, 3, 1} { // OPENED, ↑ TOTAL, ↓ NOW
		if W-2-fixed() >= minHost+2 { // 2 = live marker
			break
		}
		cols = append(cols[:drop], cols[drop+1:]...)
	}
	hostW := max(W-2-fixed(), 4)

	line := func(host string, hostStyle lipgloss.Style, cells []string, cellStyle lipgloss.Style) string {
		var sb strings.Builder
		sb.WriteString(hostStyle.Render(padRight(truncate(host, hostW-2), hostW)))
		for i, c := range cells {
			sb.WriteString(cellStyle.Render(padLeft(c, cols[i].w)))
		}
		return sb.String()
	}

	titles := make([]string, len(cols))
	for i, c := range cols {
		titles[i] = c.title
	}
	out := []string{line("HOST", t.TableHd, titles, t.TableHd)}

	shown := rows
	if len(shown) > destRows {
		shown = shown[:destRows]
	}
	for _, d := range shown {
		hostStyle, cellStyle, mark := t.Muted, t.Muted, "  "
		if d.Active > 0 {
			hostStyle, cellStyle, mark = t.Text, t.Text, t.Good.Render("●")+" "
		}
		cells := make([]string, len(cols))
		for i, c := range cols {
			cells[i] = c.cell(d)
		}
		out = append(out, mark+line(d.Host, hostStyle, cells, cellStyle))
	}
	// Account for the 2-column live marker in the header row too.
	out[0] = "  " + out[0]

	summary := fmt.Sprintf("%d %s", len(rows), pluralInt(len(rows), "host", "hosts"))
	if extra := len(rows) - len(shown); extra > 0 {
		summary += fmt.Sprintf(" · %d more not shown", extra)
	}
	out = append(out, t.Muted.Render(summary))

	block := lipgloss.NewStyle().MaxWidth(W).Render(strings.Join(out, "\n"))
	return lipgloss.PlaceHorizontal(W, lipgloss.Left, block)
}

// truncate shortens s to at most w display columns, ending in "…".
func truncate(s string, w int) string {
	if w <= 0 {
		return ""
	}
	if lipgloss.Width(s) <= w {
		return s
	}
	r := []rune(s)
	for len(r) > 0 && lipgloss.Width(string(r))+1 > w {
		r = r[:len(r)-1]
	}
	return string(r) + "…"
}

func pluralInt(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// ── help ────────────────────────────────────────────────────────────────────

func (m Model) helpView(W int) string {
	t := m.theme
	down, up := m.reg.Limits()
	cmd := func(s string) string { return t.Accent.UnsetBold().Render(s) }
	row := func(label, val string) string { return t.Muted.Render(padRight(label, 22)) + val }
	lines := []string{
		row("proxy + this screen", cmd("ssh -D 1080 <host>")),
		row("proxy only", cmd("ssh -N -D 1080 <host>")),
		row("use it", cmd("curl --socks5-hostname 127.0.0.1:1080 …")),
		"",
		row("download", t.Text.Render(config.FormatRate(down))),
		row("upload", t.Text.Render(config.FormatRate(up))),
		row("ssh sessions", t.Text.Render(fmt.Sprintf("up to %d at once", m.reg.MaxConns()))),
		row("you are", t.Text.Render(m.fp)),
		"",
		t.Muted.Render("Limits cover everything you send through tunn.sh."),
		t.Muted.Render("Quitting this screen closes the session and its tunnel."),
	}
	// Left-aligned block, centered as a whole; truncate rather than wrap.
	block := lipgloss.NewStyle().MaxWidth(W).Render(strings.Join(lines, "\n"))
	return lipgloss.PlaceHorizontal(W, lipgloss.Center, block)
}

// ── footer ──────────────────────────────────────────────────────────────────

func (m Model) footer(me registry.Stats, W int) string {
	t := m.theme
	hints := m.keys.ShortHelp()
	if m.showHelp {
		hints = []key.Binding{m.keys.Back, m.keys.Quit}
	}
	h := m.help
	h.SetWidth(W) // drop trailing hints rather than overflow on narrow terminals
	right := h.ShortHelpView(hints)

	// Your connection status, left; trailing cells drop until it fits.
	state := t.Muted.Render("○ idle")
	if me.Forwards > 0 {
		state = t.Good.Render("● tunneling")
	}
	connStyle := t.Text
	if me.Conns >= m.reg.MaxConns() {
		connStyle = t.Warn
	}
	cells := []string{
		state,
		t.Text.Render(fmt.Sprint(me.Forwards)) + t.Muted.Render(plural(me.Forwards, " stream", " streams")),
		connStyle.Render(fmt.Sprintf("%d/%d", me.Conns, m.reg.MaxConns())) + t.Muted.Render(" ssh"),
		t.Muted.Render("up ") + t.Text.Render(formatDuration(m.now.Sub(m.start).Seconds())),
	}
	sep := t.Subtle.Render(" · ")
	left := strings.Join(cells, sep)
	for len(cells) > 1 && lipgloss.Width(left)+2+lipgloss.Width(right) > W {
		cells = cells[:len(cells)-1]
		left = strings.Join(cells, sep)
	}

	line := justify(left, right, W)
	if lipgloss.Width(line) > W { // too narrow for both: keys win
		line = lipgloss.PlaceHorizontal(W, lipgloss.Center, right)
	}
	return strings.Join([]string{t.Border.Render(strings.Repeat("─", W)), line}, "\n")
}

// ── helpers ─────────────────────────────────────────────────────────────────

// justify places left and right at the edges of a W-wide line.
func justify(left, right string, W int) string {
	gap := W - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	return left + strings.Repeat(" ", gap) + right
}

// speed renders a measured throughput. Unlike configured caps, 0 here means
// "no traffic", not "unlimited".
func speed(bps float64) string {
	if bps < 1 {
		return "0 B/s"
	}
	return config.FormatRate(bps)
}

func plural(n int64, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}
