package tui

import (
	"image/color"

	"charm.land/lipgloss/v2"
)

// Palette holds the colors for one background (dark or light). Hex colors are
// downsampled by Bubble Tea v2's renderer to whatever the SSH client's
// terminal supports (TrueColor → ANSI256 → ANSI → none).
type Palette struct {
	Brand, BrandHi       color.Color
	BrandDeep, BrandGlow color.Color // logo shading / highlight
	Shine                color.Color // logo shimmer
	Text, Muted, Subtle  color.Color
	Good, Warn, Bad      color.Color
	Down, Up             color.Color
	DownFrom, DownTo     color.Color
	UpFrom, UpTo         color.Color
}

func newPalette(isDark bool) Palette {
	ld := lipgloss.LightDark(isDark)
	c := lipgloss.Color
	return Palette{
		Brand:     c("#7D56F4"),
		BrandHi:   ld(c("#6A3FE0"), c("#B794F6")),
		BrandDeep: ld(c("#B9A5F7"), c("#3B2380")),
		BrandGlow: ld(c("#9B6BFF"), c("#E2CCFF")),
		Shine:     ld(c("#4B2BB8"), c("#FFFFFF")),
		Text:      ld(c("#1F1F1F"), c("#E6E6E6")),
		Muted:     ld(c("#6B6B6B"), c("#8A8A8A")),
		Subtle:    ld(c("#C8C8C8"), c("#4A4A4A")),
		Good:      ld(c("#00A86B"), c("#04D98B")),
		Warn:      ld(c("#C98A00"), c("#F5C542")),
		Bad:       ld(c("#E0245E"), c("#FF5F87")),
		Down:      ld(c("#0099CC"), c("#00D7FF")),
		Up:        ld(c("#D6339A"), c("#FF7AC6")),
		DownFrom:  ld(c("#00A3D9"), c("#00D7FF")),
		DownTo:    c("#7D56F4"),
		UpFrom:    ld(c("#F08A24"), c("#FFB86C")),
		UpTo:      ld(c("#D6339A"), c("#FF5FD2")),
	}
}

// Theme holds every style used by the view. The look is deliberately calm
// (terminal.shop-like): mostly monochrome text with dim box-drawing, color
// reserved for the brand, data (bars/sparklines) and state.
type Theme struct {
	P Palette

	Brand     lipgloss.Style
	TabActive lipgloss.Style
	Key       lipgloss.Style
	Border    lipgloss.Style
	Text      lipgloss.Style
	Bold      lipgloss.Style
	Big       lipgloss.Style
	Muted     lipgloss.Style
	Subtle    lipgloss.Style
	Good      lipgloss.Style
	Warn      lipgloss.Style
	Bad       lipgloss.Style
	Down      lipgloss.Style
	Up        lipgloss.Style
	Accent    lipgloss.Style
	TableHd   lipgloss.Style
}

// NewTheme builds the styles for a dark or light terminal background.
func NewTheme(isDark bool) Theme {
	p := newPalette(isDark)
	s := lipgloss.NewStyle
	return Theme{
		P:         p,
		Brand:     s().Foreground(p.BrandHi).Bold(true),
		TabActive: s().Foreground(p.BrandHi).Bold(true).Underline(true),
		Key:       s().Foreground(p.BrandHi).Bold(true),
		Border:    s().Foreground(p.Subtle),
		Text:      s().Foreground(p.Text),
		Bold:      s().Foreground(p.Text).Bold(true),
		Big:       s().Foreground(p.Text).Bold(true),
		Muted:     s().Foreground(p.Muted),
		Subtle:    s().Foreground(p.Subtle),
		Good:      s().Foreground(p.Good),
		Warn:      s().Foreground(p.Warn),
		Bad:       s().Foreground(p.Bad),
		Down:      s().Foreground(p.Down).Bold(true),
		Up:        s().Foreground(p.Up).Bold(true),
		Accent:    s().Foreground(p.BrandHi).Bold(true),
		TableHd:   s().Foreground(p.Muted).Bold(true),
	}
}

func (t Theme) fg(c color.Color) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(c)
}
