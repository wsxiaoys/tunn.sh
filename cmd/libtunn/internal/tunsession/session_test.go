package tunsession

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/net/dns/dnsmessage"
	wgtun "golang.zx2c4.com/wireguard/tun"
	"gvisor.dev/gvisor/pkg/buffer"
	"gvisor.dev/gvisor/pkg/tcpip"
	"gvisor.dev/gvisor/pkg/tcpip/adapters/gonet"
	"gvisor.dev/gvisor/pkg/tcpip/header"
	"gvisor.dev/gvisor/pkg/tcpip/link/channel"
	"gvisor.dev/gvisor/pkg/tcpip/network/ipv4"
	"gvisor.dev/gvisor/pkg/tcpip/stack"
	"gvisor.dev/gvisor/pkg/tcpip/transport/tcp"
	"gvisor.dev/gvisor/pkg/tcpip/transport/udp"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/tun"
)

type mockDevice struct {
	mtu       int
	events    chan wgtun.Event
	closeCh   chan struct{}
	closeOnce sync.Once
	closed    atomic.Bool
}

func newMockDevice() *mockDevice {
	return &mockDevice{
		mtu:     1360,
		events:  make(chan wgtun.Event, 1),
		closeCh: make(chan struct{}),
	}
}

func (m *mockDevice) File() *os.File { return nil }

func (m *mockDevice) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	<-m.closeCh
	return 0, os.ErrClosed
}

func (m *mockDevice) Write(bufs [][]byte, offset int) (int, error) {
	if m.closed.Load() {
		return 0, os.ErrClosed
	}
	return len(bufs), nil
}

func (m *mockDevice) MTU() (int, error)          { return m.mtu, nil }
func (m *mockDevice) Name() (string, error)      { return "mock-tun0", nil }
func (m *mockDevice) Events() <-chan wgtun.Event { return m.events }
func (m *mockDevice) BatchSize() int             { return 1 }

func (m *mockDevice) Close() error {
	m.closeOnce.Do(func() {
		m.closed.Store(true)
		close(m.closeCh)
		close(m.events)
	})
	return nil
}

type fakeClient struct {
	mu          sync.Mutex
	dialFn      func(ctx context.Context, network, addr string) (net.Conn, error)
	dialExitFn  func(ctx context.Context, node exit.ExitNode) (exit.DialResult, error)
	setNodesLog [][]tnet.Node
	notifyCount atomic.Int32
	closeCount  atomic.Int32
}

func (f *fakeClient) DialContext(ctx context.Context, network, addr string) (net.Conn, error) {
	if f.dialFn != nil {
		return f.dialFn(ctx, network, addr)
	}
	return nil, errors.New("unused")
}

func (f *fakeClient) DialExit(ctx context.Context, node exit.ExitNode) (exit.DialResult, error) {
	if f.dialExitFn != nil {
		return f.dialExitFn(ctx, node)
	}
	return exit.DialResult{}, errors.New("unused")
}

func (f *fakeClient) ExitClientConfig(logw io.Writer, onStatusChange func(exit.ExitNode, exit.Status)) exit.ClientConfig {
	return exit.ClientConfig{
		Dial:           f.DialExit,
		OnStatusChange: onStatusChange,
		Log:            logw,
	}
}

func (f *fakeClient) SetNodes(nodes []tnet.Node) {
	f.mu.Lock()
	f.setNodesLog = append(f.setNodesLog, slices.Clone(nodes))
	f.mu.Unlock()
}

func (f *fakeClient) NotifyNetworkChange() {
	f.notifyCount.Add(1)
}

func (f *fakeClient) Close() error {
	f.closeCount.Add(1)
	return nil
}

func (f *fakeClient) lastNodes() []tnet.Node {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.setNodesLog) == 0 {
		return nil
	}
	return f.setNodesLog[len(f.setNodesLog)-1]
}

type stubExitSession struct{}

func (stubExitSession) DialTCP(context.Context, string, uint16) (net.Conn, error) {
	return nil, errors.New("unused")
}

func (stubExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (stubExitSession) Close() error { return nil }

func testAuthorizedKey(t *testing.T) string {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("NewPublicKey: %v", err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))
}

func stubOpenClient(tnet.Config) (Client, error) {
	return &fakeClient{}, nil
}

type syncBuffer struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	notify chan struct{}
}

func newSyncBuffer() *syncBuffer {
	return &syncBuffer{notify: make(chan struct{}, 1)}
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	n, err := b.buf.Write(p)
	b.mu.Unlock()
	if b.notify != nil {
		select {
		case b.notify <- struct{}{}:
		default:
		}
	}
	return n, err
}

