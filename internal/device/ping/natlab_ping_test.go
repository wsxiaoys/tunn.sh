package ping

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"tunn.sh/internal/diag"
	"tunn.sh/internal/proto"
	"tunn.sh/internal/x/link/natlab"
	"tunn.sh/internal/x/stun"
)

func candOf(kind string, ap netip.AddrPort) proto.Candidate {
	return proto.Candidate{Type: kind, Host: ap.Addr().String(), Port: int(ap.Port())}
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

	key := testHostKey(t)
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

	_ = startSim(t, key, "", nodeEP, nil, func(c net.Conn) {
		_ = diag.Serve(c)
	})

	cands := []proto.Candidate{
		candOf("host", nodeEP.PrivateAddr()),
		candOf("host", nodeV6),
	}
	tr := &fakePingTransport{
		hostKey: hostKeyLine,
		resolve: proto.ResolveInfo{
			NAT:        stun.NATSymmetric,
			Region:     "test",
			Streams:    []string{proto.StreamDiag},
			HostKey:    hostKeyLine,
			Candidates: cands,
		},
		punchCands: cands,
		diagErr:    fmt.Errorf("no relay in test"),
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res, err := Ping(ctx, PingConfig{
		Relay:           "relay",
		Target:          "gpu",
		Count:           2,
		CacheDir:        t.TempDir(),
		TicketCachePath: t.TempDir() + "/ticket.json",
		StunPrimary:     primary,
		StunSecondary:   secondary,
		Log:             io.Discard,
		Transport:       tr,
		newSocket:       func() (net.PacketConn, error) { return callerEP, nil },
		hasPublicV6:     func() bool { return true },
	})
	if err != nil {
		t.Fatalf("Ping: %v", err)
	}

	byRoute := map[string]RouteResult{}
	for _, rt := range res.Routes {
		byRoute[rt.Route] = rt
	}
	lan := byRoute[RouteLAN]
	if lan.Status == StatusOK {
		t.Fatalf("direct-lan unexpectedly succeeded (%+v); global IPv6 must not be classified as LAN", lan)
	}
	wan := byRoute[RouteWAN]
	if wan.Status != StatusOK {
		t.Fatalf("direct-wan status = %q (detail=%q), want ok via global IPv6 %s", wan.Status, wan.Detail, nodeV6)
	}
	if wan.Detail != nodeV6.String() {
		t.Fatalf("direct-wan detail = %q, want %q", wan.Detail, nodeV6.String())
	}
}
