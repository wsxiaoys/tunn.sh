package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	wgtun "golang.zx2c4.com/wireguard/tun"

	"tunn.sh/cmd/libtunn/internal/tunsession"
	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/tnet"
)

type mockTUNDevice struct {
	mtu       int
	events    chan wgtun.Event
	closeCh   chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
}

func newMockTUNDevice(mtu int) *mockTUNDevice {
	if mtu <= 0 {
		mtu = 1360
	}
	return &mockTUNDevice{
		mtu:     mtu,
		events:  make(chan wgtun.Event, 1),
		closeCh: make(chan struct{}),
	}
}

func (m *mockTUNDevice) File() *os.File { return nil }

func (m *mockTUNDevice) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	<-m.closeCh
	return 0, os.ErrClosed
}

func (m *mockTUNDevice) Write(bufs [][]byte, offset int) (int, error) {
	if m.closed.Load() {
		return 0, os.ErrClosed
	}
	return len(bufs), nil
}

func (m *mockTUNDevice) MTU() (int, error) { return m.mtu, nil }

func (m *mockTUNDevice) Name() (string, error) { return "mock-tun0", nil }

func (m *mockTUNDevice) Events() <-chan wgtun.Event { return m.events }

func (m *mockTUNDevice) Close() error {
	m.closeOnce.Do(func() {
		m.closed.Store(true)
		close(m.closeCh)
		close(m.events)
	})
	return nil
}

func (m *mockTUNDevice) BatchSize() int { return 1 }

type fakeTunClient struct {
	dialContextFn func(ctx context.Context, network, addr string) (net.Conn, error)
	dialExitFn    exit.DialFunc
	setNodesFn    func(nodes []tnet.Node)
	notifyFn      func()
	closeFn       func() error
}

func (f *fakeTunClient) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if f.dialContextFn != nil {
		return f.dialContextFn(ctx, network, addr)
	}
	return nil, errors.New("unused")
}

func (f *fakeTunClient) DialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	if f.dialExitFn != nil {
		return f.dialExitFn(ctx, node)
	}
	return exit.DialResult{}, errors.New("unused")
}

func (f *fakeTunClient) ExitClientConfig(logw io.Writer, onStatusChange func(exit.ExitNode, exit.Status)) exit.ClientConfig {
	return exit.ClientConfig{
		Dial:           f.DialExit,
		OnStatusChange: onStatusChange,
		Log:            logw,
	}
}

func (f *fakeTunClient) SetNodes(nodes []tnet.Node) {
	if f.setNodesFn != nil {
		f.setNodesFn(nodes)
	}
}

func (f *fakeTunClient) NotifyNetworkChange() {
	if f.notifyFn != nil {
		f.notifyFn()
	}
}

func (f *fakeTunClient) Close() error {
	if f.closeFn != nil {
		return f.closeFn()
	}
	return nil
}

func installTunTestSeams(t *testing.T, devFactory func(fd, mtu int) (wgtun.Device, error), exitDial exit.DialFunc) *[]tnet.Config {
	t.Helper()
	origOpen := openTUNFromFD
	origCloseFD := closeOwnedTUNFD
	origOpenClient := tunOpenClient
	var seen []tnet.Config
	var seenMu sync.Mutex

	openTUNFromFD = devFactory
	closeOwnedTUNFD = func(int) {}
	tunOpenClient = func(cfg tnet.Config) (tunsession.Client, error) {
		seenMu.Lock()
		seen = append(seen, cfg)
		seenMu.Unlock()
		return &fakeTunClient{dialExitFn: exitDial}, nil
	}
	t.Cleanup(func() {
		openTUNFromFD = origOpen
		closeOwnedTUNFD = origCloseFD
		tunOpenClient = origOpenClient
		setTunProtectCallback(nil)
		setTunStatusCallback(nil)
	})
	return &seen
}

