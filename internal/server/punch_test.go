package server

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// connectNodeTunnel runs a node tunnel for key on s's mesh with the given
// hello and returns its yamux session and control connection, the welcome
// already read. The node registers a moment after the welcome.
func connectNodeTunnel(t *testing.T, s *Server, key string, hello proto.Msg) (*yamux.Session, *proto.Conn) {
	t.Helper()
	hello.Type = proto.TypeHello
	a, b := net.Pipe()
	go s.Mesh.Serve(a, key, "")
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	sess, err := yamux.Client(b, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(st)
	if err := ctrl.Send(hello); err != nil {
		t.Fatal(err)
	}
	if w, err := ctrl.Recv(); err != nil || w.Type == proto.TypeError {
		t.Fatalf("welcome: %+v, %v", w, err)
	}
	return sess, ctrl
}

// servePunchNode answers each punch stream with resp and reports the PunchReq
// it read on reqs (dropped when the test does not read).
func servePunchNode(sess *yamux.Session, resp proto.PunchResp, reqs chan<- proto.PunchReq) {
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			h, err := proto.ReadStreamHeader(st)
			if err != nil || h.Kind != proto.StreamPunch {
				st.Close()
				continue
			}
			var req proto.PunchReq
			if err := proto.ReadPunchLine(st, &req); err != nil {
				st.Close()
				continue
			}
			if reqs != nil {
				select {
				case reqs <- req:
				default:
				}
			}
			_ = proto.WritePunchLine(st, resp)
			st.Close()
		}
	}()
}

// punchSession is an ssh.Session whose stdin is the caller's PunchReq and whose
// stdout captures the PunchResp. The remaining methods are promoted from the
// embedded (nil) interface or stubbed, as keyedSession does.
type punchSession struct {
	ssh.Session
	pk          ssh.PublicKey
	in          bytes.Buffer
	out         bytes.Buffer
	err         bytes.Buffer
	writeClosed bool
}

func (f *punchSession) Read(p []byte) (int, error) { return f.in.Read(p) }
func (f *punchSession) Write(p []byte) (int, error) {
	if f.writeClosed {
		return 0, io.ErrClosedPipe
	}
	return f.out.Write(p)
}
func (f *punchSession) Stderr() io.ReadWriter    { return &f.err }
func (f *punchSession) PublicKey() ssh.PublicKey { return f.pk }
func (f *punchSession) CloseWrite() error        { f.writeClosed = true; return nil }
func (f *punchSession) Close() error             { return nil }

// silentPunchSession's stdin never yields a byte: Read blocks until Close, so a
// test can prove cmdPunch's read of the caller's request line is bounded.
type silentPunchSession struct {
	punchSession
	closed chan struct{}
	once   sync.Once
}

func (f *silentPunchSession) Read([]byte) (int, error) {
	<-f.closed
	return 0, io.EOF
}

func (f *silentPunchSession) Close() error {
	f.once.Do(func() { close(f.closed) })
	return nil
}

