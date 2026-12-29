package server

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"charm.land/ssh"
	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/metrics"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

func writeSignalReq(t *testing.T, s *testSSHSession, req proto.SignalReq) {
	t.Helper()
	if err := proto.WriteSignalReq(&s.in, req); err != nil {
		t.Fatal(err)
	}
}

func readSignalResps(t *testing.T, s *testSSHSession) []proto.SignalResp {
	t.Helper()
	var out []proto.SignalResp
	r := bytes.NewReader(s.out.Bytes())
	for {
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(r, &resp); err != nil {
			break
		}
		out = append(out, resp)
	}
	return out
}

func (s *Server) handleSignalCollect(ctx context.Context, key, ip string, req proto.SignalReq) []proto.SignalResp {
	var out []proto.SignalResp
	s.handleSignal(ctx, key, ip, req, func(resp proto.SignalResp) error {
		out = append(out, resp)
		return nil
	})
	return out
}

func (s *Server) handleSignalOne(ctx context.Context, key, ip string, req proto.SignalReq) proto.SignalResp {
	resps := s.handleSignalCollect(ctx, key, ip, req)
	if len(resps) == 0 {
		return proto.SignalResp{}
	}
	return resps[len(resps)-1]
}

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

// punchServer is a thin alias around newLocalMeshServer for punch/relay/diag tests.
func punchServer(t *testing.T) (*Server, string, ssh.PublicKey) {
	t.Helper()
	s, room, pk, _ := newLocalMeshServer(t)
	return s, room, pk
}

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

// serveBarrierPunchNode accepts StreamPunch streams on sess and holds every
// response until want punches are concurrently in flight at the node. This
// deterministically proves server-side concurrency without wall-clock sleeps
// or timing thresholds that flake under CI load.
func serveBarrierPunchNode(sess *yamux.Session, want int) {
	var arrived atomic.Int32
	release := make(chan struct{})
	go func() {
		for {
			st, err := sess.AcceptStream()
			if err != nil {
				return
			}
			go func(st net.Conn) {
				defer st.Close()
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamPunch {
					return
				}
				var req link.PunchReq
				if err := proto.ReadPunchLine(st, &req); err != nil {
					return
				}
				if arrived.Add(1) == int32(want) {
					close(release)
				}
				select {
				case <-release:
				case <-sess.CloseChan():
					return
				}
				_ = proto.WritePunchLine(st, link.PunchResp{OK: true, HostKey: fakeNodeHostKey})
			}(st)
		}
	}()
}

// ── Resolve ────────────────────────────────────────────────────────────────

func TestResolveInfo(t *testing.T) {
	t.Parallel()
	s, roomID, _, adminKey := newLocalMeshServer(t)
	gpuKey, boxKey := testKey(t), testKey(t)
	mustAddNode(t, s, roomID, gpuKey, "gpu")
	mustAddNode(t, s, roomID, boxKey, "box")
	mustAddNode(t, s, roomID, testKey(t), "cpu") // offline

	connectNodeHello(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch},
		HostKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGpuHostKeyForTests", NAT: "cone",
		Candidates: []link.Candidate{{Type: "host", Host: "192.168.1.20", Port: 2222}},
	})
	connectNodeHello(t, s, boxKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "nodes online", func() bool { return len(s.Mesh.Online(roomID)) == 2 })

	resolve := func(key, target string) proto.SignalResp {
		return s.handleSignalOne(t.Context(), key, "", proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: target})
	}

	resp := resolve(adminKey, "gpu")
	if !resp.OK {
		t.Fatalf("resolve gpu = %+v", resp)
	}
	var out resolveOutput
	if err := json.Unmarshal(resp.Payload, &out); err != nil {
		t.Fatal(err)
	}
	if out.Name != "gpu" || out.HostKey != "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGpuHostKeyForTests" ||
		out.NAT != "cone" || len(out.Streams) != 2 || out.Streams[0] != proto.StreamSSH || out.Streams[1] != proto.StreamPunch ||
		len(out.Candidates) != 1 || out.Candidates[0] != (link.Candidate{Type: "host", Host: "192.168.1.20", Port: 2222}) {
		t.Fatalf("resolve gpu = %+v", out)
	}
	if r := resolve(adminKey, "gpu.tunn"); !r.OK || !strings.Contains(string(r.Payload), `"name":"gpu"`) || !strings.Contains(string(r.Payload), `192.168.1.20`) {
		t.Fatalf("suffixed resolve = %+v", r)
	}
	wantBox := `{"name":"box","candidates":[],"streams":["ssh"],"caller_fp":"` + store.KeyFingerprint(adminKey) + `"}`
	if r := resolve(adminKey, "box"); !r.OK || string(r.Payload) != wantBox {
		t.Fatalf("box resolve = %+v, payload = %s, want %s", r, r.Payload, wantBox)
	}

	for _, tc := range []struct {
		name, key, target, wantCode, wantSub string
	}{
		{"legacy_plus_1", adminKey, "tunn.sh+gpu", link.ErrCodeBadTarget, ""},
		{"legacy_plus_2", adminKey, "node+gpu", link.ErrCodeBadTarget, ""},
		{"empty_target", adminKey, "", link.ErrCodeBadTarget, ""},
		{"self_resolve", gpuKey, "gpu", "", mesh.ErrDenied.Error()},
		{"stranger", testKey(t), "gpu", link.ErrCodeDenied, ""},
		{"offline", adminKey, "cpu", "", mesh.ErrOffline.Error()},
		{"unknown", adminKey, "nope", "", mesh.ErrUnknownNode.Error()},
	} {
		r := resolve(tc.key, tc.target)
		if r.OK || (tc.wantCode != "" && r.Code != tc.wantCode) || (tc.wantSub != "" && !strings.Contains(r.Error, tc.wantSub)) {
			t.Errorf("%s: resolve(%q) = %+v, want code=%q errSub=%q", tc.name, tc.target, r, tc.wantCode, tc.wantSub)
		}
	}
}

// ── Punch ──────────────────────────────────────────────────────────────────

