package stun

import (
	"reflect"
	"testing"
)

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

// TestResolveLegs pins the pure ordered-leg derivation shared by the node,
// `tunn dial`, `tunn ping`, and `tunn netcheck`: default list, comma splitting
// and whitespace trimming, the "off" sentinel, loopback primary disable, and
// explicit > derived precedence.
func TestResolveLegs(t *testing.T) {
	t.Parallel()
	// Default: relay-derived primary + DefaultSecondaries in order.
	p, s := ResolveLegs(LegsConfig{RelayHost: "tunn.sh"})
	if p != "tunn.sh:3478" {
		t.Errorf("derived primary = %q, want tunn.sh:3478", p)
	}
	if !reflect.DeepEqual(s, DefaultSecondaries) {
		t.Errorf("derived secondaries = %v, want %v", s, DefaultSecondaries)
	}

	// Mutating the returned slice must not mutate DefaultSecondaries.
	s[0] = "mutated:3478"
	if DefaultSecondaries[0] == "mutated:3478" {
		t.Fatal("ResolveLegs returned alias to DefaultSecondaries")
	}

	// Explicit comma-separated list: trims whitespace, drops empties, preserves order.
	p, s = ResolveLegs(LegsConfig{
		Primary:   "1.2.3.4:3478",
		Secondary: " a.example:3478 , , b.example:3478,c.example:3478 ",
		RelayHost: "tunn.sh",
	})
	wantList := []string{"a.example:3478", "b.example:3478", "c.example:3478"}
	if p != "1.2.3.4:3478" || !reflect.DeepEqual(s, wantList) {
		t.Errorf("explicit list = (%q, %v), want (1.2.3.4:3478, %v)", p, s, wantList)
	}

	// Explicit "off" disables all secondaries.
	_, s = ResolveLegs(LegsConfig{Secondary: "off", RelayHost: "tunn.sh"})
	if len(s) != 0 {
		t.Errorf("explicit off secondaries = %v, want empty", s)
	}

	// Explicit "off" primary beats derived default.
	p, _ = ResolveLegs(LegsConfig{Primary: "off", RelayHost: "tunn.sh"})
	if p != "off" {
		t.Errorf("explicit off primary = %q, want off", p)
	}

	// Loopback relay disables primary but leaves default secondaries intact.
	p, s = ResolveLegs(LegsConfig{RelayHost: "127.0.0.1"})
	if p != "off" {
		t.Errorf("loopback primary = %q, want off", p)
	}
	if !reflect.DeepEqual(s, DefaultSecondaries) {
		t.Errorf("loopback secondaries = %v, want %v", s, DefaultSecondaries)
	}
}
