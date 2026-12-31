package tui

import (
	"fmt"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"rsc.io/qr"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

// WithPairing enables node invites and device pairing:
// the registry serves both and does not depend on the relay. Device links
// are formatted by link (the page URL with the secret in its #fragment);
// the invite dialog formats the join command itself. Device pairing is
// switched on separately with WithBrowser.
func (m Model) WithPairing(reg *pair.Registry, link func(secret string) string) Model {
	m.pairReg, m.pairLink = reg, link
	return m
}

// WithBrowser marks whether device pairing is available (the relay is on,
// i.e. --web-addr). Node invites do not need it.
func (m Model) WithBrowser(on bool) Model {
	m.browser = on
	return m
}

// openAddDevice asks which kind of device to add: an ssh key or a paired
// device (the web or mobile app).
func (m Model) openAddDevice() (tea.Model, tea.Cmd) {
	m.mode, m.addChoice = modeAddDevice, 0
	return m, nil
}

func (m Model) addDeviceKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc", "q":
		m.mode = modeNormal
	case "up", "k":
		if m.addChoice > 0 {
			m.addChoice--
		}
	case "down", "j":
		if m.addChoice < 1 {
			m.addChoice++
		}
	case "1":
		return m.openAdd()
	case "2":
		return m.openPair()
	case "enter":
		if m.addChoice == 0 {
			return m.openAdd()
		}
		return m.openPair()
	}
	return m, nil
}

// openPair creates a fresh pairing link and shows the dialog.
func (m Model) openPair() (tea.Model, tea.Cmd) {
	if !m.browser || m.pairReg == nil {
		m.setFlash("error: device pairing is off on this server (no --web-addr)")
		return m, nil
	}
	if !m.requireDeviceAuth() {
		if m.mode != modeClosed && m.mode != modePair {
			m.mode = modeNormal
		}
		return m, nil
	}
	m.setLink(m.pairReg.Create(m.roomID, pair.KindDevice))
	m.mode = modePair
	return m, nil
}

// openInvite creates a fresh invite code and shows the dialog (i, nodes tab).
func (m Model) openInvite() (tea.Model, tea.Cmd) {
	if m.pairReg == nil {
		m.setFlash("error: invites are off on this server")
		return m, nil
	}
	if !m.requireDeviceAuth() {
		return m, nil
	}
	m.setLink(m.pairReg.Create(m.roomID, pair.KindNode))
	m.inviteRestricted = true
	m.mode = modePair
	return m, nil
}

// inviteCmd is the exact command a joining machine runs, with this code.
func (m Model) inviteCmd() string {
	return m.sshCmd + " connect --code " + pair.GroupCode(m.link.Secret) + " | sh"
}

// closePair cancels the link; a waiting device or machine is told.
func (m Model) closePair() Model {
	m.cancelLink()
	m.mode = modeNormal
	return m
}

func (m Model) pairKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	l := m.link
	if l == nil {
		m.mode = modeNormal
		return m, nil
	}
	node := l.Kind == pair.KindNode
	claim, pending := l.Pending()
	switch msg.String() {
	case "esc", "q":
		return m.closePair(), nil
	case "c":
		if node {
			m.setFlash("copied the join command")
			return m, tea.SetClipboard(m.inviteCmd())
		}
		m.setFlash("copied the pairing link")
		return m, tea.SetClipboard(m.pairLink(l.Secret))
	case " ", "space":
		if node && !l.Done() {
			m.inviteRestricted = !m.inviteRestricted
		}
	case "r":
		if l.Done() {
			if node {
				return m.openInvite()
			}
			return m.openPair()
		}
		if node {
			m.inviteRestricted = !m.inviteRestricted
		}
	case "y", "Y":
		if !pending {
			return m, nil
		}
		if !m.requireDeviceAuth() {
			return m, nil
		}
		var name string
		err := l.Approve(func(c pair.Claim) (string, error) {
			if node {
				nd, err := m.mesh.EnrollNode(m.roomID, c.Key, store.EnrollNodeOptions{
					Name:       c.Label,
					HostKey:    c.HostKey,
					Restricted: m.inviteRestricted,
				})
				name = nd.Name
				return nd.Name, err
			}
			dev, err := m.mesh.EnrollDevice(m.roomID, c.Key, c.Label)
			name = dev.Name
			return dev.Name, err
		})
		if err != nil {
			if l.Done() {
				m.clearLink()
				m.mode = modeNormal
			}
			m.setFlash("error: " + err.Error())
			return m, nil
		}
		m.clearLink()
		m.mode = modeNormal
		m.refresh()
		if node {
			m.setTab(tabNodes)
		} else {
			m.setTab(tabDevices)
		}
		for i, r := range m.rows() {
			if r.Name == name {
				m.cursor = i
			}
		}
		what := "paired app "
		if node {
			what = "authorized node "
		}
		m.setFlash(what + name + " (" + claim.Fingerprint + ")")
	case "n", "N":
		if !pending {
			return m, nil
		}
		if !m.requireDeviceAuth() {
			return m, nil
		}
		l.Deny()
		m.clearLink()
		m.mode = modeNormal
		if node {
			m.setFlash("denied the node " + claim.Fingerprint)
		} else {
			m.setFlash("denied the app " + claim.Label)
		}
	}
	return m, nil
}

