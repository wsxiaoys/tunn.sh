// Package tui is the Wish admin TUI: the room control plane.
//
// It never carries node traffic. The Agent tab shows the online agent and
// copies its end-to-end encrypted `ssh -J` command (OSC 52); the Boxes tab
// lists the room's keys and authorizes / revokes them.
package tui

import (
	"image/color"
	"slices"
	"sort"
	"strings"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

type tickMsg time.Time

type tab int

const (
	tabAgent tab = iota
	tabBoxes
	numTabs
)

var tabNames = [numTabs]string{"[1] Agent", "[2] Boxes"}

type mode int

const (
	modeNormal mode = iota
	modeHelp
	modeAdd
	modeConfirmRevoke
	modeConfirmClose
	modeClosed
)

// roleOrder is the order of the role checkboxes in the form; roleHotkeys
// toggle them directly while the Roles row is focused.
var (
	roleOrder   = []string{proto.RoleAdmin, proto.RoleAgent, proto.RoleBox}
	roleHotkeys = []string{"a", "g", "b"}
)

// roleSet is the checkbox state of the Roles row.
type roleSet [3]bool

func roleSetOf(roles []string) roleSet {
	var rs roleSet
	for i, r := range roleOrder {
		rs[i] = slices.Contains(roles, r)
	}
	return rs
}

func (rs roleSet) roles() []string {
	var out []string
	for i, on := range rs {
		if on {
			out = append(out, roleOrder[i])
		}
	}
	return out
}

// mergeRoles is the sorted union of a and b.
func mergeRoles(a, b []string) []string {
	out := slices.Clone(a)
	for _, r := range b {
		if !slices.Contains(out, r) {
			out = append(out, r)
		}
	}
	sort.Strings(out)
	return out
}

const (
	fieldKey = iota
	fieldName
	fieldRole
	numFields
)

type keyMap struct {
	Tab, One, Two, Up, Down, Copy, Add, Edit, Revoke, Close, Help, Back, Quit key.Binding
}

func defaultKeys() keyMap {
	return keyMap{
		Tab:    key.NewBinding(key.WithKeys("tab", "shift+tab"), key.WithHelp("tab", "switch")),
		One:    key.NewBinding(key.WithKeys("1"), key.WithHelp("1", "agent")),
		Two:    key.NewBinding(key.WithKeys("2"), key.WithHelp("2", "boxes")),
		Up:     key.NewBinding(key.WithKeys("up", "k"), key.WithHelp("↑/k", "up")),
		Down:   key.NewBinding(key.WithKeys("down", "j"), key.WithHelp("↓/j", "down")),
		Copy:   key.NewBinding(key.WithKeys("enter", "c"), key.WithHelp("enter", "copy cmd")),
		Add:    key.NewBinding(key.WithKeys("a", "+"), key.WithHelp("a", "authorize key")),
		Edit:   key.NewBinding(key.WithKeys("e"), key.WithHelp("e", "edit")),
		Revoke: key.NewBinding(key.WithKeys("d", "delete", "backspace"), key.WithHelp("d", "revoke")),
		Close:  key.NewBinding(key.WithKeys("x"), key.WithHelp("x", "close room")),
		Help:   key.NewBinding(key.WithKeys("?"), key.WithHelp("?", "help")),
		Back:   key.NewBinding(key.WithKeys("esc"), key.WithHelp("esc", "back")),
		Quit:   key.NewBinding(key.WithKeys("q", "ctrl+c"), key.WithHelp("q", "quit")),
	}
}

// Model is the admin TUI for one room.
type Model struct {
	mesh    *mesh.Mesh
	roomID  string
	self    string // the admin's member name (follows renames)
	selfKey string // the admin's key: identity in this TUI
	jump    string // `ssh -J` host, e.g. "tunn.sh" or "host:2222"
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

	tab    tab
	cursor int // selected row in the Boxes tab
	mode   mode
	closed string // reason shown in modeClosed

	inputs  [2]textinput.Model // public key, name
	editing string             // member being edited ("" = adding a key)
	focus   int
	roleSet roleSet // checked roles
	roleCur int     // focused checkbox
	formErr string

	flash   string
	flashAt time.Time

	room   store.Room
	online map[string]mesh.NodeInfo
	gen    uint64
}

// New builds a Model for the admin `self` of room roomID.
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
	md.inputs[fieldName].Placeholder = "from key comment, e.g. gpu-1"
	md.inputs[fieldName].CharLimit = 32
	md.setTheme(true)
	if room, ok := m.Store.Room(roomID); ok {
		if mem, ok := room.Member(self); ok {
			md.selfKey = mem.Key
		}
	}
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
}

