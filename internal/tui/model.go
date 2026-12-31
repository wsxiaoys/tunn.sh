// Package tui is the Wish TUI: the room control plane.
//
// It never carries node traffic. Tabs:
//
//   - [1] nodes:  the machines that connect with `connect | sh` — with each
//     one's end-to-end encrypted `ssh <name>.tunn` command (copied via
//     OSC 52). A node is added with `i` (invite code) or by running
//     `ssh tunn.sh connect | sh` on an existing device.
//   - [2] devices:  what may use this room — every device key opens this TUI,
//     manages the room, and reaches every node. A device is added with `a`,
//     either as an SSH key or by pairing the mobile/desktop app (a link or QR
//     code the app claims).
//
// Being a node and being a device are independent; one key may appear in
// both tabs. Each tab only changes its own side.
package tui

import (
	"image/color"
	"sync"
	"time"

	"charm.land/bubbles/v2/help"
	"charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/naming"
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
	modeConfirmRevoke
	modeConfirmClose
	modeClosed
	modePair      // dialog: pair a device or invite a machine (approve)
	modeAddDevice // dialog: choose ssh key or paired device to add
	modeFilter    // "/" live filter: type to narrow the list, enter keeps it
)

// Form fields.

const (
	fieldKey = iota
	fieldName
	fieldRestricted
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
	addChoice int    // devices add dialog: 0 ssh key, 1 paired device
	closed    string // reason shown in modeClosed

	// "/" live filter: query is the applied substring; filterIn is the input
	// while modeFilter is typing into it (its value is mirrored into query
	// live). Both are cleared on a tab switch.
	query    string
	filterIn textinput.Model

	// Form (add or edit a key) for the tab it was opened in.
	formTab    tab
	editing    string             // member being edited ("" = adding a key)
	inputs     [2]textinput.Model // public key, name
	restricted bool               // node-only: accepts inbound, cannot reach peers
	focus      int                // fieldKey / fieldName / fieldRestricted
	suggested  string             // derived name pre-filled from the key comment
	formErr    string

	flash   string
	flashAt time.Time

	// The pairing/invite registry (WithPairing) and whether device pairing
	// is available (WithBrowser: the web relay, --web-addr). Node invites
	// never need the relay.
	pairReg          *pair.Registry
	pairLink         func(secret string) string
	browser          bool
	link             *pair.Link  // the open dialog's link
	active           *activeLink // shared across Bubble Tea value copies for exit cleanup
	inviteRestricted bool        // node invite dialog: Restricted checkbox (default true)

	room     store.Room
	online   map[string]mesh.NodeInfo
	notes    map[string]string // cached notes for offline/sleeping nodes
	wakeable func(store.Node) bool
}

// activeLink tracks the TUI session's currently open pairing or invite link
// across Bubble Tea's value-copied Model updates so external cleanup hooks
// (abrupt SSH disconnect, EOF, or s.callers kick) can cancel it safely.
type activeLink struct {
	mu   sync.Mutex
	link *pair.Link
}

func (a *activeLink) set(l *pair.Link) {
	if a == nil {
		return
	}
	a.mu.Lock()
	a.link = l
	a.mu.Unlock()
}

func (a *activeLink) clear(l *pair.Link) {
	if a == nil {
		return
	}
	a.mu.Lock()
	if a.link == l {
		a.link = nil
	}
	a.mu.Unlock()
}

func (a *activeLink) cancel() {
	if a == nil {
		return
	}
	a.mu.Lock()
	l := a.link
	a.link = nil
	a.mu.Unlock()
	if l != nil {
		l.Cancel()
	}
}

// WithWakeable configures a predicate reporting whether an offline node is
// backed by a configured exec upstream that wakes it on connect. A nil
// predicate treats no node as wakeable.
func (m Model) WithWakeable(fn func(store.Node) bool) Model {
	m.wakeable = fn
	return m
}

// Cleanup cancels any active pairing or invite link owned by this TUI session.
// It is safe to call on the initial Model passed to tea.NewProgram when the
// hosting SSH session exits (including abrupt disconnect or server revocation
// kick), and safe to call multiple times.
func (m Model) Cleanup() {
	m.cancelLink()
}

func (m *Model) setLink(l *pair.Link) {
	if m.link != nil && m.link != l {
		m.link.Cancel()
	}
	m.link = l
	if m.active != nil {
		m.active.set(l)
	}
}

func (m *Model) clearLink() {
	l := m.link
	m.link = nil
	if m.active != nil {
		m.active.clear(l)
	}
}

func (m *Model) cancelLink() {
	l := m.link
	m.link = nil
	if m.active != nil {
		m.active.cancel()
	}
	if l != nil {
		l.Cancel()
	}
}

