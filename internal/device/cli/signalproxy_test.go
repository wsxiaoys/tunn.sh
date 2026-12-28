package cli

import (
	"bufio"
	"context"
	"encoding/json"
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

	"tunn.sh/internal/diag"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
)

// shortTempDir creates a short temp dir (a Unix socket path is capped near 108
// bytes, and t.TempDir() can be long) without touching process env vars.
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
	return &pipeListener{
		conns:  make(chan net.Conn),
		closed: make(chan struct{}),
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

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

// fakeNetWatch is a controllable netmon change source for tests: serveSignalMux
// watches changes directly, fire pushes one change by hand, and subscribe is the
// process-wide seam override RunSignalProxy calls (its returned release closes
// stopped, so a test can assert the shared subscription was released).
type fakeNetWatch struct {
	changes  chan netmon.Change
	stopOnce sync.Once
	stopped  chan struct{}
}

func newFakeSignalNetWatch() *fakeNetWatch {
	return &fakeNetWatch{
		changes: make(chan netmon.Change, 1),
		stopped: make(chan struct{}),
	}
}

func (f *fakeNetWatch) subscribe(context.Context) (<-chan netmon.Change, func()) {
	return f.changes, f.stop
}

func (f *fakeNetWatch) stop() { f.stopOnce.Do(func() { close(f.stopped) }) }

// fire delivers one change to the proxy's select loop.
func (f *fakeNetWatch) fire(reason netmon.Reason) { f.changes <- netmon.Change{Reason: reason} }

// TestRuntimeDir pins the runtime-directory rule: TUNN_RUNTIME wins verbatim,
// then $XDG_RUNTIME_DIR/tunn.sh when it is non-empty and absolute, else
// /tmp/tunn-<uid>; the signal socket and lock live inside it.
func TestRuntimeDir(t *testing.T) {
	t.Setenv("TUNN_RUNTIME", "") // hermetic: observe only what this test sets
	abs := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", abs)
	if got, want := runtimeDir(), filepath.Join(abs, "tunn.sh"); got != want {
		t.Fatalf("runtimeDir = %q, want %q", got, want)
	}

	// TUNN_RUNTIME wins verbatim over an absolute XDG_RUNTIME_DIR, and the
	// signal socket/lock follow it — this is the override the dial client needs
	// to place ephemeral sockets outside the systemd runtime dir.
	run := t.TempDir()
	t.Setenv("TUNN_RUNTIME", run)
	if got := runtimeDir(); got != run {
		t.Fatalf("runtimeDir with TUNN_RUNTIME=%q = %q, want %q", run, got, run)
	}
	var sc signalClient
	sockRT, lockRT := sc.socketPath("tunn.sh"), sc.lockPath("tunn.sh")
	if filepath.Dir(sockRT) != run || filepath.Dir(lockRT) != run {
		t.Fatalf("signal paths not under TUNN_RUNTIME: %q %q", sockRT, lockRT)
	}
	t.Setenv("TUNN_RUNTIME", "")

	fallback := filepath.Join("/tmp", "tunn-"+strconv.Itoa(os.Getuid()))
	if runtime.GOOS == "windows" {
		fallback = filepath.Join(os.TempDir(), "tunn")
	}
	for _, v := range []string{"", "relative/dir", "  "} {
		t.Setenv("XDG_RUNTIME_DIR", v)
		if got := runtimeDir(); got != fallback {
			t.Fatalf("runtimeDir with XDG_RUNTIME_DIR=%q = %q, want %q", v, got, fallback)
		}
	}
	// The signal socket and lock live inside runtimeDir(), named by the relay.
	t.Setenv("XDG_RUNTIME_DIR", abs)
	sock, lock := sc.socketPath("tunn.sh"), sc.lockPath("tunn.sh")
	if filepath.Dir(sock) != filepath.Join(abs, "tunn.sh") || filepath.Dir(lock) != filepath.Join(abs, "tunn.sh") {
		t.Fatalf("signal paths not under runtimeDir(): %q %q", sock, lock)
	}
	if !strings.HasSuffix(sock, ".sock") || !strings.HasSuffix(lock, ".lock") || sc.key("tunn.sh") == sc.key("other") {
		t.Fatalf("signal paths malformed: %q %q", sock, lock)
	}
}

// TestServeSignalMuxConcurrent proves two concurrent requests over one upstream
// are multiplexed, not serialized: the upstream reads BOTH requests before
// answering either (which would deadlock if serialized) and answers out of
// order, and each caller still gets its own response by id.
func TestServeSignalMuxConcurrent(t *testing.T) {
	t.Parallel()
	sock := unixTestSock(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	t.Cleanup(func() { upRemote.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveSignalMux(ctx, ln, upLocal, time.Minute, nil) }()

	go func() {
		br := bufio.NewReader(upRemote)
		var reqs []proto.SignalReq
		for i := 0; i < 2; i++ {
			var r proto.SignalReq
			if err := proto.ReadSignalReq(br, &r); err != nil {
				return
			}
			reqs = append(reqs, r)
		}
		// Answer in reverse order: the mux must route by id, not by arrival.
		for i := len(reqs) - 1; i >= 0; i-- {
			payload := json.RawMessage(`{"up":` + strconv.FormatUint(reqs[i].ID, 10) + `}`)
			_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: reqs[i].ID, OK: true, Payload: payload})
		}
	}()

	type result struct {
		resp proto.SignalResp
		err  error
	}
	call := func(localID uint64) result {
		c, err := net.Dial("unix", sock)
		if err != nil {
			return result{err: err}
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if err := proto.WriteSignalReq(c, proto.SignalReq{ID: localID, Op: proto.SignalOpResolve, Target: "x"}); err != nil {
			return result{err: err}
		}
		var resp proto.SignalResp
		err = proto.ReadSignalResp(c, &resp)
		return result{resp, err}
	}

	results := make([]result, 2)
	// Local ids differ from the upstream ids the mux assigns (1, 2), so a
	// response only matches its caller if the mux rewrites the id back.
	localIDs := []uint64{11, 22}
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) { defer wg.Done(); results[i] = call(localIDs[i]) }(i)
	}
	wg.Wait()
	for i, r := range results {
		if r.err != nil {
			t.Fatalf("call %d: %v", i, r.err)
		}
		if r.resp.ID != localIDs[i] || !r.resp.OK {
			t.Fatalf("call %d response = %+v, want id %d", i, r.resp, localIDs[i])
		}
		if !strings.Contains(string(r.resp.Payload), `"up":`) {
			t.Fatalf("call %d payload = %s", i, r.resp.Payload)
		}
	}
	cancel()
	if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("serveSignalMux returned %v", err)
	}
}

// TestServeSignalMuxIdleTimeout proves the idle timer stops the mux and that a
// request resets it: the mux is armed for 200ms, a request arrives at ~150ms, and
// it must survive past the original 200ms deadline (reset to ~350ms) before it
// stops with ErrSignalIdle.
func TestServeSignalMuxIdleTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		defer ln.Close()
		upLocal, upRemote := net.Pipe()
		defer upRemote.Close()
		done := make(chan error, 1)
		go func() { done <- serveSignalMux(context.Background(), ln, upLocal, 200*time.Millisecond, nil) }()

		go func() {
			br := bufio.NewReader(upRemote)
			for {
				var r proto.SignalReq
				if err := proto.ReadSignalReq(br, &r); err != nil {
					return
				}
				if err := proto.WriteSignalResp(upRemote, proto.SignalResp{ID: r.ID, OK: true}); err != nil {
					return
				}
			}
		}()

		// A request at ~150ms must reset the 200ms deadline.
		select {
		case err := <-done:
			t.Fatalf("mux stopped before first request: %v", err)
		case <-time.After(150 * time.Millisecond):
		}
		c, err := ln.dial()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := proto.WriteSignalReq(c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve}); err != nil {
			t.Fatal(err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(c, &resp); err != nil || !resp.OK {
			t.Fatalf("read response: %+v, %v", resp, err)
		}

		// Past the original 200ms deadline: only the reset keeps it alive.
		select {
		case err := <-done:
			t.Fatalf("mux stopped before the reset deadline: %v", err)
		case <-time.After(120 * time.Millisecond):
		}
		// Then it stops once genuinely idle.
		select {
		case err := <-done:
			if !errors.Is(err, ErrSignalIdle) {
				t.Fatalf("serveSignalMux returned %v, want ErrSignalIdle", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("idle timeout did not fire")
		}
	})
}

// TestServeSignalMuxUpstreamDeath proves an upstream EOF fails an in-flight
// request cleanly with the SignalUnavailable marker.
func TestServeSignalMuxUpstreamDeath(t *testing.T) {
	t.Parallel()
	sock := unixTestSock(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- serveSignalMux(context.Background(), ln, upLocal, time.Minute, nil) }()

	// The upstream reads one request, then dies without answering.
	got := make(chan struct{})
	go func() {
		var r proto.SignalReq
		_ = proto.ReadSignalReq(upRemote, &r)
		close(got)
		_ = upRemote.Close()
	}()

	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_ = proto.WriteSignalReq(c, proto.SignalReq{ID: 7, Op: proto.SignalOpResolve})
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(c, &resp); err != nil {
		t.Fatalf("read response: %v", err)
	}
	<-got
	if resp.ID != 7 || resp.Error != proto.SignalUnavailable {
		t.Fatalf("in-flight response = %+v, want id 7 with SignalUnavailable", resp)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("serveSignalMux returned nil after upstream death")
		}
	case <-time.After(time.Second):
		t.Fatal("mux did not stop after upstream death")
	}
}

