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
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/device/ping"
	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link"
	"tunn.sh/internal/x/link/internal/natlab"
	"tunn.sh/internal/x/link/listener"
	"tunn.sh/internal/x/stun"
)

type pingNatlabTransport struct {
	hostKey    string
	resolve    proto.ResolveInfo
	punchCands []link.Candidate
	diagErr    error
	onPunch    func(link.PunchReq) link.PunchResp
	onPunchCtx func(context.Context, link.PunchReq) (link.PunchResp, error)
}

func newPingNatlabTransport(hostKey string, resolve proto.ResolveInfo, punchCands []link.Candidate, diagErr error, onPunch func(link.PunchReq) link.PunchResp) *pingNatlabTransport {
	return &pingNatlabTransport{
		hostKey:    hostKey,
		resolve:    resolve,
		punchCands: punchCands,
		diagErr:    diagErr,
		onPunch:    onPunch,
	}
}

func (f *pingNatlabTransport) Resolve(context.Context) (proto.ResolveInfo, error) {
	return f.resolve, nil
}
func (f *pingNatlabTransport) DialDiag(context.Context) (diag.Stream, error) {
	return nil, f.diagErr
}
func (f *pingNatlabTransport) StartPunch(ctx context.Context) (link.RelayPunch, error) {
	return &pingNatlabPunch{tr: f, ctx: ctx}, nil
}
func (f *pingNatlabTransport) DialRelay(context.Context) (link.Duplex, error) {
	return nil, errors.New("no relay")
}
func (f *pingNatlabTransport) Relay(context.Context, link.RelayReq) (link.RelayResp, error) {
	return link.RelayResp{Error: "no relay"}, nil
}

type pingNatlabPunch struct {
	tr  *pingNatlabTransport
	ctx context.Context
}

func (p *pingNatlabPunch) Exchange(req link.PunchReq) (link.PunchResp, error) {
	if p.tr.onPunchCtx != nil {
		return p.tr.onPunchCtx(p.ctx, req)
	}
	if p.tr.onPunch != nil {
		return p.tr.onPunch(req), nil
	}
	return link.PunchResp{OK: true, HostKey: p.tr.hostKey, Candidates: p.tr.punchCands}, nil
}
func (p *pingNatlabPunch) Close() error { return nil }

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

