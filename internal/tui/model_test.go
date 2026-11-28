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
	r, _, _ := ms.Store.Room(room)
	mem, ok := r.Member(name)
	if !ok {
		t.Fatalf("no member %q in %+v", name, r.Members)
	}
	return mem
}

func TestEmptyRoomShowsOnboarding(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	v := plain(m)
	for _, want := range []string{"tunn.sh", "[1] nodes", "[2] devices", "No nodes yet", "ssh tunn.sh connect --daemon | sh"} {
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
	m = send(m, tea.PasteMsg{Content: newKey(t, "meng@GPU-1.local")})
	if got := m.inputs[fieldName].Value(); got != "gpu-1" {
		t.Fatalf("pre-filled name = %q", got)
	}
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form still open: %q", m.formErr)
	}
	mem := member(t, ms, m.roomID, "gpu-1")
	if !mem.Node || !mem.Reachable || mem.Admin || !mem.NameAuto {
		t.Fatalf("gpu-1 = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "authorized gpu-1 (node, reachable)") {
		t.Errorf("view:\n%s", v)
	}

	// Typed name; a new node is shared by default; a conflicting comment gets a suffix.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: newKey(t, "x@gpu-1")})
	if got := m.inputs[fieldName].Value(); got != "gpu-1-1" {
		t.Fatalf("conflict suggestion = %q", got)
	}
	m = send(m, keyPress("tab"))
	m.inputs[fieldName].SetValue("")
	m = typeText(m, "mac")
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "mac"); !mem.Reachable || mem.NameAuto {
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
	m = send(m, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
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
	m = send(m, keyPress("a"), tea.PasteMsg{Content: self.Key}, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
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
	m = send(m, keyPress("a"), tea.PasteMsg{Content: other}, keyPress("tab"), keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeForm || !strings.Contains(m.formErr, "another room") {
		t.Fatalf("formErr = %q", m.formErr)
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

// Editing a node also edits its note (M5-D7): the note row opens a full-width
// dialog, and the value shows in the detail block after saving.
func TestEditNodeNote(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	m = send(m, keyPress("e"))
	if m.focus != fieldName {
		t.Fatalf("edit should focus the name, got %d", m.focus)
	}
	m = send(m, keyPress("tab"), keyPress("enter"))
	if m.mode != modeNote {
		t.Fatalf("enter on the note row should open the dialog, mode=%v", m.mode)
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

// A long note wraps in the dialog at the frame width; the form row stays one
// line and the full note is still saved (M5-D7).
func TestEditNodeLongNoteDialog(t *testing.T) {
	m, ms := newTestModel(t, 44, 30) // narrow, so the dialog must wrap
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	m = send(m, keyPress("e"), keyPress("tab"), keyPress("enter"))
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
	if got := fmt.Sprint(cmd()); !strings.Contains(got, "ssh tunn.sh connect --daemon | sh") {
		t.Errorf("clipboard = %q", got)
	}
}

// An online node's detail shows the edge holding its tunnel — region, then
// edge id — and leaves the row out when that edge has no region.
func TestNodeDetailShowsEdge(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	gpu := member(t, ms, m.roomID, "gpu")

	m.online[gpu.Key] = mesh.NodeInfo{Name: "gpu", Key: gpu.Key, Platform: "linux/amd64", EdgeID: "8d96660a327998-1a2b", Region: "sin"}
	v := plain(m)
	if !strings.Contains(v, "edge       sin  8d96660a327998-1a2b") {
		t.Errorf("node detail should show the holding edge's region and id:\n%s", v)
	}

	m.online[gpu.Key] = mesh.NodeInfo{Name: "gpu", Key: gpu.Key, Platform: "linux/amd64", EdgeID: "localhost-3c4d"}
	if v := plain(m); strings.Contains(v, "edge ") || strings.Contains(v, "localhost-3c4d") {
		t.Errorf("node detail without a region should show no edge row:\n%s", v)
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

// TestLongKeyKeepsLayoutStable guards against a long ssh key growing the
// body and re-centering the whole frame when it is selected.
func TestLongKeyKeepsLayoutStable(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "short", adminOnly)
	rsaKey, err := rsa.GenerateKey(rand.Reader, 4096)
	if err != nil {
		t.Fatal(err)
	}
	pk, _ := gossh.NewPublicKey(&rsaKey.PublicKey)
	ms.AddMember(m.roomID, store.KeyString(pk)+" me@rsa", "long-key", adminOnly)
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

// TestPreview prints the screens (make preview).
func TestPreview(t *testing.T) {
	if os.Getenv("PREVIEW") == "" {
		t.Skip("set PREVIEW=1")
	}
	// PREVIEW_TAB=mesh renders only the [3] mesh tab, e.g. for a screenshot.
	mm, mms := newTestModel(t, 100, 28)
	meshTab := send(meshRoom(t, mm, mms), keyPress("3"))
	if os.Getenv("PREVIEW_TAB") == "mesh" {
		fmt.Println(meshTab.render())
		return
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
	big = big.WithPairing(pair.New(), func(s string) string { return "https://app.tunn.sh/pair#t=" + s }).WithBrowser(true)
	fmt.Println(send(big, keyPress("2"), keyPress("a")).render())
	fmt.Println(send(big, keyPress("2"), keyPress("a"), keyPress("down"), keyPress("enter")).render())
	fmt.Println(meshTab.render())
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
	if v := plain(m); !strings.Contains(v, "Add a device") || !strings.Contains(v, "ssh key") || !strings.Contains(v, "browser") {
		t.Fatalf("add dialog:\n%s", v)
	}
	m = send(m, keyPress("2"))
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
	cmd := "ssh tunn.sh connect --code " + pair.GroupCode(code) + " --daemon | sh"
	if v := plain(m); !strings.Contains(v, "Invite a machine") || !strings.Contains(v, cmd) ||
		!strings.Contains(v, pair.GroupCode(code)) || !strings.Contains(v, "expires in") {
		t.Fatalf("invite view:\n%s", v)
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
	if v := plain(m); !strings.Contains(v, "SHA256:node") || !strings.Contains(v, "wants to join") {
		t.Fatalf("claim view:\n%s", v)
	}
	m = send(m, keyPress("y"))
	name := <-result
	if name == "" || strings.HasPrefix(name, "this ") {
		t.Fatalf("machine got %q", name)
	}
	if mem := member(t, ms, m.roomID, name); !mem.Node || !mem.Reachable || mem.Admin || mem.Device {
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

// meshRoom fills m's room with nodes held by three edges in two regions, this
// TUI's edge (sin) holding two of them, plus an offline node. The remote
// nodes' NodeInfo is lease-derived, so their Streams are zero.
func meshRoom(t *testing.T, m Model, ms *mesh.Mesh) Model {
	t.Helper()
	add := func(name string) store.Member {
		mem, err := ms.AddMember(m.roomID, newKey(t, ""), name, reachable)
		if err != nil {
			t.Fatal(err)
		}
		return mem
	}
	gpu, mac, tiny, nas := add("gpu-1"), add("macbook"), add("tinybox"), add("nas")
	add("laptop")
	m.refresh()
	m.edgeID, m.region = "6e82d1a5b0c4e8", "sin"
	m.online = map[string]mesh.NodeInfo{
		gpu.Key:  {Name: "gpu-1", Key: gpu.Key, Platform: "linux/amd64", EdgeID: m.edgeID, Region: "sin", Streams: 2},
		mac.Key:  {Name: "macbook", Key: mac.Key, Platform: "darwin/arm64", EdgeID: m.edgeID, Region: "sin"},
		tiny.Key: {Name: "tinybox", Key: tiny.Key, Platform: "linux/amd64", EdgeID: "148e2a90f1d3c7", Region: "nrt"},
		nas.Key:  {Name: "nas", Key: nas.Key, Platform: "linux/arm64", EdgeID: "d891f02e77a1b4", Region: "fra"},
	}
	return m
}

// [3] mesh groups the room's nodes under the edge holding each tunnel, marks
// this edge, shows live sessions only for the nodes it holds, and lists the
// offline nodes apart. The tab is read-only.
func TestMeshTab(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	m = send(meshRoom(t, m, ms), keyPress("3"))
	if m.tab != tabMesh {
		t.Fatalf("3 should open the mesh tab, got %v", m.tab)
	}
	v := plain(m)
	for _, want := range []string{"[3] mesh", "3 edges · 4 nodes online", "sin  6e82d1a5", "you are here",
		"nrt  148e2a90", "fra  d891f02e", "2 sessions", "idle", "offline  laptop",
		"counted on the edge holding a node", "tab switch"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
	lines := strings.Split(v, "\n")
	at := func(s string) int {
		for i, l := range lines {
			if strings.Contains(l, s) {
				return i
			}
		}
		t.Fatalf("no line with %q:\n%s", s, v)
		return -1
	}
	// This edge first, then by region; each node under its own edge.
	if !(at("sin  6e82") < at("gpu-1") && at("gpu-1") < at("macbook") && at("macbook") < at("fra  d891") &&
		at("fra  d891") < at("nas ") && at("nas ") < at("nrt  148e") && at("nrt  148e") < at("tinybox")) {
		t.Errorf("topology order:\n%s", v)
	}
	// A remote node's count is not known here: never shown as idle or 0.
	if l := lines[at("tinybox")]; strings.Contains(l, "idle") || strings.Contains(l, "session") {
		t.Errorf("remote node shows a session count: %q", l)
	}
	if strings.Count(v, "you are here") != 1 {
		t.Errorf("exactly one edge is this one:\n%s", v)
	}
	// Read-only: a and e open nothing; the shared footer hints keep their order.
	if m = send(m, keyPress("a"), keyPress("e"), keyPress("d")); m.mode != modeNormal {
		t.Fatalf("mesh tab should be read-only, mode=%v", m.mode)
	}
	if v := plain(m); strings.Contains(v, "a add") || !strings.Contains(v, "? help") {
		t.Errorf("mesh footer:\n%s", v)
	}
}

// A local (single-edge) mesh has no edge ids: one "this edge" group.
func TestMeshTabLocal(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	mem, _ := ms.AddMember(m.roomID, newKey(t, ""), "gpu", nodeOnly)
	m.refresh()
	m.online = map[string]mesh.NodeInfo{mem.Key: {Name: "gpu", Key: mem.Key, Platform: "linux/amd64"}}
	v := plain(send(m, keyPress("3")))
	for _, want := range []string{"1 edge · 1 node online", "this edge", "you are here", "gpu", "idle"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
	if strings.Contains(v, "counted on the edge") {
		t.Errorf("no remote edge, no session note:\n%s", v)
	}
}

// A topology longer than the body scrolls with ↑/↓ and keeps the frame's
// height; the footer offers scrolling only then.
func TestMeshTabScrolls(t *testing.T) {
	m, ms := newTestModel(t, 60, 30)
	m.online = map[string]mesh.NodeInfo{}
	for i := range 20 {
		mem, _ := ms.AddMember(m.roomID, newKey(t, ""), fmt.Sprintf("n%02d", i), nodeOnly)
		m.online[mem.Key] = mesh.NodeInfo{Name: mem.Name, Key: mem.Key, Platform: "linux/amd64",
			EdgeID: fmt.Sprintf("edge%d", i%3), Region: []string{"sin", "nrt", "fra"}[i%3]}
	}
	m.room, _, _ = ms.Store.Room(m.roomID)
	m = send(m, keyPress("3"))
	h := lipgloss.Height(m.render())
	v := plain(m)
	if !strings.Contains(v, "more") || !strings.Contains(v, "scroll") || strings.Contains(v, "n19") {
		t.Fatalf("overflowing topology:\n%s", v)
	}
	for range 40 {
		m = send(m, tea.KeyPressMsg{Code: tea.KeyDown})
	}
	v = plain(m)
	if !strings.Contains(v, "n19") || strings.Contains(v, "more") || lipgloss.Height(m.render()) != h {
		t.Fatalf("scrolled to the end:\n%s", v)
	}
}
