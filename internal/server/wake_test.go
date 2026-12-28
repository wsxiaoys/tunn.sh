package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

func connectEchoNode(t *testing.T, s *Server, nodeKey string) {
	t.Helper()
	echoNode(connectFakeNode(t, s, nodeKey))
}

// connectNodeErr opens an in-memory node tunnel without calling any testing.T
// methods, so it is safe to invoke synchronously from an httptest handler.
func connectNodeErr(s *Server, key string, hello proto.Msg) (*yamux.Session, error) {
	hello.Type = proto.TypeHello
	a, b := net.Pipe()
	go func() { _ = s.Mesh.Serve(a, key, "") }()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(b, cfg)
	if err != nil {
		_ = b.Close()
		return nil, fmt.Errorf("yamux.Client: %w", err)
	}
	st, err := sess.OpenStream()
	if err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("OpenStream: %w", err)
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(hello); err != nil {
		_ = sess.Close()
		return nil, fmt.Errorf("send hello: %w", err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type != proto.TypeWelcome {
		_ = sess.Close()
		return nil, fmt.Errorf("welcome = (%+v, %v)", w, err)
	}
	return sess, nil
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
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"now": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	adminSigner, adminKey := mintSigner(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	_, nodeKey := mintSigner(t)
	nd, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
		ExpectedRev:   room.Rev,
		Name:          "sb-a1b2",
		Restricted:    true,
		Upstream:      "now",
		SuffixOnClash: true,
	})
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
		mu        sync.Mutex
		calls     int
		gotReq    execRequest
		gotSig    string
		gotTS     string
		gotBody   []byte
		gotPath   string
		gotMeth   string
		attachErr error
		attached  []*yamux.Session
		f         *wakeFixture
	)
	t.Cleanup(func() {
		mu.Lock()
		defer mu.Unlock()
		for _, sess := range attached {
			_ = sess.Close()
		}
	})
	f = newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req execRequest
		_ = json.Unmarshal(body, &req)
		sess, err := connectNodeErr(f.s, f.nodeKey, proto.Msg{
			Platform: "linux/amd64",
			HostKey:  fakeNodeHostKey,
			Streams:  []string{proto.StreamSSH},
		})
		if err == nil {
			echoNode(sess)
		}
		mu.Lock()
		calls++
		gotReq = req
		gotSig = r.Header.Get(execSignatureHdr)
		gotTS = r.Header.Get(execTimestampHdr)
		gotBody = body
		gotPath = r.URL.Path
		gotMeth = r.Method
		if err != nil {
			attachErr = err
		} else {
			attached = append(attached, sess)
		}
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "waking\n")
	})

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
	if attachErr != nil {
		t.Fatalf("attach node: %v", attachErr)
	}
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
			cl, err := gossh.Dial("tcp", f.addr, sshClientConfigForUser("tunn", f.adminSigner))
			if err != nil {
				errs <- err
				return
			}
			defer cl.Close()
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
	resp := f.s.handleSignalOne(t.Context(), f.adminKey, "127.0.0.1", proto.SignalReq{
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
	if _, err := f.s.Mesh.EnrollNode(f.room.ID, restrictedKey, store.EnrollNodeOptions{Restricted: true}); err != nil {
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
		var (
			mu        sync.Mutex
			attachErr error
			attached  []*yamux.Session
			f         *wakeFixture
		)
		t.Cleanup(func() {
			mu.Lock()
			defer mu.Unlock()
			for _, sess := range attached {
				_ = sess.Close()
			}
		})
		f = newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			sess, err := connectNodeErr(f.s, f.nodeKey, proto.Msg{
				Platform: "linux/amd64",
				HostKey:  fakeNodeHostKey,
				Streams:  []string{proto.StreamSSH},
			})
			if err == nil {
				echoNode(sess)
			}
			mu.Lock()
			if err != nil {
				attachErr = err
			} else {
				attached = append(attached, sess)
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		})

		resp := f.s.handleSignalOne(t.Context(), f.adminKey, "127.0.0.1", proto.SignalReq{
			ID: 1, Op: proto.SignalOpResolve, Target: f.nodeName,
		})
		mu.Lock()
		err := attachErr
		mu.Unlock()
		if err != nil {
			t.Fatalf("attach node: %v", err)
		}
		if !resp.OK {
			t.Fatalf("signal resolve after wake failed: %+v", resp)
		}
	})

	t.Run("punch_wake", func(t *testing.T) {
		t.Parallel()
		wantResp := link.PunchResp{
			OK:         true,
			HostKey:    fakeNodeHostKey,
			Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}},
		}
		var (
			calls     atomic.Int32
			mu        sync.Mutex
			attachErr error
			attached  []*yamux.Session
			f         *wakeFixture
		)
		t.Cleanup(func() {
			mu.Lock()
			defer mu.Unlock()
			for _, sess := range attached {
				_ = sess.Close()
			}
		})
		f = newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			sess, err := connectNodeErr(f.s, f.nodeKey, proto.Msg{
				Platform: "linux/amd64",
				HostKey:  fakeNodeHostKey,
				Streams:  []string{proto.StreamSSH, proto.StreamPunch},
			})
			if err == nil {
				servePunchNode(sess, wantResp, nil)
			}
			mu.Lock()
			if err != nil {
				attachErr = err
			} else {
				attached = append(attached, sess)
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		})

		reqPayload, err := json.Marshal(link.PunchReq{
			Token:      "tok",
			Version:    1,
			Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}},
		})
		if err != nil {
			t.Fatal(err)
		}
		line, err := f.s.punchExchange(t.Context(), f.adminKey, f.nodeName, append(reqPayload, '\n'))
		mu.Lock()
		aErr := attachErr
		mu.Unlock()
		if aErr != nil {
			t.Fatalf("attach node: %v", aErr)
		}
		if err != nil {
			t.Fatalf("punchExchange after wake: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("wake POST count = %d, want 1", got)
		}
		var gotResp link.PunchResp
		if err := json.Unmarshal(line, &gotResp); err != nil {
			t.Fatalf("unmarshal PunchResp %q: %v", line, err)
		}
		if !gotResp.OK || gotResp.HostKey != wantResp.HostKey || len(gotResp.Candidates) != 1 || gotResp.Candidates[0].Port != 40000 {
			t.Fatalf("PunchResp = %+v, want %+v", gotResp, wantResp)
		}
	})

	t.Run("relay_wake", func(t *testing.T) {
		t.Parallel()
		var (
			calls     atomic.Int32
			mu        sync.Mutex
			attachErr error
			attached  []*yamux.Session
			f         *wakeFixture
		)
		t.Cleanup(func() {
			mu.Lock()
			defer mu.Unlock()
			for _, sess := range attached {
				_ = sess.Close()
			}
		})
		f = newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			sess, err := connectNodeErr(f.s, f.nodeKey, proto.Msg{
				Platform: "linux/amd64",
				HostKey:  fakeNodeHostKey,
				Streams:  []string{proto.StreamSSH},
			})
			if err == nil {
				echoNode(sess)
			}
			mu.Lock()
			if err != nil {
				attachErr = err
			} else {
				attached = append(attached, sess)
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		})

		target, err := f.s.relayTarget(t.Context(), f.adminKey, f.nodeName)
		mu.Lock()
		aErr := attachErr
		mu.Unlock()
		if aErr != nil {
			t.Fatalf("attach node: %v", aErr)
		}
		if err != nil {
			t.Fatalf("relayTarget after wake: %v", err)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("wake POST count = %d, want 1", got)
		}
		if target == nil || target.NodeKey() != f.nodeKey {
			t.Fatalf("relayTarget = %v, want non-nil target with nodeKey %q", target, f.nodeKey)
		}
	})

	t.Run("punch_and_relay_429_body", func(t *testing.T) {
		t.Parallel()
		const wantBody = "now: monthly free beta budget reached"
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, wantBody+"\n")
		})

		punchPayload, err := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := f.s.punchExchange(t.Context(), f.adminKey, f.nodeName, append(append([]byte(nil), punchPayload...), '\n')); err == nil || err.Error() != wantBody {
			t.Fatalf("punchExchange 429 err = %v, want %q", err, wantBody)
		}
		punchResp := f.s.handleSignalOne(t.Context(), f.adminKey, "127.0.0.1", proto.SignalReq{
			ID: 1, Op: proto.SignalOpPunch, Target: f.nodeName, Payload: punchPayload,
		})
		if punchResp.OK || punchResp.Error != wantBody {
			t.Fatalf("signal punch 429 = %+v, want OK=false Error=%q", punchResp, wantBody)
		}

		if _, err := f.s.relayTarget(t.Context(), f.adminKey, f.nodeName); err == nil || err.Error() != wantBody {
			t.Fatalf("relayTarget 429 err = %v, want %q", err, wantBody)
		}
		relayPayload, err := json.Marshal(link.RelayReq{})
		if err != nil {
			t.Fatal(err)
		}
		relayResp := f.s.handleSignalOne(t.Context(), f.adminKey, "127.0.0.1", proto.SignalReq{
			ID: 2, Op: proto.SignalOpRelay, Target: f.nodeName, Payload: relayPayload,
		})
		if relayResp.OK || relayResp.Error != wantBody {
			t.Fatalf("signal relay 429 = %+v, want OK=false Error=%q", relayResp, wantBody)
		}
	})

	t.Run("signal_ssh_door_429_body", func(t *testing.T) {
		t.Parallel()
		const wantBody = "now: monthly free beta budget reached"
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, wantBody+"\n")
		})
		cl := dialSSH(t, f.addr, f.adminSigner)

		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("new signal session: %v", err)
		}
		defer sess.Close()
		punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
		relayPayload, _ := json.Marshal(link.RelayReq{})
		var inBuf, outBuf, errBuf bytes.Buffer
		for _, req := range []proto.SignalReq{
			{ID: 1, Op: proto.SignalOpResolve, Target: f.nodeName},
			{ID: 2, Op: proto.SignalOpPunch, Target: f.nodeName, Payload: punchPayload},
			{ID: 3, Op: proto.SignalOpRelay, Target: f.nodeName, Payload: relayPayload},
		} {
			if err := proto.WriteSignalReq(&inBuf, req); err != nil {
				t.Fatal(err)
			}
		}
		sess.Stdin = &inBuf
		sess.Stdout, sess.Stderr = &outBuf, &errBuf
		if err := sess.Run("signal"); err != nil {
			t.Fatalf("ssh signal: %v (stderr=%q)", err, errBuf.String())
		}

		byID := map[uint64]proto.SignalResp{}
		r := bytes.NewReader(outBuf.Bytes())
		for {
			var resp proto.SignalResp
			if err := proto.ReadSignalResp(r, &resp); err != nil {
				break
			}
			byID[resp.ID] = resp
		}
		if len(byID) != 3 {
			t.Fatalf("got %d signal responses, want 3: %+v", len(byID), byID)
		}
		for _, id := range []uint64{1, 2, 3} {
			resp := byID[id]
			if resp.OK || resp.Error != wantBody {
				t.Fatalf("signal req %d 429 = %+v, want OK=false Error=%q", id, resp, wantBody)
			}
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

func TestWakeAbortsOnServerClose(t *testing.T) {
	t.Parallel()

	t.Run("during_http_post", func(t *testing.T) {
		t.Parallel()
		hit := make(chan struct{}, 1)
		release := make(chan struct{})
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			select {
			case hit <- struct{}{}:
			default:
			}
			select {
			case <-r.Context().Done():
			case <-release:
			}
		})
		t.Cleanup(func() { close(release) })

		done := make(chan error, 1)
		go func() {
			done <- f.s.runWake(f.room.ID, f.room.Rev, f.nodeKey, f.nodeName, "now", f.nodeName, f.s.execUpstreams["now"].URL, "", false)
		}()

		<-hit
		if err := f.s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("runWake after Close during HTTP POST = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runWake did not abort promptly on Server.Close during HTTP POST")
		}
	})

	t.Run("during_attach_wait", func(t *testing.T) {
		t.Parallel()
		hit := make(chan struct{}, 1)
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusOK)
			select {
			case hit <- struct{}{}:
			default:
			}
		})
		f.s.wakeTimeout = 30 * time.Second

		done := make(chan error, 1)
		go func() {
			done <- f.s.runWake(f.room.ID, f.room.Rev, f.nodeKey, f.nodeName, "now", f.nodeName, f.s.execUpstreams["now"].URL, "", false)
		}()

		<-hit
		if err := f.s.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		select {
		case err := <-done:
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("runWake after Close during attach wait = %v, want context.Canceled", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("runWake did not abort promptly on Server.Close during attach wait")
		}
	})
}

