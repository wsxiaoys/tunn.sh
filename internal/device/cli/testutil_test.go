package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

const (
	dialCLITestHelperArg = "-tunn-dialcli-helper="
	dialCLITestHelperEnv = "TUNN_DIALCLI_TEST_HELPER"
	dialCLITestDumpPath  = "TUNN_DIALCLI_TEST_DUMP"
	dialCLITestDonePath  = "TUNN_DIALCLI_TEST_DONE"
)

func TestMain(m *testing.M) {
	if len(os.Args) > 1 && strings.HasPrefix(os.Args[1], dialCLITestHelperArg) {
		mode := strings.TrimPrefix(os.Args[1], dialCLITestHelperArg)
		os.Exit(runDialCLIArgHelper(mode, os.Args[2:]))
	}
	if mode := os.Getenv(dialCLITestHelperEnv); mode != "" {
		os.Exit(runDialCLIEnvHelper(mode))
	}
	os.Exit(m.Run())
}

// testExe returns the current test binary path for spawning cross-platform
// helper subprocesses without depending on /bin/sh.
func testExe(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	return exe
}

// splitHelperArgs splits args at the first "--" separator into helper-specific
// params and the trailing ssh argv appended by the production caller.
func splitHelperArgs(args []string) (params, sshArgs []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

func appendFileLine(path, line string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(line + "\n")
	cerr := f.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

func runDialCLIArgHelper(mode string, args []string) int {
	params, sshArgs := splitHelperArgs(args)
	switch mode {
	case "exit":
		if len(params) >= 1 {
			_, _ = os.Stdout.WriteString(params[0])
		}
		return 0
	case "stderr":
		if len(params) >= 1 {
			_, _ = fmt.Fprintln(os.Stderr, params[0])
		}
		return 1
	case "stall":
		for _, a := range sshArgs {
			if a == "-O" {
				return 0
			}
		}
		if len(params) >= 1 && params[0] != "" {
			_, _ = fmt.Fprintln(os.Stderr, params[0])
		}
		time.Sleep(30 * time.Second)
		return 0
	case "env-dump":
		if len(params) < 1 {
			return 2
		}
		if err := os.WriteFile(params[0], []byte(strings.Join(os.Environ(), "\n")+"\n"), 0o644); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		if len(params) >= 2 && params[1] != "" {
			_, _ = os.Stdout.WriteString(params[1])
		}
		return 0
	case "controlmaster":
		if len(params) < 2 {
			return 2
		}
		checkExit, _ := strconv.Atoi(params[1])
		if err := appendFileLine(params[0], strings.Join(sshArgs, " ")); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		for i := 0; i+1 < len(sshArgs); i++ {
			if sshArgs[i] == "-O" {
				switch sshArgs[i+1] {
				case "check":
					return checkExit
				case "stop", "exit":
					return 0
				}
			}
		}
		_, _ = os.Stdout.WriteString("SSH-2.0-test\n")
		return 0
	case "controlmaster-stall":
		if len(params) < 1 {
			return 2
		}
		if err := appendFileLine(params[0], strings.Join(sshArgs, " ")); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		for i := 0; i+1 < len(sshArgs); i++ {
			if sshArgs[i] == "-O" {
				return 0
			}
		}
		// Signal DialRelay's stderrSeen test seam with a blank line after
		// logging argv so slow helper startup cannot race startTimeout, while
		// strings.TrimSpace(errb) stays empty and DialRelay still returns
		// context.DeadlineExceeded.
		_, _ = os.Stderr.WriteString("\n")
		time.Sleep(30 * time.Second)
		return 0
	case "sleep":
		d := 30 * time.Second
		if len(params) >= 1 {
			if parsed, err := time.ParseDuration(params[0]); err == nil {
				d = parsed
			}
		}
		time.Sleep(d)
		return 0
	case "signal-stub":
		if len(params) < 2 {
			return 2
		}
		if err := appendFileLine(params[0], "start"); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		d, err := time.ParseDuration(params[1])
		if err != nil {
			return 2
		}
		time.Sleep(d)
		return 0
	case "signal-blackhole-then-ok":
		if len(params) < 1 {
			return 2
		}
		if err := appendFileLine(params[0], "start"); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		b, err := os.ReadFile(params[0])
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		runNum := strings.Count(strings.TrimSpace(string(b)), "\n") + 1
		br := bufio.NewReader(os.Stdin)
		for {
			var req proto.SignalReq
			if err := proto.ReadSignalReq(br, &req); err != nil {
				return 0
			}
			if runNum == 1 {
				continue // Blackhole everything on invocation 1 (including SignalOpPing).
			}
			switch req.Op {
			case proto.SignalOpPing:
				_ = proto.WriteSignalResp(os.Stdout, proto.SignalResp{ID: req.ID, OK: true})
			case proto.SignalOpResolve:
				payload, _ := json.Marshal(proto.ResolveInfo{
					Name:       fmt.Sprintf("gpu-run-%d", runNum),
					Candidates: []link.Candidate{},
				})
				_ = proto.WriteSignalResp(os.Stdout, proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
			}
		}
	case "signal-denied-then-ok":
		if len(params) < 1 {
			return 2
		}
		if err := appendFileLine(params[0], "start"); err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		b, err := os.ReadFile(params[0])
		if err != nil {
			_, _ = fmt.Fprintln(os.Stderr, err)
			return 2
		}
		runNum := strings.Count(strings.TrimSpace(string(b)), "\n") + 1
		br := bufio.NewReader(os.Stdin)
		for {
			var req proto.SignalReq
			if err := proto.ReadSignalReq(br, &req); err != nil {
				return 0
			}
			switch req.Op {
			case proto.SignalOpPing:
				_ = proto.WriteSignalResp(os.Stdout, proto.SignalResp{ID: req.ID, OK: true})
			case proto.SignalOpResolve:
				if runNum == 1 {
					_ = proto.WriteSignalResp(os.Stdout, proto.SignalResp{
						ID:    req.ID,
						Error: link.ErrDenied,
						Code:  link.ErrCodeDenied,
					})
					continue
				}
				payload, _ := json.Marshal(proto.ResolveInfo{
					Name:       fmt.Sprintf("gpu-run-%d", runNum),
					Candidates: []link.Candidate{},
				})
				_ = proto.WriteSignalResp(os.Stdout, proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
			}
		}
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown dialcli test helper mode: %q\n", mode)
		return 2
	}
}

func runDialCLIEnvHelper(mode string) int {
	if mode != "launch-env-dump" {
		_, _ = fmt.Fprintf(os.Stderr, "unknown dialcli env test helper mode: %q\n", mode)
		return 2
	}
	dumpPath, donePath := os.Getenv(dialCLITestDumpPath), os.Getenv(dialCLITestDonePath)
	if dumpPath == "" || donePath == "" {
		return 2
	}
	if err := os.WriteFile(dumpPath, []byte(strings.Join(os.Environ(), "\n")+"\n"), 0o644); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 2
	}
	if err := os.WriteFile(donePath, nil, 0o644); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, err)
		return 2
	}
	return 0
}

// eventually polls cond until it returns true or timeout elapses.
func eventually(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	if cond() {
		return
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if cond() {
				return
			}
		case <-timer.C:
			if cond() {
				return
			}
			t.Fatalf("timed out after %s waiting for %s", timeout, desc)
		}
	}
}

