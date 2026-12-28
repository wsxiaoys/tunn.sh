package muxer

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// Scrub host muxer environment markers (e.g. REX_SERVER / REX_BLOCK when
	// tests run inside a live Rex terminal) so plain-shell unit tests never
	// pick up the developer's host muxer. Tests that exercise hostEnv
	// detection override environ via withEnviron explicitly.
	for _, p := range muxers {
		for _, k := range p.hostEnv {
			_ = os.Unsetenv(k)
		}
	}
	os.Exit(m.Run())
}
