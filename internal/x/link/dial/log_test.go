package dial

import (
	"bytes"
	"io"
	"log"
	"sync"
	"testing"
)

func TestQuietStdLog(t *testing.T) {
	prev := log.Writer()
	t.Cleanup(func() { log.SetOutput(prev) })

	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Setenv("TUNN_DEBUG", "1")
	var debugOnce sync.Once
	quietStdLog(&debugOnce)
	if log.Writer() != &buf {
		t.Fatalf("TUNN_DEBUG=1 overwrote log.Writer()")
	}

	t.Setenv("TUNN_DEBUG", "0")
	var quietOnce sync.Once
	quietStdLog(&quietOnce)
	if log.Writer() != io.Discard {
		t.Fatalf("TUNN_DEBUG=0 log.Writer() = %v, want io.Discard", log.Writer())
	}

	// Second call on the same sync.Once does not clobber a later SetOutput.
	log.SetOutput(&buf)
	quietStdLog(&quietOnce)
	if log.Writer() != &buf {
		t.Fatalf("second quietStdLog call overwrote log.Writer()")
	}
}
