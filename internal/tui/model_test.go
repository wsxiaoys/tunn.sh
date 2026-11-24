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

func TestEmptyRoomShowsOnboarding(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	v := plain(m)
	for _, want := range []string{"tunn.sh", "[1] Agent", "[2] Boxes", "No agent yet", "ssh tunn.sh connect | sh"} {
		if !strings.Contains(v, want) {
			t.Errorf("missing %q:\n%s", want, v)
		}
	}
}

func TestAuthorizeKeyFlow(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	key := newKey(t, "meng@gpu-1.local")
	m = send(m, keyPress("2"), keyPress("a"))
	if m.mode != modeAdd {
		t.Fatal("a should open the form")
	}
	// Paste the key, skip the name (derived from comment), keep role box.
	m = send(m, tea.PasteMsg{Content: key}, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeNormal {
		t.Fatalf("form still open: %q", m.formErr)
	}
	room, _ := ms.Store.Room(m.roomID)
	mem, ok := room.Member("gpu-1")
	if !ok || !mem.Has("box") {
		t.Fatalf("member not added: %+v", room.Members)
	}
	v := plain(m)
	if !strings.Contains(v, "gpu-1") || !strings.Contains(v, "authorized gpu-1") {
		t.Errorf("boxes view:\n%s", v)
	}

	// Agent role via → on the role field.
	m = send(m, keyPress("a"), tea.PasteMsg{Content: newKey(t, "x")}, keyPress("tab"))
	for _, r := range "mac" {
		m = send(m, keyPress(string(r)))
	}
	m = send(m, keyPress("tab"), keyPress("g"), keyPress("b"), keyPress("enter")) // ☑ agent ☐ box
	room, _ = ms.Store.Room(m.roomID)
	if mem, ok := room.Member("mac"); !ok || !mem.Has("agent") || mem.Has("box") {
		t.Fatalf("agent not added: %+v", room.Members)
	}
	v = plain(send(m, keyPress("1")))
	if !strings.Contains(v, "mac") || !strings.Contains(v, "offline") {
		t.Errorf("agent tab:\n%s", v)
	}
}

func TestFormErrors(t *testing.T) {
	m, _ := newTestModel(t, 100, 30)
	m = send(m, keyPress("a"), tea.PasteMsg{Content: "garbage"}, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeAdd || m.formErr == "" {
		t.Fatal("invalid key should keep the form open with an error")
	}
	if !strings.Contains(plain(m), "✗") {
		t.Error("error not rendered")
	}
	m = send(m, keyPress("esc"))
	if m.mode != modeNormal {
		t.Error("esc should cancel")
	}
}

func TestRevokeAndClose(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", []string{"box"})
	m.refresh()
	m = send(m, keyPress("2"))
	// rows: gpu (box) then admin.
	m = send(m, keyPress("d"))
	if m.mode != modeConfirmRevoke || !strings.Contains(plain(m), "Revoke gpu") {
		t.Fatalf("confirm:\n%s", plain(m))
	}
	m = send(m, keyPress("n"))
	if room, _ := ms.Store.Room(m.roomID); len(room.Members) != 2 {
		t.Fatal("n should cancel")
	}
	m = send(m, keyPress("d"), keyPress("y"))
	if room, _ := ms.Store.Room(m.roomID); len(room.Members) != 1 {
		t.Fatal("y should revoke")
	}
	// The last admin can't be revoked.
	m = send(m, keyPress("d"), keyPress("y"))
	if !strings.Contains(m.flash, "last admin") {
		t.Errorf("flash = %q", m.flash)
	}

	m = send(m, keyPress("x"), keyPress("y"))
	if m.mode != modeClosed {
		t.Fatal("room not closed")
	}
	if _, ok := ms.Store.Room(m.roomID); ok {
		t.Fatal("room still in store")
	}
	mm, cmd := m.Update(keyPress("z"))
	_ = mm
	if cmd == nil {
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
		ms.AddMember(m.roomID, newKey(t, ""), "a-very-long-box-name-indeed", []string{"box"})
		m.refresh()
		for name, v := range map[string]string{
			"agent": m.render(),
			"boxes": send(m, keyPress("2")).render(),
			"form":  send(m, keyPress("a")).render(),
			"help":  send(m, keyPress("?")).render(),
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
	ms.AddMember(m.roomID, newKey(t, ""), "macbook", []string{"agent"})
	ms.AddMember(m.roomID, newKey(t, ""), "gpu-1", []string{"box"})
	m.refresh()
	for _, v := range []Model{m, send(m, keyPress("2")), send(m, keyPress("2"), keyPress("a")), send(m, keyPress("?"))} {
		fmt.Println(v.render())
	}
}

// Adding your own (admin) key as an agent grants the extra role instead of
// failing: one key, several roles.
func TestAddExistingKeyMergesRoles(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	room, _ := ms.Store.Room(m.roomID)
	self, _ := room.Member("admin")
	m = send(m, keyPress("a"), tea.PasteMsg{Content: self.Key + " me@laptop"},
		keyPress("tab"), keyPress("tab"), keyPress("g"), keyPress("b"), keyPress("enter")) // ☑ agent
	if m.mode != modeNormal {
		t.Fatalf("form error: %q", m.formErr)
	}
	room, _ = ms.Store.Room(m.roomID)
	if len(room.Members) != 1 {
		t.Fatalf("members = %+v", room.Members)
	}
	if mem := room.Members[0]; mem.Name != "admin" || !mem.Has("admin") || !mem.Has("agent") {
		t.Fatalf("merged member = %+v", mem)
	}
	if !strings.Contains(m.flash, "updated admin (admin+agent)") {
		t.Errorf("flash = %q", m.flash)
	}
	if v := plain(send(m, keyPress("1"))); !strings.Contains(v, "admin") || strings.Contains(v, "No agent yet") {
		t.Errorf("agent tab:\n%s", v)
	}
}

func TestAddKeyFromAnotherRoom(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	other := newKey(t, "")
	if _, err := ms.Store.CreateRoom(store.KeyString(mustParse(t, other))); err != nil {
		t.Fatal(err)
	}
	m = send(m, keyPress("a"), tea.PasteMsg{Content: other}, keyPress("tab"), keyPress("tab"), keyPress("enter"))
	if m.mode != modeAdd || !strings.Contains(m.formErr, "another room") {
		t.Fatalf("formErr = %q", m.formErr)
	}
}

func TestEditMember(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", []string{"box"})
	m.refresh()
	m = send(m, keyPress("2"), keyPress("e")) // gpu is the first row
	if m.mode != modeAdd || m.editing != "gpu" || m.focus != fieldRole {
		t.Fatalf("edit form: mode=%v editing=%q focus=%d", m.mode, m.editing, m.focus)
	}
	if v := plain(m); !strings.Contains(v, "Edit gpu") || !strings.Contains(v, "SHA256:") ||
		!strings.Contains(v, "[ ] admin") || !strings.Contains(v, "[x] box") {
		t.Errorf("edit view:\n%s", v)
	}
	// Toggle with ←/→ + space: cursor starts on admin; → agent, space; → box, space.
	m = send(m, keyPress("right"), keyPress(" "), keyPress("right"), keyPress(" "))
	if got := m.roleSet.roles(); len(got) != 1 || got[0] != "agent" {
		t.Fatalf("roles = %v", got)
	}
	m = send(m, keyPress("tab")) // → name
	if m.focus != fieldName {
		t.Fatalf("focus = %d", m.focus)
	}
	for _, r := range "-1" {
		m = send(m, keyPress(string(r)))
	}
	m = send(m, keyPress("enter"), keyPress("enter")) // name → roles → save
	room, _ := ms.Store.Room(m.roomID)
	mem, ok := room.Member("gpu-1")
	if !ok || !mem.Has("agent") || mem.Has("box") {
		t.Fatalf("edited member: %+v", room.Members)
	}

	// Renaming yourself keeps the TUI open.
	m = send(m, keyPress("j"), keyPress("e"))
	if m.editing != "admin" {
		t.Fatalf("editing %q", m.editing)
	}
	m = send(m, keyPress("tab")) // roles → name
	for _, r := range "-laptop" {
		m = send(m, keyPress(string(r)))
	}
	m = send(m, keyPress("tab"), keyPress("enter"))
	m = send(m, tickMsg(time.Now()))
	if m.mode == modeClosed || m.self != "admin-laptop" {
		t.Fatalf("after self rename: mode=%v self=%q", m.mode, m.self)
	}
}

func TestNoRolesIsAnError(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	ms.AddMember(m.roomID, newKey(t, ""), "gpu", []string{"box"})
	m.refresh()
	m = send(m, keyPress("2"), keyPress("e"), keyPress("b"), keyPress("enter")) // uncheck box
	if m.mode != modeAdd || !strings.Contains(m.formErr, "at least one role") {
		t.Fatalf("mode=%v formErr=%q", m.mode, m.formErr)
	}
}
