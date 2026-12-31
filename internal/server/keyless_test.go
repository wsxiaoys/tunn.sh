package server

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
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

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/pair"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func keylessClientConfig(user string, onChallenge func() error) *gossh.ClientConfig {
	return &gossh.ClientConfig{
		User: user,
		Auth: []gossh.AuthMethod{
			gossh.KeyboardInteractive(func(_, _ string, questions []string, _ []bool) ([]string, error) {
				if onChallenge != nil {
					if err := onChallenge(); err != nil {
						return nil, err
					}
				}
				return make([]string, len(questions)), nil
			}),
		},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}
}

func dialKeylessSSHAs(t *testing.T, addr, user string) *gossh.Client {
	t.Helper()
	var challenged atomic.Int32
	c, err := gossh.Dial("tcp", addr, keylessClientConfig(user, func() error {
		challenged.Add(1)
		return nil
	}))
	if err != nil {
		t.Fatalf("keyless ssh dial %s@%s: %v", user, addr, err)
	}
	if challenged.Load() != 0 {
		t.Fatalf("expected zero keyboard-interactive prompts, got %d", challenged.Load())
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

func dialKeylessSSH(t *testing.T, addr string) *gossh.Client {
	t.Helper()
	return dialKeylessSSHAs(t, addr, "tunn")
}

func runSSHSubsystem(t *testing.T, c *gossh.Client, name string) (string, string, int) {
	t.Helper()
	ch, reqs, err := c.OpenChannel("session", nil)
	if err != nil {
		t.Fatalf("OpenChannel(session): %v", err)
	}
	defer ch.Close()
	exitCh := make(chan int, 1)
	go func() {
		code := -1
		for req := range reqs {
			if req.Type == "exit-status" && len(req.Payload) >= 4 {
				code = int(binary.BigEndian.Uint32(req.Payload[:4]))
			}
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
		exitCh <- code
	}()
	ok, err := ch.SendRequest("subsystem", true, gossh.Marshal(struct{ Name string }{name}))
	if err != nil || !ok {
		t.Fatalf("SendRequest(subsystem %q) = (%v, %v)", name, ok, err)
	}
	var out, errb bytes.Buffer
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = io.Copy(&out, ch) }()
	go func() { defer wg.Done(); _, _ = io.Copy(&errb, ch.Stderr()) }()
	wg.Wait()
	return out.String(), errb.String(), <-exitCh
}

func TestKeylessAuthPrecedenceShutdownAndSpoofIsolation(t *testing.T) {
	t.Parallel()

	t.Run("precedence_and_metrics", func(t *testing.T) {
		t.Parallel()
		s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
		addr := listenSSHTest(t, s, false).Addr().String()
		devSigner, devKey := mintSigner(t)
		room := mustCreateRoom(t, s, devKey)

		var kbdCalled atomic.Int32
		c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
			User: "tunn",
			Auth: []gossh.AuthMethod{
				gossh.PublicKeys(devSigner),
				gossh.KeyboardInteractive(func(string, string, []string, []bool) ([]string, error) {
					kbdCalled.Add(1)
					return nil, nil
				}),
			},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("dual-auth dial: %v", err)
		}
		defer c.Close()
		if kbdCalled.Load() != 0 {
			t.Fatalf("keyboard-interactive called %d times for keyed client", kbdCalled.Load())
		}
		if out := mustRunSSH(t, c, "info"); !strings.Contains(out, room.ID) {
			t.Fatalf("keyed info missing room %s", room.ID)
		}

		kc := dialKeylessSSH(t, addr)
		if out, stderr, code := runSSH(t, kc, "connect"); code != 0 || !strings.Contains(out, "TUNN_KEYGEN_RETRY") {
			t.Fatalf("keyless connect = (%d, %q, %q)", code, stderr, out)
		}
		if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "auth_failed"}); got != 0 {
			t.Fatalf("auth_failed = %v, want 0 after keyless auth", got)
		}
	})

	t.Run("rejected_during_shutdown", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		s.shutdownCancel()
		if _, err := gossh.Dial("tcp", addr, keylessClientConfig("tunn", nil)); err == nil {
			t.Fatal("keyless auth succeeded during shutdown")
		}
	})

	t.Run("spoofed_pubkey_fallback_isolated", func(t *testing.T) {
		t.Parallel()
		s, addr := startSSHTestServer(t)
		memberSigner, memberKey := mintSigner(t)
		mustCreateRoom(t, s, memberKey)
		wrongSigner, _ := mintSigner(t)
		kbd := gossh.KeyboardInteractive(func(string, string, []string, []bool) ([]string, error) { return nil, nil })

		// 1. Bad signature aborts handshake even with keyboard-interactive fallback.
		if c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
			User:            "tunn",
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(badAuthSigner{pub: memberSigner.PublicKey(), wrongSigner: wrongSigner}), kbd},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		}); err == nil {
			_ = c.Close()
			t.Fatal("spoofed signature dial succeeded")
		}
		if on, last := s.Mesh.SSHSeen(memberKey); on || !last.IsZero() {
			t.Fatalf("after spoof: SSHSeen = (%v, %v)", on, last)
		}

		// 2. PK_OK query probe + decline to sign + keyboard-interactive fallback clears pending key.
		var probeSignCalls atomic.Int32
		c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
			User:            "tunn",
			Auth:            []gossh.AuthMethod{gossh.PublicKeys(badAuthSigner{pub: memberSigner.PublicKey(), decline: true, signCalls: &probeSignCalls}), kbd},
			HostKeyCallback: gossh.InsecureIgnoreHostKey(),
			Timeout:         5 * time.Second,
		})
		if err != nil {
			t.Fatalf("probe-only fallback dial: %v", err)
		}
		defer c.Close()
		if probeSignCalls.Load() == 0 {
			t.Fatal("expected Sign invoked after PK_OK probe")
		}
		if out, stderr, code := runSSH(t, c, "info"); code != 1 || out != "" || !strings.Contains(stderr, "no SSH key was offered") {
			t.Fatalf("probed fallback info = (%d, %q, %q)", code, out, stderr)
		}
		if on, last := s.Mesh.SSHSeen(memberKey); on || !last.IsZero() {
			t.Fatalf("after probed fallback: SSHSeen = (%v, %v)", on, last)
		}
	})
}

