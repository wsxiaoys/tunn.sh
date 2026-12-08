package stun

import "testing"

// TestResolveEnv pins the precedence explicit > env > default, including the
// case where the environment carries a disable sentinel: "off" must win over a
// non-empty default rather than being replaced by it.
func TestResolveEnv(t *testing.T) {
	t.Setenv(EnvPrimary, "9.9.9.9:3478")

	if got := ResolveEnv("1.2.3.4:3478", EnvPrimary, "fallback:3478"); got != "1.2.3.4:3478" {
		t.Errorf("explicit wins: got %q", got)
	}
	if got := ResolveEnv("", EnvPrimary, "fallback:3478"); got != "9.9.9.9:3478" {
		t.Errorf("env beats default: got %q", got)
	}
	if got := ResolveEnv("", EnvSecondary, "fallback:3478"); got != "fallback:3478" {
		t.Errorf("default when env unset: got %q", got)
	}
	if got := ResolveEnv("", EnvSecondary, ""); got != "" {
		t.Errorf("empty default passes through: got %q", got)
	}

	// An env disable sentinel overrides the derived default.
	t.Setenv(EnvPrimary, "off")
	if got := ResolveEnv("", EnvPrimary, "relay:3478"); got != "off" {
		t.Errorf("off sentinel wins over default: got %q", got)
	}
}

// TestPrimaryDefault pins the relay-derived primary: "<host>:3478" for a routable
// relay, "off" for an empty or loopback one.
func TestPrimaryDefault(t *testing.T) {
	t.Parallel()
	cases := []struct{ host, want string }{
		{"tunn.sh", "tunn.sh:3478"},
		{"edge.example.net", "edge.example.net:3478"},
		{"127.0.0.1", "off"},
		{"localhost", "off"},
		{"::1", "off"},
		{"", "off"},
	}
	for _, c := range cases {
		if got := PrimaryDefault(c.host); got != c.want {
			t.Errorf("PrimaryDefault(%q) = %q, want %q", c.host, got, c.want)
		}
	}
}

// TestIsLoopbackHost pins loopback detection for the names and literals a caller
// might hand us.
func TestIsLoopbackHost(t *testing.T) {
	t.Parallel()
	for _, host := range []string{"localhost", "127.0.0.1", "127.1.2.3", "::1"} {
		if !IsLoopbackHost(host) {
			t.Errorf("IsLoopbackHost(%q) = false, want true", host)
		}
	}
	for _, host := range []string{"", "tunn.sh", "10.0.0.1", "2001:db8::1"} {
		if IsLoopbackHost(host) {
			t.Errorf("IsLoopbackHost(%q) = true, want false", host)
		}
	}
}

// TestServer covers the single-address resolver both call sites use: the derived
// default depends on which half of the pair envKey names.
func TestServer(t *testing.T) {
	// Primary: default is the relay host at :3478.
	if got := Server("", EnvPrimary, "tunn.sh"); got != "tunn.sh:3478" {
		t.Errorf("primary default = %q, want tunn.sh:3478", got)
	}
	if got := Server("", EnvPrimary, "127.0.0.1"); got != "off" {
		t.Errorf("loopback primary default = %q, want off", got)
	}
	if got := Server("", EnvPrimary, ""); got != "off" {
		t.Errorf("empty-relay primary default = %q, want off", got)
	}

	// Secondary: default is the public server, regardless of the relay.
	if got := Server("", EnvSecondary, "tunn.sh"); got != DefaultSecondary {
		t.Errorf("secondary default = %q, want %q", got, DefaultSecondary)
	}
	if got := Server("", EnvSecondary, "127.0.0.1"); got != DefaultSecondary {
		t.Errorf("secondary default ignores a loopback relay: got %q", got)
	}

	// Explicit wins for both halves.
	if got := Server("1.2.3.4:3478", EnvPrimary, "tunn.sh"); got != "1.2.3.4:3478" {
		t.Errorf("explicit primary = %q", got)
	}
	if got := Server("5.6.7.8:3478", EnvSecondary, "tunn.sh"); got != "5.6.7.8:3478" {
		t.Errorf("explicit secondary = %q", got)
	}

	// Env overrides the default.
	t.Setenv(EnvPrimary, "9.9.9.9:3478")
	if got := Server("", EnvPrimary, "tunn.sh"); got != "9.9.9.9:3478" {
		t.Errorf("env primary = %q", got)
	}
}

// TestResolvePair pins the pair derivation the node shares: both halves resolve
// with their own precedence, and the explicit overrides beat the environment.
func TestResolvePair(t *testing.T) {
	p, s := ResolvePair(PairConfig{RelayHost: "tunn.sh"})
	if p != "tunn.sh:3478" {
		t.Errorf("derived primary = %q, want tunn.sh:3478", p)
	}
	if s != DefaultSecondary {
		t.Errorf("derived secondary = %q, want %q", s, DefaultSecondary)
	}

	p, s = ResolvePair(PairConfig{Primary: "1.2.3.4:3478", Secondary: "5.6.7.8:3478", RelayHost: "tunn.sh"})
	if p != "1.2.3.4:3478" || s != "5.6.7.8:3478" {
		t.Errorf("explicit pair = (%q, %q)", p, s)
	}

	// A loopback relay disables the primary but leaves the secondary public.
	p, s = ResolvePair(PairConfig{RelayHost: "127.0.0.1"})
	if p != "off" {
		t.Errorf("loopback primary = %q, want off", p)
	}
	if s != DefaultSecondary {
		t.Errorf("loopback secondary = %q, want %q", s, DefaultSecondary)
	}

	// The environment overrides the derived defaults.
	t.Setenv(EnvPrimary, "9.9.9.9:3478")
	t.Setenv(EnvSecondary, "off")
	p, s = ResolvePair(PairConfig{RelayHost: "tunn.sh"})
	if p != "9.9.9.9:3478" {
		t.Errorf("env primary = %q", p)
	}
	if s != "off" {
		t.Errorf("env secondary sentinel = %q, want off", s)
	}
}
