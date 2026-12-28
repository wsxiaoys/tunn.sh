package main

import (
	"bytes"
	"strings"
	"sync"
	"testing"
)

func TestApplyMemoryLimitOnce(t *testing.T) {
	t.Parallel()
	var (
		once       sync.Once
		limitCalls []int64
		gcCalls    []int
		buf        bytes.Buffer
	)

	setLimit := func(v int64) int64 {
		limitCalls = append(limitCalls, v)
		return v
	}
	setGC := func(v int) int {
		gcCalls = append(gcCalls, v)
		return v
	}

	applyMemoryLimitOnce(&once, setLimit, setGC, &buf)
	applyMemoryLimitOnce(&once, setLimit, setGC, &buf)

	if len(limitCalls) != 1 || limitCalls[0] != 28<<20 {
		t.Fatalf("setLimit calls = %v, want [%d]", limitCalls, int64(28<<20))
	}
	if len(gcCalls) != 1 || gcCalls[0] != 25 {
		t.Fatalf("setGC calls = %v, want [25]", gcCalls)
	}
	wantLog := "tun: memlimit=28MiB gogc=25\n"
	if got := buf.String(); got != wantLog {
		t.Fatalf("log = %q, want %q", got, wantLog)
	}
	if lines := strings.Split(strings.TrimSpace(buf.String()), "\n"); len(lines) != 1 {
		t.Fatalf("expected 1 log line, got %d: %q", len(lines), buf.String())
	}
}
