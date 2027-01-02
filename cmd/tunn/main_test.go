//go:build unix

package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/node"
	"tunn.sh/internal/prefs"
	"tunn.sh/internal/ssh443"
)

// usage() must advertise both new verbs.
func TestUsageListsStatusAndDisconnect(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	usageTo(&b)
	out := b.String()
	for _, want := range []string{"tunn status [--json]", "tunn disconnect"} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q:\n%s", want, out)
		}
	}
}

// `tunn status` on a machine with nothing installed: exit 1, a "stopped"
// summary, and — crucially — no files created.
func TestStatusStopped(t *testing.T) {
	_, state := statusEnv(t)
	withAppDeps(t).FetchUpStatus = func(string) ([]byte, bool) { return nil, false }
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
	withAppDeps(t).FetchUpStatus = func(string) ([]byte, bool) { return nil, false }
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

// The human render of a running node with no readable daemon.json (an older
// daemon or one still connecting) names the pid, mode (with its unit path), log
// and binary.
func TestWriteStatusRunningFallback(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	since := time.Now().Add(-(3*24*time.Hour + 4*time.Hour))
	var b strings.Builder
	writeStatus(&b, node.DaemonStatus{
		Running:    true,
		PID:        48210,
		State:      "connected",
		Room:       "amber-fox-42",
		Node:       "macbook",
		Relay:      "tunn.sh",
		Transport:  ":22",
		NAT:        "cone",
		DirectPort: 54321,
		Candidates: 3,
		Shell:      "herdr",
		Since:      &since,
		Mode:       "launchd",
		UnitPath:   "/Users/dev/Library/LaunchAgents/sh.tunn.client.plist",
		LogPath:    "/Users/dev/.local/state/tunn.sh/daemon.log",
		Binary:     "/Users/dev/.cache/tunn.sh/tunn",
	})
	got := b.String()
	for _, want := range []string{
		"tunn node: connected (pid 48210 · up 3d 4h)",
		"node:    macbook · room amber-fox-42",
		"relay:   tunn.sh (:22)",
		"direct:  cone · udp :54321 (3 candidates)",
		"shell:   herdr",
		"mode:    launchd (/Users/dev/Library/LaunchAgents/sh.tunn.client.plist)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("status output missing %q:\n%s", want, got)
		}
	}
}

// An empty shell omits the shell line entirely, and empty NAT/direct port omit
// the direct line.
func TestWriteStatusConnectedNoShell(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	writeStatus(&b, node.DaemonStatus{
		Running:   true,
		PID:       7,
		State:     "connected",
		Room:      "quiet-owl-1",
		Node:      "workstation-a",
		Relay:     "tunn.sh",
		Transport: ":443 fallback",
		Mode:      "detached",
	})
	got := b.String()
	if !strings.Contains(got, "node:    workstation-a · room quiet-owl-1") {
		t.Errorf("node line missing:\n%s", got)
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
	t.Parallel()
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

// Reconnecting status adds a hint line when the resolved identity key is
// encrypted and unavailable in ssh-agent, and leaves output unchanged for an
// unencrypted key.
func TestWriteStatusReconnectingIdentityHint(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("secret"))
	if err != nil {
		t.Fatal(err)
	}
	plainBlock, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	encKey := filepath.Join(dir, "id_enc")
	plainKey := filepath.Join(dir, "id_plain")
	if err := os.WriteFile(encKey, pem.EncodeToMemory(encBlock), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plainKey, pem.EncodeToMemory(plainBlock), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name     string
		keyPath  string
		wantHint bool
	}{
		{name: "encrypted key prints hint", keyPath: encKey, wantHint: true},
		{name: "unencrypted key omits hint", keyPath: plainKey, wantHint: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("SSH_AUTH_SOCK", "")
			t.Setenv("TUNN_SSH", "ssh -i "+tc.keyPath)

			var b strings.Builder
			writeStatus(&b, node.DaemonStatus{
				Running:   true,
				PID:       48210,
				State:     "reconnecting",
				Relay:     "tunn.sh",
				Transport: ":22",
				LastError: "ssh: exit status 255",
				RetryIn:   "8s",
				Mode:      "detached",
				LogPath:   "/opt/data/.local/state/tunn.sh/daemon.log",
				Binary:    "/opt/data/.cache/tunn.sh/tunn",
			})
			got := b.String()
			wantLine := "  hint:    " + (&ssh443.PassphraseProtectedError{Path: tc.keyPath}).Error()
			if tc.wantHint {
				if !strings.Contains(got, wantLine) {
					t.Errorf("status output missing hint line %q:\n%s", wantLine, got)
				}
			} else {
				if strings.Contains(got, "hint:") {
					t.Errorf("status output unexpectedly contained hint:\n%s", got)
				}
			}
		})
	}
}

