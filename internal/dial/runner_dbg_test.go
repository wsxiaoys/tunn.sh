package dial

import (
	"bytes"
	"sync"
	"testing"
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