func (b *syncBuffer) waitMemLines(t *testing.T, want int, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for len(memLogLines(b.String())) < want {
		select {
		case <-b.notify:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %d mem log line(s); log:\n%s", want, b.String())
		}
	}
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var memLogLineRe = regexp.MustCompile(
	`^tun: mem heap_alloc=\d+\.\dMiB heap_inuse=\d+\.\dMiB heap_idle=\d+\.\dMiB heap_released=\d+\.\dMiB sys=\d+\.\dMiB gc=\d+ goroutines=\d+ tcp=\d+ udp=\d+ fakeip=\d+$`,
)

func memLogLines(raw string) []string {
	var out []string
	for _, line := range strings.Split(raw, "\n") {
		if strings.HasPrefix(line, "tun: mem ") {
			out = append(out, line)
		}
	}
	return out
}

func TestSessionPeriodicAndCloseMemLog(t *testing.T) {
	logBuf := newSyncBuffer()
	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: 20 * time.Millisecond,
		Log:            logBuf,
		OpenClient:     stubOpenClient,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	// Wait for at least one periodic mem log line.
	logBuf.waitMemLines(t, 1, 2*time.Second)

	beforeClose := len(memLogLines(logBuf.String()))
	sess.Close()

	// The background goroutine must have exited before Close returned.
	select {
	case <-sess.memLogDone:
	default:
		t.Fatal("memLogDone channel not closed after Session.Close()")
	}

	afterCloseLines := memLogLines(logBuf.String())
	if len(afterCloseLines) <= beforeClose {
		t.Fatalf("expected final mem log line on Close(): before=%d after=%d\nlog:\n%s",
			beforeClose, len(afterCloseLines), logBuf.String())
	}
	for _, line := range afterCloseLines {
		if !memLogLineRe.MatchString(line) {
			t.Errorf("mem log line %q does not match expected format", line)
		}
	}

	// memLogDone is already closed above, so the periodic ticker goroutine has
	// exited; a second Close is a no-op and emits no additional lines.
	countAtClose := len(afterCloseLines)
	sess.Close()
	if got := len(memLogLines(logBuf.String())); got != countAtClose {
		t.Fatalf("mem log lines continued after Close(): atClose=%d later=%d", countAtClose, got)
	}
}

func TestSessionDisabledPeriodicMemLogStillLogsOnClose(t *testing.T) {
	logBuf := newSyncBuffer()
	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: -1,
		Log:            logBuf,
		OpenClient:     stubOpenClient,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if sess.memLogDone != nil {
		t.Fatal("expected no periodic memLog goroutine when MemLogInterval < 0")
	}
	if lines := memLogLines(logBuf.String()); len(lines) != 0 {
		t.Fatalf("expected 0 periodic mem log lines before Close, got %d: %v", len(lines), lines)
	}

	sess.Close()
	lines := memLogLines(logBuf.String())
	if len(lines) != 1 {
		t.Fatalf("expected exactly 1 final mem log line on Close, got %d: %v", len(lines), lines)
	}
	if !memLogLineRe.MatchString(lines[0]) {
		t.Errorf("mem log line %q does not match expected format", lines[0])
	}
}

type toggleLogWriter struct {
	enabled atomic.Bool
	checks  atomic.Int32
	checked chan struct{}
	buf     *syncBuffer
}

func newToggleLogWriter() *toggleLogWriter {
	return &toggleLogWriter{
		checked: make(chan struct{}, 1),
		buf:     newSyncBuffer(),
	}
}

func (w *toggleLogWriter) Enabled() bool {
	w.checks.Add(1)
	select {
	case w.checked <- struct{}{}:
	default:
	}
	return w.enabled.Load()
}

func (w *toggleLogWriter) waitChecks(t *testing.T, want int32, timeout time.Duration) {
	t.Helper()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for w.checks.Load() < want {
		select {
		case <-w.checked:
		case <-deadline.C:
			t.Fatalf("timed out waiting for %d Enabled() checks, got %d", want, w.checks.Load())
		}
	}
}

func (w *toggleLogWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}

func TestSessionMemLogRespectsEnabledWriter(t *testing.T) {
	// 1. Disabled for entire lifetime: no periodic or Close watermark logs.
	disabledLog := newToggleLogWriter()
	sess1, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: 20 * time.Millisecond,
		Log:            disabledLog,
		OpenClient:     stubOpenClient,
	})
	if err != nil {
		t.Fatalf("Start(disabled): %v", err)
	}
	// Wait for at least 2 periodic ticks after Start() before closing.
	startChecks := disabledLog.checks.Load()
	disabledLog.waitChecks(t, startChecks+2, 2*time.Second)
	sess1.Close()
	if got := memLogLines(disabledLog.buf.String()); len(got) != 0 {
		t.Fatalf("expected 0 mem log lines while disabled, got %d: %v", len(got), got)
	}

	// 2. Starts disabled, then enabled dynamically: emits periodic and Close watermarks.
	toggleLog := newToggleLogWriter()
	sess2, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: 20 * time.Millisecond,
		Log:            toggleLog,
		OpenClient:     stubOpenClient,
	})
	if err != nil {
		t.Fatalf("Start(toggle): %v", err)
	}
	defer sess2.Close()
	// Wait for at least 2 periodic ticks while disabled.
	toggleStartChecks := toggleLog.checks.Load()
	toggleLog.waitChecks(t, toggleStartChecks+2, 2*time.Second)
	if got := memLogLines(toggleLog.buf.String()); len(got) != 0 {
		t.Fatalf("expected 0 mem log lines before enabling, got %d: %v", len(got), got)
	}

	toggleLog.enabled.Store(true)
	toggleLog.buf.waitMemLines(t, 1, 2*time.Second)
	beforeClose := len(memLogLines(toggleLog.buf.String()))
	sess2.Close()
	afterClose := memLogLines(toggleLog.buf.String())
	if len(afterClose) <= beforeClose {
		t.Fatalf("expected final mem log line on Close after enabling: before=%d after=%d", beforeClose, len(afterClose))
	}
}

