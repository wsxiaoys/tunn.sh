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
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func fakeSSH(t *testing.T, mode string, params ...string) []string {
	t.Helper()
	cmd := append([]string{testExe(t), dialCLITestHelperArg + mode}, params...)
	return append(cmd, "--")
}

// drain bounds the read so a hang fails the test instead of blocking the run.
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

// TestDialSurvivesEarlyChildExit pins the StdoutPipe + concurrent Wait race for
// both `ssh -W` (DialRelay) and `ssh <relay> diag` (DialDiag).
func TestDialSurvivesEarlyChildExit(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, payload string
		dial          func(context.Context, *Transport) (io.ReadCloser, <-chan struct{}, error)
	}{
		{"relay", "hello\nworld\n", func(ctx context.Context, cli *Transport) (io.ReadCloser, <-chan struct{}, error) {
			cli.SetResumeFallback(true) // skip banner peek so every byte is drained here
			rw, err := cli.DialRelay(ctx)
			if err != nil {
				return nil, nil, err
			}
			return rw, rw.(*relayPipe).waited, nil
		}},
		{"diag", "diag\nbytes\n", func(ctx context.Context, cli *Transport) (io.ReadCloser, <-chan struct{}, error) {
			ds, err := cli.DialDiag(ctx)
			if err != nil {
				return nil, nil, err
			}
			return ds, ds.(*diagProcess).waited, nil
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cli := &Transport{sshCmd: fakeSSH(t, "exit", tc.payload), relay: "relay", target: "gpu.tunn", port: "22"}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			rc, waited, err := tc.dial(ctx, cli)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			defer rc.Close()

			select {
			case <-waited:
			case <-time.After(5 * time.Second):
				t.Fatal("child process did not exit")
			}
			if got, err := drain(t, rc, 5*time.Second); err != nil || got != tc.payload {
				t.Fatalf("read after child exit = (%q, %v), want %q", got, err, tc.payload)
			}
		})
	}
}

// TestDialRelaySurfacesStderrOnReadinessEOF pins that a refused `ssh -W`
// surfaces the relay's stderr line instead of a bare io.EOF.
func TestDialRelaySurfacesStderrOnReadinessEOF(t *testing.T) {
	t.Parallel()
	const msg = `tunn.sh: unknown node "gpu2" (did you mean "gpu-2"?)`
	cli := &Transport{sshCmd: fakeSSH(t, "stderr", msg), relay: "relay", target: "gpu2.tunn", port: "22"}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if rw != nil {
		_ = rw.Close()
		t.Fatal("DialRelay returned a stream alongside an error")
	}
	if err == nil || err.Error() != msg {
		t.Fatalf("DialRelay error = %v, want %q", err, msg)
	}
}

func assertArgsFlags(t *testing.T, label, joined string, want, banned []string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(joined, w) {
			t.Errorf("%s missing %q: %s", label, w, joined)
		}
	}
	for _, b := range banned {
		if strings.Contains(joined, b) {
			t.Errorf("%s must omit %q: %s", label, b, joined)
		}
	}
}

func TestBaseArgsForOS(t *testing.T) {
	t.Parallel()
	cli := &Transport{relay: "tunn.sh:2222", proxyCmd: "tunn _ssh443 wss://tunn.sh"}
	common := []string{"-T", "ConnectTimeout=5", "ServerAliveInterval=15", "ServerAliveCountMax=2", "BatchMode=yes", "ProxyCommand=" + cli.proxyCmd, "-p 2222"}
	for _, tc := range []struct {
		goos         string
		want, banned []string
	}{
		{"linux", append(common, "ControlMaster=auto", "ControlPath=", "ControlPersist=300"), nil},
		{"windows", common, []string{"ControlMaster", "ControlPath", "ControlPersist"}},
	} {
		assertArgsFlags(t, tc.goos+" baseArgsFor", strings.Join(cli.baseArgsFor(tc.goos, true, cli.proxyCmd), " "), tc.want, tc.banned)
	}
}

