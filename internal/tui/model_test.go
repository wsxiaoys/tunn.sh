package tui

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"charm.land/bubbles/v2/cursor"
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

// newTestModel starts a room whose admin is called "admin".
func newTestModel(t *testing.T, w, h int) (Model, *mesh.Mesh) {
	t.Helper()
	st, _ := store.Open("")
	m := mesh.New(st)
	room, err := st.CreateRoom(newKey(t, "me@admin"))
	if err != nil {
		t.Fatal(err)
	}
	md := New(m, room.ID, room.Devices[0].Name, room.Devices[0].Key, "ssh tunn.sh")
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
	case "left":
		return tea.KeyPressMsg{Code: tea.KeyLeft}
	case "right":
		return tea.KeyPressMsg{Code: tea.KeyRight}
	case "home":
		return tea.KeyPressMsg{Code: tea.KeyHome}
	case "end":
		return tea.KeyPressMsg{Code: tea.KeyEnd}
	case "backspace":
		return tea.KeyPressMsg{Code: tea.KeyBackspace}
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

func member(t *testing.T, ms *mesh.Mesh, room, name string) entry {
	t.Helper()
	r, _, _ := ms.Store.Room(room)
	if d, ok := r.Device(name); ok {
		e, _ := lookup(r, d.Key)
		return e
	}
	if n, ok := r.Node(name); ok {
		e, _ := lookup(r, n.Key)
		return e
	}
	t.Fatalf("no entry %q in devices=%+v nodes=%+v", name, r.Devices, r.Nodes)
	return entry{}
}

// The empty Nodes view guides users to mint an invite code (i) or run
// `ssh tunn.sh connect | sh` on an existing device, without offering `a`.
func TestEmptyNodesShowsInviteAndConnect(t *testing.T) {
	t.Parallel()
	m, _ := newTestModel(t, frameMaxW+4, 30)
	// Node invites don't need browser pairing.
	m = m.WithPairing(pair.New(), nil)
	v := plain(m)
	text := strings.Join(strings.Fields(v), " ")
	invite := strings.Index(text, "Press i to mint an invite code")
	connect := strings.Index(text, m.connectCmd())
	if invite < 0 || connect < 0 || invite >= connect {
		t.Errorf("want invite hint before connect command:\n%s", v)
	}
	for _, want := range []string{"No nodes yet", "on an existing device", emptyHint, "i invite"} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
	for _, unwanted := range []string{"add a public key", "a add"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("unexpected %q in empty nodes view:\n%s", unwanted, v)
		}
	}

	// Narrow terminal also wraps cleanly without dropping the invite hint.
	narrow := plain(send(m, tea.WindowSizeMsg{Width: frameMinW + 4, Height: 30}))
	narrowText := strings.Join(strings.Fields(narrow), " ")
	if !strings.Contains(narrowText, "Press i to mint an invite code") || !strings.Contains(narrowText, emptyHint) {
		t.Errorf("narrow empty nodes view missing expected copy:\n%s", narrow)
	}
}

