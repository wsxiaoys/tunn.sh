package clientsync

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/flock"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/skill"
	"tunn.sh/internal/ssh443/sshresolve"
)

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

type fakeSyncServer struct {
	addr      string
	signer    ssh.Signer
	mu        sync.Mutex
	commands  []string
	users     []string
	dialOpts  []sshresolve.RelayDialOptions
	dialCalls atomic.Int32
}

func startFakeSyncServer(t *testing.T, handler func(cmd string, stdout, stderr io.Writer) int) *fakeSyncServer {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}

	srv := &fakeSyncServer{signer: clientSigner}
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			srv.mu.Lock()
			srv.users = append(srv.users, meta.User())
			srv.mu.Unlock()
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	srv.addr = ln.Addr().String()

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				ssc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer ssc.Close()
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for req := range chReqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var p struct{ Command string }
							if err := ssh.Unmarshal(req.Payload, &p); err != nil {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								return
							}
							srv.mu.Lock()
							srv.commands = append(srv.commands, p.Command)
							srv.mu.Unlock()
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							code := handler(p.Command, ch, ch.Stderr())
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&struct{ Status uint32 }{Status: uint32(code)}))
							return
						}
					}()
				}
			}(c)
		}
	}()
	return srv
}

func (s *fakeSyncServer) dialFn(t *testing.T) sshresolve.RelayDialFunc {
	t.Helper()
	home := t.TempDir()
	return func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
		s.dialCalls.Add(1)
		s.mu.Lock()
		s.dialOpts = append(s.dialOpts, opts)
		s.mu.Unlock()
		opts.Relay = s.addr
		opts.Signers = []ssh.Signer{s.signer}
		opts.Mode = "off"
		opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
		opts.UserHome = func() (string, error) { return home, nil }
		return sshresolve.DialRelaySSH(ctx, opts)
	}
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
	var dialed atomic.Int32
	guard, err := flock.TryLock(filepath.Join(dir, "sync.lock"), 0o644)
	if err != nil {
		t.Fatalf("lock: %v", err)
	}
	defer guard.Release()
	if err := Run(context.Background(), Config{
		Relay:    "tunn.sh",
		CacheDir: dir,
		StateDir: dir,
		DataDir:  dir,
		dialRelay: func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			dialed.Add(1)
			return nil, false, nil
		},
	}); err != nil {
		t.Fatalf("Run under a held lock = %v, want nil", err)
	}
	if dialed.Load() != 0 {
		t.Error("Run dialed the relay though another sync held the lock")
	}
}

// A recent success keeps Run from calling the relay (the cooldown).
func TestRunCooldown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var dialed atomic.Int32
	if err := writeStamp(filepath.Join(dir, "sync.stamp"), stamp{last: time.Now().Unix(), failures: 0}); err != nil {
		t.Fatal(err)
	}
	if err := Run(context.Background(), Config{
		Relay:    "tunn.sh",
		CacheDir: dir,
		StateDir: dir,
		DataDir:  dir,
		dialRelay: func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			dialed.Add(1)
			return nil, false, nil
		},
	}); err != nil {
		t.Fatalf("Run within cooldown = %v, want nil", err)
	}
	if dialed.Load() != 0 {
		t.Error("Run dialed the relay within the cooldown")
	}
}