func TestControlMasterArgsFor(t *testing.T) {
	t.Setenv("TUNN_RUNTIME", t.TempDir())
	unixWant := []string{"-T", "ConnectTimeout=5", "ControlMaster=auto", "ControlPath=" + ControlSocketPath(), "ControlPersist=300", "BatchMode=yes", "-p 2222"}
	for _, tc := range []struct {
		goos, relay  string
		want, banned []string
	}{
		{"linux", "relay.example:2222", unixWant, nil},
		{"darwin", "relay.example:2222", unixWant, nil},
		{"linux", "tunn.sh:22", nil, []string{"-p "}},
		{"darwin", "tunn.sh:22", nil, []string{"-p "}},
		{"windows", "relay.example:2222", []string{"-T", "ConnectTimeout=5", "BatchMode=yes", "-p 2222"}, []string{"ControlMaster", "ControlPath", "ControlPersist"}},
	} {
		assertArgsFlags(t, tc.goos+" ControlMasterArgsFor("+tc.relay+")", strings.Join(ControlMasterArgsFor(tc.goos, tc.relay), " "), tc.want, tc.banned)
	}
}

// TestDialRelayReadinessTimeout pins readiness timeout fallback when
// os.Pipe().SetReadDeadline is unsupported (as on Windows), returning
// context.DeadlineExceeded when silent or the child's stderr diagnostic.
func TestDialRelayReadinessTimeout(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, target, stderrMsg string
		startTimeout            time.Duration
		waitStderr              bool
	}{
		{"without_pipe_deadline", "node-a.tunn", "", 100 * time.Millisecond, false},
		{"surfaces_stderr", "node-b.tunn", "relay: target node-b offline", 150 * time.Millisecond, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cli := &Transport{
				sshCmd: fakeSSH(t, "stall", tc.stderrMsg), relay: "relay", target: tc.target, port: "22",
				startTimeout: tc.startTimeout, skipPipeDeadline: true,
			}
			if tc.waitStderr {
				cli.stderrSeen = make(chan struct{})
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
			if tc.stderrMsg != "" {
				if err == nil || err.Error() != tc.stderrMsg {
					t.Fatalf("DialRelay error = %v, want %q", err, tc.stderrMsg)
				}
			} else if !errors.Is(err, context.DeadlineExceeded) || elapsed > 5*time.Second {
				t.Fatalf("DialRelay = (%v, %s), want DeadlineExceeded promptly", err, elapsed)
			}
		})
	}
}

// TestSubprocessEnvStripsPosixFDState pins that DialRelay, startSignalUpstream,
// signalClient.launch, and syncCmd strip Win32-OpenSSH's *_POSIX_FD_STATE var.
func TestSubprocessEnvStripsPosixFDState(t *testing.T) {
	const fdKey, keepKey = "CAFEBABE1234_POSIX_FD_STATE", "TUNN_TEST_PRESERVE_VAR"
	t.Setenv(fdKey, "01020304")
	t.Setenv(keepKey, "ok")

	dir := t.TempDir()
	assertEnvDump := func(label, outPath string) {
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
	cli := &Transport{sshCmd: fakeSSH(t, "env-dump", relayDump, "SSH-2.0-test\n"), relay: "relay", target: "node-a.tunn", port: "22"}
	rw, err := cli.DialRelay(context.Background())
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	_ = rw.Close()
	assertEnvDump("DialRelay", relayDump)

	// 2. startSignalUpstream
	sigDump := filepath.Join(dir, "signal_up.env")
	cmd, up, err := startSignalUpstream(context.Background(), SignalProxyConfig{
		Relay: "relay", SSH: fakeSSH(t, "env-dump", sigDump, ""), disableSSH443: true,
	})
	if err != nil {
		t.Fatalf("startSignalUpstream: %v", err)
	}
	_ = cmd.Wait()
	_ = up.Close()
	assertEnvDump("startSignalUpstream", sigDump)

	// 3. signalClient.launch
	launchDump, launchDone := filepath.Join(dir, "launch.env"), filepath.Join(dir, "launch.done")
	t.Setenv(dialCLITestHelperEnv, "launch-env-dump")
	t.Setenv(dialCLITestDumpPath, launchDump)
	t.Setenv(dialCLITestDonePath, launchDone)
	exe := testExe(t)
	if err := (signalClient{execFn: func() (string, error) { return exe, nil }}).launch("relay", filepath.Join(dir, "test.sock")); err != nil {
		t.Fatalf("signalClient.launch: %v", err)
	}
	eventually(t, 5*time.Second, "signalClient.launch child finished", func() bool {
		_, err := os.Stat(launchDone)
		return err == nil
	})
	assertEnvDump("signalClient.launch", launchDump)

	// 4. syncCmd (used by SpawnSync)
	var sawKeep bool
	for _, entry := range syncCmd("/usr/local/bin/tunn", "relay", dir, dir).Env {
		k, v, _ := strings.Cut(entry, "=")
		if strings.EqualFold(k, fdKey) {
			t.Fatalf("syncCmd leaked %q", entry)
		}
		sawKeep = sawKeep || (k == keepKey && v == "ok")
	}
	if !sawKeep {
		t.Fatalf("syncCmd dropped %s", keepKey)
	}
}

func recordControlMasterFakeSSH(t *testing.T, checkExit int) ([]string, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), "argv.log")
	return fakeSSH(t, "controlmaster", logPath, strconv.Itoa(checkExit)), logPath
}

