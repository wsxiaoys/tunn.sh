package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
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
			gossh.KeyboardInteractive(func(name, instruction string, questions []string, echos []bool) ([]string, error) {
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
	cfg := keylessClientConfig(user, func() error {
		challenged.Add(1)
		return nil
	})
	c, err := gossh.Dial("tcp", addr, cfg)
	if err != nil {
		t.Fatalf("keyless ssh dial %s@%s: %v", user, addr, err)
	}
	if challenged.Load() != 0 {
		t.Fatalf("expected zero keyboard-interactive prompts, got %d challenge(s)", challenged.Load())
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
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

func dialKeylessSSH(t *testing.T, addr string) *gossh.Client {
	t.Helper()
	return dialKeylessSSHAs(t, addr, "tunn")
}

func TestKeylessAuthPrecedenceAndMetrics(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{MetricsAddr: "127.0.0.1:0"})
	addr := listenSSHTest(t, s, false).Addr().String()

	// 1. A client offering both publickey and keyboard-interactive (matching
	// OpenSSH PreferredAuthentications) must authenticate via publickey and
	// never invoke keyboard-interactive.
	devSigner, devKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(devKey)
	if err != nil {
		t.Fatal(err)
	}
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
		t.Fatalf("dual-auth dial failed: %v", err)
	}
	defer c.Close()
	if kbdCalled.Load() != 0 {
		t.Fatalf("keyboard-interactive was called %d times for keyed client", kbdCalled.Load())
	}
	out, stderr, code := runSSH(t, c, "info")
	if code != 0 || !strings.Contains(out, room.ID) {
		t.Fatalf("keyed info = (code=%d, stderr=%q, out=%q), want room %s", code, stderr, out, room.ID)
	}

	// 2. A keyless client succeeds via keyboard-interactive and must NOT
	// increment auth_failed metrics.
	kc := dialKeylessSSH(t, addr)
	out, stderr, code = runSSH(t, kc, "connect")
	if code != 0 || !strings.Contains(out, "TUNN_KEYGEN_RETRY") {
		t.Fatalf("keyless connect = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	if got := gatherMetricValue(t, s, "tunn_ssh_conn_rejected_total", map[string]string{"reason": "auth_failed"}); got != 0 {
		t.Fatalf("tunn_ssh_conn_rejected_total{auth_failed} = %v, want 0 after keyless auth", got)
	}
}

func TestKeylessAuthRejectedDuringShutdown(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	// Cancel shutdownCtx to simulate graceful drain/shutdown.
	s.shutdownCancel()

	_, err := gossh.Dial("tcp", addr, keylessClientConfig("tunn", nil))
	if err == nil {
		t.Fatal("keyless auth succeeded after shutdownCtx canceled; want rejection")
	}
}

// probeOnlySigner advertises pub so the server runs PublicKeyCallback and
// replies PK_OK, then declines to sign so gossh.Client falls through to the
// next AuthMethod (keyboard-interactive) on the same SSH connection.
type probeOnlySigner struct {
	pub       gossh.PublicKey
	signCalls *atomic.Int32
}

func (s probeOnlySigner) PublicKey() gossh.PublicKey { return s.pub }
func (s probeOnlySigner) Sign(io.Reader, []byte) (*gossh.Signature, error) {
	if s.signCalls != nil {
		s.signCalls.Add(1)
	}
	return nil, errors.New("declined to sign")
}

// A client that probes or spoofs an existing room member's publickey and
// falls back to keyboard-interactive must never inherit the probed key or
// record member presence.
func TestKeylessSpoofedPublicKeyFallbackIsolated(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	memberSigner, memberKey := mintSigner(t)
	if _, err := s.Mesh.Store.CreateRoom(memberKey); err != nil {
		t.Fatal(err)
	}
	wrongSigner, _ := mintSigner(t)

	// 1. Invalid signature on a spoofed publickey aborts the handshake even
	// when keyboard-interactive is offered as a fallback.
	if c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User: "tunn",
		Auth: []gossh.AuthMethod{
			gossh.PublicKeys(spoofSigner{
				pub:         memberSigner.PublicKey(),
				wrongSigner: wrongSigner,
			}),
			gossh.KeyboardInteractive(func(string, string, []string, []bool) ([]string, error) {
				return nil, nil
			}),
		},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	}); err == nil {
		_ = c.Close()
		t.Fatal("expected SSH dial with spoofed publickey signature to fail")
	}
	if on, last := s.Mesh.SSHSeen(memberKey); on || !last.IsZero() {
		t.Fatalf("after spoofed signature: SSHSeen(member) = (%v, %v), want (false, zero)", on, last)
	}

	// 2. Publickey query probe (PK_OK from PublicKeyCallback) followed by
	// declining to sign and falling through to keyboard-interactive on the
	// same connection must clear any pending publickey state in permissions.
	var probeSignCalls atomic.Int32
	c, err := gossh.Dial("tcp", addr, &gossh.ClientConfig{
		User: "tunn",
		Auth: []gossh.AuthMethod{
			gossh.PublicKeys(probeOnlySigner{pub: memberSigner.PublicKey(), signCalls: &probeSignCalls}),
			gossh.KeyboardInteractive(func(string, string, []string, []bool) ([]string, error) {
				return nil, nil
			}),
		},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         5 * time.Second,
	})
	if err != nil {
		t.Fatalf("probe-only pubkey + keyboard-interactive dial failed: %v", err)
	}
	defer c.Close()
	if probeSignCalls.Load() == 0 {
		t.Fatal("expected publickey query probe to succeed (PK_OK) and invoke Sign before keyboard-interactive fallback")
	}

	out, stderr, code := runSSH(t, c, "info")
	if code != 1 || out != "" || !strings.Contains(stderr, "no SSH key was offered") {
		t.Fatalf("probed fallback info = (code=%d, out=%q, stderr=%q), want keyless hint (exit 1)", code, out, stderr)
	}
	if on, last := s.Mesh.SSHSeen(memberKey); on || !last.IsZero() {
		t.Fatalf("after probed fallback: SSHSeen(member) = (%v, %v), want (false, zero)", on, last)
	}
}

