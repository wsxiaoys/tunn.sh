package mesh

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
	"tunn.sh/internal/testport"
)

// slowLink returns the address of a TCP proxy in front of upstream that delays
// every read by delay in each direction, so a request/response across it costs
// a round trip of 2×delay — a one-way inter-edge link delay, for the RTT-gated
// tests below.
func slowLink(t *testing.T, upstream string, delay time.Duration) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", upstream)
			if err != nil {
				c.Close()
				continue
			}
			go delayedCopy(u, c, delay)
			go delayedCopy(c, u, delay)
		}
	}()
	return ln.Addr().String()
}

// delayedCopy forwards src to dst, releasing each chunk delay after it was read
// (by arrival time, not serially), so back-to-back writes do not accumulate
// delays and the link models a constant one-way latency.
func delayedCopy(dst, src net.Conn, delay time.Duration) {
	type chunk struct {
		b  []byte
		at time.Time
	}
	ch := make(chan chunk, 256)
	go func() {
		buf := make([]byte, 64<<10)
		for {
			n, err := src.Read(buf)
			if n > 0 {
				b := make([]byte, n)
				copy(b, buf[:n])
				ch <- chunk{b, time.Now().Add(delay)}
			}
			if err != nil {
				close(ch)
				return
			}
		}
	}()
	for c := range ch {
		if wait := time.Until(c.at); wait > 0 {
			time.Sleep(wait)
		}
		if _, err := dst.Write(c.b); err != nil {
			return
		}
	}
}

// spliceEdge is an edge of a redis fleet with a real inter-edge listener
// serving its splices, as a server with --edge-addr runs it.
type spliceEdge struct {
	m    *Mesh
	l    *interedge.Listener
	addr string
}

func (f *redisFleet) spliceEdge(t *testing.T, id string) spliceEdge {
	t.Helper()
	var (
		edge atomic.Pointer[Mesh]
		l    *interedge.Listener
		addr string
		err  error
	)
	for range 8 {
		addr = freeLoopback(t)
		l, err = interedge.Listen(addr, id, func(s *yamux.Stream, from string) {
			m := edge.Load()
			if m == nil {
				s.Close()
				return
			}
			_ = s.SetDeadline(time.Now().Add(interedge.OpenTimeout))
			open, err := interedge.ReadOpen(s)
			if err != nil {
				s.Close()
				return
			}
			m.ServeSpliceOpen(s, from, open)
		})
		if err == nil {
			break
		}
		if !isAddrInUseErr(err) {
			t.Fatal(err)
		}
	}
	if err != nil {
		t.Fatalf("interedge.Listen(%s): %v", addr, err)
	}
	m := f.edgeAt(t, id, addr)
	edge.Store(m)
	t.Cleanup(func() { l.Close() })
	return spliceEdge{m: m, l: l, addr: addr}
}

func isAddrInUseErr(err error) bool {
	return testport.IsAddrInUse(err)
}

func freeLoopback(t *testing.T) string {
	t.Helper()
	return testport.FreeTCPAddr(t)
}

// tcpPair is a connected loopback TCP pair: a real half-closable caller.
func tcpPair(t *testing.T) (caller, edge *net.TCPConn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	accepted := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); accepted <- c }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	e := <-accepted
	if e == nil {
		t.Fatal("accept failed")
	}
	t.Cleanup(func() { c.Close(); e.Close() })
	return c.(*net.TCPConn), e.(*net.TCPConn)
}

// nodeStreams hands each stream the fake node accepts, after its header, to
// handle.
func nodeStreams(n *fakeNode, handle func(kind string, st net.Conn)) {
	go func() {
		for {
			st, err := n.sess.AcceptStream()
			if err != nil {
				return
			}
			h, err := proto.ReadStreamHeader(st)
			if err != nil {
				st.Close()
				continue
			}
			go handle(h.Kind, st)
		}
	}()
}

func onlineIn(m *Mesh, room string) NodeInfo {
	if on := m.Online(room); len(on) == 1 {
		return on[0]
	}
	return NodeInfo{}
}

// A caller on edge A reaches a node held by edge B through the splice, with
// one edge's half-close: the caller's EOF reaches the node as a write-close,
// the node's output still drains back, and its EOF ends the caller. The
// bytes are counted at B, which holds the node; A's listener serves nothing.
func TestSpliceRelaysWithHalfClose(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := b.m.AddNode(f.room, key, "gpu"); err != nil {
		t.Fatal(err)
	}
	n := connectLeased(t, b.m, key)
	nodeStreams(n, func(kind string, st net.Conn) {
		got, _ := io.Copy(io.Discard, st) // to the caller's EOF
		fmt.Fprintf(st, "%s %d", kind, got)
		st.Close()
	})

	tg, err := a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || tg.node != nil {
		t.Fatalf("resolve on a: %+v, %v; want a remote target", tg, err)
	}
	st, err := a.m.Open(context.Background(), tg, proto.StreamSSH)
	if err != nil {
		t.Fatal(err)
	}
	caller, edge := tcpPair(t)
	relayed := make(chan struct{})
	go func() { st.Relay(edge, edge.CloseWrite); close(relayed) }()

	// More than both the node tunnel's 256 KB window and the inter-edge
	// 4 MB one, so flow control is exercised end to end.
	payload := make([]byte, 5<<20+7)
	if _, err := caller.Write(payload); err != nil {
		t.Fatal(err)
	}
	caller.CloseWrite()
	caller.SetReadDeadline(time.Now().Add(10 * time.Second))
	out, err := io.ReadAll(caller)
	if want := "ssh " + strconv.Itoa(len(payload)); err != nil || string(out) != want {
		t.Fatalf("node answered %q, %v; want %q", out, err, want)
	}
	caller.Close()
	select {
	case <-relayed:
	case <-time.After(5 * time.Second):
		t.Fatal("relay on a did not end")
	}
	waitFor(t, "bytes counted at b", func() bool {
		info := onlineIn(b.m, f.room)
		return info.BytesIn == int64(len(payload)) && info.BytesOut == int64(len(out)) && info.Streams == 0
	})
	if a.l.Streams() != 0 || b.l.Streams() != 1 {
		t.Fatalf("listener streams a=%d b=%d; want 0 and 1", a.l.Streams(), b.l.Streams())
	}
}