// TestPingWarmWANPublicHitWithoutPunchResp exercises an end-to-end warm WAN
// ticket-only 0-RTT hit against a directly reachable (Public / Full Cone) node
// over natlab: after a first cold ping populates the TLS session-ticket cache,
// the second ping connects direct-wan even though the relay's PunchResp is
// withheld indefinitely (and no PunchPing is ever sent).
func TestPingWarmWANPublicHitWithoutPunchResp(t *testing.T) {
	t.Parallel()
	w := natlab.New(43)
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

	nodeEP := w.Add("node-public", natlab.Public)
	defer nodeEP.Close()

	ln, err := listener.New(listener.Config{
		HostKey:     key,
		StunPrimary: "off",
		DisableMDNS: true,
		ListenUDP:   func(string, string) (net.PacketConn, error) { return nodeEP, nil },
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

	cacheDir := t.TempDir()
	cands := []link.Candidate{candOf("srflx", nodeEP.PublicAddr())}

	// Ping 1: cold punch to prime the TLS session-ticket cache.
	callerEP1 := w.Add("caller-prime", natlab.Cone)
	defer callerEP1.Close()
	tr1 := &pingNatlabTransport{
		hostKey: hostKeyLine,
		resolve: proto.ResolveInfo{
			NAT:        stun.NATCone,
			Region:     "test",
			Streams:    []string{proto.StreamDiag},
			HostKey:    hostKeyLine,
			Candidates: cands,
		},
		punchCands: cands,
		diagErr:    fmt.Errorf("no relay in test"),
		onPunch: func(req link.PunchReq) link.PunchResp {
			resp := ln.HandlePunch(lnCtx, req)
			resp.Candidates = cands
			return resp
		},
	}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel1()
	res1, err := ping.Ping(ctx1, ping.PingConfig{
		Relay:         "relay",
		Target:        "gpu",
		Count:         2,
		CacheDir:      cacheDir,
		StunPrimary:   primary,
		StunSecondary: secondary,
		Log:           io.Discard,
		Transport:     tr1,
		NewSocket:     func() (net.PacketConn, error) { return callerEP1, nil },
	})
	if err != nil {
		t.Fatalf("prime Ping: %v", err)
	}
	var wan1 ping.RouteResult
	for _, rt := range res1.Routes {
		if rt.Route == ping.RouteWAN {
			wan1 = rt
		}
	}
	if wan1.Status != ping.StatusOK {
		t.Fatalf("prime direct-wan = %+v; want ok", wan1)
	}

	// Ping 2: fresh caller endpoint with PunchResp withheld and no HandlePunch
	// (no PunchPing either). Only the parallel warm ticket-only dial can connect.
	callerEP2 := w.Add("caller-warm", natlab.Cone)
	defer callerEP2.Close()
	punchGate := make(chan struct{})
	defer close(punchGate)
	var punchRespDelivered atomic.Bool
	tr2 := &pingNatlabTransport{
		hostKey: hostKeyLine,
		resolve: tr1.resolve,
		diagErr: fmt.Errorf("no relay in test"),
		onPunchCtx: func(ctx context.Context, req link.PunchReq) (link.PunchResp, error) {
			select {
			case <-punchGate:
				punchRespDelivered.Store(true)
				resp := ln.HandlePunch(lnCtx, req)
				resp.Candidates = cands
				return resp, nil
			case <-ctx.Done():
				return link.PunchResp{}, ctx.Err()
			}
		},
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	res2, err := ping.Ping(ctx2, ping.PingConfig{
		Relay:         "relay",
		Target:        "gpu",
		Count:         2,
		CacheDir:      cacheDir,
		StunPrimary:   primary,
		StunSecondary: secondary,
		Log:           io.Discard,
		Transport:     tr2,
		NewSocket:     func() (net.PacketConn, error) { return callerEP2, nil },
	})
	if err != nil {
		t.Fatalf("warm Ping: %v", err)
	}
	var wan2 ping.RouteResult
	for _, rt := range res2.Routes {
		if rt.Route == ping.RouteWAN {
			wan2 = rt
		}
	}
	if wan2.Status != ping.StatusOK {
		t.Fatalf("warm direct-wan = %+v; want ok via warm ticket-only dial without PunchResp", wan2)
	}
	if wan2.Detail != nodeEP.PublicAddr().String() {
		t.Fatalf("warm direct-wan detail = %q; want %q", wan2.Detail, nodeEP.PublicAddr().String())
	}
	if punchRespDelivered.Load() {
		t.Fatal("PunchResp was delivered; warm WAN hit should have connected before PunchResp")
	}
}

// TestPingWarmWANPortRestrictedConeFallbackToColdPunch exercises a warm WAN
// ping against a Port-Restricted Cone node (natlab.Cone) from a fresh caller
// endpoint whose unpunched warm QUIC Initial is dropped by the node's NAT:
// the parallel cold punch must still open the pinhole and complete direct-wan.
func TestPingWarmWANPortRestrictedConeFallbackToColdPunch(t *testing.T) {
	t.Parallel()
	w := natlab.New(44)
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

	nodeEP := w.Add("node-cone", natlab.Cone)
	defer nodeEP.Close()

	ln, err := listener.New(listener.Config{
		HostKey:       key,
		StunPrimary:   primary,
		StunSecondary: secondary,
		DisableMDNS:   true,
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

	cacheDir := t.TempDir()
	cands := []link.Candidate{candOf("srflx", nodeEP.PublicAddr())}

	// Ping 1: prime the TLS session-ticket cache.
	callerEP1 := w.Add("caller-cone-prime", natlab.Cone)
	defer callerEP1.Close()
	tr1 := &pingNatlabTransport{
		hostKey: hostKeyLine,
		resolve: proto.ResolveInfo{
			NAT:        stun.NATCone,
			Region:     "test",
			Streams:    []string{proto.StreamDiag},
			HostKey:    hostKeyLine,
			Candidates: cands,
		},
		punchCands: cands,
		diagErr:    fmt.Errorf("no relay in test"),
		onPunch: func(req link.PunchReq) link.PunchResp {
			resp := ln.HandlePunch(lnCtx, req)
			resp.Candidates = cands
			return resp
		},
	}
	ctx1, cancel1 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel1()
	res1, err := ping.Ping(ctx1, ping.PingConfig{
		Relay:         "relay",
		Target:        "gpu",
		Count:         2,
		CacheDir:      cacheDir,
		StunPrimary:   primary,
		StunSecondary: secondary,
		Log:           io.Discard,
		Transport:     tr1,
		NewSocket:     func() (net.PacketConn, error) { return callerEP1, nil },
	})
	if err != nil {
		t.Fatalf("prime Ping: %v", err)
	}
	var wan1 ping.RouteResult
	for _, rt := range res1.Routes {
		if rt.Route == ping.RouteWAN {
			wan1 = rt
		}
	}
	if wan1.Status != ping.StatusOK {
		t.Fatalf("prime direct-wan = %+v; want ok", wan1)
	}

	// Ping 2: fresh caller endpoint (no pinhole on nodeEP's Port-Restricted Cone
	// NAT). Delay relay punch slightly so the unpunched warm Initial hits the
	// closed pinhole and is dropped, then let the cold punch open the pinhole
	// and complete direct-wan.
	callerEP2 := w.Add("caller-cone-2", natlab.Cone)
	defer callerEP2.Close()
	var coldPunches atomic.Int32
	tr2 := &pingNatlabTransport{
		hostKey: hostKeyLine,
		resolve: tr1.resolve,
		diagErr: fmt.Errorf("no relay in test"),
		onPunchCtx: func(ctx context.Context, req link.PunchReq) (link.PunchResp, error) {
			select {
			case <-time.After(40 * time.Millisecond):
			case <-ctx.Done():
				return link.PunchResp{}, ctx.Err()
			}
			coldPunches.Add(1)
			resp := ln.HandlePunch(lnCtx, req)
			resp.Candidates = cands
			return resp, nil
		},
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	res2, err := ping.Ping(ctx2, ping.PingConfig{
		Relay:         "relay",
		Target:        "gpu",
		Count:         2,
		CacheDir:      cacheDir,
		StunPrimary:   primary,
		StunSecondary: secondary,
		Log:           io.Discard,
		Transport:     tr2,
		NewSocket:     func() (net.PacketConn, error) { return callerEP2, nil },
	})
	if err != nil {
		t.Fatalf("fallback Ping: %v", err)
	}
	var wan2 ping.RouteResult
	for _, rt := range res2.Routes {
		if rt.Route == ping.RouteWAN {
			wan2 = rt
		}
	}
	if wan2.Status != ping.StatusOK {
		t.Fatalf("fallback direct-wan = %+v; want ok via cold punch after warm drop", wan2)
	}
	if wan2.Detail != nodeEP.PublicAddr().String() {
		t.Fatalf("fallback direct-wan detail = %q; want %q", wan2.Detail, nodeEP.PublicAddr().String())
	}
	if coldPunches.Load() == 0 {
		t.Fatal("expected cold punch to run after Port-Restricted Cone dropped the unpunched warm Initial")
	}
}
