package cli

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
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

	"tunn.sh/internal/diag"
	"tunn.sh/internal/env"
	"tunn.sh/internal/flock"
	"tunn.sh/internal/netmon"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/ssh443/sshresolve"
	"tunn.sh/internal/x/link"
)

// fakeNetWatch is a controllable netmon change source for tests.
type fakeNetWatch struct {
	changes  chan netmon.Change
	stopOnce sync.Once
	stopped  chan struct{}
}

func newFakeSignalNetWatch() *fakeNetWatch {
	return &fakeNetWatch{changes: make(chan netmon.Change, 1), stopped: make(chan struct{})}
}

func (f *fakeNetWatch) subscribe(context.Context) (<-chan netmon.Change, func()) {
	return f.changes, f.stop
}
func (f *fakeNetWatch) stop()                     { f.stopOnce.Do(func() { close(f.stopped) }) }
func (f *fakeNetWatch) fire(reason netmon.Reason) { f.changes <- netmon.Change{Reason: reason} }

// TestRuntimeDir pins TUNN_RUNTIME > absolute XDG_RUNTIME_DIR/tunn.sh > fallback.
func TestRuntimeDir(t *testing.T) {
	t.Setenv("TUNN_RUNTIME", "")
	abs := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", abs)
	if got, want := runtimeDir(), filepath.Join(abs, "tunn.sh"); got != want {
		t.Fatalf("runtimeDir = %q, want %q", got, want)
	}

	run := t.TempDir()
	t.Setenv("TUNN_RUNTIME", run)
	if got := runtimeDir(); got != run {
		t.Fatalf("runtimeDir with TUNN_RUNTIME=%q = %q, want %q", run, got, run)
	}
	var sc signalClient
	if sockRT, lockRT := sc.socketPath("tunn.sh"), sc.lockPath("tunn.sh"); filepath.Dir(sockRT) != run || filepath.Dir(lockRT) != run {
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
	t.Setenv("XDG_RUNTIME_DIR", abs)
	sock, lock := sc.socketPath("tunn.sh"), sc.lockPath("tunn.sh")
	if filepath.Dir(sock) != filepath.Join(abs, "tunn.sh") || filepath.Dir(lock) != filepath.Join(abs, "tunn.sh") {
		t.Fatalf("signal paths not under runtimeDir(): %q %q", sock, lock)
	}
	key := sc.key("tunn.sh")
	if len(key) != 12 {
		t.Fatalf("signal key %q len = %d, want 12", key, len(key))
	}
	if got, want := filepath.Base(sock), "s-"+key; got != want || len(got) != 14 {
		t.Fatalf("signal socket basename = %q (len %d), want %q (len 14)", got, len(got), want)
	}
	if got, want := filepath.Base(lock), "s-"+key+".l"; got != want || len(got) != 16 {
		t.Fatalf("signal lock basename = %q (len %d), want %q (len 16)", got, len(got), want)
	}
	if key == sc.key("other") {
		t.Fatalf("signal keys collided for distinct relays: %q", key)
	}
}

func TestSignalSocketShortNameBindDialAndOverLimitError(t *testing.T) {
	t.Parallel()

	t.Run("bind_and_dial_short_name", func(t *testing.T) {
		t.Parallel()
		rtDir := shortTempDir(t, "sigrt")
		cfg := SignalProxyConfig{
			Relay:      "tunn.sh",
			SSH:        []string{"ssh"},
			runtimeDir: rtDir,
		}
		if err := normalizeSignalProxyConfig(&cfg, SignalIdleDefault); err != nil {
			t.Fatalf("normalizeSignalProxyConfig: %v", err)
		}
		if base := filepath.Base(cfg.Sock); !strings.HasPrefix(base, "s-") || len(base) != 14 {
			t.Fatalf("socket basename = %q (len %d), want s-<12hex> (len 14)", base, len(base))
		}
		ln, cleanup, err := bindSignalListener(context.Background(), cfg, true)
		if err != nil {
			t.Fatalf("bindSignalListener(%q): %v", cfg.Sock, err)
		}
		defer cleanup()

		accepted := make(chan struct{}, 1)
		go func() {
			c, err := ln.Accept()
			if err == nil {
				_ = c.Close()
				accepted <- struct{}{}
			}
		}()
		conn, err := net.DialTimeout("unix", cfg.Sock, 2*time.Second)
		if err != nil {
			t.Fatalf("Dial(%q): %v", cfg.Sock, err)
		}
		_ = conn.Close()
		select {
		case <-accepted:
		case <-time.After(2 * time.Second):
			t.Fatal("listener did not accept connection on short signal socket")
		}
	})

	t.Run("over_limit_returns_actionable_error", func(t *testing.T) {
		t.Parallel()
		limit := env.UnixSocketPathLimit()
		// Build a nested runtimeDir whose s-<12hex> path exceeds limit.
		base := t.TempDir()
		deep := base
		for len(filepath.Join(deep, "s-0123456789ab")) <= limit {
			deep = filepath.Join(deep, "subdir-padding-0123456789")
		}

		cfg := SignalProxyConfig{
			Relay:      "tunn.sh",
			SSH:        []string{"ssh"},
			runtimeDir: deep,
		}
		if err := normalizeSignalProxyConfig(&cfg, SignalIdleDefault); err != nil {
			t.Fatalf("normalizeSignalProxyConfig: %v", err)
		}
		if _, _, err := bindSignalListener(context.Background(), cfg, true); err == nil {
			t.Fatalf("bindSignalListener(%q, len=%d) succeeded, want sun_path error", cfg.Sock, len(cfg.Sock))
		} else if !strings.Contains(err.Error(), "TUNN_RUNTIME") || !strings.Contains(err.Error(), "sun_path") {
			t.Fatalf("bindSignalListener error = %q, want actionable TUNN_RUNTIME sun_path guidance", err)
		}

		sc := signalClient{runtimeDir: deep, sshCmd: []string{"ssh"}}
		sock := sc.socketPath("tunn.sh")
		if err := sc.spawn(context.Background(), "tunn.sh", sock); err == nil {
			t.Fatalf("signalClient.spawn(%q, len=%d) succeeded, want sun_path error", sock, len(sock))
		} else if !strings.Contains(err.Error(), "TUNN_RUNTIME") || !strings.Contains(err.Error(), "sun_path") {
			t.Fatalf("signalClient.spawn error = %q, want actionable TUNN_RUNTIME sun_path guidance", err)
		}
	})
}

// TestServeSignalMuxConcurrent proves two concurrent requests over one upstream
// are multiplexed (upstream reads both before answering out of order).
func TestServeSignalMuxConcurrent(t *testing.T) {
	t.Parallel()
	sock := unixTestSock(t)
	upRemote, cancel, done := startMuxOnSock(t, sock, time.Minute, nil, nil)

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
		return result{resp, proto.ReadSignalResp(c, &resp)}
	}

	results := make([]result, 2)
	localIDs := []uint64{11, 22}
	var wg sync.WaitGroup
	for i := range results {
		wg.Add(1)
		go func(i int) { defer wg.Done(); results[i] = call(localIDs[i]) }(i)
	}
	wg.Wait()
	for i, r := range results {
		if r.err != nil || r.resp.ID != localIDs[i] || !r.resp.OK || !strings.Contains(string(r.resp.Payload), `"up":`) {
			t.Fatalf("call %d = (%+v, %v), want id %d OK with up payload", i, r.resp, r.err, localIDs[i])
		}
	}
	cancel()
	if err := waitSignalErr(t, done, 2*time.Second); err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("serveSignalMuxWithOpts returned %v", err)
	}
}

// TestServeSignalMuxIdleTimeout proves the idle timer stops the mux and a
// request resets it past the original deadline before stopping with ErrSignalIdle.
func TestServeSignalMuxIdleTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln, upRemote, _, done := startMuxOnPipe(t, 200*time.Millisecond, nil, nil)
		go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
			write(proto.SignalResp{ID: r.ID, OK: true})
		})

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
		if resp := roundTripConn(t, c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve}); !resp.OK {
			t.Fatalf("response = %+v, want OK", resp)
		}

		select {
		case err := <-done:
			t.Fatalf("mux stopped before the reset deadline: %v", err)
		case <-time.After(120 * time.Millisecond):
		}
		if err := waitSignalErr(t, done, 2*time.Second); !errors.Is(err, ErrSignalIdle) {
			t.Fatalf("serveSignalMuxWithOpts returned %v, want ErrSignalIdle", err)
		}
	})
}

// TestServeSignalMuxUpstreamDeath proves an upstream EOF fails an in-flight
// request cleanly with SignalUnavailable.
func TestServeSignalMuxUpstreamDeath(t *testing.T) {
	t.Parallel()
	sock := unixTestSock(t)
	upRemote, _, done := startMuxOnSock(t, sock, time.Minute, nil, nil)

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
	resp := roundTripConn(t, c, proto.SignalReq{ID: 7, Op: proto.SignalOpResolve})
	<-got
	if resp.ID != 7 || resp.Error != proto.SignalUnavailable {
		t.Fatalf("in-flight response = %+v, want id 7 with SignalUnavailable", resp)
	}
	if err := waitSignalErr(t, done, time.Second); err == nil {
		t.Fatal("serveSignalMuxWithOpts returned nil after upstream death")
	}
}

// TestServeSignalMuxNetChange proves wake and iface netmon events tear the mux
// down immediately, failing in-flight requests with SignalUnavailable.
func TestServeSignalMuxNetChange(t *testing.T) {
	t.Parallel()
	for _, reason := range []netmon.Reason{netmon.ReasonWake, netmon.ReasonIface} {
		t.Run(string(reason), func(t *testing.T) {
			t.Parallel()
			sock := unixTestSock(t)
			fw := newFakeSignalNetWatch()
			upRemote, _, done := startMuxOnSock(t, sock, time.Minute, fw.changes, nil)

			echo := make(chan struct{}, 2)
			n := 0
			go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
				n++
				if n == 1 {
					write(proto.SignalResp{ID: r.ID, OK: true})
					return
				}
				echo <- struct{}{}
			})

			c, err := net.Dial("unix", sock)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			_ = c.SetDeadline(time.Now().Add(5 * time.Second))

			if resp := roundTripConn(t, c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve}); !resp.OK {
				t.Fatalf("warm request = %+v, want OK", resp)
			}
			if err := proto.WriteSignalReq(c, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve}); err != nil {
				t.Fatal(err)
			}
			select {
			case <-echo:
			case <-time.After(2 * time.Second):
				t.Fatal("upstream never saw the second request")
			}

			start := time.Now()
			fw.fire(reason)
			var resp proto.SignalResp
			if err := proto.ReadSignalResp(c, &resp); err != nil {
				t.Fatalf("in-flight read after %s: %v", time.Since(start), err)
			}
			if resp.ID != 2 || resp.Error != proto.SignalUnavailable || time.Since(start) > 2*time.Second {
				t.Fatalf("in-flight response = %+v after %v, want id 2 SignalUnavailable promptly", resp, time.Since(start))
			}
			if err := waitSignalErr(t, done, 2*time.Second); !errors.Is(err, ErrSignalNetChanged) {
				t.Fatalf("serveSignalMuxWithOpts returned %v, want ErrSignalNetChanged", err)
			}
		})
	}
}

// TestRunSignalProxyNetChangeCleanExit proves RunSignalProxy exits cleanly with
// ErrSignalNetChanged, unlinks its socket, and stops the netmon watcher.
func TestRunSignalProxyNetChangeCleanExit(t *testing.T) {
	t.Parallel()
	fw := newFakeSignalNetWatch()
	sock, _, done := launchSignalProxy(t, false, SignalProxyConfig{
		Relay:           "netchange.example",
		runtimeDir:      shortTempDir(t, "sigrt"),
		subscribeNetmon: fw.subscribe,
		openUpstream:    blockingSignalUpstream(t),
	})

	fw.fire(netmon.ReasonWake)
	if err := waitSignalErr(t, done, signalSubprocessBudget); !errors.Is(err, ErrSignalNetChanged) {
		t.Fatalf("RunSignalProxy returned %v, want ErrSignalNetChanged", err)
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
// replaced before the old RunSignalProxy finishes cleanup, the old proxy does
// NOT delete the new socket (via socketIdentity check, unknown identity guard,
// or held spawn lock).
func TestRunSignalProxyDoesNotDeleteReplacedSocket(t *testing.T) {
	t.Parallel()
	runReplaceTest := func(t *testing.T, relay string, holdLock bool, socketIDFn func(string) (socketIdentity, error)) {
		t.Helper()
		t.Parallel()
		fw := newFakeSignalNetWatch()
		var logBuf syncBuffer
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
			Log:             &logBuf,
			runtimeDir:      shortTempDir(t, "sigrep"),
			subscribeNetmon: subscribe,
			openUpstream:    blockingSignalUpstream(t),
			socketIDFn:      socketIDFn,
		}
		sock := cfg.socketPath()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- RunSignalProxy(ctx, cfg) }()

		select {
		case <-ready:
		case err := <-done:
			t.Fatalf("proxy exited before ready: %v\nlog:\n%s", err, logBuf.String())
		case <-time.After(10 * time.Second):
			t.Fatalf("proxy did not become ready\nlog:\n%s", logBuf.String())
		}
		if err := waitForSignal(ctx, sock); err != nil {
			t.Fatalf("proxy never came up: %v\nlog:\n%s", err, logBuf.String())
		}

		guard, err := flock.TryLock(cfg.lockPath(), 0o644)
		if err != nil {
			t.Fatalf("TryLock: %v\nlog:\n%s", err, logBuf.String())
		}
		release := func() { _ = guard.Release() }

		var oldID socketIdentity
		if socketIDFn == nil && !holdLock {
			if oldID, err = statSocketIdentity(sock); err != nil {
				release()
				t.Fatalf("stat old sock: %v", err)
			}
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
		if err != nil || (oldID.valid() && oldID.same(newID)) {
			release()
			t.Fatalf("replacement sock identity error: err=%v old=%s new=%s", err, oldID, newID)
		}
		if !holdLock {
			release()
		} else {
			defer release()
		}

		fw.fire(netmon.ReasonWake)
		if err := waitSignalErr(t, done, 3*time.Second); !errors.Is(err, ErrSignalNetChanged) {
			t.Fatalf("RunSignalProxy returned %v, want ErrSignalNetChanged\nlog:\n%s", err, logBuf.String())
		}
		curID, err := statSocketIdentity(sock)
		if err != nil || !newID.same(curID) || !signalDialable(sock) {
			t.Fatalf("replacement socket damaged: err=%v old=%s new=%s cur=%s dialable=%v\nlog:\n%s",
				err, oldID, newID, curID, signalDialable(sock), logBuf.String())
		}
	}

	t.Run("samefile_guard", func(t *testing.T) {
		t.Parallel()
		t.Run("replaced_socket", func(t *testing.T) { runReplaceTest(t, "replace-samefile.example", false, nil) })
		t.Run("identity_unknown", func(t *testing.T) {
			runReplaceTest(t, "replace-unknown.example", false, func(string) (socketIdentity, error) {
				return socketIdentity{}, errors.New("injected identity failure")
			})
		})
	})
	t.Run("trylock_guard", func(t *testing.T) { runReplaceTest(t, "replace-trylock_guard.example", true, nil) })
}

// TestSignalRequestRespawns proves a caller transparently respawns a fresh
// proxy after the previous upstream dies.
func TestSignalRequestRespawns(t *testing.T) {
	t.Parallel()
	var (
		mu    sync.Mutex
		kills []func()
		spawn int
	)
	sig := signalClient{
		runtimeDir: shortTempDir(t, "sigrt"),
		spawnFn: func(_, sock string) error {
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return err
			}
			upLocal, upRemote := net.Pipe()
			mu.Lock()
			spawn++
			kills = append(kills, func() { upRemote.Close() })
			mu.Unlock()
			t.Cleanup(func() { _ = upRemote.Close(); _ = ln.Close() })
			go serveSignalMuxWithOpts(context.Background(), ln, upLocal, time.Minute, nil, signalMuxOptions{})
			go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
				write(proto.SignalResp{ID: r.ID, OK: true, Payload: json.RawMessage(`{"name":"gpu","candidates":[]}`)})
			})
			return nil
		},
	}

	const relay = "tunn.sh"
	if resp, err := sig.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil); err != nil || !resp.OK {
		t.Fatalf("first signalRequest: %+v, %v", resp, err)
	}
	mu.Lock()
	kills[0]()
	mu.Unlock()
	eventually(t, 2*time.Second, "stale socket to clear", func() bool {
		return !signalDialable(sig.socketPath(relay))
	})

	if resp, err := sig.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil); err != nil || !resp.OK {
		t.Fatalf("respawned signalRequest: %+v, %v", resp, err)
	}
	mu.Lock()
	n := spawn
	mu.Unlock()
	if n != 2 {
		t.Fatalf("spawned %d proxies, want 2", n)
	}
}