// refresh re-reads the room and online nodes.
func (m *Model) refresh() {
	m.gen = m.mesh.Generation()
	room, ok := m.mesh.Store.Room(m.roomID)
	if !ok {
		m.mode, m.closed = modeClosed, "This room was closed."
		return
	}
	me, ok := memberByKey(room, m.selfKey)
	if !ok {
		m.mode, m.closed = modeClosed, "Your key was revoked from this room."
		return
	}
	if !me.Has(proto.RoleAdmin) {
		m.mode, m.closed = modeClosed, "Your key is no longer an admin of this room."
		return
	}
	m.self = me.Name
	m.room = room
	m.online = map[string]mesh.NodeInfo{}
	for _, n := range m.mesh.Online(m.roomID) {
		m.online[n.Name] = n
	}
	if rows := m.rows(); m.cursor >= len(rows) {
		m.cursor = max(len(rows)-1, 0)
	}
}

func memberByKey(r store.Room, key string) (store.Member, bool) {
	for _, mem := range r.Members {
		if mem.Key == key {
			return mem, true
		}
	}
	return store.Member{}, false
}

// rows is the Boxes-tab list: agents, boxes, then admin-only keys.
func (m Model) rows() []store.Member {
	rows := slices.Clone(m.room.Members)
	rank := func(mem store.Member) int {
		switch {
		case mem.Has(proto.RoleAgent):
			return 0
		case mem.Has(proto.RoleBox):
			return 1
		}
		return 2
	}
	sort.SliceStable(rows, func(i, j int) bool {
		if a, b := rank(rows[i]), rank(rows[j]); a != b {
			return a < b
		}
		return rows[i].Name < rows[j].Name
	})
	return rows
}

func (m Model) agents() []store.Member {
	var out []store.Member
	for _, mem := range m.rows() {
		if mem.Has(proto.RoleAgent) {
			out = append(out, mem)
		}
	}
	return out
}

// jumpCmd is the E2EE command reaching mem, or "" for admin-only keys.
func (m Model) jumpCmd(mem store.Member) string {
	role, ok := mesh.NodeRole(mem)
	if !ok {
		return ""
	}
	if role == proto.RoleAgent {
		if len(m.agents()) > 1 {
			return "ssh -J " + m.jump + " agent+" + mem.Name
		}
		return "ssh -J " + m.jump + " agent"
	}
	return "ssh -J " + m.jump + " box+" + mem.Name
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
	case tea.PasteMsg:
		if m.mode == modeAdd {
			return m.updateForm(msg)
		}
		return m, nil
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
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
	if m.mode == modeAdd {
		return m.updateForm(msg)
	}
	return m, nil
}

