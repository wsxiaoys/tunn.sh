//go:build unix

package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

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

			origShell, origSetup, origDaemon, origRunNode, origLookPath := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.Daemon.RunNode, appDeps.LookPath
			t.Cleanup(func() {
				appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.Daemon.RunNode, appDeps.LookPath = origShell, origSetup, origDaemon, origRunNode, origLookPath
			})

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

	origShell, origSetup, origDaemon, origLookPath := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.LookPath
	t.Cleanup(func() {
		appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.LookPath = origShell, origSetup, origDaemon, origLookPath
	})

	appDeps.LookPath = func(file string) (string, error) {
		if file == "herdr" {
			return "/usr/local/bin/herdr", nil
		}
		return "", errors.New("not found")
	}
	appDeps.ChooseShell = func(string) (string, bool, error) {
		return "", true, nil
	}
	appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		p.SSHConfig = false
		p.Skill = false
		return p, false, false, nil
	}
	daemonCalls := 0
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}

	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "herdr"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if daemonCalls != 1 {
		t.Errorf("installDaemon calls = %d, want 1", daemonCalls)
	}
}

func TestConnectRejectsUninstalledMuxerFromChooseShell(t *testing.T) {
	home, _ := statusEnv(t)
	dataDir := filepath.Join(home, "data")
	cfgPath := filepath.Join(home, ".ssh", "config")
	t.Setenv("TUNN_SHELL", "")
	t.Setenv("SHELL", "/bin/zsh")

	origShell, origSetup, origDaemon, origLookPath := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.LookPath
	t.Cleanup(func() {
		appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.LookPath = origShell, origSetup, origDaemon, origLookPath
	})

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

	origShell, origSetup, origDaemon, origLookPath := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.LookPath
	t.Cleanup(func() {
		appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon, appDeps.LookPath = origShell, origSetup, origDaemon, origLookPath
	})

	appDeps.LookPath = func(string) (string, error) {
		return "", errors.New("not found")
	}
	appDeps.ChooseShell = func(string) (string, bool, error) {
		return "", true, nil
	}
	appDeps.ChooseSetup = func(p prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		p.SSHConfig = false
		p.Skill = false
		return p, false, false, nil
	}
	daemonCalls := 0
	appDeps.InstallDaemon = func(_ node.Config, _ string) (node.InstallResult, error) {
		daemonCalls++
		return node.InstallResult{Path: "/tmp/tunn.plist"}, nil
	}

	var out, errb strings.Builder
	if code := run([]string{"connect", "--shell", "zsh"}, &out, &errb); code != 0 {
		t.Fatalf("exit = %d, want 0 (stderr=%q)", code, errb.String())
	}
	if daemonCalls != 1 {
		t.Errorf("installDaemon calls = %d, want 1", daemonCalls)
	}
}
