package clientsync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/flock"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/skill"
)

const syncTestHelperArg = "-tunn-sync-helper="

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], syncTestHelperArg) {
		mode := strings.TrimPrefix(os.Args[1], syncTestHelperArg)
		os.Exit(runSyncTestHelper(mode, os.Args[2:]))
	}
	os.Exit(m.Run())
}

func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

func splitSyncHelperArgs(args []string) (params, sshArgs []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

func hasArg(args []string, target string) bool {
	for _, a := range args {
		if a == target {
			return true
		}
	}
	return false
}

func runSyncTestHelper(mode string, args []string) int {
	params, sshArgs := splitSyncHelperArgs(args)
	switch mode {
	case "touch":
		if len(params) < 1 {
			return 2
		}
		if err := os.WriteFile(params[0], nil, 0o644); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		return 0
	case "cat":
		if len(params) < 1 {
			return 2
		}
		b, err := os.ReadFile(params[0])
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		_, _ = os.Stdout.Write(b)
		return 0
	case "exit":
		if len(params) < 1 {
			return 1
		}
		code, err := strconv.Atoi(params[0])
		if err != nil {
			return 1
		}
		return code
	case "sync-cat":
		if len(params) < 2 {
			return 2
		}
		var path string
		switch {
		case hasArg(sshArgs, "sync"):
			path = params[0]
		case hasArg(sshArgs, "download"):
			path = params[1]
		default:
			return 1
		}
		b, err := os.ReadFile(path)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		_, _ = os.Stdout.Write(b)
		return 0
	case "sync-inline":
		if len(params) < 1 {
			return 2
		}
		switch {
		case hasArg(sshArgs, "sync"):
			_, _ = fmt.Fprintln(os.Stdout, params[0])
			return 0
		case hasArg(sshArgs, "download"):
			return 9
		default:
			return 1
		}
	case "sync-record":
		// params: [argLogPath, syncRespPath, downloadBinPath]
		if len(params) < 3 {
			return 2
		}
		f, err := os.OpenFile(params[0], os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		_, _ = fmt.Fprintln(f, strings.Join(sshArgs, " "))
		_ = f.Close()
		var path string
		switch {
		case hasArg(sshArgs, "sync"):
			path = params[1]
		case hasArg(sshArgs, "download"):
			path = params[2]
		default:
			return 1
		}
		b, err := os.ReadFile(path)
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		_, _ = os.Stdout.Write(b)
		return 0
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown sync test helper mode: %q\n", mode)
		return 2
	}
}

func evalTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		return resolved
	}
	return dir
}

func shaOf(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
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

func TestTryLock(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "sync.lock")
	g1, err := flock.TryLock(path, 0o644)
	if err != nil {
		t.Fatalf("first lock should be acquired: %v", err)
	}
	if g2, err := flock.TryLock(path, 0o644); err == nil {
		_ = g2.Release()
		t.Error("a second concurrent lock must fail")
	}
	_ = g1.Release()
	g2, err := flock.TryLock(path, 0o644)
	if err != nil {
		t.Errorf("the lock should be acquirable after release: %v", err)
	}
	_ = g2.Release()
}

// When a sync holds the lock, Run bows out without touching the relay.
func TestRunFlockConcurrency(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	ssh := []string{testExe(t), syncTestHelperArg + "touch", marker, "--"}
	guard, err := flock.TryLock(filepath.Join(dir, "sync.lock"), 0o644)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	defer guard.Release()
	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: ssh}); err != nil {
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
	ssh := []string{testExe(t), syncTestHelperArg + "touch", marker, "--"}
	if err := writeStamp(filepath.Join(dir, "sync.stamp"), stamp{last: time.Now().Unix(), failures: 0}); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: ssh}); err != nil {
		t.Fatalf("Run within cooldown = %v, want nil", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("Run ran ssh within the cooldown")
	}
}