func TestKeylessSecurityIsolation(t *testing.T) {
	t.Parallel()
	var upstreamHits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstreamSrv.Close)

	hostPEM, _ := mintHostKeyPEM(t)
	dir := t.TempDir()
	clientBin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755); err != nil {
		t.Fatal(err)
	}
	s := newSSHTestServer(t, Config{
		HostKeyPEM:    hostPEM,
		ClientPath:    clientBin,
		MetricsAddr:   "127.0.0.1:0",
		ExecUpstreams: map[string]ExecUpstreamSpec{"agent": {URL: upstreamSrv.URL}},
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	room := mustCreateRoom(t, s, testKey(t))
	nodeKey := testKey(t)
	nd, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{Name: "box"})
	if err != nil {
		t.Fatal(err)
	}
	connectFakeNode(t, s, nodeKey)
	link := s.Pair.Create(room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	kc := dialKeylessSSH(t, addr)

	// 1. direct-tcpip -> Prohibited + unauthorized metric.
	if ch, err := openDirectTCPIP(kc, nd.Name+".tunn"); err == nil {
		_ = ch.Close()
		t.Fatal("keyless direct-tcpip accepted")
	} else if oce := requireOpenChannelErr(t, err); oce.Reason != gossh.Prohibited {
		t.Fatalf("reason = %v, want Prohibited", oce.Reason)
	}
	if got := gatherMetricValue(t, s, "tunn_relay_stream_rejected_total", map[string]string{"reason": "unauthorized"}); got < 1 {
		t.Fatalf("unauthorized metric = %v, want >= 1", got)
	}

	// 2. Node and SFTP subsystems rejected with exit 1.
	for _, tc := range []struct{ user, sub string }{
		{"tunn", proto.Subsystem}, {"tunn", "sftp"}, {skillsUser, "sftp"},
	} {
		out, errb, code := runSSHSubsystem(t, dialKeylessSSHAs(t, addr, tc.user), tc.sub)
		if code != 1 || out != "" || !strings.Contains(errb, "SSH public key") {
			t.Fatalf("keyless %s@ %s = (%d, %q, %q)", tc.user, tc.sub, code, out, errb)
		}
	}

	// 3. Non-bootstrap commands fail closed with keygen hint (LF without PTY, CRLF with PTY).
	for _, cmd := range []string{"", "info", "room", "node", "device", "invite", "download " + runtime.GOOS + "/" + runtime.GOARCH, "sync", "diag", "push", "boguscmd"} {
		out, stderr, code := runSSH(t, kc, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, "no SSH key was offered") || !strings.Contains(stderr, "ssh-keygen -t ed25519") || strings.Contains(stderr, "\r\n") {
			t.Errorf("keyless %q = (%d, %q, %q)", cmd, code, out, stderr)
		}
	}
	sess, err := kc.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	var ptyOut, ptyErr bytes.Buffer
	sess.Stdout, sess.Stderr = &ptyOut, &ptyErr
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	err = sess.Wait()
	_ = sess.Close()
	var ee *gossh.ExitError
	if !errors.As(err, &ee) || ee.ExitStatus() != 1 || ptyOut.Len() != 0 || !strings.Contains(ptyErr.String(), "\r\n") || !strings.Contains(ptyErr.String(), "no SSH key was offered") {
		t.Fatalf("keyless PTY shell = (%v, %q, %q)", err, ptyOut.String(), ptyErr.String())
	}

	// 4. skills@ and exec upstream users fail closed and never hit upstream.
	for _, user := range []string{skillsUser, "agent"} {
		uc := dialKeylessSSHAs(t, addr, user)
		for _, cmd := range []string{"", "scp -f tunn/SKILL.md", "connect", "install"} {
			if out, stderr, code := runSSH(t, uc, cmd); code != 1 || out != "" || !strings.Contains(stderr, "no SSH key was offered") {
				t.Errorf("keyless %s@ %q = (%d, %q, %q)", user, cmd, code, out, stderr)
			}
		}
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("exec upstream hit %d times from keyless sessions", upstreamHits.Load())
	}

	// 5. Keyless connect --code does not claim s.Pair.
	if out, stderr, code := runSSH(t, kc, "connect --code "+link.Secret); code != 0 || stderr != "" || !strings.Contains(out, "TUNN_KEYGEN_RETRY") {
		t.Fatalf("keyless connect --code = (%d, %q, %q)", code, stderr, out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatalf("keyless connect --code touched s.Pair")
	}
}

func TestKeylessConnectAndInstallScripts(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{Public: "example.com:2222"})
	addr := listenSSHTest(t, s, false).Addr().String()
	kc := dialKeylessSSH(t, addr)

	for _, tc := range []struct{ cmd, wantRemote string }{
		{"connect", "connect"},
		{"connect --code k7qw2-9xm4t", "connect --code K7QW2-9XM4T"},
		{"connect --oidc eyJ.abc.sig --name my-box --foreground --shell tmux new -As main", "connect --foreground --oidc eyJ.abc.sig --name my-box --shell 'tmux new -As main'"},
		{"install", "install"},
		{"install --dial=false", "install --dial=false"},
	} {
		t.Run("posix/"+tc.cmd, func(t *testing.T) {
			out := mustRunSSH(t, kc, tc.cmd)
			assertContainsAll(t, tc.cmd, out,
				"#!/bin/sh", "TUNN_KEYGEN_RETRY", "id_ed25519 id_ecdsa id_rsa id_ed25519_sk id_ecdsa_sk id_dsa",
				`key="$ssh_dir/tunn_ed25519"`, "-o IdentitiesOnly=yes", "-o StrictHostKeyChecking=accept-new",
				`TUNN_SSH="$ssh_cmd -i $key -o IdentitiesOnly=yes"`,
				"-p '2222' 'example.com'", shq(tc.wantRemote),
			)
			if strings.Contains(out, "StrictHostKeyChecking=no") {
				t.Fatalf("%s must never weaken StrictHostKeyChecking to no", tc.cmd)
			}
			assertShSyntax(t, tc.cmd, out)
		})
	}

	for _, tc := range []struct{ cmd, wantRemote string }{
		{"connect --ps1 --code k7qw2-9xm4t --system --name winbox", "connect --ps1 --system --code K7QW2-9XM4T --name winbox"},
		{"connect --ps1 --session --foreground --shell pwsh -NoLogo", "connect --foreground --ps1 --session --shell 'pwsh -NoLogo'"},
		{"install --ps1", "install --ps1"},
		{"connect --ps1 --shell 'echo {'", "connect --ps1 --shell 'echo {'"},
		{"install --dial=false --ps1", "install --dial=false --ps1"},
	} {
		t.Run("ps1/"+tc.cmd, func(t *testing.T) {
			out := mustRunSSH(t, kc, tc.cmd)
			assertContainsAll(t, tc.cmd, out,
				"& {", "$env:TUNN_KEYGEN_RETRY -eq '1'", "$env:TUNN_KEYGEN_RETRY = $prevRetry", "$env:TUNN_SSH = $prevSSH",
				"} finally {\n  $env:TUNN_KEYGEN_RETRY = $prevRetry\n  $env:TUNN_SSH = $prevSSH\n}\n}\n",
				`-q -t ed25519 -N "" -f `, "ProcessStartInfo", "tunn_ed25519", "-o IdentitiesOnly=yes",
				"-o StrictHostKeyChecking=accept-new ",
				"Invoke-Expression $script", psq("-p 2222 example.com "+winArgQuote(tc.wantRemote)),
			)
			if strings.Contains(out, "StrictHostKeyChecking=no") {
				t.Fatalf("%s must never weaken StrictHostKeyChecking to no", tc.cmd)
			}
			assertBalancedPS1ScriptBlock(t, out)
		})
	}

	for _, bad := range []string{
		"connect --unknown", "connect --name BAD_NAME", "connect --name 'a;id'",
		"connect --code K7QW2-9XM4T --oidc eyJ.a.b", "connect --ticket tok", "connect --system --session",
		"connect --shell", "connect --ps1 --unknown", "install --bogus", "install extra",
	} {
		if out, stderr, code := runSSH(t, kc, bad); code != 2 || strings.Contains(out, "TUNN_KEYGEN_RETRY") {
			t.Errorf("invalid %q = (%d, %q, %q), want exit 2 without script", bad, code, out, stderr)
		}
	}
}

func TestKeylessCommandInjectionSafety(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	s := newSSHTestServer(t, Config{Public: "tunn.sh"})
	addr := listenSSHTest(t, s, false).Addr().String()
	kc := dialKeylessSSH(t, addr)

	marker := filepath.Join(t.TempDir(), "pwned")
	for _, tc := range []struct{ name, raw string }{
		{"shell-injection", "connect --shell " + shq(fmt.Sprintf("$(touch %s); `touch %s`; 'foo' \"bar\"", marker, marker))},
		{"oidc-injection", fmt.Sprintf("connect --oidc \"'; touch %s; '\"", marker)},
		{"code-injection", fmt.Sprintf("connect --code \"';touch %s;'\"", marker)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantOpts, err := parseConnectArgs(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			out, _, code := runSSH(t, kc, tc.raw)
			if code != 0 {
				t.Fatalf("keyless %q exit = %d", tc.raw, code)
			}
			assertShSyntax(t, tc.name, out)

			home, binDir := t.TempDir(), t.TempDir()
			capturedArgFile := filepath.Join(t.TempDir(), "captured_remote_cmd")
			_ = os.WriteFile(filepath.Join(binDir, "ssh-keygen"), []byte("#!/bin/sh\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -f ]; then shift; : > \"$1\"; : > \"$1.pub\"; fi; shift; done\n"), 0o755)
			fakeSSH := filepath.Join(binDir, "fake-ssh")
			_ = os.WriteFile(fakeSSH, []byte(fmt.Sprintf("#!/bin/sh\nlast=''\nfor a in \"$@\"; do last=$a; done\nprintf '%%s' \"$last\" > %s\necho 'exit 0'\n", shq(capturedArgFile))), 0o755)

			cmd := exec.Command("sh", "-c", out)
			cmd.Env = []string{"HOME=" + home, "PATH=" + binDir + ":/usr/bin:/bin", "TUNN_SSH=" + fakeSSH}
			if combined, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("script failed: %v\n%s", err, combined)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("command injection executed! marker %s exists", marker)
			}
			rawCaptured, err := os.ReadFile(capturedArgFile)
			if err != nil {
				t.Fatal(err)
			}
			if gotOpts, err := parseConnectArgs(string(rawCaptured)); err != nil || gotOpts != wantOpts {
				t.Fatalf("round-tripped = (%+v, %v), want %+v", gotOpts, err, wantOpts)
			}
		})
	}
}