func TestWakeCapGating(t *testing.T) {
	t.Parallel()

	t.Run("no_touch_cap_skips_wake_post", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(upstream.Close)

		dir := t.TempDir()
		s := newSSHTestServer(t, Config{
			HostKeyPath: filepath.Join(dir, "host_ed25519"),
			RoomsDir:    filepath.Join(dir, "rooms"),
			ExecUpstreams: map[string]ExecUpstreamSpec{
				"now": {URL: upstream.URL, Ticket: false, Caps: []string{ExecCapAmp}},
			},
		})
		_, adminKey := mintSigner(t)
		room, err := s.Mesh.Store.CreateRoom(adminKey)
		if err != nil {
			t.Fatal(err)
		}
		_, nodeKey := mintSigner(t)
		nd, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
			ExpectedRev: room.Rev,
			Name:        "sb-notouch",
			Upstream:    "now",
		})
		if err != nil {
			t.Fatal(err)
		}

		sentinel := errors.New("offline sentinel")
		err = s.wakeIfOffline(t.Context(), adminKey, nd.Name, sentinel, "", false)
		if !errors.Is(err, sentinel) {
			t.Fatalf("wakeIfOffline without touch cap = %v, want sentinel %v", err, sentinel)
		}
		if got := hits.Load(); got != 0 {
			t.Fatalf("upstream POST hits = %d, want 0", got)
		}
		if s.nodeWakeable(nd) {
			t.Errorf("nodeWakeable = true, want false when touch cap is absent")
		}
	})

	t.Run("with_touch_cap_posts_touch", func(t *testing.T) {
		t.Parallel()
		var hits atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		t.Cleanup(upstream.Close)

		dir := t.TempDir()
		s := newSSHTestServer(t, Config{
			HostKeyPath: filepath.Join(dir, "host_ed25519"),
			RoomsDir:    filepath.Join(dir, "rooms"),
			ExecUpstreams: map[string]ExecUpstreamSpec{
				"now": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
			},
		})
		s.wakeTimeout = 100 * time.Millisecond
		_, adminKey := mintSigner(t)
		room, err := s.Mesh.Store.CreateRoom(adminKey)
		if err != nil {
			t.Fatal(err)
		}
		_, nodeKey := mintSigner(t)
		nd, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
			ExpectedRev: room.Rev,
			Name:        "sb-touch",
			Upstream:    "now",
		})
		if err != nil {
			t.Fatal(err)
		}

		if !s.nodeWakeable(nd) {
			t.Errorf("nodeWakeable = false, want true when touch cap is present")
		}
		sentinel := errors.New("offline sentinel")
		err = s.wakeIfOffline(t.Context(), adminKey, nd.Name, sentinel, "", false)
		if err == nil || errors.Is(err, sentinel) || !strings.Contains(err.Error(), "did not wake in time") {
			t.Fatalf("wakeIfOffline with touch cap = %v, want wake timeout error", err)
		}
		if got := hits.Load(); got != 1 {
			t.Fatalf("upstream POST hits = %d, want 1", got)
		}
	})
}

