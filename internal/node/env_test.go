package node

import (
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A child terminal must not inherit tunn.sh's own variables or the markers of
// whatever multiplexer the node daemon happened to be started inside. GNU
// screen is deliberately absent: it was dropped as a muxer (no structured tab
// query/control), so its STY / WINDOW / WINDOWNAME markers are no longer
// stripped — see nestingEnv / the muxers table.
func TestBuildEnvDropsNestingMarkers(t *testing.T) {
	withTerminfo(t, "xterm-256color") // keep the terminfo lookup off the host
	for k, v := range map[string]string{
		"KEEP_ME":             "1",
		"TUNN_SSH":            "ssh -i k",
		"HERDR_SOCKET_PATH":   "/tmp/herdr.sock",
		"ZELLIJ":              "1",
		"ZELLIJ_SESSION_NAME": "work",
		"TERM":                "screen-256color",
		"SSH_TTY":             "/dev/pts/7",
	} {
		t.Setenv(k, v)
	}

	env := buildEnv([]string{"LANG=C.UTF-8"}, &ptyRequest{Term: "xterm-256color"}, "", nil)
	// os/exec uses the last value for a duplicate key, so record last-wins.
	effective := map[string]string{}
	counts := map[string]int{}
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		effective[k] = v
		counts[k]++
	}
	if effective["KEEP_ME"] != "1" {
		t.Fatalf("KEEP_ME dropped: %v", env)
	}
	if effective["LANG"] != "C.UTF-8" {
		t.Fatalf("caller's accepted env did not win: %q", effective["LANG"])
	}
	for _, k := range []string{"TUNN_SSH", "HERDR_SOCKET_PATH", "ZELLIJ", "ZELLIJ_SESSION_NAME",
		"SSH_TTY"} {
		if counts[k] != 0 {
			t.Errorf("%s leaked into child env", k)
		}
	}
	if effective["TERM"] != "xterm-256color" || counts["TERM"] != 1 {
		t.Errorf("TERM = %q (%d), want xterm-256color once", effective["TERM"], counts["TERM"])
	}
}

// fakeConn is an addrConn with fixed endpoints, standing in for a session's
// owning SSH connection.
type fakeConn struct{ remote, local net.Addr }

func (c fakeConn) RemoteAddr() net.Addr { return c.remote }
func (c fakeConn) LocalAddr() net.Addr  { return c.local }

// staticAddr is a net.Addr whose String is not host:port, like the "yamux:..."
// endpoint a relayed stream reports.
type staticAddr string

func (a staticAddr) Network() string { return "yamux" }
func (a staticAddr) String() string  { return string(a) }

// envOf returns the last value of name in env (os/exec's duplicate-key wins)
// and how many times it appears.
func envOf(env []string, name string) (string, int) {
	v, n := "", 0
	for _, kv := range env {
		if k, val, ok := strings.Cut(kv, "="); ok && k == name {
			v, n = val, n+1
		}
	}
	return v, n
}

// Every inner session — PTY shell and non-PTY exec alike — exports the standard
// OpenSSH SSH_CLIENT (3 fields) and SSH_CONNECTION (4 fields), carrying the
// connection's real endpoints. os/exec applies the last value for a duplicate
// key, so each must appear exactly once.
// Not parallel: mutates package-global terminfoDirs via withTerminfo.
func TestBuildEnvSSHClientRealAddr(t *testing.T) {
	withTerminfo(t, "xterm-256color")
	conn := fakeConn{
		remote: &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 54321},
		local:  &net.TCPAddr{IP: net.ParseIP("192.0.2.2"), Port: 22},
	}
	for _, tc := range []struct {
		name string
		p    *ptyRequest
	}{
		{"pty shell", &ptyRequest{Term: "xterm-256color"}},
		{"non-pty exec", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := buildEnv(nil, tc.p, "", conn)
			if got, n := envOf(env, "SSH_CLIENT"); got != "192.0.2.1 54321 22" || n != 1 {
				t.Errorf("SSH_CLIENT = %q (x%d), want \"192.0.2.1 54321 22\" once", got, n)
			}
			if got, n := envOf(env, "SSH_CONNECTION"); got != "192.0.2.1 54321 192.0.2.2 22" || n != 1 {
				t.Errorf("SSH_CONNECTION = %q (x%d), want \"192.0.2.1 54321 192.0.2.2 22\" once", got, n)
			}
		})
	}
}

