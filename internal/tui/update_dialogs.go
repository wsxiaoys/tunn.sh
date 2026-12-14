package tui

import (
	"errors"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"

	"tunn.sh/internal/store"
)

func (m Model) fields() []int {
	var f []int
	if m.editing == "" {
		f = append(f, fieldKey)
	}
	f = append(f, fieldName)
	if m.formTab == tabNodes {
		f = append(f, fieldNote, fieldRestricted)
	}
	return f
}

func (m Model) openAdd() (tea.Model, tea.Cmd) {
	m.mode, m.formTab, m.editing, m.formErr = modeForm, m.tab, "", ""
	m.suggested = ""
	for i := range m.inputs {
		m.inputs[i].Reset()
	}
	m.syncInputWidths()
	m.noteIn.Reset()
	m.restricted = false
	return m.setFocus(fieldKey)
}

// openEdit renames a key; in the Nodes tab it also edits the note.

func (m Model) openEdit(e entry) (tea.Model, tea.Cmd) {
	m.mode, m.formTab, m.editing, m.formErr = modeForm, m.tab, e.Name, ""
	m.suggested = ""
	for i := range m.inputs {
		m.inputs[i].Reset()
	}
	m.syncInputWidths()
	m.inputs[fieldName].SetValue(e.Name)
	m.inputs[fieldName].CursorEnd()
	m.noteIn.SetValue(e.Note)
	m.noteIn.CursorEnd()
	m.restricted = e.Restricted
	return m.setFocus(fieldName)
}

func (m Model) setFocus(f int) (Model, tea.Cmd) {
	m.focus = f
	var cmd tea.Cmd
	for i := range m.inputs {
		if i == f {
			cmd = m.inputs[i].Focus()
		} else {
			m.inputs[i].Blur()
		}
	}
	// The note textarea is only focused inside the note dialog.
	m.noteIn.Blur()
	return m, cmd
}

// moveFocus moves through fields() by step, wrapping.

func (m Model) moveFocus(step int) (Model, tea.Cmd) {
	fs := m.fields()
	i := max(slices.Index(fs, m.focus), 0)
	return m.setFocus(fs[(i+step+len(fs))%len(fs)])
}

func (m Model) formKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		if m.editing != "" {
			if m.formErr == "" && !m.saveEdit() {
				return m, nil
			}
			m.editing, m.formErr = "", ""
		}
		m.mode = modeNormal
		return m, nil
	case "tab", "down":
		if m.editing != "" && m.focus == fieldName && !m.saveEdit() {
			return m, nil
		}
		return m.moveFocus(1)
	case "shift+tab", "up":
		if m.editing != "" && m.focus == fieldName && !m.saveEdit() {
			return m, nil
		}
		return m.moveFocus(-1)
	case "ctrl+s", "enter":
		if m.editing != "" {
			return m, nil
		}
		// Enter always saves when adding: a form's text fields never use it to
		// advance, and the note row acts on space (below).
		return m.submit()
	case " ", "space":
		// Space is the field's own action: edit the note, or toggle restricted.
		if m.focus == fieldNote {
			return m.openNoteDialog()
		}
		if m.focus == fieldRestricted {
			m.restricted = !m.restricted
			if m.editing != "" {
				if !m.saveRestricted() {
					m.restricted = !m.restricted
				}
			}
			return m, nil
		}
	}
	return m.updateInput(msg)
}

// saveEdit persists the current edit-form state (name) for m.editing
// immediately, keeping m.editing, m.room, and cursor in sync.
// It returns true when there was nothing to save or the save succeeded.
func (m *Model) saveEdit() bool {
	if m.editing == "" {
		return true
	}
	curName := ""
	if d, ok := m.room.Device(m.editing); ok {
		curName = d.Name
	} else if n, ok := m.room.Node(m.editing); ok {
		curName = n.Name
	} else {
		m.mode, m.editing = modeNormal, ""
		return true
	}
	name := strings.TrimSpace(m.inputs[fieldName].Value())
	if name == "" {
		name = curName
	}
	nodeTab := m.formTab == tabNodes
	if name == curName {
		m.formErr = ""
		return true
	}
	var (
		newName string
		err     error
	)
	if nodeTab {
		var nd store.Node
		nd, err = m.mesh.UpdateNode(m.roomID, curName, name)
		newName = nd.Name
	} else {
		var dev store.Device
		dev, err = m.mesh.RenameDevice(m.roomID, curName, name)
		newName = dev.Name
	}
	if err != nil {
		m.formErr = err.Error()
		return false
	}
	m.formErr = ""
	m.editing = newName
	m.inputs[fieldName].SetValue(newName)
	m.inputs[fieldName].CursorEnd()
	m.refresh()
	for i, r := range m.rows() {
		if r.Name == newName {
			m.cursor = i
		}
	}
	what := "ssh key"
	if nodeTab {
		what = "node"
	}
	m.setFlash("updated " + newName + " (" + what + ")")
	return true
}

