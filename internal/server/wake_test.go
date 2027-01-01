package server

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/alicebob/miniredis/v2"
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
	return connectNodeWithHandlerErr(s, key, hello, nil)
}

// connectNodeWithHandlerErr is like connectNodeErr, but invokes onSess right
// after yamux.Client is created (before sending TypeHello) so server-opened
// streams are accepted immediately once Mesh.Serve publishes the node lease,
// without waiting for lookupAuthoritative + TypeWelcome + goroutine startup.
func connectNodeWithHandlerErr(s *Server, key string, hello proto.Msg, onSess func(*yamux.Session)) (*yamux.Session, error) {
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
	if onSess != nil {
		onSess(sess)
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

func openDirectTCPIP(cl *gossh.Client, dest string) (gossh.Channel, error) {
	ch, reqs, err := cl.OpenChannel("direct-tcpip", gossh.Marshal(forwardData{
		DestAddr: dest, DestPort: 22, OriginAddr: "127.0.0.1", OriginPort: 12345,
	}))
	if err != nil {
		return nil, err
	}
	go gossh.DiscardRequests(reqs)
	return ch, nil
}

func requireOpenChannelErr(t *testing.T, err error) *gossh.OpenChannelError {
	t.Helper()
	var oc *gossh.OpenChannelError
	if !errors.As(err, &oc) {
		t.Fatalf("expected *gossh.OpenChannelError, got %v", err)
	}
	return oc
}

type wakeCapture struct {
	mu        sync.Mutex
	calls     int
	req       execRequest
	sig       string
	ts        string
	body      []byte
	path      string
	method    string
	attachErr error
	attached  []*yamux.Session
}

func newWakeAttachHandler(t *testing.T, targetSrv func() *Server, nodeKey func() string, streams []string, onSess func(*yamux.Session)) (*wakeCapture, http.HandlerFunc) {
	t.Helper()
	cap := &wakeCapture{}
	t.Cleanup(func() {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		for _, sess := range cap.attached {
			_ = sess.Close()
		}
	})
	return cap, func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req execRequest
		_ = json.Unmarshal(body, &req)
		sess, err := connectNodeWithHandlerErr(targetSrv(), nodeKey(), proto.Msg{
			Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: streams,
		}, onSess)
		cap.mu.Lock()
		cap.calls++
		cap.req = req
		cap.sig = r.Header.Get(execSignatureHdr)
		cap.ts = r.Header.Get(execTimestampHdr)
		cap.body = body
		cap.path = r.URL.Path
		cap.method = r.Method
		if err != nil {
			cap.attachErr = err
		} else {
			cap.attached = append(cap.attached, sess)
		}
		cap.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "waking\n")
	}
}