func TestKeylessScriptBehaviors(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen not in PATH")
	}
	script := keylessBootstrapScript(ParsePublic("example.com:2222"), "connect --code K7QW2-9XM4T")

	t.Run("preserve_existing_default_key", func(t *testing.T) {
		home := t.TempDir()
		sshDir := filepath.Join(home, ".ssh")
		_ = os.MkdirAll(sshDir, 0o700)
		existingKey := filepath.Join(sshDir, "id_ed25519")
		const sentinel = "EXISTING-KEY-DO-NOT-OVERWRITE\n"
		_ = os.WriteFile(existingKey, []byte(sentinel), 0o600)

		tmpDir := t.TempDir()
		sshArgsFile, innerEnvFile := filepath.Join(tmpDir, "ssh_args"), filepath.Join(tmpDir, "inner_env")
		fakeSSH := filepath.Join(tmpDir, "fake-ssh")
		_ = os.WriteFile(fakeSSH, []byte(fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$@\" > %s\ncat <<'INNER'\n#!/bin/sh\nprintf 'RETRY=%%s\\nTUNN_SSH=%%s\\n' \"${TUNN_KEYGEN_RETRY:-}\" \"${TUNN_SSH:-}\" > %s\nINNER\n", shq(sshArgsFile), shq(innerEnvFile))), 0o755)

		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TUNN_SSH=" + fakeSSH}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("script failed: %v\n%s", err, out)
		}
		if got, err := os.ReadFile(existingKey); err != nil || string(got) != sentinel {
			t.Fatalf("existing id_ed25519 modified")
		}
		tunnKey := filepath.Join(sshDir, "tunn_ed25519")
		if fi, err := os.Stat(tunnKey); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("tunn_ed25519 stat = (%v, %v)", fi, err)
		}
		wantArgs := fmt.Sprintf("-i\n%s\n-o\nIdentitiesOnly=yes\n-p\n2222\nexample.com\nconnect --code K7QW2-9XM4T\n", tunnKey)
		if got, _ := os.ReadFile(sshArgsFile); string(got) != wantArgs {
			t.Fatalf("ssh args = %q, want %q", string(got), wantArgs)
		}
		wantEnv := fmt.Sprintf("RETRY=1\nTUNN_SSH=%s -i %s -o IdentitiesOnly=yes\n", fakeSSH, tunnKey)
		if got, _ := os.ReadFile(innerEnvFile); string(got) != wantEnv {
			t.Fatalf("inner env = %q, want %q", string(got), wantEnv)
		}

		// Second run preserves existing tunn_ed25519.
		origTunnKey, _ := os.ReadFile(tunnKey)
		cmd2 := exec.Command("sh", "-c", script)
		cmd2.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TUNN_SSH=" + fakeSSH}
		var stderr2 bytes.Buffer
		cmd2.Stderr = &stderr2
		if err := cmd2.Run(); err != nil {
			t.Fatalf("second run: %v", err)
		}
		if after, _ := os.ReadFile(tunnKey); !bytes.Equal(origTunnKey, after) || !strings.Contains(stderr2.String(), "using existing SSH key") {
			t.Fatalf("second run unexpected: stderr=%q", stderr2.String())
		}
	})

	t.Run("infinite_loop_guard", func(t *testing.T) {
		home := t.TempDir()
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "TUNN_KEYGEN_RETRY=1", "TUNN_SSH=/nonexistent-ssh"}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err == nil || stdout.Len() != 0 ||
			!strings.Contains(stderr.String(), "still did not offer a public key") ||
			!strings.Contains(stderr.String(), "ssh -v -p 2222 example.com") {
			t.Fatalf("loop guard = (%v, out=%q, err=%q)", err, stdout.String(), stderr.String())
		}
		if _, err := os.Stat(filepath.Join(home, ".ssh")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("expected no .ssh created")
		}
	})

	t.Run("missing_ssh_keygen", func(t *testing.T) {
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = []string{"HOME=" + t.TempDir(), "PATH=" + t.TempDir()}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil || !strings.Contains(stderr.String(), "ssh-keygen not found") {
			t.Fatalf("missing keygen = (%v, %q)", err, stderr.String())
		}
	})
}

