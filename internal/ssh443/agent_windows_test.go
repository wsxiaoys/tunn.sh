//go:build windows

package ssh443

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/agent"
	"golang.org/x/sys/windows"
)

func testWindowsPipeName(t *testing.T, tag string) string {
	t.Helper()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`\\.\pipe\tunn-test-%s-%d-%x`, tag, os.Getpid(), b)
}

func createTestNamedPipe(t *testing.T, name string, maxInstances uint32) windows.Handle {
	t.Helper()
	ptr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateNamedPipe(
		ptr,
		windows.PIPE_ACCESS_DUPLEX|windows.FILE_FLAG_OVERLAPPED,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT,
		maxInstances,
		65536,
		65536,
		0,
		nil,
	)
	if err != nil {
		t.Fatalf("CreateNamedPipe(%s): %v", name, err)
	}
	return h
}

func connectTestNamedPipe(h windows.Handle, timeoutMs uint32) error {
	ev, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(ev)

	ov := windows.Overlapped{HEvent: ev}
	err = windows.ConnectNamedPipe(h, &ov)
	if err == nil || errors.Is(err, windows.ERROR_PIPE_CONNECTED) {
		return nil
	}
	if !errors.Is(err, windows.ERROR_IO_PENDING) {
		return err
	}
	res, err := windows.WaitForSingleObject(ev, timeoutMs)
	if err != nil {
		_ = windows.CancelIoEx(h, &ov)
		return err
	}
	if res != windows.WAIT_OBJECT_0 {
		_ = windows.CancelIoEx(h, &ov)
		return windows.ERROR_SEM_TIMEOUT
	}
	var transferred uint32
	return windows.GetOverlappedResult(h, &ov, &transferred, false)
}

// TestDialSSHAgentWindowsPipeBusyRetry verifies that dialSSHAgent retries
// ERROR_PIPE_BUSY via WaitNamedPipeW and connects cleanly once the busy pipe
// instance is released, then speaks the ssh-agent protocol over the pipe.
func TestDialSSHAgentWindowsPipeBusyRetry(t *testing.T) {
	pipeName := testWindowsPipeName(t, "busy-retry")
	h := createTestNamedPipe(t, pipeName, 1)

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		_ = windows.CloseHandle(h)
		t.Fatal(err)
	}
	wantSigner, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		_ = windows.CloseHandle(h)
		t.Fatal(err)
	}
	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		_ = windows.CloseHandle(h)
		t.Fatal(err)
	}

	firstDone := make(chan struct{})
	serverErr := make(chan error, 1)
	serverClosed := make(chan struct{})

	go func() {
		defer close(serverClosed)
		if err := connectTestNamedPipe(h, 5000); err != nil {
			_ = windows.CloseHandle(h)
			serverErr <- fmt.Errorf("connect #1: %w", err)
			return
		}
		<-firstDone
		if err := windows.DisconnectNamedPipe(h); err != nil {
			_ = windows.CloseHandle(h)
			serverErr <- fmt.Errorf("DisconnectNamedPipe: %w", err)
			return
		}
		if err := connectTestNamedPipe(h, 5000); err != nil {
			_ = windows.CloseHandle(h)
			serverErr <- fmt.Errorf("connect #2: %w", err)
			return
		}
		srvFile := os.NewFile(uintptr(h), pipeName)
		defer srvFile.Close()
		_ = agent.ServeAgent(kr, srvFile)
		serverErr <- nil
	}()

	// Client 1 claims the single pipe instance so Client 2 hits ERROR_PIPE_BUSY.
	c1, err := dialSSHAgent(context.Background(), pipeName)
	if err != nil {
		close(firstDone)
		<-serverClosed
		t.Fatalf("client #1 dialSSHAgent: %v", err)
	}

	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = c1.Close()
		close(firstDone)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c2, err := dialSSHAgent(ctx, pipeName)
	if err != nil {
		<-serverClosed
		t.Fatalf("client #2 dialSSHAgent after ERROR_PIPE_BUSY: %v", err)
	}

	signers, err := agent.NewClient(c2).Signers()
	_ = c2.Close()
	<-serverClosed
	if serr := <-serverErr; serr != nil {
		t.Fatalf("pipe server: %v", serr)
	}
	if err != nil {
		t.Fatalf("agent Signers(): %v", err)
	}
	if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), wantSigner.PublicKey().Marshal()) {
		t.Fatalf("got %d signers, want matching ed25519 key over Windows named pipe", len(signers))
	}
}

