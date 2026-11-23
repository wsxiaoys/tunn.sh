// Package tui renders the live session view with Bubble Tea v2 + lipgloss v2.
//
// One SSH key is one user, and this screen is only ever about *you*: your
// tunnel's connections, streams and throughput. There is no multi-user view.
//
// Layout (see view.go) is a centered, fixed-width frame in the alt screen:
//
//   - navbar: brand + views (overview, connections)
//   - body:   the active view, or help (toggled with ?)
//   - footer: your status (state, streams, ssh conns, uptime) + key hints
package tui

import (
	"image/color"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/registry"
)

const historyLen = 240 // seconds of throughput kept for sparklines

type tickMsg time.Time

// tab is the body view selected in the main screen.
type tab int

const (
	tabOverview tab = iota
	tabConnections
	numTabs
)

var tabNames = [numTabs]string{"overview", "connections"}

type keyMap struct {
	Tab  key.Binding
	Help key.Binding
	Back key.Binding
	Quit key.Binding
}

func (k keyMap) ShortHelp() []key.Binding  { return []key.Binding{k.Tab, k.Help, k.Quit} }
func (k keyMap) FullHelp() [][]key.Binding { return [][]key.Binding{k.ShortHelp()} }

func defaultKeys() keyMap {
	return keyMap{
		Tab:  key.NewBinding(key.WithKeys("tab", "shift+tab"), key.WithHelp("tab", "views")),
		Help: key.NewBinding(key.WithKeys("?", "h"), key.WithHelp("?", "help")),
		Back: key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		Quit: key.NewBinding(key.WithKeys("q", "ctrl+c"),
			key.WithHelp("q", "quit")),
	}
}

// Model is the tunn.sh session view for one user.
type Model struct {
	reg   *registry.Registry
	fp    string // the user's key fingerprint (identity, not displayed as such)
	theme Theme
	dark  bool
	bg    color.Color // terminal background, for fades
	keys  keyMap
	help  help.Model

	showHelp bool
	tab      tab
	phase    phase
	frame    int // animation frame within the current phase
	w, h     int
	start    time.Time
	now      time.Time

	// Throughput, derived from cumulative byte counters between ticks.
	last             registry.Stats
	lastAt           time.Time
	downRate, upRate float64
	downHist, upHist []float64

	// Per-destination-host breakdown, refreshed every tick.
	dests     []registry.DestStats
	destRates map[string]destRate
}

// destRate is the measured throughput to one destination host.
type destRate struct{ down, up float64 }

// New builds a Model for an SSH session.
func New(sess ssh.Session, reg *registry.Registry) Model {
	fp := "unknown"
	if pk, ok := sess.Context().Value(ssh.ContextKeyPublicKey).(ssh.PublicKey); ok {
		fp = gossh.FingerprintSHA256(pk)
	}
	return NewModel(reg, fp)
}

// NewModel builds a Model for fingerprint fp, starting on the splash screen.
// It assumes a dark background until the terminal reports otherwise.
func NewModel(reg *registry.Registry, fp string) Model {
	now := time.Now()
	m := Model{
		reg:   reg,
		fp:    fp,
		keys:  defaultKeys(),
		help:  help.New(),
		start: now,
		now:   now,
	}
	m.setTheme(true)
	return m
}

func (m *Model) setTheme(isDark bool) {
	m.dark = isDark
	// Best guess at the background until the terminal reports its color.
	m.bg = lipgloss.Color("#1C1C1C")
	if !isDark {
		m.bg = lipgloss.Color("#FFFFFF")
	}
	m.theme = NewTheme(isDark)
	th := m.theme
	m.help.Styles.ShortKey = th.Key
	m.help.Styles.ShortDesc = th.Muted
	m.help.Styles.ShortSeparator = th.Subtle
	m.help.Styles.FullKey = th.Key
	m.help.Styles.FullDesc = th.Muted
	m.help.Styles.FullSeparator = th.Subtle
	m.help.Styles.Ellipsis = th.Subtle
	m.help.ShortSeparator = "   "
}

