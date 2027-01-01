//go:build unix

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/flock"
	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/sshconfig"
)

func stubConnectNoop(t *testing.T) *int {
	t.Helper()
	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}
	daemonCalls := 0
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}
	appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
	appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		p.SSHConfig = false
		p.Skill = false
		return p, false, false, nil
	}
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}
	return &daemonCalls
}

func TestConnectRespectsSetupPrefsAndCancel(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfgPath := filepath.Join(home, ".ssh", "config")

	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}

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

	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}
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

	_ = stubConnectNoop(t)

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

			withAppDeps(t)
			appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
				return node.EnrollResult{}, false, nil
			}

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

	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}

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

// ── Connect shell validation (folded from connect_shell_test.go) ───────────

func TestConnectRejectsUninstalledMuxerFlagsAndEnv(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		envShell string
		wantProg string
		wantLook string
	}{
		{
			name:     "bare muxer flag",
			args:     []string{"connect", "--shell", "herdr"},
			wantProg: "herdr",
			wantLook: "herdr",
		},
		{
			name:     "muxer with args",
			args:     []string{"connect", "--shell", "zellij attach -c tunn"},
			wantProg: "zellij",
			wantLook: "zellij",
		},
		{
			name:     "TUNN_SHELL env",
			args:     []string{"connect"},
			envShell: "hc",
			wantProg: "hc",
			wantLook: "hc",
		},
		{
			name:     "foreground with muxer",
			args:     []string{"connect", "-f", "--shell", "rex"},
			wantProg: "rex",
			wantLook: "rex",
		},
		{
			name:     "explicit path to muxer",
			args:     []string{"connect", "--shell", "/opt/bin/herdr"},
			wantProg: "herdr",
			wantLook: "/opt/bin/herdr",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := statusEnv(t)
			dataDir := filepath.Join(home, "data")
			cfgPath := filepath.Join(home, ".ssh", "config")
			t.Setenv("SHELL", "/bin/zsh")
			t.Setenv("TUNN_SHELL", tc.envShell)

			withAppDeps(t)
			appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
				return node.EnrollResult{}, false, nil
			}

			var looked []string
			appDeps.LookPath = func(file string) (string, error) {
				looked = append(looked, file)
				return "", errors.New("not found")
			}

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
			appDeps.Daemon.RunNode = func(_ context.Context, _ node.Config) error {
				runCalls++
				return nil
			}

			var out, errb strings.Builder
			if code := run(tc.args, &out, &errb); code != exitErr {
				t.Fatalf("exit = %d, want %d (stderr=%q)", code, exitErr, errb.String())
			}
			if len(looked) != 1 || looked[0] != tc.wantLook {
				t.Errorf("lookPath calls = %v, want [%q]", looked, tc.wantLook)
			}
			if shellCalls != 0 || setupCalls != 0 || daemonCalls != 0 || runCalls != 0 {
				t.Errorf("unexpected calls: chooseShell=%d chooseSetup=%d installDaemon=%d runNode=%d",
					shellCalls, setupCalls, daemonCalls, runCalls)
			}
			if _, err := os.Stat(prefs.Path(dataDir)); !os.IsNotExist(err) {
				t.Errorf("prefs.json was created")
			}
			if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
				t.Errorf("%s was created", cfgPath)
			}
			stderr := errb.String()
			for _, want := range []string{
				`tunn.sh: muxer "` + tc.wantProg + `" is not installed (not found in PATH)`,
				"install " + tc.wantProg + " first",
				"login shell (zsh)",
			} {
				if !strings.Contains(stderr, want) {
					t.Errorf("stderr missing %q:\n%s", want, stderr)
				}
			}
		})
	}
}

func TestConnectAllowsInstalledMuxer(t *testing.T) {
	statusEnv(t)
	t.Setenv("TUNN_SHELL", "")

	daemonCalls := stubConnectNoop(t)
	appDeps.LookPath = func(file string) (string, error) {
		if file == "herdr" {
			return "/usr/local/bin/herdr", nil
		}
		return "", errors.New("not found")
	}

	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "herdr"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if *daemonCalls != 1 {
		t.Errorf("installDaemon calls = %d, want 1", *daemonCalls)
	}
}

func TestConnectRejectsUninstalledMuxerFromChooseShell(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfgPath := filepath.Join(home, ".ssh", "config")
	t.Setenv("TUNN_SHELL", "")
	t.Setenv("SHELL", "/bin/zsh")

	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}

	appDeps.LookPath = func(string) (string, error) {
		return "", errors.New("not found")
	}
	appDeps.ChooseShell = func(string) (string, bool, error) {
		return "herdr", true, nil
	}
	setupCalls, daemonCalls := 0, 0
	appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		setupCalls++
		return p, false, false, nil
	}
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}

	var out, errb strings.Builder
	if code := run([]string{"connect"}, &out, &errb); code != exitErr {
		t.Fatalf("exit = %d, want %d (stderr=%q)", code, exitErr, errb.String())
	}
	if setupCalls != 0 || daemonCalls != 0 {
		t.Errorf("unexpected calls: chooseSetup=%d installDaemon=%d", setupCalls, daemonCalls)
	}
	if _, err := os.Stat(prefs.Path(dataDir)); !os.IsNotExist(err) {
		t.Errorf("prefs.json was created")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Errorf("%s was created", cfgPath)
	}
	if !strings.Contains(errb.String(), `muxer "herdr" is not installed`) {
		t.Errorf("stderr missing missing-muxer message:\n%s", errb.String())
	}
}

