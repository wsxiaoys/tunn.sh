//go:build unix

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/sshconfig"
)

func TestConnectRespectsSetupPrefsAndCancel(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfgPath := filepath.Join(home, ".ssh", "config")

	origShell, origSetup, origDaemon := chooseShell, chooseSetup, installDaemon
	t.Cleanup(func() {
		chooseShell, chooseSetup, installDaemon = origShell, origSetup, origDaemon
	})

	daemonCalls := 0
	installDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}
	chooseShell = func(string) (string, bool, error) {
		return "", true, nil
	}

	// 1. Cancel at setup checklist -> exits non-zero before modifying anything or installing daemon.
	chooseSetup = func(initial prefs.Prefs) (prefs.Prefs, bool, bool, error) {
		return initial, true, true, nil
	}
	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != exitErr {
		t.Fatalf("cancelled connect exit = %d, want %d", code, exitErr)
	}
	if !strings.Contains(errb.String(), "tunn.sh: cancelled") {
		t.Errorf("stderr = %q, want cancelled", errb.String())
	}
	if daemonCalls != 0 {
		t.Errorf("installDaemon called %d times on cancel, want 0", daemonCalls)
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Errorf("cancelled connect created %s", cfgPath)
	}
	if _, err := os.Stat(prefs.Path(dataDir)); !os.IsNotExist(err) {
		t.Errorf("cancelled connect created prefs.json")
	}

	// 2. Pre-install ssh config + skill, then run connect with SSHConfig=false, Skill=false, AutoUpdate=false.
	if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	if err := skill.Install("# old skill\n"); err != nil {
		t.Fatal(err)
	}
	chooseSetup = func(prefs.Prefs) (prefs.Prefs, bool, bool, error) {
		return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: false}, true, false, nil
	}
	errb.Reset()
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("connect opt-out exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if daemonCalls != 1 {
		t.Errorf("installDaemon calls = %d, want 1", daemonCalls)
	}
	if b, _ := os.ReadFile(cfgPath); strings.Contains(string(b), sshconfig.BlockStart) {
		t.Errorf("connect with SSHConfig=false left managed block behind:\n%s", string(b))
	}
	if _, err := os.Lstat(filepath.Join(home, ".agents", "skills", "tunn")); !os.IsNotExist(err) {
		t.Errorf("connect with Skill=false left skill behind: %v", err)
	}
	for _, want := range []string{
		"ssh config   removed",
		"agent skill  removed",
		"auto update  off",
	} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("connect stderr missing %q:\n%s", want, errb.String())
		}
	}
	gotPrefs, err := prefs.Load(dataDir)
	if err != nil || gotPrefs != (prefs.Prefs{}) {
		t.Fatalf("saved prefs = %+v, err=%v", gotPrefs, err)
	}
}