// The local fast path (the caller's edge holds the node) has no inter-edge
// hop: no listener serves a stream.
func TestSpliceLocalFastPathHasNoHop(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := a.m.AddNode(f.room, key, "gpu"); err != nil {
		t.Fatal(err)
	}
	connectLeased(t, a.m, key)
	tg, err := a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || tg.node == nil {
		t.Fatalf("resolve on a: %+v, %v; want local", tg, err)
	}
	st, err := a.m.Open(context.Background(), tg, proto.StreamSSH)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st.node == nil || a.l.Streams() != 0 || b.l.Streams() != 0 {
		t.Fatalf("local open: node %v, listener streams a=%d b=%d; want local and none", st.node != nil, a.l.Streams(), b.l.Streams())
	}
}

// A stale lease: the edge it names answers offline, A reads the
// lease again and retries once when it names another edge, and gives up
// with ErrOffline when it does not. A never deletes a lease it does not hold,
// and an edge it cannot reach is offline at once.
func TestSpliceStaleLease(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b, c := f.spliceEdge(t, "a"), f.spliceEdge(t, "b"), f.spliceEdge(t, "c")
	key := newKey(t)
	if _, err := c.m.AddNode(f.room, key, "gpu"); err != nil {
		t.Fatal(err)
	}
	n := connectLeased(t, c.m, key)
	staleB := nodeLease{EdgeID: "b", EdgeAddr: b.addr, Epoch: "0", Kinds: []string{proto.StreamSSH}}

	// The target A resolved names b, but c holds the node now.
	tg, err := a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil {
		t.Fatal(err)
	}
	tg.lease = &staleB
	st, err := a.m.Open(context.Background(), tg, proto.StreamSSH)
	if err != nil {
		t.Fatalf("open with a stale lease: %v; want the retry to reach c", err)
	}
	st.Close()
	if b.l.Streams() != 1 || c.l.Streams() != 1 {
		t.Fatalf("listener streams b=%d c=%d; want one each", b.l.Streams(), c.l.Streams())
	}

	// The node leaves; a lease naming b is left behind. b answers offline,
	// the re-read names b again: no retry, ErrOffline, the lease untouched.
	n.sess.Close()
	waitFor(t, "lease deleted", func() bool { _, ok := leaseOf(t, a.m, key); return !ok })
	raw, _ := json.Marshal(staleB)
	f.mr.Set(redisNodeKey(key), string(raw))
	tg, err = a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.m.Open(context.Background(), tg, proto.StreamSSH); !errors.Is(err, ErrOffline) {
		t.Fatalf("open with a lease b does not hold: %v; want ErrOffline", err)
	}
	if b.l.Streams() != 2 {
		t.Fatalf("b served %d splices; want 2 (one try for the stale lease)", b.l.Streams())
	}
	if v, _ := f.mr.Get(redisNodeKey(key)); v != string(raw) {
		t.Fatalf("a touched a lease it does not hold: %q", v)
	}

	// A lease naming an edge nothing listens for: offline, not a hang.
	gone := nodeLease{EdgeID: "gone", EdgeAddr: freeLoopback(t), Epoch: "0", Kinds: []string{proto.StreamSSH}}
	raw, _ = json.Marshal(gone)
	f.mr.Set(redisNodeKey(key), string(raw))
	tg, err = a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.m.Open(context.Background(), tg, proto.StreamSSH); !errors.Is(err, ErrOffline) {
		t.Fatalf("open on an unreachable edge: %v; want ErrOffline", err)
	}
}

