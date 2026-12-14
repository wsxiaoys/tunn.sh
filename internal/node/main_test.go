package node

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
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
