package dial

import (
	"net"
	"slices"
	"strings"
	"testing"
)

// deadPort returns a loopback port nothing is listening on.
func deadPort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

// The dial fallback policy: off never proxies, always always does, and auto
// proxies only when a direct :22 connect fails.
func TestSSH443ProxyPolicy(t *testing.T) {
	t.Setenv(dialSSH443URLEnv, "")

	t.Setenv(dialSSH443Env, "off")
	if _, ok := ssh443Proxy(Config{Relay: "tunn.sh"}); ok {
		t.Error("\"off\" must not enable the :443 proxy")
	}

	t.Setenv(dialSSH443Env, "always")
	pc, ok := ssh443Proxy(Config{Relay: "tunn.sh", SSH: []string{"ssh", "-i", "/keys/caller"}})
	if !ok {
		t.Fatal("\"always\" must enable the :443 proxy")
	}
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "wss://tunn.sh:443") ||
		!strings.Contains(pc, "-i /keys/caller") {
		t.Fatalf("proxy command = %q; want the bridge, the :443 url and the identity", pc)
	}

	// auto, relay :22 reachable: no proxy.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	t.Setenv(dialSSH443Env, "auto")
	if _, ok := ssh443Proxy(Config{Relay: ln.Addr().String()}); ok {
		t.Error("auto must not fall back while :22 is reachable")
	}

	// auto, custom port and no explicit endpoint: a local/dev relay does not
	// fall back to tunn.sh:443.
	t.Setenv(dialSSH443URLEnv, "")
	if _, ok := ssh443Proxy(Config{Relay: deadPort(t)}); ok {
		t.Error("a custom-port relay without an explicit endpoint must not fall back")
	}

	// auto, :22 unreachable, explicit endpoint: fall back.
	url := "ws://127.0.0.1:59999"
	t.Setenv(dialSSH443URLEnv, url)
	pc, ok = ssh443Proxy(Config{Relay: deadPort(t)})
	if !ok || !strings.Contains(pc, url) {
		t.Fatalf("auto with a dead :22 = %q, %v; want a proxy to %s", pc, ok, url)
	}
}

// baseArgs adds the ProxyCommand to every relay ssh invocation when set.
func TestBaseArgsCarriesProxy(t *testing.T) {
	t.Parallel()
	tc := &sshCLI{relay: "tunn.sh", proxyCmd: "tunn _ssh443 wss://tunn.sh:443"}
	args := tc.baseArgs(true)
	if !slices.Contains(args, "ProxyCommand=tunn _ssh443 wss://tunn.sh:443") {
		t.Fatalf("baseArgs = %v; want the ProxyCommand option", args)
	}

	direct := (&sshCLI{relay: "tunn.sh"}).baseArgs(true)
	if slices.ContainsFunc(direct, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") }) {
		t.Fatalf("direct baseArgs carry a ProxyCommand: %v", direct)
	}
}