func TestPunchSameEdgeAndCrossEdge(t *testing.T) {
	t.Parallel()

	t.Run("same_edge", func(t *testing.T) {
		t.Parallel()
		s, room, _, adminKey := newLocalMeshServer(t)
		s.metrics = metrics.New("")
		gpuKey := testKey(t)
		mustAddNode(t, s, room, gpuKey, "gpu")
		sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
			Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey,
		})
		reqs := make(chan link.PunchReq, 1)
		servePunchNode(sess, link.PunchResp{
			OK: true, HostKey: fakeNodeHostKey, Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}},
		}, reqs)
		waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

		payload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1, Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}}})
		sigResp := s.handleSignalOne(t.Context(), adminKey, "", proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: payload})
		if !sigResp.OK {
			t.Fatalf("signal punch = %+v", sigResp)
		}
		var resp link.PunchResp
		if err := json.Unmarshal(sigResp.Payload, &resp); err != nil || !resp.OK || resp.HostKey != fakeNodeHostKey || len(resp.Candidates) != 1 || resp.Candidates[0].Port != 40000 {
			t.Fatalf("PunchResp = (%+v, %v)", resp, err)
		}
		select {
		case req := <-reqs:
			if req.Token != "tok" || req.Version != 1 || len(req.Candidates) != 1 || req.Candidates[0].Host != "198.51.100.9" {
				t.Fatalf("node got PunchReq %+v", req)
			}
		case <-time.After(time.Second):
			t.Fatal("node never received PunchReq")
		}
	})

	t.Run("cross_edge", func(t *testing.T) {
		t.Parallel()
		mr := miniredis.RunT(t)
		a, b := newRedisServer(t, mr, freeEdgeAddr(t)), newRedisServer(t, mr, freeEdgeAddr(t))
		adminKey, gpuKey := testKey(t), testKey(t)
		room := mustCreateRoom(t, a, adminKey)
		mustAddNode(t, a, room.ID, gpuKey, "gpu")
		sess, _ := connectNodeTunnel(t, a, gpuKey, proto.Msg{
			Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey,
		})
		reqs := make(chan link.PunchReq, 1)
		servePunchNode(sess, link.PunchResp{
			OK: true, HostKey: fakeNodeHostKey, Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}},
		}, reqs)
		waitFor(t, "lease registered", func() bool { return leaseIn(t, mr, gpuKey)["edge_id"] != nil })

		payload, _ := json.Marshal(link.PunchReq{Token: "crosstok"})
		sigResp := b.handleSignalOne(t.Context(), adminKey, "", proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: payload})
		if !sigResp.OK {
			t.Fatalf("cross-edge signal punch = %+v", sigResp)
		}
		var resp link.PunchResp
		if err := json.Unmarshal(sigResp.Payload, &resp); err != nil || !resp.OK || resp.HostKey != fakeNodeHostKey {
			t.Fatalf("cross-edge PunchResp = (%+v, %v)", resp, err)
		}
		select {
		case req := <-reqs:
			if req.Token != "crosstok" {
				t.Fatalf("node got PunchReq %+v", req)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("node never received cross-edge PunchReq")
		}
	})
}

func TestPunchErrors(t *testing.T) {
	t.Parallel()
	s, room, _, adminKey := newLocalMeshServer(t)
	s.metrics = metrics.New("")
	gpuKey := testKey(t)
	mustAddNode(t, s, room, gpuKey, "gpu")
	mustAddNode(t, s, room, testKey(t), "cpu")
	connectNodeTunnel(t, s, gpuKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	payload, _ := json.Marshal(link.PunchReq{Token: "tok"})
	for _, tc := range []struct {
		name, key, target, wantCode, wantSub string
	}{
		{"old_node", adminKey, "gpu", link.ErrCodeUnsupported, "too old"},
		{"offline", adminKey, "cpu", link.ErrCodeOffline, mesh.ErrOffline.Error()},
		{"stranger", testKey(t), "gpu", link.ErrCodeDenied, mesh.ErrDenied.Error()},
		{"empty_target", adminKey, "", link.ErrCodeBadTarget, ""},
	} {
		r := s.handleSignalOne(t.Context(), tc.key, "", proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: tc.target, Payload: payload})
		if r.OK || r.Code != tc.wantCode || (tc.wantSub != "" && !strings.Contains(r.Error, tc.wantSub)) {
			t.Errorf("%s: punch = %+v, want code=%q errSub=%q", tc.name, r, tc.wantCode, tc.wantSub)
		}
	}
}

// Not t.Parallel(): mutates package-level punchTimeout.
func TestPunchTimeoutCleanup(t *testing.T) {
	old := punchTimeout
	punchTimeout = 100 * time.Millisecond
	defer func() { punchTimeout = old }()

	s, room, _, adminKey := newLocalMeshServer(t)
	s.metrics = metrics.New("")
	gpuKey := testKey(t)
	mustAddNode(t, s, room, gpuKey, "gpu")
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey,
	})

	tornDown := make(chan struct{})
	go func() {
		defer close(tornDown)
		st, err := sess.AcceptStream()
		if err != nil {
			return
		}
		if _, err := proto.ReadStreamHeader(st); err != nil {
			st.Close()
			return
		}
		_, _ = io.Copy(io.Discard, st)
	}()
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	payload, _ := json.Marshal(link.PunchReq{Token: "tok"})
	start := time.Now()
	if r := s.handleSignalOne(t.Context(), adminKey, "", proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: payload}); r.OK {
		t.Fatalf("signal punch on timeout = %+v, want error", r)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("punchExchange blocked %v; want bounded by punchTimeout", d)
	}
	if got := gatherMetricValue(t, s, "tunn_signal_total", map[string]string{"op": "punch", "result": "timeout"}); got != 1 {
		t.Fatalf("tunn_signal_total{punch,timeout} = %v, want 1", got)
	}
	select {
	case <-tornDown:
	case <-time.After(time.Second):
		t.Fatal("node punch stream not torn down on timeout")
	}
}

func TestSignalPunchAbortsOnContextCancel(t *testing.T) {
	t.Parallel()
	s, room, _, adminKey := newLocalMeshServer(t)
	s.metrics = metrics.New("")
	gpuKey := testKey(t)
	mustAddNode(t, s, room, gpuKey, "gpu")
	sess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey,
	})

	streamAccepted, streamClosed := make(chan struct{}), make(chan struct{})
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
		_, _ = io.Copy(io.Discard, st)
	}()
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	ctx, cancel := context.WithCancel(t.Context())
	payload, _ := json.Marshal(link.PunchReq{Token: "tok-cancel"})
	errCh := make(chan proto.SignalResp, 1)
	start := time.Now()
	go func() {
		errCh <- s.handleSignalOne(ctx, adminKey, "", proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: payload})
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
		t.Fatalf("punchExchange took %v after cancel", d)
	}
	select {
	case <-streamClosed:
	case <-time.After(time.Second):
		t.Fatal("node punch stream not closed on ctx cancel")
	}
}

