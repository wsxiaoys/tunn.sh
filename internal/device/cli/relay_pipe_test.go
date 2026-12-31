package cli

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/rand"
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

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/ssh443/sshresolve"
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
// `ssh -W` (DialRelay).
func TestDialSurvivesEarlyChildExit(t *testing.T) {
	t.Parallel()
	const payload = "hello\nworld\n"
	cli := &Transport{sshCmd: fakeSSH(t, "exit", payload), relay: "relay", target: "gpu.tunn", port: "22"}
	cli.SetResumeFallback(true) // skip banner peek so every byte is drained here
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	rw, err := cli.DialRelay(ctx)
	if err != nil {
		t.Fatalf("DialRelay: %v", err)
	}
	defer rw.Close()

	select {
	case <-rw.(*relayPipe).waited:
	case <-time.After(5 * time.Second):
		t.Fatal("child process did not exit")
	}
	if got, err := drain(t, rw, 5*time.Second); err != nil || got != payload {
		t.Fatalf("read after child exit = (%q, %v), want %q", got, err, payload)
	}
}

func startDiagTestSSHServer(t *testing.T, handler func(cmd string, ch ssh.Channel)) (string, ssh.Signer, *atomic.Value) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatal(err)
	}
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}
	var gotUser atomic.Value
	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, _ ssh.PublicKey) (*ssh.Permissions, error) {
			gotUser.Store(meta.User())
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(conn net.Conn) {
				defer conn.Close()
				ssc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer ssc.Close()
				go ssh.DiscardRequests(reqs)
				for newChan := range chans {
					if newChan.ChannelType() != "session" {
						_ = newChan.Reject(ssh.UnknownChannelType, "unsupported")
						continue
					}
					ch, chReqs, err := newChan.Accept()
					if err != nil {
						return
					}
					go func() {
						defer ch.Close()
						for req := range chReqs {
							if req.Type != "exec" {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								continue
							}
							var p struct{ Command string }
							if err := ssh.Unmarshal(req.Payload, &p); err != nil {
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
								return
							}
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							handler(p.Command, ch)
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(&struct{ Status uint32 }{Status: 0}))
							return
						}
					}()
				}
			}(c)
		}
	}()
	return ln.Addr().String(), clientSigner, &gotUser
}

