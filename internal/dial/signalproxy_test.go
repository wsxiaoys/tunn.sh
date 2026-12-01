package dial

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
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
)

// shortRuntimeDir points XDG_RUNTIME_DIR at a short temp dir (a Unix socket path
// is capped near 108 bytes, and t.TempDir() is long) and returns it.
func shortRuntimeDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sigrt")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	t.Setenv("XDG_RUNTIME_DIR", dir)
	return dir
}

// unixTestSock returns a socket path in a short temp dir.
func unixTestSock(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "sigsock")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "s.sock")
}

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

// swapSignalSubscribe installs a controllable netmon subscription seam for one
// test, restoring it on cleanup. Not safe under t.Parallel (it swaps a package
// var), and no test in this file is parallel.
func swapSignalSubscribe(fn func(context.Context) (<-chan netmon.Change, func())) func() {
	prev := subscribeNetmon
	subscribeNetmon = fn
	return func() { subscribeNetmon = prev }
}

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
	sockRT, lockRT := signalSocketPath("tunn.sh"), signalLockPath("tunn.sh")
	if filepath.Dir(sockRT) != run || filepath.Dir(lockRT) != run {
		t.Fatalf("signal paths not under TUNN_RUNTIME: %q %q", sockRT, lockRT)
	}
	t.Setenv("TUNN_RUNTIME", "")

	fallback := filepath.Join("/tmp", "tunn-"+strconv.Itoa(os.Getuid()))
	for _, v := range []string{"", "relative/dir", "  "} {
		t.Setenv("XDG_RUNTIME_DIR", v)
		if got := runtimeDir(); got != fallback {
			t.Fatalf("runtimeDir with XDG_RUNTIME_DIR=%q = %q, want %q", v, got, fallback)
		}
	}
	// The signal socket and lock live inside runtimeDir(), named by the relay.
	t.Setenv("XDG_RUNTIME_DIR", abs)
	sock, lock := signalSocketPath("tunn.sh"), signalLockPath("tunn.sh")
	if filepath.Dir(sock) != filepath.Join(abs, "tunn.sh") || filepath.Dir(lock) != filepath.Join(abs, "tunn.sh") {
		t.Fatalf("signal paths not under runtimeDir(): %q %q", sock, lock)
	}
	if !strings.HasSuffix(sock, ".sock") || !strings.HasSuffix(lock, ".lock") || signalKey("tunn.sh") == signalKey("other") {
		t.Fatalf("signal paths malformed: %q %q", sock, lock)
	}
}