func readArgvLog(t *testing.T, logPath string) []string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatalf("read argv log: %v", err)
	}
	if raw := strings.TrimSpace(string(b)); raw != "" {
		return strings.Split(raw, "\n")
	}
	return nil
}

// TestDialRelayControlMasterCheck pins `ssh -O check` handling on Unix: a dead
// socket is retired with `ssh -O stop` (never `-O exit`) on the same ControlPath
// before `ssh -W`, while a live socket proceeds straight to `ssh -W`.
func TestDialRelayControlMasterCheck(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Parallel()
	for _, tc := range []struct {
		name, relay, wantPort string
		checkExit             int
		wantOps, forbidOps    []string
	}{
		{"dead_socket_cleaned", "tunn.sh:2222", "-p 2222", 1, []string{"-O check", "-O stop", "-W"}, []string{"-O exit"}},
		{"live_socket_untouched", "relay", "", 0, []string{"-O check", "-W"}, []string{"-O stop", "-O exit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ssh, logPath := recordControlMasterFakeSSH(t, tc.checkExit)
			cli := &Transport{sshCmd: ssh, relay: tc.relay, target: "gpu.tunn", port: "22"}
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			rw, err := cli.DialRelay(ctx)
			if err != nil {
				t.Fatalf("DialRelay: %v", err)
			}
			_ = rw.Close()

			lines := readArgvLog(t, logPath)
			if len(lines) != len(tc.wantOps) {
				t.Fatalf("got %d ssh invocations (%q), want %d (%v)", len(lines), lines, len(tc.wantOps), tc.wantOps)
			}
			wantCtrl := "ControlPath=" + cli.controlPath()
			for i, op := range tc.wantOps {
				want := []string{op}
				if op != "-W" {
					want = append(want, wantCtrl)
					if tc.wantPort != "" {
						want = append(want, tc.wantPort)
					}
				}
				assertArgsFlags(t, "invocation "+strconv.Itoa(i), lines[i], want, tc.forbidOps)
			}
		})
	}
}

