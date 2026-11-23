package tui

import (
	"fmt"
	"image/color"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/config"
	"tunn.sh/internal/registry"
)

const (
	frameMaxW = 76 // frame width on roomy terminals
	frameMinW = 30
	bodyH     = 13 // fixed so the tab bar/footer don't jump between tabs
	tabBarH   = 3
	footerH   = 3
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
			return m.splashView()
		}
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, m.splashView())
	case phaseTunnel:
		return m.tunnelView()
	}

	W := frameMaxW
	if m.w > 0 {
		W = min(frameMaxW, m.w-4)
	}
	W = max(W, frameMinW)

	stats := m.reg.Snapshot()
	var mine registry.Stats
	for _, s := range stats {
		if s.Fingerprint == m.key {
			mine = s
		}
	}

	var body string
	switch m.tab {
	case tabKeys:
		body = m.keysView(stats, W)
	case tabHelp:
		body = m.helpView(W)
	default:
		body = m.dashboardView(mine, W)
	}

	// Fixed-height, vertically centered body when the terminal is tall
	// enough; otherwise let it take its natural height.
	if m.h == 0 || m.h >= tabBarH+bodyH+footerH+2 {
		body = lipgloss.Place(W, bodyH, lipgloss.Center, lipgloss.Center, body)
	}

	frame := lipgloss.JoinVertical(lipgloss.Center,
		m.tabBar(W),
		"",
		body,
		"",
		m.footer(mine, W),
	)
	if m.w <= 0 || m.h <= 0 {
		return frame
	}
	return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, frame)
}

// ── tab bar ─────────────────────────────────────────────────────────────────

func (m Model) tabBar(W int) string {
	t := m.theme
	type cell struct {
		key, label string
		active     bool
		brand      bool
	}
	cells := []cell{
		{label: "tunn.sh", brand: true},
		{key: "d", label: "dashboard", active: m.tab == tabDashboard},
		{key: "k", label: "keys", active: m.tab == tabKeys},
		{key: "?", label: "help", active: m.tab == tabHelp},
	}

	n := len(cells)
	avail := W - (n + 1) // vertical separators
	widths := make([]int, n)
	for i := range widths {
		widths[i] = avail / n
		if i < avail%n {
			widths[i]++
		}
	}

	var top, mid, bot strings.Builder
	b := t.Border
	top.WriteString(b.Render("┌"))
	mid.WriteString(b.Render("│"))
	bot.WriteString(b.Render("└"))
	for i, c := range cells {
		w := widths[i]
		var label string
		switch {
		case c.brand:
			label = t.Brand.Render(c.label)
		case c.active:
			label = t.TabActive.Render(c.key + " " + c.label)
		default:
			label = t.Key.Render(c.key) + " " + t.Muted.Render(c.label)
		}
		if lipgloss.Width(label) > w-2 && !c.brand { // too narrow: key only
			label = t.Key.Render(c.key)
			if c.active {
				label = t.TabActive.Render(c.key)
			}
		}
		top.WriteString(b.Render(strings.Repeat("─", w)))
		mid.WriteString(lipgloss.PlaceHorizontal(w, lipgloss.Center, label))
		bot.WriteString(b.Render(strings.Repeat("─", w)))
		sepT, sepB := "┬", "┴"
		if i == n-1 {
			sepT, sepB = "┐", "┘"
		}
		top.WriteString(b.Render(sepT))
		mid.WriteString(b.Render("│"))
		bot.WriteString(b.Render(sepB))
	}
	return top.String() + "\n" + mid.String() + "\n" + bot.String()
}

// ── dashboard ───────────────────────────────────────────────────────────────

