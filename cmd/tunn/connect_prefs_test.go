//go:build unix

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/sshconfig"
)

func TestConnectRespectsSetupPrefsAndCancel(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfgPath := filepath.Join(home, ".ssh", "config")

	origShell, origSetup, origDaemon := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon
	t.Cleanup(func() {
		appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon = origShell, origSetup, origDaemon
	})

	daemonCalls := 0
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}
	appDeps.ChooseShell = func(string) (string, bool, error) {
		return "", true, nil
	}

	// 1. Cancel at setup checklist -> exits non-zero before modifying anything or installing daemon.
	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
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
	appDeps.ChooseSetup = func(prefs.Prefs, setupContext) (prefs.Prefs, bool, bool, error) {
		return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: false}, true, false, nil
	}
	errb.Reset()
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("connect opt-out exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if daemonCalls != 1 {
		t.Errorf("installDaemon calls = %d, want 1", daemonCalls)
	}
	if b, _ := os.ReadFile(cfgPath); strings.Contains(string(b), sshconfig.IncludeLine) || strings.Contains(string(b), sshconfig.IncludeDirective(cfgPath)) || strings.Contains(string(b), sshconfig.BlockStart) {
		t.Errorf("connect with SSHConfig=false left managed include/block behind:\n%s", string(b))
	}
	if _, err := os.Stat(sshconfig.IncludePath(cfgPath)); !os.IsNotExist(err) {
		t.Errorf("connect with SSHConfig=false left include file behind: %v", err)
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
	wantPrefs := prefs.Prefs{
		Node: prefs.NodePrefs{
			Enabled:   true,
			Shell:     "zsh",
			PeerRelay: true,
			MDNS:      true,
		},
	}
	if err != nil || !reflect.DeepEqual(gotPrefs, wantPrefs) {
		t.Fatalf("saved prefs = %+v, err=%v; want %+v", gotPrefs, err, wantPrefs)
	}
}

func TestConnectRefusesEncryptedIdentity(t *testing.T) {
	statusEnv(t)
	t.Setenv("SSH_AUTH_SOCK", "")

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TUNN_SSH", "ssh -i "+keyPath)

	origShell, origSetup, origDaemon := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon
	t.Cleanup(func() {
		appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon = origShell, origSetup, origDaemon
	})
	daemonCalls := 0
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}
	appDeps.ChooseShell = func(string) (string, bool, error) {
		return "", true, nil
	}
	appDeps.ChooseSetup = func(prefs.Prefs, setupContext) (prefs.Prefs, bool, bool, error) {
		return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: false}, true, false, nil
	}

	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != exitErr {
		t.Fatalf("connect exit = %d, want %d (stderr %q)", code, exitErr, errb.String())
	}
	if daemonCalls != 0 {
		t.Errorf("installDaemon called %d times, want 0", daemonCalls)
	}
	want := (&ssh443.PassphraseProtectedError{Path: keyPath}).Error()
	if !strings.Contains(errb.String(), want) {
		t.Errorf("stderr = %q, want %q", errb.String(), want)
	}
}

func TestConnectPersistsSSH443FromEnv(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")

	origShell, origSetup, origDaemon := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon
	t.Cleanup(func() {
		appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon = origShell, origSetup, origDaemon
	})

	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}
	appDeps.ChooseShell = func(string) (string, bool, error) {
		return "", true, nil
	}
	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		// Pass through initial prefs (disabling SSHConfig/Skill to avoid touching ~/.ssh/config).
		initial.SSHConfig = false
		initial.Skill = false
		return initial, false, false, nil
	}

	// 1. TUNN_SSH_443=1 persists SSH443=true and reports it in the summary.
	t.Setenv("TUNN_SSH_443", "1")
	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("connect (1) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if !strings.Contains(errb.String(), "ssh 443      always") {
		t.Errorf("connect stderr missing ssh 443 summary:\n%s", errb.String())
	}
	got, err := prefs.Load(dataDir)
	if err != nil || !got.SSH443 {
		t.Fatalf("saved prefs = %+v, err=%v; want SSH443=true", got, err)
	}

	// 2. Re-running with TUNN_SSH_443 unset preserves SSH443=true.
	t.Setenv("TUNN_SSH_443", "")
	errb.Reset()
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("connect (unset) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	got, err = prefs.Load(dataDir)
	if err != nil || !got.SSH443 {
		t.Fatalf("saved prefs after unset re-run = %+v, err=%v; want SSH443=true", got, err)
	}

	// 3. Re-running with TUNN_SSH_443=off clears SSH443 back to false.
	t.Setenv("TUNN_SSH_443", "off")
	errb.Reset()
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("connect (off) exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if strings.Contains(errb.String(), "ssh 443") {
		t.Errorf("off re-run stderr should omit ssh 443 line:\n%s", errb.String())
	}
	got, err = prefs.Load(dataDir)
	if err != nil || got.SSH443 {
		t.Fatalf("saved prefs after off re-run = %+v, err=%v; want SSH443=false", got, err)
	}
}