func TestEmptyNodesWithoutPairingShowsConnectCmd(t *testing.T) {
	t.Parallel()
	m, _ := newTestModel(t, frameMaxW+4, 30)
	v := plain(m)
	text := strings.Join(strings.Fields(v), " ")
	for _, want := range []string{"No nodes yet", "Run " + m.connectCmd() + " on an existing device", emptyHint} {
		if !strings.Contains(text, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
	for _, unwanted := range []string{"invite", "public key", "a add"} {
		if strings.Contains(text, unwanted) {
			t.Errorf("unexpected %q in the empty view:\n%s", unwanted, v)
		}
	}
}

// The install command is the first row of the help view: the short
// targets below it only work once it has been installed. Every row fits in
// bodyH lines at the default frame width.
func TestHelpShowsSSHConfigFirst(t *testing.T) {
	t.Parallel()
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
					"install config ssh tunn.sh install | sh",
					"log in ssh <name>.tunn", "run a command ssh <name>.tunn '<cmd>'",
					"copy files scp file <name>.tunn:~/",
					"connect a node ssh tunn.sh connect | sh",
					"room info ssh tunn.sh info",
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
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	ms.AddNode(m.roomID, newKey(t, ""), "gpu")
	ms.AddDevice(m.roomID, newKey(t, ""), "phone")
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

// On [1] nodes, adding by pasting a public key (`a` / `+`) is disabled:
// nodes join via invite (`i`) or device self-enroll, while `a` remains
// active on [2] devices.
func TestNodesTabInviteOnly(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/#t=" + s }).WithBrowser(true)

	// Empty nodes tab: `a` and `+` do nothing, footer omits `a add` and shows `i invite`.
	if v := plain(m); strings.Contains(v, "a add") || !strings.Contains(v, "i invite") {
		t.Fatalf("empty nodes footer should show i invite without a add:\n%s", v)
	}
	for _, k := range []string{"a", "+"} {
		if got := send(m, keyPress(k)); got.mode != modeNormal || got.link != nil {
			t.Fatalf("%q on empty nodes tab should be a no-op: mode=%v link=%v", k, got.mode, got.link)
		}
	}

	// Non-empty nodes tab: `a` and `+` still do nothing; footer omits `a add` and keeps `i invite`, `e edit`, `d revoke`.
	if _, err := ms.AddNode(m.roomID, newKey(t, ""), "gpu"); err != nil {
		t.Fatal(err)
	}
	m.refresh()
	if v := plain(m); strings.Contains(v, "a add") || !strings.Contains(v, "i invite") || !strings.Contains(v, "e edit") {
		t.Fatalf("nodes footer should list i invite and e edit without a add:\n%s", v)
	}
	for _, k := range []string{"a", "+"} {
		if got := send(m, keyPress(k)); got.mode != modeNormal || got.link != nil {
			t.Fatalf("%q on non-empty nodes tab should be a no-op: mode=%v link=%v", k, got.mode, got.link)
		}
	}

	// `i` opens invite dialog on [1] nodes.
	inv := send(m, keyPress("i"))
	if inv.mode != modePair || inv.link == nil || inv.link.Kind != pair.KindNode {
		t.Fatalf("i on nodes tab should open invite dialog: mode=%v link=%+v", inv.mode, inv.link)
	}
	inv = send(inv, keyPress("esc"))

	// `e` still opens edit form on [1] nodes.
	ed := send(m, keyPress("e"))
	if ed.mode != modeForm || ed.formTab != tabNodes || ed.editing != "gpu" {
		t.Fatalf("e on nodes tab should open node edit form: mode=%v formTab=%v editing=%q", ed.mode, ed.formTab, ed.editing)
	}

	// Switching to [2] devices shows `a add` in footer and opens the add-device dialog.
	dev := send(m, keyPress("2"))
	if v := plain(dev); !strings.Contains(v, "a add") {
		t.Fatalf("devices footer should list a add:\n%s", v)
	}
	devAdd := send(dev, keyPress("a"))
	if devAdd.mode != modeAddDevice {
		t.Fatalf("a on devices tab with browser should open add-device dialog: mode=%v", devAdd.mode)
	}
}

func TestAuthorizeSSHKey(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	m = send(m, keyPress("2"), keyPress("a"))
	if m.mode != modeForm || m.formTab != tabDevices {
		t.Fatal("a on devices tab should open the ssh-key form")
	}
	if v := plain(m); !strings.Contains(v, "Authorize a key") {
		t.Fatalf("ssh-key form:\n%s", v)
	}
	// Paste the key: the name is pre-filled from the comment.
	m = send(m, tea.PasteMsg{Content: newKey(t, "me@Phone-1.local")})
	if got := m.inputs[fieldName].Value(); got != "phone-1" {
		t.Fatalf("pre-filled name = %q", got)
	}
	m = send(m, keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form still open: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "phone-1"); mem.Kind != "device" || mem.Node {
		t.Fatalf("phone-1 = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "authorized phone-1 (ssh key)") {
		t.Errorf("view:\n%s", v)
	}

	// Typed name; a conflicting comment gets a suffix.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: newKey(t, "x@phone-1")})
	if got := m.inputs[fieldName].Value(); got != "phone-1-1" {
		t.Fatalf("conflict suggestion = %q", got)
	}
	m = send(m, keyPress("tab"))
	m.inputs[fieldName].SetValue("")
	m = typeText(m, "tablet")
	m = send(m, keyPress("enter"))
	if mem := member(t, ms, m.roomID, "tablet"); mem.Kind != "device" {
		t.Fatalf("tablet = %+v", mem)
	}
}

// An existing node key can also be granted device access on the Devices tab.
func TestNodeKeyAsDevice(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	nd, err := ms.AddNode(m.roomID, newKey(t, "me@workstation"), "workstation")
	if err != nil {
		t.Fatal(err)
	}
	m.refresh()
	m = send(m, keyPress("2"), keyPress("a"), tea.PasteMsg{Content: nd.Key + " me@other"})
	if got := m.inputs[fieldName].Value(); got != "workstation" {
		t.Fatalf("existing key should keep its name, got %q", got)
	}
	m = send(m, keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form error: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "workstation"); !mem.Node || mem.Kind != "device" {
		t.Fatalf("merged = %+v", mem)
	}
	// Adding it again as a device is refused with a hint.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: nd.Key}, keyPress("tab"), keyPress("enter"))
	if !strings.Contains(m.formErr, "already has ssh access") {
		t.Fatalf("formErr = %q", m.formErr)
	}
}

func TestAddKeyFromAnotherRoom(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	other := newKey(t, "")
	otherRoom, err := ms.Store.CreateRoom(other)
	if err != nil {
		t.Fatal(err)
	}
	m = send(m, keyPress("2"), keyPress("a"), tea.PasteMsg{Content: other}, keyPress("tab"), keyPress("enter"))
	want := "this key belongs to room " + otherRoom.ID + "; close that room (x) to release it"
	if m.mode != modeForm || !strings.Contains(m.formErr, want) {
		t.Fatalf("formErr = %q; want contains %q", m.formErr, want)
	}
}

func TestFormErrors(t *testing.T) {
	t.Parallel()
	m, _ := newTestModel(t, 100, 30)
	m = send(m, keyPress("2"), keyPress("a"), tea.PasteMsg{Content: "garbage"}, keyPress("tab"), keyPress("enter"))
	if m.mode != modeForm || m.formErr == "" || !strings.Contains(plain(m), "✗") {
		t.Fatal("invalid key should keep the form open with an error")
	}
	if m = send(m, keyPress("esc")); m.mode != modeNormal {
		t.Error("esc should cancel")
	}
}

func TestEditNode(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	ms.AddNode(m.roomID, newKey(t, ""), "gpu")
	m.refresh()
	m = send(m, keyPress("e"))
	if m.mode != modeForm || m.editing != "gpu" || m.focus != fieldName {
		t.Fatalf("edit form: mode=%v editing=%q focus=%d", m.mode, m.editing, m.focus)
	}
	if v := plain(m); !strings.Contains(v, "Edit gpu") || !strings.Contains(v, "SHA256:") {
		t.Errorf("edit view:\n%s", v)
	}
	m = typeText(m, "-1")
	m = send(m, keyPress("esc"))
	if mem := member(t, ms, m.roomID, "gpu-1"); !mem.Node {
		t.Fatalf("edited = %+v", mem)
	}
	// Dots are not allowed in names any more (single DNS label).
	m = send(m, keyPress("e"))
	m = typeText(m, ".lan")
	m = send(m, keyPress("esc"))
	if m.mode != modeForm || !strings.Contains(m.formErr, "a-z 0-9") {
		t.Fatalf("formErr = %q", m.formErr)
	}
}

// Editing an existing node auto-saves without needing enter on the edit screen:
// renaming saves on tab/esc and restricted toggles immediately on space.
func TestEditNodeAutoSaves(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	ms.AddNode(m.roomID, newKey(t, ""), "gpu")
	m.refresh()

	// Rename saves when tabbing off Name.
	m = send(m, keyPress("e"))
	if m.focus != fieldName {
		t.Fatalf("edit should focus the name, got %d", m.focus)
	}
	m = typeText(m, "-1")
	m = send(m, keyPress("tab"))
	if mem := member(t, ms, m.roomID, "gpu-1"); !mem.Node {
		t.Fatalf("rename not auto-saved on tab: %+v", mem)
	}
	if m.focus != fieldRestricted {
		t.Fatalf("tab from name should focus fieldRestricted, got %d", m.focus)
	}

	// Space toggles restricted and saves immediately.
	m = send(m, keyPress(" "))
	if mem := member(t, ms, m.roomID, "gpu-1"); !mem.Restricted {
		t.Fatalf("restricted not auto-saved on space: %+v", mem)
	}

	// Esc closes the edit screen while keeping all auto-saved edits.
	m = send(m, keyPress("esc"))
	if m.mode != modeNormal {
		t.Fatalf("form should close on esc, mode=%v", m.mode)
	}
	if mem := member(t, ms, m.roomID, "gpu-1"); !mem.Restricted {
		t.Fatalf("edits lost after form esc: %+v", mem)
	}
}

// Node notes are read-only in the TUI (populated from mesh presence / cache)
// and remain searchable via "/".
func TestNodeNoteReadOnlyDisplay(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	gpuKey := newKey(t, "")
	nd, err := ms.AddNode(m.roomID, gpuKey, "gpu")
	if err != nil {
		t.Fatal(err)
	}
	m.refresh()
	m.notes = map[string]string{nd.Key: "gpu: training box"}
	if v := plain(m); !strings.Contains(v, "gpu: training box") {
		t.Fatalf("read-only note not shown in node detail:\n%s", v)
	}
	// "/" filter matches the cached note.
	m = send(m, keyPress("/"))
	m = typeText(m, "training")
	if got := len(m.rows()); got != 1 {
		t.Fatalf("filter by note matched %d rows, want 1", got)
	}
}

func TestRenameSelf(t *testing.T) {
	t.Parallel()
	m, _ := newTestModel(t, 100, 30)
	m = send(m, keyPress("2"), keyPress("e"))
	if v := plain(m); strings.Contains(v, "tab next") || strings.Contains(v, "enter save") {
		t.Errorf("device edit footer should only show esc done:\n%s", v)
	}
	m = typeText(m, "-laptop")
	// Enter is a no-op on the edit dialog; esc auto-saves and closes.
	m = send(m, keyPress("enter"))
	if m.mode != modeForm {
		t.Fatalf("enter should not close device edit dialog, mode=%v", m.mode)
	}
	m = send(m, keyPress("esc"), tickMsg(time.Now()))
	if m.mode == modeClosed || m.self != "admin-laptop" {
		t.Fatalf("after self rename: mode=%v self=%q", m.mode, m.self)
	}
}

// Revoking in one tab only removes that side of a key used for both.
func TestRevokeIsPerTab(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	bothKey := newKey(t, "")
	ms.AddDevice(m.roomID, bothKey, "both")
	ms.AddNode(m.roomID, bothKey, "both")
	ms.AddNode(m.roomID, newKey(t, ""), "gpu")
	m.refresh()

	m = send(m, keyPress("d")) // nodes: both, gpu
	if v := plain(m); !strings.Contains(v, "Remove node both?") {
		t.Fatalf("confirm:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if mem := member(t, ms, m.roomID, "both"); mem.Node || mem.Kind != "device" {
		t.Fatalf("both after node revoke = %+v", mem)
	}
	m = send(m, keyPress("d"), keyPress("n")) // cancel on gpu
	room, _, _ := ms.Store.Room(m.roomID)
	if len(room.Devices) != 2 || len(room.Nodes) != 1 {
		t.Fatal("n should cancel")
	}
	m = send(m, keyPress("d"), keyPress("y")) // gpu is node-only: fully revoked
	room, _, _ = ms.Store.Room(m.roomID)
	if _, ok := room.Node("gpu"); ok {
		t.Fatal("gpu should be gone")
	}

	m = send(m, keyPress("2"), keyPress("j"), keyPress("d"), keyPress("y")) // access: you, both
	room, _, _ = ms.Store.Room(m.roomID)
	if _, ok := room.Device("both"); ok {
		t.Fatalf("both should be gone: %+v", room.Devices)
	}
	// The last device can't be revoked.
	m.refresh()
	m = send(m, keyPress("d"), keyPress("y")) // cursor is on self (first row)
	if !strings.Contains(m.flash, "last device") || !strings.Contains(m.flash, "close the room (x)") {
		t.Errorf("flash = %q", m.flash)
	}
	// Adding a second device allows revoking it while self remains.
	ms.EnrollDevice(m.roomID, newKey(t, ""), "iphone")
	m.refresh()
	m = send(m, keyPress("j"), keyPress("d"), keyPress("y"))
	room, _, _ = ms.Store.Room(m.roomID)
	if _, ok := room.Device("iphone"); ok {
		t.Fatalf("iphone should be gone: %+v", room.Devices)
	}
}

func TestRefreshClosesWhenDemotedToNodeOnly(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	// Add self as a node and add a backup device so self can be removed from Devices.
	if _, err := ms.AddNode(m.roomID, m.selfKey, m.self); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.AddDevice(m.roomID, newKey(t, ""), "backup"); err != nil {
		t.Fatal(err)
	}
	if err := ms.RemoveDevice(m.roomID, m.self); err != nil {
		t.Fatal(err)
	}
	m.refresh()
	if m.mode != modeClosed || !strings.Contains(m.closed, "no longer manages") {
		t.Fatalf("after demotion to node-only: mode=%v closed=%q", m.mode, m.closed)
	}
}

func TestCloseRoom(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
	for _, sz := range [][2]int{{40, 30}, {60, 24}, {80, 24}, {120, 40}} {
		m, ms := newTestModel(t, sz[0], sz[1])
		ms.AddNode(m.roomID, newKey(t, ""), "a-very-long-box-name-indeed")
		m.refresh()
		for name, v := range map[string]string{
			"nodes":       m.render(),
			"devices":     send(m, keyPress("2")).render(),
			"node-edit":   send(m, keyPress("e")).render(),
			"device-form": send(m, keyPress("2"), keyPress("a")).render(),
			"help":        send(m, keyPress("?")).render(),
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
	t.Parallel()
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
		ms.AddNode(m.roomID, newKey(t, ""), "gpu")
		ms.EnrollDevice(m.roomID, newKey(t, ""), "chrome-macos")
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
	t.Parallel()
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
			if _, err := ms.AddNode(m.roomID, newKey(t, ""), name); err != nil {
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
	ms.EnrollDevice(short.roomID, newKey(t, ""), "chrome-macos")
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
	ms.AddDevice(m.roomID, newKey(t, ""), "short")
	modulus := make([]byte, 512)
	modulus[0] = 0x80
	modulus[len(modulus)-1] = 0x01
	pk, err := gossh.NewPublicKey(&rsa.PublicKey{N: new(big.Int).SetBytes(modulus), E: 65537})
	if err != nil {
		t.Fatal(err)
	}
	ms.AddDevice(m.roomID, store.KeyString(pk)+" me@rsa", "long-key")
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
	ms.AddNode(m.roomID, newKey(t, ""), "macbook")
	ms.AddNode(m.roomID, newKey(t, ""), "gpu-1")
	ms.AddDevice(m.roomID, newKey(t, ""), "phone")
	m.refresh()
	ms.EnrollDevice(m.roomID, newKey(t, ""), "chrome-macos")
	m.refresh()
	for _, v := range []Model{m, send(m, keyPress("2")), send(m, keyPress("e")),
		send(m, keyPress("2"), keyPress("a")), send(m, keyPress("?"))} {
		fmt.Println(v.render())
	}
	big := send(m, tea.WindowSizeMsg{Width: 100, Height: 40})
	big = big.WithPairing(pair.New(), func(s string) string { return "https://app.tunn.sh/#t=" + s }).WithBrowser(true)
	fmt.Println(send(big, keyPress("2"), keyPress("a")).render())
	fmt.Println(send(big, keyPress("2"), keyPress("a"), keyPress("down"), keyPress("enter")).render())
}

// a on the devices tab chooses between an ssh key and a browser; the browser
// choice shows a pairing link, and a claimed browser is approved with y and
// listed in the devices tab.
func TestPairBrowser(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/app#t=" + s }).WithBrowser(true)
	if m = send(m, keyPress("a")); m.mode != modeNormal || m.link != nil {
		t.Fatal("a on the nodes tab should be a no-op, not open form or pairing")
	}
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
	if !strings.Contains(v, "https://app.example/app#t="+m.link.Secret) ||
		!strings.Contains(v, "Pair an app") || !strings.Contains(v, "Waiting for an app") ||
		!strings.Contains(v, "c copy link") {
		t.Fatalf("pair view:\n%s", v)
	}

	devKey := newKey(t, "")
	result := make(chan string, 1)
	pending := make(chan struct{})
	go func() {
		_, name, err := reg.Claim(context.Background(), m.link.Secret,
			pair.Claim{Kind: pair.KindDevice, Key: devKey, Fingerprint: "SHA256:abc", Label: "chrome-macos"},
			func(string) { close(pending) })
		if err != nil {
			name = err.Error()
		}
		result <- name
	}()
	select {
	case <-pending:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pending device claim")
	}
	if v := plain(m); !strings.Contains(v, "An app wants to join:") || !strings.Contains(v, "SHA256:abc") || !strings.Contains(v, "chrome-macos") {
		t.Fatalf("claim view:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if got := <-result; got != "chrome-macos" {
		t.Fatalf("browser got %q", got)
	}
	if mem := member(t, ms, m.roomID, "chrome-macos"); mem.Kind != "device" {
		t.Fatalf("device = %+v", mem)
	}
	mv := m
	mv.flash = "" // the approve flash also names the app; assert the TYPE cell on its own
	if v := plain(mv); mv.mode != modeNormal || !strings.Contains(v, "chrome-macos") || !strings.Contains(v, "device") {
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
	t.Parallel()
	link := func(s string) string { return "https://app.tunn.sh/#t=" + s }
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
	t.Parallel()
	m, ms := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/app#t=" + s })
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
	pending := make(chan struct{})
	go func() {
		_, name, err := reg.Claim(context.Background(), strings.ToLower(pair.GroupCode(code)),
			pair.Claim{Kind: pair.KindNode, Key: nodeKey, Fingerprint: "SHA256:node"},
			func(string) { close(pending) })
		if err != nil {
			name = err.Error()
		}
		result <- name
	}()
	select {
	case <-pending:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pending node claim")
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
	if mem := member(t, ms, m.roomID, name); !mem.Node || mem.Kind != "" || !mem.Restricted {
		t.Fatalf("enrolled = %+v, want Restricted=true by default", mem)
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

// When a joining node supplies --name (carried in Claim.Label), the invite
// dialog displays it and approval enrolls the node under that exact name.
func TestInviteNodeWithLabel(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/app#t=" + s })
	m = send(m, keyPress("i"))
	code := m.link.Secret

	nodeKey := newKey(t, "")
	result := make(chan string, 1)
	pending := make(chan struct{})
	go func() {
		_, name, err := reg.Claim(context.Background(), pair.GroupCode(code),
			pair.Claim{Kind: pair.KindNode, Key: nodeKey, Label: "rig-451b92", Fingerprint: "SHA256:rig"},
			func(string) { close(pending) })
		if err != nil {
			name = err.Error()
		}
		result <- name
	}()
	select {
	case <-pending:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pending node claim")
	}

	v := plain(send(m, tea.WindowSizeMsg{Width: frameMaxW + 4, Height: 40}))
	if !strings.Contains(v, "rig-451b92") {
		t.Errorf("invite claim view missing requested name rig-451b92:\n%s", v)
	}

	m = send(m, keyPress("y"))
	name := <-result
	if name != "rig-451b92" {
		t.Fatalf("approved name = %q, want rig-451b92", name)
	}
	if mem := member(t, ms, m.roomID, "rig-451b92"); !mem.Node || mem.Kind != "" || !mem.Restricted {
		t.Fatalf("enrolled = %+v, want restricted node rig-451b92", mem)
	}
}

// Node invite dialog defaults Restricted to checked ([x]), allows toggling with
// space/r before approving, resets to checked on reopen, and does not appear on
// the device pairing dialog.
func TestInviteNodeRestrictedToggle(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/app#t=" + s }).WithBrowser(true)

	// 1. Default checked while waiting & pending; approve enrolls Restricted: true.
	m = send(m, keyPress("i"))
	if !m.inviteRestricted {
		t.Fatal("openInvite should default inviteRestricted to true")
	}
	if v := plain(m); !strings.Contains(v, "[x] Restricted") {
		t.Fatalf("waiting invite view missing [x] Restricted:\n%s", v)
	}

	clim := func(code, label, fp string) chan string {
		result := make(chan string, 1)
		pending := make(chan struct{})
		go func() {
			_, name, err := reg.Claim(context.Background(), pair.GroupCode(code),
				pair.Claim{Kind: pair.KindNode, Key: newKey(t, ""), Label: label, Fingerprint: fp},
				func(string) { close(pending) })
			if err != nil {
				name = err.Error()
			}
			result <- name
		}()
		select {
		case <-pending:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for pending claim %s", label)
		}
		return result
	}

	res1 := clim(m.link.Secret, "restricted-box", "SHA256:r1")
	if v := plain(m); !strings.Contains(v, "[x] Restricted") {
		t.Fatalf("pending invite view missing [x] Restricted:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if got := <-res1; got != "restricted-box" {
		t.Fatalf("approved = %q, want restricted-box", got)
	}
	if mem := member(t, ms, m.roomID, "restricted-box"); !mem.Restricted {
		t.Fatalf("restricted-box Restricted = false, want true")
	}

	// 2. Toggle off via space (and verify r toggles too) before approving -> Restricted: false.
	m = send(m, keyPress("i"))
	if !m.inviteRestricted {
		t.Fatal("reopened invite should reset inviteRestricted to true")
	}
	m = send(m, keyPress(" "))
	if m.inviteRestricted {
		t.Fatal("space should toggle inviteRestricted off")
	}
	if v := plain(m); !strings.Contains(v, "[ ] Restricted") {
		t.Fatalf("toggled invite view missing [ ] Restricted:\n%s", v)
	}
	// r toggles back on, then off again while invite is active (does not mint a new code).
	origSecret := m.link.Secret
	m = send(m, keyPress("r"))
	if !m.inviteRestricted || m.link.Secret != origSecret {
		t.Fatalf("r while active should toggle restricted without replacing link: restricted=%v", m.inviteRestricted)
	}
	res2 := clim(m.link.Secret, "open-box", "SHA256:r2")
	m = send(m, keyPress("r"))
	if m.inviteRestricted {
		t.Fatal("r while pending should toggle inviteRestricted off")
	}
	if v := plain(m); !strings.Contains(v, "[ ] Restricted") {
		t.Fatalf("pending toggled view missing [ ] Restricted:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if got := <-res2; got != "open-box" {
		t.Fatalf("approved = %q, want open-box", got)
	}
	if mem := member(t, ms, m.roomID, "open-box"); mem.Restricted {
		t.Fatalf("open-box Restricted = true, want false")
	}

	// 3. Device pairing dialog does not show a Restricted toggle.
	m = send(m, keyPress("2"), keyPress("a"), keyPress("2"))
	if m.mode != modePair || m.link == nil || m.link.Kind != pair.KindDevice {
		t.Fatalf("expected device pairing dialog: mode=%v link=%+v", m.mode, m.link)
	}
	if v := plain(m); strings.Contains(v, "Restricted") {
		t.Fatalf("device pairing dialog should not show Restricted:\n%s", v)
	}
	devRes := make(chan string, 1)
	devPend := make(chan struct{})
	go func() {
		_, name, err := reg.Claim(context.Background(), m.link.Secret,
			pair.Claim{Kind: pair.KindDevice, Key: newKey(t, ""), Fingerprint: "SHA256:devr", Label: "phone-x"},
			func(string) { close(devPend) })
		if err != nil {
			name = err.Error()
		}
		devRes <- name
	}()
	select {
	case <-devPend:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for device claim")
	}
	if v := plain(m); strings.Contains(v, "Restricted") {
		t.Fatalf("device pending approval dialog should not show Restricted:\n%s", v)
	}
	m = send(m, keyPress("esc"))
	<-devRes
}

// i without a pairing registry (no web) is a no-op.
func TestInviteOff(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	m, _ := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/app#t=" + s })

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
	t.Parallel()
	m, ms := newTestModel(t, 100, 40)
	ms.AddDevice(m.roomID, newKey(t, ""), "phone")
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
	t.Parallel()
	m, ms := newTestModel(t, 100, 40)
	for i := 0; i < 10; i++ {
		if _, err := ms.AddNode(m.roomID, newKey(t, ""), fmt.Sprintf("node-%02d", i)); err != nil {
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
	t.Parallel()
	m, ms := newTestModel(t, 100, 40)
	ms.AddNode(m.roomID, newKey(t, ""), "gpu-1")
	ms.AddNode(m.roomID, newKey(t, ""), "gpu-2")
	ms.AddNode(m.roomID, newKey(t, ""), "macbook")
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

// The node detail block surfaces the node's edge region, NAT class, and uptime,
// matching `ssh tunn.sh info` (`region · nat · up <dur>`, or subsets thereof).
func TestNodeDetailEdgeRow(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 120, 40)
	ms.AddNode(m.roomID, newKey(t, ""), "gpu")
	m.refresh()
	mem := member(t, ms, m.roomID, "gpu")
	m.now = time.Now()
	since := m.now.Add(-3 * 24 * time.Hour)

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Region: "sjc", NAT: "cone", Since: since}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "edge") || !strings.Contains(got, "sjc · cone · up 3d") {
		t.Errorf("region, nat and uptime:\n%s", got)
	}

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Region: "sin", NAT: "cone"}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "edge") || !strings.Contains(got, "sin · cone") || strings.Contains(got, "up ") {
		t.Errorf("region and nat with no uptime:\n%s", got)
	}

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Region: "sin"}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "sin") || strings.Contains(got, "nat:") {
		t.Errorf("region only should render just the region:\n%s", got)
	}

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, NAT: "cone"}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "nat: cone") {
		t.Errorf("nat only should render nat:\n%s", got)
	}

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key, Since: since}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); !strings.Contains(got, "up 3d") || strings.Contains(got, " · ") {
		t.Errorf("uptime only (no edge):\n%s", got)
	}

	m.online[mem.Key] = mesh.NodeInfo{Name: "gpu", Key: mem.Key}
	if got := ansi.Strip(m.nodeDetail(mem, m.frameW())); strings.Contains(got, "edge") {
		t.Errorf("a node with no edge info should have no edge row:\n%s", got)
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
	t.Parallel()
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
	t.Parallel()
	count := func(m Model) int { return len(strings.Split(m.mainView(), "\n")) }
	sizes := [][2]int{{160, 60}, {120, 40}, {100, 30}, {80, 24}, {40, 20}}
	for _, sz := range sizes {
		for _, nodes := range []int{0, 6} {
			m, ms := newTestModel(t, sz[0], sz[1])
			for i := 0; i < nodes; i++ {
				if _, err := ms.AddNode(m.roomID, newKey(t, ""), fmt.Sprintf("node-%02d", i)); err != nil {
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

// TestFilterArrowNavigation: up/down and ctrl+p/ctrl+n step the selection
// through the filtered list while the query is still open, and the detail pane
// follows — no need to leave filter mode first.
func TestFilterArrowNavigation(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 120, 40)
	for _, name := range []string{"gpu-1", "gpu-2", "gpu-3"} {
		ms.AddNode(m.roomID, newKey(t, ""), name)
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

// TestFormLongKeyHorizontalScroll verifies that pasting a long SSH public key
// into an 80-column terminal scrolls horizontally so the tail stays visible,
// every form line stays within frameW(), and moving the cursor to the start
// reveals the key prefix.
func TestFormLongKeyHorizontalScroll(t *testing.T) {
	t.Parallel()
	m, _ := newTestModel(t, 80, 24)
	m = send(m, keyPress("2"), keyPress("a"))
	longKey := newKey(t, "dev@workstation-tail")
	if len(longKey) <= m.formInputWidth() {
		t.Fatalf("test key (%d chars) must exceed formInputWidth (%d)", len(longKey), m.formInputWidth())
	}
	m = send(m, tea.PasteMsg{Content: longKey})

	checkFits := func(label string, mod Model) string {
		t.Helper()
		fv := mod.formView(mod.frameW())
		for i, line := range strings.Split(fv, "\n") {
			if w := lipgloss.Width(line); w > mod.frameW() {
				t.Errorf("%s: formView line %d width %d > frameW %d: %q", label, i, w, mod.frameW(), ansi.Strip(line))
			}
		}
		return ansi.Strip(fv)
	}

	// Cursor at end: tail is visible, prefix scrolled off the left.
	atEnd := checkFits("after paste", m)
	if !strings.Contains(atEnd, "workstation-tail") {
		t.Errorf("expected tail of key to be visible after paste:\n%s", atEnd)
	}
	if strings.Contains(atEnd, "ssh-ed25519") {
		t.Errorf("expected prefix to have scrolled off the left:\n%s", atEnd)
	}

	// Moving cursor to start reveals the prefix and still fits frameW().
	m = send(m, keyPress("home"))
	atStart := checkFits("after home", m)
	if !strings.Contains(atStart, "ssh-ed25519") {
		t.Errorf("expected prefix to be visible after home:\n%s", atStart)
	}

	// Moving cursor back to end reveals the tail again.
	m = send(m, keyPress("end"))
	backAtEnd := checkFits("after end", m)
	if !strings.Contains(backAtEnd, "workstation-tail") {
		t.Errorf("expected tail to be visible after end:\n%s", backAtEnd)
	}
}

// TestFormResizeKeepsInputWithinWidth verifies that resizing the terminal while
// the form is open keeps the textinput viewport within the new frameW() whether
// the cursor is at the end, start, or middle of a long key.
func TestFormResizeKeepsInputWithinWidth(t *testing.T) {
	t.Parallel()
	m, _ := newTestModel(t, 100, 24)
	m = send(m, keyPress("2"), keyPress("a"))
	longKey := newKey(t, "dev@resize-box")
	m = send(m, tea.PasteMsg{Content: longKey})

	checkWidth := func(label string, mod Model) {
		t.Helper()
		if got, want := mod.inputs[fieldKey].Width(), mod.formInputWidth(); got != want {
			t.Errorf("%s: input width = %d, want %d", label, got, want)
		}
		for _, line := range strings.Split(mod.formView(mod.frameW()), "\n") {
			plainLine := ansi.Strip(line)
			if strings.Contains(plainLine, "Public key") || strings.Contains(plainLine, "Name") {
				if w := lipgloss.Width(line); w > mod.frameW() {
					t.Errorf("%s: input row width %d > frameW %d: %q", label, w, mod.frameW(), plainLine)
				}
			}
		}
		for i, line := range strings.Split(mod.render(), "\n") {
			if w := lipgloss.Width(line); w > mod.w {
				t.Errorf("%s: rendered line %d width %d > terminal width %d", label, i, w, mod.w)
			}
		}
	}

	// Shrink with cursor at end.
	m = send(m, tea.WindowSizeMsg{Width: 50, Height: 24})
	checkWidth("shrink at end", m)
	if !strings.Contains(ansi.Strip(m.formView(m.frameW())), "resize-box") {
		t.Errorf("shrink at end should keep tail visible:\n%s", ansi.Strip(m.formView(m.frameW())))
	}

	// Grow, move cursor to start, then shrink again.
	m = send(m, tea.WindowSizeMsg{Width: 100, Height: 24}, keyPress("home"))
	checkWidth("grow at start", m)
	m = send(m, tea.WindowSizeMsg{Width: 44, Height: 24})
	checkWidth("shrink at start", m)
	if !strings.Contains(ansi.Strip(m.formView(m.frameW())), "ssh-ed25519") {
		t.Errorf("shrink at start should keep prefix visible:\n%s", ansi.Strip(m.formView(m.frameW())))
	}
}

// TestFormErrorPersistsAcrossBlinkAndNav verifies that form validation errors
// survive cursor blink messages and cursor navigation, and clear only when the
// user actually edits the input.
func TestFormErrorPersistsAcrossBlinkAndNav(t *testing.T) {
	t.Parallel()

	// Empty key submit returns a focus/blink cmd; executing it must not clear formErr.
	m, _ := newTestModel(t, 80, 24)
	m = send(m, keyPress("2"), keyPress("a"))
	mm, cmd := m.Update(keyPress("enter"))
	m = mm.(Model)
	if m.formErr == "" {
		t.Fatal("empty key submit should set formErr")
	}
	if cmd != nil {
		if blinkMsg := cmd(); blinkMsg != nil {
			m = send(m, blinkMsg)
		}
	}
	if m.formErr == "" {
		t.Fatal("blink cmd from submit cleared formErr")
	}

	// Invalid key submit: error persists across explicit BlinkMsg and arrow keys.
	m = send(m, tea.PasteMsg{Content: "not-a-key"}, keyPress("enter"))
	if m.formErr == "" || !strings.Contains(plain(m), "✗") {
		t.Fatalf("invalid key submit should show error, formErr=%q", m.formErr)
	}
	m = send(m, cursor.BlinkMsg{}, keyPress("left"), keyPress("right"), keyPress("home"), keyPress("end"))
	if m.formErr == "" || !strings.Contains(plain(m), "✗") {
		t.Fatalf("cursor blink / navigation cleared formErr: %q", m.formErr)
	}

	// Actually editing the input clears formErr.
	m = send(m, keyPress("backspace"))
	if m.formErr != "" {
		t.Fatalf("editing input should clear formErr, still got %q", m.formErr)
	}
}

func TestNodeRestrictedTUI(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 80, 28)

	// 1) Enroll a restricted node and an unrestricted peer node; verify detail
	//    access row (and that restricted is not appended to the STATUS column).
	if _, err := ms.AddNodeWithOptions(m.roomID, newKey(t, "dev@sandbox"), store.AddNodeOptions{
		Name:       "sandbox",
		Restricted: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.AddNode(m.roomID, newKey(t, "dev@gpu"), "gpu"); err != nil {
		t.Fatal(err)
	}
	m.refresh()

	// Nodes are sorted by name: gpu (0), sandbox (1).
	m.cursor = 0
	gpuView := plain(m)
	if !strings.Contains(gpuView, "access") || !strings.Contains(gpuView, "full") {
		t.Errorf("unrestricted node detail missing access full:\n%s", gpuView)
	}

	m.cursor = 1
	sandboxView := plain(m)
	if strings.Contains(sandboxView, "offline restricted") || strings.Contains(sandboxView, "online restricted") {
		t.Errorf("restricted node list row should not show restricted in STATUS:\n%s", sandboxView)
	}
	if !strings.Contains(sandboxView, "access") || !strings.Contains(sandboxView, "restricted") {
		t.Errorf("restricted node detail missing access restricted:\n%s", sandboxView)
	}

	// 2) Edit form renders the [x] Restricted checkbox + exact helper text,
	//    toggles with space, and persists via SetNodeRestricted.
	m = send(m, keyPress("e"))
	if m.mode != modeForm || !m.restricted {
		t.Fatalf("edit form setup: mode=%v restricted=%v", m.mode, m.restricted)
	}
	editBefore := plain(m)
	if !strings.Contains(editBefore, "[x] Restricted") {
		t.Fatalf("edit form missing checked checkbox:\n%s", editBefore)
	}
	const helper = "Accepts connections, but cannot reach other nodes in the room."
	if !strings.Contains(editBefore, helper) {
		t.Fatalf("edit form missing helper text %q:\n%s", helper, editBefore)
	}
	// Focus order on edit: fieldName -> fieldRestricted.
	m = send(m, keyPress("tab"))
	if m.focus != fieldRestricted {
		t.Fatalf("focus = %d, want fieldRestricted (%d)", m.focus, fieldRestricted)
	}
	m = send(m, keyPress(" "))
	if m.restricted {
		t.Fatal("space on edit form should toggle restricted to false")
	}
	if !strings.Contains(plain(m), "[ ] Restricted") {
		t.Fatalf("toggled form missing [ ] Restricted:\n%s", plain(m))
	}
	nd, _ := m.room.Node("sandbox")
	if nd.Restricted {
		t.Fatal("edit form space should persist Restricted=false via SetNodeRestricted")
	}
	// Toggle back to true and close with esc.
	m = send(m, keyPress(" "))
	if !m.restricted {
		t.Fatal("second space should toggle restricted back to true")
	}
	nd, _ = m.room.Node("sandbox")
	if !nd.Restricted {
		t.Fatal("second space should persist Restricted=true via SetNodeRestricted")
	}
	m = send(m, keyPress("esc"))
	if m.mode != modeNormal {
		t.Fatalf("esc should close edit form, mode=%v", m.mode)
	}
}

func TestNodeSleepingTUI(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)

	// Add three nodes (sorted by name):
	//   alpha (online, also wakeable -> must still show online)
	//   beta  (offline, plain        -> offline)
	//   gamma (offline, wakeable     -> sleeping)
	alphaKey := newKey(t, "dev@alpha")
	betaKey := newKey(t, "dev@beta")
	gammaKey := newKey(t, "dev@gamma")
	if _, err := ms.EnrollNode(m.roomID, alphaKey, store.EnrollNodeOptions{Name: "alpha", Upstream: "now"}); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.AddNode(m.roomID, betaKey, "beta"); err != nil {
		t.Fatal(err)
	}
	if _, err := ms.EnrollNode(m.roomID, gammaKey, store.EnrollNodeOptions{Name: "gamma", Upstream: "now"}); err != nil {
		t.Fatal(err)
	}

	m = m.WithWakeable(func(n store.Node) bool {
		u, _ := n.UpstreamTarget()
		return u == "now"
	})
	m.refresh()
	alphaNode, _ := m.room.Node("alpha")
	m.online[alphaNode.Key] = mesh.NodeInfo{Name: "alpha", Key: alphaNode.Key, Platform: "linux/amd64"}

	// 1) List view shows online, offline, and sleeping distinctly, while footer keeps online count.
	v := plain(m)
	for _, want := range []string{"● online", "○ offline", "◐ sleeping", "1/3 nodes online"} {
		if !strings.Contains(v, want) {
			t.Errorf("nodesView missing %q:\n%s", want, v)
		}
	}

	// 2) Detail view & copyCmd for online node (alpha, cursor 0).
	m.cursor = 0
	alphaView := plain(m)
	if !strings.Contains(alphaView, "ssh        ssh alpha.tunn") {
		t.Errorf("online node detail missing ssh row:\n%s", alphaView)
	}
	mm, _ := m.copyCmd()
	if got := mm.(Model).flash; got != "copied: ssh alpha.tunn" {
		t.Errorf("online copyCmd flash = %q, want %q", got, "copied: ssh alpha.tunn")
	}

	// 3) Detail view & copyCmd for offline node (beta, cursor 1).
	m.cursor = 1
	betaView := plain(m)
	if !strings.Contains(betaView, "start      "+m.connectCmd()) {
		t.Errorf("offline node detail missing start row:\n%s", betaView)
	}
	mm, _ = m.copyCmd()
	if got := mm.(Model).flash; got != "copied: "+m.connectCmd() {
		t.Errorf("offline copyCmd flash = %q, want %q", got, "copied: "+m.connectCmd())
	}

	// 4) Detail view & copyCmd for sleeping node (gamma, cursor 2).
	m.cursor = 2
	gammaView := plain(m)
	if !strings.Contains(gammaView, "ssh        ssh gamma.tunn") {
		t.Errorf("sleeping node detail missing ssh row:\n%s", gammaView)
	}
	if strings.Contains(gammaView, "start      ") {
		t.Errorf("sleeping node detail should not show start row:\n%s", gammaView)
	}
	mm, _ = m.copyCmd()
	if got := mm.(Model).flash; got != "copied: ssh gamma.tunn" {
		t.Errorf("sleeping copyCmd flash = %q, want %q", got, "copied: ssh gamma.tunn")
	}
}

func TestInviteNodeAtomicHostKey(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/app#t=" + s })

	nodeKey := newKey(t, "")
	legacyKey := newKey(t, "")
	if _, err := ms.EnrollNode(m.roomID, legacyKey, store.EnrollNodeOptions{
		Name:    "legacy-box",
		HostKey: nodeKey,
	}); err != nil {
		t.Fatal(err)
	}

	roomBefore, _, _ := ms.Store.Room(m.roomID)
	m = send(m, keyPress("i"))
	code := m.link.Secret

	result := make(chan string, 1)
	pending := make(chan struct{})
	go func() {
		_, name, err := reg.Claim(context.Background(), pair.GroupCode(code),
			pair.Claim{Kind: pair.KindNode, Key: nodeKey, HostKey: nodeKey, Label: "tui-atomic", Fingerprint: "SHA256:tui"},
			func(string) { close(pending) })
		if err != nil {
			name = err.Error()
		}
		result <- name
	}()
	select {
	case <-pending:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for pending node claim")
	}

	m = send(m, keyPress("y"))
	if name := <-result; name != "tui-atomic" {
		t.Fatalf("approved name = %q, want tui-atomic", name)
	}
	roomAfter, _, _ := ms.Store.Room(m.roomID)
	if roomAfter.Rev != roomBefore.Rev+1 {
		t.Fatalf("Room.Rev = %d -> %d, want single bump (+1)", roomBefore.Rev, roomAfter.Rev)
	}
	wantHK := strings.TrimSpace(nodeKey)
	if nd, ok := roomAfter.Node("tui-atomic"); !ok || nd.HostKey != wantHK || !nd.Restricted {
		t.Fatalf("enrolled node = (%+v, %v), want HostKey=%q Restricted=true", nd, ok, wantHK)
	}
	// Existing node with matching HostKey must remain untouched (no RotateMatchingHostKey).
	if _, ok := roomAfter.Node("legacy-box"); !ok {
		t.Fatal("legacy-box was unexpectedly rotated by TUI invite approval")
	}
}

func TestAddDeviceExistingNodeExplicitRenameIsAtomic(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	nodeKey := newKey(t, "dev@gpu-box")
	if _, err := ms.AddNode(m.roomID, nodeKey, "gpu-box"); err != nil {
		t.Fatal(err)
	}
	m.refresh()
	rBefore, _, _ := ms.Store.Room(m.roomID)

	// Open Devices tab -> add SSH key -> paste nodeKey -> type explicit new name -> Enter.
	m = send(m, keyPress("2"), keyPress("a"))
	m.inputs[fieldKey].SetValue(nodeKey)
	m.suggestName()
	m.inputs[fieldName].SetValue("workstation")
	m = send(m, keyPress("enter"))

	if m.formErr != "" || m.mode != modeNormal {
		t.Fatalf("submit failed: mode=%v formErr=%q", m.mode, m.formErr)
	}
	rAfter, _, _ := ms.Store.Room(m.roomID)
	if rAfter.Rev != rBefore.Rev+1 {
		t.Fatalf("Room.Rev after TUI dual-role AddDevice = %d, want %d (single atomic mutation)", rAfter.Rev, rBefore.Rev+1)
	}
	normKey, err := store.NormalizeKey(nodeKey)
	if err != nil {
		t.Fatal(err)
	}
	res, ok, err := ms.Store.Lookup(normKey)
	if err != nil || !ok || !res.IsDevice() || !res.IsNode() || res.Device.Name != "workstation" || res.Node.Name != "workstation" {
		t.Fatalf("Lookup(nodeKey) = (%+v, %v, %v), want both named workstation", res, ok, err)
	}
}