// B's re-check authorizes a splice from its live cache, which is served from
// RAM: a caller removed on another edge is denied once the removal's
// room.changed is applied on B — the eventual-consistency contract of a
// RAM-served cache — rather than synchronously at the splice.
func TestSpliceRecheckRevalidatesRevision(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key, ops := newKey(t), newKey(t)
	if _, err := b.m.AddNode(f.room, key, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.m.AddDevice(f.room, ops, "ops"); err != nil {
		t.Fatal(err)
	}
	connectLeased(t, b.m, key)
	tg, err := a.m.Resolve(ops, "gpu.tunn")
	if err != nil {
		t.Fatal(err)
	}
	st, err := a.m.Open(context.Background(), tg, proto.StreamSSH) // warms both caches with ops
	if err != nil {
		t.Fatal(err)
	}
	st.Close()

	// Remove ops in Redis directly: a new revision, and no room.changed.
	raw, _ := f.mr.Get(redisRoomKeyForTest(f.room))
	var room store.Room
	if err := json.Unmarshal([]byte(raw), &room); err != nil {
		t.Fatal(err)
	}
	for i, d := range room.Devices {
		if d.Key == ops {
			room.Devices = append(room.Devices[:i], room.Devices[i+1:]...)
			break
		}
	}
	room.Rev++
	b2, _ := json.Marshal(room)
	f.mr.Set(redisRoomKeyForTest(f.room), string(b2))
	f.mr.HSet("tunn:rooms", f.room, strconv.FormatUint(room.Rev, 10))
	f.mr.Del("tunn:key:" + ops)

	if cached, _, _ := b.m.Store.Room(f.room); !hasMember(cached, ops) {
		t.Fatal("b's RAM copy already lost ops; the test needs it stale")
	}
	// b's live cache still lists the caller, so the splice is granted: the
	// re-check reads its own RAM, with no Redis round trip.
	st, err = a.m.Open(context.Background(), tg, proto.StreamSSH)
	if err != nil {
		t.Fatalf("splice before the revocation event reached b: %v; want it granted from b's RAM cache", err)
	}
	st.Close()

	// Deliver the removal's room.changed: b's re-check now finds the caller
	// gone and denies.
	ev, _ := json.Marshal(meshEvent{Type: eventRoomChanged, Edge: "elsewhere", Room: f.room, Rev: room.Rev})
	f.mr.Publish(redisEvents, string(ev))
	waitFor(t, "b applies the revocation", func() bool {
		cached, _, _ := b.m.Store.Room(f.room)
		return !hasMember(cached, ops)
	})
	if _, err := a.m.Open(context.Background(), tg, proto.StreamSSH); !errors.Is(err, ErrDenied) {
		t.Fatalf("splice for a removed caller after its revocation event: %v; want ErrDenied from b's re-check", err)
	}
}

func redisRoomKeyForTest(id string) string { return "tunn:room:" + id }

func hasMember(r store.Room, key string) bool {
	return r.HasKey(key)
}

// hashicorp/yamux v0.1.2 has no stream reset: Close is a FIN that leaves a
// Read blocked on the same stream waiting for the far side's FIN. abort's
// read deadline returns it at once, and the far side still sees the EOF.
// This is why a torn-down splice aborts rather than only closes.
func TestAbortUnblocksYamuxRead(t *testing.T) {
	t.Parallel()
	p1, p2 := net.Pipe()
	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	client, _ := yamux.Client(p1, cfg)
	server, _ := yamux.Server(p2, cfg)
	defer client.Close()
	defer server.Close()
	st, err := client.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	st.Write([]byte("x"))
	far, err := server.AcceptStream()
	if err != nil {
		t.Fatal(err)
	}
	read := make(chan error, 1)
	go func() { _, err := st.Read(make([]byte, 1)); read <- err }()

	st.Close()
	select {
	case err := <-read:
		t.Fatalf("Close returned a blocked Read (%v): yamux changed, revisit abort", err)
	case <-time.After(200 * time.Millisecond):
	}
	abort(st)
	select {
	case err := <-read:
		if !errors.Is(err, yamux.ErrTimeout) {
			t.Fatalf("aborted Read: %v; want the deadline", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("abort did not return the blocked Read")
	}
	far.SetReadDeadline(time.Now().Add(2 * time.Second))
	if b, err := io.ReadAll(far); err != nil || string(b) != "x" {
		t.Fatalf("far side read %q, %v; want the byte then EOF", b, err)
	}
}

// LiveStreams, what a draining edge waits for, counts a spliced session on
// both edges: on B as a stream on the node it holds, on A as spliced out.
// Every way the session ends brings both back to zero, so a leak can never
// hold a draining edge to its bound.
func TestLiveStreamsCountsSplicedSessionOnBothEdges(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := b.m.AddNode(f.room, key, "gpu"); err != nil {
		t.Fatal(err)
	}
	n := connectLeased(t, b.m, key)
	nodeEOF := make(chan struct{}, 4)
	nodeStreams(n, func(_ string, st net.Conn) {
		st.Write([]byte("up"))
		io.Copy(io.Discard, st)
		st.Close()
		nodeEOF <- struct{}{}
	})
	if a.m.HeldNodes() != 0 || b.m.HeldNodes() != 1 {
		t.Fatalf("held nodes a=%d b=%d; want 0 and 1", a.m.HeldNodes(), b.m.HeldNodes())
	}
	live := func(relay func(*Stream, *net.TCPConn)) (caller *net.TCPConn, ended chan struct{}) {
		tg, err := a.m.Resolve(f.admin, "gpu.tunn")
		if err != nil {
			t.Fatal(err)
		}
		st, err := a.m.Open(context.Background(), tg, proto.StreamSSH)
		if err != nil {
			t.Fatal(err)
		}
		ended = make(chan struct{})
		caller, edge := tcpPair(t)
		go func() { relay(st, edge); close(ended) }()
		buf := make([]byte, 2)
		caller.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(caller, buf); err != nil {
			t.Fatal(err)
		}
		waitFor(t, "the session counted on both edges", func() bool {
			return a.m.LiveStreams() == LiveStreams{SplicedOut: 1} && b.m.LiveStreams() == LiveStreams{Local: 1}
		})
		return caller, ended
	}
	idle := func(how string) {
		waitFor(t, how+": no live stream left", func() bool {
			return a.m.LiveStreams().Total() == 0 && b.m.LiveStreams().Total() == 0
		})
	}

	// The caller half-closes: the node's EOF ends the session.
	caller, ended := live(func(st *Stream, e *net.TCPConn) { st.Relay(e, e.CloseWrite) })
	caller.CloseWrite()
	<-ended
	<-nodeEOF
	idle("caller half-close")

	// The caller goes away without a half-close: the node sees EOF, and A's
	// relay ends without waiting for B's FIN.
	caller, ended = live(func(st *Stream, e *net.TCPConn) { st.Relay(e, nil) })
	caller.Close()
	for _, ch := range []chan struct{}{nodeEOF, ended} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("caller gone: the splice did not end")
		}
	}
	idle("caller gone")

	// The node is lost mid-session.
	caller, ended = live(func(st *Stream, e *net.TCPConn) { st.Relay(e, e.CloseWrite) })
	n.sess.Close()
	caller.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := caller.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("caller read after the node was lost: %v; want EOF", err)
	}
	caller.Close() // as ssh does on EOF
	<-ended
	idle("node lost")
	waitFor(t, "b released the node", func() bool { return b.m.HeldNodes() == 0 })
}

// connectPunchNode connects a node advertising StreamPunch to m and waits until
// its lease names m.
func connectPunchNode(t *testing.T, m *Mesh, key, edgeID string) *fakeNode {
	t.Helper()
	n := connectHello(t, m, key, proto.Msg{Type: proto.TypeHello, Platform: "linux/amd64",
		Streams: []string{proto.StreamSSH, proto.StreamPunch}})
	waitFor(t, "lease names "+edgeID, func() bool {
		l, ok := leaseOf(t, m, key)
		return ok && l.EdgeID == edgeID
	})
	return n
}