// TestDialDiagInProcess verifies that Transport.DialDiag runs in-process via
// DialRelaySSH without spawning ssh subprocesses, forwards stdin/stdout/CloseWrite,
// captures remote stderr into Reason(), and has no sentEOF race on concurrent
// Write + Close.
func TestDialDiagInProcess(t *testing.T) {
	t.Parallel()

	t.Run("duplex_closewrite_and_reason", func(t *testing.T) {
		t.Parallel()
		var gotCmd atomic.Value
		addr, signer, gotUser := startDiagTestSSHServer(t, func(cmd string, ch ssh.Channel) {
			gotCmd.Store(cmd)
			_, _ = io.WriteString(ch.Stderr(), "tunn.sh: node diag note\n")
			reqBytes, _ := io.ReadAll(ch)
			_, _ = ch.Write(append([]byte("echo:"), reqBytes...))
		})
		dataDir := t.TempDir()
		var gotOpts sshresolve.RelayDialOptions
		tr := &Transport{
			sshCmd: []string{"/nonexistent-ssh"},
			relay:  addr,
			target: "gpu.tunn",
			port:   "22",
			dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				gotOpts = opts
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.DataDir = dataDir
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, os.ErrNotExist }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		}

		ds, err := tr.DialDiag(context.Background())
		if err != nil {
			t.Fatalf("DialDiag: %v", err)
		}
		defer ds.Close()

		if gotOpts.User != "tunn" || gotOpts.ConfigHost != "gpu.tunn" {
			t.Errorf("opts = (user=%q configHost=%q), want (tunn, gpu.tunn)", gotOpts.User, gotOpts.ConfigHost)
		}
		if u, _ := gotUser.Load().(string); u != "tunn" {
			t.Errorf("server saw user %q, want tunn", u)
		}
		if _, err := io.WriteString(ds, "ping-body"); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if err := ds.CloseWrite(); err != nil {
			t.Fatalf("CloseWrite: %v", err)
		}
		got, err := drain(t, ds, 5*time.Second)
		if err != nil || got != "echo:ping-body" {
			t.Fatalf("read = (%q, %v), want %q", got, err, "echo:ping-body")
		}
		if cmd, _ := gotCmd.Load().(string); cmd != "diag gpu.tunn" {
			t.Errorf("exec cmd = %q, want %q", cmd, "diag gpu.tunn")
		}
		if r := ds.Reason(); r != "tunn.sh: node diag note" {
			t.Errorf("Reason() = %q, want %q", r, "tunn.sh: node diag note")
		}
	})

	t.Run("concurrent_write_and_close_no_race", func(t *testing.T) {
		t.Parallel()
		addr, signer, _ := startDiagTestSSHServer(t, func(_ string, ch ssh.Channel) {
			_, _ = io.Copy(io.Discard, ch)
		})
		dataDir := t.TempDir()
		tr := &Transport{
			sshCmd: []string{"/nonexistent-ssh"},
			relay:  addr,
			target: "gpu.tunn",
			port:   "22",
			dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.DataDir = dataDir
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, os.ErrNotExist }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		}

		ds, err := tr.DialDiag(context.Background())
		if err != nil {
			t.Fatalf("DialDiag: %v", err)
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			payload := []byte("diag-frame\n")
			for range 64 {
				if _, err := ds.Write(payload); err != nil {
					return
				}
			}
		}()
		go func() {
			defer wg.Done()
			time.Sleep(5 * time.Millisecond)
			_ = ds.Close()
		}()
		wg.Wait()
	})

	t.Run("blackhole_write_close_does_not_deadlock", func(t *testing.T) {
		t.Parallel()
		addr, signer, _ := startDiagTestSSHServer(t, func(_ string, ch ssh.Channel) {
			_, _ = io.Copy(io.Discard, ch)
		})
		var bwConn atomic.Pointer[blackholeWriteConn]
		tr := &Transport{
			sshCmd: []string{"/nonexistent-ssh"},
			relay:  addr,
			target: "gpu.tunn",
			port:   "22",
			dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", opts.Relay)
				if err != nil {
					return nil, false, err
				}
				bw := newBlackholeWriteConn(raw)
				bwConn.Store(bw)
				cfg := &ssh.ClientConfig{
					User:            opts.User,
					Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
					HostKeyCallback: ssh.InsecureIgnoreHostKey(),
					Timeout:         5 * time.Second,
				}
				c, chans, reqs, err := ssh.NewClientConn(bw, opts.Relay, cfg)
				if err != nil {
					_ = bw.Close()
					return nil, false, err
				}
				return ssh.NewClient(c, chans, reqs), false, nil
			},
		}

		ds, err := tr.DialDiag(context.Background())
		if err != nil {
			t.Fatalf("DialDiag: %v", err)
		}
		bw := bwConn.Load()
		if bw == nil {
			t.Fatal("expected blackholeWriteConn to be installed")
		}
		bw.block.Store(true)

		writeErrCh := make(chan error, 1)
		go func() {
			_, err := ds.Write([]byte("blocked-diag-frame\n"))
			writeErrCh <- err
		}()

		select {
		case <-bw.blocked:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for Write to block on blackhole socket")
		}

		closeErrCh := make(chan error, 1)
		go func() {
			closeErrCh <- ds.Close()
		}()

		select {
		case err := <-closeErrCh:
			if err != nil {
				t.Fatalf("Close returned error: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("diagSession.Close deadlocked while concurrent Write held handshakeTransport.mu")
		}

		select {
		case err := <-writeErrCh:
			if err == nil {
				t.Fatal("blocked Write succeeded unexpectedly after Close")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("blocked Write did not unblock after diagSession.Close")
		}
	})

	t.Run("eof_waits_for_stderr_drain", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			errb := &syncBuffer{}
			stderrDone := make(chan struct{})
			ds := &diagSession{
				stdout:     strings.NewReader(""),
				errb:       errb,
				stderrDone: stderrDone,
			}
			readErrCh := make(chan error, 1)
			go func() {
				_, err := ds.Read(make([]byte, 16))
				readErrCh <- err
			}()
			synctest.Wait()
			select {
			case err := <-readErrCh:
				t.Fatalf("Read returned %v before stderr drain completed", err)
			default:
			}
			_, _ = errb.Write([]byte("tunn.sh: node too old\n"))
			close(stderrDone)
			synctest.Wait()
			select {
			case err := <-readErrCh:
				if err != io.EOF {
					t.Fatalf("Read error = %v, want io.EOF", err)
				}
			default:
				t.Fatal("Read remained blocked after stderr drain completed")
			}
			if r := ds.Reason(); r != "tunn.sh: node too old" {
				t.Fatalf("Reason() = %q, want %q", r, "tunn.sh: node too old")
			}
		})
	})

	t.Run("close_waits_for_stderr_drain", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			errb := &syncBuffer{}
			stderrDone := make(chan struct{})
			ds := &diagSession{
				errb:       errb,
				stderrDone: stderrDone,
			}
			closeErrCh := make(chan error, 1)
			go func() {
				closeErrCh <- ds.Close()
			}()
			synctest.Wait()
			select {
			case err := <-closeErrCh:
				t.Fatalf("Close returned %v before stderr drain completed", err)
			default:
			}
			_, _ = errb.Write([]byte("tunn.sh: closed diag note\n"))
			close(stderrDone)
			synctest.Wait()
			select {
			case err := <-closeErrCh:
				if err != nil {
					t.Fatalf("Close error = %v, want nil", err)
				}
			default:
				t.Fatal("Close remained blocked after stderr drain completed")
			}
			if r := ds.Reason(); r != "tunn.sh: closed diag note" {
				t.Fatalf("Reason() = %q, want %q", r, "tunn.sh: closed diag note")
			}
		})
	})

	t.Run("immediate_stderr_refusal_reason", func(t *testing.T) {
		t.Parallel()
		addr, signer, _ := startDiagTestSSHServer(t, func(_ string, ch ssh.Channel) {
			_, _ = io.WriteString(ch.Stderr(), "tunn.sh: node offline\n")
		})
		dataDir := t.TempDir()
		tr := &Transport{
			sshCmd: []string{"/nonexistent-ssh"},
			relay:  addr,
			target: "gpu.tunn",
			port:   "22",
			dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				opts.Signers = []ssh.Signer{signer}
				opts.Mode = "off"
				opts.DataDir = dataDir
				opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, os.ErrNotExist }
				opts.UserHome = func() (string, error) { return dataDir, nil }
				return sshresolve.DialRelaySSH(ctx, opts)
			},
		}
		ds, err := tr.DialDiag(context.Background())
		if err != nil {
			t.Fatalf("DialDiag: %v", err)
		}
		defer ds.Close()
		got, err := drain(t, ds, 5*time.Second)
		if err != nil || got != "" {
			t.Fatalf("read = (%q, %v), want empty EOF", got, err)
		}
		if r := ds.Reason(); r != "tunn.sh: node offline" {
			t.Fatalf("Reason() = %q, want %q", r, "tunn.sh: node offline")
		}
	})
}

