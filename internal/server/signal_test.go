package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

// signalSession is an ssh.Session whose stdin carries pipelined SignalReq lines
// and whose stdout captures the SignalResp lines. RemoteAddr and Context are
// stubbed so cmdSignal can read the caller's IP and session context.
type signalSession struct {
	ssh.Session
	pk   ssh.PublicKey
	in   bytes.Buffer
	out  bytes.Buffer
	err  bytes.Buffer
	addr net.Addr
}

func (f *signalSession) Read(p []byte) (int, error)  { return f.in.Read(p) }
func (f *signalSession) Write(p []byte) (int, error) { return f.out.Write(p) }
func (f *signalSession) Stderr() io.ReadWriter       { return &f.err }
func (f *signalSession) PublicKey() ssh.PublicKey    { return f.pk }
func (f *signalSession) RemoteAddr() net.Addr        { return f.addr }
func (f *signalSession) Close() error                { return nil }

// writeSignalReq appends one request line to the session's stdin.
func (f *signalSession) writeSignalReq(t *testing.T, req proto.SignalReq) {
	t.Helper()
	if err := proto.WriteSignalReq(&f.in, req); err != nil {
		t.Fatal(err)
	}
}

// readSignalResps decodes every response line the session wrote.
func (f *signalSession) readSignalResps(t *testing.T) []proto.SignalResp {
	t.Helper()
	var out []proto.SignalResp
	r := bytes.NewReader(f.out.Bytes())
	for {
		var resp proto.SignalResp
		err := proto.ReadSignalResp(r, &resp)
		if err != nil {
			break
		}
		out = append(out, resp)
	}
	return out
}

// serveSlowPunchNode answers each punch stream after delay, so a test can prove
// cmdSignal runs two pipelined punches concurrently (one delay total) rather
// than serially (two).
func serveSlowPunchNode(sess *yamux.Session, delay time.Duration) {
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			// Answer each stream in its own goroutine: the node serves the
			// relay's concurrent punches in parallel, so a serial sleep here
			// would measure the fake, not the relay.
			go func(st net.Conn) {
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamPunch {
					st.Close()
					return
				}
				var req link.PunchReq
				if err := proto.ReadPunchLine(st, &req); err != nil {
					st.Close()
					return
				}
				time.Sleep(delay)
				_ = proto.WritePunchLine(st, link.PunchResp{OK: true, HostKey: fakeNodeHostKey})
				st.Close()
			}(st)
		}
	}()
}

