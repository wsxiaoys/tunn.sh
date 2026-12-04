package tui

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/pair"
	"tunn.sh/internal/store"
)

func newKey(t *testing.T, comment string) string {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	pk, _ := gossh.NewPublicKey(pub)
	return store.KeyString(pk) + " " + comment
}

var (
	nodeOnly  = store.Access{Node: true}
	reachable = store.Access{Node: true, Reachable: true}
	sshDevice = store.Access{Kind: store.KindSSH}
)

// newTestModel starts a room whose admin is called "admin".
func newTestModel(t *testing.T, w, h int) (Model, *mesh.Mesh) {
	t.Helper()
	st, _ := store.Open("")
	m := mesh.New(st)
	room, err := st.CreateRoom(newKey(t, "me@admin"))
	if err != nil {
		t.Fatal(err)
	}
	md := New(m, room.ID, room.Members[0].Name, "tunn.sh", "ssh tunn.sh")
	md.phase = phaseMain
	mm, _ := md.Update(tea.WindowSizeMsg{Width: w, Height: h})
	return mm.(Model), m
}

func mustParse(t *testing.T, line string) gossh.PublicKey {
	pk, _, _, _, err := gossh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	return pk
}

func send(m Model, msgs ...tea.Msg) Model {
	for _, msg := range msgs {
		mm, _ := m.Update(msg)
		m = mm.(Model)
	}
	return m
}

func keyPress(s string) tea.KeyPressMsg {
	switch s {
	case "enter":
		return tea.KeyPressMsg{Code: tea.KeyEnter}
	case "tab":
		return tea.KeyPressMsg{Code: tea.KeyTab}
	case "esc":
		return tea.KeyPressMsg{Code: tea.KeyEscape}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "up":
		return tea.KeyPressMsg{Code: tea.KeyUp}
	case "down":
		return tea.KeyPressMsg{Code: tea.KeyDown}
	case "ctrl+n":
		return tea.KeyPressMsg{Code: 'n', Mod: tea.ModCtrl}
	case "ctrl+p":
		return tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl}
	}
	r := []rune(s)[0]
	return tea.KeyPressMsg{Code: r, Text: s}
}

func plain(m Model) string { return ansi.Strip(m.render()) }

func typeText(m Model, s string) Model {
	for _, r := range s {
		m = send(m, keyPress(string(r)))
	}
	return m
}

func member(t *testing.T, ms *mesh.Mesh, room, name string) store.Member {
	t.Helper()
	r, _, _ := ms.Store.Room(room)
	mem, ok := r.Member(name)
	if !ok {
		t.Fatalf("no member %q in %+v", name, r.Members)
	}
	return mem
}

// The empty Nodes view names the keys that open the dialogs; the dialogs
// themselves show the commands, so no command is repeated here.
func TestEmptyNodesShowsInviteFirst(t *testing.T) {
	m, _ := newTestModel(t, frameMinW+4, 30)
	// Node invites don't need browser pairing.
	m = m.WithPairing(pair.New(), nil)
	v := plain(m)
	text := strings.Join(strings.Fields(v), " ")
	invite, byKey := strings.Index(text, "Press i to invite a node"), strings.Index(text, "or a to add a public key directly")
	if invite < 0 || byKey < 0 || invite >= byKey {
		t.Errorf("want invite before add-by-key:\n%s", v)
	}
	if !strings.Contains(text, emptyHint) {
		t.Errorf("missing the access-model hint %q:\n%s", emptyHint, v)
	}
	if strings.Contains(text, m.connectCmd()) {
		t.Errorf("the empty view repeats the connect command:\n%s", v)
	}
}

func TestEmptyNodesWithoutPairingShowsAddByKey(t *testing.T) {
	m, _ := newTestModel(t, frameMinW+4, 30)
	v := plain(m)
	text := strings.Join(strings.Fields(v), " ")
	for _, want := range []string{"No nodes yet", "Press a to add a node's public key directly", emptyHint} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
	for _, unwanted := range []string{"invite", m.connectCmd()} {
		if strings.Contains(text, unwanted) {
			t.Errorf("unexpected %q in the empty view:\n%s", unwanted, v)
		}
	}
}

// The ssh-config installer is the first row of the help view: the short
// targets below it only work once it has been installed. Every row fits in
// bodyH lines at the default frame width.
func TestHelpShowsSSHConfigFirst(t *testing.T) {
	for _, w := range []int{frameMinW + 4, frameMaxW + 4} {
		t.Run(fmt.Sprint(w), func(t *testing.T) {
			m, _ := newTestModel(t, w, 30)
			v := plain(send(m, keyPress("?")))
			text := strings.Join(strings.Fields(v), " ")
			install, login := strings.Index(text, "install config"), strings.Index(text, "log in")
			if install < 0 || login < 0 || install >= login {
				t.Errorf("want the installer row before the short-target rows:\n%s", v)
			}
			// A narrow frame truncates rows rather than wrapping them, so the
			// full commands are only asserted where they fit.
			if w > frameMinW+4 {
				for _, want := range []string{
					"install config ssh tunn.sh ssh-config | sh",
					"log in ssh tunn.sh+<name>", "run a command ssh tunn.sh+<name> '<cmd>'",
					"copy files scp file tunn.sh+<name>:~/",
					"connect a node ssh tunn.sh connect | sh",
					"visibility e edit a node, then toggle Access", "room info ssh tunn.sh info",
					"pair an app a on the devices tab, choose app", "close room x revokes every key",
					"Node traffic is end-to-end encrypted: tunn.sh relays",
					"ciphertext and never sees your terminal or files.",
					"room " + m.roomID, "you " + m.self,
				} {
					if !strings.Contains(text, want) {
						t.Errorf("missing %q:\n%s", want, v)
					}
				}
			}
		})
	}
}