// A cross-edge StreamPunch whose request is pipelined behind the open
// (OpenWithPayload) pays one inter-edge round trip: the open and the node's
// reply together complete in about one RTT of the inter-edge link, not two.
// The inter-edge link is given a real one-way delay, and the assertion is
// strictly below 1.6×RTT, so writing the payload after ReadResult — the old,
// two-RTT shape — fails this test deterministically.
func TestOpenWithPayloadSavesSpliceRoundTrip(t *testing.T) {
	t.Parallel()
	const delay = 100 * time.Millisecond
	const rtt = 2 * delay

	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := b.m.AddNode(f.room, key, "gpu"); err != nil {
		t.Fatal(err)
	}
	n := connectPunchNode(t, b.m, key, "b")
	nodeStreams(n, func(kind string, st net.Conn) {
		line, err := bufio.NewReader(st).ReadString('\n')
		if err != nil {
			st.Close()
			return
		}
		fmt.Fprintf(st, "%s|%s", kind, line)
		st.Close()
	})

	tg, err := a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || tg.node != nil {
		t.Fatalf("resolve on a: %+v, %v; want a remote target", tg, err)
	}
	// A reaches b only over the delayed link.
	l := *tg.lease
	l.EdgeAddr = slowLink(t, b.addr, delay)
	tg.lease = &l
	// Warm the inter-edge session (dial + hello) outside the measurement, so the
	// timing is the splice's own round trip and not the first-connect handshake.
	if _, err := a.m.peers.Session(context.Background(), l.EdgeAddr); err != nil {
		t.Fatalf("warm inter-edge session: %v", err)
	}

	start := time.Now()
	st, err := a.m.OpenWithPayload(context.Background(), tg, proto.StreamPunch, []byte("punchreq\n"))
	if err != nil {
		t.Fatalf("open with payload: %v", err)
	}
	defer st.Close()
	got := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(st)
		got <- string(out)
	}()
	select {
	case s := <-got:
		took := time.Since(start)
		if s != "punch|punchreq\n" {
			t.Fatalf("node answered %q; want the pipelined payload echoed", s)
		}
		if took >= 8*rtt/5 {
			t.Fatalf("open+reply took %v; want ~1 inter-edge RTT (%v), strictly under 1.6×RTT", took, rtt)
		}
		t.Logf("open+reply took %v (~1 inter-edge RTT %v)", took, rtt)
	case <-time.After(5 * time.Second):
		t.Fatal("no answer from the node through the splice")
	}
}

