package dial

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/quic-go/quic-go"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/mdns"
)

// newDeadRelayTransport simulates a completely unreachable relay: StartPunch
// and DialRelay fail immediately (or block until ctx is cancelled when hang).
func newDeadRelayTransport(hang bool) *stubRelayTransport {
	return &stubRelayTransport{
		StartPunchFn: func(ctx context.Context) (link.RelayPunch, error) {
			if hang {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, errors.New("relay unreachable: connection refused")
		},
		DialRelayFn: func(ctx context.Context) (link.Duplex, error) {
			if hang {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return nil, errors.New("relay unreachable: connection refused")
		},
		RelayFn: func(ctx context.Context, _ link.RelayReq) (link.RelayResp, error) {
			if hang {
				<-ctx.Done()
				return link.RelayResp{}, ctx.Err()
			}
			return link.RelayResp{}, errors.New("relay unreachable")
		},
	}
}

// startMDNSNodeSim starts a rung-3 QUIC echo server on loopback that accepts
// ONLY the room-scoped mdns.LANAuthToken(room) and advertises itself on hub.
func startMDNSNodeSim(t *testing.T, hub *mdns.Hub, room, nodeName string) {
	t.Helper()
	stop := startMDNSNodeSimOn(t, hub, room, nodeName, mustLoopback(t), netip.MustParseAddr("127.0.0.1"))
	t.Cleanup(stop)
}

// startMDNSNodeSimOn starts a rung-3 QUIC echo server on pc, advertises
// (advIP, pc.LocalAddr().Port) on hub, and returns an idempotent stop function
// that shuts down the listener, advertiser, and worker goroutines cleanly (safe
// for testing/synctest bubbles).
func startMDNSNodeSimOn(t *testing.T, hub *mdns.Hub, room, nodeName string, pc net.PacketConn, advIP netip.Addr) func() {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := selfSignedCert(priv)
	if err != nil {
		t.Fatal(err)
	}
	wantTok := mdns.LANAuthToken(room)
	v3 := &tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.ListenEarly(&tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{link.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if tok, _, ok := link.ParseDirectSNI(h.ServerName); ok && tok == wantTok {
				return v3, nil
			}
			return nil, errors.New("mdns sim: unauthorized token")
		},
	}, &quic.Config{Allow0RTT: true})
	if err != nil {
		t.Fatal(err)
	}
	port := pc.LocalAddr().(*net.UDPAddr).Port

	ctx, cancel := context.WithCancel(context.Background())

	// Echo server.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c *quic.Conn) {
				defer wg.Done()
				st, err := c.AcceptStream(ctx)
				if err != nil {
					return
				}
				_, _ = io.Copy(st, st)
				_ = st.Close()
			}(conn)
		}
	}()

	// Advertise over injected mDNS hub.
	adv, err := mdns.New(mdns.Config{
		Advertise:       true,
		Transports:      []mdns.Transport{hub.Join()},
		InitialInterval: 20 * time.Millisecond,
		MaxInterval:     200 * time.Millisecond,
		MinResponseGap:  10 * time.Millisecond,
		ResponseJitter:  -1,
	})
	if err != nil {
		cancel()
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
		wg.Wait()
		t.Fatal(err)
	}
	adv.SetSelf(mdns.Peer{
		RoomToken: mdns.RoomToken(room),
		PeerTag:   mdns.PeerTag(room, nodeName),
		HostPub:   pub,
		Addrs:     []netip.Addr{advIP},
		Port:      uint16(port),
		Resume:    false,
		TTL:       mdns.DefaultTTL,
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		adv.Run(ctx)
	}()

	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			_ = adv.Close()
			_ = ln.Close()
			_ = tr.Close()
			_ = pc.Close()
			wg.Wait()
		})
	}
}

// TestDialMDNSZeroRelayFastFail verifies that a cold-start dial with NO warm
// peercache and a dead (fast-failing) relay discovers the LAN node via mDNS and
// establishes a direct QUIC link.
func TestDialMDNSZeroRelayFastFail(t *testing.T) {
	t.Parallel()
	runMDNSZeroRelayTest(t, false)
}

// TestDialMDNSZeroRelayHangingRelay verifies that even when the dead relay
// hangs/blackholes StartPunch, passive mDNS discovery preempts it and
// establishes a direct QUIC link promptly.
func TestDialMDNSZeroRelayHangingRelay(t *testing.T) {
	t.Parallel()
	runMDNSZeroRelayTest(t, true)
}

