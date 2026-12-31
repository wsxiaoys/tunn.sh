package tunsession

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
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

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
	"tunn.sh/internal/exitroute"
	"tunn.sh/internal/tnet"
	"tunn.sh/internal/x/netiface"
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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
	t.Parallel()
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

func TestSessionExitDegradedLedgerAndProtectOverrideWiring(t *testing.T) {
	t.Parallel()
	hostKeyLine := testAuthorizedKey(t)
	shared := exit.NewDegradedRelayTracker(time.Minute)
	var (
		protMu       sync.Mutex
		protectedFDs []int
	)

	fc := &sharedDegradedFakeClient{
		degradedRelays: shared,
		fakeClient: &fakeClient{
			dialExitFn: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{
					Session:  stubExitSession{},
					PathKind: "direct",
				}, nil
			},
		},
	}

	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		Relay:          "relay.test:22",
		MemLogInterval: -1,
		Nodes:          []exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: hostKeyLine}},
		RoutePolicy:    exitroute.Policy{Mode: exitroute.ModeAll},
		ProtectOverride: func() func(int) error {
			return func(fd int) error {
				protMu.Lock()
				protectedFDs = append(protectedFDs, fd)
				protMu.Unlock()
				return nil
			}
		},
		OpenClient: func(tnet.Config) (Client, error) {
			return fc, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	// ProtectFD delegates to ProtectOverride when provided.
	if err := sess.ProtectFD(42); err != nil {
		t.Fatalf("ProtectFD(42): %v", err)
	}
	protMu.Lock()
	has42 := slices.Contains(protectedFDs, 42)
	snapshot := slices.Clone(protectedFDs)
	protMu.Unlock()
	if !has42 {
		t.Fatalf("protectedFDs = %v, want to contain 42", snapshot)
	}

	// Session exitClient shares the injected DegradedRelayTracker pointer.
	if sess.exitClient.DegradedRelays() != shared {
		t.Fatal("tunsession exitClient did not share client's DegradedRelayTracker")
	}

	// SetExit("") clears selection + shared ledger.
	if _, _, err := sess.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit #1: %v", err)
	}
	shared.Mark("tokyo-vps", "AMP-2")
	if _, _, err := sess.SetExit(context.Background(), ""); err != nil {
		t.Fatalf("SetExit(clear): %v", err)
	}
	if sess.SelectedExitNode() != "" {
		t.Fatalf("SelectedExitNode after SetExit(\"\") = %q, want empty", sess.SelectedExitNode())
	}
	if got := shared.Excluded("tokyo-vps"); len(got) != 0 {
		t.Fatalf("shared.Excluded after SetExit(\"\") = %v, want empty", got)
	}

	// Re-selecting and calling UpdateNodes(nil) also clears selection + shared ledger.
	if _, _, err := sess.SetExit(context.Background(), "tokyo-vps"); err != nil {
		t.Fatalf("SetExit #2: %v", err)
	}
	shared.Mark("tokyo-vps", "AMP-1")
	sess.UpdateNodes(nil)
	if sess.SelectedExitNode() != "" {
		t.Fatalf("SelectedExitNode after UpdateNodes(nil) = %q, want empty", sess.SelectedExitNode())
	}
	if got := shared.Excluded("tokyo-vps"); len(got) != 0 {
		t.Fatalf("shared.Excluded after UpdateNodes(nil) = %v, want empty", got)
	}
}