// TestDialRelayReadinessTimeoutStopsControlMaster verifies that readiness
// timeout issues `ssh -O stop` (never `-O exit`) on the shared ControlPath,
// even when the caller context is already expired or canceled.
func TestDialRelayReadinessTimeoutStopsControlMaster(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Parallel()
	logPath := filepath.Join(t.TempDir(), "argv.log")
	cli := &Transport{
		sshCmd: fakeSSH(t, "controlmaster-stall", logPath), relay: "tunn.sh:2222",
		target: "gpu.tunn", port: "22", startTimeout: 100 * time.Millisecond,
		stderrSeen: make(chan struct{}),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	if rw, err := cli.DialRelay(ctx); rw != nil || !errors.Is(err, context.DeadlineExceeded) {
		if rw != nil {
			_ = rw.Close()
		}
		t.Fatalf("DialRelay = (%v, %v), want (nil, context.DeadlineExceeded)", rw, err)
	}

	lines := readArgvLog(t, logPath)
	if len(lines) != 3 {
		t.Fatalf("got %d ssh invocations (%q), want 3 (-O check, -W, -O stop)", len(lines), lines)
	}
	assertArgsFlags(t, "invocation 0", lines[0], []string{"-O check"}, []string{"-O exit"})
	assertArgsFlags(t, "invocation 1", lines[1], []string{"-W"}, []string{"-O exit"})
	assertArgsFlags(t, "invocation 2", lines[2], []string{"-O stop", "ControlPath=" + cli.controlPath(), "-p 2222"}, []string{"-O exit"})

	for _, tc := range []struct {
		name string
		ctx  func() (context.Context, context.CancelFunc)
	}{
		{"expired_deadline", func() (context.Context, context.CancelFunc) {
			return context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		}},
		{"canceled", func() (context.Context, context.CancelFunc) {
			c, cancel := context.WithCancel(context.Background())
			cancel()
			return c, cancel
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			stopLog := filepath.Join(t.TempDir(), "stop-argv.log")
			stopCLI := &Transport{sshCmd: fakeSSH(t, "controlmaster-stall", stopLog), relay: "tunn.sh:2222", target: "gpu.tunn", port: "22"}
			expCtx, expCancel := tc.ctx()
			defer expCancel()
			stopCLI.stopControlMaster(expCtx)

			stopLines := readArgvLog(t, stopLog)
			if len(stopLines) != 1 {
				t.Fatalf("got %d ssh invocations (%q), want 1 (-O stop)", len(stopLines), stopLines)
			}
			assertArgsFlags(t, "stop", stopLines[0], []string{"-O stop", "ControlPath=" + stopCLI.controlPath(), "-p 2222"}, []string{"-O exit"})
		})
	}
}

// TestEnsureControlMasterSkipsWindows pins that Windows spawns no probe process.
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

// TestSSHArgOrder verifies -W precedes the relay host (BSD/macOS getopt stops at host).
func TestSSHArgOrder(t *testing.T) {
	t.Parallel()
	rel := (&Transport{relay: "tunn.sh:2222", target: "gpu.tunn", port: "22"}).relayArgs("")
	wIdx, hostIdx := -1, -1
	for i, a := range rel {
		if a == "-W" {
			wIdx = i
		} else if a == "tunn.sh" {
			hostIdx = i
		}
	}
	if wIdx < 0 || hostIdx < 0 || wIdx >= hostIdx {
		t.Fatalf("relayArgs = %v; want -W before host", rel)
	}
}

// TestControlPathFitsSunPathWithLongTMPDIR verifies a macOS-length TMPDIR keeps
// the expanded ControlMaster socket path under the 104-byte sun_path limit.
func TestControlPathFitsSunPathWithLongTMPDIR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Setenv("TMPDIR", "/var/folders/ab/cdef0123456789abcdefghijklmnop/T/")
	got := (&Transport{}).controlPath()
	// Replace "%C" (2 bytes) with a 40-char SHA1 hex + 17-char OpenSSH temp suffix.
	if expandedLen := len(got) - 2 + 40 + 17; expandedLen >= 104 {
		t.Fatalf("controlPath %q expands to %d bytes (>= 104-byte macOS sun_path limit)", got, expandedLen)
	}
}