// TestServeSignalMuxNetChange proves a netmon event tears the mux down at once,
// for both a host wake and an interface switch: an in-flight request fails
// promptly with the SignalUnavailable marker instead of waiting out the caller's
// signalRequestTimeout, the mux returns ErrSignalNetChanged, and the watcher is
// stopped.
func TestServeSignalMuxNetChange(t *testing.T) {
	t.Parallel()
	for _, reason := range []netmon.Reason{netmon.ReasonWake, netmon.ReasonIface} {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()
			sock := unixTestSock(t)
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			upLocal, upRemote := net.Pipe()
			t.Cleanup(func() { upRemote.Close() })

			fw := newFakeSignalNetWatch()
			done := make(chan error, 1)
			go func() { done <- serveSignalMux(context.Background(), ln, upLocal, time.Minute, fw.changes) }()

			// The upstream answers the first request it sees (the warm-up) and
			// deliberately leaves the second in-flight; `echo` reports each
			// request the upstream saw.
			echo := make(chan struct{}, 2)
			go func() {
				br := bufio.NewReader(upRemote)
				n := 0
				for {
					var r proto.SignalReq
					if err := proto.ReadSignalReq(br, &r); err != nil {
						return
					}
					n++
					if n == 1 {
						_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: r.ID, OK: true})
						continue
					}
					echo <- struct{}{}
				}
			}()

			c, err := net.Dial("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))

			// A normal request round-trips first: the mux is known healthy.
			if err := proto.WriteSignalReq(c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve}); err != nil {
				t.Fatal(err)
			}
			var resp proto.SignalResp
			if err := proto.ReadSignalResp(c, &resp); err != nil || !resp.OK {
				t.Fatalf("warm request = %+v, %v", resp, err)
			}

			// A second request the upstream never answers stays in-flight;
			// seeing it on echo proves the mux registered it as pending (its
			// rewritten id reaches the upstream only after the pending entry is
			// recorded), so the teardown below has something to fail.
			if err := proto.WriteSignalReq(c, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-echo:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream never saw the second request")
			}

			// Fire the wake/iface event: the in-flight request must fail with
			// SignalUnavailable well under the production request timeout.
			start := time.Now()
			fw.fire(reason)
			if err := proto.ReadSignalResp(c, &resp); err != nil {
				t.Fatalf("in-flight read after %s: %v", time.Since(start), err)
			}
			if resp.ID != 2 || resp.Error != proto.SignalUnavailable {
				t.Fatalf("in-flight response = %+v, want id 2 with SignalUnavailable", resp)
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("teardown took %v, want prompt", d)
			}

			select {
			case err := <-done:
				if !errors.Is(err, ErrSignalNetChanged) {
					t.Fatalf("serveSignalMux returned %v, want ErrSignalNetChanged", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("serveSignalMux did not stop after net change")
			}
		})
	}
}

// TestRunSignalProxyNetChangeCleanExit proves RunSignalProxy wires the watcher
// in: a netmon event makes it exit cleanly (ErrSignalNetChanged, which the CLI
// maps to exit 0) and unlink its Unix socket, so the next call respawns a fresh
// proxy instead of dialing a stale one.
func TestRunSignalProxyNetChangeCleanExit(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigrt")

	// A stand-in ssh that outlives the test: the proxy holds its upstream open
	// until the netmon event tears it down.
	fw := newFakeSignalNetWatch()
	relay := "netchange.example"
	cfg := SignalProxyConfig{
		Relay:           relay,
		SSH:             []string{testExe(t), dialCLITestHelperArg + "sleep", "30s", "--"},
		runtimeDir:      rtDir,
		subscribeNetmon: fw.subscribe,
		disableSSH443:   true,
	}
	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunSignalProxy(ctx, cfg)
	}()

	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy never came up: %v", err)
	}

	fw.fire(netmon.ReasonWake)

	select {
	case err := <-done:
		if !errors.Is(err, ErrSignalNetChanged) {
			t.Fatalf("RunSignalProxy returned %v, want ErrSignalNetChanged", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("RunSignalProxy did not exit after net change")
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket %s still present after teardown: %v", sock, err)
	}
	select {
	case <-fw.stopped:
	case <-time.After(time.Second):
		t.Fatal("watcher was not stopped")
	}
}

// TestRunSignalProxyDoesNotDeleteReplacedSocket verifies B24: if cfg.Sock is
// replaced by a new socket (new identity) before the old RunSignalProxy finishes
// cleanup, the old proxy does NOT delete the new socket (when the spawn lock is
// released and checked via socketIdentity, when the bound socket identity could
// not be captured, and when the spawn lock is currently held).
func TestRunSignalProxyDoesNotDeleteReplacedSocket(t *testing.T) {
	t.Parallel()
	runReplaceTest := func(t *testing.T, relay string, holdLock bool, socketIDFn func(string) (socketIdentity, error)) {
		t.Helper()
		t.Parallel()
		rtDir := shortTempDir(t, "sigrep")
		fw := newFakeSignalNetWatch()
		var logBuf syncBuffer
		// ready fires when RunSignalProxy reaches subscribeNetmon, which is
		// after it bound cfg.Sock AND recorded its own socket identity and
		// started the upstream child. A bare dial can succeed as soon as
		// net.Listen returns (backlog), which would let the test replace the
		// socket before the proxy captured its identity and race its startup.
		ready := make(chan struct{}, 1)
		subscribe := func(ctx context.Context) (<-chan netmon.Change, func()) {
			ch, stop := fw.subscribe(ctx)
			select {
			case ready <- struct{}{}:
			default:
			}
			return ch, stop
		}
		cfg := SignalProxyConfig{
			Relay:           relay,
			SSH:             []string{testExe(t), dialCLITestHelperArg + "sleep", "30s", "--"},
			Log:             &logBuf,
			runtimeDir:      rtDir,
			subscribeNetmon: subscribe,
			disableSSH443:   true,
			socketIDFn:      socketIDFn,
		}
		sock := cfg.socketPath()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- RunSignalProxy(ctx, cfg)
		}()

		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("proxy exited before becoming ready: %v\nproxy log:\n%s", err, logBuf.String())
		case <-time.After(10 * time.Second):
			t.Fatalf("proxy did not become ready\nproxy log:\n%s", logBuf.String())
		}
		if err := waitForSignal(ctx, sock); err != nil {
			t.Fatalf("proxy never came up: %v\nproxy log:\n%s", err, logBuf.String())
		}

		// Simulate a concurrent spawner replacing sock with a fresh listener
		// (new identity) before the old proxy's defer cleanup runs.
		guard, err := flock.TryLock(cfg.lockPath(), 0o644)
		if err != nil {
			t.Fatalf("failed to acquire spawn lock: %v\nproxy log:\n%s", err, logBuf.String())
		}
		release := func() { _ = guard.Release() }

		var oldID socketIdentity
		if socketIDFn == nil && !holdLock {
			oldID, err = statSocketIdentity(sock)
			if err != nil {
				release()
				t.Fatalf("stat old sock identity: %v\nproxy log:\n%s", err, logBuf.String())
			}
			t.Logf("old socket identity: %s", oldID)
		}

		if err := os.Remove(sock); err != nil {
			release()
			t.Fatalf("remove old sock: %v", err)
		}
		newLn, err := net.Listen("unix", sock)
		if err != nil {
			release()
			t.Fatalf("listen replacement sock: %v", err)
		}
		defer newLn.Close()
		newID, err := statSocketIdentity(sock)
		if err != nil {
			release()
			t.Fatalf("stat replacement sock identity: %v", err)
		}
		t.Logf("replacement socket identity: %s", newID)
		if oldID.valid() && oldID.same(newID) {
			release()
			t.Fatalf("replacement socket identity (%s) unexpectedly matched old socket identity (%s)", newID, oldID)
		}
		if !holdLock {
			release()
		} else {
			defer release()
		}

		// Trigger teardown of the old proxy.
		fw.fire(netmon.ReasonWake)
		select {
		case err := <-done:
			if !errors.Is(err, ErrSignalNetChanged) {
				t.Fatalf("RunSignalProxy returned %v, want ErrSignalNetChanged\nproxy log:\n%s", err, logBuf.String())
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("RunSignalProxy did not exit after net change\nproxy log:\n%s", logBuf.String())
		}

		if _, err := os.Stat(sock); err != nil {
			t.Fatalf("replacement socket was deleted by old proxy: %v (old=%s new=%s)\nproxy log:\n%s", err, oldID, newID, logBuf.String())
		}
		curID, err := statSocketIdentity(sock)
		if err != nil {
			t.Fatalf("stat current sock identity: %v (old=%s new=%s)\nproxy log:\n%s", err, oldID, newID, logBuf.String())
		}
		if !newID.same(curID) {
			t.Fatalf("socket identity changed unexpectedly (old=%s new=%s current=%s)\nproxy log:\n%s", oldID, newID, curID, logBuf.String())
		}
		if !signalDialable(sock) {
			t.Fatalf("replacement socket is no longer dialable (old=%s new=%s current=%s)\nproxy log:\n%s", oldID, newID, curID, logBuf.String())
		}
	}

	t.Run("samefile_guard", func(t *testing.T) {
		t.Parallel()
		t.Run("replaced_socket", func(t *testing.T) {
			runReplaceTest(t, "replace-samefile.example", false, nil)
		})
		t.Run("identity_unknown", func(t *testing.T) {
			runReplaceTest(t, "replace-unknown.example", false, func(string) (socketIdentity, error) {
				return socketIdentity{}, errors.New("injected identity failure")
			})
		})
	})
	t.Run("trylock_guard", func(t *testing.T) {
		runReplaceTest(t, "replace-trylock_guard.example", true, nil)
	})
}

