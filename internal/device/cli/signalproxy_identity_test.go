package cli

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/x/link"
)

// The warm signal proxy is an *authenticated* upstream stream: it is a detached
// `ssh <relay> signal` child started with one client's ssh config and key, and
// every op any client funnels onto it is performed as that client's identity —
// its resolve, its punch, its node visibility. So the socket (and its spawn
// lock) must be keyed on the tuple that actually determines that principal, not
// on the relay string alone.

func setIdentity(t *testing.T, home, sshCmd string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("TUNN_SSH", sshCmd)
	t.Setenv("SSH_AUTH_SOCK", "")
}

// TestSignalKeyKeysOnIdentity pins the pure keying rule: the key is stable for
// one identity and differs across identities (HOME, ssh prefix, agent) and across
// relays, while USERPROFILE falls back when HOME is unset (Windows PowerShell).
func TestSignalKeyKeysOnIdentity(t *testing.T) {
	shortRuntimeDir(t)
	setIdentity(t, "/tmp/identA", "ssh")
	t.Setenv("USERPROFILE", "")

	var sc signalClient
	base := sc.key("tunn.sh")

	for _, tc := range []struct {
		name        string
		relay       string
		home        string
		userProfile string
		sshCmd      string
		agent       string
		wantSame    bool
	}{
		{"same_identity_stable", "tunn.sh", "/tmp/identA", "", "ssh", "", true},
		{"other_relay", "other-relay", "/tmp/identA", "", "ssh", "", false},
		{"different_home", "tunn.sh", "/tmp/identB", "", "ssh", "", false},
		{"userprofile_fallback", "tunn.sh", "", "/tmp/identA", "ssh", "", true},
		{"different_key_flag", "tunn.sh", "/tmp/identA", "", "ssh -i /tmp/identB/key", "", false},
		{"different_agent", "tunn.sh", "/tmp/identA", "", "ssh", "/tmp/identB/agent.sock", false},
	} {
		t.Setenv("HOME", tc.home)
		t.Setenv("USERPROFILE", tc.userProfile)
		t.Setenv("TUNN_SSH", tc.sshCmd)
		t.Setenv("SSH_AUTH_SOCK", tc.agent)
		got := sc.key(tc.relay)
		if tc.wantSame && got != base {
			t.Fatalf("%s: key = %q, want %q", tc.name, got, base)
		}
		if !tc.wantSame && got == base {
			t.Fatalf("%s: key unexpectedly matched base %q", tc.name, base)
		}
	}
}

// signalFakeProxy is a fake `tunn _signal` upstream that grants or denies
// resolves per identity and counts spawned proxies.
type signalFakeProxy struct {
	mu     sync.Mutex
	spawns int
	socks  []string
	lns    []net.Listener
}

func (f *signalFakeProxy) client(t *testing.T, rtDir, home, sshCmd string, allow func(home string) bool) signalClient {
	t.Helper()
	t.Cleanup(func() {
		f.mu.Lock()
		for _, ln := range f.lns {
			_ = ln.Close()
		}
		f.lns = nil
		f.mu.Unlock()
	})
	return signalClient{
		runtimeDir: rtDir,
		sshCmd:     strings.Fields(sshCmd),
		home:       home,
		hasHome:    true,
		hasAgent:   true,
		spawnFn: func(relay, sock string) error {
			granted := allow(home)
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return err
			}
			f.mu.Lock()
			f.spawns++
			f.socks = append(f.socks, sock)
			f.lns = append(f.lns, ln)
			f.mu.Unlock()
			upLocal, upRemote := net.Pipe()
			t.Cleanup(func() { _ = upRemote.Close() })
			go serveSignalMux(context.Background(), ln, upLocal, time.Minute, nil)
			go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
				resp := proto.SignalResp{ID: r.ID, OK: true, Payload: []byte(`{"name":"gpu","candidates":[],"host_key":"ssh-ed25519 AAA"}`)}
				if !granted {
					resp = proto.SignalResp{ID: r.ID, Error: link.ErrDenied, Code: link.ErrCodeDenied}
				}
				write(resp)
			})
			return nil
		},
	}
}

func (f *signalFakeProxy) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spawns
}

