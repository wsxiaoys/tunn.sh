package tui

import (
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
	"tunn.sh/internal/store"
)

func newKey(t *testing.T, comment string) string {
	t.Helper()
	pub, _, _ := ed25519.GenerateKey(rand.Reader)
	pk, _ := gossh.NewPublicKey(pub)
	return store.KeyString(pk) + " " + comment
}

func newTestModel(t *testing.T, w, h int) (Model, *mesh.Mesh) {
	t.Helper()
	st, _ := store.Open("")
	m := mesh.New(st)
	room, err := st.CreateRoom(store.KeyString(mustParse(t, newKey(t, ""))))
	if err != nil {
		t.Fatal(err)
	}
	md := New(m, room.ID, "admin", "tunn.sh", "ssh tunn.sh")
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
	for _, want := range []string{"tunn.sh", "[1] machines", "[2] access", "No machines yet", "ssh tunn.sh connect | sh"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
}

func TestTabsSeparateMachinesAndAccess(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", "box", false)
	ms.AddMember(m.roomID, newKey(t, ""), "phone", "", true)
	m.refresh()
	nodes := plain(send(m, keyPress("1")))
	if !strings.Contains(nodes, "gpu") || strings.Contains(nodes, "phone") || strings.Contains(nodes, "admin (you)") {
		t.Errorf("nodes tab:\n%s", nodes)
	}
	admins := plain(send(m, keyPress("2")))
	if !strings.Contains(admins, "admin (you)") || !strings.Contains(admins, "phone") || strings.Contains(admins, "gpu") {
		t.Errorf("admins tab:\n%s", admins)
	}
}

func TestAuthorizeMachineKey(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	m = send(m, keyPress("a"))
	if m.mode != modeForm || m.formTab != tabMachines {
		t.Fatal("a should open the node form")
	}
	// Paste the key, skip the name (derived from comment), keep role box.
	m = send(m, tea.PasteMsg{Content: newKey(t, "meng@gpu-1.local")}, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form still open: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "gpu-1"); mem.Role != "box" || mem.Admin {
		t.Fatalf("gpu-1 = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "authorized gpu-1 (box)") {
		t.Errorf("view:\n%s", v)
	}

	// Role is a radio: ←/→ flips box → agent.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: newKey(t, "x")}, keyPress("tab"))
	m = typeText(m, "mac")
	m = send(m, keyPress("tab"), keyPress("right"), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "mac"); mem.Role != "agent" {
		t.Fatalf("mac = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "▸ mac") || !strings.Contains(v, "offline") {
		t.Errorf("agent should be pinned on top:\n%s", v)
	}
}

func TestAuthorizeAdminKey(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	m = send(m, keyPress("2"), keyPress("a"))
	if v := plain(m); !strings.Contains(v, "Grant admin access") || strings.Contains(v, "Role") {
		t.Fatalf("admin form:\n%s", v)
	}
	m = send(m, tea.PasteMsg{Content: newKey(t, "me@phone")}, keyPress("tab"), keyPress("enter"))
	if mem := member(t, ms, m.roomID, "phone"); !mem.Admin || mem.IsNode() {
		t.Fatalf("phone = %+v", mem)
	}
}

// Your admin key can also be the agent: the Nodes tab grants the node role to
// the existing key, the Admins tab is unchanged.
func TestOwnKeyAsAgent(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	self := member(t, ms, m.roomID, "admin")
	m = send(m, keyPress("a"), tea.PasteMsg{Content: self.Key + " me@laptop"},
		keyPress("tab"), keyPress("tab"), keyPress("g"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form error: %q", m.formErr)
	}
	if mem := member(t, ms, m.roomID, "admin"); mem.Role != "agent" || !mem.Admin {
		t.Fatalf("merged = %+v", mem)
	}
	if v := plain(m); !strings.Contains(v, "admin (you)") || !strings.Contains(v, "agent") {
		t.Errorf("machines tab:\n%s", v)
	}
	// Adding it again as a node is refused with a hint.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: self.Key}, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if !strings.Contains(m.formErr, "already agent") {
		t.Fatalf("formErr = %q", m.formErr)
	}
}

func TestAddKeyFromAnotherRoom(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	other := newKey(t, "")
	if _, err := ms.Store.CreateRoom(store.KeyString(mustParse(t, other))); err != nil {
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
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", "box", false)
	m.refresh()
	m = send(m, keyPress("e"))
	if m.mode != modeForm || m.editing != "gpu" || m.focus != fieldName {
		t.Fatalf("edit form: mode=%v editing=%q focus=%d", m.mode, m.editing, m.focus)
	}
	if v := plain(m); !strings.Contains(v, "Edit gpu") || !strings.Contains(v, "SHA256:") || !strings.Contains(v, "(•) box") {
		t.Errorf("edit view:\n%s", v)
	}
	m = typeText(m, "-1")
	m = send(m, keyPress("tab"), keyPress(" "), keyPress("enter")) // box → agent
	if mem := member(t, ms, m.roomID, "gpu-1"); mem.Role != "agent" {
		t.Fatalf("edited = %+v", mem)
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
	ms.AddMember(m.roomID, newKey(t, ""), "both", "box", true)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", "box", false)
	m.refresh()

	m = send(m, keyPress("d")) // machines: both, gpu
	if v := plain(m); !strings.Contains(v, "Remove machine both?") {
		t.Fatalf("confirm:\n%s", v)
	}
	m = send(m, keyPress("y"))
	if mem := member(t, ms, m.roomID, "both"); mem.IsNode() || !mem.Admin {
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
	_, cmd := m.Update(keyPress("enter"))
	if cmd == nil {
		t.Fatal("enter should copy")
	}
	if got := fmt.Sprint(cmd()); !strings.Contains(got, "ssh tunn.sh connect | sh") {
		t.Errorf("clipboard = %q", got)
	}
}

func TestNameFromKey(t *testing.T) {
	for in, want := range map[string]string{
		"ssh-ed25519 AAAA meng@GPU-1.local": "gpu-1",
		"ssh-ed25519 AAAA laptop":           "laptop",
		"ssh-ed25519 AAAA":                  "",
		"ssh-ed25519 AAAA me@my host":       "my-host",
	} {
		if got := nameFromKey(in); got != want {
			t.Errorf("nameFromKey(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestViewFitsTerminal(t *testing.T) {
	for _, sz := range [][2]int{{40, 30}, {60, 24}, {80, 24}, {120, 40}} {
		m, ms := newTestModel(t, sz[0], sz[1])
		ms.AddMember(m.roomID, newKey(t, ""), "a-very-long-box-name-indeed", "box", false)
		m.refresh()
		for name, v := range map[string]string{
			"machines": m.render(),
			"access":   send(m, keyPress("2")).render(),
			"form":     send(m, keyPress("a")).render(),
			"help":     send(m, keyPress("?")).render(),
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
	ms.AddMember(m.roomID, newKey(t, ""), "macbook", "agent", false)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu-1", "box", false)
	ms.AddMember(m.roomID, newKey(t, ""), "phone", "", true)
	m.refresh()
	for _, v := range []Model{m, send(m, keyPress("2")), send(m, keyPress("a")),
		send(m, keyPress("2"), keyPress("a")), send(m, keyPress("?"))} {
		fmt.Println(v.render())
	}
}
