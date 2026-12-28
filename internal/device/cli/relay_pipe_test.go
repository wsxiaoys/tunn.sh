package cli

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// exitFakeSSH returns a stand-in ssh that prints payload to stdout and exits 0
// at once, regardless of its args. It models a short-lived `ssh -W` relay (or
// `ssh <relay> diag`) whose remote side closes the stream immediately — the
// shape that races the background reaper against the caller's drain.
func exitFakeSSH(t *testing.T, payload string) []string {
	t.Helper()
	return []string{testExe(t), dialCLITestHelperArg + "exit", payload, "--"}
}

// stderrFakeSSH returns a stand-in ssh that prints msg to stderr and exits 1 with
// no stdout — the shape of a refused `ssh -W` (an unknown/offline/denied target),
// whose only useful output is the server's own line.
func stderrFakeSSH(t *testing.T, msg string) []string {
	t.Helper()
	return []string{testExe(t), dialCLITestHelperArg + "stderr", msg, "--"}
}

// drain bounds the read so a hang (a stream that never reaches EOF) fails the
// test instead of blocking the whole package run.
func drain(t *testing.T, r io.Reader, d time.Duration) (string, error) {
	t.Helper()
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		b, err := io.ReadAll(r)
		ch <- res{b, err}
	}()
	select {
	case r := <-ch:
		return string(r.b), r.err
	case <-time.After(d):
		t.Fatalf("timed out draining the stream after %s", d)
		return "", nil
	}
}

// TestDialRelaySurvivesEarlyChildExit pins the StdoutPipe + concurrent Wait
// race: the `ssh -W` child writes its bytes and exits before the caller
// drains, so a reaper that closes the read end (cmd.StdoutPipe's contract
// forbids calling Wait before all reads complete) surfaces as
// "read |0: file already closed" instead of the payload plus a clean EOF.
func TestDialRelaySurvivesEarlyChildExit(t *testing.T) {
	t.Parallel()
	payload := "hello\nworld\n"
	ssh := exitFakeSSH(t, payload)
	cli := &Transport{sshCmd: ssh, relay: "relay", target: "gpu.tunn", port: "22"}
	// A resume caller offers the stream without the banner peek, so DialRelay
	// returns at once and every byte is drained here — the exact window the
	// running client hits.
	cli.SetResumeFallback(true)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()

	// Wait deterministically for the child to exit and background Wait to finish.
	select {
	case <-rw.(*relayPipe).waited:
	case <-time.After(5 * time.Second):
		t.Fatal("child process did not exit")
	}

	got, err := drain(t, rw, 5*time.Second)
	if err != nil {
		t.Fatalf("read after child exit: %v", err)
	}
	if got != payload {
		t.Fatalf("read %q, want %q", got, payload)
	}
}