// TestRetireStalePoolResetsControlMasterEvenWhenModeUnchanged pins that
// RetireStalePool forces `ssh -O stop` on the next DialRelay even when the
// proxy mode is unchanged across a roam.
func TestRetireStalePoolResetsControlMasterEvenWhenModeUnchanged(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Setenv(dialSSH443Env, "auto")
	t.Setenv(dialSSH443URLEnv, "wss://tunn.sh:443")

	ssh, logPath := recordControlMasterFakeSSH(t, 0)
	cli := NewTransport(TransportConfig{Relay: "tunn.sh", Target: "gpu.tunn", Port: "22", SSH: ssh})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	dialOnce := func(label string) {
		t.Helper()
		rw, err := cli.DialRelay(ctx)
		if err != nil {
			t.Fatalf("%s DialRelay: %v", label, err)
		}
		_ = rw.Close()
	}

	dialOnce("initial")
	cli.RetireStalePool(time.Now())
	cli.proxyMu.Lock()
	wantReset := cli.resetControlMaster
	cli.proxyMu.Unlock()
	if !wantReset {
		t.Fatal("RetireStalePool did not set resetControlMaster = true")
	}
	dialOnce("post-roam")
	dialOnce("steady")

	lines := readArgvLog(t, logPath)
	wantOps := []string{"-O check", "-W", "-O stop", "-W", "-O check", "-W"}
	if len(lines) != len(wantOps) {
		t.Fatalf("got %d ssh invocations (%q), want %d (%v)", len(lines), lines, len(wantOps), wantOps)
	}
	for i, op := range wantOps {
		if !strings.Contains(lines[i], op) {
			t.Errorf("invocation %d = %q, want %q", i, lines[i], op)
		}
	}
}

// noDeadlineReader mimics os.Pipe on Windows by returning os.ErrNoDeadline.
type noDeadlineReader struct {
	*io.PipeReader
	closed     atomic.Bool
	closeCount atomic.Int32
}

func (r *noDeadlineReader) SetReadDeadline(time.Time) error { return os.ErrNoDeadline }
func (r *noDeadlineReader) Close() error {
	r.closed.Store(true)
	r.closeCount.Add(1)
	return r.PipeReader.Close()
}

// noDeadlineWriter mimics os.Pipe stdin on Windows by returning os.ErrNoDeadline.
type noDeadlineWriter struct {
	*io.PipeWriter
	closed     atomic.Bool
	closeCount atomic.Int32
	onClose    func()
}

func (w *noDeadlineWriter) SetWriteDeadline(time.Time) error { return os.ErrNoDeadline }
func (w *noDeadlineWriter) Close() error {
	w.closed.Store(true)
	w.closeCount.Add(1)
	if w.onClose != nil {
		w.onClose()
	}
	return w.PipeWriter.Close()
}

type nopWriteCloser struct{}

func (nopWriteCloser) Write(p []byte) (int, error) { return len(p), nil }
func (nopWriteCloser) Close() error                { return nil }

func newNoDeadlineRelayPipe(t *testing.T) (*relayPipe, *noDeadlineReader, *io.PipeWriter) {
	t.Helper()
	pr, pw := io.Pipe()
	rd := &noDeadlineReader{PipeReader: pr}
	rp := &relayPipe{br: bufio.NewReader(rd), w: nopWriteCloser{}, rd: rd}
	t.Cleanup(func() {
		_ = pw.Close()
		_ = rp.Close()
	})
	return rp, rd, pw
}

