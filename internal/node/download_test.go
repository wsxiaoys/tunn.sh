//go:build unix

package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"

	"tunn.sh/internal/buildinfo"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/selfupdate"
)

// stageDownload writes a payload and a stand-in `ssh` that cats it to stdout,
// returning a Config whose CacheDir is seeded with an existing $cache/tunn so a
// test can prove a rejected update leaves it untouched.
func stageDownload(t *testing.T, body string) (Config, string) {
	t.Helper()
	dir := t.TempDir()
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	ssh := filepath.Join(dir, "ssh")
	if err := os.WriteFile(ssh, []byte("cat "+shQuote(payload)+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD-CACHE-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	return Config{Server: "tunn.sh", SSH: []string{"/bin/sh", ssh}, CacheDir: dir}, bin
}

// shaOf is the hex sha256 of a payload's bytes.
func shaOf(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func assertNoTempLeft(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "tunn.dl.") {
			t.Errorf("a rejected download left a temp file behind: %s", e.Name())
		}
	}
}

// The `tmp version` pre-flight check runs the real downloaded binary: a binary
// that exits non-zero, is not executable at all, or hangs past the deadline is
// rejected before the rename, leaving the existing $cache/tunn untouched. A
// working binary passes.
func TestDownloadSelfPreflight(t *testing.T) {
	oldPrefix := selfupdate.AllowedURLPrefix
	selfupdate.AllowedURLPrefix = ""
	t.Cleanup(func() { selfupdate.AllowedURLPrefix = oldPrefix })
	// Keep sequential: selfupdate.Download writes and directly execs a fresh
	// temp binary, which can hit Linux ETXTBSY (golang/go#22315) if a sibling
	// parallel test forks concurrently while the file is open for writing.
	cases := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{"working binary", "#!/bin/sh\nexit 0\n", false},
		{"non-zero exit", "#!/bin/sh\nexit 1\n", true},
		{"not a program", "this is not an executable\n", true},
		{"hangs past the deadline", "#!/bin/sh\nexec sleep 30\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg, bin := stageDownload(t, tc.body)
			err := downloadSelf(context.Background(), cfg, shaOf(tc.body))
			if tc.wantErr && err == nil {
				t.Fatal("downloadSelf accepted a binary that fails the pre-flight check")
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("downloadSelf = %v, want nil", err)
			}
			got, _ := os.ReadFile(bin)
			if tc.wantErr {
				if string(got) != "OLD-CACHE-BINARY" {
					t.Errorf("$cache/tunn = %q, want the old binary untouched", got)
				}
				assertNoTempLeft(t, cfg.CacheDir)
			} else if string(got) != tc.body {
				t.Errorf("$cache/tunn = %q, want the payload", got)
			}
		})
	}
}

