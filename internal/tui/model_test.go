package tui

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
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
	"tunn.sh/internal/proto"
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
	adminOnly = store.Access{Admin: true}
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
	r, _ := ms.Store.Room(room)
	mem, ok := r.Member(name)
	if !ok {
		t.Fatalf("no member %q in %+v", name, r.Members)
	}
	return mem
}

func TestEmptyRoomShowsOnboarding(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	v := plain(m)
	for _, want := range []string{"tunn.sh", "[1] nodes", "[2] devices", "No nodes yet", "ssh tunn.sh connect | sh"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
}

func TestTabsSeparateNodesAndDevices(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	ms.AddMember(m.roomID, newKey(t, ""), "phone", adminOnly)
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
	if !strings.Contains(devices, "ssh") || !strings.Contains(devices, "● connected") {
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
	// Paste the key: the name is pre-filled from the comment; keep the
	// default (not reachable).
	m = send(m, tea.PasteMsg{Content: newKey(t, "meng@GPU-1.local")})
	if got := m.inputs[fieldName].Value(); got != "gpu-1" {
		t.Fatalf("pre-filled name = %q", got)
	}
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form still open: %q", m.formErr)
	}
	mem := member(t, ms, m.roomID, "gpu-1")
	if !mem.Node || mem.Reachable || mem.Admin || !mem.NameAuto {
		t.Fatalf("gpu-1 = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "authorized gpu-1 (node)") {
		t.Errorf("view:\n%s", v)
	}

	// Typed name, reachable checkbox on; a conflicting comment gets a suffix.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: newKey(t, "x@gpu-1")})
	if got := m.inputs[fieldName].Value(); got != "gpu-1-1" {
		t.Fatalf("conflict suggestion = %q", got)
	}
	m = send(m, keyPress("tab"))
	m.inputs[fieldName].SetValue("")
	m = typeText(m, "mac")
	m = send(m, keyPress("tab"), keyPress(" "), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "mac"); !mem.Reachable || mem.NameAuto {
		t.Fatalf("mac = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "▸ mac") || !strings.Contains(v, "offline") || !strings.Contains(v, "your keys and other nodes") {
		t.Errorf("nodes:\n%s", v)
	}
}

func TestToggleReachable(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	m = send(m, keyPress("r"))
	if mem := member(t, ms, m.roomID, "gpu"); !mem.Reachable {
		t.Fatalf("after r: %+v", mem)
	}
	if !strings.Contains(m.flash, "reachable by other nodes") {
		t.Errorf("flash = %q", m.flash)
	}
	m = send(m, keyPress("r"))
	if mem := member(t, ms, m.roomID, "gpu"); mem.Reachable {
		t.Fatalf("after second r: %+v", mem)
	}
	// r does nothing on the devices tab.
	m = send(m, keyPress("2"), keyPress("r"))
	if mem := member(t, ms, m.roomID, "admin"); mem.Node || mem.Reachable {
		t.Fatalf("admin after r: %+v", mem)
	}
}

func TestAuthorizeSSHKey(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	m = send(m, keyPress("2"), keyPress("a"))
	if v := plain(m); !strings.Contains(v, "Authorize a key") || strings.Contains(v, "reachable") {
		t.Fatalf("ssh-key form:\n%s", v)
	}
	m = send(m, tea.PasteMsg{Content: newKey(t, "me@phone")}, keyPress("tab"), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "phone"); !mem.Admin || mem.Node {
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
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form error: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "admin"); !mem.Node || !mem.Admin {
		t.Fatalf("merged = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "admin (you)") {
		t.Errorf("nodes tab:\n%s", v)
	}
	// Adding it again as a node is refused with a hint.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: self.Key}, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if !strings.Contains(m.formErr, "already node") {
		t.Fatalf("formErr = %q", m.formErr)
	}
}

func TestAddKeyFromAnotherRoom(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	other := newKey(t, "")
	if _, err := ms.Store.CreateRoom(other); err != nil {
		t.Fatal(err)
	}
	m = send(m, keyPress("a"), tea.PasteMsg{Content: other}, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeForm || !strings.Contains(m.formErr, "another room") {
		t.Fatalf("formErr = %q", m.formErr)
	}
}

func TestFormErrors(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	m = send(m, keyPress("a"), tea.PasteMsg{Content: "garbage"}, keyPress("tab"), keyPress("tab"), keyPress("enter"))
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
	if v := plain(m); !strings.Contains(v, "Edit gpu") || !strings.Contains(v, "SHA256:") || !strings.Contains(v, "[ ] reachable") {
		t.Errorf("edit view:\n%s", v)
	}
	m = typeText(m, "-1")
	m = send(m, keyPress("tab"), keyPress(" "), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "gpu-1"); !mem.Reachable {
		t.Fatalf("edited = %+v", mem)
	}
	// Dots are not allowed in names any more (single DNS label).
	m = send(m, keyPress("e"))
	m = typeText(m, ".lan")
	m = send(m, keyPress("tab"), keyPress("enter"))
	if m.mode != modeForm || !strings.Contains(m.formErr, "a-z 0-9") {
		t.Fatalf("formErr = %q", m.formErr)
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
	ms.AddMember(m.roomID, newKey(t, ""), "both", store.Access{Node: true, Admin: true})
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()

	m = send(m, keyPress("d")) // nodes: both, gpu
	if v := plain(m); !strings.Contains(v, "Remove node both?") {
		t.Fatalf("confirm:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if mem := member(t, ms, m.roomID, "both"); mem.Node || !mem.Admin {
		t.Fatalf("both after node revoke = %+v", mem)
	}
	m = send(m, keyPress("d"), keyPress("n")) // cancel on gpu
	room, _ := ms.Store.Room(m.roomID)
	if len(room.Members) != 3 {
		t.Fatal("n should cancel")
	}
	m = send(m, keyPress("d"), keyPress("y")) // gpu is node-only: fully revoked
	room, _ = ms.Store.Room(m.roomID)
	if _, ok := room.Member("gpu"); ok {
		t.Fatal("gpu should be gone")
	}

	m = send(m, keyPress("2"), keyPress("j"), keyPress("d"), keyPress("y")) // access: you, both
	room, _ = ms.Store.Room(m.roomID)
	if _, ok := room.Member("both"); ok {
		t.Fatalf("both should be gone: %+v", room.Members)
	}
	// The last admin can't be revoked.
	m = send(m, keyPress("d"), keyPress("y"))
	if !strings.Contains(m.flash, "last admin") {
		t.Errorf("flash = %q", m.flash)
	}
}

func TestCloseRoom(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	m = send(m, keyPress("x"), keyPress("y"))
	if m.mode != modeClosed {
		t.Fatal("room not closed")
	}
	if _, ok := ms.Store.Room(m.roomID); ok {
		t.Fatal("room still in store")
	}
	if _, cmd := m.Update(keyPress("z")); cmd == nil {
		t.Error("any key should quit after close")
	}
}

func TestCopyCommand(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	_, cmd := m.Update(keyPress("c"))
	if cmd == nil {
		t.Fatal("c should copy")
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

// TestPreview prints the screens (make preview).
func TestPreview(t *testing.T) {
	if os.Getenv("PREVIEW") == "" {
		t.Skip("set PREVIEW=1")
	}
	m, ms := newTestModel(t, 100, 28)
	ms.AddMember(m.roomID, newKey(t, ""), "macbook", nodeOnly)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu-1", reachable)
	ms.AddMember(m.roomID, newKey(t, ""), "phone", adminOnly)
	m.refresh()
	ms.AddDevice(m.roomID, newKey(t, ""), "chrome-macos")
	m.refresh()
	for _, v := range []Model{m, send(m, keyPress("2")), send(m, keyPress("a")),
		send(m, keyPress("2"), keyPress("a")), send(m, keyPress("?"))} {
		fmt.Println(v.render())
	}
	big := send(m, tea.WindowSizeMsg{Width: 100, Height: 40})
	big = big.WithPairing(pair.New(), func(s string) string { return "https://app.tunn.sh/pair#t=" + s })
	fmt.Println(send(big, keyPress("2"), keyPress("p")).render())
}

// The Nodes tab shows OS only; enter opens a dialog listing the node's apps
// with the `ssh -L` command for the selected one, which enter copies.
func TestAppsDialog(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	mem, err := ms.AddMember(m.roomID, newKey(t, "meng@tinybox"), "tinybox", nodeOnly)
	if err != nil {
		t.Fatal(err)
	}
	m.refresh()
	two := []proto.App{{ID: "ovis", Port: 7317, Version: "0.5.4"}, {ID: "ovis", Port: 7400}}
	m.online = map[string]mesh.NodeInfo{mem.Key: {Name: "tinybox", Key: mem.Key, Platform: "linux/amd64",
		Shell: "herdr", BytesIn: 5000, Apps: two}}
	v := plain(m)
	for _, want := range []string{"[1] nodes", "[2] devices", "NAME", "STATUS", "OS", "● online", "linux/amd64",
		"ssh -J tunn.sh tinybox", "ovis 0.5.4, ovis", "enter to open", "r toggles", "enter apps"} {
		if !strings.Contains(v, want) {
			t.Errorf("nodes: missing %q:\n%s", want, v)
		}
	}
	for _, gone := range []string{"APPS", "CONNECT", "E2EE", "relayed", "ciphertext", "ssh -N -L", "[3]"} {
		if strings.Contains(v, gone) {
			t.Errorf("nodes: %q should be gone:\n%s", gone, v)
		}
	}

	m = send(m, keyPress("enter"))
	if m.mode != modeApps {
		t.Fatalf("enter: mode %d", m.mode)
	}
	v = plain(m)
	for _, want := range []string{"Apps on tinybox · linux/amd64", "▸ ovis", "0.5.4", ":7317", ":7400",
		"ovis 0.5.4 on tinybox", "ssh -N -L 7317:127.0.0.1:7317 -J tunn.sh tinybox",
		"http://localhost:7317", "-L 17317:127.0.0.1:7317", "copy ssh -L", "esc back"} {
		if !strings.Contains(v, want) {
			t.Errorf("dialog: missing %q:\n%s", want, v)
		}
	}
	m = send(m, keyPress("j"))
	if v := plain(m); !strings.Contains(v, "ssh -N -L 7400:127.0.0.1:7400 -J tunn.sh tinybox") {
		t.Errorf("dialog after j:\n%s", v)
	}
	mm, cmd := m.Update(keyPress("enter"))
	m = mm.(Model)
	if cmd == nil || m.mode != modeApps || !strings.Contains(m.flash, "copied: ssh -N -L 7400:127.0.0.1:7400") {
		t.Errorf("enter in dialog: mode %d flash %q", m.mode, m.flash)
	}
	if v := plain(m); !strings.Contains(v, "copied: ssh -N -L 7400") {
		t.Errorf("flash not shown in dialog:\n%s", v)
	}

	// The node goes offline while the dialog is open.
	m.online = map[string]mesh.NodeInfo{}
	if v := plain(m); !strings.Contains(v, "No apps on tinybox right now.") {
		t.Errorf("offline dialog:\n%s", v)
	}
	if m = send(m, keyPress("esc")); m.mode != modeNormal {
		t.Fatalf("esc: mode %d", m.mode)
	}

	// No apps: enter does nothing, c copies the login.
	m.online = map[string]mesh.NodeInfo{mem.Key: {Name: "tinybox", Key: mem.Key, Platform: "linux/amd64"}}
	m.flash = ""
	if v := plain(m); strings.Contains(v, "enter apps") || strings.Contains(v, "enter to open") {
		t.Errorf("no apps:\n%s", v)
	}
	if m = send(m, keyPress("enter")); m.mode != modeNormal {
		t.Errorf("enter without apps opened mode %d", m.mode)
	}
	if m = send(m, keyPress("c")); !strings.Contains(m.flash, "copied: ssh -J tunn.sh tinybox") {
		t.Errorf("c: %q", m.flash)
	}
}

// p shows a pairing link; a browser claiming it is approved with y and
// listed in the devices tab as a browser.
func TestPairBrowser(t *testing.T) {
	m, ms := newTestModel(t, 100, 40)
	reg := pair.New()
	m = m.WithPairing(reg, func(s string) string { return "https://app.example/pair#t=" + s })
	if m = send(m, keyPress("p")); m.mode != modeNormal || m.link != nil {
		t.Fatal("p opened the pair dialog on the nodes tab")
	}
	m = send(m, keyPress("2"), keyPress("p"))
	if m.mode != modePair || m.link == nil {
		t.Fatal("pair dialog not open")
	}
	v := plain(m)
	if !strings.Contains(v, "https://app.example/pair#t="+m.link.Secret) || !strings.Contains(v, "Waiting for a browser") {
		t.Fatalf("pair view:\n%s", v)
	}

	devKey := newKey(t, "")
	result := make(chan string, 1)
	go func() {
		_, name, err := reg.Claim(context.Background(), m.link.Secret,
			pair.Claim{Key: devKey, Fingerprint: "SHA256:abc", Label: "chrome-macos"}, nil)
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
	if v := plain(m); !strings.Contains(v, "SHA256:abc") || !strings.Contains(v, "chrome-macos") {
		t.Fatalf("claim view:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if got := <-result; got != "chrome-macos" {
		t.Fatalf("browser got %q", got)
	}
	if mem := member(t, ms, m.roomID, "chrome-macos"); !mem.Device {
		t.Fatalf("device = %+v", mem)
	}
	if v := plain(m); m.mode != modeNormal || !strings.Contains(v, "chrome-macos") || !strings.Contains(v, "browser") {
		t.Fatalf("devices tab:\n%s", v)
	}

	// esc cancels a link; a waiting browser is told.
	m = send(m, keyPress("p"))
	l := m.link
	m = send(m, keyPress("esc"))
	if !l.Done() || m.mode != modeNormal {
		t.Fatal("esc should cancel the link")
	}
}