func TestSessionStartOrderingInitialInterfaceAndRewriteHosts(t *testing.T) {
	t.Parallel()
	logBuf := newSyncBuffer()
	hk := testAuthorizedKey(t)

	var (
		openClientSawInitialIface bool
		openClientResolverNil     bool
		dialExitSawResolver       bool
		dialExitSawRewriteHosts   bool
		capturedCfg               tnet.Config
	)

	fc := &fakeClient{
		dialExitFn: func(context.Context, exit.ExitNode) (exit.DialResult, error) {
			dialExitSawResolver = capturedCfg.Resolver() != nil
			dialExitSawRewriteHosts = strings.Contains(logBuf.String(), "tun: rewrite hosts count=2")
			return exit.DialResult{Session: stubExitSession{}, PathKind: "direct-wan"}, nil
		},
	}

	sess, err := Start(Config{
		Device:                newMockDevice(),
		MTU:                   4064,
		Nodes:                 []exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: hk}},
		ExitNode:              "tokyo-vps",
		RoutePolicy:           exitroute.Policy{Mode: exitroute.ModeBypass, Code: 86},
		InitialInterfaceIndex: 9,
		RewriteHosts:          []string{"laptop.tunn:22879", "mac.tunn:5173"},
		MemLogInterval:        -1,
		Log:                   logBuf,
		OpenClient: func(cfg tnet.Config) (Client, error) {
			capturedCfg = cfg
			openClientSawInitialIface = strings.Contains(logBuf.String(), "tun: initial interface 9")
			openClientResolverNil = cfg.Resolver() == nil
			return fc, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	if !openClientSawInitialIface {
		t.Fatalf("InitialInterfaceIndex was not bound before OpenClient; log:\n%s", logBuf.String())
	}
	if !openClientResolverNil {
		t.Fatal("expected OpenClient to run before tun.Start stored engine")
	}
	if !dialExitSawResolver {
		t.Fatal("expected tun.Start to complete before SetExit dialed exit node")
	}
	if !dialExitSawRewriteHosts {
		t.Fatalf("RewriteHosts was not applied before SetExit; log:\n%s", logBuf.String())
	}
	if got := sess.InterfaceIndex(); got != 9 {
		t.Fatalf("InterfaceIndex() = %d, want 9", got)
	}
	if got := sess.RoutePolicy(); got != "bypass:86" {
		t.Fatalf("RoutePolicy() = %q, want bypass:86", got)
	}

	// Re-applying the same interface index (e.g. first NWPathMonitor delivery)
	// must NOT trigger a spurious NotifyNetworkChange.
	sess.SetDefaultInterface(9)
	if got := fc.notifyCount.Load(); got != 0 {
		t.Fatalf("after SetDefaultInterface(9): notifyCount = %d, want 0", got)
	}
	// Switching to a different physical interface triggers NotifyNetworkChange.
	sess.SetDefaultInterface(12)
	if got := fc.notifyCount.Load(); got != 1 {
		t.Fatalf("after SetDefaultInterface(12): notifyCount = %d, want 1", got)
	}
}

func TestSessionUpdateNodesTrimmedHostKeyPreservesExit(t *testing.T) {
	t.Parallel()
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
			{Name: "tokyo-vps", HostKey: "  " + hk1 + "\n"},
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

	// Updating with trimmed host key must keep the exit selected.
	sess.UpdateNodes([]exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: hk1}})
	if sess.SelectedExitNode() != "tokyo-vps" || sess.ExitStatus() != exit.StatusDirectWAN {
		t.Fatalf("after trimmed UpdateNodes: node=%q status=%q, want tokyo-vps/direct-wan", sess.SelectedExitNode(), sess.ExitStatus())
	}

	// Updating with differently whitespace-padded identical host key must keep the exit selected.
	sess.UpdateNodes([]exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: "\t" + hk1 + "  \r\n"}})
	if sess.SelectedExitNode() != "tokyo-vps" || sess.ExitStatus() != exit.StatusDirectWAN {
		t.Fatalf("after padded UpdateNodes: node=%q status=%q, want tokyo-vps/direct-wan", sess.SelectedExitNode(), sess.ExitStatus())
	}

	// Updating with a padded rotated host key must clear the selected exit.
	sess.UpdateNodes([]exitdial.NodeEntry{{Name: "tokyo-vps", HostKey: "  " + hk2 + "\n"}})
	if sess.SelectedExitNode() != "" || sess.ExitStatus() != exit.StatusIdle {
		t.Fatalf("after padded key rotation: node=%q status=%q, want ''/idle", sess.SelectedExitNode(), sess.ExitStatus())
	}
}