// TestSignalRequestRespawns proves the caller half: after the upstream dies and
// the proxy is gone, the next request transparently respawns a fresh proxy and
// succeeds.
func TestSignalRequestRespawns(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigrt")

	var (
		mu    sync.Mutex
		kills []func()
		spawn int
	)
	sig := signalClient{
		runtimeDir: rtDir,
		spawnFn: func(relay, sock string) error {
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return err
			}
			upLocal, upRemote := net.Pipe()
			mu.Lock()
			spawn++
			kills = append(kills, func() { upRemote.Close() })
			mu.Unlock()
			t.Cleanup(func() {
				_ = upRemote.Close()
				_ = ln.Close()
			})
			go serveSignalMux(context.Background(), ln, upLocal, time.Minute, nil)
			go func() {
				br := bufio.NewReader(upRemote)
				for {
					var r proto.SignalReq
					if err := proto.ReadSignalReq(br, &r); err != nil {
						return
					}
					_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: r.ID, OK: true,
						Payload: json.RawMessage(`{"name":"gpu","candidates":[]}`)})
				}
			}()
			return nil
		},
	}

	relay := "tunn.sh"
	resp, err := sig.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
	if err != nil || !resp.OK {
		t.Fatalf("first signalRequest: %+v, %v", resp, err)
	}
	// Kill the upstream: the proxy stops; its stale socket file is left behind.
	mu.Lock()
	kills[0]()
	mu.Unlock()
	eventually(t, 2*time.Second, "stale socket to clear", func() bool {
		return !signalDialable(sig.socketPath(relay))
	})

	resp, err = sig.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
	if err != nil || !resp.OK {
		t.Fatalf("respawned signalRequest: %+v, %v", resp, err)
	}
	mu.Lock()
	n := spawn
	mu.Unlock()
	if n != 2 {
		t.Fatalf("spawned %d proxies, want 2", n)
	}
}

// TestServeSignalMuxNoIdleTimeout proves a negative idle disables the timer (the
// `tunn _up` case): the mux survives well past what a short positive timeout
// would allow, and still stops on upstream close.
func TestServeSignalMuxNoIdleTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		defer ln.Close()
		upLocal, upRemote := net.Pipe()
		defer upRemote.Close()
		done := make(chan error, 1)
		go func() { done <- serveSignalMux(context.Background(), ln, upLocal, PersistentSignalIdle, nil) }()

		go func() {
			br := bufio.NewReader(upRemote)
			for {
				var r proto.SignalReq
				if err := proto.ReadSignalReq(br, &r); err != nil {
					return
				}
				if err := proto.WriteSignalResp(upRemote, proto.SignalResp{ID: r.ID, OK: true}); err != nil {
					return
				}
			}
		}()

		select {
		case err := <-done:
			t.Fatalf("mux stopped with a disabled idle timer: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		c, err := ln.dial()
		if err != nil {
			t.Fatalf("mux listener not serving with the idle timer disabled: %v", err)
		}
		if err := proto.WriteSignalReq(c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve}); err != nil {
			_ = c.Close()
			t.Fatalf("write probe request: %v", err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(c, &resp); err != nil || !resp.OK {
			_ = c.Close()
			t.Fatalf("probe response = %+v, %v", resp, err)
		}
		_ = c.Close()

		_ = upRemote.Close()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("mux did not stop after upstream close")
		}
	})
}

// signalStub returns a stand-in ssh command that appends one line to logPath on
// every invocation and then sleeps for sleepFor as a single process so the
// supervisor's teardown kills it outright (no orphaned child).
func signalStub(t *testing.T, logPath, sleepFor string) []string {
	t.Helper()
	return []string{testExe(t), dialCLITestHelperArg + "signal-stub", logPath, sleepFor, "--"}
}

// signalStarts counts upstream starts recorded by the stand-in ssh.
func signalStarts(t *testing.T, path string) int {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// waitSignalStarts polls until at least want upstream starts are recorded, or
// within elapses.
func waitSignalStarts(t *testing.T, path string, want int, within time.Duration) bool {
	t.Helper()
	if signalStarts(t, path) >= want {
		return true
	}
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	timer := time.NewTimer(within)
	defer timer.Stop()
	for {
		select {
		case <-ticker.C:
			if signalStarts(t, path) >= want {
				return true
			}
		case <-timer.C:
			return signalStarts(t, path) >= want
		}
	}
}

// TestRunSignalProxyPersistentRebuildsNowOnNetChange proves the supervisor
// rebuilds the upstream stream immediately (not after reconnectDelay)
// when RunSignalProxy returns ErrSignalNetChanged. The reconnect delay is set
// to 10s, so only an immediate rebuild can produce the second upstream inside
// the 2s window; a wake or interface switch is a deliberately torn-down
// stream, and the caller must not be left without a warm socket for seconds.
func TestRunSignalProxyPersistentRebuildsNowOnNetChange(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigrt")
	logPath := filepath.Join(t.TempDir(), "starts")

	fw := newFakeSignalNetWatch()

	// An upstream that stays alive until the netmon teardown kills it.
	sshCmd := signalStub(t, logPath, "30s")

	relay := "127.0.0.1:9"
	cfg := SignalProxyConfig{
		Relay:           relay,
		SSH:             sshCmd,
		runtimeDir:      rtDir,
		reconnectDelay:  10 * time.Second,
		subscribeNetmon: fw.subscribe,
		disableSSH443:   true,
	}
	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunSignalProxyPersistent(ctx, cfg)
	}()

	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy never came up: %v", err)
	}
	if !waitSignalStarts(t, logPath, 1, 3*time.Second) {
		t.Fatal("the first upstream never started")
	}

	// Fire a wake: the mux exits with ErrSignalNetChanged and the supervisor
	// must rebuild at once, well inside the 10s reconnect delay.
	start := time.Now()
	fw.fire(netmon.ReasonWake)
	if !waitSignalStarts(t, logPath, 2, 2*time.Second) {
		t.Fatalf("second upstream did not start within 2s of the net change (waited reconnectDelay?)")
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("second upstream started after %v, want < 2s", d)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunSignalProxyPersistent returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("persistent supervisor did not stop after cancel")
	}
}

// TestRunSignalProxyPersistentWaitsAfterRealFailure proves the reconnect delay
// is kept for a genuine upstream failure: an upstream that dies on its own is
// not rebuilt until reconnectDelay has elapsed, so an unreachable relay
// cannot spin-loop ssh.
func TestRunSignalProxyPersistentWaitsAfterRealFailure(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigrt")
	logPath := filepath.Join(t.TempDir(), "starts")

	const delay = 700 * time.Millisecond

	// An upstream that exits on its own: RunSignalProxy returns a plain
	// "upstream ended" error, not ErrSignalNetChanged.
	sshCmd := signalStub(t, logPath, "50ms")

	relay := "127.0.0.1:9"
	cfg := SignalProxyConfig{
		Relay:          relay,
		SSH:            sshCmd,
		runtimeDir:     rtDir,
		reconnectDelay: delay,
		disableSSH443:  true,
	}
	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunSignalProxyPersistent(ctx, cfg)
	}()

	if !waitSignalStarts(t, logPath, 1, 3*time.Second) {
		t.Fatal("the first upstream never started")
	}
	first := time.Now()
	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy never came up: %v", err)
	}
	if !waitSignalStarts(t, logPath, 2, 3*time.Second) {
		t.Fatal("the supervisor never rebuilt the upstream after a real failure")
	}
	if d := time.Since(first); d < delay*3/4 {
		t.Fatalf("second upstream started %v after the first, want >= ~%v (must wait reconnectDelay)", d, delay)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunSignalProxyPersistent returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("persistent supervisor did not stop after cancel")
	}
	if signalDialable(sock) {
		t.Error("socket still dialable after cancel")
	}
}

// TestSignalRequestRespectsContextDeadlineWithoutRetry verifies that the
// desktop signaling timeout constants match the canonical 25s bounds (exceeding
// the server's 20s cold-wake wait) and that a stalled `_signal` proxy fails
// promptly when the caller context expires (without spawning or retrying for
// another timeout window).
func TestSignalRequestRespectsContextDeadlineWithoutRetry(t *testing.T) {
	t.Parallel()
	if link.PunchTimeout != 25*time.Second || link.RelaySignalTimeout != 25*time.Second || diag.ResolveTimeout != 25*time.Second {
		t.Fatalf("timeouts = (%v, %v, %v), want all 25s", link.PunchTimeout, link.RelaySignalTimeout, diag.ResolveTimeout)
	}
	if signalRequestTimeout != link.PunchTimeout {
		t.Fatalf("signalRequestTimeout = %v, want link.PunchTimeout (%v)", signalRequestTimeout, link.PunchTimeout)
	}

	rtDir := shortTempDir(t, "sigstall")
	relay := "tunn.sh"
	spawned := 0
	sc := signalClient{
		runtimeDir: rtDir,
		sshCmd:     []string{"ssh"},
		home:       rtDir,
		hasHome:    true,
		hasAgent:   true,
		spawnFn: func(string, string) error {
			spawned++
			return errors.New("unexpected spawn after ctx deadline")
		},
	}
	sock := sc.socketPath(relay)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	// Accept connections and read requests, but never answer (simulating a
	// half-open upstream `_signal` stream).
	var accepted []net.Conn
	var mu sync.Mutex
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			accepted = append(accepted, c)
			mu.Unlock()
			go func(c net.Conn) {
				var req proto.SignalReq
				_ = proto.ReadSignalReq(c, &req)
			}(c)
		}
	}()
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		mu.Unlock()
	})

	tr := &Transport{
		relay:  relay,
		target: "gpu.tunn",
		port:   "22",
		signal: sc,
	}

	// Verify Resolve, Relay, and StartPunch().Exchange all fail at the caller's
	// deadline without triggering a spawn/retry.
	for _, tc := range []struct {
		name string
		call func(context.Context) error
	}{
		{"Resolve", func(ctx context.Context) error { _, err := tr.Resolve(ctx); return err }},
		{"Relay", func(ctx context.Context) error { _, err := tr.Relay(ctx, link.RelayReq{}); return err }},
		{"Exchange", func(ctx context.Context) error {
			p, err := tr.StartPunch(ctx)
			if err != nil {
				return err
			}
			defer p.Close()
			_, err = p.Exchange(link.PunchReq{})
			return err
		}},
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		start := time.Now()
		err := tc.call(ctx)
		elapsed := time.Since(start)
		cancel()
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s error = %v, want context.DeadlineExceeded", tc.name, err)
		}
		if elapsed > time.Second {
			t.Fatalf("%s took %v, want ~60ms", tc.name, elapsed)
		}
	}
	if spawned != 0 {
		t.Fatalf("spawnFn called %d times after context deadline, want 0", spawned)
	}
}