// TestRunApplies is the integration path with a fake ssh: it returns a
// build (whose sha matches a downloaded payload) and a room ID. The binary at
// <cache>/tunn is replaced and the built-in skill is rendered and installed.
func TestRunApplies(t *testing.T) {
	oldPrefix := selfupdate.AllowedURLPrefix
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ""
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_SYNC", "")
	dir := evalTempDir(t)

	bin := filepath.Join(dir, selfupdate.BinaryName())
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
		Room  string `json:"room"`
	}{Build: shaOf(body), Room: "hazy-gecko-59"})
	if err := os.WriteFile(reply, resp, 0o644); err != nil {
		t.Fatal(err)
	}
	ssh := []string{testExe(t), syncTestHelperArg + "sync-cat", reply, payload, "--"}

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	if runtime.GOOS == "windows" {
		oldPreflight := preflightCheck
		t.Cleanup(func() { preflightCheck = oldPreflight })
		preflightCheck = func(context.Context, string) error { return nil }
	}

	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: ssh}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Errorf("<cache>/tunn = %q, want the downloaded payload", got)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(bin); fi.Mode().Perm() != 0o755 {
			t.Errorf("binary mode = %v, want 0755", fi.Mode())
		}
	}
	skillFile := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")
	if b, err := os.ReadFile(skillFile); err != nil || string(b) != skill.Markdown("hazy-gecko-59") {
		t.Errorf("skill = %q, %v; want locally rendered skill for hazy-gecko-59", b, err)
	}
	if st := readStamp(filepath.Join(dir, "sync.stamp")); st.failures != 0 {
		t.Errorf("stamp failures = %d, want 0", st.failures)
	}
}

// A build whose sha does not match the download leaves the existing binary
// untouched and records a failure.
func TestRunShaMismatch(t *testing.T) {
	oldPrefix := selfupdate.AllowedURLPrefix
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ""
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})

	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_SYNC", "")
	dir := evalTempDir(t)
	bin := filepath.Join(dir, selfupdate.BinaryName())
	if err := os.WriteFile(bin, []byte("KEEP-ME"), 0o755); err != nil {
		t.Fatal(err)
	}
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, []byte("DIFFERENT"), 0o755); err != nil {
		t.Fatal(err)
	}
	reply := filepath.Join(dir, "reply.json")
	resp, _ := json.Marshal(map[string]string{"build": shaOf([]byte("expected")), "room": "hazy-gecko-59"})
	if err := os.WriteFile(reply, resp, 0o644); err != nil {
		t.Fatal(err)
	}
	ssh := []string{testExe(t), syncTestHelperArg + "sync-cat", reply, payload, "--"}

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: ssh}); err == nil {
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
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_SYNC", "")
	dir := t.TempDir()
	bin := filepath.Join(dir, selfupdate.BinaryName())
	if err := os.WriteFile(bin, []byte("KEEP-ME"), 0o755); err != nil {
		t.Fatal(err)
	}
	// The download command must never run; if it does, exit non-zero loudly.
	ssh := []string{testExe(t), syncTestHelperArg + "sync-inline", `{"build":"deadbeef","room":"hazy-gecko-59"}`, "--"}

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return filepath.Join(dir, "dev-tunn"), nil }

	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: ssh}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got, _ := os.ReadFile(bin); string(got) != "KEEP-ME" {
		t.Errorf("<cache>/tunn = %q, want the untouched original", got)
	}
}

