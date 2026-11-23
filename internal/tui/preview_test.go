package tui

import (
	"fmt"
	"os"
	"testing"
)

// TestPreview prints each tab to stdout (run via `make preview`).
func TestPreview(t *testing.T) {
	if os.Getenv("PREVIEW") == "" {
		t.Skip("set PREVIEW=1")
	}
	m := newTestModel(t, 100, 28)
	for i := 0; i < 60; i++ {
		m.downHist = pushHist(m.downHist, float64((i*7919)%64000))
		m.upHist = pushHist(m.upHist, float64((i*3571)%16000))
	}
	s := NewModel(m.reg, m.fp)
	s.w, s.h = 100, 28
	for _, f := range []int{12, revealEnd} { // mid-reveal, full splash
		s.frame = f
		fmt.Println(s.render())
	}
	s.phase = phaseTransition
	for _, f := range []int{6, fadeFrames + 4} {
		s.frame = f
		fmt.Println(s.render())
	}
	fmt.Println(m.render())
	fmt.Println(press(m, "?").render())
}