// A stopped node reads "stopped".
func TestWriteStatusStopped(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	writeStatus(&b, node.DaemonStatus{Running: false, Mode: "none"})
	if got := b.String(); !strings.Contains(got, "tunn node: stopped") {
		t.Errorf("stopped render = %q", got)
	}
}

// writeLog puts a synthetic daemon log with n numbered lines under state.
func writeLog(t *testing.T, state string, n int) string {
	t.Helper()
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&b, "line %03d\n", i)
	}
	path := filepath.Join(state, "daemon.log")
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// numberedLines renders the "line NNN" lines for i in [from, to].
func numberedLines(from, to int) string {
	var b strings.Builder
	for i := from; i <= to; i++ {
		fmt.Fprintf(&b, "line %03d\n", i)
	}
	return b.String()
}

// `tunn logs -n 10` prints exactly the trailing 10 lines of the daemon log.
func TestLogsTailLastN(t *testing.T) {
	_, state := statusEnv(t)
	writeLog(t, state, 100)
	var out, errb strings.Builder
	if code := logsCmd(context.Background(), []string{"-n", "10"}, &out, &errb); code != 0 {
		t.Fatalf("logs exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if want := numberedLines(91, 100); out.String() != want {
		t.Errorf("logs -n 10 =\n%q\nwant\n%q", out.String(), want)
	}
}

// `-n` larger than the file prints every line.
func TestLogsTailAllWhenNExceeds(t *testing.T) {
	_, state := statusEnv(t)
	writeLog(t, state, 100)
	var out, errb strings.Builder
	if code := logsCmd(context.Background(), []string{"-n", "200"}, &out, &errb); code != 0 {
		t.Fatalf("logs exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if want := numberedLines(1, 100); out.String() != want {
		t.Errorf("logs -n 200 =\n%q\nwant\n%q", out.String(), want)
	}
}

// The default -n is 50: 100 lines in, the last 50 out.
func TestLogsDefaultN(t *testing.T) {
	_, state := statusEnv(t)
	writeLog(t, state, 100)
	var out, errb strings.Builder
	if code := logsCmd(context.Background(), nil, &out, &errb); code != 0 {
		t.Fatalf("logs exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if want := numberedLines(51, 100); out.String() != want {
		t.Errorf("logs (default) =\n%q\nwant\n%q", out.String(), want)
	}
}

// A missing log on a non-systemd host is a clear error and creates no files.
func TestLogsMissingLog(t *testing.T) {
	_, state := statusEnv(t)
	var out, errb strings.Builder
	if code := logsCmd(context.Background(), nil, &out, &errb); code != exitErr {
		t.Fatalf("logs exit = %d, want %d", code, exitErr)
	}
	if got := errb.String(); !strings.Contains(got, "no daemon log at") || !strings.Contains(got, filepath.Join(state, "daemon.log")) {
		t.Errorf("stderr = %q", got)
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	if _, err := os.Stat(state); !os.IsNotExist(err) {
		t.Errorf("logs created the state dir (stat err = %v)", err)
	}
}

// Bad -n or an unexpected positional is a usage error.
func TestLogsUsage(t *testing.T) {
	statusEnv(t)
	for _, args := range [][]string{{"-n", "0"}, {"-n", "-5"}, {"extra"}, {"-n", "10", "extra"}} {
		var out, errb strings.Builder
		if code := logsCmd(context.Background(), args, &out, &errb); code != exitUsage {
			t.Errorf("logs %v exit = %d, want %d", args, code, exitUsage)
		}
		if !strings.Contains(errb.String(), "usage: tunn logs [-f] [-n N]") {
			t.Errorf("logs %v stderr = %q", args, errb.String())
		}
	}
}

// On a systemd install the routing goes to the injected journalctl seam with
// the exact arguments, and -f appends the follow flag.
func TestLogsSystemdUsesJournalctl(t *testing.T) {
	home, _ := statusEnv(t)
	unit := filepath.Join(home, ".config", "systemd", "user", "tunn.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	withAppDeps(t)
	var got []string
	appDeps.RunJournalctl = func(_ context.Context, args []string, _, _ io.Writer) error {
		got = append([]string(nil), args...)
		return nil
	}

	var out, errb strings.Builder
	if code := logsCmd(context.Background(), []string{"-n", "25"}, &out, &errb); code != 0 {
		t.Fatalf("logs exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	want := []string{"--user", "-u", "tunn", "-n", "25", "--no-pager"}
	if !slices.Equal(got, want) {
		t.Errorf("journalctl args = %v, want %v", got, want)
	}

	got = nil
	if code := logsCmd(context.Background(), []string{"-n", "25", "-f"}, &out, &errb); code != 0 {
		t.Fatalf("logs -f exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if wantF := append(append([]string(nil), want...), "-f"); !slices.Equal(got, wantF) {
		t.Errorf("journalctl -f args = %v, want %v", got, wantF)
	}
}

// On a systemd install with a non-empty daemon.log (stopped daemon), `tunn logs`
// prefers daemon.log over journalctl — for one-shot tailing, subsystem filters
// (--node/--device/--expose), and -f follow mode.
func TestLogsSystemdPrefersNonEmptyDaemonLog(t *testing.T) {
	home, state := statusEnv(t)
	unit := filepath.Join(home, ".config", "systemd", "user", "tunn.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(state, "daemon.log")
	content := strings.Join([]string{
		"2026/01/01 00:00:01 [node] node started",
		"2026/01/01 00:00:02 [device] device listening",
		"2026/01/01 00:00:03 [expose] expose ready",
		"2026/01/01 00:00:04 [node] fatal: auth revoked",
	}, "\n") + "\n"
	if err := os.WriteFile(logPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}

	withAppDeps(t)
	journalCalls := 0
	appDeps.RunJournalctl = func(_ context.Context, _ []string, _, _ io.Writer) error {
		journalCalls++
		return nil
	}

	// Plain tail reads daemon.log without calling journalctl.
	var out, errb strings.Builder
	if code := logsCmd(context.Background(), []string{"-n", "2"}, &out, &errb); code != 0 {
		t.Fatalf("logs -n 2 exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	wantTail := "2026/01/01 00:00:03 [expose] expose ready\n2026/01/01 00:00:04 [node] fatal: auth revoked\n"
	if out.String() != wantTail {
		t.Errorf("logs -n 2 = %q, want %q", out.String(), wantTail)
	}

	// Subsystem filters (--node, --device, --expose) filter daemon.log lines.
	filterCases := []struct {
		flag string
		want string
	}{
		{"--node", "2026/01/01 00:00:01 [node] node started\n2026/01/01 00:00:04 [node] fatal: auth revoked\n"},
		{"--device", "2026/01/01 00:00:02 [device] device listening\n"},
		{"--expose", "2026/01/01 00:00:03 [expose] expose ready\n"},
	}
	for _, tc := range filterCases {
		out.Reset()
		errb.Reset()
		if code := logsCmd(context.Background(), []string{tc.flag, "-n", "50"}, &out, &errb); code != 0 {
			t.Fatalf("logs %s exit = %d, want 0 (stderr %q)", tc.flag, code, errb.String())
		}
		if out.String() != tc.want {
			t.Errorf("logs %s = %q, want %q", tc.flag, out.String(), tc.want)
		}
	}

	// -f follows daemon.log (including newly appended lines) without calling journalctl.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var followOut syncBuffer
	done := make(chan int, 1)
	go func() {
		var fe strings.Builder
		done <- logsCmd(ctx, []string{"-f", "--node"}, &followOut, &fe)
	}()
	waitFor(t, func() bool { return strings.Contains(followOut.String(), "fatal: auth revoked") })

	f, err := os.OpenFile(logPath, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("2026/01/01 00:00:05 [device] ignored\n2026/01/01 00:00:06 [node] reconnected\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	waitFor(t, func() bool { return strings.Contains(followOut.String(), "reconnected") })
	if strings.Contains(followOut.String(), "[device]") {
		t.Errorf("logs -f --node leaked device line: %q", followOut.String())
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("logs -f exit = %d, want 0", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("logs -f did not return after context cancel")
	}

	if journalCalls != 0 {
		t.Errorf("RunJournalctl called %d times with non-empty daemon.log, want 0", journalCalls)
	}
}

// On a systemd install with an existing 0-byte daemon.log, `tunn logs` falls
// back to journalctl so early startup failures before anything is logged remain
// visible.
func TestLogsSystemdEmptyDaemonLogFallsBackToJournalctl(t *testing.T) {
	home, state := statusEnv(t)
	unit := filepath.Join(home, ".config", "systemd", "user", "tunn.service")
	if err := os.MkdirAll(filepath.Dir(unit), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("[Unit]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "daemon.log"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	withAppDeps(t)
	var got []string
	appDeps.RunJournalctl = func(_ context.Context, args []string, _, _ io.Writer) error {
		got = append([]string(nil), args...)
		return nil
	}

	var out, errb strings.Builder
	if code := logsCmd(context.Background(), []string{"-n", "25"}, &out, &errb); code != 0 {
		t.Fatalf("logs exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	want := []string{"--user", "-u", "tunn", "-n", "25", "--no-pager"}
	if !slices.Equal(got, want) {
		t.Errorf("journalctl args = %v, want %v", got, want)
	}
}

// On a non-systemd host an existing 0-byte daemon.log still succeeds via
// tailLog rather than reporting a missing-log error.
func TestLogsNonSystemdEmptyDaemonLogSucceeds(t *testing.T) {
	_, state := statusEnv(t)
	if err := os.MkdirAll(state, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(state, "daemon.log"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	var out, errb strings.Builder
	if code := logsCmd(context.Background(), nil, &out, &errb); code != 0 {
		t.Fatalf("logs exit = %d, want 0 (stderr %q)", code, errb.String())
	}
	if out.Len() != 0 {
		t.Errorf("stdout = %q, want empty", out.String())
	}
	if errb.Len() != 0 {
		t.Errorf("stderr = %q, want empty", errb.String())
	}
}

// -f streams lines appended after the initial tail and returns 0 on cancel.
func TestLogsFollow(t *testing.T) {
	_, state := statusEnv(t)
	path := writeLog(t, state, 3)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out syncBuffer
	done := make(chan int, 1)
	go func() {
		var errb strings.Builder
		done <- logsCmd(ctx, []string{"-f"}, &out, &errb)
	}()
	waitFor(t, func() bool { return strings.Contains(out.String(), "line 003") })

	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("line 004\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	waitFor(t, func() bool { return strings.Contains(out.String(), "line 004") })

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("logs -f exit = %d, want 0", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("logs -f did not return after context cancel")
	}
}

// `tunn logs -f` follows the daemon log across the node's own rotation: the
// fresh generation starts below the follower's offset, which is the "the file
// shrank, re-read it from the start" path followLog already handles.
func TestLogsFollowAcrossRotation(t *testing.T) {
	_, state := statusEnv(t)
	path := writeLog(t, state, 3)

	rl, err := node.OpenRotatingLog(path, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer rl.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var out syncBuffer
	done := make(chan int, 1)
	go func() {
		var errb strings.Builder
		done <- logsCmd(ctx, []string{"-f"}, &out, &errb)
	}()
	waitFor(t, func() bool { return strings.Contains(out.String(), "line 003") })

	// Enough 9-byte lines to cross the 64-byte cap and rotate at least once.
	for i := 4; i <= 12; i++ {
		if _, err := fmt.Fprintf(rl, "line %03d\n", i); err != nil {
			t.Fatal(err)
		}
	}
	waitFor(t, func() bool { return strings.Contains(out.String(), "line 012") })
	if _, err := os.Stat(path + ".1"); err != nil {
		t.Fatalf("the log never rotated: %v", err)
	}
	if got := out.String(); !strings.Contains(got, "line 003") {
		t.Errorf("the follower dropped the pre-rotation tail: %q", got)
	}

	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("logs -f exit = %d, want 0", code)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("logs -f did not return after context cancel")
	}
}

// usageTo advertises --relay as optional (bracketed) for every subcommand that
// defaults it, matching netcheck and ping.
func TestUsageRelayOptional(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	usageTo(&b)
	out := b.String()
	for _, want := range []string{
		"tunn connect [--relay <host[:port]>] [-f|--foreground]",
		"tunn disconnect",
		"tunn dial [--relay <host[:port]>]",
		"tunn netcheck [--relay <host[:port]>]",
		"tunn ping [--relay <host[:port]>]",
		"tunn extension <install|upgrade|list|enable|disable|remove|run>",
		"--extension <name>",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("usage missing %q:\n%s", want, out)
		}
	}
	// No subcommand may still show --relay as a required (unbracketed) argument,
	// and no hidden `_` verb may appear in usageTo.
	for _, bad := range []string{
		"connect --relay <host[:port]>",
		"dial --relay <host[:port]>",
		"tunn ext ",
		"--ext <name>",
	} {
		if strings.Contains(out, bad) {
			t.Errorf("usage still shows --relay as required (%q):\n%s", bad, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "tunn" && strings.HasPrefix(fields[1], "_") {
			t.Errorf("usage must not list hidden verb %q:\n%s", fields[1], out)
		}
	}
}

// A subcommand's usage block lists its usage line and each flag, with a single
// dash for one-character flags and a double dash for longer ones.
func TestSubcommandUsageBlocks(t *testing.T) {
	statusEnv(t)
	var out, errb strings.Builder
	if code := statusCmd([]string{"-h"}, &out, &errb); code != 0 {
		t.Fatalf("status -h exit = %d, want 0", code)
	}
	for _, want := range []string{"usage: tunn status [--json]", "  --json", "print the status as one JSON object"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("status usage missing %q:\n%s", want, errb.String())
		}
	}

	out.Reset()
	errb.Reset()
	if code := logsCmd(context.Background(), []string{"-h"}, &out, &errb); code != 0 {
		t.Fatalf("logs -h exit = %d, want 0", code)
	}
	for _, want := range []string{"usage: tunn logs [-f] [-n N]", "  -f", "  -n"} {
		if !strings.Contains(errb.String(), want) {
			t.Errorf("logs usage missing %q:\n%s", want, errb.String())
		}
	}
}

// `-h`/`--help` on a subcommand's flag set is a clean exit 0 (no os.Exit), and
// an unknown flag is a usage error (2) — all without exiting the test process.
func TestSubcommandHelpAndBadFlag(t *testing.T) {
	statusEnv(t)
	cases := []struct {
		name string
		want string // the subcommand's usage line, echoed on a bad flag
		run  func(args []string, out, errb *strings.Builder) int
	}{
		{"status", usageStatus, func(args []string, out, errb *strings.Builder) int {
			return statusCmd(args, out, errb)
		}},
		{"disconnect", usageDisconnect, func(args []string, out, errb *strings.Builder) int {
			return disconnectCmd(args, errb)
		}},
		{"logs", usageLogs, func(args []string, out, errb *strings.Builder) int {
			return logsCmd(context.Background(), args, out, errb)
		}},
	}
	for _, tc := range cases {
		for _, help := range []string{"-h", "--help"} {
			var out, errb strings.Builder
			if code := tc.run([]string{help}, &out, &errb); code != 0 {
				t.Errorf("%s %s exit = %d, want 0", tc.name, help, code)
			}
			if !strings.Contains(errb.String(), "usage: "+tc.want) {
				t.Errorf("%s %s stderr = %q, want the usage line %q", tc.name, help, errb.String(), tc.want)
			}
		}
		var out, errb strings.Builder
		if code := tc.run([]string{"--nope"}, &out, &errb); code != exitUsage {
			t.Errorf("%s --nope exit = %d, want %d", tc.name, code, exitUsage)
		}
		if !strings.Contains(errb.String(), "usage: "+tc.want) {
			t.Errorf("%s --nope stderr = %q, want the usage line %q", tc.name, errb.String(), tc.want)
		}
	}
}

// `tunn help` / `-h` / `--help` print usage to stdout and exit 0; no args or an
// unknown verb is a usage error on stderr (matching the old `usage()`).
func TestTopLevelHelp(t *testing.T) {
	t.Parallel()
	for _, arg := range []string{"help", "-h", "--help"} {
		var out, errb strings.Builder
		if code := run([]string{arg}, &out, &errb); code != 0 {
			t.Errorf("run(%q) exit = %d, want 0", arg, code)
		}
		if !strings.Contains(out.String(), "usage:") || !strings.Contains(out.String(), usageStatus) {
			t.Errorf("run(%q) stdout = %q, want the usage block", arg, out.String())
		}
		if errb.Len() != 0 {
			t.Errorf("run(%q) stderr = %q, want empty", arg, errb.String())
		}
	}

	for _, args := range [][]string{nil, {"bogus"}} {
		var out, errb strings.Builder
		if code := run(args, &out, &errb); code != exitUsage {
			t.Errorf("run(%v) exit = %d, want %d", args, code, exitUsage)
		}
		if out.Len() != 0 {
			t.Errorf("run(%v) stdout = %q, want empty", args, out.String())
		}
		if !strings.Contains(errb.String(), "usage:") {
			t.Errorf("run(%v) stderr = %q, want the usage block", args, errb.String())
		}
	}
}

// `tunn version` / `-version` / `--version` print one identification line to
// stdout and exit 0, preserving the `tunn <os>/<arch>` prefix that selfupdate
// preflight and platform checks rely on.
func TestTopLevelVersion(t *testing.T) {
	t.Parallel()
	wantPrefix := fmt.Sprintf("tunn %s/%s", runtime.GOOS, runtime.GOARCH)
	var first string
	for _, arg := range []string{"version", "-version", "--version"} {
		var out, errb strings.Builder
		if code := run([]string{arg}, &out, &errb); code != 0 {
			t.Fatalf("run(%q) exit = %d, want 0", arg, code)
		}
		if errb.Len() != 0 {
			t.Errorf("run(%q) stderr = %q, want empty", arg, errb.String())
		}
		got := out.String()
		if !strings.HasSuffix(got, "\n") || strings.Count(got, "\n") != 1 {
			t.Errorf("run(%q) stdout = %q, want single newline-terminated line", arg, got)
		}
		line := strings.TrimSuffix(got, "\n")
		if line != wantPrefix && !strings.HasPrefix(line, wantPrefix+" (") {
			t.Errorf("run(%q) stdout = %q, want prefix %q", arg, got, wantPrefix)
		}
		if first == "" {
			first = got
		} else if got != first {
			t.Errorf("run(%q) stdout = %q, want same as version %q", arg, got, first)
		}
	}
}

// Both `_daemon` and its temporary silent `daemon` alias dispatch to the node
// foreground loop without printing a deprecation line. When the cleanup PR
// removes the `"daemon"` alias one release later, flip only the `"daemon"`
// entry below to wantCode: exitUsage, wantRun: false.
func TestDaemonAliasDispatch(t *testing.T) {
	statusEnv(t)
	withAppDeps(t)

	cases := []struct {
		verb     string
		wantCode int
		wantRun  bool
	}{
		{verb: "_daemon", wantCode: 0, wantRun: true},
		{verb: "daemon", wantCode: 0, wantRun: true},
	}
	for _, tc := range cases {
		t.Run(tc.verb, func(t *testing.T) {
			statusEnv(t)
			p := prefs.Default()
			p.Relay = "example.com:2222"
			p.Node.Enabled = true
			p.Node.MDNS = false
			saveTestPrefs(t, p)

			var gotCfg node.Config
			calls := 0
			appDeps.Daemon.RunNode = func(_ context.Context, cfg node.Config) error {
				calls++
				gotCfg = cfg
				return nil
			}
			var out, errb strings.Builder
			code := run([]string{tc.verb, "--no-panel", "--relay", "stale.example:9999", "--mdns=true"}, &out, &errb)
			if code != tc.wantCode {
				t.Fatalf("run(%q) exit = %d, want %d (stderr=%q)", tc.verb, code, tc.wantCode, errb.String())
			}
			if tc.wantRun {
				if calls != 1 {
					t.Fatalf("run(%q) runNode calls = %d, want 1", tc.verb, calls)
				}
				if gotCfg.Server != "example.com:2222" || !gotCfg.NoMDNS {
					t.Fatalf("run(%q) cfg = %+v, want Server=example.com:2222 NoMDNS=true", tc.verb, gotCfg)
				}
				if out.Len() != 0 {
					t.Errorf("run(%q) stdout = %q, want empty", tc.verb, out.String())
				}
				if errb.Len() != 0 {
					t.Errorf("run(%q) stderr = %q, want empty (no deprecation line)", tc.verb, errb.String())
				}
			} else if calls != 0 {
				t.Fatalf("run(%q) runNode calls = %d, want 0", tc.verb, calls)
			}
		})
	}

	// Neither `_daemon` nor `daemon` appears as a verb in usageTo.
	var usage strings.Builder
	usageTo(&usage)
	for _, line := range strings.Split(usage.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "tunn" && (fields[1] == "_daemon" || fields[1] == "daemon") {
			t.Errorf("usageTo must hide %q, found line %q:\n%s", fields[1], line, usage.String())
		}
	}

	// `_daemon -h` is hidden from usageTo but still prints its own usage line.
	var out, errb strings.Builder
	if code := run([]string{"_daemon", "-h"}, &out, &errb); code != 0 {
		t.Fatalf("run(_daemon -h) exit = %d, want 0", code)
	}
	if !strings.Contains(errb.String(), "usage: "+usageDaemonInternal) {
		t.Errorf("run(_daemon -h) stderr = %q, want %q", errb.String(), "usage: "+usageDaemonInternal)
	}

	// `--exit` was removed (StreamRelay / peer-relay determines exit capability):
	// passing it to `_daemon` or `connect` must fail flag parsing with a non-zero exit code.
	for _, verb := range []string{"_daemon", "connect"} {
		t.Run(verb+"_rejects_unknown_exit_flag", func(t *testing.T) {
			called := false
			appDeps.Daemon.RunNode = func(_ context.Context, _ node.Config) error {
				called = true
				return nil
			}
			var out, errb strings.Builder
			code := run([]string{verb, "--exit", "false"}, &out, &errb)
			if code == 0 {
				t.Fatalf("run(%q --exit false) exit = 0, want non-zero (unknown flag)", verb)
			}
			if called {
				t.Fatalf("run(%q --exit false) invoked runNode despite unknown flag", verb)
			}
		})
	}
}

// runDial must not double-prefix a message the server already stamped with
// "tunn.sh:" (a refusal surfaced through the punch or the relay), while a local
// failure keeps the "tunn.sh: dial:" tag.
func TestDialErrorLineNoDoublePrefix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		err  error
		want string
	}{
		{errors.New(`tunn.sh: unknown node "gpu2" (did you mean "gpu-2"?)`), `tunn.sh: unknown node "gpu2" (did you mean "gpu-2"?)`},
		{errors.New("nonexistent: no path to gpu2.tunn"), "tunn.sh: dial: nonexistent: no path to gpu2.tunn"},
	}
	for _, tc := range cases {
		if got := dialErrorLine(tc.err); got != tc.want {
			t.Errorf("dialErrorLine(%q) = %q, want %q", tc.err, got, tc.want)
		}
	}
}
