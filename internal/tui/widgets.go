package tui

import (
	"math"
	"strings"

	"charm.land/lipgloss/v2"
)

// padRight pads by display width (ANSI-aware).
func padRight(s string, w int) string {
	if d := w - lipgloss.Width(s); d > 0 {
		return s + strings.Repeat(" ", d)
	}
	return s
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

// height is the number of display lines in s.
func height(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// clipHeight keeps at most h lines of s.
func clipHeight(s string, h int) string {
	if h <= 0 {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) <= h {
		return s
	}
	return strings.Join(lines[:h], "\n")
}

// padHeight grows s to exactly h lines with trailing blanks, so a block keeps
// its height when its content is short.
func padHeight(s string, h int) string {
	if d := h - height(s); d > 0 {
		s += strings.Repeat("\n", d)
	}
	return s
}

// justify places left and right at the edges of a W-wide line.
func justify(left, right string, W int) string {
	gap := W - lipgloss.Width(left) - lipgloss.Width(right)
	if gap < 1 {
		gap = 1
	}
	return left + strings.Repeat(" ", gap) + right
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