// cmdSignal serves a multiplexed session: two pipelined punches run concurrently
// (the whole exchange costs ~one node delay, not two), a resolve returns the
// node's metadata, a relay with no eligible relay answers the fast application
// error, and an unknown op is rejected — all matched by id.
func TestCmdSignalMultiplexes(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	nodeSess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey})
	const delay = 200 * time.Millisecond
	serveSlowPunchNode(nodeSess, delay)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	caller := &signalSession{pk: adminPK}
	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
	relayPayload, _ := json.Marshal(link.RelayReq{})
	caller.writeSignalReq(t, proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	caller.writeSignalReq(t, proto.SignalReq{ID: 2, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	caller.writeSignalReq(t, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"})
	caller.writeSignalReq(t, proto.SignalReq{ID: 4, Op: proto.SignalOpRelay, Target: "gpu", Payload: relayPayload})
	caller.writeSignalReq(t, proto.SignalReq{ID: 5, Op: "bogus", Target: "gpu"})

	start := time.Now()
	if code := s.cmdSignalWith(context.Background(), caller); code != 0 {
		t.Fatalf("cmdSignal = %d, stderr %s", code, caller.err.String())
	}
	elapsed := time.Since(start)
	if elapsed > delay*17/10 {
		t.Fatalf("two pipelined punches took %v; want ~one node delay (%v), i.e. concurrent not serial", elapsed, delay)
	}

	resps := caller.readSignalResps(t)
	byID := map[uint64]proto.SignalResp{}
	for _, r := range resps {
		byID[r.ID] = r
	}
	if len(byID) != 5 {
		t.Fatalf("got %d responses, want 5: %+v", len(byID), resps)
	}
	for _, id := range []uint64{1, 2} {
		if r, ok := byID[id]; !ok || !r.OK {
			t.Fatalf("punch %d response = %+v", id, r)
		} else {
			var pr link.PunchResp
			if err := json.Unmarshal(r.Payload, &pr); err != nil || !pr.OK || pr.HostKey != fakeNodeHostKey {
				t.Fatalf("punch %d payload = %s (%v)", id, r.Payload, err)
			}
		}
	}
	if r := byID[3]; !r.OK {
		t.Fatalf("resolve response = %+v", r)
	} else {
		var info proto.ResolveInfo
		if err := json.Unmarshal(r.Payload, &info); err != nil || info.Name != "gpu" {
			t.Fatalf("resolve payload = %s (%v)", r.Payload, err)
		}
	}
	if r := byID[4]; !r.OK {
		t.Fatalf("relay response = %+v", r)
	} else {
		var rr link.RelayResp
		if err := json.Unmarshal(r.Payload, &rr); err != nil || rr.OK || !strings.Contains(rr.Error, "no peer relay available") {
			t.Fatalf("relay payload = %s (%v)", r.Payload, err)
		}
	}
	if r := byID[5]; r.OK || !strings.Contains(r.Error, "unknown signal op") {
		t.Fatalf("unknown op response = %+v", r)
	}
}

// An unknown target is an application error on its own id, leaving the session
// usable for a following good request.
func TestCmdSignalAppErrorIsPerRequest(t *testing.T) {
	t.Parallel()
	s, _, adminPK := punchServer(t)
	caller := &signalSession{pk: adminPK}
	caller.writeSignalReq(t, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "nope"})
	caller.writeSignalReq(t, proto.SignalReq{ID: 2, Op: "bogus"})
	if code := s.cmdSignalWith(context.Background(), caller); code != 0 {
		t.Fatalf("cmdSignal = %d", code)
	}
	resps := caller.readSignalResps(t)
	if len(resps) != 2 {
		t.Fatalf("got %d responses", len(resps))
	}
	for _, r := range resps {
		if r.OK || r.Error == "" {
			t.Fatalf("response %d = %+v, want a per-request error", r.ID, r)
		}
	}
}

// Closing the caller's stdin (EOF) ends the signal session cleanly.
func TestCmdSignalEOFExits(t *testing.T) {
	t.Parallel()
	s, _, adminPK := punchServer(t)
	caller := &signalSession{pk: adminPK}
	// No requests: an immediately-EOF session returns 0.
	done := make(chan int, 1)
	go func() { done <- s.cmdSignalWith(context.Background(), caller) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("cmdSignal = %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("cmdSignal did not return on EOF")
	}
}

// TestCmdSignalErrorCodes verifies cmdSignal populates structured proto.ErrCode*
// values on every refusal path (offline, not_found, denied, bad_target,
// unsupported) and on RelayResp when no peer relay is available.
func TestCmdSignalErrorCodes(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	// Add an offline node ("cpu") and an online old node ("old") without StreamPunch.
	if _, err := s.Mesh.AddNode(room, testKey(t), "cpu"); err != nil {
		t.Fatal(err)
	}
	oldKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, oldKey, "old"); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, oldKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "old online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
	relayPayload, _ := json.Marshal(link.RelayReq{})

	caller := &signalSession{pk: adminPK}
	caller.writeSignalReq(t, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "cpu"})
	caller.writeSignalReq(t, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "nope"})
	caller.writeSignalReq(t, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "bad name!"})
	caller.writeSignalReq(t, proto.SignalReq{ID: 4, Op: proto.SignalOpPunch, Target: "cpu", Payload: punchPayload})
	caller.writeSignalReq(t, proto.SignalReq{ID: 5, Op: proto.SignalOpPunch, Target: "old", Payload: punchPayload})
	caller.writeSignalReq(t, proto.SignalReq{ID: 6, Op: proto.SignalOpRelay, Target: "old", Payload: relayPayload})
	if code := s.cmdSignalWith(context.Background(), caller); code != 0 {
		t.Fatalf("cmdSignal = %d", code)
	}
	byID := map[uint64]proto.SignalResp{}
	for _, r := range caller.readSignalResps(t) {
		byID[r.ID] = r
	}
	wantCodes := map[uint64]string{
		1: link.ErrCodeOffline,
		2: link.ErrCodeNotFound,
		3: link.ErrCodeBadTarget,
		4: link.ErrCodeOffline,
		5: link.ErrCodeUnsupported,
	}
	for id, want := range wantCodes {
		r := byID[id]
		if r.OK || r.Code != want {
			t.Errorf("req %d: resp = %+v, want OK=false Code=%q", id, r, want)
		}
	}
	if r := byID[6]; !r.OK {
		t.Fatalf("req 6 (no peer relay): resp = %+v, want OK=true with RelayResp.Code", r)
	} else {
		var rr link.RelayResp
		if err := json.Unmarshal(r.Payload, &rr); err != nil || rr.OK || rr.Code != link.ErrCodeNoRelay {
			t.Errorf("req 6 payload = %s (%v), want RelayResp.Code=%q", r.Payload, err, link.ErrCodeNoRelay)
		}
	}

	// Stranger key gets ErrCodeDenied on resolve, punch, and relay.
	strangerPK, _ := sessionKeyPair(t)
	stranger := &signalSession{pk: strangerPK}
	stranger.writeSignalReq(t, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "old"})
	stranger.writeSignalReq(t, proto.SignalReq{ID: 2, Op: proto.SignalOpPunch, Target: "old", Payload: punchPayload})
	stranger.writeSignalReq(t, proto.SignalReq{ID: 3, Op: proto.SignalOpRelay, Target: "old", Payload: relayPayload})
	if code := s.cmdSignalWith(context.Background(), stranger); code != 0 {
		t.Fatalf("stranger cmdSignal = %d", code)
	}
	for _, r := range stranger.readSignalResps(t) {
		if r.OK || r.Code != link.ErrCodeDenied {
			t.Errorf("stranger req %d: resp = %+v, want OK=false Code=%q", r.ID, r, link.ErrCodeDenied)
		}
	}
}