func TestConnectForegroundSkipsInstallAndPrefs(t *testing.T) {
	for _, flagName := range []string{"-f", "--foreground"} {
		t.Run(flagName, func(t *testing.T) {
			home, _ := statusEnv(t)
			dataDir := filepath.Join(home, "data")
			cfgPath := filepath.Join(home, ".ssh", "config")

			origShell, origSetup, origDaemon, origRunNode := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.Daemon.RunNode
			t.Cleanup(func() {
				appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.Daemon.RunNode = origShell, origSetup, origDaemon, origRunNode
			})

			shellCalls, setupCalls, daemonCalls, runCalls := 0, 0, 0, 0
			appDeps.ChooseShell = func(string) (string, bool, error) {
				shellCalls++
				return "", true, nil
			}
			appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
				setupCalls++
				return initial, true, false, nil
			}
			appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
				daemonCalls++
				return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
			}
			var gotCfg node.Config
			appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
				runCalls++
				gotCfg = cfg
				return nil
			}

			var out, errb strings.Builder
			if code := run([]string{"connect", flagName, "--relay", "example.com:2222", "--shell", "zsh", "--peer-relay=false"}, &out, &errb); code != 0 {
				t.Fatalf("connect %s exit = %d, want 0 (stderr=%q)", flagName, code, errb.String())
			}
			if shellCalls != 0 {
				t.Errorf("chooseShell called %d times, want 0", shellCalls)
			}
			if setupCalls != 0 {
				t.Errorf("chooseSetup called %d times, want 0", setupCalls)
			}
			if daemonCalls != 0 {
				t.Errorf("installDaemon called %d times, want 0", daemonCalls)
			}
			if runCalls != 1 {
				t.Fatalf("runNode called %d times, want 1", runCalls)
			}
			if gotCfg.Server != "example.com:2222" || gotCfg.Shell != "zsh" || !gotCfg.NoRelay {
				t.Errorf("runNode cfg = %+v, want Server=example.com:2222 Shell=zsh NoRelay=true", gotCfg)
			}
			if _, err := os.Stat(prefs.Path(dataDir)); !os.IsNotExist(err) {
				t.Errorf("connect %s created prefs.json (stat err = %v)", flagName, err)
			}
			if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
				t.Errorf("connect %s created %s on a fresh machine (stat err = %v)", flagName, cfgPath, err)
			}
		})
	}
}

func TestConnectAndInstallPreserveConcurrentPrefsDuringPrompt(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")

	origShell, origSetup, origDaemon, origWarm := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.WarmSignal
	t.Cleanup(func() {
		appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.WarmSignal = origShell, origSetup, origDaemon, origWarm
	})

	appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		return node.InstallResult{Path: "/tmp/tunn.service"}, nil
	}
	appDeps.WarmSignal = func(context.Context, string) error { return nil }

	// Simulate another process (e.g. live daemon handling WebUI toggle) updating
	// Device/Web/PanelPort in prefs.json while the user sits inside chooseSetup.
	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		if _, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
			cur.Device.Enabled = true
			cur.PanelPort = 23879
			cur.Web.Enabled = true
			cur.Web.Rewrite = map[string]bool{"vite.tunn:5173": true}
			return nil
		}); err != nil {
			t.Errorf("concurrent prefs.Update failed: %v", err)
		}
		initial.SSHConfig = false
		initial.Skill = false
		initial.AutoUpdate = true
		return initial, true, false, nil
	}

	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("connect exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	got, err := prefs.Load(dataDir)
	if err != nil {
		t.Fatalf("prefs.Load after connect: %v", err)
	}
	if !got.Node.Enabled || got.Node.Shell != "zsh" ||
		!got.Device.Enabled || got.PanelPort != 23879 ||
		!got.Web.Enabled || !got.Web.Rewrite["vite.tunn:5173"] {
		t.Fatalf("connect clobbered concurrent prefs: %+v", got)
	}

	// Same check for runInstall: mutates only setup fields, preserving Node/Device/Web/PanelPort.
	appDeps.ChooseSetup = func(initial prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		if _, err := prefs.Update(dataDir, func(cur *prefs.Prefs) error {
			cur.Relay = "relay.example.test:2222"
			return nil
		}); err != nil {
			t.Errorf("concurrent prefs.Update during install failed: %v", err)
		}
		initial.SSHConfig = false
		initial.Skill = false
		initial.AutoUpdate = false
		return initial, true, false, nil
	}
	errb.Reset()
	if code := run([]string{"install"}, &out, &errb); code != 0 {
		t.Fatalf("install exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	got, err = prefs.Load(dataDir)
	if err != nil {
		t.Fatalf("prefs.Load after install: %v", err)
	}
	if got.AutoUpdate || got.Relay != "relay.example.test:2222" ||
		!got.Node.Enabled || !got.Device.Enabled || got.PanelPort != 23879 || !got.Web.Enabled {
		t.Fatalf("install clobbered concurrent prefs: %+v", got)
	}
}