func assertMatchesPlainOffline(t *testing.T, cl *gossh.Client, targetName, plainName string) {
	t.Helper()
	_, errPlain := openDirectTCPIP(cl, plainName)
	_, errTarget := openDirectTCPIP(cl, targetName)
	ocPlain := requireOpenChannelErr(t, errPlain)
	ocTarget := requireOpenChannelErr(t, errTarget)
	wantMsg := strings.ReplaceAll(ocPlain.Message, plainName, targetName)
	if ocPlain.Reason != ocTarget.Reason || ocTarget.Message != wantMsg {
		t.Fatalf("501 reject = (%v, %q), want same as plain offline (%v, %q)",
			ocTarget.Reason, ocTarget.Message, ocPlain.Reason, wantMsg)
	}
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

type wakeRoundTripFunc func(*http.Request) (*http.Response, error)

func (f wakeRoundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// newInMemoryWakeServer builds a socket-free Server backed by an in-memory
// store, mesh, and custom RoundTripper so wake timing checks can run
// deterministically inside testing/synctest without real TCP/SSH I/O.
func newInMemoryWakeServer(t *testing.T, rt wakeRoundTripFunc) (*Server, string, string, string) {
	t.Helper()
	s, roomID, _, adminKey := newLocalMeshServer(t)
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse("http://wake.invalid")
	if err != nil {
		t.Fatal(err)
	}
	s.execSigner = priv
	s.execClient = &http.Client{Transport: rt}
	s.execUpstreams = map[string]*ExecUpstream{
		"now": {URL: u, Caps: map[string]bool{ExecCapOIDC: true, ExecCapTouch: true}},
	}
	room, ok, err := s.Mesh.Store.Room(roomID)
	if err != nil || !ok {
		t.Fatalf("Room = (%v, %v)", ok, err)
	}
	_, nodeKey := mintSigner(t)
	nd, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
		ExpectedRev: room.Rev, Name: "sb-a1b2", Restricted: true, Upstream: "now", SuffixOnClash: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return s, room.ID, adminKey, nd.Name
}

func newWakeFixture(t *testing.T, handler http.HandlerFunc) *wakeFixture {
	t.Helper()
	return newWakeFixtureWithCaps(t, []string{ExecCapOIDC, ExecCapTouch}, handler)
}

func newWakeFixtureWithCaps(t *testing.T, caps []string, handler http.HandlerFunc) *wakeFixture {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)

	dir := t.TempDir()
	s := newSSHTestServer(t, Config{
		HostKeyPath: filepath.Join(dir, "host_ed25519"),
		RoomsDir:    filepath.Join(dir, "rooms"),
		ExecUpstreams: map[string]ExecUpstreamSpec{
			"now": {URL: upstream.URL, Caps: caps},
		},
	})
	addr := listenSSHTest(t, s, false).Addr().String()

	adminSigner, adminKey := mintSigner(t)
	room := mustCreateRoom(t, s, adminKey)
	_, nodeKey := mintSigner(t)
	nd, err := s.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
		ExpectedRev: room.Rev, Name: "sb-a1b2", Restricted: true, Upstream: "now", SuffixOnClash: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &wakeFixture{
		s: s, addr: addr, room: room, adminSigner: adminSigner, adminKey: adminKey, nodeKey: nodeKey, nodeName: nd.Name,
	}
}

func TestWakeHappyPathDirectTCPIP(t *testing.T) {
	t.Parallel()
	var f *wakeFixture
	cap, handler := newWakeAttachHandler(t, func() *Server { return f.s }, func() string { return f.nodeKey }, []string{proto.StreamSSH}, echoNode)
	f = newWakeFixture(t, handler)

	cl := dialSSH(t, f.addr, f.adminSigner)
	ch, err := openDirectTCPIP(cl, f.nodeName+".tunn")
	if err != nil {
		t.Fatalf("openDirectTCPIP: %v", err)
	}
	defer ch.Close()

	msg := []byte("hello woke sandbox")
	if _, err := ch.Write(msg); err != nil {
		t.Fatalf("write: %v", err)
	}
	buf := make([]byte, len(msg))
	if _, err := io.ReadFull(ch, buf); err != nil || !bytes.Equal(buf, msg) {
		t.Fatalf("echo = (%q, %v), want %q", buf, err, msg)
	}

	cap.mu.Lock()
	defer cap.mu.Unlock()
	if cap.attachErr != nil || cap.calls != 1 || cap.method != http.MethodPost || cap.path != execPath {
		t.Fatalf("capture = (attachErr=%v calls=%d %s %s)", cap.attachErr, cap.calls, cap.method, cap.path)
	}
	verifyExecEd25519Signature(t, sshHostEd25519PublicKey(t, f.s), cap.method, cap.path, cap.ts, cap.body, cap.sig)
	if cap.req.User != "now" || cap.req.RoomID != f.room.ID ||
		len(cap.req.Args) != 2 || cap.req.Args[0] != "touch" || cap.req.Args[1] != f.nodeName {
		t.Fatalf("execRequest = %+v", cap.req)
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

func TestWakeHTTPStatusHandlingAndBounds(t *testing.T) {
	t.Parallel()

	t.Run("501_matches_plain_offline", func(t *testing.T) {
		t.Parallel()
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = io.WriteString(w, "touch not supported\n")
		})
		mustAddNode(t, f.s, f.room.ID, testKey(t), "plain-off")
		assertMatchesPlainOffline(t, dialSSH(t, f.addr, f.adminSigner), f.nodeName, "plain-off")

		resp := f.s.handleSignalOne(t.Context(), f.adminKey, "127.0.0.1", proto.SignalReq{
			ID: 1, Op: proto.SignalOpResolve, Target: f.nodeName,
		})
		if resp.OK || resp.Code != "offline" {
			t.Fatalf("signal resolve on 501 = %+v, want offline", resp)
		}
	})

	t.Run("410_prunes_node_and_forwards_body", func(t *testing.T) {
		t.Parallel()
		const wantBody = "now: sandbox sb-a1b2 was deleted"
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusGone)
			_, _ = io.WriteString(w, wantBody+"\n\n")
		})
		_, err := openDirectTCPIP(dialSSH(t, f.addr, f.adminSigner), f.nodeName)
		if oc := requireOpenChannelErr(t, err); oc.Message != wantBody {
			t.Fatalf("410 message = %q, want %q", oc.Message, wantBody)
		}
		room, ok, err := f.s.Mesh.Store.Room(f.room.ID)
		if err != nil || !ok {
			t.Fatalf("Room = (%v, %v)", ok, err)
		}
		if _, stillThere := room.Node(f.nodeName); stillThere {
			t.Fatalf("node %q still present after 410 Gone", f.nodeName)
		}
	})

	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"429", http.StatusTooManyRequests, "now: monthly free beta budget reached\n", "now: monthly free beta budget reached"},
		{"503", http.StatusServiceUnavailable, "now: upstream overloaded   \r\n", "now: upstream overloaded"},
	} {
		t.Run("non200_"+tc.name, func(t *testing.T) {
			t.Parallel()
			// Prove deterministically on synctest's virtual clock that non-200
			// fails immediately without waiting for wakeTimeout (immune to CI
			// wall-clock scheduling stalls across SSH/HTTP handshakes).
			synctest.Test(t, func(t *testing.T) {
				var calls atomic.Int32
				s, roomID, adminKey, nodeName := newInMemoryWakeServer(t, func(*http.Request) (*http.Response, error) {
					calls.Add(1)
					return &http.Response{
						StatusCode: tc.status,
						Body:       io.NopCloser(strings.NewReader(tc.body)),
						Header:     make(http.Header),
					}, nil
				})
				s.wakeTimeout = 30 * time.Second
				start := time.Now()
				_, _, err := s.openTarget(t.Context(), adminKey, nodeName, proto.StreamSSH)
				synctest.Wait()
				if elapsed := time.Since(start); elapsed != 0 {
					t.Fatalf("non-200 waited %v on virtual clock, should fail immediately", elapsed)
				}
				if err == nil || err.Error() != tc.want {
					t.Fatalf("openTarget(%d) = %v, want %q", tc.status, err, tc.want)
				}
				if got := calls.Load(); got != 1 {
					t.Fatalf("in-memory wake POST count = %d, want 1", got)
				}
				room, ok, err := s.Mesh.Store.Room(roomID)
				if err != nil || !ok {
					t.Fatalf("Room = (%v, %v)", ok, err)
				}
				if _, exists := room.Node(nodeName); !exists {
					t.Fatalf("node %q unexpectedly pruned on %d", nodeName, tc.status)
				}
			})

			// Also verify the real SSH direct-tcpip + httptest upstream path
			// end-to-end for channel-reject forwarding, single POST, and non-pruning.
			var calls atomic.Int32
			f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			})
			f.s.wakeTimeout = 30 * time.Second
			cl := dialSSH(t, f.addr, f.adminSigner)
			_, err := openDirectTCPIP(cl, f.nodeName)
			if oc := requireOpenChannelErr(t, err); oc.Message != tc.want {
				t.Fatalf("reject message = %q, want %q", oc.Message, tc.want)
			}
			if got := calls.Load(); got != 1 {
				t.Fatalf("upstream POST count = %d, want 1", got)
			}
			room, ok, err := f.s.Mesh.Store.Room(f.room.ID)
			if err != nil || !ok {
				t.Fatalf("Room = (%v, %v)", ok, err)
			}
			if _, exists := room.Node(f.nodeName); !exists {
				t.Fatalf("node %q unexpectedly pruned on %d", f.nodeName, tc.status)
			}
		})
	}

	t.Run("timeout_message", func(t *testing.T) {
		t.Parallel()
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
		f.s.wakeTimeout = 80 * time.Millisecond
		_, err := openDirectTCPIP(dialSSH(t, f.addr, f.adminSigner), f.nodeName)
		want := "tunn.sh: " + f.nodeName + " did not wake in time"
		if oc := requireOpenChannelErr(t, err); oc.Message != want {
			t.Fatalf("timeout message = %q, want %q", oc.Message, want)
		}
	})

	t.Run("body_bound_4kib", func(t *testing.T) {
		t.Parallel()
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, strings.Repeat("x", 100*1024))
		})
		_, err := openDirectTCPIP(dialSSH(t, f.addr, f.adminSigner), f.nodeName)
		if oc := requireOpenChannelErr(t, err); len(oc.Message) != wakeMaxErrorBody {
			t.Fatalf("forwarded body len = %d, want %d", len(oc.Message), wakeMaxErrorBody)
		}
	})
}

