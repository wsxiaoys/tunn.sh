package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf16"

	"github.com/hashicorp/yamux"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/sshconfig"
	"tunn.sh/internal/x/link/listener"
)

// hostKeyTestEnv holds isolated HOME/TUNN_DATA paths and an initialized
// host_ed25519 keypair shared across hostkey E2E tests.
type hostKeyTestEnv struct {
	home        string
	dataDir     string
	cfgPath     string
	incPath     string
	hostKeyPath string
	hostPub     ssh.PublicKey
	hostKeyStr  string
}

func newHostKeyTestEnv(t *testing.T, savePrefs func(*prefs.Prefs)) *hostKeyTestEnv {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)

	dataDir := filepath.Join(home, ".local", "share", "tunn.sh")
	t.Setenv("TUNN_DATA", dataDir)
	hostKeyPath, _, hostPub, err := EnsureHostKey(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(home, ".ssh", "config")
	env := &hostKeyTestEnv{
		home:        home,
		dataDir:     dataDir,
		cfgPath:     cfgPath,
		incPath:     sshconfig.IncludePath(cfgPath),
		hostKeyPath: hostKeyPath,
		hostPub:     hostPub,
		hostKeyStr:  strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPub))),
	}
	if savePrefs != nil {
		p := prefs.Default()
		p.SSHConfig = false
		p.Skill = false
		p.AutoUpdate = false
		p.Node.Enabled = true
		savePrefs(&p)
		if err := prefs.Save(dataDir, p); err != nil {
			t.Fatal(err)
		}
	}
	return env
}

type connectOnceFn = func(context.Context, Config, *innerServer, *listener.Listener, *bool, bool) error

func (e *hostKeyTestEnv) runConfig(t *testing.T, connectOnce connectOnceFn) (Config, *lockedBuf) {
	t.Helper()
	logBuf := &lockedBuf{}
	return Config{
		Server:        "tunn.sh",
		SSH:           []string{"ssh"},
		StateDir:      t.TempDir(),
		DataDir:       e.dataDir,
		CacheDir:      t.TempDir(),
		StunPrimary:   "off",
		StunSecondary: "off",
		Log:           logBuf,
		hooks: &nodeHooks{
			initialBackoff: time.Millisecond,
			ssh443Mode:     func() string { return "off" },
			connectOnce:    connectOnce,
		},
	}, logBuf
}

func newTestEd25519Key(t *testing.T) (ed25519.PrivateKey, ssh.PublicKey, string) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		t.Fatal(err)
	}
	return priv, pub, strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub)))
}

func writeEncryptedTestKey(t *testing.T, path, passphrase string) {
	t.Helper()
	priv, _, _ := newTestEd25519Key(t)
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, pem.EncodeToMemory(encBlock), 0o600); err != nil {
		t.Fatal(err)
	}
}

func writeFakeSSHScript(t *testing.T, dir, name, script string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// waitUntil polls cond with a ticker until it returns true, ctx cancels, or
// timeout elapses. Safe to call from helper goroutines (does not call t.Fatal).
func waitUntil(ctx context.Context, timeout time.Duration, cond func() bool) bool {
	if cond() {
		return true
	}
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return cond()
		case <-ticker.C:
			if cond() {
				return true
			}
		case <-timer.C:
			return cond()
		}
	}
}

func waitForTunnConf(t *testing.T, incPath string, check func(string) bool) string {
	t.Helper()
	var last string
	eventually(t, 5*time.Second, "tunn.conf condition", func() bool {
		b, err := os.ReadFile(incPath)
		if err != nil {
			return false
		}
		last = string(b)
		return check(last)
	})
	return last
}

// waitCtrlKeysBarrier sends a sentinel TypeKeys message (with SelfRestricted
// nil so syncSSHConfigFromControl is a no-op) and waits until the node's
// single-threaded ctrl-recv loop applies the sentinel key to srv.fps, proving
// all earlier TypeWelcome/TypeKeys messages have finished processing.
func waitCtrlKeysBarrier(ctx context.Context, ctrl *proto.Conn, srv *innerServer, barrierKeyStr, barrierFP string) bool {
	if err := ctrl.Send(proto.Msg{
		Type:           proto.TypeKeys,
		AuthorizedKeys: []string{barrierKeyStr},
	}); err != nil {
		return false
	}
	return waitUntil(ctx, 5*time.Second, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.fps[barrierFP]
	})
}

type relayMockConn struct {
	attempt int
	cfg     Config
	ctrl    *proto.Conn
	sess    *yamux.Session
	srv     *innerServer
}

// runRelayMock connects handshake() directly over an in-memory yamux pair to
// serveFn, letting tests assert exact protocol messages and key rotation flows
// deterministically without spawning OpenSSH.
func runRelayMock(serveFn func(relayMockConn)) connectOnceFn {
	var seq atomic.Int32
	return func(ctx context.Context, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
		attempt := int(seq.Add(1))
		c1, c2 := net.Pipe()
		clientSess, err := yamux.Client(c1, yamuxcfg.Config())
		if err != nil {
			_ = c1.Close()
			_ = c2.Close()
			return err
		}
		serverSess, err := yamux.Server(c2, yamuxcfg.Config())
		if err != nil {
			_ = clientSess.Close()
			_ = c2.Close()
			return err
		}
		go func() {
			<-ctx.Done()
			_ = clientSess.Close()
			_ = serverSess.Close()
		}()
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			defer serverSess.Close()
			st, err := serverSess.AcceptStream()
			if err != nil {
				return
			}
			ctrl := proto.NewConn(st)
			serveFn(relayMockConn{
				attempt: attempt,
				cfg:     cfg,
				ctrl:    ctrl,
				sess:    serverSess,
				srv:     srv,
			})
		}()
		err = handshake(clientSess, cfg, srv, direct, connected, fallback)
		_ = clientSess.Close()
		_ = serverSess.Close()
		<-srvDone
		return err
	}
}

func splitTunnConfStanzas(t *testing.T, content string) (relayStanza, targetStanza string) {
	t.Helper()
	i := strings.Index(content, "Host *.tunn\n")
	if i < 0 {
		t.Fatalf("tunn.conf missing Host *.tunn stanza:\n%s", content)
	}
	return content[:i], content[i:]
}

