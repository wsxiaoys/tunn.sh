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
	for _, tb := range []string{"d", "k", "?"} {
		if v := press(newTestModel(t, 120, 40), tb).render(); strings.ContainsRune(v, '\r') {
			t.Fatalf("tab %s: view contains a carriage return", tb)
		}
	}
}

// The frame fills the alt screen exactly and never exceeds the terminal.
func TestViewFitsTerminal(t *testing.T) {
	for _, sz := range [][2]int{{40, 30}, {60, 30}, {80, 24}, {100, 40}, {200, 60}} {
		w, h := sz[0], sz[1]
		for _, tb := range []string{"d", "k", "?"} {
			v := press(newTestModel(t, w, h), tb).render()
			lines := strings.Split(v, "\n")
			if len(lines) != h {
				t.Errorf("%dx%d tab %s: %d lines, want %d", w, h, tb, len(lines), h)
			}
			for i, line := range lines {
				if got := lipgloss.Width(line); got > w {
					t.Errorf("%dx%d tab %s: line %d is %d cols", w, h, tb, i, got)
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
				t.Fatalf("tab bar not centered: left %d right %d", l, r)
			}
			return
		}
	}
	t.Fatal("no tab bar found")
}

func TestDashboard(t *testing.T) {
	v := plain(newTestModel(t, 100, 40))
	for _, want := range [][]string{
		{"tunn.sh", "d dashboard", "k keys", "? help"},
		{"↓ download", "48 KB/s / 64 KB/s"},
		{"↑ upload", "4 KB/s / 16 KB/s"},
		{"█", "75%"},
		{"● tunneling"},
		{"GswFiMWpA17l", "1/3 ssh", "2 streams"},
	} {
		if !lineWith(v, want...) {
			t.Errorf("dashboard: %q not on one line:\n%s", want, v)
		}
	}
	// No duplicated per-key table on the dashboard.
	if strings.Contains(v, "CONNS") {
		t.Error("dashboard should not include the keys table")
	}
}

func TestTabs(t *testing.T) {
	m := newTestModel(t, 100, 40)
	if v := plain(press(m, "k")); !lineWith(v, "KEY", "CONNS", "STREAMS") || !lineWith(v, "GswFiMWpA17l", "(you)", "48 KB/s") {
		t.Errorf("keys tab:\n%s", v)
	}
	if v := plain(press(m, "?")); !lineWith(v, "proxy only", "ssh -N -D") || !lineWith(v, "download cap", "64 KB/s") {
		t.Errorf("help tab:\n%s", v)
	}
	// tab cycles dashboard → keys → help → dashboard.
	mm, _ := m.Update(tea.KeyPressMsg{Code: tea.KeyTab})
	if mm.(Model).tab != tabKeys {
		t.Error("tab did not advance")
	}
	if press(press(m, "?"), "d").tab != tabDashboard {
		t.Error("d did not return to dashboard")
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

// The tunnel stays within the centered tunnelScale portion of the screen.
func TestTunnelIsInset(t *testing.T) {
	reg := registry.New(registry.Config{MaxConns: 1})
	m := NewModel(reg, testKey)
	m.w, m.h, m.phase = 100, 30, phaseTunnel
	for f := 0; f < tunnelFrames; f++ {
		m.frame = f
		lines := strings.Split(plain(m), "\n")
		for y, l := range lines {
			if y < 4 || y >= len(lines)-4 {
				if strings.TrimSpace(l) != "" {
					t.Fatalf("frame %d: tunnel drawn on edge row %d: %q", f, y, l)
				}
			}
			if strings.TrimSpace(l[:min(len(l), 10)]) != "" {
				t.Fatalf("frame %d: tunnel drawn in left margin on row %d", f, y)
			}
		}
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
	for i := 0; i < holdEnd+tunnelFrames+5 && m.phase != phaseMain; i++ {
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
	if m.phase != phaseMain || !seen[phaseSplash] || !seen[phaseTunnel] {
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
	if m.phase != phaseTunnel {
		t.Fatal("key on splash should start the tunnel")
	}
	if m = press(m, "x"); m.phase != phaseMain {
		t.Fatal("key in tunnel should land on the dashboard")
	}
	// q still quits from the splash.
	if _, cmd := NewModel(reg, testKey).Update(tea.KeyPressMsg{Code: 'q', Text: "q"}); cmd == nil {
		t.Fatal("q on splash should quit")
	}
}