// TestServeSignalMuxNoIdleTimeout proves PersistentSignalIdle disables the idle
// timer while still stopping on upstream close.
func TestServeSignalMuxNoIdleTimeout(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ln, upRemote, _, done := startMuxOnPipe(t, PersistentSignalIdle, nil, nil)
		go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
			write(proto.SignalResp{ID: r.ID, OK: true})
		})

		select {
		case err := <-done:
			t.Fatalf("mux stopped with a disabled idle timer: %v", err)
		case <-time.After(300 * time.Millisecond):
		}
		c, err := ln.dial()
		if err != nil {
			t.Fatalf("mux listener not serving with idle timer disabled: %v", err)
		}
		if resp := roundTripConn(t, c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve}); !resp.OK {
			_ = c.Close()
			t.Fatalf("probe response = %+v, want OK", resp)
		}
		_ = c.Close()
		_ = upRemote.Close()
		_ = waitSignalErr(t, done, 2*time.Second)
	})
}

// blockingSignalUpstream returns an openUpstream seam backed by an in-memory
// net.Pipe that stays open until closed or the test ends (zero subprocesses).
func blockingSignalUpstream(t *testing.T) func(context.Context) (signalUpstream, error) {
	t.Helper()
	return func(context.Context) (signalUpstream, error) {
		local, remote := net.Pipe()
		t.Cleanup(func() {
			_ = remote.Close()
			_ = local.Close()
		})
		return local, nil
	}
}

const signalSubprocessBudget = 10 * time.Second

func openFakeResolveUplink(t *testing.T, replyName string, closed *atomic.Bool) io.ReadWriteCloser {
	t.Helper()
	local, remote := net.Pipe()
	t.Cleanup(func() { _ = remote.Close() })
	go func() {
		defer func() {
			_ = remote.Close()
			if closed != nil {
				closed.Store(true)
			}
		}()
		serveFakeSignalUpstream(remote, func(r proto.SignalReq, write func(proto.SignalResp)) {
			payload, _ := json.Marshal(proto.ResolveInfo{Name: replyName, Candidates: []link.Candidate{}})
			write(proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
		})
	}()
	return local
}

// TestRunSignalProxyPersistentImmediateRebuild proves RunSignalProxyPersistent
// rebuilds immediately (without waiting reconnectDelay) on both ErrSignalNetChanged
// and ErrSignalRetired.
func TestRunSignalProxyPersistentImmediateRebuild(t *testing.T) {
	t.Parallel()

	t.Run("net_change", func(t *testing.T) {
		t.Parallel()
		fw := newFakeSignalNetWatch()
		var opens atomic.Int32
		var firstClosed atomic.Bool
		cfg := SignalProxyConfig{
			Relay:            "127.0.0.1:9",
			runtimeDir:       shortTempDir(t, "sigrt"),
			reconnectDelay:   10 * time.Second,
			subscribeNetmon:  fw.subscribe,
			disableSSH443:    true,
			UplinkReady:      func() bool { return true },
			AllowSSHFallback: false,
			OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
				n := opens.Add(1)
				if n == 2 {
					return nil, errors.New("transient uplink error")
				}
				var closed *atomic.Bool
				if n == 1 {
					closed = &firstClosed
				}
				return openFakeResolveUplink(t, "gpu-run-"+strconv.Itoa(int(n)), closed), nil
			},
		}
		sock, cancel, done := launchSignalProxy(t, true, cfg)

		// 1. Active uplink is dropped immediately on net_change.
		resp1, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp1.OK || !strings.Contains(string(resp1.Payload), "gpu-run-1") {
			t.Fatalf("first request = (%+v, %v), want OK gpu-run-1", resp1, err)
		}
		fw.fire(netmon.ReasonWake)
		eventually(t, 2*time.Second, "first uplink closed on net_change", firstClosed.Load)

		// 2. A failed open enters 10s reconnectDelay backoff; net_change resets
		// backoff immediately so the next request rebuilds well under 10s.
		if resp2, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"}); err == nil && resp2.OK {
			t.Fatalf("second request unexpectedly succeeded: %+v", resp2)
		}
		if got := opens.Load(); got != 2 {
			t.Fatalf("opens after failed attempt = %d, want 2", got)
		}
		// Confirm backoff is active before firing net_change.
		if respBlocked, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"}); err == nil && respBlocked.OK {
			t.Fatalf("request during backoff unexpectedly succeeded: %+v", respBlocked)
		}
		if got := opens.Load(); got != 2 {
			t.Fatalf("opens during backoff = %d, want 2", got)
		}

		start := time.Now()
		fw.fire(netmon.ReasonWake)
		eventually(t, 2*time.Second, "net_change resets backoff and rebuilds uplink", func() bool {
			resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 4, Op: proto.SignalOpResolve, Target: "gpu"})
			return err == nil && resp.OK && strings.Contains(string(resp.Payload), "gpu-run-3")
		})
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("uplink rebuild after net_change took %v, want <= 2s", d)
		}

		cancel()
		if err := waitSignalErr(t, done, 5*time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("RunSignalProxyPersistent returned %v, want context.Canceled", err)
		}
	})

	t.Run("retire", func(t *testing.T) {
		t.Parallel()
		var opens atomic.Int32
		var firstClosed atomic.Bool
		cfg := SignalProxyConfig{
			Relay:            "127.0.0.1:9",
			runtimeDir:       shortTempDir(t, "sigrt"),
			reconnectDelay:   10 * time.Second,
			disableSSH443:    true,
			UplinkReady:      func() bool { return true },
			AllowSSHFallback: false,
			OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
				n := opens.Add(1)
				if n == 2 {
					return nil, errors.New("transient uplink error")
				}
				var closed *atomic.Bool
				if n == 1 {
					closed = &firstClosed
				}
				return openFakeResolveUplink(t, "gpu-run-"+strconv.Itoa(int(n)), closed), nil
			},
		}
		sock, cancel, done := launchSignalProxy(t, true, cfg)

		// 1. Active uplink is dropped immediately on retire.
		resp1, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp1.OK || !strings.Contains(string(resp1.Payload), "gpu-run-1") {
			t.Fatalf("first request = (%+v, %v), want OK gpu-run-1", resp1, err)
		}
		cfg.client().retire(cfg.Relay, time.Now().Add(time.Second))
		eventually(t, 2*time.Second, "first uplink closed on retire", firstClosed.Load)

		// 2. A failed open enters 10s reconnectDelay backoff; retire resets
		// backoff immediately via onRetireWake so the next request rebuilds well under 10s.
		if resp2, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"}); err == nil && resp2.OK {
			t.Fatalf("second request unexpectedly succeeded: %+v", resp2)
		}
		if got := opens.Load(); got != 2 {
			t.Fatalf("opens after failed attempt = %d, want 2", got)
		}
		if respBlocked, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"}); err == nil && respBlocked.OK {
			t.Fatalf("request during backoff unexpectedly succeeded: %+v", respBlocked)
		}
		if got := opens.Load(); got != 2 {
			t.Fatalf("opens during backoff = %d, want 2", got)
		}

		start := time.Now()
		cfg.client().retire(cfg.Relay, time.Time{})
		resp4, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 4, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp4.OK || !strings.Contains(string(resp4.Payload), "gpu-run-3") {
			t.Fatalf("post-retire request = (%+v, %v), want OK gpu-run-3", resp4, err)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Fatalf("uplink rebuild after retire took %v, want <= 2s", d)
		}

		cancel()
		if err := waitSignalErr(t, done, 5*time.Second); !errors.Is(err, context.Canceled) {
			t.Fatalf("RunSignalProxyPersistent returned %v, want context.Canceled", err)
		}
	})
}

// TestRunSignalProxyPersistentWaitsAfterRealFailure proves reconnectDelay is
// honored for genuine upstream failures so an unreachable relay cannot spin-loop.
func TestRunSignalProxyPersistentWaitsAfterRealFailure(t *testing.T) {
	t.Parallel()
	const delay = 500 * time.Millisecond
	var opens atomic.Int32

	sock, cancel, done := launchSignalProxy(t, true, SignalProxyConfig{
		Relay:            "127.0.0.1:9",
		runtimeDir:       shortTempDir(t, "sigrt"),
		reconnectDelay:   delay,
		disableSSH443:    true,
		UplinkReady:      func() bool { return true },
		AllowSSHFallback: false,
		OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
			if opens.Add(1) == 1 {
				return nil, errors.New("upstream unreachable")
			}
			return openFakeResolveUplink(t, "gpu-recovered", nil), nil
		},
	})

	if resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); err == nil && resp.OK {
		t.Fatalf("first request unexpectedly succeeded: %+v", resp)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("opens after first failure = %d, want 1", got)
	}
	first := time.Now()

	// Immediate retry must be suppressed by reconnectDelay without calling OpenUplink.
	if resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"}); err == nil && resp.OK {
		t.Fatalf("request during reconnectDelay unexpectedly succeeded: %+v", resp)
	}
	if got := opens.Load(); got != 1 {
		t.Fatalf("opens during reconnectDelay = %d, want 1", got)
	}

	eventually(t, 3*time.Second, "second upstream start after reconnectDelay", func() bool {
		resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"})
		return err == nil && resp.OK && strings.Contains(string(resp.Payload), "gpu-recovered")
	})
	if d := time.Since(first); d < delay*3/4 {
		t.Fatalf("second upstream started %v after the first, want >= ~%v", d, delay)
	}

	cancel()
	if err := waitSignalErr(t, done, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSignalProxyPersistent returned %v, want context.Canceled", err)
	}
	if signalDialable(sock) {
		t.Error("socket still dialable after cancel")
	}
}

// TestSignalRequestRespectsContextDeadlineWithoutRetry verifies canonical 25s
// timeout bounds and prompt failure on caller context expiry without retry.
func TestSignalRequestRespectsContextDeadlineWithoutRetry(t *testing.T) {
	t.Parallel()
	if link.PunchTimeout != 25*time.Second || link.RelaySignalTimeout != 25*time.Second || diag.ResolveTimeout != 25*time.Second || signalRequestTimeout != link.PunchTimeout {
		t.Fatalf("timeouts = (%v, %v, %v, %v), want all 25s", link.PunchTimeout, link.RelaySignalTimeout, diag.ResolveTimeout, signalRequestTimeout)
	}

	const relay = "tunn.sh"
	spawned := 0
	sc := newTestSignalClient(t, shortTempDir(t, "sigstall"), func(string, string) error {
		spawned++
		return errors.New("unexpected spawn after ctx deadline")
	})
	ln, err := net.Listen("unix", sc.socketPath(relay))
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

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
			go func(c net.Conn) { var req proto.SignalReq; _ = proto.ReadSignalReq(c, &req) }(c)
		}
	}()
	t.Cleanup(func() {
		mu.Lock()
		for _, c := range accepted {
			_ = c.Close()
		}
		mu.Unlock()
	})

	tr := &Transport{relay: relay, target: "gpu.tunn", port: "22", signal: sc}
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
		if !errors.Is(err, context.DeadlineExceeded) || elapsed > time.Second {
			t.Fatalf("%s = (%v, %v), want DeadlineExceeded in ~60ms", tc.name, err, elapsed)
		}
	}
	if spawned != 0 {
		t.Fatalf("spawnFn called %d times after context deadline, want 0", spawned)
	}
}

type raceAcceptListener struct {
	entered, release chan struct{}
	conn             net.Conn
	once             sync.Once
}

func (l *raceAcceptListener) Accept() (net.Conn, error) {
	var c net.Conn
	l.once.Do(func() { close(l.entered); <-l.release; c = l.conn })
	if c != nil {
		return c, nil
	}
	return nil, net.ErrClosed
}
func (l *raceAcceptListener) Close() error   { return nil }
func (l *raceAcceptListener) Addr() net.Addr { return pipeAddr{} }

func newRawSignalMux(ln net.Listener, up signalUpstream, idle time.Duration) *signalMux {
	return &signalMux{
		ln: ln, up: up, idle: idle,
		conns: map[*signalClientConn]struct{}{}, pending: map[uint64]*pendingSignal{}, done: make(chan struct{}),
	}
}

// TestSignalMuxPostStopInvariants verifies touch/armIdle, acceptLoop, and
// serveConn do not leak timers, connections, or pending entries after stop().
func TestSignalMuxPostStopInvariants(t *testing.T) {
	t.Parallel()

	t.Run("touch_and_arm_idle", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ln := newPipeListener()
			defer ln.Close()
			upLocal, upRemote := net.Pipe()
			defer upRemote.Close()

			p := newRawSignalMux(ln, upLocal, 100*time.Millisecond)
			p.armIdle()
			p.stop(errors.New("stopped"))
			p.touch()
			p.armIdle()

			p.mu.Lock()
			stopped, timer := p.stopped, p.idleTimer
			p.mu.Unlock()
			if !stopped || timer != nil {
				t.Fatalf("post-stop state: stopped=%v timer=%v, want true/nil", stopped, timer)
			}
			time.Sleep(250 * time.Millisecond)
		})
	})

	t.Run("accept_after_stop_no_leak", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			client, server := net.Pipe()
			defer client.Close()
			upLocal, upRemote := net.Pipe()
			defer upRemote.Close()

			ln := &raceAcceptListener{entered: make(chan struct{}), release: make(chan struct{}), conn: server}
			p := newRawSignalMux(ln, upLocal, time.Minute)
			loopDone := make(chan struct{})
			go func() { defer close(loopDone); p.acceptLoop() }()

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
			var buf [1]byte
			if _, err := client.Read(buf[:]); err == nil {
				t.Fatal("client.Read succeeded; expected closed connection")
			}
		})
	})

	t.Run("serve_conn_after_stop_no_pending", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ln := newPipeListener()
			defer ln.Close()
			upLocal, upRemote := net.Pipe()
			defer upRemote.Close()

			p := newRawSignalMux(ln, upLocal, time.Minute)
			p.stop(errors.New("stopped"))

			client, server := net.Pipe()
			defer client.Close()
			serveDone := make(chan struct{})
			go func() { defer close(serveDone); p.serveConn(p.newClientConn(server)) }()

			if resp := roundTripConn(t, client, proto.SignalReq{ID: 42, Op: proto.SignalOpResolve}); resp.ID != 42 || resp.Error != proto.SignalUnavailable {
				t.Fatalf("resp = %+v, want id 42 with SignalUnavailable", resp)
			}
			<-serveDone

			p.mu.Lock()
			nPending, nConns := len(p.pending), len(p.conns)
			p.mu.Unlock()
			if nPending != 0 || nConns != 0 {
				t.Fatalf("after serveConn exit: pending=%d conns=%d, want 0/0", nPending, nConns)
			}
		})
	})
}