func TestKeylessSecurityIsolation(t *testing.T) {
	t.Parallel()

	// Configure an exec upstream that fails the test if ever contacted.
	var upstreamHits atomic.Int32
	upstreamSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(upstreamSrv.Close)

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := gossh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	hostKeyPath := filepath.Join(dir, "host_ed25519")
	if err := os.WriteFile(hostKeyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		t.Fatal(err)
	}
	clientBin := filepath.Join(dir, "tunn")
	if err := os.WriteFile(clientBin, []byte("fake-tunn-client"), 0o755); err != nil {
		t.Fatal(err)
	}

	s := newSSHTestServer(t, Config{
		HostKeyPath: hostKeyPath,
		ClientPath:  clientBin,
		MetricsAddr: "127.0.0.1:0",
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"agent": {URL: upstreamSrv.URL},
		},
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	// Seed a real room and node + valid invite code to ensure keyless sessions
	// cannot touch any of them.
	_, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	_, nodeKey := mintSigner(t)
	nd, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{Name: "box"})
	if err != nil {
		t.Fatal(err)
	}
	connectFakeNode(t, s, nodeKey)
	link := s.Pair.Create(room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)

	kc := dialKeylessSSH(t, addr)

	// 1. direct-tcpip must reject with gossh.Prohibited and increment unauthorized metric.
	ch, _, err := kc.OpenChannel("direct-tcpip", gossh.Marshal(forwardData{
		DestAddr:   nd.Name + ".tunn",
		DestPort:   22,
		OriginAddr: "127.0.0.1",
		OriginPort: 12345,
	}))
	if err == nil {
		_ = ch.Close()
		t.Fatal("keyless direct-tcpip unexpectedly accepted")
	}
	var oce *gossh.OpenChannelError
	if !errors.As(err, &oce) || oce.Reason != gossh.Prohibited {
		t.Fatalf("keyless direct-tcpip err = %v (%T), want OpenChannelError{Reason: Prohibited}", err, err)
	}
	if got := gatherMetricValue(t, s, "tunn_relay_stream_rejected_total", map[string]string{"reason": "unauthorized"}); got < 1 {
		t.Fatalf("tunn_relay_stream_rejected_total{unauthorized} = %v, want >= 1", got)
	}

	// 2. node subsystem must reject with stderr error and exit 1.
	{
		out, errb, code := runSSHSubsystem(t, kc, proto.Subsystem)
		if code != 1 || out != "" || !strings.Contains(errb, "SSH public key") {
			t.Fatalf("keyless node subsystem = (code=%d, stdout=%q, stderr=%q), want exit 1 + key error", code, out, errb)
		}
	}

	// 3. sftp subsystem (both default user and skills@) must reject with exit 1.
	for _, user := range []string{"tunn", skillsUser} {
		uc := dialKeylessSSHAs(t, addr, user)
		out, errb, code := runSSHSubsystem(t, uc, "sftp")
		if code != 1 || out != "" || !strings.Contains(errb, "SSH public key") {
			t.Fatalf("keyless sftp (%s) = (code=%d, stdout=%q, stderr=%q), want exit 1 + key error", user, code, out, errb)
		}
	}

	// 4. Non-bootstrap commands (shell without PTY, shell with PTY, info, room,
	// node, device, invite, download, unknown) must write nothing to stdout,
	// print keygen hint to stderr, exit 1, and not create rooms.
	for _, cmd := range []string{
		"",
		"info",
		"room",
		"node",
		"device",
		"invite",
		"download " + runtime.GOOS + "/" + runtime.GOARCH,
		"sync",
		"diag",
		"push",
		"boguscmd",
	} {
		out, stderr, code := runSSH(t, kc, cmd)
		if code != 1 || out != "" || !strings.Contains(stderr, "no SSH key was offered") || !strings.Contains(stderr, "ssh-keygen -t ed25519") {
			t.Errorf("keyless %q = (code=%d, out=%q, stderr=%q)", cmd, code, out, stderr)
		}
		if strings.Contains(stderr, "\r\n") {
			t.Errorf("non-PTY keyless %q used CRLF: %q", cmd, stderr)
		}
	}

	// Shell WITH PTY must use CRLF and still exit 1 with no stdout.
	{
		sess, err := kc.NewSession()
		if err != nil {
			t.Fatal(err)
		}
		if err := sess.RequestPty("xterm-256color", 24, 80, gossh.TerminalModes{}); err != nil {
			t.Fatal(err)
		}
		var out, errb bytes.Buffer
		sess.Stdout, sess.Stderr = &out, &errb
		if err := sess.Shell(); err != nil {
			t.Fatal(err)
		}
		err = sess.Wait()
		_ = sess.Close()
		var ee *gossh.ExitError
		if !errors.As(err, &ee) || ee.ExitStatus() != 1 {
			t.Fatalf("keyless PTY shell err = %v, want exit 1", err)
		}
		if out.Len() != 0 || !strings.Contains(errb.String(), "\r\n") || !strings.Contains(errb.String(), "no SSH key was offered") {
			t.Fatalf("keyless PTY shell stdout=%q stderr=%q", out.String(), errb.String())
		}
	}

	// 5. skills@ and exec upstream users must hit keyless hint (even for connect/install)
	// and never call the upstream HTTP server.
	for _, user := range []string{skillsUser, "agent"} {
		uc := dialKeylessSSHAs(t, addr, user)
		for _, cmd := range []string{"", "scp -f tunn/SKILL.md", "connect", "install"} {
			out, stderr, code := runSSH(t, uc, cmd)
			if code != 1 || out != "" || !strings.Contains(stderr, "no SSH key was offered") {
				t.Errorf("keyless %s@ %q = (code=%d, out=%q, stderr=%q)", user, cmd, code, out, stderr)
			}
		}
	}
	if upstreamHits.Load() != 0 {
		t.Fatalf("exec upstream received %d HTTP requests from keyless sessions, want 0", upstreamHits.Load())
	}

	// 6. Keyless connect --code must NOT claim the invite link in s.Pair.
	out, stderr, code := runSSH(t, kc, "connect --code "+link.Secret)
	if code != 0 || stderr != "" || !strings.Contains(out, "TUNN_KEYGEN_RETRY") {
		t.Fatalf("keyless connect --code = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	if _, pending := link.Pending(); pending || link.Done() {
		t.Fatalf("keyless connect --code touched s.Pair: pending=%v done=%v", pending, link.Done())
	}
}

func TestKeylessConnectAndInstallScripts(t *testing.T) {
	t.Parallel()
	s := newSSHTestServer(t, Config{Public: "example.com:2222"})
	addr := listenSSHTest(t, s, false).Addr().String()
	kc := dialKeylessSSH(t, addr)

	// Valid POSIX connect variants.
	posixCases := []struct {
		cmd        string
		wantRemote string
	}{
		{
			cmd:        "connect",
			wantRemote: "connect",
		},
		{
			cmd:        "connect --code k7qw2-9xm4t",
			wantRemote: "connect --code K7QW2-9XM4T",
		},
		{
			cmd:        "connect --ticket tok.abc_123 --name my-box --foreground --shell tmux new -As main",
			wantRemote: "connect --foreground --ticket tok.abc_123 --name my-box --shell 'tmux new -As main'",
		},
		{
			cmd:        "install",
			wantRemote: "install",
		},
		{
			cmd:        "install --dial=false",
			wantRemote: "install --dial=false",
		},
	}

	for _, tc := range posixCases {
		t.Run("posix/"+tc.cmd, func(t *testing.T) {
			out, stderr, code := runSSH(t, kc, tc.cmd)
			if code != 0 || stderr != "" {
				t.Fatalf("%q = (code=%d, stderr=%q, out=%q)", tc.cmd, code, stderr, out)
			}
			for _, want := range []string{
				"#!/bin/sh",
				"TUNN_KEYGEN_RETRY",
				"id_ed25519 id_ecdsa id_rsa id_ed25519_sk id_ecdsa_sk id_dsa",
				`key="$ssh_dir/tunn_ed25519"`,
				"-o IdentitiesOnly=yes",
				`TUNN_SSH="$ssh_cmd -i $key -o IdentitiesOnly=yes"`,
				"-p '2222' 'example.com'",
				shq(tc.wantRemote),
			} {
				if !strings.Contains(out, want) {
					t.Errorf("%q missing %q in:\n%s", tc.cmd, want, out)
				}
			}
			if runtime.GOOS != "windows" {
				if shOut, err := exec.Command("sh", "-n", "-c", out).CombinedOutput(); err != nil {
					t.Fatalf("sh -n failed for %q: %v\n%s\n%s", tc.cmd, err, shOut, out)
				}
			}
		})
	}

	// Valid PowerShell variants.
	ps1Cases := []struct {
		cmd        string
		wantRemote string
	}{
		{
			cmd:        "connect --ps1 --code k7qw2-9xm4t --system --name winbox",
			wantRemote: "connect --ps1 --system --code K7QW2-9XM4T --name winbox",
		},
		{
			cmd:        "connect --ps1 --session --foreground --shell pwsh -NoLogo",
			wantRemote: "connect --foreground --ps1 --session --shell 'pwsh -NoLogo'",
		},
		{
			cmd:        "install --ps1",
			wantRemote: "install --ps1",
		},
		{
			cmd:        "connect --ps1 --shell 'echo {'",
			wantRemote: "connect --ps1 --shell 'echo {'",
		},
		{
			cmd:        "install --dial=false --ps1",
			wantRemote: "install --dial=false --ps1",
		},
	}
	for _, tc := range ps1Cases {
		t.Run("ps1/"+tc.cmd, func(t *testing.T) {
			out, stderr, code := runSSH(t, kc, tc.cmd)
			if code != 0 || stderr != "" {
				t.Fatalf("%q = (code=%d, stderr=%q, out=%q)", tc.cmd, code, stderr, out)
			}
			for _, want := range []string{
				"& {",
				"$env:TUNN_KEYGEN_RETRY -eq '1'",
				"$env:TUNN_KEYGEN_RETRY = $prevRetry",
				"$env:TUNN_SSH = $prevSSH",
				"finally {",
				"} finally {\n  $env:TUNN_KEYGEN_RETRY = $prevRetry\n  $env:TUNN_SSH = $prevSSH\n}\n}\n",
				`-q -t ed25519 -N "" -f `,
				"ProcessStartInfo",
				"tunn_ed25519",
				"-o IdentitiesOnly=yes",
				"Invoke-Expression $script",
				psq("-p 2222 example.com " + winArgQuote(tc.wantRemote)),
			} {
				if !strings.Contains(out, want) {
					t.Errorf("%q missing %q in:\n%s", tc.cmd, want, out)
				}
			}
			assertBalancedPS1ScriptBlock(t, out)
		})
	}

	// Invalid connect and install flags must return exit 2 and NO self-healing script.
	for _, bad := range []string{
		"connect --unknown",
		"connect --name BAD_NAME",
		"connect --name 'a;id'",
		"connect --code K7QW2-9XM4T --ticket tok",
		"connect --system --session",
		"connect --shell",
		"connect --ps1 --unknown",
		"install --bogus",
		"install extra",
	} {
		t.Run("invalid/"+bad, func(t *testing.T) {
			out, stderr, code := runSSH(t, kc, bad)
			if code != 2 {
				t.Fatalf("%q exit = %d, want 2 (stdout=%q stderr=%q)", bad, code, out, stderr)
			}
			if strings.Contains(out, "TUNN_KEYGEN_RETRY") {
				t.Fatalf("%q emitted keyless bootstrap script on invalid flag:\n%s", bad, out)
			}
		})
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
	nastyCases := []struct {
		name string
		raw  string
	}{
		{
			name: "shell-injection",
			raw:  "connect --shell " + shq(fmt.Sprintf("$(touch %s); `touch %s`; 'foo' \"bar\"", marker, marker)),
		},
		{
			name: "ticket-injection",
			raw:  fmt.Sprintf("connect --ticket \"'; touch %s; '\"", marker),
		},
		{
			name: "code-injection",
			raw:  fmt.Sprintf("connect --code \"';touch %s;'\"", marker),
		},
	}

	for _, tc := range nastyCases {
		t.Run(tc.name, func(t *testing.T) {
			wantOpts, err := parseConnectArgs(tc.raw)
			if err != nil {
				t.Fatalf("parseConnectArgs(%q): %v", tc.raw, err)
			}
			out, _, code := runSSH(t, kc, tc.raw)
			if code != 0 {
				t.Fatalf("keyless %q exit = %d, out=%q", tc.raw, code, out)
			}
			if shOut, err := exec.Command("sh", "-n", "-c", out).CombinedOutput(); err != nil {
				t.Fatalf("sh -n failed: %v\n%s", err, shOut)
			}

			// Execute the generated script with stubbed ssh and ssh-keygen so we
			// capture the exact remote command arg that ssh receives and verify
			// zero command injection occurred.
			home := t.TempDir()
			binDir := t.TempDir()
			capturedArgFile := filepath.Join(t.TempDir(), "captured_remote_cmd")
			fakeKeygen := filepath.Join(binDir, "ssh-keygen")
			if err := os.WriteFile(fakeKeygen, []byte("#!/bin/sh\nwhile [ $# -gt 0 ]; do if [ \"$1\" = -f ]; then shift; : > \"$1\"; : > \"$1.pub\"; fi; shift; done\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			fakeSSH := filepath.Join(binDir, "fake-ssh")
			fakeSSHBody := fmt.Sprintf("#!/bin/sh\nlast=''\nfor a in \"$@\"; do last=$a; done\nprintf '%%s' \"$last\" > %s\necho 'exit 0'\n", shq(capturedArgFile))
			if err := os.WriteFile(fakeSSH, []byte(fakeSSHBody), 0o755); err != nil {
				t.Fatal(err)
			}

			cmd := exec.Command("sh", "-c", out)
			cmd.Env = []string{
				"HOME=" + home,
				"PATH=" + binDir + ":/usr/bin:/bin",
				"TUNN_SSH=" + fakeSSH,
			}
			if combined, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("executing generated script failed: %v\n%s", err, combined)
			}
			if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("command injection executed! marker %s exists (err=%v)", marker, err)
			}
			rawCaptured, err := os.ReadFile(capturedArgFile)
			if err != nil {
				t.Fatalf("read captured arg: %v", err)
			}
			gotOpts, err := parseConnectArgs(string(rawCaptured))
			if err != nil {
				t.Fatalf("re-parsing captured remote cmd %q failed: %v", string(rawCaptured), err)
			}
			if gotOpts != wantOpts {
				t.Fatalf("round-tripped opts = %+v, want %+v (remoteCmd=%q)", gotOpts, wantOpts, string(rawCaptured))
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

	// 1. Pre-existing ~/.ssh/id_ed25519 must NOT be overwritten; ~/.ssh/tunn_ed25519
	// must be generated, passed with -o IdentitiesOnly=yes, and propagated via TUNN_SSH.
	t.Run("preserve_existing_default_key", func(t *testing.T) {
		home := t.TempDir()
		sshDir := filepath.Join(home, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		existingKey := filepath.Join(sshDir, "id_ed25519")
		const sentinel = "EXISTING-KEY-DO-NOT-OVERWRITE\n"
		if err := os.WriteFile(existingKey, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}

		tmpDir := t.TempDir()
		sshArgsFile := filepath.Join(tmpDir, "ssh_args")
		innerEnvFile := filepath.Join(tmpDir, "inner_env")
		fakeSSH := filepath.Join(tmpDir, "fake-ssh")
		fakeSSHBody := fmt.Sprintf(`#!/bin/sh
printf '%%s\n' "$@" > %s
cat <<'INNER'
#!/bin/sh
printf 'RETRY=%%s\nTUNN_SSH=%%s\n' "${TUNN_KEYGEN_RETRY:-}" "${TUNN_SSH:-}" > %s
INNER
`, shq(sshArgsFile), shq(innerEnvFile))
		if err := os.WriteFile(fakeSSH, []byte(fakeSSHBody), 0o755); err != nil {
			t.Fatal(err)
		}

		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{
			"HOME=" + home,
			"PATH=" + os.Getenv("PATH"),
			"TUNN_SSH=" + fakeSSH,
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("script failed: %v\nstderr=%s\nstdout=%s", err, stderr.String(), stdout.String())
		}

		gotExisting, err := os.ReadFile(existingKey)
		if err != nil || string(gotExisting) != sentinel {
			t.Fatalf("existing id_ed25519 modified: err=%v got=%q", err, string(gotExisting))
		}
		tunnKey := filepath.Join(sshDir, "tunn_ed25519")
		fi, err := os.Stat(tunnKey)
		if err != nil {
			t.Fatalf("tunn_ed25519 not created: %v", err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("tunn_ed25519 perm = %04o, want 0600", fi.Mode().Perm())
		}
		sshArgs, err := os.ReadFile(sshArgsFile)
		if err != nil {
			t.Fatal(err)
		}
		wantArgs := fmt.Sprintf("-i\n%s\n-o\nIdentitiesOnly=yes\n-p\n2222\nexample.com\nconnect --code K7QW2-9XM4T\n", tunnKey)
		if string(sshArgs) != wantArgs {
			t.Fatalf("ssh args =\n%q\nwant:\n%q", string(sshArgs), wantArgs)
		}
		innerEnv, err := os.ReadFile(innerEnvFile)
		if err != nil {
			t.Fatal(err)
		}
		wantEnv := fmt.Sprintf("RETRY=1\nTUNN_SSH=%s -i %s -o IdentitiesOnly=yes\n", fakeSSH, tunnKey)
		if string(innerEnv) != wantEnv {
			t.Fatalf("inner env =\n%q\nwant:\n%q", string(innerEnv), wantEnv)
		}

		// Re-running when tunn_ed25519 already exists must NOT overwrite it either.
		origTunnKey, err := os.ReadFile(tunnKey)
		if err != nil {
			t.Fatal(err)
		}
		cmd2 := exec.Command("sh", "-c", script)
		cmd2.Env = []string{
			"HOME=" + home,
			"PATH=" + os.Getenv("PATH"),
			"TUNN_SSH=" + fakeSSH,
		}
		var stderr2 bytes.Buffer
		cmd2.Stderr = &stderr2
		if err := cmd2.Run(); err != nil {
			t.Fatalf("second run failed: %v\nstderr=%s", err, stderr2.String())
		}
		afterTunnKey, err := os.ReadFile(tunnKey)
		if err != nil || !bytes.Equal(origTunnKey, afterTunnKey) {
			t.Fatalf("existing tunn_ed25519 was overwritten")
		}
		if !strings.Contains(stderr2.String(), "using existing SSH key") {
			t.Fatalf("second run stderr = %q, want 'using existing SSH key'", stderr2.String())
		}
	})

	// 2. TUNN_KEYGEN_RETRY=1 must abort immediately without creating keys or running ssh.
	t.Run("infinite_loop_guard", func(t *testing.T) {
		home := t.TempDir()
		cmd := exec.Command("sh", "-c", script)
		cmd.Env = []string{
			"HOME=" + home,
			"PATH=" + os.Getenv("PATH"),
			"TUNN_KEYGEN_RETRY=1",
			"TUNN_SSH=/nonexistent-ssh",
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		if err == nil {
			t.Fatalf("expected non-zero exit with TUNN_KEYGEN_RETRY=1, got 0")
		}
		if stdout.Len() != 0 {
			t.Fatalf("expected empty stdout, got %q", stdout.String())
		}
		if !strings.Contains(stderr.String(), "still did not offer a public key") || !strings.Contains(stderr.String(), "ssh -v -p 2222 example.com") {
			t.Fatalf("unexpected stderr: %q", stderr.String())
		}
		if _, statErr := os.Stat(filepath.Join(home, ".ssh")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("expected no .ssh created when TUNN_KEYGEN_RETRY=1")
		}
	})

	// 3. Missing ssh-keygen must fail cleanly with actionable guidance.
	t.Run("missing_ssh_keygen", func(t *testing.T) {
		home := t.TempDir()
		emptyBin := t.TempDir()
		cmd := exec.Command("/bin/sh", "-c", script)
		cmd.Env = []string{
			"HOME=" + home,
			"PATH=" + emptyBin,
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err == nil {
			t.Fatal("expected failure when ssh-keygen is missing")
		}
		if !strings.Contains(stderr.String(), "ssh-keygen not found") {
			t.Fatalf("stderr = %q, want 'ssh-keygen not found'", stderr.String())
		}
	})
}

func TestInviteWaitStderrFeedback(t *testing.T) {
	t.Parallel()
	h := newConnectHarness(t)

	// 1. Invalid code must NOT emit "waiting for approval".
	unknownSigner, _ := mintSigner(t)
	c := dialSSH(t, h.addr, unknownSigner)
	out, stderr, code := runSSH(t, c, "connect --code 00000-00000")
	if code != 0 || !strings.Contains(out, "invalid, expired or already used") {
		t.Fatalf("invalid invite = (code=%d, stderr=%q, out=%q)", code, stderr, out)
	}
	if strings.Contains(stderr, "waiting for approval") {
		t.Fatalf("invalid invite unexpectedly emitted waiting line: %q", stderr)
	}

	// 2. Valid invite emits "tunn.sh: waiting for approval in room <room> (key <fp>)..."
	// to stderr while keeping stdout purely the bootstrap script.
	link := h.s.Pair.Create(h.room.ID, pair.KindNode)
	t.Cleanup(link.Cancel)
	nodeSigner, _ := mintSigner(t)
	nc := dialSSH(t, h.addr, nodeSigner)
	type resT struct {
		out, stderr string
		code        int
	}
	done := make(chan resT, 1)
	go func() {
		o, e, cd := runSSH(t, nc, "connect --code "+pair.GroupCode(link.Secret))
		done <- resT{o, e, cd}
	}()

	_ = waitPendingClaim(t, link, "invite claim did not become pending")
	if err := link.Approve(func(cl pair.Claim) (string, error) {
		nd, err := h.s.Mesh.EnrollNode(h.room.ID, cl.Key, store.EnrollNodeOptions{})
		if err != nil {
			return "", err
		}
		return nd.Name, nil
	}); err != nil {
		t.Fatalf("Approve: %v", err)
	}

	res := <-done
	wantLine := fmt.Sprintf("tunn.sh: waiting for approval in room %s (key %s)...\n", h.room.ID, gossh.FingerprintSHA256(nodeSigner.PublicKey()))
	if res.code != 0 || res.stderr != wantLine {
		t.Fatalf("valid invite = (code=%d, stderr=%q), want stderr=%q", res.code, res.stderr, wantLine)
	}
	if !strings.HasPrefix(res.out, "#!/bin/sh\n") {
		t.Fatalf("stdout polluted: %q", res.out)
	}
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

	// Create a fake tunn executable script so the full bootstrapper can run to
	// completion and print a sentinel line.
	dir := t.TempDir()
	fakeTunnContent := []byte("#!/bin/sh\necho \"FAKE_TUNN_EXEC $*\"\n")
	fakeTunnPath := filepath.Join(dir, fmt.Sprintf("tunn-%s-%s", runtime.GOOS, runtime.GOARCH))
	if err := os.WriteFile(fakeTunnPath, fakeTunnContent, 0o755); err != nil {
		t.Fatal(err)
	}

	// Serve the fake binary over local HTTPS/HTTP (DownloadBaseURL) for the
	// fresh-HOME test so download works even when HOME != pw_dir.
	dlSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(fakeTunnContent)
	}))
	t.Cleanup(dlSrv.Close)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	host, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}

	s := newSSHTestServer(t, Config{
		HostKeyPath:     filepath.Join(dir, "host_ed25519"),
		RoomsDir:        filepath.Join(dir, "rooms"),
		ClientsDir:      dir,
		DownloadBaseURL: dlSrv.URL,
		Public:          net.JoinHostPort(host, port),
	})
	go func() { _ = s.SSH.Serve(ln) }()

	_, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}

	// Subtest 1: Real OpenSSH keyless `info` fails with exit 1, empty stdout, and keygen hint.
	t.Run("real_openssh_keyless_info", func(t *testing.T) {
		cmd := exec.Command(sshBin,
			"-F", "/dev/null",
			"-o", "IdentityFile=/dev/null",
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-p", port,
			host,
			"info",
		)
		cmd.Env = []string{
			"HOME=" + t.TempDir(),
			"PATH=" + os.Getenv("PATH"),
			"SSH_AUTH_SOCK=",
		}
		cmd.Stdin = strings.NewReader("")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 {
			t.Fatalf("real ssh keyless info err = %v, stdout=%q stderr=%q", err, stdout.String(), stderr.String())
		}
		if stdout.Len() != 0 || !strings.Contains(stderr.String(), "no SSH key was offered") {
			t.Fatalf("real ssh keyless info stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
	})

	// Subtest 2: Real OpenSSH keyless `connect --code` -> pipe to `sh` in a fresh
	// $HOME -> auto-generates $HOME/.ssh/id_ed25519 (0600) -> re-execs via
	// publickey -> prints waiting-for-approval stderr -> approves -> runs tunn!
	t.Run("real_openssh_fresh_home_connect_code", func(t *testing.T) {
		link := s.Pair.Create(room.ID, pair.KindNode)
		t.Cleanup(link.Cancel)

		freshHome := t.TempDir()

		// Step 1: Real OpenSSH connects with zero keys and fetches keyless script.
		firstSSH := exec.Command(sshBin,
			"-F", "/dev/null",
			"-o", "IdentityFile=/dev/null",
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-p", port,
			host,
			"connect", "--code", pair.GroupCode(link.Secret), "--name", "fresh-vm",
		)
		firstSSH.Env = []string{
			"HOME=" + freshHome,
			"PATH=" + os.Getenv("PATH"),
			"SSH_AUTH_SOCK=",
		}
		firstSSH.Stdin = strings.NewReader("")
		var scriptOut, firstErr bytes.Buffer
		firstSSH.Stdout, firstSSH.Stderr = &scriptOut, &firstErr
		if err := firstSSH.Run(); err != nil {
			t.Fatalf("real keyless ssh connect failed: %v\nstderr=%s\nstdout=%s", err, firstErr.String(), scriptOut.String())
		}
		if !strings.Contains(scriptOut.String(), "TUNN_KEYGEN_RETRY") {
			t.Fatalf("expected keyless self-healing script, got:\n%s", scriptOut.String())
		}
		if _, pending := link.Pending(); pending {
			t.Fatal("invite link was claimed during keyless phase")
		}

		// Step 2: Execute the returned script with `sh` while approving the invite.
		shCmd := exec.Command("sh")
		shCmd.Stdin = bytes.NewReader(scriptOut.Bytes())
		shCmd.Env = []string{
			"HOME=" + freshHome,
			"PATH=" + os.Getenv("PATH"),
			"SSH_AUTH_SOCK=",
			"TUNN_SSH=" + sshBin + " -F /dev/null -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null",
		}
		var shOut, shErr bytes.Buffer
		shCmd.Stdout, shCmd.Stderr = &shOut, &shErr
		if err := shCmd.Start(); err != nil {
			t.Fatalf("start sh: %v", err)
		}

		claim := waitPendingClaim(t, link, "re-exec ssh did not register pending invite claim")
		if claim.Label != "fresh-vm" {
			t.Fatalf("claim.Label = %q, want fresh-vm", claim.Label)
		}
		if err := link.Approve(func(cl pair.Claim) (string, error) {
			nd, err := s.Mesh.EnrollNode(room.ID, cl.Key, store.EnrollNodeOptions{Name: cl.Label})
			if err != nil {
				return "", err
			}
			return nd.Name, nil
		}); err != nil {
			t.Fatalf("Approve: %v", err)
		}

		if err := shCmd.Wait(); err != nil {
			t.Fatalf("self-healing sh failed: %v\nstderr:\n%s\nstdout:\n%s", err, shErr.String(), shOut.String())
		}

		// Verify ~/.ssh/id_ed25519 was generated with mode 0600 and matches the enrolled key.
		keyPath := filepath.Join(freshHome, ".ssh", "id_ed25519")
		fi, err := os.Stat(keyPath)
		if err != nil {
			t.Fatalf("stat %s: %v", keyPath, err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Fatalf("id_ed25519 perm = %04o, want 0600", fi.Mode().Perm())
		}
		pubBytes, err := os.ReadFile(keyPath + ".pub")
		if err != nil {
			t.Fatalf("read pubkey: %v", err)
		}
		pk, _, _, _, err := gossh.ParseAuthorizedKey(pubBytes)
		if err != nil {
			t.Fatalf("parse pubkey: %v", err)
		}
		if store.KeyString(pk) != claim.Key {
			t.Fatalf("enrolled key %q != generated id_ed25519.pub %q", claim.Key, store.KeyString(pk))
		}
		if !strings.Contains(shErr.String(), "tunn.sh: waiting for approval in room "+room.ID) {
			t.Fatalf("expected waiting-for-approval line in stderr, got:\n%s", shErr.String())
		}
		if !strings.Contains(shOut.String(), "FAKE_TUNN_EXEC connect --relay "+net.JoinHostPort(host, port)) {
			t.Fatalf("expected fake tunn execution in stdout, got:\n%s", shOut.String())
		}
	})

	// Subtest 3: Real OpenSSH when an existing ~/.ssh/id_ed25519 exists (not
	// offered) -> preserves id_ed25519, generates ~/.ssh/tunn_ed25519, and
	// completes publickey enrollment via tunn_ed25519.
	t.Run("real_openssh_existing_key_uses_tunn_ed25519", func(t *testing.T) {
		link := s.Pair.Create(room.ID, pair.KindNode)
		t.Cleanup(link.Cancel)

		home := t.TempDir()
		sshDir := filepath.Join(home, ".ssh")
		if err := os.MkdirAll(sshDir, 0o700); err != nil {
			t.Fatal(err)
		}
		existingKey := filepath.Join(sshDir, "id_ed25519")
		const sentinel = "PRE-EXISTING-PRIVATE-KEY\n"
		if err := os.WriteFile(existingKey, []byte(sentinel), 0o600); err != nil {
			t.Fatal(err)
		}

		firstSSH := exec.Command(sshBin,
			"-F", "/dev/null",
			"-o", "IdentityFile=/dev/null",
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-p", port,
			host,
			"connect", "--code", pair.GroupCode(link.Secret), "--name", "existing-vm",
		)
		firstSSH.Env = []string{
			"HOME=" + home,
			"PATH=" + os.Getenv("PATH"),
			"SSH_AUTH_SOCK=",
		}
		firstSSH.Stdin = strings.NewReader("")
		scriptOut, err := firstSSH.Output()
		if err != nil {
			t.Fatalf("first keyless ssh failed: %v", err)
		}

		shCmd := exec.Command("sh")
		shCmd.Stdin = bytes.NewReader(scriptOut)
		shCmd.Env = []string{
			"HOME=" + home,
			"PATH=" + os.Getenv("PATH"),
			"SSH_AUTH_SOCK=",
			"TUNN_SSH=" + sshBin + " -F /dev/null -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null",
		}
		var shOut, shErr bytes.Buffer
		shCmd.Stdout, shCmd.Stderr = &shOut, &shErr
		if err := shCmd.Start(); err != nil {
			t.Fatalf("start sh: %v", err)
		}

		claim := waitPendingClaim(t, link, "re-exec ssh with tunn_ed25519 did not register pending claim")
		if err := link.Approve(func(cl pair.Claim) (string, error) {
			nd, err := s.Mesh.EnrollNode(room.ID, cl.Key, store.EnrollNodeOptions{Name: cl.Label})
			if err != nil {
				return "", err
			}
			return nd.Name, nil
		}); err != nil {
			t.Fatalf("Approve: %v", err)
		}
		if err := shCmd.Wait(); err != nil {
			t.Fatalf("self-healing sh failed: %v\nstderr:\n%s\nstdout:\n%s", err, shErr.String(), shOut.String())
		}

		// Verify existing id_ed25519 untouched and tunn_ed25519 was used for enrollment.
		gotExisting, err := os.ReadFile(existingKey)
		if err != nil || string(gotExisting) != sentinel {
			t.Fatalf("existing id_ed25519 was overwritten: err=%v got=%q", err, string(gotExisting))
		}
		tunnPub, err := os.ReadFile(filepath.Join(sshDir, "tunn_ed25519.pub"))
		if err != nil {
			t.Fatalf("read tunn_ed25519.pub: %v", err)
		}
		pk, _, _, _, err := gossh.ParseAuthorizedKey(tunnPub)
		if err != nil {
			t.Fatalf("parse tunn_ed25519.pub: %v", err)
		}
		if store.KeyString(pk) != claim.Key {
			t.Fatalf("enrolled key %q != tunn_ed25519.pub %q", claim.Key, store.KeyString(pk))
		}
		if !strings.Contains(shOut.String(), "FAKE_TUNN_EXEC connect --relay "+net.JoinHostPort(host, port)) {
			t.Fatalf("expected fake tunn execution, got:\n%s", shOut.String())
		}
	})

	// Subtest 4: Real OpenSSH keyless `install --dial=false` -> generates
	// ~/.ssh/id_ed25519 and installs ~/.ssh/config + ~/.ssh/config.d/tunn.conf.
	t.Run("real_openssh_fresh_home_install_no_dial", func(t *testing.T) {
		freshHome := t.TempDir()
		firstSSH := exec.Command(sshBin,
			"-F", "/dev/null",
			"-o", "IdentityFile=/dev/null",
			"-o", "IdentitiesOnly=yes",
			"-o", "StrictHostKeyChecking=no",
			"-o", "UserKnownHostsFile=/dev/null",
			"-p", port,
			host,
			"install", "--dial=false",
		)
		firstSSH.Env = []string{
			"HOME=" + freshHome,
			"PATH=" + os.Getenv("PATH"),
			"SSH_AUTH_SOCK=",
		}
		firstSSH.Stdin = strings.NewReader("")
		scriptOut, err := firstSSH.Output()
		if err != nil {
			t.Fatalf("first keyless ssh install failed: %v", err)
		}

		shCmd := exec.Command("sh")
		shCmd.Stdin = bytes.NewReader(scriptOut)
		shCmd.Env = []string{
			"HOME=" + freshHome,
			"PATH=" + os.Getenv("PATH"),
			"SSH_AUTH_SOCK=",
			"TUNN_SSH=" + sshBin + " -F /dev/null -o StrictHostKeyChecking=no -o UserKnownHostsFile=/dev/null",
		}
		if combined, err := shCmd.CombinedOutput(); err != nil {
			t.Fatalf("self-healing install sh failed: %v\n%s", err, combined)
		}
		if _, err := os.Stat(filepath.Join(freshHome, ".ssh", "id_ed25519")); err != nil {
			t.Fatalf("expected id_ed25519 created: %v", err)
		}
		confBytes, err := os.ReadFile(filepath.Join(freshHome, ".ssh", "config.d", "tunn.conf"))
		if err != nil {
			t.Fatalf("expected tunn.conf written: %v", err)
		}
		if !strings.Contains(string(confBytes), "Host *.tunn") {
			t.Fatalf("tunn.conf missing Host *.tunn:\n%s", string(confBytes))
		}
	})
}

func TestWinArgQuote(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in   string
		want string
	}{
		{"", `""`},
		{"tunn.sh", "tunn.sh"},
		{"connect --ps1", `"connect --ps1"`},
		{`connect --shell 'echo "hi"'`, `"connect --shell 'echo \"hi\"'"`},
		{`a\b "c"`, `"a\b \"c\""`},
		{`trail \`, `"trail \\"`},
	}
	for _, tc := range cases {
		if got := winArgQuote(tc.in); got != tc.want {
			t.Errorf("winArgQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

// assertBalancedPS1ScriptBlock checks that a generated PowerShell `& { ... }`
// script opens with `& {`, ends with a closing `}` on its final non-empty line,
// and has balanced `{` / `}` braces outside comments and single-quoted strings.
func assertBalancedPS1ScriptBlock(t *testing.T, script string) {
	t.Helper()
	trimmed := strings.TrimSpace(script)
	if !strings.HasSuffix(trimmed, "\n}") {
		t.Fatalf("PS1 script does not end with closing `}` for outer `& {`:\n%s", script)
	}
	depth := 0
	opened := false
	inSingle := false
	inComment := false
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
					i++ // escaped single quote in PowerShell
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
				t.Fatalf("PS1 script has unexpected closing `}` at byte %d:\n%s", i, script)
			}
		}
	}
	if inSingle {
		t.Fatalf("PS1 script has unterminated single-quoted string:\n%s", script)
	}
	if !opened || depth != 0 {
		t.Fatalf("PS1 script has unbalanced braces (opened=%v, final depth=%d):\n%s", opened, depth, script)
	}
}