// connectNodeTunnelWithWelcome connects a node yamux session to s.Mesh.Serve
// and returns the client yamux session, the server's TypeWelcome message, and a
// channel that closes when s.Mesh.Serve returns.
func connectNodeTunnelWithWelcome(t *testing.T, s *Server, key string, hello proto.Msg) (*yamux.Session, proto.Msg, <-chan error) {
	t.Helper()
	a, b := net.Pipe()
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- s.Mesh.Serve(a, key, "")
	}()
	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	sess, err := yamux.Client(b, ycfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = sess.Close()
		_ = b.Close()
	})
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(st)
	hello.Type = proto.TypeHello
	hello.Version = proto.Version
	if err := ctrl.Send(hello); err != nil {
		t.Fatal(err)
	}
	w, err := ctrl.Recv()
	if err != nil {
		t.Fatal(err)
	}
	if w.Type != proto.TypeWelcome {
		t.Fatalf("expected welcome, got %+v", w)
	}
	return sess, w, serveDone
}

// uplinkSignalServer builds a real server via New(Config{}) with a room owned
// by a fresh admin, verifying server.New wires Mesh.SetSignalHandler.
func uplinkSignalServer(t *testing.T) (*Server, string) {
	t.Helper()
	s, err := New(Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	_, adminKey := sessionKeyPair(t)
	room, err := s.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	return s, room.ID
}

// TestNodeUplinkSignalStream verifies a non-restricted node receives
// welcome.SignalStream == true, can open a StreamSignal yamux stream, run
// concurrent resolve/punch requests over it, and tear down cleanly when the
// yamux session closes while a signal stream is open.
func TestNodeUplinkSignalStream(t *testing.T) {
	t.Parallel()
	s, room := uplinkSignalServer(t)

	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	gpuSess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		HostKey:  fakeNodeHostKey,
	})
	const delay = 150 * time.Millisecond
	serveSlowPunchNode(gpuSess, delay)

	callerNodeKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, callerNodeKey, "laptop"); err != nil {
		t.Fatal(err)
	}
	sess, welcome, serveDone := connectNodeTunnelWithWelcome(t, s, callerNodeKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	if !welcome.SignalStream {
		t.Fatalf("non-restricted node welcome.SignalStream = false, want true")
	}
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	sigSt, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if err := proto.WriteStreamHeader(sigSt, proto.StreamSignal); err != nil {
		t.Fatalf("WriteStreamHeader: %v", err)
	}

	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
	reqs := []proto.SignalReq{
		{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"},
		{ID: 2, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload},
		{ID: 3, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload},
		{ID: 4, Op: proto.SignalOpResolve, Target: "nope"},
	}
	start := time.Now()
	for _, r := range reqs {
		if err := proto.WriteSignalReq(sigSt, r); err != nil {
			t.Fatalf("WriteSignalReq %d: %v", r.ID, err)
		}
	}

	byID := map[uint64]proto.SignalResp{}
	for range reqs {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(sigSt, &resp); err != nil {
			t.Fatalf("ReadSignalResp: %v", err)
		}
		byID[resp.ID] = resp
	}
	if elapsed := time.Since(start); elapsed > delay*18/10 {
		t.Fatalf("two concurrent punches over uplink took %v; want ~one delay (%v)", elapsed, delay)
	}

	if r := byID[1]; !r.OK {
		t.Fatalf("resolve gpu = %+v", r)
	} else {
		var info proto.ResolveInfo
		if err := json.Unmarshal(r.Payload, &info); err != nil || info.Name != "gpu" || info.HostKey != fakeNodeHostKey {
			t.Fatalf("resolve gpu payload = %s (%v)", r.Payload, err)
		}
	}
	for _, id := range []uint64{2, 3} {
		if r := byID[id]; !r.OK {
			t.Fatalf("punch %d = %+v", id, r)
		}
	}
	if r := byID[4]; r.OK || r.Code != link.ErrCodeDenied {
		t.Fatalf("resolve nope = %+v, want denied", r)
	}

	// Keep sigSt open and close the outer yamux session; Mesh.Serve must exit
	// cleanly without leaking the signal handler goroutine.
	_ = sess.Close()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Mesh.Serve did not return cleanly after session close with open signal stream")
	}
}