func (m *Model) enterClosed(reason string) {
	m.cancelLink()
	m.mode, m.closed = modeClosed, reason
}

// requireDeviceAuth authoritatively verifies (bypassing any edge RAM cache)
// that m.selfKey is still an authorized device of m.roomID before a mutating
// TUI action runs.
//
// On a transient store error (err != nil), it refuses the mutation and flashes
// store.ErrUnavailable without closing the TUI session. On an authoritative
// denial (missing selfKey, revoked/moved key, or demoted dual-role key), it
// cancels any active pairing/invite link and transitions to modeClosed.
func (m *Model) requireDeviceAuth() bool {
	if m.selfKey == "" {
		m.enterClosed("Your key no longer manages this room.")
		return false
	}
	res, ok, err := m.mesh.LookupAuthoritative(m.selfKey)
	if err != nil {
		m.setFlash("error: " + store.ErrUnavailable.Error())
		return false
	}
	if !ok || res.Room.ID != m.roomID {
		m.enterClosed("Your key was revoked from this room.")
		return false
	}
	if !res.IsDevice() {
		m.enterClosed("Your key no longer manages this room.")
		return false
	}
	return true
}

// New builds a Model for `self` (name and SSH public key `selfKey`) in room
// roomID. Setting `selfKey` before the initial refresh avoids transiently
// entering modeClosed when a cross-edge rename has not yet propagated to the
// local room cache.

func New(m *mesh.Mesh, roomID, self, selfKey, sshCmd string) Model {
	md := Model{
		mesh: m, roomID: roomID, self: self, selfKey: selfKey, sshCmd: sshCmd,
		keys: defaultKeys(), help: help.New(), now: time.Now(),
		active: &activeLink{},
	}
	for i := range md.inputs {
		md.inputs[i] = textinput.New()
		md.inputs[i].Prompt = ""
	}
	md.inputs[fieldKey].Placeholder = "ssh-ed25519 AAAA… user@host"
	md.inputs[fieldName].Placeholder = "derived from the key comment or hostname"
	md.inputs[fieldName].CharLimit = naming.MaxName
	md.filterIn = textinput.New()
	md.filterIn.Prompt = "/"
	md.filterIn.Placeholder = "name, note, os"
	md.setTheme(true)
	md.syncInputWidths()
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
}

// refresh re-reads the room and online nodes.
//
// A room it cannot read (the store is down) is no answer: the last view
// stays, its nodes read offline, and an error says why.

func (m *Model) refresh() {
	room, ok, err := m.mesh.Store.Room(m.roomID)
	if err != nil {
		m.online = map[string]mesh.NodeInfo{}
		m.setFlash("error: " + store.ErrUnavailable.Error())
		return
	}
	if m.selfKey == "" {
		if d, found := room.Device(m.self); found {
			m.selfKey = d.Key
		} else if n, found := room.Node(m.self); found {
			m.selfKey = n.Key
		}
	}
	if !ok {
		m.enterClosed("This room was closed.")
		return
	}
	me, ok := lookup(room, m.selfKey)
	if !ok {
		m.enterClosed("Your key was revoked from this room.")
		return
	}
	if me.Kind == "" {
		m.enterClosed("Your key no longer manages this room.")
		return
	}
	m.self = me.Name
	m.room = room
	m.online = map[string]mesh.NodeInfo{}
	for _, n := range m.mesh.Online(m.roomID) {
		m.online[n.Key] = n
	}
	var offlineKeys []string
	for _, n := range room.Nodes {
		if _, ok := m.online[n.Key]; !ok {
			offlineKeys = append(offlineKeys, n.Key)
		}
	}
	m.notes = m.mesh.LastNotes(offlineKeys)
	if n := m.rowCount(); m.cursor >= n {
		m.cursor = max(n-1, 0)
	}
}

// moveCursor moves the selection by d rows, clamped to the list.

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
		m.syncInputWidths()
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
		if m.mode == modeForm {
			return m.updateInput(msg)
		}
		if m.mode == modeFilter {
			return m.updateFilter(msg)
		}
		return m, nil
	case tea.KeyPressMsg:
		if msg.String() == "ctrl+c" {
			m.cancelLink()
			return m, tea.Quit
		}
		if m.phase != phaseMain {
			if key.Matches(msg, m.keys.Quit) {
				m.cancelLink()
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

func (m *Model) setFlash(s string) {
	m.flash, m.flashAt = s, m.now
	if m.flashAt.IsZero() {
		m.flashAt = time.Now()
	}
}

// ── add / edit form ────────────────────────────────────────────────────────

// fields are the form's focusable fields, in order.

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