// TestSignalProxyPerIdentity proves two identities pointed at one relay get two
// authenticated streams so an unauthorized identity B is denied instead of
// inheriting A's grant.
func TestSignalProxyPerIdentity(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigrt")

	const homeA, homeB = "/tmp/identA", "/tmp/identB"
	fake := &signalFakeProxy{}
	allow := func(home string) bool { return home == homeA }
	sigA := fake.client(t, rtDir, homeA, "ssh -i /tmp/identA/key", allow)
	sigB := fake.client(t, rtDir, homeB, "ssh -i /tmp/identB/key", allow)

	const relay = "tunn.sh"
	if resp, err := sigA.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil); err != nil || !resp.OK {
		t.Fatalf("identity A resolve: %+v, err=%v; want granted", resp, err)
	}

	resp, err := sigB.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
	if err != nil {
		t.Fatalf("identity B resolve: %v", err)
	}
	if resp.OK {
		t.Fatalf("identity B obtained a grant it is not entitled to: %+v", resp)
	}
	if resp.Error != link.ErrDenied || resp.Code != link.ErrCodeDenied {
		t.Fatalf("identity B resolve error = %q (code %q), want %q (%q)", resp.Error, resp.Code, link.ErrDenied, link.ErrCodeDenied)
	}
	if n := fake.count(); n != 2 {
		t.Fatalf("spawned %d signal proxies for two identities, want 2 (they shared one authenticated stream)", n)
	}
}

// TestSignalProxyReuseSameIdentity guards warm reuse for a single identity.
func TestSignalProxyReuseSameIdentity(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigrt")

	fake := &signalFakeProxy{}
	sig := fake.client(t, rtDir, "/tmp/identA", "ssh -i /tmp/identA/key", func(string) bool { return true })

	for i := 0; i < 3; i++ {
		resp, err := sig.request(context.Background(), "tunn.sh", proto.SignalOpResolve, "gpu", nil)
		if err != nil || !resp.OK {
			t.Fatalf("resolve %d: %+v, err=%v", i, resp, err)
		}
	}
	if n := fake.count(); n != 1 {
		t.Fatalf("spawned %d proxies for one identity, want 1 (warm reuse regressed)", n)
	}
}

// TestSignalKeyNormalizesWinDefaultAgentSock pins that on Windows, an empty
// SSH_AUTH_SOCK and Win32-OpenSSH's default named pipe (any case) hash to the
// same signalKey, while non-default pipes remain distinct and Unix leaves
// SSH_AUTH_SOCK untouched.
func TestSignalKeyNormalizesWinDefaultAgentSock(t *testing.T) {
	t.Parallel()
	keyFor := func(goos, agent string) string {
		return signalClient{
			sshCmd:    []string{"ssh"},
			home:      `C:\Users\alice`,
			hasHome:   true,
			agentSock: agent,
			hasAgent:  true,
			goos:      goos,
		}.key("tunn.sh")
	}

	for _, tc := range []struct {
		name     string
		goos     string
		agent    string
		wantSame bool
	}{
		{"win_default_pipe", "windows", `\\.\pipe\openssh-ssh-agent`, true},
		{"win_upper_default_pipe", "windows", `\\.\PIPE\OPENSSH-SSH-AGENT`, true},
		{"win_non_default_pipe", "windows", `\\.\pipe\1password`, false},
		{"unix_leaves_pipe_untouched", "linux", `\\.\pipe\openssh-ssh-agent`, false},
	} {
		base := keyFor(tc.goos, "")
		got := keyFor(tc.goos, tc.agent)
		if tc.wantSame && got != base {
			t.Fatalf("%s: key = %q, want %q", tc.name, got, base)
		}
		if !tc.wantSame && got == base {
			t.Fatalf("%s: key unexpectedly matched empty key %q", tc.name, base)
		}
	}
}

