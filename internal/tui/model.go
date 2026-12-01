// Package tui is the Wish TUI: the room control plane.
//
// It never carries node traffic. Tabs:
//
//   - [1] nodes:  the machines that connect with `connect | sh` — with each
//     one's reachable switch and end-to-end encrypted `ssh tunn.sh+<name>`
//     command (copied via OSC 52).
//   - [2] devices:  what may use this room — ssh keys (which open this TUI
//     and reach every node) and paired browsers, added with `p`.
//     A device's type is `ssh` or `browser`.
//
// Being a node and having ssh access are independent; one key may appear in
// both tabs (your laptop as a node and as an ssh key). Each tab only changes
// its own side.
package tui

import (
	"image/color"
	"slices"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textarea"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

type tickMsg time.Time

type tab int

const (
	tabNodes tab = iota
	tabDevices
	numTabs
)

var tabNames = [numTabs]string{"[1] nodes", "[2] devices"}

type mode int

const (
	modeNormal mode = iota
	modeHelp
	modeForm
	modeNote // dialog: edit a node's note in a full-width wrapping editor
	modeConfirmRevoke
	modeConfirmClose
	modeClosed
	modePair      // dialog: pair a browser or invite a machine (approve)
	modeAddDevice // dialog: choose ssh key or browser to add
	modeFilter    // "/" live filter: type to narrow the list, enter keeps it
)

// Form fields.
const (
	fieldKey = iota
	fieldName
	fieldNote
	fieldReach
)

type keyMap struct {
	Tab, One, Two, Up, Down, PageUp, PageDown, Top, Bottom, Copy, Add, Invite, Edit, Revoke,
	Close, Help, Filter, Back, Quit key.Binding
}

func defaultKeys() keyMap {
	return keyMap{
		Tab:      key.NewBinding(key.WithKeys("tab", "shift+tab"), key.WithHelp("tab", "switch")),
		One:      key.NewBinding(key.WithKeys("1"), key.WithHelp("1", "nodes")),
		Two:      key.NewBinding(key.WithKeys("2"), key.WithHelp("2", "devices")),
		Up:       key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑/k", "up")),
		Down:     key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↓/j", "down")),
		PageUp:   key.NewBinding(key.WithKeys("pgup", "ctrl+b"), key.WithHelp("pgup", "page up")),
		PageDown: key.NewBinding(key.WithKeys("pgdown", "ctrl+f"), key.WithHelp("pgdn", "page down")),
		Top:      key.NewBinding(key.WithKeys("home", "g"), key.WithHelp("g", "first")),
		Bottom:   key.NewBinding(key.WithKeys("end", "G"), key.WithHelp("G", "last")),
		Copy:     key.NewBinding(key.WithKeys("space", " "), key.WithHelp("space", "copy")),
		Add:      key.NewBinding(key.WithKeys("a", "+"), key.WithHelp("a", "add")),
		Invite:   key.NewBinding(key.WithKeys("i"), key.WithHelp("i", "invite")),
		Edit:     key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit")),
		Revoke:   key.NewBinding(key.WithKeys("d", "delete", "backspace"), key.WithHelp("d", "revoke")),
		Close:    key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "close room")),
		Help:     key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "help")),
		Filter:   key.NewBinding(key.WithKeys("/"), key.WithHelp("/", "filter")),
		Back:     key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		Quit:     key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
	}
}

// Model is the TUI for one room.
type Model struct {
	mesh    *mesh.Mesh
	roomID  string
	self    string // the user's member name (follows renames)
	selfKey string // the user's key: identity in this TUI
	jump    string // relay host, e.g. "tunn.sh"
	sshCmd  string // e.g. "ssh tunn.sh"

	theme Theme
	dark  bool
	bg    color.Color
	keys  keyMap
	help  help.Model

	phase phase
	frame int
	w, h  int
	now   time.Time

	tab       tab
	cursor    int // selected row of the current tab
	mode      mode
	addChoice int    // devices add dialog: 0 ssh key, 1 browser
	closed    string // reason shown in modeClosed

	// "/" live filter: query is the applied substring; filterIn is the input
	// while modeFilter is typing into it (its value is mirrored into query
	// live). Both are cleared on a tab switch.
	query    string
	filterIn textinput.Model

	// Form (add or edit a key) for the tab it was opened in.
	formTab   tab
	editing   string             // member being edited ("" = adding a key)
	inputs    [2]textinput.Model // public key, name
	noteIn    textarea.Model     // note: wraps so a long note stays readable
	noteBack  string             // note value held while the note dialog is open
	focus     int                // fieldKey / fieldName / fieldNote / fieldReach
	reach     bool               // reachable checkbox
	suggested string             // derived name pre-filled from the key comment
	formErr   string

	flash   string
	flashAt time.Time

	// The pairing/invite registry (WithPairing) and whether browser pairing
	// is available (WithBrowser: the web relay, --web-addr). Node invites
	// never need the relay.
	pairReg  *pair.Registry
	pairLink func(secret string) string
	browser  bool
	link     *pair.Link // the open dialog's link

	room   store.Room
	online map[string]mesh.NodeInfo
	gen    uint64
}