// OpenWithPayload replays the payload on a stale lease: the edge the lease names
// answers ResultOffline, the lease is read again and now names the edge that
// holds the node, and the retry replays open + payload so the node still gets
// the caller's request and answers it.
func TestOpenWithPayloadReplaysOnStaleLease(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b, c := f.spliceEdge(t, "a"), f.spliceEdge(t, "b"), f.spliceEdge(t, "c")
	key := newKey(t)
	if _, err := c.m.AddNode(f.room, key, "gpu"); err != nil {
		t.Fatal(err)
	}
	n := connectPunchNode(t, c.m, key, "c")
	nodeStreams(n, func(_ string, st net.Conn) {
		line, err := bufio.NewReader(st).ReadString('\n')
		if err != nil {
			st.Close()
			return
		}
		fmt.Fprintf(st, "ok:%s", line)
		st.Close()
	})

	// a's lease names b, but c holds the node: b answers offline.
	stale := nodeLease{EdgeID: "b", EdgeAddr: b.addr, Epoch: "0", Kinds: []string{proto.StreamPunch}}
	tg, err := a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil {
		t.Fatal(err)
	}
	tg.lease = &stale

	st, err := a.m.OpenWithPayload(context.Background(), tg, proto.StreamPunch, []byte("replay\n"))
	if err != nil {
		t.Fatalf("open with payload on a stale lease: %v", err)
	}
	defer st.Close()
	got := make(chan string, 1)
	go func() {
		out, _ := io.ReadAll(st)
		got <- string(out)
	}()
	select {
	case s := <-got:
		if s != "ok:replay\n" {
			t.Fatalf("node answered %q; want the payload replayed to the new holder", s)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no answer after the stale-lease retry")
	}
	if b.l.Streams() != 1 || c.l.Streams() != 1 {
		t.Fatalf("listener streams b=%d c=%d; want one each", b.l.Streams(), c.l.Streams())
	}
}

// TestTargetMetadataLocalAndRemote verifies that Target.NAT(), Target.Region(),
// and Target.Streams() return exact diagnostic metadata in O(1) for both a
// locally held node and a remote-lease node.
func TestTargetMetadataLocalAndRemote(t *testing.T) {
	t.Parallel()

	// Local target via Mesh.Resolve.
	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := New(st)
	m.region = "us-west"

	adminKey := newKey(t)
	nodeKey := newKey(t)
	room, err := st.CreateRoom(adminKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.AddNode(room.ID, nodeKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	n := &Node{
		Room:  room.ID,
		Key:   nodeKey,
		Kinds: []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag},
	}
	n.setNAT("cone")
	m.register(n)
	t.Cleanup(func() { m.unregister(n) })

	localTarget, err := m.Resolve(adminKey, "gpu.tunn")
	if err != nil {
		t.Fatalf("Resolve local: %v", err)
	}
	if localTarget.NAT() != "cone" {
		t.Errorf("local NAT = %q, want cone", localTarget.NAT())
	}
	if localTarget.Region() != "us-west" {
		t.Errorf("local Region = %q, want us-west", localTarget.Region())
	}
	if got := fmt.Sprint(localTarget.Streams()); got != "[ssh punch diag]" {
		t.Errorf("local Streams = %s, want [ssh punch diag]", got)
	}

	// Remote-lease target.
	remoteTarget := &Target{
		host: "gpu.tunn",
		room: room.ID,
		key:  nodeKey,
		lease: &nodeLease{
			EdgeID: "edge-eu",
			Region: "eu-central",
			NAT:    "symmetric",
			Kinds:  []string{proto.StreamSSH, proto.StreamRelay},
		},
	}
	if remoteTarget.NAT() != "symmetric" {
		t.Errorf("remote NAT = %q, want symmetric", remoteTarget.NAT())
	}
	if remoteTarget.Region() != "eu-central" {
		t.Errorf("remote Region = %q, want eu-central", remoteTarget.Region())
	}
	if got := fmt.Sprint(remoteTarget.Streams()); got != "[ssh relay]" {
		t.Errorf("remote Streams = %s, want [ssh relay]", got)
	}
}

// Per-node concurrent data stream cap (MaxNodeDataStreams = 48):
//   - 48 concurrent StreamSSH / StreamSSHResume streams succeed; the 49th fails
//     with ErrTooManyStreams.
//   - Half-close (Close on the underlying stream) does not release the slot
//     until abort tears the stream down.
//   - Stream.Close() and Stream.Relay() teardown both release slots, with or
//     without rate shaping enabled.
//   - Signaling and diagnostic streams (StreamPunch, StreamRelay, StreamDiag)
//     are neither capped nor rate-shaped even when all 48 data slots are full
//     and the node's rate bucket is empty.
func TestNodeDataStreamCapAndExemptions(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		rate  int
		burst int
	}{
		{name: "shaped", rate: 100_000, burst: 8_000},
		{name: "unshaped", rate: 0, burst: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			st, err := store.Open("")
			if err != nil {
				t.Fatal(err)
			}
			m := New(st)
			m.NodeRate, m.NodeBurst = tc.rate, tc.burst
			admin, key := newKey(t), newKey(t)
			room, err := st.CreateRoom(admin)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := m.AddNode(room.ID, key, "gpu"); err != nil {
				t.Fatal(err)
			}
			n := connectHello(t, m, key, proto.Msg{
				Type:     proto.TypeHello,
				Platform: "linux/amd64",
				Streams:  []string{proto.StreamSSH, proto.StreamSSHResume, proto.StreamPunch, proto.StreamRelay, proto.StreamDiag},
			})
			nodeStreams(n, func(kind string, conn net.Conn) {
				defer conn.Close()
				if !isDataStream(kind) {
					// Echo back everything until EOF.
					_, _ = io.Copy(conn, conn)
					return
				}
				_, _ = io.Copy(io.Discard, conn)
			})

			tg, err := m.Resolve(admin, "gpu.tunn")
			if err != nil {
				t.Fatal(err)
			}

			// Open MaxNodeDataStreams mixing StreamSSH and StreamSSHResume.
			streams := make([]*Stream, MaxNodeDataStreams)
			for i := range streams {
				kind := proto.StreamSSH
				if i%2 == 1 {
					kind = proto.StreamSSHResume
				}
				s, err := m.Open(context.Background(), tg, kind)
				if err != nil {
					t.Fatalf("open data stream %d (%s): %v", i, kind, err)
				}
				streams[i] = s
			}
			defer func() {
				for _, s := range streams {
					if s != nil {
						s.Close()
					}
				}
			}()

			// (MaxNodeDataStreams+1)th data stream (both SSH and SSHResume) must fail with ErrTooManyStreams.
			for _, kind := range []string{proto.StreamSSH, proto.StreamSSHResume} {
				if _, err := m.Open(context.Background(), tg, kind); !errors.Is(err, ErrTooManyStreams) {
					t.Fatalf("%dth %s open: %v; want ErrTooManyStreams", MaxNodeDataStreams+1, kind, err)
				}
			}

			// When shaped, empty the node's bucket on stream 0 so we prove
			// non-data streams are unshaped even with an empty bucket.
			if tc.rate > 0 {
				if _, err := streams[0].Write(make([]byte, tc.burst)); err != nil {
					t.Fatal(err)
				}
			}

			// Signaling and diagnostic streams still open and transfer unshaped
			// while all 16 data stream slots are full and the bucket is empty.
			const probeSize = 32_000 // > 4× burst; would take >300ms if shaped
			for _, kind := range []string{proto.StreamPunch, proto.StreamRelay, proto.StreamDiag} {
				start := time.Now()
				s, err := m.Open(context.Background(), tg, kind)
				if err != nil {
					t.Fatalf("open %s at cap: %v; want success", kind, err)
				}
				go func() {
					_, _ = s.Write(make([]byte, probeSize))
					_ = s.st.Close() // FIN so node's echo finishes
				}()
				got, err := io.ReadAll(s)
				s.Close()
				if err != nil || len(got) != probeSize {
					t.Fatalf("%s echo: got %d bytes, %v; want %d", kind, len(got), err, probeSize)
				}
				if d := time.Since(start); d > 200*time.Millisecond {
					t.Fatalf("%s transfer of %d bytes took %s; want unshaped (<200ms)", kind, probeSize, d)
				}
			}

			// Half-close (Close on the underlying trackedStream) does NOT release the slot.
			if err := streams[0].st.Close(); err != nil {
				t.Fatalf("half-close: %v", err)
			}
			if _, err := m.Open(context.Background(), tg, proto.StreamSSH); !errors.Is(err, ErrTooManyStreams) {
				t.Fatalf("open after half-close: %v; want ErrTooManyStreams", err)
			}

			// Stream.Close() calls abort and releases the slot exactly once:
			// a second Close must not double-decrement dataStreams.
			streams[0].Close()
			streams[0].Close()
			streams[0] = nil
			replacement, err := m.Open(context.Background(), tg, proto.StreamSSH)
			if err != nil {
				t.Fatalf("open after Stream.Close: %v", err)
			}
			streams[0] = replacement
			if _, err := m.Open(context.Background(), tg, proto.StreamSSH); !errors.Is(err, ErrTooManyStreams) {
				t.Fatalf("open after double Close + replacement: %v; want ErrTooManyStreams", err)
			}

			// Stream.Relay() teardown releases the slot.
			caller, edge := tcpPair(t)
			relayed := make(chan struct{})
			toRelay := streams[1]
			streams[1] = nil
			go func() { toRelay.Relay(edge, edge.CloseWrite); close(relayed) }()
			caller.Close()
			select {
			case <-relayed:
			case <-time.After(5 * time.Second):
				t.Fatal("relay did not finish")
			}
			s, err := m.Open(context.Background(), tg, proto.StreamSSHResume)
			if err != nil {
				t.Fatalf("open after Stream.Relay teardown: %v", err)
			}
			streams[1] = s
		})
	}
}

