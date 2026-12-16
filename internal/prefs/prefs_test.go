package prefs

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestLoadMissingReturnsDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Fatalf("got %+v, want %+v", got, Default())
	}
	if got, err := Load(""); err != nil || !reflect.DeepEqual(got, Default()) {
		t.Fatalf("Load empty dir: got %+v, err=%v", got, err)
	}
}

func TestSaveAndLoadRoundTrip(t *testing.T) {
	t.Parallel()
	dir := filepath.Join(t.TempDir(), "nested", "data")
	want := Prefs{SSHConfig: true, Skill: false, AutoUpdate: false}
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	fi, err := os.Stat(Path(dir))
	if err != nil {
		t.Fatalf("Stat: %v", err)
	}
	if fi.Mode().Perm()&0o444 != 0o444 {
		t.Errorf("mode = %o, want readable 0644", fi.Mode().Perm())
	}
}

func TestLoadPartialJSONDefaultsOmittedToTrue(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{"skill": false}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load partial: %v", err)
	}
	want := Prefs{SSHConfig: true, Skill: false, AutoUpdate: true}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestLoadInvalidJSONReturnsError(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{bad json`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err == nil {
		t.Fatal("Load invalid JSON: expected error, got nil")
	}
	if !reflect.DeepEqual(got, Default()) {
		t.Fatalf("Load invalid JSON returned %+v, want Default()", got)
	}
}

func TestSaveEmptyDirErrors(t *testing.T) {
	t.Parallel()
	if err := Save("", Default()); err == nil {
		t.Fatal("Save empty dir: expected error, got nil")
	}
}

func TestSSH443DefaultAndRoundTrip(t *testing.T) {
	t.Parallel()
	if Default().SSH443 {
		t.Fatal("Default().SSH443 = true, want false")
	}

	// Existing prefs.json without ssh_443 loads as false.
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{"ssh_config":true,"skill":true,"auto_update":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if got.SSH443 {
		t.Fatalf("Load legacy JSON: SSH443 = true, want false")
	}

	// Save/Load round-trips SSH443: true.
	want := Prefs{SSHConfig: true, Skill: false, AutoUpdate: true, SSH443: true}
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err = Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestWebPrefsRewriteForAndNormalize(t *testing.T) {
	t.Parallel()

	w := WebPrefs{
		Enabled: true,
		Rewrite: NormalizeRewrite(map[string]bool{
			" * ":                  true,
			"Laptop.TUNN:5173":     false,
			"http://dev.tunn":      true,
			"https://bad.tunn:443": true,
			"example.com:80":       true,
			"a.b.tunn:80":          true,
		}),
	}
	wantMap := map[string]bool{
		"*":                true,
		"laptop.tunn:5173": false,
		"dev.tunn:80":      true,
	}
	if !reflect.DeepEqual(w.Rewrite, wantMap) {
		t.Fatalf("NormalizeRewrite = %v, want %v", w.Rewrite, wantMap)
	}

	cases := []struct {
		origin       string
		wantEnabled  bool
		wantExplicit bool
	}{
		{"laptop.tunn:5173", false, true},
		{"LAPTOP.TUNN:5173", false, true},
		{"dev.tunn", true, true},
		{"dev.tunn:80", true, true},
		{"other.tunn:3000", true, false}, // wildcard
		{"example.com:80", false, false}, // invalid origin
		{"", false, false},
	}
	for _, tc := range cases {
		en, exp := w.RewriteFor(tc.origin)
		if en != tc.wantEnabled || exp != tc.wantExplicit {
			t.Errorf("RewriteFor(%q) = (%v, %v), want (%v, %v)", tc.origin, en, exp, tc.wantEnabled, tc.wantExplicit)
		}
	}

	// Empty WebPrefs defaults to (false, false).
	if en, exp := (WebPrefs{}).RewriteFor("laptop.tunn:5173"); en || exp {
		t.Errorf("empty WebPrefs.RewriteFor = (%v, %v), want (false, false)", en, exp)
	}
}

func TestWebPrefsSaveLoadRoundTrip(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := Prefs{
		SSHConfig:  true,
		Skill:      false,
		AutoUpdate: true,
		SSH443:     true,
		Web: WebPrefs{
			Enabled: true,
			Rewrite: map[string]bool{
				"*":                true,
				"laptop.tunn:5173": false,
			},
		},
	}
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestExitPortDefaultAndRoundTrip(t *testing.T) {
	t.Parallel()
	def := Default()
	if def.ExitPort != 0 {
		t.Fatalf("Default().ExitPort = %d, want 0", def.ExitPort)
	}
	if got := def.EffectiveExitPort(); got != 22880 {
		t.Fatalf("Default().EffectiveExitPort() = %d, want 22880", got)
	}

	// Legacy prefs.json without exit_port loads as 0 and resolves to 22880.
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{"ssh_config":true,"skill":true,"auto_update":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if got.ExitPort != 0 || got.EffectiveExitPort() != 22880 {
		t.Fatalf("Load legacy: ExitPort=%d EffectiveExitPort=%d, want 0/22880", got.ExitPort, got.EffectiveExitPort())
	}

	// Save/Load round-trips a custom ExitPort.
	want := Prefs{
		SSHConfig:  true,
		Skill:      true,
		AutoUpdate: true,
		ExitPort:   23456,
	}
	if want.EffectiveExitPort() != 23456 {
		t.Fatalf("EffectiveExitPort() = %d, want 23456", want.EffectiveExitPort())
	}
	if err := Save(dir, want); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, err = Load(dir)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if got.EffectiveExitPort() != 23456 {
		t.Fatalf("loaded EffectiveExitPort() = %d, want 23456", got.EffectiveExitPort())
	}
}
