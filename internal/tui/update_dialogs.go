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
		f = append(f, fieldNote, fieldReach)
	}
	return f
}

func (m Model) openAdd() (tea.Model, tea.Cmd) {
	m.mode, m.formTab, m.editing, m.formErr = modeForm, m.tab, "", ""
	m.reach, m.suggested = true, ""
	for i := range m.inputs {
		m.inputs[i].Reset()
	}
	m.noteIn.Reset()
	return m.setFocus(fieldKey)
}

// openEdit renames a key; in the Nodes tab it also edits the note and
// toggles reachable.

func (m Model) openEdit(mem store.Member) (tea.Model, tea.Cmd) {
	m.mode, m.formTab, m.editing, m.formErr = modeForm, m.tab, mem.Name, ""
	m.reach, m.suggested = mem.Reachable, ""
	for i := range m.inputs {
		m.inputs[i].Reset()
	}
	m.inputs[fieldName].SetValue(mem.Name)
	m.inputs[fieldName].CursorEnd()
	m.noteIn.SetValue(mem.Note)
	m.noteIn.CursorEnd()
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
			if m.saveEdit() {
				m.mode, m.editing = modeNormal, ""
			}
			return m, nil
		}
		// Enter always saves: a form's text fields never use it to
		// advance, and the note/access rows act on space (below).
		return m.submit()
	case " ", "space":
		// Space is the field's own action: edit the note, toggle access.
		if m.focus == fieldNote {
			return m.openNoteDialog()
		}
	}
	if m.focus == fieldReach {
		prev := m.reach
		switch msg.String() {
		case "left", "right", "h", "l", "space", " ", "x", "r":
			m.reach = !m.reach
		case "y":
			m.reach = true
		case "n":
			m.reach = false
		}
		if m.editing != "" && m.reach != prev {
			m.saveEdit()
		}
		return m, nil
	}
	return m.updateInput(msg)
}

// saveEdit persists the current edit-form state (name and visibility) for
// m.editing immediately, keeping m.editing, m.room, and cursor in sync.
// It returns true when there was nothing to save or the save succeeded.
func (m *Model) saveEdit() bool {
	if m.editing == "" {
		return true
	}
	cur, ok := m.room.Member(m.editing)
	if !ok {
		m.mode, m.editing = modeNormal, ""
		return true
	}
	name := strings.TrimSpace(m.inputs[fieldName].Value())
	if name == "" {
		name = cur.Name
	}
	nodeTab := m.formTab == tabNodes
	a := cur.Access
	if nodeTab {
		a.Reachable = m.reach
	}
	if name == cur.Name && a == cur.Access {
		m.formErr = ""
		return true
	}
	mem, err := m.mesh.UpdateMember(m.roomID, cur.Name, name, a)
	if err != nil {
		m.formErr = err.Error()
		return false
	}
	m.formErr = ""
	m.editing = mem.Name
	m.inputs[fieldName].SetValue(mem.Name)
	m.inputs[fieldName].CursorEnd()
	m.refresh()
	for i, r := range m.rows() {
		if r.Name == mem.Name {
			m.cursor = i
		}
	}
	what := "ssh key"
	if nodeTab {
		what = "node"
		if mem.Reachable {
			what = "node, reachable"
		}
	}
	m.setFlash("updated " + mem.Name + " (" + what + ")")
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
			if upd, err := m.mesh.SetNote(m.roomID, m.editing, m.noteIn.Value()); err != nil {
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
	var cmd tea.Cmd
	m.inputs[m.focus], cmd = m.inputs[m.focus].Update(msg)
	m.formErr = ""
	if m.focus == fieldKey && m.editing == "" {
		m.suggestName()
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
		if _, existing, ok, _ := m.mesh.Store.Lookup(key); ok {
			sug = existing.Name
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
		mem  store.Member
		err  error
		verb = "updated"
	)
	if m.editing != "" {
		cur, ok := m.room.Member(m.editing)
		if !ok {
			m.mode = modeNormal
			return m, nil
		}
		if name == "" {
			name = cur.Name
		}
		a := cur.Access
		if nodeTab {
			a.Reachable = m.reach
		}
		mem, err = m.mesh.UpdateMember(m.roomID, cur.Name, name, a)
	} else {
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
		room, existing, ok, lerr := m.mesh.Store.Lookup(norm)
		if lerr != nil {
			m.formErr = store.ErrUnavailable.Error()
			return m, nil
		}
		if ok {
			// The same key may be both a node and an ssh device: grant
			// this tab's side to the existing key.
			switch {
			case room.ID != m.roomID:
				m.formErr = "this key belongs to room " + room.ID + "; close that room (x) to release it"
				return m, nil
			case nodeTab && existing.Node:
				m.formErr = "this key is already node " + existing.Name + " (e to edit)"
				return m, nil
			case !nodeTab && existing.Kind != "":
				m.formErr = "this key already has ssh access: " + existing.Name
				return m, nil
			}
			if name == "" {
				name = existing.Name
			}
			a := existing.Access
			if nodeTab {
				a.Node, a.Reachable = true, m.reach
			} else {
				a.Kind = store.KindSSH
			}
			mem, err = m.mesh.UpdateMember(m.roomID, existing.Name, name, a)
		} else {
			if name == m.suggested {
				name = "" // keep it automatic: the first connect may refine it
			}
			a := store.Access{Kind: store.KindSSH}
			if nodeTab {
				a = store.Access{Node: true, Reachable: m.reach}
			}
			mem, err = m.mesh.AddMember(m.roomID, keyLine, name, a)
			verb = "authorized"
		}
	}
	if err == nil && nodeTab {
		// The note is room metadata; set it on the member that
		// this tab just authorized or edited.
		if upd, nerr := m.mesh.SetNote(m.roomID, mem.Name, m.noteIn.Value()); nerr == nil {
			mem = upd
		} else {
			err = nerr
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
		if r.Name == mem.Name {
			m.cursor = i
		}
	}
	what := "node"
	switch {
	case !nodeTab:
		what = "ssh key"
	case mem.Reachable:
		what = "node, reachable"
	}
	m.setFlash(verb + " " + mem.Name + " (" + what + ")")
	return m, nil
}

// ── confirmations ──────────────────────────────────────────────────────────

// revoke removes this tab's side of the selected key: a key that is also on
// the other side keeps that access.

func (m Model) revoke(mem store.Member) (string, error) {
	switch {
	case m.tab == tabNodes && mem.Kind != "":
		_, err := m.mesh.UpdateMember(m.roomID, mem.Name, mem.Name, store.Access{Kind: mem.Kind})
		return "removed node " + mem.Name + " (keeps ssh access)", err
	case m.tab == tabDevices && mem.Node:
		_, err := m.mesh.UpdateMember(m.roomID, mem.Name, mem.Name, store.Access{Node: true, Reachable: mem.Reachable})
		return "removed ssh access from " + mem.Name + " (still a node)", err
	}
	return "revoked " + mem.Name, m.mesh.RemoveMember(m.roomID, mem.Name)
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
