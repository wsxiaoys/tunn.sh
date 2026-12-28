package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/hashicorp/yamux"
	gossh "golang.org/x/crypto/ssh"

	"tunn.sh/internal/mesh"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/x/link"
)

type staleLeaseFixture struct {
	mr          *miniredis.Miniredis
	a           *Server // caller edge
	b           *Server // edge named by the stale lease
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
		execUpstreams = map[string]ExecUpstreamSpec{
			"now": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
		}
	}

	a := newSSHTestServer(t, Config{
		RedisURL:      "redis://" + mr.Addr(),
		EdgeAddr:      freeEdgeAddr(t),
		ExecUpstreams: execUpstreams,
	})
	b := newSSHTestServer(t, Config{
		RedisURL: "redis://" + mr.Addr(),
		EdgeAddr: freeEdgeAddr(t),
	})
	addrA := listenSSHTest(t, a, false).Addr().String()

	adminSigner, adminKey := mintSigner(t)
	room, err := a.Mesh.Store.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	_, nodeKey := mintSigner(t)
	nd, err := a.Mesh.EnrollNode(room.ID, nodeKey, store.EnrollNodeOptions{
		ExpectedRev:   room.Rev,
		Name:          "sb-stale",
		Restricted:    true,
		Upstream:      upstreamName,
		SuffixOnClash: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &staleLeaseFixture{
		mr:          mr,
		a:           a,
		b:           b,
		addrA:       addrA,
		room:        room,
		adminSigner: adminSigner,
		adminKey:    adminKey,
		nodeKey:     nodeKey,
		nodeName:    nd.Name,
	}
}

// plantStaleLease connects nodeKey to f.b long enough to capture its real Redis
// lease JSON, disconnects it so f.b drops the tunnel and removes the lease, and
// restores the captured lease into miniredis. Afterward, f.a resolves nodeKey as
// a remote target on f.b, while f.b does not hold it and answers ResultOffline
// to inter-edge splices.
// perturbStaleLeaseEpoch advances a captured lease's epoch monotonically upward
// by incrementing its 16-hex-digit random suffix (carrying into the timestamp
// prefix only when the suffix is MaxUint64). Guaranteeing perturbed > original
// lexicographically ensures an async startup refresh() for the temp node's
// original epoch sees cur.epoch > original and no-ops instead of overwriting
// and rolling back the synthetic stale lease, while any subsequent real node
// attach still gets a strictly newer UnixNano timestamp.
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
	cases := []struct {
		orig string
		want string
	}{
		{"1735386600123456789-0000000000000000", "1735386600123456789-0000000000000001"},
		{"1735386600123456789-0000000000000009", "1735386600123456789-000000000000000a"},
		{"1735386600123456789-000000000000000f", "1735386600123456789-0000000000000010"},
		{"1735386600123456789-123456789abcdef0", "1735386600123456789-123456789abcdef1"},
		{"1735386600123456789-ffffffffffffffff", "1735386600123456790-0000000000000000"},
	}
	for _, tc := range cases {
		raw := fmt.Sprintf(`{"edge_id":"edge-b","epoch":%q}`, tc.orig)
		gotRaw := perturbStaleLeaseEpoch(raw)
		var got struct {
			Epoch string `json:"epoch"`
		}
		if err := json.Unmarshal([]byte(gotRaw), &got); err != nil {
			t.Fatalf("unmarshal(%q): %v", tc.orig, err)
		}
		if got.Epoch != tc.want {
			t.Fatalf("perturb(%q) = %q, want %q", tc.orig, got.Epoch, tc.want)
		}
		if !(got.Epoch > tc.orig) {
			t.Fatalf("perturb(%q) = %q is not strictly greater lexicographically", tc.orig, got.Epoch)
		}
	}
}

