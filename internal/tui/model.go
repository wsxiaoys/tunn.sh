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

// Model is the tunn.sh session view: it shows the configured caps and the
// live connections drawn from the shared registry.
type Model struct {
	reg  *registry.Registry
	key  string
	w, h int
}

// New builds a Model for the given session and registry.
func New(sess ssh.Session, reg *registry.Registry) Model {
	key := "unknown"
	if pk, ok := sess.Context().Value(ssh.ContextKeyPublicKey).(ssh.PublicKey); ok {
		key = gossh.FingerprintSHA256(pk)
	}
	return Model{reg: reg, key: key}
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
		return m, tick()
	case tea.KeyMsg:
		switch msg.String() {
		case "q", "esc", "ctrl+c":
			return m, tea.Quit
		}
	}
	return m, nil
}

// View implements tea.Model.
func (m Model) View() string {
	down, up := m.reg.Limits()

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

	b.WriteString("active keys:\n")
	stats := m.reg.Snapshot()
	if len(stats) == 0 {
		b.WriteString("  (none)\n")
	}
	for _, s := range stats {
		marker := " "
		if s.Fingerprint == m.key {
			marker = "*"
		}
		fmt.Fprintf(&b, " %s %s  conns=%d  down=%s  up=%s\n",
			marker, short(s.Fingerprint), s.Conns,
			config.FormatRate(s.DownBytesPerSec),
			config.FormatRate(s.UpBytesPerSec))
	}

	b.WriteString("\nq quits (this closes the session and the tunnel)  ·  ssh -N -D runs proxy-only\n")
	return b.String()
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}

// short trims the SHA256: prefix and long base64 for a compact display.
func short(fp string) string {
	fp = strings.TrimPrefix(fp, "SHA256:")
	if len(fp) > 12 {
		return fp[:12]
	}
	return fp
}