// TestRelayPipeSetReadDeadlineFallback verifies B9: when SetReadDeadline returns
// os.ErrNoDeadline, relayPipe falls back to a timer that unblocks Read with
// os.ErrDeadlineExceeded (net.Error.Timeout()), cancels on zero deadline, and
// stops on Close().
func TestRelayPipeSetReadDeadlineFallback(t *testing.T) {
	t.Parallel()

	t.Run("timeout_unblocks_and_returns_deadline_exceeded", func(t *testing.T) {
		t.Parallel()
		rp, rd, _ := newNoDeadlineRelayPipe(t)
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
			var ne net.Error
			if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
				t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded net.Error.Timeout()", err)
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
			rp, rd, pw := newNoDeadlineRelayPipe(t)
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
			if n, err := rp.Read(buf[:]); err != nil || string(buf[:n]) != "ok" {
				t.Fatalf("Read = (%q, %v), want (%q, nil)", string(buf[:n]), err, "ok")
			}
		})
	})

	t.Run("close_cancels_pending_timer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			rp, _, _ := newNoDeadlineRelayPipe(t)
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

// TestRelayPipeDeadlineAfterCloseReturnsErrClosed verifies that calling
// SetReadDeadline, SetWriteDeadline, or SetDeadline after Close() returns
// net.ErrClosed without arming timers, re-closing pipes, or re-invoking proc.Kill.
func TestRelayPipeDeadlineAfterCloseReturnsErrClosed(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		pr, pw := io.Pipe()
		inR, inW := io.Pipe()
		defer pw.Close()
		defer inR.Close()

		rd := &noDeadlineReader{PipeReader: pr}
		wr := &noDeadlineWriter{PipeWriter: inW}
		var kills atomic.Int32
		rp := &relayPipe{
			br:     bufio.NewReader(rd),
			w:      wr,
			rd:     rd,
			killFn: func() { kills.Add(1) },
		}

		if err := rp.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		if err := rp.SetReadDeadline(time.Now().Add(30 * time.Millisecond)); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SetReadDeadline after Close = %v, want net.ErrClosed", err)
		}
		if err := rp.SetWriteDeadline(time.Now().Add(30 * time.Millisecond)); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SetWriteDeadline after Close = %v, want net.ErrClosed", err)
		}
		if err := rp.SetDeadline(time.Now().Add(30 * time.Millisecond)); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("SetDeadline after Close = %v, want net.ErrClosed", err)
		}

		time.Sleep(80 * time.Millisecond)
		synctest.Wait()

		if got := kills.Load(); got != 1 {
			t.Fatalf("kill count = %d, want 1", got)
		}
		if got := rd.closeCount.Load(); got != 1 {
			t.Fatalf("rd.Close count = %d, want 1", got)
		}
		if got := wr.closeCount.Load(); got != 1 {
			t.Fatalf("w.Close count = %d, want 1", got)
		}
		if rp.readTimedOut.Load() || rp.writeTimedOut.Load() {
			t.Fatalf("timedOut flags set after Close: read=%v write=%v", rp.readTimedOut.Load(), rp.writeTimedOut.Load())
		}
		rp.rdMu.Lock()
		hasTimer := rp.rdTimer != nil || rp.wdTimer != nil
		rp.rdMu.Unlock()
		if hasTimer {
			t.Fatal("timers armed after Close()")
		}
	})
}

// TestRelayPipeClearAndExtendVsFireRace verifies that clearing or extending a
// fallback deadline never races fire():
//   - If SetReadDeadline(zero) returns nil, fire() never kills the pipe.
//   - If fire() already won rdMu, SetReadDeadline(zero) and SetReadDeadline(future)
//     return os.ErrDeadlineExceeded and install zero leaked timers.
func TestRelayPipeClearAndExtendVsFireRace(t *testing.T) {
	t.Parallel()

	t.Run("clear_vs_fire_with_slow_kill", func(t *testing.T) {
		t.Parallel()
		for i := range 60 {
			pr, pw := io.Pipe()
			rd := &noDeadlineReader{PipeReader: pr}
			var kills atomic.Int32
			rp := &relayPipe{
				br: bufio.NewReader(rd),
				w:  nopWriteCloser{},
				rd: rd,
				killFn: func() {
					time.Sleep(time.Millisecond)
					kills.Add(1)
				},
			}
			if err := rp.SetReadDeadline(time.Now().Add(time.Millisecond)); err != nil {
				_ = pw.Close()
				_ = rp.Close()
				t.Fatalf("trial %d SetReadDeadline: %v", i, err)
			}
			time.Sleep(time.Millisecond)
			clearErr := rp.SetReadDeadline(time.Time{})
			// Wait past slow kill latency to catch any stray post-clear fire().
			time.Sleep(4 * time.Millisecond)

			if clearErr == nil {
				if rd.closed.Load() || kills.Load() != 0 || rp.readTimedOut.Load() {
					_ = pw.Close()
					_ = rp.Close()
					t.Fatalf("trial %d: SetReadDeadline(zero) returned nil, yet pipe was killed (closed=%v kills=%d timedOut=%v)",
						i, rd.closed.Load(), kills.Load(), rp.readTimedOut.Load())
				}
			} else if !errors.Is(clearErr, os.ErrDeadlineExceeded) {
				_ = pw.Close()
				_ = rp.Close()
				t.Fatalf("trial %d: SetReadDeadline(zero) = %v, want nil or os.ErrDeadlineExceeded", i, clearErr)
			}
			_ = pw.Close()
			_ = rp.Close()
		}
	})

	t.Run("extend_after_fire_returns_deadline_exceeded_without_leaking_timer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			rp, rd, _ := newNoDeadlineRelayPipe(t)
			if err := rp.SetReadDeadline(time.Now().Add(20 * time.Millisecond)); err != nil {
				t.Fatalf("SetReadDeadline: %v", err)
			}
			time.Sleep(30 * time.Millisecond)
			synctest.Wait()

			if !rd.closed.Load() {
				t.Fatal("expected initial deadline to close rd")
			}
			if err := rp.SetReadDeadline(time.Now().Add(time.Hour)); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("SetReadDeadline(future) after fire = %v, want os.ErrDeadlineExceeded", err)
			}
			if err := rp.SetReadDeadline(time.Time{}); !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("SetReadDeadline(zero) after fire = %v, want os.ErrDeadlineExceeded", err)
			}
			rp.rdMu.Lock()
			leaked := rp.rdTimer != nil
			rp.rdMu.Unlock()
			if leaked {
				t.Fatal("SetReadDeadline(future) leaked rdTimer after readFired=true")
			}
		})
	})
}

