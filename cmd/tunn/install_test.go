package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/flock"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/ssh443/sshresolve"
)

func TestWindowsUserPathContains(t *testing.T) {
	t.Parallel()
	expand := func(s string) string {
		return strings.ReplaceAll(s, "%USERPROFILE%", `C:\Users\Alice`)
	}
	cases := []struct {
		name string
		raw  string
		dir  string
		want bool
	}{
		{
			name: "empty path",
			raw:  "",
			dir:  `C:\Users\Alice\.cache\tunn.sh`,
			want: false,
		},
		{
			name: "exact match case-insensitive with trailing slash",
			raw:  `C:\Tools;c:\users\alice\.cache\tunn.sh\;C:\Other`,
			dir:  `C:\Users\Alice\.cache\tunn.sh`,
			want: true,
		},
		{
			name: "forward slash normalization",
			raw:  `C:/Users/Alice/.cache/tunn.sh/`,
			dir:  `C:\Users\Alice\.cache\tunn.sh`,
			want: true,
		},
		{
			name: "expanded env var match",
			raw:  `%USERPROFILE%\mytools;%USERPROFILE%\.cache\tunn.sh`,
			dir:  `C:\Users\Alice\.cache\tunn.sh`,
			want: true,
		},
		{
			name: "absent dir",
			raw:  `%USERPROFILE%\mytools;C:\Other`,
			dir:  `C:\Users\Alice\.cache\tunn.sh`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := windowsUserPathContains(tc.raw, tc.dir, expand); got != tc.want {
				t.Errorf("windowsUserPathContains(%q, %q) = %v, want %v", tc.raw, tc.dir, got, tc.want)
			}
		})
	}
}

func TestRunInstallWindowsUserPathStatus(t *testing.T) {
	for _, inPath := range []bool{true, false} {
		name := "not_in_user_path"
		wantTag := "(not in User PATH)"
		if inPath {
			name = "in_user_path"
			wantTag = "(in User PATH)"
		}
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			cacheDir := filepath.Join(home, ".cache", "tunn.sh")
			dataDir := filepath.Join(home, ".local", "share", "tunn.sh")
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("TUNN_CACHE", cacheDir)
			t.Setenv("TUNN_DATA", dataDir)

			orig := appDeps
			t.Cleanup(func() { appDeps = orig })

			var checkedDir string
			appDeps.GOOS = "windows"
			appDeps.ChooseSetup = func(_ prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
				return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: false}, false, false, nil
			}
			appDeps.WarmSignal = func(context.Context, string) error { return nil }
			appDeps.InWindowsUserPath = func(dir string) bool {
				checkedDir = dir
				return inPath
			}

			var stderr bytes.Buffer
			if code := runInstall(nil, &stderr); code != 0 {
				t.Fatalf("runInstall = %d, want 0 (stderr=%q)", code, stderr.String())
			}
			if checkedDir != cacheDir {
				t.Errorf("InWindowsUserPath checked %q, want %q", checkedDir, cacheDir)
			}
			out := stderr.String()
			if !strings.Contains(out, wantTag) {
				t.Errorf("stderr missing %q:\n%s", wantTag, out)
			}
			if strings.Contains(out, "(added to User PATH)") {
				t.Errorf("stderr must not print untruthful '(added to User PATH)':\n%s", out)
			}
		})
	}
}