// A relayed yamux stream or an in-memory pipe carries no IP:port endpoint, but
// both variables must still be set to valid OpenSSH-format values — that
// non-empty value is exactly what `if [ -n "$SSH_CONNECTION" ]` checks.
func TestBuildEnvSSHClientSentinel(t *testing.T) {
	t.Parallel()
	_, pipeEnd := net.Pipe()
	defer pipeEnd.Close()
	// remote: an in-memory pipe ("pipe"), local: a yamux stream endpoint.
	conn := fakeConn{remote: pipeEnd.LocalAddr(), local: staticAddr("yamux:1/stream:3")}

	env := buildEnv(nil, &ptyRequest{Term: "xterm-256color"}, "", conn)
	if got, n := envOf(env, "SSH_CLIENT"); got != "127.0.0.1 0 22" || n != 1 {
		t.Errorf("SSH_CLIENT = %q (x%d), want \"127.0.0.1 0 22\" once", got, n)
	}
	if got, n := envOf(env, "SSH_CONNECTION"); got != "127.0.0.1 0 127.0.0.1 22" || n != 1 {
		t.Errorf("SSH_CONNECTION = %q (x%d), want \"127.0.0.1 0 127.0.0.1 22\" once", got, n)
	}
}

// Without an owning SSH connection (a browser terminal) neither variable is
// exported, and the daemon's own inherited values are still dropped.
func TestBuildEnvSSHClientNilConn(t *testing.T) {
	t.Setenv("SSH_CLIENT", "203.0.113.9 1111 2222")
	t.Setenv("SSH_CONNECTION", "203.0.113.9 1111 10.0.0.1 2222")
	env := buildEnv(nil, nil, "", nil)
	for _, k := range []string{"SSH_CLIENT", "SSH_CONNECTION"} {
		if got, n := envOf(env, k); n != 0 {
			t.Errorf("%s = %q (x%d) with no SSH connection; want absent", k, got, n)
		}
	}
}

// A daemon started from an SSH shell inherits its parent's SSH_CLIENT and
// SSH_CONNECTION; those must be stripped and replaced by the session's own
// values, never duplicated or leaked.
func TestBuildEnvSSHClientStripsStale(t *testing.T) {
	t.Setenv("SSH_CLIENT", "203.0.113.9 1111 2222")
	t.Setenv("SSH_CONNECTION", "203.0.113.9 1111 10.0.0.1 2222")
	conn := fakeConn{
		remote: &net.TCPAddr{IP: net.ParseIP("198.51.100.7"), Port: 40000},
		local:  &net.TCPAddr{IP: net.ParseIP("198.51.100.8"), Port: 22},
	}
	env := buildEnv(nil, nil, "", conn)
	if got, n := envOf(env, "SSH_CLIENT"); got != "198.51.100.7 40000 22" || n != 1 {
		t.Errorf("SSH_CLIENT = %q (x%d), want the session's \"198.51.100.7 40000 22\" once", got, n)
	}
	if got, n := envOf(env, "SSH_CONNECTION"); got != "198.51.100.7 40000 198.51.100.8 22" || n != 1 {
		t.Errorf("SSH_CONNECTION = %q (x%d), want the session's \"198.51.100.7 40000 198.51.100.8 22\" once", got, n)
	}
	for _, kv := range env {
		if strings.Contains(kv, "203.0.113.9") {
			t.Errorf("daemon's own parent endpoint leaked: %q", kv)
		}
	}
}

// A v4-in-v6 endpoint is written as its unmapped IPv4 form, and an IPv6
// endpoint keeps its colon form, both OpenSSH-shaped.
func TestBuildEnvSSHClientAddrForms(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                 string
		remote, local        *net.TCPAddr
		wantClient, wantConn string
	}{
		{
			"v4-in-v6 unmapped",
			&net.TCPAddr{IP: net.ParseIP("::ffff:192.0.2.1"), Port: 54321},
			&net.TCPAddr{IP: net.ParseIP("::ffff:192.0.2.2"), Port: 22},
			"192.0.2.1 54321 22",
			"192.0.2.1 54321 192.0.2.2 22",
		},
		{
			"ipv6",
			&net.TCPAddr{IP: net.ParseIP("2001:db8::1"), Port: 54321},
			&net.TCPAddr{IP: net.ParseIP("2001:db8::2"), Port: 22},
			"2001:db8::1 54321 22",
			"2001:db8::1 54321 2001:db8::2 22",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := buildEnv(nil, nil, "", fakeConn{remote: tc.remote, local: tc.local})
			if got, _ := envOf(env, "SSH_CLIENT"); got != tc.wantClient {
				t.Errorf("SSH_CLIENT = %q, want %q", got, tc.wantClient)
			}
			if got, _ := envOf(env, "SSH_CONNECTION"); got != tc.wantConn {
				t.Errorf("SSH_CONNECTION = %q, want %q", got, tc.wantConn)
			}
		})
	}
}