func TestTabsSeparateNodesAndDevices(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	ms.AddMember(m.roomID, newKey(t, ""), "phone", sshDevice)
	m.refresh()
	nodes := plain(send(m, keyPress("1")))
	if !strings.Contains(nodes, "gpu") || strings.Contains(nodes, "phone") || strings.Contains(nodes, "admin (you)") {
		t.Errorf("nodes tab:\n%s", nodes)
	}
	// SSH presence: a key with an open SSH connection shows as connected.
	phone := member(t, ms, m.roomID, "phone")
	if on, _ := m.mesh.SSHSeen(phone.Key); on {
		t.Fatal("phone should not be connected yet")
	}
	detach := m.mesh.AttachSSH(phone.Key)
	devices := plain(send(m, keyPress("2")))
	if !strings.Contains(devices, "admin (you)") || !strings.Contains(devices, "phone") || strings.Contains(devices, "gpu") {
		t.Errorf("devices tab:\n%s", devices)
	}
	if !strings.Contains(devices, "ssh") || !strings.Contains(devices, "● online") {
		t.Errorf("devices tab should show the ssh type and status:\n%s", devices)
	}
	detach()
	if on, _ := m.mesh.SSHSeen(phone.Key); on {
		t.Fatal("phone should be disconnected after detach")
	}
}

func TestAuthorizeNodeKey(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	m = send(m, keyPress("a"))
	if m.mode != modeForm || m.formTab != tabNodes {
		t.Fatal("a should open the node form")
	}
	// Paste the key: the name is pre-filled from the comment; a new node
	// is shared with peer nodes by default.
	m = send(m, tea.PasteMsg{Content: newKey(t, "dev@Box-1.local")})
	if got := m.inputs[fieldName].Value(); got != "box-1" {
		t.Fatalf("pre-filled name = %q", got)
	}
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form still open: %q", m.formErr)
	}
	mem := member(t, ms, m.roomID, "box-1")
	if !mem.Node || !mem.Reachable || mem.Kind != "" {
		t.Fatalf("box-1 = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "authorized box-1 (node, reachable)") {
		t.Errorf("view:\n%s", v)
	}

	// Typed name; a new node is shared by default; a conflicting comment gets a suffix.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: newKey(t, "x@box-1")})
	if got := m.inputs[fieldName].Value(); got != "box-1-1" {
		t.Fatalf("conflict suggestion = %q", got)
	}
	m = send(m, keyPress("tab"))
	m.inputs[fieldName].SetValue("")
	m = typeText(m, "mac")
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "mac"); !mem.Reachable {
		t.Fatalf("mac = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "▸ mac") || !strings.Contains(v, "offline") || !strings.Contains(v, "visibility shared") {
		t.Errorf("nodes:\n%s", v)
	}
}

func TestAuthorizeSSHKey(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	m = send(m, keyPress("2"), keyPress("a"))
	if v := plain(m); !strings.Contains(v, "Authorize a key") || strings.Contains(v, "reachable") {
		t.Fatalf("ssh-key form:\n%s", v)
	}
	m = send(m, tea.PasteMsg{Content: newKey(t, "me@phone")}, keyPress("tab"), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "phone"); mem.Kind != store.KindSSH || mem.Node {
		t.Fatalf("phone = %+v", mem)
	}
}

// Your ssh key can also be a node: the Nodes tab grants the node side to
// the existing key, the devices tab is unchanged.
func TestOwnKeyAsNode(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	self := member(t, ms, m.roomID, "admin")
	m = send(m, keyPress("a"), tea.PasteMsg{Content: self.Key + " me@laptop"})
	if got := m.inputs[fieldName].Value(); got != "admin" {
		t.Fatalf("existing key should keep its name, got %q", got)
	}
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form error: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "admin"); !mem.Node || mem.Kind != store.KindSSH {
		t.Fatalf("merged = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "admin (you)") {
		t.Errorf("nodes tab:\n%s", v)
	}
	// Adding it again as a node is refused with a hint.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: self.Key}, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if !strings.Contains(m.formErr, "already node") {
		t.Fatalf("formErr = %q", m.formErr)
	}
}

