package main

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"

	"tunn.sh/internal/prefs"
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