// TestTransportAndProxyPropagateSSH pins that NewTransport propagates cfg.SSH
// to its embedded signalClient and SignalProxyConfig derives its socket/lock
// paths from cfg.SSH rather than ambient TUNN_SSH, while empty cfg.SSH still
// falls back to TUNN_SSH.
func TestTransportAndProxyPropagateSSH(t *testing.T) {
	shortRuntimeDir(t)
	setIdentity(t, "/tmp/identA", "")

	const relay = "tunn.sh"
	customSSH := []string{"ssh", "-i", "/tmp/key"}

	tr := NewTransport(TransportConfig{
		Relay:  relay,
		Target: "gpu.tunn",
		SSH:    customSSH,
	})
	wantClient := signalClient{sshCmd: customSSH}
	proxyCfg := SignalProxyConfig{Relay: relay, SSH: customSSH}

	if got, want := tr.signal.identity(relay), wantClient.identity(relay); got != want {
		t.Fatalf("NewTransport signal identity = %q, want %q", got, want)
	}
	if got, want := tr.signal.socketPath(relay), wantClient.socketPath(relay); got != want {
		t.Fatalf("NewTransport signal socketPath = %q, want %q", got, want)
	}
	if got, want := proxyCfg.socketPath(), wantClient.socketPath(relay); got != want {
		t.Fatalf("SignalProxyConfig.socketPath = %q, want %q", got, want)
	}
	if got, want := proxyCfg.lockPath(), wantClient.lockPath(relay); got != want {
		t.Fatalf("SignalProxyConfig.lockPath = %q, want %q", got, want)
	}

	var defaultClient signalClient
	defaultSock := defaultClient.socketPath(relay)
	if tr.signal.socketPath(relay) == defaultSock {
		t.Fatalf("NewTransport with explicit SSH collapsed to default env socket %q", defaultSock)
	}
	if proxyCfg.socketPath() == defaultSock {
		t.Fatalf("SignalProxyConfig with explicit SSH collapsed to default env socket %q", defaultSock)
	}

	// Zero-value SSH on SignalProxyConfig still falls back to env TUNN_SSH.
	t.Setenv("TUNN_SSH", "ssh -i /tmp/env-key")
	envProxy := SignalProxyConfig{Relay: relay}
	if got, want := envProxy.socketPath(), defaultClient.socketPath(relay); got != want {
		t.Fatalf("SignalProxyConfig empty SSH socketPath = %q, want env socket %q", got, want)
	}
	if got, want := envProxy.lockPath(), defaultClient.lockPath(relay); got != want {
		t.Fatalf("SignalProxyConfig empty SSH lockPath = %q, want env lock %q", got, want)
	}
}