func TestAddKeyFromAnotherRoom(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	other := newKey(t, "")
	otherRoom, err := ms.Store.CreateRoom(other)
	if err != nil {
		t.Fatal(err)
	}
	m = send(m, keyPress("a"), tea.PasteMsg{Content: other}, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
	want := "this key belongs to room " + otherRoom.ID + "; close that room (x) to release it"
	if m.mode != modeForm || !strings.Contains(m.formErr, want) {
		t.Fatalf("formErr = %q; want contains %q", m.formErr, want)
	}
}

func TestFormErrors(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	m = send(m, keyPress("a"), tea.PasteMsg{Content: "garbage"}, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeForm || m.formErr == "" || !strings.Contains(plain(m), "✗") {
		t.Fatal("invalid key should keep the form open with an error")
	}
	if m = send(m, keyPress("esc")); m.mode != modeNormal {
		t.Error("esc should cancel")
	}
}

func TestEditNode(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	m = send(m, keyPress("e"))
	if m.mode != modeForm || m.editing != "gpu" || m.focus != fieldName {
		t.Fatalf("edit form: mode=%v editing=%q focus=%d", m.mode, m.editing, m.focus)
	}
	if v := plain(m); !strings.Contains(v, "Edit gpu") || !strings.Contains(v, "SHA256:") || !strings.Contains(v, "[ ] shared with peer nodes") {
		t.Errorf("edit view:\n%s", v)
	}
	m = typeText(m, "-1")
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress(" "), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "gpu-1"); !mem.Reachable {
		t.Fatalf("edited = %+v", mem)
	}
	// Dots are not allowed in names any more (single DNS label).
	m = send(m, keyPress("e"))
	m = typeText(m, ".lan")
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeForm || !strings.Contains(m.formErr, "a-z 0-9") {
		t.Fatalf("formErr = %q", m.formErr)
	}
}

// Enter saves from the Name field without tabbing to the end of the form: the
// footer promises it, and the Nodes form has fields (note, access) after Name.
func TestEditNodeEnterSavesFromName(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	m = send(m, keyPress("e")) // focus starts on Name
	m.inputs[fieldName].SetValue("")
	m = typeText(m, "hermes-agent")
	m = send(m, keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("enter on Name should save, form still open: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "hermes-agent"); !mem.Node {
		t.Fatalf("rename via enter did not save: %+v", mem)
	}
}

// Editing a node also edits its note: the note row opens a full-width
// dialog, and the value shows in the detail block after saving.
func TestEditNodeNote(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	m = send(m, keyPress("e"))
	if m.focus != fieldName {
		t.Fatalf("edit should focus the name, got %d", m.focus)
	}
	m = send(m, keyPress("tab"), keyPress(" "))
	if m.mode != modeNote {
		t.Fatalf("space on the note row should open the dialog, mode=%v", m.mode)
	}
	m = typeText(m, "gpu: training")
	m = send(m, keyPress("enter"))
	if m.mode != modeForm {
		t.Fatalf("dialog should close on enter, mode=%v", m.mode)
	}
	m = send(m, keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form still open: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "gpu"); mem.Note != "gpu: training" {
		t.Fatalf("note = %q", mem.Note)
	}
	if v := plain(m); !strings.Contains(v, "gpu: training") {
		t.Errorf("note not shown in the TUI:\n%s", v)
	}
}

// Editing an existing node auto-saves without needing enter on the edit screen:
// renaming saves on tab/esc, toggling visibility saves immediately on space,
// and the note dialog saves on its single enter (esc in the note dialog still
// cancels).
func TestEditNodeAutoSaves(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()

	// Rename saves when tabbing off Name.
	m = send(m, keyPress("e"))
	m = typeText(m, "-1")
	m = send(m, keyPress("tab"))
	if mem := member(t, ms, m.roomID, "gpu-1"); !mem.Node {
		t.Fatalf("rename not auto-saved on tab: %+v", mem)
	}

	// Note dialog saves on its single enter.
	m = send(m, keyPress(" "))
	m = typeText(m, "gpu: training box")
	m = send(m, keyPress("enter"))
	if m.mode != modeForm {
		t.Fatalf("dialog should close on enter, mode=%v", m.mode)
	}
	if mem := member(t, ms, m.roomID, "gpu-1"); mem.Note != "gpu: training box" {
		t.Fatalf("note not saved on first enter: %q", mem.Note)
	}

	// Visibility toggle saves immediately on space, with no enter needed.
	m = send(m, keyPress("tab"), keyPress(" "))
	if mem := member(t, ms, m.roomID, "gpu-1"); !mem.Reachable {
		t.Fatalf("visibility not auto-saved on space: %+v", mem)
	}

	// Esc closes the edit screen while keeping all auto-saved edits.
	m = send(m, keyPress("esc"))
	if m.mode != modeNormal {
		t.Fatalf("form should close on esc, mode=%v", m.mode)
	}
	if mem := member(t, ms, m.roomID, "gpu-1"); mem.Note != "gpu: training box" || !mem.Reachable {
		t.Fatalf("edits lost after form esc: %+v", mem)
	}

	// Esc inside the note dialog still discards the edit.
	m = send(m, keyPress("e"), keyPress("tab"), keyPress(" "))
	m = typeText(m, " discarded")
	m = send(m, keyPress("esc"), keyPress("esc"))
	if mem := member(t, ms, m.roomID, "gpu-1"); mem.Note != "gpu: training box" {
		t.Fatalf("esc in note dialog should not save: %q", mem.Note)
	}
}

// A long note wraps in the dialog at the frame width; the form row stays one
// line and the full note is still saved.
func TestEditNodeLongNoteDialog(t *testing.T) {
	m, ms := newTestModel(t, 44, 30) // narrow, so the dialog must wrap
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	m = send(m, keyPress("e"), keyPress("tab"), keyPress(" "))
	if m.mode != modeNote {
		t.Fatalf("mode = %v", m.mode)
	}
	note := "this is a remote computer running in california, mostly used as"
	m = typeText(m, note)
	lines := strings.Split(plain(m), "\n")
	lineOf := func(sub string) int {
		for i, l := range lines {
			if strings.Contains(l, sub) {
				return i
			}
		}
		return -1
	}
	if a, b := lineOf("remote"), lineOf("used"); a < 0 || b < 0 || a == b {
		t.Errorf("long note did not wrap in the dialog:\n%s", plain(m))
	}
	m = send(m, keyPress("enter"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form still open: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "gpu"); mem.Note != note {
		t.Fatalf("note = %q", mem.Note)
	}
}

func TestRenameSelf(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	m = send(m, keyPress("2"), keyPress("e"))
	m = typeText(m, "-laptop")
	m = send(m, keyPress("enter"), tickMsg(time.Now()))
	if m.mode == modeClosed || m.self != "admin-laptop" {
		t.Fatalf("after self rename: mode=%v self=%q", m.mode, m.self)
	}
}

// Revoking in one tab only removes that side of a key used for both.
func TestRevokeIsPerTab(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "both", store.Access{Kind: store.KindSSH, Node: true})
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()

	m = send(m, keyPress("d")) // nodes: both, gpu
	if v := plain(m); !strings.Contains(v, "Remove node both?") {
		t.Fatalf("confirm:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if mem := member(t, ms, m.roomID, "both"); mem.Node || mem.Kind != store.KindSSH {
		t.Fatalf("both after node revoke = %+v", mem)
	}
	m = send(m, keyPress("d"), keyPress("n")) // cancel on gpu
	room, _, _ := ms.Store.Room(m.roomID)
	if len(room.Members) != 3 {
		t.Fatal("n should cancel")
	}
	m = send(m, keyPress("d"), keyPress("y")) // gpu is node-only: fully revoked
	room, _, _ = ms.Store.Room(m.roomID)
	if _, ok := room.Member("gpu"); ok {
		t.Fatal("gpu should be gone")
	}

	m = send(m, keyPress("2"), keyPress("j"), keyPress("d"), keyPress("y")) // access: you, both
	room, _, _ = ms.Store.Room(m.roomID)
	if _, ok := room.Member("both"); ok {
		t.Fatalf("both should be gone: %+v", room.Members)
	}
	// The last device can't be revoked.
	m = send(m, keyPress("d"), keyPress("y"))
	if !strings.Contains(m.flash, "last device") || !strings.Contains(m.flash, "close the room (x)") {
		t.Errorf("flash = %q", m.flash)
	}
}

func TestCloseRoom(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	m = send(m, keyPress("x"), keyPress("y"))
	if m.mode != modeClosed {
		t.Fatal("room not closed")
	}
	if _, ok, _ := ms.Store.Room(m.roomID); ok {
		t.Fatal("room still in store")
	}
	if _, cmd := m.Update(keyPress("z")); cmd == nil {
		t.Error("any key should quit after close")
	}
}

func TestCopyCommand(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	_, cmd := m.Update(keyPress(" "))
	if cmd == nil {
		t.Fatal("space should copy")
	}
	if got := fmt.Sprint(cmd()); !strings.Contains(got, "ssh tunn.sh connect | sh") {
		t.Errorf("clipboard = %q", got)
	}
}

func TestViewFitsTerminal(t *testing.T) {
	for _, sz := range [][2]int{{40, 30}, {60, 24}, {80, 24}, {120, 40}} {
		m, ms := newTestModel(t, sz[0], sz[1])
		ms.AddMember(m.roomID, newKey(t, ""), "a-very-long-box-name-indeed", reachable)
		m.refresh()
		for name, v := range map[string]string{
			"nodes":   m.render(),
			"devices": send(m, keyPress("2")).render(),
			"form":    send(m, keyPress("a")).render(),
			"help":    send(m, keyPress("?")).render(),
		} {
			if strings.ContainsRune(v, '\r') {
				t.Errorf("%v %s: contains CR", sz, name)
			}
			lines := strings.Split(v, "\n")
			if len(lines) != sz[1] {
				t.Errorf("%v %s: %d lines", sz, name, len(lines))
			}
			for i, l := range lines {
				if w := lipgloss.Width(l); w > sz[0] {
					t.Errorf("%v %s: line %d is %d cols", sz, name, i, w)
				}
			}
		}
	}
}

// TestListColumnsAlignAcrossTabs guards the layout invariant: the OS and TYPE
// columns share a width and the column bases never depend on the cells, so
// switching tabs must not shift the STATUS column.
func TestListColumnsAlignAcrossTabs(t *testing.T) {
	statusCol := func(view string) int {
		t.Helper()
		for _, l := range strings.Split(view, "\n") {
			if i := strings.Index(l, "STATUS"); i >= 0 {
				return i
			}
		}
		t.Fatalf("no STATUS header in:\n%s", view)
		return -1
	}
	for _, sz := range [][2]int{{40, 30}, {60, 24}, {80, 24}, {120, 40}} {
		m, ms := newTestModel(t, sz[0], sz[1])
		ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
		ms.AddDevice(m.roomID, newKey(t, ""), "chrome-macos")
		m.refresh()
		nodes := statusCol(plain(send(m, keyPress("1"))))
		devices := statusCol(plain(send(m, keyPress("2"))))
		if nodes != devices {
			t.Errorf("%v: STATUS at col %d on nodes, %d on devices", sz, nodes, devices)
		}
	}
}

// TestDetailBlockStaysPut guards the invariant that the detail block owns a
// fixed slice of the body: it is top-anchored, so its first line must not move
// when rows are added, when the selection changes, or when the tab changes.
func TestDetailBlockStaysPut(t *testing.T) {
	// detailTop is the screen line of the detail block's first content line.
	// The block is top-anchored and padded at the bottom, so this pins its
	// position whatever the list holds.
	detailTop := func(view string) int {
		t.Helper()
		for i, l := range strings.Split(view, "\n") {
			t := strings.TrimSpace(l)
			for _, label := range []string{"added ", "ssh ", "start "} {
				if strings.HasPrefix(t, label) {
					return i
				}
			}
		}
		t.Fatalf("no detail block in:\n%s", view)
		return -1
	}
	nodes := func(m Model, ms *mesh.Mesh, n int) Model {
		for i := 0; i < n; i++ {
			name := fmt.Sprintf("node-%02d", i)
			if _, err := ms.AddMember(m.roomID, newKey(t, ""), name, reachable); err != nil {
				t.Fatal(err)
			}
		}
		m.refresh()
		for _, mem := range m.nodes() {
			// All node-detail fields set, so the block is at its tallest.
			m.online[mem.Key] = mesh.NodeInfo{Name: mem.Name, Key: mem.Key, Platform: "linux/amd64",
				Shell: "/bin/bash"}
		}
		return m
	}

	short, ms := newTestModel(t, 100, 30)
	short = nodes(short, ms, 3)
	ms.AddDevice(short.roomID, newKey(t, ""), "chrome-macos")
	short.refresh()
	long, ms2 := newTestModel(t, 100, 30)
	long = nodes(long, ms2, 9)

	want := detailTop(plain(send(short, keyPress("1"))))
	if got := detailTop(plain(send(short, keyPress("2")))); got != want {
		t.Errorf("detail block at line %d on nodes, %d on devices", want, got)
	}
	if got := detailTop(plain(long)); got != want {
		t.Errorf("detail block moved to line %d with 9 rows (want %d)", got, want)
	}
	// It must also stay put while the selection scrolls the list.
	cur := long
	for i := 0; i < len(long.nodes()); i++ {
		if got := detailTop(plain(cur)); got != want {
			t.Fatalf("cursor at row %d: detail block at line %d (want %d)", i, got, want)
		}
		cur = send(cur, keyPress("j"))
	}
}

// TestLongKeyKeepsLayoutStable guards against a long ssh key growing the
// body and re-centering the whole frame when it is selected.
func TestLongKeyKeepsLayoutStable(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "short", sshDevice)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		t.Fatal(err)
	}
	pk, _ := gossh.NewPublicKey(&rsaKey.PublicKey)
	ms.AddMember(m.roomID, store.KeyString(pk)+" me@rsa", "long-key", sshDevice)
	m.refresh()
	m = send(m, keyPress("2"))

	navTop := func(m Model) int {
		for i, l := range strings.Split(ansi.Strip(m.render()), "\n") {
			if strings.Contains(l, "┌") {
				return i
			}
		}
		return -1
	}

	want := navTop(m)
	sawKey := false
	for i, mem := range m.devices() {
		if i > 0 {
			m = send(m, keyPress("j"))
		}
		if got := navTop(m); got != want {
			t.Fatalf("navbar moved to line %d (want %d) on %q", got, want, mem.Name)
		}
		if mem.Name == "long-key" {
			sawKey = true
			if v := plain(m); !strings.Contains(v, "…") {
				t.Errorf("long key should be truncated with an ellipsis:\n%s", v)
			}
		}
	}
	if !sawKey {
		t.Fatal("long-key row was never selected")
	}
}

// previewDark picks the palette make preview renders with: PREVIEW_THEME
// (light|dark) forces it, otherwise the terminal is queried (OSC 11) and
// falls back to dark when it does not answer.
func previewDark() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("PREVIEW_THEME"))) {
	case "light":
		return false
	case "dark":
		return true
	}
	// go test pipes the test binary's stdout, so os.Stdin/os.Stdout are not
	// terminals even when make preview runs in one — query the controlling
	// terminal instead.
	if f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0); err == nil {
		defer f.Close()
		return lipgloss.HasDarkBackground(f, f)
	}
	return lipgloss.HasDarkBackground(os.Stdin, os.Stdout)
}

