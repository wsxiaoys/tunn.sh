// Package tui renders the live session view with Bubble Tea.
package tui

import (
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/ssh"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/config"
	"tunn.sh/internal/registry"
)

type tickMsg time.Time

// sample remembers a key's cumulative byte counters so throughput can be
// derived from the delta between ticks.
type sample struct {
	down, up int64
	at       time.Time
}

// Model is the tunn.sh session view: configured caps, live forwarding counts,
// and per-key throughput sampled from the shared registry.
type Model struct {
	reg  *registry.Registry
	key  string
	w, h int

	prev      map[string]sample
	downRate  map[string]float64
	upRate    map[string]float64
	totalDown float64
	totalUp   float64
}

// New builds a Model for the given session and registry.
func New(sess ssh.Session, reg *registry.Registry) Model {
	key := "unknown"
	if pk, ok := sess.Context().Value(ssh.ContextKeyPublicKey).(ssh.PublicKey); ok {
		key = gossh.FingerprintSHA256(pk)
	}
	return Model{
		reg:      reg,
		key:      key,
		prev:     make(map[string]sample),
		downRate: make(map[string]float64),
		upRate:   make(map[string]float64),
	}
}

// Init implements tea.Model.
func (m Model) Init() tea.Cmd { return tick() }

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		return m, nil
	case tickMsg:
		m.sample(time.Time(msg))
		return m, tick()
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "esc", "ctrl+c":
			return m, tea.Quit
		}
	}
	return m, nil
}

// sample recomputes per-key and total throughput from the registry counters.
func (m *Model) sample(now time.Time) {
	if m.prev == nil {
		m.prev = make(map[string]sample)
		m.downRate = make(map[string]float64)
		m.upRate = make(map[string]float64)
	}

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
}

// View implements tea.Model.
func (m Model) View() string {
	down, up := m.reg.Limits()
	stats := m.reg.Snapshot()

	var forwards int64
	for _, s := range stats {
		forwards += s.Forwards
	}

	var b strings.Builder
	// Bubble Tea renders this itself; use bare "\n" (not "\r\n"). Emitting
	// "\r\n" makes the renderer's erase-to-EOL land at column 0 and wipe each
	// line it just wrote.
	b.WriteString("tunn.sh\n")
	b.WriteString("────────\n")
	fmt.Fprintf(&b, "you          %s\n", m.key)
	fmt.Fprintf(&b, "download cap %s\n", config.FormatRate(down))
	fmt.Fprintf(&b, "upload cap   %s\n", config.FormatRate(up))
	fmt.Fprintf(&b, "max conns    %d per key\n", m.reg.MaxConns())
	b.WriteString("\n")

	fmt.Fprintf(&b, "live: %d forwarding   down %s   up %s\n",
		forwards, speed(m.totalDown), speed(m.totalUp))
	b.WriteString("\n")

	b.WriteString("keys:  conns  fwd   down/s      up/s\n")
	shown := 0
	for _, s := range stats {
		// Hide keys with no live connection and no active forwarding.
		if s.Conns == 0 && s.Forwards == 0 {
			continue
		}
		shown++
		marker := " "
		if s.Fingerprint == m.key {
			marker = "*"
		}
		fmt.Fprintf(&b, " %s %s   %d     %d   %-10s  %-10s\n",
			marker, short(s.Fingerprint), s.Conns, s.Forwards,
			speed(m.downRate[s.Fingerprint]), speed(m.upRate[s.Fingerprint]))
	}
	if shown == 0 {
		b.WriteString("  (none)\n")
	}

	b.WriteString("\nq quits (this closes the session and the tunnel)  ·  ssh -N -D runs proxy-only\n")
	return b.String()
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// speed renders a measured throughput. Unlike configured caps, 0 here means
// "no traffic", not "unlimited".
func speed(bps float64) string {
	if bps < 1 {
		return "0 B/s"
	}
	return config.FormatRate(bps)
}

func nonNegative(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

// short trims the SHA256: prefix and long base64 for a compact display.
func short(fp string) string {
	fp = strings.TrimPrefix(fp, "SHA256:")
	if len(fp) > 12 {
		return fp[:12]
	}
	return fp
}