// TestSignalMuxRetireOp verifies local-only signalOpRetire honors the cutoff
// timestamp and never forwards upstream.
func TestSignalMuxRetireOp(t *testing.T) {
	t.Parallel()
	sock := unixTestSock(t)
	upRemote, _, done := startMuxOnSock(t, sock, time.Minute, nil, nil)

	var upOpsMu sync.Mutex
	var upOps []string
	go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
		upOpsMu.Lock()
		upOps = append(upOps, r.Op)
		upOpsMu.Unlock()
		payload, _ := json.Marshal(proto.ResolveInfo{Name: "gpu.tunn"})
		write(proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
	})

	ctx := context.Background()
	sendRetire := func(id uint64, before time.Time, wantRetired bool) {
		t.Helper()
		raw, _ := signalPayload(signalRetireReq{Before: before})
		resp, err := signalRoundTrip(ctx, sock, proto.SignalReq{ID: id, Op: signalOpRetire, Payload: raw})
		var rr signalRetireResp
		if err != nil || !resp.OK || json.Unmarshal(resp.Payload, &rr) != nil || rr.Retired != wantRetired {
			t.Fatalf("retire(%v) = (%+v, %v, retired=%v), want OK retired=%v", before, resp, err, rr.Retired, wantRetired)
		}
	}

	sendRetire(1, time.Now().Add(-time.Hour), false)
	if resp, err := signalRoundTrip(ctx, sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu.tunn"}); err != nil || !resp.OK {
		t.Fatalf("resolve after non-retiring cutoff = (%+v, %v), want OK", resp, err)
	}

	sendRetire(3, time.Now().Add(time.Second), true)
	if err := waitSignalErr(t, done, 2*time.Second); !errors.Is(err, ErrSignalRetired) {
		t.Fatalf("serveSignalMuxWithOpts returned %v, want ErrSignalRetired", err)
	}

	upOpsMu.Lock()
	defer upOpsMu.Unlock()
	for _, op := range upOps {
		if op == signalOpRetire {
			t.Fatalf("retire op was forwarded upstream (saw ops %v)", upOps)
		}
	}
}

type retireSpyListener struct {
	net.Listener

	mu               sync.Mutex
	capturing        bool
	accepts          int
	sawNonStaleReply bool
}

func (l *retireSpyListener) startCapture() {
	l.mu.Lock()
	l.capturing = true
	l.accepts = 0
	l.sawNonStaleReply = false
	l.mu.Unlock()
}

func (l *retireSpyListener) captureStats() (accepts int, sawNonStaleReply bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.accepts, l.sawNonStaleReply
}

func (l *retireSpyListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.mu.Lock()
	capturing := l.capturing
	if capturing {
		l.accepts++
	}
	l.mu.Unlock()
	if !capturing {
		return c, nil
	}
	return &retireSpyConn{Conn: c, parent: l}, nil
}

type retireSpyConn struct {
	net.Conn
	parent *retireSpyListener
	wmu    sync.Mutex
	buf    []byte
}

func (c *retireSpyConn) Write(p []byte) (int, error) {
	// Record complete SignalResp frames before writing to the socket so
	// sawNonStaleReply happens-before the client reads the reply and returns.
	c.wmu.Lock()
	c.buf = append(c.buf, p...)
	for {
		i := bytes.IndexByte(c.buf, '\n')
		if i < 0 {
			break
		}
		line := bytes.TrimSpace(c.buf[:i])
		c.buf = c.buf[i+1:]
		var resp proto.SignalResp
		if json.Unmarshal(line, &resp) == nil && resp.OK {
			var rr struct {
				Retired *bool `json:"retired"`
			}
			if json.Unmarshal(resp.Payload, &rr) == nil && rr.Retired != nil && !*rr.Retired {
				c.parent.mu.Lock()
				c.parent.sawNonStaleReply = true
				c.parent.mu.Unlock()
			}
		}
	}
	c.wmu.Unlock()
	return c.Conn.Write(p)
}

// TestSignalClientRetireNonStaleReturnsPromptly verifies a non-stale proxy
// replying retired=false returns immediately instead of entering
// waitForSocketRetired and polling until signalRetireTimeout.
func TestSignalClientRetireNonStaleReturnsPromptly(t *testing.T) {
	t.Parallel()
	const relay = "tunn.sh"
	sc := newTestSignalClient(t, shortTempDir(t, "sigretfast"), nil)
	sock := sc.socketPath(relay)
	rawLn, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	ln := &retireSpyListener{Listener: rawLn}
	upLocal, upRemote := net.Pipe()
	go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
		payload, _ := json.Marshal(proto.ResolveInfo{Name: "gpu.tunn"})
		write(proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
	})

	// Derive cutoff from socket mtime and wait strictly past it before starting
	// the mux so fi.ModTime().Before(before) is true while p.started > before
	// without os.Chtimes (which fails on Windows AF_UNIX reparse points).
	fi, err := os.Stat(sock)
	if err != nil {
		t.Fatal(err)
	}
	before := fi.ModTime().Add(50 * time.Millisecond)
	for !time.Now().After(before) {
		time.Sleep(time.Millisecond)
	}

	cancel, done := startMuxOnListener(t, ln, upLocal, upRemote, time.Minute, nil, nil)

	// Warm the accept loop before retiring so the retire RPC exercises a live
	// mux rather than goroutine startup scheduling.
	if resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu.tunn"}); err != nil || !resp.OK {
		t.Fatalf("warmup resolve = (%+v, %v), want OK", resp, err)
	}

	ln.startCapture()
	sc.retire(relay, before)

	if resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu.tunn"}); err != nil || !resp.OK {
		t.Fatalf("resolve after non-stale retire = (%+v, %v), want OK", resp, err)
	}
	select {
	case err := <-done:
		t.Fatalf("proxy exited unexpectedly on non-stale retire: %v", err)
	default:
	}

	accepts, sawNonStaleReply := ln.captureStats()
	if !sawNonStaleReply {
		t.Fatal("proxy did not write retired=false response during sc.retire")
	}
	// Expect exactly 2 accepted connections after startCapture:
	// 1 for signalOpRetire inside sc.retire + 1 for the post-retire resolve.
	// Any extra accept means sc.retire fell through into waitForSocketRetired
	// and polled signalDialable(sock) instead of returning on retired=false.
	if accepts != 2 {
		t.Fatalf("accepted %d connections for retire+resolve, want 2 (extra accepts indicate waitForSocketRetired polling)", accepts)
	}
	cancel()
	_ = waitSignalErr(t, done, 2*time.Second)
}

// TestRetireStalePoolRetiresSignalProxyAndRespawns verifies Transport.RetireStalePool
// honors before for the warm _signal proxy and respawns transparently on next use.
func TestRetireStalePoolRetiresSignalProxyAndRespawns(t *testing.T) {
	t.Parallel()
	const relay = "tunn.sh"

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
		go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
			payload, _ := json.Marshal(proto.ResolveInfo{Name: tag})
			write(proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
		})
		pctx, pcancel := context.WithCancel(context.Background())
		done = make(chan error, 1)
		go func() {
			err := serveSignalMuxWithOpts(pctx, ln, upLocal, time.Minute, nil, signalMuxOptions{})
			_ = os.Remove(sock)
			_ = upRemote.Close()
			done <- err
		}()
		return done, func() { pcancel(); _ = upRemote.Close() }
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
	getSpawned := func() int { mu.Lock(); defer mu.Unlock(); return spawned }

	sc := newTestSignalClient(t, shortTempDir(t, "sigret"), func(_ string, sock string) error {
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
	})

	proxy1Done, c1 := startProxy(sc.socketPath(relay), "proxy-1")
	cleanups = append(cleanups, c1)
	tr := &Transport{relay: relay, target: "gpu.tunn", port: "22", signal: sc}

	// 1. Initial Resolve hits proxy-1.
	if info, err := tr.Resolve(context.Background()); err != nil || info.Name != "proxy-1" {
		t.Fatalf("initial Resolve = (%+v, %v), want proxy-1", info, err)
	}

	// 2. Cutoff BEFORE proxy-1 creation: must NOT retire or spawn.
	tr.RetireStalePool(time.Now().Add(-time.Hour))
	select {
	case err := <-proxy1Done:
		t.Fatalf("proxy-1 stopped unexpectedly on past cutoff: %v", err)
	default:
	}
	if info, err := tr.Resolve(context.Background()); err != nil || info.Name != "proxy-1" || getSpawned() != 0 {
		t.Fatalf("after past cutoff: Resolve=(%+v, %v) spawned=%d, want proxy-1/0", info, err, getSpawned())
	}

	// 3. Cutoff AFTER proxy-1 creation: retires proxy-1 without spawning.
	tr.RetireStalePool(time.Now().Add(time.Second))
	if err := waitSignalErr(t, proxy1Done, signalSubprocessBudget); !errors.Is(err, ErrSignalRetired) {
		t.Fatalf("proxy-1 exited with %v, want ErrSignalRetired", err)
	}
	if n := getSpawned(); n != 0 {
		t.Fatalf("RetireStalePool spawned %d times, want 0", n)
	}

	// 4. Next Resolve transparently spawns proxy-2.
	if info, err := tr.Resolve(context.Background()); err != nil || info.Name != "proxy-2" || getSpawned() != 1 {
		t.Fatalf("post-retire Resolve=(%+v, %v) spawned=%d, want proxy-2/1", info, err, getSpawned())
	}

	// 5. Zero cutoff unconditionally retires proxy-2.
	mu.Lock()
	p2Done := proxy2Done
	mu.Unlock()
	tr.RetireStalePool(time.Time{})
	if err := waitSignalErr(t, p2Done, signalSubprocessBudget); !errors.Is(err, ErrSignalRetired) {
		t.Fatalf("proxy-2 exited with %v, want ErrSignalRetired", err)
	}
}

// TestStartPunchLifecycle verifies StartPunch background warm overlap,
// warm/spawn error propagation on Exchange, and prompt idempotent Close.
func TestStartPunchLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("background_warm_overlap", func(t *testing.T) {
		t.Parallel()
		spawnStarted := make(chan struct{})
		var ln net.Listener
		t.Cleanup(func() {
			if ln != nil {
				_ = ln.Close()
			}
		})
		sc := newTestSignalClient(t, shortTempDir(t, "sigpunch"), func(_ string, sock string) error {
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
						if proto.ReadSignalReq(c, &req) == nil && req.Op == proto.SignalOpPunch {
							b, _ := json.Marshal(link.PunchResp{OK: true, HostKey: "ssh-ed25519 AAAA-test"})
							_ = proto.WriteSignalResp(c, proto.SignalResp{ID: req.ID, OK: true, Payload: b})
						}
					}(c)
				}
			}()
			return nil
		})
		tr := &Transport{relay: "tunn.sh", target: "gpu.tunn", port: "22", signal: sc}

		p, err := tr.StartPunch(context.Background())
		if err != nil {
			t.Fatalf("StartPunch: %v", err)
		}
		defer p.Close()

		select {
		case <-spawnStarted:
		case <-time.After(2 * time.Second):
			t.Fatal("StartPunch did not start background warm before Exchange")
		}
		if resp, err := p.Exchange(link.PunchReq{}); err != nil || !resp.OK || resp.HostKey != "ssh-ed25519 AAAA-test" {
			t.Fatalf("Exchange = (%+v, %v), want OK with ssh-ed25519 AAAA-test", resp, err)
		}
	})

	t.Run("warm_error_propagates", func(t *testing.T) {
		t.Parallel()
		wantErr := errors.New("boom: spawn failed")
		tr := &Transport{
			relay: "tunn.sh", target: "gpu.tunn", port: "22",
			signal: newTestSignalClient(t, shortTempDir(t, "sigperr"), func(string, string) error { return wantErr }),
		}
		p, err := tr.StartPunch(context.Background())
		if err != nil {
			t.Fatalf("StartPunch returned error %v, want nil", err)
		}
		defer p.Close()
		if _, err = p.Exchange(link.PunchReq{}); !errors.Is(err, wantErr) {
			t.Fatalf("Exchange error = %v, want %v", err, wantErr)
		}
	})

	t.Run("close_cancels_in_flight_warm", func(t *testing.T) {
		t.Parallel()
		spawnStarted := make(chan struct{})
		tr := &Transport{
			relay: "tunn.sh", target: "gpu.tunn", port: "22",
			signal: newTestSignalClient(t, shortTempDir(t, "sigpcls"), func(string, string) error {
				close(spawnStarted)
				return nil // no socket created so waitForSignal polls until canceled
			}),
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
		if err := p.Close(); err != nil || time.Since(start) > 500*time.Millisecond {
			t.Fatalf("Close = (%v, %v), want nil within 500ms", err, time.Since(start))
		}
		if err := p.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
		if _, err = p.Exchange(link.PunchReq{}); !errors.Is(err, errPunchClosed) {
			t.Fatalf("Exchange after Close = %v, want errPunchClosed", err)
		}
	})
}

type countingUpstream struct {
	signalUpstream
	reads atomic.Int64
}

func (u *countingUpstream) Read(b []byte) (int, error) {
	u.reads.Add(1)
	return u.signalUpstream.Read(b)
}

// TestSignalMuxReadLoopBuffered verifies readLoop buffers upstream reads
// instead of reading byte-by-byte.
func TestSignalMuxReadLoopBuffered(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var counted *countingUpstream
		ln, upRemote, cancel, done := startMuxOnPipe(t, time.Minute, nil, func(c net.Conn) signalUpstream {
			counted = &countingUpstream{signalUpstream: c}
			return counted
		})
		payload := json.RawMessage(`{"name":"gpu","candidates":["10.0.0.1:12345","192.168.1.2:54321"],"host_key":"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestKey"}`)
		go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
			write(proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
		})

		c, err := ln.dial()
		if err != nil {
			t.Fatal(err)
		}
		defer c.Close()
		if resp := roundTripConn(t, c, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); !resp.OK {
			t.Fatalf("response = %+v, want OK", resp)
		}
		if n := counted.reads.Load(); n > 4 {
			t.Fatalf("upstream Read called %d times for one response, want <= 4", n)
		}
		cancel()
		<-done
	})
}

// startInProcessSignalSSHServer starts a minimal Go SSH server handling the
// `signal` exec command, recording the authenticated username and exec command,
// writing noisy stderr bytes to verify discard behavior, and closing connClosed
// when the client tears down the SSH connection.
func startInProcessSignalSSHServer(
	t *testing.T,
	handler func(req proto.SignalReq, write func(proto.SignalResp)),
) (addr string, clientSigner ssh.Signer, gotUser, gotCmd *atomic.Value, connClosed chan struct{}) {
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
	clientSigner, err = ssh.NewSignerFromKey(clientPriv)
	if err != nil {
		t.Fatal(err)
	}

	gotUser = &atomic.Value{}
	gotCmd = &atomic.Value{}
	connClosed = make(chan struct{})
	var closeOnce sync.Once

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			gotUser.Store(c.User())
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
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
				defer closeOnce.Do(func() { close(connClosed) })
				ssc, chans, reqs, err := ssh.NewServerConn(conn, srvCfg)
				if err != nil {
					return
				}
				defer ssc.Close()
				go func() {
					for req := range reqs {
						if req.WantReply {
							_ = req.Reply(true, nil)
						}
					}
				}()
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
							var execPayload struct{ Command string }
							_ = ssh.Unmarshal(req.Payload, &execPayload)
							gotCmd.Store(execPayload.Command)
							if req.WantReply {
								_ = req.Reply(true, nil)
							}
							// Write stderr noise to prove discarded stderr does not stall.
							_, _ = io.WriteString(ch.Stderr(), "diagnostic stderr line\n")
							serveFakeSignalUpstream(ch, handler)
							return
						}
					}()
				}
			}(c)
		}
	}()

	return ln.Addr().String(), clientSigner, gotUser, gotCmd, connClosed
}