func TestSessionOpenClientConfigAndLazyEngineHooks(t *testing.T) {
	var captured tnet.Config
	var preEngineResolver *net.Resolver
	var preEngineErr error
	logBuf := &syncBuffer{}

	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		Relay:          "127.0.0.1:2222",
		HostKeyPin:     testAuthorizedKey(t),
		MemLogInterval: -1,
		Log:            logBuf,
		OpenClient: func(cfg tnet.Config) (Client, error) {
			captured = cfg
			// Before tun.Start completes, engine is nil: Resolver returns nil
			// and ResolveDirect returns "tun: engine unavailable".
			preEngineResolver = cfg.Resolver()
			_, preEngineErr = cfg.ResolveDirect(context.Background(), "192.0.2.1")
			return &fakeClient{}, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	if captured.SocketControl == nil {
		t.Fatal("expected non-nil SocketControl in tnet.Config")
	}
	if captured.Resolver == nil {
		t.Fatal("expected non-nil Resolver in tnet.Config")
	}
	if captured.ResolveDirect == nil {
		t.Fatal("expected non-nil ResolveDirect in tnet.Config")
	}
	if captured.Logf == nil {
		t.Fatal("expected non-nil Logf in tnet.Config")
	}
	captured.Logf("tnet dialer test %s:%d", "laptop", 22)
	if !strings.Contains(logBuf.String(), "tnet dialer test laptop:22\n") {
		t.Fatalf("captured.Logf did not write through logw; got:\n%s", logBuf.String())
	}
	if preEngineResolver != nil {
		t.Fatalf("Resolver() before engine start = %v, want nil", preEngineResolver)
	}
	if preEngineErr == nil || !strings.Contains(preEngineErr.Error(), "tun: engine unavailable") {
		t.Fatalf("ResolveDirect before engine start err = %v, want 'tun: engine unavailable'", preEngineErr)
	}

	// After Start returns, the lazy closures reach the running TUN engine.
	if got := captured.Resolver(); got == nil {
		t.Fatal("Resolver() after Start returned nil, want non-nil")
	}
	ip, err := captured.ResolveDirect(context.Background(), "192.0.2.1")
	if err != nil {
		t.Fatalf("ResolveDirect(192.0.2.1) after Start: %v", err)
	}
	if want := netip.MustParseAddr("192.0.2.1"); ip != want {
		t.Fatalf("ResolveDirect(192.0.2.1) = %v, want %v", ip, want)
	}
}

func TestSessionStartOpenClientErrorClosesDevice(t *testing.T) {
	dev := newMockDevice()
	logBuf := &syncBuffer{}
	wantErr := errors.New("open boom")

	sess, err := Start(Config{
		Device:         dev,
		MTU:            1360,
		MemLogInterval: -1,
		Log:            logBuf,
		OpenClient: func(tnet.Config) (Client, error) {
			return nil, wantErr
		},
	})
	if !errors.Is(err, wantErr) {
		t.Fatalf("Start err = %v, want %v", err, wantErr)
	}
	if sess != nil {
		t.Fatalf("Start returned non-nil session on error: %v", sess)
	}
	if !dev.closed.Load() {
		t.Fatal("expected device to be closed when OpenClient fails")
	}
	if !strings.Contains(logBuf.String(), "open boom") {
		t.Fatalf("expected error to be logged, got:\n%s", logBuf.String())
	}
}

func TestSessionStartSetsNodes(t *testing.T) {
	fc := &fakeClient{}
	hk1 := testAuthorizedKey(t)
	hk2 := testAuthorizedKey(t)

	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: -1,
		Nodes: []exitdial.NodeEntry{
			{Name: "laptop", HostKey: hk1},
			{Name: "tokyo-vps", HostKey: hk2},
		},
		OpenClient: func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	want := []tnet.Node{
		{Name: "laptop", HostKey: hk1},
		{Name: "tokyo-vps", HostKey: hk2},
	}
	got := fc.lastNodes()
	if !slices.Equal(got, want) {
		t.Fatalf("SetNodes got %+v, want %+v", got, want)
	}
}

func TestSessionDialNode(t *testing.T) {
	type call struct {
		network string
		addr    string
	}
	var calls []call
	sentinelErr := errors.New("dial failed")

	fc := &fakeClient{
		dialFn: func(_ context.Context, network, addr string) (net.Conn, error) {
			calls = append(calls, call{network: network, addr: addr})
			if strings.HasSuffix(addr, ":9999") {
				return nil, sentinelErr
			}
			c1, c2 := net.Pipe()
			_ = c2.Close()
			return c1, nil
		},
	}

	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: -1,
		OpenClient:     func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	c22, err := sess.DialNode(context.Background(), "laptop", 22)
	if err != nil {
		t.Fatalf("DialNode(22): %v", err)
	}
	_ = c22.Close()

	c8080, err := sess.DialNode(context.Background(), "laptop", 8080)
	if err != nil {
		t.Fatalf("DialNode(8080): %v", err)
	}
	_ = c8080.Close()

	cSuffixed, err := sess.DialNode(context.Background(), "laptop.tunn", 8080)
	if err != nil {
		t.Fatalf("DialNode(laptop.tunn, 8080): %v", err)
	}
	_ = cSuffixed.Close()

	_, err = sess.DialNode(context.Background(), "laptop", 9999)
	if err == nil || !errors.Is(err, sentinelErr) || !strings.HasPrefix(err.Error(), "tun: ") {
		t.Fatalf("DialNode(9999) err = %v, want 'tun: ' wrapping sentinelErr", err)
	}

	wantCalls := []call{
		{network: "tcp", addr: "laptop.tunn:22"},
		{network: "tcp", addr: "laptop.tunn:8080"},
		{network: "tcp", addr: "laptop.tunn:8080"},
		{network: "tcp", addr: "laptop.tunn:9999"},
	}
	if !slices.Equal(calls, wantCalls) {
		t.Fatalf("DialContext calls = %+v, want %+v", calls, wantCalls)
	}
}

func TestSessionSetExitErrors(t *testing.T) {
	fc := &fakeClient{
		dialExitFn: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
		},
	}
	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: -1,
		Nodes: []exitdial.NodeEntry{
			{Name: "nokey", HostKey: ""},
			{Name: "badkey", HostKey: "not-a-valid-ssh-key"},
		},
		OpenClient: func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	if _, _, err := sess.SetExit(context.Background(), "missing"); err == nil || err.Error() != `tun: unknown exit node "missing"` {
		t.Fatalf("SetExit(missing) err = %v, want %q", err, `tun: unknown exit node "missing"`)
	}
	if _, _, err := sess.SetExit(context.Background(), "nokey"); err == nil || err.Error() != `tun: exit node "nokey" has no pinned host key` {
		t.Fatalf("SetExit(nokey) err = %v, want %q", err, `tun: exit node "nokey" has no pinned host key`)
	}
	if _, _, err := sess.SetExit(context.Background(), "badkey"); err == nil || err.Error() != `tun: exit node "badkey" has no pinned host key` {
		t.Fatalf("SetExit(badkey) err = %v, want %q", err, `tun: exit node "badkey" has no pinned host key`)
	}
}

