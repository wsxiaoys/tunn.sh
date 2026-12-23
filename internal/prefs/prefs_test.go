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

func TestKeepAwakeDefaultNormalizeAndRoundTrip(t *testing.T) {
	t.Parallel()

	if Default().KeepAwake != "" {
		t.Fatalf("Default().KeepAwake = %q, want empty", Default().KeepAwake)
	}
	if got := Default().EffectiveKeepAwake(); got != KeepAwakeAC {
		t.Fatalf("Default().EffectiveKeepAwake() = %q, want %q", got, KeepAwakeAC)
	}

	cases := []struct {
		raw  string
		want string
	}{
		{"", KeepAwakeAC},
		{"   ", KeepAwakeAC},
		{"ac", KeepAwakeAC},
		{"AC", KeepAwakeAC},
		{"  always ", KeepAwakeAlways},
		{"ALWAYS", KeepAwakeAlways},
		{"off", KeepAwakeOff},
		{" Off ", KeepAwakeOff},
		{"bogus", KeepAwakeAC},
	}
	for _, tc := range cases {
		if got := NormalizeKeepAwake(tc.raw); got != tc.want {
			t.Errorf("NormalizeKeepAwake(%q) = %q, want %q", tc.raw, got, tc.want)
		}
		if got := (Prefs{KeepAwake: tc.raw}).EffectiveKeepAwake(); got != tc.want {
			t.Errorf("Prefs{KeepAwake:%q}.EffectiveKeepAwake() = %q, want %q", tc.raw, got, tc.want)
		}
	}

	// Existing prefs.json without keep_awake loads with KeepAwake == "" and
	// resolves to KeepAwakeAC.
	dir := t.TempDir()
	if err := os.WriteFile(Path(dir), []byte(`{"ssh_config":true,"skill":true,"auto_update":true}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load legacy: %v", err)
	}
	if got.KeepAwake != "" || got.EffectiveKeepAwake() != KeepAwakeAC {
		t.Fatalf("legacy load = %q / %q, want \"\" / %q", got.KeepAwake, got.EffectiveKeepAwake(), KeepAwakeAC)
	}

	// Save/Load round-trips explicit keep_awake values.
	for _, mode := range []string{KeepAwakeOff, KeepAwakeAlways, KeepAwakeAC} {
		want := Prefs{SSHConfig: true, Skill: false, AutoUpdate: true, KeepAwake: mode}
		if err := Save(dir, want); err != nil {
			t.Fatalf("Save(%q): %v", mode, err)
		}
		got, err := Load(dir)
		if err != nil {
			t.Fatalf("Load(%q): %v", mode, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("round-trip(%q): got %+v, want %+v", mode, got, want)
		}
	}
}