func assertStanzaIdentity(t *testing.T, label, stanza, hostKeyPath string, wantPinned bool) {
	t.Helper()
	if !wantPinned {
		for _, forbid := range []string{"IdentityFile", "IdentitiesOnly", "IdentityAgent"} {
			if strings.Contains(stanza, forbid) {
				t.Errorf("%s must omit %s:\n%s", label, forbid, stanza)
			}
		}
		return
	}
	norm := strings.ReplaceAll(hostKeyPath, `\`, "/")
	if strings.ContainsAny(norm, " \t") {
		norm = `"` + norm + `"`
	}
	want := "  IdentityFile " + norm + "\n  IdentitiesOnly yes\n  IdentityAgent none\n"
	if !strings.Contains(stanza, want) {
		t.Errorf("%s missing isolated host_ed25519 directives %q:\n%s", label, want, stanza)
	}
}

func TestEnsureHostKeyAndIsolatedSSHArgs(t *testing.T) {
	t.Parallel()

	// Directory path containing spaces (mirrors Windows user profiles and spaced Unix paths).
	dataDir := filepath.Join(t.TempDir(), "Alice Smith", "tunn.sh")
	path1, priv1, pub1, err := EnsureHostKey(dataDir)
	if err != nil {
		t.Fatalf("EnsureHostKey(1): %v", err)
	}
	if path1 != filepath.Join(dataDir, "host_ed25519") {
		t.Fatalf("path = %q, want %q", path1, filepath.Join(dataDir, "host_ed25519"))
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(path1)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("host_ed25519 perm = %o, want 0600", fi.Mode().Perm())
		}
	}

	// Second call reuses the exact same key.
	path2, priv2, pub2, err := EnsureHostKey(dataDir)
	if err != nil {
		t.Fatalf("EnsureHostKey(2): %v", err)
	}
	if path2 != path1 || !priv1.Equal(priv2) || !bytes.Equal(pub1.Marshal(), pub2.Marshal()) {
		t.Fatal("EnsureHostKey did not reuse persisted host_ed25519")
	}

	// IsDefaultSSH checks.
	for _, def := range [][]string{nil, {}, {"ssh"}, {"ssh.exe"}, {"SSH.EXE"}} {
		if !IsDefaultSSH(def) {
			t.Errorf("IsDefaultSSH(%v) = false, want true", def)
		}
	}
	for _, custom := range [][]string{
		{"ssh", "-i", "/custom/key"},
		{"/usr/local/bin/ssh"},
		{"ssh", "-F", "/tmp/ssh_config"},
	} {
		if IsDefaultSSH(custom) {
			t.Errorf("IsDefaultSSH(%v) = true, want false", custom)
		}
	}
}

func TestIsolatedUplinkAndSSH443IgnoreUserSSHConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SSH_AUTH_SOCK", "/tmp/nonexistent-secretive-agent.sock")
	t.Setenv(ssh443.SSH443Env, "always")
	t.Setenv(ssh443.SSH443URLEnv, "")

	// Write a ~/.ssh/config with an IdentityAgent and a passphrase-protected key.
	sshDir := filepath.Join(home, ".ssh")
	encKey := filepath.Join(sshDir, "id_ed25519")
	writeEncryptedTestKey(t, encKey, "secret")
	userCfg := "Host *\n  IdentityAgent /tmp/secretive.sock\n  IdentityFile " + encKey + "\n"
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(userCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(t.TempDir(), "spaced dir", "data")
	_, hostPriv, hostPub, err := EnsureHostKey(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
	}

	if !useHostKeyActive(cfg) {
		t.Fatal("useHostKeyActive should be true for default ssh with non-empty DataDir")
	}
	if useHostKeyActive(Config{Server: "tunn.sh", SSH: []string{"ssh"}}) {
		t.Fatal("useHostKeyActive should be false when DataDir is empty")
	}

	// CheckIdentity must not fail on ~/.ssh/id_ed25519 passphrase when host_ed25519 is active.
	if err := CheckIdentity(cfg); err != nil {
		t.Fatalf("CheckIdentity with default host_ed25519 failed: %v", err)
	}

	// In-process uplink dial options pin strictly to host_ed25519 (ignoring ~/.ssh/config).
	opts := nodeRelayDialOptions(cfg, hostSigner, false, 15*time.Second, true)
	if len(opts.Signers) != 1 || !bytes.Equal(opts.Signers[0].PublicKey().Marshal(), hostPub.Marshal()) {
		t.Fatalf("nodeRelayDialOptions Signers did not pin exclusively to host_ed25519")
	}
	if opts.Mode != "always" {
		t.Fatalf("opts.Mode = %q, want always", opts.Mode)
	}

	// Custom TUNN_SSH override disables host_ed25519 isolation.
	customCfg := Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh", "-i", "/custom/key"},
		DataDir: dataDir,
	}
	if useHostKeyActive(customCfg) {
		t.Fatal("useHostKeyActive should be false when custom TUNN_SSH is configured")
	}
	customOpts := nodeRelayDialOptions(customCfg, nil, false, 15*time.Second, true)
	if len(customOpts.Signers) != 0 {
		t.Fatalf("custom TUNN_SSH should leave Signers nil for ResolveCallerSigners, got %d", len(customOpts.Signers))
	}
}

func TestInstallSSHConfigRoleAware(t *testing.T) {
	env := newHostKeyTestEnv(t, nil)

	// 1. Restricted Device node: Host tunn.sh omits identity directives, Host *.tunn pins isolated host_ed25519.
	cfgDeviceRestricted := Config{
		Server:         "tunn.sh",
		SSH:            []string{"ssh"},
		DataDir:        env.dataDir,
		HasLocalDevice: true,
		NoSSHIdentity:  true,
	}
	cfgPath, err := InstallSSHConfig(cfgDeviceRestricted)
	if err != nil {
		t.Fatalf("InstallSSHConfig(device restricted): %v", err)
	}
	incBytes, err := os.ReadFile(sshconfig.IncludePath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	relayPart, targetPart := splitTunnConfStanzas(t, string(incBytes))
	assertStanzaIdentity(t, "device_restricted Host tunn.sh", relayPart, env.hostKeyPath, false)
	assertStanzaIdentity(t, "device_restricted Host *.tunn", targetPart, env.hostKeyPath, true)
	if !strings.Contains(string(incBytes), "ProxyCommand ") || !strings.Contains(string(incBytes), "ServerAliveInterval 0") {
		t.Fatalf("Device/Restricted tunn.conf missing routing directives:\n%s", string(incBytes))
	}

	// 2. Unrestricted Device node (remote-controlled MacBook):
	// Host tunn.sh omits identity, Host *.tunn pins isolated host_ed25519.
	cfgDeviceUnrestricted := Config{
		Server:         "tunn.sh",
		SSH:            []string{"ssh"},
		DataDir:        env.dataDir,
		HasLocalDevice: true,
		NoSSHIdentity:  false,
	}
	if _, err := InstallSSHConfig(cfgDeviceUnrestricted); err != nil {
		t.Fatalf("InstallSSHConfig(device unrestricted): %v", err)
	}
	incBytes, err = os.ReadFile(sshconfig.IncludePath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	relayPart, targetPart = splitTunnConfStanzas(t, string(incBytes))
	assertStanzaIdentity(t, "device_unrestricted Host tunn.sh", relayPart, env.hostKeyPath, false)
	assertStanzaIdentity(t, "device_unrestricted Host *.tunn", targetPart, env.hostKeyPath, true)

	// 3. Non-restricted headless node: both Host tunn.sh and Host *.tunn pin isolated host_ed25519.
	cfgHeadless := Config{
		Server:        "tunn.sh",
		SSH:           []string{"ssh"},
		DataDir:       env.dataDir,
		NoSSHIdentity: false,
	}
	if _, err := InstallSSHConfig(cfgHeadless); err != nil {
		t.Fatalf("InstallSSHConfig(headless): %v", err)
	}
	incBytes, err = os.ReadFile(sshconfig.IncludePath(cfgPath))
	if err != nil {
		t.Fatal(err)
	}
	relayPart, targetPart = splitTunnConfStanzas(t, string(incBytes))
	assertStanzaIdentity(t, "headless Host tunn.sh", relayPart, env.hostKeyPath, true)
	assertStanzaIdentity(t, "headless Host *.tunn", targetPart, env.hostKeyPath, true)
}

type fakeRelayExecHandler func(pub ssh.PublicKey, cmd string, ch ssh.Channel) uint32

func startFakeNodeRelaySSH(
	t *testing.T,
	authFn func(ssh.PublicKey) error,
	execFn fakeRelayExecHandler,
	subsystemFn func(name string, ch ssh.Channel) (ok bool, exitStatus uint32),
) string {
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
				var authedPub ssh.PublicKey
				srvCfg := &ssh.ServerConfig{
					PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
						if authFn != nil {
							if err := authFn(key); err != nil {
								return nil, err
							}
						}
						authedPub = key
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
							switch req.Type {
							case "exec":
								var payload struct{ Cmd string }
								_ = ssh.Unmarshal(req.Payload, &payload)
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								var status uint32
								if execFn != nil {
									status = execFn(authedPub, payload.Cmd, ch)
								}
								_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
								return
							case "subsystem":
								var payload struct{ Name string }
								_ = ssh.Unmarshal(req.Payload, &payload)
								ok := false
								var status uint32 = 1
								if subsystemFn != nil {
									ok, status = subsystemFn(payload.Name, ch)
								}
								if req.WantReply {
									_ = req.Reply(ok, nil)
								}
								if ok {
									_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
								}
								return
							default:
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
							}
						}
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String()
}

func TestEnrollAndStderrStreamingUnix(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data with spaces")

	var (
		mu       sync.Mutex
		mode     = "wait_code"
		gotCmd   string
		gotKeyFP string
	)
	relayAddr := startFakeNodeRelaySSH(t, nil, func(pub ssh.PublicKey, cmd string, ch ssh.Channel) uint32 {
		mu.Lock()
		m := mode
		gotCmd = cmd
		if pub != nil {
			gotKeyFP = ssh.FingerprintSHA256(pub)
		}
		mu.Unlock()
		switch m {
		case "wait_code":
			_, _ = io.WriteString(ch.Stderr(), "tunn.sh: waiting for approval in room amber-fox-42 (key SHA256:testfp)...\n")
			_, _ = io.WriteString(ch, `{"name":"headless-1","room":"amber-fox-42","restricted":false}`+"\n")
			return 0
		case "deny":
			_, _ = io.WriteString(ch.Stderr(), "tunn.sh: invitation denied\n")
			return 1
		case "fallback443":
			_, _ = io.WriteString(ch, `{"name":"macbook","room":"amber-fox-42","restricted":true}`+"\n")
			return 0
		default:
			_, _ = io.WriteString(ch, `{"name":"macbook","room":"amber-fox-42","restricted":true}`+"\n")
			return 0
		}
	}, nil)

	directDialHook := func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
		opts.UserHome = func() (string, error) { return dir, nil }
		opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
		opts.DialTCP = func(c context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(c, "tcp", relayAddr)
		}
		return sshresolve.DialRelaySSH(ctx, opts)
	}

	// 1. --code enrollment streams progress stderr, authenticates strictly with host_ed25519, and parses JSON response.
	t.Setenv(ssh443.SSH443Env, "off")
	var errOut bytes.Buffer
	res, err := Enroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   &nodeHooks{dialRelay: directDialHook},
	}, EnrollOptions{
		Code:   "ABCD-EFGH",
		Name:   "headless-1",
		Stderr: &errOut,
	})
	if err != nil {
		t.Fatalf("Enroll(--code): %v", err)
	}
	if res.Name != "headless-1" || res.Room != "amber-fox-42" || res.Restricted {
		t.Fatalf("Enroll(--code) res = %+v", res)
	}
	if !strings.Contains(errOut.String(), "waiting for approval in room amber-fox-42") {
		t.Errorf("stderr did not stream progress: %q", errOut.String())
	}
	_, _, hostPub, err := EnsureHostKey(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	cmd1, fp1 := gotCmd, gotKeyFP
	mu.Unlock()
	if wantCmd := "connect --enroll-only --code ABCD-EFGH --name headless-1"; cmd1 != wantCmd {
		t.Errorf("enroll cmd = %q, want %q", cmd1, wantCmd)
	}
	if fp1 != ssh.FingerprintSHA256(hostPub) {
		t.Errorf("enroll key fp = %q, want host_ed25519 %q", fp1, ssh.FingerprintSHA256(hostPub))
	}

	// 2. Denial returns AlreadyReported EnrollError.
	mu.Lock()
	mode = "deny"
	mu.Unlock()
	t.Setenv(ssh443.SSH443Env, "auto")
	errOut.Reset()
	_, err = Enroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   &nodeHooks{dialRelay: directDialHook},
	}, EnrollOptions{
		Code:   "ABCD-EFGH",
		Stderr: &errOut,
	})
	var eerr *EnrollError
	if !errors.As(err, &eerr) || !eerr.AlreadyReported {
		t.Fatalf("denied Enroll err = %v, want *EnrollError{AlreadyReported:true}", err)
	}

	// 3. :22 transport failure in auto mode falls back concurrently to :443 via DialRelaySSH.
	mu.Lock()
	mode = "fallback443"
	mu.Unlock()
	t.Setenv(ssh443.SSH443Env, "auto")
	t.Setenv(ssh443.SSH443URLEnv, "")
	errOut.Reset()
	var usedWS bool
	res, err = Enroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks: &nodeHooks{
			dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				opts.UserHome = func() (string, error) { return dir, nil }
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
				opts.WSURLFn = func(string) (string, bool) { return "ws://mock-443", true }
				opts.DialTCP = func(context.Context, string) (net.Conn, error) {
					return nil, errors.New("connection refused")
				}
				opts.DialWS = func(c context.Context, _ string, _ ssh.Signer) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(c, "tcp", relayAddr)
				}
				cl, ws, err := sshresolve.DialRelaySSH(ctx, opts)
				usedWS = ws
				return cl, ws, err
			},
		},
	}, EnrollOptions{
		Code:   "ABCD-EFGH",
		Stderr: &errOut,
	})
	if err != nil {
		t.Fatalf("Enroll(:443 fallback): %v", err)
	}
	if !usedWS {
		t.Fatal("Enroll(:443 fallback) did not use :443 transport")
	}
	if !res.Restricted || res.Name != "macbook" {
		t.Fatalf("Enroll(:443 fallback) res = %+v", res)
	}
}

func TestEnrollOIDCArgsAndValidation(t *testing.T) {
	dir := t.TempDir()
	dataDir := filepath.Join(dir, "data")
	t.Setenv(ssh443.SSH443Env, "off")

	var (
		mu     sync.Mutex
		gotCmd string
	)
	relayAddr := startFakeNodeRelaySSH(t, nil, func(_ ssh.PublicKey, cmd string, ch ssh.Channel) uint32 {
		mu.Lock()
		gotCmd = cmd
		mu.Unlock()
		_, _ = io.WriteString(ch, `{"name":"sb-1","room":"amber-fox-42","restricted":true}`+"\n")
		return 0
	}, nil)

	const jwt = "eyJhbGciOiJFZERTQSJ9.eyJpc3MiOiJodHRwczovL25vdy50dW5uLnNoIn0.sig_123-abc"
	dialHook := func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
		opts.UserHome = func() (string, error) { return dir, nil }
		opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
		opts.DialTCP = func(c context.Context, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(c, "tcp", relayAddr)
		}
		return sshresolve.DialRelaySSH(ctx, opts)
	}
	res, err := Enroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   &nodeHooks{dialRelay: dialHook},
	}, EnrollOptions{
		OIDC: jwt,
		Name: "sb-1",
	})
	if err != nil {
		t.Fatalf("Enroll(--oidc): %v", err)
	}
	if res.Name != "sb-1" || res.Room != "amber-fox-42" || !res.Restricted {
		t.Fatalf("Enroll(--oidc) res = %+v", res)
	}
	mu.Lock()
	cmd := gotCmd
	mu.Unlock()
	if want := "connect --enroll-only --oidc " + jwt + " --name sb-1"; cmd != want {
		t.Errorf("enroll oidc cmd = %q, want %q", cmd, want)
	}

	// Mutual exclusion check.
	for _, bad := range []EnrollOptions{
		{},
		{OIDC: jwt, Code: "ABCD-EFGH"},
	} {
		if _, err := Enroll(context.Background(), Config{Server: "tunn.sh", SSH: []string{"ssh"}, DataDir: dataDir, hooks: &nodeHooks{dialRelay: dialHook}}, bad); err == nil {
			t.Errorf("Enroll(%+v) unexpectedly succeeded", bad)
		}
	}
}

func TestEnrollServerAnsweredIgnoresSSH443ProxyDiagnostics(t *testing.T) {
	t.Parallel()
	cases := []struct {
		stderr string
		want   bool
	}{
		{"", false},
		{"ssh: connect to host tunn.sh port 22: Connection timed out\n", false},
		{"tunn.sh: ssh443: ssh443: relay rejected the credential\nkex_exchange_identification: Connection closed by remote host\n", false},
		{"tunn.sh: ssh443: dial tcp 1.2.3.4:443: i/o timeout\n", false},
		{"tunn.sh: invitation denied\n", true},
		{"tunn.sh: waiting for approval in room amber-fox-42 (key SHA256:abc)...\n", true},
		{"tunn.sh: ssh443: warning\ntunn.sh: this OIDC token is invalid\n", true},
	}
	for _, tc := range cases {
		if got := enrollServerAnswered(tc.stderr); got != tc.want {
			t.Errorf("enrollServerAnswered(%q) = %v, want %v", tc.stderr, got, tc.want)
		}
	}
}

func TestRunOnceCapturesPermissionDeniedStderr(t *testing.T) {
	t.Run("publickey_rejected", func(t *testing.T) {
		dir := t.TempDir()
		hk, err := loadOrCreateHostKey(dir)
		if err != nil {
			t.Fatal(err)
		}
		srv := newInnerServer(hk, "")
		dl, err := listener.New(listener.Config{HostKey: hk, StunPrimary: "off", StunSecondary: "off", DisableMDNS: true})
		if err != nil {
			t.Fatal(err)
		}
		defer dl.Close()

		addr := startFakeNodeRelaySSH(t, func(ssh.PublicKey) error {
			return errors.New("not authorized")
		}, nil, nil)

		var connected bool
		err = runOnce(context.Background(), Config{
			Server:  addr,
			SSH:     []string{"ssh"},
			DataDir: dir,
			Log:     io.Discard,
			hooks: &nodeHooks{
				ssh443Mode: func() string { return "off" },
				dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
					opts.UserHome = func() (string, error) { return dir, nil }
					opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
					return sshresolve.DialRelaySSH(ctx, opts)
				},
			},
		}, srv, dl, &connected, false)
		if err == nil {
			t.Fatal("runOnce err = nil, want non-nil auth error")
		}
		if !strings.Contains(err.Error(), "unable to authenticate") {
			t.Fatalf("runOnce err = %q, want substring %q", err.Error(), "unable to authenticate")
		}
	})

	t.Run("subsystem_stderr_captured", func(t *testing.T) {
		dir := t.TempDir()
		hk, err := loadOrCreateHostKey(dir)
		if err != nil {
			t.Fatal(err)
		}
		srv := newInnerServer(hk, "")
		dl, err := listener.New(listener.Config{HostKey: hk, StunPrimary: "off", StunSecondary: "off", DisableMDNS: true})
		if err != nil {
			t.Fatal(err)
		}
		defer dl.Close()

		addr := startFakeNodeRelaySSH(t, nil, nil, func(_ string, ch ssh.Channel) (bool, uint32) {
			_, _ = io.WriteString(ch.Stderr(), "tunn.sh: relay rejected the credential\n")
			return true, 1
		})

		var connected bool
		err = runOnce(context.Background(), Config{
			Server:  addr,
			SSH:     []string{"ssh"},
			DataDir: dir,
			Log:     io.Discard,
			hooks: &nodeHooks{
				ssh443Mode: func() string { return "off" },
				dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
					opts.UserHome = func() (string, error) { return dir, nil }
					opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
					return sshresolve.DialRelaySSH(ctx, opts)
				},
			},
		}, srv, dl, &connected, false)
		if err == nil {
			t.Fatal("runOnce err = nil, want non-nil error")
		}
		if !strings.Contains(err.Error(), "relay rejected the credential") {
			t.Fatalf("runOnce err = %q, want substring %q", err.Error(), "relay rejected the credential")
		}
	})
}

// TestSSHPipeConnConcurrentWriteAndClose is a regression test for the
// x/crypto/ssh channel.sentEOF data race when yamux closes sshPipeConn
// concurrently with sendLoop writing to ssh.Session.StdinPipe().
func TestSSHPipeConnConcurrentWriteAndClose(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}

	addr := startFakeNodeRelaySSH(t, nil, func(_ ssh.PublicKey, _ string, ch ssh.Channel) uint32 {
		_, _ = io.Copy(io.Discard, ch)
		return 0
	}, nil)

	payload := bytes.Repeat([]byte("a"), 1024)
	for i := 0; i < 16; i++ {
		client, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
			User:            "tunn",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		})
		if err != nil {
			t.Fatalf("iter %d: ssh.Dial: %v", i, err)
		}
		sshSess, err := client.NewSession()
		if err != nil {
			_ = client.Close()
			t.Fatalf("iter %d: NewSession: %v", i, err)
		}
		stdin, err := sshSess.StdinPipe()
		if err != nil {
			_ = sshSess.Close()
			_ = client.Close()
			t.Fatalf("iter %d: StdinPipe: %v", i, err)
		}
		stdout, err := sshSess.StdoutPipe()
		if err != nil {
			_ = sshSess.Close()
			_ = client.Close()
			t.Fatalf("iter %d: StdoutPipe: %v", i, err)
		}
		if err := sshSess.Start("drain"); err != nil {
			_ = sshSess.Close()
			_ = client.Close()
			t.Fatalf("iter %d: Start: %v", i, err)
		}

		conn := newSSHPipeConn(client, sshSess, stdout, stdin)

		started := make(chan struct{})
		writeDone := make(chan error, 1)
		go func() {
			var once sync.Once
			for {
				_, werr := conn.Write(payload)
				once.Do(func() { close(started) })
				if werr != nil {
					writeDone <- werr
					return
				}
			}
		}()

		<-started
		_ = conn.Close()

		select {
		case werr := <-writeDone:
			if werr == nil {
				t.Fatalf("iter %d: writer exited with nil error after Close", i)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d: writer did not unblock after conn.Close()", i)
		}
	}
}

// blackholeNetConn wraps a net.Conn so that once armed, Write blocks until
// Close is called — simulating a blackholed TCP socket where x/crypto/ssh's
// handshakeTransport.writePacket holds handshakeTransport.mu indefinitely.
type blackholeNetConn struct {
	net.Conn
	armed        atomic.Bool
	writeBlocked chan struct{}
	blockedOnce  sync.Once
	closed       chan struct{}
	closeOnce    sync.Once
}

func newBlackholeNetConn(c net.Conn) *blackholeNetConn {
	return &blackholeNetConn{
		Conn:         c,
		writeBlocked: make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (c *blackholeNetConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		c.blockedOnce.Do(func() { close(c.writeBlocked) })
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *blackholeNetConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestSSHPipeConnCloseUnblocksBlackholedWrite is a regression test for the
// x/crypto/ssh handshakeTransport.mu deadlock: when a concurrent writer is
// blocked writing to a blackholed TCP socket while holding
// handshakeTransport.mu, tearing down sshPipeConn or watchTunnel must close
// ssh.Client before ssh.Session so teardown never deadlocks.
func TestSSHPipeConnCloseUnblocksBlackholedWrite(t *testing.T) {
	t.Run("sshPipeConn_Close", func(t *testing.T) {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		clientSigner, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			t.Fatal(err)
		}

		addr := startFakeNodeRelaySSH(t, nil, func(_ ssh.PublicKey, _ string, ch ssh.Channel) uint32 {
			_, _ = io.Copy(io.Discard, ch)
			return 0
		}, nil)

		raw, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatalf("net.Dial: %v", err)
		}
		bconn := newBlackholeNetConn(raw)
		sc, chans, reqs, err := ssh.NewClientConn(bconn, addr, &ssh.ClientConfig{
			User:            "tunn",
			Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
			HostKeyCallback: ssh.InsecureIgnoreHostKey(),
		})
		if err != nil {
			_ = bconn.Close()
			t.Fatalf("ssh.NewClientConn: %v", err)
		}
		client := ssh.NewClient(sc, chans, reqs)

		sshSess, err := client.NewSession()
		if err != nil {
			_ = client.Close()
			t.Fatalf("NewSession: %v", err)
		}
		stdin, err := sshSess.StdinPipe()
		if err != nil {
			_ = client.Close()
			_ = sshSess.Close()
			t.Fatalf("StdinPipe: %v", err)
		}
		stdout, err := sshSess.StdoutPipe()
		if err != nil {
			_ = client.Close()
			_ = sshSess.Close()
			t.Fatalf("StdoutPipe: %v", err)
		}
		if err := sshSess.Start("drain"); err != nil {
			_ = client.Close()
			_ = sshSess.Close()
			t.Fatalf("Start: %v", err)
		}

		conn := newSSHPipeConn(client, sshSess, stdout, stdin)

		bconn.armed.Store(true)
		writeDone := make(chan error, 1)
		go func() {
			_, werr := conn.Write(bytes.Repeat([]byte("x"), 1024))
			writeDone <- werr
		}()

		select {
		case <-bconn.writeBlocked:
		case <-time.After(5 * time.Second):
			_ = client.Close()
			t.Fatal("writer did not block on blackholed TCP conn")
		}

		closeDone := make(chan error, 1)
		go func() { closeDone <- conn.Close() }()

		select {
		case <-closeDone:
		case <-time.After(5 * time.Second):
			_ = bconn.Close()
			t.Fatal("conn.Close() deadlocked while writer held handshakeTransport.mu")
		}

		select {
		case werr := <-writeDone:
			if werr == nil {
				t.Fatal("blocked writer returned nil error after conn.Close()")
			}
		case <-time.After(5 * time.Second):
			t.Fatal("blocked writer did not unblock after conn.Close()")
		}
	})

	t.Run("runOnce_watchTunnel", func(t *testing.T) {
		dir := t.TempDir()
		t.Setenv("HOME", dir)
		t.Setenv("USERPROFILE", dir)

		hk, err := loadOrCreateHostKey(dir)
		if err != nil {
			t.Fatal(err)
		}
		srv := newInnerServer(hk, "")
		changes := make(chan netmon.Change, 1)
		srv.watch = changes
		dl, err := listener.New(listener.Config{HostKey: hk, StunPrimary: "off", StunSecondary: "off", DisableMDNS: true})
		if err != nil {
			t.Fatal(err)
		}
		defer dl.Close()

		_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		srvHostSigner, err := ssh.NewSignerFromKey(hostPriv)
		if err != nil {
			t.Fatal(err)
		}
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		serverDone := make(chan struct{})
		var srvWG sync.WaitGroup
		t.Cleanup(func() {
			close(serverDone)
			_ = ln.Close()
			srvWG.Wait()
		})
		srvWG.Add(1)
		go func() {
			defer srvWG.Done()
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer conn.Close()
			srvCfg := &ssh.ServerConfig{
				PublicKeyCallback: func(_ ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
					return &ssh.Permissions{}, nil
				},
			}
			srvCfg.AddHostKey(srvHostSigner)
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
					return
				}
				defer ch.Close()
				for req := range creqs {
					if req.Type != "subsystem" {
						if req.WantReply {
							_ = req.Reply(false, nil)
						}
						continue
					}
					var payload struct{ Name string }
					_ = ssh.Unmarshal(req.Payload, &payload)
					if payload.Name != proto.Subsystem {
						if req.WantReply {
							_ = req.Reply(false, nil)
						}
						return
					}
					if req.WantReply {
						_ = req.Reply(true, nil)
					}
					ys, err := yamux.Server(ch, yamuxcfg.Config())
					if err != nil {
						return
					}
					defer ys.Close()
					st, err := ys.AcceptStream()
					if err != nil {
						return
					}
					ctrl := proto.NewConn(st)
					if _, err := ctrl.Recv(); err != nil {
						return
					}
					if err := ctrl.Send(proto.Msg{Type: proto.TypeWelcome, Name: "test-node"}); err != nil {
						return
					}
					<-serverDone
					return
				}
			}
		}()
		addr := ln.Addr().String()

		var bconnMu sync.Mutex
		var bconn *blackholeNetConn
		var connected bool
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		runErr := make(chan error, 1)
		go func() {
			runErr <- runOnce(ctx, Config{
				Server:    addr,
				SSH:       []string{"ssh"},
				DataDir:   dir,
				ConfigDir: dir,
				Log:       io.Discard,
				hooks: &nodeHooks{
					ssh443Mode:        func() string { return "off" },
					netmonPingTimeout: 100 * time.Millisecond,
					dialRelay: func(_ context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
						raw, err := net.Dial("tcp", addr)
						if err != nil {
							return nil, false, err
						}
						bc := newBlackholeNetConn(raw)
						sc, chans, reqs, err := ssh.NewClientConn(bc, addr, &ssh.ClientConfig{
							User:            "tunn",
							Auth:            []ssh.AuthMethod{ssh.PublicKeys(opts.Signers...)},
							HostKeyCallback: ssh.InsecureIgnoreHostKey(),
						})
						if err != nil {
							_ = bc.Close()
							return nil, false, err
						}
						bconnMu.Lock()
						bconn = bc
						bconnMu.Unlock()
						return ssh.NewClient(sc, chans, reqs), false, nil
					},
				},
			}, srv, dl, &connected, false)
		}()

		eventually(t, 5*time.Second, "runOnce completed handshake", func() bool {
			return srv.everConnected.Load()
		})

		bconnMu.Lock()
		bc := bconn
		bconnMu.Unlock()
		if bc == nil {
			t.Fatal("blackholeNetConn was not captured")
		}

		// Blackhole the socket and trigger a netmon change: probeSession sends
		// a yamux ping whose write blocks in bc.Write holding handshakeTransport.mu.
		// watchTunnel must still tear down the tunnel without deadlocking.
		bc.armed.Store(true)
		changes <- netmon.Change{Reason: netmon.ReasonWake}

		select {
		case <-bc.writeBlocked:
		case <-time.After(5 * time.Second):
			_ = bc.Close()
			t.Fatal("yamux ping did not block on blackholed TCP conn")
		}

		select {
		case err := <-runErr:
			if !errors.Is(err, errTunnelNetChanged) {
				t.Fatalf("runOnce err = %v, want errTunnelNetChanged", err)
			}
		case <-time.After(5 * time.Second):
			_ = bc.Close()
			t.Fatal("runOnce/watchTunnel deadlocked tearing down blackholed SSH session")
		}
	})
}

func TestLiveSSHConfigSyncOnRestrictedToggle(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }

	newLivePushMock := func(ctx context.Context, welcome proto.Msg, pushCh <-chan proto.Msg) connectOnceFn {
		return runRelayMock(func(mc relayMockConn) {
			hello, err := mc.ctrl.Recv()
			if err != nil || hello.Type != proto.TypeHello {
				return
			}
			_ = mc.ctrl.Send(welcome)
			for {
				select {
				case <-ctx.Done():
					return
				case m := <-pushCh:
					_ = mc.ctrl.Send(m)
				}
			}
		})
	}

	for _, devCase := range []struct {
		name         string
		selfIsDevice bool
		installKey   bool
	}{
		// Restarted Device+Node with device.enabled=false where Node.Key (host_ed25519) !=
		// Device.Key (~/.ssh/id_ed25519): server reports SelfIsDevice=false, and local
		// Device key in AuthorizedKeys keeps Host tunn.sh clean without prefs caching.
		{"device_node_local_key_device_disabled", false, true},
		// Restarted Device+Node with device.enabled=false where server reports SelfIsDevice=true.
		{"device_node_server_self_is_device_disabled", true, false},
	} {
		t.Run(devCase.name, func(t *testing.T) {
			t.Setenv("SSH_AUTH_SOCK", "")
			env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
				p.SSHConfig = true
				p.Device.Enabled = false
			})

			var authKeys []string
			if devCase.installKey {
				_, _, devKeyStr := newTestEd25519Key(t)
				sshDir := filepath.Join(env.home, ".ssh")
				if err := os.MkdirAll(sshDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte(devKeyStr+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				authKeys = []string{devKeyStr + " device=macbook"}
			}

			if _, err := InstallSSHConfigSplit(Config{
				Server:  "tunn.sh",
				SSH:     []string{"ssh"},
				DataDir: env.dataDir,
			}, sshconfig.HostIdentity{}, sshconfig.HostIdentity{}); err != nil {
				t.Fatal(err)
			}
			// Record ~/.ssh/config mtime to verify live sync never rewrites it when Include exists.
			past := time.Now().Add(-time.Minute).Truncate(time.Second)
			if err := os.Chtimes(env.cfgPath, past, past); err != nil {
				t.Fatal(err)
			}

			pushCh := make(chan proto.Msg, 4)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			relayMock := newLivePushMock(ctx, proto.Msg{
				Type:           proto.TypeWelcome,
				Version:        proto.Version,
				Room:           "calm-otter-42",
				Name:           "macbook",
				AuthorizedKeys: authKeys,
				SelfRestricted: boolPtr(true),
				SelfIsDevice:   boolPtr(devCase.selfIsDevice),
			}, pushCh)

			cfg, _ := env.runConfig(t, relayMock)

			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()

			// 1. Starts Restricted=true: Host tunn.sh omits identity, Host *.tunn pins isolated host_ed25519.
			initial := waitForTunnConf(t, env.incPath, func(s string) bool {
				return strings.Count(s, "IdentityAgent none") == 1
			})
			r0, t0 := splitTunnConfStanzas(t, initial)
			assertStanzaIdentity(t, "initial Host tunn.sh", r0, env.hostKeyPath, false)
			assertStanzaIdentity(t, "initial Host *.tunn", t0, env.hostKeyPath, true)

			// 2. Admin toggles Restricted -> false: Host tunn.sh stays clean, Host *.tunn stays pinned.
			pushCh <- proto.Msg{
				Type:           proto.TypeKeys,
				AuthorizedKeys: authKeys,
				SelfRestricted: boolPtr(false),
				SelfIsDevice:   boolPtr(devCase.selfIsDevice),
			}
			// 3. Admin toggles Restricted -> true: Host tunn.sh stays clean, Host *.tunn stays pinned.
			pushCh <- proto.Msg{
				Type:           proto.TypeKeys,
				AuthorizedKeys: authKeys,
				SelfRestricted: boolPtr(true),
				SelfIsDevice:   boolPtr(devCase.selfIsDevice),
			}
			// Read back tunn.conf and verify split invariants remain intact.
			finalBytes, err := os.ReadFile(env.incPath)
			if err != nil {
				t.Fatal(err)
			}
			r2, t2 := splitTunnConfStanzas(t, string(finalBytes))
			assertStanzaIdentity(t, "re-restricted Host tunn.sh", r2, env.hostKeyPath, false)
			assertStanzaIdentity(t, "re-restricted Host *.tunn", t2, env.hostKeyPath, true)

			// prefs.json must never cache no_ssh_identity or has_local_device.
			if rawPrefs, err := os.ReadFile(prefs.Path(env.dataDir)); err != nil {
				t.Fatal(err)
			} else if strings.Contains(string(rawPrefs), "no_ssh_identity") || strings.Contains(string(rawPrefs), "has_local_device") {
				t.Fatalf("prefs.json unexpectedly persisted role cache:\n%s", string(rawPrefs))
			}

			// ~/.ssh/config must not have been rewritten when Include was already present.
			if fi, err := os.Stat(env.cfgPath); err != nil || !fi.ModTime().Equal(past) {
				t.Fatalf("~/.ssh/config was unexpectedly rewritten (mtime=%v, want %v)", fi.ModTime(), past)
			}

			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run returned %v", err)
			}
		})
	}

	t.Run("headless_node_toggles_both_blocks_live", func(t *testing.T) {
		t.Setenv("SSH_AUTH_SOCK", "")
		env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
			p.SSHConfig = true
		})
		_, _, remoteDevKey := newTestEd25519Key(t)
		remoteAuthKeys := []string{remoteDevKey + " device=admin"}

		pushCh := make(chan proto.Msg, 4)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		relayMock := newLivePushMock(ctx, proto.Msg{
			Type:           proto.TypeWelcome,
			Version:        proto.Version,
			Room:           "calm-otter-42",
			Name:           "builder",
			AuthorizedKeys: remoteAuthKeys,
			SelfRestricted: boolPtr(false),
			SelfIsDevice:   boolPtr(false),
		}, pushCh)

		cfg, _ := env.runConfig(t, relayMock)

		done := make(chan error, 1)
		go func() { done <- Run(ctx, cfg) }()

		// 1. Unrestricted headless: both blocks get isolated host_ed25519 on TypeWelcome.
		bothPinned := waitForTunnConf(t, env.incPath, func(s string) bool {
			return strings.Count(s, "IdentityAgent none") == 2
		})
		r0, t0 := splitTunnConfStanzas(t, bothPinned)
		assertStanzaIdentity(t, "headless initial Host tunn.sh", r0, env.hostKeyPath, true)
		assertStanzaIdentity(t, "headless initial Host *.tunn", t0, env.hostKeyPath, true)

		// 2. Toggle Restricted -> true: Host tunn.sh strips identity directives while Host *.tunn stays pinned.
		pushCh <- proto.Msg{
			Type:           proto.TypeKeys,
			SelfRestricted: boolPtr(true),
			SelfIsDevice:   boolPtr(false),
		}
		stripped := waitForTunnConf(t, env.incPath, func(s string) bool {
			return strings.Count(s, "IdentityAgent none") == 1
		})
		r1, t1 := splitTunnConfStanzas(t, stripped)
		assertStanzaIdentity(t, "headless restricted Host tunn.sh", r1, env.hostKeyPath, false)
		assertStanzaIdentity(t, "headless restricted Host *.tunn", t1, env.hostKeyPath, true)

		// 3. Toggle Restricted -> false: both blocks restore isolated host_ed25519.
		pushCh <- proto.Msg{
			Type:           proto.TypeKeys,
			AuthorizedKeys: remoteAuthKeys,
			SelfRestricted: boolPtr(false),
			SelfIsDevice:   boolPtr(false),
		}
		restored := waitForTunnConf(t, env.incPath, func(s string) bool {
			return strings.Count(s, "IdentityAgent none") == 2
		})
		r2, t2 := splitTunnConfStanzas(t, restored)
		assertStanzaIdentity(t, "headless restored Host tunn.sh", r2, env.hostKeyPath, true)
		assertStanzaIdentity(t, "headless restored Host *.tunn", t2, env.hostKeyPath, true)

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v", err)
		}
	})

	t.Run("guards_skip_foreground_custom_ssh_and_ssh_config_disabled", func(t *testing.T) {
		for _, gc := range []struct {
			name       string
			foreground bool
			sshConfig  bool
			sshCmd     []string
		}{
			{"foreground_does_not_touch_tunn_conf", true, true, []string{"ssh"}},
			{"ssh_config_disabled_does_not_touch_tunn_conf", false, false, []string{"ssh"}},
			{"custom_ssh_does_not_touch_tunn_conf", false, true, []string{"ssh", "-i", "/custom/key"}},
		} {
			t.Run(gc.name, func(t *testing.T) {
				env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
					p.SSHConfig = gc.sshConfig
				})
				_, barrierPub, barrierKeyStr := newTestEd25519Key(t)
				barrierFP := ssh.FingerprintSHA256(barrierPub)

				keysProcessed := make(chan struct{}, 1)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()

				relayMock := runRelayMock(func(mc relayMockConn) {
					hello, err := mc.ctrl.Recv()
					if err != nil || hello.Type != proto.TypeHello {
						return
					}
					_ = mc.ctrl.Send(proto.Msg{
						Type:           proto.TypeWelcome,
						Version:        proto.Version,
						Room:           "calm-otter-42",
						Name:           "node-1",
						SelfRestricted: boolPtr(false),
						SelfIsDevice:   boolPtr(false),
					})
					_ = mc.ctrl.Send(proto.Msg{
						Type:           proto.TypeKeys,
						SelfRestricted: boolPtr(false),
						SelfIsDevice:   boolPtr(false),
					})
					if waitCtrlKeysBarrier(ctx, mc.ctrl, mc.srv, barrierKeyStr, barrierFP) {
						select {
						case keysProcessed <- struct{}{}:
						default:
						}
					}
					<-ctx.Done()
				})

				cfg, _ := env.runConfig(t, relayMock)
				cfg.Foreground = gc.foreground
				cfg.SSH = gc.sshCmd

				done := make(chan error, 1)
				go func() { done <- Run(ctx, cfg) }()

				select {
				case <-keysProcessed:
				case <-time.After(5 * time.Second):
					t.Fatal("timed out waiting for TypeKeys barrier")
				}
				cancel()
				if err := <-done; err != nil {
					t.Fatalf("Run returned %v", err)
				}
				if _, err := os.Stat(env.incPath); !os.IsNotExist(err) {
					t.Fatalf("%s unexpectedly created tunn.conf", gc.name)
				}
			})
		}
	})
}

func TestEnsureSSHConfigForHostKey(t *testing.T) {
	t.Run("missing_tunn_conf_installs_fail_safe_split_target_pinned", func(t *testing.T) {
		env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
			p.SSHConfig = true
		})
		cfg := Config{
			Server:  "tunn.sh",
			SSH:     []string{"ssh"},
			DataDir: env.dataDir,
		}
		if _, err := EnsureSSHConfigForHostKey(cfg); err != nil {
			t.Fatalf("EnsureSSHConfigForHostKey: %v", err)
		}
		incBytes, err := os.ReadFile(env.incPath)
		if err != nil {
			t.Fatalf("read tunn.conf: %v", err)
		}
		relayPart, targetPart := splitTunnConfStanzas(t, string(incBytes))
		assertStanzaIdentity(t, "missing Host tunn.sh", relayPart, env.hostKeyPath, false)
		assertStanzaIdentity(t, "missing Host *.tunn", targetPart, env.hostKeyPath, true)
		if !strings.Contains(string(incBytes), "ProxyCommand ") || !strings.Contains(string(incBytes), "ServerAliveInterval 0") {
			t.Fatalf("fail-safe tunn.conf missing routing directives:\n%s", string(incBytes))
		}
	})

	t.Run("existing_tunn_conf_and_include_left_untouched", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			isDevice bool
			restrict bool
		}{
			{"routing_only", false, true},
			{"device_split", true, false},
			{"headless_both_pinned", false, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
					p.SSHConfig = true
				})
				cfg := Config{
					Server:  "tunn.sh",
					SSH:     []string{"ssh"},
					DataDir: env.dataDir,
				}
				relayID, targetID := hostKeySplitIdentities(env.hostKeyPath, tc.isDevice, tc.restrict)
				if _, err := InstallSSHConfigSplit(cfg, relayID, targetID); err != nil {
					t.Fatal(err)
				}
				beforeInc, err := os.ReadFile(env.incPath)
				if err != nil {
					t.Fatal(err)
				}
				past := time.Now().Add(-time.Minute).Truncate(time.Second)
				if err := os.Chtimes(env.incPath, past, past); err != nil {
					t.Fatal(err)
				}
				if err := os.Chtimes(env.cfgPath, past, past); err != nil {
					t.Fatal(err)
				}

				if _, err := EnsureSSHConfigForHostKey(cfg); err != nil {
					t.Fatalf("EnsureSSHConfigForHostKey: %v", err)
				}
				afterInc, err := os.ReadFile(env.incPath)
				if err != nil {
					t.Fatal(err)
				}
				if string(afterInc) != string(beforeInc) {
					t.Fatalf("tunn.conf modified:\ngot:\n%s\nwant:\n%s", string(afterInc), string(beforeInc))
				}
				if fi, err := os.Stat(env.incPath); err != nil || !fi.ModTime().Equal(past) {
					t.Fatalf("tunn.conf mtime changed (%v != %v)", fi.ModTime(), past)
				}
				if fi, err := os.Stat(env.cfgPath); err != nil || !fi.ModTime().Equal(past) {
					t.Fatalf("~/.ssh/config mtime changed (%v != %v)", fi.ModTime(), past)
				}
			})
		}
	})

	t.Run("existing_tunn_conf_without_include_restores_include_preserving_identities", func(t *testing.T) {
		env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
			p.SSHConfig = true
		})
		cfg := Config{
			Server:  "tunn.sh",
			SSH:     []string{"ssh"},
			DataDir: env.dataDir,
		}
		relayID, targetID := hostKeySplitIdentities(env.hostKeyPath, true, false)
		if _, err := InstallSSHConfigSplit(cfg, relayID, targetID); err != nil {
			t.Fatal(err)
		}
		// Strip the Include from ~/.ssh/config to simulate manual user edit.
		if err := os.WriteFile(env.cfgPath, []byte("Host foo\n  User alice\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := EnsureSSHConfigForHostKey(cfg); err != nil {
			t.Fatalf("EnsureSSHConfigForHostKey: %v", err)
		}
		cfgBytes, err := os.ReadFile(env.cfgPath)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(cfgBytes), "Include ") {
			t.Fatalf("~/.ssh/config missing restored Include:\n%s", string(cfgBytes))
		}
		incBytes, err := os.ReadFile(env.incPath)
		if err != nil {
			t.Fatal(err)
		}
		r, tg := splitTunnConfStanzas(t, string(incBytes))
		assertStanzaIdentity(t, "preserved Host tunn.sh", r, env.hostKeyPath, false)
		assertStanzaIdentity(t, "preserved Host *.tunn", tg, env.hostKeyPath, true)
	})
}

func TestLiveSSHConfigSyncWithoutNodeEnabled(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	boolPtr := func(v bool) *bool { return &v }
	env := newHostKeyTestEnv(t, nil)

	if err := os.MkdirAll(env.dataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	const preUnifiedJSON = `{"ssh_config":true,"skill":true,"auto_update":true}` + "\n"
	if err := os.WriteFile(prefs.Path(env.dataDir), []byte(preUnifiedJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	pushCh := make(chan proto.Msg, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	relayMock := runRelayMock(func(mc relayMockConn) {
		hello, err := mc.ctrl.Recv()
		if err != nil || hello.Type != proto.TypeHello {
			return
		}
		_ = mc.ctrl.Send(proto.Msg{
			Type:           proto.TypeWelcome,
			Version:        proto.Version,
			Room:           "calm-otter-42",
			Name:           "workstation-a",
			SelfRestricted: boolPtr(false),
			SelfIsDevice:   boolPtr(false),
		})
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-pushCh:
				_ = mc.ctrl.Send(m)
			}
		}
	})

	cfg, _ := env.runConfig(t, relayMock)
	cfg.Foreground = false

	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	initial := waitForTunnConf(t, env.incPath, func(s string) bool {
		return strings.Count(s, "IdentityAgent none") == 2
	})
	r0, t0 := splitTunnConfStanzas(t, initial)
	assertStanzaIdentity(t, "welcome Host tunn.sh", r0, env.hostKeyPath, true)
	assertStanzaIdentity(t, "welcome Host *.tunn", t0, env.hostKeyPath, true)

	pushCh <- proto.Msg{
		Type:           proto.TypeKeys,
		SelfRestricted: boolPtr(true),
		SelfIsDevice:   boolPtr(false),
	}
	stripped := waitForTunnConf(t, env.incPath, func(s string) bool {
		return strings.Count(s, "IdentityAgent none") == 1
	})
	r1, t1 := splitTunnConfStanzas(t, stripped)
	assertStanzaIdentity(t, "keys Host tunn.sh", r1, env.hostKeyPath, false)
	assertStanzaIdentity(t, "keys Host *.tunn", t1, env.hostKeyPath, true)

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
}

func TestHostKeySplitIdentities(t *testing.T) {
	const keyPath = "/home/dev/.local/share/tunn.sh/host_ed25519"
	iso := sshconfig.IsolatedIdentity(keyPath)
	for _, tc := range []struct {
		name       string
		isDevice   bool
		restricted bool
		wantRelay  sshconfig.HostIdentity
		wantTarget sshconfig.HostIdentity
	}{
		{"device_unrestricted", true, false, sshconfig.HostIdentity{}, iso},
		{"device_restricted", true, true, sshconfig.HostIdentity{}, iso},
		{"headless_restricted", false, true, sshconfig.HostIdentity{}, iso},
		{"headless_unrestricted", false, false, iso, iso},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gotRelay, gotTarget := hostKeySplitIdentities(keyPath, tc.isDevice, tc.restricted)
			if gotRelay != tc.wantRelay {
				t.Errorf("relayID = %+v, want %+v", gotRelay, tc.wantRelay)
			}
			if gotTarget != tc.wantTarget {
				t.Errorf("targetID = %+v, want %+v", gotTarget, tc.wantTarget)
			}
		})
	}
}
func encodeTestUTF16(s string, le bool) []byte {
	u16 := utf16.Encode([]rune(s))
	out := make([]byte, 2+2*len(u16))
	if le {
		out[0], out[1] = 0xFF, 0xFE
		for i, v := range u16 {
			binary.LittleEndian.PutUint16(out[2+i*2:], v)
		}
	} else {
		out[0], out[1] = 0xFE, 0xFF
		for i, v := range u16 {
			binary.BigEndian.PutUint16(out[2+i*2:], v)
		}
	}
	return out
}

func TestEnsureAndInstallSSHConfigUTF16AndBOM(t *testing.T) {
	encoders := []struct {
		name   string
		encode func(string) []byte
	}{
		{"utf8_bom", func(s string) []byte { return append([]byte{0xEF, 0xBB, 0xBF}, []byte(s)...) }},
		{"utf16le_bom", func(s string) []byte { return encodeTestUTF16(s, true) }},
		{"utf16be_bom", func(s string) []byte { return encodeTestUTF16(s, false) }},
	}

	for _, enc := range encoders {
		t.Run("InstallSSHConfigSplit_"+enc.name, func(t *testing.T) {
			env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
				p.SSHConfig = true
			})
			if err := os.MkdirAll(filepath.Dir(env.cfgPath), 0o700); err != nil {
				t.Fatal(err)
			}
			origText := "# ユーザー\r\nHost devbox\r\n  User dev\r\n"
			origBytes := enc.encode(origText)
			if err := os.WriteFile(env.cfgPath, origBytes, 0o600); err != nil {
				t.Fatal(err)
			}

			cfg := Config{Server: "tunn.sh", SSH: []string{"ssh"}, DataDir: env.dataDir}
			relayID, targetID := hostKeySplitIdentities(env.hostKeyPath, false, false)
			if _, err := InstallSSHConfigSplit(cfg, relayID, targetID); err != nil {
				t.Fatalf("InstallSSHConfigSplit(%s): %v", enc.name, err)
			}

			// Original raw bytes backed up once.
			bak, err := os.ReadFile(env.cfgPath + ".tunn.bak")
			if err != nil || !bytes.Equal(bak, origBytes) {
				t.Fatalf("backup mismatch for %s (err=%v)", enc.name, err)
			}
			gotCfg, err := os.ReadFile(env.cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(gotCfg), "Include ") || !strings.Contains(string(gotCfg), "Host devbox") {
				t.Fatalf("config missing Include or user host:\n%s", string(gotCfg))
			}
			if bytes.HasPrefix(gotCfg, []byte{0xEF, 0xBB, 0xBF}) || bytes.HasPrefix(gotCfg, []byte{0xFF, 0xFE}) || bytes.HasPrefix(gotCfg, []byte{0xFE, 0xFF}) {
				t.Fatalf("config still has BOM after InstallSSHConfigSplit(%s)", enc.name)
			}
		})

		t.Run("EnsureSSHConfigForHostKey_preserves_encoded_tunn_conf_"+enc.name, func(t *testing.T) {
			env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
				p.SSHConfig = true
			})
			cfg := Config{Server: "tunn.sh", SSH: []string{"ssh"}, DataDir: env.dataDir}
			relayID, targetID := hostKeySplitIdentities(env.hostKeyPath, false, false)
			if _, err := InstallSSHConfigSplit(cfg, relayID, targetID); err != nil {
				t.Fatal(err)
			}
			// Re-encode both tunn.conf and ~/.ssh/config in UTF-16/BOM (including existing Include).
			plainInc, err := os.ReadFile(env.incPath)
			if err != nil {
				t.Fatal(err)
			}
			plainCfg, err := os.ReadFile(env.cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			encodedCfg := enc.encode(string(plainCfg) + "\r\nHost extra\r\n  User bob\r\n")
			if err := os.WriteFile(env.incPath, enc.encode(string(plainInc)), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(env.cfgPath, encodedCfg, 0o600); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(env.cfgPath + ".tunn.bak")

			if _, err := EnsureSSHConfigForHostKey(cfg); err != nil {
				t.Fatalf("EnsureSSHConfigForHostKey(%s): %v", enc.name, err)
			}
			// Both Host tunn.sh and Host *.tunn must keep isolated host_ed25519
			// (must NOT be clobbered to fail-safe empty Host tunn.sh).
			gotInc, err := os.ReadFile(env.incPath)
			if err != nil {
				t.Fatal(err)
			}
			r, tg := splitTunnConfStanzas(t, string(gotInc))
			assertStanzaIdentity(t, "preserved Host tunn.sh ("+enc.name+")", r, env.hostKeyPath, true)
			assertStanzaIdentity(t, "preserved Host *.tunn ("+enc.name+")", tg, env.hostKeyPath, true)

			gotCfg, err := os.ReadFile(env.cfgPath)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(gotCfg), "Include ") || !strings.Contains(string(gotCfg), "Host extra") {
				t.Fatalf("config corrupted after EnsureSSHConfigForHostKey(%s): %q", enc.name, string(gotCfg))
			}
			bak, err := os.ReadFile(env.cfgPath + ".tunn.bak")
			if err != nil || !bytes.Equal(bak, encodedCfg) {
				t.Fatalf("missing or mismatched .tunn.bak for %s (err=%v)", enc.name, err)
			}
		})
	}

	t.Run("fail_closed_on_truncated_utf16_without_backup", func(t *testing.T) {
		env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
			p.SSHConfig = true
		})
		if err := os.MkdirAll(filepath.Dir(env.cfgPath), 0o700); err != nil {
			t.Fatal(err)
		}
		bad := []byte{0xFF, 0xFE, 'H'}
		if err := os.WriteFile(env.cfgPath, bad, 0o600); err != nil {
			t.Fatal(err)
		}
		cfg := Config{Server: "tunn.sh", SSH: []string{"ssh"}, DataDir: env.dataDir}
		if _, err := EnsureSSHConfigForHostKey(cfg); err == nil {
			t.Fatal("EnsureSSHConfigForHostKey succeeded on truncated UTF-16 config")
		}
		if _, err := os.Stat(env.cfgPath + ".tunn.bak"); !os.IsNotExist(err) {
			t.Fatal("EnsureSSHConfigForHostKey created .tunn.bak on corrupt config")
		}
	})
}

func TestLocalDeviceKeyMatchesAuthorizedKeysViaDiscoverCallerPublicKeys(t *testing.T) {
	t.Setenv("SSH_AUTH_SOCK", "")
	env := newHostKeyTestEnv(t, nil)

	_, _, devKeyStr := newTestEd25519Key(t)
	keyPath := filepath.Join(env.home, ".ssh", "dev%1")
	if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath+".pub", []byte(devKeyStr+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Stub ssh -G via ssh443.RegisterSSHG returning %d/%% tokens + host_ed25519.
	restore := ssh443.RegisterSSHG(func(context.Context, []string, string) ([]byte, error) {
		return []byte("identityfile %d/.ssh/dev%%1\nidentityfile " + env.hostKeyPath + "\n"), nil
	})
	t.Cleanup(restore)

	cfg := Config{Server: "tunn.sh", SSH: []string{"ssh"}, DataDir: env.dataDir}

	// 1. Matches device=... entry discovered via %d/%% IdentityFile.
	if !localDeviceKeyMatchesAuthorizedKeys(cfg, []string{devKeyStr + " device=laptop"}, env.hostPub) {
		t.Fatalf("expected match for device= key discovered via %%d/%%%% IdentityFile")
	}

	// 2. Excludes host_ed25519 even when host_ed25519 has a device= annotation.
	if localDeviceKeyMatchesAuthorizedKeys(cfg, []string{env.hostKeyStr + " device=self"}, env.hostPub) {
		t.Fatal("host_ed25519 must be excluded from localDeviceKeyMatchesAuthorizedKeys")
	}

	// 3. Skips node=-only entries without device=.
	if localDeviceKeyMatchesAuthorizedKeys(cfg, []string{devKeyStr + " node=peer-only"}, env.hostPub) {
		t.Fatal("node=-only entry (without device=) must be skipped")
	}

	// 4. Matches combined node=... device=... entries.
	if !localDeviceKeyMatchesAuthorizedKeys(cfg, []string{devKeyStr + " node=box&device=laptop"}, env.hostPub) {
		t.Fatal("expected match for combined node=... device=... entry")
	}
}

func TestLocalDeviceKeyMatchesAuthorizedKeysResilience(t *testing.T) {
	t.Run("short_circuits_disk_key_and_pub_stub_before_sshg", func(t *testing.T) {
		t.Setenv("SSH_AUTH_SOCK", "")
		env := newHostKeyTestEnv(t, nil)

		_, _, stubKeyStr := newTestEd25519Key(t)
		sshDir := filepath.Join(env.home, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// .pub-only hardware stub on disk (no private key file).
		if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519_sk.pub"), []byte(stubKeyStr+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		var sshgCalls atomic.Int32
		restore := ssh443.RegisterSSHG(func(ctx context.Context, _ []string, _ string) ([]byte, error) {
			sshgCalls.Add(1)
			<-ctx.Done()
			return nil, ctx.Err()
		})
		t.Cleanup(restore)

		cfg := Config{Server: "tunn.sh", SSH: []string{"ssh"}, DataDir: env.dataDir}
		if !localDeviceKeyMatchesAuthorizedKeys(cfg, []string{stubKeyStr + " device=workstation"}, env.hostPub) {
			t.Fatal("expected immediate disk short-circuit match for .pub-only id_ed25519_sk.pub")
		}
		if got := sshgCalls.Load(); got != 0 {
			t.Fatalf("ssh -G called %d times despite matching local disk key, want 0", got)
		}
	})

	t.Run("retains_partial_sshg_key_when_agent_exhausts_deadline", func(t *testing.T) {
		env := newHostKeyTestEnv(t, nil)
		_, _, customKeyStr := newTestEd25519Key(t)
		customPath := filepath.Join(env.home, ".ssh", "custom_dev")
		if err := os.MkdirAll(filepath.Dir(customPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(customPath+".pub", []byte(customKeyStr+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}

		// Point SSH_AUTH_SOCK at a real AF_UNIX listener that accepts and never replies.
		sockDir, err := os.MkdirTemp("", "hkag")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		hungSock := filepath.Join(sockDir, "hung.sock")
		ln, err := net.Listen("unix", hungSock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				t.Cleanup(func() { _ = c.Close() })
			}
		}()
		t.Setenv("SSH_AUTH_SOCK", hungSock)

		restore := ssh443.RegisterSSHG(func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte("identityfile %d/.ssh/custom_dev\nidentityagent " + hungSock + "\n"), nil
		})
		t.Cleanup(restore)

		cfg := Config{Server: "tunn.sh", SSH: []string{"ssh"}, DataDir: env.dataDir}
		if !localDeviceKeyMatchesAuthorizedKeys(cfg, []string{customKeyStr + " device=workstation"}, env.hostPub) {
			t.Fatal("localDeviceKeyMatchesAuthorizedKeys discarded valid ssh -G IdentityFile key on agent timeout")
		}
	})

	t.Run("self_heals_host_key_identity_agent_none_but_respects_user_none", func(t *testing.T) {
		env := newHostKeyTestEnv(t, nil)
		devPriv, _, devKeyStr := newTestEd25519Key(t)

		kr := agent.NewKeyring()
		if err := kr.Add(agent.AddedKey{PrivateKey: devPriv}); err != nil {
			t.Fatal(err)
		}
		sockDir, err := os.MkdirTemp("", "hkok")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
		liveSock := filepath.Join(sockDir, "agent.sock")
		ln, err := net.Listen("unix", liveSock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					_ = agent.ServeAgent(kr, c)
				}(c)
			}
		}()
		t.Setenv("SSH_AUTH_SOCK", liveSock)

		cfg := Config{Server: "tunn.sh", SSH: []string{"ssh"}, DataDir: env.dataDir}

		// Case 1: tunn.conf pinned host_ed25519 + IdentityAgent none -> self-heals via agent.
		restore1 := ssh443.RegisterSSHG(func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte("identityfile " + filepath.ToSlash(env.hostKeyPath) + "\nidentityagent none\n"), nil
		})
		matchedSelfHeal := localDeviceKeyMatchesAuthorizedKeys(cfg, []string{devKeyStr + " device=workstation"}, env.hostPub)
		restore1()
		if !matchedSelfHeal {
			t.Fatal("expected self-heal match when tunn.conf pinned host_ed25519 with IdentityAgent none")
		}

		// Case 2: user explicitly configured IdentityAgent none without host_ed25519 -> respects none.
		restore2 := ssh443.RegisterSSHG(func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte("identityfile ~/.ssh/other_key\nidentityagent none\n"), nil
		})
		matchedUserNone := localDeviceKeyMatchesAuthorizedKeys(cfg, []string{devKeyStr + " device=workstation"}, env.hostPub)
		restore2()
		if matchedUserNone {
			t.Fatal("unexpectedly dialed agent when user configured IdentityAgent none without host_ed25519")
		}
	})
}

func TestSelfEnrollUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh fake ssh script for OpenSSH node add path")
	}

	dir := t.TempDir()
	binDir := filepath.Join(dir, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logFile := filepath.Join(dir, "calls.log")
	stdinFile := filepath.Join(dir, "stdin.pub")
	writeFakeSSHScript(t, binDir, "ssh", `#!/bin/sh
printf '%s\n' "CALL:$*" >> `+shQuote(logFile)+`
mode="${FAKE_SSH_MODE:-ok}"
is_node_add=0
is_443=0
for a in "$@"; do
  case "$a" in
    node) is_node_add=1 ;;
    ProxyCommand=*_ssh443*) is_443=1 ;;
  esac
