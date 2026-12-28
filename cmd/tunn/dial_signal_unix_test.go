//go:build !windows

package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRunDialSessionUnixSignals(t *testing.T) {
	// Not t.Parallel(): sends process-wide SIGHUP / SIGTERM to os.Getpid().
	for _, tc := range []struct {
		name string
		sig  syscall.Signal
	}{
		{name: "SIGHUP", sig: syscall.SIGHUP},
		{name: "SIGTERM", sig: syscall.SIGTERM},
	} {
		t.Run("during_splice_"+tc.name, func(t *testing.T) {
			stateDir := t.TempDir()
			tracker := newDialSessionTrackerWithPID(stateDir, os.Getpid(), "tinybox.tunn", "22")
			conn := newFakeResumeDialConn()
			stdinR, stdinW := io.Pipe()
			defer stdinR.Close()
			defer stdinW.Close()
			var stdout, stderr bytes.Buffer

			ctx, stop := signal.NotifyContext(context.Background(), dialShutdownSignals()...)
			defer stop()

			codeCh := make(chan int, 1)
			go func() {
				codeCh <- runDialSession(ctx, func(context.Context) (net.Conn, error) {
					return conn, nil
				}, tracker, stdinR, &stdout, &stderr)
			}()

			select {
			case <-conn.readEntered:
			case <-time.After(2 * time.Second):
				t.Fatal("spliceStdio never entered conn.Read")
			}

			sessionFile := filepath.Join(stateDir, dialSessionsDirName, fmt.Sprintf("%d.json", os.Getpid()))
			if _, err := os.Stat(sessionFile); err != nil {
				t.Fatalf("expected session tracker file %s to exist: %v", sessionFile, err)
			}

			if err := syscall.Kill(os.Getpid(), tc.sig); err != nil {
				t.Fatalf("kill(%v): %v", tc.sig, err)
			}

			select {
			case code := <-codeCh:
				if code != 0 {
					t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("runDialSession did not exit after %s", tc.name)
			}

			if stderr.Len() != 0 {
				t.Fatalf("unexpected stderr on %s teardown: %q", tc.name, stderr.String())
			}
			if !conn.isClosed() {
				t.Fatalf("expected conn.Close() to be called on %s", tc.name)
			}
			if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
				t.Fatalf("expected session tracker file %s to be removed on %s, stat err = %v", sessionFile, tc.name, err)
			}
		})
	}

	t.Run("during_dial_SIGHUP", func(t *testing.T) {
		stateDir := t.TempDir()
		tracker := newDialSessionTrackerWithPID(stateDir, os.Getpid(), "tinybox.tunn", "22")
		var stdout, stderr bytes.Buffer
		dialEntered := make(chan struct{})

		ctx, stop := signal.NotifyContext(context.Background(), dialShutdownSignals()...)
		defer stop()

		codeCh := make(chan int, 1)
		go func() {
			codeCh <- runDialSession(ctx, func(dctx context.Context) (net.Conn, error) {
				close(dialEntered)
				<-dctx.Done()
				return nil, dctx.Err()
			}, tracker, bytes.NewReader(nil), &stdout, &stderr)
		}()

		select {
		case <-dialEntered:
		case <-time.After(2 * time.Second):
			t.Fatal("dialFn never started")
		}

		if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
			t.Fatalf("kill(SIGHUP): %v", err)
		}

		select {
		case code := <-codeCh:
			if code != 0 {
				t.Fatalf("exit code = %d, want 0 (stderr=%q)", code, stderr.String())
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runDialSession did not cancel dial on SIGHUP")
		}
		if stderr.Len() != 0 {
			t.Fatalf("unexpected stderr when SIGHUP cancelled dial: %q", stderr.String())
		}
		sessionFile := filepath.Join(stateDir, dialSessionsDirName, fmt.Sprintf("%d.json", os.Getpid()))
		if _, err := os.Stat(sessionFile); !os.IsNotExist(err) {
			t.Fatalf("expected no session file %s after cancelled dial, stat err = %v", sessionFile, err)
		}
	})
}

// signalSelf delivers sig to the current process, which is how the PAC-restore test
// exercises runUp's SIGINT/SIGTERM handling. Windows has no syscall.Kill, so its twin
// (upsig_windows_test.go) provides the same symbol as a non-compiling-failure stub;
// the test itself skips on Windows because POSIX signal delivery does not apply there.
func signalSelf(sig syscall.Signal) error {
	return syscall.Kill(syscall.Getpid(), sig)
}