// TestDialDiagSurvivesEarlyChildExit is the same pin for the `ssh <relay> diag`
// session: the diag child exits before the caller reads, and the stream must
// still deliver every byte and a clean EOF.
func TestDialDiagSurvivesEarlyChildExit(t *testing.T) {
	t.Parallel()
	payload := "diag\nbytes\n"
	ssh := exitFakeSSH(t, payload)
	cli := &Transport{sshCmd: ssh, relay: "relay", target: "gpu.tunn", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	ds, err := cli.DialDiag(ctx)
	if err != nil {
		t.Fatalf("DialDiag: %v", err)
	}
	defer ds.Close()

	select {
	case <-ds.(*diagProcess).waited:
	case <-time.After(5 * time.Second):
		t.Fatal("diag child process did not exit")
	}

	got, err := drain(t, ds, 5*time.Second)
	if err != nil {
		t.Fatalf("read after child exit: %v", err)
	}
	if got != payload {
		t.Fatalf("read %q, want %q", got, payload)
	}
}

// TestDialRelaySurfacesStderrOnReadinessEOF pins that a refused `ssh -W` — the
// child writes the relay's message to stderr and exits before its stdout ever
// speaks — surfaces that message instead of a bare io.EOF, race-free against the
// background reaper that copies stderr.
func TestDialRelaySurfacesStderrOnReadinessEOF(t *testing.T) {
	t.Parallel()
	msg := `tunn.sh: unknown node "gpu2" (did you mean "gpu-2"?)`
	ssh := stderrFakeSSH(t, msg)
	cli := &Transport{sshCmd: ssh, relay: "relay", target: "gpu2.tunn", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if err == nil {
		_ = rw.Close()
		t.Fatal("DialRelay returned nil error; want the relay's stderr message")
	}
	if err.Error() != msg {
		t.Fatalf("DialRelay error = %q, want the relay's stderr %q", err.Error(), msg)
	}
	if rw != nil {
		t.Fatal("DialRelay returned a stream alongside an error")
	}
}

func TestBaseArgsForOS(t *testing.T) {
	t.Parallel()
	cli := &Transport{relay: "tunn.sh:2222", proxyCmd: "tunn _ssh443 wss://tunn.sh"}

	unixArgs := strings.Join(cli.baseArgsFor("linux", true, cli.proxyCmd), " ")
	for _, want := range []string{
		"ServerAliveInterval=15",
		"ServerAliveCountMax=2",
		"ControlMaster=auto",
		"ControlPath=",
		"ControlPersist=300",
		"BatchMode=yes",
		"ProxyCommand=tunn _ssh443 wss://tunn.sh",
		"-p 2222",
	} {
		if !strings.Contains(unixArgs, want) {
			t.Errorf("linux baseArgsFor missing %q: %s", want, unixArgs)
		}
	}

	winArgs := strings.Join(cli.baseArgsFor("windows", true, cli.proxyCmd), " ")
	for _, banned := range []string{"ControlMaster", "ControlPath", "ControlPersist"} {
		if strings.Contains(winArgs, banned) {
			t.Errorf("windows baseArgsFor must omit %q: %s", banned, winArgs)
		}
	}
	for _, want := range []string{
		"-T",
		"ConnectTimeout=5",
		"ServerAliveInterval=15",
		"ServerAliveCountMax=2",
		"BatchMode=yes",
		"ProxyCommand=tunn _ssh443 wss://tunn.sh",
		"-p 2222",
	} {
		if !strings.Contains(winArgs, want) {
			t.Errorf("windows baseArgsFor missing %q: %s", want, winArgs)
		}
	}
}

// stallFakeSSH returns a stand-in ssh that optionally writes a line to stderr
// and then sleeps without writing anything to stdout. ControlMaster probes
// (`-O ...`) exit 0 at once so the test exercises a stalled `ssh -W` child.
func stallFakeSSH(t *testing.T, stderrMsg string) []string {
	t.Helper()
	return []string{testExe(t), dialCLITestHelperArg + "stall", stderrMsg, "--"}
}

// TestDialRelayReadinessTimeoutWithoutPipeDeadline pins that DialRelay's
// readiness wait unblocks promptly when a stalled `ssh -W` writes nothing to
// stdout, even when os.Pipe().SetReadDeadline is a no-op (as on Windows).
func TestDialRelayReadinessTimeoutWithoutPipeDeadline(t *testing.T) {
	t.Parallel()
	cli := &Transport{
		sshCmd:           stallFakeSSH(t, ""),
		relay:            "relay",
		target:           "node-a.tunn",
		port:             "22",
		startTimeout:     100 * time.Millisecond,
		skipPipeDeadline: true,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	start := time.Now()
	rw, err := cli.DialRelay(ctx)
	elapsed := time.Since(start)
	if rw != nil {
		_ = rw.Close()
		t.Fatal("DialRelay returned a stream on timeout")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DialRelay error = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("DialRelay took %s to time out, want well under stall duration", elapsed)
	}
}

// TestDialRelayReadinessTimeoutSurfacesStderr pins that if a child writes a
// diagnostic to stderr and then stalls, DialRelay still surfaces that stderr
// line when the readiness timeout fires.
func TestDialRelayReadinessTimeoutSurfacesStderr(t *testing.T) {
	t.Parallel()
	const msg = "relay: target node-b offline"
	cli := &Transport{
		sshCmd:           stallFakeSSH(t, msg),
		relay:            "relay",
		target:           "node-b.tunn",
		port:             "22",
		startTimeout:     150 * time.Millisecond,
		skipPipeDeadline: true,
		stderrSeen:       make(chan struct{}),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if rw != nil {
		_ = rw.Close()
		t.Fatal("DialRelay returned a stream on timeout")
	}
	if err == nil || err.Error() != msg {
		t.Fatalf("DialRelay error = %v, want %q", err, msg)
	}
}

// TestSubprocessEnvStripsPosixFDState pins that DialRelay, startSignalUpstream,
// signalClient.launch, and runner.syncCmd strip Win32-OpenSSH's internal
// *_POSIX_FD_STATE environment variable before spawning child processes.
func TestSubprocessEnvStripsPosixFDState(t *testing.T) {
	const fdKey = "CAFEBABE1234_POSIX_FD_STATE"
	const keepKey = "TUNN_TEST_PRESERVE_VAR"
	t.Setenv(fdKey, "01020304")
	t.Setenv(keepKey, "ok")

	dir := t.TempDir()
	assertEnvDump := func(t *testing.T, label, outPath string) {
		t.Helper()
		b, err := os.ReadFile(outPath)
		if err != nil {
			t.Fatalf("%s: read env dump: %v", label, err)
		}
		text := string(b)
		if strings.Contains(text, fdKey) {
			t.Fatalf("%s: child inherited %s:\n%s", label, fdKey, text)
		}
		if !strings.Contains(text, keepKey+"=ok") {
			t.Fatalf("%s: child missing %s=ok", label, keepKey)
		}
	}

	// 1. DialRelay
	relayDump := filepath.Join(dir, "relay.env")
	cli := &Transport{
		sshCmd: []string{testExe(t), dialCLITestHelperArg + "env-dump", relayDump, "SSH-2.0-test\n", "--"},
		relay:  "relay",
		target: "node-a.tunn",
		port:   "22",
	}
	rw, err := cli.DialRelay(context.Background())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	_ = rw.Close()
	assertEnvDump(t, "DialRelay", relayDump)

	// 2. startSignalUpstream
	sigDump := filepath.Join(dir, "signal_up.env")
	cmd, up, err := startSignalUpstream(context.Background(), SignalProxyConfig{
		Relay:         "relay",
		SSH:           []string{testExe(t), dialCLITestHelperArg + "env-dump", sigDump, "", "--"},
		disableSSH443: true,
	})
	if err != nil {
		t.Fatalf("startSignalUpstream: %v", err)
	}
	_ = cmd.Wait()
	_ = up.Close()
	assertEnvDump(t, "startSignalUpstream", sigDump)

	// 3. signalClient.launch
	launchDump := filepath.Join(dir, "launch.env")
	launchDone := filepath.Join(dir, "launch.done")
	t.Setenv(dialCLITestHelperEnv, "launch-env-dump")
	t.Setenv(dialCLITestDumpPath, launchDump)
	t.Setenv(dialCLITestDonePath, launchDone)
	exe := testExe(t)
	sc := signalClient{
		execFn: func() (string, error) { return exe, nil },
	}
	if err := sc.launch("relay", filepath.Join(dir, "test.sock")); err != nil {
		t.Fatalf("signalClient.launch: %v", err)
	}
	eventually(t, 5*time.Second, "signalClient.launch child finished", func() bool {
		_, err := os.Stat(launchDone)
		return err == nil
	})
	assertEnvDump(t, "signalClient.launch", launchDump)

	// 4. syncCmd (used by SpawnSync)
	scmd := syncCmd("/usr/local/bin/tunn", "relay", dir, dir)
	var sawKeep bool
	for _, entry := range scmd.Env {
		k, v, _ := strings.Cut(entry, "=")
		if strings.EqualFold(k, fdKey) {
			t.Fatalf("syncCmd leaked %q", entry)
		}
		if k == keepKey && v == "ok" {
			sawKeep = true
		}
	}
	if !sawKeep {
		t.Fatalf("syncCmd dropped %s", keepKey)
	}
}

// recordControlMasterFakeSSH returns a stand-in ssh that records each invocation's
// argv to a log file, exits with checkExit on `-O check`, exits 0 on `-O exit`,
// and prints an SSH banner and exits 0 for `-W` relay dials.
func recordControlMasterFakeSSH(t *testing.T, checkExit int) ([]string, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "argv.log")
	return []string{testExe(t), dialCLITestHelperArg + "controlmaster", logPath, strconv.Itoa(checkExit), "--"}, logPath
}

func readArgvLog(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	raw := strings.TrimSpace(string(b))
	if raw == "" {
		return nil
	}
	return strings.Split(raw, "\n")
}

// TestDialRelayControlMasterDeadSocketCleaned pins that when `ssh -O check`
// reports a dead ControlMaster socket, DialRelay retires it with `ssh -O stop`
// (never `-O exit`) on the exact same ControlPath before starting `ssh -W`.
func TestDialRelayControlMasterDeadSocketCleaned(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Parallel()
	ssh, logPath := recordControlMasterFakeSSH(t, 1)
	cli := &Transport{sshCmd: ssh, relay: "tunn.sh:2222", target: "gpu.tunn", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	_ = rw.Close()

	lines := readArgvLog(t, logPath)
	if len(lines) != 3 {
		t.Fatalf("got %d ssh invocations (%q), want 3 (-O check, -O stop, -W)", len(lines), lines)
	}
	wantCtrl := "ControlPath=" + cli.controlPath()
	for i, op := range []string{"-O check", "-O stop"} {
		if !strings.Contains(lines[i], op) {
			t.Errorf("invocation %d = %q, want %q", i, lines[i], op)
		}
		if strings.Contains(lines[i], "-O exit") {
			t.Errorf("invocation %d unexpectedly ran -O exit: %q", i, lines[i])
		}
		if !strings.Contains(lines[i], wantCtrl) {
			t.Errorf("invocation %d = %q, want %q", i, lines[i], wantCtrl)
		}
		if !strings.Contains(lines[i], "-p 2222") {
			t.Errorf("invocation %d = %q, want -p 2222", i, lines[i])
		}
	}
	if !strings.Contains(lines[2], "-W") {
		t.Errorf("invocation 2 = %q, want -W relay dial", lines[2])
	}
}

// TestDialRelayReadinessTimeoutStopsControlMaster verifies that when `ssh -W`
// hits readiness timeout, DialRelay automatically issues `ssh -O stop` on the
// shared ControlPath so a zombie master cannot trap subsequent callers.
func TestDialRelayReadinessTimeoutStopsControlMaster(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Parallel()
	logPath := filepath.Join(t.TempDir(), "argv.log")
	ssh := []string{testExe(t), dialCLITestHelperArg + "controlmaster-stall", logPath, "--"}
	cli := &Transport{
		sshCmd:       ssh,
		relay:        "tunn.sh:2222",
		target:       "gpu.tunn",
		port:         "22",
		startTimeout: 100 * time.Millisecond,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if rw != nil {
		_ = rw.Close()
		t.Fatal("DialRelay returned a stream on readiness timeout")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("DialRelay error = %v, want context.DeadlineExceeded", err)
	}

	lines := readArgvLog(t, logPath)
	if len(lines) != 3 {
		t.Fatalf("got %d ssh invocations (%q), want 3 (-O check, -W, -O stop)", len(lines), lines)
	}
	wantCtrl := "ControlPath=" + cli.controlPath()
	if !strings.Contains(lines[0], "-O check") {
		t.Errorf("invocation 0 = %q, want -O check", lines[0])
	}
	if !strings.Contains(lines[1], "-W") {
		t.Errorf("invocation 1 = %q, want -W", lines[1])
	}
	if !strings.Contains(lines[2], "-O stop") || !strings.Contains(lines[2], wantCtrl) || !strings.Contains(lines[2], "-p 2222") {
		t.Errorf("invocation 2 = %q, want -O stop with %s and -p 2222", lines[2], wantCtrl)
	}
	for i, line := range lines {
		if strings.Contains(line, "-O exit") {
			t.Errorf("invocation %d unexpectedly ran -O exit: %q", i, line)
		}
	}

	// Verify stopControlMaster still runs `-O stop` when the caller context is
	// already expired or canceled (e.g. concurrent with readiness timeout).
	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
	}{
		{
			name: "expired_deadline",
			ctx: func() (context.Context, context.CancelFunc) {
				return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			},
		},
		{
			name: "canceled",
			ctx: func() (context.Context, context.CancelFunc) {
				c, cancel := context.WithCancel(context.Background())
				cancel()
				return c, cancel
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stopLog := filepath.Join(t.TempDir(), "stop-argv.log")
			stopCLI := &Transport{
				sshCmd: []string{testExe(t), dialCLITestHelperArg + "controlmaster-stall", stopLog, "--"},
				relay:  "tunn.sh:2222",
				target: "gpu.tunn",
				port:   "22",
			}
			expCtx, expCancel := tc.ctx()
			defer expCancel()
			stopCLI.stopControlMaster(expCtx)

			stopLines := readArgvLog(t, stopLog)
			if len(stopLines) != 1 {
				t.Fatalf("got %d ssh invocations (%q), want 1 (-O stop)", len(stopLines), stopLines)
			}
			if !strings.Contains(stopLines[0], "-O stop") || !strings.Contains(stopLines[0], "ControlPath="+stopCLI.controlPath()) || !strings.Contains(stopLines[0], "-p 2222") {
				t.Errorf("invocation 0 = %q, want -O stop with ControlPath and -p 2222", stopLines[0])
			}
			if strings.Contains(stopLines[0], "-O exit") {
				t.Errorf("unexpected -O exit in %q", stopLines[0])
			}
		})
	}
}

// TestDialRelayControlMasterLiveSocketUntouched pins that when `ssh -O check`
// succeeds, DialRelay does not invoke `ssh -O exit` and proceeds straight to
// `ssh -W`.
func TestDialRelayControlMasterLiveSocketUntouched(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Parallel()
	ssh, logPath := recordControlMasterFakeSSH(t, 0)
	cli := &Transport{sshCmd: ssh, relay: "relay", target: "gpu.tunn", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	_ = rw.Close()

	lines := readArgvLog(t, logPath)
	if len(lines) != 2 {
		t.Fatalf("got %d ssh invocations (%q), want 2 (-O check, -W)", len(lines), lines)
	}
	if !strings.Contains(lines[0], "-O check") || !strings.Contains(lines[0], "ControlPath=") {
		t.Errorf("invocation 0 = %q, want -O check with ControlPath=", lines[0])
	}
	for i, line := range lines {
		if strings.Contains(line, "-O stop") || strings.Contains(line, "-O exit") {
			t.Errorf("invocation %d unexpectedly ran -O stop/exit on a live socket: %q", i, line)
		}
	}
	if !strings.Contains(lines[1], "-W") {
		t.Errorf("invocation 1 = %q, want -W relay dial", lines[1])
	}
}

// TestEnsureControlMasterSkipsWindows pins that Windows (where Win32-OpenSSH
// has no ControlMaster support) spawns no probe process at all.
func TestEnsureControlMasterSkipsWindows(t *testing.T) {
	t.Parallel()
	ssh, logPath := recordControlMasterFakeSSH(t, 1)
	cli := &Transport{sshCmd: ssh, relay: "relay", target: "gpu.tunn", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	cli.ensureControlMasterFor("windows", ctx)

	if b, err := os.ReadFile(logPath); err == nil {
		t.Fatalf("windows ensureControlMasterFor spawned ssh: %q", string(b))
	} else if !os.IsNotExist(err) {
		t.Fatalf("stat argv log: %v", err)
	}
}

// TestSSHArgOrder: -W is an ssh flag and must precede the relay host (BSD/macOS
// getopt stops parsing flags at the host), whereas the punch remote command
// must follow the host.
func TestSSHArgOrder(t *testing.T) {
	t.Parallel()
	c := &Transport{relay: "tunn.sh:2222", target: "gpu.tunn", port: "22"}

	rel := c.relayArgs("")
	wIdx, hostIdx := -1, -1
	for i, a := range rel {
		if a == "-W" {
			wIdx = i
		}
		if a == "tunn.sh" {
			hostIdx = i
		}
	}
	if wIdx < 0 || hostIdx < 0 || wIdx >= hostIdx {
		t.Fatalf("relayArgs = %v; want -W before host", rel)
	}
}

// TestControlPathFitsSunPathWithLongTMPDIR verifies that a macOS-length TMPDIR
// (/var/folders/.../T/) does not push the ControlMaster socket path past the
// 104-byte Unix domain socket limit once ssh expands %C (40 chars) and appends
// its temporary bind suffix (~17 chars).
func TestControlPathFitsSunPathWithLongTMPDIR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Setenv("TMPDIR", "/var/folders/ab/cdef0123456789abcdefghijklmnop/T/")
	c := &Transport{}
	got := c.controlPath()
	// Replace "%C" (2 bytes) with a 40-char SHA1 hex + 17-char OpenSSH temp suffix.
	expandedLen := len(got) - 2 + 40 + 17
	if expandedLen >= 104 {
		t.Fatalf("controlPath %q expands to %d bytes (>= 104-byte macOS sun_path limit)", got, expandedLen)
	}
}

// TestRetireStalePoolResetsControlMasterEvenWhenModeUnchanged pins that
// RetireStalePool always sets resetControlMaster = true so a Wi-Fi A (:22) ->
// Wi-Fi B (:22) roam retires the pre-roam ControlMaster with `ssh -O stop`
// on the next DialRelay even when the proxy mode is unchanged.
func TestRetireStalePoolResetsControlMasterEvenWhenModeUnchanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	ssh, logPath := recordControlMasterFakeSSH(t, 0)
	cli := NewTransport(TransportConfig{
		Relay:  "tunn.sh",
		Target: "gpu.tunn",
		Port:   "22",
		SSH:    ssh,
	})

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// 1. Initial DialRelay: normal `-O check`, then `-W` (no `-O exit`).
	rw, err := cli.DialRelay(ctx)
	if err != nil {
		t.Fatalf("initial DialRelay: %v", err)
	}
	_ = rw.Close()

	// 2. Network roam where :22 stays reachable: RetireStalePool must still
	// force a ControlMaster reset so `ssh -W` does not attach to a half-open
	// pre-roam master socket.
	cli.RetireStalePool(time.Now())
	cli.proxyMu.Lock()
	wantReset := cli.resetControlMaster
	cli.proxyMu.Unlock()
	if !wantReset {
		t.Fatal("RetireStalePool did not set resetControlMaster = true")
	}

	rw, err = cli.DialRelay(ctx)
	if err != nil {
		t.Fatalf("post-roam DialRelay: %v", err)
	}
	_ = rw.Close()

	// 3. Subsequent DialRelay without another roam: back to `-O check`, `-W`.
	rw, err = cli.DialRelay(ctx)
	if err != nil {
		t.Fatalf("steady DialRelay: %v", err)
	}
	_ = rw.Close()

	lines := readArgvLog(t, logPath)
	// Expected sequence:
	//   0: -O check
	//   1: -W
	//   2: -O stop  (forced reset after RetireStalePool, skipping -O check)
	//   3: -W
	//   4: -O check
	//   5: -W
	if len(lines) != 6 {
		t.Fatalf("got %d ssh invocations (%q), want 6 (-O check, -W, -O stop, -W, -O check, -W)", len(lines), lines)
	}
	wantOps := []string{"-O check", "-W", "-O stop", "-W", "-O check", "-W"}
	for i, op := range wantOps {
		if !strings.Contains(lines[i], op) {
			t.Errorf("invocation %d = %q, want %q", i, lines[i], op)
		}
	}
}

// noDeadlineReader wraps an io.PipeReader and returns os.ErrNoDeadline from
// SetReadDeadline, mimicking os.Pipe on Windows.
type noDeadlineReader struct {
	*io.PipeReader
	closed atomic.Bool
}

func (r *noDeadlineReader) SetReadDeadline(time.Time) error { return os.ErrNoDeadline }
func (r *noDeadlineReader) Close() error {
	r.closed.Store(true)
	return r.PipeReader.Close()
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

// TestRelayPipeSetReadDeadlineFallback verifies B9: when p.rd.SetReadDeadline
// returns os.ErrNoDeadline, relayPipe falls back to a timer that unblocks Read
// with os.ErrDeadlineExceeded (satisfying net.Error.Timeout()), cancels cleanly
// on SetReadDeadline(time.Time{}), and stops cleanly on Close().
func TestRelayPipeSetReadDeadlineFallback(t *testing.T) {
	t.Parallel()

	t.Run("timeout_unblocks_and_returns_deadline_exceeded", func(t *testing.T) {
		t.Parallel()
		pr, pw := io.Pipe()
		defer pw.Close()
		rd := &noDeadlineReader{PipeReader: pr}
		rp := &relayPipe{br: bufio.NewReader(rd), w: nopWriteCloser{}, rd: rd}
		defer rp.Close()

		if err := rp.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}

		readDone := make(chan error, 1)
		go func() {
			var buf [16]byte
			_, err := rp.Read(buf[:])
			readDone <- err
		}()

		select {
		case err := <-readDone:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded", err)
			}
			var ne net.Error
			if !errors.As(err, &ne) || !ne.Timeout() {
				t.Fatalf("Read err = %v, want net.Error with Timeout()==true", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Read did not unblock after fallback deadline")
		}
		if !rd.closed.Load() {
			t.Fatal("rd was not closed when fallback deadline expired")
		}
	})

	t.Run("clear_deadline_cancels_timer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			pr, pw := io.Pipe()
			defer pw.Close()
			rd := &noDeadlineReader{PipeReader: pr}
			rp := &relayPipe{br: bufio.NewReader(rd), w: nopWriteCloser{}, rd: rd}
			defer rp.Close()

			if err := rp.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
				t.Fatalf("SetReadDeadline: %v", err)
			}
			if err := rp.SetReadDeadline(time.Time{}); err != nil {
				t.Fatalf("clear SetReadDeadline: %v", err)
			}

			time.Sleep(80 * time.Millisecond)
			synctest.Wait()
			if rd.closed.Load() {
				t.Fatal("rd was closed despite clearing deadline")
			}

			go func() { _, _ = pw.Write([]byte("ok")) }()
			var buf [8]byte
			n, err := rp.Read(buf[:])
			if err != nil || string(buf[:n]) != "ok" {
				t.Fatalf("Read = (%q, %v), want (%q, nil)", string(buf[:n]), err, "ok")
			}
		})
	})

	t.Run("close_cancels_pending_timer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			pr, pw := io.Pipe()
			defer pw.Close()
			rd := &noDeadlineReader{PipeReader: pr}
			rp := &relayPipe{br: bufio.NewReader(rd), w: nopWriteCloser{}, rd: rd}

			if err := rp.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
				t.Fatalf("SetReadDeadline: %v", err)
			}
			if err := rp.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}

			time.Sleep(80 * time.Millisecond)
			synctest.Wait()
			if rp.readTimedOut.Load() {
				t.Fatal("fallback timer fired after Close()")
			}
		})
	})
}
