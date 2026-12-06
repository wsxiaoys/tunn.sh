package node

import (
	"context"
	"strings"
	"testing"
	"time"

	"tunn.sh/internal/muxer"
)

func withRun(t *testing.T, fn func(ctx context.Context, name string, args ...string) ([]byte, error)) {
	t.Helper()
	t.Cleanup(muxer.WithRunForTest(fn))
}

func withRunDir(t *testing.T, fn func(ctx context.Context, dir, name string, args ...string) ([]byte, error)) {
	t.Helper()
	t.Cleanup(muxer.WithRunDirForTest(fn))
}

func withRunLog(t *testing.T, fn func(name string, args []string) ([]byte, error)) *[]string {
	t.Helper()
	var calls []string
	withRun(t, func(_ context.Context, name string, args ...string) ([]byte, error) {
		calls = append(calls, strings.TrimSpace(name+" "+strings.Join(args, " ")))
		if fn != nil {
			return fn(name, args)
		}
		return nil, nil
	})
	return &calls
}

func withEnviron(t *testing.T, env []string) {
	t.Helper()
	t.Cleanup(muxer.WithEnvironForTest(env))
}

func withTabStatusClock(t *testing.T, fn func() time.Time) {
	t.Helper()
	t.Cleanup(muxer.WithClockForTest(fn))
}

func withLookPath(t *testing.T, fn func(file string) (string, error)) {
	t.Helper()
	t.Cleanup(muxer.WithLookPathForTest(fn))
}