func (f *staleLeaseFixture) plantStaleLease(t *testing.T, nodeKey string, streams []string) {
	t.Helper()
	sess, err := connectNodeErr(f.b, nodeKey, proto.Msg{
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  streams,
	})
	if err != nil {
		t.Fatalf("connectNodeErr for stale lease: %v", err)
	}
	leaseKey := "tunn:node:" + nodeKey
	var raw string
	waitFor(t, "initial node lease on b", func() bool {
		raw, _ = f.mr.Get(leaseKey)
		return raw != ""
	})
	if err := sess.Close(); err != nil {
		t.Fatalf("close temp node session: %v", err)
	}
	waitFor(t, "b drops temp node and lease", func() bool {
		return f.b.Mesh.HeldNodes() == 0 && !f.mr.Exists(leaseKey)
	})
	if err := f.mr.Set(leaseKey, perturbStaleLeaseEpoch(raw)); err != nil {
		t.Fatalf("restore stale lease: %v", err)
	}
	f.mr.SetTTL(leaseKey, time.Minute)
	var parsed struct {
		EdgeID string `json:"edge_id"`
	}
	if err := json.Unmarshal([]byte(raw), &parsed); err == nil && parsed.EdgeID != "" {
		edgeKey := "tunn:edge:" + parsed.EdgeID + ":nodes"
		_, _ = f.mr.SAdd(edgeKey, nodeKey)
		f.mr.SetTTL(edgeKey, time.Minute)
	}
	// Clear the :seen key written by sess.Close(): its floored unix-second
	// timestamp makes mesh.offline() append " for 1s" once the subtest crosses
	// a wall-clock second boundary, breaking the exact-equality check against
	// a plain-offline node in TestWakeStaleLeaseNonWakeableAnd501/upstream_501.
	f.mr.Del("tunn:node:" + nodeKey + ":seen")
}