// TestSignalMuxTouchAndArmIdleAfterStop verifies that calling touch() or
// armIdle() after stop() does not re-arm the idle timer.
func TestSignalMuxTouchAndArmIdleAfterStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		defer ln.Close()
		upLocal, upRemote := net.Pipe()
		defer upRemote.Close()

		p := &signalMux{
			ln:      ln,
			up:      upLocal,
			idle:    100 * time.Millisecond,
			conns:   map[*signalClientConn]struct{}{},
			pending: map[uint64]*pendingSignal{},
			done:    make(chan struct{}),
		}
		p.armIdle()
		p.stop(errors.New("stopped"))

		p.touch()
		p.armIdle()

		p.mu.Lock()
		stopped := p.stopped
		timer := p.idleTimer
		p.mu.Unlock()
		if !stopped {
			t.Fatal("p.stopped = false after stop")
		}
		if timer != nil {
			t.Fatal("p.idleTimer != nil after touch/armIdle post-stop")
		}

		// Advance past the idle interval: no timer should remain armed.
		time.Sleep(250 * time.Millisecond)
	})
}

// raceAcceptListener delivers a single accepted connection only after release
// is closed, reproducing the window where stop() runs between ln.Accept()
// returning and acceptLoop() locking p.mu.
type raceAcceptListener struct {
	entered chan struct{}
	release chan struct{}
	conn    net.Conn
	once    sync.Once
}

func (l *raceAcceptListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() {
		close(l.entered)
		<-l.release
		c = l.conn
	})
	if c != nil {
		return c, nil
	}
	return nil, net.ErrClosed
}

func (l *raceAcceptListener) Close() error   { return nil }
func (l *raceAcceptListener) Addr() net.Addr { return pipeAddr{} }

// TestSignalMuxAcceptAfterStopDoesNotLeakConn verifies that a connection
// returned by ln.Accept() concurrently with or right after stop() is closed
// immediately and is not inserted into p.conns.
func TestSignalMuxAcceptAfterStopDoesNotLeakConn(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		client, server := net.Pipe()
		defer client.Close()
		upLocal, upRemote := net.Pipe()
		defer upRemote.Close()

		ln := &raceAcceptListener{
			entered: make(chan struct{}),
			release: make(chan struct{}),
			conn:    server,
		}
		p := &signalMux{
			ln:      ln,
			up:      upLocal,
			idle:    time.Minute,
			conns:   map[*signalClientConn]struct{}{},
			pending: map[uint64]*pendingSignal{},
			done:    make(chan struct{}),
		}

		loopDone := make(chan struct{})
		go func() {
			defer close(loopDone)
			p.acceptLoop()
		}()

		<-ln.entered
		p.stop(errors.New("stopped"))
		close(ln.release)

		<-loopDone

		p.mu.Lock()
		nConns := len(p.conns)
		p.mu.Unlock()
		if nConns != 0 {
			t.Fatalf("len(p.conns) = %d after stop, want 0", nConns)
		}

		// The server side must have been closed by acceptLoop.
		var buf [1]byte
		if _, err := client.Read(buf[:]); err == nil {
			t.Fatal("client.Read succeeded; expected closed connection")
		}
	})
}

// TestSignalMuxServeConnAfterStopDoesNotInsertPending verifies that a request
// read by serveConn after stop() receives SignalUnavailable and is not inserted
// into p.pending.
func TestSignalMuxServeConnAfterStopDoesNotInsertPending(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		defer ln.Close()
		upLocal, upRemote := net.Pipe()
		defer upRemote.Close()

		p := &signalMux{
			ln:      ln,
			up:      upLocal,
			idle:    time.Minute,
			conns:   map[*signalClientConn]struct{}{},
			pending: map[uint64]*pendingSignal{},
			done:    make(chan struct{}),
		}
		p.stop(errors.New("stopped"))

		client, server := net.Pipe()
		defer client.Close()
		serveDone := make(chan struct{})
		go func() {
			defer close(serveDone)
			p.serveConn(&signalClientConn{Conn: server})
		}()

		if err := proto.WriteSignalReq(client, proto.SignalReq{ID: 42, Op: proto.SignalOpResolve}); err != nil {
			t.Fatalf("WriteSignalReq: %v", err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(client, &resp); err != nil {
			t.Fatalf("ReadSignalResp: %v", err)
		}
		if resp.ID != 42 || resp.Error != proto.SignalUnavailable {
			t.Fatalf("resp = %+v, want id 42 with SignalUnavailable", resp)
		}

		<-serveDone

		p.mu.Lock()
		nPending := len(p.pending)
		nConns := len(p.conns)
		p.mu.Unlock()
		if nPending != 0 || nConns != 0 {
			t.Fatalf("after serveConn exit: pending=%d conns=%d, want 0/0", nPending, nConns)
		}
	})
}