func TestWakeNoPostGuards(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	})

	// diag does not wake.
	adminCl := dialSSH(t, f.addr, f.adminSigner)
	if _, stderr, code := runSSH(t, adminCl, "diag "+f.nodeName); code == 0 || !strings.Contains(stderr, mesh.ErrOffline.Error()) {
		t.Fatalf("diag offline = (%d, %q), want ErrOffline", code, stderr)
	}
	// Stranger, restricted node, and unknown node fail without waking.
	stranger, _ := mintSigner(t)
	if _, err := openDirectTCPIP(dialSSH(t, f.addr, stranger), f.nodeName); err == nil {
		t.Fatal("stranger direct-tcpip succeeded")
	}
	restrictedSigner, restrictedKey := mintSigner(t)
	if _, err := f.s.Mesh.EnrollNode(f.room.ID, restrictedKey, store.EnrollNodeOptions{Restricted: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := openDirectTCPIP(dialSSH(t, f.addr, restrictedSigner), f.nodeName); err == nil {
		t.Fatal("restricted direct-tcpip succeeded")
	}
	if _, err := openDirectTCPIP(adminCl, "no-such-node"); err == nil {
		t.Fatal("unknown node direct-tcpip succeeded")
	}
	if got := calls.Load(); got != 0 {
		t.Fatalf("guarded paths triggered %d wake POSTs, want 0", got)
	}
}

func TestWakeResolvePunchRelayAndCancel(t *testing.T) {
	t.Parallel()

	t.Run("resolve_wake", func(t *testing.T) {
		t.Parallel()
		var f *wakeFixture
		cap, handler := newWakeAttachHandler(t, func() *Server { return f.s }, func() string { return f.nodeKey }, []string{proto.StreamSSH}, echoNode)
		f = newWakeFixture(t, handler)
		resp := f.s.handleSignalOne(t.Context(), f.adminKey, "127.0.0.1", proto.SignalReq{
			ID: 1, Op: proto.SignalOpResolve, Target: f.nodeName,
		})
		cap.mu.Lock()
		aErr := cap.attachErr
		cap.mu.Unlock()
		if aErr != nil || !resp.OK {
			t.Fatalf("resolve wake = (%+v, attachErr=%v)", resp, aErr)
		}
	})

	t.Run("punch_wake", func(t *testing.T) {
		t.Parallel()
		wantResp := link.PunchResp{
			OK: true, HostKey: fakeNodeHostKey, Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}},
		}
		var f *wakeFixture
		cap, handler := newWakeAttachHandler(t, func() *Server { return f.s }, func() string { return f.nodeKey }, []string{proto.StreamSSH, proto.StreamPunch}, func(sess *yamux.Session) {
			servePunchNode(sess, wantResp, nil)
		})
		f = newWakeFixture(t, handler)

		reqPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1, Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}}})
		line, err := f.s.punchExchange(t.Context(), f.adminKey, f.nodeName, append(reqPayload, '\n'))
		cap.mu.Lock()
		aErr, calls := cap.attachErr, cap.calls
		cap.mu.Unlock()
		if aErr != nil || err != nil || calls != 1 {
			t.Fatalf("punch wake = (err=%v attachErr=%v calls=%d)", err, aErr, calls)
		}
		var gotResp link.PunchResp
		if err := json.Unmarshal(line, &gotResp); err != nil || !gotResp.OK || gotResp.HostKey != wantResp.HostKey || len(gotResp.Candidates) != 1 || gotResp.Candidates[0].Port != 40000 {
			t.Fatalf("PunchResp = (%+v, %v)", gotResp, err)
		}
	})

	t.Run("relay_wake", func(t *testing.T) {
		t.Parallel()
		var f *wakeFixture
		cap, handler := newWakeAttachHandler(t, func() *Server { return f.s }, func() string { return f.nodeKey }, []string{proto.StreamSSH}, echoNode)
		f = newWakeFixture(t, handler)
		target, err := f.s.relayTarget(t.Context(), f.adminKey, f.nodeName)
		cap.mu.Lock()
		aErr, calls := cap.attachErr, cap.calls
		cap.mu.Unlock()
		if aErr != nil || err != nil || calls != 1 || target == nil || target.NodeKey() != f.nodeKey {
			t.Fatalf("relayTarget wake = (target=%v err=%v attachErr=%v calls=%d)", target, err, aErr, calls)
		}
	})

	t.Run("signal_429_body_direct_and_ssh_door", func(t *testing.T) {
		t.Parallel()
		const wantBody = "now: monthly free beta budget reached"
		f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, wantBody+"\n")
		})
		punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
		relayPayload, _ := json.Marshal(link.RelayReq{})

		if _, err := f.s.punchExchange(t.Context(), f.adminKey, f.nodeName, append(append([]byte(nil), punchPayload...), '\n')); err == nil || err.Error() != wantBody {
			t.Fatalf("punchExchange 429 err = %v, want %q", err, wantBody)
		}
		if _, err := f.s.relayTarget(t.Context(), f.adminKey, f.nodeName); err == nil || err.Error() != wantBody {
			t.Fatalf("relayTarget 429 err = %v, want %q", err, wantBody)
		}
		for _, req := range []proto.SignalReq{
			{ID: 1, Op: proto.SignalOpPunch, Target: f.nodeName, Payload: punchPayload},
			{ID: 2, Op: proto.SignalOpRelay, Target: f.nodeName, Payload: relayPayload},
		} {
			if r := f.s.handleSignalOne(t.Context(), f.adminKey, "127.0.0.1", req); r.OK || r.Error != wantBody {
				t.Fatalf("handleSignalOne(%s) 429 = %+v, want %q", req.Op, r, wantBody)
			}
		}

		// Also verify over the real SSH `signal` door.
		var inBuf bytes.Buffer
		for _, req := range []proto.SignalReq{
			{ID: 1, Op: proto.SignalOpResolve, Target: f.nodeName},
			{ID: 2, Op: proto.SignalOpPunch, Target: f.nodeName, Payload: punchPayload},
			{ID: 3, Op: proto.SignalOpRelay, Target: f.nodeName, Payload: relayPayload},
		} {
			_ = proto.WriteSignalReq(&inBuf, req)
		}
		outStr, errStr, code := runSSHInput(t, dialSSH(t, f.addr, f.adminSigner), "signal", &inBuf)
		if code != 0 {
			t.Fatalf("ssh signal = (%d, stderr=%q)", code, errStr)
		}
		byID := map[uint64]proto.SignalResp{}
		r := strings.NewReader(outStr)
		for {
			var resp proto.SignalResp
			if err := proto.ReadSignalResp(r, &resp); err != nil {
				break
			}
			byID[resp.ID] = resp
		}
		if len(byID) != 3 {
			t.Fatalf("got %d signal resps, want 3", len(byID))
		}
		for _, id := range []uint64{1, 2, 3} {
			if resp := byID[id]; resp.OK || resp.Error != wantBody {
				t.Fatalf("ssh signal req %d = %+v, want %q", id, resp, wantBody)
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
			t.Fatal("wakeOffline did not release promptly on cancel")
		}
	})
}

