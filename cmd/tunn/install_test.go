package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"tunn.sh/internal/prefs"
	"tunn.sh/internal/sshconfig"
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
			if err := os.MkdirAll(cacheDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(cacheDir, "tunn.exe"), []byte("fake"), 0o755); err != nil {
				t.Fatal(err)
			}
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

func TestFetchRoomIDArgsForProxyCommandModes(t *testing.T) {
	ctx := context.Background()
	sshCmd := []string{"ssh", "-i", "/data/host_ed25519"}
	t.Setenv("TUNN_SSH_443_URL", "")

	cases := []struct {
		name       string
		goos       string
		mode       string
		prefs443   bool
		relay      string
		wantSubstr []string
		banSubstr  []string
	}{
		{
			name:  "auto mode on linux uses ControlMaster and Happy Eyeballs _ssh443",
			goos:  "linux",
			mode:  "auto",
			relay: "tunn.sh",
			wantSubstr: []string{
				"ControlMaster=auto",
				"-o ProxyCommand=",
				"_ssh443",
				"--tcp-host",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
				"-i /data/host_ed25519",
				"tunn.sh sync " + runtime.GOOS + "/" + runtime.GOARCH,
			},
			banSubstr: []string{"ProxyCommand=none"},
		},
		{
			name:  "always mode via env uses direct :443 without --tcp-host",
			goos:  "linux",
			mode:  "always",
			relay: "tunn.sh",
			wantSubstr: []string{
				"ControlMaster=auto",
				"-o ProxyCommand=",
				"_ssh443",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
				"-i /data/host_ed25519",
			},
			banSubstr: []string{"--tcp-host", "ProxyCommand=none"},
		},
		{
			name:     "always mode via prefs.json uses direct :443 without --tcp-host",
			goos:     "darwin",
			mode:     "",
			prefs443: true,
			relay:    "tunn.sh",
			wantSubstr: []string{
				"ControlMaster=auto",
				"-o ProxyCommand=",
				"_ssh443",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
			},
			banSubstr: []string{"--tcp-host", "ProxyCommand=none"},
		},
		{
			name:  "off mode passes ProxyCommand=none",
			goos:  "linux",
			mode:  "off",
			relay: "tunn.sh",
			wantSubstr: []string{
				"ControlMaster=auto",
				"-o ProxyCommand=none",
				"tunn.sh sync " + runtime.GOOS + "/" + runtime.GOARCH,
			},
			banSubstr: []string{"_ssh443"},
		},
		{
			name:  "windows omits ControlMaster and keeps _ssh443 ProxyCommand",
			goos:  "windows",
			mode:  "always",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-o ProxyCommand=",
				"_ssh443",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
			},
			banSubstr: []string{"ControlMaster", "ControlPath", "ControlPersist", "--tcp-host", "ProxyCommand=none"},
		},
		{
			name:       "non-22 relay passes ProxyCommand=none and -p 2222",
			goos:       "linux",
			mode:       "auto",
			relay:      "relay.example:2222",
			wantSubstr: []string{"-o ProxyCommand=none", "-p 2222", "relay.example sync "},
			banSubstr:  []string{"_ssh443"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			t.Setenv("TUNN_DATA", dataDir)
			t.Setenv("TUNN_SSH_443", tc.mode)
			if tc.prefs443 {
				p := prefs.Default()
				p.SSH443 = true
				if err := prefs.Save(dataDir, p); err != nil {
					t.Fatal(err)
				}
			}

			got := strings.Join(fetchRoomIDArgsFor(ctx, tc.goos, tc.relay, sshCmd), " ")
			for _, want := range tc.wantSubstr {
				if !strings.Contains(got, want) {
					t.Errorf("fetchRoomIDArgsFor = %q, missing %q", got, want)
				}
			}
			for _, ban := range tc.banSubstr {
				if strings.Contains(got, ban) {
					t.Errorf("fetchRoomIDArgsFor = %q, unexpectedly contains %q", got, ban)
				}
			}
		})
	}
}

func TestFetchRoomIDProxyCommandModes(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell script fake ssh")
	}

	dir := t.TempDir()
	argLog := filepath.Join(dir, "argv.log")
	fakeSSH := filepath.Join(dir, "fake-ssh.sh")
	script := "#!/bin/sh\n" +
		"printf '%s\n' \"$*\" >> " + argLog + "\n" +
		"printf '{\"room\":\"amber-otter-42\"}\n'\n"
	if err := os.WriteFile(fakeSSH, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("TUNN_SSH_443_URL", "")
	sshCmd := []string{fakeSSH, "-i", "/data/host_ed25519"}

	cases := []struct {
		name       string
		mode       string
		relay      string
		wantSubstr []string
		banSubstr  []string
	}{
		{
			name:  "auto",
			mode:  "auto",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-i /data/host_ed25519",
				"-o ProxyCommand=",
				"_ssh443",
				"--tcp-host",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
				"tunn.sh sync " + runtime.GOOS + "/" + runtime.GOARCH,
			},
			banSubstr: []string{"ProxyCommand=none"},
		},
		{
			name:  "always",
			mode:  "always",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-i /data/host_ed25519",
				"-o ProxyCommand=",
				"_ssh443",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
			},
			banSubstr: []string{"--tcp-host", "ProxyCommand=none"},
		},
		{
			name:       "off",
			mode:       "off",
			relay:      "tunn.sh",
			wantSubstr: []string{"-o ProxyCommand=none", "tunn.sh sync "},
			banSubstr:  []string{"_ssh443"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = os.Remove(argLog)
			t.Setenv("TUNN_DATA", t.TempDir())
			t.Setenv("TUNN_SSH_443", tc.mode)

			room, err := fetchRoomID(context.Background(), sshCmd, tc.relay)
			if err != nil {
				t.Fatalf("fetchRoomID(%s): %v", tc.mode, err)
			}
			if room != "amber-otter-42" {
				t.Fatalf("room = %q, want amber-otter-42", room)
			}
			rawLog, err := os.ReadFile(argLog)
			if err != nil {
				t.Fatal(err)
			}
			got := strings.TrimSpace(string(rawLog))
			for _, want := range tc.wantSubstr {
				if !strings.Contains(got, want) {
					t.Errorf("fetchRoomID(%s) args = %q, missing %q", tc.mode, got, want)
				}
			}
			for _, ban := range tc.banSubstr {
				if strings.Contains(got, ban) {
					t.Errorf("fetchRoomID(%s) args = %q, unexpectedly contains %q", tc.mode, got, ban)
				}
			}
		})
	}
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

