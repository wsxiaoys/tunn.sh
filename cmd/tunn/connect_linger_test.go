package main

import (
	"bytes"
	"strings"
	"testing"

	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

func TestConnectStartupDescription(t *testing.T) {
	origGOOS := connectGOOS
	origInstall := installDaemon
	origChooseShell := chooseShell
	origChooseSetup := chooseSetup
	t.Cleanup(func() {
		connectGOOS = origGOOS
		installDaemon = origInstall
		chooseShell = origChooseShell
		chooseSetup = origChooseSetup
	})

	t.Setenv("TUNN_DATA", t.TempDir())
	t.Setenv("TUNN_STATE", t.TempDir())
	t.Setenv("TUNN_CACHE", t.TempDir())

	chooseShell = func(string) (string, bool, error) {
		return "", true, nil
	}
	chooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		p.SSHConfig = false
		p.Skill = false
		return p, false, false, nil
	}

	for _, tc := range []struct {
		name   string
		goos   string
		res    node.InstallResult
		want   string
		forbid []string
	}{
		{
			name: "linux linger enabled",
			goos: "linux",
			res: node.InstallResult{
				Path:   "/home/testuser/.config/systemd/user/tunn.service",
				Linger: true,
			},
			want: "starts at boot · survives sign-out · reconnects automatically",
		},
		{
			name: "linux linger unknown",
			goos: "linux",
			res: node.InstallResult{
				Path:   "/home/testuser/.config/systemd/user/tunn.service",
				Linger: false,
			},
			want:   "starts at login · reconnects automatically",
			forbid: []string{"survives sign-out", "stops when you log out"},
		},
		{
			name: "linux linger disabled",
			goos: "linux",
			res: node.InstallResult{
				Path:           "/home/testuser/.config/systemd/user/tunn.service",
				LingerDisabled: true,
			},
			want:   "starts at login · stops when you log out · reconnects automatically",
			forbid: []string{"survives sign-out"},
		},
		{
			name: "windows system task unchanged",
			goos: "windows",
			res: node.InstallResult{
				Path:   `C:\state\tunn-node.task.xml`,
				System: true,
			},
			want: "starts at boot · survives sign-out · reconnects automatically",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connectGOOS = tc.goos
			installDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
				return tc.res, nil
			}
			var stderr bytes.Buffer
			if code := runConnect([]string{"--relay", ""}, &stderr); code != 0 {
				t.Fatalf("code = %d, stderr=%q", code, stderr.String())
			}
			out := stderr.String()
			if !strings.Contains(out, tc.want) {
				t.Errorf("stderr missing %q:\n%s", tc.want, out)
			}
			for _, f := range tc.forbid {
				if strings.Contains(out, f) {
					t.Errorf("stderr unexpectedly contains %q:\n%s", f, out)
				}
			}
		})
	}
}