// TestSignalKeyIdentityAgentOverrides verifies that ambient SSH_AUTH_SOCK is
// omitted from the signal proxy identity key whenever sshCmd carries an
// explicit OpenSSH IdentityAgent override that does not consult SSH_AUTH_SOCK
// (such as IdentityAgent=none or a literal socket path), while preserving
// strict ambient-agent isolation when IdentityAgent is omitted or explicitly
// references SSH_AUTH_SOCK.
func TestSignalKeyIdentityAgentOverrides(t *testing.T) {
	t.Parallel()

	const (
		relay  = "tunn.sh"
		agentA = "/run/user/1000/mux/agent/session1/tab1"
		agentB = "/run/user/1000/mux/agent/session1/tab2"
	)

	keyFor := func(sshCmd []string, goos, agent string) string {
		return signalClient{
			sshCmd:    sshCmd,
			home:      "/tmp/identA",
			hasHome:   true,
			agentSock: agent,
			hasAgent:  true,
			goos:      goos,
		}.key(relay)
	}

	t.Run("ignores_ambient_auth_sock_when_overridden", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			sshCmd []string
		}{
			{"eq_none", []string{"ssh", "-o", "IdentityAgent=none"}},
			{"glued_none", []string{"ssh", "-oIdentityAgent=none"}},
			{"case_insensitive_none", []string{"ssh", "-o", "identityagent=NONE"}},
			{"space_none", []string{"ssh", "-o", "IdentityAgent none"}},
			{"glued_space_none", []string{"ssh", "-oIdentityAgent none"}},
			{"spaces_around_eq_none", []string{"ssh", "-o", "IdentityAgent = none"}},
			{"quoted_none", []string{"ssh", "-o", `IdentityAgent="none"`}},
			{"single_quoted_none", []string{"ssh", "-o", "IdentityAgent='none'"}},
			{"bundled_flags_none", []string{"ssh", "-4ToIdentityAgent=none"}},
			{"after_other_arg_flags", []string{"ssh", "-i", "/tmp/host_ed25519", "-F", "/tmp/ssh_config", "-o", "IdentitiesOnly=yes", "-o", "IdentityAgent=none"}},
			{"explicit_socket_path", []string{"ssh", "-o", "IdentityAgent=/tmp/agent-a.sock"}},
			{"explicit_quoted_socket_path", []string{"ssh", "-o", `IdentityAgent="/tmp/my agent.sock"`}},
			{"first_match_wins_none_then_env", []string{"ssh", "-o", "IdentityAgent=none", "-o", "IdentityAgent=SSH_AUTH_SOCK"}},
			{"first_match_wins_path_then_env", []string{"ssh", "-o", "IdentityAgent=/tmp/agent-a.sock", "-o", "IdentityAgent=${SSH_AUTH_SOCK}"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				kEmpty := keyFor(tc.sshCmd, "linux", "")
				kA := keyFor(tc.sshCmd, "linux", agentA)
				kB := keyFor(tc.sshCmd, "linux", agentB)
				if kA != kEmpty || kB != kEmpty {
					t.Fatalf("sshCmd=%v produced distinct keys across SSH_AUTH_SOCK: empty=%q a=%q b=%q", tc.sshCmd, kEmpty, kA, kB)
				}
			})
		}
	})

	t.Run("distinct_explicit_socket_paths_still_differ", func(t *testing.T) {
		t.Parallel()
		kA := keyFor([]string{"ssh", "-o", "IdentityAgent=/tmp/agent-a.sock"}, "linux", agentA)
		kB := keyFor([]string{"ssh", "-o", "IdentityAgent=/tmp/agent-b.sock"}, "linux", agentA)
		if kA == kB {
			t.Fatalf("distinct explicit IdentityAgent paths collided on key %q", kA)
		}
	})

	t.Run("distinguishes_ambient_auth_sock_when_used", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name   string
			sshCmd []string
		}{
			{"omitted", []string{"ssh"}},
			{"omitted_with_identity_file", []string{"ssh", "-i", "/tmp/id_ed25519"}},
			{"explicit_SSH_AUTH_SOCK", []string{"ssh", "-o", "IdentityAgent=SSH_AUTH_SOCK"}},
			{"quoted_SSH_AUTH_SOCK", []string{"ssh", "-o", `IdentityAgent="SSH_AUTH_SOCK"`}},
			{"braced_SSH_AUTH_SOCK", []string{"ssh", "-o", "IdentityAgent=${SSH_AUTH_SOCK}"}},
			{"braced_SSH_AUTH_SOCK_subpath", []string{"ssh", "-o", "IdentityAgent=${SSH_AUTH_SOCK}/sub"}},
			{"dollar_SSH_AUTH_SOCK", []string{"ssh", "-o", "IdentityAgent=$SSH_AUTH_SOCK"}},
			{"first_match_wins_env_then_none", []string{"ssh", "-o", "IdentityAgent=SSH_AUTH_SOCK", "-o", "IdentityAgent=none"}},
			{"after_double_dash", []string{"ssh", "--", "-o", "IdentityAgent=none"}},
			{"after_positional_host", []string{"ssh", "relay.example", "-o", "IdentityAgent=none"}},
			{"consumed_by_prev_flag", []string{"ssh", "-i", "-o", "IdentityAgent=none"}},
			{"empty_value_fail_closed", []string{"ssh", "-o", "IdentityAgent=", "-o", "IdentityAgent=none"}},
			{"quoted_empty_value_fail_closed", []string{"ssh", "-o", `IdentityAgent=""`, "-o", "IdentityAgent=none"}},
			{"unknown_short_opt_fail_closed", []string{"ssh", "-Z", "-o", "IdentityAgent=none"}},
			{"unknown_long_opt_fail_closed", []string{"ssh", "--unknown", "-o", "IdentityAgent=none"}},
			{"bare_identity_agent_fail_closed", []string{"ssh", "-o", "IdentityAgent", "-o", "IdentityAgent=none"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				kA := keyFor(tc.sshCmd, "linux", agentA)
				kB := keyFor(tc.sshCmd, "linux", agentB)
				if kA == kB {
					t.Fatalf("sshCmd=%v collapsed distinct SSH_AUTH_SOCK values onto key %q", tc.sshCmd, kA)
				}
			})
		}
	})

	t.Run("windows_default_pipe_normalization_with_explicit_SSH_AUTH_SOCK", func(t *testing.T) {
		t.Parallel()
		cmd := []string{"ssh", "-o", "IdentityAgent=SSH_AUTH_SOCK"}
		kEmpty := keyFor(cmd, "windows", "")
		kPipe := keyFor(cmd, "windows", winDefaultSSHAgentPipe)
		kOther := keyFor(cmd, "windows", `\\.\pipe\1password`)
		if kPipe != kEmpty {
			t.Fatalf("windows default pipe key = %q, want empty key %q", kPipe, kEmpty)
		}
		if kOther == kEmpty {
			t.Fatalf("windows non-default pipe unexpectedly collapsed to empty key %q", kEmpty)
		}
	})
}

