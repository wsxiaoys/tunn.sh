package node

import (
	"net"
	"strings"
	"testing"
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
		"TMUX":                "/tmp/tmux-0/default,1,0",
		"TMUX_PANE":           "%0",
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
		"TMUX", "TMUX_PANE", "SSH_TTY"} {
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