// TestSignalMuxRetireOp verifies the local-only signalOpRetire op: a cutoff
// before the mux started replies OK without stopping the mux or forwarding
// upstream; a cutoff after the mux started replies OK and stops serveSignalMux
// with ErrSignalRetired without forwarding upstream.
func TestSignalMuxRetireOp(t *testing.T) {
	t.Parallel()
	sock := unixTestSock(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	t.Cleanup(func() { _ = upRemote.Close() })

	var upOpsMu sync.Mutex
	var upOps []string
	go func() {
		br := bufio.NewReader(upRemote)
		for {
			var r proto.SignalReq
			if err := proto.ReadSignalReq(br, &r); err != nil {
				return
			}
			upOpsMu.Lock()
			upOps = append(upOps, r.Op)
			upOpsMu.Unlock()
			payload, _ := json.Marshal(proto.ResolveInfo{Name: "gpu.tunn"})
			_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveSignalMux(ctx, ln, upLocal, time.Minute, nil) }()

	// 1. Cutoff before mux start: replies OK with retired=false, does not stop mux.
	rawOld, _ := signalPayload(signalRetireReq{Before: time.Now().Add(-time.Hour)})
	resp, err := signalRoundTrip(ctx, sock, proto.SignalReq{ID: 1, Op: signalOpRetire, Payload: rawOld})
	if err != nil || !resp.OK {
		t.Fatalf("stale-cutoff retire = (%+v, %v), want OK", resp, err)
	}
	var rresp signalRetireResp
	if err := json.Unmarshal(resp.Payload, &rresp); err != nil || rresp.Retired {
		t.Fatalf("non-retiring payload = %q (err=%v, retired=%v), want retired=false", resp.Payload, err, rresp.Retired)
	}
	// Normal request still works against the same mux.
	resp, err = signalRoundTrip(ctx, sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu.tunn"})
	if err != nil || !resp.OK {
		t.Fatalf("resolve after non-retiring cutoff = (%+v, %v), want OK", resp, err)
	}

	// 2. Cutoff after mux start: replies OK with retired=true and stops mux with ErrSignalRetired.
	rawNew, _ := signalPayload(signalRetireReq{Before: time.Now().Add(time.Second)})
	resp, err = signalRoundTrip(ctx, sock, proto.SignalReq{ID: 3, Op: signalOpRetire, Payload: rawNew})
	if err != nil || !resp.OK {
		t.Fatalf("retiring cutoff = (%+v, %v), want OK", resp, err)
	}
	rresp = signalRetireResp{}
	if err := json.Unmarshal(resp.Payload, &rresp); err != nil || !rresp.Retired {
		t.Fatalf("retiring payload = %q (err=%v, retired=%v), want retired=true", resp.Payload, err, rresp.Retired)
	}
	select {
	case err := <-done:
		if !errors.Is(err, ErrSignalRetired) {
			t.Fatalf("serveSignalMux returned %v, want ErrSignalRetired", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serveSignalMux to stop on retire")
	}

	upOpsMu.Lock()
	gotOps := append([]string(nil), upOps...)
	upOpsMu.Unlock()
	for _, op := range gotOps {
		if op == signalOpRetire {
			t.Fatalf("retire op was forwarded upstream (saw ops %v)", gotOps)
		}
	}
}

// TestSignalClientRetireNonStaleReturnsPromptly verifies that when the socket
// mtime predates the cutoff (so signalClient.retire sends signalOpRetire) but
// the live proxy started after the cutoff and replies retired=false, retire
// returns immediately instead of polling until signalRetireTimeout, and the
// proxy keeps serving requests.
func TestSignalClientRetireNonStaleReturnsPromptly(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigretfast")
	relay := "tunn.sh"
	sc := signalClient{
		runtimeDir: rtDir,
		sshCmd:     []string{"ssh"},
		home:       rtDir,
		hasHome:    true,
		hasAgent:   true,
	}
	sock := sc.socketPath(relay)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	t.Cleanup(func() { _ = upRemote.Close() })

	go func() {
		br := bufio.NewReader(upRemote)
		for {
			var r proto.SignalReq
			if err := proto.ReadSignalReq(br, &r); err != nil {
				return
			}
			payload, _ := json.Marshal(proto.ResolveInfo{Name: "gpu.tunn"})
			_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
		}
	}()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)

	// Derive the cutoff from the socket file's actual mtime and wait until
	// the clock advances past it before starting the mux, so
	// fi.ModTime().Before(before) is true while p.started is after before
	// without modifying file timestamps (which fails on Windows AF_UNIX reparse points).
	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	before := fi.ModTime().Add(50 * time.Millisecond)
	if d := time.Until(before); d > 0 {
		timer := time.NewTimer(d)
		<-timer.C
		timer.Stop()
	}

	go func() { done <- serveSignalMux(ctx, ln, upLocal, time.Minute, nil) }()

	start := time.Now()
	sc.retire(relay, before)
	elapsed := time.Since(start)
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("retire on non-stale proxy took %v, want < 100ms (must not wait signalRetireTimeout=%v)", elapsed, signalRetireTimeout)
	}

	select {
	case err := <-done:
		t.Fatalf("proxy exited unexpectedly on non-stale retire: %v", err)
	default:
	}

	resp, err := signalRoundTrip(ctx, sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu.tunn"})
	if err != nil || !resp.OK {
		t.Fatalf("resolve after non-stale retire = (%+v, %v), want OK", resp, err)
	}

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for serveSignalMux to stop on cancel")
	}
}

// signalRetireBudget bounds retire-path waits in tests so loaded parallel CI
// runners do not flake while still failing well short of a 60s reconnectDelay.
const signalRetireBudget = 10 * time.Second

// TestRetireStalePoolRetiresSignalProxyAndRespawns verifies that
// Transport.RetireStalePool honors before for the warm _signal proxy: a cutoff
// before the proxy started leaves it intact, a cutoff after it started (or
// zero) retires it without spawning a replacement, and the next signal request
// transparently spawns and uses a fresh proxy.
func TestRetireStalePoolRetiresSignalProxyAndRespawns(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigret")
	relay := "tunn.sh"

	startProxy := func(sock, tag string) (done chan error, cleanup func()) {
		_ = os.Remove(sock)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen %s: %v", sock, err)
		}
		if ul, ok := ln.(*net.UnixListener); ok {
			ul.SetUnlinkOnClose(false)
		}
		upLocal, upRemote := net.Pipe()
		go func() {
			br := bufio.NewReader(upRemote)
			for {
				var r proto.SignalReq
				if err := proto.ReadSignalReq(br, &r); err != nil {
					return
				}
				payload, _ := json.Marshal(proto.ResolveInfo{Name: tag})
				_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
			}
		}()
		pctx, pcancel := context.WithCancel(context.Background())
		done = make(chan error, 1)
		go func() {
			err := serveSignalMux(pctx, ln, upLocal, time.Minute, nil)
			_ = os.Remove(sock)
			_ = upRemote.Close()
			done <- err
		}()
		return done, func() {
			pcancel()
			_ = upRemote.Close()
		}
	}

	var mu sync.Mutex
	var spawned int
	var proxy2Done chan error
	var cleanups []func()
	t.Cleanup(func() {
		mu.Lock()
		cs := append([]func(){}, cleanups...)
		mu.Unlock()
		for _, fn := range cs {
			fn()
		}
	})

	sc := signalClient{
		runtimeDir: rtDir,
		sshCmd:     []string{"ssh"},
		home:       rtDir,
		hasHome:    true,
		hasAgent:   true,
		spawnFn: func(_ string, sock string) error {
			mu.Lock()
			spawned++
			n := spawned
			mu.Unlock()
			d, c := startProxy(sock, "proxy-"+strconv.Itoa(n+1))
			mu.Lock()
			proxy2Done = d
			cleanups = append(cleanups, c)
			mu.Unlock()
			return nil
		},
	}

	sock := sc.socketPath(relay)
	proxy1Done, c1 := startProxy(sock, "proxy-1")
	cleanups = append(cleanups, c1)

	tr := &Transport{
		relay:  relay,
		target: "gpu.tunn",
		port:   "22",
		signal: sc,
	}

	// 1. Initial Resolve hits proxy-1.
	info, err := tr.Resolve(context.Background())
	if err != nil || info.Name != "proxy-1" {
		t.Fatalf("initial Resolve = (%+v, %v), want Name=proxy-1", info, err)
	}

	// 2. RetireStalePool with cutoff BEFORE proxy-1 creation: must NOT retire.
	tr.RetireStalePool(time.Now().Add(-time.Hour))
	select {
	case err := <-proxy1Done:
		t.Fatalf("proxy-1 stopped unexpectedly on past cutoff: %v", err)
	default:
	}
	info, err = tr.Resolve(context.Background())
	if err != nil || info.Name != "proxy-1" {
		t.Fatalf("Resolve after past cutoff = (%+v, %v), want Name=proxy-1", info, err)
	}
	mu.Lock()
	if spawned != 0 {
		mu.Unlock()
		t.Fatalf("spawnFn called %d times on past cutoff, want 0", spawned)
	}
	mu.Unlock()

	// 3. RetireStalePool with cutoff AFTER proxy-1 creation: retires proxy-1
	//    without spawning a replacement.
	tr.RetireStalePool(time.Now().Add(time.Second))
	select {
	case err := <-proxy1Done:
		if !errors.Is(err, ErrSignalRetired) {
			t.Fatalf("proxy-1 exited with %v, want ErrSignalRetired", err)
		}
	case <-time.After(signalRetireBudget):
		t.Fatal("timed out waiting for proxy-1 to stop on retire")
	}
	mu.Lock()
	if spawned != 0 {
		mu.Unlock()
		t.Fatalf("RetireStalePool spawned a replacement (%d times), want 0", spawned)
	}
	mu.Unlock()

	// 4. Next Resolve transparently spawns proxy-2 and succeeds against it.
	info, err = tr.Resolve(context.Background())
	if err != nil || info.Name != "proxy-2" {
		t.Fatalf("post-retire Resolve = (%+v, %v), want Name=proxy-2", info, err)
	}
	mu.Lock()
	gotSpawned := spawned
	p2Done := proxy2Done
	mu.Unlock()
	if gotSpawned != 1 {
		t.Fatalf("spawnFn called %d times, want 1", gotSpawned)
	}

	// 5. Zero cutoff unconditionally retires proxy-2.
	tr.RetireStalePool(time.Time{})
	select {
	case err := <-p2Done:
		if !errors.Is(err, ErrSignalRetired) {
			t.Fatalf("proxy-2 exited with %v, want ErrSignalRetired", err)
		}
	case <-time.After(signalRetireBudget):
		t.Fatal("timed out waiting for proxy-2 to stop on zero-cutoff retire")
	}
}

// TestRunSignalProxyPersistentRebuildsOnRetire verifies that
// RunSignalProxyPersistent treats ErrSignalRetired like ErrSignalNetChanged:
// rebuilding the upstream immediately without waiting reconnectDelay.
func TestRunSignalProxyPersistentRebuildsOnRetire(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigrt")
	logPath := filepath.Join(t.TempDir(), "starts")

	sshCmd := signalStub(t, logPath, "30s")
	relay := "127.0.0.1:9"
	cfg := SignalProxyConfig{
		Relay:          relay,
		SSH:            sshCmd,
		runtimeDir:     rtDir,
		reconnectDelay: 60 * time.Second,
		disableSSH443:  true,
	}
	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunSignalProxyPersistent(ctx, cfg)
	}()

	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy never came up: %v", err)
	}
	if !waitSignalStarts(t, logPath, 1, 3*time.Second) {
		t.Fatal("first upstream never started")
	}

	start := time.Now()
	cfg.client().retire(relay, time.Now().Add(time.Second))
	if !waitSignalStarts(t, logPath, 2, signalRetireBudget) {
		t.Fatalf("second upstream did not start within %s of retire (waited reconnectDelay?)", signalRetireBudget)
	}
	if d := time.Since(start); d > signalRetireBudget {
		t.Fatalf("second upstream started after %v, want <= %s", d, signalRetireBudget)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunSignalProxyPersistent returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("persistent supervisor did not stop after cancel")
	}
}

// TestStartPunchBackgroundWarmOverlap verifies that Transport.StartPunch begins
// warming the _signal proxy in the background before Exchange is called, and
// that Exchange subsequently succeeds against the warmed proxy.
func TestStartPunchBackgroundWarmOverlap(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigpunch")
	relay := "tunn.sh"

	spawnStarted := make(chan struct{})
	var ln net.Listener
	t.Cleanup(func() {
		if ln != nil {
			_ = ln.Close()
		}
	})

	sc := signalClient{
		runtimeDir: rtDir,
		sshCmd:     []string{"ssh"},
		home:       rtDir,
		hasHome:    true,
		hasAgent:   true,
		spawnFn: func(_ string, sock string) error {
			close(spawnStarted)
			l, err := net.Listen("unix", sock)
			if err != nil {
				return err
			}
			ln = l
			go func() {
				for {
					c, err := l.Accept()
					if err != nil {
						return
					}
					go func(c net.Conn) {
						defer c.Close()
						var req proto.SignalReq
						if err := proto.ReadSignalReq(c, &req); err != nil {
							return
						}
						if req.Op == proto.SignalOpPunch {
							b, _ := json.Marshal(link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA-test"})
							_ = proto.WriteSignalResp(c, proto.SignalResp{ID: req.ID, OK: true, Payload: b})
						}
					}(c)
				}
			}()
			return nil
		},
	}

	tr := &Transport{
		relay:  relay,
		target: "gpu.tunn",
		port:   "22",
		signal: sc,
	}

	p, err := tr.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}
	defer p.Close()

	// Warm/spawn must begin BEFORE Exchange is called.
	select {
	case <-spawnStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("StartPunch did not start background warm before Exchange")
	}

	resp, err := p.Exchange(link.PunchReq{})
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if !resp.OK || resp.HostKey != "ssh-ed25519 AAAA-test" {
		t.Fatalf("Exchange resp = %+v, want OK=true HostKey=ssh-ed25519 AAAA-test", resp)
	}
}

// TestStartPunchWarmErrorPropagatesFromExchange verifies that a warm/spawn
// failure during StartPunch's background setup returns nil from StartPunch and
// surfaces verbatim from Exchange.
func TestStartPunchWarmErrorPropagatesFromExchange(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigperr")
	wantErr := errors.New("boom: spawn failed")

	tr := &Transport{
		relay:  "tunn.sh",
		target: "gpu.tunn",
		port:   "22",
		signal: signalClient{
			runtimeDir: rtDir,
			sshCmd:     []string{"ssh"},
			home:       rtDir,
			hasHome:    true,
			hasAgent:   true,
			spawnFn:    func(string, string) error { return wantErr },
		},
	}

	p, err := tr.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch returned error %v, want nil", err)
	}
	defer p.Close()

	_, err = p.Exchange(link.PunchReq{})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Exchange error = %v, want %v", err, wantErr)
	}
}