func TestWakeStaleLeaseInterEdgeSplice(t *testing.T) {
	t.Parallel()
	t.Run("direct_tcpip", func(t *testing.T) {
		var (
			mu        sync.Mutex
			calls     int
			gotReq    execRequest
			attachErr error
			attached  []*yamux.Session
			f         *staleLeaseFixture
		)
		t.Cleanup(func() {
			mu.Lock()
			defer mu.Unlock()
			for _, sess := range attached {
				_ = sess.Close()
			}
		})
		f = newStaleLeaseFixture(t, "now", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var req execRequest
			_ = json.Unmarshal(body, &req)
			sess, err := connectNodeErr(f.b, f.nodeKey, proto.Msg{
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
			if err != nil {
				attachErr = err
			} else {
				attached = append(attached, sess)
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		})
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH})

		if got := f.a.Mesh.HeldNodes(); got != 0 {
			t.Fatalf("a.Mesh.HeldNodes() before dial = %d, want 0", got)
		}
		if got := f.b.InterEdge.Streams(); got != 0 {
			t.Fatalf("b.InterEdge.Streams() before dial = %d, want 0", got)
		}

		cl := dialSSH(t, f.addrA, f.adminSigner)
		ch, err := openDirectTCPIP(cl, f.nodeName+".tunn")
		if err != nil {
			t.Fatalf("openDirectTCPIP over stale lease: %v", err)
		}
		defer ch.Close()

		msg := []byte("hello woke over stale lease")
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
		if len(gotReq.Args) != 2 || gotReq.Args[0] != "touch" || gotReq.Args[1] != f.nodeName {
			t.Fatalf("execRequest.Args = %v, want [touch %s]", gotReq.Args, f.nodeName)
		}
		// 1 offline splice against the stale lease + 1 succeeded splice after wake.
		if got := f.b.InterEdge.Streams(); got != 2 {
			t.Fatalf("b.InterEdge.Streams() = %d, want 2 (1 offline stale splice + 1 post-wake splice)", got)
		}
	})

	t.Run("punch", func(t *testing.T) {
		wantResp := link.PunchResp{
			OK:         true,
			HostKey:    fakeNodeHostKey,
			Candidates: []link.Candidate{{Type: "srflx", Host: "203.0.113.7", Port: 40000}},
		}
		var (
			mu        sync.Mutex
			calls     int
			gotReq    execRequest
			attachErr error
			attached  []*yamux.Session
			f         *staleLeaseFixture
		)
		t.Cleanup(func() {
			mu.Lock()
			defer mu.Unlock()
			for _, sess := range attached {
				_ = sess.Close()
			}
		})
		f = newStaleLeaseFixture(t, "now", func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var req execRequest
			_ = json.Unmarshal(body, &req)
			sess, err := connectNodeErr(f.b, f.nodeKey, proto.Msg{
				Platform: "linux/amd64",
				HostKey:  fakeNodeHostKey,
				Streams:  []string{proto.StreamSSH, proto.StreamPunch},
			})
			if err == nil {
				servePunchNode(sess, wantResp, nil)
			}
			mu.Lock()
			calls++
			gotReq = req
			if err != nil {
				attachErr = err
			} else {
				attached = append(attached, sess)
			}
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		})
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH, proto.StreamPunch})

		reqPayload, err := json.Marshal(link.PunchReq{
			Token:      "tok",
			Version:    1,
			Candidates: []link.Candidate{{Type: "srflx", Host: "198.51.100.9", Port: 5000}},
		})
		if err != nil {
			t.Fatal(err)
		}
		line, err := f.a.punchExchange(t.Context(), f.adminKey, f.nodeName, append(reqPayload, '\n'))
		mu.Lock()
		aErr := attachErr
		gotCalls := calls
		gotArgs := gotReq.Args
		mu.Unlock()
		if aErr != nil {
			t.Fatalf("attach node: %v", aErr)
		}
		if err != nil {
			t.Fatalf("punchExchange over stale lease: %v", err)
		}
		if gotCalls != 1 {
			t.Fatalf("upstream POST count = %d, want 1", gotCalls)
		}
		if len(gotArgs) != 2 || gotArgs[0] != "touch" || gotArgs[1] != f.nodeName {
			t.Fatalf("execRequest.Args = %v, want [touch %s]", gotArgs, f.nodeName)
		}
		var gotResp link.PunchResp
		if err := json.Unmarshal(line, &gotResp); err != nil {
			t.Fatalf("unmarshal PunchResp %q: %v", line, err)
		}
		if !gotResp.OK || gotResp.HostKey != wantResp.HostKey || len(gotResp.Candidates) != 1 || gotResp.Candidates[0].Port != 40000 {
			t.Fatalf("PunchResp = %+v, want %+v", gotResp, wantResp)
		}
		if got := f.b.InterEdge.Streams(); got != 2 {
			t.Fatalf("b.InterEdge.Streams() = %d, want 2 (1 offline stale splice + 1 post-wake splice)", got)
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

		cl := dialSSH(t, f.addrA, f.adminSigner)
		_, err := openDirectTCPIP(cl, f.nodeName)
		var oc *gossh.OpenChannelError
		if !errors.As(err, &oc) {
			t.Fatalf("expected OpenChannelError, got %v", err)
		}
		if oc.Reason != gossh.ConnectionFailed || !strings.Contains(oc.Message, mesh.ErrOffline.Error()) {
			t.Fatalf("direct-tcpip reject = (%v, %q), want ConnectionFailed with ErrOffline", oc.Reason, oc.Message)
		}

		// Restore stale lease again and verify punchExchange stays offline with 0 wake POSTs.
		reqPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
		if _, err := f.a.punchExchange(t.Context(), f.adminKey, f.nodeName, append(reqPayload, '\n')); !errors.Is(err, mesh.ErrOffline) {
			t.Fatalf("punchExchange err = %v, want ErrOffline", err)
		}

		if got := calls.Load(); got != 0 {
			t.Fatalf("wake POST count for node without upstream = %d, want 0", got)
		}
		if got := f.b.InterEdge.Streams(); got < 2 {
			t.Fatalf("b.InterEdge.Streams() = %d, want >= 2 (splice path exercised)", got)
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

		// Plain offline node with no upstream to compare the exact reject message.
		_, plainKey := mintSigner(t)
		if _, err := f.a.Mesh.AddNode(f.room.ID, plainKey, "plain-off"); err != nil {
			t.Fatal(err)
		}

		cl := dialSSH(t, f.addrA, f.adminSigner)
		_, errPlain := openDirectTCPIP(cl, "plain-off")
		_, err501 := openDirectTCPIP(cl, f.nodeName)
		var ocPlain, oc501 *gossh.OpenChannelError
		if !errors.As(errPlain, &ocPlain) || !errors.As(err501, &oc501) {
			t.Fatalf("expected OpenChannelError: plain=%v, 501=%v", errPlain, err501)
		}
		wantMsg := strings.ReplaceAll(ocPlain.Message, "plain-off", f.nodeName)
		if ocPlain.Reason != oc501.Reason || oc501.Message != wantMsg {
			t.Fatalf("501 stale-lease reject = (%v, %q), want same as plain offline (%v, %q)",
				oc501.Reason, oc501.Message, ocPlain.Reason, wantMsg)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("wake POST count on 501 direct-tcpip = %d, want 1 (no retry loop)", got)
		}
		if got := f.b.InterEdge.Streams(); got != 1 {
			t.Fatalf("b.InterEdge.Streams() = %d, want 1", got)
		}

		// Also check punchExchange on 501 over the stale lease: unchanged ErrOffline, 1 POST.
		reqPayload, _ := json.Marshal(link.PunchReq{Token: "tok", Version: 1})
		if _, err := f.a.punchExchange(t.Context(), f.adminKey, f.nodeName, append(reqPayload, '\n')); !errors.Is(err, mesh.ErrOffline) {
			t.Fatalf("punchExchange 501 err = %v, want ErrOffline", err)
		}
		if got := calls.Load(); got != 2 {
			t.Fatalf("total wake POST count after punch 501 = %d, want 2", got)
		}
		if got := f.b.InterEdge.Streams(); got != 2 {
			t.Fatalf("b.InterEdge.Streams() after punch 501 = %d, want 2", got)
		}
	})
}

