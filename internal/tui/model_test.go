package tui

import (
	"bytes"
	"image/color"
	"io"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"

	"tunn.sh/internal/registry"
)

const testKey = "SHA256:GswFiMWpA17lek5jNcqTaK3tPN1F0kHDbd6LI6t+POE"

func newTestModel(t *testing.T, width, height int) Model {
	t.Helper()
	reg := registry.New(registry.Config{
		DownBytesPerSec: 64_000,
		UpBytesPerSec:   16_000,
		MaxConns:        3,
	})
	k, ok := reg.Acquire(testKey)
	if !ok {
		t.Fatal("Acquire failed")
	}
	k.AddForward(2)

	m := NewModel(reg, k.Fingerprint)
	m.phase = phaseMain // splash has its own tests
	mm, _ := m.Update(tea.WindowSizeMsg{Width: width, Height: height})
	m = mm.(Model)

	// Two ticks with traffic in between so rates and history are populated.
	now := time.Now()
	m.sample(now)
	k.AddDown(48_000)
	k.AddUp(4_000)
	m.sample(now.Add(time.Second))
	return m
}

func press(m Model, s string) Model {
	r := []rune(s)[0]
	mm, _ := m.Update(tea.KeyPressMsg{Code: r, Text: s})
	return mm.(Model)
}

func plain(m Model) string { return ansi.Strip(m.render()) }

// lineWith reports whether some line contains all parts.
func lineWith(v string, parts ...string) bool {
	for _, line := range strings.Split(v, "\n") {
		ok := true
		for _, p := range parts {
			ok = ok && strings.Contains(line, p)
		}
		if ok {
			return true
		}
	}
	return false
}

// Bubble Tea renders View itself; a "\r" would make its erase-to-EOL wipe the
// line just drawn (a blank screen in the MVP).
func TestViewUsesLFOnly(t *testing.T) {
	m := newTestModel(t, 120, 40)
	for _, v := range []string{m.render(), press(m, "?").render()} {
		if strings.ContainsRune(v, '\r') {
			t.Fatal("view contains a carriage return")
		}
	}
}

// The frame fills the alt screen exactly and never exceeds the terminal.
func TestViewFitsTerminal(t *testing.T) {
	for _, sz := range [][2]int{{40, 30}, {60, 30}, {80, 24}, {100, 40}, {200, 60}} {
		w, h := sz[0], sz[1]
		m := newTestModel(t, w, h)
		for name, v := range map[string]string{"dashboard": m.render(), "help": press(m, "?").render()} {
			lines := strings.Split(v, "\n")
			if len(lines) != h {
				t.Errorf("%dx%d %s: %d lines, want %d", w, h, name, len(lines), h)
			}
			for i, line := range lines {
				if got := lipgloss.Width(line); got > w {
					t.Errorf("%dx%d %s: line %d is %d cols", w, h, name, i, got)
				}
			}
		}
	}
}

// The frame is horizontally centered: equal left/right margins (±1).
func TestFrameCentered(t *testing.T) {
	v := plain(newTestModel(t, 120, 40))
	for _, line := range strings.Split(v, "\n") {
		if strings.Contains(line, "┌") {
			l := len(line) - len(strings.TrimLeft(line, " "))
			r := len(line) - len(strings.TrimRight(line, " "))
			if d := l - r; d < -1 || d > 1 {
				t.Fatalf("header not centered: left %d right %d", l, r)
			}
			return
		}
	}
	t.Fatal("no header found")
}

func TestDashboard(t *testing.T) {
	v := plain(newTestModel(t, 100, 40))
	for _, want := range [][]string{
		{"tunn.sh", "▸ overview", "connections"},
		{"● tunneling", "2 streams", "1/3 ssh", "up ", "? help", "q quit"},
		{"↓ download", "48 KB/s / 64 KB/s"},
		{"↑ upload", "4 KB/s / 16 KB/s"},
		{"█", "75%"},
		{"? help", "tab views", "q quit"},
	} {
		if !lineWith(v, want...) {
			t.Errorf("dashboard: %q not on one line:\n%s", want, v)
		}
	}
}

// One key is one user: the screen is only about you. Connection info appears
// exactly once (the footer), and nothing refers to keys or other users.
func TestNoDuplicationOrKeyConcept(t *testing.T) {
	m := newTestModel(t, 100, 40)
	for name, v := range map[string]string{"dashboard": plain(m), "help": plain(press(m, "?"))} {
		for _, word := range []string{"streams", "/3 ssh"} {
			if c := strings.Count(v, word); c != 1 {
				t.Errorf("%s: %q appears %d times, want once", name, word, c)
			}
		}
		for _, banned := range []string{"KEY", "keys", "per key", "(you)", "CONNS"} {
			if strings.Contains(v, banned) {
				t.Errorf("%s: mentions %q", name, banned)
			}
		}
	}
}

