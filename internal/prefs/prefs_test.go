package prefs

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadMissingReturnsDefault(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	got, err := Load(dir)
	if err != nil {
		t.Fatalf("Load missing: %v", err)
	}
	if got != Default() {
		t.Fatalf("got %+v, want %+v", got, Default())
	}
	if got, err := Load(""); err != nil || got != Default() {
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
	if got != want {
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
	if got != want {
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
	if got != Default() {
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
	if got != want {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}