// New builds a Model for `self` (the ssh key running the TUI) in room roomID.
func New(m *mesh.Mesh, roomID, self, jump, sshCmd string) Model {
	md := Model{
		mesh: m, roomID: roomID, self: self, jump: jump, sshCmd: sshCmd,
		keys: defaultKeys(), help: help.New(), now: time.Now(),
	}
	for i := range md.inputs {
		md.inputs[i] = textinput.New()
		md.inputs[i].Prompt = ""
	}
	md.inputs[fieldKey].Placeholder = "ssh-ed25519 AAAA… user@host"
	md.inputs[fieldName].Placeholder = "derived from the key comment or hostname"
	md.inputs[fieldName].CharLimit = store.MaxName
	md.noteIn = textarea.New()
	md.noteIn.Prompt = ""
	md.noteIn.ShowLineNumbers = false
	md.noteIn.Placeholder = "what it is for, e.g. gpu: training"
	md.noteIn.CharLimit = store.MaxNote
	md.noteIn.DynamicHeight = true
	md.noteIn.MinHeight = 1
	md.noteIn.MaxHeight = 8
	md.filterIn = textinput.New()
	md.filterIn.Prompt = "/"
	md.filterIn.Placeholder = "name, note, os"
	md.setTheme(true)
	md.refresh()
	return md
}

func (m *Model) setTheme(isDark bool) {
	m.dark = isDark
	m.bg = lipgloss.Color("#1C1C1C")
	if !isDark {
		m.bg = lipgloss.Color("#FFFFFF")
	}
	m.theme = NewTheme(isDark)
	th := m.theme
	m.help.Styles.ShortKey = th.Key
	m.help.Styles.ShortDesc = th.Muted
	m.help.Styles.ShortSeparator = th.Subtle
	m.help.Styles.Ellipsis = th.Subtle
	m.help.ShortSeparator = "   "
	for i := range m.inputs {
		s := m.inputs[i].Styles()
		s.Focused.Text = th.Text
		s.Blurred.Text = th.Muted
		s.Focused.Placeholder = th.Subtle
		s.Blurred.Placeholder = th.Subtle
		m.inputs[i].SetStyles(s)
	}
	fs := m.filterIn.Styles()
	fs.Focused.Text = th.Text
	fs.Blurred.Text = th.Muted
	fs.Focused.Placeholder = th.Subtle
	fs.Blurred.Placeholder = th.Subtle
	fs.Focused.Prompt = th.Muted
	fs.Blurred.Prompt = th.Subtle
	m.filterIn.SetStyles(fs)
	// The note is a wrapping textarea; strip the default cursor-line
	// background so it reads as the rest of the form (plain text, with a
	// blinking block cursor) and stays calm on light and dark terminals.
	note := func(fg lipgloss.Style) textarea.StyleState {
		return textarea.StyleState{
			Base:        lipgloss.NewStyle(),
			Text:        fg,
			CursorLine:  lipgloss.NewStyle(),
			EndOfBuffer: lipgloss.NewStyle(),
			Placeholder: th.Subtle,
			Selection:   lipgloss.NewStyle().Reverse(true),
		}
	}
	m.noteIn.SetStyles(textarea.Styles{Focused: note(th.Text), Blurred: note(th.Muted)})
}

// refresh re-reads the room and online nodes.
//
// A room it cannot read (the store is down) is no answer: the last view
// stays, its nodes read offline, and an error says why.
func (m *Model) refresh() {
	m.gen = m.mesh.Generation()
	room, ok, err := m.mesh.Store.Room(m.roomID)
	if err != nil {
		m.online = map[string]mesh.NodeInfo{}
		m.setFlash("error: " + store.ErrUnavailable.Error())
		return
	}
	if m.selfKey == "" {
		if mem, found := room.Member(m.self); found {
			m.selfKey = mem.Key
		}
	}
	if !ok {
		m.mode, m.closed = modeClosed, "This room was closed."
		return
	}
	me, ok := memberByKey(room, m.selfKey)
	if !ok {
		m.mode, m.closed = modeClosed, "Your key was revoked from this room."
		return
	}
	if !me.Admin {
		m.mode, m.closed = modeClosed, "Your key no longer has access to this room."
		return
	}
	m.self = me.Name
	m.room = room
	m.online = map[string]mesh.NodeInfo{}
	for _, n := range m.mesh.Online(m.roomID) {
		m.online[n.Key] = n
	}
	if n := m.rowCount(); m.cursor >= n {
		m.cursor = max(n-1, 0)
	}
}