func TestWakeRenamedNode(t *testing.T) {
	t.Parallel()

	t.Run("ok_sends_original_upstream_handle", func(t *testing.T) {
		t.Parallel()
		var gotArgs []string
		var mu sync.Mutex
		var f *wakeFixture
		f = newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			var req execRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			gotArgs = append([]string(nil), req.Args...)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			go func() {
				sess, err := connectNodeErr(f.s, f.nodeKey, proto.Msg{
					Platform: "linux/amd64",
					HostKey:  fakeNodeHostKey,
					Streams:  []string{proto.StreamSSH},
				})
				if err == nil {
					t.Cleanup(func() { _ = sess.Close() })
				}
			}()
		})

		renamed, err := f.s.Mesh.UpdateNode(f.room.ID, f.nodeName, "my-box")
		if err != nil {
			t.Fatalf("UpdateNode: %v", err)
		}
		if renamed.Upstream != "now/sb-a1b2" {
			t.Fatalf("renamed.Upstream = %q, want %q", renamed.Upstream, "now/sb-a1b2")
		}
		if !f.s.nodeWakeable(renamed) {
			t.Fatalf("nodeWakeable(renamed) = false, want true")
		}

		sentinel := errors.New("offline")
		if err := f.s.wakeIfOffline(t.Context(), f.adminKey, "my-box", sentinel, "", false); err != nil {
			t.Fatalf("wakeIfOffline(my-box) = %v, want nil", err)
		}
		mu.Lock()
		args := gotArgs
		mu.Unlock()
		if len(args) != 2 || args[0] != "touch" || args[1] != "sb-a1b2" {
			t.Fatalf("touch args = %v, want [touch sb-a1b2]", args)
		}
	})

	t.Run("gone_prunes_renamed_node", func(t *testing.T) {
		t.Parallel()
		var gotArgs []string
		var mu sync.Mutex
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			var req execRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			gotArgs = append([]string(nil), req.Args...)
			mu.Unlock()
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, "sandbox deleted")
		})

		if _, err := f.s.Mesh.UpdateNode(f.room.ID, f.nodeName, "my-box"); err != nil {
			t.Fatalf("UpdateNode: %v", err)
		}

		sentinel := errors.New("offline")
		err := f.s.wakeIfOffline(t.Context(), f.adminKey, "my-box", sentinel, "", false)
		if err == nil || !strings.Contains(err.Error(), "sandbox deleted") {
			t.Fatalf("wakeIfOffline(my-box) = %v, want 'sandbox deleted'", err)
		}
		mu.Lock()
		args := gotArgs
		mu.Unlock()
		if len(args) != 2 || args[0] != "touch" || args[1] != "sb-a1b2" {
			t.Fatalf("touch args = %v, want [touch sb-a1b2]", args)
		}

		room, ok, err := f.s.Mesh.Store.Room(f.room.ID)
		if err != nil || !ok {
			t.Fatalf("Room = (%v, %v)", ok, err)
		}
		if _, exists := room.Node("my-box"); exists {
			t.Fatalf("renamed node my-box still present after 410 Gone")
		}
	})
}

