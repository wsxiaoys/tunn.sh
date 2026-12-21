package tunsession

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/netip"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	wgtun "golang.zx2c4.com/wireguard/tun"

	"tunn.sh/internal/device/exitdial"
	"tunn.sh/internal/exit"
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

type stubNodeDialer struct{}

func (stubNodeDialer) Dial(context.Context, string, ssh.PublicKey) (*ssh.Client, func(), error) {
	return nil, nil, errors.New("unused")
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
		ExitDialFactory: func(exitdial.DialerConfig) exit.DialFunc {
			return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{}, errors.New("unused")
			}
		},
		NodeDialFactory: func(exitdial.DialerConfig) exitdial.NodeDialer {
			return stubNodeDialer{}
		},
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
		ExitDialFactory: func(exitdial.DialerConfig) exit.DialFunc {
			return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{}, errors.New("unused")
			}
		},
		NodeDialFactory: func(exitdial.DialerConfig) exitdial.NodeDialer {
			return stubNodeDialer{}
		},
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
		ExitDialFactory: func(exitdial.DialerConfig) exit.DialFunc {
			return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{}, errors.New("unused")
			}
		},
		NodeDialFactory: func(exitdial.DialerConfig) exitdial.NodeDialer {
			return stubNodeDialer{}
		},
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
		ExitDialFactory: func(exitdial.DialerConfig) exit.DialFunc {
			return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{}, errors.New("unused")
			}
		},
		NodeDialFactory: func(exitdial.DialerConfig) exitdial.NodeDialer {
			return stubNodeDialer{}
		},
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
			ExitDialFactory: func(exitdial.DialerConfig) exit.DialFunc {
				return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
					return exit.DialResult{}, errors.New("unused")
				}
			},
			NodeDialFactory: func(exitdial.DialerConfig) exitdial.NodeDialer {
				return stubNodeDialer{}
			},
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
					ExitDialFactory: func(exitdial.DialerConfig) exit.DialFunc {
						return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
							return exit.DialResult{}, errors.New("unused")
						}
					},
					NodeDialFactory: func(exitdial.DialerConfig) exitdial.NodeDialer {
						return stubNodeDialer{}
					},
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

	var captured exitdial.DialerConfig
	sess, err := Start(Config{
		Device:         newMockDevice(),
		MTU:            1360,
		Relay:          relayIP.String() + ":22",
		MemLogInterval: -1,
		Log:            io.Discard,
		ExitDialFactory: func(cfg exitdial.DialerConfig) exit.DialFunc {
			captured = cfg
			return func(context.Context, exit.ExitNode) (exit.DialResult, error) {
				return exit.DialResult{}, errors.New("unused")
			}
		},
		NodeDialFactory: func(exitdial.DialerConfig) exitdial.NodeDialer {
			return stubNodeDialer{}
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

	// DialerConfig.OnBypassIP must be wired to engine.AddBypassIP.
	if captured.OnBypassIP == nil {
		t.Fatal("expected ExitDialFactory to receive non-nil DialerConfig.OnBypassIP")
	}
	captured.OnBypassIP(extRelayIP)
	if !eng.IsBypassIP(extRelayIP) {
		t.Fatalf("expected external relay IP %s to be bypassed after OnBypassIP", extRelayIP)
	}

	// Verify appendDirectHost strips ports and IPv6 brackets without mutating base.
	base := []string{"stun.cloudflare.com"}
	got := appendDirectHost(base, "[2001:db8::22]:22")
	if len(base) != 1 || len(got) != 2 || got[1] != "2001:db8::22" {
		t.Fatalf("appendDirectHost = %v (base=%v), want [stun.cloudflare.com 2001:db8::22]", got, base)
	}
}