func TestTunAPILifecycle(t *testing.T) {
	var mockDev *mockTUNDevice
	seenCfgs := installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			mockDev = newMockTUNDevice(mtu)
			return mockDev, nil
		},
		func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			if node.Name == "blocked" {
				return exit.DialResult{}, exit.ErrUDPBlocked
			}
			return exit.DialResult{
				Session:  stubExitSession{},
				PathKind: "direct-wan",
			}, nil
		},
	)

	key, hostKey1 := testKeyPEM(t)
	_, hostKey2 := testKeyPEM(t)
	nodes1 := `[{"name":"tokyo-vps","host_key":"` + hostKey1 + `"},{"name":"blocked","host_key":"` + hostKey1 + `"}]`

	start := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, hostKey1, nodes1, "", "bypass:86", "1.1.1.1:53"))
	id, _ := start["id"].(string)
	if !strings.HasPrefix(id, "tun-") {
		t.Fatalf("tunStartJSON reply = %v, want id with tun- prefix", start)
	}
	if start["node"] != "" || start["status"] != "idle" {
		t.Fatalf("tunStartJSON reply = %v, want node:'' status:'idle'", start)
	}
	t.Cleanup(func() { _ = tunStop(id) })

	if len(*seenCfgs) != 1 || (*seenCfgs)[0].SocketControl == nil || (*seenCfgs)[0].Resolver == nil || (*seenCfgs)[0].ResolveDirect == nil {
		t.Fatalf("expected SocketControl/Resolver/ResolveDirect to be wired into tnet.Config, got %d cfgs", len(*seenCfgs))
	}
	if (*seenCfgs)[0].HostKeyPin != hostKey1 {
		t.Fatalf("tnet.Config.HostKeyPin = %q, want %q", (*seenCfgs)[0].HostKeyPin, hostKey1)
	}

	// Status snapshot.
	st := decodeReply(t, tunStatus(id))
	if st["ok"] != true || st["node"] != "" || st["status"] != "idle" || st["policy"] != "bypass:86" {
		t.Fatalf("tunStatus = %v, want ok:true node:'' status:'idle' policy:'bypass:86'", st)
	}
	statsMap, ok := st["stats"].(map[string]any)
	if !ok {
		t.Fatalf("tunStatus stats = %T, want map", st["stats"])
	}
	for _, k := range []string{"active_tcp", "total_tcp", "active_udp", "total_udp", "dns_queries", "fake_ip_alloc", "rx_bytes", "tx_bytes"} {
		if _, exists := statsMap[k]; !exists {
			t.Fatalf("tunStatus stats missing key %q: %v", k, statsMap)
		}
	}

	// Route policy updates (valid and invalid).
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"only:86", "only:86"},
		{"bypass:0x56", "bypass:86"},
		{"all", ""},
		{"", ""},
	} {
		got := decodeReply(t, tunSetRoutePolicy(id, tc.raw))
		if got["ok"] != true || got["policy"] != tc.want {
			t.Fatalf("tunSetRoutePolicy(%q) = %v, want ok:true policy:%q", tc.raw, got, tc.want)
		}
	}
	if got := decodeReply(t, tunSetRoutePolicy(id, "invalid:policy")); got["error"] == nil {
		t.Fatalf("tunSetRoutePolicy(invalid) = %v, want error", got)
	}

	// Rewrite hosts updates (valid, empty, clearing, invalid JSON).
	for _, raw := range []string{`["laptop.tunn:22879","mac.tunn:5173"]`, `[]`, ``} {
		if got := decodeReply(t, tunSetRewriteHosts(id, raw)); got["ok"] != true {
			t.Fatalf("tunSetRewriteHosts(%q) = %v, want ok:true", raw, got)
		}
	}
	if got := decodeReply(t, tunSetRewriteHosts(id, "{bad json")); got["error"] == nil {
		t.Fatalf("tunSetRewriteHosts(bad json) = %v, want error", got)
	}

	// Default interface index update.
	if got := decodeReply(t, tunSetDefaultInterface(id, 7)); got["ok"] != true {
		t.Fatalf("tunSetDefaultInterface(7) = %v, want ok:true", got)
	}
	inst := lookupTUN(id)
	if inst == nil || inst.InterfaceIndex() != 7 {
		t.Fatalf("binder interface index = %d, want 7", inst.InterfaceIndex())
	}
	if got := decodeReply(t, tunSetDefaultInterface(id, 12)); got["ok"] != true {
		t.Fatalf("tunSetDefaultInterface(12) = %v, want ok:true", got)
	}
	if inst.InterfaceIndex() != 12 {
		t.Fatalf("binder interface index = %d, want 12", inst.InterfaceIndex())
	}

	// Exit selection: unknown node fails, known node succeeds.
	if got := decodeReply(t, tunSetExit(id, "missing")); got["error"] == nil {
		t.Fatalf("tunSetExit(missing) = %v, want error", got)
	}
	if got := decodeReply(t, tunSetExit(id, "tokyo-vps")); got["ok"] != true || got["node"] != "tokyo-vps" || got["status"] != "direct-wan" {
		t.Fatalf("tunSetExit(tokyo-vps) = %v, want ok:true node:'tokyo-vps' status:'direct-wan'", got)
	}
	if got := decodeReply(t, tunStatus(id)); got["node"] != "tokyo-vps" || got["status"] != "direct-wan" {
		t.Fatalf("tunStatus after setExit = %v, want node:'tokyo-vps' status:'direct-wan'", got)
	}

	// Interface switch (12 -> 15) resets the active exit transport while keeping
	// the selected exit node name intact so traffic re-dials on the new interface.
	if got := decodeReply(t, tunSetDefaultInterface(id, 15)); got["ok"] != true {
		t.Fatalf("tunSetDefaultInterface(15) = %v, want ok:true", got)
	}
	if got := decodeReply(t, tunStatus(id)); got["node"] != "tokyo-vps" || got["status"] != "idle" {
		t.Fatalf("tunStatus after interface switch = %v, want node:'tokyo-vps' status:'idle'", got)
	}

	// Updating nodes with rotated host key clears active exit node.
	nodesRotated := `[{"name":"tokyo-vps","host_key":"` + hostKey2 + `"}]`
	if got := decodeReply(t, tunUpdateNodes(id, nodesRotated)); got["ok"] != true {
		t.Fatalf("tunUpdateNodes(rotated) = %v, want ok:true", got)
	}
	if got := decodeReply(t, tunStatus(id)); got["node"] != "" || got["status"] != "idle" {
		t.Fatalf("tunStatus after host-key rotation = %v, want node:'' status:'idle'", got)
	}

	// Re-select and explicitly clear exit.
	if got := decodeReply(t, tunSetExit(id, "tokyo-vps")); got["ok"] != true || got["node"] != "tokyo-vps" {
		t.Fatalf("tunSetExit(tokyo-vps after rotation) = %v, want ok:true", got)
	}
	if got := decodeReply(t, tunSetExit(id, "")); got["ok"] != true || got["node"] != "" || got["status"] != "idle" {
		t.Fatalf("tunSetExit(clear) = %v, want ok:true node:'' status:'idle'", got)
	}

	// Bad nodes JSON rejected.
	if got := decodeReply(t, tunUpdateNodes(id, "{bad json")); got["error"] == nil {
		t.Fatalf("tunUpdateNodes(bad json) = %v, want error", got)
	}

	// Stop is idempotent and closes the TUN device.
	if got := decodeReply(t, tunStop(id)); got["ok"] != true {
		t.Fatalf("tunStop = %v, want ok:true", got)
	}
	if !mockDev.closed.Load() {
		t.Fatal("expected mock TUN device to be closed after tunStop")
	}
	if got := decodeReply(t, tunStop(id)); got["ok"] != true {
		t.Fatalf("second tunStop = %v, want ok:true", got)
	}

	// Unknown / stopped handle errors on every verb.
	for name, reply := range map[string]string{
		"tunStatus":              tunStatus(id),
		"tunUpdateNodes":         tunUpdateNodes(id, "[]"),
		"tunSetExit":             tunSetExit(id, "tokyo-vps"),
		"tunSetRoutePolicy":      tunSetRoutePolicy(id, "all"),
		"tunSetRewriteHosts":     tunSetRewriteHosts(id, `["laptop.tunn:22879"]`),
		"tunSetDefaultInterface": tunSetDefaultInterface(id, 1),
	} {
		if got := decodeReply(t, reply); got["error"] == nil {
			t.Errorf("%s(stopped id) = %v, want error", name, got)
		}
	}
}

