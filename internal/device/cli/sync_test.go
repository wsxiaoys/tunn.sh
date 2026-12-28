package cli

import (
	"strings"
	"testing"
)

func TestControlMasterArgsFor(t *testing.T) {
	t.Setenv("TUNN_RUNTIME", t.TempDir())
	wantControlPath := "ControlPath=" + ControlSocketPath()

	for _, goos := range []string{"linux", "darwin"} {
		args := strings.Join(ControlMasterArgsFor(goos, "relay.example:2222"), " ")
		for _, want := range []string{
			"-T",
			"ConnectTimeout=5",
			"ControlMaster=auto",
			wantControlPath,
			"ControlPersist=300",
			"BatchMode=yes",
			"-p 2222",
		} {
			if !strings.Contains(args, want) {
				t.Errorf("%s ControlMasterArgsFor missing %q: %s", goos, want, args)
			}
		}
		args22 := strings.Join(ControlMasterArgsFor(goos, "tunn.sh:22"), " ")
		if strings.Contains(args22, "-p ") {
			t.Errorf("%s ControlMasterArgsFor(:22) should omit -p: %s", goos, args22)
		}
	}

	winArgs := strings.Join(ControlMasterArgsFor("windows", "relay.example:2222"), " ")
	for _, banned := range []string{"ControlMaster", "ControlPath", "ControlPersist"} {
		if strings.Contains(winArgs, banned) {
			t.Errorf("windows ControlMasterArgsFor must omit %q: %s", banned, winArgs)
		}
	}
	for _, want := range []string{"-T", "ConnectTimeout=5", "BatchMode=yes", "-p 2222"} {
		if !strings.Contains(winArgs, want) {
			t.Errorf("windows ControlMasterArgsFor missing %q: %s", want, winArgs)
		}
	}
}
