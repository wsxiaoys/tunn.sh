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
	b.WriteString("tunn.sh\r\n")
	b.WriteString("────────\r\n")
	fmt.Fprintf(&b, "you          %s\r\n", m.key)
	fmt.Fprintf(&b, "download cap %s\r\n", config.FormatRate(down))
	fmt.Fprintf(&b, "upload cap   %s\r\n", config.FormatRate(up))
	fmt.Fprintf(&b, "max conns    %d per key\r\n", m.reg.MaxConns())
	b.WriteString("\r\n")

	b.WriteString("active keys:\r\n")
	stats := m.reg.Snapshot()
	if len(stats) == 0 {
		b.WriteString("  (none)\r\n")
	}
	for _, s := range stats {
		marker := " "
		if s.Fingerprint == m.key {
			marker = "*"
		}
		fmt.Fprintf(&b, " %s %s  conns=%d  down=%s  up=%s\r\n",
			marker, short(s.Fingerprint), s.Conns,
			config.FormatRate(s.DownBytesPerSec),
			config.FormatRate(s.UpBytesPerSec))
	}

	b.WriteString("\r\npress q to quit; direct-tcpip (ssh -D) keeps working\r\n")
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