// TestRelayPipeSetWriteDeadlineFallback verifies the symmetric os.ErrNoDeadline
// fallback on SetWriteDeadline and SetDeadline, including kill-before-w.Close
// ordering, single-kill guarantee across Close(), and live two-pipe os.Pipe()
// write unblocking.
func TestRelayPipeSetWriteDeadlineFallback(t *testing.T) {
	t.Parallel()

	t.Run("timeout_unblocks_and_kills_before_w_close", func(t *testing.T) {
		t.Parallel()
		inR, inW := io.Pipe()
		outR, outW := io.Pipe()
		defer inR.Close()
		defer outW.Close()

		var mu sync.Mutex
		var events []string
		var kills atomic.Int32
		rd := &noDeadlineReader{PipeReader: outR}
		wr := &noDeadlineWriter{
			PipeWriter: inW,
			onClose: func() {
				mu.Lock()
				events = append(events, "w.Close")
				mu.Unlock()
			},
		}
		rp := &relayPipe{
			br: bufio.NewReader(rd),
			w:  wr,
			rd: rd,
			killFn: func() {
				kills.Add(1)
				mu.Lock()
				events = append(events, "kill")
				mu.Unlock()
			},
		}
		defer rp.Close()

		if err := rp.SetDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Fatalf("SetDeadline: %v", err)
		}

		writeDone := make(chan error, 1)
		go func() {
			_, err := rp.Write([]byte("blocked-write"))
			writeDone <- err
		}()

		select {
		case err := <-writeDone:
			var ne net.Error
			if !errors.Is(err, os.ErrDeadlineExceeded) || !errors.As(err, &ne) || !ne.Timeout() {
				t.Fatalf("Write err = %v, want os.ErrDeadlineExceeded net.Error.Timeout()", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Write did not unblock after fallback write deadline")
		}

		if err := rp.SetWriteDeadline(time.Time{}); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("SetWriteDeadline(zero) after fire = %v, want os.ErrDeadlineExceeded", err)
		}
		_ = rp.Close()
		if got := kills.Load(); got != 1 {
			t.Fatalf("kill count across timeout + Close = %d, want 1", got)
		}
		mu.Lock()
		gotEvents := append([]string(nil), events...)
		mu.Unlock()
		if len(gotEvents) < 2 || gotEvents[0] != "kill" || gotEvents[1] != "w.Close" {
			t.Fatalf("teardown order = %v, want [kill w.Close]", gotEvents)
		}
	})

	t.Run("clear_and_close_cancel_write_timer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			inR, inW := io.Pipe()
			outR, outW := io.Pipe()
			defer inR.Close()
			defer outW.Close()

			rd := &noDeadlineReader{PipeReader: outR}
			wr := &noDeadlineWriter{PipeWriter: inW}
			rp := &relayPipe{br: bufio.NewReader(rd), w: wr, rd: rd}
			defer rp.Close()

			if err := rp.SetWriteDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
				t.Fatalf("SetWriteDeadline: %v", err)
			}
			if err := rp.SetWriteDeadline(time.Time{}); err != nil {
				t.Fatalf("clear SetWriteDeadline: %v", err)
			}
			time.Sleep(80 * time.Millisecond)
			synctest.Wait()
			if wr.closed.Load() || rp.writeTimedOut.Load() {
				t.Fatal("write fallback timer fired despite clear")
			}

			gotCh := make(chan string, 1)
			go func() {
				var buf [8]byte
				n, _ := inR.Read(buf[:])
				gotCh <- string(buf[:n])
			}()
			if _, err := rp.Write([]byte("ping")); err != nil {
				t.Fatalf("Write after clear: %v", err)
			}
			if got := <-gotCh; got != "ping" {
				t.Fatalf("read = %q, want ping", got)
			}
		})
	})

	t.Run("real_two_os_pipes_setdeadline_unblocks_write", func(t *testing.T) {
		t.Parallel()
		inR, inW, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		outR, outW, err := os.Pipe()
		if err != nil {
			_ = inR.Close()
			_ = inW.Close()
			t.Fatal(err)
		}
		defer inR.Close()
		defer outW.Close()

		var kills atomic.Int32
		rp := &relayPipe{
			br:     bufio.NewReader(outR),
			w:      inW,
			rd:     outR,
			killFn: func() { kills.Add(1) },
		}
		defer rp.Close()

		if err := rp.SetDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
			t.Fatalf("SetDeadline on real os.Pipe = %v, want nil", err)
		}

		// Write enough bytes to fill the OS pipe buffer (4 KiB on Windows,
		// 64 KiB on Unix) so Write blocks until the deadline expires.
		payload := make([]byte, 256*1024)
		writeDone := make(chan error, 1)
		go func() {
			_, werr := rp.Write(payload)
			writeDone <- werr
		}()

		select {
		case err := <-writeDone:
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("Write on real os.Pipe err = %v, want os.ErrDeadlineExceeded", err)
			}
		case <-time.After(2 * time.Second):
			_ = rp.Close()
			t.Fatal("Write on real os.Pipe blocked past 50ms SetDeadline")
		}
	})
}