// pairView is the dialog for both kinds: the device view shows the link (copy
// / QR), the invite view shows the code and the join command. Both show the
// pending claim's fingerprint and the y/N decision.
func (m Model) pairView(W int) string {
	l := m.link
	if l == nil {
		return ""
	}
	if l.Kind == pair.KindNode {
		return ansi.Wrap(m.inviteView(), W, "")
	}
	t := m.theme
	url := m.pairLink(l.Secret)
	left := time.Until(l.Expires).Round(time.Second)
	claim, pending := l.Pending()

	title := t.Bold.Render("Pair an app") + t.Muted.Render(" · room "+m.roomID)
	var status []string
	switch {
	case pending:
		status = []string{
			t.Accent.Render("An app wants to join:"),
			"",
			t.Muted.Render(padRight("name", 8)) + t.Text.Render(claim.Label),
			t.Muted.Render(padRight("key", 8)) + t.Text.Render(claim.Fingerprint),
			"",
			t.Muted.Render("Check the app shows the same key."),
			t.Key.Render("y") + t.Muted.Render(" approve   ") + t.Key.Render("n") + t.Muted.Render(" deny"),
		}
	case l.Done():
		status = []string{t.Bad.Render("This link expired."), "", t.Key.Render("r") + t.Muted.Render(" new link   ") + t.Key.Render("esc") + t.Muted.Render(" close")}
	default:
		status = []string{
			t.Muted.Render("Scan the QR code with the app,"),
			t.Muted.Render("or paste this link into the app."),
			"",
			t.Muted.Render(fmt.Sprintf("Single use · expires in %d:%02d", int(left.Minutes()), int(left.Seconds())%60)),
			"",
			t.Muted.Render("Waiting for an app…"),
		}
	}

	link := t.Accent.UnsetBold().Render(url)
	code := ""
	if !pending && !l.Done() {
		code = qrBlock(url)
		// The link, a blank line, then the code: the dialog grows to fit it
		// (mainView), but only as far as the terminal allows.
		if m.h > 0 && m.h < headerH+footerH+2+2+lipgloss.Height(code) {
			code = ""
		}
	}
	if code == "" {
		if !pending && !l.Done() {
			status = append(status, "", t.Subtle.Render("(enlarge the terminal for a QR code)"))
		}
		return strings.Join(append([]string{title, "", link, ""}, status...), "\n")
	}
	// The title goes beside the code, not above it: a code is tall.
	side := lipgloss.NewStyle().PaddingLeft(2).Width(max(W-lipgloss.Width(code)-1, 10)).
		Render(strings.Join(append([]string{title, ""}, status...), "\n"))
	return link + "\n\n" + lipgloss.JoinHorizontal(lipgloss.Top, code, side)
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
	box := "[ ]"
	if m.inviteRestricted {
		box = "[x]"
	}
	restrictedRow := t.Text.Render(box+" Restricted") + t.Subtle.Render("  (space/r to toggle)")
	restrictedHint := t.Muted.Render("Accepts connections, but cannot reach other nodes in the room.")
	var status []string
	switch {
	case pending:
		status = []string{
			t.Accent.Render("A node wants to join:"),
			"",
		}
		if claim.Label != "" {
			status = append(status, t.Muted.Render(padRight("name", 8))+t.Text.Render(claim.Label))
		}
		status = append(status,
			t.Muted.Render(padRight("key", 8))+t.Text.Render(claim.Fingerprint),
			"",
			restrictedRow,
			restrictedHint,
			"",
			t.Muted.Render("Approve only if you started this join."),
			t.Key.Render("y")+t.Muted.Render(" approve   ")+t.Key.Render("n")+t.Muted.Render(" deny"),
		)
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
			restrictedRow,
			restrictedHint,
			"",
			t.Muted.Render("Waiting for a node…"),
		}
	}
	return strings.Join(append([]string{title, ""}, status...), "\n")
}

// qrBlock renders text as a QR code with half blocks, black on white
// regardless of the terminal theme (scanners need dark-on-light).
func qrBlock(text string) string {
	c, err := qr.Encode(text, qr.L)
	if err != nil {
		return ""
	}
	const quiet = 2
	n := c.Size + 2*quiet
	black := func(x, y int) bool {
		x, y = x-quiet, y-quiet
		return x >= 0 && y >= 0 && x < c.Size && y < c.Size && c.Black(x, y)
	}
	const (
		fgBlack = "\x1b[30m"
		fgWhite = "\x1b[97m"
		bgBlack = "\x1b[40m"
		bgWhite = "\x1b[107m"
		reset   = "\x1b[0m"
	)
	var b strings.Builder
	for y := 0; y < n; y += 2 {
		for x := 0; x < n; x++ {
			top, bot := black(x, y), y+1 < n && black(x, y+1)
			fg, bg := fgWhite, bgWhite
			if top {
				fg = fgBlack
			}
			if bot {
				bg = bgBlack
			}
			b.WriteString(fg + bg + "▀")
		}
		b.WriteString(reset)
		if y+2 < n {
			b.WriteByte('\n')
		}
	}
	return b.String()
}
