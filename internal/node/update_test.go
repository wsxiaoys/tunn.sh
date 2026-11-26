package node

import (
	"strings"
	"testing"
)

func TestSelfBuildIsSha256(t *testing.T) {
	sum := selfBuild()
	if len(sum) != 64 || strings.Trim(sum, "0123456789abcdef") != "" {
		t.Fatalf("selfBuild() = %q, want 64 hex chars", sum)
	}
}

func TestUpgradeAvailable(t *testing.T) {
	saved := selfBuild
	t.Cleanup(func() { selfBuild = saved })
	selfBuild = func() string { return "aaaa" }

	t.Setenv(daemonEnv, "1")
	if !upgradeAvailable("bbbb") {
		t.Error("a daemon should upgrade when the served build differs")
	}
	if upgradeAvailable("aaaa") {
		t.Error("a matching build must not upgrade")
	}
	if upgradeAvailable("") {
		t.Error("no served build must not upgrade")
	}
	t.Setenv(daemonEnv, "")
	if upgradeAvailable("bbbb") {
		t.Error("a foreground connect must never upgrade itself")
	}
}

func TestReinstallCommand(t *testing.T) {
	for _, c := range []struct {
		cfg  Config
		want string
	}{
		{Config{SSH: []string{"ssh", "-i", "/k k"}, Server: "tunn.sh"},
			`'ssh' '-i' '/k k' 'tunn.sh' 'connect' '--daemon' | sh`},
		{Config{SSH: []string{"ssh"}, Server: "tunn.sh", Shell: "herdr"},
			`'ssh' 'tunn.sh' 'connect' '--daemon' '--shell' 'herdr' | sh`},
		{Config{SSH: []string{"ssh"}, Server: "tunn.sh", Shell: "herdr --session work"},
			`'ssh' 'tunn.sh' 'connect' '--daemon' '--shell' 'herdr --session work' | sh`},
	} {
		if got := reinstallCommand(c.cfg); got != c.want {
			t.Errorf("reinstallCommand = %s, want %s", got, c.want)
		}
	}
}

func TestShQuote(t *testing.T) {
	for in, want := range map[string]string{
		"ssh":          "'ssh'",
		"a b":          "'a b'",
		"it's":         `'it'\''s'`,
		"/usr/bin/ssh": "'/usr/bin/ssh'",
	} {
		if got := shQuote(in); got != want {
			t.Errorf("shQuote(%q) = %s, want %s", in, got, want)
		}
	}
}