// TestStartSignalUpstreamInProcessSSH verifies startSignalUpstream dials the
// relay in-process via DialRelaySSH with keepalive, starts the `signal` exec
// session, exchanges SignalReq/SignalResp frames cleanly while discarding
// stderr, and closes both session and *ssh.Client on Close.
func TestStartSignalUpstreamInProcessSSH(t *testing.T) {
	t.Parallel()

	addr, clientSigner, gotUser, gotCmd, connClosed := startInProcessSignalSSHServer(t, func(req proto.SignalReq, write func(proto.SignalResp)) {
		payload, _ := json.Marshal(map[string]string{"target": req.Target})
		write(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
	})

	dataDir := t.TempDir()
	var gotOpts sshresolve.RelayDialOptions
	up, err := startSignalUpstream(context.Background(), SignalProxyConfig{
		Relay:         addr,
		disableSSH443: true,
		dialRelay: func(ctx context.Context, opts sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			gotOpts = opts
			opts.DataDir = dataDir
			opts.Signers = []ssh.Signer{clientSigner}
			opts.RunSSHG = func(context.Context, []string, string) ([]byte, error) { return nil, exec.ErrNotFound }
			opts.UserHome = func() (string, error) { return dataDir, nil }
			return sshresolve.DialRelaySSH(ctx, opts)
		},
	})
	if err != nil {
		t.Fatalf("startSignalUpstream: %v", err)
	}

	if gotOpts.ConfigHost != sshresolve.DefaultTargetProbeHost {
		t.Errorf("ConfigHost = %q, want %q", gotOpts.ConfigHost, sshresolve.DefaultTargetProbeHost)
	}
	if gotOpts.KeepAliveInterval != 15*time.Second || gotOpts.KeepAliveMaxMisses != 3 {
		t.Errorf("keepalive = (%v, %d), want (15s, 3)", gotOpts.KeepAliveInterval, gotOpts.KeepAliveMaxMisses)
	}
	if gotOpts.Mode != "off" {
		t.Errorf("Mode = %q, want off when disableSSH443=true", gotOpts.Mode)
	}

	if err := proto.WriteSignalReq(up, proto.SignalReq{ID: 7, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
		_ = up.Close()
		t.Fatalf("WriteSignalReq: %v", err)
	}
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(bufio.NewReader(up), &resp); err != nil {
		_ = up.Close()
		t.Fatalf("ReadSignalResp: %v", err)
	}
	if !resp.OK || resp.ID != 7 || !strings.Contains(string(resp.Payload), "gpu") {
		_ = up.Close()
		t.Fatalf("resp = %+v, want OK id=7 target=gpu", resp)
	}
	if u, _ := gotUser.Load().(string); u != "tunn" {
		t.Errorf("SSH user = %q, want tunn", u)
	}
	if cmd, _ := gotCmd.Load().(string); cmd != "signal" {
		t.Errorf("SSH exec command = %q, want signal", cmd)
	}

	if err := up.Close(); err != nil {
		t.Fatalf("up.Close: %v", err)
	}
	select {
	case <-connClosed:
	case <-time.After(3 * time.Second):
		t.Fatal("SSH server connection did not close after up.Close()")
	}
}

// TestSSHSignalUpstreamConcurrentWriteAndClose is a regression test for the
// x/crypto/ssh channel.sentEOF data race when signalMux closes
// sshSignalUpstream concurrently with writeUpstream writing to stdin.
func TestSSHSignalUpstreamConcurrentWriteAndClose(t *testing.T) {
	t.Parallel()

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

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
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
							if req.Type == "exec" {
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								_, _ = io.Copy(io.Discard, ch)
								return
							}
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}()
				}
			}(c)
		}
	}()

	addr := ln.Addr().String()
	payload := bytes.Repeat([]byte("a"), 1024)
	for i := 0; i < 16; i++ {
		up, err := startSignalUpstream(context.Background(), SignalProxyConfig{
			Relay:         addr,
			disableSSH443: true,
			dialRelay: func(ctx context.Context, _ sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
				cl, err := ssh.Dial("tcp", addr, &ssh.ClientConfig{
					User:            "tunn",
					Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
					HostKeyCallback: ssh.InsecureIgnoreHostKey(),
				})
				return cl, false, err
			},
		})
		if err != nil {
			t.Fatalf("iter %d: startSignalUpstream: %v", i, err)
		}

		started := make(chan struct{})
		writeDone := make(chan error, 1)
		go func() {
			var once sync.Once
			for {
				_, werr := up.Write(payload)
				once.Do(func() { close(started) })
				if werr != nil {
					writeDone <- werr
					return
				}
			}
		}()

		<-started
		_ = up.Close()

		select {
		case werr := <-writeDone:
			if werr == nil {
				t.Fatalf("iter %d: writer exited with nil error after Close", i)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("iter %d: writer did not unblock after up.Close()", i)
		}
	}
}

type signalBlackholeConn struct {
	net.Conn
	armed        atomic.Bool
	writeBlocked chan struct{}
	blockedOnce  sync.Once
	closed       chan struct{}
	closeOnce    sync.Once
}

func newSignalBlackholeConn(c net.Conn) *signalBlackholeConn {
	return &signalBlackholeConn{
		Conn:         c,
		writeBlocked: make(chan struct{}),
		closed:       make(chan struct{}),
	}
}

func (c *signalBlackholeConn) Write(p []byte) (int, error) {
	if c.armed.Load() {
		c.blockedOnce.Do(func() { close(c.writeBlocked) })
		<-c.closed
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

func (c *signalBlackholeConn) Close() error {
	c.closeOnce.Do(func() { close(c.closed) })
	return c.Conn.Close()
}

// TestSSHSignalUpstreamCloseUnblocksBlackholedWrite verifies that
// sshSignalUpstream.Close closes *ssh.Client before *ssh.Session so a
// concurrent write blocked on a blackholed socket (holding x/crypto/ssh's
// handshakeTransport.mu) cannot deadlock teardown.
func TestSSHSignalUpstreamCloseUnblocksBlackholedWrite(t *testing.T) {
	t.Parallel()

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

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("unauthorized")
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
							if req.Type == "exec" {
								if req.WantReply {
									_ = req.Reply(true, nil)
								}
								_, _ = io.Copy(io.Discard, ch)
								return
							}
							if req.WantReply {
								_ = req.Reply(false, nil)
							}
						}
					}()
				}
			}(c)
		}
	}()

	addr := ln.Addr().String()
	var bconn *signalBlackholeConn
	up, err := startSignalUpstream(context.Background(), SignalProxyConfig{
		Relay:         addr,
		disableSSH443: true,
		dialRelay: func(_ context.Context, _ sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			raw, err := net.Dial("tcp", addr)
			if err != nil {
				return nil, false, err
			}
			bconn = newSignalBlackholeConn(raw)
			sc, chans, reqs, err := ssh.NewClientConn(bconn, addr, &ssh.ClientConfig{
				User:            "tunn",
				Auth:            []ssh.AuthMethod{ssh.PublicKeys(clientSigner)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			})
			if err != nil {
				_ = bconn.Close()
				return nil, false, err
			}
			return ssh.NewClient(sc, chans, reqs), false, nil
		},
	})
	if err != nil {
		t.Fatalf("startSignalUpstream: %v", err)
	}

	bconn.armed.Store(true)
	writeDone := make(chan error, 1)
	go func() {
		_, werr := up.Write(bytes.Repeat([]byte("s"), 1024))
		writeDone <- werr
	}()

	select {
	case <-bconn.writeBlocked:
	case <-time.After(5 * time.Second):
		_ = bconn.Close()
		t.Fatal("writer did not block on blackholed TCP conn")
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- up.Close() }()

	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		_ = bconn.Close()
		t.Fatal("sshSignalUpstream.Close() deadlocked while writer held handshakeTransport.mu")
	}

	select {
	case werr := <-writeDone:
		if werr == nil {
			t.Fatal("blocked writer returned nil error after up.Close()")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("blocked writer did not unblock after up.Close()")
	}
}

// TestRunSignalProxyPersistentUplinkLazyReuseAndTeardown verifies lazy uplink
// opening, single-stream reuse across requests (zero SSH spawns), and clean
// teardown in RunSignalProxyPersistent.
func TestRunSignalProxyPersistentUplinkLazyReuseAndTeardown(t *testing.T) {
	t.Parallel()
	var openCalls, fallbackCalls atomic.Int32
	var remoteClosed atomic.Bool
	sock, cancel, done := launchSignalProxy(t, true, SignalProxyConfig{
		Relay:       "127.0.0.1:9",
		runtimeDir:  shortTempDir(t, "sigup"),
		UplinkReady: func() bool { return true }, AllowSSHFallback: false,
		openUpstream: func(ctx context.Context) (signalUpstream, error) {
			fallbackCalls.Add(1)
			return blockingSignalUpstream(t)(ctx)
		},
		OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
			openCalls.Add(1)
			local, remote := net.Pipe()
			go func() {
				defer func() { _ = remote.Close(); remoteClosed.Store(true) }()
				serveFakeSignalUpstream(remote, func(req proto.SignalReq, write func(proto.SignalResp)) {
					payload, _ := json.Marshal(map[string]string{"echo": req.Target})
					write(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
				})
			}()
			return local, nil
		},
	})

	if n := openCalls.Load(); n != 0 {
		t.Fatalf("OpenUplink called %d times before first request, want 0 (must be lazy)", n)
	}
	for _, target := range []string{"node-a", "node-b"} {
		resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: target})
		if err != nil || !resp.OK || !strings.Contains(string(resp.Payload), target) {
			t.Fatalf("signalRoundTrip(%s) = (%+v, %v), want OK with %q", target, resp, err, target)
		}
	}
	if openCalls.Load() != 1 || fallbackCalls.Load() != 0 {
		t.Fatalf("openCalls=%d fallbackCalls=%d, want 1/0", openCalls.Load(), fallbackCalls.Load())
	}

	cancel()
	if err := waitSignalErr(t, done, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSignalProxyPersistent returned %v, want context.Canceled", err)
	}
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket %s still exists after teardown (err=%v)", sock, err)
	}
	eventually(t, 2*time.Second, "uplink stream closed on teardown", remoteClosed.Load)
}

// TestRunSignalProxyPersistentUplinkFallbackToSSH verifies OpenUplink failure
// (and !UplinkReady) lazily falls back to startSignalUpstream when
// AllowSSHFallback is true.
func TestRunSignalProxyPersistentUplinkFallbackToSSH(t *testing.T) {
	t.Parallel()

	t.Run("open_uplink_error", func(t *testing.T) {
		t.Parallel()
		var openCalls, fallbackCalls atomic.Int32
		sock, cancel, done := launchSignalProxy(t, true, SignalProxyConfig{
			Relay:       "127.0.0.1:9",
			runtimeDir:  shortTempDir(t, "sigfb"),
			UplinkReady: func() bool { return true }, AllowSSHFallback: true,
			openUpstream: func(context.Context) (signalUpstream, error) {
				fallbackCalls.Add(1)
				return openFakeResolveUplink(t, "gpu-fb", nil), nil
			},
			OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
				openCalls.Add(1)
				return nil, errors.New("uplink dropped")
			},
		})

		resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp.OK || !strings.Contains(string(resp.Payload), "gpu-fb") {
			t.Fatalf("fallback request = (%+v, %v), want OK gpu-fb", resp, err)
		}
		if openCalls.Load() < 1 || fallbackCalls.Load() < 1 {
			t.Fatalf("openCalls=%d fallbackCalls=%d, want >= 1 each", openCalls.Load(), fallbackCalls.Load())
		}
		cancel()
		_ = waitSignalErr(t, done, signalSubprocessBudget)
	})

	t.Run("uplink_not_ready", func(t *testing.T) {
		t.Parallel()
		var openCalls, fallbackCalls atomic.Int32
		sock, cancel, done := launchSignalProxy(t, true, SignalProxyConfig{
			Relay:       "127.0.0.1:9",
			runtimeDir:  shortTempDir(t, "sigfbnr"),
			UplinkReady: func() bool { return false }, AllowSSHFallback: true,
			openUpstream: func(context.Context) (signalUpstream, error) {
				fallbackCalls.Add(1)
				return openFakeResolveUplink(t, "gpu-fbnr", nil), nil
			},
			OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
				openCalls.Add(1)
				return nil, errors.New("unexpected open when not ready")
			},
		})

		resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp.OK || !strings.Contains(string(resp.Payload), "gpu-fbnr") {
			t.Fatalf("fallback request = (%+v, %v), want OK gpu-fbnr", resp, err)
		}
		if fallbackCalls.Load() < 1 || openCalls.Load() != 0 {
			t.Fatalf("fallbackCalls=%d openCalls=%d, want >=1 / 0", fallbackCalls.Load(), openCalls.Load())
		}
		cancel()
		_ = waitSignalErr(t, done, signalSubprocessBudget)
	})
}

// TestRunSignalProxyPersistentRequiresOpenUplink verifies RunSignalProxyPersistent
// fails fast without binding the socket when OpenUplink is nil.
func TestRunSignalProxyPersistentRequiresOpenUplink(t *testing.T) {
	t.Parallel()
	cfg := SignalProxyConfig{
		Relay: "127.0.0.1:9", runtimeDir: shortTempDir(t, "signil"), disableSSH443: true,
	}
	if err := RunSignalProxyPersistent(context.Background(), cfg); err == nil {
		t.Fatal("RunSignalProxyPersistent with nil OpenUplink succeeded, want error")
	}
	if _, err := os.Stat(cfg.socketPath()); !os.IsNotExist(err) {
		t.Fatalf("socket %s should not be bound (stat err=%v)", cfg.socketPath(), err)
	}
}

// TestRunSignalProxyPersistentNoUpstreamWaitsBeforeBindAndFailsClosed verifies
// that when UplinkReady is false and AllowSSHFallback is false, the persistent
// proxy does not bind the socket until UplinkReady becomes true, and once bound
// fails closed (SignalUnavailable, zero SSH spawns) if UplinkReady drops back
// to false.
func TestRunSignalProxyPersistentNoUpstreamWaitsBeforeBindAndFailsClosed(t *testing.T) {
	t.Parallel()
	var fallbackCalls atomic.Int32
	var ready atomic.Bool
	var firstClosed atomic.Bool
	wake := make(chan struct{}, 1)
	cfg := SignalProxyConfig{
		Relay:            "127.0.0.1:9",
		runtimeDir:       shortTempDir(t, "signo"),
		reconnectDelay:   10 * time.Second,
		Wake:             wake,
		UplinkReady:      ready.Load,
		AllowSSHFallback: false,
		openUpstream: func(ctx context.Context) (signalUpstream, error) {
			fallbackCalls.Add(1)
			return blockingSignalUpstream(t)(ctx)
		},
		OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
			return openFakeResolveUplink(t, "gpu-ready", &firstClosed), nil
		},
	}
	sock := cfg.socketPath()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		done <- RunSignalProxyPersistent(ctx, cfg)
	}()
	t.Cleanup(func() { cancel(); <-exited })

	// While !UplinkReady and !AllowSSHFallback, socket must stay unbound.
	time.Sleep(50 * time.Millisecond)
	if _, err := os.Stat(sock); !os.IsNotExist(err) {
		t.Fatalf("socket %s should not be bound while UplinkReady=false (stat err=%v)", sock, err)
	}

	// Flipping UplinkReady=true and waking binds the socket and serves requests.
	ready.Store(true)
	wake <- struct{}{}
	if err := waitForSignal(ctx, sock); err != nil {
		t.Fatalf("proxy never bound after UplinkReady became true: %v", err)
	}
	resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
	if err != nil || !resp.OK || !strings.Contains(string(resp.Payload), "gpu-ready") {
		t.Fatalf("request while ready = (%+v, %v), want OK gpu-ready", resp, err)
	}

	// Retire active upstream and flip UplinkReady=false: next request must fail
	// with SignalUnavailable (ErrSignalNoUpstream internally) and spawn zero SSH.
	ready.Store(false)
	cfg.client().retire(cfg.Relay, time.Now().Add(time.Second))
	eventually(t, 2*time.Second, "uplink closed on retire", firstClosed.Load)

	resp2, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"})
	if err == nil || err.Error() != proto.SignalUnavailable {
		t.Fatalf("request with !UplinkReady && !AllowSSHFallback = (%+v, %v), want error %q", resp2, err, proto.SignalUnavailable)
	}
	if got := fallbackCalls.Load(); got != 0 {
		t.Fatalf("SSH fallback called %d times with AllowSSHFallback=false, want 0", got)
	}

	cancel()
	if err := waitSignalErr(t, done, 5*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunSignalProxyPersistent returned %v, want context.Canceled", err)
	}
}