// TestPreview prints the screens (make preview).
func TestPreview(t *testing.T) {
	if os.Getenv("PREVIEW") == "" {
		t.Skip("set PREVIEW=1")
	}
	m, ms := newTestModel(t, 100, 28)
	m.setTheme(previewDark())
	// The first screen an admin sees: no nodes yet, with invites enabled.
	empty, _ := newTestModel(t, 100, 28)
	empty.setTheme(previewDark())
	empty = empty.WithPairing(pair.New(), nil)
	fmt.Println(empty.render())
	ms.AddMember(m.roomID, newKey(t, ""), "macbook", nodeOnly)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu-1", reachable)
	ms.AddMember(m.roomID, newKey(t, ""), "phone", sshDevice)
	m.refresh()
	ms.AddDevice(m.roomID, newKey(t, ""), "chrome-macos")
	m.refresh()
	for _, v := range []Model{m, send(m, keyPress("2")), send(m, keyPress("a")),
		send(m, keyPress("2"), keyPress("a")), send(m, keyPress("?"))} {
		fmt.Println(v.render())
	}
	big := send(m, tea.WindowSizeMsg{Width: 100, Height: 40})
	big = big.WithPairing(pair.New(), func(s string) string { return "https://app.tunn.sh/pair#t=" + s }).WithBrowser(true)
	fmt.Println(send(big, keyPress("2"), keyPress("a")).render())
	fmt.Println(send(big, keyPress("2"), keyPress("a"), keyPress("down"), keyPress("enter")).render())
}