func TestRunRespectsPrefsAllFalseSkipsEverything(t *testing.T) {
	home := evalTempDir(t)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	dataDir := filepath.Join(home, "data")
	stateDir := filepath.Join(home, "state")
	cacheDir := filepath.Join(home, "cache")
	if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: false, Skill: false, AutoUpdate: false}); err != nil {
		t.Fatal(err)
	}
	ssh := []string{testExe(t), syncTestHelperArg + "exit", "99", "--"}
	if err := Run(context.Background(), Config{
		Relay:    "tunn.sh",
		CacheDir: cacheDir,
		StateDir: stateDir,
		DataDir:  dataDir,
		SSH:      ssh,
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
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_SYNC", "1")
	dir := evalTempDir(t)
	dataDir := filepath.Join(dir, "data")

	// Disable Skill and AutoUpdate, keep only SSHConfig enabled.
	if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: false}); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, selfupdate.BinaryName())
	if err := os.WriteFile(bin, []byte("ORIG"), 0o755); err != nil {
		t.Fatal(err)
	}
	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	// If download is called, fail loudly.
	ssh := []string{testExe(t), syncTestHelperArg + "sync-inline", `{"build":"deadbeef","room":"hazy-gecko-59"}`, "--"}

	if err := Run(context.Background(), Config{
		Relay:    "tunn.sh",
		CacheDir: dir,
		StateDir: dir,
		DataDir:  dataDir,
		SSH:      ssh,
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

func TestRunAppliesWithDownloadURL(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("TUNN_SYNC", "")
	dir := evalTempDir(t)

	bin := filepath.Join(dir, selfupdate.BinaryName())
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("#!/bin/sh\nexit 0\n")
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(body)
	}))
	defer ts.Close()

	oldPrefix := selfupdate.AllowedURLPrefix
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ts.URL + "/"
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})

	resp, _ := json.Marshal(struct {
		Build       string `json:"build"`
		DownloadURL string `json:"download_url"`
		Room        string `json:"room"`
	}{Build: shaOf(body), DownloadURL: ts.URL + "/tunn", Room: "hazy-gecko-59"})

	// sync-inline fails if ssh download is called, proving HTTPS download_url was used.
	ssh := []string{testExe(t), syncTestHelperArg + "sync-inline", string(resp), "--"}

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }
	if runtime.GOOS == "windows" {
		oldPreflight := preflightCheck
		t.Cleanup(func() { preflightCheck = oldPreflight })
		preflightCheck = func(context.Context, string) error { return nil }
	}

	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: ssh}); err != nil {
		t.Fatalf("Run(download_url) = %v", err)
	}
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Errorf("<cache>/tunn = %q, want %q", got, body)
	}
}

func TestSyncBaseArgsProxyCommandModes(t *testing.T) {
	sshCmd := []string{"ssh", "-i", "/data/host_ed25519", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
	t.Setenv("TUNN_SSH_443_URL", "")

	cases := []struct {
		name       string
		mode       string
		relay      string
		wantSubstr []string
		banSubstr  []string
	}{
		{
			name:  "auto mode uses probe.tunn Happy Eyeballs ProxyCommand",
			mode:  "auto",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-o ProxyCommand=",
				"_ssh443",
				"--tcp-host",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
				"-i /data/host_ed25519",
			},
			banSubstr: []string{"ProxyCommand=none"},
		},
		{
			name:  "always mode uses probe.tunn direct :443 ProxyCommand",
			mode:  "always",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-o ProxyCommand=",
				"_ssh443",
				"--relay tunn.sh",
				"--ssh-host probe.tunn",
				"-i /data/host_ed25519",
			},
			banSubstr: []string{"--tcp-host", "ProxyCommand=none"},
		},
		{
			name:       "off mode sets ProxyCommand=none",
			mode:       "off",
			relay:      "tunn.sh",
			wantSubstr: []string{"-o ProxyCommand=none"},
			banSubstr:  []string{"_ssh443"},
		},
		{
			name:       "non-22 relay without :443 URL sets ProxyCommand=none",
			mode:       "auto",
			relay:      "relay.example:2222",
			wantSubstr: []string{"-o ProxyCommand=none", "-p 2222"},
			banSubstr:  []string{"_ssh443"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TUNN_SSH_443", tc.mode)
			got := strings.Join(syncBaseArgs(context.Background(), tc.relay, sshCmd), " ")
			for _, want := range tc.wantSubstr {
				if !strings.Contains(got, want) {
					t.Errorf("syncBaseArgs = %q, missing %q", got, want)
				}
			}
			for _, ban := range tc.banSubstr {
				if strings.Contains(got, ban) {
					t.Errorf("syncBaseArgs = %q, unexpectedly contains %q", got, ban)
				}
			}
		})
	}
}