func runMDNSZeroRelayTest(t *testing.T, hangRelay bool) {
	t.Helper()

	hub := mdns.NewHub()
	room := "offline-flight-42"
	startMDNSNodeSim(t, hub, room, "workstation-a")

	var mu sync.Mutex
	var routes []link.Route
	var stdout bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := runDialSplice(ctx, Config{
		Relay:            "127.0.0.1:1", // dead relay
		Target:           "workstation-a.tunn",
		StunPrimary:      "off",
		DisablePeerCache: true,
		Room:             room,
		MDNSTimeout:      1 * time.Second,
		RelayTransport:   newDeadRelayTransport(hangRelay),
		Log:              io.Discard,
		mdnsTransports:   []mdns.Transport{hub.Join()},
		OnRoute: func(rt link.Route) {
			mu.Lock()
			routes = append(routes, rt)
			mu.Unlock()
		},
	}, bytes.NewBufferString("hello-offline-lan\n"), &stdout)
	if err != nil {
		t.Fatalf("dial.Dial with dead relay + mDNS failed: %v", err)
	}
	if stdout.String() != "hello-offline-lan\n" {
		t.Fatalf("echo = %q, want %q", stdout.String(), "hello-offline-lan\n")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(routes) == 0 || routes[0].Kind != "direct" {
		t.Fatalf("routes = %+v, want initial direct route", routes)
	}
}

// TestDialMDNSDisabledFailsWithoutRelay verifies that when TUNN_MDNS=false and
// the relay is dead with no peercache, the dial fails (proving the zero-relay
// path depends on mDNS discovery).
func TestDialMDNSDisabledFailsWithoutRelay(t *testing.T) {
	t.Parallel()
	hub := mdns.NewHub()
	room := "offline-flight-42"
	startMDNSNodeSim(t, hub, room, "workstation-a")

	var stdout bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := runDialSplice(ctx, Config{
		Relay:            "127.0.0.1:1",
		Target:           "workstation-a.tunn",
		StunPrimary:      "off",
		DisablePeerCache: true,
		DisableMDNS:      true,
		Room:             room,
		MDNSTimeout:      200 * time.Millisecond,
		RelayTransport:   newDeadRelayTransport(false),
		Log:              io.Discard,
		mdnsTransports:   []mdns.Transport{hub.Join()},
	}, bytes.NewBufferString("hello\n"), &stdout)
	if err == nil {
		t.Fatal("expected dial.Dial to fail with dead relay and TUNN_MDNS=false")
	}
}

type ctxRecordingRelayTransport struct {
	*stubRelayTransport

	mu             sync.Mutex
	punchCtx       context.Context
	exchangeCalled bool
	exchangeCtxErr error
	closed         bool
}

func (c *ctxRecordingRelayTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	c.mu.Lock()
	c.punchCtx = ctx
	c.mu.Unlock()
	return &ctxRecordingPunch{parent: c, ctx: ctx}, nil
}

type ctxRecordingPunch struct {
	parent *ctxRecordingRelayTransport
	ctx    context.Context
}

func (p *ctxRecordingPunch) Exchange(link.PunchReq) (link.PunchResp, error) {
	err := p.ctx.Err()
	p.parent.mu.Lock()
	p.parent.exchangeCalled = true
	p.parent.exchangeCtxErr = err
	p.parent.mu.Unlock()
	if err != nil {
		return link.PunchResp{}, err
	}
	return link.PunchResp{}, errors.New("simulated relay punch exchange error")
}

func (p *ctxRecordingPunch) Close() error {
	p.parent.mu.Lock()
	p.parent.closed = true
	p.parent.mu.Unlock()
	return nil
}

// TestMDNSActiveRelayPunchCtxLiveDuringExchange is a regression test for the
// mDNS-active StartPunch path: the context passed to StartPunch must stay live
// until the returned RelayPunch is closed, not be cancelled immediately when
// StartPunch returns (real RelayTransports bind Exchange to that context).
func TestMDNSActiveRelayPunchCtxLiveDuringExchange(t *testing.T) {
	t.Parallel()
	hub := mdns.NewHub()
	tr := &ctxRecordingRelayTransport{stubRelayTransport: newDeadRelayTransport(false)}

	var stdout bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_ = runDialSplice(ctx, Config{
		Relay:            "127.0.0.1:1",
		Target:           "workstation-a.tunn",
		StunPrimary:      "off",
		DisablePeerCache: true,
		Room:             "relay-punch-room-1",
		MDNSTimeout:      100 * time.Millisecond,
		RelayTransport:   tr,
		Log:              io.Discard,
		mdnsTransports:   []mdns.Transport{hub.Join()},
	}, bytes.NewBufferString("hello\n"), &stdout)

	tr.mu.Lock()
	defer tr.mu.Unlock()
	if !tr.exchangeCalled {
		t.Fatal("expected RelayPunch.Exchange to be called")
	}
	if tr.exchangeCtxErr != nil {
		t.Fatalf("RelayPunch.Exchange observed cancelled context: %v", tr.exchangeCtxErr)
	}
	if !tr.closed {
		t.Fatal("expected RelayPunch.Close to be called")
	}
	if tr.punchCtx == nil || tr.punchCtx.Err() == nil {
		t.Fatal("expected StartPunch context to be cancelled after RelayPunch.Close")
	}
}