func TestWakeAbortsOnServerClose(t *testing.T) {
	t.Parallel()
	for _, blockHTTP := range []bool{true, false} {
		name := "during_attach_wait"
		if blockHTTP {
			name = "during_http_post"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hit := make(chan struct{}, 1)
			release := make(chan struct{})
			t.Cleanup(func() { close(release) })
			f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				if !blockHTTP {
					w.WriteHeader(http.StatusOK)
				}
				select {
				case hit <- struct{}{}:
				default:
				}
				if blockHTTP {
					select {
					case <-r.Context().Done():
					case <-release:
					}
				}
			})
			f.s.wakeTimeout = 30 * time.Second
			done := make(chan error, 1)
			go func() {
				done <- f.s.runWake(f.room.ID, f.nodeKey, f.nodeName, "now", f.nodeName, f.s.execUpstreams["now"], "", false)
			}()
			<-hit
			if err := f.s.Close(); err != nil {
				t.Fatalf("Close: %v", err)
			}
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("runWake after Close (%s) = %v, want context.Canceled", name, err)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("runWake did not abort promptly on Server.Close (%s)", name)
			}
		})
	}
}

func TestWakeCapGatingRenamedAndLegacyUpstream(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name     string
		caps     []string
		wakeable bool
	}{
		{"no_touch_cap", []string{ExecCapAmp}, false},
		{"with_touch_cap", []string{ExecCapOIDC, ExecCapTouch}, true},
	} {
		t.Run("cap_"+tc.name, func(t *testing.T) {
			t.Parallel()
			var hits atomic.Int32
			f := newWakeFixtureWithCaps(t, tc.caps, func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				w.WriteHeader(http.StatusOK)
			})
			f.s.wakeTimeout = 100 * time.Millisecond
			r, _, _ := f.s.Mesh.Store.Room(f.room.ID)
			nd, _ := r.Node(f.nodeName)
			if got := f.s.nodeWakeable(nd); got != tc.wakeable {
				t.Fatalf("nodeWakeable = %v, want %v", got, tc.wakeable)
			}
			sentinel := errors.New("offline sentinel")
			err := f.s.wakeIfOffline(t.Context(), f.adminKey, f.nodeName, sentinel, "", false)
			if !tc.wakeable {
				if !errors.Is(err, sentinel) || hits.Load() != 0 {
					t.Fatalf("without touch cap: err=%v hits=%d", err, hits.Load())
				}
			} else {
				if err == nil || errors.Is(err, sentinel) || !strings.Contains(err.Error(), "did not wake in time") || hits.Load() != 1 {
					t.Fatalf("with touch cap: err=%v hits=%d", err, hits.Load())
				}
			}
		})
	}

	for _, gone := range []bool{false, true} {
		name := "renamed_ok"
		if gone {
			name = "renamed_410_prunes"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var (
				mu      sync.Mutex
				gotArgs []string
				f       *wakeFixture
			)
			f = newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) {
				var req execRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				mu.Lock()
				gotArgs = append([]string(nil), req.Args...)
				mu.Unlock()
				if gone {
					w.WriteHeader(http.StatusGone)
					_, _ = io.WriteString(w, "sandbox deleted")
					return
				}
				w.WriteHeader(http.StatusOK)
				go func() {
					if sess, err := connectNodeErr(f.s, f.nodeKey, proto.Msg{
						Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH},
					}); err == nil {
						t.Cleanup(func() { _ = sess.Close() })
					}
				}()
			})
			renamed, err := f.s.Mesh.UpdateNode(f.room.ID, f.nodeName, "my-box")
			if err != nil || renamed.Upstream != "now/sb-a1b2" || !f.s.nodeWakeable(renamed) {
				t.Fatalf("UpdateNode = (%+v, %v)", renamed, err)
			}
			err = f.s.wakeIfOffline(t.Context(), f.adminKey, "my-box", errors.New("offline"), "", false)
			mu.Lock()
			args := gotArgs
			mu.Unlock()
			if len(args) != 2 || args[0] != "touch" || args[1] != "sb-a1b2" {
				t.Fatalf("touch args = %v, want [touch sb-a1b2]", args)
			}
			if !gone && err != nil {
				t.Fatalf("wakeIfOffline(my-box) = %v, want nil", err)
			}
			if gone {
				if err == nil || !strings.Contains(err.Error(), "sandbox deleted") {
					t.Fatalf("wakeIfOffline 410 = %v", err)
				}
				room, ok, _ := f.s.Mesh.Store.Room(f.room.ID)
				if _, exists := room.Node("my-box"); !ok || exists {
					t.Fatalf("renamed node my-box still present after 410 Gone")
				}
			}
		})
	}

	t.Run("legacy_upstream_format", func(t *testing.T) {
		t.Parallel()
		var (
			mu      sync.Mutex
			gotArgs []string
			s       *Server
		)
		_, adminKey := mintSigner(t)
		_, nodeKey := mintSigner(t)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var req execRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			gotArgs = append([]string(nil), req.Args...)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			go func() {
				if sess, err := connectNodeErr(s, nodeKey, proto.Msg{
					Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH},
				}); err == nil {
					t.Cleanup(func() { _ = sess.Close() })
				}
			}()
		}))
		t.Cleanup(upstream.Close)

		dir := t.TempDir()
		roomsDir := filepath.Join(dir, "rooms")
		legacyRoom := store.Room{
			ID: "calm-otter-legacy", Rev: 2, Created: time.Now().UTC(),
			Devices: []store.Device{{Name: "dev", Key: adminKey, Added: time.Now().UTC()}},
			Nodes:   []store.Node{{Name: "sb-legacy", Key: nodeKey, Restricted: true, Upstream: "now", Added: time.Now().UTC()}},
		}
		raw, _ := json.Marshal(legacyRoom)
		if err := os.MkdirAll(roomsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(roomsDir, store.RoomFile(legacyRoom.ID)), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		s = newSSHTestServer(t, Config{
			HostKeyPath:   filepath.Join(dir, "host_ed25519"),
			RoomsDir:      roomsDir,
			ExecUpstreams: map[string]ExecUpstreamSpec{"now": {URL: upstream.URL, Caps: []string{ExecCapOIDC, ExecCapTouch}}},
		})
		if err := s.wakeIfOffline(t.Context(), adminKey, "sb-legacy", errors.New("offline"), "", false); err != nil {
			t.Fatalf("wakeIfOffline(sb-legacy) = %v", err)
		}
		mu.Lock()
		args := gotArgs
		mu.Unlock()
		if len(args) != 2 || args[0] != "touch" || args[1] != "sb-legacy" {
			t.Fatalf("touch args = %v, want [touch sb-legacy]", args)
		}
	})
}