func TestFetchRoomIDWithDial(t *testing.T) {
	t.Parallel()
	wantCmd := "sync " + runtime.GOOS + "/" + runtime.GOARCH

	t.Run("success_and_options", func(t *testing.T) {
		t.Parallel()
		var gotCmd atomic.Value
		addr, signer, gotUser := startTestRoomInfoSSHServer(t, func(cmd string, stdout, _ io.Writer) int {
			gotCmd.Store(cmd)
			_, _ = io.WriteString(stdout, `{"room":"amber-otter-42"}`+"\n")
			return 0
		})
		dataDir := t.TempDir()
		sshCmd := []string{"ssh", "-i", "/data/host_ed25519"}
		var gotOpts sshresolve.RelayDialOptions
		room, err := fetchRoomIDWithDial(
			context.Background(),
			sshCmd,
			"",
			dataDir,
			func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				gotOpts = opts
				opts.Relay = addr
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		)
		if err != nil {
			t.Fatalf("fetchRoomIDWithDial: %v", err)
		}
		if room != "amber-otter-42" {
			t.Fatalf("room = %q, want amber-otter-42", room)
		}
		if gotOpts.Relay != prefs.DefaultRelay {
			t.Errorf("Relay = %q, want %q", gotOpts.Relay, prefs.DefaultRelay)
		}
		if gotOpts.User != "tunn" || gotOpts.ConfigHost != sshresolve.DefaultTargetProbeHost || gotOpts.DataDir != dataDir {
			t.Errorf("opts = (user=%q configHost=%q dataDir=%q)", gotOpts.User, gotOpts.ConfigHost, gotOpts.DataDir)
		}
		if strings.Join(gotOpts.SSH, " ") != strings.Join(sshCmd, " ") {
			t.Errorf("SSH = %v, want %v", gotOpts.SSH, sshCmd)
		}
		if u, _ := gotUser.Load().(string); u != "tunn" {
			t.Errorf("server saw user %q, want tunn", u)
		}
		if cmd, _ := gotCmd.Load().(string); cmd != wantCmd {
			t.Errorf("server saw cmd %q, want %q", cmd, wantCmd)
		}
		if _, err := os.Stat(sshresolve.RelayKnownHostsPath(dataDir)); err != nil {
			t.Errorf("relay_known_hosts not pinned: %v", err)
		}
	})

	t.Run("remote_stderr_error_surfaced", func(t *testing.T) {
		t.Parallel()
		addr, signer, _ := startTestRoomInfoSSHServer(t, func(_ string, _, stderr io.Writer) int {
			_, _ = io.WriteString(stderr, "tunn.sh: unauthorized\n")
			return 1
		})
		dataDir := t.TempDir()
		_, err := fetchRoomIDWithDial(
			context.Background(),
			[]string{"ssh"},
			addr,
			dataDir,
			func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		)
		if err == nil || !strings.Contains(err.Error(), "unauthorized") {
			t.Fatalf("err = %v, want unauthorized", err)
		}
	})
}