// Init implements tea.Model. It starts the sampler and the intro animation,
// and asks the client terminal for its background color.
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{tick(), tea.RequestBackgroundColor}
	if m.phase != phaseMain {
		cmds = append(cmds, animTick())
	}
	return tea.Batch(cmds...)
}

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case tea.BackgroundColorMsg:
		m.setTheme(msg.IsDark())
		if msg.Color != nil {
			m.bg = msg.Color
		}
	case tickMsg:
		m.sample(time.Time(msg))
		return m, tick()
	case animMsg:
		if m.phase == phaseMain {
			return m, nil
		}
		return m.advance()
	case tea.KeyPressMsg:
		switch {
		case key.Matches(msg, m.keys.Quit):
			return m, tea.Quit
		case m.phase != phaseMain:
			return m.skip(), nil // the running animTick carries on
		case key.Matches(msg, m.keys.Tab):
			step := tab(1)
			if msg.String() == "shift+tab" {
				step = numTabs - 1
			}
			m.tab, m.showHelp = (m.tab+step)%numTabs, false
		case key.Matches(msg, m.keys.Help):
			m.showHelp = !m.showHelp
		case key.Matches(msg, m.keys.Back):
			m.showHelp = false
		}
	}
	return m, nil
}

// advance moves the splash/tunnel timeline forward one frame.
func (m Model) advance() (Model, tea.Cmd) {
	m.frame++
	switch {
	case m.phase == phaseSplash && m.frame >= holdEnd:
		m.phase, m.frame = phaseTransition, 0
	case m.phase == phaseTransition && m.frame >= transitionFrames:
		m.phase, m.frame = phaseMain, 0
		return m, nil // stop animating
	}
	return m, animTick()
}

// skip handles a key press during the intro.
func (m Model) skip() Model {
	if m.phase == phaseSplash {
		m.phase, m.frame = phaseTransition, 0
	} else {
		m.phase, m.frame = phaseMain, 0
	}
	return m
}

// sample derives the user's throughput from the registry's cumulative byte
// counters and appends it to the sparkline history.
func (m *Model) sample(now time.Time) {
	m.now = now
	cur, _ := m.reg.StatsFor(m.fp)
	if !m.lastAt.IsZero() {
		if dt := now.Sub(m.lastAt).Seconds(); dt > 0 {
			m.downRate = nonNegative(float64(cur.DownBytes-m.last.DownBytes) / dt)
			m.upRate = nonNegative(float64(cur.UpBytes-m.last.UpBytes) / dt)
		}
	}
	dests := m.reg.DestsFor(m.fp)
	rates := make(map[string]destRate, len(dests))
	if !m.lastAt.IsZero() {
		if dt := now.Sub(m.lastAt).Seconds(); dt > 0 {
			prev := make(map[string]registry.DestStats, len(m.dests))
			for _, d := range m.dests {
				prev[d.Host] = d
			}
			for _, d := range dests {
				p, ok := prev[d.Host]
				if !ok {
					// New host since the last tick: count everything so far.
					p = registry.DestStats{}
				}
				rates[d.Host] = destRate{
					down: nonNegative(float64(d.DownBytes-p.DownBytes) / dt),
					up:   nonNegative(float64(d.UpBytes-p.UpBytes) / dt),
				}
			}
		}
	}
	m.dests, m.destRates = dests, rates
	m.last, m.lastAt = cur, now
	m.downHist = pushHist(m.downHist, m.downRate)
	m.upHist = pushHist(m.upHist, m.upRate)
}

func pushHist(h []float64, v float64) []float64 {
	h = append(h, v)
	if len(h) > historyLen {
		h = h[len(h)-historyLen:]
	}
	return h
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func nonNegative(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}
