package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/node"
)

// A fresh run with no env resolves the three XDG buckets: the regenerable cache
// (unchanged location), the durable state dir and the data dir.
func TestDirsDefault(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("TUNN_CACHE", "")
	t.Setenv("TUNN_STATE", "")
	t.Setenv("TUNN_DATA", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")

	if got, want := cacheDir(), filepath.Join(home, ".cache", "tunn.sh"); got != want {
		t.Errorf("cacheDir() = %q, want %q", got, want)
	}
	if got, want := stateDir(), filepath.Join(home, ".local", "state", "tunn.sh"); got != want {
		t.Errorf("stateDir() = %q, want %q", got, want)
	}
	if got, want := dataDir(), filepath.Join(home, ".local", "share", "tunn.sh"); got != want {
		t.Errorf("dataDir() = %q, want %q", got, want)
	}
}

// Each env var wins over its XDG sibling, and an empty value is treated as
// unset (the same rule as TUNN_CACHE).
func TestDirsFromEnv(t *testing.T) {
	t.Setenv("TUNN_CACHE", "/c")
	t.Setenv("TUNN_STATE", "/s")
	t.Setenv("TUNN_DATA", "/d")
	t.Setenv("XDG_CACHE_HOME", "/xc")
	t.Setenv("XDG_STATE_HOME", "/xs")
	t.Setenv("XDG_DATA_HOME", "/xd")

	if got := cacheDir(); got != "/c" {
		t.Errorf("cacheDir() = %q, want /c", got)
	}
	if got := stateDir(); got != "/s" {
		t.Errorf("stateDir() = %q, want /s", got)
	}
	if got := dataDir(); got != "/d" {
		t.Errorf("dataDir() = %q, want /d", got)
	}
}

// Without TUNN_* the XDG_* variables drive the buckets.
func TestDirsXDG(t *testing.T) {
	t.Setenv("TUNN_CACHE", "")
	t.Setenv("TUNN_STATE", "")
	t.Setenv("TUNN_DATA", "")
	t.Setenv("XDG_CACHE_HOME", "/xc")
	t.Setenv("XDG_STATE_HOME", "/xs")
	t.Setenv("XDG_DATA_HOME", "/xd")

	if got := cacheDir(); got != filepath.Join("/xc", "tunn.sh") {
		t.Errorf("cacheDir() = %q", got)
	}
	if got := stateDir(); got != filepath.Join("/xs", "tunn.sh") {
		t.Errorf("stateDir() = %q", got)
	}
	if got := dataDir(); got != filepath.Join("/xd", "tunn.sh") {
		t.Errorf("dataDir() = %q", got)
	}
}

// With no resolvable home the data dir is empty (a node then advertises no
// uploads root) rather than a relative path.
func TestDataDirEmptyWithoutHome(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("TUNN_DATA", "")
	t.Setenv("XDG_DATA_HOME", "")
	if got := dataDir(); got != "" {
		t.Errorf("dataDir() = %q, want \"\"", got)
	}
}

// usage() must advertise both new verbs.
func TestUsageListsStatusAndDisconnect(t *testing.T) {
	var b strings.Builder
	usageTo(&b)
	out := b.String()
	for _, want := range []string{"tunn status [--json]", "tunn disconnect"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q:\n%s", want, out)
		}
	}
}

// statusEnv points every dir at a fresh temporary tree so `status` sees a
// machine where nothing is installed.
func statusEnv(t *testing.T) (home, state string) {
	t.Helper()
	home = t.TempDir()
	state = filepath.Join(home, "state")
	t.Setenv("HOME", home)
	t.Setenv("TUNN_STATE", state)
	t.Setenv("TUNN_CACHE", filepath.Join(home, "cache"))
	t.Setenv("TUNN_DATA", filepath.Join(home, "data"))
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("XDG_DATA_HOME", "")
	return home, state
}

// `tunn status` on a machine with nothing installed: exit 1, a "stopped"
// summary, and — crucially — no files created.
func TestStatusStopped(t *testing.T) {
	_, state := statusEnv(t)
	var out, errb strings.Builder
	if code := statusCmd(nil, &out, &errb); code != exitErr {
		t.Fatalf("status exit = %d, want %d (stderr %q)", code, exitErr, errb.String())
	}
	got := out.String()
	for _, want := range []string{"stopped", "mode:    none", filepath.Join(state, "daemon.log")} {
		if !strings.Contains(got, want) {
			t.Errorf("status output missing %q:\n%s", want, got)
		}
	}
	if !strings.Contains(got, "binary:  "+filepath.Join(filepath.Dir(state), "cache", "tunn")) {
		t.Errorf("status output missing the binary path:\n%s", got)
	}
	// Zero side effects: the state dir must not have been created.
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("status created the state dir (stat err = %v)", err)
	}
}

// `tunn status --json` emits one parseable object with the documented fields.
func TestStatusJSON(t *testing.T) {
	_, state := statusEnv(t)
	var out, errb strings.Builder
	if code := statusCmd([]string{"--json"}, &out, &errb); code != exitErr {
		t.Fatalf("status --json exit = %d, want %d", code, exitErr)
	}
	var st node.DaemonStatus
	if err := json.Unmarshal([]byte(out.String()), &st); err != nil {
		t.Fatalf("status --json is not one JSON object: %v\n%s", err, out.String())
	}
	if st.Running {
		t.Errorf("running = true on a fresh state dir")
	}
	if st.Mode != "none" {
		t.Errorf("mode = %q, want \"none\"", st.Mode)
	}
	if st.StateDir != state {
		t.Errorf("state_dir = %q, want %q", st.StateDir, state)
	}
}

