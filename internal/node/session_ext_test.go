//go:build unix

package node

import (
	"bytes"
	"context"
	"encoding/base64"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/pkg/ext"
)

func TestSessionExtShellPre101BufferingNonBlockingAndCrashCleanup(t *testing.T) {
	t.Parallel()
	host, sock := startTestExtHostSocket(t, ext.HostOptions{
		ShellDialTimeout: 2 * time.Second,
	})

	connected := make(chan struct{}, 1)
	allowAccept := make(chan struct{})
	shellStarted := make(chan ext.ShellRequest, 1)
	crashStream := make(chan struct{})
	gotCtrlTypes := make(chan string, 8)

	client := ext.NewClient(ext.ClientConfig{
		Name:        "app",
		SocketPath:  sock,
		OnConnected: func() { connected <- struct{}{} },
	})
	client.OnShell(func(ctx context.Context, req ext.ShellRequest, accept func() (*ext.ShellStream, error)) {
		shellStarted <- req
		<-allowAccept // hold POST /_shell in-flight to verify pre-101 buffering!
		stream, err := accept()
		if err != nil {
			return
		}
		defer stream.Close()

		for {
			ft, payload, err := stream.ReadFrame()
			if err != nil {
				return
			}
			switch ft {
			case ext.FrameData:
				_ = stream.WriteData(append([]byte("ext:"), payload...))
			case ext.FrameCtrl:
				c, err := ext.DecodeCtrl(payload)
				if err != nil {
					return
				}
				gotCtrlTypes <- c.Type
				if c.Type == "custom@tunn.sh" {
					// Reply true to the buffered pre-101 request.
					_ = stream.WriteCtrl(ext.ShellCtrl{Op: ext.ShellCtrlOpReply, ID: c.ID, OK: true})
				} else if c.Type == "hang-then-crash@tunn.sh" {
					// Do NOT reply; keep reading subsequent CTRL frames until crashStream closes!
					go func() {
						<-crashStream
						_ = stream.Close()
					}()
				}
			}
		}
	})

	extCtx, extCancel := context.WithCancel(context.Background())
	defer extCancel()
	go func() { _ = client.ConnectOnce(extCtx) }()
	<-connected

	srv := newInnerServer(hostKey(t), "")
	srv.extHost = host
	k := signer(t)
	srv.setKeys([]string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.PublicKey())))})

	cl, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := cl.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()

	// Send generic TUNN_* env vars before shell start.
	if err := sess.Setenv("TUNN_CUSTOM_FOO", "bar123"); err != nil {
		t.Fatalf("Setenv TUNN_CUSTOM_FOO: %v", err)
	}
	if err := sess.Setenv("TUNN_INITIAL_TAB", "tab-42"); err != nil {
		t.Fatalf("Setenv TUNN_INITIAL_TAB: %v", err)
	}
	if err := sess.RequestPty("xterm-256color", 30, 100, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}

	stdin, err := sess.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}

	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}

	// Verify POST /_shell received generic tunn_env.
	var gotReq ext.ShellRequest
	select {
	case gotReq = <-shellStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for POST /_shell")
	}
	if gotReq.Cols != 100 || gotReq.Rows != 30 ||
		gotReq.TunnEnv["TUNN_CUSTOM_FOO"] != "bar123" ||
		gotReq.TunnEnv["TUNN_INITIAL_TAB"] != "tab-42" {
		t.Fatalf("ShellRequest = %+v", gotReq)
	}

	// While POST /_shell is still in-flight (pre-101), send window-change + custom@tunn.sh + stdin!
	if err := sess.WindowChange(45, 140); err != nil {
		t.Fatalf("pre-101 WindowChange: %v", err)
	}
	customDone := make(chan bool, 1)
	go func() {
		ok, _ := sess.SendRequest("custom@tunn.sh", true, []byte("hello"))
		customDone <- ok
	}()
	// Write stdin before 101 completes.
	_, _ = io.WriteString(stdin, "ping")

	// Now allow 101 Switching Protocols!
	close(allowAccept)

	// Verify pre-101 requests arrived FIFO: window-change then custom@tunn.sh.
	firstType := <-gotCtrlTypes
	secondType := <-gotCtrlTypes
	if firstType != "window-change" || secondType != "custom@tunn.sh" {
		t.Fatalf("buffered CTRL order = [%q, %q], want [window-change, custom@tunn.sh]", firstType, secondType)
	}
	select {
	case ok := <-customDone:
		if !ok {
			t.Fatal("buffered custom@tunn.sh reply = false, want true")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for custom@tunn.sh reply")
	}

	// Verify buffered stdin arrived and DATA echoed back.
	buf := make([]byte, 8)
	if _, err := io.ReadFull(stdout, buf); err != nil {
		t.Fatalf("read echoed stdout: %v", err)
	}
	if string(buf) != "ext:ping" {
		t.Fatalf("echoed stdout = %q, want ext:ping", string(buf))
	}

	// Verify non-blocking serve(reqs) + abrupt /_shell crash replies false to all pending want_reply requests.
	pendingReply := make(chan bool, 1)
	go func() {
		ok, _ := sess.SendRequest("hang-then-crash@tunn.sh", true, []byte("p"))
		pendingReply <- ok
	}()
	if got := <-gotCtrlTypes; got != "hang-then-crash@tunn.sh" {
		t.Fatalf("got ctrl %q, want hang-then-crash@tunn.sh", got)
	}
	// Send a follow-up request (want_reply=false) while hang-then-crash@tunn.sh
	// is still awaiting its reply: serve(reqs) must forward it immediately without blocking!
	if _, err := sess.SendRequest("ping-nonblock@tunn.sh", false, []byte("nb")); err != nil {
		t.Fatalf("SendRequest ping-nonblock@tunn.sh: %v", err)
	}
	select {
	case got := <-gotCtrlTypes:
		if got != "ping-nonblock@tunn.sh" {
			t.Fatalf("got ctrl %q, want ping-nonblock@tunn.sh", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("serve(reqs) blocked waiting for earlier want_reply request")
	}

	// Crash extension stream without replying to hang-then-crash@tunn.sh -> must promptly reply false!
	close(crashStream)
	select {
	case ok := <-pendingReply:
		if ok {
			t.Fatal("abrupt close replied true to pending request, want false")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("pending want_reply request hung after abrupt /_shell close")
	}
	_ = base64.StdEncoding
}

func TestSessionExtShellTimeoutAnd204FallbackNeverLeaksTunnEnv(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		stall bool
	}{
		{name: "204_decline", stall: false},
		{name: "2s_timeout_fallback", stall: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			host, sock := startTestExtHostSocket(t, ext.HostOptions{
				ShellDialTimeout: 120 * time.Millisecond,
			})
			connected := make(chan struct{}, 1)
			releaseStall := make(chan struct{})
			t.Cleanup(func() { close(releaseStall) })

			client := ext.NewClient(ext.ClientConfig{
				Name:        "app",
				SocketPath:  sock,
				OnConnected: func() { connected <- struct{}{} },
			})
			client.OnShell(func(ctx context.Context, _ ext.ShellRequest, _ func() (*ext.ShellStream, error)) {
				if tc.stall {
					select {
					case <-ctx.Done():
					case <-releaseStall:
					}
					return
				}
				// Return without calling accept -> 204 No Content.
			})

			extCtx, extCancel := context.WithCancel(context.Background())
			defer extCancel()
			go func() { _ = client.ConnectOnce(extCtx) }()
			<-connected

			srv := newInnerServer(hostKey(t), "")
			srv.extHost = host
			k := signer(t)
			srv.setKeys([]string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.PublicKey())))})

			cl, err := dial(t, srv, k)
			if err != nil {
				t.Fatal(err)
			}
			sess, err := cl.NewSession()
			if err != nil {
				t.Fatal(err)
			}
			defer sess.Close()

			if err := sess.Setenv("TUNN_SECRET_PROBE", "must_not_leak"); err != nil {
				t.Fatalf("Setenv TUNN_SECRET_PROBE: %v", err)
			}
			if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			var outMu sync.Mutex
			sess.Stdout = &syncBytesWriter{mu: &outMu, buf: &out}
			stdin, err := sess.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}

			if err := sess.Shell(); err != nil {
				t.Fatal(err)
			}
			// Send a buffered *@tunn.sh request while fallback happens: must reply false, never hang.
			reqDone := make(chan bool, 1)
			go func() {
				ok, _ := sess.SendRequest("select@tunn.sh", true, ssh.Marshal(struct{ Unit string }{"t1"}))
				reqDone <- ok
			}()
			select {
			case ok := <-reqDone:
				if ok {
					t.Fatal("select@tunn.sh on bare fallback = true, want false")
				}
			case <-time.After(3 * time.Second):
				t.Fatal("select@tunn.sh hung on fallback")
			}

			// Probe bare child shell environment for TUNN_SECRET_PROBE.
			_, _ = io.WriteString(stdin, "printf 'PROBE=[%s]\\n' \"$TUNN_SECRET_PROBE\"; exit 0\n")
			_ = sess.Wait()

			outMu.Lock()
			got := out.String()
			outMu.Unlock()
			if !strings.Contains(got, "PROBE=[]") || strings.Contains(got, "must_not_leak") {
				t.Fatalf("bare fallback shell leaked TUNN_SECRET_PROBE or failed to run; output=%q", got)
			}
		})
	}
}

