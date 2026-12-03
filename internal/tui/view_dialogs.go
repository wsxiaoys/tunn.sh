package tui

import (
	"strings"
)

func (m Model) noteDisplay(inW int) string {
	v := m.noteIn.Value()
	if v == "" {
		return m.theme.Subtle.Render("what it is for, e.g. gpu: training")
	}
	st := m.theme.Muted
	if m.focus == fieldNote {
		st = m.theme.Text
	}
	return st.Render(truncate(v, inW))
}

// ── add / edit form ────────────────────────────────────────────────────────

// noteView is the full-width note dialog: a single wrapping editor, so a long
// note is readable without changing the form's layout.

func (m Model) noteView(W int) string {
	t := m.theme
	m.noteIn.SetWidth(max(W-2, 10))
	return strings.Join([]string{
		t.Bold.Render("Edit note"),
		"",
		m.noteIn.View(),
	}, "\n")
}

func (m Model) formView(W int) string {
	t := m.theme
	label := func(f int, s string) string {
		if m.focus == f {
			return t.Accent.Render(padRight("▸ "+s, formLabelW))
		}
		return t.Muted.Render(padRight("  "+s, formLabelW))
	}
	inW := max(W-formLabelW-1, 10)
	for i := range m.inputs {
		m.inputs[i].SetWidth(inW)
	}
	nodeTab := m.formTab == tabNodes

	title := "Authorize a key"
	if nodeTab {
		title = "Authorize a node"
	}
	keyRow := label(fieldKey, "Public key") + m.inputs[fieldKey].View()
	if m.editing != "" {
		title = "Edit " + m.editing
		fp := ""
		if mem, ok := m.room.Member(m.editing); ok {
			fp = mem.Fingerprint()
		}
		keyRow = label(fieldKey, "Key") + t.Muted.Render(truncate(fp, inW))
	}
	lines := []string{t.Bold.Render(title), "", keyRow, label(fieldName, "Name") + m.inputs[fieldName].View()}
	if nodeTab {
		lines = append(lines, label(fieldNote, "Note")+m.noteDisplay(inW))
		box, st := "[ ]", t.Muted
		if m.reach {
			box, st = "[x]", t.Text
		}
		if m.focus == fieldReach {
			st = t.Accent
		}
		lines = append(lines, label(fieldReach, "Access")+st.Render(box+" shared with peer nodes"))
	}
	lines = append(lines, "")
	switch {
	case m.formErr != "":
		lines = append(lines, t.Bad.Render("✗ "+m.formErr))
	case nodeTab:
		lines = append(lines,
			t.Muted.Render("Your keys always reach it. Sharing also lets peer nodes reach it."),
			"",
			t.Muted.Render("Then on that node: ")+t.Accent.UnsetBold().Render(m.connectCmd()))
	default:
		lines = append(lines, t.Muted.Render("Authorizes an ssh device: it opens this TUI and can reach every node."))
	}
	return strings.Join(lines, "\n")
}

// addDeviceView asks which kind of device to authorize. Reaching device
// pairing through `a` keeps the devices footer the same as the nodes footer.

func (m Model) addDeviceView(W int) string {
	t := m.theme
	option := func(i int, key, name, desc string) string {
		mark, st := "  ", t.Text
		if i == m.addChoice {
			mark, st = t.Accent.Render("▸ "), t.Bold
		}
		return mark + st.Render(key+" "+padRight(name, 9)) + t.Muted.Render(desc)
	}
	return strings.Join([]string{
		t.Bold.Render("Add a device"),
		"",
		option(0, "[1]", "ssh key", "opens this TUI and can reach every node"),
		option(1, "[2]", "paired", "the web or mobile app (link or QR)"),
		"",
		t.Muted.Render("Enter selects, esc cancels."),
	}, "\n")
}

// ── confirm / closed / help ────────────────────────────────────────────────

func (m Model) confirmView(W int) string {
	t := m.theme
	yn := t.Key.Render("y") + t.Muted.Render(" confirm   ") + t.Key.Render("any key") + t.Muted.Render(" cancel")
	if m.mode == modeConfirmClose {
		return strings.Join([]string{
			t.Bad.Render("Close room " + m.roomID + "?"),
			"",
			t.Muted.Render("Every key is revoked and every node disconnected."),
			t.Muted.Render("Your key will get a fresh room next time."),
			"",
			yn,
		}, "\n")
	}
	mem, ok := m.selected()
	if !ok {
		return ""
	}
	title, what := "Revoke "+mem.Name+"?", "Its tunnel and access close immediately."
	switch {
	case m.tab == tabNodes && mem.Admin:
		title, what = "Remove node "+mem.Name+"?", "The key keeps ssh access; only its tunnel closes."
	case m.tab == tabDevices && mem.Node:
		title, what = "Remove ssh access from "+mem.Name+"?", "The key stays node "+mem.Name+"."
	}
	if mem.Key == m.selfKey && m.tab == tabDevices {
		what = "This is your own key: you will lose access to this TUI."
	}
	return strings.Join([]string{
		t.Bad.Render(title),
		"",
		t.Muted.Render(what),
		"",
		yn,
	}, "\n")
}

func (m Model) closedView(W int) string {
	t := m.theme
	return t.Bold.Render(m.closed) + "\n\n" + t.Muted.Render("Press any key to exit.")
}

func (m Model) helpView(W int) string {
	t := m.theme
	cmd := func(s string) string { return t.Accent.UnsetBold().Render(s) }
	row := func(label, val string) string { return t.Muted.Render(padRight(label, 18)) + val }
	j := m.jump
	// A rule under the installer, so the one-time setup reads as the preamble.
	// Exactly bodyH lines: clipHeight drops the tail otherwise.
	return strings.Join([]string{
		row("install config", cmd(m.sshCmd+" ssh-config | sh")),
		t.Border.Render(strings.Repeat("─", W)),
		row("log in", cmd("ssh "+j+"+<name>")),
		row("run a command", cmd("ssh "+j+"+<name> '<cmd>'")),
		row("copy files", cmd("scp file "+j+"+<name>:~/")),
		row("connect a node", cmd(m.connectCmd())),
		row("visibility", t.Key.Render("e")+t.Muted.Render("  edit a node, then toggle Access")),
		row("room info", cmd(m.sshCmd+" info")),
		row("pair a device", t.Key.Render("a")+t.Muted.Render("  on the devices tab, choose paired")),
		row("close room", t.Key.Render("x")+t.Muted.Render("  revokes every key")),
		t.Muted.Render("Node traffic is end-to-end encrypted: tunn.sh relays"),
		t.Muted.Render("ciphertext and never sees your terminal or files."),
		row("room", t.Text.Render(m.roomID)),
		row("you", t.Text.Render(m.self)),
	}, "\n")
}

// ── footer ─────────────────────────────────────────────────────────────────