func TestKeylessRealOpenSSHEndToEnd(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}
	sshBin, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("ssh binary not in PATH")
	}
	if _, err := exec.LookPath("ssh-keygen"); err != nil {
		t.Skip("ssh-keygen binary not in PATH")
	}

	fakeTunnContent := []byte("#!/bin/sh\necho \"FAKE_TUNN_EXEC $*\"\n")
	dir := writeFakeClients(t, map[string][]byte{fmt.Sprintf("tunn-%s-%s", runtime.GOOS, runtime.GOARCH): fakeTunnContent})
	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(fakeTunnContent) }))
	t.Cleanup(dlSrv.Close)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port, _ := net.SplitHostPort(ln.Addr().String())
	s := newSSHTestServer(t, Config{
		RoomsDir: filepath.Join(dir, "rooms"), ClientsDir: dir,
		DownloadBaseURL: dlSrv.URL, Public: net.JoinHostPort(host, port),
	})
	go func() { _ = s.SSH.Serve(ln) }()
	room := mustCreateRoom(t, s, testKey(t))

	runRealKeylessSSH := func(home string, remoteArgs ...string) (string, string, error) {
		args := append([]string{
			"-F", "/dev/null", "-o", "IdentityFile=/dev/null", "-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no", "-o", "UserKnownHostsFile=/dev/null", "-p", port, host,
		}, remoteArgs...)
		cmd := exec.Command(sshBin, args...)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "SSH_AUTH_SOCK="}
		cmd.Stdin = strings.NewReader("")
		var out, errb bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &errb
		err := cmd.Run()
		return out.String(), errb.String(), err
	}
	shEnv := func(home string) []string {
		return []string{
			"HOME=" + home, "PATH=" + os.Getenv("PATH"), "SSH_AUTH_SOCK=",
			"TUNN_SSH=" + sshBin + " -F /dev/null -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null",
		}
	}

	t.Run("real_openssh_keyless_info", func(t *testing.T) {
		out, errb, err := runRealKeylessSSH(t.TempDir(), "info")
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 || out != "" || !strings.Contains(errb, "no SSH key was offered") {
			t.Fatalf("real ssh keyless info = (%v, out=%q, err=%q)", err, out, errb)
		}
	})

	for _, tc := range []struct {
		name, nodeName, wantKeyFile string
		preseedDefaultKey           bool
	}{
		{"fresh_home_connect_code", "fresh-vm", "id_ed25519", false},
		{"existing_key_uses_tunn_ed25519", "existing-vm", "tunn_ed25519", true},
	} {
		t.Run("real_openssh_"+tc.name, func(t *testing.T) {
			link := s.Pair.Create(room.ID, pair.KindNode)
			t.Cleanup(link.Cancel)
			home := t.TempDir()
			sshDir := filepath.Join(home, ".ssh")
			const sentinel = "PRE-EXISTING-PRIVATE-KEY\n"
			if tc.preseedDefaultKey {
				_ = os.MkdirAll(sshDir, 0o700)
				_ = os.WriteFile(filepath.Join(sshDir, "id_ed25519"), []byte(sentinel), 0o600)
			}

			scriptOut, firstErr, err := runRealKeylessSSH(home, "connect", "--code", pair.GroupCode(link.Secret), "--name", tc.nodeName)
			if err != nil || !strings.Contains(scriptOut, "TUNN_KEYGEN_RETRY") {
				t.Fatalf("first keyless ssh = (%v, err=%q, out=%q)", err, firstErr, scriptOut)
			}
			if _, pending := link.Pending(); pending {
				t.Fatal("invite claimed during keyless phase")
			}

			shCmd := exec.Command("sh")
			shCmd.Stdin = strings.NewReader(scriptOut)
			shCmd.Env = shEnv(home)
			var shOut, shErr bytes.Buffer
			shCmd.Stdout, shCmd.Stderr = &shOut, &shErr
			if err := shCmd.Run(); err != nil {
				t.Fatalf("self-healing sh = %v\nstderr:\n%s\nstdout:\n%s", err, shErr.String(), shOut.String())
			}
			if _, pending := link.Pending(); pending || link.Done() {
				t.Fatal("bootstrap phase must forward --code to local tunn connect without prematurely claiming invite")
			}

			if tc.preseedDefaultKey {
				if got, err := os.ReadFile(filepath.Join(sshDir, "id_ed25519")); err != nil || string(got) != sentinel {
					t.Fatal("existing id_ed25519 overwritten")
				}
			}
			keyPath := filepath.Join(sshDir, tc.wantKeyFile)
			if fi, err := os.Stat(keyPath); err != nil || fi.Mode().Perm() != 0o600 {
				t.Fatalf("%s stat = (%v, %v), want 0600", tc.wantKeyFile, fi, err)
			}
			pubBytes, err := os.ReadFile(keyPath + ".pub")
			if err != nil {
				t.Fatal(err)
			}
			if _, _, _, _, err := gossh.ParseAuthorizedKey(pubBytes); err != nil {
				t.Fatalf("generated key parse failed: %v", err)
			}
			wantExec := "FAKE_TUNN_EXEC connect --relay " + net.JoinHostPort(host, port) + " --code " + pair.GroupCode(link.Secret) + " --name " + tc.nodeName
			if !strings.Contains(shOut.String(), wantExec) {
				t.Fatalf("fake tunn exec stdout = %q, want %q", shOut.String(), wantExec)
			}
		})
	}

	t.Run("real_openssh_fresh_home_install_no_dial", func(t *testing.T) {
		freshHome := t.TempDir()
		scriptOut, _, err := runRealKeylessSSH(freshHome, "install", "--dial=false")
		if err != nil {
			t.Fatalf("first keyless ssh install: %v", err)
		}
		shCmd := exec.Command("sh")
		shCmd.Stdin = strings.NewReader(scriptOut)
		shCmd.Env = shEnv(freshHome)
		if combined, err := shCmd.CombinedOutput(); err != nil {
			t.Fatalf("self-healing install sh: %v\n%s", err, combined)
		}
		if _, err := os.Stat(filepath.Join(freshHome, ".ssh", "id_ed25519")); err != nil {
			t.Fatalf("expected id_ed25519 created: %v", err)
		}
		if confBytes, err := os.ReadFile(filepath.Join(freshHome, ".ssh", "config.d", "tunn.conf")); err != nil || !strings.Contains(string(confBytes), "Host *.tunn") {
			t.Fatalf("tunn.conf = (%q, %v)", string(confBytes), err)
		}
	})

	t.Run("real_openssh_fresh_home_accept_new_no_tunn_ssh", func(t *testing.T) {
		freshHome := t.TempDir()
		// Wrap the real ssh binary so ~/.ssh/known_hosts resolves inside freshHome
		// (OpenSSH uses getpwuid instead of $HOME for known_hosts) while keeping
		// TUNN_SSH unset so keylessBootstrapScript takes its default TOFU re-exec path.
		binDir := t.TempDir()
		sshWrap := filepath.Join(binDir, "ssh")
		wrapBody := fmt.Sprintf("#!/bin/sh\nexec %s -F /dev/null -o UserKnownHostsFile=\"$HOME/.ssh/known_hosts\" \"$@\"\n", shq(sshBin))
		if err := os.WriteFile(sshWrap, []byte(wrapBody), 0o755); err != nil {
			t.Fatal(err)
		}
		pathEnv := binDir + string(os.PathListSeparator) + os.Getenv("PATH")

		// Stage 1: initial ssh -o StrictHostKeyChecking=accept-new with no ~/.ssh dir
		// cannot persist known_hosts yet, and receives the keyless bootstrap script.
		stage1 := exec.Command(sshWrap,
			"-o", "IdentityFile=/dev/null", "-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=accept-new", "-p", port, host, "install", "--dial=false",
		)
		stage1.Env = []string{"HOME=" + freshHome, "PATH=" + pathEnv, "SSH_AUTH_SOCK="}
		stage1.Stdin = strings.NewReader("")
		var s1Out, s1Err bytes.Buffer
		stage1.Stdout, stage1.Stderr = &s1Out, &s1Err
		if err := stage1.Run(); err != nil || !strings.Contains(s1Out.String(), "TUNN_KEYGEN_RETRY") {
			t.Fatalf("stage1 accept-new keyless ssh = (%v, err=%q, out=%q)", err, s1Err.String(), s1Out.String())
		}
		if _, err := os.Stat(filepath.Join(freshHome, ".ssh")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected ~/.ssh absent after stage1 (err=%v)", err)
		}

		// Stage 2: keylessBootstrapScript creates ~/.ssh + id_ed25519 and re-execs
		// with -o StrictHostKeyChecking=accept-new (TUNN_SSH unset), persisting
		// known_hosts and completing install --dial=false without prompting.
		shCmd := exec.Command("sh")
		shCmd.Stdin = strings.NewReader(s1Out.String())
		shCmd.Env = []string{"HOME=" + freshHome, "PATH=" + pathEnv, "SSH_AUTH_SOCK="}
		if combined, err := shCmd.CombinedOutput(); err != nil {
			t.Fatalf("self-healing accept-new sh failed: %v\n%s", err, combined)
		}
		if _, err := os.Stat(filepath.Join(freshHome, ".ssh", "id_ed25519")); err != nil {
			t.Fatalf("expected id_ed25519 created: %v", err)
		}
		khBytes, err := os.ReadFile(filepath.Join(freshHome, ".ssh", "known_hosts"))
		if err != nil || len(bytes.TrimSpace(khBytes)) == 0 {
			t.Fatalf("expected known_hosts populated on re-exec: err=%v body=%q", err, string(khBytes))
		}
		if confBytes, err := os.ReadFile(filepath.Join(freshHome, ".ssh", "config.d", "tunn.conf")); err != nil || !strings.Contains(string(confBytes), "Host *.tunn") {
			t.Fatalf("tunn.conf = (%q, %v)", string(confBytes), err)
		}
	})
}