// Other users' traffic never shows up on your screen.
func TestOnlyYourTraffic(t *testing.T) {
	m := newTestModel(t, 100, 40)
	other, _ := m.reg.Acquire("SHA256:someone-else")
	other.AddForward(5)
	other.AddDown(1_000_000)
	m.sample(m.lastAt.Add(time.Second))
	v := plain(m)
	if !lineWith(v, "2 streams") || strings.Contains(v, "someone") || strings.Contains(v, "7 streams") {
		t.Errorf("view leaked another user's state:\n%s", v)
	}
	if m.downRate != 0 {
		t.Errorf("downRate = %v, want 0 (only the other user downloaded)", m.downRate)
	}
}

func TestHelpToggle(t *testing.T) {
	m := newTestModel(t, 100, 40)
	h := press(m, "?")
	v := plain(h)
	if !lineWith(v, "proxy only", "ssh -N -D") || !lineWith(v, "download", "64 KB/s") || !lineWith(v, "esc back") {
		t.Errorf("help:\n%s", v)
	}
	if lineWith(v, "↓ download") {
		t.Error("help should replace the meters")
	}
	mm, _ := h.Update(tea.KeyPressMsg{Code: tea.KeyEscape})
	if mm.(Model).showHelp || press(h, "?").showHelp {
		t.Error("esc / ? should close help")
	}
}

// Styling is present and degrades cleanly when Bubble Tea downsamples for a
// colorless client.
func TestViewEmitsColor(t *testing.T) {
	v := newTestModel(t, 100, 40).render()
	if !strings.Contains(v, "\x1b[") {
		t.Fatal("view has no ANSI styling")
	}
	var buf bytes.Buffer
	w := &colorprofile.Writer{Forward: &buf, Profile: colorprofile.NoTTY}
	if _, err := io.WriteString(w, v); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(buf.String(), "\x1b[") {
		t.Error("NoTTY output still contains ANSI escapes")
	}
}

func TestViewIsAltScreen(t *testing.T) {
	if v := newTestModel(t, 100, 40).View(); !v.AltScreen {
		t.Error("view should request the alt screen")
	}
}

func TestLightBackgroundSwitchesTheme(t *testing.T) {
	m := newTestModel(t, 100, 40)
	dark := m.render()
	mm, _ := m.Update(tea.BackgroundColorMsg{Color: color.White})
	if mm.(Model).dark || mm.(Model).render() == dark {
		t.Error("light background did not switch the theme")
	}
}

// The transition is calm: the logo fades in place (no extra shapes), then the
// dashboard opens from the middle; it never draws anything the final
// dashboard doesn't have.
func TestTransition(t *testing.T) {
	reg := registry.New(registry.Config{MaxConns: 1})
	m := NewModel(reg, testKey)
	m.w, m.h, m.phase = 100, 30, phaseTransition
	final := plain(func() Model { f := m; f.phase = phaseMain; return f }())
	finalLines := strings.Split(final, "\n")
	for f := 0; f < transitionFrames; f++ {
		m.frame = f
		v := plain(m)
		for _, box := range []string{"┏", "╭", "┃"} {
			if strings.Contains(v, box) {
				t.Fatalf("frame %d draws %q", f, box)
			}
		}
		if f < fadeFrames {
			if !strings.Contains(v, "████████╗") {
				t.Fatalf("frame %d: logo missing during fade", f)
			}
			continue
		}
		for y, l := range strings.Split(v, "\n") {
			if strings.TrimSpace(l) != "" && l != finalLines[y] {
				t.Fatalf("frame %d row %d differs from the dashboard:\n%q\n%q", f, y, l, finalLines[y])
			}
		}
	}
	// Last frame is the full dashboard.
	m.frame = transitionFrames - 1
	if plain(m) != final {
		t.Error("transition does not end on the dashboard")
	}
}