func serverHasOnlineNode(s *Server, roomID, nodeKey string) bool {
	for _, info := range s.Mesh.Online(roomID) {
		if info.Key == nodeKey {
			return true
		}
	}
	return false
}

// plantStaleLeaseOn connects nodeKey to target long enough to capture its real
// Redis lease JSON, disconnects it so target drops the tunnel and removes the
// lease, and restores the captured lease into mr.
func plantStaleLeaseOn(t *testing.T, mr *miniredis.Miniredis, target *Server, nodeKey string, streams []string) {
	t.Helper()
	sess, err := connectNodeErr(target, nodeKey, proto.Msg{
		Platform: "linux/amd64",
		HostKey:  fakeNodeHostKey,
		Streams:  streams,
	})
	if err != nil {
		t.Fatalf("connectNodeErr for stale lease: %v", err)
	}
	leaseKey := "tunn:node:" + nodeKey
	var raw string
	waitFor(t, "initial node lease", func() bool {
		raw, _ = mr.Get(leaseKey)
		return raw != ""
	})
	if err := sess.Close(); err != nil {
		t.Fatalf("close temp node session: %v", err)
	}
	waitFor(t, "target drops temp node and lease", func() bool {
		return target.Mesh.HeldNodes() == 0 && !mr.Exists(leaseKey)
	})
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
}