// TestStartPunchCloseCancelsInFlightWarm verifies that Close promptly cancels
// an in-flight background warm, is idempotent, and causes a subsequent Exchange
// to return errPunchClosed.
func TestStartPunchCloseCancelsInFlightWarm(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigpcls")
	spawnStarted := make(chan struct{})

	tr := &Transport{
		relay:  "tunn.sh",
		target: "gpu.tunn",
		port:   "22",
		signal: signalClient{
			runtimeDir: rtDir,
			sshCmd:     []string{"ssh"},
			home:       rtDir,
			hasHome:    true,
			hasAgent:   true,
			spawnFn: func(string, string) error {
				close(spawnStarted)
				// Return nil without creating a socket so waitForSignal polls
				// until the punch handle's context is canceled.
				return nil
			},
		},
	}

	p, err := tr.StartPunch(context.Background())
	if err != nil {
		t.Fatalf("StartPunch: %v", err)
	}

	select {
	case <-spawnStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("StartPunch did not start background warm")
	}

	start := time.Now()
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Close took %v, want prompt cancellation (< 500ms)", elapsed)
	}
	// Idempotent second Close must not block or fail.
	if err := p.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	_, err = p.Exchange(link.PunchReq{})
	if !errors.Is(err, errPunchClosed) {
		t.Fatalf("Exchange after Close = %v, want errPunchClosed", err)
	}
}

type countingUpstream struct {
	signalUpstream
	reads atomic.Int64
}

func (u *countingUpstream) Read(b []byte) (int, error) {
	u.reads.Add(1)
	return u.signalUpstream.Read(b)
}

// TestSignalMuxReadLoopBuffered verifies that signalMux.readLoop wraps the
// upstream reader in a bufio.Reader so reading a multi-byte NDJSON response
// does not issue one Read syscall per byte.
func TestSignalMuxReadLoopBuffered(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln := newPipeListener()
		defer ln.Close()
		upLocal, upRemote := net.Pipe()
		defer upRemote.Close()
		counted := &countingUpstream{signalUpstream: upLocal}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- serveSignalMux(ctx, ln, counted, time.Minute, nil) }()

		payload := json.RawMessage(`{"name":"gpu","candidates":["10.0.0.1:12345","192.168.1.2:54321"],"host_key":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey"}`)
		go func() {
			br := bufio.NewReader(upRemote)
			var r proto.SignalReq
			if err := proto.ReadSignalReq(br, &r); err != nil {
				return
			}
			_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
		}()

		c, err := ln.dial()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if err := proto.WriteSignalReq(c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			t.Fatal(err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(c, &resp); err != nil || !resp.OK {
			t.Fatalf("read response: %+v, %v", resp, err)
		}

		// With bufio.NewReader, one ~180-byte response takes 1 Read (plus at
		// most 1 blocked Read waiting for the next line), never ~180 Reads.
		if n := counted.reads.Load(); n > 4 {
			t.Fatalf("upstream Read called %d times for one response, want <= 4 (unbuffered byte-by-byte reads?)", n)
		}

		cancel()
		<-done
	})
}

// TestStartSignalUpstreamDiscardsStderr verifies that startSignalUpstream leaves
// child stderr nil (attached directly to os.DevNull by os/exec) rather than an
// unbounded in-memory buffer or io.Discard pipe.
func TestStartSignalUpstreamDiscardsStderr(t *testing.T) {
	t.Parallel()
	cmd, up, err := startSignalUpstream(context.Background(), SignalProxyConfig{
		Relay:         "relay",
		SSH:           []string{testExe(t), dialCLITestHelperArg + "sleep", "5s", "--"},
		disableSSH443: true,
	})
	if err != nil {
		t.Fatalf("startSignalUpstream: %v", err)
	}
	defer func() {
		_ = up.Close()
		_ = cmd.Wait()
	}()
	if cmd.Stderr != nil {
		t.Fatalf("cmd.Stderr = %T, want nil", cmd.Stderr)
	}
}

// TestRunSignalProxyUplinkLazyReuseAndTeardown verifies that when OpenUplink is
// configured and ready:
//  1. Binding the socket does NOT open an uplink stream (lazy on first request).
//  2. Multiple requests reuse the single opened uplink stream (zero SSH spawns).
//  3. Cancelling ctx closes the uplink stream and removes the Unix socket.
func TestRunSignalProxyUplinkLazyReuseAndTeardown(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigup")
	sshLog := filepath.Join(t.TempDir(), "ssh_starts")

	var openCalls atomic.Int32
	var remoteClosed atomic.Bool
	cfg := SignalProxyConfig{
		Relay:            "127.0.0.1:9",
		SSH:              signalStub(t, sshLog, "30s"),
		runtimeDir:       rtDir,
		disableSSH443:    true,
		Idle:             PersistentSignalIdle,
		UplinkReady:      func() bool { return true },
		AllowSSHFallback: false,
		OpenUplink: func(ctx context.Context) (io.ReadWriteCloser, error) {
			openCalls.Add(1)
			local, remote := net.Pipe()
			go func() {
				defer func() {
					_ = remote.Close()
					remoteClosed.Store(true)
				}()
				br := bufio.NewReader(remote)
				for {
					var req proto.SignalReq
					if err := proto.ReadSignalReq(br, &req); err != nil {
						return
					}
					payload, _ := json.Marshal(map[string]string{"echo": req.Target})
					if err := proto.WriteSignalResp(remote, proto.SignalResp{
						ID:      req.ID,
						OK:      true,
						Payload: payload,
					}); err != nil {
						return
					}
				}
			}()
			return local, nil
		},
	}

	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunSignalProxy(ctx, cfg) }()

	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy socket never came up: %v", err)
	}
	if n := openCalls.Load(); n != 0 {
		t.Fatalf("OpenUplink called %d times before first request, want 0 (must be lazy)", n)
	}

	for _, target := range []string{"node-a", "node-b"} {
		resp, err := signalRoundTrip(ctx, sock, proto.SignalReq{
			ID:     1,
			Op:     proto.SignalOpResolve,
			Target: target,
		})
		if err != nil || !resp.OK {
			t.Fatalf("signalRoundTrip(%s) = (%+v, %v), want OK", target, resp, err)
		}
		if !strings.Contains(string(resp.Payload), target) {
			t.Fatalf("signalRoundTrip(%s) payload = %s, want %q", target, resp.Payload, target)
		}
	}

	if n := openCalls.Load(); n != 1 {
		t.Fatalf("OpenUplink called %d times for 2 requests, want 1 (stream reuse)", n)
	}
	if starts := signalStarts(t, sshLog); starts != 0 {
		t.Fatalf("SSH fallback started %d times when uplink succeeded, want 0", starts)
	}

	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("RunSignalProxy returned %v, want context.Canceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunSignalProxy did not exit after cancel")
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket %s still exists after teardown (err=%v)", sock, err)
	}
	eventually(t, 2*time.Second, "uplink stream closed on teardown", remoteClosed.Load)
}

// TestRunSignalProxyUplinkFallbackToSSH verifies that when OpenUplink fails and
// AllowSSHFallback is true, RunSignalProxy transparently falls back to
// startSignalUpstream (`ssh -T <relay> signal`).
func TestRunSignalProxyUplinkFallbackToSSH(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigfb")
	sshLog := filepath.Join(t.TempDir(), "ssh_starts")

	var openCalls atomic.Int32
	cfg := SignalProxyConfig{
		Relay:            "127.0.0.1:9",
		SSH:              signalStub(t, sshLog, "30s"),
		runtimeDir:       rtDir,
		disableSSH443:    true,
		Idle:             PersistentSignalIdle,
		UplinkReady:      func() bool { return true },
		AllowSSHFallback: true,
		OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
			openCalls.Add(1)
			return nil, errors.New("uplink dropped")
		},
	}

	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunSignalProxy(ctx, cfg) }()

	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy socket never came up: %v", err)
	}

	// Send one request; uplink fails and triggers SSH fallback (which sleeps).
	reqCtx, reqCancel := context.WithTimeout(ctx, 300*time.Millisecond)
	_, _ = signalRoundTrip(reqCtx, sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
	reqCancel()

	if openCalls.Load() < 1 {
		t.Fatal("OpenUplink was never attempted before SSH fallback")
	}
	if !waitSignalStarts(t, sshLog, 1, 2*time.Second) {
		t.Fatal("SSH fallback was not spawned after OpenUplink failed")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("RunSignalProxy did not exit after cancel")
	}
}

// TestRunSignalProxyNoUpstreamDoesNotBindSocket verifies that when OpenUplink
// is configured, UplinkReady returns false, and AllowSSHFallback is false,
// RunSignalProxy returns ErrSignalNoUpstream without binding signal-<hash>.sock.
func TestRunSignalProxyNoUpstreamDoesNotBindSocket(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "signo")
	cfg := SignalProxyConfig{
		Relay:            "127.0.0.1:9",
		runtimeDir:       rtDir,
		disableSSH443:    true,
		OpenUplink:       func(context.Context) (io.ReadWriteCloser, error) { return nil, errors.New("unused") },
		UplinkReady:      func() bool { return false },
		AllowSSHFallback: false,
	}
	err := RunSignalProxy(context.Background(), cfg)
	if !errors.Is(err, ErrSignalNoUpstream) {
		t.Fatalf("RunSignalProxy err = %v, want ErrSignalNoUpstream", err)
	}
	if _, statErr := os.Stat(cfg.socketPath()); !os.IsNotExist(statErr) {
		t.Fatalf("socket %s should not be bound when no upstream is available (stat err=%v)", cfg.socketPath(), statErr)
	}
}

