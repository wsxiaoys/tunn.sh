package env

import (
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"testing"
)

// clearPathEnv unsets every directory override under test so each case observes
// only the variables it sets. An empty value reads as unset to os.Getenv.
func clearPathEnv(t *testing.T) {
	t.Helper()
	for _, v := range []string{
		"TUNN_CACHE", "TUNN_STATE", "TUNN_DATA", "TUNN_CONFIG", "TUNN_RUNTIME",
		"XDG_CACHE_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CONFIG_HOME", "XDG_RUNTIME_DIR",
	} {
		t.Setenv(v, "")
	}
}

// TestDirPrecedence pins the rule shared by CacheDir, StateDir and DataDir:
// the TUNN_* override wins verbatim, then the XDG_* base joined with tunn.sh,
// then the $HOME default; and override values are never rewritten.
func TestDirPrecedence(t *testing.T) {
	home := t.TempDir()
	cases := []struct {
		name    string
		dir     func() string
		tunnVar string
		xdgVar  string
		defSub  string // path under $HOME when nothing is set
	}{
		{"CacheDir", CacheDir, "TUNN_CACHE", "XDG_CACHE_HOME", filepath.Join(".cache", "tunn.sh")},
		{"StateDir", StateDir, "TUNN_STATE", "XDG_STATE_HOME", filepath.Join(".local", "state", "tunn.sh")},
		{"DataDir", DataDir, "TUNN_DATA", "XDG_DATA_HOME", filepath.Join(".local", "share", "tunn.sh")},
		{"ConfigDir", ConfigDir, "TUNN_CONFIG", "XDG_CONFIG_HOME", filepath.Join(".config", "tunn.sh")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearPathEnv(t)
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home) // Windows home resolution

			// TUNN_* wins verbatim, even over XDG_*.
			t.Setenv(c.tunnVar, "/custom/tunn-dir")
			t.Setenv(c.xdgVar, "/xdg")
			if got := c.dir(); got != "/custom/tunn-dir" {
				t.Fatalf("%s with %s set = %q, want %q", c.name, c.tunnVar, got, "/custom/tunn-dir")
			}

			// XDG_* wins over the $HOME default.
			t.Setenv(c.tunnVar, "")
			if got, want := c.dir(), filepath.Join("/xdg", "tunn.sh"); got != want {
				t.Fatalf("%s with %s=/xdg = %q, want %q", c.name, c.xdgVar, got, want)
			}

			// Default: $HOME/<default subpath>.
			t.Setenv(c.xdgVar, "")
			if got, want := c.dir(), filepath.Join(home, c.defSub); got != want {
				t.Fatalf("%s default = %q, want %q", c.name, got, want)
			}
		})
	}
}

// TestCacheDirIOS pins the iOS sandbox cache location: $HOME/Library/Caches/tunn.sh
// instead of $HOME/.cache/tunn.sh (which fails with EPERM in the iOS container root),
// while still honoring TUNN_CACHE and XDG_CACHE_HOME overrides.
func TestCacheDirIOS(t *testing.T) {
	clearPathEnv(t)
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows home resolution
	if got, want := cacheDirFor("ios"), filepath.Join(home, "Library", "Caches", "tunn.sh"); got != want {
		t.Fatalf("cacheDirFor(ios) = %q, want %q", got, want)
	}
	t.Setenv("TUNN_CACHE", "/custom/ios-cache")
	if got := cacheDirFor("ios"); got != "/custom/ios-cache" {
		t.Fatalf("cacheDirFor(ios) with TUNN_CACHE = %q, want /custom/ios-cache", got)
	}
}

// TestDataDirNoHome pins DataDir's empty-home contract: it returns "" rather
// than a relative path when the home directory cannot be resolved.
func TestDataDirNoHome(t *testing.T) {
	clearPathEnv(t)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if got := DataDir(); got != "" {
		t.Fatalf("DataDir with no home = %q, want %q", got, "")
	}
}

// TestConfigDirNoHome pins ConfigDir's empty-home contract: it returns ""
// rather than a relative path when the home directory cannot be resolved.
func TestConfigDirNoHome(t *testing.T) {
	clearPathEnv(t)
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if got := ConfigDir(); got != "" {
		t.Fatalf("ConfigDir with no home = %q, want %q", got, "")
	}
}

// TestRuntimeDirOverride pins TUNN_RUNTIME: it wins verbatim over
// XDG_RUNTIME_DIR, and the XDG path is only honored when it is non-empty and
// absolute, else the platform fallback applies.
func TestRuntimeDirOverride(t *testing.T) {
	clearPathEnv(t)
	abs := t.TempDir()

	// TUNN_RUNTIME wins verbatim, even over an absolute XDG_RUNTIME_DIR.
	t.Setenv("TUNN_RUNTIME", "/custom/run")
	t.Setenv("XDG_RUNTIME_DIR", abs)
	if got := RuntimeDir(); got != "/custom/run" {
		t.Fatalf("RuntimeDir with TUNN_RUNTIME set = %q, want %q", got, "/custom/run")
	}

	// Without TUNN_RUNTIME, an absolute XDG_RUNTIME_DIR is joined with tunn.sh.
	t.Setenv("TUNN_RUNTIME", "")
	if got, want := RuntimeDir(), filepath.Join(abs, "tunn.sh"); got != want {
		t.Fatalf("RuntimeDir with XDG_RUNTIME_DIR=%q = %q, want %q", abs, got, want)
	}
}

// TestRuntimeDirFallback pins the fallback used when neither override is
// usable: <base>/tunn-<uid>, where base prefers /tmp when it exists.
func TestRuntimeDirFallback(t *testing.T) {
	clearPathEnv(t)
	if runtime.GOOS == "windows" {
		t.Skip("Windows uses <TempDir>/tunn")
	}
	want := filepath.Join(os.TempDir(), "tunn-"+strconv.Itoa(os.Getuid()))
	if info, err := os.Stat("/tmp"); err == nil && info.IsDir() {
		want = filepath.Join("/tmp", "tunn-"+strconv.Itoa(os.Getuid()))
	}
	for _, v := range []string{"", "relative/dir", "  "} {
		t.Setenv("XDG_RUNTIME_DIR", v)
		if got := RuntimeDir(); got != want {
			t.Fatalf("RuntimeDir with XDG_RUNTIME_DIR=%q = %q, want %q", v, got, want)
		}
	}
}
