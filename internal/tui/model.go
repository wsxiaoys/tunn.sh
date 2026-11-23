// Package tui renders the live session view with Bubble Tea v2 + lipgloss v2.
//
// Layout (see view.go) is a centered, fixed-width frame in the alt screen:
// a tab bar, a fixed-height body, and a footer with status and key hints.
// Each piece of information appears in exactly one place:
//
//   - dashboard: your key's download/upload (rate, cap, utilization, history)
//   - keys:      every active key (conns, streams, rates) — the only multi-key view
//   - help:      how to use the proxy and what the caps mean
//   - footer:    your key, ssh conns, live streams, uptime
package tui

import (
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"
	"charm.land/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/registry"
)

const historyLen = 240 // seconds of throughput kept for sparklines

type tab int

const (
	tabDashboard tab = iota
	tabKeys
	tabHelp
	numTabs
)

type tickMsg time.Time

// sample remembers a key's cumulative byte counters so throughput can be
// derived from the delta between ticks.
type sample struct {
	down, up int64
	at       time.Time
}

type keyMap struct {
	Dashboard key.Binding
	Keys      key.Binding
	Help      key.Binding
	Next      key.Binding
	Prev      key.Binding
	Quit      key.Binding
}

func (k keyMap) ShortHelp() []key.Binding  { return []key.Binding{k.Next, k.Quit} }
func (k keyMap) FullHelp() [][]key.Binding { return [][]key.Binding{k.ShortHelp()} }

func defaultKeys() keyMap {
	return keyMap{
		Dashboard: key.NewBinding(key.WithKeys("d", "1"), key.WithHelp("d", "dashboard")),
		Keys:      key.NewBinding(key.WithKeys("k", "2"), key.WithHelp("k", "keys")),
		Help:      key.NewBinding(key.WithKeys("?", "h", "3"), key.WithHelp("?", "help")),
		Next:      key.NewBinding(key.WithKeys("tab", "right", "l"), key.WithHelp("tab", "switch")),
		Prev:      key.NewBinding(key.WithKeys("shift+tab", "left")),
		Quit: key.NewBinding(key.WithKeys("q", "esc", "ctrl+c"),
			key.WithHelp("q", "quit (closes tunnel)")),
	}
}

// Model is the tunn.sh session view.
type Model struct {
	reg   *registry.Registry
	key   string
	theme Theme
	dark  bool
	keys  keyMap
	help  help.Model
	tab   tab
	phase phase
	frame int // animation frame within the current phase
	w, h  int
	start time.Time
	now   time.Time

	prev      map[string]sample
	downRate  map[string]float64
	upRate    map[string]float64
	totalDown float64
	totalUp   float64
	downHist  []float64
	upHist    []float64
}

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
		reg:      reg,
		key:      fp,
		keys:     defaultKeys(),
		help:     help.New(),
		start:    now,
		now:      now,
		prev:     make(map[string]sample),
		downRate: make(map[string]float64),
		upRate:   make(map[string]float64),
	}
	m.setTheme(true)
	return m
}

func (m *Model) setTheme(isDark bool) {
	m.dark = isDark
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

// Init implements tea.Model. It starts the sampler and asks the client
// terminal for its background color so the palette can adapt to light themes.
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{tick(), tea.RequestBackgroundColor}
	if m.phase != phaseMain {
		cmds = append(cmds, animTick())
	}
	return tea.Batch(cmds...)
}

// advance moves the splash/tunnel timeline forward one frame.
func (m Model) advance() (Model, tea.Cmd) {
	m.frame++
	switch {
	case m.phase == phaseSplash && m.frame >= holdEnd:
		m.phase, m.frame = phaseTunnel, 0
	case m.phase == phaseTunnel && m.frame >= tunnelFrames:
		m.phase, m.frame = phaseMain, 0
		return m, nil // stop animating
	}
	return m, animTick()
}

// skip handles a key press during the intro.
func (m Model) skip() Model {
	if m.phase == phaseSplash {
		m.phase, m.frame = phaseTunnel, 0
	} else {
		m.phase, m.frame = phaseMain, 0
	}
	return m
}

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
	case tea.BackgroundColorMsg:
		m.setTheme(msg.IsDark())
	case tickMsg:
		m.sample(time.Time(msg))
		return m, tick()
	case animMsg:
		if m.phase == phaseMain {
			return m, nil
		}
		return m.advance()
	case tea.KeyPressMsg:
		if key.Matches(msg, m.keys.Quit) {
			return m, tea.Quit
		}
		if m.phase != phaseMain {
			return m.skip(), nil // the running animTick carries on
		}
		switch {
		case key.Matches(msg, m.keys.Dashboard):
			m.tab = tabDashboard
		case key.Matches(msg, m.keys.Keys):
			m.tab = tabKeys
		case key.Matches(msg, m.keys.Help):
			m.tab = tabHelp
		case key.Matches(msg, m.keys.Next):
			m.tab = (m.tab + 1) % numTabs
		case key.Matches(msg, m.keys.Prev):
			m.tab = (m.tab + numTabs - 1) % numTabs
		}
	}
	return m, nil
}

// sample recomputes per-key and total throughput from the registry counters
// and appends the caller's rates to the sparkline history.
func (m *Model) sample(now time.Time) {
	if m.prev == nil {
		m.prev = make(map[string]sample)
		m.downRate = make(map[string]float64)
		m.upRate = make(map[string]float64)
	}
	m.now = now

	stats := m.reg.Snapshot()
	seen := make(map[string]struct{}, len(stats))
	m.totalDown, m.totalUp = 0, 0
	for _, s := range stats {
		seen[s.Fingerprint] = struct{}{}
		if p, ok := m.prev[s.Fingerprint]; ok {
			if dt := now.Sub(p.at).Seconds(); dt > 0 {
				m.downRate[s.Fingerprint] = nonNegative(float64(s.DownBytes-p.down) / dt)
				m.upRate[s.Fingerprint] = nonNegative(float64(s.UpBytes-p.up) / dt)
			}
		}
		m.prev[s.Fingerprint] = sample{down: s.DownBytes, up: s.UpBytes, at: now}
		m.totalDown += m.downRate[s.Fingerprint]
		m.totalUp += m.upRate[s.Fingerprint]
	}
	for fp := range m.prev {
		if _, ok := seen[fp]; !ok {
			delete(m.prev, fp)
			delete(m.downRate, fp)
			delete(m.upRate, fp)
		}
	}
	m.downHist = pushHist(m.downHist, m.downRate[m.key])
	m.upHist = pushHist(m.upHist, m.upRate[m.key])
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
