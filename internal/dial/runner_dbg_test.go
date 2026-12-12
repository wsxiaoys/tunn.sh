package dial

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"tunn.sh/internal/proto"
)

// TestRunnerDbgConcurrent proves (*runner).dbg serializes writes to cfg.Log:
// with TUNN_DEBUG set and a non-thread-safe writer (*bytes.Buffer), concurrent
// probe/relay goroutines must not race (verified under -race).
func TestRunnerDbgConcurrent(t *testing.T) {
	t.Setenv("TUNN_DEBUG", "1")
	var buf bytes.Buffer
	r := &runner{cfg: Config{Log: &buf}}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				r.dbg("probe %d: attempt %d", i, j)
			}
		}(i)
	}
	wg.Wait()
	if buf.Len() == 0 {
		t.Fatal("TUNN_DEBUG=1 produced no diagnostics")
	}
}

// TestRunnerDbgOff proves the false spellings keep diagnostics off: the old
// `os.Getenv("TUNN_DEBUG") != ""` parser treated TUNN_DEBUG=0/-false as
// *enabled*, so this pins the fix.
func TestRunnerDbgOff(t *testing.T) {
	for _, v := range []string{"0", "false", "no", "off", "FALSE"} {
		t.Setenv("TUNN_DEBUG", v)
		var buf bytes.Buffer
		r := &runner{cfg: Config{Log: &buf}}
		r.dbg("must not appear")
		if buf.Len() != 0 {
			t.Errorf("TUNN_DEBUG=%q emitted diagnostics: %q", v, buf.String())
		}
	}
}

// TestRunnerDbgDynamicSwitch verifies SetDebug(true) enables runner.dbg output
// without TUNN_DEBUG set, and SetDebug(false) disables it again.
func TestRunnerDbgDynamicSwitch(t *testing.T) {
	t.Setenv("TUNN_DEBUG", "")
	t.Cleanup(func() { SetDebug(false) })

	SetDebug(false)
	if DebugEnabled() {
		t.Fatal("DebugEnabled() = true after SetDebug(false)")
	}

	var buf bytes.Buffer
	r := &runner{cfg: Config{Log: &buf}}

	r.dbg("before enable")
	if buf.Len() != 0 {
		t.Fatalf("expected no output when disabled, got %q", buf.String())
	}

	SetDebug(true)
	if !DebugEnabled() {
		t.Fatal("DebugEnabled() = false after SetDebug(true)")
	}
	r.dbg("hello %s", "dynamic")
	if !strings.Contains(buf.String(), "tunn.sh: hello dynamic\n") {
		t.Fatalf("expected diagnostic line after SetDebug(true), got %q", buf.String())
	}

	buf.Reset()
	SetDebug(false)
	if DebugEnabled() {
		t.Fatal("DebugEnabled() = true after SetDebug(false)")
	}
	r.dbg("after disable")
	if buf.Len() != 0 {
		t.Fatalf("expected no output after SetDebug(false), got %q", buf.String())
	}
}

// TestRunnerWarnPunchDenied pins the one fallback line that has to appear at
// default verbosity: a punch the relay refused for authorization must be
// visible — whether the answer came from the signal path (the bare message) or
// from the legacy `ssh punch` child (the relay's stderr, which carries it) —
// while a routine direct-path miss stays silent so normal dialing is not noisy.
func TestRunnerWarnPunchDenied(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"signal denial", proto.NewSignalError(proto.ErrCodeDenied, proto.ErrDenied), true},
		{"wrapped signal denial", fmt.Errorf("punch: %w", proto.NewSignalError(proto.ErrCodeDenied, "tunn.sh: "+proto.ErrDenied)), true},
		{"unstructured english denial", errors.New(proto.ErrDenied), false},
		{"offline target", proto.NewSignalError(proto.ErrCodeOffline, "node is offline"), false},
		{"unreachable candidate", errors.New("dial: connection refused"), false},
		{"no error", nil, false},
	}
	for _, tc := range cases {
		var buf bytes.Buffer
		r := &runner{cfg: Config{Log: &buf}}
		r.warnPunchDenied(tc.err)
		if got := buf.Len() > 0; got != tc.want {
			t.Errorf("%s: logged=%v, want %v: %q", tc.name, got, tc.want, buf.String())
		}
		if tc.want && !strings.Contains(buf.String(), "using the relay") {
			t.Errorf("%s: line does not say it fell back to the relay: %q", tc.name, buf.String())
		}
	}
}