// saveRestricted persists the restricted toggle immediately while editing an
// existing node.
func (m *Model) saveRestricted() bool {
	if m.editing == "" || m.formTab != tabNodes {
		return true
	}
	upd, err := m.mesh.SetNodeRestricted(m.roomID, m.editing, m.restricted)
	if err != nil {
		m.formErr = err.Error()
		return false
	}
	m.restricted = upd.Restricted
	m.formErr = ""
	m.refresh()
	if upd.Restricted {
		m.setFlash("updated " + m.editing + " (restricted)")
	} else {
		m.setFlash("updated " + m.editing + " (full access)")
	}
	return true
}

// openNoteDialog opens the full-width note editor over the form. The note
// value is kept so esc can discard it and the field keeps its place in the
// form.

func (m Model) openNoteDialog() (tea.Model, tea.Cmd) {
	m.mode = modeNote
	m.noteBack = m.noteIn.Value()
	return m, m.noteIn.Focus()
}

// noteKey handles the note dialog: enter saves the note immediately when
// editing an existing node (or keeps it for a new node until the form is
// submitted), esc discards it, and every other key goes to the textarea.

func (m Model) noteKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.noteIn.SetValue(m.noteBack)
		m.noteIn.CursorEnd()
		m.mode = modeForm
		m.noteIn.Blur()
		return m, nil
	case "enter":
		if m.editing != "" {
			if upd, err := m.mesh.SetNodeNote(m.roomID, m.editing, m.noteIn.Value()); err != nil {
				m.formErr = err.Error()
			} else {
				m.noteIn.SetValue(upd.Note)
				m.noteIn.CursorEnd()
				m.formErr = ""
				m.refresh()
				m.setFlash("updated " + m.editing + " note")
			}
		}
		m.mode = modeForm
		m.noteIn.Blur()
		return m, nil
	}
	m.noteIn.SetWidth(m.noteWidth())
	var cmd tea.Cmd
	m.noteIn, cmd = m.noteIn.Update(msg)
	return m, cmd
}

// noteWidth is the wrapping width of the note dialog editor.

func (m Model) noteWidth() int { return max(m.frameW()-2, 10) }

// formInputWidth is the viewport width of a single-line form textinput.
// bubbles/v2/textinput's View() renders Width()+1 columns (1 column for the
// cursor at end-of-line), so subtracting 1 keeps label + input within frameW().

func (m Model) formInputWidth() int { return max(m.frameW()-formLabelW-1, 10) }

// syncInputWidths keeps every form textinput's width aligned with frameW() and
// forces bubbles/v2/textinput to recompute its horizontal scroll window when
// the width changes.

func (m *Model) syncInputWidths() {
	w := m.formInputWidth()
	for i := range m.inputs {
		if m.inputs[i].Width() == w {
			continue
		}
		pos := m.inputs[i].Position()
		val := m.inputs[i].Value()
		m.inputs[i].SetWidth(w)
		if val != "" {
			m.inputs[i].Reset()
			m.inputs[i].SetValue(val)
		}
		m.inputs[i].SetCursor(pos)
	}
}

func (m Model) updateInput(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.mode == modeNote {
		m.noteIn.SetWidth(m.noteWidth())
		var cmd tea.Cmd
		m.noteIn, cmd = m.noteIn.Update(msg)
		return m, cmd
	}
	if m.focus != fieldKey && m.focus != fieldName {
		return m, nil
	}
	m.syncInputWidths()
	prev := m.inputs[m.focus].Value()
	var cmd tea.Cmd
	m.inputs[m.focus], cmd = m.inputs[m.focus].Update(msg)
	if m.inputs[m.focus].Value() != prev {
		m.formErr = ""
		if m.focus == fieldKey && m.editing == "" {
			m.suggestName()
		}
	}
	return m, cmd
}

// suggestName pre-fills the name from the pasted key (§1.4) unless the
// user has typed one.

func (m *Model) suggestName() {
	cur := m.inputs[fieldName].Value()
	if cur != "" && cur != m.suggested {
		return
	}
	line := strings.TrimSpace(m.inputs[fieldKey].Value())
	sug := ""
	if key, err := store.NormalizeKey(line); err == nil {
		if res, ok, _ := m.mesh.Store.Lookup(key); ok {
			sug = res.Name()
		} else {
			base := store.DeriveName(store.KeyComment(line), key, m.formTab == tabNodes)
			sug = store.UniqueName(m.room, base, "")
		}
	}
	m.suggested = sug
	m.inputs[fieldName].SetValue(sug)
	m.inputs[fieldName].CursorEnd()
}

