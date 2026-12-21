package main

import (
	"bytes"
	"strings"
	"testing"

	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

func TestConnectPersistFlags(t *testing.T) {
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

	t.Run("system and session mutually exclusive", func(t *testing.T) {
		connectGOOS = "windows"
		var stderr bytes.Buffer
		if code := runConnect([]string{"--system", "--session"}, &stderr); code != exitUsage {
			t.Fatalf("code = %d, want %d; stderr=%q", code, exitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), "cannot be used together") {
			t.Errorf("stderr = %q, want mutual-exclusion error", stderr.String())
		}
	})

	t.Run("system rejected on non-Windows", func(t *testing.T) {
		connectGOOS = "linux"
		var stderr bytes.Buffer
		if code := runConnect([]string{"--system"}, &stderr); code != exitUsage {
			t.Fatalf("code = %d, want %d; stderr=%q", code, exitUsage, stderr.String())
		}
		if !strings.Contains(stderr.String(), "only supported on Windows") {
			t.Errorf("stderr = %q, want Windows-only error", stderr.String())
		}
	})

	t.Run("windows skips shell picker and forwards persist mode", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			args    []string
			want    node.PersistMode
			sysRes  bool
			wantMsg string
		}{
			{"auto", []string{"--relay", ""}, node.PersistAuto, false, "starts at login"},
			{"system", []string{"--relay", "", "--system"}, node.PersistSystem, true, "starts at boot"},
			{"session", []string{"--relay", "", "--session"}, node.PersistSession, false, "starts at login"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				connectGOOS = "windows"
				shellCalled := false
				chooseShell = func(string) (string, bool, error) {
					shellCalled = true
					return "", false, nil
				}
				chooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
					p.SSHConfig = false
					p.Skill = false
					return p, false, false, nil
				}
				var gotCfg node.Config
				installDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
					gotCfg = cfg
					return node.InstallResult{Path: `C:\state\tunn-node.task.xml`, System: tc.sysRes}, nil
				}
				var stderr bytes.Buffer
				if code := runConnect(tc.args, &stderr); code != 0 {
					t.Fatalf("code = %d, stderr=%q", code, stderr.String())
				}
				if shellCalled {
					t.Error("chooseShell should be skipped on Windows")
				}
				if gotCfg.Persist != tc.want {
					t.Errorf("cfg.Persist = %q, want %q", gotCfg.Persist, tc.want)
				}
				if !strings.Contains(stderr.String(), tc.wantMsg) {
					t.Errorf("stderr missing %q:\n%s", tc.wantMsg, stderr.String())
				}
				if !strings.Contains(stderr.String(), "connect --ps1") {
					t.Errorf("Windows reinstall hint missing connect --ps1:\n%s", stderr.String())
				}
			})
		}
	})
}
