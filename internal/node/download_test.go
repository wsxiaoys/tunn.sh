//go:build unix

package node

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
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
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/buildinfo"
	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/selfupdate"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
)

func startDownloadSSHServer(t *testing.T, wantCmd, body string) (string, *sync.WaitGroup) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer conn.Close()
				srvCfg := &ssh.ServerConfig{
					PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
						return &ssh.Permissions{}, nil
					},
				}
				srvCfg.AddHostKey(hostSigner)
				sc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					if nc.ChannelType() != "session" {
						_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, creqs, err := nc.Accept()
					if err != nil {
						continue
					}
					go func() {
						defer ch.Close()
						for req := range creqs {
							if req.Type == "exec" {
								var payload struct{ Cmd string }
								_ = ssh.Unmarshal(req.Payload, &payload)
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								if wantCmd != "" && payload.Cmd != wantCmd {
									_, _ = io.WriteString(ch.Stderr(), "unexpected cmd: "+payload.Cmd+"\n")
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
									return
								}
								_, _ = io.WriteString(ch, body)
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
								return
							}
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String(), &wg
}

// stageDownload starts an in-process SSH server serving body for `download <os>/<arch>`,
// returning a Config whose CacheDir is seeded with an existing $cache/tunn so a
// test can prove a rejected update leaves it untouched.
func stageDownload(t *testing.T, body string) (Config, string) {
	t.Helper()
	dir := t.TempDir()
	dataDir := t.TempDir()
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD-CACHE-BINARY"), 0o755); err != nil {
		t.Fatal(err)
	}
	addr, _ := startDownloadSSHServer(t, "download "+runtime.GOOS+"/"+runtime.GOARCH, body)
	cfg := Config{
		Server:   addr,
		SSH:      []string{"ssh"},
		CacheDir: dir,
		DataDir:  dataDir,
		hooks: &nodeHooks{
			ssh443Mode: func() string { return "off" },
			dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				opts.UserHome = func() (string, error) { return dir, nil }
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) {
					return nil, exec.ErrNotFound
				}
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		},
	}
	return cfg, bin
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
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ""
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})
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

// TestDownloadSelfUsesFallbackMode verifies that downloadSelf passes Mode="always"
// to DialRelaySSH when cfg.sshFallback is set (or TUNN_SSH_443=always) and
// downloads in-process without spawning ssh.
func TestDownloadSelfUsesFallbackMode(t *testing.T) {
	oldPrefix := selfupdate.AllowedURLPrefix
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ""
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})

	t.Setenv(ssh443.SSH443Env, "auto")
	t.Setenv(ssh443.SSH443URLEnv, "")

	dir := t.TempDir()
	dataDir := t.TempDir()
	body := "#!/bin/sh\nexit 0\n"
	bin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(bin, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	addr, _ := startDownloadSSHServer(t, "download "+runtime.GOOS+"/"+runtime.GOARCH, body)

	var gotOpts sshresolve.RelayDialOptions
	cfg := Config{
		Server:      "tunn.sh",
		SSH:         []string{"ssh"},
		CacheDir:    dir,
		DataDir:     dataDir,
		sshFallback: true,
		hooks: &nodeHooks{
			dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				gotOpts = opts
				opts.UserHome = func() (string, error) { return dir, nil }
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) {
					return nil, exec.ErrNotFound
				}
				opts.WSURLFn = func(string) (string, bool) { return "ws://mock-443", true }
				opts.DialWS = func(ctx context.Context, _ string, _ ssh.Signer) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(ctx, "tcp", addr)
				}
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		},
	}
	if err := downloadSelf(context.Background(), cfg, shaOf(body)); err != nil {
		t.Fatalf("downloadSelf = %v", err)
	}
	if gotOpts.Mode != "always" {
		t.Fatalf("downloadSelf DialRelaySSH Mode = %q, want always", gotOpts.Mode)
	}
	if len(gotOpts.Signers) != 1 {
		t.Fatalf("downloadSelf Signers len = %d, want 1 (host_ed25519)", len(gotOpts.Signers))
	}
}

// TestHandshakePropagatesFallbackToUpgrade verifies that handshake(..., fallback=true)
// propagates cfg.sshFallback = true into upgradeOnWelcome -> downloadClient so
// self-upgrade downloads ride :443.
func TestHandshakePropagatesFallbackToUpgrade(t *testing.T) {
	t.Setenv(ssh443.SSH443Env, "auto")
	t.Setenv(ssh443.SSH443URLEnv, "")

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

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	gotCfgCh := make(chan Config, 1)
	srv := newInnerServer(hostKey(t), "")
	srv.ctx = ctx
	srv.log = &lockedBuf{}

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
	dialOpts := nodeRelayDialOptions(gotCfg, nil, gotCfg.sshFallback, 10*time.Second, false)
	if dialOpts.Mode != "always" {
		t.Fatalf("nodeRelayDialOptions(gotCfg).Mode = %q, want always", dialOpts.Mode)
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
			srv.log = &lockedBuf{}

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
	oldPubKeys := selfupdate.ReleasePubKeys
	selfupdate.AllowedURLPrefix = ts.URL + "/"
	selfupdate.ReleasePubKeys = ""
	t.Cleanup(func() {
		selfupdate.AllowedURLPrefix = oldPrefix
		selfupdate.ReleasePubKeys = oldPubKeys
	})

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