func TestWaitForNodeAttachWakesOnlyForTargetNode(t *testing.T) {
	t.Parallel()
	f := newWakeFixture(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) })
	otherNodeKey := testKey(t)
	mustAddNode(t, f.s, f.room.ID, otherNodeKey, "other-node")

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- f.s.waitForNodeAttach(ctx, f.room.ID, f.nodeKey, f.nodeName, "", false)
	}()

	otherSess, err := connectNodeErr(f.s, otherNodeKey, proto.Msg{Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = otherSess.Close() })
	select {
	case err := <-done:
		t.Fatalf("waitForNodeAttach returned early on unrelated node: %v", err)
	case <-time.After(80 * time.Millisecond):
	}

	targetSess, err := connectNodeErr(f.s, f.nodeKey, proto.Msg{Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH}})
	if err != nil {
		t.Fatal(err)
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
	for name, timeout := range map[string]time.Duration{
		"link.PunchTimeout":       link.PunchTimeout,
		"link.RelaySignalTimeout": link.RelaySignalTimeout,
		"diag.ResolveTimeout":     diag.ResolveTimeout,
	} {
		if timeout <= defaultWakeTimeout {
			t.Errorf("%s=%v <= defaultWakeTimeout=%v", name, timeout, defaultWakeTimeout)
		}
	}
}

// ── Stale-Lease Inter-Edge Splice Wake ─────────────────────────────────────

type staleLeaseFixture struct {
	mr          *miniredis.Miniredis
	a, b        *Server
	addrA       string
	room        store.Room
	adminSigner gossh.Signer
	adminKey    string
	nodeKey     string
	nodeName    string
}

func newStaleLeaseFixture(t *testing.T, upstreamName string, handler http.HandlerFunc) *staleLeaseFixture {
	t.Helper()
	mr := miniredis.RunT(t)
	var execUpstreams map[string]ExecUpstreamSpec
	if handler != nil {
		upstream := httptest.NewServer(handler)
		t.Cleanup(upstream.Close)
		execUpstreams = map[string]ExecUpstreamSpec{"now": {URL: upstream.URL, Caps: []string{ExecCapOIDC, ExecCapTouch}}}
	}
	a := newSSHTestServer(t, Config{RedisURL: "redis://" + mr.Addr(), EdgeAddr: freeEdgeAddr(t), ExecUpstreams: execUpstreams})
	b := newSSHTestServer(t, Config{RedisURL: "redis://" + mr.Addr(), EdgeAddr: freeEdgeAddr(t)})
	addrA := listenSSHTest(t, a, false).Addr().String()

	adminSigner, adminKey := mintSigner(t)
	room := mustCreateRoom(t, a, adminKey)
	_, nodeKey := mintSigner(t)
	nd, err := a.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
		ExpectedRev: room.Rev, Name: "sb-stale", Restricted: true, Upstream: upstreamName, SuffixOnClash: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &staleLeaseFixture{
		mr: mr, a: a, b: b, addrA: addrA, room: room,
		adminSigner: adminSigner, adminKey: adminKey, nodeKey: nodeKey, nodeName: nd.Name,
	}
}

func perturbStaleLeaseEpoch(raw string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return raw
	}
	ep, ok := m["epoch"].(string)
	if !ok || ep == "" {
		return raw
	}
	tsStr, hexStr, ok := strings.Cut(ep, "-")
	if !ok {
		return raw
	}
	u, err := strconv.ParseUint(hexStr, 16, 64)
	if err != nil {
		return raw
	}
	if u < math.MaxUint64 {
		m["epoch"] = fmt.Sprintf("%s-%016x", tsStr, u+1)
	} else {
		ts, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil {
			return raw
		}
		m["epoch"] = fmt.Sprintf("%019d-%016x", ts+1, uint64(0))
	}
	b, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return string(b)
}

func TestPerturbStaleLeaseEpochMonotonic(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ orig, want string }{
		{"1735386600123456789-0000000000000000", "1735386600123456789-0000000000000001"},
		{"1735386600123456789-0000000000000009", "1735386600123456789-000000000000000a"},
		{"1735386600123456789-000000000000000f", "1735386600123456789-0000000000000010"},
		{"1735386600123456789-123456789abcdef0", "1735386600123456789-123456789abcdef1"},
		{"1735386600123456789-ffffffffffffffff", "1735386600123456790-0000000000000000"},
	} {
		var got struct {
			Epoch string `json:"epoch"`
		}
		if err := json.Unmarshal([]byte(perturbStaleLeaseEpoch(fmt.Sprintf(`{"edge_id":"edge-b","epoch":%q}`, tc.orig))), &got); err != nil {
			t.Fatal(err)
		}
		if got.Epoch != tc.want || !(got.Epoch > tc.orig) {
			t.Fatalf("perturb(%q) = %q, want %q (> orig)", tc.orig, got.Epoch, tc.want)
		}
	}
}