// TestRunSignalProxyPersistentKeepsSocketBoundAndWakesOnBackoff verifies that
// RunSignalProxyPersistent keeps cfg.Sock bound (same socket identity, always
// dialable) across upstream deaths and reconnect backoff, uses short
// exponential backoff (not a fixed 5s sleep), and wakes immediately on Wake.
func TestRunSignalProxyPersistentKeepsSocketBoundAndWakesOnBackoff(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigkeep")
	logPath := filepath.Join(t.TempDir(), "starts")

	// Upstream exits after 30ms so the supervisor cycles through reconnects.
	sshCmd := signalStub(t, logPath, "30ms")
	wakeCh := make(chan struct{}, 1)

	cfg := SignalProxyConfig{
		Relay:         "127.0.0.1:9",
		SSH:           sshCmd,
		runtimeDir:    rtDir,
		disableSSH443: true,
		Wake:          wakeCh,
	}
	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunSignalProxyPersistent(ctx, cfg) }()

	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy never came up: %v", err)
	}
	origID, err := statSocketIdentity(sock)
	if err != nil {
		t.Fatalf("statSocketIdentity: %v", err)
	}

	// Wait for 3 starts (default exponential backoff: 100ms, 250ms — well under 5s).
	start := time.Now()
	if !waitSignalStarts(t, logPath, 3, 4*time.Second) {
		t.Fatalf("expected 3 upstream starts under short exponential backoff, got %d", signalStarts(t, logPath))
	}
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("3 starts took %v, want short exponential backoff (not 5s)", d)
	}

	// Socket identity must be identical (never unlinked/rebound across reconnects).
	curID, err := statSocketIdentity(sock)
	if err != nil {
		t.Fatalf("statSocketIdentity after reconnects: %v", err)
	}
	if !origID.same(curID) {
		t.Fatalf("socket identity changed across reconnects: orig=%s cur=%s", origID, curID)
	}
	if !signalDialable(sock) {
		t.Fatal("socket not dialable during persistent supervision")
	}

	// Now verify Wake immediately breaks a long backoff sleep.
	cancel()
	<-done

	logPath2 := filepath.Join(t.TempDir(), "starts2")
	wakeCh2 := make(chan struct{}, 1)
	cfg2 := SignalProxyConfig{
		Relay:          "127.0.0.1:9",
		SSH:            signalStub(t, logPath2, "30ms"),
		runtimeDir:     shortTempDir(t, "sigwake"),
		disableSSH443:  true,
		reconnectDelay: 10 * time.Second,
		Wake:           wakeCh2,
	}
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	done2 := make(chan error, 1)
	go func() { done2 <- RunSignalProxyPersistent(ctx2, cfg2) }()

	if !waitSignalStarts(t, logPath2, 1, 3*time.Second) {
		t.Fatal("first upstream never started")
	}
	// Let the 30ms upstream exit and enter the 10s backoff sleep.
	time.Sleep(150 * time.Millisecond)
	wakeStart := time.Now()
	wakeCh2 <- struct{}{}
	if !waitSignalStarts(t, logPath2, 2, 2*time.Second) {
		t.Fatal("Wake did not break backoff sleep")
	}
	if d := time.Since(wakeStart); d > 2*time.Second {
		t.Fatalf("Wake rebuild took %v, want immediate (< 2s)", d)
	}
	cancel2()
	<-done2
}

// TestRunSignalProxyPersistentLockSafeTakeoverRetiresStandalone verifies that
// RunSignalProxyPersistent acquires cfg.lockPath() (waiting while another
// spawner holds it) and issues signalOpRetire{Shutdown: true} to cleanly shut
// down an existing standalone RunSignalProxy instead of leaving it orphaned.
func TestRunSignalProxyPersistentLockSafeTakeoverRetiresStandalone(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigtake")
	relay := "127.0.0.1:9"
	standaloneCfg := SignalProxyConfig{
		Relay:         relay,
		SSH:           []string{testExe(t), dialCLITestHelperArg + "sleep", "30s", "--"},
		runtimeDir:    rtDir,
		disableSSH443: true,
	}
	sock := standaloneCfg.socketPath()

	standaloneCtx, standaloneCancel := context.WithCancel(context.Background())
	defer standaloneCancel()
	standaloneDone := make(chan error, 1)
	go func() { standaloneDone <- RunSignalProxy(standaloneCtx, standaloneCfg) }()

	if err := waitForSignal(standaloneCtx, sock); err != nil {
		t.Fatalf("standalone proxy never came up: %v", err)
	}
	oldID, err := statSocketIdentity(sock)
	if err != nil {
		t.Fatalf("stat standalone sock: %v", err)
	}

	// Hold cfg.lockPath() briefly: persistent proxy must wait for the lock
	// before touching cfg.Sock or retiring the standalone proxy.
	guard, err := flock.TryLock(standaloneCfg.lockPath(), 0o644)
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}

	persistCtx, persistCancel := context.WithCancel(context.Background())
	defer persistCancel()
	persistDone := make(chan error, 1)
	go func() {
		persistDone <- RunSignalProxyPersistent(persistCtx, SignalProxyConfig{
			Relay:         relay,
			SSH:           []string{testExe(t), dialCLITestHelperArg + "sleep", "30s", "--"},
			runtimeDir:    rtDir,
			disableSSH443: true,
		})
	}()

	time.Sleep(60 * time.Millisecond)
	select {
	case err := <-standaloneDone:
		_ = guard.Release()
		t.Fatalf("standalone proxy exited while lock was held: %v", err)
	default:
	}

	// Release lock: persistent proxy acquires lock, retires standalone proxy,
	// and binds a fresh socket.
	_ = guard.Release()

	select {
	case err := <-standaloneDone:
		if !errors.Is(err, ErrSignalRetired) {
			t.Fatalf("standalone proxy exited with %v, want ErrSignalRetired", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("standalone proxy was not retired on takeover (would become a 4h orphan)")
	}

	eventually(t, 3*time.Second, "persistent proxy bound fresh socket", func() bool {
		curID, err := statSocketIdentity(sock)
		return err == nil && !oldID.same(curID) && signalDialable(sock)
	})

	persistCancel()
	select {
	case <-persistDone:
	case <-time.After(5 * time.Second):
		t.Fatal("persistent proxy did not stop on cancel")
	}
}

// TestBindSignalListenerReplacementPreventsInodeReuseCleanupRace verifies that
// replacing an existing socket whose previous listener has already closed
// yields a strictly distinct socketIdentity (preventing Linux tmpfs/ext4 inode
// reuse from fooling os.SameFile) so a delayed cleanup() from the retiring
// proxy running after takeover cannot unlink the replacement proxy's socket.
func TestBindSignalListenerReplacementPreventsInodeReuseCleanupRace(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigino")
	cfg := SignalProxyConfig{
		Relay:         "127.0.0.1:9",
		SSH:           []string{"ssh"},
		runtimeDir:    rtDir,
		disableSSH443: true,
	}
	if err := normalizeSignalProxyConfig(&cfg, SignalIdleDefault); err != nil {
		t.Fatalf("normalize: %v", err)
	}

	for i := 0; i < 10; i++ {
		oldLn, oldCleanup, err := bindSignalListener(context.Background(), cfg, false)
		if err != nil {
			t.Fatalf("iter %d: initial bind: %v", i, err)
		}
		oldID, err := statSocketIdentity(cfg.Sock)
		if err != nil {
			oldCleanup()
			t.Fatalf("iter %d: stat old sock: %v", i, err)
		}

		// Close the old listener (dropping kernel inode refcount to 0) without
		// running oldCleanup yet, simulating a retiring standalone proxy whose
		// defer cleanup() is scheduled after the replacement releases the lock.
		_ = oldLn.Close()

		newLn, newCleanup, err := bindSignalListener(context.Background(), cfg, true)
		if err != nil {
			oldCleanup()
			t.Fatalf("iter %d: replacement bind: %v", i, err)
		}
		newID, err := statSocketIdentity(cfg.Sock)
		if err != nil {
			newCleanup()
			oldCleanup()
			t.Fatalf("iter %d: stat new sock: %v", i, err)
		}
		if oldID.same(newID) {
			newCleanup()
			oldCleanup()
			t.Fatalf("iter %d: replacement reused old socket identity (%s)", i, newID)
		}

		// Delayed old cleanup runs after replacement released cfg.lockPath():
		// it must leave the live replacement socket untouched.
		oldCleanup()

		curID, err := statSocketIdentity(cfg.Sock)
		if err != nil {
			newCleanup()
			t.Fatalf("iter %d: delayed old cleanup removed replacement socket: %v", i, err)
		}
		if !newID.same(curID) || !signalDialable(cfg.Sock) {
			newCleanup()
			t.Fatalf("iter %d: replacement socket damaged after old cleanup (new=%s cur=%s dialable=%v)", i, newID, curID, signalDialable(cfg.Sock))
		}
		_ = newLn.Close()
		newCleanup()
	}
}

// TestCLISignalPingBlackholeAndColdWake verifies SignalOpPing liveness probing
// on the CLI path:
//  1. A blackholed upstream stream is detected in ~pingThreshold+pingTimeout
//     (and ~pingTimeout when idle > idlePingThreshold), retiring the dead proxy
//     and retrying on a fresh proxy instead of hanging 25s.
//  2. A healthy relay slowly cold-waking a node (longer than pingThreshold +
//     pingTimeout) answers SignalOpPing with OK: true and completes cleanly.
func TestCLISignalPingBlackholeAndColdWake(t *testing.T) {
	t.Parallel()

	t.Run("blackholed_active_stream_detected_and_retried", func(t *testing.T) {
		t.Parallel()
		rtDir := shortTempDir(t, "sigbh")
		relay := "tunn.sh"

		var proxyNum atomic.Int32
		var cancels []context.CancelFunc
		var mu sync.Mutex
		t.Cleanup(func() {
			mu.Lock()
			for _, fn := range cancels {
				fn()
			}
			mu.Unlock()
		})

		startProxy := func(sock string, blackhole bool) {
			ln, err := net.Listen("unix", sock)
			if err != nil {
				t.Errorf("listen %s: %v", sock, err)
				return
			}
			upLocal, upRemote := net.Pipe()
			ctx, cancel := context.WithCancel(context.Background())
			mu.Lock()
			cancels = append(cancels, func() {
				cancel()
				_ = upRemote.Close()
			})
			mu.Unlock()
			go func() {
				_ = serveSignalMuxWithOpts(ctx, ln, upLocal, nil, time.Minute, nil, signalMuxOptions{
					pingThreshold:     80 * time.Millisecond,
					idlePingThreshold: 150 * time.Millisecond,
					pingTimeout:       80 * time.Millisecond,
				})
			}()
			go func() {
				br := bufio.NewReader(upRemote)
				for {
					var req proto.SignalReq
					if err := proto.ReadSignalReq(br, &req); err != nil {
						return
					}
					if blackhole {
						continue // drop everything, including pings
					}
					switch req.Op {
					case proto.SignalOpPing:
						_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: req.ID, OK: true})
					case proto.SignalOpResolve:
						b, _ := json.Marshal(proto.ResolveInfo{Name: "gpu-fresh", Candidates: []link.Candidate{}})
						_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: req.ID, OK: true, Payload: b})
					}
				}
			}()
		}

		sc := signalClient{
			runtimeDir:    rtDir,
			sshCmd:        []string{"ssh"},
			home:          rtDir,
			hasHome:       true,
			hasAgent:      true,
			pingThreshold: 100 * time.Millisecond,
			pingTimeout:   100 * time.Millisecond,
			spawnFn: func(_ string, sock string) error {
				n := proxyNum.Add(1)
				startProxy(sock, n == 1)
				return nil
			},
		}
		sock := sc.socketPath(relay)
		proxyNum.Add(1)
		startProxy(sock, true)

		start := time.Now()
		resp, err := sc.request(t.Context(), relay, proto.SignalOpResolve, "gpu", nil)
		elapsed := time.Since(start)
		if err != nil || !resp.OK {
			t.Fatalf("request after blackhole = (%+v, %v), want OK on fresh proxy", resp, err)
		}
		if !strings.Contains(string(resp.Payload), "gpu-fresh") {
			t.Fatalf("payload = %s, want gpu-fresh", resp.Payload)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("recovery took %v, want fast liveness detection (< 2s)", elapsed)
		}
		if proxyNum.Load() != 2 {
			t.Fatalf("proxyNum = %d, want 2", proxyNum.Load())
		}
	})

	t.Run("healthy_cold_wake_survives_via_ping", func(t *testing.T) {
		t.Parallel()
		rtDir := shortTempDir(t, "sigwakeok")
		relay := "tunn.sh"
		sc := signalClient{
			runtimeDir:    rtDir,
			sshCmd:        []string{"ssh"},
			home:          rtDir,
			hasHome:       true,
			hasAgent:      true,
			pingThreshold: 60 * time.Millisecond,
			pingTimeout:   60 * time.Millisecond,
			spawnFn:       func(string, string) error { return errors.New("unexpected respawn") },
		}
		sock := sc.socketPath(relay)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatal(err)
		}
		upLocal, upRemote := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- serveSignalMuxWithOpts(ctx, ln, upLocal, nil, time.Minute, nil, signalMuxOptions{
				pingThreshold:     60 * time.Millisecond,
				idlePingThreshold: 120 * time.Millisecond,
				pingTimeout:       60 * time.Millisecond,
			})
		}()
		t.Cleanup(func() {
			cancel()
			_ = upRemote.Close()
			<-done
		})

		var pings atomic.Int32
		pingReplied := make(chan struct{})
		var pingOnce sync.Once
		go func() {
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
				switch req.Op {
				case proto.SignalOpPing:
					pings.Add(1)
					write(proto.SignalResp{ID: req.ID, OK: true})
					pingOnce.Do(func() { close(pingReplied) })
				case proto.SignalOpResolve:
					go func(id uint64) {
						// Hold cold wake until after at least one liveness ping round-trip.
						select {
						case <-pingReplied:
						case <-ctx.Done():
							return
						}
						b, _ := json.Marshal(proto.ResolveInfo{Name: "cold-gpu", Candidates: []link.Candidate{}})
						write(proto.SignalResp{ID: id, OK: true, Payload: b})
					}(req.ID)
				}
			}
		}()

		resp, err := sc.request(t.Context(), relay, proto.SignalOpResolve, "cold-gpu", nil)
		if err != nil || !resp.OK {
			t.Fatalf("cold-wake Resolve = (%+v, %v), want OK", resp, err)
		}
		if !strings.Contains(string(resp.Payload), "cold-gpu") {
			t.Fatalf("payload = %s, want cold-gpu", resp.Payload)
		}
		if pings.Load() < 1 {
			t.Fatalf("pings = %d, want >= 1 during slow cold wake", pings.Load())
		}
	})
}