func TestSessionUpdateNodesClearsExitOnRotationOrRemoval(t *testing.T) {
	fc := &fakeClient{
		dialExitFn: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
		},
	}
	hk1 := testAuthorizedKey(t)
	hk2 := testAuthorizedKey(t)

	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: -1,
		Nodes: []exitdial.NodeEntry{
			{Name: "tokyo-vps", HostKey: hk1},
		},
		OpenClient: func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	node, st, err := sess.SetExit(context.Background(), "tokyo-vps")
	if err != nil || node != "tokyo-vps" || st != exit.StatusDirectWAN {
		t.Fatalf("SetExit(tokyo-vps) = (%q, %q, %v), want (tokyo-vps, direct-wan, nil)", node, st, err)
	}

	// Same host key keeps exit selected.
	sess.UpdateNodes([]exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: hk1}})
	if sess.SelectedExitNode() != "tokyo-vps" || sess.ExitStatus() != exit.StatusDirectWAN {
		t.Fatalf("after unchanged UpdateNodes: node=%q status=%q, want tokyo-vps/direct-wan", sess.SelectedExitNode(), sess.ExitStatus())
	}

	// Host key rotation clears selected exit.
	sess.UpdateNodes([]exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: hk2}})
	if sess.SelectedExitNode() != "" || sess.ExitStatus() != exit.StatusIdle {
		t.Fatalf("after key rotation: node=%q status=%q, want ''/idle", sess.SelectedExitNode(), sess.ExitStatus())
	}

	// Re-select under new key, then remove the node completely.
	if _, _, err := sess.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit(tokyo-vps after rotation): %v", err)
	}
	sess.UpdateNodes(nil)
	if sess.SelectedExitNode() != "" || sess.ExitStatus() != exit.StatusIdle {
		t.Fatalf("after node removal: node=%q status=%q, want ''/idle", sess.SelectedExitNode(), sess.ExitStatus())
	}
}

func TestSessionSetDefaultInterfaceNotifyNetworkChange(t *testing.T) {
	fc := &fakeClient{}
	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: -1,
		OpenClient:     func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	// Initial bind (0 -> 7) must not trigger NotifyNetworkChange.
	sess.SetDefaultInterface(7)
	if got := fc.notifyCount.Load(); got != 0 {
		t.Fatalf("after initial bind (0->7): notifyCount=%d, want 0", got)
	}
	// Same interface (7 -> 7) must not trigger NotifyNetworkChange.
	sess.SetDefaultInterface(7)
	if got := fc.notifyCount.Load(); got != 0 {
		t.Fatalf("after same interface (7->7): notifyCount=%d, want 0", got)
	}
	// Interface switch (7 -> 12) must trigger NotifyNetworkChange once.
	sess.SetDefaultInterface(12)
	if got := fc.notifyCount.Load(); got != 1 {
		t.Fatalf("after switch (7->12): notifyCount=%d, want 1", got)
	}
}

func TestSessionNotifyNetworkChangeResetsClientAndExitKeepingSelection(t *testing.T) {
	fc := &fakeClient{
		dialExitFn: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
		},
	}
	hk := testAuthorizedKey(t)
	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: -1,
		Nodes:          []exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: hk}},
		OpenClient:     func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	node, st, err := sess.SetExit(context.Background(), "tokyo-vps")
	if err != nil || node != "tokyo-vps" || st != exit.StatusDirectWAN {
		t.Fatalf("SetExit(tokyo-vps) = (%q, %q, %v), want (tokyo-vps, direct-wan, nil)", node, st, err)
	}

	sess.NotifyNetworkChange()
	if got := fc.notifyCount.Load(); got != 1 {
		t.Fatalf("after NotifyNetworkChange: notifyCount=%d, want 1", got)
	}
	if sess.SelectedExitNode() != "tokyo-vps" || sess.ExitStatus() != exit.StatusIdle {
		t.Fatalf("after NotifyNetworkChange: node=%q status=%q, want tokyo-vps/idle", sess.SelectedExitNode(), sess.ExitStatus())
	}

	// Second NotifyNetworkChange invokes client.NotifyNetworkChange again.
	sess.NotifyNetworkChange()
	if got := fc.notifyCount.Load(); got != 2 {
		t.Fatalf("after second NotifyNetworkChange: notifyCount=%d, want 2", got)
	}
}

