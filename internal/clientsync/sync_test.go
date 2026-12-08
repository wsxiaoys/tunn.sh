package clientsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/prefs"
)

func evalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

func shaOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// writeSyncSSH lays a stand-in `ssh` that dispatches on the remote command.
func writeSyncSSH(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "ssh")
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestSyncInterval(t *testing.T) {
	t.Parallel()
	cases := map[int]time.Duration{
		0: 6 * time.Hour,
		1: 15 * time.Minute,
		2: time.Hour,
		3: 6 * time.Hour,
		9: 6 * time.Hour,
	}
	for failures, want := range cases {
		if got := syncInterval(failures); got != want {
			t.Errorf("syncInterval(%d) = %s, want %s", failures, got, want)
		}
	}
}

func TestDue(t *testing.T) {
	t.Parallel()
	now := time.Unix(1_000_000, 0)
	// No stamp: immediately due.
	if !due(stamp{}, now) {
		t.Error("an empty stamp must be due")
	}
	// A recent success is not due; after 6h it is.
	recent := stamp{last: now.Add(-time.Hour).Unix(), failures: 0}
	if due(recent, now) {
		t.Error("a one-hour-old success must not be due")
	}
	old := stamp{last: now.Add(-7 * time.Hour).Unix(), failures: 0}
	if !due(old, now) {
		t.Error("a seven-hour-old success must be due")
	}
	// A fresh failure waits only 15m.
	failed := stamp{last: now.Add(-time.Minute).Unix(), failures: 1}
	if due(failed, now) {
		t.Error("a one-minute-old failure must not be due")
	}
	if !due(stamp{last: now.Add(-16 * time.Minute).Unix(), failures: 1}, now) {
		t.Error("a 16-minute-old single failure must be due")
	}
}

// TestEligible proves the running executable must be the sync-managed binary
// at <cache>/tunn as a real file, and that TUNN_SYNC disables it.
func TestEligible(t *testing.T) {
	t.Setenv("TUNN_SYNC", "1")
	old := execPath
	t.Cleanup(func() { execPath = old })
	cache := evalTempDir(t)
	bin := filepath.Join(cache, "tunn")
	if err := os.WriteFile(bin, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}

	// The running executable is elsewhere (a dev/package binary): not eligible.
	execPath = func() (string, error) { return filepath.Join(cache, "other"), nil }
	if eligible(cache) {
		t.Error("a binary outside <cache>/tunn must not be eligible")
	}

	// The running executable is <cache>/tunn as a real file: eligible.
	execPath = func() (string, error) { return bin, nil }
	if !eligible(cache) {
		t.Error("the sync-managed binary must be eligible")
	}

	// TUNN_SYNC opts out.
	t.Setenv("TUNN_SYNC", "0")
	if eligible(cache) {
		t.Error("TUNN_SYNC must disable eligibility")
	}
	t.Setenv("TUNN_SYNC", "")

	// A symlinked <cache>/tunn (a legacy install) is not eligible.
	linkCache := t.TempDir()
	target := filepath.Join(linkCache, "real")
	if err := os.WriteFile(target, []byte("bin"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(linkCache, "tunn")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	execPath = func() (string, error) { return filepath.Join(linkCache, "tunn"), nil }
	if eligible(linkCache) {
		t.Error("a symlinked entry must not be eligible")
	}
}

func TestTryLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sync.lock")
	unlock, ok := tryLock(path)
	if !ok {
		t.Fatal("first lock should be acquired")
	}
	if _, ok := tryLock(path); ok {
		t.Error("a second concurrent lock must fail")
	}
	unlock()
	unlock2, ok := tryLock(path)
	if !ok {
		t.Error("the lock should be acquirable after release")
	}
	unlock2()
}

// When a sync holds the lock, Run bows out without touching the relay.
func TestRunFlockConcurrency(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	ssh := writeSyncSSH(t, dir, "touch "+shQuote(marker)+"; exit 0")
	unlock, ok := tryLock(filepath.Join(dir, "sync.lock"))
	if !ok {
		t.Fatal("lock")
	}
	defer unlock()
	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: []string{ssh}}); err != nil {
		t.Fatalf("Run under a held lock = %v, want nil", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("Run ran ssh though another sync held the lock")
	}
}