// Cross-edge splice propagates ErrTooManyStreams from the holding edge without
// forgetting or evicting the node's lease on the caller's edge.
func TestSpliceTooManyStreamsPropagatesWithoutEvictingLease(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := b.m.AddNode(f.room, key, "gpu"); err != nil {
		t.Fatal(err)
	}
	n := connectLeased(t, b.m, key)
	nodeStreams(n, func(_ string, conn net.Conn) {
		_, _ = io.Copy(io.Discard, conn)
		conn.Close()
	})

	tg, err := a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || tg.node != nil {
		t.Fatalf("resolve on a: %+v, %v; want remote target", tg, err)
	}

	streams := make([]*Stream, MaxNodeDataStreams)
	for i := range streams {
		s, err := a.m.Open(context.Background(), tg, proto.StreamSSH)
		if err != nil {
			t.Fatalf("spliced open %d: %v", i, err)
		}
		streams[i] = s
	}
	defer func() {
		for _, s := range streams {
			if s != nil {
				s.Close()
			}
		}
	}()

	if _, err := a.m.Open(context.Background(), tg, proto.StreamSSH); !errors.Is(err, ErrTooManyStreams) {
		t.Fatalf("%dth spliced open: %v; want ErrTooManyStreams", MaxNodeDataStreams+1, err)
	}
	// The lease must still be known to edge a and intact in Redis.
	if on := a.m.Online(f.room); len(on) != 1 || on[0].Name != "gpu" {
		t.Fatalf("edge a online after ErrTooManyStreams = %+v; want gpu still present", on)
	}
	if _, ok := leaseOf(t, a.m, key); !ok {
		t.Fatal("lease disappeared after ErrTooManyStreams")
	}

	// Closing one spliced stream frees a slot on b so a new open succeeds.
	streams[0].Close()
	streams[0] = nil
	waitFor(t, "slot released on b", func() bool {
		s, err := a.m.Open(context.Background(), tg, proto.StreamSSH)
		if err != nil {
			return false
		}
		streams[0] = s
		return true
	})
}

// A node advertising StreamPunch without StreamRelay (matching --peer-relay=false)
// still accepts StreamRelay streams (for Role "target" signaling) on both local
// and cross-edge splices while Node.Serves(StreamRelay) and Target.Serves(StreamRelay)
// remain false. A legacy node advertising only StreamSSH still fails fast with
// ErrUnsupported / interedge.ResultUnsupported.
func TestStreamRelayAllowedWithStreamPunchOnly(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")

	noRelayKey, legacyKey := newKey(t), newKey(t)
	if _, err := b.m.AddNode(f.room, noRelayKey, "gpu"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.m.AddNode(f.room, legacyKey, "legacy"); err != nil {
		t.Fatal(err)
	}

	noRelayNode := connectHello(t, b.m, noRelayKey, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch, proto.StreamDiag},
	})
	legacyNode := connectHello(t, b.m, legacyKey, proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH},
	})
	waitFor(t, "both leases on b", func() bool {
		l1, ok1 := leaseOf(t, b.m, noRelayKey)
		l2, ok2 := leaseOf(t, b.m, legacyKey)
		return ok1 && l1.EdgeID == "b" && ok2 && l2.EdgeID == "b"
	})
	waitFor(t, "a sees both nodes", func() bool { return len(a.m.Online(f.room)) == 2 })

	nodeStreams(noRelayNode, func(kind string, st net.Conn) {
		line, err := bufio.NewReader(st).ReadString('\n')
		if err != nil {
			st.Close()
			return
		}
		fmt.Fprintf(st, "%s|%s", kind, line)
		st.Close()
	})
	nodeStreams(legacyNode, func(_ string, st net.Conn) {
		st.Close()
	})

	// Local --peer-relay=false target: Serves(StreamRelay) stays false,
	// yet OpenWithPayload(StreamRelay) succeeds.
	localTG, err := b.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || localTG.node == nil {
		t.Fatalf("local resolve gpu: %+v, %v", localTG, err)
	}
	if localTG.Serves(proto.StreamRelay) || localTG.node.Serves(proto.StreamRelay) {
		t.Fatalf("Serves(StreamRelay) = true on punch-only node; want false")
	}
	st, err := b.m.OpenWithPayload(context.Background(), localTG, proto.StreamRelay, []byte("local-target\n"))
	if err != nil {
		t.Fatalf("local OpenWithPayload(StreamRelay): %v", err)
	}
	out, err := io.ReadAll(st)
	st.Close()
	if err != nil || string(out) != "relay|local-target\n" {
		t.Fatalf("local StreamRelay reply = %q, %v; want %q", out, err, "relay|local-target\n")
	}

	// Cross-edge --peer-relay=false target: Serves(StreamRelay) stays false,
	// spliceCheck returns ResultOK, and OpenWithPayload(StreamRelay) succeeds.
	remoteTG, err := a.m.Resolve(f.admin, "gpu.tunn")
	if err != nil || remoteTG.node != nil {
		t.Fatalf("remote resolve gpu: %+v, %v", remoteTG, err)
	}
	if remoteTG.Serves(proto.StreamRelay) {
		t.Fatalf("remote Target.Serves(StreamRelay) = true; want false")
	}
	if _, _, res := b.m.spliceCheck(interedge.Open{
		Room:   f.room,
		Target: noRelayKey,
		Kind:   proto.StreamRelay,
		Caller: f.admin,
	}); res != interedge.ResultOK {
		t.Fatalf("spliceCheck(StreamRelay) on punch-only node = %q; want %q", res, interedge.ResultOK)
	}
	st, err = a.m.OpenWithPayload(context.Background(), remoteTG, proto.StreamRelay, []byte("remote-target\n"))
	if err != nil {
		t.Fatalf("remote OpenWithPayload(StreamRelay): %v", err)
	}
	out, err = io.ReadAll(st)
	st.Close()
	if err != nil || string(out) != "relay|remote-target\n" {
		t.Fatalf("remote StreamRelay reply = %q, %v; want %q", out, err, "relay|remote-target\n")
	}

	// Legacy node advertising only StreamSSH: rejected on local open, remote open,
	// and direct inter-edge spliceCheck.
	localLegacy, err := b.m.Resolve(f.admin, "legacy.tunn")
	if err != nil {
		t.Fatalf("local resolve legacy: %v", err)
	}
	if _, err := b.m.OpenWithPayload(context.Background(), localLegacy, proto.StreamRelay, []byte("x\n")); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("local OpenWithPayload(StreamRelay) on ssh-only node = %v; want ErrUnsupported", err)
	}
	remoteLegacy, err := a.m.Resolve(f.admin, "legacy.tunn")
	if err != nil {
		t.Fatalf("remote resolve legacy: %v", err)
	}
	if _, err := a.m.OpenWithPayload(context.Background(), remoteLegacy, proto.StreamRelay, []byte("x\n")); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("remote OpenWithPayload(StreamRelay) on ssh-only node = %v; want ErrUnsupported", err)
	}
	if _, _, res := b.m.spliceCheck(interedge.Open{
		Room:   f.room,
		Target: legacyKey,
		Kind:   proto.StreamRelay,
		Caller: f.admin,
	}); res != interedge.ResultUnsupported {
		t.Fatalf("spliceCheck(StreamRelay) on ssh-only node = %q; want %q", res, interedge.ResultUnsupported)
	}
}