func (m Model) handleKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch m.mode {
	case modeClosed:
		return m, tea.Quit
	case modeAdd:
		return m.formKey(msg)
	case modeConfirmRevoke, modeConfirmClose:
		return m.confirmKey(msg)
	case modeHelp:
		if key.Matches(msg, m.keys.Quit) {
			return m, tea.Quit
		}
		m.mode = modeNormal
		return m, nil
	}

	k := m.keys
	switch {
	case key.Matches(msg, k.Quit):
		return m, tea.Quit
	case key.Matches(msg, k.Help):
		m.mode = modeHelp
	case key.Matches(msg, k.Tab):
		m.tab = (m.tab + 1) % numTabs
	case key.Matches(msg, k.One):
		m.tab = tabAgent
	case key.Matches(msg, k.Two):
		m.tab = tabBoxes
	case key.Matches(msg, k.Up):
		if m.tab == tabBoxes && m.cursor > 0 {
			m.cursor--
		}
	case key.Matches(msg, k.Down):
		if m.tab == tabBoxes && m.cursor < len(m.rows())-1 {
			m.cursor++
		}
	case key.Matches(msg, k.Copy):
		return m.copyCmd()
	case key.Matches(msg, k.Add):
		return m.openForm()
	case key.Matches(msg, k.Edit):
		if rows := m.rows(); m.tab == tabBoxes && len(rows) > 0 {
			return m.openEdit(rows[m.cursor])
		}
	case key.Matches(msg, k.Revoke):
		if m.tab == tabBoxes && len(m.rows()) > 0 {
			m.mode = modeConfirmRevoke
		}
	case key.Matches(msg, k.Close):
		m.mode = modeConfirmClose
	}
	return m, nil
}

