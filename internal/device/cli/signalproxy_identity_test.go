package cli

import (
	"context"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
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
