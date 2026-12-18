package link_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/natlab"
	"tunn.sh/internal/x/link/linktest"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/stun"
)

type pingNatlabTransport struct {
	*linktest.StubRelayTransport
	resolve proto.ResolveInfo
	diagErr error
}

func newPingNatlabTransport(hostKey string, resolve proto.ResolveInfo, punchCands []link.Candidate, diagErr error, onPunch func(link.PunchReq) link.PunchResp) *pingNatlabTransport {
	return &pingNatlabTransport{
		resolve: resolve,
		diagErr: diagErr,
		StubRelayTransport: &linktest.StubRelayTransport{
			StartPunchFn: func(context.Context) (link.RelayPunch, error) {
				return &linktest.PunchFunc{
					ExchangeFn: func(req link.PunchReq) (link.PunchResp, error) {
						if onPunch != nil {
							return onPunch(req), nil
						}
						return link.PunchResp{OK: true, HostKey: hostKey, Candidates: punchCands}, nil
					},
				}, nil
			},
			DialRelayFn: func(context.Context) (link.Duplex, error) {
				return nil, errors.New("no relay")
			},
			RelayFn: func(context.Context, link.RelayReq) (link.RelayResp, error) {
				return link.RelayResp{Error: "no relay"}, nil
			},
		},
	}
}

func (f *pingNatlabTransport) Resolve(context.Context) (proto.ResolveInfo, error) {
	return f.resolve, nil
}
func (f *pingNatlabTransport) DialDiag(context.Context) (diag.Stream, error) {
	return nil, f.diagErr
}

func candOf(kind string, ap netip.AddrPort) link.Candidate {
	return link.Candidate{Type: kind, Host: ap.Addr().String(), Port: int(ap.Port())}
}

func natStunServers(w *natlab.WAN) (primary, secondary string) {
	a := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 10}))
	b := w.STUN(netip.AddrFrom4([4]byte{192, 0, 2, 11}))
	return a.String(), b.String()
}

// TestDualStackIPv6PingClassifiesAsWAN simulates a 5G dual-stack caller behind
// IPv4 symmetric NAT with global IPv6 reaching a dual-stack node (also IPv4
// symmetric NAT, advertising an unreachable private IPv4 host candidate plus a
// global IPv6 host candidate). Public IPv6 must NOT be probed or reported as
// direct-lan; it must succeed under direct-wan even when both ends have IPv4
// symmetric NAT.
func TestDualStackIPv6PingClassifiesAsWAN(t *testing.T) {
	t.Parallel()
	w := natlab.New(42)
	primary, secondary := natStunServers(w)

	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	sshPub, err := ssh.NewPublicKey(key.Public())
	if err != nil {
		t.Fatal(err)
	}
	hostKeyLine := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub)))

	callerEP := w.Add("caller-5g", natlab.Symmetric)
	callerEP.EnableIPv6(false)
	defer callerEP.Close()

	nodeEP := w.Add("node-dualstack", natlab.Symmetric)
	nodeV6 := nodeEP.EnableIPv6(false)
	defer nodeEP.Close()

	ln, err := listener.New(listener.Config{
		HostKey:       key,
		StunPrimary:   "off",
		DisableMDNS:   true,
		DisableResume: true,
		ListenUDP:     func(string, string) (net.PacketConn, error) { return nodeEP, nil },
		OnDiagStream: func(_ context.Context, c net.Conn) {
			defer c.Close()
			_ = diag.Serve(c)
		},
	})
	if err != nil {
		t.Fatalf("listener.New: %v", err)
	}
	lnCtx, lnCancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		lnCancel()
		_ = ln.Close()
	})
	go ln.Start(lnCtx)

	cands := []link.Candidate{
		candOf("host", nodeEP.PrivateAddr()),
		candOf("host", nodeV6),
	}
	tr := newPingNatlabTransport(
		hostKeyLine,
		proto.ResolveInfo{
			NAT:        stun.NATSymmetric,
			Region:     "test",
			Streams:    []string{proto.StreamDiag},
			HostKey:    hostKeyLine,
			Candidates: cands,
		},
		cands,
		fmt.Errorf("no relay in test"),
		func(req link.PunchReq) link.PunchResp {
			resp := ln.HandlePunch(lnCtx, req)
			resp.Candidates = cands
			return resp
		},
	)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := ping.Ping(ctx, ping.PingConfig{
		Relay:         "relay",
		Target:        "gpu",
		Count:         2,
		CacheDir:      t.TempDir(),
		StunPrimary:   primary,
		StunSecondary: secondary,
		Log:           io.Discard,
		Transport:     tr,
		NewSocket:     func() (net.PacketConn, error) { return callerEP, nil },
		HasPublicV6:   func() bool { return true },
	})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}

	byRoute := map[string]ping.RouteResult{}
	for _, rt := range res.Routes {
		byRoute[rt.Route] = rt
	}
	lan := byRoute[ping.RouteLAN]
	if lan.Status == ping.StatusOK {
		t.Fatalf("direct-lan unexpectedly succeeded (%+v); global IPv6 must not be classified as LAN", lan)
	}
	wan := byRoute[ping.RouteWAN]
	if wan.Status != ping.StatusOK {
		t.Fatalf("direct-wan status = %q (detail=%q), want ok via global IPv6 %s", wan.Status, wan.Detail, nodeV6)
	}
	if wan.Detail != nodeV6.String() {
		t.Fatalf("direct-wan detail = %q, want %q", wan.Detail, nodeV6.String())
	}
}