// moveCursor moves the selection by d rows, clamped to the list.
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
func (m Model) Init() tea.Cmd {
	cmds := []tea.Cmd{tick(), tea.RequestBackgroundColor}
	if m.phase != phaseMain {
		cmds = append(cmds, animTick())
	}
	return tea.Batch(cmds...)
}

// Update implements tea.Model.
func (m Model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.w, m.h = msg.Width, msg.Height
		return m, nil
	case tea.BackgroundColorMsg:
		m.setTheme(msg.IsDark())
		if msg.Color != nil {
			m.bg = msg.Color
		}
		return m, nil
	case tickMsg:
		m.now = time.Time(msg)
		if m.mode != modeClosed {
			m.refresh()
		}
		if m.flash != "" && m.now.Sub(m.flashAt) > 4*time.Second {
			m.flash = ""
		}
		return m, tick()
	case animMsg:
		if m.phase == phaseMain {
			return m, nil
		}
		return m.advance()
	case tea.MouseWheelMsg:
		// Wheel up/down scrolls the list; the pane only moves the selection,
		// so the detail block stays put.
		if m.phase != phaseMain || m.mode != modeNormal {
			return m, nil
		}
		switch msg.Mouse().Button {
		case tea.MouseWheelUp:
			m.moveCursor(-m.scrollStep())
		case tea.MouseWheelDown:
			m.moveCursor(m.scrollStep())
		}
		return m, nil
	case tea.PasteMsg:
		if m.mode == modeForm || m.mode == modeNote {
			return m.updateInput(msg)
		}
		if m.mode == modeFilter {
			return m.updateFilter(msg)
		}
		return m, nil
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			if m.link != nil {
				m.link.Cancel()
			}
			return m, tea.Quit
		}
		if m.phase != phaseMain {
			if key.Matches(msg, m.keys.Quit) {
				return m, tea.Quit
			}
			return m.skip(), nil
		}
		return m.handleKey(msg)
	}
	if m.mode == modeForm {
		return m.updateInput(msg)
	}
	return m, nil
}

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

func (m *Model) setFlash(s string) {
	m.flash, m.flashAt = s, m.now
	if m.flashAt.IsZero() {
		m.flashAt = time.Now()
	}
}

// ── add / edit form ────────────────────────────────────────────────────────

// fields are the form's focusable fields, in order.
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
		m.mode = modeNormal
		return m, nil
	case "tab", "down":
		return m.moveFocus(1)
	case "shift+tab", "up":
		return m.moveFocus(-1)
	case "ctrl+s", "enter":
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
		switch msg.String() {
		case "left", "right", "h", "l", "space", " ", "x", "r":
			m.reach = !m.reach
		case "y":
			m.reach = true
		case "n":
			m.reach = false
		}
		return m, nil
	}
	return m.updateInput(msg)
}

// openNoteDialog opens the full-width note editor over the form. The note
// value is kept so esc can discard it and the field keeps its place in the
// form.
func (m Model) openNoteDialog() (tea.Model, tea.Cmd) {
	m.mode = modeNote
	m.noteBack = m.noteIn.Value()
	return m, m.noteIn.Focus()
}

// noteKey handles the note dialog: enter keeps the edit, esc discards it, and
// every other key goes to the textarea.
func (m Model) noteKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.noteIn.SetValue(m.noteBack)
		m.noteIn.CursorEnd()
		m.mode = modeForm
		m.noteIn.Blur()
		return m, nil
	case "enter":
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
				m.formErr = "this key already belongs to another room"
				return m, nil
			case nodeTab && existing.Node:
				m.formErr = "this key is already node " + existing.Name + " (e to edit)"
				return m, nil
			case !nodeTab && existing.Admin:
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
				a.Admin = true
			}
			mem, err = m.mesh.UpdateMember(m.roomID, existing.Name, name, a)
		} else {
			if name == m.suggested {
				name = "" // keep it automatic: the first connect may refine it
			}
			a := store.Access{Admin: true}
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
	case m.tab == tabNodes && mem.Admin:
		_, err := m.mesh.UpdateMember(m.roomID, mem.Name, mem.Name, store.Access{Admin: true})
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

func (m Model) advance() (Model, tea.Cmd) {
	m.frame++
	switch {
	case m.phase == phaseSplash && m.frame >= holdEnd:
		m.phase, m.frame = phaseTransition, 0
	case m.phase == phaseTransition && m.frame >= transitionFrames:
		m.phase, m.frame = phaseMain, 0
		return m, nil
	}
	return m, animTick()
}

func (m Model) skip() Model {
	if m.phase == phaseSplash {
		m.phase, m.frame = phaseTransition, 0
	} else {
		m.phase, m.frame = phaseMain, 0
	}
	return m
}

func tick() tea.Cmd {
	return tea.Tick(time.Second, func(t time.Time) tea.Msg { return tickMsg(t) })
}
