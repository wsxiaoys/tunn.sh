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
	s := NewModel(m.reg, m.key)
	s.w, s.h = 100, 28
	for _, f := range []int{12, revealEnd} { // mid-reveal, full splash
		s.frame = f
		fmt.Println(s.render())
	}
	s.phase = phaseTunnel
	for _, f := range []int{4, 12} {
		s.frame = f
		fmt.Println(s.render())
	}
	for _, tb := range []string{"d", "k", "?"} {
		fmt.Println(press(m, tb).render())
	}
}