// ── cmdSignal Multiplexing & Error Codes ───────────────────────────────────

func TestCmdSignalMultiplexesErrorsAndEOF(t *testing.T) {
	t.Parallel()
	s, room, adminPK, _ := newLocalMeshServer(t)
	gpuKey := testKey(t)
	mustAddNode(t, s, room, gpuKey, "gpu")
	nodeSess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey,
	})
	serveBarrierPunchNode(nodeSess, 2)
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	caller := &testSSHSession{pk: adminPK}
	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
	relayPayload, _ := json.Marshal(link.RelayReq{})
	for _, req := range []proto.SignalReq{
		{ID: 1, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload},
		{ID: 2, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload},
		{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"},
		{ID: 4, Op: proto.SignalOpRelay, Target: "gpu", Payload: relayPayload},
		{ID: 5, Op: "bogus", Target: "gpu"},
		{ID: 6, Op: proto.SignalOpResolve, Target: "nope"},
	} {
		writeSignalReq(t, caller, req)
	}

	if code := s.cmdSignalWith(context.Background(), caller); code != 0 {
		t.Fatalf("cmdSignal = %d, stderr %s", code, caller.err.String())
	}

	byID := map[uint64]proto.SignalResp{}
	for _, r := range readSignalResps(t, caller) {
		byID[r.ID] = r
	}
	if len(byID) != 6 {
		t.Fatalf("got %d responses, want 6: %+v", len(byID), byID)
	}
	for _, id := range []uint64{1, 2} {
		var pr link.PunchResp
		if r := byID[id]; !r.OK || json.Unmarshal(r.Payload, &pr) != nil || !pr.OK || pr.HostKey != fakeNodeHostKey {
			t.Fatalf("punch %d = %+v", id, r)
		}
	}
	var info proto.ResolveInfo
	if r := byID[3]; !r.OK || json.Unmarshal(r.Payload, &info) != nil || info.Name != "gpu" {
		t.Fatalf("resolve = %+v", r)
	}
	var rr link.RelayResp
	if r := byID[4]; !r.OK || json.Unmarshal(r.Payload, &rr) != nil || rr.OK || !strings.Contains(rr.Error, "no peer relay available") {
		t.Fatalf("relay = %+v", r)
	}
	if r := byID[5]; r.OK || !strings.Contains(r.Error, "unknown signal op") {
		t.Fatalf("unknown op = %+v", r)
	}
	if r := byID[6]; r.OK || r.Code != link.ErrCodeNotFound {
		t.Fatalf("unknown target = %+v, want not_found", r)
	}

	// Empty stdin (immediate EOF) exits 0 cleanly.
	empty := &testSSHSession{pk: adminPK}
	done := make(chan int, 1)
	go func() { done <- s.cmdSignalWith(context.Background(), empty) }()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("cmdSignal EOF = %d, want 0", code)
		}
	case <-time.After(time.Second):
		t.Fatal("cmdSignal did not return on EOF")
	}
}

func TestCmdSignalErrorCodes(t *testing.T) {
	t.Parallel()
	s, room, adminPK, _ := newLocalMeshServer(t)
	mustAddNode(t, s, room, testKey(t), "cpu")
	oldKey := testKey(t)
	mustAddNode(t, s, room, oldKey, "old")
	connectNodeTunnel(t, s, oldKey, proto.Msg{Platform: "linux/amd64", Streams: []string{proto.StreamSSH}})
	waitFor(t, "old online", func() bool { return len(s.Mesh.Online(room)) == 1 })

	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
	relayPayload, _ := json.Marshal(link.RelayReq{})

	caller := &testSSHSession{pk: adminPK}
	for _, req := range []proto.SignalReq{
		{ID: 1, Op: proto.SignalOpResolve, Target: "cpu"},
		{ID: 2, Op: proto.SignalOpResolve, Target: "nope"},
		{ID: 3, Op: proto.SignalOpResolve, Target: "bad name!"},
		{ID: 4, Op: proto.SignalOpPunch, Target: "cpu", Payload: punchPayload},
		{ID: 5, Op: proto.SignalOpPunch, Target: "old", Payload: punchPayload},
		{ID: 6, Op: proto.SignalOpRelay, Target: "old", Payload: relayPayload},
	} {
		writeSignalReq(t, caller, req)
	}
	if code := s.cmdSignalWith(context.Background(), caller); code != 0 {
		t.Fatalf("cmdSignal = %d", code)
	}
	byID := map[uint64]proto.SignalResp{}
	for _, r := range readSignalResps(t, caller) {
		byID[r.ID] = r
	}
	for id, want := range map[uint64]string{
		1: link.ErrCodeOffline, 2: link.ErrCodeNotFound, 3: link.ErrCodeBadTarget,
		4: link.ErrCodeOffline, 5: link.ErrCodeUnsupported,
	} {
		if r := byID[id]; r.OK || r.Code != want {
			t.Errorf("req %d = %+v, want OK=false Code=%q", id, r, want)
		}
	}
	var rr link.RelayResp
	if r := byID[6]; !r.OK || json.Unmarshal(r.Payload, &rr) != nil || rr.OK || rr.Code != link.ErrCodeNoRelay {
		t.Errorf("req 6 = %+v, want RelayResp.Code=%q", r, link.ErrCodeNoRelay)
	}

	// A restricted room member stays admitted to `signal` and receives
	// ErrCodeDenied on disallowed target RPCs.
	restrictedPK, restrictedKey := sessionKeyPair(t)
	if _, err := s.Mesh.AddNodeWithOptions(room, restrictedKey, store.AddNodeOptions{Name: "locked", Restricted: true}); err != nil {
		t.Fatal(err)
	}
	restricted := &testSSHSession{pk: restrictedPK}
	for _, req := range []proto.SignalReq{
		{ID: 1, Op: proto.SignalOpResolve, Target: "old"},
		{ID: 2, Op: proto.SignalOpPunch, Target: "old", Payload: punchPayload},
		{ID: 3, Op: proto.SignalOpRelay, Target: "old", Payload: relayPayload},
	} {
		writeSignalReq(t, restricted, req)
	}
	if code := s.cmdSignalWith(context.Background(), restricted); code != 0 {
		t.Fatalf("restricted cmdSignal = %d", code)
	}
	restrictedResps := readSignalResps(t, restricted)
	if len(restrictedResps) != 3 {
		t.Fatalf("restricted got %d responses, want 3", len(restrictedResps))
	}
	for _, r := range restrictedResps {
		if r.OK || r.Code != link.ErrCodeDenied {
			t.Errorf("restricted req %d = %+v, want denied", r.ID, r)
		}
	}

	// A stranger (key in no room) is rejected immediately at cmdSignal entry
	// with exit 1 and stderr, without accepting any SignalReqs.
	strangerPK, _ := sessionKeyPair(t)
	stranger := &testSSHSession{pk: strangerPK}
	for _, req := range []proto.SignalReq{
		{ID: 1, Op: proto.SignalOpResolve, Target: "old"},
		{ID: 2, Op: proto.SignalOpPunch, Target: "old", Payload: punchPayload},
		{ID: 3, Op: proto.SignalOpRelay, Target: "old", Payload: relayPayload},
	} {
		writeSignalReq(t, stranger, req)
	}
	if code := s.cmdSignalWith(context.Background(), stranger); code != 1 {
		t.Fatalf("stranger cmdSignal = %d, want 1", code)
	}
	if !strings.Contains(stranger.err.String(), "permission denied (this key is not in a room)") {
		t.Fatalf("stranger stderr = %q, want permission denied (this key is not in a room)", stranger.err.String())
	}
	if resps := readSignalResps(t, stranger); len(resps) != 0 {
		t.Fatalf("stranger received %d responses %+v, want 0 (must reject before loop)", len(resps), resps)
	}
}