func TestRunInstallNonCacheBinaryAndRefreshSSHConfig(t *testing.T) {
	home := t.TempDir()
	cacheDir := filepath.Join(home, "empty-cache")
	dataDir := filepath.Join(home, "data")
	scoopDir := filepath.Join(home, "scoop", "shims")
	if err := os.MkdirAll(scoopDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nonCacheBin := filepath.Join(scoopDir, "tunn.exe")
	if err := os.WriteFile(nonCacheBin, []byte("fake-non-cache-exe"), 0o755); err != nil {
		t.Fatal(err)
	}

	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_CACHE", cacheDir)
	t.Setenv("TUNN_DATA", dataDir)

	orig := appDeps
	t.Cleanup(func() { appDeps = orig })

	var checkedDir string
	appDeps.GOOS = "windows"
	appDeps.Executable = func() (string, error) { return nonCacheBin, nil }
	appDeps.ChooseSetup = func(_ prefs.Prefs, _ setupContext) (prefs.Prefs, bool, bool, error) {
		return prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: true}, false, false, nil
	}
	appDeps.WarmSignal = func(context.Context, string) error { return nil }
	appDeps.InWindowsUserPath = func(dir string) bool {
		checkedDir = dir
		return true
	}

	var stderr bytes.Buffer
	if code := runInstall([]string{"--relay", "relay.example.com:2222"}, &stderr); code != 0 {
		t.Fatalf("runInstall = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	if checkedDir != scoopDir {
		t.Errorf("InWindowsUserPath checked %q, want non-cache dir %q", checkedDir, scoopDir)
	}
	cacheBin := filepath.Join(cacheDir, "tunn.exe")
	out := stderr.String()
	for _, want := range []string{
		"  binary       " + nonCacheBin + " (in User PATH)\n",
		"  auto update  enabled (applies only to " + cacheBin + ")\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("runInstall stderr missing %q:\n%s", want, out)
		}
	}

	cfgPath := filepath.Join(home, ".ssh", "config")
	incPath := sshconfig.IncludePath(cfgPath)
	incBytes, err := os.ReadFile(incPath)
	if err != nil {
		t.Fatalf("read tunn.conf: %v", err)
	}
	if runtime.GOOS == "windows" {
		wantSlashBin := strings.ReplaceAll(nonCacheBin, `\`, "/")
		wantPC := `ProxyCommand "` + wantSlashBin + `" dial --relay relay.example.com -- %h %p`
		if !strings.Contains(string(incBytes), wantPC) {
			t.Fatalf("tunn.conf missing non-cache ProxyCommand %q:\n%s", wantPC, incBytes)
		}
		if strings.Contains(string(incBytes), "empty-cache") {
			t.Fatalf("tunn.conf unexpectedly pointed at non-existent cache dir:\n%s", incBytes)
		}
	}

	// Background `tunn _refresh-ssh-config` must also keep the resolved non-cache
	// binary path rather than overwriting tunn.conf back to non-existent cacheDir.
	stderr.Reset()
	if code := runRefreshSSHConfig([]string{"--relay", "relay.example.com"}, &stderr); code != 0 {
		t.Fatalf("runRefreshSSHConfig = %d, want 0 (stderr=%q)", code, stderr.String())
	}
	afterRefresh, err := os.ReadFile(incPath)
	if err != nil {
		t.Fatalf("read tunn.conf after refresh: %v", err)
	}
	if !strings.Contains(string(afterRefresh), "Port 2222") {
		t.Errorf("tunn.conf lost Port 2222 after refresh:\n%s", afterRefresh)
	}
	if runtime.GOOS == "windows" {
		wantSlashBin := strings.ReplaceAll(nonCacheBin, `\`, "/")
		if !strings.Contains(string(afterRefresh), wantSlashBin) || strings.Contains(string(afterRefresh), "empty-cache") {
			t.Fatalf("runRefreshSSHConfig overwrote non-cache ProxyCommand:\n%s", afterRefresh)
		}
	}
}

func TestCappedBuffer(t *testing.T) {
	t.Parallel()
	cb := &cappedBuffer{max: 8}
	if n, err := cb.Write([]byte("hello")); err != nil || n != 5 || cb.truncated {
		t.Fatalf("first write = (%d, %v, trunc=%v), want (5, nil, false)", n, err, cb.truncated)
	}
	if n, err := cb.Write([]byte(" world!")); err != nil || n != 7 || !cb.truncated {
		t.Fatalf("second write = (%d, %v, trunc=%v), want (7, nil, true)", n, err, cb.truncated)
	}
	if got := cb.buf.String(); got != "hello wo" {
		t.Fatalf("buf = %q, want %q", got, "hello wo")
	}
	if n, err := cb.Write([]byte("more")); err != nil || n != 4 || cb.buf.String() != "hello wo" {
		t.Fatalf("third write = (%d, %v, buf=%q)", n, err, cb.buf.String())
	}
}
