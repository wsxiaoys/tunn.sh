package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

func connectEchoNode(t *testing.T, s *Server, nodeKey string) {
	t.Helper()
	echoNode(connectFakeNode(t, s, nodeKey))
}

type wakeFixture struct {
	s           *Server
	addr        string
	room        store.Room
	adminSigner gossh.Signer
	adminKey    string
	nodeKey     string
	nodeName    string
}

func newWakeFixture(t *testing.T, handler http.HandlerFunc) *wakeFixture {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	s := newSSHTestServer(t, Config{
		HostKeyPath:   filepath.Join(dir, "host_ed25519"),
		RoomsDir:      filepath.Join(dir, "rooms"),
		ExecUpstreams: map[string]string{"now": upstream.URL},
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	adminSigner, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	_, nodeKey := mintSigner(t)
	nd, err := s.Mesh.EnrollAtRevNamedRestricted(room.ID, room.Rev, nodeKey, "sb-a1b2", true, "now")
	if err != nil {
		t.Fatal(err)
	}
	return &wakeFixture{
		s:           s,
		addr:        addr,
		room:        room,
		adminSigner: adminSigner,
		adminKey:    adminKey,
		nodeKey:     nodeKey,
		nodeName:    nd.Name,
	}
}

func openDirectTCPIP(cl *gossh.Client, dest string) (gossh.Channel, error) {
	ch, reqs, err := cl.OpenChannel("direct-tcpip", gossh.Marshal(forwardData{
		DestAddr:   dest,
		DestPort:   22,
		OriginAddr: "127.0.0.1",
		OriginPort: 12345,
	}))
	if err != nil {
		return nil, err
	}
	go gossh.DiscardRequests(reqs)
	return ch, nil
}

func TestWakeHappyPathDirectTCPIP(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		calls    int
		gotReq   execRequest
		gotSig   string
		gotTS    string
		gotBody  []byte
		gotPath  string
		gotMeth  string
		wakeHook = make(chan struct{}, 1)
	)
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req execRequest
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		calls++
		gotReq = req
		gotSig = r.Header.Get(execSignatureHdr)
		gotTS = r.Header.Get(execTimestampHdr)
		gotBody = body
		gotPath = r.URL.Path
		gotMeth = r.Method
		mu.Unlock()
		select {
		case wakeHook <- struct{}{}:
		default:
		}
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "waking\n")
	})

	// Simulate the upstream waking the node after receiving the POST.
	go func() {
		<-wakeHook
		connectEchoNode(t, f.s, f.nodeKey)
	}()

	cl := dialSSH(t, f.addr, f.adminSigner)
	ch, err := openDirectTCPIP(cl, f.nodeName+".tunn")
	if err != nil {
		t.Fatalf("openDirectTCPIP: %v", err)
	}
	defer ch.Close()

	// Verify the session carries data end-to-end.
	msg := []byte("hello woke sandbox")
	if _, err := ch.Write(msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(ch, buf); err != nil {
		t.Fatalf("read: %v", err)
	}
	if !bytes.Equal(buf, msg) {
		t.Fatalf("echo = %q, want %q", buf, msg)
	}

	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("upstream POST count = %d, want 1", calls)
	}
	if gotMeth != http.MethodPost || gotPath != execPath {
		t.Fatalf("upstream request = %s %s, want POST %s", gotMeth, gotPath, execPath)
	}
	pub := sshHostEd25519PublicKey(t, f.s)
	verifyExecEd25519Signature(t, pub, gotMeth, gotPath, gotTS, gotBody, gotSig)
	if gotReq.User != "now" || gotReq.RoomID != f.room.ID {
		t.Fatalf("execRequest = %+v, want user=now room_id=%s", gotReq, f.room.ID)
	}
	if !strings.HasPrefix(gotReq.Ticket, ticketPrefix) {
		t.Fatalf("execRequest.Ticket = %q, want %q prefix", gotReq.Ticket, ticketPrefix)
	}
	if len(gotReq.Args) != 2 || gotReq.Args[0] != "touch" || gotReq.Args[1] != f.nodeName {
		t.Fatalf("execRequest.Args = %v, want [touch %s]", gotReq.Args, f.nodeName)
	}
}

func TestWakeSingleflightConcurrentDialers(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	gate := make(chan struct{})
	firstHit := make(chan struct{}, 1)

	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		select {
		case firstHit <- struct{}{}:
		default:
		}
		<-gate
		w.WriteHeader(http.StatusOK)
	})

	const N = 5
	errs := make(chan error, N)
	var wg sync.WaitGroup
	for range N {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cl := dialSSH(t, f.addr, f.adminSigner)
			ch, err := openDirectTCPIP(cl, f.nodeName)
			if err != nil {
				errs <- err
				return
			}
			_ = ch.Close()
			errs <- nil
		}()
	}

	// Wait until the first request hits upstream, give the others a moment to
	// pile onto the singleflight, then release and attach the node.
	<-firstHit
	time.Sleep(50 * time.Millisecond)
	close(gate)
	connectEchoNode(t, f.s, f.nodeKey)

	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent dial failed: %v", err)
		}
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream POST count for %d concurrent dialers = %d, want 1", N, got)
	}
}