func TestSessionCloseCallsClientCloseOnce(t *testing.T) {
	fc := &fakeClient{}
	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		MemLogInterval: -1,
		OpenClient:     func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	sess.Close()
	sess.Close()
	if got := fc.closeCount.Load(); got != 1 {
		t.Fatalf("client.Close() called %d times, want 1", got)
	}
}

func TestSessionIdleMemoryRelease(t *testing.T) {
	t.Run("triggers_above_threshold_even_when_logging_disabled", func(t *testing.T) {
		var freeCalls atomic.Int32
		freed := make(chan struct{}, 1)
		sess, err := Start(Config{
			Device:                     newMockDevice(),
			MTU:                        1360,
			MemLogInterval:             15 * time.Millisecond,
			IdleMemoryReleaseThreshold: 8 << 20,
			Log:                        io.Discard,
			readMemStats: func(ms *runtime.MemStats) {
				ms.HeapIdle = 12 << 20
				ms.HeapReleased = 2 << 20 // 10 MiB unreleased > 8 MiB
			},
			freeOSMemory: func() {
				freeCalls.Add(1)
				select {
				case freed <- struct{}{}:
				default:
				}
			},
			OpenClient: stubOpenClient,
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
		defer sess.Close()

		select {
		case <-freed:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for freeOSMemory to be called")
		}
		if freeCalls.Load() < 1 {
			t.Fatalf("freeCalls = %d, want >= 1", freeCalls.Load())
		}
	})

	t.Run("does_not_trigger_below_threshold_or_underflow_or_disabled", func(t *testing.T) {
		cases := []struct {
			name         string
			threshold    uint64
			heapIdle     uint64
			heapReleased uint64
		}{
			{
				name:         "below_threshold",
				threshold:    8 << 20,
				heapIdle:     10 << 20,
				heapReleased: 4 << 20, // 6 MiB <= 8 MiB
			},
			{
				name:         "equal_to_threshold",
				threshold:    8 << 20,
				heapIdle:     10 << 20,
				heapReleased: 2 << 20, // 8 MiB == 8 MiB
			},
			{
				name:         "idle_less_than_released",
				threshold:    8 << 20,
				heapIdle:     4 << 20,
				heapReleased: 6 << 20,
			},
			{
				name:         "disabled",
				threshold:    0,
				heapIdle:     32 << 20,
				heapReleased: 0,
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				var freeCalls atomic.Int32
				logBuf := newSyncBuffer()
				sess, err := Start(Config{
					Device:                     newMockDevice(),
					MTU:                        1360,
					MemLogInterval:             15 * time.Millisecond,
					IdleMemoryReleaseThreshold: tc.threshold,
					Log:                        logBuf,
					readMemStats: func(ms *runtime.MemStats) {
						ms.HeapIdle = tc.heapIdle
						ms.HeapReleased = tc.heapReleased
					},
					freeOSMemory: func() {
						freeCalls.Add(1)
					},
					OpenClient: stubOpenClient,
				})
				if err != nil {
					t.Fatalf("Start: %v", err)
				}
				logBuf.waitMemLines(t, 2, 2*time.Second)
				sess.Close()
				if got := freeCalls.Load(); got != 0 {
					t.Fatalf("freeOSMemory called %d times, want 0", got)
				}
			})
		}
	})
}

func TestSessionRelayHostDirectHostsAndBypassCallback(t *testing.T) {
	relayIP := netip.MustParseAddr("198.51.100.22")
	extRelayIP := netip.MustParseAddr("38.55.96.70")
	otherIP := netip.MustParseAddr("198.51.100.99")

	var captured tnet.Config
	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		Relay:          relayIP.String() + ":22",
		MemLogInterval: -1,
		Log:            io.Discard,
		OpenClient: func(cfg tnet.Config) (Client, error) {
			captured = cfg
			return &fakeClient{}, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	eng := sess.engine.Load()
	if eng == nil {
		t.Fatal("expected non-nil engine")
	}

	// cfg.Relay must be pre-seeded into engine DirectHosts immediately at Start
	// (even before any exit is selected).
	if !eng.IsBypassIP(relayIP) {
		t.Fatalf("expected cfg.Relay IP %s to be pre-seeded in engine bypass set", relayIP)
	}
	if eng.IsBypassIP(extRelayIP) {
		t.Fatalf("did not expect external relay IP %s to be bypassed before dialer callback", extRelayIP)
	}
	if eng.IsBypassIP(otherIP) {
		t.Fatalf("did not expect unrelated IP %s to be bypassed", otherIP)
	}

	// tnet.Config.OnBypassIP must be wired to engine.AddBypassIP.
	if captured.OnBypassIP == nil {
		t.Fatal("expected OpenClient to receive non-nil tnet.Config.OnBypassIP")
	}
	captured.OnBypassIP(extRelayIP)
	if !eng.IsBypassIP(extRelayIP) {
		t.Fatalf("expected external relay IP %s to be bypassed after OnBypassIP", extRelayIP)
	}

	// Verify exitdial.DirectHosts strips ports and IPv6 brackets.
	got := exitdial.DirectHosts("[2001:db8::22]:22")
	if len(got) == 0 || got[0] != "2001:db8::22" {
		t.Fatalf("exitdial.DirectHosts = %v, want leading 2001:db8::22", got)
	}
}

type pipeDevice struct {
	rxCh      chan []byte
	txCh      chan []byte
	events    chan wgtun.Event
	mtu       int
	closeOnce sync.Once
	closed    chan struct{}
}

func newPipeDevice(mtu int) *pipeDevice {
	return &pipeDevice{
		rxCh:   make(chan []byte, 256),
		txCh:   make(chan []byte, 256),
		events: make(chan wgtun.Event, 1),
		mtu:    mtu,
		closed: make(chan struct{}),
	}
}

func (p *pipeDevice) File() *os.File { return nil }

func (p *pipeDevice) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case <-p.closed:
		return 0, os.ErrClosed
	case pkt := <-p.rxCh:
		n := copy(bufs[0][offset:], pkt)
		sizes[0] = n
		return 1, nil
	}
}

