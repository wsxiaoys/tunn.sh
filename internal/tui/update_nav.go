package tui

import (
	"sort"
	"strings"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

func (m *Model) moveCursor(d int) {
	m.cursor = min(max(m.cursor+d, 0), max(m.rowCount()-1, 0))
}

// clampCursor keeps the selection inside the current (possibly filtered) list.

func (m *Model) clampCursor() {
	m.cursor = min(max(m.cursor, 0), max(m.rowCount()-1, 0))
}

// clearFilter drops the active "/" filter and its input.

func (m *Model) clearFilter() {
	m.query = ""
	m.filterIn.Reset()
}

func memberByKey(r store.Room, key string) (store.Member, bool) {
	for _, mem := range r.Members {
		if mem.Key == key {
			return mem, true
		}
	}
	return store.Member{}, false
}

// nodes lists the room's nodes by name.

func (m Model) nodes() []store.Member { return m.room.Nodes() }

// devices lists what may use this room: ssh keys (yours first), then paired
// browsers.

func (m Model) devices() []store.Member {
	var out []store.Member
	for _, mem := range m.room.Members {
		if mem.Admin {
			out = append(out, mem)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := out[i].Key == m.selfKey, out[j].Key == m.selfKey; a != b {
			return a
		}
		return out[i].Name < out[j].Name
	})
	return append(out, m.room.Devices()...)
}

// rowCount is the length of the current tab's list.

func (m Model) rowCount() int { return len(m.rows()) }

// rows is the member list of the current tab, narrowed by the active "/"
// filter (the full list when the filter is empty).

func (m Model) rows() []store.Member {
	var all []store.Member
	switch m.tab {
	case tabNodes:
		all = m.nodes()
	case tabDevices:
		all = m.devices()
	}
	if m.query == "" {
		return all
	}
	out := make([]store.Member, 0, len(all))
	for _, mem := range all {
		if m.matches(mem) {
			out = append(out, mem)
		}
	}
	return out
}

// matches reports whether mem passes the "/" filter: its name or note, plus
// the OS on an online node, or the device type on the devices tab.

func (m Model) matches(mem store.Member) bool {
	q := strings.ToLower(m.query)
	if strings.Contains(strings.ToLower(mem.Name), q) || strings.Contains(strings.ToLower(mem.Note), q) {
		return true
	}
	switch m.tab {
	case tabNodes:
		if n, on := m.onlineNode(mem); on {
			return strings.Contains(strings.ToLower(n.Platform), q)
		}
	case tabDevices:
		typ := "ssh"
		if mem.Device {
			typ = "browser"
		}
		return strings.Contains(typ, q)
	}
	return false
}

func (m Model) selected() (store.Member, bool) {
	rows := m.rows()
	if len(rows) == 0 {
		return store.Member{}, false
	}
	return rows[min(m.cursor, len(rows)-1)], true
}

// jumpCmd is the E2EE command reaching a node, or "" for non-nodes.

func (m Model) jumpCmd(mem store.Member) string {
	if !mem.Node {
		return ""
	}
	return mesh.JumpCmd(m.jump, mem.Name)
}

// online reports a node's live tunnel, if any.

func (m Model) onlineNode(mem store.Member) (mesh.NodeInfo, bool) {
	n, ok := m.online[mem.Key]
	return n, ok
}

func (m Model) connectCmd() string { return m.sshCmd + " connect | sh" }

// Init implements tea.Model.

func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.mode {
	case modeClosed:
		return m, tea.Quit
	case modeForm:
		return m.formKey(msg)
	case modeNote:
		return m.noteKey(msg)
	case modeConfirmRevoke, modeConfirmClose:
		return m.confirmKey(msg)
	case modePair:
		return m.pairKey(msg)
	case modeAddDevice:
		return m.addDeviceKey(msg)
	case modeFilter:
		return m.filterKey(msg)
	case modeHelp:
		if key.Matches(msg, m.keys.Quit) {
			return m, tea.Quit
		}
		m.mode = modeNormal
		return m, nil
	}

	k := m.keys
	switch {
	case msg.String() == "esc" && m.query != "":
		// A settled filter is cleared without leaving the list.
		m.clearFilter()
		m.clampCursor()
		return m, nil
	case key.Matches(msg, k.Quit):
		return m, tea.Quit
	case key.Matches(msg, k.Help):
		m.mode = modeHelp
	case key.Matches(msg, k.Filter):
		return m.openFilter()
	case key.Matches(msg, k.Tab):
		step := tab(1)
		if msg.String() == "shift+tab" {
			step = numTabs - 1
		}
		m.setTab((m.tab + step) % numTabs)
	case key.Matches(msg, k.One):
		m.setTab(tabNodes)
	case key.Matches(msg, k.Two):
		m.setTab(tabDevices)
	case key.Matches(msg, k.Up):
		m.moveCursor(-1)
	case key.Matches(msg, k.Down):
		m.moveCursor(1)
	case key.Matches(msg, k.PageUp):
		m.moveCursor(-m.scrollStep())
	case key.Matches(msg, k.PageDown):
		m.moveCursor(m.scrollStep())
	case key.Matches(msg, k.Top):
		m.cursor = 0
	case key.Matches(msg, k.Bottom):
		m.cursor = max(m.rowCount()-1, 0)
	case key.Matches(msg, k.Copy):
		return m.copyCmd()
	case key.Matches(msg, k.Add):
		if m.tab == tabDevices && m.browser {
			return m.openAddDevice()
		}
		return m.openAdd()
	case key.Matches(msg, k.Invite):
		if m.tab == tabNodes && m.pairReg != nil {
			return m.openInvite()
		}
	case key.Matches(msg, k.Edit):
		if mem, ok := m.selected(); ok {
			return m.openEdit(mem)
		}
	case key.Matches(msg, k.Revoke):
		if _, ok := m.selected(); ok {
			m.mode = modeConfirmRevoke
		}
	case key.Matches(msg, k.Close):
		m.mode = modeConfirmClose
	}
	return m, nil
}

