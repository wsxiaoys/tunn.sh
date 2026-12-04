package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"tunn.sh/internal/pair"
)

// WithPairing enables node invites backed by reg.
func (m Model) WithPairing(reg *pair.Registry) Model {
	m.pairReg = reg
	return m
}

// openInvite creates a fresh invite code and shows the dialog (i, nodes tab).
func (m Model) openInvite() (tea.Model, tea.Cmd) {
	if m.pairReg == nil {
		m.setFlash("error: invites are off on this server")
		return m, nil
	}
	if m.link != nil {
		m.link.Cancel()
	}
	m.link = m.pairReg.Create(m.roomID, pair.KindNode)
	m.mode = modePair
	return m, nil
}

// inviteCmd is the exact command a joining machine runs, with this code.
func (m Model) inviteCmd() string {
	return m.sshCmd + " connect --code " + pair.GroupCode(m.link.Secret) + " | sh"
}

// closePair cancels the invite; a waiting machine is told.
func (m Model) closePair() Model {
	if m.link != nil {
		m.link.Cancel()
		m.link = nil
	}
	m.mode = modeNormal
	return m
}

func (m Model) pairKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	l := m.link
	if l == nil {
		m.mode = modeNormal
		return m, nil
	}
	claim, pending := l.Pending()
	switch msg.String() {
	case "esc", "q":
		return m.closePair(), nil
	case "c":
		m.setFlash("copied the join command")
		return m, tea.SetClipboard(m.inviteCmd())
	case "r":
		if l.Done() {
			return m.openInvite()
		}
	case "y", "Y":
		if !pending {
			return m, nil
		}
		var name string
		err := l.Approve(func(c pair.Claim) (string, error) {
			mem, err := m.mesh.Enroll(m.roomID, c.Key)
			name = mem.Name
			return mem.Name, err
		})
		m.link, m.mode = nil, modeNormal
		if err != nil {
			m.setFlash("error: " + err.Error())
			return m, nil
		}
		m.refresh()
		m.setTab(tabNodes)
		for i, r := range m.rows() {
			if r.Name == name {
				m.cursor = i
			}
		}
		m.setFlash("authorized node " + name + " (" + claim.Fingerprint + ")")
	case "n", "N":
		if pending {
			l.Deny()
			m.link, m.mode = nil, modeNormal
			m.setFlash("denied the node " + claim.Fingerprint)
		}
	}
	return m, nil
}

// pairView renders the node invite dialog.
func (m Model) pairView(W int) string {
	if m.link == nil {
		return ""
	}
	return ansi.Wrap(m.inviteView(), W, "")
}

// inviteView: the code, the exact join command and, once a machine claims it,
// its key fingerprint and the y/N decision. Closing the dialog cancels the
// invite.
func (m Model) inviteView() string {
	t := m.theme
	l := m.link
	left := time.Until(l.Expires).Round(time.Second)
	claim, pending := l.Pending()

	title := t.Bold.Render("Invite a node") + t.Muted.Render(" · room "+m.roomID)
	var status []string
	switch {
	case pending:
		status = []string{
			t.Accent.Render("A node wants to join:"),
			"",
			t.Muted.Render(padRight("key", 8)) + t.Text.Render(claim.Fingerprint),
			"",
			t.Muted.Render("Approve only if you started this join."),
			t.Key.Render("y") + t.Muted.Render(" approve   ") + t.Key.Render("n") + t.Muted.Render(" deny"),
		}
	case l.Done():
		status = []string{t.Bad.Render("This invite expired."), "", t.Key.Render("r") + t.Muted.Render(" new code   ") + t.Key.Render("esc") + t.Muted.Render(" close")}
	default:
		status = []string{
			t.Muted.Render("On the node, run:"),
			"",
			t.Accent.UnsetBold().Render(m.inviteCmd()),
			"",
			t.Muted.Render("code ") + t.Accent.Render(pair.GroupCode(l.Secret)) +
				t.Muted.Render(fmt.Sprintf(" · single use · expires in %d:%02d", int(left.Minutes()), int(left.Seconds())%60)),
			"",
			t.Muted.Render("Waiting for a node…"),
		}
	}
	return strings.Join(append([]string{title, ""}, status...), "\n")
}
