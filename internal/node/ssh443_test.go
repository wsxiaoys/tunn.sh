package node

import (
	"runtime"
	"slices"
	"strings"
	"testing"

	"tunn.sh/internal/prefs"
)

// The fallback policy: TUNN_SSH_443 selects off/auto/always, default auto.
func TestSSH443Mode(t *testing.T) {
	for _, tc := range []struct{ val, want string }{
		{"", "auto"},
		{"auto", "auto"},
		{"off", "off"},
		{"0", "off"},
		{"never", "off"},
		{"always", "always"},
		{"1", "always"},
		{"force", "always"},
		{"TRUE", "always"},
		{"garbage", "auto"},
	} {
		t.Setenv(ssh443Env, tc.val)
		if got := ssh443Mode(""); got != tc.want {
			t.Errorf("ssh443Mode(%q) = %q, want %q", tc.val, got, tc.want)
		}
	}
}

func TestSSH443ModePrefs(t *testing.T) {
	dataDir := t.TempDir()

	// Missing prefs.json + env unset -> "auto".
	t.Setenv(ssh443Env, "")
	if got := ssh443Mode(dataDir); got != "auto" {
		t.Fatalf("missing prefs, env unset = %q, want auto", got)
	}

	// prefs.json ssh_443: false + env unset -> "auto".
	if err := prefs.Save(dataDir, prefs.Default()); err != nil {
		t.Fatal(err)
	}
	if got := ssh443Mode(dataDir); got != "auto" {
		t.Fatalf("ssh_443=false, env unset = %q, want auto", got)
	}

	// prefs.json ssh_443: true + env unset -> "always".
	p := prefs.Default()
	p.SSH443 = true
	if err := prefs.Save(dataDir, p); err != nil {
		t.Fatal(err)
	}
	if got := ssh443Mode(dataDir); got != "always" {
		t.Fatalf("ssh_443=true, env unset = %q, want always", got)
	}

	// TUNN_SSH_443=off overrides prefs.json ssh_443: true -> "off".
	t.Setenv(ssh443Env, "off")
	if got := ssh443Mode(dataDir); got != "off" {
		t.Fatalf("ssh_443=true, env=off = %q, want off", got)
	}

	// TUNN_SSH_443=auto overrides prefs.json ssh_443: true -> "auto".
	t.Setenv(ssh443Env, "auto")
	if got := ssh443Mode(dataDir); got != "auto" {
		t.Fatalf("ssh_443=true, env=auto = %q, want auto", got)
	}
}

// The fallback applies to a default-port relay, is disabled by "off", and is
// enabled for any relay when an explicit endpoint is configured.
func TestSSH443Applies(t *testing.T) {
	t.Setenv(ssh443Env, "auto")
	t.Setenv(ssh443URLEnv, "")
	if !ssh443Applies(Config{Server: "tunn.sh"}) {
		t.Error("default-port relay should allow the fallback")
	}
	if !ssh443Applies(Config{Server: "tunn.sh:22"}) {
		t.Error("explicit :22 relay should allow the fallback")
	}
	if ssh443Applies(Config{Server: "127.0.0.1:2222"}) {
		t.Error("a custom-port relay should not fall back to tunn.sh:443")
	}

	t.Setenv(ssh443URLEnv, "ws://127.0.0.1:8080")
	if !ssh443Applies(Config{Server: "127.0.0.1:2222"}) {
		t.Error("an explicit endpoint should allow the fallback on any relay")
	}

	t.Setenv(ssh443Env, "off")
	if ssh443Applies(Config{Server: "tunn.sh"}) {
		t.Error("\"off\" must disable the fallback")
	}
}

// The :443 URL defaults to the relay host on 443 and honors the override.
func TestSSH443URL(t *testing.T) {
	t.Setenv(ssh443URLEnv, "")
	if got := ssh443URL(Config{Server: "tunn.sh:22"}); got != "wss://tunn.sh:443" {
		t.Errorf("ssh443URL = %q, want wss://tunn.sh:443", got)
	}
	t.Setenv(ssh443URLEnv, "wss://relay.example:8443")
	if got := ssh443URL(Config{Server: "tunn.sh"}); got != "wss://relay.example:8443" {
		t.Errorf("ssh443URL override = %q", got)
	}
}