// punchServer builds a local-mesh server with a room owned by a fresh admin.
func punchServer(t *testing.T) (s *Server, roomID string, adminPK ssh.PublicKey) {
	t.Helper()
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	adminPK, adminKey := sessionKeyPair(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	return &Server{Mesh: mesh.New(st), Public: ParsePublic("tunn.sh")}, room.ID, adminPK
}

// An authorized caller punches a same-edge node: the PunchReq reaches the
// node and the PunchResp comes back as one JSON line on the caller's stdout.
func TestCmdPunchSameEdge(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddMember(room, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey})
	reqs := make(chan proto.PunchReq, 1)
	servePunchNode(sess, proto.PunchResp{OK: true, HostKey: fakeNodeHostKey,
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}}}, reqs)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	caller := &punchSession{pk: adminPK}
	if err := proto.WritePunchLine(&caller.in, proto.PunchReq{Token: "tok", Version: 1,
		Candidates: []proto.Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}}}); err != nil {
		t.Fatal(err)
	}
	if code := s.cmdPunch(caller, []string{"gpu"}); code != 0 {
		t.Fatalf("cmdPunch = %d, stderr %s", code, caller.err.String())
	}
	var resp proto.PunchResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(caller.out.String())), &resp); err != nil {
		t.Fatalf("punch response %q: %v", caller.out.String(), err)
	}
	if !resp.OK || resp.HostKey != fakeNodeHostKey || len(resp.Candidates) != 1 || resp.Candidates[0].Port != 40000 {
		t.Fatalf("PunchResp = %+v", resp)
	}
	select {
	case req := <-reqs:
		if req.Token != "tok" || req.Version != 1 || len(req.Candidates) != 1 || req.Candidates[0].Host != "198.51.100.9" {
			t.Fatalf("node got PunchReq %+v", req)
		}
	case <-time.After(time.Second):
		t.Fatal("node never received the PunchReq")
	}
}

// A caller on one edge punches a node another edge holds: the punch stream is
// spliced through the inter-edge path, and the node's answer still comes back.
func TestCmdPunchCrossEdge(t *testing.T) {
	mr := miniredis.RunT(t)
	addrA, addrB := freeEdgeAddr(t), freeEdgeAddr(t)
	a, b := newRedisServer(t, mr, addrA), newRedisServer(t, mr, addrB)
	adminPK, adminKey := sessionKeyPair(t)
	room, err := a.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	gpuKey := testKey(t)
	if _, err := a.Mesh.AddMember(room.ID, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	sess, _ := connectNodeTunnel(t, a, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey})
	reqs := make(chan proto.PunchReq, 1)
	servePunchNode(sess, proto.PunchResp{OK: true, HostKey: fakeNodeHostKey,
		Candidates: []proto.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}}}, reqs)
	waitFor(t, "lease registered", func() bool { return leaseIn(t, mr, gpuKey)["edge_id"] != nil })

	// The caller reaches b; b splices to a.
	caller := &punchSession{pk: adminPK}
	if err := proto.WritePunchLine(&caller.in, proto.PunchReq{Token: "crosstok"}); err != nil {
		t.Fatal(err)
	}
	if code := b.cmdPunch(caller, []string{"gpu"}); code != 0 {
		t.Fatalf("cmdPunch = %d, stderr %s", code, caller.err.String())
	}
	var resp proto.PunchResp
	if err := json.Unmarshal([]byte(strings.TrimSpace(caller.out.String())), &resp); err != nil {
		t.Fatalf("punch response %q: %v", caller.out.String(), err)
	}
	if !resp.OK || resp.HostKey != fakeNodeHostKey {
		t.Fatalf("PunchResp = %+v", resp)
	}
	select {
	case req := <-reqs:
		if req.Token != "crosstok" {
			t.Fatalf("node got PunchReq %+v", req)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("node never received the cross-edge PunchReq")
	}
}

