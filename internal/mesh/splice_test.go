package mesh

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/hashicorp/yamux"

	"tunn.sh/internal/interedge"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/store"
)

// spliceEdge is an edge of a redis fleet with a real inter-edge listener
// serving its splices, as a server with --edge-addr runs it.
type spliceEdge struct {
	m    *Mesh
	l    *interedge.Listener
	addr string
}

func (f *redisFleet) spliceEdge(t *testing.T, id string) spliceEdge {
	t.Helper()
	addr := freeLoopback(t)
	m := f.edgeAt(t, id, addr)
	l, err := interedge.Listen(addr, id, m.ServeSplice)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return spliceEdge{m: m, l: l, addr: addr}
}

func freeLoopback(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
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
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := b.m.AddMember(f.room, key, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	n := connectLeased(t, b.m, key)
	nodeStreams(n, func(kind string, st net.Conn) {
		got, _ := io.Copy(io.Discard, st) // to the caller's EOF
		fmt.Fprintf(st, "%s %d", kind, got)
		st.Close()
	})

	tg, err := a.m.Resolve(f.admin, "tunn.sh+gpu")
	if err != nil || tg.node != nil {
		t.Fatalf("resolve on a: %+v, %v; want a remote target", tg, err)
	}
	st, err := a.m.Open(tg, proto.StreamSSH)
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
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := a.m.AddMember(f.room, key, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	connectLeased(t, a.m, key)
	tg, err := a.m.Resolve(f.admin, "tunn.sh+gpu")
	if err != nil || tg.node == nil {
		t.Fatalf("resolve on a: %+v, %v; want local", tg, err)
	}
	st, err := a.m.Open(tg, proto.StreamSSH)
	if err != nil {
		t.Fatal(err)
	}
	st.Close()
	if st.node == nil || a.l.Streams() != 0 || b.l.Streams() != 0 {
		t.Fatalf("local open: node %v, listener streams a=%d b=%d; want local and none", st.node != nil, a.l.Streams(), b.l.Streams())
	}
}

// A stale lease (M11-D7): the edge it names answers offline, A reads the
// lease again and retries once when it names another edge, and gives up
// with ErrOffline when it does not. A never deletes a lease it does not hold,
// and an edge it cannot reach is offline at once.
func TestSpliceStaleLease(t *testing.T) {
	f := newRedisFleet(t)
	a, b, c := f.spliceEdge(t, "a"), f.spliceEdge(t, "b"), f.spliceEdge(t, "c")
	key := newKey(t)
	if _, err := c.m.AddMember(f.room, key, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	n := connectLeased(t, c.m, key)
	staleB := nodeLease{EdgeID: "b", EdgeAddr: b.addr, Epoch: "0", Kinds: []string{proto.StreamSSH}}

	// The target A resolved names b, but c holds the node now.
	tg, err := a.m.Resolve(f.admin, "tunn.sh+gpu")
	if err != nil {
		t.Fatal(err)
	}
	tg.lease = &staleB
	st, err := a.m.Open(tg, proto.StreamSSH)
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
	tg, err = a.m.Resolve(f.admin, "tunn.sh+gpu")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.m.Open(tg, proto.StreamSSH); !errors.Is(err, ErrOffline) {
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
	tg, err = a.m.Resolve(f.admin, "tunn.sh+gpu")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.m.Open(tg, proto.StreamSSH); !errors.Is(err, ErrOffline) {
		t.Fatalf("open on an unreachable edge: %v; want ErrOffline", err)
	}
}

// B's re-check revalidates the room's revision (M11-D9, M11-D18): a caller
// removed behind B's cache, with no event delivered, is denied by B although
// B's RAM copy of the room still lists it.
func TestSpliceRecheckRevalidatesRevision(t *testing.T) {
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key, ops := newKey(t), newKey(t)
	if _, err := b.m.AddMember(f.room, key, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.m.AddMember(f.room, ops, "ops", store.Access{Admin: true}); err != nil {
		t.Fatal(err)
	}
	connectLeased(t, b.m, key)
	tg, err := a.m.Resolve(ops, "tunn.sh+gpu")
	if err != nil {
		t.Fatal(err)
	}
	st, err := a.m.Open(tg, proto.StreamSSH) // warms b's cache with ops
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
	for i, m := range room.Members {
		if m.Key == ops {
			room.Members = append(room.Members[:i], room.Members[i+1:]...)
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
	if _, err := a.m.Open(tg, proto.StreamSSH); !errors.Is(err, ErrDenied) {
		t.Fatalf("splice for a removed caller: %v; want ErrDenied from b's re-check", err)
	}
}

func redisRoomKeyForTest(id string) string { return "tunn:room:" + id }

func hasMember(r store.Room, key string) bool {
	_, ok := r.MemberByKey(key)
	return ok
}

// A spliced session whose node is lost ends on the caller at once, and a
// caller without a half-close that goes away reaches the node as EOF at
// once: neither side of the splice waits on the other's FIN.
func TestSpliceTeardown(t *testing.T) {
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := b.m.AddMember(f.room, key, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	n := connectLeased(t, b.m, key)
	nodeEOF := make(chan struct{}, 1)
	nodeStreams(n, func(_ string, st net.Conn) {
		st.Write([]byte("up"))
		io.Copy(io.Discard, st)
		nodeEOF <- struct{}{}
	})
	open := func() *Stream {
		tg, err := a.m.Resolve(f.admin, "tunn.sh+gpu")
		if err != nil {
			t.Fatal(err)
		}
		st, err := a.m.Open(tg, proto.StreamWeb)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	readUp := func(c net.Conn) {
		buf := make([]byte, 2)
		c.SetReadDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.ReadFull(c, buf); err != nil {
			t.Fatal(err)
		}
	}

	// The caller goes away (no half-close): the node sees EOF, and A's
	// relay ends without waiting for B's FIN.
	st := open()
	caller, edge := tcpPair(t)
	relayed := make(chan struct{})
	go func() { st.Relay(edge, nil); close(relayed) }()
	readUp(caller)
	caller.Close()
	for _, ch := range []chan struct{}{nodeEOF, relayed} {
		select {
		case <-ch:
		case <-time.After(2 * time.Second):
			t.Fatal("caller gone: the splice did not end")
		}
	}

	// The node is lost mid-session: the caller reads EOF.
	st = open()
	caller, edge = tcpPair(t)
	go st.Relay(edge, edge.CloseWrite)
	readUp(caller)
	start := time.Now()
	n.sess.Close()
	caller.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := caller.Read(make([]byte, 1)); err != io.EOF {
		t.Fatalf("caller read after the node was lost: %v; want EOF", err)
	}
	t.Logf("node lost → caller EOF in %v", time.Since(start))
}

// hashicorp/yamux v0.1.2 has no stream reset: Close is a FIN that leaves a
// Read blocked on the same stream waiting for the far side's FIN. abort's
// read deadline returns it at once, and the far side still sees the EOF.
// This is why a torn-down splice aborts rather than only closes.
func TestAbortUnblocksYamuxRead(t *testing.T) {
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
	f := newRedisFleet(t)
	a, b := f.spliceEdge(t, "a"), f.spliceEdge(t, "b")
	key := newKey(t)
	if _, err := b.m.AddMember(f.room, key, "gpu", store.Access{Node: true}); err != nil {
		t.Fatal(err)
	}
	n := connectLeased(t, b.m, key)
	nodeStreams(n, func(_ string, st net.Conn) {
		st.Write([]byte("up"))
		io.Copy(io.Discard, st)
		st.Close()
	})
	if a.m.HeldNodes() != 0 || b.m.HeldNodes() != 1 {
		t.Fatalf("held nodes a=%d b=%d; want 0 and 1", a.m.HeldNodes(), b.m.HeldNodes())
	}
	live := func(relay func(*Stream, *net.TCPConn)) (caller *net.TCPConn, ended chan struct{}) {
		tg, err := a.m.Resolve(f.admin, "tunn.sh+gpu")
		if err != nil {
			t.Fatal(err)
		}
		st, err := a.m.Open(tg, proto.StreamSSH)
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
	idle("caller half-close")

	// The caller goes away without a half-close.
	caller, ended = live(func(st *Stream, e *net.TCPConn) { st.Relay(e, nil) })
	caller.Close()
	<-ended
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