func (p *pipeDevice) Write(bufs [][]byte, offset int) (int, error) {
	written := 0
	for _, b := range bufs {
		if offset > len(b) {
			continue
		}
		cp := make([]byte, len(b)-offset)
		copy(cp, b[offset:])
		select {
		case <-p.closed:
			return written, os.ErrClosed
		case p.txCh <- cp:
			written++
		}
	}
	return written, nil
}

func (p *pipeDevice) MTU() (int, error)          { return p.mtu, nil }
func (p *pipeDevice) Name() (string, error)      { return "pipe-tun0", nil }
func (p *pipeDevice) Events() <-chan wgtun.Event { return p.events }
func (p *pipeDevice) BatchSize() int             { return 1 }

func (p *pipeDevice) Close() error {
	p.closeOnce.Do(func() {
		close(p.closed)
		close(p.events)
	})
	return nil
}

type echoExitSession struct {
	mu      sync.Mutex
	targets []string
}

func (s *echoExitSession) DialTCP(_ context.Context, host string, _ uint16) (net.Conn, error) {
	s.mu.Lock()
	s.targets = append(s.targets, host)
	s.mu.Unlock()
	c1, c2 := net.Pipe()
	go func() {
		defer c2.Close()
		buf := make([]byte, 1024)
		for {
			n, err := c2.Read(buf)
			if n > 0 {
				_, _ = c2.Write(append([]byte("exit:"), buf[:n]...))
			}
			if err != nil {
				return
			}
		}
	}()
	return c1, nil
}

func (s *echoExitSession) OpenUDPSession() (exit.ExitUDPSession, error) {
	return nil, errors.New("unused")
}

func (s *echoExitSession) Close() error { return nil }

