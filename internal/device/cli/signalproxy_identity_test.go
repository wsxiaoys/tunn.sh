package cli

import (
	"bufio"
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
// on the relay string alone. These tests pin that: two identities of one uid
// pointed at one relay must get two proxies, and one identity must still reuse
// its own.

// setIdentity points the process at one client identity: a $HOME (which anchors
// ~/.ssh/config and the default identity files) and an ssh command prefix (which
// carries an explicit -i / -F / -o). Together they are what selects the
// authenticated principal of `ssh <relay> signal`.
func setIdentity(t *testing.T, home, sshCmd string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("TUNN_SSH", sshCmd)
	t.Setenv("SSH_AUTH_SOCK", "")
}

// TestSignalKeyKeysOnIdentity pins the pure keying rule: the key is stable for
// one identity and differs across identities (HOME, ssh prefix, agent) and across
// relays. It is the red-before/green-after seam for the relay-only key.
func TestSignalKeyKeysOnIdentity(t *testing.T) {
	shortRuntimeDir(t)
	setIdentity(t, "/tmp/identA", "ssh")

	var sc signalClient
	base := sc.key("tunn.sh")
	if again := sc.key("tunn.sh"); again != base {
		t.Fatalf("key not stable for one identity: %q vs %q", base, again)
	}
	if other := sc.key("other-relay"); other == base {
		t.Fatalf("key must differ across relays, both %q", base)
	}
	// A second $HOME is a second identity.
	t.Setenv("HOME", "/tmp/identB")
	if k := sc.key("tunn.sh"); k == base {
		t.Fatalf("key must differ across identities with different HOME: both %q", base)
	}
	// On Windows (PowerShell), HOME may be unset and USERPROFILE carries the home dir.
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "/tmp/identA")
	if k := sc.key("tunn.sh"); k != base {
		t.Fatalf("USERPROFILE fallback key = %q, want %q", k, base)
	}
	t.Setenv("USERPROFILE", "")
	// A second key via the ssh prefix is a second identity.
	setIdentity(t, "/tmp/identA", "ssh -i /tmp/identB/key")
	if k := sc.key("tunn.sh"); k == base {
		t.Fatalf("key must differ across identities with a different key (-i): both %q", base)
	}
	// A second agent is a second identity.
	setIdentity(t, "/tmp/identA", "ssh")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/identB/agent.sock")
	if k := sc.key("tunn.sh"); k == base {
		t.Fatalf("key must differ across identities with a different agent: both %q", base)
	}
}

// signalFakeProxy is a fake `tunn _signal` upstream. deny says whether the
// relay behind it refuses a resolve (an identity that may not reach the node).
// spawns counts how many proxies were started, and socks records each one's
// socket, so a test can assert two identities did (or did not) share one.
type signalFakeProxy struct {
	mu     sync.Mutex
	spawns int
	socks  []string
	lns    []net.Listener
}

// client returns a signalClient configured for one identity (rtDir, home,
// sshCmd) whose spawnFn serves an in-process proxy that grants or denies
// resolves according to allow(home).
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
			go func() {
				br := bufio.NewReader(upRemote)
				for {
					var r proto.SignalReq
					if err := proto.ReadSignalReq(br, &r); err != nil {
						return
					}
					resp := proto.SignalResp{ID: r.ID, OK: true, Payload: []byte(`{"name":"gpu","candidates":[],"host_key":"ssh-ed25519 AAA"}`)}
					if !granted {
						resp = proto.SignalResp{ID: r.ID, Error: link.ErrDenied, Code: link.ErrCodeDenied}
					}
					_ = proto.WriteSignalResp(upRemote, resp)
				}
			}()
			return nil
		},
	}
}

func (f *signalFakeProxy) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.spawns
}

// TestSignalProxyPerIdentity reproduces the share and proves the direction:
// identity A may reach the node, identity B may not. Before the fix both keys
// collapse to the relay-only key, so B's resolve is carried on A's authenticated
// stream and B is handed A's grant (a wrong grant — the direction that matters).
// After the fix B has its own proxy and is denied.
func TestSignalProxyPerIdentity(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigrt")

	const homeA, homeB = "/tmp/identA", "/tmp/identB"
	fake := &signalFakeProxy{}
	allow := func(home string) bool { return home == homeA }
	sigA := fake.client(t, rtDir, homeA, "ssh -i /tmp/identA/key", allow)
	sigB := fake.client(t, rtDir, homeB, "ssh -i /tmp/identB/key", allow)

	relay := "tunn.sh"

	// Identity A dials: its proxy grants the resolve.
	if resp, err := sigA.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil); err != nil || !resp.OK {
		t.Fatalf("identity A resolve: %+v, err=%v; want granted", resp, err)
	}

	// Identity B dials the same relay: it must get B's own answer (denied), not
	// borrow A's grant.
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

	// Two identities, two authenticated streams.
	if n := fake.count(); n != 2 {
		t.Fatalf("spawned %d signal proxies for two identities, want 2 (they shared one authenticated stream)", n)
	}
}

// TestSignalProxyReuseSameIdentity guards the feature the keying must not break:
// one identity dialing twice reuses a single warm proxy and stream — it does not
// pay a fresh spawn (and handshake) per op.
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
// SSH_AUTH_SOCK (PowerShell / cmd) and Win32-OpenSSH's default named pipe
// (\\.\pipe\openssh-ssh-agent, any case, injected into ProxyCommand children)
// hash to the same signalKey so both share one warm `_signal` proxy, while
// non-default pipes remain distinct and Unix leaves SSH_AUTH_SOCK untouched.
func TestSignalKeyNormalizesWinDefaultAgentSock(t *testing.T) {
	t.Parallel()
	newClient := func(goos, agent string) signalClient {
		return signalClient{
			sshCmd:    []string{"ssh"},
			home:      `C:\Users\alice`,
			hasHome:   true,
			agentSock: agent,
			hasAgent:  true,
			goos:      goos,
		}
	}

	winEmpty := newClient("windows", "").key("tunn.sh")
	winDefault := newClient("windows", `\\.\pipe\openssh-ssh-agent`).key("tunn.sh")
	winUpper := newClient("windows", `\\.\PIPE\OPENSSH-SSH-AGENT`).key("tunn.sh")
	if winDefault != winEmpty {
		t.Fatalf("windows default agent pipe key = %q, want %q (same as empty)", winDefault, winEmpty)
	}
	if winUpper != winEmpty {
		t.Fatalf("windows uppercase default agent pipe key = %q, want %q (same as empty)", winUpper, winEmpty)
	}

	winOther := newClient("windows", `\\.\pipe\1password`).key("tunn.sh")
	if winOther == winEmpty {
		t.Fatalf("windows non-default agent pipe must produce a distinct key, both %q", winEmpty)
	}

	unixEmpty := newClient("linux", "").key("tunn.sh")
	unixPipe := newClient("linux", `\\.\pipe\openssh-ssh-agent`).key("tunn.sh")
	if unixPipe == unixEmpty {
		t.Fatalf("unix must leave SSH_AUTH_SOCK untouched, both %q", unixEmpty)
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