func TestRunInstallSummaryAndGitHubStar(t *testing.T) {
	setupEnv := func(t *testing.T) string {
		t.Helper()
		home := t.TempDir()
		cacheDir := filepath.Join(home, ".cache", "tunn.sh")
		dataDir := filepath.Join(home, ".local", "share", "tunn.sh")
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("TUNN_CACHE", cacheDir)
		t.Setenv("TUNN_DATA", dataDir)
		return dataDir
	}

	t.Run("non_interactive_never_stars", func(t *testing.T) {
		dataDir := setupEnv(t)
		orig := appDeps
		t.Cleanup(func() { appDeps = orig })

		starCalls := 0
		appDeps.ChooseSetup = func(_ prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: true, GitHubStarred: true}, false, false, nil
		}
		appDeps.WarmSignal = func(context.Context, string) error { return nil }
		appDeps.StarGitHubRepo = func(context.Context) error {
			starCalls++
			return nil
		}

		var stderr bytes.Buffer
		if code := runInstall(nil, &stderr); code != 0 {
			t.Fatalf("runInstall = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if starCalls != 0 {
			t.Fatalf("StarGitHubRepo called %d times in non-interactive mode, want 0", starCalls)
		}
		out := stderr.String()
		if strings.Contains(out, "github star") {
			t.Errorf("non-interactive summary should omit github star:\n%s", out)
		}
		if !strings.Contains(out, "  phone        https://app.tunn.sh (native iOS/Android app — no VPN needed)\n") {
			t.Errorf("summary missing phone line:\n%s", out)
		}
		saved, err := prefs.Load(dataDir)
		if err != nil || saved.GitHubStarred {
			t.Fatalf("saved prefs = (%+v, %v), want GitHubStarred=false", saved, err)
		}
	})

	t.Run("interactive_checked_success_persists_marker", func(t *testing.T) {
		dataDir := setupEnv(t)
		orig := appDeps
		t.Cleanup(func() { appDeps = orig })

		starCalls := 0
		appDeps.ChooseSetup = func(_ prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: true, GitHubStarred: true}, true, false, nil
		}
		appDeps.WarmSignal = func(context.Context, string) error { return nil }
		appDeps.StarGitHubRepo = func(context.Context) error {
			starCalls++
			return nil
		}

		var stderr bytes.Buffer
		if code := runInstall(nil, &stderr); code != 0 {
			t.Fatalf("runInstall = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if starCalls != 1 {
			t.Fatalf("StarGitHubRepo calls = %d, want 1", starCalls)
		}
		out := stderr.String()
		for _, want := range []string{
			"  github star  starred wsxiaoys/tunn.sh\n",
			"  phone        https://app.tunn.sh (native iOS/Android app — no VPN needed)\n",
		} {
			if !strings.Contains(out, want) {
				t.Errorf("stderr missing %q:\n%s", want, out)
			}
		}
		saved, err := prefs.Load(dataDir)
		if err != nil || !saved.GitHubStarred {
			t.Fatalf("saved prefs = (%+v, %v), want GitHubStarred=true", saved, err)
		}

		// Re-run after already starred: must NOT call StarGitHubRepo or print github star.
		stderr.Reset()
		if code := runInstall(nil, &stderr); code != 0 {
			t.Fatalf("re-run install = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if starCalls != 1 {
			t.Fatalf("StarGitHubRepo called again on already-starred machine (%d)", starCalls)
		}
		if strings.Contains(stderr.String(), "github star") {
			t.Errorf("already-starred re-run should omit github star line:\n%s", stderr.String())
		}
	})

	t.Run("interactive_checked_failure_is_best_effort", func(t *testing.T) {
		dataDir := setupEnv(t)
		orig := appDeps
		t.Cleanup(func() { appDeps = orig })

		starCalls := 0
		appDeps.ChooseSetup = func(_ prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: true, GitHubStarred: true}, true, false, nil
		}
		appDeps.WarmSignal = func(context.Context, string) error { return nil }
		appDeps.StarGitHubRepo = func(context.Context) error {
			starCalls++
			return errors.New("gh api failed")
		}

		var stderr bytes.Buffer
		if code := runInstall(nil, &stderr); code != 0 {
			t.Fatalf("runInstall on star failure = %d, want 0 (stderr=%q)", code, stderr.String())
		}
		if starCalls != 1 {
			t.Fatalf("StarGitHubRepo calls = %d, want 1", starCalls)
		}
		out := stderr.String()
		if !strings.Contains(out, "  github star  skipped (failed)\n") {
			t.Errorf("stderr missing skipped (failed) line:\n%s", out)
		}
		saved, err := prefs.Load(dataDir)
		if err != nil || saved.GitHubStarred {
			t.Fatalf("saved prefs after failed star = (%+v, %v), want GitHubStarred=false", saved, err)
		}
	})

	t.Run("interactive_unchecked_skips_star", func(t *testing.T) {
		_ = setupEnv(t)
		orig := appDeps
		t.Cleanup(func() { appDeps = orig })

		starCalls := 0
		appDeps.ChooseSetup = func(_ prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
			return prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: true, GitHubStarred: false}, true, false, nil
		}
		appDeps.WarmSignal = func(context.Context, string) error { return nil }
		appDeps.StarGitHubRepo = func(context.Context) error {
			starCalls++
			return nil
		}

		var stderr bytes.Buffer
		if code := runInstall(nil, &stderr); code != 0 {
			t.Fatalf("runInstall = %d, want 0", code)
		}
		if starCalls != 0 {
			t.Fatalf("StarGitHubRepo calls = %d, want 0", starCalls)
		}
		if strings.Contains(stderr.String(), "github star") {
			t.Errorf("unchecked run should omit github star:\n%s", stderr.String())
		}
	})
}

