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
	var debugOnce sync.Once
	quietStdLog(&debugOnce, true)
	if log.Writer() != &buf {
		t.Fatalf("debug=true overwrote log.Writer()")
	}

	var quietOnce sync.Once
	quietStdLog(&quietOnce, false)
	if log.Writer() != io.Discard {
		t.Fatalf("debug=false log.Writer() = %v, want io.Discard", log.Writer())
	}

	// Second call on the same sync.Once does not clobber a later SetOutput.
	log.SetOutput(&buf)
	quietStdLog(&quietOnce, false)
	if log.Writer() != &buf {
		t.Fatalf("second quietStdLog call overwrote log.Writer()")
	}
}