func TestWakeLegacyUpstreamFormat(t *testing.T) {
	t.Parallel()
	var gotArgs []string
	var mu sync.Mutex
	var s *Server
	_, adminKey := mintSigner(t)
	_, nodeKey := mintSigner(t)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req execRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		gotArgs = append([]string(nil), req.Args...)
		mu.Unlock()
		w.WriteHeader(http.StatusOK)
		go func() {
			sess, err := connectNodeErr(s, nodeKey, proto.Msg{
				Platform: "linux/amd64",
				HostKey:  fakeNodeHostKey,
				Streams:  []string{proto.StreamSSH},
			})
			if err == nil {
				t.Cleanup(func() { _ = sess.Close() })
			}
		}()
	}))
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	roomsDir := filepath.Join(dir, "rooms")
	// Pre-populate a persisted room with a legacy node whose Upstream has no "/".
	legacyRoom := store.Room{
		ID:      "calm-otter-legacy",
		Rev:     2,
		Created: time.Now().UTC(),
		Devices: []store.Device{{Name: "dev", Key: adminKey, Added: time.Now().UTC()}},
		Nodes:   []store.Node{{Name: "sb-legacy", Key: nodeKey, Restricted: true, Upstream: "now", Added: time.Now().UTC()}},
	}
	raw, err := json.Marshal(legacyRoom)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(roomsDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(roomsDir, store.RoomFile(legacyRoom.ID)), raw, 0o600); err != nil {
		t.Fatal(err)
	}

	s = newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    roomsDir,
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"now": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		},
	})

	sentinel := errors.New("offline")
	if err := s.wakeIfOffline(t.Context(), adminKey, "sb-legacy", sentinel, "", false); err != nil {
		t.Fatalf("wakeIfOffline(sb-legacy) = %v, want nil", err)
	}
	mu.Lock()
	args := gotArgs
	mu.Unlock()
	if len(args) != 2 || args[0] != "touch" || args[1] != "sb-legacy" {
		t.Fatalf("touch args = %v, want [touch sb-legacy]", args)
	}
}