func TestWinArgQuote(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ in, want string }{
		{"", `""`},
		{"tunn.sh", "tunn.sh"},
		{"connect --ps1", `"connect --ps1"`},
		{`connect --shell 'echo "hi"'`, `"connect --shell 'echo \"hi\"'"`},
		{`a\b "c"`, `"a\b \"c\""`},
		{`trail \`, `"trail \\"`},
	} {
		if got := winArgQuote(tc.in); got != tc.want {
			t.Errorf("winArgQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func assertBalancedPS1ScriptBlock(t *testing.T, script string) {
	t.Helper()
	if !strings.HasSuffix(strings.TrimSpace(script), "\n}") {
		t.Fatalf("PS1 script does not end with closing }:\n%s", script)
	}
	depth, opened, inSingle, inComment := 0, false, false, false
	for i := 0; i < len(script); i++ {
		c := script[i]
		if inComment {
			if c == '\n' {
				inComment = false
			}
			continue
		}
		if inSingle {
			if c == '\'' {
				if i+1 < len(script) && script[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch c {
		case '#':
			inComment = true
		case '\'':
			inSingle = true
		case '{':
			depth++
			opened = true
		case '}':
			depth--
			if depth < 0 {
				t.Fatalf("PS1 script has unexpected closing } at byte %d", i)
			}
		}
	}
	if inSingle || !opened || depth != 0 {
		t.Fatalf("PS1 script unbalanced (inSingle=%v opened=%v depth=%d)", inSingle, opened, depth)
	}
}