func TestSessionRoutesDirectWithoutExitAndAfterUpdateNodesClearsExit(t *testing.T) {
	// Start local direct TCP echo server and mock upstream DNS returning 127.0.0.1.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen direct TCP: %v", err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				buf := make([]byte, 1024)
				for {
					n, err := c.Read(buf)
					if n > 0 {
						_, _ = c.Write(append([]byte("direct:"), buf[:n]...))
					}
					if err != nil {
						return
					}
				}
			}(c)
		}
	}()
	directPort := uint16(ln.Addr().(*net.TCPAddr).Port)

	dnsPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock DNS: %v", err)
	}
	defer dnsPC.Close()
	go func() {
		buf := make([]byte, 4096)
		for {
			n, addr, err := dnsPC.ReadFrom(buf)
			if err != nil {
				return
			}
			var p dnsmessage.Parser
			hdr, err := p.Start(buf[:n])
			if err != nil {
				continue
			}
			q, err := p.Question()
			if err != nil {
				continue
			}
			b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
				ID:                 hdr.ID,
				Response:           true,
				Authoritative:      true,
				RecursionDesired:   hdr.RecursionDesired,
				RecursionAvailable: true,
				RCode:              dnsmessage.RCodeSuccess,
			})
			_ = b.StartQuestions()
			_ = b.Question(q)
			_ = b.StartAnswers()
			_ = b.AResource(dnsmessage.ResourceHeader{
				Name:  q.Name,
				Type:  dnsmessage.TypeA,
				Class: dnsmessage.ClassINET,
				TTL:   60,
			}, dnsmessage.AResource{A: [4]byte{127, 0, 0, 1}})
			if resp, err := b.Finish(); err == nil {
				_, _ = dnsPC.WriteTo(resp, addr)
			}
		}
	}()

	dev := newPipeDevice(1360)
	cs := stack.New(stack.Options{
		NetworkProtocols: []stack.NetworkProtocolFactory{
			ipv4.NewProtocolWithOptions(ipv4.Options{AllowExternalLoopbackTraffic: true}),
		},
		TransportProtocols: []stack.TransportProtocolFactory{
			tcp.NewProtocol,
			udp.NewProtocol,
		},
	})
	ep := channel.New(256, 1360, "")
	if err := cs.CreateNIC(1, ep); err != nil {
		t.Fatalf("client CreateNIC: %s", err)
	}
	if err := cs.AddProtocolAddress(1, tcpip.ProtocolAddress{
		Protocol:          ipv4.ProtocolNumber,
		AddressWithPrefix: netip.MustParsePrefix("10.0.0.2/24"),
	}, stack.AddressProperties{}); err != nil {
		t.Fatalf("client AddProtocolAddress: %s", err)
	}
	cs.SetRouteTable([]tcpip.Route{{Destination: header.IPv4EmptySubnet, NIC: 1}})

	bridgeDone := make(chan struct{})
	var bridgeWG sync.WaitGroup
	bridgeWG.Add(2)
	go func() {
		defer bridgeWG.Done()
		for {
			pkt := ep.ReadContext(context.Background())
			if pkt == nil {
				return
			}
			raw := pkt.ToView().AsSlice()
			pkt.DecRef()
			select {
			case <-bridgeDone:
				return
			case dev.rxCh <- raw:
			}
		}
	}()
	go func() {
		defer bridgeWG.Done()
		for {
			select {
			case <-bridgeDone:
				return
			case raw, ok := <-dev.txCh:
				if !ok {
					return
				}
				if len(raw) == 0 || raw[0]>>4 != 4 {
					continue
				}
				pb := stack.NewPacketBuffer(stack.PacketBufferOptions{
					Payload: buffer.MakeWithData(raw),
				})
				ep.InjectInbound(ipv4.ProtocolNumber, pb)
				pb.DecRef()
			}
		}
	}()
	defer func() {
		close(bridgeDone)
		ep.Close()
		cs.Close()
		cs.Wait()
		bridgeWG.Wait()
	}()

	exitSess := &echoExitSession{}
	var (
		nodeCalls []string
		nodeMu    sync.Mutex
		protCalls atomic.Int32
	)
	fc := &fakeClient{
		dialFn: func(_ context.Context, _, addr string) (net.Conn, error) {
			nodeMu.Lock()
			nodeCalls = append(nodeCalls, addr)
			nodeMu.Unlock()
			c1, c2 := net.Pipe()
			go func() {
				defer c2.Close()
				buf := make([]byte, 1024)
				for {
					n, err := c2.Read(buf)
					if n > 0 {
						_, _ = c2.Write(append([]byte("node:"), buf[:n]...))
					}
					if err != nil {
						return
					}
				}
			}()
			return c1, nil
		},
		dialExitFn: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
			return exit.DialResult{Session: exitSess, PathKind: "direct-wan"}, nil
		},
	}

	hk := testAuthorizedKey(t)
	sess, err := Start(Config{
		Device:         dev,
		MTU:            1360,
		RoutePolicy:    exitroute.Policy{Mode: exitroute.ModeAll},
		UpstreamDNS:    dnsPC.LocalAddr().String(),
		MemLogInterval: -1,
		Nodes: []exitdial.NodeEntry{
			{Name: "tokyo-vps", HostKey: hk},
		},
		ProtectOverride: func() func(int) error {
			return func(int) error {
				protCalls.Add(1)
				return nil
			}
		},
		OpenClient: func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	queryA := func(domain string) netip.Addr {
		t.Helper()
		uconn, err := gonet.DialUDP(cs, nil, &tcpip.FullAddress{
			NIC:  1,
			Addr: tcpip.AddrFromSlice(tun.DefaultDNSAddr.AsSlice()),
			Port: 53,
		}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("dialUDP DNS: %v", err)
		}
		defer uconn.Close()
		_ = uconn.SetDeadline(time.Now().Add(5 * time.Second))

		name := dnsmessage.MustNewName(domain + ".")
		b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 0x4242, RecursionDesired: true})
		_ = b.StartQuestions()
		_ = b.Question(dnsmessage.Question{Name: name, Type: dnsmessage.TypeA, Class: dnsmessage.ClassINET})
		qraw, _ := b.Finish()
		if _, err := uconn.Write(qraw); err != nil {
			t.Fatalf("write DNS query: %v", err)
		}
		buf := make([]byte, 1024)
		n, err := uconn.Read(buf)
		if err != nil {
			t.Fatalf("read DNS response: %v", err)
		}
		var msg dnsmessage.Message
		if err := msg.Unpack(buf[:n]); err != nil {
			t.Fatalf("unpack DNS: %v", err)
		}
		if len(msg.Answers) != 1 {
			t.Fatalf("DNS %s answers = %d, want 1", domain, len(msg.Answers))
		}
		return netip.AddrFrom4(msg.Answers[0].Body.(*dnsmessage.AResource).A)
	}

	dialAndEcho := func(ip netip.Addr, port uint16, payload, want string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c, err := gonet.DialContextTCP(ctx, cs, tcpip.FullAddress{
			NIC:  1,
			Addr: tcpip.AddrFromSlice(ip.AsSlice()),
			Port: port,
		}, ipv4.ProtocolNumber)
		if err != nil {
			t.Fatalf("DialContextTCP(%s:%d): %v", ip, port, err)
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := c.Write([]byte(payload)); err != nil {
			t.Fatalf("write: %v", err)
		}
		got := make([]byte, len(want))
		if _, err := io.ReadFull(c, got); err != nil {
			t.Fatalf("read: %v", err)
		}
		if string(got) != want {
			t.Fatalf("echo = %q, want %q", got, want)
		}
	}

	// 1. Before SetExit: example.com resolves to real IP and dials direct; laptop.tunn uses Fake-IP + DialNode.
	if got := queryA("example.com"); got != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("before SetExit DNS example.com = %v, want 127.0.0.1", got)
	}
	dialAndEcho(netip.MustParseAddr("127.0.0.1"), directPort, "before", "direct:before")
	nodeIP := queryA("laptop.tunn")
	if !tun.DefaultFakeIPPrefix.Contains(nodeIP) {
		t.Fatalf("before SetExit DNS laptop.tunn = %v, want Fake-IP", nodeIP)
	}
	dialAndEcho(nodeIP, 2222, "ssh", "node:ssh")
	if protCalls.Load() < 1 {
		t.Fatal("expected ProtectFD to be invoked for direct traffic before SetExit")
	}

	// 2. After SetExit: example.com resolves to Fake-IP and routes through exit.
	if _, _, err := sess.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}
	exitFakeIP := queryA("example.com")
	if !tun.DefaultFakeIPPrefix.Contains(exitFakeIP) {
		t.Fatalf("after SetExit DNS example.com = %v, want Fake-IP", exitFakeIP)
	}
	dialAndEcho(exitFakeIP, 443, "via-exit", "exit:via-exit")

	// 3. After UpdateNodes(nil) clears exit: example.com falls back to direct, laptop.tunn still dials DialNode.
	sess.UpdateNodes(nil)
	if sess.SelectedExitNode() != "" {
		t.Fatalf("SelectedExitNode after UpdateNodes(nil) = %q, want empty", sess.SelectedExitNode())
	}
	if got := queryA("example.com"); got != netip.MustParseAddr("127.0.0.1") {
		t.Fatalf("after UpdateNodes(nil) DNS example.com = %v, want 127.0.0.1", got)
	}
	dialAndEcho(netip.MustParseAddr("127.0.0.1"), directPort, "after", "direct:after")
	dialAndEcho(nodeIP, 2222, "ssh2", "node:ssh2")

	nodeMu.Lock()
	if len(nodeCalls) != 2 || nodeCalls[0] != "laptop.tunn:2222" || nodeCalls[1] != "laptop.tunn:2222" {
		nodeMu.Unlock()
		t.Fatalf("DialNode calls = %v, want [laptop.tunn:2222 laptop.tunn:2222]", nodeCalls)
	}
	nodeMu.Unlock()
}

