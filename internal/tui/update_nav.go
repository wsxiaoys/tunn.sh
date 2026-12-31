package tui

import (
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/key"
	tea "charm.land/bubbletea/v2"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/store"
)

// entry is one selectable row: a node (Node true) and/or a device (Kind != "").
type entry struct {
	Name, Key, Note, Kind string
	Node                  bool
	Restricted            bool
	Wakeable              bool
	Added                 time.Time
}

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

func lookup(r store.Room, key string) (entry, bool) {
	d, hasDev := r.DeviceByKey(key)
	n, hasNode := r.NodeByKey(key)
	if !hasDev && !hasNode {
		return entry{}, false
	}
	var e entry
	if hasDev {
		e = entry{Name: d.Name, Key: d.Key, Kind: d.Label(), Added: d.Added}
	}
	if hasNode {
		if !hasDev {
			e.Name, e.Key, e.Added = n.Name, n.Key, n.Added
		}
		e.Node, e.Restricted = true, n.Restricted
	}
	return e, true
}

func (m Model) nodeNote(key string) string {
	if n, ok := m.online[key]; ok {
		return n.Note
	}
	return m.notes[key]
}

// nodes lists the room's nodes by name.

func (m Model) nodes() []entry {
	out := make([]entry, 0, len(m.room.Nodes))
	for _, n := range m.room.Nodes {
		e := entry{
			Name:       n.Name,
			Key:        n.Key,
			Note:       m.nodeNote(n.Key),
			Node:       true,
			Restricted: n.Restricted,
			Wakeable:   m.wakeable != nil && m.wakeable(n),
			Added:      n.Added,
		}
		if d, ok := m.room.DeviceByKey(n.Key); ok {
			e.Kind = d.Label()
		}
		out = append(out, e)
	}
	return out
}

// devices lists the room's devices (yours first).

func (m Model) devices() []entry {
	out := make([]entry, 0, len(m.room.Devices))
	for _, d := range m.room.Devices {
		e := entry{Name: d.Name, Key: d.Key, Kind: d.Label(), Added: d.Added}
		if n, ok := m.room.NodeByKey(d.Key); ok {
			e.Node, e.Note, e.Restricted = true, m.nodeNote(n.Key), n.Restricted
			e.Wakeable = m.wakeable != nil && m.wakeable(n)
		}
		out = append(out, e)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if a, b := out[i].Key == m.selfKey, out[j].Key == m.selfKey; a != b {
			return a
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// rowCount is the length of the current tab's list.

func (m Model) rowCount() int { return len(m.rows()) }

// rows is the entry list of the current tab, narrowed by the active "/"
// filter (the full list when the filter is empty).

func (m Model) rows() []entry {
	var all []entry
	switch m.tab {
	case tabNodes:
		all = m.nodes()
	case tabDevices:
		all = m.devices()
	}
	if m.query == "" {
		return all
	}
	out := make([]entry, 0, len(all))
	for _, e := range all {
		if m.matches(e) {
			out = append(out, e)
		}
	}
	return out
}

// matches reports whether e passes the "/" filter: its name or note, plus
// the OS on an online node, or the device type on the devices tab.

func (m Model) matches(e entry) bool {
	q := strings.ToLower(m.query)
	if strings.Contains(strings.ToLower(e.Name), q) || strings.Contains(strings.ToLower(e.Note), q) {
		return true
	}
	switch m.tab {
	case tabNodes:
		if n, on := m.onlineNode(e); on {
			return strings.Contains(strings.ToLower(n.Platform), q)
		}
	case tabDevices:
		return strings.Contains(e.Kind, q)
	}
	return false
}

func (m Model) selected() (entry, bool) {
	rows := m.rows()
	if len(rows) == 0 {
		return entry{}, false
	}
	return rows[min(m.cursor, len(rows)-1)], true
}

// jumpCmd is the E2EE command reaching a node, or "" for non-nodes.

func (m Model) jumpCmd(e entry) string {
	if !e.Node {
		return ""
	}
	return mesh.JumpCmd(e.Name)
}

// online reports a node's live tunnel, if any.

func (m Model) onlineNode(e entry) (mesh.NodeInfo, bool) {
	n, ok := m.online[e.Key]
	return n, ok
}

// sleepingNode reports whether e is a wakeable node that is not currently online.

func (m Model) sleepingNode(e entry) bool {
	if !e.Wakeable {
		return false
	}
	_, on := m.onlineNode(e)
	return !on
}

func (m Model) connectCmd() string { return m.sshCmd + " connect | sh" }

// Init implements tea.Model.

func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.mode {
	case modeClosed:
		m.cancelLink()
		return m, tea.Quit
	case modeForm:
		return m.formKey(msg)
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
			m.cancelLink()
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
		m.cancelLink()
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
		if m.tab == tabDevices {
			if m.browser {
				return m.openAddDevice()
			}
			return m.openAdd()
		}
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
			_, on := m.onlineNode(mem)
			if on || m.sleepingNode(mem) {
				cmd = m.jumpCmd(mem)
			}
		}
	case tabDevices:
		cmd = m.sshCmd
	}
	m.setFlash("copied: " + cmd)
	return m, tea.SetClipboard(cmd)
}