func TestCmdSignalRejectsUnknownAndUnavailable(t *testing.T) {
	t.Parallel()

	t.Run("ssh_unknown_key_rejected", func(t *testing.T) {
		t.Parallel()
		_, addr := startSSHTestServer(t)
		unknownSigner, _ := mintSigner(t)
		cl := dialSSH(t, addr, unknownSigner)
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("NewSession: %v", err)
		}
		defer sess.Close()
		var stderr bytes.Buffer
		sess.Stderr = &stderr
		if err := sess.Run("signal"); err == nil {
			t.Fatal("unknown key `signal` exited 0, want non-zero")
		}
		if !strings.Contains(stderr.String(), "permission denied (this key is not in a room)") {
			t.Fatalf("unknown key stderr = %q, want not in a room", stderr.String())
		}
	})

	t.Run("serve_signal_stream_unknown_key_closes_immediately", func(t *testing.T) {
		t.Parallel()
		s, _, _, _ := newLocalMeshServer(t)
		clientSide, serverSide := net.Pipe()
		defer clientSide.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.ServeSignalStream(context.Background(), testKey(t), "127.0.0.1", serverSide)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ServeSignalStream did not return immediately for unknown key")
		}
		_ = clientSide.SetReadDeadline(time.Now().Add(time.Second))
		if _, err := clientSide.Read(make([]byte, 1)); err == nil {
			t.Fatal("expected closed stream for unknown key")
		}
	})

	t.Run("store_unavailable_fails_fast", func(t *testing.T) {
		t.Parallel()
		s := &Server{Mesh: mesh.New(unavailableStore{}), Public: ParsePublic("tunn.sh")}
		pk, key := sessionKeyPair(t)
		sess := &testSSHSession{pk: pk}
		if code := s.cmdSignalWith(context.Background(), sess); code != 1 {
			t.Fatalf("cmdSignalWith unavailable = %d, want 1", code)
		}
		if !strings.Contains(sess.err.String(), store.ErrUnavailable.Error()) {
			t.Fatalf("unavailable stderr = %q, want %q", sess.err.String(), store.ErrUnavailable.Error())
		}

		clientSide, serverSide := net.Pipe()
		defer clientSide.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			s.ServeSignalStream(context.Background(), key, "127.0.0.1", serverSide)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("ServeSignalStream did not fail fast on store.ErrUnavailable")
		}
	})
}