type sharedDegradedFakeClient struct {
	*fakeClient
	degradedRelays *exit.DegradedRelayTracker
}

func (c *sharedDegradedFakeClient) ExitClientConfig(logw io.Writer, onStatusChange func(exit.ExitNode, exit.Status)) exit.ClientConfig {
	cfg := c.fakeClient.ExitClientConfig(logw, onStatusChange)
	cfg.DegradedRelays = c.degradedRelays
	cfg.OnReset = c.degradedRelays.Clear
	return cfg
}

func TestSessionSharesClientDegradedRelayLedger(t *testing.T) {
	hostKeyLine := testAuthorizedKey(t)
	shared := exit.NewDegradedRelayTracker(time.Minute)

	var (
		mu           sync.Mutex
		lastExcludes []string
	)
	fc := &sharedDegradedFakeClient{
		degradedRelays: shared,
		fakeClient: &fakeClient{
			dialExitFn: func(ctx context.Context, _ exit.ExitNode) (exit.DialResult, error) {
				mu.Lock()
				lastExcludes = exit.ExcludePeerRelaysFromContext(ctx)
				mu.Unlock()
				return exit.DialResult{
					Session:  stubExitSession{},
					PathKind: "direct",
				}, nil
			},
		},
	}

	sess, err := Start(Config{
		Device:      newMockDevice(),
		MTU:         1360,
		Relay:       "relay.test:22",
		Nodes:       []exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: hostKeyLine}},
		RoutePolicy: exitroute.Policy{Mode: exitroute.ModeAll},
		OpenClient: func(tnet.Config) (Client, error) {
			return fc, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	if sess.exitClient.DegradedRelays() != shared {
		t.Fatal("tunsession exitClient did not share client's DegradedRelayTracker")
	}

	shared.Mark("tokyo-vps", " AMP-1 ")
	if _, _, err := sess.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit: %v", err)
	}
	mu.Lock()
	gotExcl := append([]string(nil), lastExcludes...)
	mu.Unlock()
	if strings.Join(gotExcl, ",") != "amp-1" {
		t.Fatalf("SetExit ExcludePeerRelays = %v, want [amp-1]", gotExcl)
	}

	// External clear (e.g. automigrate.OnFailed) clears what sess.exitClient sees.
	shared.Clear()
	if _, _, err := sess.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit after shared.Clear: %v", err)
	}
	mu.Lock()
	gotExcl = append([]string(nil), lastExcludes...)
	mu.Unlock()
	if len(gotExcl) != 0 {
		t.Fatalf("SetExit after shared.Clear ExcludePeerRelays = %v, want empty", gotExcl)
	}

	// Clearing exit via SetExit("") clears the shared tracker.
	shared.Mark("tokyo-vps", "AMP-2")
	if _, _, err := sess.SetExit(context.Background(), ""); err != nil {
		t.Fatalf("SetExit clear: %v", err)
	}
	if got := shared.Excluded("tokyo-vps"); len(got) != 0 {
		t.Fatalf("shared.Excluded after SetExit(\"\") = %v, want empty", got)
	}
}