func TestTunStartWithExitNode(t *testing.T) {
	var lastDev *mockTUNDevice
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			lastDev = newMockTUNDevice(mtu)
			return lastDev, nil
		},
		func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			if node.Name == "blocked" {
				return exit.DialResult{}, exit.ErrUDPBlocked
			}
			return exit.DialResult{
				Session:  stubExitSession{},
				PathKind: "direct-wan",
			}, nil
		},
	)

	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"tokyo-vps","host_key":"` + hostKey + `"},{"name":"blocked","host_key":"` + hostKey + `"}]`

	// Failing initial exit selection cleans up the device and returns error.
	tunMu.Lock()
	beforeCount := len(tunInstances)
	tunMu.Unlock()

	failReply := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", nodes, "blocked", "all", ""))
	if failReply["error"] == nil {
		t.Fatalf("testTunStartJSON(t, blocked exit) = %v, want error", failReply)
	}
	if lastDev == nil || !lastDev.closed.Load() {
		t.Fatal("expected mock TUN device to be closed on failed initial exit selection")
	}
	tunMu.Lock()
	afterFailCount := len(tunInstances)
	tunMu.Unlock()
	if afterFailCount != beforeCount {
		t.Fatalf("tunInstances leaked after failed start: got %d, want %d", afterFailCount, beforeCount)
	}

	// Successful initial exit selection returns handle + node + status.
	okReply := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", nodes, "tokyo-vps", "all", ""))
	id, _ := okReply["id"].(string)
	if !strings.HasPrefix(id, "tun-") || okReply["node"] != "tokyo-vps" || okReply["status"] != "direct-wan" {
		t.Fatalf("testTunStartJSON(t, tokyo-vps) = %v, want id/node/status", okReply)
	}
	defer tunStop(id)
}

func TestTunStartBadInputs(t *testing.T) {
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			return nil, errors.New("bad fd")
		},
		func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{}, errors.New("unused")
		},
	)
	key, _ := testKeyPEM(t)

	if got := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", "not-a-key", "", "", "", "", "")); got["error"] == nil {
		t.Fatalf("testTunStartJSON(t, bad key) = %v, want error", got)
	}
	if got := decodeReply(t, tunStartJSON(9, key, `{"mtu":1360,"relay":"127.0.0.1:2222","nodes":"{bad"}`)); got["error"] == nil {
		t.Fatalf("tunStartJSON(bad nodes) = %v, want error", got)
	}
	if got := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", "[]", "", "bad:policy", "")); got["error"] == nil {
		t.Fatalf("testTunStartJSON(t, bad policy) = %v, want error", got)
	}
	if got := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", "[]", "", "all", "")); got["error"] == nil {
		t.Fatalf("testTunStartJSON(t, openTUNFromFD err) = %v, want error", got)
	}
}

func TestTunStartClosesOwnedFDOnValidationError(t *testing.T) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		t.Fatalf("syscall.Pipe: %v", err)
	}
	// Record which fds tunStartJSON hands to closeOwnedTUNFD instead of probing the
	// process-wide fd table with a second close+EBADF: anything in the test
	// binary that opens a file/socket/pipe between the defer's close and the
	// probe can reuse the freed number, making the probe return nil even though
	// tunStartJSON did close the fd (observed on macOS).
	origClose := closeOwnedTUNFD
	var closed []int
	closeOwnedTUNFD = func(fd int) {
		closed = append(closed, fd)
		origClose(fd)
	}
	t.Cleanup(func() {
		closeOwnedTUNFD = origClose
		_ = syscall.Close(fds[0])
		_ = syscall.Close(fds[1])
	})

	// Pass fds[0] to tunStartJSON with an invalid private key; tunStartJSON must close
	// fds[0] unconditionally on error so callers never leak it.
	if got := decodeReply(t, testTunStartJSON(t, fds[0], 1360, "127.0.0.1:2222", "not-a-key", "", "", "", "", "")); got["error"] == nil {
		t.Fatalf("testTunStartJSON(t, bad key) = %v, want error", got)
	}
	if !slices.Contains(closed, fds[0]) {
		t.Fatalf("closeOwnedTUNFD calls = %v, want fds[0]=%d closed", closed, fds[0])
	}
}

func TestTunProtectCallbackDispatchOrder(t *testing.T) {
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			return newMockTUNDevice(mtu), nil
		},
		func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
		},
	)

	key, _ := testKeyPEM(t)
	reply := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", "[]", "", "all", ""))
	id, _ := reply["id"].(string)
	if id == "" {
		t.Fatalf("tunStartJSON failed: %v", reply)
	}
	defer tunStop(id)

	inst := lookupTUN(id)
	if inst == nil {
		t.Fatal("lookupTUN returned nil")
	}

	// Custom callback takes precedence when set.
	var (
		mu        sync.Mutex
		calledFDs []int
	)
	snapshotFDs := func() []int {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calledFDs)
	}
	sentinelErr := errors.New("protect failed")
	setTunProtectCallback(func(fd int) error {
		mu.Lock()
		calledFDs = append(calledFDs, fd)
		mu.Unlock()
		return sentinelErr
	})
	if err := inst.ProtectFD(42); !errors.Is(err, sentinelErr) || !slices.Contains(snapshotFDs(), 42) {
		t.Fatalf("ProtectFD(42) with custom callback: err=%v calledFDs=%v, want sentinelErr and 42", err, snapshotFDs())
	}

	// Clearing custom callback falls back to InterfaceBinder (no-op when ifIndex == 0).
	setTunProtectCallback(nil)
	if err := inst.ProtectFD(43); err != nil {
		t.Fatalf("ProtectFD(43) without custom callback (ifIndex=0): %v, want nil", err)
	}
	if fds := snapshotFDs(); slices.Contains(fds, 43) {
		t.Fatalf("custom callback should not be invoked after clearing, calledFDs=%v", fds)
	}
}

func TestTunAPIDebugLogging(t *testing.T) {
	logDir := t.TempDir()
	if reply := decodeReply(t, debugLogConfigure(logDir, true)); reply["ok"] != true {
		t.Fatalf("debugLogConfigure failed: %v", reply)
	}
	t.Cleanup(func() {
		_ = debugLogConfigure("", false)
	})

	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			return newMockTUNDevice(mtu), nil
		},
		func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			if node.Name == "blocked" {
				return exit.DialResult{}, exit.ErrUDPBlocked
			}
			return exit.DialResult{
				Session:  stubExitSession{},
				PathKind: "direct-wan",
			}, nil
		},
	)

	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"tokyo-vps","host_key":"` + hostKey + `"},{"name":"blocked","host_key":"` + hostKey + `"}]`

	reply := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", nodes, "", "bypass:86", ""))
	id, _ := reply["id"].(string)
	if id == "" {
		t.Fatalf("tunStartJSON failed: %v", reply)
	}

	_ = tunSetDefaultInterface(id, 7)
	_ = tunSetExit(id, "tokyo-vps")
	_ = tunSetDefaultInterface(id, 12)
	_ = tunSetExit(id, "blocked")
	_ = tunStop(id)

	data, err := os.ReadFile(filepath.Join(logDir, "debug.log"))
	if err != nil {
		t.Fatalf("read debug.log: %v", err)
	}
	got := string(data)
	wantLines := []string{
		"[tun] tun: start mtu=1360 policy=bypass:86 exit=",
		"[tun] tun: default interface 0 -> 7 reset=false",
		"[tun] tun: set exit node=tokyo-vps",
		"[tun] exit: select node=tokyo-vps",
		"[tun] exit: selected node=tokyo-vps path=direct-wan",
		"[tun] tun: set exit ok node=tokyo-vps status=direct-wan",
		"[tun] tun: default interface 7 -> 12 reset=true",
		"[tun] exit: reset transport node=tokyo-vps",
		"[tun] tun: set exit node=blocked",
		"[tun] tun: set exit failed node=blocked",
		"[tun] tun: stop",
	}
	for _, want := range wantLines {
		if !strings.Contains(got, want) {
			t.Errorf("debug.log missing %q\nfull log:\n%s", want, got)
		}
	}
}

type blockingTunClient struct {
	started chan struct{}
	errCh   chan error

	mu    sync.Mutex
	genCh chan struct{}
}

func newBlockingTunClient() *blockingTunClient {
	return &blockingTunClient{
		started: make(chan struct{}, 1),
		errCh:   make(chan error, 1),
		genCh:   make(chan struct{}),
	}
}

