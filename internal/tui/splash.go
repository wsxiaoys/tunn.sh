package tui

import (
	"image/color"
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// Splash timeline, in animation frames (animInterval each):
//
//	[0, revealEnd)        logo sweeps in left→right with a light shimmer
//	[revealEnd, holdEnd)  hold; "press any key" blinks; then auto-continue
//	tunnel: tunnelFrames  rings fly outward ("through the tunnel") → dashboard
//
// Any key during the splash jumps straight to the tunnel; any key during the
// tunnel jumps to the dashboard.
const (
	animInterval = 40 * time.Millisecond // 25 fps
	revealEnd    = 25
	holdEnd      = 65
	tunnelFrames = 18

	// tunnelScale bounds the transition to a centered portion of the screen
	// rather than running edge to edge.
	tunnelScale = 0.7
)

type phase int

const (
	phaseSplash phase = iota
	phaseTunnel
	phaseMain
)

type animMsg struct{}

func animTick() tea.Cmd {
	return tea.Tick(animInterval, func(time.Time) tea.Msg { return animMsg{} })
}

// logoGlyphs is "tunn.sh" in the ANSI Shadow figlet style.
var logoGlyphs = [][]string{
	{ // t
		"████████╗",
		"╚══██╔══╝",
		"   ██║   ",
		"   ██║   ",
		"   ██║   ",
		"   ╚═╝   ",
	},
	{ // u
		"██╗   ██╗",
		"██║   ██║",
		"██║   ██║",
		"██║   ██║",
		"╚██████╔╝",
		" ╚═════╝ ",
	},
	{ // n
		"███╗   ██╗",
		"████╗  ██║",
		"██╔██╗ ██║",
		"██║╚██╗██║",
		"██║ ╚████║",
		"╚═╝  ╚═══╝",
	},
	{ // n
		"███╗   ██╗",
		"████╗  ██║",
		"██╔██╗ ██║",
		"██║╚██╗██║",
		"██║ ╚████║",
		"╚═╝  ╚═══╝",
	},
	{ // .
		"   ",
		"   ",
		"   ",
		"   ",
		"██╗",
		"╚═╝",
	},
	{ // s
		"███████╗",
		"██╔════╝",
		"███████╗",
		"╚════██║",
		"███████║",
		"╚══════╝",
	},
	{ // h
		"██╗  ██╗",
		"██║  ██║",
		"███████║",
		"██╔══██║",
		"██║  ██║",
		"╚═╝  ╚═╝",
	},
}

// logoRows is the assembled big logo, one []rune per row.
var logoRows = func() [][]rune {
	rows := make([][]rune, len(logoGlyphs[0]))
	for _, g := range logoGlyphs {
		for i, line := range g {
			rows[i] = append(rows[i], []rune(line)...)
		}
	}
	return rows
}()

var logoW = len(logoRows[0])

// splashView renders the centered logo and hint for the current frame.
func (m Model) splashView() string {
	t := m.theme
	f := m.frame

	var logo string
	if m.w > 0 && m.w < logoW+4 {
		logo = m.smallLogo(f) // narrow terminal: plain-text wordmark
	} else {
		logo = m.bigLogo(f)
	}

	hint := " "
	if f >= revealEnd && (f/12)%2 == 0 {
		hint = t.Subtle.Render("press any key")
	}

	return lipgloss.JoinVertical(lipgloss.Center, logo, "", "", hint)
}

// bigLogo draws the figlet logo revealed up to column (f/revealEnd)·width,
// colored with a purple gradient and a bright shimmer band that sweeps across
// during the reveal and periodically afterwards.
func (m Model) bigLogo(f int) string {
	t := m.theme
	face := lipgloss.Blend1D(logoW, t.P.Brand, t.P.BrandHi, t.P.BrandGlow)
	shade := lipgloss.Blend1D(logoW, t.P.BrandDeep, t.P.Brand)

	reveal := logoW
	if f < revealEnd {
		reveal = f * (logoW + 8) / revealEnd
	}
	// Shimmer: rides the reveal edge, then re-sweeps every 60 frames.
	shimmer := float64(reveal)
	if f >= revealEnd {
		cycle := 60
		p := (f - revealEnd) % cycle
		shimmer = float64(p) / 30 * float64(logoW+12)
		if p >= 30 {
			shimmer = -100
		}
	}

	var sb strings.Builder
	for r, row := range logoRows {
		for c, ch := range row {
			if c >= reveal || ch == ' ' {
				sb.WriteByte(' ')
				continue
			}
			var col color.Color = face[c]
			if ch != '█' {
				col = shade[c]
			}
			// Diagonal shimmer band (slants with the row).
			if d := math.Abs(float64(c+r) - shimmer); d < 3 {
				col = blend(col, t.P.Shine, 1-d/3)
			}
			sb.WriteString(t.fg(col).Render(string(ch)))
		}
		if r < len(logoRows)-1 {
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

func (m Model) smallLogo(f int) string {
	word := "tunn.sh"
	n := len(word)
	if f < revealEnd {
		n = min(len(word), f*len(word)/revealEnd+1)
	}
	return m.theme.Brand.Render(word[:n])
}

// tunnelView renders the transition: concentric rings flying outward from the
// center, near rings bright purple and heavy, far rings dim and thin.
func (m Model) tunnelView() string {
	W, H := m.w, m.h
	if W <= 0 || H <= 0 {
		W, H = 80, 24
	}
	t := m.theme
	const rings = 7
	const shades = 12
	palette := lipgloss.Blend1D(shades, t.P.Subtle, t.P.BrandDeep, t.P.Brand, t.P.BrandHi, t.P.BrandGlow)

	grid := make([][]rune, H)
	shadeAt := make([][]int, H)
	for y := range grid {
		grid[y] = []rune(strings.Repeat(" ", W))
		shadeAt[y] = make([]int, W)
	}
	set := func(x, y int, ch rune, s int) {
		if x >= 0 && x < W && y >= 0 && y < H {
			grid[y][x] = ch
			shadeAt[y][x] = s
		}
	}

	p := float64(m.frame) / tunnelFrames // 0 → 1
	cx, cy := (W-1)/2, (H-1)/2
	rx, ry := float64(cx)*tunnelScale, float64(cy)*tunnelScale
	word := []rune("tunn.sh")
	showWord := p < 0.6
	for k := 0; k < rings; k++ {
		// Rings move outward with p; perspective makes them accelerate.
		s := math.Mod(float64(k)/rings+p, 1.0+1.0/rings)
		s = s * s * 1.6
		if s <= 0.02 || s > 1 {
			continue
		}
		hw := int(s * rx)
		hh := int(s * ry)
		if hw < 2 || hh < 1 || (showWord && (hw < len(word)/2+3 || hh < 2)) {
			continue // too small, or would collide with the wordmark
		}
		shade := min(shades-1, int(s*float64(shades)))
		h, v, tl, tr, bl, br := '─', '│', '╭', '╮', '╰', '╯'
		if s > 0.55 {
			h, v, tl, tr, bl, br = '━', '┃', '┏', '┓', '┗', '┛'
		}
		x0, x1, y0, y1 := cx-hw, cx+hw, cy-hh, cy+hh
		for x := x0 + 1; x < x1; x++ {
			set(x, y0, h, shade)
			set(x, y1, h, shade)
		}
		for y := y0 + 1; y < y1; y++ {
			set(x0, y, v, shade)
			set(x1, y, v, shade)
		}
		set(x0, y0, tl, shade)
		set(x1, y0, tr, shade)
		set(x0, y1, bl, shade)
		set(x1, y1, br, shade)
	}

	// Wordmark in the middle of the tunnel, fading out as we fly in.
	if showWord {
		x := cx - len(word)/2
		for i, ch := range word {
			set(x+i, cy, ch, shades-1)
		}
	}

	// Emit rows, grouping runs of the same shade into one styled span.
	var sb strings.Builder
	for y := 0; y < H; y++ {
		x := 0
		for x < W {
			j := x
			for j < W && shadeAt[y][j] == shadeAt[y][x] && (grid[y][j] == ' ') == (grid[y][x] == ' ') {
				j++
			}
			run := string(grid[y][x:j])
			if strings.TrimSpace(run) == "" {
				sb.WriteString(run)
			} else {
				sb.WriteString(t.fg(palette[shadeAt[y][x]]).Render(run))
			}
			x = j
		}
		if y < H-1 {
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

// blend mixes a toward b by w ∈ [0,1].
func blend(a, b color.Color, w float64) color.Color {
	ramp := lipgloss.Blend1D(11, a, b)
	return ramp[int(math.Round(clamp01(w)*10))]
}
