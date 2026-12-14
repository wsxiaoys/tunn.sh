package tui

import (
	"strings"
	"testing"

	"tunn.sh/internal/store"
)

// A device's presence is reported online off its SSH connection: a paired app
// lives on the libtunn SSH path after pairing (the pairing socket closes right
// after welcome), and an ssh device is online while its TUI session is open.
func TestDevicePresenceFromSSH(t *testing.T) {
	t.Parallel()
	m, ms := newTestModel(t, 100, 30)
	mem, err := ms.AddDevice(m.roomID, newKey(t, ""), "app", store.KindApp)
	if err != nil {
		t.Fatal(err)
	}
	detach := ms.AttachSSH(mem.Key)
	defer detach()
	m.refresh()

	v := plain(send(m, keyPress("2")))
	if !strings.Contains(v, "app") || !strings.Contains(v, "● online") {
		t.Errorf("a device's SSH connection must read it online:\n%s", v)
	}
}