// TestDownloadSelfPassesFallbackProxyCommand verifies that downloadSelf passes
// the :443 ProxyCommand option when cfg.sshFallback is set (or TUNN_SSH_443=always).
func TestDownloadSelfPassesFallbackProxyCommand(t *testing.T) {
	oldPrefix := selfupdate.AllowedURLPrefix
	selfupdate.AllowedURLPrefix = ""
	t.Cleanup(func() { selfupdate.AllowedURLPrefix = oldPrefix })

	t.Setenv(ssh443Env, "auto")
	t.Setenv(ssh443URLEnv, "")

	dir := t.TempDir()
	body := "#!/bin/sh\nexit 0\n"
	payload := filepath.Join(dir, "payload")
	if err := os.WriteFile(payload, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	argsFile := filepath.Join(dir, "ssh.args")
	sshScript := filepath.Join(dir, "ssh")
	script := "printf '%s\\n' \"$@\" > " + shQuote(argsFile) + "\ncat " + shQuote(payload) + "\n"
	if err := os.WriteFile(sshScript, []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Server:      "tunn.sh",
		SSH:         []string{"/bin/sh", sshScript},
		CacheDir:    dir,
		sshFallback: true,
	}
	if err := downloadSelf(context.Background(), cfg, shaOf(body)); err != nil {
		t.Fatalf("downloadSelf = %v", err)
	}
	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("read ssh args: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	i := slices.IndexFunc(lines, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
	if i <= 0 || lines[i-1] != "-o" {
		t.Fatalf("downloadSelf ssh args missing -o ProxyCommand=...: %v", lines)
	}
	pc := strings.TrimPrefix(lines[i], "ProxyCommand=")
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "wss://tunn.sh:443") {
		t.Fatalf("ProxyCommand = %q; want _ssh443 and wss://tunn.sh:443", pc)
	}
}

// TestHandshakePropagatesFallbackToUpgrade verifies that handshake(..., fallback=true)
// propagates cfg.sshFallback = true into upgradeOnWelcome -> downloadClient so
// self-upgrade downloads use the :443 ProxyCommand fallback.
func TestHandshakePropagatesFallbackToUpgrade(t *testing.T) {
	t.Setenv(ssh443Env, "auto")
	t.Setenv(ssh443URLEnv, "")

	cacheDir := t.TempDir()
	bin := filepath.Join(cacheDir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	dataDir := t.TempDir()
	if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: true}); err != nil {
		t.Fatal(err)
	}

	c1, c2 := net.Pipe()
	defer c1.Close()
	defer c2.Close()

	clientSess, err := yamux.Client(c1, yamuxcfg.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer clientSess.Close()
	serverSess, err := yamux.Server(c2, yamuxcfg.Config())
	if err != nil {
		t.Fatal(err)
	}
	defer serverSess.Close()

	gotCfgCh := make(chan Config, 1)
	srv := newInnerServer(hostKey(t), "")
	srv.log = &bytes.Buffer{}

	cfg := Config{
		Server:   "tunn.sh",
		SSH:      []string{"ssh", "-i", "/keys/node"},
		CacheDir: cacheDir,
		StateDir: t.TempDir(),
		DataDir:  dataDir,
		Log:      &lockedBuf{},
		hooks: &nodeHooks{
			selfBuild:  func() string { return "aaaa" },
			execPath:   func() (string, error) { return bin, nil },
			ssh443Mode: func() string { return "auto" },
			downloadClient: func(_ context.Context, got Config, _ string) error {
				gotCfgCh <- got
				return errors.New("stop after capturing cfg")
			},
		},
	}

	go func() {
		st, err := serverSess.AcceptStream()
		if err != nil {
			return
		}
		ctrl := proto.NewConn(st)
		if _, err := ctrl.Recv(); err != nil {
			return
		}
		_ = ctrl.Send(proto.Msg{
			Type:        proto.TypeWelcome,
			Room:        "r1",
			Name:        "node1",
			Build:       "bbbb",
			DownloadURL: "https://releases.example.com/prod/tunn-linux-amd64",
		})
	}()

	var connected bool
	hsDone := make(chan error, 1)
	go func() {
		hsDone <- handshake(clientSess, cfg, srv, nil, &connected, true)
	}()

	var gotCfg Config
	select {
	case gotCfg = <-gotCfgCh:
	case <-time.After(5 * time.Second):
		t.Fatal("downloadClient was not invoked by handshake -> upgradeOnWelcome")
	}
	_ = serverSess.Close()
	_ = clientSess.Close()
	select {
	case <-hsDone:
	case <-time.After(5 * time.Second):
		t.Fatal("handshake did not exit after closing yamux session")
	}

	if !gotCfg.sshFallback {
		t.Fatal("gotCfg.sshFallback = false, want true")
	}
	if gotCfg.downloadURL != "https://releases.example.com/prod/tunn-linux-amd64" {
		t.Fatalf("gotCfg.downloadURL = %q, want %q", gotCfg.downloadURL, "https://releases.example.com/prod/tunn-linux-amd64")
	}
	cmd := downloadCommand(gotCfg)
	i := slices.IndexFunc(cmd, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
	if i <= 0 || cmd[i-1] != "-o" {
		t.Fatalf("downloadCommand(gotCfg) missing -o ProxyCommand=...: %v", cmd)
	}
	pc := strings.TrimPrefix(cmd[i], "ProxyCommand=")
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "wss://tunn.sh:443") {
		t.Fatalf("ProxyCommand = %q; want _ssh443 and wss://tunn.sh:443", pc)
	}
}

// TestHandshakeHelloCarriesClientBuild verifies that the hello sent by
// handshake carries Client with SHA256 from the selfBuild hook and
// Commit/Version from buildinfo.
func TestHandshakeHelloCarriesClientBuild(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		sha  string
	}{
		{"reports_running_build", "aaaa1111bbbb2222"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cacheDir := t.TempDir()
			dataDir := t.TempDir()
			if err := prefs.Save(dataDir, prefs.Prefs{SSHConfig: true, Skill: false, AutoUpdate: false}); err != nil {
				t.Fatal(err)
			}

			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()

			clientSess, err := yamux.Client(c1, yamuxcfg.Config())
			if err != nil {
				t.Fatal(err)
			}
			defer clientSess.Close()
			serverSess, err := yamux.Server(c2, yamuxcfg.Config())
			if err != nil {
				t.Fatal(err)
			}
			defer serverSess.Close()

			srv := newInnerServer(hostKey(t), "")
			srv.log = &bytes.Buffer{}

			cfg := Config{
				Server:   "tunn.sh",
				SSH:      []string{"ssh", "-i", "/keys/node"},
				CacheDir: cacheDir,
				StateDir: t.TempDir(),
				DataDir:  dataDir,
				Log:      &lockedBuf{},
				hooks: &nodeHooks{
					selfBuild: func() string { return tc.sha },
				},
			}

			helloCh := make(chan proto.Msg, 1)
			go func() {
				st, err := serverSess.AcceptStream()
				if err != nil {
					return
				}
				ctrl := proto.NewConn(st)
				hello, err := ctrl.Recv()
				if err != nil {
					return
				}
				helloCh <- hello
				_ = ctrl.Send(proto.Msg{Type: proto.TypeError, Error: "done"})
			}()

			var connected bool
			hsDone := make(chan error, 1)
			go func() {
				hsDone <- handshake(clientSess, cfg, srv, nil, &connected, false)
			}()

			var hello proto.Msg
			select {
			case hello = <-helloCh:
			case <-time.After(5 * time.Second):
				t.Fatal("server did not receive hello")
			}
			_ = serverSess.Close()
			_ = clientSess.Close()
			select {
			case <-hsDone:
			case <-time.After(5 * time.Second):
				t.Fatal("handshake did not exit")
			}

			if hello.Client == nil {
				t.Fatalf("hello.Client = nil, want populated ClientBuild")
			}
			if hello.Client.SHA256 != tc.sha {
				t.Errorf("hello.Client.SHA256 = %q, want %q", hello.Client.SHA256, tc.sha)
			}
			if hello.Client.Commit != buildinfo.Commit() {
				t.Errorf("hello.Client.Commit = %q, want %q", hello.Client.Commit, buildinfo.Commit())
			}
			if hello.Client.Version != strings.TrimSpace(buildinfo.Version) {
				t.Errorf("hello.Client.Version = %q, want %q", hello.Client.Version, strings.TrimSpace(buildinfo.Version))
			}
		})
	}
}

