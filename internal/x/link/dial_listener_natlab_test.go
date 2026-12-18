package link_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/internal/natlab"
	"tunn.sh/internal/x/link/listener"
)

type inProcessSignalTransport struct {
	punchFn func(link.PunchReq) (link.PunchResp, error)
	relayFn func(context.Context, link.RelayReq) (link.RelayResp, error)
}

type inProcessPunch struct {
	fn func(link.PunchReq) (link.PunchResp, error)
}

func (p *inProcessPunch) Exchange(req link.PunchReq) (link.PunchResp, error) { return p.fn(req) }
func (p *inProcessPunch) Close() error                                       { return nil }

func (t *inProcessSignalTransport) StartPunch(context.Context) (link.RelayPunch, error) {
	return &inProcessPunch{fn: t.punchFn}, nil
}

func (t *inProcessSignalTransport) DialRelay(context.Context) (link.Duplex, error) {
	return nil, errors.New("central relay disabled in natlab e2e test")
}

func (t *inProcessSignalTransport) Relay(ctx context.Context, req link.RelayReq) (link.RelayResp, error) {
	if t.relayFn == nil {
		return link.RelayResp{OK: false, Error: "no peer relay"}, nil
	}
	return t.relayFn(ctx, req)
}

func genEd25519(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return priv
}

func startNatlabListener(t *testing.T, ep *natlab.Endpoint) (*listener.Listener, context.CancelFunc) {
	t.Helper()
	ln, err := listener.New(listener.Config{
		HostKey:     genEd25519(t),
		StunPrimary: "off",
		DisableMDNS: true,
		ListenUDP:   func(string, string) (net.PacketConn, error) { return ep, nil },
		OnStream: func(_ context.Context, c net.Conn) {
			defer c.Close()
			_, _ = io.Copy(c, c)
		},
	})
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go ln.Start(ctx)
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
	})
	return ln, cancel
}