// sshArgs passes ProxyCommand=none when direct (so ~/.ssh/config's Host <relay>
// ProxyCommand does not nest) and ProxyCommand=<_ssh443 ...> when the fallback
// is active, preserving the node's own ssh options plus the subsystem request.
func TestSSHArgsFallback(t *testing.T) {
	t.Setenv(ssh443Env, "always")
	t.Setenv(ssh443URLEnv, "")
	cfg := Config{Server: "tunn.sh", SSH: []string{"ssh", "-i", "/keys/node"}}

	direct := sshArgs(cfg, false)
	if !slices.Contains(direct, "ProxyCommand=none") {
		t.Fatalf("direct ssh args missing ProxyCommand=none: %v", direct)
	}
	if slices.ContainsFunc(direct, func(s string) bool { return strings.Contains(s, "_ssh443") }) {
		t.Fatalf("direct ssh args carry _ssh443: %v", direct)
	}

	fb := sshArgs(cfg, true)
	i := slices.IndexFunc(fb, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
	if i < 0 {
		t.Fatalf("fallback ssh args lack a ProxyCommand: %v", fb)
	}
	pc := strings.TrimPrefix(fb[i], "ProxyCommand=")
	if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "-i /keys/node") ||
		!strings.Contains(pc, "wss://tunn.sh:443") {
		t.Fatalf("ProxyCommand = %q; want the bridge, the identity and the :443 url", pc)
	}
	// The direct identity options and the subsystem request are still present.
	if !strings.Contains(strings.Join(fb, " "), "-i /keys/node") || fb[len(fb)-1] != "tunn.sh" {
		t.Fatalf("fallback ssh args lost identity/subsystem: %v", fb)
	}
}

// downloadCommand shares the :443 ProxyCommand fallback with sshArgs when the
// connection is riding :443 or TUNN_SSH_443=always, and omits it when direct.
func TestDownloadCommandFallback(t *testing.T) {
	t.Setenv(ssh443URLEnv, "")
	base := Config{Server: "tunn.sh", SSH: []string{"ssh", "-i", "/keys/node"}}

	t.Setenv(ssh443Env, "auto")
	direct := downloadCommand(base)
	if !slices.Contains(direct, "ProxyCommand=none") {
		t.Fatalf("direct downloadCommand missing ProxyCommand=none: %v", direct)
	}
	if slices.ContainsFunc(direct, func(s string) bool { return strings.Contains(s, "_ssh443") }) {
		t.Fatalf("direct downloadCommand carries _ssh443: %v", direct)
	}
	wantTail := []string{"tunn.sh", "download", runtime.GOOS + "/" + runtime.GOARCH}
	if !slices.Equal(direct[len(direct)-3:], wantTail) {
		t.Fatalf("direct downloadCommand tail = %v, want %v", direct[len(direct)-3:], wantTail)
	}

	assertFallback := func(t *testing.T, cmd []string) {
		t.Helper()
		i := slices.IndexFunc(cmd, func(s string) bool { return strings.HasPrefix(s, "ProxyCommand=") })
		if i <= 0 || cmd[i-1] != "-o" {
			t.Fatalf("downloadCommand missing -o ProxyCommand=...: %v", cmd)
		}
		pc := strings.TrimPrefix(cmd[i], "ProxyCommand=")
		if !strings.Contains(pc, "_ssh443") || !strings.Contains(pc, "-i /keys/node") ||
			!strings.Contains(pc, "wss://tunn.sh:443") {
			t.Fatalf("ProxyCommand = %q; want _ssh443, identity, and :443 URL", pc)
		}
	}

	fbCfg := base
	fbCfg.sshFallback = true
	assertFallback(t, downloadCommand(fbCfg))

	t.Setenv(ssh443Env, "always")
	assertFallback(t, downloadCommand(base))

	custom := Config{Server: "127.0.0.1:2222", SSH: []string{"ssh"}}
	if got := downloadCommand(custom); !slices.Contains(got, "ProxyCommand=none") || slices.ContainsFunc(got, func(s string) bool { return strings.Contains(s, "_ssh443") }) {
		t.Fatalf("custom-port relay under always should use ProxyCommand=none, got: %v", got)
	}
}