func (m Model) dashboardView(mine registry.Stats, W int) string {
	t := m.theme
	capDown, capUp := m.reg.Limits()

	status := t.Muted.Render("○ idle — waiting for traffic")
	if mine.Forwards > 0 {
		status = t.Good.Render("● tunneling")
	}

	return strings.Join([]string{
		lipgloss.PlaceHorizontal(W, lipgloss.Center, status),
		"",
		m.meter("↓ download", t.Down, m.downRate[m.key], capDown, mine.DownBytes, m.downHist, t.P.DownFrom, t.P.DownTo, W),
		"",
		m.meter("↑ upload", t.Up, m.upRate[m.key], capUp, mine.UpBytes, m.upHist, t.P.UpFrom, t.P.UpTo, W),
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

// ── keys ────────────────────────────────────────────────────────────────────

func (m Model) keysView(stats []registry.Stats, W int) string {
	t := m.theme
	const (
		cConns   = 7
		cStreams = 9
		cRate    = 12
	)
	keyW := W - cConns - cStreams - 2*cRate
	compact := keyW < 16
	if compact {
		keyW = W - cConns - cRate
	}

	row := func(k, conns, streams, down, up string) string {
		r := padRight(k, keyW) + padLeft(conns, cConns)
		if !compact {
			r += padLeft(streams, cStreams) + padLeft(down, cRate) + padLeft(up, cRate)
		} else {
			r += padLeft(down, cRate)
		}
		return r
	}

	lines := []string{
		t.TableHd.Render(row("KEY", "CONNS", "STREAMS", "↓/s", "↑/s")),
		t.Border.Render(strings.Repeat("─", W)),
	}
	active, maxRows, hidden := 0, bodyH-4, 0
	for _, s := range stats {
		if s.Conns == 0 && s.Forwards == 0 {
			continue
		}
		active++
		if active > maxRows {
			hidden++
			continue
		}
		label := t.Subtle.Render("○ ") + t.Text.Render(short(s.Fingerprint))
		if s.Fingerprint == m.key {
			label = t.Accent.Render("● "+short(s.Fingerprint)) + t.Muted.Render(" (you)")
		}
		down, up := m.downRate[s.Fingerprint], m.upRate[s.Fingerprint]
		lines = append(lines, row(label,
			t.Text.Render(fmt.Sprint(s.Conns)),
			t.Text.Render(fmt.Sprint(s.Forwards)),
			rateStyle(t, down, t.Down).Render(speed(down)),
			rateStyle(t, up, t.Up).Render(speed(up))))
	}
	if active == 0 {
		lines = append(lines, t.Muted.Render("no active keys"))
	}
	if hidden > 0 {
		lines = append(lines, t.Muted.Render(fmt.Sprintf("+ %d more", hidden)))
	}
	lines = append(lines, "", lipgloss.PlaceHorizontal(W, lipgloss.Center,
		t.Muted.Render(fmt.Sprintf("%d active · all keys ↓ %s  ↑ %s",
			active, speed(m.totalDown), speed(m.totalUp)))))
	return strings.Join(lines, "\n")
}

func rateStyle(t Theme, v float64, active lipgloss.Style) lipgloss.Style {
	if v < 1 {
		return t.Subtle
	}
	return active.UnsetBold()
}

// ── help ────────────────────────────────────────────────────────────────────

func (m Model) helpView(W int) string {
	t := m.theme
	down, up := m.reg.Limits()
	cmd := func(s string) string { return t.Accent.UnsetBold().Render(s) }
	row := func(label, val string) string { return t.Muted.Render(padRight(label, 22)) + val }
	lines := []string{
		t.Bold.Render("tunn.sh gives your ssh key a capped SOCKS5 egress."),
		"",
		row("proxy + this screen", cmd("ssh -D 1080 <host>")),
		row("proxy only", cmd("ssh -N -D 1080 <host>")),
		row("use it", cmd("curl --socks5-hostname 127.0.0.1:1080 …")),
		"",
		row("download cap", t.Text.Render(config.FormatRate(down)+" per key")),
		row("upload cap", t.Text.Render(config.FormatRate(up)+" per key")),
		row("ssh connections", t.Text.Render(fmt.Sprintf("up to %d per key", m.reg.MaxConns()))),
		"",
		t.Muted.Render("Caps are shared by every connection and stream of a key."),
		t.Muted.Render("Quitting this screen closes the session and its tunnel."),
	}
	// Left-aligned block, centered as a whole; truncate rather than wrap.
	block := lipgloss.NewStyle().MaxWidth(W).Render(strings.Join(lines, "\n"))
	return lipgloss.PlaceHorizontal(W, lipgloss.Center, block)
}

// ── footer ──────────────────────────────────────────────────────────────────

func (m Model) footer(mine registry.Stats, W int) string {
	t := m.theme
	sep := t.Subtle.Render(" · ")
	connStyle := t.Text
	if mine.Conns >= m.reg.MaxConns() {
		connStyle = t.Warn
	}
	parts := []string{
		t.Accent.UnsetBold().Render(short(m.key)),
		connStyle.Render(fmt.Sprintf("%d/%d", mine.Conns, m.reg.MaxConns())) + t.Muted.Render(" ssh"),
		t.Text.Render(fmt.Sprint(mine.Forwards)) + t.Muted.Render(" streams"),
		t.Muted.Render("up " + formatDuration(m.now.Sub(m.start).Seconds())),
	}
	status := strings.Join(parts, sep)
	if lipgloss.Width(status) > W {
		status = strings.Join(parts[:3], sep)
	}
	return strings.Join([]string{
		lipgloss.PlaceHorizontal(W, lipgloss.Center, status),
		t.Border.Render(strings.Repeat("─", W)),
		lipgloss.PlaceHorizontal(W, lipgloss.Center, m.help.ShortHelpView(m.keys.ShortHelp())),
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

// short trims the SHA256: prefix and long base64 for a compact display.
func short(fp string) string {
	fp = strings.TrimPrefix(fp, "SHA256:")
	if len(fp) > 12 {
		return fp[:12]
	}
	return fp
}