func (m Model) submit() (tea.Model, tea.Cmd) {
	name := strings.TrimSpace(m.inputs[fieldName].Value())
	nodeTab := m.formTab == tabNodes

	var (
		savedName string
		err       error
		verb      = "updated"
	)
	keyLine := strings.TrimSpace(m.inputs[fieldKey].Value())
	if keyLine == "" {
		m.formErr = "paste the node's public key (e.g. ~/.ssh/id_ed25519.pub)"
		return m.setFocus(fieldKey)
	}
	norm, kerr := store.NormalizeKey(keyLine)
	if kerr != nil {
		m.formErr = kerr.Error()
		return m, nil
	}
	res, ok, lerr := m.mesh.Store.Lookup(norm)
	if lerr != nil {
		m.formErr = store.ErrUnavailable.Error()
		return m, nil
	}
	if ok {
		// The same key may be both a node and an ssh device: grant
		// this tab's side to the existing key.
		switch {
		case res.Room.ID != m.roomID:
			m.formErr = "this key belongs to room " + res.Room.ID + "; close that room (x) to release it"
			return m, nil
		case nodeTab && res.IsNode():
			m.formErr = "this key is already node " + res.Name() + " (e to edit)"
			return m, nil
		case !nodeTab && res.IsDevice():
			m.formErr = "this key already has ssh access: " + res.Name()
			return m, nil
		}
		if name == "" {
			name = res.Name()
		}
		if nodeTab {
			var nd store.Node
			nd, err = m.mesh.AddNode(m.roomID, keyLine, name)
			if err == nil && name != res.Name() {
				nd, err = m.mesh.UpdateNode(m.roomID, nd.Name, name)
			}
			savedName = nd.Name
		} else {
			var dev store.Device
			dev, err = m.mesh.AddDevice(m.roomID, keyLine, name, store.KindSSH)
			if err == nil && name != res.Name() {
				dev, err = m.mesh.RenameDevice(m.roomID, dev.Name, name)
			}
			savedName = dev.Name
		}
	} else {
		if name == m.suggested {
			name = "" // keep it automatic: the first connect may refine it
		}
		if nodeTab {
			var nd store.Node
			nd, err = m.mesh.AddNode(m.roomID, keyLine, name)
			savedName = nd.Name
		} else {
			var dev store.Device
			dev, err = m.mesh.AddDevice(m.roomID, keyLine, name, store.KindSSH)
			savedName = dev.Name
		}
		verb = "authorized"
	}
	if err == nil && nodeTab {
		// The note is room metadata; set it on the node that
		// this tab just authorized or edited.
		if _, nerr := m.mesh.SetNodeNote(m.roomID, savedName, m.noteIn.Value()); nerr != nil {
			err = nerr
		}
		if err == nil {
			if _, rerr := m.mesh.SetNodeRestricted(m.roomID, savedName, m.restricted); rerr != nil {
				err = rerr
			}
		}
	}
	if err != nil {
		m.formErr = err.Error()
		return m, nil
	}
	m.mode, m.editing = modeNormal, ""
	m.tab = m.formTab
	m.refresh()
	for i, r := range m.rows() {
		if r.Name == savedName {
			m.cursor = i
		}
	}
	what := "node"
	if !nodeTab {
		what = "ssh key"
	}
	m.setFlash(verb + " " + savedName + " (" + what + ")")
	return m, nil
}

// ── confirmations ──────────────────────────────────────────────────────────

// revoke removes this tab's side of the selected key: a key that is also on
// the other side keeps that access.

func (m Model) revoke(e entry) (string, error) {
	switch {
	case m.tab == tabNodes && e.Kind != "":
		return "removed node " + e.Name + " (keeps ssh access)", m.mesh.RemoveNode(m.roomID, e.Name)
	case m.tab == tabDevices && e.Node:
		return "removed ssh access from " + e.Name + " (still a node)", m.mesh.RemoveDevice(m.roomID, e.Name)
	case m.tab == tabNodes:
		return "revoked " + e.Name, m.mesh.RemoveNode(m.roomID, e.Name)
	default:
		return "revoked " + e.Name, m.mesh.RemoveDevice(m.roomID, e.Name)
	}
}

func (m Model) confirmKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	if msg.String() != "y" && msg.String() != "Y" {
		m.mode = modeNormal
		return m, nil
	}
	if m.mode == modeConfirmClose {
		if err := m.mesh.CloseRoom(m.roomID); err != nil {
			m.mode = modeNormal
			m.setFlash("error: " + err.Error())
			return m, nil
		}
		m.mode, m.closed = modeClosed, "Room "+m.roomID+" closed. All keys were revoked."
		return m, nil
	}
	m.mode = modeNormal
	mem, ok := m.selected()
	if !ok {
		return m, nil
	}
	note, err := m.revoke(mem)
	if err != nil {
		if errors.Is(err, store.ErrLastDevice) {
			m.setFlash("error: cannot remove the room's last device key; close the room (x) to release every key")
			return m, nil
		}
		m.setFlash("error: " + err.Error())
		return m, nil
	}
	m.refresh()
	if m.mode != modeClosed {
		m.setFlash(note)
	}
	return m, nil
}

// ── intro animation ────────────────────────────────────────────────────────