func (m *Model) setTab(t tab) {
	if t != m.tab {
		m.tab, m.cursor = t, 0
		m.clearFilter()
	}
}

// openFilter enters the "/" filter input, seeding it with the active query.

func (m Model) openFilter() (tea.Model, tea.Cmd) {
	m.mode = modeFilter
	m.filterIn.SetValue(m.query)
	m.filterIn.CursorEnd()
	m.clampCursor()
	return m, m.filterIn.Focus()
}

// filterKey drives the "/" filter input: esc clears the filter and leaves,
// enter keeps the query and returns to the list, and every other key narrows
// the list live.

func (m Model) filterKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		m.filterIn.Blur()
		m.clearFilter()
		m.clampCursor()
		return m, nil
	case "enter":
		m.mode = modeNormal
		m.filterIn.Blur()
		return m, nil
	case "up", "ctrl+p":
		// Arrows step the selection through the filtered list without
		// leaving the filter, so the detail pane follows live.
		m.moveCursor(-1)
		return m, nil
	case "down", "ctrl+n":
		m.moveCursor(1)
		return m, nil
	}
	return m.updateFilter(msg)
}

// updateFilter feeds a message to the filter input and mirrors its value into
// the live query, keeping the cursor inside the narrowed list.

func (m Model) updateFilter(msg tea.Msg) (tea.Model, tea.Cmd) {
	m.filterIn.SetWidth(max(m.frameW()-2, 4))
	var cmd tea.Cmd
	m.filterIn, cmd = m.filterIn.Update(msg)
	m.query = m.filterIn.Value()
	m.clampCursor()
	return m, cmd
}

// copyCmd copies the most useful command for the current view via OSC 52.

func (m Model) copyCmd() (tea.Model, tea.Cmd) {
	var cmd string
	switch m.tab {
	case tabNodes:
		cmd = m.connectCmd()
		if mem, ok := m.selected(); ok {
			if _, on := m.onlineNode(mem); on {
				cmd = m.jumpCmd(mem)
			}
		}
	case tabDevices:
		cmd = m.sshCmd
	}
	m.setFlash("copied: " + cmd)
	return m, tea.SetClipboard(cmd)
}