// TestNodeUplinkSignalStreamRestrictedRejected verifies a restricted node
// receives welcome.SignalStream == false and any attempt to open a StreamSignal
// stream anyway is closed without serving a response.
func TestNodeUplinkSignalStreamRestrictedRejected(t *testing.T) {
	t.Parallel()
	s, room := uplinkSignalServer(t)

	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})

	restrictedKey := testKey(t)
	if _, err := s.Mesh.AddNodeWithOptions(room, restrictedKey, store.AddNodeOptions{
		Name:       "sandbox",
		Restricted: true,
	}); err != nil {
		t.Fatal(err)
	}
	sess, welcome, _ := connectNodeTunnelWithWelcome(t, s, restrictedKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	if welcome.SignalStream {
		t.Fatalf("restricted node welcome.SignalStream = true, want false")
	}

	sigSt, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer sigSt.Close()
	if err := proto.WriteStreamHeader(sigSt, proto.StreamSignal); err != nil {
		t.Fatalf("WriteStreamHeader: %v", err)
	}
	_ = proto.WriteSignalReq(sigSt, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})

	_ = sigSt.SetReadDeadline(time.Now().Add(2 * time.Second))
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(sigSt, &resp); err == nil {
		t.Fatalf("restricted node received signal response %+v, want stream closed", resp)
	}
}

// TestNodeUplinkUnknownStreamKindClosed verifies that an unknown client-opened
// stream kind is closed cleanly without disrupting the node session.
func TestNodeUplinkUnknownStreamKindClosed(t *testing.T) {
	t.Parallel()
	s, room := uplinkSignalServer(t)

	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})

	nodeKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, nodeKey, "box"); err != nil {
		t.Fatal(err)
	}
	sess, welcome, _ := connectNodeTunnelWithWelcome(t, s, nodeKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	if !welcome.SignalStream {
		t.Fatalf("welcome.SignalStream = false, want true")
	}
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	badSt, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream bad: %v", err)
	}
	defer badSt.Close()
	if err := proto.WriteStreamHeader(badSt, "unknown-kind"); err != nil {
		t.Fatalf("WriteStreamHeader bad: %v", err)
	}
	_ = badSt.SetReadDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1)
	if n, err := badSt.Read(buf); err == nil {
		t.Fatalf("unknown stream kind returned %d bytes, want EOF/close", n)
	}

	// Session must still be healthy and accept a valid StreamSignal stream.
	sigSt, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream signal after bad stream: %v", err)
	}
	defer sigSt.Close()
	if err := proto.WriteStreamHeader(sigSt, proto.StreamSignal); err != nil {
		t.Fatalf("WriteStreamHeader signal: %v", err)
	}
	if err := proto.WriteSignalReq(sigSt, proto.SignalReq{ID: 7, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
		t.Fatalf("WriteSignalReq: %v", err)
	}
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(sigSt, &resp); err != nil {
		t.Fatalf("ReadSignalResp: %v", err)
	}
	if !resp.OK || resp.ID != 7 {
		t.Fatalf("resp = %+v, want OK with ID 7", resp)
	}
}

