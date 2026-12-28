package node

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/netwin/yamuxcfg"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/listener"
)

func TestSignalOpenerDisconnectedAndNil(t *testing.T) {
	t.Parallel()

	var nilOpener *SignalOpener
	if nilOpener.Available() {
		t.Fatal("nil SignalOpener.Available() = true, want false")
	}
	if _, err := nilOpener.OpenSignalStream(context.Background()); !errors.Is(err, ErrSignalStreamUnavailable) {
		t.Fatalf("nil OpenSignalStream err = %v, want ErrSignalStreamUnavailable", err)
	}

	opener := NewSignalOpener()
	if opener.Available() {
		t.Fatal("fresh SignalOpener.Available() = true, want false")
	}
	if _, err := opener.OpenSignalStream(context.Background()); !errors.Is(err, ErrSignalStreamUnavailable) {
		t.Fatalf("disconnected OpenSignalStream err = %v, want ErrSignalStreamUnavailable", err)
	}

	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := opener.OpenSignalStream(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled OpenSignalStream err = %v, want context.Canceled", err)
	}
}

func startFakeHandshake(t *testing.T, opener *SignalOpener, welcomeSignalStream bool) (*yamux.Session, <-chan error) {
	t.Helper()
	clientConn, serverConn := net.Pipe()
	clientSess, err := yamux.Client(clientConn, yamuxcfg.Config())
	if err != nil {
		t.Fatal(err)
	}
	serverSess, err := yamux.Server(serverConn, yamuxcfg.Config())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = clientSess.Close()
		_ = serverSess.Close()
		_ = clientConn.Close()
		_ = serverConn.Close()
	})

	hk := hostKey(t)
	srv := newInnerServer(hk, "")
	srv.agents = newAgentObserver("", hk, io.Discard)
	direct, err := listener.New(listener.Config{
		HostKey:          hk,
		DisablePeerRelay: true,
		DisableExit:      true,
		DisableMDNS:      true,
		Log:              io.Discard,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = direct.Close() })

	cfg := Config{
		Server:       "127.0.0.1:22",
		DataDir:      t.TempDir(),
		Log:          io.Discard,
		SignalOpener: opener,
	}

	hsDone := make(chan error, 1)
	go func() {
		var connected bool
		hsDone <- handshake(clientSess, cfg, srv, direct, &connected, false)
	}()

	// Fake relay: accept control stream, read hello, send welcome.
	ctrlSt, err := serverSess.AcceptStream()
	if err != nil {
		t.Fatalf("server AcceptStream control: %v", err)
	}
	ctrl := proto.NewConn(ctrlSt)
	hello, err := ctrl.Recv()
	if err != nil || hello.Type != proto.TypeHello {
		t.Fatalf("server recv hello: msg=%+v err=%v", hello, err)
	}
	if err := ctrl.Send(proto.Msg{
		Type:         proto.TypeWelcome,
		Version:      proto.Version,
		Room:         "test-room",
		Name:         "test-node",
		SignalStream: welcomeSignalStream,
	}); err != nil {
		t.Fatalf("server send welcome: %v", err)
	}

	return serverSess, hsDone
}

func TestSignalOpenerWelcomeDisabled(t *testing.T) {
	t.Parallel()
	opener := NewSignalOpener()
	serverSess, hsDone := startFakeHandshake(t, opener, false)

	// Give handshake a moment to process welcome and enter accept loop.
	time.Sleep(50 * time.Millisecond)
	if opener.Available() {
		t.Fatal("Available() = true when welcome.SignalStream == false, want false")
	}
	if _, err := opener.OpenSignalStream(context.Background()); !errors.Is(err, ErrSignalStreamUnavailable) {
		t.Fatalf("OpenSignalStream err = %v, want ErrSignalStreamUnavailable", err)
	}

	_ = serverSess.Close()
	select {
	case <-hsDone:
	case <-time.After(3 * time.Second):
		t.Fatal("handshake did not exit after server session close")
	}
}