// The hello's Client must carry the RELEASE-identifying Version and the VCS
// Commit, not just a sha256. Nothing else pins those two: the handshake test
// runs in an environment with no stamped Version and no revision override, so
// it compares "" to "" and a hardcoded-empty Version would still pass. This is
// deliberately NOT parallel — it stamps the buildinfo package vars and restores
// them (sequential tests finish before any parallel test resumes).
// Not parallel: mutates package-global buildinfo.Version/Commit.
func TestClientBuildFields(t *testing.T) {
	prevVersion, prevRevision := buildinfo.Version, buildinfo.Revision
	t.Cleanup(func() { buildinfo.Version, buildinfo.Revision = prevVersion, prevRevision })
	buildinfo.Version = " v1.2.3 "
	buildinfo.Revision = "0123456789abcdef0123456789abcdef01234567"

	cfg := Config{
		CacheDir: t.TempDir(),
		hooks: &nodeHooks{
			selfBuild: func() string { return "deadbeef" },
		},
	}
	c := clientBuild(cfg)
	if c == nil {
		t.Fatal("clientBuild() = nil, want a populated ClientBuild")
	}
	if c.Version != "v1.2.3" {
		t.Errorf("Client.Version = %q, want %q (whitespace trimmed)", c.Version, "v1.2.3")
	}
	if c.Commit != "0123456789ab" {
		t.Errorf("Client.Commit = %q, want %q (the 12-char revision prefix)", c.Commit, "0123456789ab")
	}
	if c.SHA256 != "deadbeef" {
		t.Errorf("Client.SHA256 = %q, want %q (from the selfBuild hook, never a fresh hash)", c.SHA256, "deadbeef")
	}
}

// TestDownloadSelfHTTP verifies that downloadSelf fetches over HTTP(S) without
// invoking SSH when cfg.downloadURL is set.
func TestDownloadSelfHTTP(t *testing.T) {
	body := "#!/bin/sh\nexit 0\n"
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(body))
	}))
	defer ts.Close()

	oldPrefix := selfupdate.AllowedURLPrefix
	selfupdate.AllowedURLPrefix = ts.URL + "/"
	t.Cleanup(func() { selfupdate.AllowedURLPrefix = oldPrefix })

	dir := t.TempDir()
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Server:      "tunn.sh",
		SSH:         []string{"/nonexistent-ssh-must-not-be-called"},
		CacheDir:    dir,
		downloadURL: ts.URL + "/tunn-linux-amd64",
	}
	if err := downloadSelf(context.Background(), cfg, shaOf(body)); err != nil {
		t.Fatalf("downloadSelf(HTTP) = %v, want nil", err)
	}
	got, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != body {
		t.Errorf("$cache/tunn = %q, want %q", got, body)
	}
}
