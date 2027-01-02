package muxer

import (
	"context"
	"time"
)

// WithRunForTest replaces the command runner used by CLI muxers and returns a
// restore function. For tests only.
func WithRunForTest(fn func(ctx context.Context, name string, args ...string) ([]byte, error)) func() {
	prevRun := runContext
	prevDir := runContextDir
	prevDaemon := runContextDaemon
	runContext = fn
	runContextDir = func(ctx context.Context, _ string, name string, args ...string) ([]byte, error) {
		return fn(ctx, name, args...)
	}
	runContextDaemon = func(ctx context.Context, _ string, name string, args ...string) ([]byte, error) {
		return fn(ctx, name, args...)
	}
	return func() {
		runContext = prevRun
		runContextDir = prevDir
		runContextDaemon = prevDaemon
	}
}

// WithRunDirForTest replaces the directory-aware command runner used by CLI
// muxers and returns a restore function. For tests only.
func WithRunDirForTest(fn func(ctx context.Context, dir, name string, args ...string) ([]byte, error)) func() {
	prev := runContextDir
	prevDaemon := runContextDaemon
	runContextDir = fn
	runContextDaemon = fn
	return func() {
		runContextDir = prev
		runContextDaemon = prevDaemon
	}
}

// WithEnvironForTest replaces the environment lookup used by muxer detection
// and socket resolution and returns a restore function. For tests only.
func WithEnvironForTest(env []string) func() {
	prev := environ
	cp := append([]string(nil), env...)
	environ = func() []string { return cp }
	return func() {
		environ = prev
	}
}

// WithClockForTest resets tab status memory, installs fn as its clock, and
// returns a restore function that resets memory and restores the default clock.
// For tests only.
func WithClockForTest(fn func() time.Time) func() {
	resetTabStatusMemory()
	setTabStatusClock(fn)
	return resetTabStatusMemory
}

// WithLookPathForTest replaces the PATH lookup used by AvailableHarnesses and
// returns a restore function. For tests only.
func WithLookPathForTest(fn func(file string) (string, error)) func() {
	prev := lookPath
	lookPath = fn
	return func() {
		lookPath = prev
	}
}