// TestRelayPipePastReadDeadlineIgnoresBufferedBytes verifies that once a past
// SetReadDeadline has expired and torn down p.rd, Read returns
// os.ErrDeadlineExceeded instead of draining stale buffered bytes from p.br.
func TestRelayPipePastReadDeadlineIgnoresBufferedBytes(t *testing.T) {
	t.Parallel()
	pr, pw := io.Pipe()
	rd := &noDeadlineReader{PipeReader: pr}
	var kills atomic.Int32
	rp := &relayPipe{
		br:     bufio.NewReader(rd),
		w:      nopWriteCloser{},
		rd:     rd,
		killFn: func() { kills.Add(1) },
	}
	defer pw.Close()
	defer rp.Close()

	go func() { _, _ = pw.Write([]byte("SSH-2.0-test\r\n")) }()
	if _, err := rp.br.Peek(1); err != nil {
		t.Fatalf("Peek(1): %v", err)
	}

	if err := rp.SetReadDeadline(time.Now().Add(-time.Millisecond)); err != nil {
		t.Fatalf("SetReadDeadline(past): %v", err)
	}
	var buf [32]byte
	if n, err := rp.Read(buf[:]); n != 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("Read after past deadline = (%d %q, %v), want (0, os.ErrDeadlineExceeded)", n, string(buf[:n]), err)
	}
	if !rd.closed.Load() {
		t.Fatal("rd was not closed on past SetReadDeadline")
	}
	if err := rp.SetReadDeadline(time.Time{}); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("SetReadDeadline(zero) after past deadline = %v, want os.ErrDeadlineExceeded", err)
	}
	_ = rp.Close()
	if got := kills.Load(); got != 1 {
		t.Fatalf("kill count across past deadline + Close = %d, want 1", got)
	}
}