func TestSessionUpdateNodesRejectsOptionsAndMultiKeyHostKeys(t *testing.T) {
	t.Parallel()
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
			{Name: "valid-exit", HostKey: hk1},
			{Name: "opts-exit", HostKey: `from="127.0.0.1" ` + hk1},
			{Name: "multi-exit", HostKey: hk1 + "\n" + hk2},
		},
		OpenClient: func(tnet.Config) (Client, error) { return fc, nil },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	for _, name := range []string{"opts-exit", "multi-exit"} {
		if _, _, err := sess.SetExit(context.Background(), name); err == nil || !strings.Contains(err.Error(), "no pinned host key") {
			t.Fatalf("SetExit(%q) err = %v, want no pinned host key", name, err)
		}
	}

	node, st, err := sess.SetExit(context.Background(), "valid-exit")
	if err != nil || node != "valid-exit" || st != exit.StatusDirectWAN {
		t.Fatalf("SetExit(valid-exit) = (%q, %q, %v), want (valid-exit, direct-wan, nil)", node, st, err)
	}

	// Replacing an active exit's host key with an option-prefixed line must clear it.
	sess.UpdateNodes([]exitdial.NodeEntry{
		{Name: "valid-exit", HostKey: `no-pty ` + hk1},
	})
	if sess.SelectedExitNode() != "" || sess.ExitStatus() != exit.StatusIdle {
		t.Fatalf("after option-prefixed host key update: node=%q status=%q, want ''/idle", sess.SelectedExitNode(), sess.ExitStatus())
	}

	// Re-select with valid key, then replace with multi-key line -> must clear it.
	sess.UpdateNodes([]exitdial.NodeEntry{{Name: "valid-exit", HostKey: hk1}})
	if _, _, err := sess.SetExit(context.Background(), "valid-exit"); err != nil {
		t.Fatalf("re-select SetExit(valid-exit): %v", err)
	}
	sess.UpdateNodes([]exitdial.NodeEntry{
		{Name: "valid-exit", HostKey: hk1 + "\n" + hk2},
	})
	if sess.SelectedExitNode() != "" || sess.ExitStatus() != exit.StatusIdle {
		t.Fatalf("after multi-key host key update: node=%q status=%q, want ''/idle", sess.SelectedExitNode(), sess.ExitStatus())
	}
}

type packetInjectDevice struct {
	*mockDevice
	rxCh chan []byte
}

func newPacketInjectDevice() *packetInjectDevice {
	return &packetInjectDevice{
		mockDevice: newMockDevice(),
		rxCh:       make(chan []byte, 8),
	}
}

func (d *packetInjectDevice) Read(bufs [][]byte, sizes []int, offset int) (int, error) {
	select {
	case <-d.closeCh:
		return 0, os.ErrClosed
	case pkt := <-d.rxCh:
		n := copy(bufs[0][offset:], pkt)
		sizes[0] = n
		return 1, nil
	}
}

func buildIPv4UDPPacket(srcIP, dstIP [4]byte, srcPort, dstPort uint16, payload []byte) []byte {
	udpLen := 8 + len(payload)
	totalLen := 20 + udpLen
	pkt := make([]byte, totalLen)
	pkt[0] = 0x45
	binary.BigEndian.PutUint16(pkt[2:4], uint16(totalLen))
	pkt[8] = 64
	pkt[9] = 17 // UDP
	copy(pkt[12:16], srcIP[:])
	copy(pkt[16:20], dstIP[:])
	// IPv4 header checksum.
	var sum uint32
	for i := 0; i < 20; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(pkt[i : i+2]))
	}
	for sum>>16 != 0 {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	binary.BigEndian.PutUint16(pkt[10:12], ^uint16(sum))
	// UDP header (checksum 0 = optional for IPv4).
	binary.BigEndian.PutUint16(pkt[20:22], srcPort)
	binary.BigEndian.PutUint16(pkt[22:24], dstPort)
	binary.BigEndian.PutUint16(pkt[24:26], uint16(udpLen))
	copy(pkt[28:], payload)
	return pkt
}

