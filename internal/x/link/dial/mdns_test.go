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

	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/mdns"
)

// deadRelayTransport simulates a completely unreachable relay: StartPunch and
// DialRelay fail immediately (or block until ctx is cancelled when hang=true).
type deadRelayTransport struct {
	hang bool
}

func (d deadRelayTransport) StartPunch(ctx context.Context) (RelayPunch, error) {
	if d.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("relay unreachable: connection refused")
}

func (d deadRelayTransport) DialRelay(ctx context.Context) (Duplex, error) {
	if d.hang {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, errors.New("relay unreachable: connection refused")
}

func (d deadRelayTransport) Relay(ctx context.Context, _ proto.RelayReq) (proto.RelayResp, error) {
	if d.hang {
		<-ctx.Done()
		return proto.RelayResp{}, ctx.Err()
	}
	return proto.RelayResp{}, errors.New("relay unreachable")
}

// startMDNSNodeSim starts a rung-3 QUIC echo server that accepts ONLY the
// room-scoped mdns.LANAuthToken(room) and advertises itself on hub.
func startMDNSNodeSim(t *testing.T, hub *mdns.Hub, room, nodeName string) {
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
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
	}
	pc := mustLoopback(t)
	tr := &quic.Transport{Conn: pc}
	ln, err := tr.ListenEarly(&tls.Config{
		Certificates: []tls.Certificate{cert},
		NextProtos:   []string{proto.DirectALPN3},
		MinVersion:   tls.VersionTLS13,
		GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) {
			if tok, _, ok := proto.ParseDirectSNI(h.ServerName); ok && tok == wantTok {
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
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		_ = tr.Close()
		_ = pc.Close()
	})

	// Echo server.
	go func() {
		for {
			conn, err := ln.Accept(ctx)
			if err != nil {
				return
			}
			go func(c *quic.Conn) {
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
		t.Fatal(err)
	}
	adv.SetSelf(mdns.Peer{
		RoomToken: mdns.RoomToken(room),
		PeerTag:   mdns.PeerTag(room, nodeName),
		HostPub:   pub,
		Addrs:     []netip.Addr{netip.MustParseAddr("127.0.0.1")},
		Port:      uint16(port),
		Resume:    false,
		TTL:       mdns.DefaultTTL,
	})
	t.Cleanup(func() { _ = adv.Close() })
	go adv.Run(ctx)
}

// TestDialMDNSZeroRelayFastFail verifies that a cold-start dial with NO warm
// peercache and a dead (fast-failing) relay discovers the LAN node via mDNS and
// establishes a direct QUIC link.
func TestDialMDNSZeroRelayFastFail(t *testing.T) {
	runMDNSZeroRelayTest(t, false)
}

// TestDialMDNSZeroRelayHangingRelay verifies that even when the dead relay
// hangs/blackholes StartPunch, passive mDNS discovery preempts it and
// establishes a direct QUIC link promptly.
func TestDialMDNSZeroRelayHangingRelay(t *testing.T) {
	runMDNSZeroRelayTest(t, true)
}

func runMDNSZeroRelayTest(t *testing.T, hangRelay bool) {
	t.Helper()
	t.Setenv("TUNN_STUN", "off")
	t.Setenv("TUNN_PEER_CACHE", "false")
	t.Setenv("TUNN_MDNS", "true")

	hub := mdns.NewHub()
	room := "offline-flight-42"
	startMDNSNodeSim(t, hub, room, "workstation-a")

	var mu sync.Mutex
	var routes []Route
	var stdout bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	err := Run(ctx, Config{
		Relay:          "127.0.0.1:1", // dead relay
		Target:         "workstation-a.tunn",
		Room:           room,
		MDNSTimeout:    1 * time.Second,
		RelayTransport: deadRelayTransport{hang: hangRelay},
		Stdin:          bytes.NewBufferString("hello-offline-lan\n"),
		Stdout:         &stdout,
		Log:            io.Discard,
		mdnsTransports: []mdns.Transport{hub.Join()},
		OnRoute: func(rt Route) {
			mu.Lock()
			routes = append(routes, rt)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("dial.Run with dead relay + mDNS failed: %v", err)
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
	t.Setenv("TUNN_STUN", "off")
	t.Setenv("TUNN_PEER_CACHE", "false")
	t.Setenv("TUNN_MDNS", "false")

	hub := mdns.NewHub()
	room := "offline-flight-42"
	startMDNSNodeSim(t, hub, room, "workstation-a")

	var stdout bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	err := Run(ctx, Config{
		Relay:          "127.0.0.1:1",
		Target:         "workstation-a.tunn",
		Room:           room,
		MDNSTimeout:    200 * time.Millisecond,
		RelayTransport: deadRelayTransport{hang: false},
		Stdin:          bytes.NewBufferString("hello\n"),
		Stdout:         &stdout,
		Log:            io.Discard,
		mdnsTransports: []mdns.Transport{hub.Join()},
	})
	if err == nil {
		t.Fatal("expected dial.Run to fail with dead relay and TUNN_MDNS=false")
	}
}

type ctxRecordingRelayTransport struct {
	deadRelayTransport

	mu             sync.Mutex
	punchCtx       context.Context
	exchangeCalled bool
	exchangeCtxErr error
	closed         bool
}

func (c *ctxRecordingRelayTransport) StartPunch(ctx context.Context) (RelayPunch, error) {
	c.mu.Lock()
	c.punchCtx = ctx
	c.mu.Unlock()
	return &ctxRecordingPunch{parent: c, ctx: ctx}, nil
}

type ctxRecordingPunch struct {
	parent *ctxRecordingRelayTransport
	ctx    context.Context
}

func (p *ctxRecordingPunch) Exchange(proto.PunchReq) (proto.PunchResp, error) {
	err := p.ctx.Err()
	p.parent.mu.Lock()
	p.parent.exchangeCalled = true
	p.parent.exchangeCtxErr = err
	p.parent.mu.Unlock()
	if err != nil {
		return proto.PunchResp{}, err
	}
	return proto.PunchResp{}, errors.New("simulated relay punch exchange error")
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
	t.Setenv("TUNN_STUN", "off")
	t.Setenv("TUNN_PEER_CACHE", "false")
	t.Setenv("TUNN_MDNS", "true")

	hub := mdns.NewHub()
	tr := &ctxRecordingRelayTransport{}

	var stdout bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	_ = Run(ctx, Config{
		Relay:          "127.0.0.1:1",
		Target:         "workstation-a.tunn",
		Room:           "relay-punch-room-1",
		MDNSTimeout:    100 * time.Millisecond,
		RelayTransport: tr,
		Stdin:          bytes.NewBufferString("hello\n"),
		Stdout:         &stdout,
		Log:            io.Discard,
		mdnsTransports: []mdns.Transport{hub.Join()},
	})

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