// shortTempDir creates a short temp dir (Unix sun_path is capped near 108 bytes)
// without touching process env vars.
func shortTempDir(t *testing.T, prefix string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return dir
}

// shortRuntimeDir points XDG_RUNTIME_DIR at a short temp dir and returns it.
func shortRuntimeDir(t *testing.T) string {
	t.Helper()
	dir := shortTempDir(t, "sigrt")
	t.Setenv("XDG_RUNTIME_DIR", dir)
	return dir
}

// unixTestSock returns a socket path in a short temp dir.
func unixTestSock(t *testing.T) string {
	t.Helper()
	return filepath.Join(shortTempDir(t, "sigsock"), "s.sock")
}

// pipeListener is an in-memory net.Listener backed by net.Pipe so
// serveSignalMux tests can run inside a testing/synctest bubble.
type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func newPipeListener() *pipeListener {
	return &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *pipeListener) Addr() net.Addr { return pipeAddr{} }

func (l *pipeListener) dial() (net.Conn, error) {
	client, server := net.Pipe()
	select {
	case l.conns <- server:
		return client, nil
	case <-l.closed:
		_ = client.Close()
		_ = server.Close()
		return nil, net.ErrClosed
	}
}

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "pipe" }

// serveFakeSignalUpstream reads NDJSON SignalReq frames from upRemote and
// invokes handle with a mutex-guarded response writer until EOF.
func serveFakeSignalUpstream(upRemote io.ReadWriteCloser, handle func(req proto.SignalReq, write func(proto.SignalResp))) {
	br := bufio.NewReader(upRemote)
	var wmu sync.Mutex
	write := func(resp proto.SignalResp) {
		wmu.Lock()
		defer wmu.Unlock()
		_ = proto.WriteSignalResp(upRemote, resp)
	}
	for {
		var req proto.SignalReq
		if err := proto.ReadSignalReq(br, &req); err != nil {
			return
		}
		handle(req, write)
	}
}

