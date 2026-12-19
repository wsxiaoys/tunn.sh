package tunsession

import (
	"bytes"
	"context"
	"errors"
	"os"
	"regexp"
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
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

var memLogLineRe = regexp.MustCompile(
	`^tun: mem heap_alloc=\d+\.\dMiB heap_inuse=\d+\.\dMiB heap_idle=\d+\.\dMiB sys=\d+\.\dMiB gc=\d+ goroutines=\d+ tcp=\d+ udp=\d+ fakeip=\d+$`,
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
	logBuf := &syncBuffer{}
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

	// Wait for at least one periodic mem log line.
	deadline := time.Now().Add(2 * time.Second)
	for len(memLogLines(logBuf.String())) == 0 {
		if time.Now().After(deadline) {
			sess.Close()
			t.Fatalf("timed out waiting for periodic mem log; log:\n%s", logBuf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}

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

	// Verify no further lines are emitted after Close.
	countAtClose := len(afterCloseLines)
	time.Sleep(60 * time.Millisecond)
	if got := len(memLogLines(logBuf.String())); got != countAtClose {
		t.Fatalf("mem log lines continued after Close(): atClose=%d later=%d", countAtClose, got)
	}
}

func TestSessionDisabledPeriodicMemLogStillLogsOnClose(t *testing.T) {
	logBuf := &syncBuffer{}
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

	time.Sleep(40 * time.Millisecond)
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
	buf     syncBuffer
}

func (w *toggleLogWriter) Enabled() bool {
	return w.enabled.Load()
}

func (w *toggleLogWriter) Write(p []byte) (int, error) {
	return w.buf.Write(p)
}

func TestSessionMemLogRespectsEnabledWriter(t *testing.T) {
	// 1. Disabled for entire lifetime: no periodic or Close watermark logs.
	disabledLog := &toggleLogWriter{}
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
	time.Sleep(60 * time.Millisecond)
	sess1.Close()
	if got := memLogLines(disabledLog.buf.String()); len(got) != 0 {
		t.Fatalf("expected 0 mem log lines while disabled, got %d: %v", len(got), got)
	}

	// 2. Starts disabled, then enabled dynamically: emits periodic and Close watermarks.
	toggleLog := &toggleLogWriter{}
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
	time.Sleep(50 * time.Millisecond)
	if got := memLogLines(toggleLog.buf.String()); len(got) != 0 {
		sess2.Close()
		t.Fatalf("expected 0 mem log lines before enabling, got %d: %v", len(got), got)
	}

	toggleLog.enabled.Store(true)
	deadline := time.Now().Add(2 * time.Second)
	for len(memLogLines(toggleLog.buf.String())) == 0 {
		if time.Now().After(deadline) {
			sess2.Close()
			t.Fatalf("timed out waiting for mem log after enabling; log:\n%s", toggleLog.buf.String())
		}
		time.Sleep(10 * time.Millisecond)
	}
	beforeClose := len(memLogLines(toggleLog.buf.String()))
	sess2.Close()
	afterClose := memLogLines(toggleLog.buf.String())
	if len(afterClose) <= beforeClose {
		t.Fatalf("expected final mem log line on Close after enabling: before=%d after=%d", beforeClose, len(afterClose))
	}
}