// TestTransportSignalSocketReusesWarmProxyAcrossAuthSocks verifies end-to-end
// through sshresolve.ResolveTargetSSH, NewTransport, and SignalProxyConfig
// that when Host *.tunn pins IdentityAgent none, callers running with
// different ambient SSH_AUTH_SOCK values compute the identical signal proxy
// socket path, pass normalizeSignalProxyConfig without mismatch, and reuse a
// single warm proxy — while a config relying on ambient SSH_AUTH_SOCK still
// isolates callers by SSH_AUTH_SOCK.
func TestTransportSignalSocketReusesWarmProxyAcrossAuthSocks(t *testing.T) {
	if _, err := exec.LookPath("ssh"); err != nil {
		t.Skip("ssh binary not on PATH")
	}

	rtDir := shortRuntimeDir(t)
	const (
		relay  = "tunn.sh"
		agent1 = "/tmp/tab-1-agent.sock"
		agent2 = "/tmp/tab-2-agent.sock"
	)

	dir := t.TempDir()
	hostKey := filepath.Join(dir, "host_ed25519")
	if err := os.WriteFile(hostKey, []byte("placeholder"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "ssh_config")
	quotedKey := `"` + filepath.ToSlash(hostKey) + `"`
	cfgContent := "Host *.tunn\n" +
		"  IdentityFile " + quotedKey + "\n" +
		"  IdentitiesOnly yes\n" +
		"  IdentityAgent none\n"
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}

	setIdentity(t, dir, "")
	baseSSH := []string{"ssh", "-F", cfgPath}
	resolved1 := sshresolve.ResolveTargetSSH(context.Background(), baseSSH, "peer-a.tunn")
	resolved2 := sshresolve.ResolveTargetSSH(context.Background(), baseSSH, "peer-b.tunn")

	fake := &signalFakeProxy{}
	attachFake := func(tr *Transport) {
		tr.signal.runtimeDir = rtDir
		tr.signal.spawnFn = func(_, sock string) error {
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return err
			}
			fake.mu.Lock()
			fake.spawns++
			fake.socks = append(fake.socks, sock)
			fake.lns = append(fake.lns, ln)
			fake.mu.Unlock()
			t.Cleanup(func() { _ = ln.Close() })
			upLocal, upRemote := net.Pipe()
			t.Cleanup(func() { _ = upRemote.Close() })
			go serveSignalMux(context.Background(), ln, upLocal, time.Minute, nil)
			go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
				write(proto.SignalResp{ID: r.ID, OK: true, Payload: []byte(`{"name":"peer","candidates":[],"host_key":"ssh-ed25519 AAA"}`)})
			})
			return nil
		}
	}

	t.Setenv("SSH_AUTH_SOCK", agent1)
	tr1 := NewTransport(TransportConfig{Relay: relay, Target: "peer-a.tunn", SSH: resolved1})
	attachFake(tr1)
	sock1 := tr1.signal.socketPath(relay)
	if _, err := tr1.Resolve(context.Background()); err != nil {
		t.Fatalf("tr1.Resolve: %v", err)
	}

	t.Setenv("SSH_AUTH_SOCK", agent2)
	tr2 := NewTransport(TransportConfig{Relay: relay, Target: "peer-b.tunn", SSH: resolved2})
	attachFake(tr2)
	sock2 := tr2.signal.socketPath(relay)
	if sock1 != sock2 {
		t.Fatalf("Transport socketPath differed across SSH_AUTH_SOCK with IdentityAgent=none:\n  tab1=%q\n  tab2=%q\n  ssh1=%v\n  ssh2=%v", sock1, sock2, resolved1, resolved2)
	}
	if _, err := tr2.Resolve(context.Background()); err != nil {
		t.Fatalf("tr2.Resolve: %v", err)
	}
	if n := fake.count(); n != 1 {
		t.Fatalf("spawned %d signal proxies across two tabs with IdentityAgent=none, want 1", n)
	}

	// Proxy half symmetry: normalizeSignalProxyConfig with --sock from tab1 and
	// empty SSH_AUTH_SOCK (e.g. daemon/detached child) must agree on the socket.
	t.Setenv("SSH_AUTH_SOCK", "")
	proxyCfg := SignalProxyConfig{Relay: relay, Sock: sock1, SSH: resolved1, runtimeDir: rtDir}
	if err := normalizeSignalProxyConfig(&proxyCfg, SignalIdleDefault); err != nil {
		t.Fatalf("normalizeSignalProxyConfig mismatch across SSH_AUTH_SOCK: %v", err)
	}

	// Negative control: without IdentityAgent override, ambient SSH_AUTH_SOCK
	// still isolates callers onto distinct sockets.
	ambientCfgPath := filepath.Join(dir, "ssh_config_ambient")
	ambientContent := "Host *.tunn\n  IdentityFile " + quotedKey + "\n"
	if err := os.WriteFile(ambientCfgPath, []byte(ambientContent), 0o600); err != nil {
		t.Fatal(err)
	}
	ambientSSH := sshresolve.ResolveTargetSSH(context.Background(), []string{"ssh", "-F", ambientCfgPath}, "peer-a.tunn")
	t.Setenv("SSH_AUTH_SOCK", agent1)
	ambientSock1 := NewTransport(TransportConfig{Relay: relay, Target: "peer-a.tunn", SSH: ambientSSH}).signal.socketPath(relay)
	t.Setenv("SSH_AUTH_SOCK", agent2)
	ambientSock2 := NewTransport(TransportConfig{Relay: relay, Target: "peer-a.tunn", SSH: ambientSSH}).signal.socketPath(relay)
	if ambientSock1 == ambientSock2 {
		t.Fatalf("Transport collapsed distinct SSH_AUTH_SOCK values without IdentityAgent override: %q (ssh=%v)", ambientSock1, ambientSSH)
	}
}