func startMuxOnListener(t *testing.T, ln net.Listener, up signalUpstream, upRemote io.Closer, idle time.Duration, netCh <-chan netmon.Change, opts *signalMuxOptions) (context.CancelFunc, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		if opts != nil {
			done <- serveSignalMuxWithOpts(ctx, ln, up, nil, idle, netCh, *opts)
		} else {
			done <- serveSignalMux(ctx, ln, up, idle, netCh)
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = upRemote.Close()
		_ = ln.Close()
		<-exited
	})
	return cancel, done
}

// startMuxOnSock binds a Unix listener on sock and starts serveSignalMux
// wired to an in-memory net.Pipe upstream.
func startMuxOnSock(t *testing.T, sock string, idle time.Duration, netCh <-chan netmon.Change, opts *signalMuxOptions) (net.Conn, context.CancelFunc, <-chan error) {
	t.Helper()
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	cancel, done := startMuxOnListener(t, ln, upLocal, upRemote, idle, netCh, opts)
	return upRemote, cancel, done
}

// startMuxOnPipe starts serveSignalMux on an in-memory pipeListener for
// testing/synctest bubbles (pass the bubble's inner t).
func startMuxOnPipe(t *testing.T, idle time.Duration, netCh <-chan netmon.Change, wrap func(net.Conn) signalUpstream) (*pipeListener, net.Conn, context.CancelFunc, <-chan error) {
	t.Helper()
	ln := newPipeListener()
	upLocal, upRemote := net.Pipe()
	var up signalUpstream = upLocal
	if wrap != nil {
		up = wrap(upLocal)
	}
	cancel, done := startMuxOnListener(t, ln, up, upRemote, idle, netCh, nil)
	return ln, upRemote, cancel, done
}

// newTestSignalClient returns an isolated signalClient rooted at rtDir.
func newTestSignalClient(t *testing.T, rtDir string, spawnFn func(relay, sock string) error) signalClient {
	t.Helper()
	if rtDir == "" {
		rtDir = shortTempDir(t, "sigrt")
	}
	return signalClient{runtimeDir: rtDir, sshCmd: []string{"ssh"}, home: rtDir, hasHome: true, hasAgent: true, spawnFn: spawnFn}
}

// launchSignalProxy starts RunSignalProxy or RunSignalProxyPersistent in the
// background, registers cleanup, waits for cfg.socketPath(), and returns
// (sock, cancel, done).
func launchSignalProxy(t *testing.T, persistent bool, cfg SignalProxyConfig) (string, context.CancelFunc, <-chan error) {
	t.Helper()
	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		if persistent {
			done <- RunSignalProxyPersistent(ctx, cfg)
		} else {
			done <- RunSignalProxy(ctx, cfg)
		}
	}()
	t.Cleanup(func() {
		cancel()
		<-exited
	})
	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy never came up on %s: %v", sock, err)
	}
	return sock, cancel, done
}

// waitSignalErr awaits a result on done or fails t after timeout.
func waitSignalErr(t *testing.T, done <-chan error, timeout time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(timeout):
		t.Fatalf("timed out after %s waiting for signal proxy/mux exit", timeout)
		return nil
	}
}

// roundTripConn writes req to c and reads one SignalResp.
func roundTripConn(t *testing.T, c net.Conn, req proto.SignalReq) proto.SignalResp {
	t.Helper()
	if err := proto.WriteSignalReq(c, req); err != nil {
		t.Fatalf("WriteSignalReq: %v", err)
	}
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(c, &resp); err != nil {
		t.Fatalf("ReadSignalResp: %v", err)
	}
	return resp
}