func TestConnectDoesNotRejectNonMuxerShell(t *testing.T) {
	statusEnv(t)
	t.Setenv("TUNN_SHELL", "")

	daemonCalls := stubConnectNoop(t)
	appDeps.LookPath = func(string) (string, error) { return "", errors.New("not found") }

	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if *daemonCalls != 1 {
		t.Errorf("installDaemon calls = %d, want 1", *daemonCalls)
	}
}

// ── Direct port flag & env (folded from direct_port_test.go) ─────────────

func TestDirectPortFlagAndEnv(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}

	validCases := []struct {
		name     string
		envVal   string
		extra    []string
		wantPort int
	}{
		{name: "default random", envVal: "", extra: nil, wantPort: 0},
		{name: "env only", envVal: "31234", extra: nil, wantPort: 31234},
		{name: "env zero", envVal: "0", extra: nil, wantPort: 0},
		{name: "flag only", envVal: "", extra: []string{"--direct-port", "32000"}, wantPort: 32000},
		{name: "flag overrides env", envVal: "31234", extra: []string{"--direct-port", "32000"}, wantPort: 32000},
		{name: "flag zero overrides env", envVal: "31234", extra: []string{"--direct-port", "0"}, wantPort: 0},
		{name: "flag overrides invalid env", envVal: "notaport", extra: []string{"--direct-port", "31234"}, wantPort: 31234},
		{name: "min port 1", envVal: "", extra: []string{"--direct-port", "1"}, wantPort: 1},
		{name: "max port 65535", envVal: "", extra: []string{"--direct-port", "65535"}, wantPort: 65535},
	}

	verbs := []struct {
		name string
		base []string
	}{
		{name: "connect -f", base: []string{"connect", "-f"}},
		{name: "_daemon", base: []string{"_daemon", "--no-panel"}},
	}

	for _, verb := range verbs {
		for _, tc := range validCases {
			t.Run(verb.name+"/"+tc.name, func(t *testing.T) {
				statusEnv(t)
				if verb.name == "_daemon" {
					p := prefs.Default()
					p.Node.Enabled = true
					saveTestPrefs(t, p)
				}
				t.Setenv("TUNN_DIRECT_PORT", tc.envVal)
				var gotCfg node.Config
				calls := 0
				appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
					calls++
					gotCfg = cfg
					return nil
				}
				args := append(append([]string{}, verb.base...), tc.extra...)
				var out, errb strings.Builder
				code := run(args, &out, &errb)
				if code != 0 {
					t.Fatalf("run(%v) exit = %d, want 0 (stderr=%q)", args, code, errb.String())
				}
				if calls != 1 {
					t.Fatalf("runNode calls = %d, want 1", calls)
				}
				if gotCfg.DirectPort != tc.wantPort {
					t.Errorf("cfg.DirectPort = %d, want %d", gotCfg.DirectPort, tc.wantPort)
				}
			})
		}
	}

	invalidCases := []struct {
		name   string
		envVal string
		extra  []string
	}{
		{name: "flag negative", envVal: "", extra: []string{"--direct-port", "-1"}},
		{name: "flag 65536", envVal: "", extra: []string{"--direct-port", "65536"}},
		{name: "env negative", envVal: "-1", extra: nil},
		{name: "env 65536", envVal: "65536", extra: nil},
		{name: "env non-integer", envVal: "abc", extra: nil},
	}

	for _, verb := range verbs {
		for _, tc := range invalidCases {
			t.Run(verb.name+"/"+tc.name, func(t *testing.T) {
				statusEnv(t)
				t.Setenv("TUNN_DIRECT_PORT", tc.envVal)
				called := false
				appDeps.Daemon.RunNode = func(_ context.Context, _ node.Config) error {
					called = true
					return nil
				}
				args := append(append([]string{}, verb.base...), tc.extra...)
				var out, errb strings.Builder
				code := run(args, &out, &errb)
				if code != exitUsage {
					t.Fatalf("run(%v) exit = %d, want %d (stderr=%q)", args, code, exitUsage, errb.String())
				}
				if called {
					t.Fatalf("run(%v) invoked runNode despite invalid direct port", args)
				}
				if errb.Len() == 0 {
					t.Errorf("run(%v) wrote nothing to stderr", args)
				}
			})
		}
	}
}

func TestConnectInstallPropagatesDirectPort(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}

	appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
	appDeps.ChooseSetup = func(prefs.Prefs, setupContext) (prefs.Prefs, bool, bool, error) {
		return prefs.Prefs{}, true, false, nil
	}

	var gotCfg node.Config
	appDeps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
		gotCfg = cfg
		return node.InstallResult{Path: "/tmp/tunn.service"}, nil
	}

	t.Setenv("TUNN_DIRECT_PORT", "31234")
	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("connect exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if gotCfg.DirectPort != 31234 {
		t.Fatalf("installDaemon cfg.DirectPort = %d, want 31234", gotCfg.DirectPort)
	}
	rawPrefs, err := os.ReadFile(prefs.Path(gotCfg.DataDir))
	if err != nil {
		t.Fatalf("read prefs.json: %v", err)
	}
	if strings.Contains(string(rawPrefs), "direct_port") {
		t.Fatalf("connect persisted direct_port in prefs.json:\n%s", string(rawPrefs))
	}
}