func TestWake501FallbackMatchesPlainOffline(t *testing.T) {
	t.Parallel()

	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotImplemented)
		_, _ = io.WriteString(w, "touch not supported\n")
	})

	// Add a second offline node with NO upstream to compare exact error messages.
	_, plainKey := mintSigner(t)
	if _, err := f.s.Mesh.AddNode(f.room.ID, plainKey, "plain-off"); err != nil {
		t.Fatal(err)
	}

	cl := dialSSH(t, f.addr, f.adminSigner)
	_, errPlain := openDirectTCPIP(cl, "plain-off")
	_, err501 := openDirectTCPIP(cl, f.nodeName)
	if errPlain == nil || err501 == nil {
		t.Fatalf("expected offline errors: plain=%v, 501=%v", errPlain, err501)
	}
	var ocPlain, oc501 *gossh.OpenChannelError
	if !errors.As(errPlain, &ocPlain) || !errors.As(err501, &oc501) {
		t.Fatalf("expected OpenChannelError: plain=%v, 501=%v", errPlain, err501)
	}
	wantMsg := strings.ReplaceAll(ocPlain.Message, "plain-off", f.nodeName)
	if ocPlain.Reason != oc501.Reason || oc501.Message != wantMsg {
		t.Fatalf("501 reject = (%v, %q), want same as plain offline (%v, %q)",
			oc501.Reason, oc501.Message, ocPlain.Reason, wantMsg)
	}
	// Also verify signal resolve maps 501 back to ErrCodeOffline.
	resp := f.s.handleSignal(t.Context(), f.adminKey, "127.0.0.1", proto.SignalReq{
		ID: 1, Op: proto.SignalOpResolve, Target: f.nodeName,
	})
	if resp.OK || resp.Code != "offline" {
		t.Fatalf("signal resolve on 501 = %+v, want OK=false Code=offline", resp)
	}
}

func TestWake410PrunesNodeAndForwardsBody(t *testing.T) {
	t.Parallel()

	const wantBody = "now: sandbox sb-a1b2 was deleted"
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
		_, _ = io.WriteString(w, wantBody+"\n\n")
	})

	cl := dialSSH(t, f.addr, f.adminSigner)
	_, err := openDirectTCPIP(cl, f.nodeName)
	if err == nil {
		t.Fatal("expected error on 410 Gone")
	}
	var oc *gossh.OpenChannelError
	if !errors.As(err, &oc) {
		t.Fatalf("expected OpenChannelError, got %v", err)
	}
	if oc.Message != wantBody {
		t.Fatalf("410 reject message = %q, want %q", oc.Message, wantBody)
	}

	// Read back room from store to confirm the node was pruned immediately.
	room, ok, err := f.s.Mesh.Store.Room(f.room.ID)
	if err != nil || !ok {
		t.Fatalf("Room lookup = (ok=%v, err=%v)", ok, err)
	}
	if _, stillThere := room.Node(f.nodeName); stillThere {
		t.Fatalf("node %q still present in room after 410 Gone", f.nodeName)
	}
}

func TestWakeNon200ReturnsBoundedBodyImmediately(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{
			name:   "429",
			status: http.StatusTooManyRequests,
			body:   "now: monthly free beta budget reached\n",
			want:   "now: monthly free beta budget reached",
		},
		{
			name:   "503",
			status: http.StatusServiceUnavailable,
			body:   "now: upstream overloaded   \r\n",
			want:   "now: upstream overloaded",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			// Large wakeTimeout proves we do NOT wait for attach on non-200.
			f.s.wakeTimeout = 30 * time.Second

			start := time.Now()
			cl := dialSSH(t, f.addr, f.adminSigner)
			_, err := openDirectTCPIP(cl, f.nodeName)
			if elapsed := time.Since(start); elapsed > 5*time.Second {
				t.Fatalf("non-200 took %v, should fail immediately without waiting", elapsed)
			}
			var oc *gossh.OpenChannelError
			if !errors.As(err, &oc) {
				t.Fatalf("expected OpenChannelError, got %v", err)
			}
			if oc.Message != tc.want {
				t.Fatalf("reject message = %q, want %q", oc.Message, tc.want)
			}
			// Node must NOT be pruned on 429/503.
			room, ok, err := f.s.Mesh.Store.Room(f.room.ID)
			if err != nil || !ok {
				t.Fatalf("Room lookup = (ok=%v, err=%v)", ok, err)
			}
			if _, exists := room.Node(f.nodeName); !exists {
				t.Fatalf("node %q was unexpectedly pruned on %d", f.nodeName, tc.status)
			}
		})
	}
}

