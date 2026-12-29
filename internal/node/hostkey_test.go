package node

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"

	"tunn.sh/internal/netwin/yamuxcfg"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/proto"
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
		p.Node.UseHostKey = false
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

func waitForUseHostKey(t *testing.T, dataDir string, timeout time.Duration) {
	t.Helper()
	eventually(t, timeout, "prefs.Node.UseHostKey=true", func() bool {
		gp, err := prefs.Load(dataDir)
		return err == nil && gp.Node.UseHostKey
	})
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

// waitHandshakeReady performs a synchronous yamux stream round-trip against
// handshake()'s AcceptStream/serveStream loop. Because handshake() executes
// TypeWelcome handling and shouldAutoRotateKey/sendRotateKey strictly before
// entering AcceptStream(), receiving EOF on this unknown-kind barrier stream
// proves all post-welcome startup actions have already executed (and any
// TypeRotateKey written to ctrl is already buffered on the server's ctrl
// stream).
func waitHandshakeReady(sess *yamux.Session) error {
	st, err := sess.OpenStream()
	if err != nil {
		return err
	}
	defer st.Close()
	if err := proto.WriteStreamHeader(st, "sync-barrier"); err != nil {
		return err
	}
	_, err = io.Copy(io.Discard, st)
	return err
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

	// HostKeySSHArgs preserves Unix and Windows paths with spaces as single argv elements.
	unixKey := "/Users/Alice Smith/.local/share/tunn.sh/host_ed25519"
	gotUnix := HostKeySSHArgs("ssh", unixKey)
	wantUnix := []string{"ssh", "-i", unixKey, "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
	if !slices.Equal(gotUnix, wantUnix) {
		t.Fatalf("HostKeySSHArgs(unix) = %#v, want %#v", gotUnix, wantUnix)
	}

	winKey := `C:\Users\Alice Smith\.local\share\tunn.sh\host_ed25519`
	gotWin := HostKeySSHArgs("ssh.exe", winKey)
	wantWin := []string{"ssh.exe", "-i", winKey, "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
	if !slices.Equal(gotWin, wantWin) {
		t.Fatalf("HostKeySSHArgs(win) = %#v, want %#v", gotWin, wantWin)
	}
}

func TestIsolatedUplinkAndSSH443IgnoreUserSSHConfig(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("SSH_AUTH_SOCK", "/tmp/nonexistent-secretive-agent.sock")
	t.Setenv(ssh443Env, "always")
	t.Setenv(ssh443URLEnv, "")

	// Write a ~/.ssh/config with an IdentityAgent and a passphrase-protected key.
	sshDir := filepath.Join(home, ".ssh")
	encKey := filepath.Join(sshDir, "id_ed25519")
	writeEncryptedTestKey(t, encKey, "secret")
	userCfg := "Host *\n  IdentityAgent /tmp/secretive.sock\n  IdentityFile " + encKey + "\n"
	if err := os.WriteFile(filepath.Join(sshDir, "config"), []byte(userCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	dataDir := filepath.Join(t.TempDir(), "spaced dir", "data")
	hostKeyPath, _, _, err := EnsureHostKey(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	p := prefs.Default()
	p.Node.Enabled = true
	p.Node.UseHostKey = true
	if err := prefs.Save(dataDir, p); err != nil {
		t.Fatal(err)
	}

	cfg := Config{
		Server:  "tunn.sh",
		SSH:     []string{"ssh"},
		DataDir: dataDir,
	}

	// CheckIdentity must not fail on ~/.ssh/id_ed25519 passphrase when UseHostKey is active.
	if err := CheckIdentity(cfg); err != nil {
		t.Fatalf("CheckIdentity with UseHostKey=true failed: %v", err)
	}

	// Direct sshArgs must isolate to host_ed25519 without shell-splitting spaces.
	directArgs := sshArgs(cfg, false)
	wantPrefix := []string{"-i", hostKeyPath, "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}
	if len(directArgs) < len(wantPrefix) || !slices.Equal(directArgs[:len(wantPrefix)], wantPrefix) {
		t.Fatalf("direct sshArgs prefix = %#v, want %#v", directArgs, wantPrefix)
	}

	// :443 identities must contain ONLY host_ed25519 (never ~/.ssh/id_ed25519).
	ids := ssh443Identities(cfg)
	if !slices.Equal(ids, []string{hostKeyPath}) {
		t.Fatalf("ssh443Identities = %#v, want [%q]", ids, hostKeyPath)
	}

	// :443 ProxyCommand carries host_ed25519 and not encKey.
	fbArgs := sshArgs(cfg, true)
	pcIdx := slices.IndexFunc(fbArgs, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
	if pcIdx < 0 {
		t.Fatalf("fallback sshArgs missing ProxyCommand: %#v", fbArgs)
	}
	pc := strings.TrimPrefix(fbArgs[pcIdx], "ProxyCommand=")
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "host_ed25519") || strings.Contains(pc, "id_ed25519") {
		t.Fatalf("fallback ProxyCommand = %q, want _ssh443 with host_ed25519 only", pc)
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
	customArgs := sshArgs(customCfg, false)
	if slices.Contains(customArgs, "IdentityAgent=none") || slices.Contains(customArgs, hostKeyPath) {
		t.Fatalf("custom TUNN_SSH should not be overridden with host_ed25519: %#v", customArgs)
	}
}

func TestInstallSSHConfigRoleAware(t *testing.T) {
	env := newHostKeyTestEnv(t, nil)

	// 1. Restricted Device node: both Host tunn.sh and Host *.tunn omit identity directives.
	cfgDeviceRestricted := Config{
		Server:         "tunn.sh",
		SSH:            []string{"ssh"},
		DataDir:        env.dataDir,
		UseHostKey:     true,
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
	assertStanzaIdentity(t, "device_restricted Host *.tunn", targetPart, env.hostKeyPath, false)
	if !strings.Contains(string(incBytes), "ProxyCommand ") || !strings.Contains(string(incBytes), "ServerAliveInterval 0") {
		t.Fatalf("Device/Restricted tunn.conf missing routing directives:\n%s", string(incBytes))
	}

	// 2. Unrestricted Device node (remote-controlled MacBook):
	// Host tunn.sh omits identity, Host *.tunn pins isolated host_ed25519.
	cfgDeviceUnrestricted := Config{
		Server:         "tunn.sh",
		SSH:            []string{"ssh"},
		DataDir:        env.dataDir,
		UseHostKey:     true,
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
		UseHostKey:    true,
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

func TestLegacyAutoMigrationE2E(t *testing.T) {
	cases := []struct {
		name             string
		isDevice         bool
		restricted       bool
		sshConfigEnabled bool
		wantRelayPinned  bool
		wantTargetPinned bool
	}{
		{
			name:             "device_unrestricted_splits_relay_and_target",
			isDevice:         true,
			restricted:       false,
			sshConfigEnabled: true,
			wantRelayPinned:  false,
			wantTargetPinned: true,
		},
		{
			name:             "device_restricted_strips_both_blocks",
			isDevice:         true,
			restricted:       true,
			sshConfigEnabled: true,
			wantRelayPinned:  false,
			wantTargetPinned: false,
		},
		{
			name:             "headless_non_restricted_sets_host_key_identity",
			isDevice:         false,
			restricted:       false,
			sshConfigEnabled: true,
			wantRelayPinned:  true,
			wantTargetPinned: true,
		},
		{
			name:             "restricted_node_strips_identity_file",
			isDevice:         false,
			restricted:       true,
			sshConfigEnabled: true,
			wantRelayPinned:  false,
			wantTargetPinned: false,
		},
		{
			name:             "ssh_config_disabled_leaves_tunn_conf_untouched",
			isDevice:         false,
			restricted:       false,
			sshConfigEnabled: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
				p.SSHConfig = tc.sshConfigEnabled
			})
			_, _, legacyKeyStr := newTestEd25519Key(t)

			// Seed legacy tunn.conf with legacy IdentityFile when ssh_config is enabled.
			if tc.sshConfigEnabled {
				if _, err := sshconfig.Install(env.cfgPath, "tunn.sh", "", "~/.ssh/id_ed25519", true, ""); err != nil {
					t.Fatal(err)
				}
			}

			const roomID = "calm-otter-42"
			const challenge = "rotate-chal-xyz-123"

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var (
				mu                 sync.Mutex
				attempt1UseHostKey bool
				attempt2UseHostKey bool
				attempt2Effective  []string
				rotateVerified     bool
				attempts           int
			)
			reconnectedCh := make(chan struct{}, 1)

			connectOnce := runRelayMock(func(mc relayMockConn) {
				hello, err := mc.ctrl.Recv()
				if err != nil || hello.Type != proto.TypeHello {
					return
				}
				mu.Lock()
				attempts = mc.attempt
				if mc.attempt == 1 {
					attempt1UseHostKey = useHostKeyActive(mc.cfg)
				} else if mc.attempt == 2 {
					attempt2UseHostKey = useHostKeyActive(mc.cfg)
					attempt2Effective = effectiveSSH(mc.cfg)
				}
				mu.Unlock()

				if mc.attempt == 1 {
					_ = mc.ctrl.Send(proto.Msg{
						Type:            proto.TypeWelcome,
						Version:         proto.Version,
						Room:            roomID,
						Name:            "workstation-a",
						NodeKey:         legacyKeyStr,
						RotateChallenge: challenge,
					})
					var msg proto.Msg
					for {
						m, rerr := mc.ctrl.Recv()
						if rerr != nil {
							return
						}
						if m.Type == proto.TypeRotateKey {
							msg = m
							break
						}
					}
					// Verify domain-separated signature against host_ed25519 public key.
					rawSig, decErr := base64.StdEncoding.DecodeString(msg.Sig)
					var sig ssh.Signature
					unmErr := ssh.Unmarshal(rawSig, &sig)
					transcript := proto.RotateKeyTranscript(roomID, legacyKeyStr, env.hostKeyStr, challenge)
					if decErr == nil && unmErr == nil &&
						msg.Challenge == challenge &&
						msg.NewKey == env.hostKeyStr &&
						env.hostPub.Verify(transcript, &sig) == nil {
						mu.Lock()
						rotateVerified = true
						mu.Unlock()
						_ = mc.ctrl.Send(proto.Msg{
							Type:       proto.TypeRotateKeyAck,
							OK:         true,
							IsDevice:   tc.isDevice,
							Restricted: tc.restricted,
							NodeName:   "workstation-a",
						})
					}
					select {
					case <-ctx.Done():
					case <-mc.sess.CloseChan():
					}
					return
				}

				// Attempt 2: connected on rotated host_ed25519.
				_ = mc.ctrl.Send(proto.Msg{
					Type:            proto.TypeWelcome,
					Version:         proto.Version,
					Room:            roomID,
					Name:            "workstation-a",
					NodeKey:         env.hostKeyStr,
					RotateChallenge: "chal-2",
				})
				select {
				case reconnectedCh <- struct{}{}:
				default:
				}
				<-ctx.Done()
			})

			cfg, logBuf := env.runConfig(t, connectOnce)

			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()

			select {
			case <-reconnectedCh:
			case <-time.After(5 * time.Second):
				t.Fatalf("node did not complete auto-migration and reconnect:\n%s", logBuf.String())
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}

			mu.Lock()
			defer mu.Unlock()
			if !rotateVerified {
				t.Fatalf("TypeRotateKey signature/transcript was not verified (attempts=%d):\n%s", attempts, logBuf.String())
			}
			if attempt1UseHostKey {
				t.Error("attempt 1 unexpectedly had useHostKeyActive=true")
			}
			if !attempt2UseHostKey {
				t.Error("attempt 2 did not reconnect with useHostKeyActive=true")
			}
			wantEff := HostKeySSHArgs("ssh", env.hostKeyPath)
			if !slices.Equal(attempt2Effective, wantEff) {
				t.Errorf("attempt 2 effectiveSSH = %#v, want %#v", attempt2Effective, wantEff)
			}

			gotPrefs, err := prefs.Load(env.dataDir)
			if err != nil {
				t.Fatal(err)
			}
			if !gotPrefs.Node.UseHostKey {
				t.Errorf("prefs.Node.UseHostKey = false, want true")
			}
			if rawPrefs, rerr := os.ReadFile(prefs.Path(env.dataDir)); rerr != nil {
				t.Fatal(rerr)
			} else if strings.Contains(string(rawPrefs), "no_ssh_identity") || strings.Contains(string(rawPrefs), "has_local_device") {
				t.Errorf("prefs.json must not persist no_ssh_identity or has_local_device:\n%s", string(rawPrefs))
			}

			if !tc.sshConfigEnabled {
				if _, err := os.Stat(env.incPath); !os.IsNotExist(err) {
					t.Errorf("tunn.conf should not be created when prefs.SSHConfig=false")
				}
			} else {
				incBytes, err := os.ReadFile(env.incPath)
				if err != nil {
					t.Fatalf("read tunn.conf: %v", err)
				}
				if strings.Contains(string(incBytes), "id_ed25519") {
					t.Errorf("tunn.conf still contains legacy id_ed25519:\n%s", string(incBytes))
				}
				relayPart, targetPart := splitTunnConfStanzas(t, string(incBytes))
				assertStanzaIdentity(t, tc.name+" Host tunn.sh", relayPart, env.hostKeyPath, tc.wantRelayPinned)
				assertStanzaIdentity(t, tc.name+" Host *.tunn", targetPart, env.hostKeyPath, tc.wantTargetPinned)
			}
		})
	}
}

func TestLegacyAutoMigrationDeclinedDoesNotLoop(t *testing.T) {
	env := newHostKeyTestEnv(t, func(*prefs.Prefs) {})
	_, _, legacyKeyStr := newTestEd25519Key(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var (
		rotateCount   atomic.Int32
		secondWelcome = make(chan struct{}, 1)
		logBuf        *lockedBuf
	)

	connectOnce := runRelayMock(func(mc relayMockConn) {
		hello, err := mc.ctrl.Recv()
		if err != nil || hello.Type != proto.TypeHello {
			return
		}
		_ = mc.ctrl.Send(proto.Msg{
			Type:            proto.TypeWelcome,
			Version:         proto.Version,
			Room:            "calm-otter-42",
			Name:            "box",
			NodeKey:         legacyKeyStr,
			RotateChallenge: "chal-declined",
		})
		if mc.attempt == 1 {
			for {
				msg, rerr := mc.ctrl.Recv()
				if rerr != nil {
					return
				}
				if msg.Type == proto.TypeRotateKey {
					rotateCount.Add(1)
					_ = mc.ctrl.Send(proto.Msg{
						Type:  proto.TypeRotateKeyAck,
						OK:    false,
						Error: "key already registered",
					})
					break
				}
			}
			// Wait until handleRotateKeyAck has processed the declined ack and
			// logged it, then close the session to simulate a reconnect blip.
			waitUntil(ctx, 5*time.Second, func() bool {
				return strings.Contains(logBuf.String(), "declined (key already registered)")
			})
			_ = mc.sess.Close()
			return
		}
		// Attempt 2: listen for any unexpected second TypeRotateKey, synchronize
		// past handshake()'s post-welcome auto-rotate check, and drain ctrl on exit.
		ctrlDone := make(chan struct{})
		go func() {
			defer close(ctrlDone)
			for {
				msg, rerr := mc.ctrl.Recv()
				if rerr != nil {
					return
				}
				if msg.Type == proto.TypeRotateKey {
					rotateCount.Add(1)
				}
			}
		}()
		if err := waitHandshakeReady(mc.sess); err == nil {
			select {
			case secondWelcome <- struct{}{}:
			default:
			}
		}
		<-ctx.Done()
		_ = mc.sess.Close()
		<-ctrlDone
	})

	var cfg Config
	cfg, logBuf = env.runConfig(t, connectOnce)
	cfg.hooks.initialBackoff = 5 * time.Millisecond

	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg) }()

	select {
	case <-secondWelcome:
	case <-time.After(5 * time.Second):
		t.Fatalf("did not reach second welcome:\n%s", logBuf.String())
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run returned %v, want nil", err)
	}
	if got := rotateCount.Load(); got != 1 {
		t.Fatalf("rotate attempts = %d, want 1 (at most once per restart)", got)
	}
	if !strings.Contains(logBuf.String(), "declined (key already registered)") {
		t.Fatalf("expected declined warning in log:\n%s", logBuf.String())
	}
	gotPrefs, _ := prefs.Load(env.dataDir)
	if gotPrefs.Node.UseHostKey {
		t.Fatal("prefs.Node.UseHostKey must remain false when rotation is declined")
	}
}

func TestCrashRecoveryE2E(t *testing.T) {
	cases := []struct {
		name          string
		legacyFailErr error
	}{
		{
			name:          "relay_not_node_key_fatal",
			legacyFailErr: &FatalError{Msg: "this key is not authorized as a node"},
		},
		{
			name:          "openssh_permission_denied",
			legacyFailErr: errors.New("ssh: exit status 255 (Permission denied (publickey).)"),
		},
		{
			name:          "ssh443_relay_rejected_credential",
			legacyFailErr: errors.New("ssh: exit status 255 (tunn.sh: ssh443: ssh443: relay rejected the credential)"),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Local prefs still have UseHostKey=false (simulating crash right after server RotateNodeKey).
			env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
				p.SSHConfig = true
			})
			if _, err := sshconfig.Install(env.cfgPath, "tunn.sh", "", "~/.ssh/id_ed25519", true, ""); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			recoveredCh := make(chan struct{}, 1)
			var attempts atomic.Int32
			var probeUsedHostKey atomic.Bool

			relayMock := runRelayMock(func(mc relayMockConn) {
				hello, err := mc.ctrl.Recv()
				if err != nil || hello.Type != proto.TypeHello {
					return
				}
				_ = mc.ctrl.Send(proto.Msg{
					Type:            proto.TypeWelcome,
					Version:         proto.Version,
					Room:            "calm-otter-42",
					Name:            "box",
					NodeKey:         env.hostKeyStr,
					SignalStream:    true,
					RotateChallenge: "chal-after-crash",
				})
				select {
				case recoveredCh <- struct{}{}:
				default:
				}
				<-ctx.Done()
			})

			connectOnce := func(ctx context.Context, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
				n := attempts.Add(1)
				if n == 1 {
					if useHostKeyActive(cfg) {
						t.Error("attempt 1 should use legacy key")
					}
					return tc.legacyFailErr
				}
				probeUsedHostKey.Store(useHostKeyActive(cfg))
				return relayMock(ctx, cfg, srv, direct, connected, fallback)
			}

			cfg, logBuf := env.runConfig(t, connectOnce)

			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()

			select {
			case <-recoveredCh:
			case <-time.After(5 * time.Second):
				t.Fatalf("crash recovery did not succeed:\n%s", logBuf.String())
			}
			waitForUseHostKey(t, env.dataDir, 2*time.Second)
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}

			if !probeUsedHostKey.Load() {
				t.Fatal("probe attempt did not activate useHostKeyActive")
			}
			gotPrefs, err := prefs.Load(env.dataDir)
			if err != nil {
				t.Fatal(err)
			}
			if !gotPrefs.Node.UseHostKey {
				t.Fatalf("prefs.Node.UseHostKey = false after crash recovery, want true")
			}
			incBytes, err := os.ReadFile(env.incPath)
			if err != nil {
				t.Fatal(err)
			}
			wantID := "IdentityFile " + strings.ReplaceAll(env.hostKeyPath, `\`, "/")
			if !strings.Contains(string(incBytes), wantID) {
				t.Fatalf("crash recovery did not refresh tunn.conf to %q:\n%s", wantID, string(incBytes))
			}
		})
	}
}

func TestCrashRecoveryRevokedNodeExitsCleanly(t *testing.T) {
	env := newHostKeyTestEnv(t, func(*prefs.Prefs) {})

	var attempts atomic.Int32
	cfg, _ := env.runConfig(t, func(_ context.Context, _ Config, _ *innerServer, _ *listener.Listener, _ *bool, _ bool) error {
		attempts.Add(1)
		return &FatalError{Msg: "this key is not authorized as a node"}
	})

	err := Run(context.Background(), cfg)
	var fatal *FatalError
	if !errors.As(err, &fatal) {
		t.Fatalf("Run err = %v, want *FatalError", err)
	}
	if got := attempts.Load(); got != 2 {
		t.Fatalf("attempts = %d, want 2 (legacy + 1 host_ed25519 probe, then exit)", got)
	}
}

func TestAutoRotateGuardsForegroundAndCustomSSH(t *testing.T) {
	cases := []struct {
		name       string
		foreground bool
		sshCmd     []string
		enabled    bool
		challenge  string
	}{
		{
			name:       "foreground_does_not_rotate",
			foreground: true,
			sshCmd:     []string{"ssh"},
			enabled:    true,
			challenge:  "chal-fg",
		},
		{
			name:       "custom_tunn_ssh_does_not_rotate",
			foreground: false,
			sshCmd:     []string{"ssh", "-i", "/custom/key"},
			enabled:    true,
			challenge:  "chal-custom",
		},
		{
			name:       "foreground_node_disabled_does_not_rotate",
			foreground: true,
			sshCmd:     []string{"ssh"},
			enabled:    false,
			challenge:  "chal-fg-disabled",
		},
		{
			name:       "no_challenge_does_not_rotate",
			foreground: false,
			sshCmd:     []string{"ssh"},
			enabled:    true,
			challenge:  "",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
				p.Node.Enabled = tc.enabled
			})
			_, _, legacyKeyStr := newTestEd25519Key(t)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var gotRotate atomic.Bool
			welcomed := make(chan struct{}, 1)

			connectOnce := runRelayMock(func(mc relayMockConn) {
				hello, err := mc.ctrl.Recv()
				if err != nil || hello.Type != proto.TypeHello {
					return
				}
				_ = mc.ctrl.Send(proto.Msg{
					Type:            proto.TypeWelcome,
					Version:         proto.Version,
					Room:            "calm-otter-42",
					Name:            "box",
					NodeKey:         legacyKeyStr,
					RotateChallenge: tc.challenge,
				})
				ctrlDone := make(chan struct{})
				go func() {
					defer close(ctrlDone)
					for {
						m, rerr := mc.ctrl.Recv()
						if rerr != nil {
							return
						}
						if m.Type == proto.TypeRotateKey {
							gotRotate.Store(true)
						}
					}
				}()
				if err := waitHandshakeReady(mc.sess); err == nil {
					select {
					case welcomed <- struct{}{}:
					default:
					}
				}
				<-ctx.Done()
				_ = mc.sess.Close()
				<-ctrlDone
			})

			cfg, _ := env.runConfig(t, connectOnce)
			cfg.SSH = tc.sshCmd
			cfg.Foreground = tc.foreground

			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()

			select {
			case <-welcomed:
			case <-time.After(5 * time.Second):
				t.Fatal("did not receive welcome")
			}
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run returned %v, want nil", err)
			}
			if gotRotate.Load() {
				t.Fatalf("%s unexpectedly sent TypeRotateKey", tc.name)
			}
			gotPrefs, _ := prefs.Load(env.dataDir)
			if gotPrefs.Node.UseHostKey {
				t.Fatalf("%s unexpectedly set prefs.Node.UseHostKey=true", tc.name)
			}
		})
	}
}

func TestEnrollAndStderrStreamingUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh fake ssh script")
	}

	dir := t.TempDir()
	argsFile := filepath.Join(dir, "ssh.args")
	fakeSSH := writeFakeSSHScript(t, dir, "fake-ssh", `#!/bin/sh
printf '%s\n' "$@" > `+shQuote(argsFile)+`
mode="${FAKE_SSH_MODE:-ok}"
if [ "$mode" = "wait_code" ]; then
  echo "tunn.sh: waiting for approval in room amber-fox-42 (key SHA256:testfp)..." >&2
  echo '{"name":"headless-1","room":"amber-fox-42","restricted":false}'
  exit 0
fi
if [ "$mode" = "deny" ]; then
  echo "tunn.sh: invitation denied" >&2
  exit 1
fi
if [ "$mode" = "fallback443" ]; then
  for a in "$@"; do
    case "$a" in
      ProxyCommand=*_ssh443*)
        echo '{"name":"macbook","room":"amber-fox-42","restricted":true}'
        exit 0
        ;;
    esac
  done
  echo "ssh: connect to host tunn.sh port 22: Connection timed out" >&2
  exit 255
fi
if [ "$mode" = "fallback443_reject_hostkey" ]; then
  for a in "$@"; do
    case "$a" in
      ProxyCommand=*_ssh443*host_ed25519*)
        echo "tunn.sh: ssh443: ssh443: relay rejected the credential" >&2
        echo "kex_exchange_identification: Connection closed by remote host" >&2
        exit 255
        ;;
      ProxyCommand=*_ssh443*)
        echo '{"name":"macbook","room":"amber-fox-42","restricted":true}'
        exit 0
        ;;
    esac
  done
  echo "ssh: connect to host tunn.sh port 22: Connection timed out" >&2
  exit 255
fi
echo '{"name":"macbook","room":"amber-fox-42","restricted":true}'
`)

	dataDir := filepath.Join(dir, "data with spaces")

	// 1. --code enrollment streams progress stderr and parses JSON response.
	t.Setenv("FAKE_SSH_MODE", "wait_code")
	t.Setenv(ssh443Env, "off")
	var errOut bytes.Buffer
	res, err := Enroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{fakeSSH},
		DataDir: dataDir,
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
	rawArgs, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs := strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	hostKeyPath := HostKeyPath(dataDir)
	for _, want := range []string{"-i", hostKeyPath, "IdentitiesOnly=yes", "IdentityAgent=none", "connect", "--enroll-only", "--code", "ABCD-EFGH", "--name", "headless-1"} {
		if !slices.Contains(gotArgs, want) {
			t.Errorf("enroll ssh args missing %q: %#v", want, gotArgs)
		}
	}

	// 2. Denial returns AlreadyReported EnrollError without retrying :443.
	t.Setenv("FAKE_SSH_MODE", "deny")
	t.Setenv(ssh443Env, "auto")
	errOut.Reset()
	_, err = Enroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{fakeSSH},
		DataDir: dataDir,
	}, EnrollOptions{
		Code:   "ABCD-EFGH",
		Stderr: &errOut,
	})
	var eerr *EnrollError
	if !errors.As(err, &eerr) || !eerr.AlreadyReported {
		t.Fatalf("denied Enroll err = %v, want *EnrollError{AlreadyReported:true}", err)
	}

	// 3. :22 transport failure in auto mode falls back to :443.
	t.Setenv("FAKE_SSH_MODE", "fallback443")
	t.Setenv(ssh443Env, "auto")
	t.Setenv(ssh443URLEnv, "")
	errOut.Reset()
	res, err = Enroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{fakeSSH},
		DataDir: dataDir,
	}, EnrollOptions{
		Ticket: "tk.abc123",
		Stderr: &errOut,
	})
	if err != nil {
		t.Fatalf("Enroll(:443 fallback): %v", err)
	}
	if !res.Restricted || res.Name != "macbook" {
		t.Fatalf("Enroll(:443 fallback) res = %+v", res)
	}

	// 4. First-time --enroll-ticket over :443 when host_ed25519 is rejected by
	// _ssh443 ("tunn.sh: ssh443: ssh443: relay rejected the credential") must NOT
	// be misclassified as a server answer; Enroll must retry with fallback WS
	// identities, succeed, keep outer ssh pinned to host_ed25519, and avoid
	// leaking transient _ssh443 rejection noise onto opts.Stderr.
	t.Setenv("FAKE_SSH_MODE", "fallback443_reject_hostkey")
	t.Setenv(ssh443Env, "auto")
	t.Setenv(ssh443URLEnv, "")
	errOut.Reset()
	res, err = Enroll(context.Background(), Config{
		Server:  "tunn.sh",
		SSH:     []string{fakeSSH},
		DataDir: dataDir,
	}, EnrollOptions{
		Ticket: "tk.first443",
		Stderr: &errOut,
	})
	if err != nil {
		t.Fatalf("Enroll(:443 fallback after host_ed25519 WS rejection): %v", err)
	}
	if !res.Restricted || res.Name != "macbook" {
		t.Fatalf("Enroll(:443 fallback after host_ed25519 WS rejection) res = %+v", res)
	}
	if strings.Contains(errOut.String(), "relay rejected the credential") {
		t.Errorf("transient _ssh443 rejection leaked to stderr: %q", errOut.String())
	}
	rawArgs, err = os.ReadFile(argsFile)
	if err != nil {
		t.Fatal(err)
	}
	gotArgs = strings.Split(strings.TrimSpace(string(rawArgs)), "\n")
	for _, want := range []string{"-i", hostKeyPath, "IdentitiesOnly=yes", "IdentityAgent=none"} {
		if !slices.Contains(gotArgs, want) {
			t.Errorf("fallback :443 outer ssh args missing %q: %#v", want, gotArgs)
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
		{"tunn.sh: ssh443: warning\ntunn.sh: invalid enrollment ticket\n", true},
	}
	for _, tc := range cases {
		if got := enrollServerAnswered(tc.stderr); got != tc.want {
			t.Errorf("enrollServerAnswered(%q) = %v, want %v", tc.stderr, got, tc.want)
		}
	}
}

func TestRunOnceCapturesPermissionDeniedStderr(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh fake ssh script")
	}
	cases := []struct {
		name    string
		script  string
		wantSub string
	}{
		{
			name:    "openssh_permission_denied",
			script:  "#!/bin/sh\necho 'Permission denied (publickey).' >&2\nexit 255\n",
			wantSub: "Permission denied",
		},
		{
			name: "ssh443_multiline_credential_rejected",
			script: "#!/bin/sh\n" +
				"echo 'tunn.sh: ssh443: ssh443: relay rejected the credential' >&2\n" +
				"echo 'kex_exchange_identification: Connection closed by remote host' >&2\n" +
				"exit 255\n",
			wantSub: "relay rejected the credential",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fakeSSH := writeFakeSSHScript(t, dir, "fake-ssh", tc.script)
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

			var connected bool
			err = runOnce(context.Background(), Config{
				Server:  "tunn.sh",
				SSH:     []string{fakeSSH},
				DataDir: dir,
				Log:     io.Discard,
				hooks:   &nodeHooks{ssh443Mode: func() string { return "off" }},
			}, srv, dl, &connected, false)
			if !isAuthFailureError(err) {
				t.Fatalf("runOnce err = %v, want isAuthFailureError == true", err)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Fatalf("runOnce err = %q, want substring %q", err.Error(), tc.wantSub)
			}
		})
	}
}

func TestCrashRecoveryRoleDetectionE2E(t *testing.T) {
	type testCase struct {
		name              string
		setupLocal        func(t *testing.T, home, cfgPath, dataDir string) (authorizedKeys []string)
		signalStream      bool
		rotateChallenge   string
		replyNoopRotate   bool
		noopAckRestricted bool
		wantNoSSHIdentity bool
	}

	cases := []testCase{
		{
			name: "device_workstation_file_key_in_authorized_keys",
			setupLocal: func(t *testing.T, home, cfgPath, _ string) []string {
				_, _, devKeyStr := newTestEd25519Key(t)
				sshDir := filepath.Join(home, ".ssh")
				if err := os.MkdirAll(sshDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(sshDir, "id_ed25519.pub"), []byte(devKeyStr+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "~/.ssh/id_ed25519", true, ""); err != nil {
					t.Fatal(err)
				}
				return []string{devKeyStr + " device=macbook"}
			},
			// Even if the legacy dual-role node was non-restricted (SignalStream=true),
			// finding the local Device key in AuthorizedKeys must strip IdentityFile.
			signalStream:      true,
			rotateChallenge:   "chal-dev",
			wantNoSSHIdentity: true,
		},
		{
			name: "device_workstation_ssh_agent_key_in_authorized_keys",
			setupLocal: func(t *testing.T, home, cfgPath, _ string) []string {
				if runtime.GOOS == "windows" {
					t.Skip("uses Unix ssh-agent socket")
				}
				devPriv, _, devKeyStr := newTestEd25519Key(t)
				if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "~/.ssh/nonexistent", true, ""); err != nil {
					t.Fatal(err)
				}
				sockDir, err := os.MkdirTemp("/tmp", "tunn-agent-*")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
				sockPath := filepath.Join(sockDir, "agent.sock")
				ln, err := net.Listen("unix", sockPath)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = ln.Close() })
				kr := agent.NewKeyring()
				if err := kr.Add(agent.AddedKey{PrivateKey: devPriv}); err != nil {
					t.Fatal(err)
				}
				go func() {
					for {
						c, err := ln.Accept()
						if err != nil {
							return
						}
						go func(conn net.Conn) {
							defer conn.Close()
							_ = agent.ServeAgent(kr, conn)
						}(c)
					}
				}()
				t.Setenv("SSH_AUTH_SOCK", sockPath)
				return []string{devKeyStr + " device=macbook"}
			},
			signalStream:      true,
			rotateChallenge:   "chal-agent",
			wantNoSSHIdentity: true,
		},
		{
			name: "restricted_node_detected_via_noop_rotate",
			setupLocal: func(t *testing.T, home, cfgPath, _ string) []string {
				_, _, otherDevKey := newTestEd25519Key(t)
				if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "~/.ssh/id_ed25519", true, ""); err != nil {
					t.Fatal(err)
				}
				return []string{otherDevKey + " device=admin"}
			},
			signalStream:      false,
			rotateChallenge:   "chal-restricted",
			replyNoopRotate:   true,
			noopAckRestricted: true,
			wantNoSSHIdentity: true,
		},
		{
			name: "headless_non_restricted_detected_via_noop_rotate",
			setupLocal: func(t *testing.T, home, cfgPath, _ string) []string {
				_, _, otherDevKey := newTestEd25519Key(t)
				if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "~/.ssh/id_ed25519", true, ""); err != nil {
					t.Fatal(err)
				}
				return []string{otherDevKey + " device=admin"}
			},
			signalStream:      false,
			rotateChallenge:   "chal-headless",
			replyNoopRotate:   true,
			noopAckRestricted: false,
			wantNoSSHIdentity: false,
		},
		{
			name: "unknown_role_fails_safe_to_routing_only",
			setupLocal: func(t *testing.T, home, cfgPath, _ string) []string {
				if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "~/.ssh/id_ed25519", true, ""); err != nil {
					t.Fatal(err)
				}
				return nil
			},
			signalStream:      false,
			rotateChallenge:   "",
			wantNoSSHIdentity: true,
		},
		{
			name: "existing_routing_only_tunn_conf_preserved",
			setupLocal: func(t *testing.T, home, cfgPath, _ string) []string {
				if _, err := sshconfig.Install(cfgPath, "tunn.sh", "", "", true, ""); err != nil {
					t.Fatal(err)
				}
				return nil
			},
			signalStream:      true,
			rotateChallenge:   "chal-routing",
			wantNoSSHIdentity: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SSH_AUTH_SOCK", "")
			// prefs.Device.Enabled is explicitly false (common for workstations without
			// local proxy daemon) and UseHostKey is still false (pre-crash state).
			env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
				p.SSHConfig = true
				p.Device.Enabled = false
			})
			authKeys := tc.setupLocal(t, env.home, env.cfgPath, env.dataDir)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			var attempts atomic.Int32
			var noopRotateSeen atomic.Bool

			relayMock := runRelayMock(func(mc relayMockConn) {
				hello, err := mc.ctrl.Recv()
				if err != nil || hello.Type != proto.TypeHello {
					return
				}
				_ = mc.ctrl.Send(proto.Msg{
					Type:            proto.TypeWelcome,
					Version:         proto.Version,
					Room:            "calm-otter-42",
					Name:            "node-1",
					NodeKey:         env.hostKeyStr,
					SignalStream:    tc.signalStream,
					RotateChallenge: tc.rotateChallenge,
					AuthorizedKeys:  authKeys,
				})
				if tc.replyNoopRotate {
					for {
						msg, rerr := mc.ctrl.Recv()
						if rerr != nil {
							return
						}
						if msg.Type == proto.TypeRotateKey {
							if msg.NewKey != env.hostKeyStr {
								t.Errorf("no-op rotate NewKey = %q, want %q", msg.NewKey, env.hostKeyStr)
							}
							noopRotateSeen.Store(true)
							_ = mc.ctrl.Send(proto.Msg{
								Type:       proto.TypeRotateKeyAck,
								OK:         true,
								IsDevice:   false,
								Restricted: tc.noopAckRestricted,
								NodeName:   "node-1",
							})
							break
						}
					}
				}
				<-ctx.Done()
			})

			connectOnce := func(ctx context.Context, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
				if attempts.Add(1) == 1 {
					return &FatalError{Msg: "this key is not authorized as a node"}
				}
				return relayMock(ctx, cfg, srv, direct, connected, fallback)
			}

			cfg, logBuf := env.runConfig(t, connectOnce)

			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()

			waitForUseHostKey(t, env.dataDir, 5*time.Second)
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run returned %v, want nil\n%s", err, logBuf.String())
			}

			if tc.replyNoopRotate && !noopRotateSeen.Load() {
				t.Fatalf("expected zero-mutation no-op TypeRotateKey probe:\n%s", logBuf.String())
			}
			// No-op rotate during crash recovery must NOT cause a third reconnect attempt.
			if got := attempts.Load(); got != 2 {
				t.Fatalf("connect attempts = %d, want 2 (1 failed legacy + 1 recovered probe)", got)
			}

			gotPrefs, err := prefs.Load(env.dataDir)
			if err != nil {
				t.Fatal(err)
			}
			if !gotPrefs.Node.UseHostKey {
				t.Fatalf("prefs.Node.UseHostKey = false, want true")
			}
			if rawPrefs, rerr := os.ReadFile(prefs.Path(env.dataDir)); rerr != nil {
				t.Fatal(rerr)
			} else if strings.Contains(string(rawPrefs), "no_ssh_identity") || strings.Contains(string(rawPrefs), "has_local_device") {
				t.Fatalf("prefs.json must not persist no_ssh_identity or has_local_device:\n%s", string(rawPrefs))
			}

			incBytes, err := os.ReadFile(env.incPath)
			if err != nil {
				t.Fatal(err)
			}
			if tc.wantNoSSHIdentity {
				if strings.Contains(string(incBytes), "IdentityFile") {
					t.Fatalf("expected routing-only tunn.conf (no IdentityFile), got:\n%s", string(incBytes))
				}
			} else {
				wantID := "IdentityFile " + strings.ReplaceAll(env.hostKeyPath, `\`, "/")
				if !strings.Contains(string(incBytes), wantID) {
					t.Fatalf("expected %q in headless tunn.conf, got:\n%s", wantID, string(incBytes))
				}
			}
		})
	}
}

func TestCrashRecoveryPassphraseProtectedLegacyKey(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses POSIX sh fake ssh in PATH for ssh -G")
	}

	setup := func(t *testing.T) (*hostKeyTestEnv, string) {
		t.Helper()
		t.Setenv("SSH_AUTH_SOCK", "")
		env := newHostKeyTestEnv(t, func(*prefs.Prefs) {})

		encKeyPath := filepath.Join(env.home, ".ssh", "id_ed25519")
		writeEncryptedTestKey(t, encKeyPath, "secret")

		// Shadow `ssh` in PATH so `ssh -G tunn.sh` resolves directly to encKeyPath
		// while cfg.SSH remains default ["ssh"] (so IsDefaultSSH is true).
		binDir := t.TempDir()
		writeFakeSSHScript(t, binDir, "ssh", "#!/bin/sh\necho \"identityfile "+encKeyPath+"\"\n")
		t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
		return env, encKeyPath
	}

	t.Run("probe_succeeds", func(t *testing.T) {
		env, _ := setup(t)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var probeUsedHostKey atomic.Bool
		relayMock := runRelayMock(func(mc relayMockConn) {
			hello, err := mc.ctrl.Recv()
			if err != nil || hello.Type != proto.TypeHello {
				return
			}
			_ = mc.ctrl.Send(proto.Msg{
				Type:         proto.TypeWelcome,
				Version:      proto.Version,
				Room:         "calm-otter-42",
				Name:         "box",
				NodeKey:      env.hostKeyStr,
				SignalStream: true,
			})
			<-ctx.Done()
		})

		cfg, _ := env.runConfig(t, func(ctx context.Context, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
			probeUsedHostKey.Store(useHostKeyActive(cfg))
			return relayMock(ctx, cfg, srv, direct, connected, fallback)
		})

		done := make(chan error, 1)
		go func() { done <- Run(ctx, cfg) }()

		waitForUseHostKey(t, env.dataDir, 5*time.Second)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
		if !probeUsedHostKey.Load() {
			t.Fatal("expected initial probe to activate useHostKeyActive")
		}
		gotPrefs, _ := prefs.Load(env.dataDir)
		if !gotPrefs.Node.UseHostKey {
			t.Fatal("expected prefs.Node.UseHostKey=true after recovery")
		}
	})

	t.Run("probe_fails_returns_original_check_identity_fatal", func(t *testing.T) {
		env, encKeyPath := setup(t)
		var attempts atomic.Int32
		cfg, _ := env.runConfig(t, func(_ context.Context, _ Config, _ *innerServer, _ *listener.Listener, _ *bool, _ bool) error {
			attempts.Add(1)
			return &FatalError{Msg: "this key is not authorized as a node"}
		})
		err := Run(context.Background(), cfg)
		var fatal *FatalError
		if !errors.As(err, &fatal) {
			t.Fatalf("Run err = %v, want *FatalError", err)
		}
		if !strings.Contains(fatal.Msg, "passphrase-protected") || !strings.Contains(fatal.Msg, encKeyPath) {
			t.Fatalf("fatal.Msg = %q, want original PassphraseProtectedError for %q", fatal.Msg, encKeyPath)
		}
		if attempts.Load() != 1 {
			t.Fatalf("attempts = %d, want 1", attempts.Load())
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
				p.Node.UseHostKey = true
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
			cfg.UseHostKey = true

			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg) }()

			// 1. Starts Restricted=true: neither stanza has IdentityFile.
			initial := waitForTunnConf(t, env.incPath, func(s string) bool {
				return strings.Contains(s, "Host *.tunn") && !strings.Contains(s, "IdentityFile")
			})
			r0, t0 := splitTunnConfStanzas(t, initial)
			assertStanzaIdentity(t, "initial Host tunn.sh", r0, env.hostKeyPath, false)
			assertStanzaIdentity(t, "initial Host *.tunn", t0, env.hostKeyPath, false)

			// 2. Admin toggles Restricted -> false: Host tunn.sh stays clean, Host *.tunn pins isolated host_ed25519.
			pushCh <- proto.Msg{
				Type:           proto.TypeKeys,
				AuthorizedKeys: authKeys,
				SelfRestricted: boolPtr(false),
				SelfIsDevice:   boolPtr(devCase.selfIsDevice),
			}
			unrestricted := waitForTunnConf(t, env.incPath, func(s string) bool {
				return strings.Contains(s, "IdentityAgent none")
			})
			r1, t1 := splitTunnConfStanzas(t, unrestricted)
			assertStanzaIdentity(t, "unrestricted Host tunn.sh", r1, env.hostKeyPath, false)
			assertStanzaIdentity(t, "unrestricted Host *.tunn", t1, env.hostKeyPath, true)

			// 3. Admin toggles Restricted -> true: Host *.tunn strips IdentityFile/IdentitiesOnly/IdentityAgent.
			pushCh <- proto.Msg{
				Type:           proto.TypeKeys,
				AuthorizedKeys: authKeys,
				SelfRestricted: boolPtr(true),
				SelfIsDevice:   boolPtr(devCase.selfIsDevice),
			}
			restrictedAgain := waitForTunnConf(t, env.incPath, func(s string) bool {
				return !strings.Contains(s, "IdentityFile")
			})
			r2, t2 := splitTunnConfStanzas(t, restrictedAgain)
			assertStanzaIdentity(t, "re-restricted Host tunn.sh", r2, env.hostKeyPath, false)
			assertStanzaIdentity(t, "re-restricted Host *.tunn", t2, env.hostKeyPath, false)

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
			p.Node.UseHostKey = true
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
		cfg.UseHostKey = true

		done := make(chan error, 1)
		go func() { done <- Run(ctx, cfg) }()

		// 1. Unrestricted headless: both blocks get isolated host_ed25519 on TypeWelcome.
		bothPinned := waitForTunnConf(t, env.incPath, func(s string) bool {
			return strings.Count(s, "IdentityAgent none") == 2
		})
		r0, t0 := splitTunnConfStanzas(t, bothPinned)
		assertStanzaIdentity(t, "headless initial Host tunn.sh", r0, env.hostKeyPath, true)
		assertStanzaIdentity(t, "headless initial Host *.tunn", t0, env.hostKeyPath, true)

		// 2. Toggle Restricted -> true: both blocks strip identity directives.
		pushCh <- proto.Msg{
			Type:           proto.TypeKeys,
			SelfRestricted: boolPtr(true),
			SelfIsDevice:   boolPtr(false),
		}
		stripped := waitForTunnConf(t, env.incPath, func(s string) bool {
			return !strings.Contains(s, "IdentityFile")
		})
		r1, t1 := splitTunnConfStanzas(t, stripped)
		assertStanzaIdentity(t, "headless restricted Host tunn.sh", r1, env.hostKeyPath, false)
		assertStanzaIdentity(t, "headless restricted Host *.tunn", t1, env.hostKeyPath, false)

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

	t.Run("guards_skip_foreground_and_ssh_config_disabled", func(t *testing.T) {
		for _, gc := range []struct {
			name       string
			foreground bool
			sshConfig  bool
		}{
			{"foreground_does_not_touch_tunn_conf", true, true},
			{"ssh_config_disabled_does_not_touch_tunn_conf", false, false},
		} {
			t.Run(gc.name, func(t *testing.T) {
				env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
					p.SSHConfig = gc.sshConfig
					p.Node.UseHostKey = true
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
				cfg.UseHostKey = true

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
	t.Run("missing_tunn_conf_installs_fail_safe_routing_only", func(t *testing.T) {
		env := newHostKeyTestEnv(t, func(p *prefs.Prefs) {
			p.SSHConfig = true
			p.Node.UseHostKey = true
		})
		cfg := Config{
			Server:     "tunn.sh",
			SSH:        []string{"ssh"},
			DataDir:    env.dataDir,
			UseHostKey: true,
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
		assertStanzaIdentity(t, "missing Host *.tunn", targetPart, env.hostKeyPath, false)
		if !strings.Contains(string(incBytes), "ProxyCommand ") || !strings.Contains(string(incBytes), "ServerAliveInterval 0") {
			t.Fatalf("routing-only tunn.conf missing routing directives:\n%s", string(incBytes))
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
					p.Node.UseHostKey = true
				})
				cfg := Config{
					Server:     "tunn.sh",
					SSH:        []string{"ssh"},
					DataDir:    env.dataDir,
					UseHostKey: true,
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
			p.Node.UseHostKey = true
		})
		cfg := Config{
			Server:     "tunn.sh",
			SSH:        []string{"ssh"},
			DataDir:    env.dataDir,
			UseHostKey: true,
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

func TestPreUnifiedPrefsAutoRotateCrashRecoveryAndLiveSync(t *testing.T) {
	const preUnifiedJSON = `{"ssh_config":true,"skill":true,"auto_update":true}` + "\n"
	boolPtr := func(v bool) *bool { return &v }

	writeRawPrefs := func(t *testing.T, dataDir, raw string) {
		t.Helper()
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(prefs.Path(dataDir), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("auto_rotate_succeeds_and_backfills_node_enabled", func(t *testing.T) {
		env := newHostKeyTestEnv(t, nil)
		writeRawPrefs(t, env.dataDir, preUnifiedJSON)
		if _, err := sshconfig.Install(env.cfgPath, "tunn.sh", "", "~/.ssh/id_ed25519", true, ""); err != nil {
			t.Fatal(err)
		}

		_, _, legacyKeyStr := newTestEd25519Key(t)
		const roomID = "calm-otter-42"
		const challenge = "pre-unified-chal-1"

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var rotateVerified atomic.Bool
		reconnectedCh := make(chan struct{}, 1)

		connectOnce := runRelayMock(func(mc relayMockConn) {
			hello, err := mc.ctrl.Recv()
			if err != nil || hello.Type != proto.TypeHello {
				return
			}
			if mc.attempt == 1 {
				_ = mc.ctrl.Send(proto.Msg{
					Type:            proto.TypeWelcome,
					Version:         proto.Version,
					Room:            roomID,
					Name:            "workstation-a",
					NodeKey:         legacyKeyStr,
					RotateChallenge: challenge,
				})
				for {
					m, rerr := mc.ctrl.Recv()
					if rerr != nil {
						return
					}
					if m.Type != proto.TypeRotateKey {
						continue
					}
					rawSig, decErr := base64.StdEncoding.DecodeString(m.Sig)
					var sig ssh.Signature
					unmErr := ssh.Unmarshal(rawSig, &sig)
					transcript := proto.RotateKeyTranscript(roomID, legacyKeyStr, env.hostKeyStr, challenge)
					if decErr == nil && unmErr == nil &&
						m.Challenge == challenge &&
						m.NewKey == env.hostKeyStr &&
						env.hostPub.Verify(transcript, &sig) == nil {
						rotateVerified.Store(true)
						_ = mc.ctrl.Send(proto.Msg{
							Type:       proto.TypeRotateKeyAck,
							OK:         true,
							IsDevice:   false,
							Restricted: false,
							NodeName:   "workstation-a",
						})
					}
					break
				}
				select {
				case <-ctx.Done():
				case <-mc.sess.CloseChan():
				}
				return
			}

			if useHostKeyActive(mc.cfg) {
				_ = mc.ctrl.Send(proto.Msg{
					Type:    proto.TypeWelcome,
					Version: proto.Version,
					Room:    roomID,
					Name:    "workstation-a",
					NodeKey: env.hostKeyStr,
				})
				select {
				case reconnectedCh <- struct{}{}:
				default:
				}
			}
			<-ctx.Done()
		})

		cfg, logBuf := env.runConfig(t, connectOnce)
		cfg.Foreground = false

		done := make(chan error, 1)
		go func() { done <- Run(ctx, cfg) }()

		select {
		case <-reconnectedCh:
		case <-time.After(5 * time.Second):
			t.Fatalf("pre-unified persistent daemon did not complete auto-rotation:\n%s", logBuf.String())
		}
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
		if !rotateVerified.Load() {
			t.Fatal("TypeRotateKey was not verified")
		}
		gotPrefs, err := prefs.Load(env.dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if !gotPrefs.Node.Enabled || !gotPrefs.Node.UseHostKey {
			t.Fatalf("prefs.Node = %+v, want Enabled=true UseHostKey=true", gotPrefs.Node)
		}
		if !gotPrefs.SSHConfig || !gotPrefs.Skill || !gotPrefs.AutoUpdate {
			t.Fatalf("existing prefs clobbered: %+v", gotPrefs)
		}
		incBytes, err := os.ReadFile(env.incPath)
		if err != nil {
			t.Fatalf("read tunn.conf: %v", err)
		}
		relayPart, targetPart := splitTunnConfStanzas(t, string(incBytes))
		assertStanzaIdentity(t, "pre-unified Host tunn.sh", relayPart, env.hostKeyPath, true)
		assertStanzaIdentity(t, "pre-unified Host *.tunn", targetPart, env.hostKeyPath, true)
	})

	t.Run("crash_recovery_succeeds_and_backfills_node_enabled", func(t *testing.T) {
		env := newHostKeyTestEnv(t, nil)
		writeRawPrefs(t, env.dataDir, preUnifiedJSON)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var attempts atomic.Int32
		mockConn := runRelayMock(func(mc relayMockConn) {
			hello, err := mc.ctrl.Recv()
			if err != nil || hello.Type != proto.TypeHello {
				return
			}
			_ = mc.ctrl.Send(proto.Msg{
				Type:         proto.TypeWelcome,
				Version:      proto.Version,
				Room:         "calm-otter-42",
				Name:         "workstation-a",
				SignalStream: true,
			})
			<-ctx.Done()
		})

		cfg, _ := env.runConfig(t, func(ctx context.Context, cfg Config, srv *innerServer, direct *listener.Listener, connected *bool, fallback bool) error {
			if attempts.Add(1) == 1 {
				return &FatalError{Msg: "this key is not authorized as a node"}
			}
			return mockConn(ctx, cfg, srv, direct, connected, fallback)
		})
		cfg.Foreground = false

		done := make(chan error, 1)
		go func() { done <- Run(ctx, cfg) }()

		waitForUseHostKey(t, env.dataDir, 5*time.Second)
		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}

		gotPrefs, err := prefs.Load(env.dataDir)
		if err != nil {
			t.Fatal(err)
		}
		if !gotPrefs.Node.Enabled || !gotPrefs.Node.UseHostKey {
			t.Fatalf("prefs.Node after crash recovery = %+v, want Enabled=true UseHostKey=true", gotPrefs.Node)
		}
	})

	t.Run("live_ssh_config_sync_works_without_node_enabled", func(t *testing.T) {
		t.Setenv("SSH_AUTH_SOCK", "")
		env := newHostKeyTestEnv(t, nil)
		writeRawPrefs(t, env.dataDir, `{"ssh_config":true,"skill":true,"auto_update":true,"node":{"use_host_key":true}}`+"\n")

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
		cfg.UseHostKey = true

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
			return !strings.Contains(s, "IdentityFile")
		})
		r1, t1 := splitTunnConfStanzas(t, stripped)
		assertStanzaIdentity(t, "keys Host tunn.sh", r1, env.hostKeyPath, false)
		assertStanzaIdentity(t, "keys Host *.tunn", t1, env.hostKeyPath, false)

		cancel()
		if err := <-done; err != nil {
			t.Fatalf("Run returned %v, want nil", err)
		}
	})

	t.Run("foreground_never_mutates_pre_unified_prefs_or_rotates", func(t *testing.T) {
		env := newHostKeyTestEnv(t, nil)
		writeRawPrefs(t, env.dataDir, preUnifiedJSON)
		_, _, legacyKeyStr := newTestEd25519Key(t)

		cfg := Config{
			Server:     "tunn.sh",
			SSH:        []string{"ssh"},
			DataDir:    env.dataDir,
			Foreground: true,
			Log:        io.Discard,
		}
		w := proto.Msg{
			Type:            proto.TypeWelcome,
			Room:            "calm-otter-42",
			NodeKey:         legacyKeyStr,
			RotateChallenge: "chal-fg",
		}
		if shouldAutoRotateKey(cfg, w) {
			t.Fatal("shouldAutoRotateKey returned true for Foreground=true")
		}
		if canCrashRecoverHostKey(cfg, true) {
			t.Fatal("canCrashRecoverHostKey returned true for Foreground=true")
		}
		if handleRotateKeyAck(cfg, proto.Msg{Type: proto.TypeRotateKeyAck, OK: true}) {
			t.Fatal("handleRotateKeyAck returned true for Foreground=true")
		}
		completeCrashRecovery(cfg, false, false)

		rawAfter, err := os.ReadFile(prefs.Path(env.dataDir))
		if err != nil {
			t.Fatal(err)
		}
		if string(rawAfter) != preUnifiedJSON {
			t.Fatalf("Foreground=true mutated prefs.json:\ngot:  %q\nwant: %q", string(rawAfter), preUnifiedJSON)
		}
	})
}
