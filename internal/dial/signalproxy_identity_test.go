package dial

import (
	"bufio"
	"context"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/proto"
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

	base := signalKey("tunn.sh")
	if again := signalKey("tunn.sh"); again != base {
		t.Fatalf("key not stable for one identity: %q vs %q", base, again)
	}
	if other := signalKey("other-relay"); other == base {
		t.Fatalf("key must differ across relays, both %q", base)
	}
	// A second $HOME is a second identity.
	t.Setenv("HOME", "/tmp/identB")
	if k := signalKey("tunn.sh"); k == base {
		t.Fatalf("key must differ across identities with different HOME: both %q", base)
	}
	// On Windows (PowerShell), HOME may be unset and USERPROFILE carries the home dir.
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "/tmp/identA")
	if k := signalKey("tunn.sh"); k != base {
		t.Fatalf("USERPROFILE fallback key = %q, want %q", k, base)
	}
	t.Setenv("USERPROFILE", "")
	// A second key via the ssh prefix is a second identity.
	setIdentity(t, "/tmp/identA", "ssh -i /tmp/identB/key")
	if k := signalKey("tunn.sh"); k == base {
		t.Fatalf("key must differ across identities with a different key (-i): both %q", base)
	}
	// A second agent is a second identity.
	setIdentity(t, "/tmp/identA", "ssh")
	t.Setenv("SSH_AUTH_SOCK", "/tmp/identB/agent.sock")
	if k := signalKey("tunn.sh"); k == base {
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

// install swaps signalSpawnFn for a fake that serves one proxy per socket,
// answering resolves from the identity captured by HOME at spawn time. allow
// returns true when the spawning identity is permitted to reach the node.
func (f *signalFakeProxy) install(t *testing.T, allow func(home string) bool) {
	t.Helper()
	old := signalSpawnFn
	t.Cleanup(func() {
		signalSpawnFn = old
		f.mu.Lock()
		for _, ln := range f.lns {
			_ = ln.Close()
		}
		f.mu.Unlock()
	})
	signalSpawnFn = func(relay, sock string) error {
		granted := allow(os.Getenv("HOME"))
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
					resp = proto.SignalResp{ID: r.ID, Error: proto.ErrDenied, Code: proto.ErrCodeDenied}
				}
				_ = proto.WriteSignalResp(upRemote, resp)
			}
		}()
		return nil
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
	shortRuntimeDir(t)
	t.Setenv("TUNN_SSH_443", "off")

	const homeA, homeB = "/tmp/identA", "/tmp/identB"
	fake := &signalFakeProxy{}
	fake.install(t, func(home string) bool { return home == homeA })

	relay := "tunn.sh"

	// Identity A dials: its proxy grants the resolve.
	setIdentity(t, homeA, "ssh -i /tmp/identA/key")
	if resp, err := signalRequest(context.Background(), relay, proto.SignalOpResolve, "gpu", nil); err != nil || !resp.OK {
		t.Fatalf("identity A resolve: %+v, err=%v; want granted", resp, err)
	}

	// Identity B dials the same relay: it must get B's own answer (denied), not
	// borrow A's grant.
	setIdentity(t, homeB, "ssh -i /tmp/identB/key")
	resp, err := signalRequest(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
	if err != nil {
		t.Fatalf("identity B resolve: %v", err)
	}
	if resp.OK {
		t.Fatalf("identity B obtained a grant it is not entitled to: %+v", resp)
	}
	if resp.Error != proto.ErrDenied || resp.Code != proto.ErrCodeDenied {
		t.Fatalf("identity B resolve error = %q (code %q), want %q (%q)", resp.Error, resp.Code, proto.ErrDenied, proto.ErrCodeDenied)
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
	shortRuntimeDir(t)
	t.Setenv("TUNN_SSH_443", "off")

	fake := &signalFakeProxy{}
	fake.install(t, func(string) bool { return true })

	setIdentity(t, "/tmp/identA", "ssh -i /tmp/identA/key")
	for i := 0; i < 3; i++ {
		resp, err := signalRequest(context.Background(), "tunn.sh", proto.SignalOpResolve, "gpu", nil)
		if err != nil || !resp.OK {
			t.Fatalf("resolve %d: %+v, err=%v", i, resp, err)
		}
	}
	if n := fake.count(); n != 1 {
		t.Fatalf("spawned %d proxies for one identity, want 1 (warm reuse regressed)", n)
	}
}