func (b *blockingTunClient) DialContext(ctx context.Context, _, _ string) (net.Conn, error) {
	b.mu.Lock()
	genCh := b.genCh
	b.mu.Unlock()

	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-genCh:
			cancel()
		case <-dctx.Done():
		}
	}()

	b.started <- struct{}{}
	<-dctx.Done()
	b.errCh <- dctx.Err()
	return nil, dctx.Err()
}

func (b *blockingTunClient) ExitClientConfig(logw io.Writer, onStatusChange func(exit.ExitNode, exit.Status)) exit.ClientConfig {
	return exit.ClientConfig{
		Dial:           b.DialExit,
		OnStatusChange: onStatusChange,
		Log:            logw,
	}
}

func (b *blockingTunClient) DialExit(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
	return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
}

func (b *blockingTunClient) SetNodes([]tnet.Node) {}

func (b *blockingTunClient) NotifyNetworkChange() {
	b.mu.Lock()
	close(b.genCh)
	b.genCh = make(chan struct{})
	b.mu.Unlock()
}

func (b *blockingTunClient) Close() error {
	b.mu.Lock()
	select {
	case <-b.genCh:
	default:
		close(b.genCh)
	}
	b.mu.Unlock()
	return nil
}

// TestTunSetDefaultInterfaceDoesNotStallBehindInFlightNodeDial verifies that an
// interface switch (roam) cancels an in-flight node dial immediately and resets
// exitClient without blocking for the 15s node dial timeout.
func TestTunSetDefaultInterfaceDoesNotStallBehindInFlightNodeDial(t *testing.T) {
	bc := newBlockingTunClient()

	origOpen := openTUNFromFD
	origCloseFD := closeOwnedTUNFD
	origOpenClient := tunOpenClient
	openTUNFromFD = func(fd, mtu int) (wgtun.Device, error) { return newMockTUNDevice(mtu), nil }
	closeOwnedTUNFD = func(int) {}
	tunOpenClient = func(tnet.Config) (tunsession.Client, error) { return bc, nil }
	t.Cleanup(func() {
		openTUNFromFD = origOpen
		closeOwnedTUNFD = origCloseFD
		tunOpenClient = origOpenClient
		setTunProtectCallback(nil)
		setTunStatusCallback(nil)
	})

	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"tokyo-vps","host_key":"` + hostKey + `"},{"name":"laptop","host_key":"` + hostKey + `"}]`

	start := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", nodes, "tokyo-vps", "all", ""))
	id, _ := start["id"].(string)
	if id == "" {
		t.Fatalf("tunStartJSON failed: %v", start)
	}
	t.Cleanup(func() { _ = tunStop(id) })

	// Bind initial interface (0 -> 7, no reset).
	if got := decodeReply(t, tunSetDefaultInterface(id, 7)); got["ok"] != true {
		t.Fatalf("tunSetDefaultInterface(7) = %v, want ok:true", got)
	}

	// Start an in-flight node dial that would otherwise block for 15s.
	sess := lookupTUN(id)
	dialDone := make(chan error, 1)
	go func() {
		_, err := sess.DialNode(context.Background(), "laptop", 8080)
		dialDone <- err
	}()
	select {
	case <-bc.started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight node dial did not start within 2s")
	}

	// Trigger interface switch (7 -> 15): must return promptly, cancel the
	// in-flight node dial, and reset exitClient.
	roamStart := time.Now()
	if got := decodeReply(t, tunSetDefaultInterface(id, 15)); got["ok"] != true {
		t.Fatalf("tunSetDefaultInterface(15) = %v, want ok:true", got)
	}
	if elapsed := time.Since(roamStart); elapsed > 500*time.Millisecond {
		t.Fatalf("tunSetDefaultInterface blocked for %v behind in-flight node dial, want <500ms", elapsed)
	}

	// exitClient must have been reset immediately (status=idle, node retained).
	if st := decodeReply(t, tunStatus(id)); st["node"] != "tokyo-vps" || st["status"] != "idle" {
		t.Fatalf("tunStatus after roam = %v, want node:'tokyo-vps' status:'idle'", st)
	}

	select {
	case err := <-dialDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight DialNode err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight DialNode did not unblock promptly after roam")
	}
	select {
	case err := <-bc.errCh:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("blockingTunClient saw err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blockingTunClient did not observe cancellation")
	}
}

type dualPathTunNodeDialer struct {
	dialCalls atomic.Int32
	rawCalls  atomic.Int32
	cl        *ssh.Client
}

func (d *dualPathTunNodeDialer) Dial(_ context.Context, _ string, _ ssh.PublicKey) (*ssh.Client, func(), error) {
	d.dialCalls.Add(1)
	return d.cl, func() {}, nil
}

func (d *dualPathTunNodeDialer) DialRaw(_ context.Context, _ string) (net.Conn, error) {
	d.rawCalls.Add(1)
	c1, c2 := net.Pipe()
	go func() {
		_, _ = c2.Write([]byte("SSH-2.0-inner\r\n"))
		_ = c2.Close()
	}()
	return c1, nil
}

// startDirectTCPIPSSHClient starts an in-process SSH server that accepts
// "direct-tcpip" channels and writes "direct-tcpip:<host>:<port>" on each
// channel, returning a connected *ssh.Client.
func startDirectTCPIPSSHClient(t *testing.T) (*ssh.Client, func()) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(host): %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("NewSignerFromKey(host): %v", err)
	}
	_, cliPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey(client): %v", err)
	}
	cliSigner, err := ssh.NewSignerFromKey(cliPriv)
	if err != nil {
		t.Fatalf("NewSignerFromKey(client): %v", err)
	}

	srvCfg := &ssh.ServerConfig{
		PublicKeyCallback: func(ssh.ConnMetadata, ssh.PublicKey) (*ssh.Permissions, error) {
			return &ssh.Permissions{}, nil
		},
	}
	srvCfg.AddHostKey(hostSigner)

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		defer ln.Close()
		sConn, err := ln.Accept()
		if err != nil {
			return
		}
		defer sConn.Close()
		sc, chans, reqs, err := ssh.NewServerConn(sConn, srvCfg)
		if err != nil {
			return
		}
		go ssh.DiscardRequests(reqs)
		for nc := range chans {
			if nc.ChannelType() != "direct-tcpip" {
				_ = nc.Reject(ssh.UnknownChannelType, "unsupported")
				continue
			}
			var payload struct {
				Host       string
				Port       uint32
				OriginAddr string
				OriginPort uint32
			}
			if err := ssh.Unmarshal(nc.ExtraData(), &payload); err != nil {
				_ = nc.Reject(ssh.Prohibited, "bad payload")
				continue
			}
			ch, chReqs, err := nc.Accept()
			if err != nil {
				continue
			}
			go ssh.DiscardRequests(chReqs)
			go func(c ssh.Channel, h string, p uint32) {
				defer c.Close()
				_, _ = io.WriteString(c, "direct-tcpip:"+net.JoinHostPort(h, strconv.FormatUint(uint64(p), 10)))
			}(ch, payload.Host, payload.Port)
		}
		_ = sc.Wait()
	}()

	cConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		_ = ln.Close()
		<-srvDone
		t.Fatalf("net.Dial: %v", err)
	}
	cliCfg := &ssh.ClientConfig{
		User:            "tunn",
		Auth:            []ssh.AuthMethod{ssh.PublicKeys(cliSigner)},
		HostKeyCallback: ssh.FixedHostKey(hostSigner.PublicKey()),
	}
	sc, chans, reqs, err := ssh.NewClientConn(cConn, "workstation-a.tunn", cliCfg)
	if err != nil {
		_ = cConn.Close()
		_ = ln.Close()
		<-srvDone
		t.Fatalf("NewClientConn: %v", err)
	}
	cl := ssh.NewClient(sc, chans, reqs)
	cleanup := func() {
		_ = cl.Close()
		_ = cConn.Close()
		_ = ln.Close()
		<-srvDone
	}
	return cl, cleanup
}

// TestTunSessionDialNodePort22VsDirectTCPIP verifies that Session.DialNode
// routes port 22 directly through RawNodeDialer.DialRaw while port 8080 routes
// through pooled Dial + direct-tcpip.
func TestTunSessionDialNodePort22VsDirectTCPIP(t *testing.T) {
	cl, cleanup := startDirectTCPIPSSHClient(t)
	t.Cleanup(cleanup)

	dialer := &dualPathTunNodeDialer{cl: cl}
	nodePool := exitdial.NewNodePool(exitdial.NodePoolConfig{Dialer: dialer})

	origOpen := openTUNFromFD
	origCloseFD := closeOwnedTUNFD
	origOpenClient := tunOpenClient
	openTUNFromFD = func(fd, mtu int) (wgtun.Device, error) { return newMockTUNDevice(mtu), nil }
	closeOwnedTUNFD = func(int) {}
	tunOpenClient = func(tnet.Config) (tunsession.Client, error) {
		return &fakeTunClient{
			dialContextFn: func(ctx context.Context, _, addr string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(addr)
				if err != nil {
					return nil, err
				}
				return nodePool.DialNode(ctx, host, port)
			},
			dialExitFn: func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
			},
			setNodesFn: func(nodes []tnet.Node) {
				entries := make([]exitdial.NodeEntry, len(nodes))
				for i, n := range nodes {
					entries[i] = exitdial.NodeEntry{Name: n.Name, HostKey: n.HostKey}
				}
				nodePool.UpdateNodes(entries)
			},
			notifyFn: nodePool.Reset,
			closeFn: func() error {
				nodePool.Close()
				return nil
			},
		}, nil
	}
	t.Cleanup(func() {
		openTUNFromFD = origOpen
		closeOwnedTUNFD = origCloseFD
		tunOpenClient = origOpenClient
		setTunProtectCallback(nil)
		setTunStatusCallback(nil)
	})

	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"workstation-a","host_key":"` + hostKey + `"}]`

	start := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", nodes, "", "all", ""))
	id, _ := start["id"].(string)
	if id == "" {
		t.Fatalf("tunStartJSON failed: %v", start)
	}
	t.Cleanup(func() { _ = tunStop(id) })

	sess := lookupTUN(id)
	if sess == nil {
		t.Fatal("lookupTUN returned nil")
	}

	// Port 22 must route through DialRaw without invoking pooled Dial.
	conn22, err := sess.DialNode(context.Background(), "workstation-a", 22)
	if err != nil {
		t.Fatalf("Session.DialNode(22): %v", err)
	}
	got22, err := io.ReadAll(conn22)
	_ = conn22.Close()
	if err != nil {
		t.Fatalf("ReadAll(port 22): %v", err)
	}
	if string(got22) != "SSH-2.0-inner\r\n" {
		t.Fatalf("port 22 payload = %q, want %q", string(got22), "SSH-2.0-inner\r\n")
	}
	if dialer.rawCalls.Load() != 1 || dialer.dialCalls.Load() != 0 {
		t.Fatalf("after port 22: rawCalls=%d dialCalls=%d, want 1/0", dialer.rawCalls.Load(), dialer.dialCalls.Load())
	}

	// Port 8080 must route through pooled Dial + direct-tcpip to localhost:8080.
	conn8080, err := sess.DialNode(context.Background(), "workstation-a", 8080)
	if err != nil {
		t.Fatalf("Session.DialNode(8080): %v", err)
	}
	got8080, err := io.ReadAll(conn8080)
	_ = conn8080.Close()
	if err != nil {
		t.Fatalf("ReadAll(port 8080): %v", err)
	}
	if string(got8080) != "direct-tcpip:localhost:8080" {
		t.Fatalf("port 8080 payload = %q, want %q", string(got8080), "direct-tcpip:localhost:8080")
	}
	if dialer.rawCalls.Load() != 1 || dialer.dialCalls.Load() != 1 {
		t.Fatalf("after port 8080: rawCalls=%d dialCalls=%d, want 1/1", dialer.rawCalls.Load(), dialer.dialCalls.Load())
	}
}

