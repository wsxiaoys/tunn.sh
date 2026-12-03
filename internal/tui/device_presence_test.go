package tui

import (
	"strings"
	"testing"
)

// A device's presence is reported online off an SSH connection too, not only
// the relay socket: a paired app lives on the libtunn SSH path after pairing
// (it closes the control socket), and an ssh device is online while its TUI
// session is open.
func TestDevicePresenceFromSSH(t *testing.T) {
	m, ms := newTestModel(t, 100, 30)
	mem, err := ms.AddDevice(m.roomID, newKey(t, ""), "app")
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
