package dialbridge

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"tunn.sh/internal/dial"
	"tunn.sh/internal/proto"
)

// fakeTransport stands in for the in-process relay client: its punch answers
// with no candidates (so the race goes straight to the relay) and its DialRelay
// dials a local echo server, so the test exercises the proxy's loopback wiring
// without a node.
type fakeTransport struct {
	echoAddr string
	dialed   atomic.Int32
}

func (f *fakeTransport) StartPunch(context.Context) (dial.RelayPunch, error) {
	return fakePunch{}, nil
}

func (f *fakeTransport) DialRelay(context.Context) (dial.Duplex, error) {
	f.dialed.Add(1)
	c, err := net.Dial("tcp", f.echoAddr)
	if err != nil {
		return nil, err
	}
	return c.(*net.TCPConn), nil // *net.TCPConn has Read/Write/Close/CloseWrite
}

// Relay answers the in-room peer-relay signaling with no relay, so the race
// skips its peer-relay window and falls straight to the relay.
func (f *fakeTransport) Relay(context.Context, proto.RelayReq) (proto.RelayResp, error) {
	return proto.RelayResp{Error: "no peer relay available"}, nil
}

type fakePunch struct{}

func (fakePunch) Exchange(proto.PunchReq) (proto.PunchResp, error) {
	return proto.PunchResp{OK: false, Error: "no direct link"}, nil
}
func (fakePunch) Close() error { return nil }

// startEcho runs a loopback echo server and returns its address.
func startEcho(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, _ = io.Copy(c, c)
				_ = c.Close()
			}()
		}
	}()
	return ln.Addr().String()
}

// TestProxyServesRelayPath: a client that connects to the proxy's loopback port
// gets the relay path end to end — write, half-close, read the echo — proving
// the proxy pipes its accepted connection through dial.Run.
func TestProxyServesRelayPath(t *testing.T) {
	ft := &fakeTransport{echoAddr: startEcho(t)}
	old := newTransport
	newTransport = func(Config) dial.RelayTransport { return ft }
	defer func() { newTransport = old }()

	// A loopback relay makes dial derive "no STUN", so the race does not wait
	// on a gather the fake transport never performs.
	p, err := Start(Config{Relay: "127.0.0.1:2222", Target: "tunn.sh+gpu", Port: "22"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close() }()

	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hi\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	got, err := io.ReadAll(c)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if string(got) != "hi\n" {
		t.Fatalf("echo through proxy = %q, want %q", got, "hi\n")
	}
	if ft.dialed.Load() != 1 {
		t.Fatalf("relay dials = %d, want 1", ft.dialed.Load())
	}
}

// TestProxyCloseStopsListener: after Close, the loopback port refuses
// connections.
func TestProxyCloseStopsListener(t *testing.T) {
	ft := &fakeTransport{echoAddr: startEcho(t)}
	old := newTransport
	newTransport = func(Config) dial.RelayTransport { return ft }
	defer func() { newTransport = old }()

	p, err := Start(Config{Relay: "127.0.0.1:2222", Target: "tunn.sh+gpu", Port: "22"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	addr := p.Addr()
	if err := p.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if c, err := net.Dial("tcp", addr); err == nil {
		_ = c.Close()
		t.Fatal("the proxy still accepts connections after Close")
	}
}

// TestProxyLinkReportsState: the dial engine reports the resume transport's
// state through Config.OnLink; the proxy caches it and forwards it. The seam is
// driven directly (no real network drop), which is exactly the transition a
// detached-and-redialing transport produces.
func TestProxyLinkReportsState(t *testing.T) {
	ft := &fakeTransport{echoAddr: startEcho(t)}
	old := newTransport
	newTransport = func(Config) dial.RelayTransport { return ft }
	defer func() { newTransport = old }()

	var reported []bool
	p, err := Start(Config{
		Relay: "127.0.0.1:2222", Target: "tunn.sh+gpu", Port: "22",
		OnLink: func(up bool) { reported = append(reported, up) },
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close() }()

	// Nothing has reported yet: the state is unknown, not down — a client must
	// omit it rather than claim the link is gone before a session exists.
	if up, known := p.Link(); known || up {
		t.Fatalf("Link before any report = (%v,%v), want a false \"unknown\"", up, known)
	}

	p.cfg.OnLink(true)
	if up, known := p.Link(); !known || !up {
		t.Fatalf("Link after up = (%v,%v), want (true,true)", up, known)
	}

	// The transport drops and the session redials: down, while the route stays
	// untouched (the session is intact, only its transport is gone).
	p.cfg.OnLink(false)
	if up, known := p.Link(); !known || up {
		t.Fatalf("Link after down = (%v,%v), want (false,true)", up, known)
	}
	if _, ok := p.Route(); ok {
		t.Fatal("a link change must not fabricate a route")
	}

	p.cfg.OnLink(true)
	if up, known := p.Link(); !known || !up {
		t.Fatalf("Link after reattach = (%v,%v), want (true,true)", up, known)
	}

	want := []bool{true, false, true}
	if len(reported) != len(want) {
		t.Fatalf("forwarded reports = %v, want %v", reported, want)
	}
	for i := range want {
		if reported[i] != want[i] {
			t.Fatalf("forwarded reports = %v, want %v", reported, want)
		}
	}
}

// TestProxyRouteReportsRelay: Route reports "no route yet" before a session has
// settled, then the live session's kind once the race has picked a winner (the
// fake transport only ever wins through the relay, so the kind is "relay").
func TestProxyRouteReportsRelay(t *testing.T) {
	ft := &fakeTransport{echoAddr: startEcho(t)}
	old := newTransport
	newTransport = func(Config) dial.RelayTransport { return ft }
	defer func() { newTransport = old }()

	p, err := Start(Config{Relay: "127.0.0.1:2222", Target: "tunn.sh+gpu", Port: "22"})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	defer func() { _ = p.Close() }()

	if _, ok := p.Route(); ok {
		t.Fatal("Route reported a route before any session settled")
	}

	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	if _, err := c.Write([]byte("hi\n")); err != nil {
		t.Fatalf("write: %v", err)
	}
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("CloseWrite: %v", err)
	}
	if _, err := io.ReadAll(c); err != nil {
		t.Fatalf("read: %v", err)
	}

	deadline := time.Now().Add(2 * time.Second)
	for {
		rt, ok := p.Route()
		if ok {
			if rt.Kind != "relay" {
				t.Fatalf("Route kind = %q, want relay", rt.Kind)
			}
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Route was never set after a live relay session")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