func TestCmdSignalClosedOnRevocationAndKeyRotation(t *testing.T) {
	t.Parallel()
	s, addr := startSSHTestServer(t)

	adminSigner, adminKey := mintSigner(t)
	devSigner, devKey := mintSigner(t)
	nodeSigner, nodeKey := mintSigner(t)
	rotSigner, rotKey := mintSigner(t)
	dualSigner, dualKey := mintSigner(t)
	gpuKey := testKey(t)

	room := mustCreateRoom(t, s, adminKey)
	mustAddDevice(t, s, room.ID, devKey, "dev")
	mustAddDevice(t, s, room.ID, dualKey, "dual")
	mustAddNode(t, s, room.ID, dualKey, "dual-node")
	mustAddNode(t, s, room.ID, nodeKey, "node-a")
	mustAddNode(t, s, room.ID, rotKey, "node-rot")
	mustAddNode(t, s, room.ID, gpuKey, "gpu")
	connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH}, HostKey: fakeNodeHostKey,
	})
	waitFor(t, "gpu online", func() bool { return len(s.Mesh.Online(room.ID)) == 1 })

	type liveSignal struct {
		stdin  io.WriteCloser
		stdout *bufio.Reader
		done   chan error
		close  func()
	}
	startSignal := func(name string, signer gossh.Signer) *liveSignal {
		t.Helper()
		cl := dialSSH(t, addr, signer)
		sess, err := cl.NewSession()
		if err != nil {
			t.Fatalf("%s NewSession: %v", name, err)
		}
		stdin, err := sess.StdinPipe()
		if err != nil {
			t.Fatalf("%s StdinPipe: %v", name, err)
		}
		stdout, err := sess.StdoutPipe()
		if err != nil {
			t.Fatalf("%s StdoutPipe: %v", name, err)
		}
		if err := sess.Start("signal"); err != nil {
			t.Fatalf("%s Start(signal): %v", name, err)
		}
		done := make(chan error, 1)
		go func() { done <- sess.Wait() }()
		ls := &liveSignal{
			stdin:  stdin,
			stdout: bufio.NewReader(stdout),
			done:   done,
			close:  func() { _ = stdin.Close(); _ = sess.Close() },
		}
		t.Cleanup(ls.close)
		// Verify the stream is live and registered.
		if err := proto.WriteSignalReq(ls.stdin, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			t.Fatalf("%s initial resolve write: %v", name, err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(ls.stdout, &resp); err != nil || !resp.OK {
			t.Fatalf("%s initial resolve = (%+v, %v), want OK", name, resp, err)
		}
		return ls
	}
	assertAlive := func(name string, ls *liveSignal, id uint64) {
		t.Helper()
		if err := proto.WriteSignalReq(ls.stdin, proto.SignalReq{ID: id, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			t.Fatalf("%s resolve write: %v", name, err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(ls.stdout, &resp); err != nil || !resp.OK || resp.ID != id {
			t.Fatalf("%s resolve %d = (%+v, %v), want OK", name, id, resp, err)
		}
	}
	assertClosed := func(name string, ls *liveSignal) {
		t.Helper()
		select {
		case <-ls.done:
		case <-time.After(2 * time.Second):
			t.Fatalf("%s signal session was not closed promptly", name)
		}
	}

	adminSig := startSignal("admin", adminSigner)
	devSig := startSignal("dev", devSigner)
	nodeSig := startSignal("node-a", nodeSigner)
	rotSig := startSignal("node-rot", rotSigner)
	dualSig := startSignal("dual", dualSigner)

	// 1. Unrelated room edits must NOT drop any live signal sessions.
	mustAddNode(t, s, room.ID, testKey(t), "temp-node")
	if _, err := s.Mesh.UpdateNode(room.ID, "temp-node", "temp-node-2"); err != nil {
		t.Fatal(err)
	}
	if err := s.Mesh.RemoveNode(room.ID, "temp-node-2"); err != nil {
		t.Fatal(err)
	}
	assertAlive("admin", adminSig, 2)
	assertAlive("dev", devSig, 2)
	assertAlive("node-a", nodeSig, 2)
	assertAlive("node-rot", rotSig, 2)
	assertAlive("dual", dualSig, 2)

	// 2. Rotating a node-only key immediately closes its live signal session.
	if _, err := s.Mesh.RotateNodeKey(room.ID, rotKey, testKey(t)); err != nil {
		t.Fatal(err)
	}
	assertClosed("node-rot", rotSig)
	assertAlive("admin", adminSig, 3)

	// 3. Rotating a dual key's node role keeps its device signal session open.
	if _, err := s.Mesh.RotateNodeKey(room.ID, dualKey, testKey(t)); err != nil {
		t.Fatal(err)
	}
	assertAlive("dual", dualSig, 3)

	// 4. Revoking a node or device immediately closes its live signal session.
	if err := s.Mesh.RemoveNode(room.ID, "node-a"); err != nil {
		t.Fatal(err)
	}
	assertClosed("node-a", nodeSig)

	if err := s.Mesh.RemoveDevice(room.ID, "dev"); err != nil {
		t.Fatal(err)
	}
	assertClosed("dev", devSig)
	assertAlive("admin", adminSig, 4)

	// 5. Closing the room closes all remaining live signal sessions.
	if err := s.Mesh.CloseRoom(room.ID); err != nil {
		t.Fatal(err)
	}
	assertClosed("admin", adminSig)
	assertClosed("dual", dualSig)
}

// ── Node Uplink Signal Streams ─────────────────────────────────────────────

func connectNodeTunnelWithWelcome(t *testing.T, s *Server, key string, hello proto.Msg) (*yamux.Session, proto.Msg, <-chan error) {
	t.Helper()
	a, b := net.Pipe()
	serveDone := make(chan error, 1)
	go func() { serveDone <- s.Mesh.Serve(a, key, "") }()
	ycfg := yamux.DefaultConfig()
	ycfg.LogOutput = io.Discard
	sess, err := yamux.Client(b, ycfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sess.Close(); _ = b.Close() })
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	ctrl := proto.NewConn(st)
	hello.Type, hello.Version = proto.TypeHello, proto.Version
	if err := ctrl.Send(hello); err != nil {
		t.Fatal(err)
	}
	w, err := ctrl.Recv()
	if err != nil || w.Type != proto.TypeWelcome {
		t.Fatalf("welcome = (%+v, %v)", w, err)
	}
	return sess, w, serveDone
}

func setupUplinkPair(t *testing.T, gpuStreams []string, callerRestricted bool) (s *Server, roomID string, gpuSess, callerSess *yamux.Session, welcome proto.Msg, serveDone <-chan error) {
	t.Helper()
	s = newSSHTestServer(t, Config{})
	room := mustCreateRoom(t, s, testKey(t))
	gpuKey := testKey(t)
	mustAddNode(t, s, room.ID, gpuKey, "gpu")
	gpuSess, _ = connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", Streams: gpuStreams, HostKey: fakeNodeHostKey,
	})
	callerKey := testKey(t)
	if _, err := s.Mesh.AddNodeWithOptions(room.ID, callerKey, store.AddNodeOptions{Name: "laptop", Restricted: callerRestricted}); err != nil {
		t.Fatal(err)
	}
	callerSess, welcome, serveDone = connectNodeTunnelWithWelcome(t, s, callerKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH},
	})
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room.ID)) == 2 })
	return s, room.ID, gpuSess, callerSess, welcome, serveDone
}

func openSignalYamuxStream(t *testing.T, sess *yamux.Session, kind string) *yamux.Stream {
	t.Helper()
	st, err := sess.OpenStream()
	if err != nil {
		t.Fatalf("OpenStream(%s): %v", kind, err)
	}
	if err := proto.WriteStreamHeader(st, kind); err != nil {
		_ = st.Close()
		t.Fatalf("WriteStreamHeader(%s): %v", kind, err)
	}
	return st
}

