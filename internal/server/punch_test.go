package server

import (
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/metrics"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

// servePunchNode answers each punch stream with resp and reports the PunchReq
// it read on reqs (dropped when the test does not read).
func servePunchNode(sess *yamux.Session, resp link.PunchResp, reqs chan<- link.PunchReq) {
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
			var req link.PunchReq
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

// An authorized caller punches a same-edge node over `signal`: the PunchReq
// reaches the node and the PunchResp comes back in SignalResp.Payload.
func TestPunchSameEdge(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	s.metrics = metrics.New("")
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey})
	reqs := make(chan link.PunchReq, 1)
	servePunchNode(sess, link.PunchResp{OK: true, HostKey: fakeNodeHostKey,
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}}}, reqs)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	payload, err := json.Marshal(link.PunchReq{Token: "tok", Version: 1,
		Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}}})
	if err != nil {
		t.Fatal(err)
	}
	sigResp := s.handleSignalOne(t.Context(), store.KeyString(adminPK), "", proto.SignalReq{
		ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: payload,
	})
	if !sigResp.OK {
		t.Fatalf("signal punch = %+v", sigResp)
	}
	var resp link.PunchResp
	if err := json.Unmarshal(sigResp.Payload, &resp); err != nil {
		t.Fatalf("punch response %q: %v", sigResp.Payload, err)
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
func TestPunchCrossEdge(t *testing.T) {
	t.Parallel()
	mr := miniredis.RunT(t)
	addrA, addrB := freeEdgeAddr(t), freeEdgeAddr(t)
	a, b := newRedisServer(t, mr, addrA), newRedisServer(t, mr, addrB)
	_, adminKey := sessionKeyPair(t)
	room, err := a.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	gpuKey := testKey(t)
	if _, err := a.Mesh.AddNode(room.ID, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	sess, _ := connectNodeTunnel(t, a, gpuKey, proto.Msg{Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey})
	reqs := make(chan link.PunchReq, 1)
	servePunchNode(sess, link.PunchResp{OK: true, HostKey: fakeNodeHostKey,
		Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}}}, reqs)
	waitFor(t, "lease registered", func() bool { return leaseIn(t, mr, gpuKey)["edge_id"] != nil })

	// The caller reaches b; b splices to a.
	payload, err := json.Marshal(link.PunchReq{Token: "crosstok"})
	if err != nil {
		t.Fatal(err)
	}
	sigResp := b.handleSignalOne(t.Context(), adminKey, "", proto.SignalReq{
		ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: payload,
	})
	if !sigResp.OK {
		t.Fatalf("signal punch = %+v", sigResp)
	}
	var resp link.PunchResp
	if err := json.Unmarshal(sigResp.Payload, &resp); err != nil {
		t.Fatalf("punch response %q: %v", sigResp.Payload, err)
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

// punch fails cleanly for a node without StreamPunch (an old client), an
// offline node, an unauthorized caller, and an empty target, so the caller
// falls back to the relay.
func TestPunchErrors(t *testing.T) {
	s, room, adminPK := punchServer(t)
	s.metrics = metrics.New("")
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	adminKey := store.KeyString(adminPK)
	payload, _ := json.Marshal(link.PunchReq{Token: "tok"})
	punch := func(key, target string) proto.SignalResp {
		return s.handleSignalOne(t.Context(), key, "", proto.SignalReq{
			ID: 1, Op: proto.SignalOpPunch, Target: target, Payload: payload,
		})
	}

	if r := punch(adminKey, "gpu"); r.OK || !strings.Contains(r.Error, "too old") || r.Code != link.ErrCodeUnsupported {
		t.Fatalf("old-node punch = %+v; want too-old / unsupported", r)
	}

	if _, err := s.Mesh.AddNode(room, testKey(t), "cpu"); err != nil {
		t.Fatal(err)
	}
	if r := punch(adminKey, "cpu"); r.OK || !strings.Contains(r.Error, mesh.ErrOffline.Error()) || r.Code != link.ErrCodeOffline {
		t.Fatalf("offline punch = %+v; want offline", r)
	}

	_, strangerKey := sessionKeyPair(t)
	if r := punch(strangerKey, "gpu"); r.OK || !strings.Contains(r.Error, mesh.ErrDenied.Error()) || r.Code != link.ErrCodeDenied {
		t.Fatalf("stranger punch = %+v; want denied", r)
	}

	if r := punch(adminKey, ""); r.OK || r.Code != link.ErrCodeBadTarget {
		t.Fatalf("empty-target punch = %+v; want bad_target", r)
	}
}

// A node that accepts the punch stream and never answers does not pin it: the
// exchange is bounded by punchTimeout, which tears the node stream down.
func TestPunchTimeoutCleanup(t *testing.T) {
	old := punchTimeout
	punchTimeout = 100 * time.Millisecond
	defer func() { punchTimeout = old }()

	s, room, adminPK := punchServer(t)
	s.metrics = metrics.New("")
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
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

	payload, _ := json.Marshal(link.PunchReq{Token: "tok"})
	start := time.Now()
	if r := s.handleSignalOne(t.Context(), store.KeyString(adminPK), "", proto.SignalReq{
		ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: payload,
	}); r.OK {
		t.Fatalf("signal punch on timeout = %+v, want error", r)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("punchExchange blocked %v; want it bounded by punchTimeout", d)
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "punch", "result": "timeout"}); got != 1 {
		t.Fatalf("tunn_signal_total{punch,timeout} = %v, want 1", got)
	}
	select {
	case <-tornDown:
	case <-time.After(time.Second):
		t.Fatal("the node's punch stream was not torn down on timeout")
	}
}

func TestSignalPunchAbortsOnContextCancel(t *testing.T) {
	t.Parallel()
	s, room, adminPK := punchServer(t)
	s.metrics = metrics.New("")
	gpuKey := testKey(t)
	if _, err := s.Mesh.AddNode(room, gpuKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch},
		HostKey:  fakeNodeHostKey,
	})

	streamAccepted := make(chan struct{})
	streamClosed := make(chan struct{})
	go func() {
		defer close(streamClosed)
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		if _, err := proto.ReadStreamHeader(st); err != nil {
			st.Close()
			return
		}
		close(streamAccepted)
		_, _ = io.Copy(io.Discard, st) // stall until server closes stream on ctx cancel
	}()
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	ctx, cancel := context.WithCancel(t.Context())
	payload, _ := json.Marshal(link.PunchReq{Token: "tok-cancel"})
	errCh := make(chan proto.SignalResp, 1)
	start := time.Now()
	go func() {
		errCh <- s.handleSignalOne(ctx, store.KeyString(adminPK), "", proto.SignalReq{
			ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: payload,
		})
	}()
	select {
	case <-streamAccepted:
	case <-time.After(2 * time.Second):
		cancel()
		t.Fatal("node never received punch stream")
	}
	cancel()

	select {
	case r := <-errCh:
		if r.OK {
			t.Fatalf("handleSignal after cancel = %+v, want error", r)
		}
	case <-time.After(time.Second):
		t.Fatal("punchExchange did not abort promptly on ctx cancel")
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("punchExchange took %v after cancel, want < 1s", d)
	}
	select {
	case <-streamClosed:
	case <-time.After(time.Second):
		t.Fatal("node punch stream was not closed on ctx cancel")
	}
}