func TestSplashStartsAndAutoAdvances(t *testing.T) {
	reg := registry.New(registry.Config{MaxConns: 1})
	m := NewModel(reg, testKey)
	mm, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	m = mm.(Model)
	if m.phase != phaseSplash {
		t.Fatal("should start on the splash")
	}
	seen := map[phase]bool{}
	for i := 0; i < holdEnd+transitionFrames+5 && m.phase != phaseMain; i++ {
		seen[m.phase] = true
		v := m.render()
		lines := strings.Split(v, "\n")
		if len(lines) != 30 {
			t.Fatalf("phase %d frame %d: %d lines, want 30", m.phase, m.frame, len(lines))
		}
		for _, l := range lines {
			if w := lipgloss.Width(l); w > 100 {
				t.Fatalf("phase %d frame %d: line %d cols wide", m.phase, m.frame, w)
			}
		}
		mm, _ = m.Update(animMsg{})
		m = mm.(Model)
	}
	if m.phase != phaseMain || !seen[phaseSplash] || !seen[phaseTransition] {
		t.Fatalf("timeline did not run splash → tunnel → main (ended in %d)", m.phase)
	}
}

func TestSplashShowsLogo(t *testing.T) {
	reg := registry.New(registry.Config{MaxConns: 1})
	m := NewModel(reg, testKey)
	m.w, m.h, m.frame = 100, 30, revealEnd
	v := plain(m)
	if !strings.Contains(v, "████████╗██╗   ██╗███╗   ██╗") || strings.Contains(v, "egress") {
		t.Errorf("splash should show only the logo:\n%s", v)
	}
	m.w = 40 // narrow: plain wordmark instead of the big logo
	if v := plain(m); !strings.Contains(v, "tunn.sh") || strings.Contains(v, "███") {
		t.Errorf("narrow splash:\n%s", v)
	}
}

func TestKeySkipsIntro(t *testing.T) {
	reg := registry.New(registry.Config{MaxConns: 1})
	m := press(NewModel(reg, testKey), "x")
	if m.phase != phaseTransition {
		t.Fatal("key on splash should start the transition")
	}
	if m = press(m, "x"); m.phase != phaseMain {
		t.Fatal("key in transition should land on the dashboard")
	}
	// q still quits from the splash.
	if _, cmd := NewModel(reg, testKey).Update(tea.KeyPressMsg{Code: 'q', Text: "q"}); cmd == nil {
		t.Fatal("q on splash should quit")
	}
}

func TestConnectionsTab(t *testing.T) {
	m := newTestModel(t, 100, 40)
	k, _ := m.reg.Get(testKey)
	gh := k.OpenDest("github.com")
	gh.AddDown(30_000)
	gh.AddUp(1_000)
	ex := k.OpenDest("example.com")
	ex.AddDown(500)
	ex.Close()
	m.sample(m.lastAt.Add(time.Second))

	if v := plain(m); !lineWith(v, "tunn.sh", "▸ overview", "connections") || strings.Contains(v, "github.com") {
		t.Errorf("overview should show tabs but no hosts:\n%s", v)
	}
	pressTab := func(m Model, mod tea.KeyMod) Model {
		mm, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyTab, Mod: mod})
		return mm.(Model)
	}
	d := pressTab(m, 0)
	if d.tab != tabConnections || pressTab(d, 0).tab != tabOverview || pressTab(m, tea.ModShift).tab != tabConnections {
		t.Fatal("tab / shift+tab should cycle views")
	}
	if h := pressTab(press(m, "?"), 0); h.showHelp || h.tab != tabConnections {
		t.Fatal("tab should leave help")
	}
	if press(m, "c").tab != tabOverview {
		t.Fatal("letter keys should not switch views")
	}
	v := plain(d)
	for _, want := range [][]string{
		{"overview", "▸ connections"},
		{"HOST", "LIVE", "↓ NOW", "↓ TOTAL", "↑ TOTAL"},
		{"● github.com", "1", "30 KB/s", "30.0 KB", "1.0 KB"},
		{"example.com", "0", "500 B"},
		{"2 hosts"},
	} {
		if !lineWith(v, want...) {
			t.Errorf("connections: %q not on one line:\n%s", want, v)
		}
	}
	if strings.Index(v, "github.com") > strings.Index(v, "example.com") {
		t.Error("busiest host should be listed first")
	}
	for _, sz := range [][2]int{{40, 30}, {60, 30}, {80, 24}} {
		dm := d
		dm.w, dm.h = sz[0], sz[1]
		lines := strings.Split(dm.render(), "\n")
		if len(lines) != sz[1] {
			t.Errorf("%v: %d lines", sz, len(lines))
		}
		for i, l := range lines {
			if lipgloss.Width(l) > sz[0] {
				t.Errorf("%v: line %d is %d cols", sz, i, lipgloss.Width(l))
			}
		}
	}
}