// TestDialSSHAgentWindowsPipeBusyRespectsCtxCancel verifies that a permanently
// busy named pipe stops retrying promptly when ctx expires.
func TestDialSSHAgentWindowsPipeBusyRespectsCtxCancel(t *testing.T) {
	pipeName := testWindowsPipeName(t, "busy-cancel")
	h := createTestNamedPipe(t, pipeName, 1)

	connected := make(chan error, 1)
	go func() {
		connected <- connectTestNamedPipe(h, 5000)
	}()
	c1, err := dialSSHAgent(context.Background(), pipeName)
	if err != nil {
		_ = windows.CancelIoEx(h, nil)
		_ = windows.CloseHandle(h)
		t.Fatalf("client #1 dial: %v", err)
	}
	defer func() {
		_ = c1.Close()
		_ = windows.DisconnectNamedPipe(h)
		_ = windows.CloseHandle(h)
	}()
	if err := <-connected; err != nil {
		t.Fatalf("server connect: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	c2, err := dialSSHAgent(ctx, pipeName)
	elapsed := time.Since(start)
	if c2 != nil {
		_ = c2.Close()
		t.Fatal("unexpectedly connected to busy single-instance pipe")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if elapsed > time.Second {
		t.Fatalf("busy pipe cancel took %v, want < 1s", elapsed)
	}
}

// expiredDeadlineNoErrContext reports an already-elapsed deadline while Err()
// is still nil, deterministically exercising the race window where
// time.Until(deadline) <= 0 before Go's context timer goroutine marks ctx.Err().
type expiredDeadlineNoErrContext struct {
	context.Context
	deadline time.Time
}

func (c expiredDeadlineNoErrContext) Deadline() (time.Time, bool) {
	return c.deadline, true
}

// TestDialSSHAgentWindowsPipeBusyDeadlineRace verifies that when the retry
// deadline is bounded by ctx.Deadline(), reaching that deadline returns
// context.DeadlineExceeded even if ctx.Err() has not been populated yet, while
// an unbounded or looser ctx still reports ERROR_PIPE_BUSY after windowsPipeBusyTimeout.
func TestDialSSHAgentWindowsPipeBusyDeadlineRace(t *testing.T) {
	pipeName := testWindowsPipeName(t, "busy-deadline-race")
	h := createTestNamedPipe(t, pipeName, 1)

	connected := make(chan error, 1)
	go func() {
		connected <- connectTestNamedPipe(h, 5000)
	}()
	c1, err := dialSSHAgent(context.Background(), pipeName)
	if err != nil {
		_ = windows.CancelIoEx(h, nil)
		_ = windows.CloseHandle(h)
		t.Fatalf("client #1 dial: %v", err)
	}
	defer func() {
		_ = c1.Close()
		_ = windows.DisconnectNamedPipe(h)
		_ = windows.CloseHandle(h)
	}()
	if err := <-connected; err != nil {
		t.Fatalf("server connect: %v", err)
	}

	t.Run("ctx_deadline_elapsed_before_ctx_err", func(t *testing.T) {
		ctx := expiredDeadlineNoErrContext{
			Context:  context.Background(),
			deadline: time.Now().Add(-time.Millisecond),
		}
		c2, err := dialSSHAgent(ctx, pipeName)
		if c2 != nil {
			_ = c2.Close()
			t.Fatal("unexpectedly connected to busy single-instance pipe")
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("unbounded_ctx_returns_pipe_busy", func(t *testing.T) {
		orig := windowsPipeBusyTimeout
		windowsPipeBusyTimeout = 30 * time.Millisecond
		defer func() { windowsPipeBusyTimeout = orig }()

		c2, err := dialSSHAgent(context.Background(), pipeName)
		if c2 != nil {
			_ = c2.Close()
			t.Fatal("unexpectedly connected to busy single-instance pipe")
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			t.Fatalf("err = %v, want ERROR_PIPE_BUSY", err)
		}
		if errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("err = %v, should not be context.DeadlineExceeded for unbounded ctx", err)
		}
	})

	t.Run("longer_ctx_deadline_returns_pipe_busy", func(t *testing.T) {
		orig := windowsPipeBusyTimeout
		windowsPipeBusyTimeout = 30 * time.Millisecond
		defer func() { windowsPipeBusyTimeout = orig }()

		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		c2, err := dialSSHAgent(ctx, pipeName)
		if c2 != nil {
			_ = c2.Close()
			t.Fatal("unexpectedly connected to busy single-instance pipe")
		}
		if !errors.Is(err, windows.ERROR_PIPE_BUSY) {
			t.Fatalf("err = %v, want ERROR_PIPE_BUSY", err)
		}
	})
}

// TestResolveCallerSignersWindowsNamedPipeWedgedAgentCancel verifies that real
// overlapped Windows named pipe *os.File handles unblock cleanly on ctx
// cancellation during both List() and Sign() without deadlocking CloseHandle.
func TestResolveCallerSignersWindowsNamedPipeWedgedAgentCancel(t *testing.T) {
	t.Run("wedged_list_falls_back_to_identityfile", func(t *testing.T) {
		home := t.TempDir()
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		fileSigner, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			t.Fatal(err)
		}
		writeTestOpenSSHKeyAt(t, filepath.Join(home, ".ssh", "id_ed25519"), priv, nil)

		pipeName := testWindowsPipeName(t, "wedged-list")
		h := createTestNamedPipe(t, pipeName, 1)
		ag := &stallingAgent{stallList: true, unblock: make(chan struct{})}
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			if err := connectTestNamedPipe(h, 5000); err != nil {
				_ = windows.CloseHandle(h)
				return
			}
			f := os.NewFile(uintptr(h), pipeName)
			defer f.Close()
			_ = agent.ServeAgent(ag, f)
		}()
		t.Cleanup(func() {
			close(ag.unblock)
			select {
			case <-srvDone:
			case <-time.After(200 * time.Millisecond):
				_ = windows.CancelIoEx(h, nil)
				<-srvDone
			}
		})

		ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
		defer cancel()
		signers, cleanup, err := ResolveCallerSigners(ctx, CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent " + pipeName + "\nidentityfile %d\\.ssh\\id_ed25519\n"), nil
			},
		})
		if err != nil {
			t.Fatalf("ResolveCallerSigners: %v", err)
		}
		defer cleanup()
		if ctx.Err() != nil {
			t.Fatalf("parent ctx expired (%v) before fallback", ctx.Err())
		}
		if len(signers) != 1 || !bytes.Equal(signers[0].PublicKey().Marshal(), fileSigner.PublicKey().Marshal()) {
			t.Fatalf("signers len=%d, want on-disk id_ed25519", len(signers))
		}
	})

	t.Run("wedged_sign_unblocks_on_ctx_cancel", func(t *testing.T) {
		home := t.TempDir()
		agentSigner := testSigner(t)
		pipeName := testWindowsPipeName(t, "wedged-sign")
		h := createTestNamedPipe(t, pipeName, 1)
		ag := &stallingAgent{signers: []ssh.Signer{agentSigner}, stallSign: true, unblock: make(chan struct{})}
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			if err := connectTestNamedPipe(h, 5000); err != nil {
				_ = windows.CloseHandle(h)
				return
			}
			f := os.NewFile(uintptr(h), pipeName)
			defer f.Close()
			_ = agent.ServeAgent(ag, f)
		}()
		t.Cleanup(func() {
			close(ag.unblock)
			select {
			case <-srvDone:
			case <-time.After(200 * time.Millisecond):
				_ = windows.CancelIoEx(h, nil)
				<-srvDone
			}
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		signers, cleanup, err := ResolveCallerSigners(ctx, CallerSignerOptions{
			Relay:    "tunn.sh",
			UserHome: func() (string, error) { return home, nil },
			Getenv:   func(string) string { return "" },
			RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
				return []byte("identityagent " + pipeName + "\n"), nil
			},
		})
		if err != nil {
			t.Fatalf("ResolveCallerSigners: %v", err)
		}
		defer cleanup()
		if len(signers) != 1 {
			t.Fatalf("len(signers) = %d, want 1", len(signers))
		}

		done := make(chan error, 1)
		go func() {
			_, err := signers[0].Sign(rand.Reader, []byte("win-pipe-payload"))
			done <- err
		}()
		time.AfterFunc(80*time.Millisecond, cancel)
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("Sign() unexpectedly succeeded after ctx cancel")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("Windows named pipe signer.Sign() deadlocked despite ctx cancellation")
		}
	})
}
func TestResolveIdentityAgentPathWindowsDefaultPipe(t *testing.T) {
	t.Parallel()
	empty := func(string) string { return "" }
	got := resolveIdentityAgentPath(SSHGConfig{
		IdentityAgentSet: true,
		IdentityAgent:    "SSH_AUTH_SOCK",
	}, `C:\Users\dev`, empty)
	if got != windowsDefaultAgentPipe {
		t.Fatalf("resolveIdentityAgentPath(SSH_AUTH_SOCK, empty env) = %q, want %q", got, windowsDefaultAgentPipe)
	}
	if gotNone := resolveIdentityAgentPath(SSHGConfig{
		IdentityAgentSet: true,
		IdentityAgent:    "none",
	}, `C:\Users\dev`, empty); gotNone != "" {
		t.Fatalf("resolveIdentityAgentPath(none) = %q, want empty", gotNone)
	}
}