// TestDialListenerNatlabEndToEnd exercises internal/x/link/dial talking
// directly to internal/x/link/listener over an in-process natlab WAN without
// internal/node or sshd:
//  1. Cone <-> Cone WAN hole punching + resumed bidirectional stream echo.
//  2. Symmetric <-> Symmetric via Cone in-room Geneve peer relay R.
func TestDialListenerNatlabEndToEnd(t *testing.T) {
	t.Parallel()

	t.Run("direct_wan_cone_to_cone", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(101)
		primary, secondary := natStunServers(w)

		callerEP := w.Add("caller-cone", natlab.Cone)
		calleeEP := w.Add("callee-cone", natlab.Cone)
		defer callerEP.Close()
		defer calleeEP.Close()
		callerEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
		calleeEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})

		ln, _ := startNatlabListener(t, calleeEP)

		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()

		tr := &inProcessSignalTransport{
			punchFn: func(req link.PunchReq) (link.PunchResp, error) {
				resp := ln.HandlePunch(ctx, req)
				resp.Candidates = []link.Candidate{candOf("srflx", calleeEP.PublicAddr())}
				return resp, nil
			},
		}

		var (
			mu    sync.Mutex
			route link.Route
		)
		conn, err := dial.Dial(ctx, dial.Config{
			Relay:          "relay",
			Target:         "callee.tunn",
			StunPrimary:    primary,
			StunSecondary:  secondary,
			DisableMDNS:    true,
			Log:            io.Discard,
			ListenUDP:      func(string, string) (net.PacketConn, error) { return callerEP, nil },
			RelayTransport: tr,
			OnRoute: func(rt link.Route) {
				mu.Lock()
				route = rt
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("dial.Dial(direct WAN): %v", err)
		}
		defer conn.Close()

		const payload = "hello-dial-to-listener-wan"
		if _, err := conn.Write([]byte(payload)); err != nil {
			t.Fatalf("Write: %v", err)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		if string(got) != payload {
			t.Fatalf("echo = %q, want %q", got, payload)
		}

		mu.Lock()
		gotRoute := route
		mu.Unlock()
		if gotRoute.Kind != "direct" && gotRoute.Kind != "direct-wan" {
			t.Fatalf("route.Kind = %q, want direct or direct-wan", gotRoute.Kind)
		}
	})

	t.Run("peer_relay_symmetric_to_symmetric", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(102)
		primary, secondary := natStunServers(w)

		callerEP := w.Add("caller-sym", natlab.Symmetric)
		relayEP := w.Add("relay-pub", natlab.Public)
		calleeEP := w.Add("callee-sym", natlab.Symmetric)
		defer callerEP.Close()
		defer relayEP.Close()
		defer calleeEP.Close()
		callerEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
		relayEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
		calleeEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})

		rLn, _ := startNatlabListener(t, relayEP)
		bLn, _ := startNatlabListener(t, calleeEP)

		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()

		var bHostKey string
		tr := &inProcessSignalTransport{
			punchFn: func(req link.PunchReq) (link.PunchResp, error) {
				resp := bLn.HandlePunch(ctx, req)
				bHostKey = resp.HostKey
				// Symmetric callee has no usable direct srflx candidate.
				resp.Candidates = nil
				return resp, nil
			},
			relayFn: func(rctx context.Context, req link.RelayReq) (link.RelayResp, error) {
				const (
					vni      = uint32(0x223344)
					tokA     = "natlab-e2e-tokA-0123456789abcdef"
					tokB     = "natlab-e2e-tokB-fedcba9876543210"
					punchTok = "natlab-e2e-punch-0123456789abcdef"
				)
				rCands := []link.Candidate{candOf("srflx", relayEP.PublicAddr())}
				bCands := []link.Candidate{candOf("srflx", calleeEP.PublicAddr())}
				if armResp, _, _ := rLn.HandleRelay(rctx, link.RelayControl{
					Role:                  "relay",
					VNI:                   vni,
					TokenA:                tokA,
					TokenB:                tokB,
					PeerACands:            req.Candidates,
					PeerBCands:            bCands,
					BindLifetimeMs:        15000,
					SteadyStateLifetimeMs: 600000,
				}); !armResp.OK {
					return link.RelayResp{OK: false, Error: armResp.Error}, nil
				}
				if tResp, _, _ := bLn.HandleRelay(rctx, link.RelayControl{
					Role:           "target",
					VNI:            vni,
					Token:          tokB,
					PunchToken:     punchTok,
					RelayCands:     rCands,
					BindLifetimeMs: 15000,
				}); !tResp.OK {
					return link.RelayResp{OK: false, Error: tResp.Error}, nil
				}
				return link.RelayResp{
					OK: true,
					Relays: []link.RelayOffer{{
						Name:          "relay-cone",
						VNI:           vni,
						Token:         tokA,
						PunchToken:    punchTok,
						TargetHostKey: bHostKey,
						Candidates:    rCands,
					}},
				}, nil
			},
		}

		var (
			mu    sync.Mutex
			route link.Route
		)
		conn, err := dial.Dial(ctx, dial.Config{
			Relay:           "relay",
			Target:          "callee.tunn",
			StunPrimary:     primary,
			StunSecondary:   secondary,
			DisableMDNS:     true,
			HeadStart:       30 * time.Millisecond,
			WanWindow:       50 * time.Millisecond,
			PeerRelayWindow: 5 * time.Second,
			Log:             io.Discard,
			ListenUDP:       func(string, string) (net.PacketConn, error) { return callerEP, nil },
			RelayTransport:  tr,
			OnRoute: func(rt link.Route) {
				mu.Lock()
				route = rt
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("dial.Dial(peer-relay): %v", err)
		}
		defer conn.Close()

		const payload = "hello-dial-to-listener-peer-relay"
		if _, err := conn.Write([]byte(payload)); err != nil {
			t.Fatalf("Write: %v", err)
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(conn, got); err != nil {
			t.Fatalf("ReadFull: %v", err)
		}
		if string(got) != payload {
			t.Fatalf("echo = %q, want %q", got, payload)
		}

		mu.Lock()
		gotRoute := route
		mu.Unlock()
		if gotRoute.Kind != "peer-relay" {
			t.Fatalf("route.Kind = %q, want peer-relay", gotRoute.Kind)
		}
	})
}
