package node

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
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
	t.Setenv("TUNN_SYNC", "")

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
	t.Setenv("TUNN_SYNC", "0")
	if upgradeAvailable(Config{CacheDir: cache}, "bbbb") {
		t.Error("TUNN_SYNC must disable self-upgrade")
	}
}

// selfUpgrade downloads the served build, then re-execs $cache/tunn in place.
func TestSelfUpgradeReExec(t *testing.T) {
	savedDl, savedExec := downloadClient, execSelf
	t.Cleanup(func() { downloadClient, execSelf = savedDl, savedExec })
	dir := t.TempDir()

	var gotWant string
	downloadClient = func(_ context.Context, _ Config, want string, _ uint64, _ string) error {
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
	if err := selfUpgrade(cfg, "bbbb", 0, ""); err != nil {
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
	downloadClient = func(context.Context, Config, string, uint64, string) error { return os.ErrPermission }
	execSelf = func(string, []string, []string) error {
		t.Error("exec must not run when the download failed")
		return nil
	}
	if err := selfUpgrade(Config{CacheDir: t.TempDir(), Server: "tunn.sh"}, "bbbb", 0, ""); err == nil {
		t.Fatal("selfUpgrade should report the download failure")
	}
}

// procState is pid's single-letter state from /proc/<pid>/stat ("Z" = zombie),
// or an error when the pid is no longer in the process table.
func procState(pid string) (string, error) {
	b, err := os.ReadFile("/proc/" + pid + "/stat")
	if err != nil {
		return "", err
	}
	s := string(b)
	i := strings.LastIndex(s, ")")
	if i < 0 || i+3 > len(s) {
		return "", fmt.Errorf("malformed stat: %q", s)
	}
	return s[i+2 : i+3], nil
}

// A child still running when the node re-execs itself (selfUpgrade →
// syscall.Exec, same pid) would lose the only *exec.Cmd that could ever wait on
// it, and stay a zombie child of the daemon for the rest of its life — the
// `[ssh] <defunct>` a long-lived supervised node accumulates, one per upgrade.
// selfUpgrade must therefore reap the daemon's children before it execs.
//
// The check has to run in the NEW image: only there can an unreaped child of
// this pid be observed. So drive the REAL re-exec through a stand-in
// $cache/tunn that re-runs this test binary, and assert on the child table of
// the re-exec'd process. On the pre-fix build the stand-in relay child outlives
// the exec and shows up as a zombie of the same pid here.
func TestSelfUpgradeReapsChildrenBeforeExec(t *testing.T) {
	if os.Getenv("TUNN_REAP_PHASE") == "2" {
		// The post-exec image: same pid, and the child started by the previous
		// image is still in this process's child table. It must have been
		// reaped before the exec; a "Z" here is the leak.
		pid := os.Getenv("TUNN_REAP_CHILD_PID")
		deadline := time.Now().Add(5 * time.Second)
		for {
			state, err := procState(pid)
			if err != nil {
				return // gone from the table: reaped before the exec — good
			}
			if state == "Z" {
				t.Fatalf("child pid %s is an unreaped zombie of the re-exec'd daemon; "+
					"selfUpgrade must reap the daemon's children before syscall.Exec", pid)
			}
			if time.Now().After(deadline) {
				t.Fatalf("child pid %s never exited (state %q); the test needs it to die to observe reaping", pid, state)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}

	dir := t.TempDir()
	// The re-exec target: a stand-in $cache/tunn that runs this test again in
	// the post-exec phase. selfUpgrade calls the real syscall.Exec on it.
	bin := filepath.Join(dir, "tunn")
	script := "#!/bin/sh\nexec " + shQuote(os.Args[0]) + " -test.run=TestSelfUpgradeReapsChildrenBeforeExec\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}

	// A stand-in for the relay ssh: a child that stays alive past the exec and
	// then exits on its own. Nothing sends it a signal, so only an explicit
	// reap can keep it from becoming a zombie.
	child := exec.Command("/bin/sh", "-c", "sleep 1")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	trackChild(child)
	go func() {
		_ = child.Wait()
		untrackChild(child)
	}()

	saved := downloadClient
	t.Cleanup(func() { downloadClient = saved })
	downloadClient = func(context.Context, Config, string, uint64, string) error { return nil }
	t.Setenv("TUNN_REAP_PHASE", "2")
	t.Setenv("TUNN_REAP_CHILD_PID", strconv.Itoa(child.Process.Pid))

	// This replaces the process image — it does not return on success — so the
	// assertion above runs in the re-exec'd image.
	if err := selfUpgrade(Config{CacheDir: dir, Server: "tunn.sh"}, "bbbb", 0, ""); err != nil {
		t.Fatalf("selfUpgrade: %v", err)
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
