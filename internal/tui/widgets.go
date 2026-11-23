package tui

import (
	"fmt"
	"image/color"
	"math"
	"strings"

	"charm.land/lipgloss/v2"
)

// bar renders a utilization bar of the given cell width with a left→right
// color gradient across the full width (so the fill color reflects level).
func (t Theme) bar(width int, frac float64, from, to color.Color) string {
	if width <= 0 {
		return ""
	}
	frac = clamp01(frac)
	filled := int(math.Round(frac * float64(width)))
	if frac > 0 && filled == 0 {
		filled = 1
	}
	ramp := lipgloss.Blend1D(width, from, to)
	var sb strings.Builder
	for i := 0; i < filled; i++ {
		sb.WriteString(t.fg(ramp[i]).Render("█"))
	}
	if filled < width {
		sb.WriteString(t.Subtle.Render(strings.Repeat("░", width-filled)))
	}
	return sb.String()
}

var sparkRunes = []rune(" ▁▂▃▄▅▆▇█")

// sparkline draws the last `width` samples scaled against max. Older history
// that doesn't fit is dropped; short history is left-padded with blanks.
func (t Theme) sparkline(data []float64, width int, max float64, style lipgloss.Style) string {
	if width <= 0 {
		return ""
	}
	if len(data) > width {
		data = data[len(data)-width:]
	}
	var sb strings.Builder
	sb.WriteString(strings.Repeat(" ", width-len(data)))
	top := len(sparkRunes) - 1
	for _, v := range data {
		idx := 0
		if max > 0 && v > 0 {
			idx = int(math.Ceil(clamp01(v/max) * float64(top)))
		}
		sb.WriteRune(sparkRunes[idx])
	}
	return style.Render(sb.String())
}

// formatBytes renders a cumulative byte count.
func formatBytes(n int64) string {
	f := float64(n)
	switch {
	case f >= 1e9:
		return fmt.Sprintf("%.2f GB", f/1e9)
	case f >= 1e6:
		return fmt.Sprintf("%.2f MB", f/1e6)
	case f >= 1e3:
		return fmt.Sprintf("%.1f KB", f/1e3)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

// formatDuration renders an uptime like 3m12s / 1h04m.
func formatDuration(d float64) string {
	s := int(d)
	switch {
	case s >= 3600:
		return fmt.Sprintf("%dh%02dm", s/3600, (s%3600)/60)
	case s >= 60:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	default:
		return fmt.Sprintf("%ds", s)
	}
}

// padRight / padLeft pad by display width (ANSI-aware).
func padRight(s string, w int) string {
	if d := w - lipgloss.Width(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
}

func padLeft(s string, w int) string {
	if d := w - lipgloss.Width(s); d > 0 {
		return strings.Repeat(" ", d) + s
	}
	return s
}

func clamp01(v float64) float64 {
	switch {
	case v < 0 || math.IsNaN(v):
		return 0
	case v > 1:
		return 1
	}
	return v
}