func TestWakeWaitsForRealReattachOverStalePresence(t *testing.T) {
	t.Parallel()
	newWakerWithStalePresence := func(t *testing.T, handler http.HandlerFunc) (*staleLeaseFixture, *Server) {
		t.Helper()
		f := newStaleLeaseFixture(t, "now", nil)
		f.plantStaleLease(t, f.nodeKey, []string{proto.StreamSSH})

		upstream := httptest.NewServer(handler)
		t.Cleanup(upstream.Close)

		// Start a third edge AFTER the stale lease is planted in miniredis so
		// its subscribe-time resyncPresence deterministically loads the stale
		// lease into its presence view (Online shows the node, while b does
		// not hold it).
		c := newSSHTestServer(t, Config{
			RedisURL: "redis://" + f.mr.Addr(),
			EdgeAddr: freeEdgeAddr(t),
			ExecUpstreams: map[string]ExecUpstreamSpec{
				"now": {URL: upstream.URL, Ticket: true, Caps: []string{ExecCapTouch}},
			},
		})
		waitFor(t, "waker presence view loads stale lease", func() bool {
			return serverHasOnlineNode(c, f.room.ID, f.nodeKey)
		})
		if got := f.b.Mesh.HeldNodes(); got != 0 {
			t.Fatalf("b.Mesh.HeldNodes() = %d, want 0", got)
		}
		if got := c.Mesh.HeldNodes(); got != 0 {
			t.Fatalf("c.Mesh.HeldNodes() = %d, want 0", got)
		}
		return f, c
	}

	t.Run("reattach_remote", func(t *testing.T) {
		var calls atomic.Int32
		postSeen := make(chan struct{}, 1)
		f, c := newWakerWithStalePresence(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			select {
			case postSeen <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		})
		c.wakeTimeout = 3 * time.Second
		staleReg, ok := c.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
		if !ok || staleReg == "" {
			t.Fatalf("stale NodeRegistration = (%q, %v), want non-empty, true", staleReg, ok)
		}

		wakeDone := make(chan error, 1)
		go func() {
			wakeDone <- c.runWake(f.room.ID, f.room.Rev, f.nodeKey, f.nodeName, "now", f.nodeName, c.execUpstreams["now"].URL, staleReg, true)
		}()

		select {
		case <-postSeen:
		case err := <-wakeDone:
			t.Fatalf("runWake returned early before wake POST (calls=%d, err=%v)", calls.Load(), err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for wake POST")
		}

		// Stale presence is still present; runWake must keep waiting until a real attach.
		select {
		case err := <-wakeDone:
			t.Fatalf("runWake returned early on stale presence before real reattach: err=%v", err)
		case <-time.After(150 * time.Millisecond):
		}

		sess, err := connectNodeErr(f.b, f.nodeKey, proto.Msg{
			Platform: "linux/amd64",
			HostKey:  fakeNodeHostKey,
			Streams:  []string{proto.StreamSSH},
		})
		if err != nil {
			t.Fatalf("connectNodeErr on b: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })

		select {
		case err := <-wakeDone:
			if err != nil {
				t.Fatalf("runWake after remote reattach = %v, want nil", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("runWake did not return after node reattached on remote edge")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("wake POST count = %d, want 1", got)
		}
	})

	t.Run("reattach_local", func(t *testing.T) {
		var calls atomic.Int32
		postSeen := make(chan struct{}, 1)
		f, c := newWakerWithStalePresence(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			select {
			case postSeen <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusOK)
		})
		c.wakeTimeout = 3 * time.Second
		staleReg, ok := c.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
		if !ok || staleReg == "" {
			t.Fatalf("stale NodeRegistration = (%q, %v), want non-empty, true", staleReg, ok)
		}

		wakeDone := make(chan error, 1)
		go func() {
			wakeDone <- c.runWake(f.room.ID, f.room.Rev, f.nodeKey, f.nodeName, "now", f.nodeName, c.execUpstreams["now"].URL, staleReg, true)
		}()

		select {
		case <-postSeen:
		case err := <-wakeDone:
			t.Fatalf("runWake returned early before wake POST (calls=%d, err=%v)", calls.Load(), err)
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for wake POST")
		}

		select {
		case err := <-wakeDone:
			t.Fatalf("runWake returned early on stale presence before local reattach: err=%v", err)
		case <-time.After(150 * time.Millisecond):
		}

		sess, err := connectNodeErr(c, f.nodeKey, proto.Msg{
			Platform: "linux/amd64",
			HostKey:  fakeNodeHostKey,
			Streams:  []string{proto.StreamSSH},
		})
		if err != nil {
			t.Fatalf("connectNodeErr on c: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })

		select {
		case err := <-wakeDone:
			if err != nil {
				t.Fatalf("runWake after local reattach = %v, want nil", err)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("runWake did not return after node reattached locally")
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("wake POST count = %d, want 1", got)
		}
	})

	t.Run("never_reattaches_timeout", func(t *testing.T) {
		var calls atomic.Int32
		f, c := newWakerWithStalePresence(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		c.wakeTimeout = 200 * time.Millisecond
		staleReg, ok := c.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
		if !ok || staleReg == "" {
			t.Fatalf("stale NodeRegistration = (%q, %v), want non-empty, true", staleReg, ok)
		}

		err := c.runWake(f.room.ID, f.room.Rev, f.nodeKey, f.nodeName, "now", f.nodeName, c.execUpstreams["now"].URL, staleReg, true)
		want := "tunn.sh: " + f.nodeName + " did not wake in time"
		if err == nil || err.Error() != want {
			t.Fatalf("runWake with stale presence and no reattach = %v, want %q", err, want)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("wake POST count = %d, want 1", got)
		}
	})

	t.Run("stale_lease_naming_self", func(t *testing.T) {
		var calls atomic.Int32
		f := newStaleLeaseFixture(t, "now", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		plantStaleLeaseOn(t, f.mr, f.a, f.nodeKey, []string{proto.StreamSSH})
		f.a.wakeTimeout = 200 * time.Millisecond
		if f.a.Mesh.NodeAttachable(f.room.ID, f.nodeKey) {
			t.Fatal("NodeAttachable for self-naming stale lease = true, want false")
		}

		err := f.a.runWake(f.room.ID, f.room.Rev, f.nodeKey, f.nodeName, "now", f.nodeName, f.a.execUpstreams["now"].URL, "", false)
		want := "tunn.sh: " + f.nodeName + " did not wake in time"
		if err == nil || err.Error() != want {
			t.Fatalf("runWake with self-naming stale lease = %v, want %q", err, want)
		}
		if got := calls.Load(); got != 1 {
			t.Fatalf("wake POST count = %d, want 1", got)
		}
	})

	t.Run("remote_attach_before_wake_no_baseline", func(t *testing.T) {
		var calls atomic.Int32
		f := newStaleLeaseFixture(t, "now", func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		f.a.wakeTimeout = 3 * time.Second

		// Node attaches on remote edge b before runWake runs.
		sess, err := connectNodeErr(f.b, f.nodeKey, proto.Msg{
			Platform: "linux/amd64",
			HostKey:  fakeNodeHostKey,
			Streams:  []string{proto.StreamSSH},
		})
		if err != nil {
			t.Fatalf("connectNodeErr on b: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		waitFor(t, "waker sees remote attach", func() bool {
			_, ok := f.a.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
			return ok && f.a.Mesh.NodeAttachable(f.room.ID, f.nodeKey)
		})

		start := time.Now()
		err = f.a.runWake(f.room.ID, f.room.Rev, f.nodeKey, f.nodeName, "now", f.nodeName, f.a.execUpstreams["now"].URL, "", false)
		if err != nil {
			t.Fatalf("runWake with already-attached remote node = %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("runWake took %v, want prompt return (<500ms)", elapsed)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("wake POST count = %d, want 0", got)
		}
	})

	t.Run("remote_reattach_between_open_and_wake_stale_baseline", func(t *testing.T) {
		var calls atomic.Int32
		f, c := newWakerWithStalePresence(t, func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.WriteHeader(http.StatusOK)
		})
		c.wakeTimeout = 3 * time.Second

		// Capture stale epoch E0 while only the stale lease exists.
		e0, ok := c.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
		if !ok || e0 == "" {
			t.Fatalf("stale NodeRegistration = (%q, %v), want non-empty, true", e0, ok)
		}

		// Node reattaches on remote edge b before wakeIfOffline runs.
		sess, err := connectNodeErr(f.b, f.nodeKey, proto.Msg{
			Platform: "linux/amd64",
			HostKey:  fakeNodeHostKey,
			Streams:  []string{proto.StreamSSH},
		})
		if err != nil {
			t.Fatalf("connectNodeErr on b: %v", err)
		}
		t.Cleanup(func() { _ = sess.Close() })
		waitFor(t, "waker sees newer registration epoch", func() bool {
			reg, ok := c.Mesh.NodeRegistration(f.room.ID, f.nodeKey)
			return ok && reg != e0
		})

		start := time.Now()
		err = c.wakeIfOffline(t.Context(), f.adminKey, f.nodeName, fmt.Errorf("probe: %w", mesh.ErrOffline), e0, true)
		if err != nil {
			t.Fatalf("wakeIfOffline after remote reattach = %v, want nil", err)
		}
		if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
			t.Fatalf("wakeIfOffline took %v, want prompt return (<500ms)", elapsed)
		}
		if got := calls.Load(); got != 0 {
			t.Fatalf("wake POST count = %d, want 0", got)
		}
	})
}