// The human render of a running node with no readable status.json (an older
// daemon or one still connecting) names the pid, mode (with its unit path), log
// and binary.
func TestWriteStatusRunningFallback(t *testing.T) {
	var b strings.Builder
	writeStatus(&b, node.DaemonStatus{
		Running:  true,
		PID:      4242,
		Mode:     "systemd",
		UnitPath: "/home/u/.config/systemd/user/tunn.service",
		LogPath:  "/home/u/.local/state/tunn.sh/daemon.log",
		Binary:   "/home/u/.cache/tunn.sh/tunn",
	})
	got := b.String()
	for _, want := range []string{
		"tunn node: running (pid 4242)",
		"mode:    systemd (/home/u/.config/systemd/user/tunn.service)",
		"log:     /home/u/.local/state/tunn.sh/daemon.log",
		"binary:  /home/u/.cache/tunn.sh/tunn",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status output missing %q:\n%s", want, got)
		}
	}
}

// A connected node renders the live identity, relay, direct path, shell, mode
// (with unit path) and uptime.
func TestWriteStatusConnected(t *testing.T) {
	reach := true
	since := time.Now().Add(-(3*24*time.Hour + 4*time.Hour))
	var b strings.Builder
	writeStatus(&b, node.DaemonStatus{
		Running:    true,
		PID:        48210,
		State:      "connected",
		Room:       "amber-fox-42",
		Node:       "macbook",
		Reachable:  &reach,
		Relay:      "tunn.sh",
		Transport:  ":22",
		NAT:        "cone",
		DirectPort: 54321,
		Candidates: 3,
		Shell:      "herdr",
		Since:      &since,
		Mode:       "launchd",
		UnitPath:   "/Users/mzh/Library/LaunchAgents/sh.tunn.client.plist",
		LogPath:    "/Users/mzh/.local/state/tunn.sh/daemon.log",
		Binary:     "/Users/mzh/.cache/tunn.sh/tunn",
	})
	got := b.String()
	for _, want := range []string{
		"tunn node: connected (pid 48210 · up 3d 4h)",
		"node:    macbook · room amber-fox-42 · shared",
		"relay:   tunn.sh (:22)",
		"direct:  cone · udp :54321 (3 candidates)",
		"shell:   herdr",
		"mode:    launchd (/Users/mzh/Library/LaunchAgents/sh.tunn.client.plist)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status output missing %q:\n%s", want, got)
		}
	}
}

// An isolated node (Reachable false) reads "isolated", and an empty shell omits
// the shell line entirely.
func TestWriteStatusConnectedIsolatedNoShell(t *testing.T) {
	reach := false
	var b strings.Builder
	writeStatus(&b, node.DaemonStatus{
		Running:   true,
		PID:       7,
		State:     "connected",
		Room:      "quiet-owl-1",
		Node:      "workstation-a",
		Reachable: &reach,
		Relay:     "tunn.sh",
		Transport: ":443 fallback",
		Mode:      "detached",
	})
	got := b.String()
	if !strings.Contains(got, "node:    workstation-a · room quiet-owl-1 · isolated") {
		t.Errorf("isolated node line missing:\n%s", got)
	}
	if strings.Contains(got, "shell:") {
		t.Errorf("empty shell must be omitted:\n%s", got)
	}
	// No NAT and no direct port: the direct line is omitted.
	if strings.Contains(got, "direct:") {
		t.Errorf("direct line must be omitted when NAT and port are empty:\n%s", got)
	}
}

// A reconnecting node renders the last error, the transport it is retrying and
// the retry delay.
func TestWriteStatusReconnecting(t *testing.T) {
	var b strings.Builder
	writeStatus(&b, node.DaemonStatus{
		Running:   true,
		PID:       48210,
		State:     "reconnecting",
		Relay:     "tunn.sh",
		Transport: ":443 fallback",
		LastError: "ssh: exit status 255 (connection timed out)",
		RetryIn:   "8s",
		Mode:      "detached",
		LogPath:   "/opt/data/.local/state/tunn.sh/daemon.log",
		Binary:    "/opt/data/.cache/tunn.sh/tunn",
	})
	got := b.String()
	for _, want := range []string{
		"tunn node: reconnecting (pid 48210 · retrying in 8s)",
		"error:   ssh: exit status 255 (connection timed out)",
		"relay:   tunn.sh (:443 fallback)",
		"mode:    detached",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status output missing %q:\n%s", want, got)
		}
	}
}

// A stopped node reads "stopped".
func TestWriteStatusStopped(t *testing.T) {
	var b strings.Builder
	writeStatus(&b, node.DaemonStatus{Running: false, Mode: "none"})
	if got := b.String(); !strings.Contains(got, "tunn node: stopped") {
		t.Errorf("stopped render = %q", got)
	}
}

// --json encodes the live fields when connected, and omits them when stopped.
func TestStatusJSONLiveFields(t *testing.T) {
	reach := true
	since := time.Now()
	b, err := json.Marshal(node.DaemonStatus{
		Running:   true,
		PID:       48210,
		State:     "connected",
		Room:      "amber-fox-42",
		Node:      "macbook",
		Reachable: &reach,
		Relay:     "tunn.sh",
		Transport: ":22",
		Since:     &since,
	})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, want := range []string{`"state":"connected"`, `"room":"amber-fox-42"`, `"reachable":true`, `"since":`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("live JSON missing %q: %s", want, b)
		}
	}

	// A stopped/not-running status omits the live fields entirely, including
	// the pointer-backed reachable/since.
	b, err = json.Marshal(node.DaemonStatus{Running: false, Mode: "none"})
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, absent := range []string{`"state"`, `"reachable"`, `"since"`} {
		if strings.Contains(string(b), absent) {
			t.Errorf("stopped JSON should omit %q: %s", absent, b)
		}
	}
}