func plantStaleLeaseOn(t *testing.T, mr *miniredis.Miniredis, target, observer *Server, roomID, nodeKey string, streams []string, clearSeen bool) {
	t.Helper()
	sess, err := connectNodeErr(target, nodeKey, proto.Msg{
		Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: streams,
	})
	if err != nil {
		t.Fatalf("connectNodeErr for stale lease: %v", err)
	}
	leaseKey := "tunn:node:" + nodeKey
	var raw string
	waitFor(t, "initial node lease", func() bool { raw, _ = mr.Get(leaseKey); return raw != "" })
	if observer != nil {
		// Wait for the peer edge to observe the temp registration before closing
		// it, then wait for it to observe the disconnect below so a late
		// node.online/node.offline from the temp epoch cannot linger in presence
		// and trigger an extra internal splice retry against the perturbed lease.
		waitFor(t, "observer sees temp node online", func() bool {
			return serverHasOnlineNode(observer, roomID, nodeKey)
		})
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("close temp node session: %v", err)
	}
	waitFor(t, "target drops temp node and lease", func() bool {
		return target.Mesh.HeldNodes() == 0 && !mr.Exists(leaseKey)
	})
	if observer != nil {
		waitFor(t, "observer drops temp node", func() bool {
			return !serverHasOnlineNode(observer, roomID, nodeKey)
		})
	}
	if err := mr.Set(leaseKey, perturbStaleLeaseEpoch(raw)); err != nil {
		t.Fatalf("restore stale lease: %v", err)
	}
	mr.SetTTL(leaseKey, time.Minute)
	var parsed struct {
		EdgeID string `json:"edge_id"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed.EdgeID != "" {
		edgeKey := "tunn:edge:" + parsed.EdgeID + ":nodes"
		_, _ = mr.SAdd(edgeKey, nodeKey)
		mr.SetTTL(edgeKey, time.Minute)
	}
	if clearSeen {
		mr.Del("tunn:node:" + nodeKey + ":seen")
	}
}

func (f *staleLeaseFixture) plantStaleLease(t *testing.T, nodeKey string, streams []string) {
	t.Helper()
	plantStaleLeaseOn(t, f.mr, f.b, f.a, f.room.ID, nodeKey, streams, true)
}

func serverHasOnlineNode(s *Server, roomID, nodeKey string) bool {
	for _, info := range s.Mesh.Online(roomID) {
		if info.Key == nodeKey {
			return true
		}
	}
	return false
}

func TestWakeStaleLeaseInterEdgeSplice(t *testing.T) {
	t.Parallel()

	t.Run("direct_tcpip", func(t *testing.T) {
		var f *staleLeaseFixture
		cap, handler := newWakeAttachHandler(t, func() *Server { return f.b }, func() string { return f.nodeKey }, []string{proto.StreamSSH}, echoNode)
		f = newStaleLeaseFixture(t, "now", handler)
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH})

		if f.a.Mesh.HeldNodes() != 0 || f.b.InterEdge.Streams() != 0 {
			t.Fatalf("precondition failed: held=%d streams=%d", f.a.Mesh.HeldNodes(), f.b.InterEdge.Streams())
		}
		ch, err := openDirectTCPIP(dialSSH(t, f.addrA, f.adminSigner), f.nodeName+".tunn")
		if err != nil {
			t.Fatalf("openDirectTCPIP over stale lease: %v", err)
		}
		defer ch.Close()

		msg := []byte("hello woke over stale lease")
		if _, err := ch.Write(msg); err != nil {
			t.Fatal(err)
		}
		buf := make([]byte, len(msg))
		if _, err := io.ReadFull(ch, buf); err != nil || !bytes.Equal(buf, msg) {
			t.Fatalf("echo = (%q, %v)", buf, err)
		}
		cap.mu.Lock()
		defer cap.mu.Unlock()
		if cap.attachErr != nil || cap.calls != 1 || len(cap.req.Args) != 2 || cap.req.Args[0] != "touch" || cap.req.Args[1] != f.nodeName {
			t.Fatalf("capture = (err=%v calls=%d args=%v)", cap.attachErr, cap.calls, cap.req.Args)
		}
		if got := f.b.InterEdge.Streams(); got != 2 {
			t.Fatalf("b.InterEdge.Streams() = %d, want 2", got)
		}
	})

	t.Run("punch", func(t *testing.T) {
		wantResp := link.PunchResp{
			OK: true, HostKey: fakeNodeHostKey, Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}},
		}
		var f *staleLeaseFixture
		cap, handler := newWakeAttachHandler(t, func() *Server { return f.b }, func() string { return f.nodeKey }, []string{proto.StreamSSH, proto.StreamPunch}, func(sess *yamux.Session) {
			servePunchNode(sess, wantResp, nil)
		})
		f = newStaleLeaseFixture(t, "now", handler)
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH, proto.StreamPunch})

		reqPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1, Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}}})
		line, err := f.a.punchExchange(t.Context(), f.adminKey, f.nodeName, append(reqPayload, '\n'))
		cap.mu.Lock()
		aErr, calls, args := cap.attachErr, cap.calls, cap.req.Args
		cap.mu.Unlock()
		if aErr != nil || err != nil || calls != 1 || len(args) != 2 || args[0] != "touch" || args[1] != f.nodeName {
			t.Fatalf("punch stale lease = (err=%v attachErr=%v calls=%d args=%v)", err, aErr, calls, args)
		}
		var gotResp link.PunchResp
		if err := json.Unmarshal(line, &gotResp); err != nil || !gotResp.OK || gotResp.HostKey != wantResp.HostKey || len(gotResp.Candidates) != 1 || gotResp.Candidates[0].Port != 40000 {
			t.Fatalf("PunchResp = (%+v, %v)", gotResp, err)
		}
		if got := f.b.InterEdge.Streams(); got != 2 {
			t.Fatalf("b.InterEdge.Streams() = %d, want 2", got)
		}
	})

	t.Run("relay_exceeds_open_timeout", func(t *testing.T) {
		// Give each openRelay attempt and post-open ack read a CI-safe 1s
		// budget (matching relay_recheck_serves_after_wake) under -race CPU
		// contention, while keeping wakeDelay > openRelayTimeout and
		// ackDelay > 0 so both wake decoupling and fresh read windows are proven.
		const (
			openRelayTimeout = time.Second
			wakeDelay        = 1200 * time.Millisecond
			ackDelay         = 40 * time.Millisecond
		)
		ctrls := make(chan link.RelayControl, 4)
		var (
			f         *staleLeaseFixture
			mu        sync.Mutex
			calls     int
			gotReq    execRequest
			attachErr error
			attached  []*yamux.Session
			wg        sync.WaitGroup
		)
		f = newStaleLeaseFixture(t, "now", func(w http.ResponseWriter, r *http.Request) {
			var req execRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			mu.Lock()
			calls++
			gotReq = req
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "waking\n")
			wg.Add(1)
			go func() {
				defer wg.Done()
				time.Sleep(wakeDelay)
				sess, err := connectNodeWithHandlerErr(f.b, f.nodeKey, proto.Msg{
					Platform: "linux/amd64", HostKey: fakeNodeHostKey,
					Streams: []string{proto.StreamSSH, proto.StreamRelay},
				}, func(sess *yamux.Session) {
					serveRelayNodeHook(sess, ctrls, ackAfter(ackDelay))
				})
				mu.Lock()
				if err != nil {
					attachErr = err
				} else {
					attached = append(attached, sess)
				}
				mu.Unlock()
			}()
		})
		t.Cleanup(func() {
			wg.Wait()
			mu.Lock()
			defer mu.Unlock()
			for _, sess := range attached {
				_ = sess.Close()
			}
		})
		f.a.wakeTimeout = 5 * time.Second
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH, proto.StreamRelay})

		tg, err := f.a.Mesh.Resolve(f.adminKey, f.nodeName)
		if err != nil {
			t.Fatalf("Resolve stale target: %v", err)
		}
		start := time.Now()
		st, err := f.a.openRelay(t.Context(), f.adminKey, f.nodeName, tg, link.RelayControl{
			Role: "relay", VNI: 77, TokenA: "tokA", TokenB: "tokB",
		}, openRelayTimeout)
		elapsed := time.Since(start)
		if err != nil {
			t.Fatalf("openRelay over stale lease (wakeDelay=%v > timeout=%v): %v", wakeDelay, openRelayTimeout, err)
		}
		st.Close()
		if elapsed < wakeDelay {
			t.Fatalf("openRelay elapsed = %v, want >= %v", elapsed, wakeDelay)
		}
		if c := mustRecvRelayCtrl(t, ctrls, "relay control"); c.Role != "relay" || c.VNI != 77 || c.TokenA != "tokA" || c.TokenB != "tokB" {
			t.Fatalf("relay control = %+v", c)
		}
		wg.Wait()
		mu.Lock()
		aErr, gotCalls, args := attachErr, calls, gotReq.Args
		mu.Unlock()
		if aErr != nil || gotCalls != 1 || len(args) != 2 || args[0] != "touch" || args[1] != f.nodeName {
			t.Fatalf("wake capture = (attachErr=%v calls=%d args=%v)", aErr, gotCalls, args)
		}
		if got := f.b.InterEdge.Streams(); got != 2 {
			t.Fatalf("b.InterEdge.Streams() = %d, want 2", got)
		}
	})

	t.Run("relay_recheck_serves_after_wake", func(t *testing.T) {
		ctrls := make(chan link.RelayControl, 4)
		var f *staleLeaseFixture
		cap, handler := newWakeAttachHandler(t, func() *Server { return f.b }, func() string { return f.nodeKey }, []string{proto.StreamSSH, proto.StreamPunch}, func(sess *yamux.Session) {
			serveRelayNode(sess, ctrls)
		})
		f = newStaleLeaseFixture(t, "now", handler)
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH, proto.StreamRelay})

		tg, err := f.a.Mesh.Resolve(f.adminKey, f.nodeName)
		if err != nil || !tg.Serves(proto.StreamRelay) {
			t.Fatalf("Resolve stale target = (%+v, %v), want Serves(StreamRelay)", tg, err)
		}
		st, err := f.a.openRelay(t.Context(), f.adminKey, f.nodeName, tg, link.RelayControl{
			Role: "relay", VNI: 88, TokenA: "tokA", TokenB: "tokB",
		}, time.Second)
		if !errors.Is(err, mesh.ErrUnsupported) {
			if st != nil {
				st.Close()
			}
			t.Fatalf("openRelay(Role=relay) after wake without StreamRelay = %v, want mesh.ErrUnsupported", err)
		}
		cap.mu.Lock()
		aErr, calls := cap.attachErr, cap.calls
		cap.mu.Unlock()
		if aErr != nil || calls != 1 {
			t.Fatalf("wake capture = (attachErr=%v calls=%d), want (nil, 1)", aErr, calls)
		}
		if got := f.b.InterEdge.Streams(); got != 1 {
			t.Fatalf("b.InterEdge.Streams() = %d, want 1", got)
		}
		select {
		case c := <-ctrls:
			t.Fatalf("node received control despite post-wake Role=relay guard: %+v", c)
		default:
		}

		tg2, err := f.a.Mesh.Resolve(f.adminKey, f.nodeName)
		if err != nil {
			t.Fatalf("Resolve post-wake target: %v", err)
		}
		st, err = f.a.openRelay(t.Context(), f.adminKey, f.nodeName, tg2, link.RelayControl{
			Role: "target", VNI: 88, Token: "tokB", PunchToken: "punch88",
		}, time.Second)
		if err != nil {
			t.Fatalf("openRelay(Role=target) after wake without StreamRelay: %v", err)
		}
		st.Close()
		if c := mustRecvRelayCtrl(t, ctrls, "target control"); c.Role != "target" || c.VNI != 88 || c.Token != "tokB" || c.PunchToken != "punch88" {
			t.Fatalf("target control = %+v", c)
		}
	})
}

func TestWakeStaleLeaseNonWakeableAnd501(t *testing.T) {
	t.Parallel()

	t.Run("no_upstream", func(t *testing.T) {
		var calls atomic.Int32
		f := newStaleLeaseFixture(t, "", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH, proto.StreamPunch})

		_, err := openDirectTCPIP(dialSSH(t, f.addrA, f.adminSigner), f.nodeName)
		if oc := requireOpenChannelErr(t, err); oc.Reason != gossh.ConnectionFailed || !strings.Contains(oc.Message, mesh.ErrOffline.Error()) {
			t.Fatalf("direct-tcpip reject = (%v, %q)", oc.Reason, oc.Message)
		}
		reqPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
		if _, err := f.a.punchExchange(t.Context(), f.adminKey, f.nodeName, append(reqPayload, '\n')); !errors.Is(err, mesh.ErrOffline) {
			t.Fatalf("punchExchange err = %v, want ErrOffline", err)
		}
		if calls.Load() != 0 || f.b.InterEdge.Streams() < 2 {
			t.Fatalf("calls=%d streams=%d, want 0 and >=2", calls.Load(), f.b.InterEdge.Streams())
		}
	})

	t.Run("upstream_501", func(t *testing.T) {
		var calls atomic.Int32
		f := newStaleLeaseFixture(t, "now", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusNotImplemented)
			_, _ = io.WriteString(w, "touch not supported\n")
		})
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH, proto.StreamPunch})
		mustAddNode(t, f.a, f.room.ID, testKey(t), "plain-off")

		assertMatchesPlainOffline(t, dialSSH(t, f.addrA, f.adminSigner), f.nodeName, "plain-off")
		if calls.Load() != 1 || f.b.InterEdge.Streams() != 1 {
			t.Fatalf("after 501 direct-tcpip: calls=%d streams=%d, want 1 and 1", calls.Load(), f.b.InterEdge.Streams())
		}
		reqPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
		if _, err := f.a.punchExchange(t.Context(), f.adminKey, f.nodeName, append(reqPayload, '\n')); !errors.Is(err, mesh.ErrOffline) {
			t.Fatalf("punchExchange 501 err = %v, want ErrOffline", err)
		}
		if calls.Load() != 2 || f.b.InterEdge.Streams() != 2 {
			t.Fatalf("after 501 punch: calls=%d streams=%d, want 2 and 2", calls.Load(), f.b.InterEdge.Streams())
		}
	})
}

func TestWakeWaitsForRealReattachOverStalePresence(t *testing.T) {
	t.Parallel()

	newWakerWithStalePresence := func(t *testing.T, handler http.HandlerFunc) (*staleLeaseFixture, *Server, string) {
		t.Helper()
		f := newStaleLeaseFixture(t, "now", nil)
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH})
		upstream := httptest.NewServer(handler)
		t.Cleanup(upstream.Close)
		c := newSSHTestServer(t, Config{
			RedisURL:      "redis://" + f.mr.Addr(),
			EdgeAddr:      freeEdgeAddr(t),
			ExecUpstreams: map[string]ExecUpstreamSpec{"now": {URL: upstream.URL, Caps: []string{ExecCapOIDC, ExecCapTouch}}},
		})
		waitFor(t, "waker presence view loads stale lease", func() bool {
			return serverHasOnlineNode(c, f.room.ID, f.nodeKey)
		})
		if f.b.Mesh.HeldNodes() != 0 || c.Mesh.HeldNodes() != 0 {
			t.Fatalf("held nodes = (b=%d c=%d), want (0, 0)", f.b.Mesh.HeldNodes(), c.Mesh.HeldNodes())
		}
		staleReg, ok := c.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
		if !ok || staleReg == "" {
			t.Fatalf("stale NodeRegistration = (%q, %v)", staleReg, ok)
		}
		return f, c, staleReg
	}

	for _, local := range []bool{false, true} {
		name := "reattach_remote"
		if local {
			name = "reattach_local"
		}
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			postSeen := make(chan struct{}, 1)
			f, c, staleReg := newWakerWithStalePresence(t, func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				select {
				case postSeen <- struct{}{}:
				default:
				}
				w.WriteHeader(http.StatusOK)
			})
			c.wakeTimeout = 3 * time.Second

			wakeDone := make(chan error, 1)
			go func() {
				wakeDone <- c.runWake(f.room.ID, f.nodeKey, f.nodeName, "now", f.nodeName, c.execUpstreams["now"], staleReg, true)
			}()
			select {
			case <-postSeen:
			case err := <-wakeDone:
				t.Fatalf("runWake returned before wake POST: err=%v", err)
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for wake POST")
			}
			select {
			case err := <-wakeDone:
				t.Fatalf("runWake returned early on stale presence: err=%v", err)
			case <-time.After(150 * time.Millisecond):
			}

			attachOn := f.b
			if local {
				attachOn = c
			}
			sess, err := connectNodeErr(attachOn, f.nodeKey, proto.Msg{Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sess.Close() })
			select {
			case err := <-wakeDone:
				if err != nil {
					t.Fatalf("runWake after reattach = %v, want nil", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("runWake did not return after reattach")
			}
			if calls.Load() != 1 {
				t.Fatalf("wake POST count = %d, want 1", calls.Load())
			}
		})
	}

	t.Run("never_reattaches_timeout", func(t *testing.T) {
		var calls atomic.Int32
		f, c, staleReg := newWakerWithStalePresence(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		c.wakeTimeout = 200 * time.Millisecond
		want := "tunn.sh: " + f.nodeName + " did not wake in time"
		if err := c.runWake(f.room.ID, f.nodeKey, f.nodeName, "now", f.nodeName, c.execUpstreams["now"], staleReg, true); err == nil || err.Error() != want || calls.Load() != 1 {
			t.Fatalf("runWake = (%v, calls=%d), want (%q, 1)", err, calls.Load(), want)
		}
	})

	t.Run("stale_lease_naming_self", func(t *testing.T) {
		var calls atomic.Int32
		f := newStaleLeaseFixture(t, "now", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		plantStaleLeaseOn(t, f.mr, f.a, nil, f.room.ID, f.nodeKey, []string{proto.StreamSSH}, false)
		f.a.wakeTimeout = 200 * time.Millisecond
		if f.a.Mesh.NodeAttachable(f.room.ID, f.nodeKey) {
			t.Fatal("NodeAttachable for self-naming stale lease = true, want false")
		}
		want := "tunn.sh: " + f.nodeName + " did not wake in time"
		if err := f.a.runWake(f.room.ID, f.nodeKey, f.nodeName, "now", f.nodeName, f.a.execUpstreams["now"], "", false); err == nil || err.Error() != want || calls.Load() != 1 {
			t.Fatalf("runWake = (%v, calls=%d), want (%q, 1)", err, calls.Load(), want)
		}
	})

	t.Run("remote_attach_before_wake_no_baseline", func(t *testing.T) {
		var calls atomic.Int32
		f := newStaleLeaseFixture(t, "now", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		f.a.wakeTimeout = 3 * time.Second
		sess, err := connectNodeErr(f.b, f.nodeKey, proto.Msg{Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		waitFor(t, "waker sees remote attach", func() bool {
			_, ok := f.a.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
			return ok && f.a.Mesh.NodeAttachable(f.room.ID, f.nodeKey)
		})
		start := time.Now()
		if err := f.a.runWake(f.room.ID, f.nodeKey, f.nodeName, "now", f.nodeName, f.a.execUpstreams["now"], "", false); err != nil || time.Since(start) > 500*time.Millisecond || calls.Load() != 0 {
			t.Fatalf("runWake = (err=%v elapsed=%v calls=%d)", err, time.Since(start), calls.Load())
		}
	})

	t.Run("remote_reattach_between_open_and_wake_stale_baseline", func(t *testing.T) {
		var calls atomic.Int32
		f, c, e0 := newWakerWithStalePresence(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		c.wakeTimeout = 3 * time.Second
		sess, err := connectNodeErr(f.b, f.nodeKey, proto.Msg{Platform: "linux/amd64", HostKey: fakeNodeHostKey, Streams: []string{proto.StreamSSH}})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		waitFor(t, "waker sees newer registration epoch", func() bool {
			reg, ok := c.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
			return ok && reg != e0
		})
		start := time.Now()
		if err := c.wakeIfOffline(t.Context(), f.adminKey, f.nodeName, fmt.Errorf("probe: %w", mesh.ErrOffline), e0, true); err != nil || time.Since(start) > 500*time.Millisecond || calls.Load() != 0 {
			t.Fatalf("wakeIfOffline = (err=%v elapsed=%v calls=%d)", err, time.Since(start), calls.Load())
		}
	})
}