// TestRunSignalProxyPersistentKeepsSocketBoundAndWakesOnBackoff verifies the
// persistent proxy keeps the same socket identity across reconnects, uses short
// exponential backoff, and wakes immediately on Wake.
func TestRunSignalProxyPersistentKeepsSocketBoundAndWakesOnBackoff(t *testing.T) {
	t.Parallel()
	var opens atomic.Int32
	sock, cancel, done := launchSignalProxy(t, true, SignalProxyConfig{
		Relay:            "127.0.0.1:9",
		runtimeDir:       shortTempDir(t, "sigkeep"),
		disableSSH443:    true,
		Wake:             make(chan struct{}, 1),
		UplinkReady:      func() bool { return true },
		AllowSSHFallback: false,
		OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
			if opens.Add(1) < 3 {
				return nil, errors.New("transient uplink error")
			}
			return openFakeResolveUplink(t, "gpu-3", nil), nil
		},
	})
	origID, err := statSocketIdentity(sock)
	if err != nil {
		t.Fatalf("statSocketIdentity: %v", err)
	}

	start := time.Now()
	eventually(t, 4*time.Second, "3 upstream starts under short exponential backoff", func() bool {
		resp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		return err == nil && resp.OK && strings.Contains(string(resp.Payload), "gpu-3") && opens.Load() >= 3
	})
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("3 starts took %v, want short exponential backoff", d)
	}
	curID, err := statSocketIdentity(sock)
	if err != nil || !origID.same(curID) || !signalDialable(sock) {
		t.Fatalf("socket changed or undialable across reconnects: err=%v orig=%s cur=%s", err, origID, curID)
	}
	cancel()
	<-done

	var opens2 atomic.Int32
	wakeCh2 := make(chan struct{}, 1)
	sock2, cancel2, done2 := launchSignalProxy(t, true, SignalProxyConfig{
		Relay:            "127.0.0.1:9",
		runtimeDir:       shortTempDir(t, "sigwake"),
		disableSSH443:    true,
		reconnectDelay:   10 * time.Second,
		Wake:             wakeCh2,
		UplinkReady:      func() bool { return true },
		AllowSSHFallback: false,
		OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
			if opens2.Add(1) == 1 {
				return nil, errors.New("initial uplink failure")
			}
			return openFakeResolveUplink(t, "gpu-woke", nil), nil
		},
	})
	if resp, err := signalRoundTrip(context.Background(), sock2, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); err == nil && resp.OK {
		t.Fatalf("first request unexpectedly succeeded: %+v", resp)
	}
	if got := opens2.Load(); got != 1 {
		t.Fatalf("opens2 after first attempt = %d, want 1", got)
	}
	// Synchronously verify backoff is active before sending Wake (no raw sleep).
	if resp, err := signalRoundTrip(context.Background(), sock2, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"}); err == nil && resp.OK {
		t.Fatalf("request during backoff unexpectedly succeeded: %+v", resp)
	}
	if got := opens2.Load(); got != 1 {
		t.Fatalf("opens2 during backoff = %d, want 1", got)
	}
	wakeStart := time.Now()
	wakeCh2 <- struct{}{}
	eventually(t, 2*time.Second, "Wake breaks backoff sleep", func() bool {
		resp, err := signalRoundTrip(context.Background(), sock2, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"})
		return err == nil && resp.OK && strings.Contains(string(resp.Payload), "gpu-woke") && opens2.Load() >= 2
	})
	if d := time.Since(wakeStart); d > 2*time.Second {
		t.Fatalf("Wake rebuild took %v, want immediate (< 2s)", d)
	}
	cancel2()
	<-done2
}

// TestRunSignalProxyPersistentLockSafeTakeoverRetiresStandalone verifies the
// persistent proxy respects cfg.lockPath() and retires an existing standalone
// proxy cleanly on takeover.
func TestRunSignalProxyPersistentLockSafeTakeoverRetiresStandalone(t *testing.T) {
	t.Parallel()
	rtDir := shortTempDir(t, "sigtake")
	const relay = "127.0.0.1:9"
	standaloneCfg := SignalProxyConfig{Relay: relay, runtimeDir: rtDir, openUpstream: blockingSignalUpstream(t)}
	sock, _, standaloneDone := launchSignalProxy(t, false, standaloneCfg)

	oldID, err := statSocketIdentity(sock)
	if err != nil {
		t.Fatalf("stat standalone sock: %v", err)
	}
	guard, err := flock.TryLock(standaloneCfg.lockPath(), 0o644)
	if err != nil {
		t.Fatalf("TryLock: %v", err)
	}

	persistCtx, persistCancel := context.WithCancel(context.Background())
	defer persistCancel()
	persistDone := make(chan error, 1)
	go func() {
		persistDone <- RunSignalProxyPersistent(persistCtx, SignalProxyConfig{
			Relay:            relay,
			runtimeDir:       rtDir,
			UplinkReady:      func() bool { return true },
			AllowSSHFallback: false,
			OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
				return openFakeResolveUplink(t, "gpu-takeover", nil), nil
			},
		})
	}()

	time.Sleep(60 * time.Millisecond)
	select {
	case err := <-standaloneDone:
		_ = guard.Release()
		t.Fatalf("standalone proxy exited while lock was held: %v", err)
	default:
	}
	_ = guard.Release()

	if err := waitSignalErr(t, standaloneDone, signalSubprocessBudget); !errors.Is(err, ErrSignalRetired) {
		t.Fatalf("standalone proxy exited with %v, want ErrSignalRetired", err)
	}
	eventually(t, signalSubprocessBudget, "persistent proxy bound fresh socket", func() bool {
		curID, err := statSocketIdentity(sock)
		return err == nil && !oldID.same(curID) && signalDialable(sock)
	})
	persistCancel()
	_ = waitSignalErr(t, persistDone, signalSubprocessBudget)
}

// TestBindSignalListenerReplacementPreventsInodeReuseCleanupRace verifies that
// replacing a closed socket yields a strictly distinct socketIdentity so a
// delayed cleanup from the retiring proxy cannot unlink the replacement socket.
func TestBindSignalListenerReplacementPreventsInodeReuseCleanupRace(t *testing.T) {
	t.Parallel()
	cfg := SignalProxyConfig{Relay: "127.0.0.1:9", SSH: []string{"ssh"}, runtimeDir: shortTempDir(t, "sigino"), disableSSH443: true}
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
		_ = oldLn.Close()

		newLn, newCleanup, err := bindSignalListener(context.Background(), cfg, true)
		if err != nil {
			oldCleanup()
			t.Fatalf("iter %d: replacement bind: %v", i, err)
		}
		newID, err := statSocketIdentity(cfg.Sock)
		if err != nil || oldID.same(newID) {
			newCleanup()
			oldCleanup()
			t.Fatalf("iter %d: replacement identity err=%v old=%s new=%s", i, err, oldID, newID)
		}

		oldCleanup()

		curID, err := statSocketIdentity(cfg.Sock)
		if err != nil || !newID.same(curID) || !signalDialable(cfg.Sock) {
			newCleanup()
			t.Fatalf("iter %d: replacement socket damaged after old cleanup: err=%v new=%s cur=%s dialable=%v", i, err, newID, curID, signalDialable(cfg.Sock))
		}
		_ = newLn.Close()
		newCleanup()
	}
}

// TestCLISignalPingBlackholeAndColdWake verifies SignalOpPing liveness probing:
// a blackholed upstream is retired and retried promptly, while a healthy slow
// cold-wake survives via ping replies.
func TestCLISignalPingBlackholeAndColdWake(t *testing.T) {
	t.Parallel()

	t.Run("blackholed_active_stream_detected_and_retried", func(t *testing.T) {
		t.Parallel()
		const relay = "tunn.sh"
		var proxyNum atomic.Int32
		opts := &signalMuxOptions{pingThreshold: 250 * time.Millisecond, idlePingThreshold: 500 * time.Millisecond, pingTimeout: 250 * time.Millisecond}
		startProxy := func(sock string, blackhole bool) {
			upRemote, _, _ := startMuxOnSock(t, sock, time.Minute, nil, opts)
			go serveFakeSignalUpstream(upRemote, func(req proto.SignalReq, write func(proto.SignalResp)) {
				if blackhole {
					return
				}
				switch req.Op {
				case proto.SignalOpPing:
					write(proto.SignalResp{ID: req.ID, OK: true})
				case proto.SignalOpResolve:
					b, _ := json.Marshal(proto.ResolveInfo{Name: "gpu-fresh", Candidates: []link.Candidate{}})
					write(proto.SignalResp{ID: req.ID, OK: true, Payload: b})
				}
			})
		}

		sc := newTestSignalClient(t, shortTempDir(t, "sigbh"), func(_ string, sock string) error {
			startProxy(sock, proxyNum.Add(1) == 1)
			return nil
		})
		sc.pingThreshold, sc.pingTimeout = 350*time.Millisecond, 350*time.Millisecond
		proxyNum.Add(1)
		startProxy(sc.socketPath(relay), true)

		start := time.Now()
		resp, err := sc.request(t.Context(), relay, proto.SignalOpResolve, "gpu", nil)
		elapsed := time.Since(start)
		if err != nil || !resp.OK || !strings.Contains(string(resp.Payload), "gpu-fresh") {
			t.Fatalf("request after blackhole = (%+v, %v), want gpu-fresh", resp, err)
		}
		if elapsed > 6*time.Second || proxyNum.Load() != 2 {
			t.Fatalf("recovery elapsed=%v proxyNum=%d, want <6s and 2", elapsed, proxyNum.Load())
		}
	})

	t.Run("healthy_cold_wake_survives_via_ping", func(t *testing.T) {
		t.Parallel()
		const relay = "tunn.sh"
		sc := newTestSignalClient(t, shortTempDir(t, "sigwakeok"), func(string, string) error {
			return errors.New("unexpected respawn")
		})
		sc.pingThreshold, sc.pingTimeout = 200*time.Millisecond, 2*time.Second
		upRemote, _, _ := startMuxOnSock(t, sc.socketPath(relay), time.Minute, nil, &signalMuxOptions{
			pingThreshold: 150 * time.Millisecond, idlePingThreshold: 300 * time.Millisecond, pingTimeout: 2 * time.Second,
		})

		var pings atomic.Int32
		pingReplied := make(chan struct{})
		var pingOnce sync.Once
		go serveFakeSignalUpstream(upRemote, func(req proto.SignalReq, write func(proto.SignalResp)) {
			switch req.Op {
			case proto.SignalOpPing:
				pings.Add(1)
				write(proto.SignalResp{ID: req.ID, OK: true})
				pingOnce.Do(func() { close(pingReplied) })
			case proto.SignalOpResolve:
				go func(id uint64) {
					select {
					case <-pingReplied:
					case <-t.Context().Done():
						return
					}
					b, _ := json.Marshal(proto.ResolveInfo{Name: "cold-gpu", Candidates: []link.Candidate{}})
					write(proto.SignalResp{ID: id, OK: true, Payload: b})
				}(req.ID)
			}
		})

		resp, err := sc.request(t.Context(), relay, proto.SignalOpResolve, "cold-gpu", nil)
		if err != nil || !resp.OK || !strings.Contains(string(resp.Payload), "cold-gpu") || pings.Load() < 1 {
			t.Fatalf("cold-wake Resolve = (%+v, %v) pings=%d, want OK cold-gpu pings>=1", resp, err, pings.Load())
		}
	})
}

type blockingCloseUpstream struct {
	net.Conn
	closeEntered chan struct{}
	releaseClose <-chan struct{}
	once         sync.Once
}

func (u *blockingCloseUpstream) Close() error {
	u.once.Do(func() { close(u.closeEntered) })
	<-u.releaseClose
	return u.Conn.Close()
}

// TestSignalMuxStopClosesListenerBeforeNotifyingClients verifies that
// signalMux.stop closes its listener before waking ping waiters or closing the
// upstream, so a client retrying after a blackhole/stall cannot dial the dying
// listener and fail with ECONNRESET instead of spawning a fresh proxy.
func TestSignalMuxStopClosesListenerBeforeNotifyingClients(t *testing.T) {
	t.Parallel()
	const relay = "tunn.sh"
	var spawns atomic.Int32
	sc := newTestSignalClient(t, shortTempDir(t, "sigstop"), func(_ string, sock string) error {
		spawns.Add(1)
		upRemote, _, _ := startMuxOnSock(t, sock, time.Minute, nil, &signalMuxOptions{
			pingThreshold: 250 * time.Millisecond, pingTimeout: 250 * time.Millisecond,
		})
		go serveFakeSignalUpstream(upRemote, func(req proto.SignalReq, write func(proto.SignalResp)) {
			switch req.Op {
			case proto.SignalOpPing:
				write(proto.SignalResp{ID: req.ID, OK: true})
			case proto.SignalOpResolve:
				b, _ := json.Marshal(proto.ResolveInfo{Name: "gpu-fresh", Candidates: []link.Candidate{}})
				write(proto.SignalResp{ID: req.ID, OK: true, Payload: b})
			}
		})
		return nil
	})
	sc.pingThreshold, sc.pingTimeout = 40*time.Millisecond, 200*time.Millisecond

	ln, err := net.Listen("unix", sc.socketPath(relay))
	if err != nil {
		t.Fatal(err)
	}
	upLocal, upRemote := net.Pipe()
	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	up := &blockingCloseUpstream{Conn: upLocal, closeEntered: closeEntered, releaseClose: releaseClose}
	startMuxOnListener(t, ln, up, upRemote, time.Minute, nil, &signalMuxOptions{
		pingThreshold: 20 * time.Millisecond, idlePingThreshold: 500 * time.Millisecond, pingTimeout: 80 * time.Millisecond,
	})
	// Register releaseClose after startMuxOnListener so LIFO cleanup unblocks
	// up.Close before startMuxOnListener waits for serveSignalMuxWithOpts to exit.
	t.Cleanup(func() { close(releaseClose) })
	go serveFakeSignalUpstream(upRemote, func(proto.SignalReq, func(proto.SignalResp)) {
		// Blackhole all requests and pings on proxy 1.
	})

	resp, err := sc.request(t.Context(), relay, proto.SignalOpResolve, "gpu", nil)
	if err != nil || !resp.OK || !strings.Contains(string(resp.Payload), "gpu-fresh") {
		t.Fatalf("request after blackhole with slow upstream close = (%+v, %v), want gpu-fresh", resp, err)
	}
	if got := spawns.Load(); got != 1 {
		t.Fatalf("spawns = %d, want 1", got)
	}
	select {
	case <-closeEntered:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy 1 did not enter upstream Close")
	}
}