// A per-stream deadline expiry or caller cancellation on one inter-edge splice
// must only abort that single stream and NEVER close the shared inter-edge
// yamux session: concurrent cross-edge streams stay alive and subsequent opens
// reuse the same pooled session.
func TestSpliceTimeoutDoesNotKillSharedSession(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key1, key2 := newKey(t), newKey(t)
	if _, err := b.m.AddNode(f.room, key1, "healthy"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.m.AddNode(f.room, key2, "stalled"); err != nil {
		t.Fatal(err)
	}
	n1 := connectLeased(t, b.m, key1)
	n2 := connectLeased(t, b.m, key2)

	// Healthy node echoes lines back.
	nodeStreams(n1, func(_ string, st net.Conn) {
		_, _ = io.Copy(st, st)
		_ = st.Close()
	})
	// Wait for leases.
	_, err := a.m.Resolve(f.admin, "healthy.tunn")
	if err != nil {
		t.Fatal(err)
	}

	// Open a live cross-edge stream to healthy node on the shared inter-edge session.
	tg1, err := a.m.Resolve(f.admin, "healthy.tunn")
	if err != nil {
		t.Fatal(err)
	}
	liveSt, err := a.m.Open(context.Background(), tg1, proto.StreamSSH)
	if err != nil {
		t.Fatalf("open healthy stream: %v", err)
	}
	defer liveSt.Close()

	sessBefore, err := a.m.peers.Session(context.Background(), b.addr)
	if err != nil {
		t.Fatalf("get pooled session: %v", err)
	}

	// Verify liveSt works before triggering timeout on a second stream.
	if _, err := liveSt.Write([]byte("before\n")); err != nil {
		t.Fatalf("write before: %v", err)
	}
	buf := make([]byte, 7)
	if _, err := io.ReadFull(liveSt, buf); err != nil || string(buf) != "before\n" {
		t.Fatalf("read before = %q, %v", buf, err)
	}

	// Simulate a second target on a silent/slow inter-edge handler that never writes
	// Result, by replacing b'''s splice behavior via a custom interedge listener whose
	// first stream stays silent (causing ReadResult deadline expiry) while another
	// stream stays active on the exact same yamux session.
	_ = n2
	// Test 1: caller ctx deadline expiry during ReadResult against a silent handler on a shared session.
	stallCh := make(chan struct{})
	defer close(stallCh)
	var handled atomic.Int32
	customLn, err := interedge.Listen(freeLoopback(t), "custom-b", func(st *yamux.Stream, peer string) {
		if handled.Add(1) == 2 {
			// Second stream stalls past caller/stream deadline without sending Result.
			<-stallCh
			abort(st)
			return
		}
		// All other streams answer OK and echo.
		_, err := interedge.ReadOpen(st)
		if err != nil {
			abort(st)
			return
		}
		if err := interedge.WriteResult(st, interedge.ResultOK); err != nil {
			abort(st)
			return
		}
		_, _ = io.Copy(st, st)
		_ = st.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer customLn.Close()

	customLease := nodeLease{EdgeID: "custom-b", EdgeAddr: customLn.Addr().String(), Epoch: "1", Kinds: []string{proto.StreamSSH, proto.StreamPunch}}
	customTG := &Target{host: "custom.tunn", room: f.room, key: key1, caller: f.admin, lease: &customLease}

	// Stream 1: active concurrent control stream on the shared control session.
	s1, err := a.m.Open(context.Background(), customTG, proto.StreamPunch)
	if err != nil {
		t.Fatalf("open stream 1: %v", err)
	}
	defer s1.Close()

	customSessBefore, err := a.m.peers.ControlSession(context.Background(), customLn.Addr().String())
	if err != nil {
		t.Fatalf("pooled custom session: %v", err)
	}

	// Stream 2: stalls in ReadResult until its 80ms deadline expires on the same shared control session.
	timeoutCtx, cancelTimeout := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancelTimeout()
	if _, err := a.m.Open(timeoutCtx, customTG, proto.StreamPunch); err == nil {
		t.Fatal("stalled stream 2 unexpectedly succeeded")
	}

	// Shared session MUST still be open and identical!
	if customSessBefore.IsClosed() {
		t.Fatal("shared inter-edge yamux session was closed by a per-stream timeout")
	}
	customSessAfter, err := a.m.peers.ControlSession(context.Background(), customLn.Addr().String())
	if err != nil {
		t.Fatalf("pooled custom session after timeout: %v", err)
	}
	if customSessAfter != customSessBefore {
		t.Fatal("shared inter-edge session was replaced after per-stream timeout")
	}

	// Concurrent Stream 1 MUST still pass traffic cleanly!
	if _, err := s1.Write([]byte("alive\n")); err != nil {
		t.Fatalf("stream 1 write after stream 2 timeout: %v", err)
	}
	buf2 := make([]byte, 6)
	if _, err := io.ReadFull(s1, buf2); err != nil || string(buf2) != "alive\n" {
		t.Fatalf("stream 1 read after stream 2 timeout = %q, %v; want alive", buf2, err)
	}

	// Stream 3 on the same session still succeeds immediately!
	s3, err := a.m.Open(context.Background(), customTG, proto.StreamPunch)
	if err != nil {
		t.Fatalf("stream 3 after stream 2 timeout: %v", err)
	}
	s3.Close()

	// Also check healthy liveSt on edge B is untouched.
	if _, err := liveSt.Write([]byte("after!\n")); err != nil {
		t.Fatalf("write after: %v", err)
	}
	if _, err := io.ReadFull(liveSt, buf); err != nil || string(buf) != "after!\n" {
		t.Fatalf("read after = %q, %v", buf, err)
	}
	if sessBefore.IsClosed() {
		t.Fatal("edge B pooled session closed unexpectedly")
	}
}

// openNode enforces a bounded write deadline strictly below interedge.OpenTimeout
// so a stalled/half-open node tunnel fails fast cleanly without hanging.
func TestOpenNodeWriteDeadlineFailsFast(t *testing.T) {
	old := nodeOpenTimeout
	nodeOpenTimeout = 80 * time.Millisecond
	defer func() { nodeOpenTimeout = old }()

	st, err := store.Open("")
	if err != nil {
		t.Fatal(err)
	}
	m := New(st)
	admin := newKey(t)
	room, err := m.Store.CreateRoom(admin)
	if err != nil {
		t.Fatal(err)
	}
	nodeKey := newKey(t)
	if _, err := m.AddNode(room.ID, nodeKey, "stalled"); err != nil {
		t.Fatal(err)
	}

	// Create a yamux pair backed by an unbuffered net.Pipe whose peer side stops reading
	// after hello so writes exceeding the stream window block until nodeOpenTimeout.
	p1, p2 := net.Pipe()
	defer p1.Close()
	defer p2.Close()

	serveDone := make(chan error, 1)
	go func() { serveDone <- m.Serve(p1, nodeKey, "") }()

	cfg := yamux.DefaultConfig()
	cfg.LogOutput = io.Discard
	cfg.EnableKeepAlive = false
	// Small window so a modest payload blocks in Write on the server side when peer stops reading.
	cfg.MaxStreamWindowSize = 256 * 1024
	clientSess, err := yamux.Client(p2, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer clientSess.Close()

	ctrl, err := clientSess.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	c := proto.NewConn(ctrl)
	if err := c.Send(proto.Msg{
		Type:     proto.TypeHello,
		Platform: "linux/amd64",
		Streams:  []string{proto.StreamSSH, proto.StreamPunch},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Recv(); err != nil {
		t.Fatal(err)
	}

	waitFor(t, "stalled node online", func() bool { return len(m.Online(room.ID)) == 1 })

	tg, err := m.Resolve(admin, "stalled.tunn")
	if err != nil {
		t.Fatal(err)
	}

	// Write a payload larger than yamux'''s stream window (256 KiB) while clientSess
	// never accepts/reads streams -> st.Write blocks and must trip nodeOpenTimeout.
	bigPayload := make([]byte, 512*1024)
	start := time.Now()
	_, err = m.OpenWithPayload(context.Background(), tg, proto.StreamPunch, bigPayload)
	if !errors.Is(err, ErrOffline) {
		t.Fatalf("OpenWithPayload on stalled node = %v, want ErrOffline", err)
	}
	if d := time.Since(start); d > time.Second {
		t.Fatalf("OpenWithPayload took %v, want bounded by nodeOpenTimeout (%v)", d, nodeOpenTimeout)
	}
}

// Proves inter-edge control streams (StreamPunch, StreamRelay, StreamDiag) use
// the dedicated ControlSession isolated from bulk data sessions (StreamSSH,
// StreamSSHResume).
func TestInterEdgeControlStreamsIsolatedFromBulkDataSessions(t *testing.T) {
	t.Parallel()
	f := newRedisFleet(t)
	a := f.spliceEdge(t, "a")

	// Track which distinct TCP connection (RemoteAddr) each splice stream kind arrives on.
	var (
		mu        sync.Mutex
		kindAddrs = map[string]map[string]bool{}
	)
	ln, err := interedge.Listen(freeLoopback(t), "peer-b", func(st *yamux.Stream, peer string) {
		open, err := interedge.ReadOpen(st)
		if err != nil {
			abort(st)
			return
		}
		mu.Lock()
		if kindAddrs[open.Kind] == nil {
			kindAddrs[open.Kind] = map[string]bool{}
		}
		kindAddrs[open.Kind][st.RemoteAddr().String()] = true
		mu.Unlock()
		if err := interedge.WriteResult(st, interedge.ResultOK); err != nil {
			abort(st)
			return
		}
		_, _ = io.Copy(st, st)
		_ = st.Close()
	})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()

	nodeKey := newKey(t)
	lease := nodeLease{
		EdgeID:   "peer-b",
		EdgeAddr: ln.Addr().String(),
		Epoch:    "1",
		Kinds:    []string{proto.StreamSSH, proto.StreamSSHResume, proto.StreamPunch, proto.StreamRelay, proto.StreamDiag},
	}
	tg := &Target{host: "peer.tunn", room: f.room, key: nodeKey, caller: f.admin, lease: &lease}

	// Open control streams (multiple each) — all must share the 1 dedicated control TCP connection.
	for _, kind := range []string{proto.StreamPunch, proto.StreamRelay, proto.StreamDiag, proto.StreamPunch, proto.StreamRelay} {
		st, err := a.m.Open(context.Background(), tg, kind)
		if err != nil {
			t.Fatalf("Open(%s): %v", kind, err)
		}
		st.Close()
	}

	// Open bulk data streams across all stripes.
	for range interedge.DefaultDataStripes {
		st, err := a.m.Open(context.Background(), tg, proto.StreamSSH)
		if err != nil {
			t.Fatalf("Open(ssh): %v", err)
		}
		st.Close()
	}
	stRes, err := a.m.Open(context.Background(), tg, proto.StreamSSHResume)
	if err != nil {
		t.Fatalf("Open(ssh-resume): %v", err)
	}
	stRes.Close()

	mu.Lock()
	defer mu.Unlock()
	ctrlAddrs := map[string]bool{}
	for _, kind := range []string{proto.StreamPunch, proto.StreamRelay, proto.StreamDiag} {
		for addr := range kindAddrs[kind] {
			ctrlAddrs[addr] = true
		}
	}
	if len(ctrlAddrs) != 1 {
		t.Fatalf("control streams used %d TCP connections (%v), want exactly 1 dedicated control session", len(ctrlAddrs), ctrlAddrs)
	}
	dataAddrs := map[string]bool{}
	for _, kind := range []string{proto.StreamSSH, proto.StreamSSHResume} {
		for addr := range kindAddrs[kind] {
			dataAddrs[addr] = true
		}
	}
	if len(dataAddrs) != interedge.DefaultDataStripes {
		t.Fatalf("data streams used %d TCP connections (%v), want %d stripes", len(dataAddrs), dataAddrs, interedge.DefaultDataStripes)
	}
	for addr := range ctrlAddrs {
		if dataAddrs[addr] {
			t.Fatalf("control session %s was shared with bulk data streams", addr)
		}
	}
}