func TestTunStatusCallbackAndStop(t *testing.T) {
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			return newMockTUNDevice(mtu), nil
		},
		func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			if node.Name == "relay-node" {
				return exit.DialResult{Session: stubExitSession{}, PathKind: "peer-relay"}, nil
			}
			return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
		},
	)

	type statusCall struct {
		id     string
		node   string
		status string
	}
	var (
		mu    sync.Mutex
		calls []statusCall
	)
	takeCalls := func() []statusCall {
		mu.Lock()
		defer mu.Unlock()
		out := append([]statusCall(nil), calls...)
		calls = nil
		return out
	}

	setTunStatusCallback(func(id, node, status string) {
		mu.Lock()
		calls = append(calls, statusCall{id: id, node: node, status: status})
		mu.Unlock()
	})

	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"exit-1","host_key":"` + hostKey + `"},{"name":"relay-node","host_key":"` + hostKey + `"}]`

	start := decodeReply(t, testTunStartJSON(t, 11, 1360, "127.0.0.1:2222", key, "", nodes, "exit-1", "all", ""))
	id, _ := start["id"].(string)
	if id == "" {
		t.Fatalf("tunStartJSON failed: %v", start)
	}
	t.Cleanup(func() { _ = tunStop(id) })

	// Start with exit-1 notifies (id, "exit-1", "direct-wan").
	got := takeCalls()
	if len(got) != 1 || got[0] != (statusCall{id: id, node: "exit-1", status: "direct-wan"}) {
		t.Fatalf("after tunStartJSON calls = %+v, want [{%s exit-1 direct-wan}]", got, id)
	}

	// Switching exit node notifies (id, "relay-node", "peer-relay").
	if rep := decodeReply(t, tunSetExit(id, "relay-node")); rep["ok"] != true {
		t.Fatalf("tunSetExit failed: %v", rep)
	}
	got = takeCalls()
	if len(got) != 1 || got[0] != (statusCall{id: id, node: "relay-node", status: "peer-relay"}) {
		t.Fatalf("after tunSetExit calls = %+v, want [{%s relay-node peer-relay}]", got, id)
	}

	// Removing selected node via tunUpdateNodes triggers ClearIfSelected -> (id, "", "idle").
	if rep := decodeReply(t, tunUpdateNodes(id, `[{"name":"exit-1","host_key":"`+hostKey+`"}]`)); rep["ok"] != true {
		t.Fatalf("tunUpdateNodes failed: %v", rep)
	}
	got = takeCalls()
	if len(got) != 1 || got[0] != (statusCall{id: id, node: "", status: "idle"}) {
		t.Fatalf("after tunUpdateNodes removal calls = %+v, want [{%s  idle}]", got, id)
	}

	// Re-select exit-1 so session is active before tunStop.
	if rep := decodeReply(t, tunSetExit(id, "exit-1")); rep["ok"] != true {
		t.Fatalf("tunSetExit(exit-1) failed: %v", rep)
	}
	_ = takeCalls()

	// tunStop must not fire status callback and subsequent mutations must not fire.
	sess := lookupTUN(id)
	if rep := decodeReply(t, tunStop(id)); rep["ok"] != true {
		t.Fatalf("tunStop failed: %v", rep)
	}
	if sess != nil {
		// Even if SetDefaultInterface or UpdateNodes is called on the closed session,
		// no further status callbacks may fire.
		sess.SetDefaultInterface(1)
		sess.SetDefaultInterface(2)
		sess.UpdateNodes(nil)
	}
	if got = takeCalls(); len(got) != 0 {
		t.Fatalf("after tunStop calls = %+v, want none", got)
	}
}

func TestTunStartStatusCallbackSeesRegisteredInstance(t *testing.T) {
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			return newMockTUNDevice(mtu), nil
		},
		func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			if node.Name == "blocked" {
				return exit.DialResult{}, exit.ErrUDPBlocked
			}
			return exit.DialResult{
				Session:  stubExitSession{},
				PathKind: "direct-wan",
			}, nil
		},
	)

	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"exit-1","host_key":"` + hostKey + `"},{"name":"blocked","host_key":"` + hostKey + `"}]`

	// 1. Successful start with non-empty exitNode: synchronous tunStatus(id) inside
	//    the status callback must see the registered instance (no unknown tun instance).
	var (
		mu             sync.Mutex
		callbackCount  int
		statusInCB     map[string]any
		registeredInCB bool
	)
	setTunStatusCallback(func(id, node, status string) {
		st := decodeReply(t, tunStatus(id))
		reg := lookupTUN(id) != nil
		mu.Lock()
		callbackCount++
		statusInCB = st
		registeredInCB = reg
		mu.Unlock()
	})

	start := decodeReply(t, testTunStartJSON(t, 12, 1360, "127.0.0.1:2222", key, "", nodes, "exit-1", "bypass:86", ""))
	id, _ := start["id"].(string)
	if id == "" {
		t.Fatalf("tunStartJSON failed: %v", start)
	}
	t.Cleanup(func() { _ = tunStop(id) })

	mu.Lock()
	gotCount := callbackCount
	gotStatus := statusInCB
	gotRegistered := registeredInCB
	mu.Unlock()
	if gotCount != 1 {
		t.Fatalf("callbackCount = %d, want 1", gotCount)
	}
	if !gotRegistered {
		t.Fatal("lookupTUN(id) returned nil inside tunStartJSON status callback")
	}
	if gotStatus["ok"] != true || gotStatus["node"] != "exit-1" || gotStatus["status"] != "direct-wan" || gotStatus["policy"] != "bypass:86" {
		t.Fatalf("tunStatus(id) inside tunStartJSON callback = %v, want ok:true node:exit-1 status:direct-wan policy:bypass:86", gotStatus)
	}

	// 2. Failed start (initial exit dial fails): status callback must NOT fire.
	var failCallbackCount atomic.Int32
	setTunStatusCallback(func(id, node, status string) {
		failCallbackCount.Add(1)
	})
	failRep := decodeReply(t, testTunStartJSON(t, 13, 1360, "127.0.0.1:2222", key, "", nodes, "blocked", "all", ""))
	if failRep["error"] == nil {
		t.Fatalf("testTunStartJSON(t, blocked) = %v, want error", failRep)
	}
	if got := failCallbackCount.Load(); got != 0 {
		t.Fatalf("status callback fired %d times on failed tunStartJSON, want 0", got)
	}

	// 3. Re-entrant tunStop(id) inside tunStartJSON status callback must succeed without deadlock.
	var stopReplyInCB map[string]any
	setTunStatusCallback(func(cbID, node, status string) {
		stopReplyInCB = decodeReply(t, tunStop(cbID))
	})
	stopStart := decodeReply(t, testTunStartJSON(t, 14, 1360, "127.0.0.1:2222", key, "", nodes, "exit-1", "all", ""))
	stopID, _ := stopStart["id"].(string)
	if stopID == "" {
		t.Fatalf("tunStartJSON (re-entrant stop) failed: %v", stopStart)
	}
	if stopReplyInCB["ok"] != true {
		t.Fatalf("tunStop(id) inside tunStartJSON callback = %v, want ok:true", stopReplyInCB)
	}
	if lookupTUN(stopID) != nil {
		t.Fatalf("instance %s still registered after re-entrant tunStop", stopID)
	}
}