// TestCLISignalCancelForwardsUpstream verifies that cancelling a client RPC
// sends SignalOpCancel with the remapped upstream ID to the upstream stream.
func TestCLISignalCancelForwardsUpstream(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigcan")
	relay := "tunn.sh"
	sc := signalClient{
		runtimeDir:    rtDir,
		sshCmd:        []string{"ssh"},
		home:          rtDir,
		hasHome:       true,
		hasAgent:      true,
		pingThreshold: -1,
		spawnFn:       func(string, string) error { return errors.New("unexpected spawn") },
	}
	sock := sc.socketPath(relay)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- serveSignalMuxWithOpts(ctx, ln, upLocal, nil, time.Minute, nil, signalMuxOptions{
			pingThreshold: -1,
		})
	}()
	t.Cleanup(func() {
		cancel()
		_ = upRemote.Close()
		<-done
	})

	reqSeen := make(chan uint64, 1)
	cancelSeen := make(chan uint64, 1)
	go func() {
		br := bufio.NewReader(upRemote)
		for {
			var req proto.SignalReq
			if err := proto.ReadSignalReq(br, &req); err != nil {
				return
			}
			switch req.Op {
			case proto.SignalOpPunch:
				reqSeen <- req.ID
			case proto.SignalOpCancel:
				cancelSeen <- req.ID
			}
		}
	}()

	reqCtx, reqCancel := context.WithCancel(t.Context())
	reqDone := make(chan error, 1)
	go func() {
		_, err := sc.request(reqCtx, relay, proto.SignalOpPunch, "gpu", link.PunchReq{Token: "t"})
		reqDone <- err
	}()

	var upID uint64
	select {
	case upID = <-reqSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream never received punch request")
	}

	reqCancel()
	select {
	case err := <-reqDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("canceled request err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("canceled request did not return")
	}

	select {
	case gotCancelID := <-cancelSeen:
		if gotCancelID != upID {
			t.Fatalf("upstream cancel ID = %d, want %d", gotCancelID, upID)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive SignalOpCancel after client cancel")
	}
}

// TestRunSignalProxyPersistentEagerRecoversFromBlackholeAndRetire verifies that
// eager-SSH RunSignalProxyPersistent (OpenUplink == nil) recovers callers
// seamlessly across both blackhole ping timeouts and explicit signalOpRetire
// calls: ensureUpstream wakes the reconnect loop and waits for setUpstream to
// attach the rebuilt upstream instead of immediately returning SignalUnavailable.
func TestRunSignalProxyPersistentEagerRecoversFromBlackholeAndRetire(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigeager")
	logPath := filepath.Join(t.TempDir(), "starts")
	relay := "127.0.0.1:9"
	sshCmd := []string{testExe(t), dialCLITestHelperArg + "signal-blackhole-then-ok", logPath, "--"}

	cfg := SignalProxyConfig{
		Relay:          relay,
		SSH:            sshCmd,
		runtimeDir:     rtDir,
		disableSSH443:  true,
		reconnectDelay: 5 * time.Second, // long backoff proves ensureUpstream wakes the loop
		pingThreshold:  250 * time.Millisecond,
		pingTimeout:    250 * time.Millisecond,
	}
	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunSignalProxyPersistent(ctx, cfg) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})

	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("persistent proxy never bound %s: %v", sock, err)
	}
	origID, err := statSocketIdentity(sock)
	if err != nil {
		t.Fatalf("statSocketIdentity: %v", err)
	}

	sc := signalClient{
		runtimeDir:    rtDir,
		sshCmd:        sshCmd,
		pingThreshold: 250 * time.Millisecond,
		pingTimeout:   250 * time.Millisecond,
		spawnFn: func(string, string) error {
			return errors.New("unexpected standalone spawn against persistent proxy")
		},
	}

	// 1. Upstream #1 blackholes all requests/pings. signalClient must detect the
	// stall, drop/rebuild upstream #2 inside RunSignalProxyPersistent, wait
	// across the nil-upstream gap, and succeed well before the 5s backoff.
	start := time.Now()
	resp, err := sc.request(ctx, relay, proto.SignalOpResolve, "gpu", nil)
	elapsed := time.Since(start)
	if err != nil || !resp.OK {
		t.Fatalf("request after blackhole = (%+v, %v), want OK on rebuilt upstream", resp, err)
	}
	if !strings.Contains(string(resp.Payload), "gpu-run-2") {
		t.Fatalf("payload = %s, want gpu-run-2", resp.Payload)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("blackhole recovery took %v, want < 3s (must wake 5s backoff)", elapsed)
	}

	// 2. Explicit retire synchronously drops upstream #2 while keeping the socket
	// bound; an immediate follow-up request must wait for upstream #3 instead of
	// returning SignalUnavailable.
	sc.retire(relay, time.Time{})
	resp2, err := sc.request(ctx, relay, proto.SignalOpResolve, "gpu", nil)
	if err != nil || !resp2.OK {
		t.Fatalf("request immediately after retire = (%+v, %v), want OK on rebuilt upstream", resp2, err)
	}
	if !strings.Contains(string(resp2.Payload), "gpu-run-3") {
		t.Fatalf("payload after retire = %s, want gpu-run-3", resp2.Payload)
	}

	// Listener socket identity must never change across upstream rebuilds.
	curID, err := statSocketIdentity(sock)
	if err != nil {
		t.Fatalf("statSocketIdentity after rebuilds: %v", err)
	}
	if !origID.same(curID) {
		t.Fatalf("socket identity changed: orig=%s cur=%s", origID, curID)
	}
}