func TestApplySSH443Env(t *testing.T) {
	for _, tc := range []struct {
		env     string
		initial bool
		want    bool
	}{
		{"always", false, true},
		{"ON", false, true},
		{"1", false, true},
		{"true", false, true},
		{"yes", false, true},
		{"force", false, true},
		{"off", true, false},
		{"auto", true, false},
		{"0", true, false},
		{"false", true, false},
		{"no", true, false},
		{"never", true, false},
		// Unset and unrecognized values MUST remain no-ops preserving p.SSH443.
		{"", true, true},
		{"", false, false},
		{"   ", true, true},
		{"garbage", true, true},
		{"garbage", false, false},
		{"maybe", true, true},
	} {
		t.Setenv("TUNN_SSH_443", tc.env)
		p := prefs.Prefs{SSH443: tc.initial}
		applySSH443Env(&p)
		if p.SSH443 != tc.want {
			t.Errorf("applySSH443Env(env=%q, initial=%v) -> %v, want %v", tc.env, tc.initial, p.SSH443, tc.want)
		}
	}
}

func TestRunInstallSkillPreservesLiveLocalNode(t *testing.T) {
	cases := []struct {
		name      string
		holdLock  bool
		statusRaw string
		wantNode  string
	}{
		{
			name:     "pure_caller",
			wantNode: "",
		},
		{
			name:      "dual_role_same_room",
			holdLock:  true,
			statusRaw: `{"state":"connected","room":"hazy-gecko-59","node":"workstation-a"}`,
			wantNode:  "workstation-a",
		},
		{
			name:      "dual_role_different_room",
			holdLock:  true,
			statusRaw: `{"state":"connected","room":"sunny-otter-01","node":"workstation-a"}`,
			wantNode:  "",
		},
		{
			name:      "stale_daemon_json",
			holdLock:  false,
			statusRaw: `{"state":"connected","room":"hazy-gecko-59","node":"workstation-a"}`,
			wantNode:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			cacheDir := filepath.Join(home, ".cache", "tunn.sh")
			dataDir := filepath.Join(home, ".local", "share", "tunn.sh")
			stateDir := filepath.Join(home, ".local", "state", "tunn.sh")
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("TUNN_CACHE", cacheDir)
			t.Setenv("TUNN_DATA", dataDir)
			t.Setenv("TUNN_STATE", stateDir)

			if tc.statusRaw != "" {
				if err := os.MkdirAll(stateDir, 0o755); err != nil {
					t.Fatal(err)
				}
				if tc.holdLock {
					g, err := flock.TryLock(filepath.Join(stateDir, "daemon.pid"), 0o644)
					if err != nil {
						t.Fatalf("lock daemon.pid: %v", err)
					}
					t.Cleanup(func() { _ = g.Release() })
				} else {
					if err := os.WriteFile(filepath.Join(stateDir, "daemon.pid"), []byte("4242\n"), 0o644); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(stateDir, "daemon.json"), []byte(tc.statusRaw), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			orig := appDeps
			t.Cleanup(func() { appDeps = orig })
			appDeps.ChooseSetup = func(_ prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
				return prefs.Prefs{SSHConfig: false, Skill: true, AutoUpdate: false}, false, false, nil
			}
			appDeps.FetchRoom = func(context.Context, []string, string) (string, error) {
				return "hazy-gecko-59", nil
			}
			appDeps.WarmSignal = func(context.Context, string) error { return nil }

			var stderr bytes.Buffer
			if code := runInstall(nil, &stderr); code != 0 {
				t.Fatalf("runInstall = %d, want 0 (stderr=%q)", code, stderr.String())
			}
			got, err := os.ReadFile(filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md"))
			if err != nil {
				t.Fatalf("read SKILL.md: %v", err)
			}
			want := skill.Markdown("hazy-gecko-59", tc.wantNode)
			if string(got) != want {
				t.Errorf("SKILL.md mismatch for wantNode=%q", tc.wantNode)
			}
		})
	}
}