// copyCmd copies the most useful command for the current view via OSC 52.
func (m Model) copyCmd() (tea.Model, tea.Cmd) {
	var cmd string
	switch m.tab {
	case tabAgent:
		cmd = m.connectCmd()
		for _, a := range m.agents() {
			if _, on := m.online[a.Name]; on {
				cmd = m.jumpCmd(a)
				break
			}
		}
	case tabBoxes:
		rows := m.rows()
		if len(rows) == 0 {
			return m, nil
		}
		mem := rows[m.cursor]
		cmd = m.jumpCmd(mem)
		if _, on := m.online[mem.Name]; !on || cmd == "" {
			cmd = m.connectCmd()
		}
		if cmd == "" {
			return m, nil
		}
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

// ── add-key form ────────────────────────────────────────────────────────────

func (m Model) openForm() (tea.Model, tea.Cmd) {
	m.mode, m.editing, m.focus, m.formErr = modeAdd, "", fieldKey, ""
	m.roleSet, m.roleCur = roleSetOf([]string{proto.RoleBox}), 2
	for i := range m.inputs {
		m.inputs[i].Reset()
		m.inputs[i].Blur()
	}
	return m, m.inputs[fieldKey].Focus()
}

// openEdit opens the form for an existing member: rename / change roles.
func (m Model) openEdit(mem store.Member) (tea.Model, tea.Cmd) {
	m.mode, m.editing, m.formErr = modeAdd, mem.Name, ""
	m.roleSet, m.roleCur = roleSetOf(mem.Roles), 0
	for i := range m.inputs {
		m.inputs[i].Reset()
	}
	m.inputs[fieldName].SetValue(mem.Name)
	m.inputs[fieldName].CursorEnd()
	m, cmd := m.setFocus(fieldRole) // toggling roles is the common edit
	m.inputs[fieldName].Blur()
	return m, cmd
}

func (m Model) setFocus(f int) (Model, tea.Cmd) {
	m.focus = (f + numFields) % numFields
	if m.editing != "" && m.focus == fieldKey { // the key itself is fixed:
		m.focus = fieldName // only name ↔ role cycle
		if f == fieldKey && m.inputs[fieldName].Focused() {
			m.focus = fieldRole // shift+tab from name wraps to role
		}
	}
	var cmd tea.Cmd
	for i := range m.inputs {
		if i == m.focus {
			cmd = m.inputs[i].Focus()
		} else {
			m.inputs[i].Blur()
		}
	}
	return m, cmd
}

func (m Model) formKey(msg tea.KeyPressMsg) (tea.Model, tea.Cmd) {
	switch msg.String() {
	case "esc":
		m.mode = modeNormal
		return m, nil
	case "tab", "down":
		return m.setFocus(m.focus + 1)
	case "shift+tab", "up":
		return m.setFocus(m.focus - 1)
	case "ctrl+s":
		return m.submit()
	case "enter":
		if m.focus == fieldRole {
			return m.submit()
		}
		return m.setFocus(m.focus + 1)
	}
	if m.focus == fieldRole {
		switch k := msg.String(); k {
		case "left", "h":
			m.roleCur = (m.roleCur + len(roleOrder) - 1) % len(roleOrder)
		case "right", "l":
			m.roleCur = (m.roleCur + 1) % len(roleOrder)
		case "space", " ", "x":
			m.roleSet[m.roleCur] = !m.roleSet[m.roleCur]
			m.formErr = ""
		default:
			if i := slices.Index(roleHotkeys, k); i >= 0 {
				m.roleCur = i
				m.roleSet[i] = !m.roleSet[i]
				m.formErr = ""
			}
		}
		return m, nil
	}
	return m.updateForm(msg)
}

func (m Model) updateForm(msg tea.Msg) (tea.Model, tea.Cmd) {
	if m.focus >= len(m.inputs) {
		return m, nil
	}
	var cmd tea.Cmd
	m.inputs[m.focus], cmd = m.inputs[m.focus].Update(msg)
	m.formErr = ""
	return m, cmd
}

func (m Model) submit() (tea.Model, tea.Cmd) {
	keyLine := strings.TrimSpace(m.inputs[fieldKey].Value())
	name := strings.TrimSpace(m.inputs[fieldName].Value())
	roles := m.roleSet.roles()
	if len(roles) == 0 {
		m.formErr = "pick at least one role"
		return m.setFocus(fieldRole)
	}

	var (
		mem  store.Member
		err  error
		verb = "authorized"
	)
	switch {
	case m.editing != "":
		if name == "" {
			name = m.editing
		}
		mem, err = m.mesh.UpdateMember(m.roomID, m.editing, name, roles)
		verb = "updated"
	case keyLine == "":
		m.formErr = "paste the machine's public key (e.g. ~/.ssh/id_ed25519.pub)"
		return m.setFocus(fieldKey)
	default:
		key, kerr := store.NormalizeKey(keyLine)
		if kerr != nil {
			m.formErr = kerr.Error()
			return m, nil
		}
		if room, existing, ok := m.mesh.Store.Lookup(key); ok {
			// One key, several roles: adding a key already in this room
			// grants it the extra role(s).
			if room.ID != m.roomID {
				m.formErr = "this key already belongs to another room"
				return m, nil
			}
			if name == "" {
				name = existing.Name
			}
			mem, err = m.mesh.UpdateMember(m.roomID, existing.Name, name, mergeRoles(existing.Roles, roles))
			verb = "updated"
			break
		}
		if name == "" {
			name = nameFromKey(keyLine)
		}
		mem, err = m.mesh.AddMember(m.roomID, keyLine, name, roles)
	}
	if err != nil {
		m.formErr = err.Error()
		return m, nil
	}
	m.mode, m.editing = modeNormal, ""
	m.tab = tabBoxes
	m.refresh()
	for i, r := range m.rows() {
		if r.Name == mem.Name {
			m.cursor = i
		}
	}
	m.setFlash(verb + " " + mem.Name + " (" + strings.Join(mem.Roles, "+") + ")")
	return m, nil
}

// nameFromKey derives a member name from a key comment ("me@gpu-1" → "gpu-1").
func nameFromKey(line string) string {
	f := strings.Fields(line)
	if len(f) < 3 {
		return ""
	}
	c := strings.ToLower(strings.Join(f[2:], "-"))
	if _, host, ok := strings.Cut(c, "@"); ok && host != "" {
		c = host
	}
	c, _, _ = strings.Cut(c, ".local")
	var b strings.Builder
	for _, r := range c {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == '.':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	s := strings.Trim(b.String(), "-._")
	if len(s) > 32 {
		s = s[:32]
	}
	return s
}

// ── confirmations ──────────────────────────────────────────────────────────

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
	rows := m.rows()
	m.mode = modeNormal
	if m.cursor >= len(rows) {
		return m, nil
	}
	name := rows[m.cursor].Name
	if err := m.mesh.RemoveMember(m.roomID, name); err != nil {
		m.setFlash("error: " + err.Error())
		return m, nil
	}
	m.refresh()
	if m.mode != modeClosed {
		m.setFlash("revoked " + name)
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