func startSessionMockDNS(t *testing.T, answerIP [4]byte) string {
	t.Helper()
	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen mock dns: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 4096)
		for {
			n, raddr, err := pc.ReadFrom(buf)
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
			})
			_ = b.StartQuestions()
			_ = b.Question(q)
			if q.Type == dnsmessage.TypeA {
				_ = b.StartAnswers()
				_ = b.AResource(dnsmessage.ResourceHeader{
					Name:  q.Name,
					Type:  dnsmessage.TypeA,
					Class: dnsmessage.ClassINET,
					TTL:   60,
				}, dnsmessage.AResource{A: answerIP})
			}
			if resp, err := b.Finish(); err == nil {
				_, _ = pc.WriteTo(resp, raddr)
			}
		}
	}()
	return pc.LocalAddr().String()
}

func TestSessionSetUpstreamDNSAndNotifyNetworkChangeResetsDirectUDP(t *testing.T) {
	t.Parallel()

	ipA := [4]byte{198, 51, 100, 101}
	ipB := [4]byte{198, 51, 100, 202}
	dnsA := startSessionMockDNS(t, ipA)
	dnsB := startSessionMockDNS(t, ipB)

	// Start a local UDP echo peer to verify ResetDirectUDP opens a fresh mapped port.
	echoPC, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen udp echo: %v", err)
	}
	t.Cleanup(func() { _ = echoPC.Close() })
	peersCh := make(chan string, 8)
	go func() {
		buf := make([]byte, 2048)
		for {
			_, raddr, err := echoPC.ReadFrom(buf)
			if err != nil {
				return
			}
			peersCh <- raddr.String()
		}
	}()
	echoAddr := echoPC.LocalAddr().(*net.UDPAddr)

	dev := newPacketInjectDevice()
	fc := &fakeClient{}
	var capturedResolveDirect func(context.Context, string) (netip.Addr, error)

	sess, err := Start(Config{
		Device:                dev,
		MTU:                   1360,
		UpstreamDNS:           dnsA,
		InitialInterfaceIndex: 5,
		MemLogInterval:        -1,
		OpenClient: func(cfg tnet.Config) (Client, error) {
			capturedResolveDirect = cfg.ResolveDirect
			return fc, nil
		},
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	// 1. Initial direct resolution hits dnsA.
	got1, err := capturedResolveDirect(context.Background(), "roam-check.example")
	if err != nil || got1 != netip.AddrFrom4(ipA) {
		t.Fatalf("initial ResolveDirect = (%v, %v), want %v", got1, err, netip.AddrFrom4(ipA))
	}

	// 2. Session.SetUpstreamDNS switches direct resolution immediately to dnsB.
	sess.SetUpstreamDNS(dnsB)
	got2, err := capturedResolveDirect(context.Background(), "roam-check.example")
	if err != nil || got2 != netip.AddrFrom4(ipB) {
		t.Fatalf("post-SetUpstreamDNS ResolveDirect = (%v, %v), want %v", got2, err, netip.AddrFrom4(ipB))
	}

	// 3. Inject a direct UDP packet through the TUN device -> opens a direct cone socket.
	pkt := buildIPv4UDPPacket([4]byte{198, 18, 0, 2}, [4]byte{127, 0, 0, 1}, 40001, uint16(echoAddr.Port), []byte("hello"))
	dev.rxCh <- pkt
	var peer1 string
	select {
	case peer1 = <-peersCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first direct UDP packet")
	}
	if st := sess.Status().Stats; st.ActiveUDP != 1 || st.TotalUDP != 1 {
		t.Fatalf("pre-roam stats = %+v, want ActiveUDP=1 TotalUDP=1", st)
	}

	// 4. NotifyNetworkChange resets direct UDP cone sockets.
	sess.NotifyNetworkChange()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sess.Status().Stats.ActiveUDP != 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if st := sess.Status().Stats; st.ActiveUDP != 0 {
		t.Fatalf("post-NotifyNetworkChange ActiveUDP = %d, want 0", st.ActiveUDP)
	}

	// 5. Next datagram from the same source port binds a fresh direct UDP socket.
	dev.rxCh <- pkt
	var peer2 string
	select {
	case peer2 = <-peersCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for post-roam direct UDP packet")
	}
	if peer2 == peer1 {
		t.Fatalf("expected fresh direct UDP mapped socket after NotifyNetworkChange, still got %s", peer2)
	}
	if st := sess.Status().Stats; st.TotalUDP != 2 {
		t.Fatalf("post-roam TotalUDP = %d, want 2", st.TotalUDP)
	}
}

func TestSessionNAT64LookupWiringAndRoamInvalidation(t *testing.T) {
	// Not parallel: mutates global netiface platform interface snapshot & NAT64 cache.
	t.Cleanup(func() {
		netiface.ClearPlatformNAT64Prefix()
		netiface.SetPlatformInterfaces(nil)
		netiface.InvalidateNAT64()
	})
	netiface.ClearPlatformNAT64Prefix()
	netiface.SetPlatformInterfaces([]netiface.PlatformInterface{
		{
			Name:      "pdp_ip0",
			Addrs:     []netip.Prefix{netip.MustParsePrefix("2001:db8:c001::10/64")},
			IsDefault: true,
			IsUp:      true,
		},
	})

	// Mock upstream DNS server answering ipv4only.arpa AAAA with a switchable prefix.
	var curAAAA atomic.Pointer[netip.Addr]
	firstAAAA := netip.MustParseAddr("2001:2:0:aab1::192.0.0.170")
	curAAAA.Store(&firstAAAA)

	pc, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("ListenPacket: %v", err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, peer, err := pc.ReadFrom(buf)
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
				RecursionDesired:   hdr.RecursionDesired,
				RecursionAvailable: true,
				RCode:              dnsmessage.RCodeSuccess,
			})
			_ = b.StartQuestions()
			_ = b.Question(q)
			_ = b.StartAnswers()
			if q.Type == dnsmessage.TypeAAAA && strings.EqualFold(strings.TrimSuffix(q.Name.String(), "."), "ipv4only.arpa") {
				if aaaa := curAAAA.Load(); aaaa != nil {
					_ = b.AAAAResource(dnsmessage.ResourceHeader{
						Name:  q.Name,
						Type:  dnsmessage.TypeAAAA,
						Class: dnsmessage.ClassINET,
						TTL:   60,
					}, dnsmessage.AAAAResource{AAAA: aaaa.As16()})
				}
			}
			if resp, err := b.Finish(); err == nil {
				_, _ = pc.WriteTo(resp, peer)
			}
		}
	}()

	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		UpstreamDNS:    pc.LocalAddr().String(),
		MemLogInterval: -1,
		OpenClient:     stubOpenClient,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer sess.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pfx, ok := netiface.NAT64(ctx)
	if !ok || pfx.String() != "2001:2:0:aab1::/96" {
		t.Fatalf("NAT64 via DirectResolver = (%s, %v), want 2001:2:0:aab1::/96", pfx, ok)
	}

	// Switch upstream carrier prefix and trigger roam NotifyNetworkChange -> cache invalidates & re-warms.
	secondAAAA := netip.MustParseAddr("64:ff9b::192.0.0.171")
	curAAAA.Store(&secondAAAA)
	sess.NotifyNetworkChange()

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if p, ok := netiface.NAT64Cached(); ok && p.String() == "64:ff9b::/96" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if p, ok := netiface.NAT64Cached(); !ok || p.String() != "64:ff9b::/96" {
		t.Fatalf("NAT64Cached after NotifyNetworkChange = (%s, %v), want 64:ff9b::/96", p, ok)
	}

	// Closing session restores previous lookup and clears DNS NAT64 cache.
	sess.Close()
	if p, ok := netiface.NAT64Cached(); ok {
		t.Fatalf("NAT64Cached after Close = (%s, true), want false", p)
	}
}