// a on the devices tab chooses between an ssh key and a browser; the browser
// choice shows a pairing link, and a claimed browser is approved with y and
// listed in the devices tab.
func TestPairBrowser(t *testing.T) {
	m, ms := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/pair#t=" + s }).WithBrowser(true)
	if m = send(m, keyPress("a")); m.mode != modeForm || m.link != nil {
		t.Fatal("a on the nodes tab should open the node form, not pairing")
	}
	m = send(m, keyPress("esc"))
	m = send(m, keyPress("2"), keyPress("a"))
	if m.mode != modeAddDevice {
		t.Fatal("a on the devices tab should ask ssh key or browser")
	}
	if v := plain(m); !strings.Contains(v, "Add a device") || !strings.Contains(v, "ssh key") || !strings.Contains(v, "[2] app") {
		t.Fatalf("add dialog:\n%s", v)
	}
	m = send(m, keyPress("2"))
	if m.mode != modePair || m.link == nil {
		t.Fatal("pair dialog not open")
	}
	v := plain(m)
	if !strings.Contains(v, "https://app.example/pair#t="+m.link.Secret) ||
		!strings.Contains(v, "Pair an app") || !strings.Contains(v, "Waiting for an app") ||
		!strings.Contains(v, "c copy link") {
		t.Fatalf("pair view:\n%s", v)
	}

	devKey := newKey(t, "")
	result := make(chan string, 1)
	go func() {
		_, name, err := reg.Claim(context.Background(), m.link.Secret,
			pair.Claim{Kind: pair.KindDevice, Key: devKey, Fingerprint: "SHA256:abc", Label: "chrome-macos"}, nil)
		if err != nil {
			name = err.Error()
		}
		result <- name
	}()
	for {
		if _, ok := m.link.Pending(); ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	if v := plain(m); !strings.Contains(v, "An app wants to join:") || !strings.Contains(v, "SHA256:abc") || !strings.Contains(v, "chrome-macos") {
		t.Fatalf("claim view:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if got := <-result; got != "chrome-macos" {
		t.Fatalf("browser got %q", got)
	}
	if mem := member(t, ms, m.roomID, "chrome-macos"); mem.Kind != store.KindApp {
		t.Fatalf("device = %+v", mem)
	}
	mv := m
	mv.flash = "" // the approve flash also names the app; assert the TYPE cell on its own
	if v := plain(mv); mv.mode != modeNormal || !strings.Contains(v, "chrome-macos") || !strings.Contains(v, "app") {
		t.Fatalf("devices tab:\n%s", v)
	}

	// esc cancels a link; a waiting browser is told.
	m = send(m, keyPress("a"), keyPress("2"))
	l := m.link
	m = send(m, keyPress("esc"))
	if !l.Done() || m.mode != modeNormal {
		t.Fatal("esc should cancel the link")
	}
}

// The pairing QR code is shown whole or not at all: a clipped code doesn't scan.
func TestPairQRWhole(t *testing.T) {
	link := func(s string) string { return "https://app.tunn.sh/pair#t=" + s }
	rows := lipgloss.Height(qrBlock(link("L5UHzfIr7sIRU3CcG7dkYQ")))
	for _, h := range []int{26, 40} {
		m, _ := newTestModel(t, 100, h)
		m = m.WithPairing(pair.New(), link).WithBrowser(true)
		out := send(m, keyPress("2"), keyPress("a"), keyPress("down"), keyPress("enter")).render()
		if got := strings.Count(out, "▀"+"\x1b[0m"); got != rows {
			t.Fatalf("height %d: %d of %d QR rows shown\n%s", h, got, rows, out)
		}
		if lipgloss.Height(out) > h {
			t.Fatalf("height %d: frame is %d lines", h, lipgloss.Height(out))
		}
	}
	m, _ := newTestModel(t, 100, 24)
	m = m.WithPairing(pair.New(), link).WithBrowser(true)
	out := send(m, keyPress("2"), keyPress("a"), keyPress("down"), keyPress("enter")).render()
	if strings.Contains(out, "▀") || !strings.Contains(out, "enlarge the terminal") {
		t.Fatalf("a short terminal should get the link without a code\n%s", out)
	}
}

// i on the nodes tab mints an invite code: the dialog shows the code and the
// join command, and a machine that joins with it is approved with y and
// enrolled as a node.
func TestInviteNode(t *testing.T) {
	m, ms := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/pair#t=" + s })
	m = send(m, keyPress("i"))
	if m.mode != modePair || m.link == nil || m.link.Kind != pair.KindNode {
		t.Fatalf("i should open the invite dialog: mode=%v link=%+v", m.mode, m.link)
	}
	code := m.link.Secret
	cmd := "ssh tunn.sh connect --code " + pair.GroupCode(code) + " | sh"
	for _, w := range []int{frameMinW + 4, frameMaxW + 4} {
		v := plain(send(m, tea.WindowSizeMsg{Width: w, Height: 40}))
		text := strings.Join(strings.Fields(v), " ")
		for _, want := range []string{"Invite a node", cmd, "expires in", "c copy join command esc back"} {
			if !strings.Contains(text, want) {
				t.Errorf("%d columns: missing %q in invite view:\n%s", w, want, v)
			}
		}
	}
	_, copyCmd := m.Update(keyPress("c"))
	if copyCmd == nil || !strings.Contains(fmt.Sprint(copyCmd()), cmd) {
		t.Fatal("c should copy the invite command with its code")
	}

	nodeKey := newKey(t, "")
	result := make(chan string, 1)
	go func() {
		_, name, err := reg.Claim(context.Background(), strings.ToLower(pair.GroupCode(code)),
			pair.Claim{Kind: pair.KindNode, Key: nodeKey, Fingerprint: "SHA256:node"}, nil)
		if err != nil {
			name = err.Error()
		}
		result <- name
	}()
	for {
		if _, ok := m.link.Pending(); ok {
			break
		}
		time.Sleep(time.Millisecond)
	}
	for _, w := range []int{frameMinW + 4, frameMaxW + 4} {
		v := plain(send(m, tea.WindowSizeMsg{Width: w, Height: 40}))
		text := strings.Join(strings.Fields(v), " ")
		for _, want := range []string{"A node wants to join:", "SHA256:node", "y approve n deny esc back"} {
			if !strings.Contains(text, want) {
				t.Errorf("%d columns: missing %q in claim view:\n%s", w, want, v)
			}
		}
	}
	m = send(m, keyPress("y"))
	name := <-result
	if name == "" || strings.HasPrefix(name, "this ") {
		t.Fatalf("machine got %q", name)
	}
	if mem := member(t, ms, m.roomID, name); !mem.Node || !mem.Reachable || mem.Kind != "" {
		t.Fatalf("enrolled = %+v", mem)
	}
	if m.tab != tabNodes || m.mode != modeNormal {
		t.Fatalf("after approve: tab=%v mode=%v", m.tab, m.mode)
	}

	// esc cancels a code; a waiting machine is told.
	m = send(m, keyPress("i"))
	l := m.link
	m = send(m, keyPress("esc"))
	if !l.Done() || m.mode != modeNormal {
		t.Fatal("esc should cancel the invite")
	}
}

// i without a pairing registry (no web) is a no-op.
func TestInviteOff(t *testing.T) {
	m, _ := newTestModel(t, 100, 40)
	m = send(m, keyPress("i"))
	if m.mode != modeNormal || m.link != nil {
		t.Fatalf("i without pairing should do nothing: mode=%v", m.mode)
	}
}

// Node invites do not depend on the browser relay: with a registry but no
// WithBrowser, i still mints an invite while a on the devices tab skips the
// browser choice and opens the ssh-key form directly.
func TestInviteWithoutWeb(t *testing.T) {
	m, _ := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/pair#t=" + s })

	if v := plain(m); !strings.Contains(v, "i invite") {
		t.Fatalf("nodes footer should still offer the invite hint:\n%s", v)
	}

	m = send(m, keyPress("i"))
	if m.mode != modePair || m.link == nil || m.link.Kind != pair.KindNode {
		t.Fatalf("i should open the invite dialog without a browser: mode=%v link=%+v", m.mode, m.link)
	}
	m = send(m, keyPress("esc"))

	m = send(m, keyPress("2"), keyPress("a"))
	if m.mode != modeForm {
		t.Fatalf("a on the devices tab without a browser should open the ssh-key form: mode=%v", m.mode)
	}
}

// lastSeen must dispatch on the device type: an ssh key's presence rides
// SSHSeen, so a connected key reads "now" and a disconnected one a relative
// time — never "never" (the bug this fixes).
func TestLastSeenSSHKey(t *testing.T) {
	m, ms := newTestModel(t, 100, 40)
	ms.AddMember(m.roomID, newKey(t, ""), "phone", sshDevice)
	m.refresh()
	phone := member(t, ms, m.roomID, "phone")

	if got := m.lastSeen(phone); got != "never" {
		t.Fatalf("an ssh key never connected should read never, got %q", got)
	}
	detach := m.mesh.AttachSSH(phone.Key)
	m.refresh()
	if got := m.lastSeen(phone); got != "now" {
		t.Fatalf("a connected ssh key should read now, got %q", got)
	}
	// The devices tab lists the key first (self) then phone; select phone.
	m = send(m, keyPress("2"), keyPress("j"))
	if v := strings.Join(strings.Fields(plain(m)), " "); !strings.Contains(v, "last seen now") {
		t.Errorf("devices tab should show the ssh key online:\n%s", v)
	}

	detach()
	m.refresh()
	m.now = time.Now().Add(2 * time.Minute)
	if got := m.lastSeen(phone); got != "2m ago" {
		t.Fatalf("a disconnected ssh key should read a relative time, got %q (never is the bug)", got)
	}
	if v := strings.Join(strings.Fields(plain(m)), " "); !strings.Contains(v, "last seen 2m ago") {
		t.Errorf("devices tab should show the ssh key's last seen:\n%s", v)
	}
}

// A tall terminal grows the list pane past its old fixed 6 rows, up to the
// bodyHeight cap, and the body still fits the frame exactly.
func TestResponsiveListHeight(t *testing.T) {
	m, ms := newTestModel(t, 100, 40)
	for i := 0; i < 10; i++ {
		if _, err := ms.AddMember(m.roomID, newKey(t, ""), fmt.Sprintf("node-%02d", i), reachable); err != nil {
			t.Fatal(err)
		}
	}
	m.refresh()
	if got := m.listRows(); got <= 6 {
		t.Fatalf("listRows = %d on a 40-row terminal, want more than 6", got)
	}
	v := plain(m)
	for i := 0; i < 10; i++ {
		if !strings.Contains(v, fmt.Sprintf("node-%02d", i)) {
			t.Errorf("node-%02d is not visible without scrolling:\n%s", i, v)
		}
	}
	if strings.Contains(v, "above") || strings.Contains(v, "more") {
		t.Errorf("10 rows should fit without an overflow hint:\n%s", v)
	}
	if lines := strings.Split(m.render(), "\n"); len(lines) != 40 {
		t.Errorf("frame is %d lines, want 40", len(lines))
	}

	// Compact and uninitialized terminals never list fewer than the old fixed
	// 6 rows.
	compact, _ := newTestModel(t, 100, 24)
	if got := compact.listRows(); got < 6 {
		t.Errorf("listRows on a 24-row terminal = %d, want at least 6", got)
	}
	compact.h = 0
	if got := compact.listRows(); got != 6 {
		t.Errorf("listRows with no size = %d, want 6", got)
	}
}

// / narrows the list live, enter keeps the filter for navigation, esc clears
// it, a zero-match filter explains itself, and a tab switch drops it.
func TestFilterNodes(t *testing.T) {
	m, ms := newTestModel(t, 100, 40)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu-1", reachable)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu-2", reachable)
	ms.AddMember(m.roomID, newKey(t, ""), "macbook", reachable)
	m.refresh()
	all := m.rowCount()

	m = send(m, keyPress("/"))
	if m.mode != modeFilter {
		t.Fatalf("/ should enter filter mode, mode=%v", m.mode)
	}
	m = typeText(m, "gpu")
	if got := m.rowCount(); got != 2 {
		t.Fatalf("filtered rows = %d, want 2", got)
	}
	if v := plain(m); !strings.Contains(v, "gpu-1") || strings.Contains(v, "macbook") {
		t.Errorf("filtered view should hold only the gpu nodes:\n%s", v)
	}

	// enter keeps the filter active and returns to list navigation.
	m = send(m, keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("enter should leave filter mode, mode=%v", m.mode)
	}
	if m.query != "gpu" {
		t.Fatalf("enter should keep the query, got %q", m.query)
	}
	if v := plain(m); !strings.Contains(v, "/gpu") || !strings.Contains(v, "esc clear filter") {
		t.Errorf("an active filter should show its indicator in the footer:\n%s", v)
	}
	before := m.cursor
	m = send(m, keyPress("j"))
	if m.rowCount() > 1 && m.cursor == before {
		t.Errorf("j should still move within the filtered list")
	}

	// esc clears the filter and restores every row.
	m = send(m, keyPress("esc"))
	if m.query != "" {
		t.Fatalf("esc should clear the filter, got %q", m.query)
	}
	if got := m.rowCount(); got != all {
		t.Fatalf("restored rows = %d, want %d", got, all)
	}
	if strings.Contains(plain(m), "esc clear filter") {
		t.Errorf("the indicator should be gone after esc:\n%s", plain(m))
	}

	// A filter that matches nothing explains itself.
	m = send(m, keyPress("/"))
	m = typeText(m, "zzz")
	if v := plain(m); !strings.Contains(v, `No matches for "zzz"`) || !strings.Contains(v, "(esc to clear)") {
		t.Errorf("zero matches should show the no-match message:\n%s", v)
	}
	if v := plain(m); strings.Contains(v, "No nodes yet") {
		t.Errorf("the no-match state should be distinct from the empty room:\n%s", v)
	}

	// Switching tabs clears the active filter.
	m = send(m, keyPress("esc"))
	m = send(m, keyPress("/"))
	m = typeText(m, "gpu")
	m = send(m, keyPress("enter"))
	if m.query != "gpu" {
		t.Fatalf("filter should be active before the tab switch, got %q", m.query)
	}
	m = send(m, keyPress("2"))
	if m.query != "" {
		t.Fatalf("a tab switch should clear the filter, got %q", m.query)
	}
}

// The node detail block surfaces the node's edge region and NAT class.
func TestNodeDetailRegionNAT(t *testing.T) {
	m, ms := newTestModel(t, 100, 40)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", reachable)
	m.refresh()
	mem := member(t, ms, m.roomID, "gpu")

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Region: "sin", NAT: "cone"}
	got := ansi.Strip(m.nodeDetail(mem, m.frameW()))
	if !strings.Contains(got, "edge") || !strings.Contains(got, "sin · cone") {
		t.Errorf("both set should render an edge row with region and nat:\n%s", got)
	}

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Region: "sin"}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "sin") || strings.Contains(got, "nat:") {
		t.Errorf("region only should render just the region:\n%s", got)
	}

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, NAT: "cone"}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "nat: cone") {
		t.Errorf("nat only should render nat:\n%s", got)
	}

	m.online = map[string]mesh.NodeInfo{}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); strings.Contains(got, "edge") {
		t.Errorf("an offline node should have no edge row:\n%s", got)
	}
}

