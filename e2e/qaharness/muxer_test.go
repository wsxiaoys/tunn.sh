package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteHerdrNoOnboardingConfig(t *testing.T) {
	cfgDir := t.TempDir()
	if err := writeHerdrNoOnboardingConfig(cfgDir); err != nil {
		t.Fatalf("writeHerdrNoOnboardingConfig: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(cfgDir, "herdr", "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	want := "onboarding = false\n\n[ui]\nsidebar_start_collapsed = true\nsidebar_collapsed_mode = \"hidden\"\npane_scrollbars = false\n"
	if string(got) != want {
		t.Fatalf("config.toml = %q, want %q", string(got), want)
	}
}

func TestWriteTuiosTerminalModeConfig(t *testing.T) {
	cfgDir := t.TempDir()
	if err := writeTuiosTerminalModeConfig(cfgDir); err != nil {
		t.Fatalf("writeTuiosTerminalModeConfig: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(cfgDir, "tuios", "config.toml"))
	if err != nil {
		t.Fatalf("read config.toml: %v", err)
	}
	want := "[startup]\nstart_in_terminal_mode = true\ntiled = false\n\n[appearance]\nborder_style = \"hidden\"\nhide_scrollbar = true\nhide_window_buttons = true\ndockbar_position = \"hidden\"\nwindow_title_position = \"hidden\"\n"
	if string(got) != want {
		t.Fatalf("config.toml = %q, want %q", string(got), want)
	}
}

func TestParseTuiosWindowTotal(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		want    int
		wantErr bool
	}{
		{name: "empty", raw: `{"panes": [], "total": 0}`, want: 0},
		{name: "one", raw: `{"panes": [{"id": "0"}], "total": 1}`, want: 1},
		{name: "invalid", raw: `not json`, wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseTuiosWindowTotal([]byte(tc.raw))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("expected error, got nil (total=%d)", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if got != tc.want {
				t.Fatalf("total = %d, want %d", got, tc.want)
			}
		})
	}
}

func TestStripEnvPrefixes(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"HC_SCOPE=abc",
		"HC_TERMINAL_ID=t3",
		"HC_TERMINAL_SOCKET=/tmp/host.sock",
		"HOME=/Users/dev",
	}
	got := stripEnvPrefixes(base, "HC_")
	if len(got) != 2 || got[0] != "PATH=/usr/bin" || got[1] != "HOME=/Users/dev" {
		t.Fatalf("stripEnvPrefixes = %v, want [PATH=/usr/bin HOME=/Users/dev]", got)
	}
}
