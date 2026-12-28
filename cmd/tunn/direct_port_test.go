//go:build unix

package main

import (
	"context"
	"strings"
	"testing"

	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
)

func TestDirectPortFlagAndEnv(t *testing.T) {
	statusEnv(t)
	origRunNode := appDeps.Daemon.RunNode
	t.Cleanup(func() { appDeps.Daemon.RunNode = origRunNode })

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
	origShell, origSetup, origDaemon := appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon
	t.Cleanup(func() {
		appDeps.ChooseShell, appDeps.ChooseSetup, appDeps.InstallDaemon = origShell, origSetup, origDaemon
	})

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
}