// TestNodeUplinkSignalStreamMidSessionRestriction verifies that restricting an
// already-connected node both (a) rejects newly opened StreamSignal streams
// and (b) denies subsequent RPCs on an already-open StreamSignal stream with
// ErrCodeDenied.
func TestNodeUplinkSignalStreamMidSessionRestriction(t *testing.T) {
	t.Parallel()
	s, room := uplinkSignalServer(t)

	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})

	laptopKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, laptopKey, "laptop"); err != nil {
		t.Fatal(err)
	}
	sess, welcome, _ := connectNodeTunnelWithWelcome(t, s, laptopKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	if !welcome.SignalStream {
		t.Fatalf("welcome.SignalStream = false, want true")
	}
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	// Open a signal stream before restriction and verify it works.
	existingSt, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream existing: %v", err)
	}
	defer existingSt.Close()
	if err := proto.WriteStreamHeader(existingSt, proto.StreamSignal); err != nil {
		t.Fatalf("WriteStreamHeader existing: %v", err)
	}
	if err := proto.WriteSignalReq(existingSt, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
		t.Fatalf("WriteSignalReq before restrict: %v", err)
	}
	var resp proto.SignalResp
	if err := proto.ReadSignalResp(existingSt, &resp); err != nil {
		t.Fatalf("ReadSignalResp before restrict: %v", err)
	}
	if !resp.OK || resp.ID != 1 {
		t.Fatalf("before restrict resp = %+v, want OK", resp)
	}

	// Restrict the node mid-session.
	if _, err := s.Mesh.SetNodeRestricted(room, "laptop", true); err != nil {
		t.Fatalf("SetNodeRestricted: %v", err)
	}

	// (a) A newly opened StreamSignal stream must be closed by the server.
	newSt, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream after restrict: %v", err)
	}
	defer newSt.Close()
	if err := proto.WriteStreamHeader(newSt, proto.StreamSignal); err != nil {
		t.Fatalf("WriteStreamHeader after restrict: %v", err)
	}
	_ = proto.WriteSignalReq(newSt, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"})
	_ = newSt.SetReadDeadline(time.Now().Add(2 * time.Second))
	var newResp proto.SignalResp
	if err := proto.ReadSignalResp(newSt, &newResp); err == nil {
		t.Fatalf("newly opened signal stream after restrict got %+v, want closed", newResp)
	}

	// (b) Subsequent RPCs on the already-open stream must be denied.
	if err := proto.WriteSignalReq(existingSt, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
		t.Fatalf("WriteSignalReq on existing after restrict: %v", err)
	}
	var existingResp proto.SignalResp
	if err := proto.ReadSignalResp(existingSt, &existingResp); err != nil {
		t.Fatalf("ReadSignalResp on existing after restrict: %v", err)
	}
	if existingResp.OK || existingResp.Code != link.ErrCodeDenied {
		t.Fatalf("existing stream after restrict = %+v, want OK=false Code=%q", existingResp, link.ErrCodeDenied)
	}
}