// Proves waitForNodeAttach wakes only when its target nodeKey attaches, not
// when unrelated nodes attach or emit agent updates.
func TestWaitForNodeAttachWakesOnlyForTargetNode(t *testing.T) {
	t.Parallel()
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	_, otherNodeKey := mintSigner(t)
	if _, err := f.s.Mesh.AddNode(f.room.ID, otherNodeKey, "other-node"); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- f.s.waitForNodeAttach(ctx, f.room.ID, f.nodeKey, f.nodeName, "", false)
	}()

	// Attach unrelated node and wait briefly: waitForNodeAttach must stay parked.
	otherSess, err := connectNodeErr(f.s, otherNodeKey, proto.Msg{
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  []string{proto.StreamSSH},
	})
	if err != nil {
		t.Fatalf("connect other node: %v", err)
	}
	t.Cleanup(func() { _ = otherSess.Close() })

	select {
	case err := <-done:
		t.Fatalf("waitForNodeAttach returned early on unrelated node attach: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	// Now attach the target node: waitForNodeAttach must return promptly.
	targetSess, err := connectNodeErr(f.s, f.nodeKey, proto.Msg{
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  []string{proto.StreamSSH},
	})
	if err != nil {
		t.Fatalf("connect target node: %v", err)
	}
	t.Cleanup(func() { _ = targetSess.Close() })

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("waitForNodeAttach = %v, want nil", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waitForNodeAttach did not wake when target node attached")
	}
}

func TestClientSignalTimeoutsOutlastServerWakeTimeout(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name    string
		timeout time.Duration
	}{
		{"link.PunchTimeout", link.PunchTimeout},
		{"link.RelaySignalTimeout", link.RelaySignalTimeout},
		{"diag.ResolveTimeout", diag.ResolveTimeout},
	}
	for _, tc := range cases {
		if tc.timeout <= defaultWakeTimeout {
			t.Errorf("%s=%v <= defaultWakeTimeout=%v: client signal budget aborts a cold wake", tc.name, tc.timeout, defaultWakeTimeout)
		}
	}
}