func TestTunNotifyNetworkChange(t *testing.T) {
	// Unknown handle returns error JSON.
	if got := decodeReply(t, tunNotifyNetworkChange("tun-missing")); got["error"] == nil {
		t.Fatalf("tunNotifyNetworkChange(missing) = %v, want error", got)
	}

	bc := newBlockingTunClient()
	origOpen := openTUNFromFD
	origCloseFD := closeOwnedTUNFD
	origOpenClient := tunOpenClient
	openTUNFromFD = func(fd, mtu int) (wgtun.Device, error) { return newMockTUNDevice(mtu), nil }
	closeOwnedTUNFD = func(int) {}
	tunOpenClient = func(tnet.Config) (tunsession.Client, error) { return bc, nil }
	t.Cleanup(func() {
		openTUNFromFD = origOpen
		closeOwnedTUNFD = origCloseFD
		tunOpenClient = origOpenClient
		setTunProtectCallback(nil)
		setTunStatusCallback(nil)
	})

	key, hostKey := testKeyPEM(t)
	nodes := `[{"name":"tokyo-vps","host_key":"` + hostKey + `"},{"name":"laptop","host_key":"` + hostKey + `"}]`

	start := decodeReply(t, testTunStartJSON(t, 9, 1360, "127.0.0.1:2222", key, "", nodes, "tokyo-vps", "all", ""))
	id, _ := start["id"].(string)
	if id == "" {
		t.Fatalf("tunStartJSON failed: %v", start)
	}
	t.Cleanup(func() { _ = tunStop(id) })

	sess := lookupTUN(id)
	dialDone := make(chan error, 1)
	go func() {
		_, err := sess.DialNode(context.Background(), "laptop", 8080)
		dialDone <- err
	}()
	select {
	case <-bc.started:
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight node dial did not start within 2s")
	}

	roamStart := time.Now()
	if got := decodeReply(t, tunNotifyNetworkChange(id)); got["ok"] != true {
		t.Fatalf("tunNotifyNetworkChange = %v, want ok:true", got)
	}
	if elapsed := time.Since(roamStart); elapsed > 500*time.Millisecond {
		t.Fatalf("tunNotifyNetworkChange blocked for %v, want <500ms", elapsed)
	}
	if st := decodeReply(t, tunStatus(id)); st["node"] != "tokyo-vps" || st["status"] != "idle" {
		t.Fatalf("tunStatus after notify_network_change = %v, want node:'tokyo-vps' status:'idle'", st)
	}
	select {
	case err := <-dialDone:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("in-flight DialNode err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("in-flight DialNode did not unblock promptly after tunNotifyNetworkChange")
	}
}

func TestTunNetworkConfigPureAndStateless(t *testing.T) {
	openCalled := false
	clientCalled := false
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			openCalled = true
			return nil, errors.New("must not be called")
		},
		func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{}, errors.New("must not be called")
		},
	)
	origOpenClient := tunOpenClient
	tunOpenClient = func(cfg tnet.Config) (tunsession.Client, error) {
		clientCalled = true
		return origOpenClient(cfg)
	}

	tunMu.Lock()
	beforeInstances := len(tunInstances)
	tunMu.Unlock()

	raw := tunNetworkConfig()
	if openCalled || clientCalled {
		t.Fatalf("tunNetworkConfig must be pure/stateless: openCalled=%v clientCalled=%v", openCalled, clientCalled)
	}
	tunMu.Lock()
	afterInstances := len(tunInstances)
	tunMu.Unlock()
	if afterInstances != beforeInstances {
		t.Fatalf("tunNetworkConfig mutated tunInstances: before=%d after=%d", beforeInstances, afterInstances)
	}

	var got tunNetworkConfigReply
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("unmarshal tunNetworkConfig: %v (raw=%s)", err, raw)
	}
	if !got.OK {
		t.Fatalf("tunNetworkConfig ok = false, want true")
	}
	if got.MTU != platformTUNProfile().effectiveMTU() {
		t.Fatalf("tunNetworkConfig mtu = %d, want %d", got.MTU, platformTUNProfile().effectiveMTU())
	}
	if got.LocalAddress != "198.18.0.2" || got.PrefixLength != 15 || got.SubnetMask != "255.254.0.0" || got.DNSAddress != "198.18.0.1" {
		t.Fatalf("unexpected network config addresses: %+v", got)
	}
	wantExcluded := []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"127.0.0.0/8",
		"169.254.0.0/16",
	}
	if !slices.Equal(got.ExcludedIPv4CIDRs, wantExcluded) {
		t.Fatalf("excluded_ipv4_cidrs = %v, want %v", got.ExcludedIPv4CIDRs, wantExcluded)
	}
	if len(got.IncludedIPv4CIDRs) == 0 || got.IncludedIPv4CIDRs[0] != "0.0.0.0/5" {
		t.Fatalf("included_ipv4_cidrs = %v, want non-empty starting with 0.0.0.0/5", got.IncludedIPv4CIDRs)
	}

	iosCfg := tunNetworkConfigForMTU(iosTUNMTU)
	if !iosCfg.OK || iosCfg.MTU != 4064 {
		t.Fatalf("tunNetworkConfigForMTU(iosTUNMTU) = %+v, want ok:true mtu:4064", iosCfg)
	}
}