// TestCLISignalCancelForwardsUpstream verifies cancelling a client RPC sends
// SignalOpCancel with the remapped upstream ID.
func TestCLISignalCancelForwardsUpstream(t *testing.T) {
	t.Parallel()
	const relay = "tunn.sh"
	sc := newTestSignalClient(t, shortTempDir(t, "sigcan"), func(string, string) error {
		return errors.New("unexpected spawn")
	})
	sc.pingThreshold = -1
	upRemote, _, _ := startMuxOnSock(t, sc.socketPath(relay), time.Minute, nil, &signalMuxOptions{pingThreshold: -1})

	reqSeen, cancelSeen := make(chan uint64, 1), make(chan uint64, 1)
	go serveFakeSignalUpstream(upRemote, func(req proto.SignalReq, _ func(proto.SignalResp)) {
		switch req.Op {
		case proto.SignalOpPunch:
			reqSeen <- req.ID
		case proto.SignalOpCancel:
			cancelSeen <- req.ID
		}
	})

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
	if err := waitSignalErr(t, reqDone, 2*time.Second); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request err = %v, want context.Canceled", err)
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

// TestSignalProxyRetiresOnErrCodeDenied proves that a warm `_signal` proxy
// (standalone, persistent lazy-uplink, or legacy proxy retired by
// signalClient) does not stay permanently poisoned after receiving
// ErrCodeDenied: it delivers the denial to the caller without looping inside a
// single request, retires its poisoned upstream/proxy, and lets the next
// request reconnect cleanly.
func TestSignalProxyRetiresOnErrCodeDenied(t *testing.T) {
	t.Parallel()

	t.Run("standalone_retires_and_respawns", func(t *testing.T) {
		t.Parallel()
		const relay = "127.0.0.1:9"
		rtDir := shortTempDir(t, "sigdeny")
		var runs atomic.Int32
		openDeniedThenOK := func(context.Context) (signalUpstream, error) {
			n := runs.Add(1)
			local, remote := net.Pipe()
			t.Cleanup(func() { _ = remote.Close(); _ = local.Close() })
			go func() {
				defer remote.Close()
				serveFakeSignalUpstream(remote, func(req proto.SignalReq, write func(proto.SignalResp)) {
					if n == 1 {
						write(proto.SignalResp{ID: req.ID, OK: false, Code: link.ErrCodeDenied, Error: "permission denied"})
						return
					}
					payload, _ := json.Marshal(proto.ResolveInfo{Name: "gpu-run-2", Candidates: []link.Candidate{}})
					write(proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
				})
			}()
			return local, nil
		}

		_, _, proxy1Done := launchSignalProxy(t, false, SignalProxyConfig{
			Relay: relay, runtimeDir: rtDir, openUpstream: openDeniedThenOK,
		})

		var spawns atomic.Int32
		var proxy2Done <-chan error
		var mu sync.Mutex
		sc := signalClient{
			runtimeDir: rtDir,
			spawnFn: func(_ string, sock string) error {
				spawns.Add(1)
				ctx, cancel := context.WithCancel(context.Background())
				done := make(chan error, 1)
				exited := make(chan struct{})
				go func() {
					defer close(exited)
					done <- RunSignalProxy(ctx, SignalProxyConfig{
						Relay: relay, Sock: sock, runtimeDir: rtDir, openUpstream: openDeniedThenOK,
					})
				}()
				t.Cleanup(func() { cancel(); <-exited })
				mu.Lock()
				proxy2Done = done
				mu.Unlock()
				return nil
			},
		}

		// 1. First request hits warm proxy-1, receives ErrCodeDenied, and fails
		// fast without spawning a replacement inside the same call.
		resp1, err := sc.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
		if err != nil {
			t.Fatalf("first request err = %v", err)
		}
		if resp1.OK || resp1.Code != link.ErrCodeDenied {
			t.Fatalf("first request = %+v, want ErrCodeDenied", resp1)
		}
		if got := spawns.Load(); got != 0 {
			t.Fatalf("spawns during denied warm request = %d, want 0", got)
		}
		if err := waitSignalErr(t, proxy1Done, signalSubprocessBudget); !errors.Is(err, ErrSignalDenied) {
			t.Fatalf("proxy-1 exited with %v, want ErrSignalDenied", err)
		}

		// 2. Subsequent request spawns a fresh proxy (invocation 2) and succeeds.
		resp2, err := sc.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
		if err != nil || !resp2.OK || !strings.Contains(string(resp2.Payload), "gpu-run-2") {
			t.Fatalf("second request = (%+v, %v), want OK gpu-run-2", resp2, err)
		}
		if got := spawns.Load(); got != 1 {
			t.Fatalf("spawns after recovery = %d, want 1", got)
		}
		mu.Lock()
		d2 := proxy2Done
		mu.Unlock()
		select {
		case err := <-d2:
			t.Fatalf("healthy proxy-2 exited unexpectedly: %v", err)
		default:
		}
	})

	t.Run("persistent_lazy_uplink_drops_and_reopens", func(t *testing.T) {
		t.Parallel()
		const relay = "tunn.sh"
		rtDir := shortTempDir(t, "sigldeny")

		var opens atomic.Int32
		var firstClosed atomic.Bool
		launchSignalProxy(t, true, SignalProxyConfig{
			Relay:      relay,
			runtimeDir: rtDir,
			OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
				n := opens.Add(1)
				local, remote := net.Pipe()
				t.Cleanup(func() { _ = remote.Close() })
				go func() {
					serveFakeSignalUpstream(remote, func(r proto.SignalReq, write func(proto.SignalResp)) {
						if n == 1 {
							write(proto.SignalResp{ID: r.ID, Error: link.ErrDenied, Code: link.ErrCodeDenied})
							return
						}
						payload, _ := json.Marshal(proto.ResolveInfo{Name: "gpu-fresh", Candidates: []link.Candidate{}})
						write(proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
					})
					if n == 1 {
						firstClosed.Store(true)
					}
				}()
				return local, nil
			},
		})

		sc := signalClient{
			runtimeDir: rtDir,
			sshCmd:     signalSSHCmd(),
			spawnFn:    func(string, string) error { return errors.New("unexpected spawn") },
		}
		resp1, err := sc.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
		if err != nil || resp1.OK || resp1.Code != link.ErrCodeDenied {
			t.Fatalf("first request = (%+v, %v), want ErrCodeDenied", resp1, err)
		}
		eventually(t, 2*time.Second, "first uplink closed", firstClosed.Load)
		if got := opens.Load(); got != 1 {
			t.Fatalf("uplink opens after denied = %d, want 1 (lazy must not reopen while idle)", got)
		}

		resp2, err := sc.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
		if err != nil || !resp2.OK || !strings.Contains(string(resp2.Payload), "gpu-fresh") {
			t.Fatalf("second request = (%+v, %v), want OK gpu-fresh", resp2, err)
		}
		if got := opens.Load(); got != 2 {
			t.Fatalf("uplink opens after recovery = %d, want 2", got)
		}
	})

	t.Run("client_retires_legacy_warm_proxy_on_denied", func(t *testing.T) {
		t.Parallel()
		const relay = "tunn.sh"
		rtDir := shortTempDir(t, "sigleg")
		var spawns atomic.Int32
		sc := newTestSignalClient(t, rtDir, func(_ string, sock string) error {
			spawns.Add(1)
			ln, err := net.Listen("unix", sock)
			if err != nil {
				return err
			}
			upLocal, upRemote := net.Pipe()
			t.Cleanup(func() { _ = upRemote.Close(); _ = ln.Close() })
			go serveSignalMuxWithOpts(context.Background(), ln, upLocal, time.Minute, nil, signalMuxOptions{})
			go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
				payload, _ := json.Marshal(proto.ResolveInfo{Name: "gpu-recovered", Candidates: []link.Candidate{}})
				write(proto.SignalResp{ID: r.ID, OK: true, Payload: payload})
			})
			return nil
		})

		// Simulate an older proxy that does NOT self-retire on ErrCodeDenied,
		// only tearing down when it receives signalOpRetire.
		sock := sc.socketPath(relay)
		ln, err := net.Listen("unix", sock)
		if err != nil {
			t.Fatalf("listen legacy sock: %v", err)
		}
		// Ensure socket mtime strictly predates the request's `before := time.Now()`.
		// os.Chtimes succeeds immediately on Unix, but fails on Windows AF_UNIX
		// reparse points; always verify via os.Stat and wait past fi.ModTime() if
		// needed (matching TestSignalClientRetireNonStaleReturnsPromptly).
		past := time.Now().Add(-time.Minute)
		_ = os.Chtimes(sock, past, past)
		fi, err := os.Stat(sock)
		if err != nil {
			t.Fatalf("stat legacy sock: %v", err)
		}
		target := fi.ModTime().Add(time.Millisecond)
		for !time.Now().After(target) {
			time.Sleep(time.Millisecond)
		}
		retired := make(chan struct{})
		var retireOnce sync.Once
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go func(c net.Conn) {
					defer c.Close()
					var req proto.SignalReq
					if err := proto.ReadSignalReq(c, &req); err != nil {
						return
					}
					if req.Op == signalOpRetire {
						payload, _ := json.Marshal(signalRetireResp{Retired: true})
						_ = proto.WriteSignalResp(c, proto.SignalResp{ID: req.ID, OK: true, Payload: payload})
						_ = ln.Close()
						_ = os.Remove(sock)
						retireOnce.Do(func() { close(retired) })
						return
					}
					_ = proto.WriteSignalResp(c, proto.SignalResp{
						ID: req.ID, Error: link.ErrDenied, Code: link.ErrCodeDenied,
					})
				}(c)
			}
		}()

		resp1, err := sc.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
		if err != nil || resp1.OK || resp1.Code != link.ErrCodeDenied {
			t.Fatalf("first request = (%+v, %v), want ErrCodeDenied", resp1, err)
		}
		select {
		case <-retired:
		case <-time.After(2 * time.Second):
			t.Fatal("signalClient did not retire legacy warm proxy after ErrCodeDenied")
		}

		resp2, err := sc.request(context.Background(), relay, proto.SignalOpResolve, "gpu", nil)
		if err != nil || !resp2.OK || !strings.Contains(string(resp2.Payload), "gpu-recovered") {
			t.Fatalf("second request = (%+v, %v), want OK gpu-recovered", resp2, err)
		}
		if got := spawns.Load(); got != 1 {
			t.Fatalf("spawns = %d, want 1", got)
		}
	})
}