// A recent success keeps Run from calling the relay (the cooldown).
func TestRunCooldown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	ssh := writeSyncSSH(t, dir, "touch "+shQuote(marker)+"; exit 0")
	if err := writeStamp(filepath.Join(dir, "sync.stamp"), stamp{last: time.Now().Unix(), failures: 0}); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: []string{ssh}}); err != nil {
		t.Fatalf("Run within cooldown = %v, want nil", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("Run ran ssh within the cooldown")
	}
}

// TestRunApplies is the integration path with a fake ssh: it returns a
// build (whose sha matches a downloaded payload) and a skill. The binary at
// <cache>/tunn is replaced and the skill installed.
func TestRunApplies(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TUNN_SYNC", "")
	dir := evalTempDir(t)

	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(dir, "payload")
	body := []byte("#!/bin/sh\nexit 0\n")
	if err := os.WriteFile(payload, body, 0o755); err != nil {
		t.Fatal(err)
	}
	reply := filepath.Join(dir, "reply.json")
	resp, _ := json.Marshal(struct {
		Build string `json:"build"`
		Skill string `json:"skill"`
	}{Build: shaOf(body), Skill: "SKILL-FOR-ROOM"})
	if err := os.WriteFile(reply, resp, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNC_REPLY", reply)
	t.Setenv("DOWNLOAD_PAYLOAD", payload)
	ssh := writeSyncSSH(t, dir, `case "$*" in
  *" sync "*) cat "$SYNC_REPLY" ;;
  *" download "*) cat "$DOWNLOAD_PAYLOAD" ;;
  *) exit 1 ;;
esac`)

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: []string{ssh}}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Errorf("<cache>/tunn = %q, want the downloaded payload", got)
	}
	if fi, _ := os.Stat(bin); fi.Mode().Perm() != 0o755 {
		t.Errorf("binary mode = %v, want 0755", fi.Mode())
	}
	skillFile := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")
	if b, err := os.ReadFile(skillFile); err != nil || string(b) != "SKILL-FOR-ROOM" {
		t.Errorf("skill = %q, %v; want the served skill", b, err)
	}
	if st := readStamp(filepath.Join(dir, "sync.stamp")); st.failures != 0 {
		t.Errorf("stamp failures = %d, want 0", st.failures)
	}
}

// A build whose sha does not match the download leaves the existing binary
// untouched and records a failure.
func TestRunShaMismatch(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TUNN_SYNC", "")
	dir := evalTempDir(t)
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("KEEP-ME"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, []byte("DIFFERENT"), 0o755); err != nil {
		t.Fatal(err)
	}
	reply := filepath.Join(dir, "reply.json")
	resp, _ := json.Marshal(map[string]string{"build": shaOf([]byte("expected")), "skill": "S"})
	if err := os.WriteFile(reply, resp, 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNC_REPLY", reply)
	t.Setenv("DOWNLOAD_PAYLOAD", payload)
	ssh := writeSyncSSH(t, dir, `case "$*" in
  *" sync "*) cat "$SYNC_REPLY" ;;
  *" download "*) cat "$DOWNLOAD_PAYLOAD" ;;
  *) exit 1 ;;
esac`)

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: []string{ssh}}); err == nil {
		t.Fatal("a checksum mismatch must return an error")
	}
	if got, _ := os.ReadFile(bin); string(got) != "KEEP-ME" {
		t.Errorf("<cache>/tunn = %q, want the untouched original", got)
	}
	if st := readStamp(filepath.Join(dir, "sync.stamp")); st.failures != 1 {
		t.Errorf("stamp failures = %d, want 1", st.failures)
	}
}