// TestServeSignalMuxConcurrent proves two concurrent requests over one upstream
// are multiplexed, not serialized: the upstream answers both out of order after a
// single delay, and each caller still gets its own response by id — so the whole
// exchange costs one delay, not two.
func TestServeSignalMuxConcurrent(t *testing.T) {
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

	const delay = 200 * time.Millisecond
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
		time.Sleep(delay)
		// Answer in reverse order: the mux must route by id, not by arrival.
		for i := len(reqs) - 1; i >= 0; i-- {
			payload := json.RawMessage(`{"up":` + strconv.FormatUint(reqs[i].ID, 10) + `}`)
			_ = proto.WriteSignalResp(upRemote, proto.SignalResp{ID: reqs[i].ID, OK: true, Payload: payload})
		}
	}()

	type result struct {
		resp proto.SignalResp
		d    time.Duration
		err  error
	}
	call := func(localID uint64) result {
		start := time.Now()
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
		return result{resp, time.Since(start), err}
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
		if r.d > delay*17/10 {
			t.Fatalf("call %d took %v; want ~%v (multiplexed, not serialized)", i, r.d, delay)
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
	sock := unixTestSock(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	t.Cleanup(func() { upRemote.Close() })
	done := make(chan error, 1)
	go func() { done <- serveSignalMux(context.Background(), ln, upLocal, 200*time.Millisecond, nil) }()

	// A request at ~150ms must reset the 200ms deadline.
	time.Sleep(150 * time.Millisecond)
	c, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if err := proto.WriteSignalReq(c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve}); err != nil {
		t.Fatal(err)
	}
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
}

// TestServeSignalMuxUpstreamDeath proves an upstream EOF fails an in-flight
// request cleanly with the SignalUnavailable marker.
func TestServeSignalMuxUpstreamDeath(t *testing.T) {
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
	for _, reason := range []netmon.Reason{netmon.ReasonWake, netmon.ReasonIface} {
		t.Run(string(reason), func(t *testing.T) {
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
	shortRuntimeDir(t)
	t.Setenv("TUNN_RUNTIME", "")
	t.Setenv("TUNN_SSH_443", "off")

	// A stand-in ssh that outlives the test: the proxy holds its upstream open
	// until the netmon event tears it down.
	script := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	fw := newFakeSignalNetWatch()
	restore := swapSignalSubscribe(fw.subscribe)
	defer restore()

	relay := "tunn.sh+netchange"
	sock := signalSocketPath(relay)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunSignalProxy(ctx, SignalProxyConfig{Relay: relay, SSH: []string{script}})
	}()

	if err := waitForSignal(sock); err != nil {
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

// TestSignalRequestRespawns proves the caller half: after the upstream dies and
// the proxy is gone, the next request transparently respawns a fresh proxy and
// succeeds.
func TestSignalRequestRespawns(t *testing.T) {
	shortRuntimeDir(t)
	t.Setenv("TUNN_SIGNAL", "1")
	signalDownUntil.Store(0)
	t.Cleanup(func() { signalDownUntil.Store(0) })

	old := signalSpawnFn
	t.Cleanup(func() { signalSpawnFn = old })

	var (
		mu    sync.Mutex
		kills []func()
		spawn int
	)
	signalSpawnFn = func(relay, sock string) error {
		ln, err := net.Listen("unix", sock)
		if err != nil {
			return err
		}
		upLocal, upRemote := net.Pipe()
		mu.Lock()
		spawn++
		kills = append(kills, func() { upRemote.Close() })
		mu.Unlock()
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
	}

	relay := "tunn.sh"
	resp, err := signalRequest(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
	if err != nil || !resp.OK {
		t.Fatalf("first signalRequest: %+v, %v", resp, err)
	}
	// Kill the upstream: the proxy stops; its stale socket file is left behind.
	mu.Lock()
	kills[0]()
	mu.Unlock()
	if err := waitForSignalGone(signalSocketPath(relay)); err != nil {
		t.Fatalf("stale socket did not clear: %v", err)
	}

	resp, err = signalRequest(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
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

// waitForSignalGone waits until the socket stops accepting connections.
func waitForSignalGone(sock string) error {
	deadline := time.Now().Add(2 * time.Second)
	for {
		if !signalDialable(sock) {
			return nil
		}
		if time.Now().After(deadline) {
			return errors.New("socket still dialable")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSSHCLIResolveFallsBack proves graceful fallback: when the signal path is
// unusable (here, the proxy cannot be spawned) Resolve transparently runs the
// legacy per-call ssh.
func TestSSHCLIResolveFallsBack(t *testing.T) {
	shortRuntimeDir(t)
	t.Setenv("TUNN_SIGNAL", "1")
	t.Setenv("TUNN_SSH_443", "off")
	signalDownUntil.Store(0)
	t.Cleanup(func() { signalDownUntil.Store(0) })

	old := signalSpawnFn
	t.Cleanup(func() { signalSpawnFn = old })
	signalSpawnFn = func(relay, sock string) error { return errors.New("no proxy") }

	// A fake ssh that answers `resolve` with one JSON line.
	dir := t.TempDir()
	script := filepath.Join(dir, "ssh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nprintf '%s\\n' '{\"name\":\"gpu\",\"candidates\":[],\"host_key\":\"ssh-ed25519 AAA\"}'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	tr := newSSHCLI(Config{Relay: "tunn.sh", Target: "tunn.sh+gpu", SSH: []string{script}}, "22")
	if !tr.signalOK {
		t.Fatal("signal should be enabled before the first failure")
	}
	info, err := tr.Resolve(context.Background())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if info.Name != "gpu" || info.HostKey != "ssh-ed25519 AAA" {
		t.Fatalf("Resolve legacy fallback = %+v", info)
	}
}

// TestSignalDisabled proves TUNN_SIGNAL=0 turns the fast path off entirely.
func TestSignalDisabled(t *testing.T) {
	shortRuntimeDir(t)
	t.Setenv("TUNN_SIGNAL", "0")
	t.Setenv("TUNN_SSH_443", "off")
	if signalEnabled() {
		t.Fatal("signalEnabled() must be false with TUNN_SIGNAL=0")
	}
	tr := newSSHCLI(Config{Relay: "tunn.sh", Target: "tunn.sh+gpu", SSH: []string{"ssh"}}, "22")
	if tr.signalOK {
		t.Fatal("sshCLI.signalOK must be false with TUNN_SIGNAL=0")
	}
}

// TestServeSignalMuxNoIdleTimeout proves a negative idle disables the timer (the
// `tunn _web` case): the mux survives well past what a short positive timeout
// would allow, and still stops on upstream close.
func TestServeSignalMuxNoIdleTimeout(t *testing.T) {
	sock := unixTestSock(t)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	t.Cleanup(func() { upRemote.Close() })
	done := make(chan error, 1)
	go func() { done <- serveSignalMux(context.Background(), ln, upLocal, PersistentSignalIdle, nil) }()

	select {
	case err := <-done:
		t.Fatalf("mux stopped with a disabled idle timer: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	if !signalDialable(sock) {
		t.Fatal("mux socket not serving with the idle timer disabled")
	}
	upRemote.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("mux did not stop after upstream close")
	}
}

// TestRunSignalProxyPersistentReconnects proves the persistent supervisor keeps
// the socket available across upstream failures instead of exiting: an upstream
// that dies is rebuilt for as long as its context lives.
func TestRunSignalProxyPersistentReconnects(t *testing.T) {
	shortRuntimeDir(t)
	t.Setenv("TUNN_RUNTIME", "")
	t.Setenv("TUNN_SSH_443", "off")

	// A stand-in ssh that lives briefly, then dies: each cycle forces the
	// supervisor to rebuild the upstream stream.
	script := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nsleep 0.06\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TUNN_SSH", script)

	old := signalReconnectDelay
	signalReconnectDelay = 20 * time.Millisecond
	t.Cleanup(func() { signalReconnectDelay = old })

	relay := "127.0.0.1:9"
	sock := signalSocketPath(relay)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- RunSignalProxyPersistent(ctx, SignalProxyConfig{Relay: relay, Log: io.Discard}) }()

	// Count distinct dialable appearances: >= 2 means it came up again after an
	// upstream death, i.e. it reconnected rather than exiting.
	up, was := 0, false
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) && up < 2 {
		d := signalDialable(sock)
		if d && !was {
			up++
		}
		was = d
		time.Sleep(3 * time.Millisecond)
	}
	if up < 2 {
		t.Fatalf("socket became dialable %d times, want >= 2 (no reconnect)", up)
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

// signalStartLogEnv is the environment variable the stand-in ssh reads to find
// the file it appends one line to per invocation, so a test can count how many
// upstream streams the persistent supervisor has started.
const signalStartLogEnv = "TUNN_TEST_SIGNAL_START_LOG"

// signalStub writes a stand-in ssh that appends one line to the start log on
// every invocation and then, via exec, becomes a single `sleep stay` process so
// the supervisor's teardown kills it outright (no orphaned sleep child).
func signalStub(t *testing.T, sleepFor string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "ssh")
	body := "#!/bin/sh\nprintf '%s\\n' start >> \"$" + signalStartLogEnv + "\"\nexec sleep " + sleepFor + "\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return script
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
	deadline := time.Now().Add(within)
	for {
		if signalStarts(t, path) >= want {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// TestRunSignalProxyPersistentRebuildsNowOnNetChange proves the supervisor
// rebuilds the upstream stream immediately (not after signalReconnectDelay)
// when RunSignalProxy returns ErrSignalNetChanged. The reconnect delay is set
// to 10s, so only an immediate rebuild can produce the second upstream inside
// the 500ms window; a wake or interface switch is a deliberately torn-down
// stream, and the caller must not be left without a warm socket for seconds.
func TestRunSignalProxyPersistentRebuildsNowOnNetChange(t *testing.T) {
	shortRuntimeDir(t)
	t.Setenv("TUNN_RUNTIME", "")
	t.Setenv("TUNN_SSH_443", "off")

	logPath := filepath.Join(t.TempDir(), "starts")
	t.Setenv(signalStartLogEnv, logPath)

	oldDelay := signalReconnectDelay
	signalReconnectDelay = 10 * time.Second
	t.Cleanup(func() { signalReconnectDelay = oldDelay })

	fw := newFakeSignalNetWatch()
	restore := swapSignalSubscribe(fw.subscribe)
	defer restore()

	// An upstream that stays alive until the netmon teardown kills it.
	script := signalStub(t, "30")

	relay := "127.0.0.1:9"
	sock := signalSocketPath(relay)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunSignalProxyPersistent(ctx, SignalProxyConfig{Relay: relay, SSH: []string{script}})
	}()

	if err := waitForSignal(sock); err != nil {
		t.Fatalf("proxy never came up: %v", err)
	}
	if !waitSignalStarts(t, logPath, 1, 3*time.Second) {
		t.Fatal("the first upstream never started")
	}

	// Fire a wake: the mux exits with ErrSignalNetChanged and the supervisor
	// must rebuild at once, well inside the 10s reconnect delay.
	start := time.Now()
	fw.fire(netmon.ReasonWake)
	if !waitSignalStarts(t, logPath, 2, 500*time.Millisecond) {
		t.Fatalf("second upstream did not start within 500ms of the net change (waited signalReconnectDelay?)")
	}
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("second upstream started after %v, want < 500ms", d)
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
// not rebuilt until signalReconnectDelay has elapsed, so an unreachable relay
// cannot spin-loop ssh.
func TestRunSignalProxyPersistentWaitsAfterRealFailure(t *testing.T) {
	shortRuntimeDir(t)
	t.Setenv("TUNN_RUNTIME", "")
	t.Setenv("TUNN_SSH_443", "off")

	logPath := filepath.Join(t.TempDir(), "starts")
	t.Setenv(signalStartLogEnv, logPath)

	const delay = 700 * time.Millisecond
	oldDelay := signalReconnectDelay
	signalReconnectDelay = delay
	t.Cleanup(func() { signalReconnectDelay = oldDelay })

	// An upstream that exits on its own: RunSignalProxy returns a plain
	// "upstream ended" error, not ErrSignalNetChanged.
	script := signalStub(t, "0.05")

	relay := "127.0.0.1:9"
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunSignalProxyPersistent(ctx, SignalProxyConfig{Relay: relay, SSH: []string{script}})
	}()

	if !waitSignalStarts(t, logPath, 1, 3*time.Second) {
		t.Fatal("the first upstream never started")
	}
	first := time.Now()
	if !waitSignalStarts(t, logPath, 2, 3*time.Second) {
		t.Fatal("the supervisor never rebuilt the upstream after a real failure")
	}
	if d := time.Since(first); d < delay*3/4 {
		t.Fatalf("second upstream started %v after the first, want >= ~%v (must wait signalReconnectDelay)", d, delay)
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