func TestNodeUplinkSignalStream(t *testing.T) {
	t.Parallel()
	_, _, gpuSess, sess, welcome, serveDone := setupUplinkPair(t, []string{proto.StreamSSH, proto.StreamPunch}, false)
	if !welcome.SignalStream {
		t.Fatal("non-restricted node welcome.SignalStream = false, want true")
	}
	serveBarrierPunchNode(gpuSess, 2)

	sigSt := openSignalYamuxStream(t, sess, proto.StreamSignal)
	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
	reqs := []proto.SignalReq{
		{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"},
		{ID: 2, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload},
		{ID: 3, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload},
		{ID: 4, Op: proto.SignalOpResolve, Target: "nope"},
	}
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
	var info proto.ResolveInfo
	if r := byID[1]; !r.OK || json.Unmarshal(r.Payload, &info) != nil || info.Name != "gpu" || info.HostKey != fakeNodeHostKey {
		t.Fatalf("resolve gpu = %+v", r)
	}
	if !byID[2].OK || !byID[3].OK {
		t.Fatalf("punches = (%+v, %+v)", byID[2], byID[3])
	}
	if r := byID[4]; r.OK || r.Code != link.ErrCodeDenied {
		t.Fatalf("resolve nope = %+v, want denied", r)
	}

	_ = sess.Close()
	select {
	case <-serveDone:
	case <-time.After(3 * time.Second):
		t.Fatal("Mesh.Serve did not return cleanly after session close with open signal stream")
	}
}

func TestNodeUplinkSignalStreamRestrictionsAndUnknownKind(t *testing.T) {
	t.Parallel()

	t.Run("restricted_rejected", func(t *testing.T) {
		t.Parallel()
		_, _, _, sess, welcome, _ := setupUplinkPair(t, []string{proto.StreamSSH}, true)
		if welcome.SignalStream {
			t.Fatal("restricted node welcome.SignalStream = true, want false")
		}
		sigSt := openSignalYamuxStream(t, sess, proto.StreamSignal)
		defer sigSt.Close()
		_ = proto.WriteSignalReq(sigSt, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"})
		_ = sigSt.SetReadDeadline(time.Now().Add(2 * time.Second))
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(sigSt, &resp); err == nil {
			t.Fatalf("restricted node got response %+v, want closed", resp)
		}
	})

	t.Run("unknown_stream_kind_closed", func(t *testing.T) {
		t.Parallel()
		_, _, _, sess, welcome, _ := setupUplinkPair(t, []string{proto.StreamSSH}, false)
		if !welcome.SignalStream {
			t.Fatal("welcome.SignalStream = false")
		}
		badSt := openSignalYamuxStream(t, sess, "unknown-kind")
		defer badSt.Close()
		_ = badSt.SetReadDeadline(time.Now().Add(2 * time.Second))
		if n, err := badSt.Read(make([]byte, 1)); err == nil {
			t.Fatalf("unknown stream kind returned %d bytes, want close", n)
		}
		// Session remains healthy for valid StreamSignal.
		sigSt := openSignalYamuxStream(t, sess, proto.StreamSignal)
		defer sigSt.Close()
		if err := proto.WriteSignalReq(sigSt, proto.SignalReq{ID: 7, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			t.Fatal(err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(sigSt, &resp); err != nil || !resp.OK || resp.ID != 7 {
			t.Fatalf("resp = (%+v, %v), want OK ID 7", resp, err)
		}
	})

	t.Run("mid_session_restriction", func(t *testing.T) {
		t.Parallel()
		s, room, _, sess, welcome, _ := setupUplinkPair(t, []string{proto.StreamSSH}, false)
		if !welcome.SignalStream {
			t.Fatal("welcome.SignalStream = false")
		}
		existingSt := openSignalYamuxStream(t, sess, proto.StreamSignal)
		defer existingSt.Close()
		if err := proto.WriteSignalReq(existingSt, proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			t.Fatal(err)
		}
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(existingSt, &resp); err != nil || !resp.OK || resp.ID != 1 {
			t.Fatalf("before restrict = (%+v, %v)", resp, err)
		}

		if _, err := s.Mesh.SetNodeRestricted(room, "laptop", true); err != nil {
			t.Fatal(err)
		}

		// (a) Newly opened StreamSignal is closed.
		newSt := openSignalYamuxStream(t, sess, proto.StreamSignal)
		defer newSt.Close()
		_ = proto.WriteSignalReq(newSt, proto.SignalReq{ID: 2, Op: proto.SignalOpResolve, Target: "gpu"})
		_ = newSt.SetReadDeadline(time.Now().Add(2 * time.Second))
		var newResp proto.SignalResp
		if err := proto.ReadSignalResp(newSt, &newResp); err == nil {
			t.Fatalf("new stream after restrict got %+v, want closed", newResp)
		}

		// (b) Existing stream denies subsequent RPCs with ErrCodeDenied.
		if err := proto.WriteSignalReq(existingSt, proto.SignalReq{ID: 3, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			t.Fatal(err)
		}
		var existingResp proto.SignalResp
		if err := proto.ReadSignalResp(existingSt, &existingResp); err != nil || existingResp.OK || existingResp.Code != link.ErrCodeDenied {
			t.Fatalf("existing stream after restrict = (%+v, %v), want denied", existingResp, err)
		}
	})

	t.Run("concurrency_cap", func(t *testing.T) {
		t.Parallel()
		_, _, _, sess, welcome, _ := setupUplinkPair(t, []string{proto.StreamSSH}, false)
		if !welcome.SignalStream {
			t.Fatal("welcome.SignalStream = false")
		}
		const capStreams = 4
		active := make([]*yamux.Stream, capStreams)
		for i := range capStreams {
			id := uint64(i + 1)
			st := openSignalYamuxStream(t, sess, proto.StreamSignal)
			if err := proto.WriteSignalReq(st, proto.SignalReq{ID: id, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
				t.Fatal(err)
			}
			var r proto.SignalResp
			if err := proto.ReadSignalResp(st, &r); err != nil || !r.OK || r.ID != id {
				t.Fatalf("stream %d = (%+v, %v)", id, r, err)
			}
			active[i] = st
		}
		defer func() {
			for _, st := range active {
				if st != nil {
					_ = st.Close()
				}
			}
		}()

		// 5th concurrent stream rejected without disrupting existing 4.
		excess := openSignalYamuxStream(t, sess, proto.StreamSignal)
		defer excess.Close()
		_ = proto.WriteSignalReq(excess, proto.SignalReq{ID: 99, Op: proto.SignalOpResolve, Target: "gpu"})
		_ = excess.SetReadDeadline(time.Now().Add(2 * time.Second))
		var excessResp proto.SignalResp
		if err := proto.ReadSignalResp(excess, &excessResp); err == nil {
			t.Fatalf("5th stream succeeded: %+v", excessResp)
		}
		if err := proto.WriteSignalReq(active[0], proto.SignalReq{ID: 10, Op: proto.SignalOpResolve, Target: "gpu"}); err != nil {
			t.Fatal(err)
		}
		var resp10 proto.SignalResp
		if err := proto.ReadSignalResp(active[0], &resp10); err != nil || !resp10.OK || resp10.ID != 10 {
			t.Fatalf("active[0] after excess = (%+v, %v)", resp10, err)
		}

		// Closing one frees a slot.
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
			return proto.ReadSignalResp(st, &r) == nil && r.OK && r.ID == 11
		})
	})
}

// ── ServeSignalStream Ping, Cancel & Over-Inflight Queue Cap ───────────────

func TestServeSignalStreamPingCancelAndQueueCap(t *testing.T) {
	t.Parallel()
	s, room, _, adminKey := newLocalMeshServer(t)
	gpuKey := testKey(t)
	mustAddNode(t, s, room, gpuKey, "gpu")
	nodeSess, _ := connectNodeTunnel(t, s, gpuKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey,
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
				defer func() { _ = st.Close(); closedCh <- struct{}{} }()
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
		s.ServeSignalStream(ctx, adminKey, "127.0.0.1", serverSide)
	}()
	t.Cleanup(func() {
		cancel()
		_ = clientSide.Close()
		_ = serverSide.Close()
		<-serveDone
	})

	writeReq := func(req proto.SignalReq) {
		t.Helper()
		if err := proto.WriteSignalReq(clientSide, req); err != nil {
			t.Fatalf("WriteSignalReq(%+v): %v", req, err)
		}
	}
	readResp := func(timeout time.Duration) proto.SignalResp {
		t.Helper()
		_ = clientSide.SetReadDeadline(time.Now().Add(timeout))
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(clientSide, &resp); err != nil {
			t.Fatalf("ReadSignalResp: %v", err)
		}
		return resp
	}

	punchPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})

	// 1. Saturate all maxSignalInflight active slots.
	for i := 1; i <= maxSignalInflight; i++ {
		writeReq(proto.SignalReq{ID: uint64(i), Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	}
	for i := range maxSignalInflight {
		select {
		case <-openedCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for punch stream %d/%d", i+1, maxSignalInflight)
		}
	}

	// Ping answers immediately even when all active slots are full.
	writeReq(proto.SignalReq{ID: 100, Op: proto.SignalOpPing})
	if r := readResp(time.Second); r.ID != 100 || !r.OK {
		t.Fatalf("ping at cap = %+v, want ID=100 OK", r)
	}

	// Cancel active slot 1 -> stream closes promptly and resolve runs immediately.
	writeReq(proto.SignalReq{ID: 1, Op: proto.SignalOpCancel})
	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("canceled punch stream was not closed promptly")
	}
	writeReq(proto.SignalReq{ID: 101, Op: proto.SignalOpResolve, Target: "gpu"})
	if r := readResp(time.Second); r.ID != 101 || !r.OK {
		t.Fatalf("resolve after cancel = %+v, want ID=101 OK", r)
	}

	// Refill the freed active slot, then submit >maxSignalInflight queued requests.
	writeReq(proto.SignalReq{ID: 102, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	select {
	case <-openedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out refilling slot")
	}
	qPunchID := uint64(maxSignalInflight + 1)
	qResolveID := uint64(maxSignalInflight + 2)
	writeReq(proto.SignalReq{ID: qPunchID, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	writeReq(proto.SignalReq{ID: qResolveID, Op: proto.SignalOpResolve, Target: "gpu"})

	// 2. Ping still responds immediately with >maxSignalInflight in flight.
	writeReq(proto.SignalReq{ID: 200, Op: proto.SignalOpPing})
	if r := readResp(time.Second); r.ID != 200 || !r.OK {
		t.Fatalf("ping over inflight = %+v, want ID=200 OK", r)
	}

	// 3. Cancel queued punch + active punch 2 -> queued resolve runs without canceled punch opening a stream.
	writeReq(proto.SignalReq{ID: qPunchID, Op: proto.SignalOpCancel})
	writeReq(proto.SignalReq{ID: 2, Op: proto.SignalOpCancel})
	select {
	case <-closedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("active punch stream 2 was not closed promptly")
	}
	if r := readResp(2 * time.Second); r.ID != qResolveID || !r.OK {
		t.Fatalf("queued resolve = %+v, want ID=%d OK", r, qResolveID)
	}
	select {
	case <-openedCh:
		t.Fatal("canceled queued punch unexpectedly opened a node stream")
	case <-time.After(50 * time.Millisecond):
	}

	// 4. Fill remaining active slot + full queue cap; overflow returns SignalUnavailable without blocking ping.
	writeReq(proto.SignalReq{ID: 300, Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	select {
	case <-openedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out refilling slot for overflow check")
	}
	for i := range maxSignalQueued {
		writeReq(proto.SignalReq{ID: uint64(301 + i), Op: proto.SignalOpPunch, Target: "gpu", Payload: punchPayload})
	}
	writeReq(proto.SignalReq{ID: 900, Op: proto.SignalOpResolve, Target: "gpu"})
	if r := readResp(time.Second); r.ID != 900 || r.OK || r.Error != proto.SignalUnavailable {
		t.Fatalf("overflow = %+v, want ID=900 %q", r, proto.SignalUnavailable)
	}
	writeReq(proto.SignalReq{ID: 901, Op: proto.SignalOpPing})
	if r := readResp(time.Second); r.ID != 901 || !r.OK {
		t.Fatalf("ping at queue cap = %+v, want ID=901 OK", r)
	}
}

// TestServeSignalStreamMalformedAndOversizedPunchAndDuplicateID verifies that
// invalid JSON, empty, or oversized (>8192B serialized) punch responses from a
// misbehaving or restricted node emit a single per-request error frame without
// closing the shared multiplexed signal stream, and that duplicate active
// request IDs return an error frame without overwriting the live cancel handle.
func TestServeSignalStreamMalformedAndOversizedPunchAndDuplicateID(t *testing.T) {
	t.Parallel()
	s, room, _, adminKey := newLocalMeshServer(t)

	badKey := testKey(t)
	if _, err := s.Mesh.AddNodeWithOptions(room, badKey, store.AddNodeOptions{Name: "badnode", Restricted: true}); err != nil {
		t.Fatal(err)
	}
	badSess, _ := connectNodeTunnel(t, s, badKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey,
	})

	goodKey := testKey(t)
	mustAddNode(t, s, room, goodKey, "goodnode")
	goodSess, _ := connectNodeTunnel(t, s, goodKey, proto.Msg{
		Platform: "linux/amd64", Streams: []string{proto.StreamSSH, proto.StreamPunch}, HostKey: fakeNodeHostKey,
	})
	waitFor(t, "both nodes online", func() bool { return len(s.Mesh.Online(room)) == 2 })

	go func() {
		for {
			st, err := badSess.AcceptStream()
			if err != nil {
				return
			}
			go func(st net.Conn) {
				defer st.Close()
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamPunch {
					return
				}
				var req link.PunchReq
				if err := proto.ReadPunchLine(st, &req); err != nil {
					return
				}
				switch req.Token {
				case "invalid-json":
					_, _ = io.WriteString(st, "not-valid-json\n")
				case "empty-line":
					_, _ = io.WriteString(st, "\n")
				case "oversized-wrapped":
					// Valid JSON under 8192 bytes raw, but >8192 once wrapped in SignalResp.
					_, _ = io.WriteString(st, `{"pad":"`+strings.Repeat("x", 8170)+`"}`+"\n")
				case "oversized-raw":
					_, _ = io.WriteString(st, `{"pad":"`+strings.Repeat("y", 8250)+`"}`+"\n")
				}
			}(st)
		}
	}()

	goodGate := make(chan struct{})
	goodStarted := make(chan struct{}, 4)
	goodCanceled := make(chan struct{}, 4)
	go func() {
		for {
			st, err := goodSess.AcceptStream()
			if err != nil {
				return
			}
			go func(st net.Conn) {
				defer st.Close()
				h, err := proto.ReadStreamHeader(st)
				if err != nil || h.Kind != proto.StreamPunch {
					return
				}
				var req link.PunchReq
				if err := proto.ReadPunchLine(st, &req); err != nil {
					return
				}
				goodStarted <- struct{}{}
				if req.Token == "wait-cancel" {
					_, _ = io.Copy(io.Discard, st)
					goodCanceled <- struct{}{}
					return
				}
				<-goodGate
				_, _ = io.WriteString(st, `{"ok":true}`+"\n")
			}(st)
		}
	}()

	clientSide, serverSide := net.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.ServeSignalStream(ctx, adminKey, "127.0.0.1", serverSide)
	}()
	t.Cleanup(func() {
		cancel()
		_ = clientSide.Close()
		_ = serverSide.Close()
		<-done
	})

	writeReq := func(req proto.SignalReq) {
		t.Helper()
		if err := proto.WriteSignalReq(clientSide, req); err != nil {
			t.Fatalf("WriteSignalReq(%+v): %v", req, err)
		}
	}
	readResp := func() proto.SignalResp {
		t.Helper()
		_ = clientSide.SetReadDeadline(time.Now().Add(2 * time.Second))
		var resp proto.SignalResp
		if err := proto.ReadSignalResp(clientSide, &resp); err != nil {
			t.Fatalf("ReadSignalResp: %v", err)
		}
		return resp
	}

	// Start a healthy concurrent punch on goodnode (id=1).
	pGood, _ := json.Marshal(link.PunchReq{Token: "ok", Version: 1})
	writeReq(proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "goodnode", Payload: pGood})
	select {
	case <-goodStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("goodnode punch did not start")
	}

	// Faulty punch responses from badnode must each return a single error frame without closing rw.
	for i, tok := range []string{"invalid-json", "empty-line", "oversized-wrapped", "oversized-raw"} {
		id := uint64(10 + i)
		pBad, _ := json.Marshal(link.PunchReq{Token: tok, Version: 1})
		writeReq(proto.SignalReq{ID: id, Op: proto.SignalOpPunch, Target: "badnode", Payload: pBad})
		r := readResp()
		if r.ID != id || r.OK || r.Error == "" {
			t.Fatalf("case %s: resp = %+v, want ID=%d error frame", tok, r, id)
		}
	}

	// Duplicate active req.ID=1 must return an error frame without breaking req 1.
	writeReq(proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "goodnode"})
	if rDup := readResp(); rDup.ID != 1 || rDup.OK || !strings.Contains(rDup.Error, "duplicate") {
		t.Fatalf("duplicate ID resp = %+v, want duplicate error frame", rDup)
	}

	// Release goodnode punch (id=1): must still complete cleanly.
	close(goodGate)
	if r1 := readResp(); r1.ID != 1 || !r1.OK {
		t.Fatalf("goodnode resp = %+v, want ID=1 OK", r1)
	}

	// Reusing ID=1 after completion succeeds, and duplicate active ID does not break SignalOpCancel.
	pWait, _ := json.Marshal(link.PunchReq{Token: "wait-cancel", Version: 1})
	writeReq(proto.SignalReq{ID: 1, Op: proto.SignalOpPunch, Target: "goodnode", Payload: pWait})
	select {
	case <-goodStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("reused ID=1 punch did not start")
	}
	writeReq(proto.SignalReq{ID: 1, Op: proto.SignalOpResolve, Target: "goodnode"})
	if rDup := readResp(); rDup.ID != 1 || rDup.OK || !strings.Contains(rDup.Error, "duplicate") {
		t.Fatalf("second duplicate ID resp = %+v", rDup)
	}
	writeReq(proto.SignalReq{ID: 1, Op: proto.SignalOpCancel})
	select {
	case <-goodCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("SignalOpCancel failed to cancel active ID=1 after duplicate rejection")
	}

	// Stream remains alive for subsequent requests.
	writeReq(proto.SignalReq{ID: 99, Op: proto.SignalOpResolve, Target: "goodnode"})
	if r99 := readResp(); r99.ID != 99 || !r99.OK {
		t.Fatalf("post-fault resolve = %+v, want ID=99 OK", r99)
	}
}