// TestNodeUplinkSignalStreamConcurrencyCap verifies the per-session
// maxNodeSignalStreams (4) bound: opening a 5th concurrent stream is rejected
// without disrupting the active 4, and closing one releases a slot so a
// subsequent stream succeeds.
func TestNodeUplinkSignalStreamConcurrencyCap(t *testing.T) {
	t.Parallel()
	s, room := uplinkSignalServer(t)

	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})

	laptopKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, laptopKey, "laptop"); err != nil {
		t.Fatal(err)
	}
	sess, welcome, _ := connectNodeTunnelWithWelcome(t, s, laptopKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	if !welcome.SignalStream {
		t.Fatalf("welcome.SignalStream = false, want true")
	}
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	openAndVerify := func(id uint64) *yamux.Stream {
		t.Helper()
		st, err := sess.OpenStream()
		if err != nil {
			t.Fatalf("OpenStream %d: %v", id, err)
		}
		if err := proto.WriteStreamHeader(st, proto.StreamSignal); err != nil {
			_ = st.Close()
			t.Fatalf("WriteStreamHeader %d: %v", id, err)
		}
		if err := proto.WriteSignalReq(st, proto.SignalReq{ID: id, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			_ = st.Close()
			t.Fatalf("WriteSignalReq %d: %v", id, err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(st, &resp); err != nil {
			_ = st.Close()
			t.Fatalf("ReadSignalResp %d: %v", id, err)
		}
		if !resp.OK || resp.ID != id {
			_ = st.Close()
			t.Fatalf("stream %d resp = %+v, want OK", id, resp)
		}
		return st
	}

	// Open 4 active signal streams (the per-session cap) and confirm each is live.
	const capStreams = 4
	active := make([]*yamux.Stream, capStreams)
	for i := range capStreams {
		active[i] = openAndVerify(uint64(i + 1))
	}
	defer func() {
		for _, st := range active {
			if st != nil {
				_ = st.Close()
			}
		}
	}()

	// A 5th concurrent stream must be rejected (closed) by the server.
	excess, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream excess: %v", err)
	}
	defer excess.Close()
	_ = proto.WriteStreamHeader(excess, proto.StreamSignal)
	_ = proto.WriteSignalReq(excess, proto.SignalReq{ID: 99, Op: proto.SignalOpResolve, Target: "gpu"})
	_ = excess.SetReadDeadline(time.Now().Add(2 * time.Second))
	var excessResp proto.SignalResp
	if err := proto.ReadSignalResp(excess, &excessResp); err == nil {
		t.Fatalf("5th concurrent signal stream succeeded with %+v, want rejected", excessResp)
	}

	// Existing 4 streams must remain healthy.
	if err := proto.WriteSignalReq(active[0], proto.SignalReq{ID: 10, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
		t.Fatalf("WriteSignalReq on active[0]: %v", err)
	}
	var resp10 proto.SignalResp
	if err := proto.ReadSignalResp(active[0], &resp10); err != nil || !resp10.OK || resp10.ID != 10 {
		t.Fatalf("active[0] after excess = %+v (err=%v), want OK ID 10", resp10, err)
	}

	// Closing one active stream releases a slot so a new stream succeeds.
	_ = active[0].Close()
	active[0] = nil
	waitFor(t, "slot released and new signal stream succeeds", func() bool {
		st, err := sess.OpenStream()
		if err != nil {
			return false
		}
		defer st.Close()
		if err := proto.WriteStreamHeader(st, proto.StreamSignal); err != nil {
			return false
		}
		if err := proto.WriteSignalReq(st, proto.SignalReq{ID: 11, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			return false
		}
		_ = st.SetReadDeadline(time.Now().Add(500 * time.Millisecond))
		var r proto.SignalResp
		if err := proto.ReadSignalResp(st, &r); err != nil {
			return false
		}
		return r.OK && r.ID == 11
	})
}

// handleSignalCollect invokes s.handleSignal and returns every emitted frame
// in order.
func (s *Server) handleSignalCollect(ctx context.Context, key, ip string, req proto.SignalReq) []proto.SignalResp {
	var out []proto.SignalResp
	s.handleSignal(ctx, key, ip, req, func(resp proto.SignalResp) error {
		out = append(out, resp)
		return nil
	})
	return out
}

// handleSignalOne invokes s.handleSignal for a single-response op (or a relay
// op expected to emit one terminal frame) and returns that response.
func (s *Server) handleSignalOne(ctx context.Context, key, ip string, req proto.SignalReq) proto.SignalResp {
	resps := s.handleSignalCollect(ctx, key, ip, req)
	if len(resps) == 0 {
		return proto.SignalResp{}
	}
	return resps[len(resps)-1]
}

// relaySignalCollect invokes s.relaySignalStream, collects all streamed offers
// across More:true frames plus the terminal More:false frame, and returns the
// aggregated RelayResp (or signal-level error).
func (s *Server) relaySignalCollect(ctx context.Context, caller, ip, arg string, req link.RelayReq) (link.RelayResp, error) {
	var (
		offers []link.RelayOffer
		term   link.RelayResp
		sigErr error
	)
	s.relaySignalStream(ctx, caller, ip, arg, req, 1, func(resp proto.SignalResp) error {
		if !resp.OK {
			sigErr = link.NewSignalError(resp.Code, resp.Error)
			return nil
		}
		var frame link.RelayResp
		if err := json.Unmarshal(resp.Payload, &frame); err != nil {
			sigErr = err
			return nil
		}
		offers = append(offers, frame.Relays...)
		if !resp.More {
			term = frame
		}
		return nil
	})
	if sigErr != nil {
		return link.RelayResp{}, sigErr
	}
	if len(offers) > 0 {
		term.OK = true
		term.Relays = offers
	}
	return term, nil
}

// TestServeSignalStreamPingAndCancelFreesInflightSlots verifies that:
//  1. SignalOpPing answers immediately with OK: true even when all
//     maxSignalInflight slots are occupied by blocked punch requests.
//  2. SignalOpCancel cancels the target request's child context, closing the
//     blocked node punch stream and freeing its maxSignalInflight slot so a
//     subsequent request runs immediately without waiting for punchTimeout.
func TestServeSignalStreamPingAndCancelFreesInflightSlots(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	nodeSess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		HostKey:  fakeNodeHostKey,
	})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	// Node accepts punch streams and holds them open until the server cancels
	// and closes them, counting opened and closed streams.
	openedCh := make(chan struct{}, maxSignalInflight*2)
	closedCh := make(chan struct{}, maxSignalInflight*2)
	go func() {
		for {
			st, err := nodeSess.AcceptStream()
			if err != nil {
				return
			}
			go func(st net.Conn) {
				defer func() {
					_ = st.Close()
					closedCh <- struct{}{}
				}()
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamPunch {
					return
				}
				var req link.PunchReq
				if err := proto.ReadPunchLine(st, &req); err != nil {
					return
				}
				openedCh <- struct{}{}
				// Block until server closes stream on cancel.
				_, _ = io.Copy(io.Discard, st)
			}(st)
		}
	}()

	clientSide, serverSide := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		s.ServeSignalStream(ctx, store.KeyString(adminPK), "127.0.0.1", serverSide)
	}()
	t.Cleanup(func() {
		cancel()
		_ = clientSide.Close()
		_ = serverSide.Close()
		<-serveDone
	})

	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})

	// Saturate all maxSignalInflight slots with blocked punch requests.
	for i := 1; i <= maxSignalInflight; i++ {
		if err := proto.WriteSignalReq(clientSide, proto.SignalReq{
			ID:      uint64(i),
			Op:      proto.SignalOpPunch,
			Target:  "gpu",
			Payload: punchPayload,
		}); err != nil {
			t.Fatalf("WriteSignalReq punch %d: %v", i, err)
		}
	}
	for i := range maxSignalInflight {
		select {
		case <-openedCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for punch stream %d/%d to open", i+1, maxSignalInflight)
		}
	}

	// 1. SignalOpPing must answer immediately despite all 16 slots being full.
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{ID: 100, Op: proto.SignalOpPing}); err != nil {
		t.Fatalf("WriteSignalReq ping: %v", err)
	}
	_ = clientSide.SetReadDeadline(time.Now().Add(time.Second))
	var pingResp proto.SignalResp
	if err := proto.ReadSignalResp(clientSide, &pingResp); err != nil {
		t.Fatalf("ReadSignalResp ping: %v", err)
	}
	if pingResp.ID != 100 || !pingResp.OK {
		t.Fatalf("pingResp = %+v, want ID=100 OK=true", pingResp)
	}

	// 2. Cancel request ID 1: its node punch stream must close promptly and
	// free a slot so a Resolve request (ID 101) runs immediately.
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{ID: 1, Op: proto.SignalOpCancel}); err != nil {
		t.Fatalf("WriteSignalReq cancel: %v", err)
	}
	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled punch stream was not closed promptly by server")
	}

	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{ID: 101, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
		t.Fatalf("WriteSignalReq resolve after cancel: %v", err)
	}
	_ = clientSide.SetReadDeadline(time.Now().Add(time.Second))
	var resResp proto.SignalResp
	if err := proto.ReadSignalResp(clientSide, &resResp); err != nil {
		t.Fatalf("ReadSignalResp resolve: %v", err)
	}
	if resResp.ID != 101 || !resResp.OK {
		t.Fatalf("resResp = %+v, want ID=101 OK=true", resResp)
	}

	// Cancel the remaining 15 requests so teardown is immediate.
	for i := 2; i <= maxSignalInflight; i++ {
		_ = proto.WriteSignalReq(clientSide, proto.SignalReq{ID: uint64(i), Op: proto.SignalOpCancel})
	}
}