// TestSignalKeyCustomIdentityAgentEnvVarsIsolation verifies that custom
// `$VAR` / `${VAR}` environment variables referenced in `-o IdentityAgent=...`
// are hashed into the signal proxy identity key so Alice and Bob never collide
// onto the same authenticated `_signal` proxy stream, while unset/empty values
// remain distinct from populated values and ambient SSH_AUTH_SOCK is still
// ignored when not referenced.
func TestSignalKeyCustomIdentityAgentEnvVarsIsolation(t *testing.T) {
	const relay = "tunn.sh"
	rtDir := shortTempDir(t, "sigenv")

	for _, tc := range []struct {
		name   string
		sshCmd []string
	}{
		{"dollar_var", []string{"ssh", "-o", "IdentityAgent=$TUNN_TEST_CUSTOM_AGENT"}},
		{"braced_var", []string{"ssh", "-o", "IdentityAgent=${TUNN_TEST_CUSTOM_AGENT}"}},
		{"embedded_braced_var", []string{"ssh", "-o", "IdentityAgent=//./pipe/${TUNN_TEST_CUSTOM_AGENT}-agent"}},
		{"glued_braced_var", []string{"ssh", "-oIdentityAgent=${TUNN_TEST_CUSTOM_AGENT}"}},
		{"quoted_braced_var", []string{"ssh", "-o", `IdentityAgent="${TUNN_TEST_CUSTOM_AGENT}"`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := signalClient{
				runtimeDir: rtDir,
				sshCmd:     tc.sshCmd,
				home:       "/tmp/identA",
				hasHome:    true,
				agentSock:  "/tmp/ambient.sock",
				hasAgent:   true,
				goos:       "linux",
			}

			t.Setenv("TUNN_TEST_CUSTOM_AGENT", "//./pipe/alice-agent")
			kAlice := sc.key(relay)

			t.Setenv("TUNN_TEST_CUSTOM_AGENT", "//./pipe/bob-agent")
			kBob := sc.key(relay)

			t.Setenv("TUNN_TEST_CUSTOM_AGENT", "")
			kEmpty := sc.key(relay)

			if kAlice == kBob {
				t.Fatalf("%s: Alice and Bob collided on key %q", tc.name, kAlice)
			}
			if kAlice == kEmpty || kBob == kEmpty {
				t.Fatalf("%s: populated custom env var collided with empty key %q (alice=%q bob=%q)", tc.name, kEmpty, kAlice, kBob)
			}

			// Ambient SSH_AUTH_SOCK must still be ignored when custom env var is pinned.
			t.Setenv("TUNN_TEST_CUSTOM_AGENT", "//./pipe/alice-agent")
			scOtherAmbient := sc
			scOtherAmbient.agentSock = "/tmp/other-ambient.sock"
			if got := scOtherAmbient.key(relay); got != kAlice {
				t.Fatalf("%s: unrelated SSH_AUTH_SOCK changed key from %q to %q", tc.name, kAlice, got)
			}
		})
	}

	t.Run("end_to_end_request_does_not_leak_alice_to_bob", func(t *testing.T) {
		const envName = "TUNN_TEST_CUSTOM_AGENT"
		var mu sync.Mutex
		spawns := 0
		var lns []net.Listener
		t.Cleanup(func() {
			mu.Lock()
			for _, ln := range lns {
				_ = ln.Close()
			}
			mu.Unlock()
		})

		newClient := func(agentVal string) signalClient {
			return signalClient{
				runtimeDir: rtDir,
				sshCmd:     []string{"ssh", "-o", "IdentityAgent=$" + envName},
				home:       "/tmp/identA",
				hasHome:    true,
				hasAgent:   true,
				spawnFn: func(_, sock string) error {
					ln, err := net.Listen("unix", sock)
					if err != nil {
						return err
					}
					mu.Lock()
					spawns++
					lns = append(lns, ln)
					mu.Unlock()
					upLocal, upRemote := net.Pipe()
					t.Cleanup(func() { _ = upRemote.Close() })
					go serveSignalMux(context.Background(), ln, upLocal, time.Minute, nil)
					go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
						write(proto.SignalResp{
							ID:      r.ID,
							OK:      true,
							Payload: []byte(`{"name":"` + agentVal + `","candidates":[]}`),
						})
					})
					return nil
				},
			}
		}

		t.Setenv(envName, "//./pipe/alice-agent")
		respA, err := newClient("alice").request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
		if err != nil || !respA.OK || !strings.Contains(string(respA.Payload), `"alice"`) {
			t.Fatalf("Alice resolve = (%+v, %v), want alice", respA, err)
		}

		t.Setenv(envName, "//./pipe/bob-agent")
		respB, err := newClient("bob").request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
		if err != nil || !respB.OK || !strings.Contains(string(respB.Payload), `"bob"`) {
			t.Fatalf("Bob resolve = (%+v, %v), want bob (leaked Alice's proxy!)", respB, err)
		}
		mu.Lock()
		gotSpawns := spawns
		mu.Unlock()
		if gotSpawns != 2 {
			t.Fatalf("spawns = %d, want 2 (Alice and Bob must not share one proxy)", gotSpawns)
		}
	})

	t.Run("custom_env_var_unset_distinct_from_windows_default_pipe", func(t *testing.T) {
		sc := signalClient{
			sshCmd:   []string{"ssh", "-o", "IdentityAgent=$TUNN_TEST_CUSTOM_AGENT"},
			home:     `C:\Users\alice`,
			hasHome:  true,
			hasAgent: true,
			goos:     "windows",
		}
		t.Setenv("TUNN_TEST_CUSTOM_AGENT", "")
		kEmpty := sc.key(relay)
		t.Setenv("TUNN_TEST_CUSTOM_AGENT", `\\.\pipe\openssh-ssh-agent`)
		kPipe := sc.key(relay)
		t.Setenv("TUNN_TEST_CUSTOM_AGENT", `//./pipe/openssh-ssh-agent`)
		kFwdPipe := sc.key(relay)
		if kPipe == kEmpty {
			t.Fatalf("unset custom $VAR collapsed onto default pipe key %q", kPipe)
		}
		if kPipe != kFwdPipe {
			t.Fatalf("equivalent custom pipe spellings split: backslash=%q fwd=%q", kPipe, kFwdPipe)
		}
	})
}