func TestSanitizeOSUpstreamDNS(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty",
			in:   "",
			want: "",
		},
		{
			name: "whitespace_and_default_only",
			in:   "  , default , DEFAULT ",
			want: "",
		},
		{
			name: "rejects_all_loop_and_unusable_ranges",
			in: strings.Join([]string{
				"0.0.0.0",
				"0.1.2.3:53",
				"127.0.0.1",
				"127.0.0.53:53",
				"169.254.0.1",
				"169.254.169.254:53",
				"198.18.0.1",
				"198.18.0.2:53",
				"198.19.255.254",
				"224.0.0.251",
				"240.0.0.1",
				"255.255.255.255",
				"::",
				"[::]:53",
				"::1",
				"[::1]:5353",
				"fe80::1",
				"fe80::1%en0",
				"[febf::1%wlan0]:53",
				"ff02::fb",
				"::ffff:198.18.0.1",
				"[::ffff:127.0.0.1]:53",
				"not-an-ip",
				"192.168.1.1:0",
				"192.168.1.1:99999",
				"[2606:4700:4700::1111]:0",
				"[2606:4700:4700::1111",
			}, ","),
			want: "",
		},
		{
			name: "preserves_order_unmaps_v4_dedups_and_appends_default",
			in: strings.Join([]string{
				"198.18.0.1:53",
				"192.168.1.1",
				"[::ffff:192.168.1.1]:53",
				"::ffff:8.8.8.8",
				"[::ffff:8.8.4.4]:5353",
				"2606:4700:4700::1111%en0",
				"[2606:4700:4700::1111]:",
				"[2001:4860:4860::8888]:5353",
				"192.168.1.1:53",
				"198.17.0.1",
				"198.20.0.1",
				"223.5.5.5:",
			}, ", "),
			want: "192.168.1.1:53,8.8.8.8:53,8.8.4.4:5353,[2606:4700:4700::1111]:53,[2001:4860:4860::8888]:5353,198.17.0.1:53,198.20.0.1:53,223.5.5.5:53,default",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := sanitizeOSUpstreamDNS(tc.in); got != tc.want {
				t.Fatalf("sanitizeOSUpstreamDNS(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestTunStartJSONAtomicAndUniformReplies(t *testing.T) {
	var openedMTU int
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			openedMTU = mtu
			return newMockTUNDevice(mtu), nil
		},
		func(_ context.Context, node exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
		},
	)

	key, hostKey := testKeyPEM(t)
	cfgJSON := `{
		"mtu": 0,
		"relay": "127.0.0.1:2222",
		"host_key": "` + hostKey + `",
		"nodes": [{"name": "tokyo-vps", "host_key": "` + hostKey + `"}],
		"exit_node": "tokyo-vps",
		"route_policy": "bypass:86",
		"upstream_dns": "198.18.0.1,127.0.0.1,192.168.1.1,2606:4700:4700::1111",
		"initial_if_index": 7,
		"rewrite_hosts": ["laptop.tunn:22879"]
	}`

	reply := decodeReply(t, tunStartJSON(9, key, cfgJSON))
	if reply["ok"] != true {
		t.Fatalf("tunStartJSON reply ok = %v, want true (full=%v)", reply["ok"], reply)
	}
	id, _ := reply["id"].(string)
	if !strings.HasPrefix(id, "tun-") {
		t.Fatalf("tunStartJSON id = %q, want tun- prefix", id)
	}
	t.Cleanup(func() { _ = tunStop(id) })

	if reply["node"] != "tokyo-vps" || reply["status"] != "direct-wan" || reply["policy"] != "bypass:86" {
		t.Fatalf("tunStartJSON reply = %v, want node:tokyo-vps status:direct-wan policy:bypass:86", reply)
	}
	if openedMTU != platformTUNProfile().effectiveMTU() {
		t.Fatalf("mtu=0 resolved to %d, want platform default %d", openedMTU, platformTUNProfile().effectiveMTU())
	}
	sess := lookupTUN(id)
	if sess == nil || sess.InterfaceIndex() != 7 {
		t.Fatalf("sess.InterfaceIndex() = %v, want 7", sess)
	}

	// Uniform policy field also returned on tunSetExit.
	setExit := decodeReply(t, tunSetExit(id, ""))
	if setExit["ok"] != true || setExit["node"] != "" || setExit["status"] != "idle" || setExit["policy"] != "bypass:86" {
		t.Fatalf("tunSetExit reply = %v, want ok:true node:'' status:idle policy:bypass:86", setExit)
	}

	// Explicit MTU and route policy also return ok:true and canonical policy.
	explicit := decodeReply(t, testTunStartJSON(t, 10, 1400, "127.0.0.1:2222", key, hostKey, `[]`, "", "only:86", ""))
	explicitID, _ := explicit["id"].(string)
	if explicit["ok"] != true || explicit["policy"] != "only:86" || !strings.HasPrefix(explicitID, "tun-") {
		t.Fatalf("explicit tunStartJSON reply = %v, want ok:true policy:only:86", explicit)
	}
	if openedMTU != 1400 {
		t.Fatalf("explicit mtu=1400 opened with %d, want 1400", openedMTU)
	}
	defer tunStop(explicitID)
}