// punch fails cleanly — a non-zero exit and the reason on stderr — for a node
// without StreamPunch (an old client), an offline node, an unauthorized caller
// and a missing argument, so the caller falls back to the relay.
func TestCmdPunchErrors(t *testing.T) {
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddMember(room, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	caller := &punchSession{pk: adminPK}
	if code := s.cmdPunch(caller, []string{"gpu"}); code == 0 {
		t.Fatal("punch of a node without StreamPunch succeeded")
	}
	if !strings.Contains(caller.err.String(), "too old") {
		t.Fatalf("old-node stderr = %q; want the too-old reason", caller.err.String())
	}

	if _, err := s.Mesh.AddMember(room, testKey(t), "cpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	caller.err.Reset()
	if code := s.cmdPunch(caller, []string{"cpu"}); code == 0 {
		t.Fatal("punch of an offline node succeeded")
	}
	if !strings.Contains(caller.err.String(), mesh.ErrOffline.Error()) {
		t.Fatalf("offline stderr = %q", caller.err.String())
	}

	strangerPK, _ := sessionKeyPair(t)
	stranger := &punchSession{pk: strangerPK}
	if code := s.cmdPunch(stranger, []string{"gpu"}); code == 0 {
		t.Fatal("punch by a key in no room succeeded")
	}
	if !strings.Contains(stranger.err.String(), mesh.ErrDenied.Error()) {
		t.Fatalf("denied stderr = %q", stranger.err.String())
	}

	if code := s.cmdPunch(caller, nil); code != 2 {
		t.Fatalf("punch with no args = %d, want 2", code)
	}
}

// A node that accepts the punch stream and never answers does not pin it: the
// exchange is bounded by punchTimeout, which tears the node stream down.
func TestCmdPunchTimeoutCleanup(t *testing.T) {
	old := punchTimeout
	punchTimeout = 100 * time.Millisecond
	defer func() { punchTimeout = old }()

	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddMember(room, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey})

	tornDown := make(chan struct{})
	go func() {
		st, err := sess.AcceptStream()
		if err != nil {
			close(tornDown)
			return
		}
		if _, err := proto.ReadStreamHeader(st); err != nil {
			st.Close()
			close(tornDown)
			return
		}
		_, _ = io.Copy(io.Discard, st) // read the PunchReq, never answer
		close(tornDown)
	}()
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	caller := &punchSession{pk: adminPK}
	if err := proto.WritePunchLine(&caller.in, proto.PunchReq{Token: "tok"}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if code := s.cmdPunch(caller, []string{"gpu"}); code != 0 {
		t.Fatalf("cmdPunch = %d, stderr %s", code, caller.err.String())
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("cmdPunch blocked %v; want it bounded by punchTimeout", d)
	}
	select {
	case <-tornDown:
	case <-time.After(time.Second):
		t.Fatal("the node's punch stream was not torn down on timeout")
	}
}

// cmdPunch reads the caller's PunchReq raw and bounded: a line longer than
// maxPunchLine is refused at once, before the node is reached, and a caller that
// never writes is bounded by punchTimeout, so neither pins the command.
func TestCmdPunchRequestLineBounds(t *testing.T) {
	s, room, adminPK := punchServer(t)
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddMember(room, gpuKey, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey})
	servePunchNode(sess, proto.PunchResp{OK: true, HostKey: fakeNodeHostKey}, nil)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	// A line with no newline within maxPunchLine is refused before the node.
	oversized := &punchSession{pk: adminPK}
	oversized.in.WriteString(strings.Repeat("x", 9000))
	start := time.Now()
	if code := s.cmdPunch(oversized, []string{"gpu"}); code == 0 {
		t.Fatal("punch with an oversized request line succeeded")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("oversized request line took %v; want an immediate refusal", d)
	}
	if !strings.Contains(oversized.err.String(), "too long") {
		t.Fatalf("oversized stderr = %q; want the line-too-long reason", oversized.err.String())
	}

	// A caller that never writes is bounded by punchTimeout.
	old := punchTimeout
	punchTimeout = 100 * time.Millisecond
	defer func() { punchTimeout = old }()
	silent := &silentPunchSession{punchSession: punchSession{pk: adminPK}, closed: make(chan struct{})}
	start = time.Now()
	if code := s.cmdPunch(silent, []string{"gpu"}); code == 0 {
		t.Fatal("punch with a silent caller succeeded")
	}
	if d := time.Since(start); d < punchTimeout || d > punchTimeout+2*time.Second {
		t.Fatalf("silent caller took %v; want it bounded by punchTimeout (%v)", d, punchTimeout)
	}
	if !strings.Contains(silent.err.String(), "timed out") {
		t.Fatalf("silent stderr = %q; want the timeout reason", silent.err.String())
	}
}