type syncBytesWriter struct {
	mu  *sync.Mutex
	buf *bytes.Buffer
}

func (w *syncBytesWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func TestSessionExtActiveCtrlQueueAndPendingBounded(t *testing.T) {
	t.Parallel()

	// 1. Direct bound check on enqueueExtCtrlLocked for extCtrlQueue and extPending.
	s := &session{
		extState:   extShellActive,
		extPending: make(map[uint64]*ssh.Request),
	}
	s.mu.Lock()
	for i := 0; i < maxExtCtrlQueue; i++ {
		if !s.enqueueExtCtrlLocked(&ssh.Request{Type: "window-change", WantReply: false}) {
			s.mu.Unlock()
			t.Fatalf("enqueueExtCtrlLocked returned false at %d < %d", i, maxExtCtrlQueue)
		}
	}
	if s.enqueueExtCtrlLocked(&ssh.Request{Type: "window-change", WantReply: false}) {
		s.mu.Unlock()
		t.Fatalf("enqueueExtCtrlLocked exceeded maxExtCtrlQueue (%d)", maxExtCtrlQueue)
	}
	if len(s.extCtrlQueue) != maxExtCtrlQueue {
		s.mu.Unlock()
		t.Fatalf("len(extCtrlQueue) = %d, want %d", len(s.extCtrlQueue), maxExtCtrlQueue)
	}
	// Clear queue, fill extPending up to maxExtCtrlQueue, and confirm WantReply is rejected.
	s.extCtrlQueue = nil
	for i := 0; i < maxExtCtrlQueue; i++ {
		s.extPending[uint64(i+1)] = &ssh.Request{Type: "focus@tunn.sh", WantReply: true}
	}
	if s.enqueueExtCtrlLocked(&ssh.Request{Type: "focus@tunn.sh", WantReply: true}) {
		s.mu.Unlock()
		t.Fatalf("enqueueExtCtrlLocked exceeded maxExtCtrlQueue pending replies (%d)", maxExtCtrlQueue)
	}
	if len(s.extPending) != maxExtCtrlQueue {
		s.mu.Unlock()
		t.Fatalf("len(extPending) = %d, want %d", len(s.extPending), maxExtCtrlQueue)
	}
	s.mu.Unlock()

	// 2. End-to-end SSH test: extension accepts 101 and stalls reading the yamux stream
	//    so stream.WriteCtrl blocks via yamux flow control. Flooding fire-and-forget
	//    window-change requests fills extCtrlQueue to maxExtCtrlQueue, and a subsequent
	//    WantReply request immediately receives ok=false without blocking or OOM.
	host, sock := startTestExtHostSocket(t, ext.HostOptions{
		ShellDialTimeout: 2 * time.Second,
	})
	connected := make(chan struct{}, 1)
	shellReady := make(chan struct{}, 1)
	releaseExt := make(chan struct{})
	defer close(releaseExt)

	client := ext.NewClient(ext.ClientConfig{
		Name:        "app",
		SocketPath:  sock,
		OnConnected: func() { connected <- struct{}{} },
	})
	client.OnShell(func(ctx context.Context, req ext.ShellRequest, accept func() (*ext.ShellStream, error)) {
		stream, err := accept()
		if err != nil {
			return
		}
		defer stream.Close()
		shellReady <- struct{}{}
		<-releaseExt
	})

	extCtx, extCancel := context.WithCancel(context.Background())
	defer extCancel()
	go func() { _ = client.ConnectOnce(extCtx) }()
	<-connected

	srv := newInnerServer(hostKey(t), "")
	srv.extHost = host
	k := signer(t)
	srv.setKeys([]string{strings.TrimSpace(string(ssh.MarshalAuthorizedKey(k.PublicKey())))})

	cli, err := dial(t, srv, k)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := cli.NewSession()
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if err := sess.RequestPty("xterm-256color", 24, 80, ssh.TerminalModes{}); err != nil {
		t.Fatal(err)
	}
	if err := sess.Shell(); err != nil {
		t.Fatal(err)
	}
	<-shellReady

	// Send large fire-and-forget payloads to saturate yamux stream window (256 KiB)
	// and fill s.extCtrlQueue to maxExtCtrlQueue.
	bigPayload := bytes.Repeat([]byte("A"), 4096)
	for i := 0; i < maxExtCtrlQueue+128; i++ {
		if _, err := sess.SendRequest("flood@tunn.sh", false, bigPayload); err != nil {
			t.Fatalf("flood SendRequest %d: %v", i, err)
		}
	}

	ok, err := sess.SendRequest("focus@tunn.sh", true, nil)
	if err != nil {
		t.Fatalf("overflow WantReply SendRequest err: %v", err)
	}
	if ok {
		t.Fatal("overflow WantReply SendRequest returned true when extCtrlQueue is full, want false")
	}
}