func TestDiscoverCallerPublicKeysWindowsNamedPipe(t *testing.T) {
	pipeName := testWindowsPipeName(t, "discover-pub")
	h := createTestNamedPipe(t, pipeName, 1)

	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		_ = windows.CloseHandle(h)
		t.Fatal(err)
	}
	wantPub, err := ssh.NewPublicKey(priv.Public())
	if err != nil {
		_ = windows.CloseHandle(h)
		t.Fatal(err)
	}
	kr := agent.NewKeyring()
	if err := kr.Add(agent.AddedKey{PrivateKey: priv}); err != nil {
		_ = windows.CloseHandle(h)
		t.Fatal(err)
	}

	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		if err := connectTestNamedPipe(h, 5000); err != nil {
			_ = windows.CloseHandle(h)
			return
		}
		f := os.NewFile(uintptr(h), pipeName)
		defer f.Close()
		_ = agent.ServeAgent(kr, f)
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	keys, err := DiscoverCallerPublicKeys(ctx, CallerSignerOptions{
		Relay:    "tunn.sh",
		UserHome: func() (string, error) { return t.TempDir(), nil },
		Getenv:   func(string) string { return "" },
		RunSSHG: func(_ context.Context, _ []string, _ string) ([]byte, error) {
			return []byte("identityagent " + pipeName + "\n"), nil
		},
	})
	<-srvDone
	if err != nil {
		t.Fatalf("DiscoverCallerPublicKeys(windows pipe): %v", err)
	}
	found := false
	for _, k := range keys {
		if bytes.Equal(k.Marshal(), wantPub.Marshal()) {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("DiscoverCallerPublicKeys did not return key from Windows named pipe %s (got %d keys)", pipeName, len(keys))
	}
}
