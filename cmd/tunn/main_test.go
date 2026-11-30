package main

import (
	"path/filepath"
	"testing"
)

// A fresh run with no env resolves the three XDG buckets: the regenerable cache
// (unchanged location), the durable state dir and the data dir.
func TestDirsDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TUNN_CACHE", "")
	t.Setenv("TUNN_STATE", "")
	t.Setenv("TUNN_DATA", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")

	if got, want := cacheDir(), filepath.Join(home, ".cache", "tunn.sh"); got != want {
		t.Errorf("cacheDir() = %q, want %q", got, want)
	}
	if got, want := stateDir(), filepath.Join(home, ".local", "state", "tunn.sh"); got != want {
		t.Errorf("stateDir() = %q, want %q", got, want)
	}
	if got, want := dataDir(), filepath.Join(home, ".local", "share", "tunn.sh"); got != want {
		t.Errorf("dataDir() = %q, want %q", got, want)
	}
}

// Each env var wins over its XDG sibling, and an empty value is treated as
// unset (the same rule as TUNN_CACHE).
func TestDirsFromEnv(t *testing.T) {
	t.Setenv("TUNN_CACHE", "/c")
	t.Setenv("TUNN_STATE", "/s")
	t.Setenv("TUNN_DATA", "/d")
	t.Setenv("XDG_CACHE_HOME", "/xc")
	t.Setenv("XDG_STATE_HOME", "/xs")
	t.Setenv("XDG_DATA_HOME", "/xd")

	if got := cacheDir(); got != "/c" {
		t.Errorf("cacheDir() = %q, want /c", got)
	}
	if got := stateDir(); got != "/s" {
		t.Errorf("stateDir() = %q, want /s", got)
	}
	if got := dataDir(); got != "/d" {
		t.Errorf("dataDir() = %q, want /d", got)
	}
}

// Without TUNN_* the XDG_* variables drive the buckets.
func TestDirsXDG(t *testing.T) {
	t.Setenv("TUNN_CACHE", "")
	t.Setenv("TUNN_STATE", "")
	t.Setenv("TUNN_DATA", "")
	t.Setenv("XDG_CACHE_HOME", "/xc")
	t.Setenv("XDG_STATE_HOME", "/xs")
	t.Setenv("XDG_DATA_HOME", "/xd")

	if got := cacheDir(); got != filepath.Join("/xc", "tunn.sh") {
		t.Errorf("cacheDir() = %q", got)
	}
	if got := stateDir(); got != filepath.Join("/xs", "tunn.sh") {
		t.Errorf("stateDir() = %q", got)
	}
	if got := dataDir(); got != filepath.Join("/xd", "tunn.sh") {
		t.Errorf("dataDir() = %q", got)
	}
}

// With no resolvable home the data dir is empty (a node then advertises no
// uploads root) rather than a relative path.
func TestDataDirEmptyWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("TUNN_DATA", "")
	t.Setenv("XDG_DATA_HOME", "")
	if got := dataDir(); got != "" {
		t.Errorf("dataDir() = %q, want \"\"", got)
	}
}