done
if [ "$is_node_add" = 1 ]; then
  cat > `+shQuote(stdinFile)+`
  if [ "$mode" = "refuse_node_add" ]; then
    echo "tunn.sh: this key is node box, not a device; only a device key may manage nodes" >&2
    exit 1
  fi
  if [ "$mode" = "node_add_443" ] && [ "$is_443" = 0 ]; then
    echo "ssh: connect to host tunn.sh port 22: Connection timed out" >&2
    exit 255
  fi
  echo '{"name":"macbook","room":"amber-fox-42","restricted":false}'
  exit 0
fi
exit 1
`)
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv(ssh443.SSH443Env, "off")
	t.Setenv(ssh443.SSH443URLEnv, "")

	var (
		probeMu     sync.Mutex
		probeMode   = "not_in_room"
		probeCalls  int
		probeUsedWS bool
	)
	probeAddr := startFakeNodeRelaySSH(t, nil, func(_ ssh.PublicKey, cmd string, ch ssh.Channel) uint32 {
		if cmd != "info --json" {
			return 1
		}
		probeMu.Lock()
		m := probeMode
		probeMu.Unlock()
		if m == "already_enrolled" || m == "already_enrolled_443" {
			_, _ = io.WriteString(ch, `{"room":"amber-fox-42"}`+"\n")
			return 0
		}
		_, _ = io.WriteString(ch.Stderr(), "tunn.sh: permission denied (this key is not in a room)\n")
		return 1
	}, nil)

	probeHooks := &nodeHooks{
		dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			probeMu.Lock()
			probeCalls++
			m := probeMode
			probeMu.Unlock()
			opts.UserHome = func() (string, error) { return dir, nil }
			opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
			opts.WSURLFn = func(string) (string, bool) { return "ws://mock-443", true }
			if m == "already_enrolled_443" {
				opts.DialTCP = func(context.Context, string) (net.Conn, error) {
					return nil, errors.New("connection refused")
				}
				opts.DialWS = func(c context.Context, _ string, _ ssh.Signer) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(c, "tcp", probeAddr)
				}
			} else {
				opts.DialTCP = func(c context.Context, _ string) (net.Conn, error) {
					return (&net.Dialer{}).DialContext(c, "tcp", probeAddr)
				}
			}
			cl, ws, err := sshresolve.DialRelaySSH(ctx, opts)
			probeMu.Lock()
			probeUsedWS = ws
			probeMu.Unlock()
			return cl, ws, err
		},
	}

	resetLogs := func() {
		_ = os.Remove(logFile)
		_ = os.Remove(stdinFile)
		probeMu.Lock()
		probeCalls = 0
		probeUsedWS = false
		probeMu.Unlock()
	}

	// 1. Key absent -> skips info probe, creates host_ed25519, runs `node add --restricted=false --name macbook --json` via OpenSSH with pubkey on stdin.
	dataDir := filepath.Join(dir, "data with spaces")
	resetLogs()
	t.Setenv("FAKE_SSH_MODE", "ok")
	res, enrolled, err := SelfEnroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   probeHooks,
	}, SelfEnrollOptions{Name: "macbook"})
	if err != nil || !enrolled || res.Name != "macbook" || res.Room != "amber-fox-42" || res.Restricted {
		t.Fatalf("SelfEnroll(absent) = (%+v, %v, %v)", res, enrolled, err)
	}
	if probeCalls != 0 {
		t.Fatalf("absent key should skip info probe, got %d probe calls", probeCalls)
	}
	callsBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	calls := string(callsBytes)
	if !strings.Contains(calls, "node add --restricted=false --name macbook --json") {
		t.Fatalf("missing node add call:\n%s", calls)
	}
	if strings.Contains(calls, "IdentityAgent=none") {
		t.Fatalf("node add must use caller cfg.SSH, not isolated IdentityAgent=none:\n%s", calls)
	}
	stdinBytes, err := os.ReadFile(stdinFile)
	if err != nil {
		t.Fatal(err)
	}
	_, _, hostPub, err := EnsureHostKey(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	wantPub := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(hostPub))) + "\n"
	if string(stdinBytes) != wantPub {
		t.Fatalf("node add stdin = %q, want %q", string(stdinBytes), wantPub)
	}

	// 2. Key present + empty name + in-process probe succeeds -> skips OpenSSH node add.
	resetLogs()
	probeMode = "already_enrolled"
	res, enrolled, err = SelfEnroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   probeHooks,
	}, SelfEnrollOptions{})
	if err != nil || enrolled {
		t.Fatalf("SelfEnroll(already enrolled) = (%+v, %v, %v), want enrolled=false, err=nil", res, enrolled, err)
	}
	if probeCalls != 1 {
		t.Fatalf("probeCalls = %d, want 1", probeCalls)
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		b, _ := os.ReadFile(logFile)
		t.Fatalf("already enrolled must not spawn OpenSSH:\n%s", string(b))
	}

	// 3. Key present + empty name + in-process probe returns not in a room -> falls through to OpenSSH node add.
	resetLogs()
	probeMode = "not_in_room"
	t.Setenv("FAKE_SSH_MODE", "ok")
	res, enrolled, err = SelfEnroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   probeHooks,
	}, SelfEnrollOptions{})
	if err != nil || !enrolled || res.Name != "macbook" {
		t.Fatalf("SelfEnroll(not in room) = (%+v, %v, %v)", res, enrolled, err)
	}
	if probeCalls != 1 {
		t.Fatalf("probeCalls = %d, want 1", probeCalls)
	}
	callsBytes, _ = os.ReadFile(logFile)
	if !strings.Contains(string(callsBytes), "node add --restricted=false --json") {
		t.Fatalf("expected OpenSSH node add after probe miss:\n%s", string(callsBytes))
	}

	// 4. Key present + --name set -> skips probe and calls OpenSSH node add directly.
	resetLogs()
	probeMode = "already_enrolled"
	res, enrolled, err = SelfEnroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   probeHooks,
	}, SelfEnrollOptions{Name: "renamed"})
	if err != nil || !enrolled {
		t.Fatalf("SelfEnroll(explicit name) = (%+v, %v, %v)", res, enrolled, err)
	}
	if probeCalls != 0 {
		t.Fatalf("explicit --name should skip probe, got %d probe calls", probeCalls)
	}
	callsBytes, _ = os.ReadFile(logFile)
	if !strings.Contains(string(callsBytes), "node add --restricted=false --name renamed --json") {
		t.Fatalf("explicit --name missing node add call:\n%s", string(callsBytes))
	}

	// 5. :443 fallback for both in-process probe and OpenSSH node add.
	t.Setenv(ssh443.SSH443Env, "auto")
	resetLogs()
	probeMode = "already_enrolled_443"
	_, enrolled, err = SelfEnroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   probeHooks,
	}, SelfEnrollOptions{})
	if err != nil || enrolled {
		t.Fatalf("SelfEnroll(probe 443) = (%v, %v)", enrolled, err)
	}
	if !probeUsedWS {
		t.Fatal("probe 443 did not fall back to :443")
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		t.Fatal("probe 443 must not call OpenSSH node add")
	}

	resetLogs()
	t.Setenv("FAKE_SSH_MODE", "node_add_443")
	res, enrolled, err = SelfEnroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   probeHooks,
	}, SelfEnrollOptions{Name: "macbook"})
	if err != nil || !enrolled || res.Name != "macbook" {
		t.Fatalf("SelfEnroll(node add 443) = (%+v, %v, %v)", res, enrolled, err)
	}
	callsBytes, _ = os.ReadFile(logFile)
	if !strings.Contains(string(callsBytes), "_ssh443") || strings.Contains(string(callsBytes), "host_ed25519") {
		t.Fatalf("node add 443 must use caller normal cfg.SSH without host_ed25519:\n%s", string(callsBytes))
	}

	// 6. Server refusal on node add returns AlreadyReported without retrying :443.
	resetLogs()
	t.Setenv("FAKE_SSH_MODE", "refuse_node_add")
	var errOut bytes.Buffer
	_, enrolled, err = SelfEnroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
		hooks:   probeHooks,
	}, SelfEnrollOptions{Name: "macbook", Stderr: &errOut})
	var eerr *EnrollError
	if enrolled || !errors.As(err, &eerr) || !eerr.AlreadyReported {
		t.Fatalf("refused SelfEnroll = (enrolled=%v, err=%v), want AlreadyReported EnrollError", enrolled, err)
	}

	// 7. Custom TUNN_SSH (!UseHostKeyActive) skips self-enrollment cleanly.
	resetLogs()
	res, enrolled, err = SelfEnroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh", "-i", "/custom/key"},
		DataDir: dataDir,
		hooks:   probeHooks,
	}, SelfEnrollOptions{Name: "macbook"})
	if err != nil || enrolled || res != (EnrollResult{}) {
		t.Fatalf("SelfEnroll(custom SSH) = (%+v, %v, %v), want zero/false/nil", res, enrolled, err)
	}
	if _, err := os.Stat(logFile); !os.IsNotExist(err) {
		t.Fatal("custom SSH unexpectedly invoked ssh")
	}
}

func TestRunWithSSH443Fallback(t *testing.T) {
	t.Parallel()

	t.Run("always with can443 calls 443 directly", func(t *testing.T) {
		var calls []bool
		got, _, err := runWithSSH443Fallback(context.Background(), "always", true, func(use443 bool) (string, string, error) {
			calls = append(calls, use443)
			return "ok", "", nil
		})
		if err != nil || got != "ok" || !slices.Equal(calls, []bool{true}) {
			t.Fatalf("got=(%q, %v) calls=%v, want ok, nil, [true]", got, err, calls)
		}
	})

	t.Run("always without can443 falls back to direct only", func(t *testing.T) {
		var calls []bool
		_, _, err := runWithSSH443Fallback(context.Background(), "always", false, func(use443 bool) (string, string, error) {
			calls = append(calls, use443)
			return "", "connect timeout", errors.New("exit 255")
		})
		if err == nil || !slices.Equal(calls, []bool{false}) {
			t.Fatalf("err=%v calls=%v, want err and [false]", err, calls)
		}
	})

	t.Run("auto retries on 443 after transport failure", func(t *testing.T) {
		var calls []bool
		got, _, err := runWithSSH443Fallback(context.Background(), "auto", true, func(use443 bool) (string, string, error) {
			calls = append(calls, use443)
			if !use443 {
				return "", "ssh: connect to host tunn.sh port 22: Connection timed out", errors.New("exit 255")
			}
			return "via-443", "", nil
		})
		if err != nil || got != "via-443" || !slices.Equal(calls, []bool{false, true}) {
			t.Fatalf("got=(%q, %v) calls=%v, want via-443, nil, [false true]", got, err, calls)
		}
	})

	t.Run("auto skips 443 retry when relay answered", func(t *testing.T) {
		var calls []bool
		_, errText, err := runWithSSH443Fallback(context.Background(), "auto", true, func(use443 bool) (string, string, error) {
			calls = append(calls, use443)
			return "", "tunn.sh: invalid invite code", errors.New("exit 1")
		})
		if err == nil || errText != "tunn.sh: invalid invite code" || !slices.Equal(calls, []bool{false}) {
			t.Fatalf("err=%v errText=%q calls=%v, want single direct call", err, errText, calls)
		}
	})

	t.Run("auto skips 443 retry when ctx cancelled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		var calls []bool
		_, _, err := runWithSSH443Fallback(ctx, "auto", true, func(use443 bool) (string, string, error) {
			calls = append(calls, use443)
			cancel()
			return "", "killed", ctx.Err()
		})
		if !errors.Is(err, context.Canceled) || !slices.Equal(calls, []bool{false}) {
			t.Fatalf("err=%v calls=%v, want Canceled and [false]", err, calls)
		}
	})

	t.Run("off does not retry on 443", func(t *testing.T) {
		var calls []bool
		_, _, err := runWithSSH443Fallback(context.Background(), "off", true, func(use443 bool) (string, string, error) {
			calls = append(calls, use443)
			return "", "ssh: connect timeout", errors.New("exit 255")
		})
		if err == nil || !slices.Equal(calls, []bool{false}) {
			t.Fatalf("err=%v calls=%v, want err and [false]", err, calls)
		}
	})
}
