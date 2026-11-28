package node

import (
	"strings"
	"testing"
	"time"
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

// A clean exit from the bootstrapper does NOT mean this process was replaced:
// `connect --daemon` only rewrites the unit and exits 0. The loop must retry
// rather than go stale on the old build (the macOS daemon bug).
func TestReinstallLoopRetriesCleanExit(t *testing.T) {
	done := make(chan struct{})
	var runs int
	var retries []error
	var waits []time.Duration
	run := func() error {
		runs++
		if runs == 3 {
			close(done)
		}
		return nil // clean exit: nothing replaced us
	}
	reinstallLoop(done, run,
		func(err error, d time.Duration) { retries = append(retries, err); waits = append(waits, d) },
		func(time.Duration) {})

	if runs != 3 {
		t.Fatalf("ran %d times, want 3: a clean exit must be retried", runs)
	}
	if len(retries) != 2 {
		t.Fatalf("retried %d times, want 2", len(retries))
	}
	for i, err := range retries {
		if err != nil {
			t.Errorf("retry %d: got %v, want nil (a clean exit is not success)", i, err)
		}
	}
	if waits[0] != 2*time.Second || waits[1] != 4*time.Second {
		t.Errorf("backoff = %v, want [2s 4s]", waits)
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