// withTerminfo points the terminfo lookup at one directory for a test,
// holding an entry for each named type (in the subdirectory its first byte
// names). It keeps the test independent of the host's terminfo database.
func withTerminfo(t *testing.T, terms ...string) {
	t.Helper()
	dir := t.TempDir()
	for _, term := range terms {
		sub := filepath.Join(dir, string(term[0]))
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(sub, term), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	old := terminfoDirs
	terminfoDirs = func() []string { return []string{dir} }
	t.Cleanup(func() { terminfoDirs = old })
}

func TestResolveTerm(t *testing.T) {
	cases := []struct {
		name  string
		avail []string
		in    string
		want  string
	}{
		{"keeps_known", []string{"xterm-ghostty"}, "xterm-ghostty", "xterm-ghostty"},
		{"falls_back_to_256color", []string{"xterm-256color"}, "xterm-ghostty", "xterm-256color"},
		{"falls_back_to_xterm", []string{"xterm"}, "xterm-ghostty", "xterm"},
		{"passes_through_dumb", []string{"xterm-256color"}, "dumb", "dumb"},
		{"passes_through_empty", []string{"xterm-256color"}, "", ""},
		{"xterm_last_resort", nil, "wezterm", "xterm"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withTerminfo(t, tc.avail...)
			if got := resolveTerm(tc.in); got != tc.want {
				t.Errorf("resolveTerm(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// A type whose first byte is not alphanumeric is filed under a hex-named
// subdirectory; the lookup finds it there too.
func TestHasTerminfoHexSubdir(t *testing.T) {
	dir := t.TempDir()
	term := "@weird"
	seedFile(t, filepath.Join(dir, "40", term), "x")
	old := terminfoDirs
	terminfoDirs = func() []string { return []string{dir} }
	t.Cleanup(func() { terminfoDirs = old })
	if !hasTerminfo(term) {
		t.Errorf("hasTerminfo(%q) = false, want true", term)
	}
}

// The resolved type is what the child's environment carries.
func TestBuildEnvResolvesTerm(t *testing.T) {
	withTerminfo(t, "xterm-256color")
	env := buildEnv(nil, &ptyRequest{Term: "xterm-ghostty"}, "", nil)
	var got string
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok && k == "TERM" {
			got = v
		}
	}
	if got != "xterm-256color" {
		t.Errorf("child TERM = %q, want xterm-256color", got)
	}
}

// TUNN_RESUME_GRACE_TTL is parsed by the node (os.Getenv is forbidden under
// internal/x), so the env parsing — valid, trimmed, invalid, zero and negative
// values — is pinned here. Zero means "use listener/resume defaults".
func TestParseResumeGraceTTL(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want time.Duration
	}{
		{"unset", "", 0},
		{"valid_short", "2s", 2 * time.Second},
		{"valid_very_short", "100ms", 100 * time.Millisecond},
		{"valid_large", "10m", 10 * time.Minute},
		{"trimmed", " 2s ", 2 * time.Second},
		{"invalid_not-a-duration", "not-a-duration", 0},
		{"invalid_0s", "0s", 0},
		{"invalid_negative", "-2s", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TUNN_RESUME_GRACE_TTL", tc.raw)
			if got := parseResumeGraceTTL(); got != tc.want {
				t.Fatalf("parseResumeGraceTTL(%q) = %v, want %v", tc.raw, got, tc.want)
			}
		})
	}
}

// Without forwarding the node's own SSH_AUTH_SOCK is left alone; with it, the
// inherited socket is stripped so the forwarded one is the only one exported.
func TestBuildEnvAgentSock(t *testing.T) {
	const authSock = "SSH_AUTH_SOCK"
	t.Setenv(authSock, "/node/own/agent.sock")

	// value reports how many times SSH_AUTH_SOCK appears in env and its last
	// value (os/exec uses the last for a duplicate key).
	value := func(env []string) (int, string) {
		n, last := 0, ""
		for _, kv := range env {
			if k, v, ok := strings.Cut(kv, "="); ok && k == authSock {
				n++
				last = v
			}
		}
		return n, last
	}

	// No forwarding: the node's own value passes through untouched.
	if n, v := value(buildEnv(nil, nil, "", nil)); n != 1 || v != "/node/own/agent.sock" {
		t.Fatalf("without forwarding: %s x%d = %q; want the node's own once", authSock, n, v)
	}

	// Forwarding: exactly one, and it is the forwarded socket.
	if n, v := value(buildEnv(nil, nil, "/forwarded/agent.sock", nil)); n != 1 || v != "/forwarded/agent.sock" {
		t.Fatalf("with forwarding: %s x%d = %q; want the forwarded one once", authSock, n, v)
	}
}