// TestSignalMuxSlowClientIsolation proves that a slow/stalled local caller
// (e.g. a SIGSTOP'd CLI process whose socket buffer is full) cannot head-of-line
// block signalMux.readLoop for healthy sibling callers or upstream internalPings,
// is evicted without leaking goroutines, and never blocks dropUpstream or stop.
func TestSignalMuxSlowClientIsolation(t *testing.T) {
	t.Parallel()

	t.Run("stalled_client_isolated_from_siblings_and_internal_pings", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ln := newPipeListener()
			defer ln.Close()
			upLocal, upRemote := net.Pipe()
			defer upRemote.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := newSignalMux(ctx, ln, upLocal, nil, PersistentSignalIdle, signalMuxOptions{
				persistent:         true,
				pingThreshold:      40 * time.Millisecond,
				idlePingThreshold:  -1,
				pingTimeout:        80 * time.Millisecond,
				clientWriteTimeout: 250 * time.Millisecond,
				clientQueueCap:     4,
				clientCloseDrain:   60 * time.Millisecond,
			})
			defer func() {
				p.stop(context.Canceled)
				<-p.done
			}()

			stalledSent := make(chan struct{})
			holdSeen := make(chan struct{})
			releaseHold := make(chan struct{})
			var pings atomic.Int32
			go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
				switch r.Op {
				case proto.SignalOpPing:
					pings.Add(1)
					write(proto.SignalResp{ID: r.ID, OK: true})
				case proto.SignalOpResolve:
					switch r.Target {
					case "stalled":
						write(proto.SignalResp{ID: r.ID, OK: true, Payload: json.RawMessage(`{"name":"stalled"}`)})
						close(stalledSent)
					case "hold":
						close(holdSeen)
						go func(id uint64) {
							<-releaseHold
							write(proto.SignalResp{ID: id, OK: true, Payload: json.RawMessage(`{"name":"released"}`)})
						}(r.ID)
					case "healthy":
						write(proto.SignalResp{ID: r.ID, OK: true, Payload: json.RawMessage(`{"name":"healthy-ok"}`)})
					}
				}
			})

			// Client A sends a request and never reads its response (net.Pipe
			// blocks client A's writer goroutine immediately on frame 1).
			clientA, err := ln.dial()
			if err != nil {
				t.Fatal(err)
			}
			defer clientA.Close()
			if err := proto.WriteSignalReq(clientA, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "stalled"}); err != nil {
				t.Fatal(err)
			}
			<-stalledSent
			synctest.Wait()

			// Client C keeps one pending RPC in flight so the silence watchdog
			// fires internalPings while Client A is actively stalled in writeLoop.
			clientC, err := ln.dial()
			if err != nil {
				t.Fatal(err)
			}
			defer clientC.Close()
			if err := proto.WriteSignalReq(clientC, proto.SignalReq{ID: 9, Op: proto.SignalOpResolve, Target: "hold"}); err != nil {
				t.Fatal(err)
			}
			<-holdSeen

			// Healthy Client B completes multiple RPCs promptly with zero stall.
			clientB, err := ln.dial()
			if err != nil {
				t.Fatal(err)
			}
			defer clientB.Close()
			for i := uint64(1); i <= 3; i++ {
				start := time.Now()
				resp := roundTripConn(t, clientB, proto.SignalReq{ID: i, Op: proto.SignalOpResolve, Target: "healthy"})
				if !resp.OK || resp.ID != i || !strings.Contains(string(resp.Payload), "healthy-ok") {
					t.Fatalf("healthy client B resp %d = %+v, want OK healthy-ok", i, resp)
				}
				if d := time.Since(start); d >= 50*time.Millisecond {
					t.Fatalf("healthy client B stalled for %v while client A was blocked", d)
				}
			}

			// Advance past pingThreshold + pingTimeout (still below clientWriteTimeout)
			// so internalPings run while Client A is still blocked in writeLoop.
			time.Sleep(150 * time.Millisecond)
			synctest.Wait()
			if got := pings.Load(); got < 1 {
				t.Fatalf("internal upstream pings = %d while client A stalled, want >= 1", got)
			}
			p.mu.Lock()
			sameUp := p.up == upLocal
			p.mu.Unlock()
			if !sameUp {
				t.Fatal("healthy upstream dropped while client A stalled")
			}

			// Release Client C's held request and verify it succeeds cleanly.
			close(releaseHold)
			var holdResp proto.SignalResp
			if err := proto.ReadSignalResp(clientC, &holdResp); err != nil {
				t.Fatalf("read held client C resp: %v", err)
			}
			if !holdResp.OK || holdResp.ID != 9 || !strings.Contains(string(holdResp.Payload), "released") {
				t.Fatalf("held client C resp = %+v, want OK released", holdResp)
			}

			// Advance past Client A's clientWriteTimeout so Client A is evicted.
			time.Sleep(150 * time.Millisecond)
			synctest.Wait()

			p.mu.Lock()
			connCount := len(p.conns)
			p.mu.Unlock()
			if connCount != 2 {
				t.Fatalf("len(p.conns) = %d after client A eviction, want 2 (client B + client C)", connCount)
			}
			var probeBuf [1]byte
			if _, err := clientA.Read(probeBuf[:]); err == nil {
				t.Fatal("stalled client A Read succeeded after eviction, want closed error")
			}

			// Healthy Client B still works on the same unbroken upstream.
			resp := roundTripConn(t, clientB, proto.SignalReq{ID: 99, Op: proto.SignalOpResolve, Target: "healthy"})
			if !resp.OK || resp.ID != 99 {
				t.Fatalf("post-eviction client B resp = %+v, want OK id 99", resp)
			}
			p.mu.Lock()
			sameUpAfter := p.up == upLocal
			p.mu.Unlock()
			if !sameUpAfter {
				t.Fatal("healthy upstream dropped after client A eviction")
			}
		})
	})

	t.Run("queue_overflow_evicts_stalled_streaming_client_and_cancels_upstream", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ln := newPipeListener()
			defer ln.Close()
			upLocal, upRemote := net.Pipe()
			defer upRemote.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := newSignalMux(ctx, ln, upLocal, nil, PersistentSignalIdle, signalMuxOptions{
				persistent:         true,
				pingThreshold:      -1,
				idlePingThreshold:  -1,
				clientWriteTimeout: 5 * time.Second, // long; eviction must be via queue cap
				clientQueueCap:     4,
				clientCloseDrain:   50 * time.Millisecond,
			})
			defer func() {
				p.stop(context.Canceled)
				<-p.done
			}()

			cancelSeen := make(chan uint64, 1)
			var streamUpID atomic.Uint64
			go serveFakeSignalUpstream(upRemote, func(r proto.SignalReq, write func(proto.SignalResp)) {
				switch r.Op {
				case proto.SignalOpRelay:
					streamUpID.Store(r.ID)
					go func(id uint64) {
						// Frame 1 blocks writeLoop; frames 2..5 fill queueCap=4;
						// frame 6 overflows and triggers immediate eviction.
						for i := 0; i < 6; i++ {
							write(proto.SignalResp{ID: id, OK: true, More: true, Payload: json.RawMessage(`{"ok":true}`)})
						}
					}(r.ID)
				case proto.SignalOpCancel:
					select {
					case cancelSeen <- r.ID:
					default:
					}
				case proto.SignalOpResolve:
					write(proto.SignalResp{ID: r.ID, OK: true, Payload: json.RawMessage(`{"name":"ok"}`)})
				}
			})

			clientA, err := ln.dial()
			if err != nil {
				t.Fatal(err)
			}
			defer clientA.Close()
			start := time.Now()
			if err := proto.WriteSignalReq(clientA, proto.SignalReq{ID: 7, Op: proto.SignalOpRelay, Target: "gpu"}); err != nil {
				t.Fatal(err)
			}

			// Upstream must receive SignalOpCancel promptly (not after 5s writeTimeout).
			select {
			case gotCancelID := <-cancelSeen:
				if want := streamUpID.Load(); gotCancelID != want {
					t.Fatalf("cancel ID = %d, want %d", gotCancelID, want)
				}
			case <-time.After(time.Second):
				t.Fatal("upstream did not receive SignalOpCancel after stalled client queue overflow")
			}
			if d := time.Since(start); d >= time.Second {
				t.Fatalf("queue overflow eviction took %v, want immediate (< 1s)", d)
			}

			synctest.Wait()
			p.mu.Lock()
			nPending, nConns := len(p.pending), len(p.conns)
			p.mu.Unlock()
			if nPending != 0 || nConns != 0 {
				t.Fatalf("after overflow eviction: pending=%d conns=%d, want 0/0", nPending, nConns)
			}

			// Sibling client still completes RPCs cleanly.
			clientB, err := ln.dial()
			if err != nil {
				t.Fatal(err)
			}
			defer clientB.Close()
			if resp := roundTripConn(t, clientB, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"}); !resp.OK || resp.ID != 2 {
				t.Fatalf("sibling resp after overflow = %+v, want OK id 2", resp)
			}
		})
	})

	t.Run("drop_upstream_and_stop_prompt_with_stalled_client", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ln := newPipeListener()
			defer ln.Close()
			up1Local, up1Remote := net.Pipe()
			defer up1Remote.Close()

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			p := newSignalMux(ctx, ln, up1Local, nil, PersistentSignalIdle, signalMuxOptions{
				persistent:         true,
				pingThreshold:      -1,
				idlePingThreshold:  -1,
				clientWriteTimeout: 5 * time.Second,
				clientQueueCap:     4,
				clientCloseDrain:   60 * time.Millisecond,
			})

			stalledSent := make(chan struct{})
			holdSeen := make(chan struct{}, 2)
			go serveFakeSignalUpstream(up1Remote, func(r proto.SignalReq, write func(proto.SignalResp)) {
				switch r.Target {
				case "stalled":
					write(proto.SignalResp{ID: r.ID, OK: true, Payload: json.RawMessage(`{"name":"s"}`)})
					close(stalledSent)
				case "hold":
					holdSeen <- struct{}{}
				}
			})

			// Client A stalls on its first response, then leaves another pending.
			clientA, err := ln.dial()
			if err != nil {
				t.Fatal(err)
			}
			defer clientA.Close()
			if err := proto.WriteSignalReq(clientA, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "stalled"}); err != nil {
				t.Fatal(err)
			}
			<-stalledSent
			synctest.Wait()

			// Healthy Client B has a pending RPC when dropUpstream runs.
			clientB, err := ln.dial()
			if err != nil {
				t.Fatal(err)
			}
			defer clientB.Close()
			if err := proto.WriteSignalReq(clientB, proto.SignalReq{ID: 11, Op: proto.SignalOpResolve, Target: "hold"}); err != nil {
				t.Fatal(err)
			}
			<-holdSeen

			dropStart := time.Now()
			if !p.dropUpstream(nil) {
				t.Fatal("dropUpstream returned false, want true")
			}
			if d := time.Since(dropStart); d >= 100*time.Millisecond {
				t.Fatalf("dropUpstream blocked for %v on stalled client, want immediate", d)
			}

			var bResp proto.SignalResp
			if err := proto.ReadSignalResp(clientB, &bResp); err != nil {
				t.Fatalf("client B read after dropUpstream: %v", err)
			}
			if bResp.ID != 11 || bResp.Error != proto.SignalUnavailable {
				t.Fatalf("client B resp after dropUpstream = %+v, want id 11 SignalUnavailable", bResp)
			}

			// Re-attach a fresh upstream and verify stop() completes within
			// clientCloseDrain (60ms) while still delivering SignalUnavailable
			// to healthy Client B before closing.
			up2Local, up2Remote := net.Pipe()
			defer up2Remote.Close()
			hold2Seen := make(chan struct{}, 1)
			go serveFakeSignalUpstream(up2Remote, func(r proto.SignalReq, _ func(proto.SignalResp)) {
				if r.Target == "hold2" {
					hold2Seen <- struct{}{}
				}
			})
			if !p.setUpstream(up2Local, nil) {
				t.Fatal("setUpstream returned false")
			}
			if err := proto.WriteSignalReq(clientB, proto.SignalReq{ID: 12, Op: proto.SignalOpResolve, Target: "hold2"}); err != nil {
				t.Fatal(err)
			}
			<-hold2Seen

			bReadDone := make(chan proto.SignalResp, 1)
			go func() {
				var r proto.SignalResp
				_ = proto.ReadSignalResp(clientB, &r)
				bReadDone <- r
			}()

			stopStart := time.Now()
			p.stop(errors.New("shutdown"))
			<-p.done
			if d := time.Since(stopStart); d >= 500*time.Millisecond {
				t.Fatalf("stop() blocked for %v on stalled client, want bounded by closeDrain (~60ms)", d)
			}
			gotB := <-bReadDone
			if gotB.ID != 12 || gotB.Error != proto.SignalUnavailable {
				t.Fatalf("client B resp on stop = %+v, want id 12 SignalUnavailable", gotB)
			}
			var probeBuf [1]byte
			if _, err := clientA.Read(probeBuf[:]); err == nil {
				t.Fatal("stalled client A Read succeeded after stop, want closed error")
			}
		})
	})
}