type blackholeWriteConn struct {
	net.Conn
	block     atomic.Bool
	blocked   chan struct{}
	blockOnce sync.Once
	closed    chan struct{}
	closeOnce sync.Once
}

func newBlackholeWriteConn(c net.Conn) *blackholeWriteConn {
	return &blackholeWriteConn{
		Conn:    c,
		blocked: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (b *blackholeWriteConn) Write(p []byte) (int, error) {
	if b.block.Load() {
		b.blockOnce.Do(func() { close(b.blocked) })
		<-b.closed
		return 0, net.ErrClosed
	}
	return b.Conn.Write(p)
}

func (b *blackholeWriteConn) Close() error {
	b.closeOnce.Do(func() { close(b.closed) })
	return b.Conn.Close()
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
	common := []string{"-T", "ConnectTimeout=5", "ServerAliveInterval=15", "ServerAliveCountMax=2", "ProxyCommand=" + cli.proxyCmd, "-p 2222"}
	for _, tc := range []struct {
		goos         string
		want, banned []string
	}{
		{"linux", append(common, "ControlMaster=auto", "ControlPath=", "ControlPersist=300"), nil},
		{"windows", common, []string{"ControlMaster", "ControlPath", "ControlPersist"}},
	} {
		assertArgsFlags(t, tc.goos+" baseArgsFor", strings.Join(cli.baseArgsFor(tc.goos, cli.proxyCmd), " "), tc.want, tc.banned)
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

// TestSubprocessEnvStripsPosixFDState pins that DialRelay and
// signalClient.launch strip Win32-OpenSSH's *_POSIX_FD_STATE var.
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

	// 2. signalClient.launch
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

	// 3. syncCmdWithSSH (used by SpawnSyncWithSSH)
	var sawKeep bool
	for _, entry := range syncCmdWithSSH("/usr/local/bin/tunn", "relay", dir, dir, nil).Env {
		k, v, _ := strings.Cut(entry, "=")
		if strings.EqualFold(k, fdKey) {
			t.Fatalf("syncCmdWithSSH leaked %q", entry)
		}
		sawKeep = sawKeep || (k == keepKey && v == "ok")
	}
	if !sawKeep {
		t.Fatalf("syncCmdWithSSH dropped %s", keepKey)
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

// TestEnsureControlMasterFingerprintSidecar verifies Layer 2:
//   - ControlSocketPath() remains <runtimeDir>/%C unchanged;
//   - missing or empty .cm-fp does NOT trigger -O stop (runs normal -O check and records fp);
//   - matching .cm-fp runs normal -O check;
//   - present non-empty mismatched .cm-fp forces -O stop (never -O exit) and updates .cm-fp.
func TestEnsureControlMasterFingerprintSidecar(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Parallel()

	t.Run("control_socket_path_unchanged", func(t *testing.T) {
		t.Parallel()
		got := ControlSocketPath()
		if filepath.Base(got) != "%C" {
			t.Fatalf("ControlSocketPath() = %q, want base %%C", got)
		}
	})

	t.Run("missing_then_matching_then_mismatched", func(t *testing.T) {
		t.Parallel()
		ctrlDir := t.TempDir()
		fpPath := filepath.Join(ctrlDir, controlMasterFingerprintFile)
		var curFP atomic.Value
		curFP.Store("en0:192.168.1.5/24;")

		ssh, logPath := recordControlMasterFakeSSH(t, 0)
		cli := &Transport{
			sshCmd:         ssh,
			relay:          "tunn.sh:2222",
			target:         "gpu.tunn",
			port:           "22",
			controlDir:     ctrlDir,
			netFingerprint: func() string { return curFP.Load().(string) },
		}
		ctx := context.Background()

		// 1. Missing .cm-fp -> must run -O check (NO -O stop) and record fp.
		rw, err := cli.DialRelay(ctx)
		if err != nil {
			t.Fatalf("dial 1 (missing .cm-fp): %v", err)
		}
		_ = rw.Close()
		b, err := os.ReadFile(fpPath)
		if err != nil || string(b) != "en0:192.168.1.5/24;" {
			t.Fatalf(".cm-fp after dial 1 = (%q, %v), want %q", string(b), err, "en0:192.168.1.5/24;")
		}

		// 2. Matching .cm-fp -> must run -O check (NO -O stop).
		rw, err = cli.DialRelay(ctx)
		if err != nil {
			t.Fatalf("dial 2 (matching .cm-fp): %v", err)
		}
		_ = rw.Close()

		// 3. Mismatched .cm-fp -> must force -O stop (never -O exit) and update .cm-fp.
		curFP.Store("en0:172.20.10.2/28;")
		rw, err = cli.DialRelay(ctx)
		if err != nil {
			t.Fatalf("dial 3 (mismatched .cm-fp): %v", err)
		}
		_ = rw.Close()
		b, err = os.ReadFile(fpPath)
		if err != nil || string(b) != "en0:172.20.10.2/28;" {
			t.Fatalf(".cm-fp after dial 3 = (%q, %v), want %q", string(b), err, "en0:172.20.10.2/28;")
		}

		// 4. Subsequent dial on same new fp -> back to -O check.
		rw, err = cli.DialRelay(ctx)
		if err != nil {
			t.Fatalf("dial 4 (steady new fp): %v", err)
		}
		_ = rw.Close()

		lines := readArgvLog(t, logPath)
		wantOps := []string{"-O check", "-W", "-O check", "-W", "-O stop", "-W", "-O check", "-W"}
		if len(lines) != len(wantOps) {
			t.Fatalf("got %d ssh invocations (%q), want %d (%v)", len(lines), lines, len(wantOps), wantOps)
		}
		for i, op := range wantOps {
			assertArgsFlags(t, "invocation "+strconv.Itoa(i), lines[i], []string{op}, []string{"-O exit"})
		}
	})

	t.Run("empty_sidecar_does_not_force_stop", func(t *testing.T) {
		t.Parallel()
		ctrlDir := t.TempDir()
		fpPath := filepath.Join(ctrlDir, controlMasterFingerprintFile)
		if err := os.WriteFile(fpPath, []byte("   \n"), 0o600); err != nil {
			t.Fatal(err)
		}

		ssh, logPath := recordControlMasterFakeSSH(t, 0)
		cli := &Transport{
			sshCmd:         ssh,
			relay:          "relay",
			target:         "gpu.tunn",
			port:           "22",
			controlDir:     ctrlDir,
			netFingerprint: func() string { return "en0:192.168.1.5/24;" },
		}
		rw, err := cli.DialRelay(context.Background())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		_ = rw.Close()

		lines := readArgvLog(t, logPath)
		wantOps := []string{"-O check", "-W"}
		if len(lines) != len(wantOps) {
			t.Fatalf("got %d ssh invocations (%q), want %d (%v)", len(lines), lines, len(wantOps), wantOps)
		}
		for i, op := range wantOps {
			assertArgsFlags(t, "invocation "+strconv.Itoa(i), lines[i], []string{op}, []string{"-O stop", "-O exit"})
		}
		b, err := os.ReadFile(fpPath)
		if err != nil || string(b) != "en0:192.168.1.5/24;" {
			t.Fatalf(".cm-fp = (%q, %v), want updated fp", string(b), err)
		}
	})
}

// TestRelayPipeFirstReadTimeoutStopsControlMasterOnce verifies Layer 3:
// when resumeFallback is true, hitting os.ErrDeadlineExceeded before any byte
// arrives invokes stopControlMaster once; a timeout after receiving at least
// one byte does not stop the ControlMaster.
func TestRelayPipeFirstReadTimeoutStopsControlMasterOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows; see TestEnsureControlMasterSkipsWindows")
	}
	t.Parallel()

	t.Run("resume_fallback_timeout_before_first_byte_stops_once", func(t *testing.T) {
		t.Parallel()
		ctrlDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "argv.log")
		cli := &Transport{
			sshCmd:         fakeSSH(t, "controlmaster-stall", logPath),
			relay:          "tunn.sh:2222",
			target:         "gpu.tunn",
			port:           "22",
			controlDir:     ctrlDir,
			netFingerprint: func() string { return "en0:192.168.1.5/24;" },
		}
		cli.SetResumeFallback(true)

		rw, err := cli.DialRelay(context.Background())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()

		rp := rw.(*relayPipe)
		if err := rp.SetReadDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline 1: %v", err)
		}
		var buf [16]byte
		if _, err := rp.Read(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Read 1 err = %v, want os.ErrDeadlineExceeded", err)
		}

		// Second timeout before any byte must NOT invoke -O stop a second time.
		if err := rp.SetReadDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline 2: %v", err)
		}
		if _, err := rp.Read(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Read 2 err = %v, want os.ErrDeadlineExceeded", err)
		}

		lines := readArgvLog(t, logPath)
		if len(lines) != 3 {
			t.Fatalf("got %d ssh invocations (%q), want 3 (-O check, -W, -O stop)", len(lines), lines)
		}
		assertArgsFlags(t, "invocation 0", lines[0], []string{"-O check"}, []string{"-O exit"})
		assertArgsFlags(t, "invocation 1", lines[1], []string{"-W"}, []string{"-O exit"})
		assertArgsFlags(t, "invocation 2", lines[2], []string{"-O stop", "ControlPath=" + cli.controlPath(), "-p 2222"}, []string{"-O exit"})
	})

	t.Run("resume_fallback_timeout_after_first_byte_does_not_stop", func(t *testing.T) {
		t.Parallel()
		ctrlDir := t.TempDir()
		logPath := filepath.Join(t.TempDir(), "argv.log")
		cli := &Transport{
			sshCmd:         fakeSSH(t, "controlmaster-stall", logPath, "ok\n"),
			relay:          "tunn.sh:2222",
			target:         "gpu.tunn",
			port:           "22",
			controlDir:     ctrlDir,
			netFingerprint: func() string { return "en0:192.168.1.5/24;" },
		}
		cli.SetResumeFallback(true)

		rw, err := cli.DialRelay(context.Background())
		if err != nil {
			t.Fatalf("DialRelay: %v", err)
		}
		defer rw.Close()

		rp := rw.(*relayPipe)
		var buf [16]byte
		if err := rp.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
			t.Fatalf("SetReadDeadline 1: %v", err)
		}
		n, err := rp.Read(buf[:])
		if err != nil || string(buf[:n]) != "ok\n" {
			t.Fatalf("Read 1 = (%q, %v), want (%q, nil)", string(buf[:n]), err, "ok\n")
		}

		// Subsequent read timeout after gotByte == true must NOT call -O stop.
		if err := rp.SetReadDeadline(time.Now().Add(80 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline 2: %v", err)
		}
		if _, err := rp.Read(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Read 2 err = %v, want os.ErrDeadlineExceeded", err)
		}

		lines := readArgvLog(t, logPath)
		if len(lines) != 2 {
			t.Fatalf("got %d ssh invocations (%q), want 2 (-O check, -W; no -O stop after first byte)", len(lines), lines)
		}
		assertArgsFlags(t, "invocation 0", lines[0], []string{"-O check"}, []string{"-O stop", "-O exit"})
		assertArgsFlags(t, "invocation 1", lines[1], []string{"-W"}, []string{"-O stop", "-O exit"})
	})

	t.Run("no_deadline_reader_triggers_hook_once", func(t *testing.T) {
		t.Parallel()
		rp, _, _ := newNoDeadlineRelayPipe(t)
		var calls atomic.Int32
		rp.onFirstReadTimeout = func() { calls.Add(1) }

		if err := rp.SetReadDeadline(time.Now().Add(40 * time.Millisecond)); err != nil {
			t.Fatalf("SetReadDeadline: %v", err)
		}
		var buf [16]byte
		if _, err := rp.Read(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Read err = %v, want os.ErrDeadlineExceeded", err)
		}
		if _, err := rp.Read(buf[:]); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("Read 2 err = %v, want os.ErrDeadlineExceeded", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("onFirstReadTimeout calls = %d, want 1", got)
		}
	})
}