// TestSignalKeyWindowsPipeAndHomeNormalization verifies that on Windows:
//   - All default OpenSSH agent pipe spellings (`\\.\pipe\openssh-ssh-agent`,
//     `//./pipe/openssh-ssh-agent`, `\.\pipe\openssh-ssh-agent`, `\\?\pipe\...`,
//     any case) fold to the same key as empty SSH_AUTH_SOCK.
//   - Non-default Windows named pipes normalize slashes and case so
//     `\\.\pipe\1Password`, `\\.\pipe\1password`, `//./pipe/1password`, and
//     `\.\pipe\1Password` share one warm proxy.
//   - HOME / USERPROFILE canonicalizes slashes, trailing slashes, and case so
//     PowerShell and Git Bash share one warm proxy, while Unix leaves paths and
//     pipe strings untouched.
func TestSignalKeyWindowsPipeAndHomeNormalization(t *testing.T) {
	t.Parallel()
	const relay = "tunn.sh"

	t.Run("windows_default_pipe_variants_match_empty", func(t *testing.T) {
		t.Parallel()
		base := signalClient{
			sshCmd: []string{"ssh"}, home: `C:\Users\alice`, hasHome: true,
			agentSock: "", hasAgent: true, goos: "windows",
		}.key(relay)
		for _, sock := range []string{
			`\\.\pipe\openssh-ssh-agent`,
			`\\.\PIPE\OPENSSH-SSH-AGENT`,
			`//./pipe/openssh-ssh-agent`,
			`//./PIPE/OPENSSH-SSH-AGENT`,
			`\.\pipe\openssh-ssh-agent`,
			`\\?\pipe\openssh-ssh-agent`,
			`//?/pipe/openssh-ssh-agent`,
			`\?\pipe\openssh-ssh-agent`,
		} {
			got := signalClient{
				sshCmd: []string{"ssh"}, home: `C:\Users\alice`, hasHome: true,
				agentSock: sock, hasAgent: true, goos: "windows",
			}.key(relay)
			if got != base {
				t.Errorf("windows default pipe %q key = %q, want empty key %q", sock, got, base)
			}
		}
	})

	t.Run("windows_non_default_pipe_slashes_and_case_share_key", func(t *testing.T) {
		t.Parallel()
		base := signalClient{
			sshCmd: []string{"ssh"}, home: `C:\Users\alice`, hasHome: true,
			agentSock: `\\.\pipe\1Password`, hasAgent: true, goos: "windows",
		}.key(relay)
		for _, sock := range []string{
			`\\.\pipe\1password`,
			`//./pipe/1password`,
			`//./PIPE/1Password`,
			`\.\pipe\1Password`,
		} {
			got := signalClient{
				sshCmd: []string{"ssh"}, home: `C:\Users\alice`, hasHome: true,
				agentSock: sock, hasAgent: true, goos: "windows",
			}.key(relay)
			if got != base {
				t.Errorf("windows pipe %q key = %q, want %q", sock, got, base)
			}
		}
		other := signalClient{
			sshCmd: []string{"ssh"}, home: `C:\Users\alice`, hasHome: true,
			agentSock: `\\.\pipe\keepassxc`, hasAgent: true, goos: "windows",
		}.key(relay)
		if other == base {
			t.Fatalf("distinct non-default pipes collided on key %q", base)
		}
	})

	t.Run("windows_home_normalization_unifies_powershell_and_git_bash", func(t *testing.T) {
		t.Parallel()
		base := signalClient{
			sshCmd: []string{"ssh"}, home: `C:\Users\alice`, hasHome: true,
			hasAgent: true, goos: "windows",
		}.key(relay)
		for _, home := range []string{
			`C:/Users/alice`,
			`C:\Users\alice\`,
			`C:/Users/alice/`,
			`c:\users\alice`,
			`C:\Users\bob\..\alice`,
		} {
			got := signalClient{
				sshCmd: []string{"ssh"}, home: home, hasHome: true,
				hasAgent: true, goos: "windows",
			}.key(relay)
			if got != base {
				t.Errorf("windows home %q key = %q, want %q", home, got, base)
			}
		}
		// Different user remains distinct.
		bob := signalClient{
			sshCmd: []string{"ssh"}, home: `C:\Users\bob`, hasHome: true,
			hasAgent: true, goos: "windows",
		}.key(relay)
		if bob == base {
			t.Fatalf("different Windows home dirs collided on key %q", base)
		}
		// Unix leaves case distinct.
		unixA := signalClient{
			sshCmd: []string{"ssh"}, home: "/Users/Alice", hasHome: true,
			hasAgent: true, goos: "linux",
		}.key(relay)
		unixB := signalClient{
			sshCmd: []string{"ssh"}, home: "/Users/alice", hasHome: true,
			hasAgent: true, goos: "linux",
		}.key(relay)
		if unixA == unixB {
			t.Fatalf("linux home normalization unexpectedly folded case: %q", unixA)
		}
	})
}