func TestWaitForSocketRetired(t *testing.T) {
	drainAccept := func(ln net.Listener) {
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				_ = c.Close()
			}
		}()
	}

	t.Run("replaced_while_both_listeners_live", func(t *testing.T) {
		sock := filepath.Join(shortTempDir(t, "sigwrep"), "s.sock")
		ln1, err := listenAndPlaceSignalSocket(sock)
		if err != nil {
			t.Fatalf("listenAndPlaceSignalSocket(1): %v", err)
		}
		defer ln1.Close()
		drainAccept(ln1)

		origID, err := statSocketIdentity(sock)
		if err != nil || !origID.valid() {
			t.Fatalf("statSocketIdentity(1) = (%v, %v), want valid", origID, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			waitForSocketRetired(ctx, sock, origID)
		}()

		select {
		case <-done:
			t.Fatal("waitForSocketRetired returned while original socket was still live")
		case <-time.After(15 * time.Millisecond):
		}

		// Replace sock while keeping ln1 open so signalDialable(sock) stays true.
		ln2, err := listenAndPlaceSignalSocket(sock)
		if err != nil {
			t.Fatalf("listenAndPlaceSignalSocket(2): %v", err)
		}
		defer ln2.Close()
		drainAccept(ln2)
		replacedAt := time.Now()

		if !signalDialable(sock) {
			t.Fatal("replacement socket is not dialable")
		}

		select {
		case <-done:
			if elapsed := time.Since(replacedAt); elapsed >= signalRetireTimeout/2 {
				t.Fatalf("waitForSocketRetired took %v after replacement, want < %v", elapsed, signalRetireTimeout/2)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waitForSocketRetired did not return after socket replacement")
		}

		// Immediate fast-path when sock is already replaced and dialable.
		start := time.Now()
		waitForSocketRetired(ctx, sock, origID)
		if elapsed := time.Since(start); elapsed >= signalRetireTimeout/2 {
			t.Fatalf("immediate waitForSocketRetired took %v on replaced socket, want < %v", elapsed, signalRetireTimeout/2)
		}
	})

	t.Run("listener_closed", func(t *testing.T) {
		sock := filepath.Join(shortTempDir(t, "sigwcls"), "s.sock")
		ln, err := listenAndPlaceSignalSocket(sock)
		if err != nil {
			t.Fatalf("listenAndPlaceSignalSocket: %v", err)
		}
		defer ln.Close()
		drainAccept(ln)

		origID, err := statSocketIdentity(sock)
		if err != nil || !origID.valid() {
			t.Fatalf("statSocketIdentity = (%v, %v), want valid", origID, err)
		}

		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			waitForSocketRetired(ctx, sock, origID)
		}()

		select {
		case <-done:
			t.Fatal("waitForSocketRetired returned while listener was still open")
		case <-time.After(15 * time.Millisecond):
		}

		if err := ln.Close(); err != nil {
			t.Fatalf("ln.Close: %v", err)
		}
		closedAt := time.Now()

		select {
		case <-done:
			if elapsed := time.Since(closedAt); elapsed >= signalRetireTimeout/2 {
				t.Fatalf("waitForSocketRetired took %v after listener close, want < %v", elapsed, signalRetireTimeout/2)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waitForSocketRetired did not return after listener close")
		}
	})

	t.Run("ctx_canceled", func(t *testing.T) {
		sock := filepath.Join(shortTempDir(t, "sigwctx"), "s.sock")
		ln, err := listenAndPlaceSignalSocket(sock)
		if err != nil {
			t.Fatalf("listenAndPlaceSignalSocket: %v", err)
		}
		defer ln.Close()
		drainAccept(ln)

		origID, err := statSocketIdentity(sock)
		if err != nil || !origID.valid() {
			t.Fatalf("statSocketIdentity = (%v, %v), want valid", origID, err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		done := make(chan struct{})
		go func() {
			defer close(done)
			waitForSocketRetired(ctx, sock, origID)
		}()

		select {
		case <-done:
			t.Fatal("waitForSocketRetired returned before context cancel")
		case <-time.After(15 * time.Millisecond):
		}

		canceledAt := time.Now()
		cancel()

		select {
		case <-done:
			if elapsed := time.Since(canceledAt); elapsed >= signalRetireTimeout/2 {
				t.Fatalf("waitForSocketRetired took %v after ctx cancel, want < %v", elapsed, signalRetireTimeout/2)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("waitForSocketRetired did not return after ctx cancel")
		}
	})
}

// TestRunSignalProxyPersistentCancelInFlightOpenNoBackoffPoisonOrSSHFallback
// verifies that netmon changes, Wake, and signalOpRetire cancel an in-flight
// openUpstream without calling noteFailure() or triggering a spurious SSH
// fallback, and that Wake preserves an already-live upstream.
func TestRunSignalProxyPersistentCancelInFlightOpenNoBackoffPoisonOrSSHFallback(t *testing.T) {
	t.Parallel()

	t.Run("netmon_change", func(t *testing.T) {
		t.Parallel()
		fw := newFakeSignalNetWatch()
		openEntered := make(chan struct{})
		openCanceled := make(chan struct{})
		var uplinkCalls, fallbackCalls atomic.Int32

		sock, cancel, done := launchSignalProxy(t, true, SignalProxyConfig{
			Relay:            "127.0.0.1:9",
			runtimeDir:       shortTempDir(t, "signmcan"),
			reconnectDelay:   10 * time.Second,
			subscribeNetmon:  fw.subscribe,
			UplinkReady:      func() bool { return true },
			AllowSSHFallback: true,
			openUpstream: func(context.Context) (signalUpstream, error) {
				fallbackCalls.Add(1)
				return nil, errors.New("spurious ssh fallback")
			},
			OpenUplink: func(ctx context.Context) (io.ReadWriteCloser, error) {
				n := uplinkCalls.Add(1)
				if n == 1 {
					close(openEntered)
					<-ctx.Done()
					close(openCanceled)
					return nil, ctx.Err()
				}
				return openFakeResolveUplink(t, "gpu-after-roam", nil), nil
			},
		})

		req1Err := make(chan error, 1)
		go func() {
			_, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
			req1Err <- err
		}()
		select {
		case <-openEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("OpenUplink never entered")
		}

		fw.fire(netmon.ReasonIface)

		select {
		case <-openCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight OpenUplink was not canceled on netmon change")
		}
		select {
		case <-req1Err:
		case <-time.After(2 * time.Second):
			t.Fatal("caller 1 did not unwind after netmon cancel")
		}
		if got := fallbackCalls.Load(); got != 0 {
			t.Fatalf("SSH fallback called %d times after canceled OpenUplink, want 0", got)
		}

		// Backoff must NOT be poisoned (reconnectDelay is 10s): next call must
		// succeed immediately via OpenUplink.
		start := time.Now()
		resp2, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp2.OK || !strings.Contains(string(resp2.Payload), "gpu-after-roam") {
			t.Fatalf("post-roam request = (%+v, %v), want OK gpu-after-roam", resp2, err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("post-roam request took %v (backoff poisoned?)", elapsed)
		}
		if got := fallbackCalls.Load(); got != 0 {
			t.Fatalf("SSH fallback calls = %d, want 0", got)
		}

		cancel()
		_ = waitSignalErr(t, done, 5*time.Second)
	})

	t.Run("wake_cancels_in_flight_ssh_fallback_and_uses_uplink", func(t *testing.T) {
		t.Parallel()
		wake := make(chan struct{}, 1)
		var ready atomic.Bool
		fallbackEntered := make(chan struct{})
		fallbackCanceled := make(chan struct{})
		var uplinkCalls, fallbackCalls atomic.Int32

		sock, cancel, done := launchSignalProxy(t, true, SignalProxyConfig{
			Relay:            "127.0.0.1:9",
			runtimeDir:       shortTempDir(t, "sigwakecan"),
			reconnectDelay:   10 * time.Second,
			Wake:             wake,
			UplinkReady:      ready.Load,
			AllowSSHFallback: true,
			openUpstream: func(ctx context.Context) (signalUpstream, error) {
				fallbackCalls.Add(1)
				close(fallbackEntered)
				<-ctx.Done()
				close(fallbackCanceled)
				return nil, ctx.Err()
			},
			OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
				uplinkCalls.Add(1)
				return openFakeResolveUplink(t, "gpu-uplink-ready", nil), nil
			},
		})

		req1Err := make(chan error, 1)
		go func() {
			_, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
			req1Err <- err
		}()
		select {
		case <-fallbackEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("SSH fallback never entered")
		}

		ready.Store(true)
		wake <- struct{}{}

		select {
		case <-fallbackCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight SSH fallback was not canceled by Wake")
		}
		<-req1Err

		// Next request must immediately use the newly ready uplink with no backoff.
		start := time.Now()
		resp2, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp2.OK || !strings.Contains(string(resp2.Payload), "gpu-uplink-ready") {
			t.Fatalf("post-wake request = (%+v, %v), want OK gpu-uplink-ready", resp2, err)
		}
		if elapsed := time.Since(start); elapsed > 2*time.Second {
			t.Fatalf("post-wake request took %v (backoff poisoned?)", elapsed)
		}
		if uplinkCalls.Load() != 1 || fallbackCalls.Load() != 1 {
			t.Fatalf("uplinkCalls=%d fallbackCalls=%d, want 1/1", uplinkCalls.Load(), fallbackCalls.Load())
		}

		// Sending Wake while p.up is already live must NOT drop the live upstream.
		wake <- struct{}{}
		time.Sleep(30 * time.Millisecond)
		resp3, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp3.OK || !strings.Contains(string(resp3.Payload), "gpu-uplink-ready") {
			t.Fatalf("request after Wake on live upstream = (%+v, %v), want OK", resp3, err)
		}
		if got := uplinkCalls.Load(); got != 1 {
			t.Fatalf("uplinkCalls after Wake on live upstream = %d, want 1 (must not drop live upstream)", got)
		}

		cancel()
		_ = waitSignalErr(t, done, 5*time.Second)
	})

	t.Run("retire_cancels_in_flight_open_without_backoff_poison", func(t *testing.T) {
		t.Parallel()
		openEntered := make(chan struct{})
		openCanceled := make(chan struct{})
		var uplinkCalls, fallbackCalls atomic.Int32

		sock, cancel, done := launchSignalProxy(t, true, SignalProxyConfig{
			Relay:            "127.0.0.1:9",
			runtimeDir:       shortTempDir(t, "sigretcan"),
			reconnectDelay:   10 * time.Second,
			UplinkReady:      func() bool { return true },
			AllowSSHFallback: true,
			openUpstream: func(context.Context) (signalUpstream, error) {
				fallbackCalls.Add(1)
				return nil, errors.New("spurious ssh fallback")
			},
			OpenUplink: func(ctx context.Context) (io.ReadWriteCloser, error) {
				if uplinkCalls.Add(1) == 1 {
					close(openEntered)
					<-ctx.Done()
					close(openCanceled)
					return nil, ctx.Err()
				}
				return openFakeResolveUplink(t, "gpu-after-retire", nil), nil
			},
		})

		req1Err := make(chan error, 1)
		go func() {
			_, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
			req1Err <- err
		}()
		<-openEntered

		raw, _ := json.Marshal(signalRetireReq{})
		rresp, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 1, Op: signalOpRetire, Payload: raw})
		var parsed signalRetireResp
		if err != nil || !rresp.OK || json.Unmarshal(rresp.Payload, &parsed) != nil || !parsed.Retired || !parsed.Persistent {
			t.Fatalf("retire = (%+v, %v) parsed=%+v, want OK Retired=true Persistent=true", rresp, err, parsed)
		}
		select {
		case <-openCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("in-flight OpenUplink not canceled by retire")
		}
		<-req1Err

		resp2, err := signalRoundTrip(context.Background(), sock, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"})
		if err != nil || !resp2.OK || !strings.Contains(string(resp2.Payload), "gpu-after-retire") {
			t.Fatalf("post-retire request = (%+v, %v), want OK gpu-after-retire", resp2, err)
		}
		if fallbackCalls.Load() != 0 {
			t.Fatalf("SSH fallback calls = %d, want 0", fallbackCalls.Load())
		}

		cancel()
		_ = waitSignalErr(t, done, 5*time.Second)
	})
}

// TestStartSignalUpstreamSessionSetupTimeout verifies that startSignalUpstream
// bounds NewSession..sess.Start("signal") with signalSessionSetupTimeout and
// that the success path disarms AfterFunc before calling setupCancel so the
// live *ssh.Client stays open.
func TestStartSignalUpstreamSessionSetupTimeout(t *testing.T) {
	t.Parallel()

	startSSHServer := func(t *testing.T, hangExec bool) (string, ssh.Signer) {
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
		srvCfg := &ssh.ServerConfig{
			PublicKeyCallback: func(_ ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
				if string(key.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
					return &ssh.Permissions{}, nil
				}
				return nil, errors.New("unauthorized")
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
								if req.Type == "exec" {
									if hangExec {
										// Never reply; wait for client disconnect.
										_, _ = io.Copy(io.Discard, ch)
										return
									}
									if req.WantReply {
										_ = req.Reply(true, nil)
									}
									serveFakeSignalUpstream(ch, func(sreq proto.SignalReq, write func(proto.SignalResp)) {
										write(proto.SignalResp{ID: sreq.ID, OK: true})
									})
									return
								}
								if req.WantReply {
									_ = req.Reply(false, nil)
								}
							}
						}()
					}
				}(c)
			}
		}()
		return ln.Addr().String(), clientSigner
	}

	dialTo := func(addr string, signer ssh.Signer) func(context.Context, sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
		return func(ctx context.Context, _ sshresolve.RelayDialOptions) (*ssh.Client, bool, error) {
			raw, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			if err != nil {
				return nil, false, err
			}
			sc, chans, reqs, err := ssh.NewClientConn(raw, addr, &ssh.ClientConfig{
				User:            "tunn",
				Auth:            []ssh.AuthMethod{ssh.PublicKeys(signer)},
				HostKeyCallback: ssh.InsecureIgnoreHostKey(),
			})
			if err != nil {
				_ = raw.Close()
				return nil, false, err
			}
			return ssh.NewClient(sc, chans, reqs), false, nil
		}
	}

	t.Run("hang_exec_times_out_promptly", func(t *testing.T) {
		t.Parallel()
		addr, signer := startSSHServer(t, true)
		start := time.Now()
		up, err := startSignalUpstream(context.Background(), SignalProxyConfig{
			Relay:               addr,
			disableSSH443:       true,
			sessionSetupTimeout: 150 * time.Millisecond,
			dialRelay:           dialTo(addr, signer),
		})
		elapsed := time.Since(start)
		if up != nil {
			_ = up.Close()
			t.Fatal("startSignalUpstream returned non-nil upstream on timeout")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("startSignalUpstream err = %v, want context.DeadlineExceeded", err)
		}
		if elapsed > 3*time.Second {
			t.Fatalf("startSignalUpstream hung for %v, want prompt timeout", elapsed)
		}
	})

	t.Run("success_keeps_client_alive", func(t *testing.T) {
		t.Parallel()
		addr, signer := startSSHServer(t, false)
		up, err := startSignalUpstream(context.Background(), SignalProxyConfig{
			Relay:               addr,
			disableSSH443:       true,
			sessionSetupTimeout: 2 * time.Second,
			dialRelay:           dialTo(addr, signer),
		})
		if err != nil {
			t.Fatalf("startSignalUpstream: %v", err)
		}
		defer up.Close()

		// Confirm live client was NOT closed when setupCancel() ran.
		if err := proto.WriteSignalReq(up, proto.SignalReq{ID: 7, Op: proto.SignalOpPing}); err != nil {
			t.Fatalf("WriteSignalReq: %v", err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(bufio.NewReader(up), &resp); err != nil {
			t.Fatalf("ReadSignalResp: %v", err)
		}
		if !resp.OK || resp.ID != 7 {
			t.Fatalf("resp = %+v, want OK id=7", resp)
		}
	})
}

// TestRunSignalProxyStandaloneNetChangeDuringStartup verifies that standalone
// RunSignalProxy watches <-changes while initial startSignalUpstream is in
// flight, canceling startup (or closing a racing upstream) and returning
// ErrSignalNetChanged cleanly.
func TestRunSignalProxyStandaloneNetChangeDuringStartup(t *testing.T) {
	t.Parallel()

	t.Run("cancels_blocked_startup", func(t *testing.T) {
		t.Parallel()
		fw := newFakeSignalNetWatch()
		startEntered := make(chan struct{})
		startCanceled := make(chan struct{})
		cfg := SignalProxyConfig{
			Relay:           "127.0.0.1:9",
			runtimeDir:      shortTempDir(t, "sigstnet"),
			subscribeNetmon: fw.subscribe,
			openUpstream: func(ctx context.Context) (signalUpstream, error) {
				close(startEntered)
				<-ctx.Done()
				close(startCanceled)
				return nil, ctx.Err()
			},
		}
		sock := cfg.socketPath()
		done := make(chan error, 1)
		go func() { done <- RunSignalProxy(context.Background(), cfg) }()

		select {
		case <-startEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("startSignalUpstream never entered")
		}
		fw.fire(netmon.ReasonWake)

		select {
		case <-startCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("startSignalUpstream ctx not canceled on netmon change")
		}
		if err := waitSignalErr(t, done, 3*time.Second); !errors.Is(err, ErrSignalNetChanged) {
			t.Fatalf("RunSignalProxy returned %v, want ErrSignalNetChanged", err)
		}
		if _, err := os.Stat(sock); !os.IsNotExist(err) {
			t.Fatalf("socket %s not cleaned up (err=%v)", sock, err)
		}
	})

	t.Run("closes_racing_upstream_when_net_changed", func(t *testing.T) {
		t.Parallel()
		fw := newFakeSignalNetWatch()
		startEntered := make(chan struct{})
		allowReturn := make(chan struct{})
		var closed atomic.Bool

		cfg := SignalProxyConfig{
			Relay:           "127.0.0.1:9",
			runtimeDir:      shortTempDir(t, "sigstrace"),
			subscribeNetmon: fw.subscribe,
			openUpstream: func(ctx context.Context) (signalUpstream, error) {
				close(startEntered)
				<-ctx.Done()
				<-allowReturn
				local, remote := net.Pipe()
				go func() {
					var buf [1]byte
					_, _ = remote.Read(buf[:])
					closed.Store(true)
					_ = remote.Close()
				}()
				return local, nil
			},
		}
		done := make(chan error, 1)
		go func() { done <- RunSignalProxy(context.Background(), cfg) }()

		<-startEntered
		fw.fire(netmon.ReasonIface)
		close(allowReturn)

		if err := waitSignalErr(t, done, 3*time.Second); !errors.Is(err, ErrSignalNetChanged) {
			t.Fatalf("RunSignalProxy returned %v, want ErrSignalNetChanged", err)
		}
		eventually(t, 2*time.Second, "racing upstream closed", closed.Load)
	})
}

// TestRetireControlMasterOnNetmonChange verifies Layer 1 proactive ControlMaster
// retirement on <-changes: zero subprocesses when cfg.dir() lacks a 40-char
// lowercase hex Unix socket, and `ssh -O stop` (never `-O exit`) when one exists.
func TestRetireControlMasterOnNetmonChange(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("ControlMaster is not used on Windows")
	}
	t.Parallel()

	const (
		validHex40 = "0123456789abcdef0123456789abcdef01234567"
		// Distinct from validHex40 so it does not collide with the regular
		// validHex40 file on case-insensitive filesystems (macOS APFS).
		upperHex40 = "FEDCBA9876543210FEDCBA9876543210FEDCBA98"
	)

	t.Run("no_socket_spawns_zero_subprocesses", func(t *testing.T) {
		t.Parallel()
		rtDir := shortTempDir(t, "sigcm0")
		// Populate non-matching entries: regular 40-hex file, 39-hex socket,
		// uppercase 40-hex socket, and a normal s-<12hex> signal socket.
		if err := os.WriteFile(filepath.Join(rtDir, validHex40), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		lnShort, err := net.Listen("unix", filepath.Join(rtDir, validHex40[:39]))
		if err != nil {
			t.Fatal(err)
		}
		defer lnShort.Close()
		lnUpper, err := net.Listen("unix", filepath.Join(rtDir, upperHex40))
		if err != nil {
			t.Fatal(err)
		}
		defer lnUpper.Close()

		ssh, logPath := recordControlMasterFakeSSH(t, 0)
		fw := newFakeSignalNetWatch()
		cfg := SignalProxyConfig{
			Relay:           "tunn.sh:2222",
			SSH:             ssh,
			runtimeDir:      rtDir,
			subscribeNetmon: fw.subscribe,
			openUpstream:    blockingSignalUpstream(t),
		}
		_, _, done := launchSignalProxy(t, false, cfg)
		fw.fire(netmon.ReasonIface)
		if err := waitSignalErr(t, done, 3*time.Second); !errors.Is(err, ErrSignalNetChanged) {
			t.Fatalf("RunSignalProxy returned %v, want ErrSignalNetChanged", err)
		}
		if b, err := os.ReadFile(logPath); err == nil {
			t.Fatalf("unexpected ssh subprocess spawned without 40-hex socket: %q", string(b))
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat argv log: %v", err)
		}
	})

	t.Run("matching_socket_runs_stop_standalone_and_persistent", func(t *testing.T) {
		t.Parallel()
		for _, persistent := range []bool{false, true} {
			name := "standalone"
			if persistent {
				name = "persistent"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				rtDir := shortTempDir(t, "sigcm1")
				lnCM, err := net.Listen("unix", filepath.Join(rtDir, validHex40))
				if err != nil {
					t.Fatal(err)
				}
				defer lnCM.Close()

				ssh, logPath := recordControlMasterFakeSSH(t, 0)
				fw := newFakeSignalNetWatch()
				cfg := SignalProxyConfig{
					Relay:            "tunn.sh:2222",
					SSH:              ssh,
					runtimeDir:       rtDir,
					subscribeNetmon:  fw.subscribe,
					UplinkReady:      func() bool { return true },
					AllowSSHFallback: false,
					openUpstream:     blockingSignalUpstream(t),
					OpenUplink: func(context.Context) (io.ReadWriteCloser, error) {
						return openFakeResolveUplink(t, "gpu", nil), nil
					},
				}
				_, cancel, done := launchSignalProxy(t, persistent, cfg)
				fw.fire(netmon.ReasonWake)
				if !persistent {
					if err := waitSignalErr(t, done, 3*time.Second); !errors.Is(err, ErrSignalNetChanged) {
						t.Fatalf("RunSignalProxy returned %v, want ErrSignalNetChanged", err)
					}
				}
				eventually(t, 3*time.Second, "ssh -O stop logged", func() bool {
					b, err := os.ReadFile(logPath)
					return err == nil && strings.TrimSpace(string(b)) != ""
				})
				lines := readArgvLog(t, logPath)
				if len(lines) != 1 {
					t.Fatalf("got %d ssh invocations (%q), want 1 (-O stop)", len(lines), lines)
				}
				wantCtrl := "ControlPath=" + filepath.Join(rtDir, "%C")
				assertArgsFlags(t, "retireControlMaster", lines[0], []string{"-O stop", wantCtrl, "-p 2222", "tunn.sh"}, []string{"-O exit"})
				if persistent {
					cancel()
					_ = waitSignalErr(t, done, 3*time.Second)
				}
			})
		}
	})

	t.Run("windows_noop", func(t *testing.T) {
		t.Parallel()
		rtDir := shortTempDir(t, "sigcmw")
		lnCM, err := net.Listen("unix", filepath.Join(rtDir, validHex40))
		if err != nil {
			t.Fatal(err)
		}
		defer lnCM.Close()
		ssh, logPath := recordControlMasterFakeSSH(t, 0)
		<-retireControlMasterFor("windows", rtDir, ssh, "tunn.sh")
		if b, err := os.ReadFile(logPath); err == nil {
			t.Fatalf("windows retireControlMasterFor spawned ssh: %q", string(b))
		} else if !os.IsNotExist(err) {
			t.Fatalf("stat argv log: %v", err)
		}
	})
}

// TestShortTempDirFitsSunPathWithLongTMPDIR verifies shortTempDir keeps a
// 40-char hex ControlMaster socket path well under macOS's 104-byte sun_path
// limit even when $TMPDIR is a long /var/folders/... path.
func TestShortTempDirFitsSunPathWithLongTMPDIR(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix sun_path limit does not apply on Windows")
	}
	t.Setenv("TMPDIR", "/var/folders/td/609dj45d7gl546wl1mn7dsbh0000gn/T/")
	rtDir := shortTempDir(t, "sigcm0")
	sock := filepath.Join(rtDir, "0123456789abcdef0123456789abcdef01234567")
	if len(sock) > 80 {
		t.Fatalf("shortTempDir socket path %q is %d bytes (> 80)", sock, len(sock))
	}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix %q (%d bytes): %v", sock, len(sock), err)
	}
	_ = ln.Close()
}