func TestTunStartJSONValidationAndFDCloseOnError(t *testing.T) {
	var closedFDs []int
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			return nil, errors.New("open failed")
		},
		func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{}, errors.New("unused")
		},
	)
	closeOwnedTUNFD = func(fd int) {
		closedFDs = append(closedFDs, fd)
	}

	key, _ := testKeyPEM(t)
	cases := []struct {
		name      string
		fd        int
		keyPEM    string
		cfgJSON   string
		wantClose bool
	}{
		{"empty_config", 101, key, "", true},
		{"null_config", 102, key, "null", true},
		{"array_config", 103, key, "[]", true},
		{"malformed_json", 104, key, "{bad", true},
		{"negative_mtu", 105, key, `{"mtu":-1}`, true},
		{"negative_if_index", 106, key, `{"initial_if_index":-1}`, true},
		{"key_smuggled_in_config_json_ignored", 107, "", `{"key_pem":` + mustJSONQuote(t, key) + `,"relay":"127.0.0.1:2222"}`, true},
		{"invalid_policy", 108, key, `{"relay":"127.0.0.1:2222","route_policy":"bad:policy"}`, true},
		{"zero_fd_not_closed", 0, key, "{bad", false},
	}

	for _, tc := range cases {
		closedFDs = nil
		reply := decodeReply(t, tunStartJSON(tc.fd, tc.keyPEM, tc.cfgJSON))
		if reply["error"] == nil {
			t.Errorf("%s: got %v, want error", tc.name, reply)
		}
		if tc.wantClose && !slices.Contains(closedFDs, tc.fd) {
			t.Errorf("%s: closedFDs = %v, want %d closed", tc.name, closedFDs, tc.fd)
		}
		if !tc.wantClose && len(closedFDs) != 0 {
			t.Errorf("%s: closedFDs = %v, want none", tc.name, closedFDs)
		}
	}
}

func testTunStartJSON(t *testing.T, fd, mtu int, relay, keyPEM, hostKeyLine, nodesJSON, exitNode, routePolicy, upstreamDNS string) string {
	t.Helper()
	var nodes []exitdial.NodeEntry
	if strings.TrimSpace(nodesJSON) != "" {
		if err := json.Unmarshal([]byte(nodesJSON), &nodes); err != nil {
			t.Fatalf("testTunStartJSON bad nodesJSON %q: %v", nodesJSON, err)
		}
	}
	cfgBytes, err := json.Marshal(tunStartConfig{
		MTU:         mtu,
		Relay:       relay,
		HostKey:     hostKeyLine,
		Nodes:       nodes,
		ExitNode:    exitNode,
		RoutePolicy: routePolicy,
		UpstreamDNS: upstreamDNS,
	})
	if err != nil {
		t.Fatalf("testTunStartJSON marshal: %v", err)
	}
	return tunStartJSON(fd, keyPEM, string(cfgBytes))
}

func mustJSONQuote(t *testing.T, s string) string {
	t.Helper()
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	return string(b)
}

func TestTunSetUpstreamDNS(t *testing.T) {
	installTunTestSeams(t,
		func(fd, mtu int) (wgtun.Device, error) {
			return newMockTUNDevice(mtu), nil
		},
		func(_ context.Context, _ exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{}, errors.New("unused")
		},
	)

	// Unknown handle fails closed.
	if got := decodeReply(t, tunSetUpstreamDNS("tun-missing", "192.168.1.1")); got["error"] == nil {
		t.Fatalf("tunSetUpstreamDNS(missing) = %v, want error", got)
	}

	key, hostKey := testKeyPEM(t)
	start := decodeReply(t, testTunStartJSON(t, 11, 1360, "127.0.0.1:2222", key, hostKey, `[]`, "", "bypass:86", "192.168.1.1"))
	id, _ := start["id"].(string)
	if id == "" {
		t.Fatalf("start failed: %v", start)
	}
	t.Cleanup(func() { _ = tunStop(id) })

	// Valid CSV with mixed loop/unusable entries succeeds and logs sanitized list.
	if got := decodeReply(t, tunSetUpstreamDNS(id, "198.18.0.1,127.0.0.1,10.0.0.53,2606:4700:4700::1111")); got["ok"] != true {
		t.Fatalf("tunSetUpstreamDNS(valid) = %v, want ok:true", got)
	}
	// Empty or loop-only CSV reverts to policy defaults cleanly.
	if got := decodeReply(t, tunSetUpstreamDNS(id, "")); got["ok"] != true {
		t.Fatalf("tunSetUpstreamDNS(empty) = %v, want ok:true", got)
	}
	if got := decodeReply(t, tunSetUpstreamDNS(id, "198.18.0.1,::1,fe80::1")); got["ok"] != true {
		t.Fatalf("tunSetUpstreamDNS(unusable) = %v, want ok:true", got)
	}

	// Stopped handle fails closed.
	_ = tunStop(id)
	if got := decodeReply(t, tunSetUpstreamDNS(id, "1.1.1.1")); got["error"] == nil {
		t.Fatalf("tunSetUpstreamDNS(stopped) = %v, want error", got)
	}
}
