package main

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"tunn.sh/internal/node"
	"tunn.sh/internal/webproxy"
)

func TestForegroundCommandsBindJobObject(t *testing.T) {
	t.Run("expose -f", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TUNN_DATA", tmp)
		t.Setenv("TUNN_STATE", shortStateDir(t, tmp))
		t.Setenv("TUNN_CACHE", tmp)

		deps := withAppDeps(t)
		var bound atomic.Int32
		deps.BindForegroundJob = func() { bound.Add(1) }

		ctx, cancel := context.WithCancel(context.Background())
		deps.ExposeForegroundSignalCtx = func() (context.Context, context.CancelFunc) {
			return ctx, cancel
		}
		deps.ExposeForegroundStart = func(sctx context.Context, _ exposeRunSpec) (exposeProcess, error) {
			cancel()
			<-sctx.Done()
			return nil, sctx.Err()
		}

		var out, errb syncBuffer
		_ = runExpose([]string{"-f", "3000", "--name", "web"}, &out, &errb)
		if bound.Load() != 1 {
			t.Fatalf("BindForegroundJob calls = %d, want 1", bound.Load())
		}
	})

	t.Run("connect -f", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TUNN_DATA", tmp)
		t.Setenv("TUNN_STATE", shortStateDir(t, tmp))
		t.Setenv("TUNN_CACHE", tmp)

		deps := withAppDeps(t)
		var bound atomic.Int32
		deps.BindForegroundJob = func() { bound.Add(1) }
		deps.SelfEnrollNode = func(context.Context, node.Config, node.SelfEnrollOptions) (node.EnrollResult, bool, error) {
			return node.EnrollResult{}, false, nil
		}
		deps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
		deps.Daemon.RunNode = func(_ context.Context, _ node.Config) error {
			return io.EOF
		}

		var errb syncBuffer
		_ = runConnect([]string{"-f"}, &errb)
		if bound.Load() != 1 {
			t.Fatalf("BindForegroundJob calls = %d, want 1", bound.Load())
		}
	})

	t.Run("up -f", func(t *testing.T) {
		tmp := t.TempDir()
		t.Setenv("TUNN_DATA", tmp)
		t.Setenv("TUNN_STATE", shortStateDir(t, tmp))
		t.Setenv("TUNN_CACHE", tmp)

		deps := withAppDeps(t)
		var bound atomic.Int32
		deps.BindForegroundJob = func() { bound.Add(1) }
		deps.IsHeadless = func() bool { return true }
		deps.Daemon.FetchRoomInfo = func(context.Context, string) (roomInfo, error) { return roomInfo{}, nil }
		deps.Daemon.NewProxyHandler = func(webproxy.Config, http.Handler) (*webproxy.Handler, error) {
			return nil, errors.New("stop early")
		}

		var out, errb syncBuffer
		_ = runUp([]string{"-f", "--no-open"}, &out, &errb)
		if bound.Load() != 1 {
			t.Fatalf("BindForegroundJob calls = %d, want 1", bound.Load())
		}
	})
}