// TestDesktopProportions pins the desktop geometry: a wide terminal uses the
// full frame width, a tall one keeps the body compact instead of stretching
// into an empty column, and a narrow one still clamps to the terminal.
func TestDesktopProportions(t *testing.T) {
	wide, _ := newTestModel(t, 160, 60)
	if got := wide.frameW(); got != 104 {
		t.Errorf("frameW on a 160-col terminal = %d, want 104", got)
	}
	tall, _ := newTestModel(t, 80, 60)
	if got := tall.bodyHeight(); got != 20 {
		t.Errorf("bodyHeight on a 60-row terminal = %d, want 20", got)
	}
	if got := tall.listRows(); got < 8 || got > 12 {
		t.Errorf("listRows on a 60-row terminal = %d, want 8..12", got)
	}
	small, _ := newTestModel(t, 80, 24)
	if got := small.bodyHeight(); got < bodyH {
		t.Errorf("bodyHeight on a 24-row terminal = %d, want >= %d", got, bodyH)
	}
	narrow, _ := newTestModel(t, 40, 24)
	if got := narrow.frameW(); got != 36 {
		t.Errorf("frameW on a 40-col terminal = %d, want 36", got)
	}
}

// TestFilterKeepsLayoutStable proves the "/" filter never shifts the frame:
// mainView() renders the same number of lines before the filter, while a query
// is being typed, on a zero-match query, and after enter and esc — so the
// header, list and footer never jump by a line.
func TestFilterKeepsLayoutStable(t *testing.T) {
	count := func(m Model) int { return len(strings.Split(m.mainView(), "\n")) }
	sizes := [][2]int{{160, 60}, {120, 40}, {100, 30}, {80, 24}, {40, 20}}
	for _, sz := range sizes {
		for _, nodes := range []int{0, 6} {
			m, ms := newTestModel(t, sz[0], sz[1])
			for i := 0; i < nodes; i++ {
				if _, err := ms.AddMember(m.roomID, newKey(t, ""), fmt.Sprintf("node-%02d", i), reachable); err != nil {
					t.Fatal(err)
				}
			}
			m.refresh()
			base := count(m)
			opened := send(m, keyPress("/"))
			if got := count(opened); got != base {
				t.Errorf("%v nodes=%d: opening / changed the height %d -> %d", sz, nodes, base, got)
			}
			typed := typeText(opened, "node-0")
			if got := count(typed); got != base {
				t.Errorf("%v nodes=%d: typing a query changed the height %d -> %d", sz, nodes, base, got)
			}
			zero := typeText(send(m, keyPress("/")), "zzz")
			if got := count(zero); got != base {
				t.Errorf("%v nodes=%d: a zero-match query changed the height %d -> %d", sz, nodes, base, got)
			}
			entered := send(typed, keyPress("enter"))
			if got := count(entered); got != base {
				t.Errorf("%v nodes=%d: enter changed the height %d -> %d", sz, nodes, base, got)
			}
			cleared := send(entered, keyPress("esc"))
			if got := count(cleared); got != base {
				t.Errorf("%v nodes=%d: esc changed the height %d -> %d", sz, nodes, base, got)
			}
			// With the filter in the footer (vim-style), the table header
			// itself stays on the exact same line across every filter state.
			if nodes > 0 {
				hdrLine := func(mod Model) int {
					for i, l := range strings.Split(plain(mod), "\n") {
						if strings.Contains(l, "NAME") && strings.Contains(l, "STATUS") {
							return i
						}
					}
					return -1
				}
				baseHdr := hdrLine(m)
				for label, st := range map[string]Model{"typing": typed, "zero": zero, "entered": entered, "cleared": cleared} {
					if got := hdrLine(st); got != baseHdr {
						t.Errorf("%v nodes=%d: %s shifted table header line %d -> %d", sz, nodes, label, baseHdr, got)
					}
				}
			}
		}
	}
}