func TestSignalOpenerWelcomeEnabledRoundTripAndTeardown(t *testing.T) {
	t.Parallel()
	opener := NewSignalOpener()
	serverSess, hsDone := startFakeHandshake(t, opener, true)

	// Wait until handshake registers the live session on opener.
	deadline := time.Now().Add(3 * time.Second)
	for !opener.Available() {
		if time.Now().After(deadline) {
			t.Fatal("SignalOpener did not become available after welcome.SignalStream == true")
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Fake server accepts the client-opened StreamSignal stream, validates the
	// header, and echoes one SignalResp.
	serverErr := make(chan error, 1)
	go func() {
		st, err := serverSess.AcceptStream()
		if err != nil {
			serverErr <- err
			return
		}
		defer st.Close()
		hdr, err := proto.ReadStreamHeader(st)
		if err != nil {
			serverErr <- err
			return
		}
		if hdr.Kind != proto.StreamSignal {
			serverErr <- errors.New("unexpected stream kind: " + hdr.Kind)
			return
		}
		var req proto.SignalReq
		if err := proto.ReadSignalReq(st, &req); err != nil {
			serverErr <- err
			return
		}
		if err := proto.WriteSignalResp(st, proto.SignalResp{
			ID:      req.ID,
			OK:      true,
			Payload: json.RawMessage(`{"name":"gpu","candidates":[]}`),
		}); err != nil {
			serverErr <- err
			return
		}
		serverErr <- nil
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := opener.OpenSignalStream(ctx)
	if err != nil {
		t.Fatalf("OpenSignalStream: %v", err)
	}
	defer st.Close()

	if err := proto.WriteSignalReq(st, proto.SignalReq{ID: 9, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
		t.Fatalf("WriteSignalReq: %v", err)
	}
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(st, &resp); err != nil {
		t.Fatalf("ReadSignalResp: %v", err)
	}
	if !resp.OK || resp.ID != 9 {
		t.Fatalf("resp = %+v, want OK with ID 9", resp)
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server signal stream error: %v", err)
	}

	// Closing the session tears down handshake and clears opener.
	_ = serverSess.Close()
	select {
	case <-hsDone:
	case <-time.After(3 * time.Second):
		t.Fatal("handshake did not exit after server session close")
	}
	if opener.Available() {
		t.Fatal("Available() = true after session teardown, want false")
	}
	if _, err := opener.OpenSignalStream(context.Background()); !errors.Is(err, ErrSignalStreamUnavailable) {
		t.Fatalf("OpenSignalStream after teardown err = %v, want ErrSignalStreamUnavailable", err)
	}
}

// TestSignalOpenerCancelAfterOpenDoesNotCloseStream verifies that canceling
// the open context immediately after OpenSignalStream returns does not race
// with header writing and close the returned stream.
func TestSignalOpenerCancelAfterOpenDoesNotCloseStream(t *testing.T) {
	t.Parallel()
	opener := NewSignalOpener()
	serverSess, _ := startFakeHandshake(t, opener, true)

	deadline := time.Now().Add(3 * time.Second)
	for !opener.Available() {
		if time.Now().After(deadline) {
			t.Fatal("SignalOpener did not become available")
		}
		time.Sleep(10 * time.Millisecond)
	}

	const iters = 50
	serverErr := make(chan error, 1)
	go func() {
		for i := range iters {
			st, err := serverSess.AcceptStream()
			if err != nil {
				serverErr <- err
				return
			}
			hdr, err := proto.ReadStreamHeader(st)
			if err != nil {
				_ = st.Close()
				serverErr <- err
				return
			}
			if hdr.Kind != proto.StreamSignal {
				_ = st.Close()
				serverErr <- errors.New("unexpected stream kind: " + hdr.Kind)
				return
			}
			var req proto.SignalReq
			if err := proto.ReadSignalReq(st, &req); err != nil {
				_ = st.Close()
				serverErr <- err
				return
			}
			if err := proto.WriteSignalResp(st, proto.SignalResp{ID: req.ID, OK: true}); err != nil {
				_ = st.Close()
				serverErr <- err
				return
			}
			_ = st.Close()
			_ = i
		}
		serverErr <- nil
	}()

	for i := range iters {
		openCtx, cancel := context.WithCancel(context.Background())
		st, err := opener.OpenSignalStream(openCtx)
		cancel() // immediately cancel openCtx as a caller with a per-open timeout would
		if err != nil {
			t.Fatalf("iter %d: OpenSignalStream: %v", i, err)
		}
		id := uint64(i + 1)
		if err := proto.WriteSignalReq(st, proto.SignalReq{ID: id, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			_ = st.Close()
			t.Fatalf("iter %d: WriteSignalReq after cancel: %v", i, err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(st, &resp); err != nil {
			_ = st.Close()
			t.Fatalf("iter %d: ReadSignalResp after cancel: %v", i, err)
		}
		_ = st.Close()
		if !resp.OK || resp.ID != id {
			t.Fatalf("iter %d: resp = %+v, want OK with ID %d", i, resp, id)
		}
	}
	if err := <-serverErr; err != nil {
		t.Fatalf("server error: %v", err)
	}
}

// TestSignalOpenerClearOldDoesNotClobberNew verifies that a stale session's
// deferred clear(oldSess) does not clear a newer session installed via set(newSess).
func TestSignalOpenerClearOldDoesNotClobberNew(t *testing.T) {
	t.Parallel()
	newPair := func() (*yamux.Session, *yamux.Session) {
		a, b := net.Pipe()
		cs, err := yamux.Client(a, yamuxcfg.Config())
		if err != nil {
			t.Fatal(err)
		}
		ss, err := yamux.Server(b, yamuxcfg.Config())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_ = cs.Close()
			_ = ss.Close()
			_ = a.Close()
			_ = b.Close()
		})
		return cs, ss
	}

	oldSess, _ := newPair()
	newSess, _ := newPair()

	opener := NewSignalOpener()
	opener.set(oldSess)
	opener.set(newSess)
	opener.clear(oldSess)

	if !opener.Available() {
		t.Fatal("clear(oldSess) clobbered newer session; Available() = false, want true")
	}
	opener.clear(newSess)
	if opener.Available() {
		t.Fatal("clear(newSess) did not clear active session; Available() = true, want false")
	}
}
