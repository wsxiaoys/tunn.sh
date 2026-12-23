package node

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	// Scrub host muxer environment markers (e.g. REX_SERVER / REX_BLOCK when
	// tests run inside a live Rex terminal) so plain-shell unit tests never
	// pick up the developer's host muxer. Tests that exercise Rex override the
	// muxer environment via withEnviron explicitly.
	_ = os.Unsetenv("REX_SERVER")
	_ = os.Unsetenv("REX_BLOCK")

	// An upgrade refreshes the node's persisted user service; point the lookup at
	// a scratch home so no unit test can touch the developer's real systemd /
	// launchd config.
	dir, err := os.MkdirTemp("", "tunn-node-home")
	if err != nil {
		panic(err)
	}
	userHomeDir = func() (string, error) { return dir, nil }
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