// A dev/package binary (not <cache>/tunn) is never replaced, even though the
// server advertises a different build.
func TestRunSkipsIneligibleBinary(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("TUNN_SYNC", "")
	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("KEEP-ME"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The download command must never run; if it does, exit non-zero loudly.
	ssh := writeSyncSSH(t, dir, `case "$*" in
  *" sync "*) echo '{"build":"deadbeef","skill":"S"}' ;;
  *" download "*) exit 9 ;;
  *) exit 1 ;;
esac`)

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return filepath.Join(dir, "dev-tunn"), nil }

	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: []string{ssh}}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got, _ := os.ReadFile(bin); string(got) != "KEEP-ME" {
		t.Errorf("<cache>/tunn = %q, want the untouched original", got)
	}
}

func TestSyncBaseArgsForOS(t *testing.T) {
	t.Parallel()
	unixArgs := strings.Join(syncBaseArgsFor("linux", "tunn.sh:2222"), " ")
	for _, want := range []string{
		"ControlMaster=auto",
		"ControlPath=",
		"ControlPersist=300",
		"BatchMode=yes",
		"-p 2222",
	} {
		if !strings.Contains(unixArgs, want) {
			t.Errorf("linux syncBaseArgsFor missing %q: %s", want, unixArgs)
		}
	}

	winArgs := strings.Join(syncBaseArgsFor("windows", "tunn.sh:2222"), " ")
	for _, banned := range []string{"ControlMaster", "ControlPath", "ControlPersist"} {
		if strings.Contains(winArgs, banned) {
			t.Errorf("windows syncBaseArgsFor must omit %q: %s", banned, winArgs)
		}
	}
	for _, want := range []string{"-T", "ConnectTimeout=5", "BatchMode=yes", "-p 2222"} {
		if !strings.Contains(winArgs, want) {
			t.Errorf("windows syncBaseArgsFor missing %q: %s", want, winArgs)
		}
	}
}

func TestRunRespectsPrefsAllFalseSkipsEverything(t *testing.T) {
	home := evalTempDir(t)
	t.Setenv("HOME", home)
	dataDir := filepath.Join(home, "data")
	stateDir := filepath.Join(home, "state")
	cacheDir := filepath.Join(home, "cache")
	if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: false}); err != nil {
		t.Fatal(err)
	}
	ssh := writeSyncSSH(t, home, "exit 99")
	if err := Run(context.Background(), Config{
		Relay:    "tunn.sh",
		CacheDir: cacheDir,
		StateDir: stateDir,
		DataDir:  dataDir,
		SSH:      []string{ssh},
	}); err != nil {
		t.Fatalf("Run with all prefs false = %v, want nil", err)
	}
	if _, err := os.Stat(filepath.Join(stateDir, "sync.stamp")); !os.IsNotExist(err) {
		t.Errorf("sync.stamp should not be created when all prefs are false")
	}
	if _, err := os.Stat(filepath.Join(stateDir, "sync.lock")); !os.IsNotExist(err) {
		t.Errorf("sync.lock should not be created when all prefs are false")
	}
}

func TestRunRespectsIndividualPrefs(t *testing.T) {
	home := evalTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("TUNN_SYNC", "1")
	dir := evalTempDir(t)
	dataDir := filepath.Join(dir, "data")

	// Disable Skill and AutoUpdate, keep only SSHConfig enabled.
	if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: false}); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("ORIG"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	// If download is called, fail loudly.
	ssh := writeSyncSSH(t, dir, `case "$*" in
  *" sync "*) echo '{"build":"deadbeef","skill":"# should not install"}' ;;
  *" download "*) exit 9 ;;
  *) exit 1 ;;
esac`)

	if err := Run(context.Background(), Config{
		Relay:    "tunn.sh",
		CacheDir: dir,
		StateDir: dir,
		DataDir:  dataDir,
		SSH:      []string{ssh},
	}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got, _ := os.ReadFile(bin); string(got) != "ORIG" {
		t.Errorf("AutoUpdate=false still replaced binary: %q", string(got))
	}
	if _, err := os.Stat(filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")); !os.IsNotExist(err) {
		t.Errorf("Skill=false still installed skill")
	}
}
