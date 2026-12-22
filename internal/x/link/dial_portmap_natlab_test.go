package link_test

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/netip"
	"sync"
	"testing"
	"time"

	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/dial"
	"tunn.sh/internal/x/link/internal/natlab"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/portmap"
	"tunn.sh/internal/x/stun"
)

// startNatlabPCPGateway runs a minimal RFC 6887 PCP v2 UDP server on loopback
// that installs/removes real inbound port-forwarding rules on ep via
// ep.AddPortMap / ep.RemovePortMap.
func startNatlabPCPGateway(t *testing.T, ep *natlab.Endpoint) (port uint16, mappedPort func() netip.AddrPort, deletedCh <-chan struct{}) {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("listen mock pcp: %v", err)
	}

	var (
		mu      sync.Mutex
		current netip.AddrPort
	)
	delCh := make(chan struct{}, 4)
	done := make(chan struct{})

	go func() {
		defer close(done)
		buf := make([]byte, 1500)
		for {
			n, raddr, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			// PCP v2 MAP request is 60 bytes: ver=2, opcode=1, proto=17 (UDP).
			if n < 60 || buf[0] != 2 || buf[1] != 1 || buf[36] != 17 {
				continue
			}
			lifetime := binary.BigEndian.Uint32(buf[4:8])
			sugPort := binary.BigEndian.Uint16(buf[42:44])

			resp := make([]byte, 60)
			resp[0] = 2                   // PCP v2
			resp[1] = 0x80 | 1            // Response | MAP
			resp[3] = 0                   // SUCCESS
			copy(resp[24:36], buf[24:36]) // nonce
			resp[36] = 17                 // UDP
			copy(resp[40:42], buf[40:42]) // internal port

			if lifetime == 0 {
				mu.Lock()
				old := current
				current = netip.AddrPort{}
				mu.Unlock()
				if old.IsValid() {
					ep.RemovePortMap(old.Port())
				}
				unspec16 := netip.IPv4Unspecified().As16()
				copy(resp[44:60], unspec16[:])
				_, _ = conn.WriteToUDP(resp, raddr)
				select {
				case delCh <- struct{}{}:
				default:
				}
				continue
			}

			mu.Lock()
			if !current.IsValid() {
				current = ep.AddPortMap(sugPort)
			}
			ap := current
			mu.Unlock()

			binary.BigEndian.PutUint32(resp[4:8], lifetime)
			binary.BigEndian.PutUint16(resp[42:44], ap.Port())
			ext16 := ap.Addr().As16()
			copy(resp[44:60], ext16[:])
			_, _ = conn.WriteToUDP(resp, raddr)
		}
	}()

	t.Cleanup(func() {
		_ = conn.Close()
		<-done
	})

	getMapped := func() netip.AddrPort {
		mu.Lock()
		defer mu.Unlock()
		return current
	}
	return uint16(conn.LocalAddr().(*net.UDPAddr).Port), getMapped, delCh
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	if !cond() {
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func hasSrflx(cands []link.Candidate, want netip.AddrPort) bool {
	for _, c := range cands {
		if c.Type == "srflx" && c.Host == want.Addr().String() && c.Port == int(want.Port()) {
			return true
		}
	}
	return false
}

func anySrflx(cands []link.Candidate) bool {
	for _, c := range cands {
		if c.Type == "srflx" {
			return true
		}
	}
	return false
}

// TestDialPortMapNatlabEndToEnd verifies end-to-end direct-wan QUIC traversal
// to a listener behind a Symmetric NAT when automatic PCP port mapping is
// active:
//  1. Control: behind Symmetric NAT without portmap, dual STUN classifies the
//     listener as "symmetric" and publishes no WAN srflx candidate.
//  2. With portmap active, a real PCP client installs an inbound pinhole on the
//     natlab Symmetric NAT, the listener advertises the mapped srflx candidate
//     with NATClass() == "cone", a real dial caller (behind either Cone or
//     Symmetric NAT) connects over "direct-wan" QUIC with 0 relay bytes, and
//     closing the listener sends the PCP delete request.
func TestDialPortMapNatlabEndToEnd(t *testing.T) {
	t.Parallel()

	t.Run("control_symmetric_without_portmap", func(t *testing.T) {
		t.Parallel()
		w := natlab.New(301)
		primary, secondary := natStunServers(w)

		calleeEP := w.Add("callee-sym-ctrl", natlab.Symmetric)
		defer calleeEP.Close()
		calleeEP.SetImpairment(natlab.Impairment{Latency: 10 * time.Millisecond})

		ln, err := listener.New(listener.Config{
			HostKey:        genEd25519(t),
			StunPrimary:    primary,
			StunSecondary:  secondary,
			DisableMDNS:    true,
			DisablePortMap: true,
			ListenUDP:      func(string, string) (net.PacketConn, error) { return calleeEP, nil },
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

		waitUntil(t, 5*time.Second, "STUN symmetric classification", func() bool {
			return ln.NATClass() == stun.NATSymmetric
		})
		if anySrflx(ln.Candidates()) {
			t.Fatalf("symmetric listener without portmap unexpectedly published srflx: %+v", ln.Candidates())
		}
	})

	cases := []struct {
		name       string
		seed       int64
		callerKind natlab.NATKind
	}{
		{name: "caller_cone_to_callee_symmetric_portmap", seed: 302, callerKind: natlab.Cone},
		{name: "caller_symmetric_to_callee_symmetric_portmap", seed: 303, callerKind: natlab.Symmetric},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := natlab.New(tc.seed)
			primary, secondary := natStunServers(w)

			callerEP := w.Add("caller", tc.callerKind)
			calleeEP := w.Add("callee-sym", natlab.Symmetric)
			defer callerEP.Close()
			defer calleeEP.Close()
			callerEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})
			calleeEP.SetImpairment(natlab.Impairment{Latency: 15 * time.Millisecond})

			pcpPort, getMapped, deletedCh := startNatlabPCPGateway(t, calleeEP)

			ln, err := listener.New(listener.Config{
				HostKey:       genEd25519(t),
				StunPrimary:   primary,
				StunSecondary: secondary,
				DisableMDNS:   true,
				PortMap: &portmap.Config{
					ProbeTimeout: 2 * time.Second,
					LookupGateway: func() (netip.Addr, netip.Addr, bool) {
						return netip.MustParseAddr("127.0.0.1"), netip.MustParseAddr("127.0.0.1"), true
					},
					GatewayPort: pcpPort,
				},
				ListenUDP: func(string, string) (net.PacketConn, error) { return calleeEP, nil },
				OnStream: func(_ context.Context, c net.Conn) {
					defer c.Close()
					_, _ = io.Copy(c, c)
				},
			})
			if err != nil {
				t.Fatalf("listener.New: %v", err)
			}
			lnCtx, lnCancel := context.WithCancel(context.Background())
			go ln.Start(lnCtx)
			t.Cleanup(func() {
				lnCancel()
				_ = ln.Close()
			})

			// Wait for PCP portmap to install the pinhole and publish srflx + NATClass "cone".
			waitUntil(t, 5*time.Second, "portmap srflx candidate and NATClass cone", func() bool {
				ap := getMapped()
				return ap.IsValid() && ln.NATClass() == stun.NATCone && hasSrflx(ln.Candidates(), ap)
			})
			mapped := getMapped()

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()

			// Central relay is disabled in newInProcessSignalTransport (0 relay
			// bytes possible); only a direct QUIC session can succeed.
			tr := newInProcessSignalTransport(
				func(req link.PunchReq) (link.PunchResp, error) {
					return ln.HandlePunch(ctx, req), nil
				},
				nil,
			)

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
				t.Fatalf("dial.Dial(portmap direct-wan to %s): %v", mapped, err)
			}

			const payload = "hello-portmap-symmetric-natlab-quic"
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
			_ = conn.Close()

			mu.Lock()
			gotRoute := route
			mu.Unlock()
			if gotRoute.Kind != "direct-wan" {
				t.Fatalf("route.Kind = %q, want %q", gotRoute.Kind, "direct-wan")
			}

			// Closing the listener must send the PCP delete request and clear
			// the natlab pinhole.
			lnCancel()
			if err := ln.Close(); err != nil {
				t.Fatalf("ln.Close: %v", err)
			}
			select {
			case <-deletedCh:
			case <-time.After(2 * time.Second):
				t.Fatal("expected PCP delete request on listener Close")
			}
			if getMapped().IsValid() {
				t.Fatalf("expected natlab portmap to be removed after PCP delete, still %s", getMapped())
			}
		})
	}
}