func TestRunAndDownloadBinaryPassTargetProxyCommand(t *testing.T) {
	oldPrefix := selfupdate.AllowedURLPrefix
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ""
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})

	oldPreflight := preflightCheck
	preflightCheck = func(context.Context, string) error { return nil }
	t.Cleanup(func() { preflightCheck = oldPreflight })

	t.Setenv("TUNN_SYNC", "")
	t.Setenv("TUNN_SSH_443_URL", "")

	cases := []struct {
		name       string
		mode       string
		relay      string
		wantSubstr []string
		banSubstr  []string
	}{
		{
			name:  "auto mode",
			mode:  "auto",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-o ProxyCommand=",
				"--ssh-host probe.tunn",
				"--tcp-host",
			},
			banSubstr: []string{"ProxyCommand=none"},
		},
		{
			name:  "always mode",
			mode:  "always",
			relay: "tunn.sh",
			wantSubstr: []string{
				"-o ProxyCommand=",
				"--ssh-host probe.tunn",
			},
			banSubstr: []string{"--tcp-host", "ProxyCommand=none"},
		},
		{
			name:       "off mode",
			mode:       "off",
			relay:      "tunn.sh",
			wantSubstr: []string{"-o ProxyCommand=none"},
			banSubstr:  []string{"_ssh443"},
		},
		{
			name:       "non-22 relay without :443 URL",
			mode:       "auto",
			relay:      "relay.example:2222",
			wantSubstr: []string{"-o ProxyCommand=none", "-p 2222"},
			banSubstr:  []string{"_ssh443"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("TUNN_SSH_443", tc.mode)

			dir := evalTempDir(t)
			bin := filepath.Join(dir, selfupdate.BinaryName())
			if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
				t.Fatal(err)
			}
			newBody := []byte("#!/bin/sh\nexit 0\n")
			dlPath := filepath.Join(dir, "new-bin")
			if err := os.WriteFile(dlPath, newBody, 0o755); err != nil {
				t.Fatal(err)
			}
			respBytes, _ := json.Marshal(struct {
				Build string `json:"build"`
				Room  string `json:"room"`
			}{Build: shaOf(newBody)})
			respPath := filepath.Join(dir, "sync-resp.json")
			if err := os.WriteFile(respPath, respBytes, 0o644); err != nil {
				t.Fatal(err)
			}
			argLog := filepath.Join(dir, "ssh-args.log")

			oldExec := execPath
			execPath = func() (string, error) { return bin, nil }
			t.Cleanup(func() { execPath = oldExec })

			ssh := []string{testExe(t), syncTestHelperArg + "sync-record", argLog, respPath, dlPath, "--"}
			if err := Run(context.Background(), Config{
				Relay:    tc.relay,
				CacheDir: dir,
				StateDir: dir,
				DataDir:  dir,
				SSH:      ssh,
			}); err != nil {
				t.Fatalf("Run(%s) = %v", tc.name, err)
			}
			raw, err := os.ReadFile(argLog)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
			if len(lines) != 2 {
				t.Fatalf("expected 2 ssh invocations (sync + download), got %d:\n%s", len(lines), string(raw))
			}
			for i, kind := range []string{"sync", "download"} {
				line := lines[i]
				if !strings.Contains(line, kind) {
					t.Errorf("invocation %d = %q, want %s command", i, line, kind)
				}
				for _, want := range tc.wantSubstr {
					if !strings.Contains(line, want) {
						t.Errorf("%s invocation = %q, missing %q", kind, line, want)
					}
				}
				for _, ban := range tc.banSubstr {
					if strings.Contains(line, ban) {
						t.Errorf("%s invocation = %q, unexpectedly contains %q", kind, line, ban)
					}
				}
			}
		})
	}
}

func TestRunCleansStaleBackupsBeforeCooldown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	marker := filepath.Join(dir, "ran")
	ssh := []string{testExe(t), syncTestHelperArg + "touch", marker, "--"}
	if err := writeStamp(filepath.Join(dir, "sync.stamp"), stamp{last: time.Now().Unix(), failures: 0}); err != nil {
		t.Fatal(err)
	}
	staleBak := filepath.Join(dir, selfupdate.BinaryName()+".old.4242.aabbccddeeff")
	if err := os.WriteFile(staleBak, []byte("stale-old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := Run(context.Background(), Config{Relay: "tunn.sh", CacheDir: dir, StateDir: dir, SSH: ssh}); err != nil {
		t.Fatalf("Run within cooldown = %v, want nil", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Error("Run ran ssh within the cooldown")
	}
	if _, err := os.Stat(staleBak); !os.IsNotExist(err) {
		t.Errorf("stale backup %s was not cleaned up before cooldown early-return", staleBak)
	}
}
