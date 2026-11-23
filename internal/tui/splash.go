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
//	transition:           logo fades into the background (fadeFrames), then
//	                      the dashboard opens from the middle row outward
//	                      (openFrames)
//
// Any key during the splash starts the transition; any key during the
// transition jumps to the dashboard.
const (
	animInterval     = 40 * time.Millisecond // 25 fps
	revealEnd        = 25
	holdEnd          = 65
	fadeFrames       = 10 // 0.4 s
	openFrames       = 12 // 0.5 s
	transitionFrames = fadeFrames + openFrames
)

type phase int

const (
	phaseSplash phase = iota
	phaseTransition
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

// splashView renders the centered logo and hint for animation frame f, with
// the logo blended toward the terminal background by fade ∈ [0,1].
func (m Model) splashView(f int, fade float64) string {
	t := m.theme

	var logo string
	if m.w > 0 && m.w < logoW+4 {
		logo = m.smallLogo(f, fade) // narrow terminal: plain-text wordmark
	} else {
		logo = m.bigLogo(f, fade)
	}

	hint := " "
	if fade == 0 && f >= revealEnd && (f/12)%2 == 0 {
		hint = t.Subtle.Render("press any key")
	}

	return lipgloss.JoinVertical(lipgloss.Center, logo, "", "", hint)
}

// bigLogo draws the figlet logo revealed up to column (f/revealEnd)·width,
// colored with a purple gradient and a bright shimmer band that sweeps across
// during the reveal and periodically afterwards.
func (m Model) bigLogo(f int, fade float64) string {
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
			if fade > 0 {
				col = blend(col, m.bg, fade)
			}
			sb.WriteString(t.fg(col).Render(string(ch)))
		}
		if r < len(logoRows)-1 {
			sb.WriteByte('\n')
		}
	}
	return sb.String()
}

func (m Model) smallLogo(f int, fade float64) string {
	word := "tunn.sh"
	n := len(word)
	if f < revealEnd {
		n = min(len(word), f*len(word)/revealEnd+1)
	}
	return m.theme.fg(blend(m.theme.P.BrandHi, m.bg, fade)).Bold(true).Render(word[:n])
}

// transitionView fades the logo out, then reveals the dashboard from the
// middle row outward.
func (m Model) transitionView() string {
	if m.frame < fadeFrames {
		fade := float64(m.frame+1) / fadeFrames
		// Freeze the logo fully revealed with the shimmer parked off-screen.
		v := m.splashView(revealEnd+45, fade)
		if m.w <= 0 || m.h <= 0 {
			return v
		}
		return lipgloss.Place(m.w, m.h, lipgloss.Center, lipgloss.Center, v)
	}

	lines := strings.Split(m.mainView(), "\n")
	p := float64(m.frame-fadeFrames+1) / openFrames // (0, 1]
	p = 1 - (1-p)*(1-p)                             // ease-out
	mid := float64(len(lines)-1) / 2
	reach := p * (mid + 1)
	blank := strings.Repeat(" ", max(m.w, 0))
	for y := range lines {
		if math.Abs(float64(y)-mid) > reach {
			lines[y] = blank
		}
	}
	return strings.Join(lines, "\n")
}

// blend mixes a toward b by w ∈ [0,1].
func blend(a, b color.Color, w float64) color.Color {
	ramp := lipgloss.Blend1D(11, a, b)
	return ramp[int(math.Round(clamp01(w)*10))]
}
