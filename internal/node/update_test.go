package node

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestSelfBuildIsSha256(t *testing.T) {
	sum := selfBuild()
	if len(sum) != 64 || strings.Trim(sum, "0123456789abcdef") != "" {
		t.Fatalf("selfBuild() = %q, want 64 hex chars", sum)
	}
}

// Only the update-managed $cache/tunn binary self-upgrades: a dev, test or
// package-managed binary outside it is never clobbered, and any official
// install (systemd, launchd, the detached fallback, Docker CMD, --foreground)
// upgrades uniformly — no TUNN_DAEMON marker needed.
func TestUpgradeAvailable(t *testing.T) {
	savedBuild, savedExec := selfBuild, execPath
	t.Cleanup(func() { selfBuild, execPath = savedBuild, savedExec })
	selfBuild = func() string { return "aaaa" }
	t.Setenv("TUNN_NO_SYNC", "")

	cache := filepath.Join(t.TempDir(), "cache")
	if err := os.MkdirAll(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if resolved, err := filepath.EvalSymlinks(cache); err == nil {
		cache = resolved
	}
	bin := filepath.Join(cache, "tunn")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}

	// A binary outside $cache/tunn must never self-upgrade.
	execPath = func() (string, error) { return "/usr/bin/tunn", nil }
	if upgradeAvailable(Config{CacheDir: cache}, "bbbb") {
		t.Error("a binary outside $cache/tunn must not self-upgrade")
	}

	// The $cache/tunn binary upgrades when the served build differs.
	execPath = func() (string, error) { return bin, nil }
	if !upgradeAvailable(Config{CacheDir: cache}, "bbbb") {
		t.Error("the $cache/tunn binary should upgrade when the served build differs")
	}
	if upgradeAvailable(Config{CacheDir: cache}, "aaaa") {
		t.Error("a matching build must not upgrade")
	}
	if upgradeAvailable(Config{CacheDir: cache}, "") {
		t.Error("no served build must not upgrade")
	}
	t.Setenv("TUNN_NO_SYNC", "1")
	if upgradeAvailable(Config{CacheDir: cache}, "bbbb") {
		t.Error("TUNN_NO_SYNC must disable self-upgrade")
	}
}

// selfUpgrade downloads the served build, then re-execs $cache/tunn in place.
func TestSelfUpgradeReExec(t *testing.T) {
	savedDl, savedExec := downloadClient, execSelf
	t.Cleanup(func() { downloadClient, execSelf = savedDl, savedExec })
	dir := t.TempDir()

	var gotWant string
	downloadClient = func(_ context.Context, _ Config, want string) error {
		gotWant = want
		return nil
	}
	var gotBin string
	var gotArgv []string
	execSelf = func(bin string, argv, _ []string) error {
		gotBin, gotArgv = bin, argv
		return nil // exec "fails" here, so selfUpgrade returns for the assertions
	}

	cfg := Config{CacheDir: dir, Server: "tunn.sh"}
	if err := selfUpgrade(cfg, "bbbb"); err != nil {
		t.Fatalf("selfUpgrade: %v", err)
	}
	if gotWant != "bbbb" {
		t.Errorf("download want = %q, want %q", gotWant, "bbbb")
	}
	if want := filepath.Join(dir, "tunn"); gotBin != want {
		t.Errorf("exec bin = %q, want %q", gotBin, want)
	}
	if !slices.Equal(gotArgv, os.Args) {
		t.Errorf("exec argv = %v, want os.Args %v", gotArgv, os.Args)
	}
}

// A download failure must not exec: the node keeps running on the old build.
func TestSelfUpgradeDownloadError(t *testing.T) {
	savedDl, savedExec := downloadClient, execSelf
	t.Cleanup(func() { downloadClient, execSelf = savedDl, savedExec })
	downloadClient = func(context.Context, Config, string) error { return os.ErrPermission }
	execSelf = func(string, []string, []string) error {
		t.Error("exec must not run when the download failed")
		return nil
	}
	if err := selfUpgrade(Config{CacheDir: t.TempDir(), Server: "tunn.sh"}, "bbbb"); err == nil {
		t.Fatal("selfUpgrade should report the download failure")
	}
}

func TestShQuote(t *testing.T) {
	for in, want := range map[string]string{
		"ssh":          "'ssh'",
		"a b":          "'a b'",
		"it's":         `'it'\''s'`,
		"/usr/bin/ssh": "'/usr/bin/ssh'",
	} {
		if got := shQuote(in); got != want {
			t.Errorf("shQuote(%q) = %s, want %s", in, got, want)
		}
	}
}
