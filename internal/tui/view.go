package tui

import (
	"fmt"
	"image/color"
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

	body := m.dashboardView(me, W)
	if m.showHelp {
		body = m.helpView(W)
	}

	// Fixed-height, vertically centered body when the terminal is tall
	// enough; otherwise let it take its natural height.
	if m.h == 0 || m.h >= headerH+bodyH+footerH+2 {
		body = lipgloss.Place(W, bodyH, lipgloss.Center, lipgloss.Center, body)
	}

	frame := lipgloss.JoinVertical(lipgloss.Center,
		m.header(me, W),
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

// ── header ──────────────────────────────────────────────────────────────────

// header is a terminal.shop-style boxed bar: the brand, then your connection
// status. This is the only place connection info appears.
func (m Model) header(me registry.Stats, W int) string {
	t := m.theme

	state := t.Muted.Render("○ idle")
	if me.Forwards > 0 {
		state = t.Good.Render("● tunneling")
	}
	connStyle := t.Text
	if me.Conns >= m.reg.MaxConns() {
		connStyle = t.Warn
	}
	cells := []string{
		t.Brand.Render("tunn.sh"),
		state,
		t.Text.Render(fmt.Sprint(me.Forwards)) + t.Muted.Render(plural(me.Forwards, " stream", " streams")),
		connStyle.Render(fmt.Sprintf("%d/%d", me.Conns, m.reg.MaxConns())) + t.Muted.Render(" ssh"),
		t.Muted.Render("up ") + t.Text.Render(formatDuration(m.now.Sub(m.start).Seconds())),
	}
	// Drop trailing cells until everything fits (brand + state always stay).
	for len(cells) > 2 && !cellsFit(cells, W) {
		cells = cells[:len(cells)-1]
	}
	return m.boxRow(cells, W)
}

func cellsFit(cells []string, W int) bool {
	widths := splitWidth(W, len(cells))
	for i, c := range cells {
		if lipgloss.Width(c) > widths[i]-2 {
			return false
		}
	}
	return true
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

// boxRow draws cells side by side in a single-line box with separators.
func (m Model) boxRow(cells []string, W int) string {
	b := m.theme.Border
	widths := splitWidth(W, len(cells))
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

func (m Model) footer(W int) string {
	t := m.theme
	hints := m.keys.ShortHelp()
	if m.showHelp {
		hints = []key.Binding{m.keys.Back, m.keys.Quit}
	}
	return strings.Join([]string{
		t.Border.Render(strings.Repeat("─", W)),
		lipgloss.PlaceHorizontal(W, lipgloss.Center, m.help.ShortHelpView(hints)),
	}, "\n")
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