// TestServeSignalStreamOverInflightPingAndCancel verifies that when more than
// maxSignalInflight requests are submitted on one signal stream:
//  1. The reader loop never blocks on the execution semaphore, so SignalOpPing
//     still responds immediately with OK: true.
//  2. SignalOpCancel cancels both queued (>maxSignalInflight) and active
//     requests, freeing slots so subsequent queued requests execute promptly.
//  3. Exceeding maxSignalInflight+maxSignalQueued returns SignalUnavailable
//     without blocking SignalOpPing or SignalOpCancel.
func TestServeSignalStreamOverInflightPingAndCancel(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	nodeSess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		HostKey:  fakeNodeHostKey,
	})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	openedCh := make(chan struct{}, maxSignalInflight*4)
	closedCh := make(chan struct{}, maxSignalInflight*4)
	go func() {
		for {
			st, err := nodeSess.AcceptStream()
			if err != nil {
				return
			}
			go func(st net.Conn) {
				defer func() {
					_ = st.Close()
					closedCh <- struct{}{}
				}()
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamPunch {
					return
				}
				var req link.PunchReq
				if err := proto.ReadPunchLine(st, &req); err != nil {
					return
				}
				openedCh <- struct{}{}
				_, _ = io.Copy(io.Discard, st)
			}(st)
		}
	}()

	clientSide, serverSide := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	serveDone := make(chan struct{})
	go func() {
		defer close(serveDone)
		s.ServeSignalStream(ctx, store.KeyString(adminPK), "127.0.0.1", serverSide)
	}()
	t.Cleanup(func() {
		cancel()
		_ = clientSide.Close()
		_ = serverSide.Close()
		<-serveDone
	})

	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})

	// Saturate all maxSignalInflight (16) active slots.
	for i := 1; i <= maxSignalInflight; i++ {
		if err := proto.WriteSignalReq(clientSide, proto.SignalReq{
			ID:      uint64(i),
			Op:      proto.SignalOpPunch,
			Target:  "gpu",
			Payload: punchPayload,
		}); err != nil {
			t.Fatalf("WriteSignalReq punch %d: %v", i, err)
		}
	}
	for i := range maxSignalInflight {
		select {
		case <-openedCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for punch stream %d/%d", i+1, maxSignalInflight)
		}
	}

	// Submit two MORE requests (> maxSignalInflight): ID 17 (queued punch) and
	// ID 18 (queued resolve). Neither may block the reader loop.
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{
		ID:      uint64(maxSignalInflight + 1),
		Op:      proto.SignalOpPunch,
		Target:  "gpu",
		Payload: punchPayload,
	}); err != nil {
		t.Fatalf("WriteSignalReq queued punch: %v", err)
	}
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{
		ID:     uint64(maxSignalInflight + 2),
		Op:     proto.SignalOpResolve,
		Target: "gpu",
	}); err != nil {
		t.Fatalf("WriteSignalReq queued resolve: %v", err)
	}

	// 1. SignalOpPing must still respond immediately with >maxSignalInflight in flight.
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{ID: 200, Op: proto.SignalOpPing}); err != nil {
		t.Fatalf("WriteSignalReq ping: %v", err)
	}
	_ = clientSide.SetReadDeadline(time.Now().Add(time.Second))
	var pingResp proto.SignalResp
	if err := proto.ReadSignalResp(clientSide, &pingResp); err != nil {
		t.Fatalf("ReadSignalResp ping over maxSignalInflight: %v", err)
	}
	if pingResp.ID != 200 || !pingResp.OK {
		t.Fatalf("pingResp = %+v, want ID=200 OK=true", pingResp)
	}

	// 2. Cancel queued punch ID 17, then cancel active punch ID 1. Queued resolve
	// ID 18 must acquire the freed slot and return OK: true without ID 17 ever
	// opening a node punch stream.
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{ID: uint64(maxSignalInflight + 1), Op: proto.SignalOpCancel}); err != nil {
		t.Fatalf("WriteSignalReq cancel queued: %v", err)
	}
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{ID: 1, Op: proto.SignalOpCancel}); err != nil {
		t.Fatalf("WriteSignalReq cancel active: %v", err)
	}
	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("active punch stream was not closed promptly after cancel")
	}
	_ = clientSide.SetReadDeadline(time.Now().Add(2 * time.Second))
	var resResp proto.SignalResp
	if err := proto.ReadSignalResp(clientSide, &resResp); err != nil {
		t.Fatalf("ReadSignalResp queued resolve: %v", err)
	}
	if resResp.ID != uint64(maxSignalInflight+2) || !resResp.OK {
		t.Fatalf("resResp = %+v, want ID=%d OK=true", resResp, maxSignalInflight+2)
	}
	select {
	case <-openedCh:
		t.Fatal("canceled queued punch ID 17 unexpectedly opened a node stream")
	case <-time.After(50 * time.Millisecond):
	}

	// 3. Fill the remaining active slot + full queue cap, then verify overflow
	// returns SignalUnavailable immediately without blocking SignalOpPing.
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{
		ID:      300,
		Op:      proto.SignalOpPunch,
		Target:  "gpu",
		Payload: punchPayload,
	}); err != nil {
		t.Fatalf("WriteSignalReq refill slot: %v", err)
	}
	select {
	case <-openedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out refilling active slot")
	}
	for i := range maxSignalQueued {
		if err := proto.WriteSignalReq(clientSide, proto.SignalReq{
			ID:      uint64(301 + i),
			Op:      proto.SignalOpPunch,
			Target:  "gpu",
			Payload: punchPayload,
		}); err != nil {
			t.Fatalf("WriteSignalReq queue fill %d: %v", i, err)
		}
	}
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{
		ID:     900,
		Op:     proto.SignalOpResolve,
		Target: "gpu",
	}); err != nil {
		t.Fatalf("WriteSignalReq overflow: %v", err)
	}
	_ = clientSide.SetReadDeadline(time.Now().Add(time.Second))
	var overResp proto.SignalResp
	if err := proto.ReadSignalResp(clientSide, &overResp); err != nil {
		t.Fatalf("ReadSignalResp overflow: %v", err)
	}
	if overResp.ID != 900 || overResp.OK || overResp.Error != proto.SignalUnavailable {
		t.Fatalf("overResp = %+v, want ID=900 Error=%q", overResp, proto.SignalUnavailable)
	}
	if err := proto.WriteSignalReq(clientSide, proto.SignalReq{ID: 901, Op: proto.SignalOpPing}); err != nil {
		t.Fatalf("WriteSignalReq ping at queue cap: %v", err)
	}
	var pingResp2 proto.SignalResp
	if err := proto.ReadSignalResp(clientSide, &pingResp2); err != nil {
		t.Fatalf("ReadSignalResp ping at queue cap: %v", err)
	}
	if pingResp2.ID != 901 || !pingResp2.OK {
		t.Fatalf("pingResp2 = %+v, want ID=901 OK=true", pingResp2)
	}
}