// TestRunApplies exercises the in-process DialRelaySSH sync + download flow:
// the relay returns a build (whose sha matches the downloaded payload) and a
// room ID. The binary at <cache>/tunn is replaced, the built-in skill is
// rendered and installed, and DialRelaySSH receives User="tunn",
// ConfigHost=DefaultTargetProbeHost, DataDir=cfg.DataDir, and cfg.SSH.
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
	dataDir := filepath.Join(dir, "custom-data")

	bin := filepath.Join(dir, selfupdate.BinaryName())
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("#!/bin/sh\nexit 0\n")
	resp, _ := json.Marshal(struct {
		Build string `json:"build"`
		Room  string `json:"room"`
	}{Build: shaOf(body), Room: "hazy-gecko-59"})

	platform := runtime.GOOS + "/" + runtime.GOARCH
	srv := startFakeSyncServer(t, func(cmd string, stdout, _ io.Writer) int {
		switch cmd {
		case "sync " + platform:
			_, _ = stdout.Write(resp)
			return 0
		case "download " + platform:
			_, _ = stdout.Write(body)
			return 0
		default:
			return 1
		}
	})

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	if runtime.GOOS == "windows" {
		oldPreflight := preflightCheck
		t.Cleanup(func() { preflightCheck = oldPreflight })
		preflightCheck = func(context.Context, string) error { return nil }
	}

	sshFlags := []string{"ssh", "-i", "/data/host_ed25519", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
	if err := Run(context.Background(), Config{
		Relay:     "tunn.sh",
		CacheDir:  dir,
		StateDir:  dir,
		DataDir:   dataDir,
		SSH:       sshFlags,
		dialRelay: srv.dialFn(t),
	}); err != nil {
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
	if b, err := os.ReadFile(skillFile); err != nil || string(b) != skill.Markdown("hazy-gecko-59", "") {
		t.Errorf("skill = %q, %v; want locally rendered skill for hazy-gecko-59", b, err)
	}
	if st := readStamp(filepath.Join(dir, "sync.stamp")); st.failures != 0 {
		t.Errorf("stamp failures = %d, want 0", st.failures)
	}
	if srv.dialCalls.Load() != 2 {
		t.Fatalf("dialCalls = %d, want 2 (sync + download)", srv.dialCalls.Load())
	}
	for i, opts := range srv.dialOpts {
		if opts.User != "tunn" {
			t.Errorf("dial[%d].User = %q, want tunn", i, opts.User)
		}
		if opts.ConfigHost != sshresolve.DefaultTargetProbeHost {
			t.Errorf("dial[%d].ConfigHost = %q, want %q", i, opts.ConfigHost, sshresolve.DefaultTargetProbeHost)
		}
		if opts.DataDir != dataDir {
			t.Errorf("dial[%d].DataDir = %q, want %q", i, opts.DataDir, dataDir)
		}
		if strings.Join(opts.SSH, " ") != strings.Join(sshFlags, " ") {
			t.Errorf("dial[%d].SSH = %v, want %v", i, opts.SSH, sshFlags)
		}
	}
	if _, err := os.Stat(sshresolve.RelayKnownHostsPath(dataDir)); err != nil {
		t.Errorf("relay_known_hosts not pinned in cfg.DataDir: %v", err)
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
	resp, _ := json.Marshal(map[string]string{"build": shaOf([]byte("expected")), "room": "hazy-gecko-59"})
	platform := runtime.GOOS + "/" + runtime.GOARCH
	srv := startFakeSyncServer(t, func(cmd string, stdout, _ io.Writer) int {
		switch cmd {
		case "sync " + platform:
			_, _ = stdout.Write(resp)
			return 0
		case "download " + platform:
			_, _ = io.WriteString(stdout, "DIFFERENT")
			return 0
		default:
			return 1
		}
	})

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	if err := Run(context.Background(), Config{
		Relay:     "tunn.sh",
		CacheDir:  dir,
		StateDir:  dir,
		DataDir:   dir,
		dialRelay: srv.dialFn(t),
	}); err == nil {
		t.Fatal("a checksum mismatch must return an error")
	}
	if got, _ := os.ReadFile(bin); string(got) != "KEEP-ME" {
		t.Errorf("<cache>/tunn = %q, want the untouched original", got)
	}
	if st := readStamp(filepath.Join(dir, "sync.stamp")); st.failures != 1 {
		t.Errorf("stamp failures = %d, want 1", st.failures)
	}
}

// TestRunDownloadRemoteError verifies that a non-zero exit from `download`
// surfaces the remote stderr error from DownloadStream.Close() before SHA
// verification and leaves the existing binary untouched with no temp files.
func TestRunDownloadRemoteError(t *testing.T) {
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
	partial := []byte("partial-binary")
	resp, _ := json.Marshal(map[string]string{"build": shaOf(partial), "room": "hazy-gecko-59"})
	platform := runtime.GOOS + "/" + runtime.GOARCH
	srv := startFakeSyncServer(t, func(cmd string, stdout, stderr io.Writer) int {
		switch cmd {
		case "sync " + platform:
			_, _ = stdout.Write(resp)
			return 0
		case "download " + platform:
			_, _ = stdout.Write(partial)
			_, _ = io.WriteString(stderr, "tunn.sh: download failed on relay\n")
			return 1
		default:
			return 1
		}
	})

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }

	err := Run(context.Background(), Config{
		Relay:     "tunn.sh",
		CacheDir:  dir,
		StateDir:  dir,
		DataDir:   dir,
		dialRelay: srv.dialFn(t),
	})
	if err == nil || !strings.Contains(err.Error(), "download failed on relay") {
		t.Fatalf("Run err = %v, want remote stderr error", err)
	}
	if got, _ := os.ReadFile(bin); string(got) != "KEEP-ME" {
		t.Errorf("<cache>/tunn = %q, want KEEP-ME untouched", got)
	}
	assertNoTempLeft(t, dir)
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
	platform := runtime.GOOS + "/" + runtime.GOARCH
	srv := startFakeSyncServer(t, func(cmd string, stdout, _ io.Writer) int {
		if cmd == "sync "+platform {
			_, _ = io.WriteString(stdout, `{"build":"deadbeef","room":"hazy-gecko-59"}`)
			return 0
		}
		return 9
	})

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return filepath.Join(dir, "dev-tunn"), nil }

	if err := Run(context.Background(), Config{
		Relay:     "tunn.sh",
		CacheDir:  dir,
		StateDir:  dir,
		DataDir:   dir,
		dialRelay: srv.dialFn(t),
	}); err != nil {
		t.Fatalf("Run = %v", err)
	}
	if got, _ := os.ReadFile(bin); string(got) != "KEEP-ME" {
		t.Errorf("<cache>/tunn = %q, want the untouched original", got)
	}
	if srv.dialCalls.Load() != 1 {
		t.Errorf("dialCalls = %d, want 1 (sync only)", srv.dialCalls.Load())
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
	var dialed atomic.Int32
	if err := Run(context.Background(), Config{
		Relay:    "tunn.sh",
		CacheDir: cacheDir,
		StateDir: stateDir,
		DataDir:  dataDir,
		dialRelay: func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			dialed.Add(1)
			return nil, false, nil
		},
	}); err != nil {
		t.Fatalf("Run with all prefs false = %v, want nil", err)
	}
	if dialed.Load() != 0 {
		t.Errorf("dialRelay called %d times when all prefs false", dialed.Load())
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

	platform := runtime.GOOS + "/" + runtime.GOARCH
	srv := startFakeSyncServer(t, func(cmd string, stdout, _ io.Writer) int {
		if cmd == "sync "+platform {
			_, _ = io.WriteString(stdout, `{"build":"deadbeef","room":"hazy-gecko-59"}`)
			return 0
		}
		return 9
	})

	if err := Run(context.Background(), Config{
		Relay:     "tunn.sh",
		CacheDir:  dir,
		StateDir:  dir,
		DataDir:   dataDir,
		dialRelay: srv.dialFn(t),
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

	platform := runtime.GOOS + "/" + runtime.GOARCH
	srv := startFakeSyncServer(t, func(cmd string, stdout, _ io.Writer) int {
		if cmd == "sync "+platform {
			_, _ = stdout.Write(resp)
			return 0
		}
		return 9
	})

	old := execPath
	t.Cleanup(func() { execPath = old })
	execPath = func() (string, error) { return bin, nil }
	if runtime.GOOS == "windows" {
		oldPreflight := preflightCheck
		t.Cleanup(func() { preflightCheck = oldPreflight })
		preflightCheck = func(context.Context, string) error { return nil }
	}

	if err := Run(context.Background(), Config{
		Relay:     "tunn.sh",
		CacheDir:  dir,
		StateDir:  dir,
		DataDir:   dir,
		dialRelay: srv.dialFn(t),
	}); err != nil {
		t.Fatalf("Run(download_url) = %v", err)
	}
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(body) {
		t.Errorf("<cache>/tunn = %q, want %q", got, body)
	}
	if srv.dialCalls.Load() != 1 {
		t.Errorf("dialCalls = %d, want 1 (sync only; HTTP used for download)", srv.dialCalls.Load())
	}
}

func TestRunCleansStaleBackupsBeforeCooldown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	var dialed atomic.Int32
	if err := writeStamp(filepath.Join(dir, "sync.stamp"), stamp{last: time.Now().Unix(), failures: 0}); err != nil {
		t.Fatal(err)
	}
	staleBak := filepath.Join(dir, selfupdate.BinaryName()+".old.4242.aabbccddeeff")
	if err := os.WriteFile(staleBak, []byte("stale-old-binary"), 0o755); err != nil {
		t.Fatal(err)
	}

	if err := Run(context.Background(), Config{
		Relay:    "tunn.sh",
		CacheDir: dir,
		StateDir: dir,
		DataDir:  dir,
		dialRelay: func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			dialed.Add(1)
			return nil, false, nil
		},
	}); err != nil {
		t.Fatalf("Run within cooldown = %v, want nil", err)
	}
	if dialed.Load() != 0 {
		t.Error("Run dialed the relay within the cooldown")
	}
	if _, err := os.Stat(staleBak); !os.IsNotExist(err) {
		t.Errorf("stale backup %s was not cleaned up before cooldown early-return", staleBak)
	}
}

func TestRunSkillDualRolePreservesLiveLocalNode(t *testing.T) {
	platform := runtime.GOOS + "/" + runtime.GOARCH

	runSyncCase := func(t *testing.T, stateSetup func(t *testing.T, stateDir string), wantNode string) {
		t.Helper()
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("TUNN_SYNC", "")
		dir := evalTempDir(t)
		stateDir := filepath.Join(dir, "state")
		if err := os.MkdirAll(stateDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if stateSetup != nil {
			stateSetup(t, stateDir)
		}
		oldExec := execPath
		t.Cleanup(func() { execPath = oldExec })
		execPath = func() (string, error) { return filepath.Join(dir, "dev-tunn"), nil }
		srv := startFakeSyncServer(t, func(cmd string, stdout, _ io.Writer) int {
			if cmd == "sync "+platform {
				_, _ = io.WriteString(stdout, `{"room":"hazy-gecko-59"}`)
				return 0
			}
			return 9
		})
		if err := Run(context.Background(), Config{
			Relay:     "tunn.sh",
			CacheDir:  filepath.Join(dir, "cache"),
			StateDir:  stateDir,
			DataDir:   filepath.Join(dir, "data"),
			dialRelay: srv.dialFn(t),
		}); err != nil {
			t.Fatalf("Run = %v", err)
		}
		skillFile := filepath.Join(home, ".agents", "skills", "tunn", "SKILL.md")
		got, err := os.ReadFile(skillFile)
		if err != nil {
			t.Fatalf("read SKILL.md: %v", err)
		}
		want := skill.Markdown("hazy-gecko-59", wantNode)
		if string(got) != want {
			t.Errorf("SKILL.md mismatch for wantNode=%q", wantNode)
		}
	}

	writeStatus := func(t *testing.T, stateDir string, holdLock bool, rawJSON string) {
		t.Helper()
		if holdLock {
			g, err := flock.TryLock(filepath.Join(stateDir, "daemon.pid"), 0o644)
			if err != nil {
				t.Fatalf("lock daemon.pid: %v", err)
			}
			t.Cleanup(func() { _ = g.Release() })
		} else {
			if err := os.WriteFile(filepath.Join(stateDir, "daemon.pid"), []byte("4242\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(stateDir, "daemon.json"), []byte(rawJSON), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("pure_caller_writes_room_only_skill", func(t *testing.T) {
		runSyncCase(t, nil, "")
	})

	t.Run("live_same_room_node_preserves_node_name", func(t *testing.T) {
		runSyncCase(t, func(t *testing.T, stateDir string) {
			writeStatus(t, stateDir, true, `{"state":"connected","room":"hazy-gecko-59","node":"workstation-a"}`)
		}, "workstation-a")
	})

	t.Run("live_different_room_node_is_not_reused", func(t *testing.T) {
		runSyncCase(t, func(t *testing.T, stateDir string) {
			writeStatus(t, stateDir, true, `{"state":"connected","room":"sunny-otter-01","node":"workstation-a"}`)
		}, "")
	})

	t.Run("stale_daemon_json_without_lock_writes_room_only_skill", func(t *testing.T) {
		runSyncCase(t, func(t *testing.T, stateDir string) {
			writeStatus(t, stateDir, false, `{"state":"connected","room":"hazy-gecko-59","node":"workstation-a"}`)
		}, "")
	})

	t.Run("reconnecting_daemon_writes_room_only_skill", func(t *testing.T) {
		runSyncCase(t, func(t *testing.T, stateDir string) {
			writeStatus(t, stateDir, true, `{"state":"reconnecting","room":"hazy-gecko-59","node":"workstation-a"}`)
		}, "")
	})

	t.Run("invalid_node_name_falls_back_to_room_only_skill", func(t *testing.T) {
		runSyncCase(t, func(t *testing.T, stateDir string) {
			writeStatus(t, stateDir, true, `{"state":"connected","room":"hazy-gecko-59","node":"Bad Node\nEvil"}`)
		}, "")
	})
}