func TestConnectLocalSelfEnrollDeviceNode(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfgPath := filepath.Join(home, ".ssh", "config")
	t.Setenv("SSH_AUTH_SOCK", "")

	// Place a passphrase-protected default key in ~/.ssh/id_ed25519 to verify
	// Device self-enroll (isolated host_ed25519) does not trip CheckIdentity,
	// keeps Host tunn.sh free of IdentityFile, and pins Host *.tunn to host_ed25519.
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519"), pem.EncodeToMemory(encBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}
	var (
		selfOpts    node.SelfEnrollOptions
		installCfg  node.Config
		daemonCalls int
	)
	appDeps.SelfEnrollNode = func(_ context.Context, cfg node.Config, opts node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		selfOpts = opts
		if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
			return node.EnrollResult{}, false, err
		}
		return node.EnrollResult{Name: "macbook", Room: "amber-fox-42", Restricted: false}, true, nil
	}
	appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
	appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		p.SSHConfig = true
		p.Skill = false
		return p, false, false, nil
	}
	appDeps.InstallDaemon = func(cfg node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		installCfg = cfg
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}

	var out, errb strings.Builder
	code := run([]string{"connect", "--name", "macbook", "--shell", "zsh"}, &out, &errb)
	if code != 0 {
		t.Fatalf("connect --name exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if selfOpts.Name != "macbook" {
		t.Fatalf("SelfEnrollNode opts = %+v", selfOpts)
	}
	if daemonCalls != 1 {
		t.Fatalf("InstallDaemon calls = %d, want 1", daemonCalls)
	}
	if !node.IsDefaultSSH(installCfg.SSH) {
		t.Fatalf("InstallDaemon cfg.SSH = %#v, want default ssh (isolated in Go code)", installCfg.SSH)
	}
	if _, err := os.Stat(node.HostKeyPath(dataDir)); err != nil {
		t.Fatalf("host_ed25519 not created: %v", err)
	}
	saved, err := prefs.Load(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if !saved.Node.Enabled {
		t.Fatalf("saved Node prefs = %+v, want Enabled=true", saved.Node)
	}
	if rawPrefs, rerr := os.ReadFile(prefs.Path(dataDir)); rerr != nil {
		t.Fatal(rerr)
	} else if strings.Contains(string(rawPrefs), "use_host_key") || strings.Contains(string(rawPrefs), "no_ssh_identity") || strings.Contains(string(rawPrefs), "has_local_device") {
		t.Fatalf("prefs.json must not persist retired host-key/role flags:\n%s", string(rawPrefs))
	}

	// tunn.conf must omit IdentityFile on Host tunn.sh and pin isolated host_ed25519 on Host *.tunn.
	incBytes, err := os.ReadFile(sshconfig.IncludePath(cfgPath))
	if err != nil {
		t.Fatalf("read tunn.conf: %v", err)
	}
	incStr := string(incBytes)
	idx := strings.Index(incStr, "Host *.tunn\n")
	if idx < 0 {
		t.Fatalf("Device self-enroll tunn.conf missing Host *.tunn:\n%s", incStr)
	}
	if strings.Contains(incStr[:idx], "IdentityFile") {
		t.Fatalf("Device self-enroll Host tunn.sh must omit IdentityFile:\n%s", incStr[:idx])
	}
	wantTarget := "  IdentityFile " + strings.ReplaceAll(node.HostKeyPath(dataDir), `\`, "/") + "\n  IdentitiesOnly yes\n  IdentityAgent none\n"
	if !strings.Contains(incStr[idx:], wantTarget) {
		t.Fatalf("Device self-enroll Host *.tunn missing isolated host_ed25519:\n%s", incStr[idx:])
	}
	if !strings.Contains(incStr, "ProxyCommand ") || !strings.Contains(incStr, "ServerAliveInterval 0") {
		t.Fatalf("Device self-enroll tunn.conf missing routing directives:\n%s", incStr)
	}
}

func TestConnectEnrollCodeHeadlessAndRestricted(t *testing.T) {
	for _, tc := range []struct {
		name       string
		restricted bool
	}{
		{"headless_non_restricted", false},
		{"restricted_invite", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := statusEnv(t)
			dataDir := filepath.Join(home, "data")
			cfgPath := filepath.Join(home, ".ssh", "config")

			withAppDeps(t)
			appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
				return node.EnrollResult{}, false, nil
			}
			var gotCode string
			appDeps.EnrollNode = func(_ context.Context, cfg node.Config, opts node.EnrollOptions) (node.EnrollResult, error) {
				gotCode = opts.Code
				if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
					return node.EnrollResult{}, err
				}
				return node.EnrollResult{Name: "srv-1", Room: "amber-fox-42", Restricted: tc.restricted}, nil
			}
			appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
			appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
				p.SSHConfig = true
				p.Skill = false
				return p, false, false, nil
			}
			appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
				return node.InstallResult{Path: "/tmp/tunn.service"}, nil
			}

			var out, errb strings.Builder
			if code := run([]string{"connect", "--code", "ABCD-EFGH", "--shell", "zsh"}, &out, &errb); code != 0 {
				t.Fatalf("connect --code exit = %d, want 0 (stderr %q)", code, errb.String())
			}
			if gotCode != "ABCD-EFGH" {
				t.Fatalf("EnrollNode code = %q, want ABCD-EFGH", gotCode)
			}
			saved, err := prefs.Load(dataDir)
			if err != nil {
				t.Fatal(err)
			}
			if !saved.Node.Enabled {
				t.Fatalf("saved Node prefs = %+v, want Enabled=true", saved.Node)
			}
			if rawPrefs, rerr := os.ReadFile(prefs.Path(dataDir)); rerr != nil {
				t.Fatal(rerr)
			} else if strings.Contains(string(rawPrefs), "use_host_key") || strings.Contains(string(rawPrefs), "no_ssh_identity") || strings.Contains(string(rawPrefs), "has_local_device") {
				t.Fatalf("prefs.json must not persist retired host-key/role flags:\n%s", string(rawPrefs))
			}

			incBytes, err := os.ReadFile(sshconfig.IncludePath(cfgPath))
			if err != nil {
				t.Fatalf("read tunn.conf: %v", err)
			}
			incStr := string(incBytes)
			idx := strings.Index(incStr, "Host *.tunn\n")
			if idx < 0 {
				t.Fatalf("tunn.conf missing Host *.tunn:\n%s", incStr)
			}
			wantID := "  IdentityFile " + strings.ReplaceAll(node.HostKeyPath(dataDir), `\`, "/") + "\n  IdentitiesOnly yes\n  IdentityAgent none\n"
			if !strings.Contains(incStr[idx:], wantID) {
				t.Fatalf("Host *.tunn missing isolated host_ed25519:\n%s", incStr[idx:])
			}
			if tc.restricted {
				if strings.Contains(incStr[:idx], "IdentityFile") {
					t.Fatalf("restricted Host tunn.sh must omit IdentityFile:\n%s", incStr[:idx])
				}
			} else {
				if !strings.Contains(incStr[:idx], wantID) {
					t.Fatalf("headless Host tunn.sh missing isolated host_ed25519:\n%s", incStr[:idx])
				}
			}
		})
	}
}

func TestConnectEnrollFailureDoesNotMutateLocalState(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfgPath := filepath.Join(home, ".ssh", "config")

	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}
	daemonCalls := 0
	appDeps.EnrollNode = func(_ context.Context, _ node.Config, opts node.EnrollOptions) (node.EnrollResult, error) {
		_, _ = opts.Stderr.Write([]byte("tunn.sh: invitation denied\n"))
		return node.EnrollResult{}, &node.EnrollError{AlreadyReported: true, Detail: "tunn.sh: invitation denied", Err: errors.New("exit status 1")}
	}
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		return node.InstallResult{}, nil
	}

	var out, errb strings.Builder
	if code := run([]string{"connect", "--code", "DEAD-BEEF", "--shell", "zsh"}, &out, &errb); code != exitErr {
		t.Fatalf("failed enroll exit = %d, want %d", code, exitErr)
	}
	if daemonCalls != 0 {
		t.Fatalf("InstallDaemon called %d times on failed enroll, want 0", daemonCalls)
	}
	if _, err := os.Stat(prefs.Path(dataDir)); !os.IsNotExist(err) {
		t.Fatalf("failed enroll created prefs.json")
	}
	if _, err := os.Stat(cfgPath); !os.IsNotExist(err) {
		t.Fatalf("failed enroll created ~/.ssh/config")
	}

	// Mutually exclusive --code + --oidc returns exitUsage.
	for _, badArgs := range [][]string{
		{"connect", "--oidc", "eyJ.a.b", "--code", "ABCD-EFGH"},
	} {
		errb.Reset()
		if code := run(badArgs, &out, &errb); code != exitUsage {
			t.Fatalf("%v exit = %d, want %d", badArgs, code, exitUsage)
		}
	}
	// Custom TUNN_SSH (!UseHostKeyActive) skips SelfEnrollNode cleanly.
	t.Setenv("TUNN_SSH", "ssh -i /custom/key")
	selfCalled := false
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		selfCalled = true
		return node.EnrollResult{}, false, nil
	}
	appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
	appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		p.SSHConfig = false
		p.Skill = false
		return p, false, false, nil
	}
	appDeps.InstallDaemon = func(node.Config, string) (node.InstallResult, error) {
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}
	errb.Reset()
	_ = run([]string{"connect", "--name", "custom-box", "--shell", "zsh"}, &out, &errb)
	if selfCalled {
		t.Fatal("SelfEnrollNode must not run when custom TUNN_SSH disables UseHostKeyActive")
	}
}

func TestConnectForegroundEnrollAndSupervisorPreservesNoSSHIdentity(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfgPath := filepath.Join(home, ".ssh", "config")

	// 1. `tunn connect --code ... -f` enrolls host_ed25519 and starts foreground
	// node with Foreground=true without writing prefs.json.
	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}
	var gotCfg node.Config
	appDeps.EnrollNode = func(_ context.Context, cfg node.Config, opts node.EnrollOptions) (node.EnrollResult, error) {
		if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
			return node.EnrollResult{}, err
		}
		return node.EnrollResult{Name: "fg-box", Room: "amber-fox-42", Restricted: false}, nil
	}
	appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
		gotCfg = cfg
		return nil
	}

	var out, errb strings.Builder
	if code := run([]string{"connect", "--code", "ABCD-EFGH", "-f"}, &out, &errb); code != 0 {
		t.Fatalf("connect --code -f exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if !gotCfg.Foreground {
		t.Fatalf("foreground enrolled node.Config.Foreground = false, want true")
	}
	if _, err := os.Stat(prefs.Path(dataDir)); !os.IsNotExist(err) {
		t.Fatalf("connect --code -f must not create prefs.json")
	}

	// 1b. When prefs.json ALREADY exists with SSHConfig=true
	// (e.g. a Device machine that previously ran `tunn install` or `tunn up`),
	// `tunn connect --name ... -f` (self-enroll), restricted `--code ... -f`, and `--oidc ... -f` must
	// propagate NoSSHIdentity=true in memory and keep tunn.conf free of IdentityFile.
	for _, fgCase := range []struct {
		name string
		args []string
	}{
		{"self_enroll_foreground", []string{"connect", "--name", "macbook", "-f"}},
		{"restricted_code_foreground", []string{"connect", "--code", "ABCD-EFGH", "-f"}},
		{"oidc_foreground", []string{"connect", "--oidc", "eyJ.oidc.fg", "--name", "sb-fg", "-f"}},
	} {
		t.Run(fgCase.name, func(t *testing.T) {
			pre := prefs.Default()
			pre.SSHConfig = true
			if err := prefs.Save(dataDir, pre); err != nil {
				t.Fatal(err)
			}
			if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "", true, ""); err != nil {
				t.Fatal(err)
			}
			var fgCfg node.Config
			appDeps.EnrollNode = func(_ context.Context, cfg node.Config, _ node.EnrollOptions) (node.EnrollResult, error) {
				if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
					return node.EnrollResult{}, err
				}
				return node.EnrollResult{Name: "macbook", Room: "amber-fox-42", Restricted: true}, nil
			}
			appDeps.SelfEnrollNode = func(_ context.Context, cfg node.Config, _ node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
				if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
					return node.EnrollResult{}, false, err
				}
				return node.EnrollResult{Name: "macbook", Room: "amber-fox-42", Restricted: true}, true, nil
			}
			appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
				fgCfg = cfg
				return nil
			}
			out.Reset()
			errb.Reset()
			if code := run(fgCase.args, &out, &errb); code != 0 {
				t.Fatalf("%v exit = %d, want 0 (stderr %q)", fgCase.args, code, errb.String())
			}
			if !fgCfg.Foreground || !fgCfg.NoSSHIdentity {
				t.Fatalf("fgCfg = {Foreground:%v NoSSHIdentity:%v}, want both true",
					fgCfg.Foreground, fgCfg.NoSSHIdentity)
			}
			incBytes, err := os.ReadFile(sshconfig.IncludePath(cfgPath))
			if err != nil {
				t.Fatalf("read tunn.conf: %v", err)
			}
			incStr := string(incBytes)
			idx := strings.Index(incStr, "Host *.tunn\n")
			if idx < 0 {
				t.Fatalf("%v missing Host *.tunn in tunn.conf:\n%s", fgCase.args, incStr)
			}
			if strings.Contains(incStr[:idx], "IdentityFile") {
				t.Fatalf("%v wrote IdentityFile into Host tunn.sh:\n%s", fgCase.args, incStr[:idx])
			}
			wantTarget := "  IdentityFile " + strings.ReplaceAll(node.HostKeyPath(dataDir), `\`, "/") + "\n  IdentitiesOnly yes\n  IdentityAgent none\n"
			if !strings.Contains(incStr[idx:], wantTarget) {
				t.Fatalf("%v missing isolated host_ed25519 on Host *.tunn:\n%s", fgCase.args, incStr[idx:])
			}
		})
	}

	startDaemonOnce := func(t *testing.T) node.Config {
		t.Helper()
		var started node.Config
		startedCh := make(chan struct{}, 1)
		appDeps.Daemon.RunNode = func(ctx context.Context, cfg node.Config) error {
			started = cfg
			select {
			case startedCh <- struct{}{}:
			default:
			}
			<-ctx.Done()
			return nil
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan int, 1)
		go func() {
			done <- runUnifiedDaemon(ctx, daemonSupervisorConfig{
				Mode:        daemonModeUnified,
				NoPanel:     true,
				SkipLogFile: true,
			}, &errb)
		}()
		select {
		case <-startedCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("daemon did not start node (stderr %q)", errb.String())
		}
		cancel()
		<-done
		return started
	}

	// 2. When unified daemon restarts a node (with no cached
	// NoSSHIdentity/HasLocalDevice in prefs.json), startNodeLocked preserves
	// an existing routing-only tunn.conf untouched until TypeWelcome arrives.
	if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "", true, ""); err != nil {
		t.Fatal(err)
	}
	saved := prefs.Default()
	saved.SSHConfig = true
	saved.Node.Enabled = true
	if err := prefs.Save(dataDir, saved); err != nil {
		t.Fatal(err)
	}
	startedCfg := startDaemonOnce(t)
	if startedCfg.Foreground {
		t.Fatalf("daemon node.Config.Foreground = true, want false")
	}
	incBytes, err := os.ReadFile(sshconfig.IncludePath(cfgPath))
	if err != nil {
		t.Fatalf("read tunn.conf: %v", err)
	}
	if strings.Contains(string(incBytes), "IdentityFile") {
		t.Fatalf("daemon restart re-introduced IdentityFile into routing-only tunn.conf:\n%s", string(incBytes))
	}

	// 3. When unified daemon restarts an Unrestricted Device+Node (device.enabled=false)
	// whose tunn.conf is already split (Host tunn.sh clean, Host *.tunn pinned),
	// startNodeLocked preserves the split tunn.conf before TypeWelcome arrives.
	iso := sshconfig.IsolatedIdentity(node.HostKeyPath(dataDir))
	if _, err := sshconfig.InstallSplit(cfgPath, "tunn.sh", "", sshconfig.HostIdentity{}, iso, true, ""); err != nil {
		t.Fatal(err)
	}
	startedCfg = startDaemonOnce(t)
	if startedCfg.Foreground {
		t.Fatalf("split daemon node.Config.Foreground = true, want false")
	}
	incBytes, err = os.ReadFile(sshconfig.IncludePath(cfgPath))
	if err != nil {
		t.Fatalf("read split tunn.conf: %v", err)
	}
	i := strings.Index(string(incBytes), "Host *.tunn\n")
	if i < 0 {
		t.Fatalf("split tunn.conf missing Host *.tunn:\n%s", string(incBytes))
	}
	if strings.Contains(string(incBytes)[:i], "IdentityFile") {
		t.Fatalf("split Host tunn.sh must omit IdentityFile:\n%s", string(incBytes)[:i])
	}
	wantTarget := "  IdentityFile " + strings.ReplaceAll(node.HostKeyPath(dataDir), `\`, "/") + "\n  IdentitiesOnly yes\n  IdentityAgent none\n"
	if !strings.Contains(string(incBytes)[i:], wantTarget) {
		t.Fatalf("split Host *.tunn missing isolated host_ed25519:\n%s", string(incBytes)[i:])
	}

	// 4. When unified daemon starts and tunn.conf does not exist yet,
	// startNodeLocked installs a fail-safe tunn.conf with Host tunn.sh free of
	// IdentityFile and Host *.tunn pinned to isolated host_ed25519 until
	// TypeWelcome syncs the live role.
	if err := os.Remove(sshconfig.IncludePath(cfgPath)); err != nil {
		t.Fatal(err)
	}
	startedCfg = startDaemonOnce(t)
	if startedCfg.Foreground {
		t.Fatalf("missing-conf daemon node.Config.Foreground = true, want false")
	}
	incBytes, err = os.ReadFile(sshconfig.IncludePath(cfgPath))
	if err != nil {
		t.Fatalf("read fail-safe tunn.conf: %v", err)
	}
	if j := strings.Index(string(incBytes), "Host *.tunn\n"); j < 0 {
		t.Fatalf("fail-safe startup tunn.conf missing Host *.tunn:\n%s", string(incBytes))
	} else {
		if strings.Contains(string(incBytes)[:j], "IdentityFile") {
			t.Fatalf("fail-safe startup Host tunn.sh must omit IdentityFile:\n%s", string(incBytes)[:j])
		}
		if !strings.Contains(string(incBytes)[j:], wantTarget) {
			t.Fatalf("fail-safe startup Host *.tunn missing isolated host_ed25519:\n%s", string(incBytes)[j:])
		}
	}
	if !strings.Contains(string(incBytes), "ProxyCommand ") || !strings.Contains(string(incBytes), "ServerAliveInterval 0") {
		t.Fatalf("fail-safe startup tunn.conf missing routing directives:\n%s", string(incBytes))
	}
}

func TestConnectDaemonBinaryHashReloadVsRestart(t *testing.T) {
	seedCachedBin := func(t *testing.T, home string, content string) (string, string) {
		t.Helper()
		binPath := filepath.Join(home, "cache", "tunn")
		if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
		sum, err := selfupdate.FileSHA256(binPath)
		if err != nil {
			t.Fatal(err)
		}
		return binPath, sum
	}

	t.Run("matching_hash_uses_node_reload_without_restart", func(t *testing.T) {
		home, _ := statusEnv(t)
		_, sum := seedCachedBin(t, home, "current-tunn-binary")
		reloadCalls, shutdownCalls := startFakeDaemonSockServer(t, `{"running":true,"mode":"launchd","binary_sha256":"`+sum+`"}`)

		daemonCalls := stubConnectNoop(t)
		var out, errb strings.Builder
		if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
			t.Fatalf("connect exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if *daemonCalls != 0 {
			t.Fatalf("InstallDaemon calls = %d, want 0 on matching hash", *daemonCalls)
		}
		if got := reloadCalls.Load(); got != 1 {
			t.Fatalf("POST /v1/node/reload calls = %d, want 1", got)
		}
		if got := shutdownCalls.Load(); got != 0 {
			t.Fatalf("POST /v1/daemon/shutdown calls = %d, want 0", got)
		}
	})

	t.Run("mismatched_hash_restarts_daemon_instead_of_node_reload", func(t *testing.T) {
		home, _ := statusEnv(t)
		binPath, _ := seedCachedBin(t, home, "new-tunn-binary-v2")
		reloadCalls, _ := startFakeDaemonSockServer(t, `{"running":true,"mode":"launchd","binary_sha256":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}`)

		_ = stubConnectNoop(t)
		var gotCfg node.Config
		var gotBin string
		installCalls := 0
		appDeps.InstallDaemon = func(cfg node.Config, bin string) (node.InstallResult, error) {
			installCalls++
			gotCfg = cfg
			gotBin = bin
			return node.InstallResult{Path: "/tmp/sh.tunn.client.plist"}, nil
		}

		var out, errb strings.Builder
		if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
			t.Fatalf("connect exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if installCalls != 1 || !gotCfg.ForceRestart || gotBin != binPath {
			t.Fatalf("InstallDaemon = (calls=%d ForceRestart=%v bin=%q), want (1, true, %q)",
				installCalls, gotCfg.ForceRestart, gotBin, binPath)
		}
		if got := reloadCalls.Load(); got != 0 {
			t.Fatalf("POST /v1/node/reload calls = %d, want 0 when restarting stale daemon", got)
		}
	})

	t.Run("empty_legacy_hash_restarts_daemon_instead_of_node_reload", func(t *testing.T) {
		home, _ := statusEnv(t)
		binPath, _ := seedCachedBin(t, home, "new-tunn-binary-v2")
		reloadCalls, _ := startFakeDaemonSockServer(t, `{"running":true,"mode":"launchd"}`)

		_ = stubConnectNoop(t)
		var gotCfg node.Config
		var gotBin string
		installCalls := 0
		appDeps.InstallDaemon = func(cfg node.Config, bin string) (node.InstallResult, error) {
			installCalls++
			gotCfg = cfg
			gotBin = bin
			return node.InstallResult{Path: "/tmp/sh.tunn.client.plist"}, nil
		}

		var out, errb strings.Builder
		if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
			t.Fatalf("connect exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if installCalls != 1 || !gotCfg.ForceRestart || gotBin != binPath {
			t.Fatalf("InstallDaemon = (calls=%d ForceRestart=%v bin=%q), want (1, true, %q)",
				installCalls, gotCfg.ForceRestart, gotBin, binPath)
		}
		if got := reloadCalls.Load(); got != 0 {
			t.Fatalf("POST /v1/node/reload calls = %d, want 0 when restarting legacy daemon", got)
		}
	})
}

func TestConnectOIDCFlagForwardsTokenAndSetsRestrictedNode(t *testing.T) {
	home, _ := statusEnv(t)
	_ = home
	withAppDeps(t)
	appDeps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
		return node.EnrollResult{}, false, nil
	}

	var gotOpts node.EnrollOptions
	var gotCfg node.Config
	appDeps.EnrollNode = func(_ context.Context, cfg node.Config, opts node.EnrollOptions) (node.EnrollResult, error) {
		gotOpts = opts
		if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
			return node.EnrollResult{}, err
		}
		return node.EnrollResult{Name: "sb-1", Room: "amber-fox-42", Restricted: true}, nil
	}
	appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
		gotCfg = cfg
		return nil
	}

	const jwt = "eyJhbGciOiJFZERTQSJ9.eyJpc3MiOiJodHRwczovL25vdy50dW5uLnNoIn0.sig"
	var out, errb strings.Builder
	if code := run([]string{"connect", "--oidc", jwt, "--name", "sb-1", "-f"}, &out, &errb); code != 0 {
		t.Fatalf("connect --oidc -f exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if gotOpts.OIDC != jwt || gotOpts.Name != "sb-1" || gotOpts.Code != "" {
		t.Fatalf("EnrollNode opts = %+v, want OIDC=%q Name=sb-1", gotOpts, jwt)
	}
	if !gotCfg.NoSSHIdentity || gotCfg.HasLocalDevice || !gotCfg.Foreground {
		t.Fatalf("RunNode cfg = {NoSSHIdentity:%v HasLocalDevice:%v Foreground:%v}, want {true false true}",
			gotCfg.NoSSHIdentity, gotCfg.HasLocalDevice, gotCfg.Foreground)
	}
}

func TestConnectSummaryBranchesAccessAndGitHubStar(t *testing.T) {
	const (
		wantRestricted = "  access       restricted (inbound only — cannot SSH to other nodes; change in `ssh tunn.sh`)\n"
		wantFullPeer   = "  access       full peer (can SSH to other nodes via host_ed25519)\n"
		wantManage     = "  manage       tunn status · tunn logs · tunn disconnect\n"
		wantPhone      = "  phone        https://app.tunn.sh (native iOS/Android app — no VPN needed)\n"
		wantReinstall  = "  re-install   ssh tunn.sh connect --shell 'zsh' | sh\n"
	)

	t.Run("service_full_peer_and_star_success", func(t *testing.T) {
		home, _ := statusEnv(t)
		dataDir := filepath.Join(home, "data")
		withAppDeps(t)
		appDeps.SelfEnrollNode = func(_ context.Context, cfg node.Config, _ node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
			if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
				return node.EnrollResult{}, false, err
			}
			return node.EnrollResult{Name: "workstation-a", Room: "amber-fox-42", Restricted: false}, true, nil
		}
		appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
		appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			p.SSHConfig = false
			p.Skill = false
			p.AutoUpdate = true
			p.GitHubStarred = true
			return p, true, false, nil
		}
		appDeps.InstallDaemon = func(node.Config, string) (node.InstallResult, error) {
			return node.InstallResult{Path: "/tmp/tunn.service"}, nil
		}
		starCalls := 0
		appDeps.StarGitHubRepo = func(context.Context) error {
			starCalls++
			return nil
		}

		var out, errb strings.Builder
		if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
			t.Fatalf("connect exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if starCalls != 1 {
			t.Fatalf("StarGitHubRepo calls = %d, want 1", starCalls)
		}
		got := errb.String()
		for _, want := range []string{
			"✔ installed /tmp/tunn.service\n",
			"  github star  starred wsxiaoys/tunn.sh\n",
			wantFullPeer,
			wantManage,
			wantPhone,
			wantReinstall,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("service summary missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "re-install without prompts:") {
			t.Errorf("summary still contains old re-install label:\n%s", got)
		}
		saved, err := prefs.Load(dataDir)
		if err != nil || !saved.GitHubStarred {
			t.Fatalf("saved prefs = (%+v, %v), want GitHubStarred=true", saved, err)
		}
	})

	t.Run("background_install_restricted_and_star_failure_best_effort", func(t *testing.T) {
		home, _ := statusEnv(t)
		dataDir := filepath.Join(home, "data")
		withAppDeps(t)
		appDeps.EnrollNode = func(_ context.Context, cfg node.Config, _ node.EnrollOptions) (node.EnrollResult, error) {
			if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
				return node.EnrollResult{}, err
			}
			return node.EnrollResult{Name: "srv-1", Room: "amber-fox-42", Restricted: true}, nil
		}
		appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
		appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			p.SSHConfig = false
			p.Skill = false
			p.GitHubStarred = true
			return p, true, false, nil
		}
		appDeps.InstallDaemon = func(node.Config, string) (node.InstallResult, error) {
			return node.InstallResult{Fallback: true, Command: "/cache/tunn _daemon"}, nil
		}
		appDeps.StarGitHubRepo = func(context.Context) error { return errors.New("network error") }

		var out, errb strings.Builder
		if code := run([]string{"connect", "--code", "ABCD-EFGH", "--shell", "zsh"}, &out, &errb); code != 0 {
			t.Fatalf("connect exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		got := errb.String()
		for _, want := range []string{
			"✔ installed (background mode)\n",
			"  github star  skipped (failed)\n",
			wantRestricted,
			wantManage,
			wantPhone,
			wantReinstall,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("background install summary missing %q:\n%s", want, got)
			}
		}
		saved, err := prefs.Load(dataDir)
		if err != nil || saved.GitHubStarred {
			t.Fatalf("saved prefs after star failure = (%+v, %v), want GitHubStarred=false", saved, err)
		}
	})

	t.Run("background_reload_restricted_and_non_interactive_no_star", func(t *testing.T) {
		home, state := statusEnv(t)
		if err := os.MkdirAll(state, 0o755); err != nil {
			t.Fatal(err)
		}
		pidGuard, err := flock.Lock(filepath.Join(state, "daemon.pid"), 0o600)
		if err != nil {
			t.Fatalf("lock daemon.pid: %v", err)
		}
		t.Cleanup(func() { _ = pidGuard.Release() })
		binPath := filepath.Join(home, "cache", "tunn")
		if err := os.MkdirAll(filepath.Dir(binPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(binPath, []byte("current-tunn-binary"), 0o755); err != nil {
			t.Fatal(err)
		}
		sum, err := selfupdate.FileSHA256(binPath)
		if err != nil {
			t.Fatal(err)
		}
		startFakeDaemonSockServer(t, `{"running":true,"mode":"background","binary_sha256":"`+sum+`"}`)

		withAppDeps(t)
		appDeps.EnrollNode = func(_ context.Context, cfg node.Config, _ node.EnrollOptions) (node.EnrollResult, error) {
			if _, _, _, err := node.EnsureHostKey(cfg.DataDir); err != nil {
				return node.EnrollResult{}, err
			}
			return node.EnrollResult{Name: "srv-1", Room: "amber-fox-42", Restricted: true}, nil
		}
		appDeps.ChooseShell = func(string) (string, bool, error) { return "", true, nil }
		appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			p.SSHConfig = false
			p.Skill = false
			p.GitHubStarred = true
			return p, false, false, nil // non-interactive must never star
		}
		starCalls := 0
		appDeps.StarGitHubRepo = func(context.Context) error {
			starCalls++
			return nil
		}

		var out, errb strings.Builder
		if code := run([]string{"connect", "--code", "ABCD-EFGH", "--shell", "zsh"}, &out, &errb); code != 0 {
			t.Fatalf("connect reload exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		if starCalls != 0 {
			t.Fatalf("StarGitHubRepo called %d times in non-interactive connect, want 0", starCalls)
		}
		got := errb.String()
		for _, want := range []string{
			"✔ reloaded node (background mode)\n",
			wantRestricted,
			wantManage,
			wantPhone,
			wantReinstall,
		} {
			if !strings.Contains(got, want) {
				t.Errorf("background reload summary missing %q:\n%s", want, got)
			}
		}
		if strings.Contains(got, "github star") {
			t.Errorf("non-interactive reload should omit github star:\n%s", got)
		}
	})

	t.Run("already_enrolled_omits_unknown_access", func(t *testing.T) {
		statusEnv(t)
		_ = stubConnectNoop(t)
		var out, errb strings.Builder
		if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
			t.Fatalf("connect exit = %d, want 0 (stderr=%q)", code, errb.String())
		}
		got := errb.String()
		if strings.Contains(got, "  access       ") {
			t.Errorf("already-enrolled connect should omit access when unknown:\n%s", got)
		}
		for _, want := range []string{wantManage, wantPhone, wantReinstall} {
			if !strings.Contains(got, want) {
				t.Errorf("summary missing %q:\n%s", want, got)
			}
		}
	})
}
