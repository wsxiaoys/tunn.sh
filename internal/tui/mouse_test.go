package tui

import (
	"testing"

	tea "charm.land/bubbletea/v2"

	"tunn.sh/internal/pair"
)

// The mouse is only taken while the list is on screen. With mouse reporting on
// the terminal hands the program every drag, so nothing can be selected — and
// the one thing an admin must select out of the TUI is the pairing link. A
// dialog has nothing to scroll, so it gives the mouse back.
func TestMouseOnlyOnTheList(t *testing.T) {
	t.Parallel()
	m, _ := newTestModel(t, 100, 40)
	m = m.WithPairing(pair.New(), func(s string) string { return "https://app.example/pair#t=" + s }).
		WithBrowser(true)

	if got := m.View().MouseMode; got != tea.MouseModeCellMotion {
		t.Fatalf("list: mouse = %v, want cell motion", got)
	}
	// A dialog: the add-device choice and then the pairing page itself.
	if got := send(m, keyPress("2"), keyPress("a")).View().MouseMode; got != tea.MouseModeNone {
		t.Fatalf("add-device dialog: mouse = %v, want none", got)
	}
	pairPage := send(m, keyPress("2"), keyPress("a"), keyPress("2"))
	if got := pairPage.View().MouseMode; got != tea.MouseModeNone {
		t.Fatalf("pair page: mouse = %v, want none", got)
	}
	if got := send(pairPage, keyPress("esc")).View().MouseMode; got != tea.MouseModeCellMotion {
		t.Fatalf("after esc: mouse = %v, want cell motion", got)
	}
	// The filter keeps the list on screen, so it keeps the mouse.
	if got := send(m, keyPress("/")).View().MouseMode; got != tea.MouseModeCellMotion {
		t.Fatalf("filter: mouse = %v, want cell motion", got)
	}
}