// TestFilterZeroMatchHint: a filter that hides every row explains itself inside
// the list pane instead of leaving a blank body.
func TestFilterZeroMatchHint(t *testing.T) {
	m, ms := newTestModel(t, 120, 40)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", reachable)
	m.refresh()
	m = typeText(send(m, keyPress("/")), "zzz")
	if m.rowCount() != 0 {
		t.Fatalf("rowCount = %d, want 0", m.rowCount())
	}
	v := plain(m)
	for _, want := range []string{`No matches for "zzz"`, "(esc to clear)"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q in the zero-match view:\n%s", want, v)
		}
	}
	if strings.Contains(v, "No nodes yet") {
		t.Errorf("the zero-match state must be distinct from the empty room:\n%s", v)
	}
}

// TestFilterArrowNavigation: up/down and ctrl+p/ctrl+n step the selection
// through the filtered list while the query is still open, and the detail pane
// follows — no need to leave filter mode first.
func TestFilterArrowNavigation(t *testing.T) {
	m, ms := newTestModel(t, 120, 40)
	for _, name := range []string{"gpu-1", "gpu-2", "gpu-3"} {
		ms.AddMember(m.roomID, newKey(t, ""), name, reachable)
	}
	m.refresh()
	m = typeText(send(m, keyPress("/")), "gpu")
	if m.mode != modeFilter || m.rowCount() != 3 {
		t.Fatalf("setup: mode=%v rows=%d", m.mode, m.rowCount())
	}
	if m.cursor != 0 {
		t.Fatalf("cursor = %d, want 0", m.cursor)
	}
	m = send(m, keyPress("down"), keyPress("ctrl+n"))
	if m.cursor != 2 || m.mode != modeFilter {
		t.Fatalf("two downs should reach row 2 in filter mode: cursor=%d mode=%v", m.cursor, m.mode)
	}
	if v := plain(m); !strings.Contains(v, "(on gpu-3)") {
		t.Errorf("the detail pane should follow the selection while filtering:\n%s", v)
	}
	// Clamped at the last row.
	if m = send(m, keyPress("down"), keyPress("ctrl+n"), keyPress("down")); m.cursor != 2 {
		t.Fatalf("cursor = %d, want it clamped to 2", m.cursor)
	}
	m = send(m, keyPress("up"), keyPress("ctrl+p"))
	if m.cursor != 0 || m.mode != modeFilter {
		t.Fatalf("two ups should reach row 0 in filter mode: cursor=%d mode=%v", m.cursor, m.mode)
	}
	// Clamped at the first row.
	if m = send(m, keyPress("up"), keyPress("ctrl+p")); m.cursor != 0 {
		t.Fatalf("cursor = %d, want it clamped to 0", m.cursor)
	}
	if v := plain(m); !strings.Contains(v, "(on gpu-1)") {
		t.Errorf("the detail pane should follow the selection back to the top:\n%s", v)
	}
	// enter keeps the selection and returns to list navigation.
	m = send(m, keyPress("down"), keyPress("enter"))
	if m.mode != modeNormal || m.cursor != 1 || m.query != "gpu" {
		t.Fatalf("enter: mode=%v cursor=%d query=%q", m.mode, m.cursor, m.query)
	}
}

// TestNodeDetailUptime: the edge row carries the node's uptime, matching
// `ssh tunn.sh info` — `region · nat · up <dur>`, or just `up <dur>` when the
// mesh reports no edge.
func TestNodeDetailUptime(t *testing.T) {
	m, ms := newTestModel(t, 120, 40)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", reachable)
	m.refresh()
	mem := member(t, ms, m.roomID, "gpu")
	m.now = time.Now()
	since := m.now.Add(-3 * 24 * time.Hour)

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Region: "sjc", NAT: "cone", Since: since}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "sjc · cone · up 3d") {
		t.Errorf("region, nat and uptime:\n%s", got)
	}
	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Since: since}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "up 3d") || strings.Contains(got, " · ") {
		t.Errorf("uptime only (no edge):\n%s", got)
	}
	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Region: "sjc", NAT: "cone"}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "sjc · cone") || strings.Contains(got, "up ") {
		t.Errorf("an old node with no uptime should show just the edge:\n%s", got)
	}
	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); strings.Contains(got, "edge") {
		t.Errorf("a node with no edge info should have no edge row:\n%s", got)
	}
}