func TestWakeTimeoutMessage(t *testing.T) {
	t.Parallel()

	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	f.s.wakeTimeout = 80 * time.Millisecond

	cl := dialSSH(t, f.addr, f.adminSigner)
	_, err := openDirectTCPIP(cl, f.nodeName)
	var oc *gossh.OpenChannelError
	if !errors.As(err, &oc) {
		t.Fatalf("expected OpenChannelError, got %v", err)
	}
	want := "tunn.sh: " + f.nodeName + " did not wake in time"
	if oc.Message != want {
		t.Fatalf("timeout message = %q, want %q", oc.Message, want)
	}
}

func TestWakeBodyBound4KiB(t *testing.T) {
	t.Parallel()

	bigBody := strings.Repeat("x", 100*1024)
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = io.WriteString(w, bigBody)
	})

	cl := dialSSH(t, f.addr, f.adminSigner)
	_, err := openDirectTCPIP(cl, f.nodeName)
	var oc *gossh.OpenChannelError
	if !errors.As(err, &oc) {
		t.Fatalf("expected OpenChannelError, got %v", err)
	}
	if len(oc.Message) > wakeMaxErrorBody {
		t.Fatalf("forwarded body len = %d, want <= %d", len(oc.Message), wakeMaxErrorBody)
	}
	if len(oc.Message) != wakeMaxErrorBody {
		t.Fatalf("forwarded body len = %d, want %d", len(oc.Message), wakeMaxErrorBody)
	}
}

func TestWakeDiagDoesNotPost(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	cl := dialSSH(t, f.addr, f.adminSigner)
	_, stderr, code := runSSH(t, cl, "diag "+f.nodeName)
	if code == 0 || !strings.Contains(stderr, mesh.ErrOffline.Error()) {
		t.Fatalf("diag offline = (code=%d, stderr=%q), want non-zero with ErrOffline", code, stderr)
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("diag triggered %d wake POSTs, want 0", got)
	}
}

func TestWakeAuthChecksRunFirst(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	// 1. Stranger key is denied without waking.
	stranger, _ := mintSigner(t)
	strangerCl := dialSSH(t, f.addr, stranger)
	if _, err := openDirectTCPIP(strangerCl, f.nodeName); err == nil {
		t.Fatal("stranger direct-tcpip succeeded unexpectedly")
	}

	// 2. Restricted node is denied without waking.
	restrictedSigner, restrictedKey := mintSigner(t)
	if _, err := f.s.Mesh.EnrollAtRevRestricted(f.room.ID, 0, restrictedKey, true); err != nil {
		t.Fatal(err)
	}
	restrictedCl := dialSSH(t, f.addr, restrictedSigner)
	if _, err := openDirectTCPIP(restrictedCl, f.nodeName); err == nil {
		t.Fatal("restricted node direct-tcpip succeeded unexpectedly")
	}

	// 3. Unknown node fails without waking.
	adminCl := dialSSH(t, f.addr, f.adminSigner)
	if _, err := openDirectTCPIP(adminCl, "no-such-node"); err == nil {
		t.Fatal("unknown node direct-tcpip succeeded unexpectedly")
	}

	if got := calls.Load(); got != 0 {
		t.Fatalf("unauthorized/unknown dials triggered %d wake POSTs, want 0", got)
	}
}

func TestWakeResolvePunchRelayAndCancel(t *testing.T) {
	t.Parallel()

	t.Run("resolve_and_signal_wake", func(t *testing.T) {
		t.Parallel()
		wakeHook := make(chan struct{}, 1)
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case wakeHook <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		})
		go func() {
			<-wakeHook
			connectEchoNode(t, f.s, f.nodeKey)
		}()

		resp := f.s.handleSignal(t.Context(), f.adminKey, "127.0.0.1", proto.SignalReq{
			ID: 1, Op: proto.SignalOpResolve, Target: f.nodeName,
		})
		if !resp.OK {
			t.Fatalf("signal resolve after wake failed: %+v", resp)
		}
	})

	t.Run("caller_cancel_releases_cleanly", func(t *testing.T) {
		t.Parallel()
		hit := make(chan struct{}, 1)
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case hit <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		})
		f.s.wakeTimeout = 5 * time.Second

		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() {
			_, err := f.s.wakeOffline(ctx, f.adminKey, f.nodeName)
			done <- err
		}()
		<-hit
		cancel()
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("wakeOffline after cancel = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("wakeOffline did not release promptly on caller cancel")
		}
	})
}
